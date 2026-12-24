package leaks

import (
	"bytes"
	"crypto/sha256"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gofrs/flock"
)

func TestLoadFoldedWordsRebuildsUnreadableFile(t *testing.T) {
	dir := t.TempDir()
	wordData := []byte("AlphaName\nBetaName\n")
	if err := os.WriteFile(filepath.Join(dir, corpusWordsFile), wordData, 0o600); err != nil {
		t.Fatal(err)
	}
	oldRead := readFoldedFile
	readFoldedFile = func(path string) ([]byte, error) {
		if path == filepath.Join(dir, corpusFoldedFile) {
			return nil, os.ErrPermission
		}
		return oldRead(path)
	}
	t.Cleanup(func() { readFoldedFile = oldRead })
	got, err := loadFoldedWords(dir)
	if err != nil {
		t.Fatal(err)
	}
	if want := foldedWords([]string{"AlphaName", "BetaName"}); string(got) != string(want) {
		t.Fatalf("folded = %q, want %q", got, want)
	}
}

func TestMergeLinesTrimsCRFromCRLF(t *testing.T) {
	got, sorted := mergeLines([]byte("AlphaName\r\nBetaName\r\n"), []string{"GammaName"})
	if !sorted || string(got) != "AlphaName\nBetaName\nGammaName\n" {
		t.Fatalf("mergeLines = %q, sorted %v", got, sorted)
	}
}

func TestMergeLinesIgnoresLeadingEmptyLines(t *testing.T) {
	words, sorted := mergeLines([]byte("\nAlphaName\nBetaName\n"), []string{"GammaName"})
	if !sorted {
		t.Fatal("leading empty line marked the index unsorted")
	}
	if want := []byte("AlphaName\nBetaName\nGammaName\n"); string(words) != string(want) {
		t.Errorf("words = %q, want %q", words, want)
	}
}

func TestFuzzAddWordsBoundarySeed(t *testing.T) {
	data := []byte("zwordZ0name")
	got := map[string]bool{}
	addWords(got, data)
	if want := wordsByRegexp(data); !maps.Equal(got, want) {
		t.Fatalf("words = %v, want %v", got, want)
	}
}

func TestLoadCorpusLockLoserKeepsWordsAndDoesNotWrite(t *testing.T) {
	root := t.TempDir()
	goroot := filepath.Join(root, "go")
	modcache := filepath.Join(root, "mod")
	cache := filepath.Join(root, "cache")
	write(t, filepath.Join(goroot, "VERSION"), "go1.99\ntime x\n")
	write(t, filepath.Join(goroot, "src", "fmt", "print.go"), "package fmt\n")
	write(t, filepath.Join(modcache, "example.com", "projectA@v1.0.0", "module.go"), "package projectA\nfunc ModuleIdentifier() {}\n")
	t.Setenv("GOROOT", goroot)
	t.Setenv("GOMODCACHE", modcache)
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	lock := flock.New(filepath.Join(cache, corpusLockFile))
	if err := lock.Lock(); err != nil {
		t.Fatal(err)
	}
	corpus, err := LoadCorpus(cache, nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !has(corpus, "ModuleIdentifier") {
		t.Fatal("lock loser did not include the new module word")
	}
	for _, name := range []string{corpusDirsFile, corpusWordsFile, corpusFoldedFile} {
		if _, err := os.Stat(filepath.Join(cache, name)); !os.IsNotExist(err) {
			t.Errorf("lock loser wrote %s (stat error: %v)", name, err)
		}
	}
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadCorpus(cache, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{corpusDirsFile, corpusWordsFile, corpusFoldedFile} {
		if _, err := os.Stat(filepath.Join(cache, name)); err != nil {
			t.Errorf("lock winner did not write %s: %v", name, err)
		}
	}

	// The winner extends an index whose folded copy cannot be read, and the
	// header it writes names the words it wrote.
	write(t, filepath.Join(modcache, "example.com", "projectB@v1.0.0", "module.go"), "package projectB\nfunc LaterIdentifier() {}\n")
	oldRead := readFoldedFile
	readFoldedFile = func(string) ([]byte, error) { return nil, os.ErrPermission }
	t.Cleanup(func() { readFoldedFile = oldRead })
	var log bytes.Buffer
	corpus, err = LoadCorpus(cache, nil, &log)
	if err != nil {
		t.Fatal(err)
	}
	if want := "graft: warning: the folded leak index cannot be read and is built anew: permission denied\n"; !strings.Contains(log.String(), want) {
		t.Errorf("log %q, want %q", log.String(), want)
	}
	if !has(corpus, "ModuleIdentifier") || !has(corpus, "LaterIdentifier") {
		t.Error("the extended corpus lacks an old or a new word")
	}
	wordData, err := os.ReadFile(filepath.Join(cache, corpusWordsFile))
	if err != nil {
		t.Fatal(err)
	}
	folded, err := os.ReadFile(filepath.Join(cache, corpusFoldedFile))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := validFoldedIndex(folded, sha256.Sum256(wordData)); !ok {
		t.Error("the folded index is not bound to the words written with it")
	}

	// With nothing to index the lock is not needed.
	if err := lock.Lock(); err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	log.Reset()
	if _, err := LoadCorpus(cache, nil, &log); err != nil || log.Len() > 0 {
		t.Errorf("a full index behind the lock: %v, log %q", err, log.String())
	}
}
