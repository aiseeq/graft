package tasks

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
)

// Keep the two directories distinct even on a machine without mount
// namespaces. Copy only the listed files. The scripts use their arguments
// or their own directory, so their bytes (and hashes) stay unchanged.
func outsideAttempt(t *testing.T, mounted bool) (*pcFirst, string) {
	t.Helper()
	p := newPCFirst(t)
	t.Setenv(pcTreesEnv, "")
	t.Setenv("WHERE", "here")
	// Go may put t.TempDir under a separate, shared build directory.
	t.Setenv("CLAUDE_CODE_TMPDIR", os.Getenv("GOTMPDIR"))
	dir, host := t.TempDir(), t.TempDir()
	script := `set -eu
src='` + dir + `'
dst='` + host + `'
export WHERE=there TMPDIR="$dst"
echo there >> '` + p.calls + `'
args=()
while IFS= read -r f; do
 case "$f" in
 "$src"/*)
  target="$dst${f#"$src"}"
  mkdir -p "$(dirname "$target")"
  cp "$f" "$target"
  args+=(--ro-bind "$target" "$f")
  ;;
 esac
done < "$WORKER_PC_TREES"
`
	if mounted {
		if err := exec.Command("bwrap", "--bind", "/", "/", "--", "true").Run(); err != nil { //nolint:tautological-assertion // bwrap is part of the environment, which may forbid user namespaces
			t.Skipf("read-only bind mounts need bwrap and user namespaces: %v", err)
		}
		script += `exec bwrap --bind / / --dev /dev --tmpfs "$src" "${args[@]}" -- "$@"`
	} else {
		script += `exec "${@//"$src"/"$dst"}"`
	}
	writeTestFile(t, p.run, "shift 3\nexec bash '"+p.run+".bash' \"$@\"\n")
	writeTestFile(t, p.run+".bash", script)
	writeTestFile(t, p.root+"/a.txt", "ok\n")
	return p, dir
}

func outsideResult(t *testing.T, p *pcFirst, argv []string, local bool, want string, code int) string {
	t.Helper()
	var out, log bytes.Buffer
	r := p.runner(&config.Config{}, &out, &log)
	err := r.Exec(t.Context(), p.root, argv, true, false)
	got := 0
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatalf("%v\n%s", err, &log)
		}
		got = exit.ExitCode()
	}
	admissions := 0
	if local {
		admissions++
	}
	if got != code || out.String() != want || p.admitted != admissions || p.sent(t) == "" {
		t.Fatalf("%q: host %q, local admissions %d, stdout %q, exit %d (%v)\n%s", argv, p.sent(t), p.admitted, &out, got, err, &log)
	}
	return log.String()
}

func TestOutsideNeighbourWriteRunsHere(t *testing.T) {
	const py = "import os, sys, pathlib, shutil, subprocess\nf=sys.argv[1]\nprint(os.environ['WHERE'])\nprint(open(sys.argv[1]).read().strip())\nout=f+'.log'\n"
	const js = "const fs=require('fs'), f=process.argv[2]; console.log(process.env.WHERE); console.log(fs.readFileSync(process.argv[2],'utf8').trim()); "
	const sh = "echo $WHERE; cat \"$1\"; "
	for name, tc := range map[string]struct{ tool, code, result string }{
		"copy":       {"bash", sh + `cp a.txt "${1%.txt}.log"`, "in.log"},
		"tee":        {"bash", `echo $WHERE; o="${1%.txt}.log"; cat "$1" | tee "$o"`, "in.log"},
		"directory":  {"bash", sh + `d=${1%/*}; echo ok > "$d/r"`, "r"},
		"parent":     {"bash", sh + `d=${1%/*}; echo ok > "$d/../r"`, "../r"},
		"inline":     {"bash", `echo $WHERE; F=INPUT; cat "$F"; echo ok > "${F%in.txt}o"`, "o"},
		"join":       {"python3", py + "open(os.path.join(os.path.dirname(sys.argv[1]),'res.json'),'w').write('ok')", "res.json"},
		"mode":       {"python3", py + "open(out, mode='w').close()", "in.txt.log"},
		"suffix":     {"python3", py + "pathlib.Path(f).with_suffix('.log').write_text('ok')", "in.log"},
		"shutil":     {"python3", py + "shutil.copy(f,out)", "in.txt.log"},
		"system":     {"python3", py + "os.system('cp a.txt '+out)", "in.txt.log"},
		"subprocess": {"python3", py + "subprocess.run(['cp', f, out])", "in.txt.log"},
		"touch":      {"python3", py + "pathlib.Path(out).touch()", "in.txt.log"},
		"openSync":   {"node", js + "fs.openSync(process.argv[2]+'.o','w')", "in.txt.o"},
		"cpSync":     {"node", js + "fs.cpSync(f,f+'.o')", "in.txt.o"},
		"execSync":   {"node", js + "require('child_process').execSync('cp a.txt '+f+'.o')", "in.txt.o"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := exec.LookPath(tc.tool); err != nil {
				t.Skip(err)
			}
			p, d := outsideAttempt(t, false)
			dir := d + "/job/files"
			input := dir + "/in.txt"
			writeTestFile(t, input, "ok\n")
			script := dir + "/run" + map[string]string{"bash": ".sh", "python3": ".py", "node": ".js"}[tc.tool]
			writeTestFile(t, script, tc.code)
			argv := []string{tc.tool, script, input}
			if name == "inline" {
				argv = []string{"bash", "-c", strings.ReplaceAll(tc.code, "INPUT", input)}
			}
			log := outsideResult(t, p, argv, true, "here\nok\n", 0)
			if _, err := os.Stat(filepath.Join(dir, tc.result)); err != nil || !strings.Contains(log, filepath.Base(tc.result)) {
				t.Fatalf("missing result or reason: %v\n%s", err, log)
			}
		})
	}
}

