package leaks

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/aiseeq/graft/v2/internal/atomicfile"
)

// Corpus is the vocabulary of public Go code: the identifiers of the Go
// distribution and of the modules in the module cache. A private project's
// name that public code also uses is a common name, not a leak.
type Corpus struct {
	words      []string // sorted; populated for freshly scanned corpora
	foldedData []byte   // sorted lowercase newline-delimited words
}

// corpusMinLen bounds the words the index keeps, below any sensible
// min_name_length, so a config change needs no new index.
const corpusMinLen = 6

// corpusWorkers bounds the parallel file reads of an index build.
const corpusWorkers = 4

var readCorpusFile = os.ReadFile

// Index files in the cache directory: the module directories already read,
// and the sorted words.
const (
	corpusDirsFile   = "public-go-dirs.txt"
	corpusWordsFile  = "public-go-words.txt"
	corpusFoldedFile = "public-go-words-folded.txt"
)

// LoadCorpus reads the index in cacheDir and extends it with the module
// directories it has not read yet. Modules whose path starts with one of
// exclude (the user's own and private modules) are left out: their
// identifiers are the ones the check looks for.
func LoadCorpus(cacheDir string, exclude []string, log io.Writer) (*Corpus, error) {
	roots, err := corpusRoots(exclude)
	if err != nil {
		return nil, err
	}
	done, err := readLines(filepath.Join(cacheDir, corpusDirsFile))
	if err != nil {
		return nil, err
	}
	var todo []corpusRoot
	for _, r := range roots {
		if !slices.Contains(done, r.key) {
			todo = append(todo, r)
		}
	}
	if len(todo) == 0 {
		foldedData, err := loadFoldedWords(cacheDir)
		if err != nil {
			return nil, err
		}
		return &Corpus{foldedData: foldedData}, nil
	}
	fmt.Fprintf(log, "graft: indexing the identifiers of %d public Go modules for the leak check (once per new module)\n", len(todo))
	found, err := scanDirs(todo)
	if err != nil {
		return nil, err
	}
	words, err := readLines(filepath.Join(cacheDir, corpusWordsFile))
	if err != nil {
		return nil, err
	}
	for _, w := range words {
		found[w] = true
	}
	merged := slices.Sorted(maps.Keys(found))
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return nil, fmt.Errorf("creating the leak index directory: %w", err)
	}
	// Words first: a crash between the writes leaves directories to read
	// again, never directories counted without their words.
	wordData := linesData(merged)
	if err := atomicfile.Write(filepath.Join(cacheDir, corpusWordsFile), wordData, 0o644); err != nil {
		return nil, fmt.Errorf("the leak index: %w", err)
	}
	foldedData := foldedWords(merged)
	if err := writeFoldedWords(cacheDir, wordData, foldedData); err != nil {
		return nil, err
	}
	for _, r := range todo {
		done = append(done, r.key)
	}
	if err := writeLines(filepath.Join(cacheDir, corpusDirsFile), done); err != nil {
		return nil, err
	}
	return &Corpus{words: merged, foldedData: foldedData}, nil
}

// loadFoldedWords reads the derived case-insensitive index. Its header binds
// the body to the exact source bytes used to build it and checks the body too.
func loadFoldedWords(cacheDir string) ([]byte, error) {
	path := filepath.Join(cacheDir, corpusFoldedFile)
	wordData, err := readFileOrEmpty(filepath.Join(cacheDir, corpusWordsFile))
	if err != nil {
		return nil, fmt.Errorf("reading the leak word index: %w", err)
	}
	sourceSum := sha256.Sum256(wordData)
	data, err := os.ReadFile(path)
	if err == nil {
		if folded, ok := validFoldedIndex(data, sourceSum); ok {
			return folded, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("reading the folded leak index: %w", err)
	}
	words, err := lines(wordData)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", filepath.Join(cacheDir, corpusWordsFile), err)
	}
	folded := foldedWords(words)
	if err := writeFoldedWords(cacheDir, wordData, folded); err != nil {
		return nil, err
	}
	return folded, nil
}

