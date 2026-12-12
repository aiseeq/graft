package leaks

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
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

func TestCollectSourcesRereadsRecentChangeTime(t *testing.T) {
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
	_, files, changed, err := collectSources([]string{root}, previous, started)
	if err != nil {
		t.Fatal(err)
	}
	if file := files[path]; !changed || file.Stamp != (fileStamp{}) || !slices.Equal(file.Declarations, []string{name}) {
		t.Fatalf("recent file reused or saved a trustworthy stamp: %+v", file)
	}
	_, aged, _, err := collectSources([]string{root}, files, started.Add(2*sourceStampWindow))
	if err != nil || aged[path].Stamp != stamp || !slices.Equal(aged[path].Declarations, []string{name}) {
		t.Fatalf("aged file was not revalidated: %+v, %v", aged[path], err)
	}
}
