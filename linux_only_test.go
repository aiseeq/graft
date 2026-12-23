package main

import (
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var foreignSource = regexp.MustCompile(`_(windows|darwin)[^/]*\.go$`)

// Graft runs on Linux only: a source for another system is code nobody runs.
func TestSourcesAreForLinuxOnly(t *testing.T) {
	seen := 0
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if path != "." && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(name, ".go") {
			seen++
		}
		if foreignSource.MatchString(name) {
			t.Errorf("%s: graft targets Linux only", path)
		}
		return nil
	})
	if err != nil || seen == 0 {
		t.Fatalf("read %d Go files: %v", seen, err)
	}
}