func validFoldedIndex(data []byte, sourceSum [sha256.Size]byte) ([]byte, bool) {
	const prefix = "sha256:"
	const separator = ":"
	headerEnd := len(prefix) + sha256.Size*2 + len(separator) + sha256.Size*2 + 1
	if len(data) < headerEnd || !bytes.HasPrefix(data, []byte(prefix)) || data[headerEnd-1] != '\n' {
		return nil, false
	}
	firstEnd := len(prefix) + sha256.Size*2
	if !bytes.Equal(data[len(prefix):firstEnd], fmt.Appendf(nil, "%x", sourceSum)) || !bytes.Equal(data[firstEnd:firstEnd+1], []byte(separator)) {
		return nil, false
	}
	body := data[headerEnd:]
	bodySum := sha256.Sum256(body)
	if !bytes.Equal(data[firstEnd+1:headerEnd-1], fmt.Appendf(nil, "%x", bodySum)) {
		return nil, false
	}
	return body, true
}

func foldedWords(words []string) []byte {
	folded := make([]string, 0, len(words))
	for _, word := range words {
		folded = append(folded, strings.ToLower(word))
	}
	slices.Sort(folded)
	folded = slices.Compact(folded)
	data := make([]byte, 0, len(folded)*10)
	for _, word := range folded {
		data = append(data, word...)
		data = append(data, '\n')
	}
	return data
}

func writeFoldedWords(cacheDir string, wordData, folded []byte) error {
	sourceSum := sha256.Sum256(wordData)
	bodySum := sha256.Sum256(folded)
	path := filepath.Join(cacheDir, corpusFoldedFile)
	data := fmt.Appendf(nil, "sha256:%x:%x\n", sourceSum, bodySum)
	data = append(data, folded...)
	if err := atomicfile.Write(path, data, 0o600); err != nil {
		return fmt.Errorf("writing the folded leak index: %w", err)
	}
	return nil
}

func readFileOrEmpty(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return []byte{}, nil
	}
	return data, err
}