func TestOutsideHostFailureRunsHere(t *testing.T) {
	for name, cmd := range map[string]string{
		"sed":       "sed -Ei s/a/z/ FILE",
		"sort":      "sort -uo FILE FILE",
		"long sort": "sort --outp=FILE FILE",
		"perl":      "cat FILE >/dev/null; perl -pi -e 's/a/z/' FILE",
		"dd":        "cat FILE >/dev/null; echo z | dd of=FILE",
		"awk":       `cat FILE >/dev/null; awk 'BEGIN {print "z" > "FILE"}'`,
		"python":    `cat FILE >/dev/null; python3 -c "open('FILE','w').write('z')"`,
	} {
		t.Run(name, func(t *testing.T) {
			p, d := outsideAttempt(t, true)
			file := d + "/data"
			writeTestFile(t, file, "b\na\na\n")
			argv := []string{"bash", "-c", "echo $WHERE; " + strings.ReplaceAll(cmd, "FILE", file)}
			log := outsideResult(t, p, argv, true, "here\n", 0)
			if !strings.Contains(log, "failed with read-only inputs") && !strings.Contains(log, "changed a path near") {
				t.Errorf("no result from the host check: %s", log)
			}
			if b, err := os.ReadFile(file); err != nil || string(b) == "b\na\na\n" {
				t.Errorf("input unchanged: %q, %v", b, err)
			}
		})
	}
	for name, tc := range map[string]struct{ tool, file, code string }{
		"import": {"python3", "read.py", "import helper; print(helper.X)"},
		"from":   {"python3", "read.py", "from helper import X; print(X)"},
		"path":   {"python3", "read.py", "import sys, os; print(open(os.path.join(sys.path[0],'data')).read().strip())"},
		"ruby":   {"ruby", "read.rb", "puts File.read(File.join(__dir__, 'data'))"},
		"make":   {"make", "Makefile", "all:\n\t@cat $(dir $(lastword $(MAKEFILE_LIST)))data\n"},
		"temp":   {"bash", "read.sh", `cd "$TMPDIR/work" || exit 2; echo ok`},
		"dotdot": {"cat", "sub/../data", "ok\n"},
		"status": {"bash", "read.sh", `echo $WHERE; if [ "$WHERE" = there ]; then echo discarded >&2; exit 8; fi; exit 7`},
		"flags":  {"bash", "run.sh", `cat "$1" >/dev/null; export GOFLAGS=-overlay="$1"; go vet ./... && echo ok`},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := exec.LookPath(tc.tool); err != nil {
				t.Skip(err)
			}
			p, d := outsideAttempt(t, false)
			writeTestFile(t, d+"/data", "ok\n")
			writeTestFile(t, d+"/sub/f", "")
			writeTestFile(t, d+"/helper.py", "X='ok'")
			writeTestFile(t, d+"/"+tc.file, tc.code)
			writeTestFile(t, d+"/work/file", "")
			if name == "temp" {
				t.Setenv("TMPDIR", d)
			}
			argv := []string{tc.tool, d + "/" + tc.file}
			if name == "make" {
				argv = []string{"make", "-f", d + "/Makefile"}
			}
			if name == "flags" {
				writeTestFile(t, d+"/o.json", `{"Replace":{"src.go":"`+d+`/q.go"}}`)
				writeTestFile(t, d+"/q.go", "package example")
				bin := t.TempDir()
				writeTestFile(t, bin+"/go", "#!/bin/sh\no=${GOFLAGS#-overlay=}\ntest -f \"${o%/*}/q.go\"\n")
				t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
				argv = append(argv, d+"/o.json")
			}
			if name == "status" {
				if log := outsideResult(t, p, argv, true, "here\n", 7); strings.Contains(log, "discarded") {
					t.Error(log)
				}
			} else {
				if log := outsideResult(t, p, argv, true, "ok\n", 0); !strings.Contains(log, "failed with read-only inputs") {
					t.Error(log)
				}
			}
		})
	}
}

