package app

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/graft/v2/internal/gitx"
)

type ticketCarryFile struct {
	path            string
	b, w, r, merged []byte
}
type carryManifest struct {
	Head   string              `json:"head"`
	Result string              `json:"result"`
	Files  []carryManifestFile `json:"files"`
}
type carryManifestFile struct {
	Path string `json:"path"`
	Work string `json:"work"`
}

var mergeCarryFailpoint func(string) error
var mergeCarryLockAcquired func(string)

const (
	carryDirMode  os.FileMode = 0o700
	carryFileMode os.FileMode = 0o600
)

func carryRoot(common string) string { return filepath.Join(common, "graft-merge-carry") }

func carryBackupPath(err error) string {
	if err == nil {
		return ""
	}
	const marker = "carry backup retained at "
	message := err.Error()
	_, rest, ok := strings.Cut(message, marker)
	if !ok {
		return ""
	}
	path, _, _ := strings.Cut(rest, ":")
	return path
}

func carryPathList(files []ticketCarryFile) string {
	paths := make([]string, 0, len(files))
	for _, f := range files {
		paths = append(paths, f.path)
	}
	return strings.Join(paths, ", ")
}

func refusePendingMergeCarry(repo *gitx.Repo) error {
	entries, err := os.ReadDir(carryRoot(repo.CommonDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read merge carry directory: %w", err)
	}
	if len(entries) == 0 {
		return nil
	}
	var lines []string
	complete := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".pending-") {
			continue
		}
		complete++
		m, er := readCarryManifest(filepath.Join(carryRoot(repo.CommonDir), e.Name()))
		if er != nil {
			lines = append(lines, e.Name()+" (manifest unreadable: "+er.Error()+")")
			continue
		}
		for i, f := range m.Files {
			lines = append(lines, f.Path+" (backup "+filepath.Join(carryRoot(repo.CommonDir), e.Name(), "files", fmt.Sprintf("%04d", i+1))+")")
		}
	}
	if complete == 0 {
		return nil
	}
	return fmt.Errorf("pending ticket merge carry requires manual recovery; inspect %s: %s", carryRoot(repo.CommonDir), strings.Join(lines, ", "))
}

func readCarryManifest(dir string) (carryManifest, error) {
	var m carryManifest
	b, e := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if e != nil {
		return m, e
	}
	e = json.Unmarshal(b, &m)
	return m, e
}

func (s *mergeState) prepareTicketCarry() error {
	dirty, e := s.dirtyMergePaths()
	if e != nil {
		return e
	}
	changed, e := s.changedPaths(s.local, s.R)
	if e != nil {
		return e
	}
	overlap := intersectPaths(dirty, changed)
	if len(overlap) == 0 {
		s.ticketCarry = nil
		return nil
	}
	root, skipped, e := ticketJournalRoot(s.repo)
	if e != nil {
		return e
	}
	if skipped || root == "" || filepath.Clean(root) != filepath.Clean(s.repo.Root) {
		return fmt.Errorf("local trunk became dirty during checks; merge changes dirty paths: %s; nothing published", strings.Join(overlap, ", "))
	}
	slices.Sort(overlap)
	overlap = slices.Compact(overlap)
	var candidates []ticketCarryFile
	for _, p := range overlap {
		if !ticketCarryPath(p) {
			return fmt.Errorf("local trunk became dirty during checks; merge changes dirty paths: %s; nothing published", strings.Join(overlap, ", "))
		}
		f, ok, err := s.readCarryCandidate(root, p)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("local trunk became dirty during checks; merge changes dirty paths: %s; nothing published", strings.Join(overlap, ", "))
		}
		candidates = append(candidates, f)
	}
	s.ticketCarry = candidates
	return nil
}

func ticketCarryPath(p string) bool {
	if filepath.IsAbs(p) || filepath.Clean(p) != p || strings.Contains(p, "\\") {
		return false
	}
	for _, d := range []string{"docs/tasks/", "docs/tasks-archive/"} {
		if strings.HasPrefix(p, d) && strings.HasSuffix(p, ".md") {
			return true
		}
	}
	return false
}

