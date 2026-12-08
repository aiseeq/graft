package leaks

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestGoModCacheT7CorpusScanToleratesTrimmedModule(t *testing.T) {
	root := t.TempDir()
	for i := range 8 {
		if err := os.WriteFile(filepath.Join(root, "file"+string(rune('a'+i))+".go"), []byte("package example\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	started, proceed := make(chan struct{}), make(chan struct{})
	oldRead := readCorpusFile
	readCorpusFile = func(path string) ([]byte, error) {
		select {
		case <-started:
		default:
			close(started)
		}
		<-proceed
		return os.ReadFile(path)
	}
	t.Cleanup(func() { readCorpusFile = oldRead })
	done := make(chan error, 1)
	go func() { _, err := scanDirs([]corpusRoot{{key: root, path: root}}); done <- err }()
	<-started
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	close(proceed)
	if err := <-done; err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}
