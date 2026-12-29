package tasks

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/aiseeq/graft/v2/internal/config"
)

const (
	outsideFileLimit = 64 << 20
	outsideStepLimit = 128 << 20
)

// The word scan sees paths even inside code we cannot parse. Only send
// files the command reader also identifies as inputs. An unaccounted
// reference keeps the step here, even if that file could be sent.
type stepInputs struct {
	refs  []outsideReference
	files map[string]string // absolute path -> SHA-256 at placement
	size  int64
	// Something other than go's -overlay reads an outside file. It may need
	// a neighbour that stayed here, so its failure there proves nothing.
	beyondOverlay bool
}

type outsideReference struct {
	path, reason string
}

func (s *scriptScan) reference(name, word, path string) {
	if s.inputs != nil {
		s.inputs.refs = append(s.inputs.refs, outsideReference{
			filepath.Clean(path), name + " names " + word + ", outside the work tree, which the host does not have",
		})
	}
}

func (s *scriptScan) input(path string) string {
	_, why := s.readOther(path, path, false)
	return why
}

// readOther is readInput for a reader other than go's -overlay.
func (s *scriptScan) readOther(path, word string, keep bool) ([]byte, string) {
	if s.inputs != nil && !pathWithin(filepath.Clean(path), s.r.Root) {
		s.inputs.beyondOverlay = true
	}
	return s.readInput(path, word, keep)
}

// readInput hashes the very bytes inspected as code or an overlay. Data
// inputs can be large, so stream them without keeping their contents.
func (s *scriptScan) readInput(path, word string, keep bool) ([]byte, string) {
	if s.inputs == nil {
		return nil, ""
	}
	in := s.inputs
	clean := filepath.Clean(path)
	inside := pathWithin(clean, s.r.Root)
	refuse := func(why string) ([]byte, string) {
		if inside {
			return nil, path + ": " + why
		}
		return nil, s.name + " names " + word + ", outside the work tree: " + why
	}
	if inside {
		// Only an overlay and its replacements can be in the tree.
		if outsideGoKeeps(filepath.Base(path), false) || shellGit.MatchString(path) {
			return refuse("may hold keys")
		}
	} else if why := outsideName(path); why != "" {
		return refuse(why)
	}
	if in.files[clean] != "" && !keep {
		return nil, ""
	}
	info, err := outsideStat(path)
	if err != nil {
		return refuse(err.Error())
	}
	if info.Size() > outsideFileLimit {
		return refuse("larger than 64 MiB")
	}
	if in.files[clean] == "" {
		if len(in.files) >= pcTreesMax || in.size+info.Size() > outsideStepLimit {
			return refuse("the step exceeds 64 files or 128 MiB")
		}
		in.size += info.Size()
	}
	data, sum, err := inputDigest(clean, info, keep)
	if err != nil {
		return refuse(err.Error())
	}
	if in.files == nil {
		in.files = map[string]string{}
	}
	if old := in.files[clean]; old != "" && old != sum {
		return refuse("changed during inspection")
	}
	in.files[clean] = sum
	return data, ""
}

func outsideName(path string) string {
	if !filepath.IsAbs(path) || strings.ContainsAny(path, "\r\n$\x60*?[]{}") || strings.TrimSpace(path) != path {
		return "not a literal absolute file name"
	}
	return outsidePrivate(filepath.Clean(path))
}