// Every file of an overlay goes along, so go's failure on the host is the
// step's result. Any other reader may have missed a neighbour there.
func TestOutsideOverlayFailure(t *testing.T) {
	const goTest = `go test -overlay DIR/o.json .`
	for name, tc := range map[string]struct {
		argv  []string
		local bool
	}{
		"go":              {strings.Fields(goTest), false},
		"shell":           {[]string{"bash", "-c", goTest}, false},
		"another reader":  {[]string{"bash", "-c", `cat DIR/o.json >/dev/null; ` + goTest}, true},
		"outside script":  {[]string{"bash", "DIR/run.sh"}, true},
		"neighbour write": {[]string{"bash", "-c", `f=DIR/o.json; go test -overlay "$f" . ; c=$?; echo x > "${f%o.json}log"; exit $c`}, true},
	} {
		t.Run(name, func(t *testing.T) {
			p, dir := outsideAttempt(t, false)
			d := dir + "/job"
			bin := t.TempDir()
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			writeTestFile(t, bin+"/go", "#!/bin/sh\necho $WHERE\nexit 1\n")
			writeTestFile(t, d+"/o.json", `{"Replace":{"src.go":"`+d+`/new.go"}}`)
			writeTestFile(t, d+"/new.go", "package example")
			writeTestFile(t, d+"/run.sh", strings.ReplaceAll(goTest, "DIR", d))
			var argv []string
			for _, word := range tc.argv {
				argv = append(argv, strings.ReplaceAll(word, "DIR", d))
			}
			want := "there\n"
			if tc.local {
				want = "here\n"
			}
			outsideResult(t, p, argv, tc.local, want, 1)
		})
	}
}

func TestOutsideStillGoes(t *testing.T) {
	for name, argv := range map[string][]string{
		"overlay": {"bash", "-c", `d=$(mktemp -d); trap 'rm -f "$d/o.json"; rmdir "$d"' EXIT; echo '{}' > "$d/o.json"; go vet -overlay "$d/o.json" .`},
		"require": {"node", "tools/r.js"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			t.Setenv(pcTreesEnv, "")
			bin := t.TempDir()
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			writeTestFile(t, bin+"/go", "#!/bin/sh\ntest -f \"$3\" && echo ok\n")
			writeTestFile(t, p.root+"/tools/r.js", "require('../lib/x.js')")
			writeTestFile(t, p.root+"/lib/x.js", "console.log('ok')")
			if _, err := exec.LookPath(argv[0]); err != nil {
				t.Skip(err)
			}
			outsideResult(t, p, argv, false, "ok\n", 0)
		})
	}
}

