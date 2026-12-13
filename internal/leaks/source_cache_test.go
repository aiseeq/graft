package leaks

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
)

func TestReadRuleInputsRebuildsCorruptSourceCache(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "names.go")
	cache := filepath.Join(t.TempDir(), "source-files")
	name := "ProjectA" + "SelectedRoute"
	write(t, source, "package projectA\nfunc "+name+"() {}\n")
	opts := Options{Sources: []string{root}, MinNameLength: 9}
	if _, err := ReadRuleInputs(opts, cache, "test-version"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(cache)
	if err != nil {
		t.Fatal(err)
	}
	corrupt := bytes.Replace(data, []byte(name), []byte("ProjectA"+"AlternateRoute"), 1)
	if bytes.Equal(data, corrupt) {
		t.Fatal("source cache did not store the declaration")
	}
	if err := os.WriteFile(cache, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	inputs, err := ReadRuleInputs(opts, cache, "test-version")
	if err != nil {
		t.Fatal(err)
	}
	rules, err := inputs.Rules()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rules.names[name]; !ok || rules.Names() != 1 {
		t.Fatal("corrupt source cache was not rebuilt")
	}
}

func TestCollectSourcesReadsOnlyChangedSourceFile(t *testing.T) {
	root := t.TempDir()
	paths := []string{filepath.Join(root, "a.go"), filepath.Join(root, "b.go"), filepath.Join(root, "c.go")}
	for i, path := range paths {
		write(t, path, "package private\nfunc ProjectAName"+string(rune('A'+i))+"() {}\n")
	}
	_, previous, _, err := collectSources([]string{root}, nil, time.Now().Add(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths[1], []byte("package private\nfunc ProjectAChangedName() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var reads int
	oldRead := readPrivateSource
	readPrivateSource = func(r io.Reader) ([]byte, error) {
		reads++
		return io.ReadAll(r)
	}
	t.Cleanup(func() { readPrivateSource = oldRead })
	_, _, changed, err := collectSources([]string{root}, previous, time.Now().Add(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if !changed || reads != 1 {
		t.Fatalf("one-file edit: changed=%v, source reads=%d, want 1", changed, reads)
	}
}

func TestLeakSourcesRereadRecentChangeTime(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "names.go")
	name := "ProjectA" + "SelectedRoute"
	write(t, path, "package projectA\nfunc "+name+"() {}\n")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	stamp := sourceStamp(info)
	if stamp == (fileStamp{}) {
		t.Skip("filesystem does not report a subsecond change time")
	}
	started := time.Unix(stamp.Changed.Unix())
	previous := map[string]sourceFile{path: {Stamp: stamp, Declarations: []string{"ProjectA" + "AlternateRoute"}}}
	for _, age := range []time.Duration{time.Second, 2 * time.Second} {
		_, files, changed, err := collectSources([]string{root}, previous, started.Add(age))
		if err != nil {
			t.Fatal(err)
		}
		if file := files[path]; !changed || file.Stamp != (fileStamp{}) || !slices.Equal(file.Declarations, []string{name}) {
			t.Fatalf("age %v: recent file reused or saved a trustworthy stamp: %+v", age, file)
		}
		_, aged, _, err := collectSources([]string{root}, files, started.Add(4*time.Second))
		if err != nil || aged[path].Stamp != stamp || !slices.Equal(aged[path].Declarations, []string{name}) {
			t.Fatalf("aged file was not revalidated: %+v, %v", aged[path], err)
		}
	}
}

func TestLeakSourcesRereadAgedFileWithSameSizeAndMtime(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "names.go")
	initial := "ProjectA" + "InitialRoute"
	updated := "ProjectA" + "UpdatedRoute"
	write(t, path, "package projectA\nfunc "+initial+"() {}\n")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	oldStamp := sourceStamp(before)
	if oldStamp == (fileStamp{}) {
		t.Skip("filesystem does not report a subsecond change time")
	}
	_, previous, _, err := collectSources([]string{root}, nil, time.Unix(oldStamp.Changed.Unix()).Add(4*time.Second))
	if err != nil || previous[path].Stamp != oldStamp {
		t.Fatalf("initial file did not have a reusable stamp: %+v, %v", previous[path], err)
	}

	write(t, path, "package projectA\nfunc "+updated+"() {}\n")
	var newStamp fileStamp
	for range 10 {
		if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
			t.Fatal(err)
		}
		after, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
			t.Fatal("the edit must preserve the inode, size and mtime")
		}
		newStamp = sourceStamp(after)
		if newStamp != (fileStamp{}) && newStamp.Changed != oldStamp.Changed {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if newStamp == (fileStamp{}) || newStamp.Changed == oldStamp.Changed {
		t.Fatal("edit did not produce a different, usable ctime")
	}
	_, files, changed, err := collectSources([]string{root}, previous, time.Unix(newStamp.Changed.Unix()).Add(4*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if file := files[path]; !changed || file.Stamp != newStamp || !slices.Equal(file.Declarations, []string{updated}) {
		t.Fatalf("aged edit did not replace the cached contribution: %+v", file)
	}
}

func TestLeakSourceFileRefusesReplacementAfterRead(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "names.go")
	write(t, path, "package projectA\nfunc InitialRoute() {}\n")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(root, "replacement.go")
	write(t, replacement, "package projectA\nfunc UpdatedRoute() {}\n")
	_, err = readSourceFile(path, before, sourceStamp(before), func(r io.Reader) ([]byte, error) {
		data, err := io.ReadAll(r)
		if err != nil {
			return nil, err
		}
		if err := os.Rename(replacement, path); err != nil {
			return nil, err
		}
		return data, nil
	})
	if !errors.Is(err, errSourceChanged) {
		t.Fatalf("file replaced after reading: got %v, want %v", err, errSourceChanged)
	}
}

type wholeSecondChangeTime struct{ fs.FileInfo }

func (i wholeSecondChangeTime) Sys() any {
	stat := *i.FileInfo.Sys().(*syscall.Stat_t)
	stat.Ctim.Nsec = 0
	return &stat
}

func TestLeakSourceStampRejectsWholeSecondChangeTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "names.go")
	write(t, path, "package projectA\n")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if stamp := sourceStamp(wholeSecondChangeTime{info}); stamp != (fileStamp{}) {
		t.Fatalf("a whole-second ctime yielded a reusable stamp: %+v", stamp)
	}
}