func (s *mergeState) readCarryCandidate(root, p string) (ticketCarryFile, bool, error) {
	f := ticketCarryFile{path: p}
	info, e := os.Lstat(filepath.Join(root, p))
	if e != nil || !info.Mode().IsRegular() {
		return f, false, nil
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink != 1 {
		return f, false, nil
	}
	flags, e := s.repo.Git("ls-files", "-v", "--", p)
	if e != nil {
		return f, false, e
	}
	if strings.HasPrefix(flags, "S") || len(flags) > 0 && flags[0] >= 'a' && flags[0] <= 'z' {
		return f, false, nil
	}
	if _, e = s.repo.Git("diff", "--quiet", "--cached", s.local, "--", p); e != nil {
		return f, false, nil
	}
	base, e := s.repo.Git("cat-file", "--filters", "--path="+filepath.ToSlash(p), s.local+":"+filepath.ToSlash(p))
	if e != nil {
		return f, false, nil
	}
	result, e := s.repo.Git("cat-file", "--filters", "--path="+filepath.ToSlash(p), s.R+":"+filepath.ToSlash(p))
	if e != nil {
		return f, false, nil
	}
	work, e := os.ReadFile(filepath.Join(root, p))
	if e != nil {
		return f, false, nil
	}
	f.b, f.w, f.r = []byte(base), work, []byte(result)
	f.merged, e = mergeTicketBytes(f.b, f.w, f.r)
	if e != nil {
		return f, false, nil
	}
	return f, true, nil
}

func mergeTicketBytes(b, w, r []byte) (result []byte, retErr error) {
	max := 1
	for _, data := range [][]byte{b, w, r} {
		for line := range bytes.SplitSeq(data, []byte("\n")) {
			n := 0
			for _, c := range line {
				if c == '<' || c == '=' || c == '>' {
					n++
				} else {
					n = 0
				}
				if n > max {
					max = n
				}
			}
		}
	}
	dir, e := os.MkdirTemp("", "graft-merge-file-")
	if e != nil {
		return nil, fmt.Errorf("create merge-file temp directory: %w", e)
	}
	defer func() {
		retErr = errors.Join(retErr, os.RemoveAll(dir))
	}()
	paths := []string{filepath.Join(dir, "w"), filepath.Join(dir, "b"), filepath.Join(dir, "r")}
	for i, d := range [][]byte{w, b, r} {
		if e = os.WriteFile(paths[i], d, carryFileMode); e != nil {
			return nil, fmt.Errorf("write merge-file input: %w", e)
		}
	}
	cmd := exec.Command("git", "merge-file", "--diff3", "--stdout", "--marker-size="+fmt.Sprint(max+1), "-L", "work", "-L", "base", "-L", "result", paths[0], paths[1], paths[2])
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	e = cmd.Run()
	if e == nil {
		return out.Bytes(), nil
	}
	var ee *exec.ExitError
	if !errors.As(e, &ee) || ee.ExitCode() != 1 {
		return nil, fmt.Errorf("git merge-file: %w: %s", e, stderr.String())
	}
	return mergeTicketAppendConflict(b, w, r, max+1, out.Bytes())
}

func mergeTicketAppendConflict(base, work, result []byte, markerSize int, conflicted []byte) ([]byte, error) {
	if !hasFinalTicketJournal(base) {
		return nil, errors.New("ticket conflict is outside final journal section")
	}
	prefix, wpart, rpart, err := splitTicketConflict(conflicted, markerSize)
	if err != nil {
		return nil, err
	}
	wTail, okW := sourceConflictTail(wpart, work)
	rTail, okR := sourceConflictTail(rpart, result)
	if !okW || !okR {
		return nil, errors.New("ticket conflict insertions do not match source file tails")
	}
	wlen, rlen := len(wTail), len(rTail)
	wpart, rpart = wTail, rTail
	mergedPrefix, err := mergeTicketPrefix(base, work[:len(work)-wlen], result[:len(result)-rlen])
	if err != nil || !bytes.Equal(prefix, mergedPrefix) {
		return nil, errors.New("ticket conflict prefix does not match merged source prefixes")
	}
	merged := append([]byte(nil), prefix...)
	merged = append(merged, rpart...)
	if len(rpart) > 0 && !bytes.HasSuffix(rpart, []byte("\n")) && len(wpart) > 0 {
		if bytes.HasSuffix(result, []byte("\r\n")) || bytes.Contains(result, []byte("\r\n")) {
			merged = append(merged, '\r', '\n')
		} else {
			merged = append(merged, '\n')
		}
	}
	merged = append(merged, wpart...)
	return merged, nil
}

func mergeTicketPrefix(base, work, result []byte) ([]byte, error) {
	dir, err := os.MkdirTemp("", "graft-merge-prefix-")
	if err != nil {
		return nil, fmt.Errorf("create ticket prefix merge temp dir: %w", err)
	}
	defer os.RemoveAll(dir)
	paths := []string{filepath.Join(dir, "work"), filepath.Join(dir, "base"), filepath.Join(dir, "result")}
	for i, data := range [][]byte{work, base, result} {
		if err := os.WriteFile(paths[i], data, carryFileMode); err != nil {
			return nil, fmt.Errorf("write ticket prefix merge input: %w", err)
		}
	}
	cmd := exec.Command("git", "merge-file", "--stdout", paths[0], paths[1], paths[2])
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("merge ticket prefixes: %w: %s", err, stderr.String())
	}
	return out.Bytes(), nil
}

