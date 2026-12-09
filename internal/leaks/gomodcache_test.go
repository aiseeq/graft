package leaks

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// TestGoModCacheT7CorpusScanToleratesTrimmedModule removes a module version
// while the corpus scan reads it: the files listed before the removal and the
// subdirectory not yet listed are both gone, the scan succeeds, and the words
// of the version that stays are in the corpus.
func TestGoModCacheT7CorpusScanToleratesTrimmedModule(t *testing.T) {
	base := t.TempDir()
	trimmed := filepath.Join(base, "example.com", "m@v1.0.0")
	kept := filepath.Join(base, "example.com", "k@v1.0.0")
	if err := os.MkdirAll(filepath.Join(trimmed, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(kept, 0o755); err != nil {
		t.Fatal(err)
	}
	// More files than workers sort before "sub": the walk cannot reach the
	// subdirectory before the version is removed.
	for i := range 2 * corpusWorkers {
		if err := os.WriteFile(filepath.Join(trimmed, "file"+string(rune('a'+i))+".go"), []byte("package m\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(trimmed, "sub", "s.go"), []byte("package sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kept, "k.go"), []byte("package k\n\nvar keptWord = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	started, proceed := make(chan struct{}), make(chan struct{})
	var startOnce sync.Once
	oldRead := readCorpusFile
	readCorpusFile = func(path string) ([]byte, error) {
		if filepath.Dir(path) == trimmed {
			// Several workers reach the trimmed version at once.
			startOnce.Do(func() { close(started) })
			<-proceed
		}
		return os.ReadFile(path)
	}
	t.Cleanup(func() { readCorpusFile = oldRead })
	type scanResult struct {
		words map[string]bool
		err   error
	}
	done := make(chan scanResult, 1)
	go func() {
		words, err := scanDirs([]corpusRoot{{key: trimmed, path: trimmed}, {key: kept, path: kept}})
		done <- scanResult{words, err}
	}()
	<-started
	if err := os.RemoveAll(trimmed); err != nil {
		t.Fatal(err)
	}
	close(proceed)
	got := <-done
	if got.err != nil {
		t.Fatalf("corpus scan failed on a module version removed while it ran: %v", got.err)
	}
	if !got.words["keptWord"] {
		t.Fatal("the words of the version that stays are missing from the corpus")
	}
}