// An installed glint may be an executable script named by absolute path.
// It and the user configuration must not be overlapping mounts.
func TestOutsideGlintScript(t *testing.T) {
	p := newPCFirst(t)
	t.Setenv(pcTreesEnv, "")
	dir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "glint")
	tool := dir + "/glint"
	writeTestFile(t, tool, "#!/bin/sh\ntrue\n")
	writeTestFile(t, dir+"/config.yaml", "{}\n")
	r := p.runner(&config.Config{}, os.Stdout, os.Stderr)
	r.remoteHeavy = &config.RemoteHeavy{Host: "hostA"}
	r.hostCopies = map[string]hostCopyCheck{"hostA\x00" + tool: {ok: true}}
	if why := r.hostStepHere(config.Step{Argv: []string{tool, "check"}}, p.root, nil, &config.Task{}); !strings.Contains(why, "overlap") {
		t.Errorf("want overlap with glint config directory, got %q", why)
	}
}

func TestOutsideHostSnapshot(t *testing.T) {
	for name, tc := range map[string]struct{ cmd, verdict string }{
		"unchanged":           {"touch data; echo old > old; touch scratch/file", "ok"},
		"restored":            {"echo new > old; echo old > old", "ok"},
		"changed":             {"echo new > old; touch -r data old", "old"},
		"deleted":             {"rm old", "old"},
		"mode":                {"chmod 600 old", "old"},
		"directory":           {"mkdir -p .sub/nested; echo hi > .sub/nested/file", ".sub"},
		"symlink":             {"ln -s missing link", "link"},
		"parent file":         {"echo new > ../other", "other"},
		"parent subdirectory": {"echo new > ../sibling/x", "ok"},
		"hidden parent entry": {"touch ../.ignore", "ok"},
		"failure with write":  {"echo new > old; exit 7", "old"},
		"traversal limit":     {"truncate -s 300M huge", "256 MiB"},
		"failed check":        {"cd ..; mv files moved", "could not check"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			dir := root + "/parent/files"
			writeTestFile(t, dir+"/data", "x")
			writeTestFile(t, dir+"/old", "old\n")
			writeTestFile(t, dir+"/scratch/own", "x")
			writeTestFile(t, dir+"/../sibling/file", "ok")
			cmd := exec.Command("sh", "-c", outsideHostCheck, "graft-outside-check", root, os.TempDir(), os.Getenv("GOTMPDIR"), "yes", "1", dir+"/data", "sh", "-c", tc.cmd)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GRAFT_OUTSIDE_SCRATCH="+dir+"/scratch")
			out, err := cmd.CombinedOutput()
			if !strings.HasPrefix(string(out), "\x1egraft-host-outside:") || !strings.Contains(string(out), tc.verdict) || tc.verdict == "ok" && err != nil {
				t.Fatalf("%v: %q", err, out)
			}
		})
	}
}

func TestOutsideNoRetry(t *testing.T) {
	for name, code := range map[string]string{"signal": "kill -TERM $$", "interrupt": "exit 130"} {
		t.Run(name, func(t *testing.T) {
			p, d := outsideAttempt(t, false)
			writeTestFile(t, d+"/run.sh", "echo $WHERE; "+code)
			want := 143
			if name == "interrupt" {
				want = 130
			}
			outsideResult(t, p, []string{"bash", d + "/run.sh"}, false, "there\n", want)
		})
	}
	p := newPCFirst(t)
	outsideResult(t, p, []string{"bash", "-c", "echo normal; exit 8"}, false, "normal\n", 8)
}

func TestOutsideHostVerdict(t *testing.T) {
	for _, name := range []string{"missing", "truncated", "cancelled", "broken", "busy", "unknown status"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cmd := exec.Command("true")
			if err := cmd.Run(); err != nil {
				t.Fatal(err)
			}
			var dst bytes.Buffer
			w := &hostWrites{outside: ctx, dst: &dst}
			r := &Runner{hostLists: map[*exec.Cmd]*hostWrites{cmd: w}}
			switch name {
			case "cancelled":
				cancel()
			case "broken":
				r.remoteBrokenReason = "transport"
			case "busy":
				r.remoteBusyReason = "queue"
			case "unknown status":
				r.remoteStatusBlocksFallback = true
			case "truncated":
				if _, err := w.Write([]byte("\x1egraft-host-outside:ok")); err != nil {
					t.Fatal(err)
				}
				if err := w.flush(); err != nil {
					t.Fatal(err)
				}
			}
			err := r.noteHostWrites(cmd, "step", &config.Task{}, nil)
			if errors.Is(err, errHostWrote) != (name == "missing" || name == "truncated") {
				t.Errorf("unexpected retry decision: %v", err)
			}
		})
	}
}
