package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestExecRefusesACommandThatCallsItself has a wrapper first on PATH that hands
// its command to graft exec. Its own guard ends the chain a graft without the
// check would never end.
func TestExecRefusesACommandThatCallsItself(t *testing.T) {
	for _, tc := range []struct{ name, program string }{
		{"the command", "sometool"},
		{"what graft asks go", "go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := statsRepo(t, "")
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			script := "#!/bin/sh\necho \"$*\" >> " + yamlQuote(calls) + "\n[ \"$(wc -l < " + yamlQuote(calls) + ")\" -lt 12 ] || exit 9\nexec " + yamlQuote(graftBin) + " exec --heavy -- " + tc.program + " \"$@\"\n"
			if err := os.WriteFile(filepath.Join(dir, tc.program), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			f.env = append(f.env, "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			argv := []string{"exec", "--heavy", "--", tc.program, "a", "b"}
			if tc.program == "go" {
				argv = []string{"exec", "--heavy", "--", "go", "test", "./..."}
			}
			out, code := f.graft("", argv...)
			data, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("exit %d, calls:\n%s", code, data)
			if code != 125 {
				t.Errorf("exit %d, want 125\n%s", code, out)
			}
			if n := strings.Count(string(data), "\n"); n >= 12 {
				t.Errorf("the chain ended by the wrapper's own guard after %d calls", n)
			}
			if want := "already runs under this same graft exec"; !strings.Contains(out, want) || !strings.Contains(out, filepath.Join(dir, tc.program)) {
				t.Errorf("output lacks %q or the path of the wrapper:\n%s", want, out)
			}
		})
	}
}
