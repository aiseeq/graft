package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestExecPassesAWrapperOnPath has a go first on PATH that hands its command to
// graft exec --heavy, and the real one after it. What graft and the program of
// remote_heavy ask go, and the command that comes back, go to the real one at
// once. The wrapper's own guard ends a chain that would go on without end.
func TestExecPassesAWrapperOnPath(t *testing.T) {
	const guard = 20
	const remote = "remote_heavy: {host: hosta, up: [sh, -c, 'true'], threads: 4, broken_exit: 75, run: [sh, -c, 'go env GOWORK >&2; go mod graph >&2; "
	for _, tc := range []struct {
		name, config string
		local        bool
		args         []string
		noReal       bool
		want         string   // the command as the real go gets it
		asked        []string // what else it is asked
	}{
		{name: "the command here", local: true, args: []string{"go", "test", "./..."}, want: "test -trimpath ./...", asked: []string{"env -json GOFLAGS GOROOT"}},
		{name: "a query", local: true, args: []string{"go", "env", "GOWORK"}, want: "env GOWORK"},
		{name: "on the host", config: remote + `PATH="$REAL" exec "$@"', run]}`, args: []string{"go", "test", "./..."}, want: "test ./...", asked: []string{"env GOWORK", "mod graph"}},
		{name: "back from the host", config: remote + `exit 75', run]}`, args: []string{"go", "test", "./..."}, want: "test -trimpath ./...", asked: []string{"env GOWORK", "mod graph", "env -json GOFLAGS GOROOT"}},
		{name: "no other go", local: true, args: []string{"go", "test", "./..."}, noReal: true},
		{name: "a script by its path", local: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := statsRepo(t, tc.config+"\n")
			dir := t.TempDir()
			wrapped, real, calls := filepath.Join(dir, "wrap", "go"), filepath.Join(dir, "real", "go"), filepath.Join(dir, "calls")
			script := "#!/bin/sh\necho \"wrapper $*\" >> '" + calls + "'\n[ \"$(grep -c wrapper '" + calls + "')\" -lt 20 ] || exit 9\nexec '" + graftBin + "' exec --heavy -- "
			command := "go"
			if tc.args == nil {
				command = wrapped
				tc.args = []string{wrapped}
			}
			writeProgram(t, wrapped, script+command+" \"$@\"\n")
			writeProgram(t, real, "#!/bin/sh\necho \"real $*\" >> '"+calls+"'\ncase \"$*\" in 'env -json'*) echo '{\"GOFLAGS\":\"\",\"GOROOT\":\"\"}';; test*) exit 3;; esac\n")
			system := "/usr/bin" + string(os.PathListSeparator) + "/bin"
			if tc.noReal {
				system = programsWithoutGo(t)
			} else {
				system = filepath.Dir(real) + string(os.PathListSeparator) + system
			}
			f.env = append(f.env, "PATH="+filepath.Dir(wrapped)+string(os.PathListSeparator)+system, "REAL="+system)
			argv := []string{"exec", "--heavy"}
			if tc.local {
				argv = append(argv, "--local")
			}
			out, code := f.graft("", append(append(argv, "--"), tc.args...)...)
			lines := strings.Split(strings.TrimSpace(readFile(t, calls)), "\n")
			var got []string
			wrappers := 0
			for _, line := range lines {
				if rest, ok := strings.CutPrefix(line, "real "); ok {
					got = append(got, rest)
				} else {
					wrappers++
				}
			}
			if wrappers >= guard {
				t.Errorf("the chain ended by the wrapper's own guard:\n%s", strings.Join(lines, "\n"))
			}
			if tc.want == "" {
				if code != 125 || !strings.Contains(out, "without end") || !strings.Contains(out, wrapped) || len(got) != 0 {
					t.Errorf("exit %d, want 125 and a line that names %s; real go got %q\n%s", code, wrapped, got, out)
				}
				return
			}
			wantCode := 0
			if strings.HasPrefix(tc.want, "test") {
				wantCode = 3
			}
			if ran := len(slices.DeleteFunc(slices.Clone(got), func(s string) bool { return s != tc.want })); ran != 1 || code != wantCode {
				t.Errorf("exit %d, want %d; go %s ran %d times, want once\n%s\n%s", code, wantCode, tc.want, ran, strings.Join(lines, "\n"), out)
			}
			for _, asked := range tc.asked {
				if !slices.Contains(got, asked) {
					t.Errorf("real go was not asked %q: %q", asked, got)
				}
			}
			// Each came through the wrapper once, but the command on the host.
			direct := 0
			if tc.name == "on the host" {
				direct = 1
			}
			if wrappers != len(got)-direct {
				t.Errorf("the wrapper was called %d times for %d commands:\n%s", wrappers, len(got), strings.Join(lines, "\n"))
			}
			if queued := strings.Count(out, "graft: exec: heavy, on "); queued > 1 {
				t.Errorf("%d commands were placed, want one:\n%s", queued, out)
			}
		})
	}
}

// TestExecInAStepIsAdmitted: a wrapper is told by what comes back, not by a
// graft exec inside another.
func TestExecInAStepIsAdmitted(t *testing.T) {
	f, _ := statsRepo(t, "tasks:\n  checks: {run: ["+yamlQuote(graftBin+" exec --heavy -- sh -c 'echo inner-ran'")+"]}\n")
	for _, argv := range [][]string{{"checks"}, {"exec", "--heavy", "--", graftBin, "exec", "--heavy", "--", "sh", "-c", "echo inner-ran"}} {
		out, code := f.graft("", argv...)
		if code != 0 || !strings.Contains(out, "inner-ran") || !strings.Contains(out, "graft: exec: heavy, admitted after") {
			t.Errorf("%q: exit %d, want the inner exec placed as any\n%s", argv, code, out)
		}
	}
}

func writeProgram(t *testing.T, path, script string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// programsWithoutGo is a directory of the system's programs a graft exec needs.
func programsWithoutGo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"sh", "git", "grep", "env"} {
		if err := os.Symlink(filepath.Join("/usr/bin", name), filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}