func sourceConflictTail(parsed, source []byte) ([]byte, bool) {
	if bytes.HasSuffix(source, parsed) {
		return append([]byte(nil), parsed...), true
	}
	for _, trim := range [][]byte{[]byte("\n"), []byte("\r\n")} {
		if bytes.HasSuffix(parsed, trim) {
			candidate := parsed[:len(parsed)-len(trim)]
			if bytes.HasSuffix(source, candidate) {
				return append([]byte(nil), candidate...), true
			}
		}
	}
	return nil, false
}

func hasFinalTicketJournal(base []byte) bool {
	last := ""
	for line := range bytes.SplitSeq(base, []byte("\n")) {
		line = bytes.TrimSuffix(line, []byte("\r"))
		if after, ok := strings.CutPrefix(string(line), "## "); ok {
			last = strings.TrimSpace(after)
		}
	}
	return last == "Журнал"
}

func splitTicketConflict(conflicted []byte, markerSize int) ([]byte, []byte, []byte, error) {
	lines := strings.SplitAfter(string(conflicted), "\n")
	start, end, baseStart, sep := -1, -1, -1, -1
	markers := 0
	for i, l := range lines {
		x := strings.TrimSuffix(strings.TrimSuffix(l, "\n"), "\r")
		if carryMarkerLabel(x, '<', markerSize) {
			markers++
			start = i
		} else if carryMarkerLabel(x, '|', markerSize) {
			markers++
			baseStart = i
		} else if carryMarkerSeparator(x, markerSize) {
			markers++
			sep = i
		} else if carryMarkerLabel(x, '>', markerSize) {
			markers++
			end = i
		}
	}
	lastLine := len(lines) - 1
	if lastLine > 0 && lines[lastLine] == "" {
		lastLine--
	}
	if markers != 4 || start < 0 || baseStart <= start || sep <= baseStart || end <= sep || end != lastLine {
		return nil, nil, nil, errors.New("ticket conflict is not one final journal insertion")
	}
	if len(strings.Join(lines[baseStart+1:sep], "")) != 0 {
		return nil, nil, nil, errors.New("ticket conflict changes existing journal content")
	}
	// merge-file labels current (W) first and other (R) second. Preserve the
	// untouched prefix, then append R followed by W from the conflict block.
	prefix := strings.Join(lines[:start], "")
	wpart := strings.Join(lines[start+1:baseStart], "")
	rpart := strings.Join(lines[sep+1:end], "")
	return []byte(prefix), []byte(wpart), []byte(rpart), nil
}

func carryMarkerLabel(line string, marker byte, size int) bool {
	if size < 2 || len(line) < size {
		return false
	}
	for i := range size {
		if line[i] != marker {
			return false
		}
	}
	return len(line) == size || line[size] == ' '
}

func carryMarkerSeparator(line string, size int) bool {
	return size >= 2 && len(line) == size && bytes.Equal([]byte(line), bytes.Repeat([]byte{'='}, size))
}

func (s *mergeState) ensureNoDirtyMergePathsExceptCarry(reason string) error {
	dirty, e := s.dirtyMergePaths()
	if e != nil {
		return e
	}
	changed, e := s.changedPaths(s.local, s.R)
	if e != nil {
		return e
	}
	conflicts := intersectPaths(dirty, changed)
	allowed := map[string]bool{}
	for _, f := range s.ticketCarry {
		allowed[f.path] = true
	}
	var other []string
	for _, p := range conflicts {
		if !allowed[p] {
			other = append(other, p)
		}
	}
	if len(other) == 0 {
		return nil
	}
	slices.Sort(other)
	return fmt.Errorf("%s; merge changes dirty paths: %s", reason, strings.Join(slices.Compact(other), ", "))
}