// Keep the extra restrictions on individual outside files separate from
// the rules for source trees.
func outsidePrivate(path string) string {
	if !filepath.IsAbs(path) {
		return "not an absolute path"
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err.Error()
	}
	home = filepath.Clean(home)
	if pathWithin(path, home) {
		rel, err := filepath.Rel(home, path)
		if err != nil {
			return err.Error()
		}
		if strings.HasPrefix(rel, ".") && !temporaryHomeInput(home, path) {
			return "a hidden home file or directory"
		}
	}
	for dir := filepath.Dir(path); dir != "/"; dir = filepath.Dir(dir) {
		name := strings.ToLower(filepath.Base(dir))
		if name == ".private" || name == "wireguard" || outsideGoKeeps(name, true) {
			return "inside " + dir + ", which may hold keys or passwords"
		}
	}
	name := strings.ToLower(filepath.Base(path))
	if outsideGoKeeps(name, false) || name == "auth.json" || strings.HasPrefix(name, "cookies") ||
		strings.HasSuffix(name, "_history") || name == ".history" || name == ".zhistory" ||
		strings.HasPrefix(name, "wg") && strings.HasSuffix(name, ".conf") || strings.HasPrefix(name, "wireguard") {
		return "its name may denote a key or password"
	}
	return ""
}

func temporaryHomeInput(home, path string) bool {
	// A per-job TMPDIR can be below a shared temporary root. Never
	// exempt HOME itself, a dotfile or a top-level settings directory.
	tmp := filepath.Clean(os.TempDir())
	for _, dir := range []string{tmp, filepath.Dir(tmp), filepath.Clean(os.Getenv("CLAUDE_CODE_TMPDIR"))} {
		if dir != home && filepath.Dir(dir) != home && pathWithin(dir, home) && pathWithin(path, dir) {
			return true
		}
	}
	return false
}

