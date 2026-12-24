package gittest

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Template is a directory, a git repository as a rule, that the tests of a
// package make once with git and copy after that: a copy starts no process.
type Template struct {
	mu    sync.Mutex
	made  bool
	files []templateFile
}

type templateFile struct {
	path string
	mode fs.FileMode
	data []byte
}

// Copy writes the template into dst, which it makes. The first Copy has build
// make it, in a directory whose path nothing in it may keep.
func (tp *Template) Copy(t testing.TB, dst string, build func(dir string)) {
	t.Helper()
	tp.mu.Lock()
	defer tp.mu.Unlock()
	if !tp.made {
		dir := t.TempDir()
		build(dir)
		if err := tp.read(dir); err != nil {
			t.Fatalf("read the repository template: %v", err)
		}
		tp.made = true
	}
	for _, f := range tp.files {
		path := filepath.Join(dst, f.path)
		var err error
		if f.mode.IsDir() {
			err = os.MkdirAll(path, 0o755)
		} else {
			err = os.WriteFile(path, f.data, f.mode.Perm())
		}
		if err != nil {
			t.Fatalf("copy the repository template: %v", err)
		}
	}
}

func (tp *Template) read(dir string) error {
	tp.files = nil
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		// The hooks git puts into a new repository are all samples.
		if filepath.Ext(rel) == ".sample" {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		f := templateFile{path: rel, mode: info.Mode()}
		if !d.IsDir() {
			if f.data, err = os.ReadFile(path); err != nil {
				return err
			}
		}
		tp.files = append(tp.files, f)
		return nil
	})
}

// Templates are the templates of a fixture with parameters, by key.
type Templates struct {
	mu    sync.Mutex
	byKey map[string]*Template
}

// Copy is Template.Copy of the template of key.
func (ts *Templates) Copy(t testing.TB, key, dst string, build func(dir string)) {
	t.Helper()
	ts.template(key).Copy(t, dst, build)
}

func (ts *Templates) template(key string) *Template {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	tp := ts.byKey[key]
	if tp == nil {
		if ts.byKey == nil {
			ts.byKey = map[string]*Template{}
		}
		tp = &Template{}
		ts.byKey[key] = tp
	}
	return tp
}

var initTemplates Templates

// Init is git init -q args in dir, which it makes, copied from the first
// repository of the process made with the same args.
func Init(t testing.TB, dir string, args ...string) {
	t.Helper()
	initTemplates.Copy(t, strings.Join(args, " "), dir, func(made string) {
		Run(t, made, append([]string{"init", "-q"}, args...)...)
	})
}
