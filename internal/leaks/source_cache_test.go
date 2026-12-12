package leaks

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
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