// Check parents before opening the file. In particular a pipe must never
// be opened just to find out what a step would read from it.
func outsideStat(path string) (os.FileInfo, error) {
	if err := realDirectoryNoLinks("/", filepath.Dir(path)); err != nil {
		return nil, fmt.Errorf("linked or inaccessible parent: %w", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("looking at the file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file without links")
	}
	return info, nil
}

func inputDigest(path string, info os.FileInfo, keep bool) (data []byte, sum string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, "", fmt.Errorf("opening the file: %w", err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	current, err := f.Stat()
	if err != nil {
		return nil, "", fmt.Errorf("looking at the open file: %w", err)
	}
	if !os.SameFile(info, current) {
		return nil, "", errors.New("file changed while opening it")
	}
	head := make([]byte, min(4, info.Size()))
	if _, err := io.ReadFull(f, head); err != nil {
		return nil, "", fmt.Errorf("reading the file's start: %w", err)
	}
	if string(head) == "\x7fELF" {
		return nil, "", errors.New("ELF program")
	}
	hash := sha256.New()
	var body bytes.Buffer
	var dst io.Writer = hash
	if keep {
		dst = io.MultiWriter(hash, &body)
	}
	n, err := io.Copy(dst, io.MultiReader(bytes.NewReader(head), io.LimitReader(f, info.Size()+1)))
	if err != nil {
		return nil, "", fmt.Errorf("reading the file: %w", err)
	}
	if n != info.Size() {
		return nil, "", errors.New("size changed while reading")
	}
	return body.Bytes(), fmt.Sprintf("%x", hash.Sum(nil)), nil
}

// Use the same unfilled step identity as host write memory. The argv at
// dispatch may already contain a thread count, test flags or a shell wrapper.
type outsideStep struct {
	task *config.Task
	key  string
}

func (s *scriptScan) planInputs(step config.Step, t *config.Task) string {
	in := s.inputs
	paths := slices.Collect(maps.Keys(in.files))
	for _, ref := range in.refs {
		if in.files[ref.path] != "" {
			continue
		}
		// The conservative text scan ends at a space or quote even in a
		// quoted name. The command reader has the complete word.
		if !slices.ContainsFunc(paths, func(path string) bool {
			return strings.HasPrefix(path, ref.path+" ") || strings.HasPrefix(path, ref.path+"'") || strings.HasPrefix(path, ref.path+"\"")
		}) {
			return ref.reason
		}
	}
	r := s.r
	if t != nil && r.outsideSteps != nil {
		delete(r.outsideSteps, outsideStep{t, r.hostWroteKey(step, t)})
	}
	if len(in.files) == 0 {
		return ""
	}
	if worktreeLinkEnvSet(t) {
		return pcTreesEnv + " is already set"
	}
	trees, why, err := r.hostWorktreeLinks()
	if err != nil {
		return err.Error()
	}
	if why != "" {
		return why
	}
	if glintCheckNoOutput(step.Argv, nil) {
		cfg, why := r.glintUserInputs(t)
		if why != "" {
			return why
		}
		trees = append(trees, cfg.trees()...)
	}
	if why := in.overlap(r.Root, trees); why != "" {
		return why
	}
	if t != nil {
		if r.outsideSteps == nil {
			r.outsideSteps = map[outsideStep]*stepInputs{}
		}
		r.outsideSteps[outsideStep{t, r.hostWroteKey(step, t)}] = in
	}
	return ""
}

func (in *stepInputs) overlap(root string, trees []string) string {
	count := len(trees)
	for _, path := range slices.Sorted(maps.Keys(in.files)) {
		if pathWithin(path, root) {
			continue // a Go overlay input already carried by the tree
		}
		count++
		if count > pcTreesMax {
			return pcTreesEnv + " would exceed 64 entries"
		}
		if slices.ContainsFunc(trees, func(dir string) bool {
			return pathWithin(path, dir) || pathWithin(dir, path)
		}) {
			return path + " overlaps the work tree or another " + pcTreesEnv + " entry"
		}
	}
	return ""
}

func (r *Runner) placedInputs(t *config.Task) *stepInputs {
	if t == nil || r.outsideSteps == nil {
		return nil
	}
	if len(t.Run) == 1 {
		return r.outsideSteps[outsideStep{t, r.hostWroteKey(t.Run[0], t)}]
	}
	if n := len(r.frames); n > 0 {
		return r.outsideSteps[outsideStep{t, r.frames[n-1].hostWroteKey}]
	}
	return nil
}

//go:embed outsidehost.sh
var outsideHostCheck string

const hostOutsideScript = `n=$1; shift
while [ "$n" -gt 0 ]; do
  file=$1 want=$2; shift 2; n=$((n - 1))
  if ! [ -f "$file" ] || [ -L "$file" ] || ! have=$(sha256sum <"$file") || [ "${have%% *}" != "$want" ]; then
    printf '\036graft-glint-input:%s outside the tree differs on the host\n' "$file" >&2
    exit 1
  fi
done
exec "$@"`

// Recheck before handing names to worker. A replacement directory must
// never become an entry in the list. The host also checks the actual copy.
func (in *stepInputs) hostInputs(root string, trees []string) (paths, words []string, err error) {
	if in == nil {
		return nil, nil, nil
	}
	if why := in.overlap(root, trees); why != "" {
		return nil, nil, errors.New(why)
	}
	words = []string{"sh", "-c", hostOutsideScript, "graft-outside", strconv.Itoa(len(in.files))}
	for _, path := range slices.Sorted(maps.Keys(in.files)) {
		if !pathWithin(path, root) {
			paths = append(paths, path)
		}
		info, err := outsideStat(path)
		if err != nil {
			return nil, nil, err
		}
		if info.Size() > outsideFileLimit {
			return nil, nil, fmt.Errorf("%s grew before transfer", path)
		}
		_, sum, err := inputDigest(path, info, false)
		if err != nil {
			return nil, nil, fmt.Errorf("checking %s: %w", path, err)
		}
		if sum != in.files[path] {
			return nil, nil, fmt.Errorf("%s changed before transfer", path)
		}
		words = append(words, path, sum)
	}
	if len(paths) > 0 {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, nil, fmt.Errorf("finding the home directory: %w", err)
		}
		words = append(words, "sh", "-c", outsideHostCheck, "graft-outside-check",
			home, os.TempDir(), os.Getenv("CLAUDE_CODE_TMPDIR"), yesNo(in.beyondOverlay), strconv.Itoa(len(paths)))
		words = append(words, paths...)
	}
	return paths, words, nil
}