func linesData(lines []string) []byte {
	var b bytes.Buffer
	for _, line := range lines {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.Bytes()
}

func containsLine(index []byte, want string) bool {
	start, end := 0, len(index)
	for start < end {
		mid := (start + end) / 2
		lineStart := bytes.LastIndexByte(index[:mid], '\n') + 1
		lineEndRel := bytes.IndexByte(index[mid:], '\n')
		lineEnd := len(index)
		if lineEndRel >= 0 {
			lineEnd = mid + lineEndRel
		}
		if compareLine(index[lineStart:lineEnd], want) < 0 {
			start = lineEnd + 1
		} else {
			end = lineStart
		}
	}
	if start >= len(index) {
		return false
	}
	lineEnd := bytes.IndexByte(index[start:], '\n')
	if lineEnd < 0 {
		lineEnd = len(index) - start
	}
	return compareLine(index[start:start+lineEnd], want) == 0
}

func (c *Corpus) containsFolded(word string) bool {
	return containsLine(c.foldedData, strings.ToLower(word))
}

func compareLine(line []byte, want string) int {
	for i := 0; i < len(line) && i < len(want); i++ {
		if line[i] < want[i] {
			return -1
		}
		if line[i] > want[i] {
			return 1
		}
	}
	switch {
	case len(line) < len(want):
		return -1
	case len(line) > len(want):
		return 1
	default:
		return 0
	}
}

// CorpusFingerprint describes the inputs LoadCorpus uses to decide which
// public module directories are indexed, without reading module contents.
func CorpusFingerprint(cacheDir string, exclude []string) (string, error) {
	roots, err := corpusRoots(exclude)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, path := range []string{filepath.Join(cacheDir, corpusDirsFile), filepath.Join(cacheDir, corpusWordsFile), filepath.Join(cacheDir, corpusFoldedFile)} {
		info, err := os.Stat(path)
		if err == nil {
			fmt.Fprintf(h, "%s\x00%d:%d:%d\x00", path, info.Size(), info.ModTime().UnixNano(), info.Mode())
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		} else {
			fmt.Fprintf(h, "%s\x00missing\x00", path)
		}
	}
	for _, root := range roots {
		info, err := os.Stat(root.path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return "", err
		}
		fmt.Fprintf(h, "%s\x00%d:%d:%d\x00", root.key, info.Size(), info.ModTime().UnixNano(), info.Mode())
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// corpusRoot is a directory of public Go code; key names it in the index.
type corpusRoot struct {
	key  string
	path string
}

// corpusRoots lists GOROOT/src and every module directory of the module
// cache, minus the excluded module paths.
func corpusRoots(exclude []string) ([]corpusRoot, error) {
	out, err := exec.Command("go", "env", "GOROOT", "GOMODCACHE").Output()
	if err != nil {
		return nil, fmt.Errorf("the leak check reads public Go code and needs the go command: go env: %w", err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 2 || lines[0] == "" || lines[1] == "" {
		return nil, fmt.Errorf("unexpected go env output %q", out)
	}
	goroot, modcache := strings.TrimSpace(lines[0]), strings.TrimSpace(lines[1])
	version, err := os.ReadFile(filepath.Join(goroot, "VERSION"))
	if err != nil {
		return nil, fmt.Errorf("reading the Go version: %w", err)
	}
	// The version keys GOROOT: a new Go release is read again.
	first, _, _ := strings.Cut(string(version), "\n")
	src := filepath.Join(goroot, "src")
	roots := []corpusRoot{{key: src + "@" + strings.TrimSpace(first), path: src}}
	if _, err := os.Stat(modcache); errors.Is(err, os.ErrNotExist) {
		return roots, nil // no module downloaded yet
	}
	err = filepath.WalkDir(modcache, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(modcache, path)
		if err != nil {
			return err
		}
		if rel == "cache" {
			return filepath.SkipDir
		}
		if !strings.Contains(d.Name(), "@") {
			return nil
		}
		module, _, _ := strings.Cut(unescapeModule(filepath.ToSlash(rel)), "@")
		for _, ex := range exclude {
			if strings.HasPrefix(module, ex) {
				return filepath.SkipDir
			}
		}
		roots = append(roots, corpusRoot{key: path, path: path})
		return filepath.SkipDir
	})
	if err != nil {
		return nil, fmt.Errorf("listing the module cache: %w", err)
	}
	return roots, nil
}

// unescapeModule undoes the module cache's case escaping: !x is X.
func unescapeModule(p string) string {
	var b strings.Builder
	upper := false
	for _, r := range p {
		switch {
		case r == '!':
			upper = true
		case upper:
			b.WriteString(strings.ToUpper(string(r)))
			upper = false
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// scanDirs collects the words of the Go files under the roots.
func scanDirs(roots []corpusRoot) (map[string]bool, error) {
	files := make(chan string)
	results := make(chan map[string]bool)
	var mu sync.Mutex
	var errs []error
	fail := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		errs = append(errs, err)
	}
	var wg sync.WaitGroup
	for range corpusWorkers {
		wg.Go(func() {
			own := map[string]bool{}
			for path := range files {
				data, err := readCorpusFile(path)
				if err != nil {
					if errors.Is(err, fs.ErrNotExist) {
						continue // a concurrently trimmed module version disappeared
					}
					fail(err)
					continue
				}
				addWords(own, data)
			}
			results <- own
		})
	}
	go func() {
		defer close(files)
		for _, r := range roots {
			err := filepath.WalkDir(r.path, func(path string, e fs.DirEntry, err error) error {
				if err != nil {
					if errors.Is(err, fs.ErrNotExist) {
						return nil // a concurrently trimmed module entry disappeared
					}
					return err
				}
				if e.Type().IsRegular() && strings.HasSuffix(path, ".go") {
					files <- path
				}
				return nil
			})
			if err != nil {
				fail(fmt.Errorf("reading %s: %w", r.path, err))
				return
			}
		}
	}()
	go func() {
		wg.Wait()
		close(results)
	}()
	all := map[string]bool{}
	for own := range results {
		for w := range own {
			all[w] = true
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return all, nil
}

func addWords(into map[string]bool, data []byte) {
	for _, word := range wordRe.FindAll(data, -1) {
		for part := range bytes.SplitSeq(word, []byte("_")) {
			if distinctive(string(part), corpusMinLen) {
				into[string(part)] = true
			}
		}
	}
}

func readLines(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return []string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the leak index: %w", err)
	}
	lines, err := lines(data)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	return lines, nil
}

func lines(data []byte) ([]string, error) {
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		if l := sc.Text(); l != "" {
			out = append(out, l)
		}
	}
	return out, sc.Err()
}

// writeLines replaces path atomically.
func writeLines(path string, lines []string) error {
	if err := atomicfile.Write(path, linesData(lines), 0o644); err != nil {
		return fmt.Errorf("the leak index: %w", err)
	}
	return nil
}
