package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestInstallRefusesOverABrokenSetOfItsFiles: a journal an install left cut
// short that cannot be finished stops the next install that writes one of
// its files, naming the file in the way; one naming none of them is warned
// about and the install goes on.
func TestInstallRefusesOverABrokenSetOfItsFiles(t *testing.T) {
	cache := t.TempDir()
	dest := filepath.Join(t.TempDir(), "bin")
	f := setRepo(t, dest)
	f.env = append(f.env, "XDG_CACHE_HOME="+cache)
	f.mustGraft("build")
	f.mustGraft("install-only")
	tool := filepath.Join(dest, "tool")
	// other/x is a directory where a set's file was to go.
	other := filepath.Join(t.TempDir(), "other")
	if err := os.MkdirAll(filepath.Join(other, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	deploys := filepath.Join(cache, "graft", "deploys")
	journal := func(id string, files ...map[string]string) string {
		t.Helper()
		data, err := json.Marshal(map[string]any{"id": id, "dir": filepath.Dir(files[0]["dest"]), "files": files})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(deploys, "swap."+id+".json")
		writeFile(t, path, string(data))
		return path
	}
	blocked := map[string]string{"name": "x", "dest": filepath.Join(other, "x"), "new": "0", "temp": filepath.Join(other, ".graft-install-gone"), "temp_id": "1:1", "old": "none -"}
	done := map[string]string{"name": "tool", "dest": tool, "new": fmt.Sprintf("%x", sha256.Sum256(readBytes(t, tool)))}

	mine := journal("mine", done, blocked)
	out, code := f.graft("", "install-only")
	if code == 0 || !strings.Contains(out, "install: the install set of tool, x is broken: "+filepath.Join(other, "x")+" is not a file; fix it and install again") {
		t.Fatalf("install over a broken set of its file: exit %d\n%s", code, out)
	}
	if _, err := os.Stat(mine); err != nil {
		t.Fatalf("the journal of the broken set: %v; want it kept", err)
	}
	removeIfThere(t, mine)

	journal("others", map[string]string{"name": "y", "dest": filepath.Join(other, "y"), "new": "0"}, blocked)
	out = f.mustGraft("install-only")
	if !strings.Contains(out, "graft: warning: the install set of y, x is broken: ") {
		t.Errorf("install beside a broken set of other files did not warn:\n%s", out)
	}
}