func (s *mergeState) carryAndAdvance() error {
	if len(s.ticketCarry) == 0 {
		return s.advanceLocal()
	}
	if mergeCarryFailpoint != nil {
		if e := mergeCarryFailpoint("before-lock"); e != nil {
			return e
		}
	}
	root, _, e := ticketJournalRoot(s.repo)
	if e != nil {
		return e
	}
	unlock, e := lockTicketFolders(root)
	if e != nil {
		return e
	}
	defer unlock()
	if e = s.recheckCarryAfterLock(root); e != nil {
		return e
	}
	manifest := carryManifest{Head: s.local, Result: s.R}
	for _, f := range s.ticketCarry {
		manifest.Files = append(manifest.Files, carryManifestFile{Path: f.path, Work: base64.StdEncoding.EncodeToString(f.w)})
	}
	dir, e := s.reserveTicketCarry(manifest)
	if e != nil {
		return e
	}
	return s.applyTicketCarry(root, dir)
}

func (s *mergeState) reserveTicketCarry(manifest carryManifest) (string, error) {
	var e error
	if e = runMergeCarryFailpoint("before-manifest"); e != nil {
		return "", e
	}
	dir, e := writeCarryManifest(s.repo.CommonDir, manifest)
	if e != nil {
		if dir != "" {
			return dir, fmt.Errorf("carry backup retained at %s: %w", dir, e)
		}
		return "", e
	}
	if mergeCarryFailpoint != nil {
		if e = mergeCarryFailpoint("manifest"); e != nil {
			return dir, fmt.Errorf("carry backup retained at %s: %w", dir, e)
		}
	}
	return dir, nil
}

func (s *mergeState) applyTicketCarry(root, dir string) error {
	var e error
	for _, f := range s.ticketCarry {
		if e = carryWriteCAS(filepath.Join(root, f.path), f.w, f.b); e != nil {
			return fmt.Errorf("carry backup retained at %s: %w", dir, e)
		}
		s.carryReplaced = append(s.carryReplaced, f.path)
	}
	if mergeCarryFailpoint != nil {
		if e = mergeCarryFailpoint("base"); e != nil {
			return fmt.Errorf("carry backup retained at %s: %w", dir, e)
		}
	}
	if e = s.advanceLocal(); e != nil {
		return fmt.Errorf("carry backup retained at %s: %w", dir, e)
	}
	if mergeCarryFailpoint != nil {
		if e = mergeCarryFailpoint("fast-forward"); e != nil {
			return fmt.Errorf("carry backup retained at %s: %w", dir, e)
		}
	}
	if e = s.writeMergedCarryFiles(root); e != nil {
		return fmt.Errorf("carry backup retained at %s: working copy not fully moved: %w", dir, e)
	}
	return os.RemoveAll(dir)
}

func runMergeCarryFailpoint(stage string) error {
	if mergeCarryFailpoint == nil {
		return nil
	}
	return mergeCarryFailpoint(stage)
}

func lockTicketFolders(root string) (func(), error) {
	var locked []*os.File
	unlock := func() {
		for _, f := range locked {
			_ = f.Close()
		}
	}
	for _, rel := range []string{"docs/tasks", "docs/tasks-archive"} {
		p := filepath.Join(root, rel)
		f, err := os.Open(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			unlock()
			return nil, fmt.Errorf("open ticket folder for lock: %w", err)
		}
		for {
			if mergeCarryFailpoint != nil {
				if err = mergeCarryFailpoint("lock-attempt"); err != nil {
					_ = f.Close()
					unlock()
					return nil, err
				}
			}
			err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
			if !errors.Is(err, syscall.EINTR) {
				break
			}
		}
		if err != nil {
			_ = f.Close()
			unlock()
			return nil, fmt.Errorf("lock ticket folder: %w", err)
		}
		if mergeCarryLockAcquired != nil {
			mergeCarryLockAcquired(p)
		}
		locked = append(locked, f)
	}
	return unlock, nil
}

func (s *mergeState) recheckCarryAfterLock(root string) error {
	if e := s.checkoutUnchanged(); e != nil {
		return e
	}
	if e := s.prepareTicketCarry(); e != nil {
		return e
	}
	if len(s.ticketCarry) == 0 {
		return errors.New("ticket candidates changed")
	}
	if e := s.ensureNoDirtyMergePathsExceptCarry("ticket paths changed"); e != nil {
		return e
	}
	for _, f := range s.ticketCarry {
		now, e := os.ReadFile(filepath.Join(root, f.path))
		if e != nil || !bytes.Equal(now, f.w) {
			return fmt.Errorf("%s changed", f.path)
		}
	}
	return nil
}

