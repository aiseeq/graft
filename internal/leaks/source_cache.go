package leaks

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/graft/v2/internal/atomicfile"
)

// RuleInputs captures the declarations and terms read for a leak check.
type RuleInputs struct {
	options Options
	sources []sourceInput
	terms   []byte
}

type sourceInput struct {
	project, path string
	sourceFile
}

type sourceFile struct {
	Stamp        fileStamp
	Declarations []string `json:",omitempty"`
	Module       string   `json:",omitempty"`
}

type fileStamp struct {
	Device, Inode uint64
	Size          int64
	Mode          fs.FileMode
	Modified      syscall.Timespec
	Changed       syscall.Timespec
}

const sourceStampWindow = 2 * time.Second

func sourceStamp(info fs.FileInfo) fileStamp {
	// A filesystem reporting only whole seconds cannot distinguish quick
	// same-size writes, so read those files on every check.
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Ctim.Nsec != 0 {
		return fileStamp{uint64(stat.Dev), stat.Ino, info.Size(), info.Mode(), stat.Mtim, stat.Ctim}
	}
	return fileStamp{}
}

type sourceCacheFile struct {
	Version  string
	Checksum [sha256.Size]byte
	Files    json.RawMessage
}

func readSourceCache(path, version string) map[string]sourceFile {
	data, err := os.ReadFile(path)
	if err != nil { //nolint:silent-error-handling // A missing or unreadable optional cache triggers a full source read.
		return nil
	}
	var cache sourceCacheFile
	if json.Unmarshal(data, &cache) != nil || cache.Version != version || cache.Checksum != sha256.Sum256(cache.Files) {
		return nil
	}
	var files map[string]sourceFile
	if json.Unmarshal(cache.Files, &files) != nil {
		return nil
	}
	return files
}

func writeSourceCache(path, version string, files map[string]sourceFile) error {
	raw, err := json.Marshal(files)
	if err != nil {
		return fmt.Errorf("encoding source cache files: %w", err)
	}
	data, err := json.Marshal(sourceCacheFile{version, sha256.Sum256(raw), raw})
	if err != nil {
		return fmt.Errorf("encoding source cache: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("creating source cache directory: %w", err)
	}
	return atomicfile.Write(path, data, 0o600)
}

var errSourceChanged = errors.New("private source changed while reading it")

// ReadRuleInputs walks the current working files, including untracked and
// ignored files. The optional cache only avoids opening files whose identity
// and change times still match. A missing or invalid cache triggers a full read.
func ReadRuleInputs(o Options, cachePath, version string) (*RuleInputs, error) {
	if o.MinNameLength < 1 {
		return nil, fmt.Errorf("the minimum name length must be positive, got %d", o.MinNameLength)
	}
	var previous map[string]sourceFile
	if cachePath != "" {
		previous = readSourceCache(cachePath, version)
	}
	sources, files, changed, err := collectSources(o.Sources, previous, time.Now())
	if errors.Is(err, errSourceChanged) || errors.Is(err, fs.ErrNotExist) {
		sources, files, changed, err = collectSources(o.Sources, nil, time.Now())
	}
	if err != nil {
		return nil, err
	}
	if cachePath != "" && changed {
		// The cache is optional. The declarations used for this check came
		// from the walk, even if another process writes its own cache first.
		_ = writeSourceCache(cachePath, version, files) //nolint:ignored-error // The optional cache only avoids reopening unchanged source files.
	}
	var terms []byte
	if o.TermsFile != "" {
		terms, err = os.ReadFile(o.TermsFile)
		if err != nil {
			return nil, fmt.Errorf("reading the private terms: %w", err)
		}
	}
	return &RuleInputs{options: o, sources: sources, terms: terms}, nil
}

func collectSources(roots []string, previous map[string]sourceFile, walkStarted time.Time) ([]sourceInput, map[string]sourceFile, bool, error) {
	var sources []sourceInput
	files := make(map[string]sourceFile, len(previous))
	var changed bool
	cutoff := walkStarted.Add(-sourceStampWindow)
	for _, src := range roots {
		root, err := filepath.EvalSymlinks(src)
		if err != nil {
			return nil, nil, false, fmt.Errorf("private source: %w", err)
		}
		info, err := os.Stat(root)
		if err != nil {
			return nil, nil, false, fmt.Errorf("private source: %w", err)
		}
		if !info.IsDir() {
			return nil, nil, false, fmt.Errorf("private source %s is not a directory", src)
		}
		project := filepath.Base(src)
		first := len(sources)
		err = walkSourceFiles(root, func(path string, info fs.FileInfo) error {
			stamp := sourceStamp(info)
			// A second write can share a recent ctime. Keep the stamp
			// unusable in the cache even after the file ages out of the window.
			if !time.Unix(stamp.Changed.Unix()).Before(cutoff) {
				stamp = fileStamp{}
			}
			cached, ok := previous[path]
			file := cached
			if !ok || stamp == (fileStamp{}) || cached.Stamp != stamp {
				var err error
				file, err = readSourceFile(path, info, stamp, io.ReadAll)
				if err != nil {
					return err
				}
				changed = changed || !ok || cached.Stamp != stamp || cached.Module != file.Module || !slices.Equal(cached.Declarations, file.Declarations)
			}
			files[path] = file
			sources = append(sources, sourceInput{project, path, file})
			return nil
		})
		if err != nil {
			return nil, nil, false, fmt.Errorf("reading private source %s: %w", src, err)
		}
		// Canonicalize only the collected rule inputs, keeping the order
		// of configured projects for names declared in several sources.
		sort.Slice(sources[first:], func(i, j int) bool { return sources[first+i].path < sources[first+j].path })
	}
	return sources, files, changed || len(files) != len(previous), nil
}

// Read directories in filesystem order. Only paths that contribute to the
// rules need an ordering for the fingerprint.
func walkSourceFiles(dir string, visit func(string, fs.FileInfo) error) error {
	f, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("opening source directory: %w", err)
	}
	entries, readErr := f.ReadDir(-1)
	if err := errors.Join(readErr, f.Close()); err != nil {
		return err
	}
	prefix := dir
	if !strings.HasSuffix(dir, string(os.PathSeparator)) {
		prefix += string(os.PathSeparator)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() {
			if strings.HasPrefix(name, ".") || slices.Contains(skipDirs, name) {
				continue
			}
			if err := walkSourceFiles(prefix+name, visit); err != nil {
				return err
			}
			continue
		}
		if !entry.Type().IsRegular() || (name != "go.mod" && !strings.HasSuffix(name, ".go")) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("reading source entry info: %w", err)
		}
		if err := visit(prefix+name, info); err != nil {
			return err
		}
	}
	return nil
}

