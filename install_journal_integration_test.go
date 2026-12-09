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

// TestInstallReplacesACutShortSetOfItsFiles: a journal an install left cut
// short that holds the next install's files is taken over by it, whatever
// stopped it (here the new file of helper is gone after tool was renamed,
// which waits for a person to install again): the install writes its set
// whole and the journal goes. One naming none of its files that waits for
// a person is warned about, and the install goes on.
func TestInstallReplacesACutShortSetOfItsFiles(t *testing.T) {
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
	done := map[string]string{"name": "tool", "dest": tool, "new": fmt.Sprintf("%x", sha256.Sum256(readBytes(t, tool))), "old": "1:1 0"}
	helper := filepath.Join(dest, "helper")
	gone := map[string]string{"name": "helper", "dest": helper, "new": "0", "temp": filepath.Join(dest, ".graft-install-gone"), "temp_id": "1:2", "old": fmt.Sprintf("1:3 %x", sha256.Sum256(readBytes(t, helper)))}

	mine := journal("mine", done, gone)
	out := f.mustGraft("install-only")
	if !strings.Contains(out, "graft: an install of tool, helper was cut short; this install replaces it\n") {
		t.Errorf("install over a cut-short set of its file did not say it replaces it:\n%s", out)
	}
	if _, err := os.Stat(mine); !os.IsNotExist(err) {
		t.Errorf("the journal of the set replaced: %v; want it gone", err)
	}

	journal("others", blocked)
	out = f.mustGraft("install-only")
	if !strings.Contains(out, "graft: warning: the install set of x is broken: "+filepath.Join(other, "x")+" is not a file; move it away") {
		t.Errorf("install beside a broken set of other files did not warn:\n%s", out)
	}
}