func (s *mergeState) writeMergedCarryFiles(root string) error {
	for i, f := range s.ticketCarry {
		if mergeCarryFailpoint != nil {
			if e := mergeCarryFailpoint("write-file"); e != nil {
				return e
			}
		}
		if e := carryWriteCAS(filepath.Join(root, f.path), f.r, f.merged); e != nil {
			return e
		}
		s.carryReplaced = append(s.carryReplaced, f.path)
		if mergeCarryFailpoint != nil && i == 0 {
			if e := mergeCarryFailpoint("first-file"); e != nil {
				return e
			}
		}
	}
	return nil
}

func carryWriteCAS(path string, expected, data []byte) error {
	current, e := os.ReadFile(path)
	if e != nil {
		return e
	}
	if !bytes.Equal(current, expected) {
		return fmt.Errorf("%s changed since it was read", path)
	}
	info, e := os.Stat(path)
	if e != nil {
		return e
	}
	tmp, e := os.CreateTemp(filepath.Dir(path), ".graft-carry-")
	if e != nil {
		return e
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, e = tmp.Write(data); e == nil {
		e = tmp.Chmod(info.Mode().Perm())
	}
	if e == nil {
		e = tmp.Sync()
	}
	if ce := tmp.Close(); e == nil {
		e = ce
	}
	if e != nil {
		return e
	}
	if mergeCarryFailpoint != nil {
		if e = mergeCarryFailpoint("before-cas-rename"); e != nil {
			return e
		}
	}
	current, e = os.ReadFile(path)
	if e != nil {
		return e
	}
	if !bytes.Equal(current, expected) {
		return fmt.Errorf("%s changed before replacement", path)
	}
	return os.Rename(name, path)
}

func writeCarryManifest(common string, m carryManifest) (final string, retErr error) {
	base := carryRoot(common)
	if e := os.MkdirAll(base, carryDirMode); e != nil {
		return "", fmt.Errorf("create merge carry directory: %w", e)
	}
	tmp, e := os.MkdirTemp(base, ".pending-")
	if e != nil {
		return "", fmt.Errorf("create pending merge carry directory: %w", e)
	}
	failed := true
	defer func() {
		if failed {
			retErr = errors.Join(retErr, os.RemoveAll(tmp))
		}
	}()
	files := filepath.Join(tmp, "files")
	if e = os.Mkdir(files, carryDirMode); e != nil {
		return "", fmt.Errorf("create merge carry backups directory: %w", e)
	}
	if e = writeCarryBackupFiles(files, m.Files); e != nil {
		return "", e
	}
	if e = writeCarryManifestJSON(tmp, m); e != nil {
		return "", e
	}
	if e = syncCarryDirectory(files); e != nil {
		return "", e
	}
	name := fmt.Sprintf("%d-%d", time.Now().UnixNano(), os.Getpid())
	final = filepath.Join(base, name)
	if e = os.Rename(tmp, final); e != nil {
		return "", fmt.Errorf("publish merge carry manifest: %w", e)
	}
	if e = syncCarryDirectory(base); e != nil {
		return final, e
	}
	failed = false
	return final, nil
}

func writeCarryBackupFiles(files string, backups []carryManifestFile) error {
	for i, f := range backups {
		name := fmt.Sprintf("%04d", i+1)
		data, decodeErr := base64.StdEncoding.DecodeString(f.Work)
		if decodeErr != nil {
			return fmt.Errorf("decode ticket backup for %s: %w", f.Path, decodeErr)
		}
		out := filepath.Join(files, name)
		h, er := os.OpenFile(out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, carryFileMode)
		if er != nil {
			return fmt.Errorf("create ticket backup for %s: %w", f.Path, er)
		}
		_, er = h.Write(data)
		if er == nil {
			er = h.Sync()
		}
		ce := h.Close()
		if er == nil {
			er = ce
		}
		if er != nil {
			return fmt.Errorf("write ticket backup for %s: %w", f.Path, er)
		}
	}
	return nil
}

func writeCarryManifestJSON(tmp string, m carryManifest) error {
	b, e := json.Marshal(m)
	if e != nil {
		return e
	}
	mf, e := os.OpenFile(filepath.Join(tmp, "manifest.json"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, carryFileMode)
	if e != nil {
		return e
	}
	_, e = mf.Write(b)
	if e == nil {
		e = mf.Sync()
	}
	ce := mf.Close()
	if e == nil {
		e = ce
	}
	if e != nil {
		return e
	}
	return nil
}

func syncCarryDirectory(path string) error {
	d, e := os.Open(path)
	if e != nil {
		return fmt.Errorf("open merge carry directory for sync: %w", e)
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if e = errors.Join(syncErr, closeErr); e != nil {
		return fmt.Errorf("sync merge carry directory: %w", e)
	}
	return nil
}