func readSourceFile(path string, before fs.FileInfo, stamp fileStamp, read func(io.Reader) ([]byte, error)) (sourceFile, error) {
	f, err := os.Open(path)
	if err != nil {
		return sourceFile{}, fmt.Errorf("opening source file: %w", err)
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return sourceFile{}, fmt.Errorf("stat source file: %w", err)
	}
	if !sameSourceFile(before, opened) {
		return sourceFile{}, fmt.Errorf("%w: %s", errSourceChanged, path)
	}
	data, err := read(f)
	if err != nil {
		return sourceFile{}, err
	}
	after, err := os.Lstat(path)
	if err != nil {
		return sourceFile{}, fmt.Errorf("restat source file: %w", err)
	}
	if !sameSourceFile(before, after) {
		return sourceFile{}, fmt.Errorf("%w: %s", errSourceChanged, path)
	}
	file := sourceFile{Stamp: stamp}
	if filepath.Base(path) != "go.mod" {
		file.Declarations = declarations(string(data))
		return file, nil
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
			file.Module = strings.Trim(strings.TrimSpace(rest), `"`)
			return file, nil
		}
	}
	return sourceFile{}, fmt.Errorf("%s: no module line", path)
}

func sameSourceFile(before, after fs.FileInfo) bool {
	return after.Mode().IsRegular() && os.SameFile(before, after) && sourceStamp(before) == sourceStamp(after) &&
		before.Size() == after.Size() && before.ModTime().Equal(after.ModTime())
}

// Fingerprint identifies the source and term contents that contribute to
// rules. Changes to file metadata or function bodies keep the same key.
func (i *RuleInputs) Fingerprint() string {
	h := sha256.New()
	write := func(s string) { _, _ = io.WriteString(h, s+"\x00") } //nolint:ignored-error // Hash input is an in-memory buffer and cannot fail to write.
	for j := range i.sources {
		source := &i.sources[j]
		write(source.project)
		write(source.path)
		write(source.Module)
		for _, name := range source.Declarations {
			write(name)
		}
		write("")
	}
	sum := sha256.Sum256(i.terms)
	_, _ = h.Write(sum[:])
	return hex.EncodeToString(h.Sum(nil))
}

// Modules lists the module paths declared by these private sources.
func (i *RuleInputs) Modules() []string {
	var modules []string
	for j := range i.sources {
		source := &i.sources[j]
		if filepath.Base(source.path) == "go.mod" {
			modules = append(modules, source.Module)
		}
	}
	return modules
}

// Rules combines the declarations with the configured terms and allowances.
func (i *RuleInputs) Rules() (*Rules, error) {
	r := &Rules{names: map[string]string{}, allow: i.options.Allow, modules: i.Modules()}
	for j := range i.sources {
		source := &i.sources[j]
		for _, name := range source.Declarations {
			// Names like TestRepo_UpdateStatus_Keeps carry names of what
			// they test, which may be gone from the code.
			for part := range strings.SplitSeq(name, "_") {
				if _, seen := r.names[part]; !seen && distinctive(part, i.options.MinNameLength) && !isTestName(part) {
					r.names[part] = source.project
				}
			}
		}
	}
	if i.options.TermsFile != "" {
		terms, err := readTerms(i.options.TermsFile, bytes.NewReader(i.terms))
		if err != nil {
			return nil, err
		}
		r.terms = terms
	}
	return r, nil
}
