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
	t.Parallel()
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := statsRepo(t, tc.config+"\n")
			dir := t.TempDir()
			wrapped, real, calls := filepath.Join(dir, "wrap", "go"), filepath.Join(dir, "real", "go"), filepath.Join(dir, "calls")
			script := "#!/bin/sh\necho \"wrapper $*\" >> '" + calls + "'\n[ \"$(grep -c wrapper '" + calls + "')\" -lt 20 ] || exit 9\nexec '" + graftBin + "' exec --heavy -- "
			writeProgram(t, wrapped, script+"go \"$@\"\n")
			writeProgram(t, real, "#!/bin/sh\necho \"real $*\" >> '"+calls+"'\ncase \"$*\" in 'env -json'*) echo '{\"GOFLAGS\":\"\",\"GOROOT\":\"\"}';; test*) exit 3;; esac\n")
			system := "/usr/bin" + string(os.PathListSeparator) + "/bin"
			if tc.noReal {
				system = programsWithoutGo(t)
			} else {
				system = filepath.Dir(real) + string(os.PathListSeparator) + system
			}
			// No GOROOT: a graft that runs these tests gives them one, and with
			// it go is asked for GOFLAGS alone.
			f.env = append(f.env, "PATH="+filepath.Dir(wrapped)+string(os.PathListSeparator)+system, "REAL="+system, "GOROOT=")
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

// TestExecWrapperForms has wrappers that change the command, PATH or the way
// to the real program, and programs that are no wrappers but come to graft exec
// again. $1 of the wrapper's body is go's own word; $GRAFT is graft.
func TestExecWrapperForms(t *testing.T) {
	t.Parallel()
	const remote = "remote_heavy: {host: hosta, up: [sh, -c, 'true'], threads: 4, broken_exit: 75, run: [sh, -c, '"
	heavyTest := []string{"--heavy", "--local", "--", "go", "test", "./..."}
	for _, tc := range []struct {
		name, body, config string
		args               []string
		real, second       string // the script of each go on PATH; "binary" makes a program that is none
		code               int
		want, not          string // in the output with the calls
	}{
		{name: "it adds a flag", body: `case $1 in test) shift; exec "$GRAFT" exec --heavy -- go test -p=2 "$@";; esac; exec "$GRAFT" exec --heavy -- go "$@"`, args: heavyTest, code: 125, want: "without end; let it"},
		{name: "it names nice", body: `exec "$GRAFT" exec --heavy -- nice go "$@"`, args: heavyTest, code: 125, want: "WRAPPER hands commands back"},
		{name: "it leaves PATH", body: `PATH=${PATH#*:} exec "$GRAFT" exec --heavy -- go "$@"`, args: heavyTest, code: 3, want: "real test", not: "second "},
		{name: "it leaves PATH, the only other go", body: `PATH=${PATH#*:} exec "$GRAFT" exec --heavy -- go "$@"`, args: heavyTest, second: "none", code: 3, want: "real test"},
		{name: "it names the real go", body: `exec "$GRAFT" exec --heavy -- "$REAL" "$@"`, args: heavyTest, code: 3, want: "real test -trimpath ./..."},
		{name: "two of them", body: `exec "$GRAFT" exec --heavy -- go "$@"`, args: heavyTest, real: `exec "$GRAFT" exec --heavy -- go "$@"`, code: 0, want: "second test -trimpath ./..."},
		{name: "light all the way", body: `exec "$GRAFT" exec -- go "$@"`, args: []string{"--", "go", "version"}, code: 0, want: "real version", not: "second "},
		{name: "a wrapper on the host", body: `exec "$GRAFT" exec --heavy -- go "$@"`, config: remote + `exec "$@"', run]}`, args: []string{"--heavy", "--", "go", "test", "./..."}, code: 3, want: "real test"},
		{name: "the program of remote_heavy asks through graft exec", body: "none", config: remote + `"$GRAFT" exec -- go env GOWORK >&2; echo "asked $?" >&2; exec "$@"', run]}`, args: []string{"--heavy", "--", "go", "test", "./..."}, real: "binary", want: "asked 0", not: "second "},
		{name: "a script that asks for admission itself", body: "none", args: []string{"--", "check.sh"}, code: 0, want: "check-ran"},
		{name: "light under heavy", body: `exec "$GRAFT" exec -- go "$@"`, args: []string{"--heavy", "--", "go", "version"}, code: 0, want: "real version", not: "second "},
		{name: "the host starts afresh", body: "none", config: remote + `exec "$@"', run]}`, args: []string{"--heavy", "--", "sh", "-c", "echo chain=[$GRAFT_EXEC_CHAIN]"}, code: 0, want: "chain=[]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, _ := statsRepo(t, tc.config+"\n")
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			if err := os.WriteFile(calls, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			answers := `case "$*" in 'env -json'*) echo '{"GOFLAGS":"","GOROOT":""}';; test*) exit 3;; esac`
			paths := make([]string, 0, 4)
			for _, p := range [][2]string{{"wrap", tc.body}, {"real", tc.real}, {"second", tc.second}} {
				path, body := filepath.Join(dir, p[0], "go"), p[1]
				switch {
				case body == "none":
					continue
				case body == "binary":
					copyProgram(t, "/usr/bin/true", path)
				case body == "" && p[0] == "second":
					body = strings.Replace(answers, "exit 3", "exit 0", 1)
				case body == "":
					body = answers
				}
				if body != "binary" {
					writeProgram(t, path, "#!/bin/sh\necho \""+p[0]+" $*\" >> '"+calls+"'\n[ \"$(wc -l < '"+calls+"')\" -lt 60 ] || { echo GUARD >> '"+calls+"'; exit 9; }\n"+body+"\n")
				}
				paths = append(paths, filepath.Dir(path))
			}
			writeProgram(t, filepath.Join(dir, "real", "check.sh"), "#!/bin/sh\n[ -n \"$GRAFT_THREADS\" ] || exec \"$GRAFT\" exec --heavy -- check.sh\necho check-ran\n")
			paths = append(paths, programsWithoutGo(t))
			f.env = append(f.env, "PATH="+strings.Join(paths, string(os.PathListSeparator)), "GRAFT="+graftBin, "REAL="+filepath.Join(dir, "real", "go"))
			out, code := f.graft("", append([]string{"exec"}, tc.args...)...)
			out += readFile(t, calls)
			want := strings.ReplaceAll(tc.want, "WRAPPER", filepath.Join(dir, "wrap", "go"))
			if code != tc.code || !strings.Contains(out, want) || tc.not != "" && strings.Contains(out, tc.not) || strings.Contains(out, "GUARD") {
				t.Errorf("exit %d, want %d and %q without %q\n%s", code, tc.code, want, tc.not, out)
			}
		})
	}
}

func copyProgram(t *testing.T, from, to string) {
	t.Helper()
	data, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	writeProgram(t, to, string(data))
}

// TestExecInAStepIsAdmitted: a wrapper is told by what comes back, not by a
// graft exec inside another.
func TestExecInAStepIsAdmitted(t *testing.T) {
	t.Parallel()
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
	for _, name := range []string{"sh", "git", "grep", "env", "nice", "wc", "cat"} {
		if err := os.Symlink(filepath.Join("/usr/bin", name), filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}
