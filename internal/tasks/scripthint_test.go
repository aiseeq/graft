package tasks

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

// A linked parent keeps the script itself here even when its text can go.
func linkedScripts(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "scripts")
	writeTestLink(t, t.TempDir(), dir)
	return dir
}

const hintWords = "given as text, the script goes to hostA"

// hintLines places argv as a heavy exec and returns what graft says of it: the
// line of its place, and the command of the hint, "" when there is none.
func hintLines(t *testing.T, p *pcFirst, change func(*Runner), argv ...string) (line, command string) {
	t.Helper()
	var stderr bytes.Buffer
	r := p.runner(&config.Config{}, &bytes.Buffer{}, &stderr)
	r.ExecAgain = "graft exec --heavy"
	if change != nil {
		change(r)
	}
	if _, _, err := r.placeHeavy(context.Background(), ExecTask, &config.Task{Run: []config.Step{{Argv: argv}}}, p.root, nil); err != nil {
		t.Fatal(err)
	}
	said := stderr.String()
	if strings.HasPrefix(said, "graft: exec --local: ") { // the advice on --local itself
		_, said, _ = strings.Cut(said, "\n")
	}
	line, hint, _ := strings.Cut(said, "\n")
	if hint == "" {
		return line, ""
	}
	if !strings.Contains(hint, hintWords) || !strings.Contains(hint, "mktemp -d") || !strings.Contains(hint, "print its result") {
		t.Fatalf("the second line is no hint with its conditions: %q", hint)
	}
	return line, strings.TrimSuffix(hint[strings.Index(hint, "graft exec"):], "\n")
}

const goodScript = "#!/usr/bin/env bash\nset -u\nw=$(mktemp -d)\ngo vet ./... > \"$w/vet.log\" 2>&1; v=$?\ntail -n 5 \"$w/vet.log\"\nexit \"$v\"\n"

// TestScriptTextHint: an exec kept here by the place of its script alone names
// the command that sends it, and the command, run as printed, gives a shell the
// script's text and goes to the host.
func TestScriptTextHint(t *testing.T) {
	p := newPCFirst(t)
	out := linkedScripts(t)
	plain, odd := filepath.Join(out, "check.sh"), filepath.Join(out, "it's a \"$dir\"", "x y.sh")
	short, withOption := filepath.Join(out, "sh-option"), filepath.Join(out, "sed.sh")
	build := filepath.Join(out, "build.sh")
	writeTestFile(t, plain, goodScript)
	writeTestFile(t, odd, goodScript)
	writeTestFile(t, short, "#!/bin/sh -e\necho ok\n\n")
	spaced := filepath.Join(out, "spaced")
	writeTestFile(t, spaced, "#! /usr/bin/env bash\necho ok\n")
	writeTestFile(t, withOption, "awk '{print $0}' go.mod | sed -n '/limits, err := x/,/^}/p'\ntrap 'rm -rf \"$w\"' EXIT\n")
	writeTestFile(t, build, "go build ./... && go vet ./...\n")
	for _, c := range []struct {
		name, script string
		argv, want   []string // want is the shell of the printed command
	}{
		{"a shell", plain, []string{"bash", plain}, []string{"bash"}},
		{"a shell by path", plain, []string{"/usr/bin/bash", plain}, []string{"/usr/bin/bash"}},
		{"options of the command", plain, []string{"bash", "-e", "-o", "pipefail", plain}, []string{"bash", "-e", "-o", "pipefail"}},
		{"an option with the next word", plain, []string{"bash", "-euo", "pipefail", "--", plain}, []string{"bash", "-euo", "pipefail"}},
		{"a dash before the script", plain, []string{"sh", "-", plain}, []string{"sh"}},
		{"a path with spaces and quotes", odd, []string{"bash", odd}, []string{"bash"}},
		{"by its path", plain, []string{plain}, []string{"bash"}},
		{"by its path, an option in the first line", short, []string{short}, []string{"/bin/sh", "-e"}},
		{"by its path, a space in the first line", spaced, []string{spaced}, []string{"bash"}},
		{"$0 of awk and addresses of sed", withOption, []string{"bash", withOption}, []string{"bash"}},
		{"go build of a tree beside go", build, []string{"bash", build}, []string{"bash"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			line, command := hintLines(t, p, nil, c.argv...)
			if !strings.Contains(line, "outside the work tree") || command == "" {
				t.Fatalf("no hint after %q", line)
			}
			words := runPrinted(t, command)
			data, err := os.ReadFile(c.script)
			if err != nil {
				t.Fatal(err)
			}
			text := strings.TrimRight(string(data), "\n")
			want := append(append([]string{"exec", "--heavy", "--"}, c.want...), "-c", text)
			if !slices.Equal(words, want) {
				t.Fatalf("%s\ngives graft %q\nwant %q", command, words, want)
			}
			if line, again := hintLines(t, p, nil, words[3:]...); !strings.Contains(line, "heavy, on hostA") || again != "" {
				t.Fatalf("the command of the hint: %q, hint %q", line, again)
			}
		})
	}
}

// runPrinted runs a printed command line in a shell and returns the words graft
// gets from it.
func runPrinted(t *testing.T, command string) []string {
	t.Helper()
	bin := t.TempDir()
	writeTestFile(t, filepath.Join(bin, "graft"), "#!/bin/sh\nprintf '%s\\0' \"$@\"\n")
	cmd := exec.Command("bash", "-c", command)
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v", command, err)
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}

// TestScriptTextHintLocal: --local says the same when the script's place is all
// that would keep the command here, and nothing when it is not.
func TestScriptTextHintLocal(t *testing.T) {
	p := newPCFirst(t)
	outside := filepath.Join(linkedScripts(t), "check.sh")
	writeTestFile(t, outside, goodScript)
	writeTestFile(t, filepath.Join(p.root, "check.sh"), goodScript)
	t.Setenv(HeavyEnv, "local")
	t.Setenv(stats.EnvRun, "run-child")
	t.Setenv(HeavyByEnv, "run-child")
	line, command := hintLines(t, p, nil, "bash", outside)
	if !strings.HasSuffix(line, HeavyEnv+"=local (--local)") || command != `graft exec --heavy -- bash -c "$(cat `+outside+`)"` {
		t.Errorf("--local of a script outside: %q, hint %q", line, command)
	}
	for name, argv := range map[string][]string{
		"a script of the tree": {"bash", "check.sh"},
		"no script":            {"go", "test", "./..."},
	} {
		if line, command := hintLines(t, p, nil, argv...); command != "" || !strings.HasSuffix(line, "(--local)") {
			t.Errorf("--local of %s: %q, hint %q", name, line, command)
		}
	}
}

// TestScriptTextNoHint: no command is named when the text would stay here too,
// or would not do there what the file does here.
func TestScriptTextNoHint(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	bin := filepath.Join(os.Getenv("HOME"), "bin")
	writeTestFile(t, filepath.Join(bin, "hometool"), "#!/bin/sh\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	p := newPCFirst(t)
	out := linkedScripts(t)
	for name, text := range map[string]string{
		"a file beside it by $0":          "cat \"$(dirname \"$0\")/data\"\n",
		"a file beside it by BASH_SOURCE": "cd \"${BASH_SOURCE[0]%/*}\" && cat data\n",
		"its name":                        "echo \"usage: ${0##*/} x\"\n",
		"its name in a trap":              "trap 'rm -f \"$0\"' EXIT\n",
		"its name in eval":                "eval 'echo $BASH_SOURCE'\n",
		"its name by $0 in eval":          "eval echo '$0'\n",
		"its name by BASH_ARGV0":          "echo \"$BASH_ARGV0\"\n",
		"what graft takes for .env":       "w=a\necho \"${w}\"\n",
		"a file outside by its path":      "cat " + out + "/data\n",
		"a program it builds":             "w=$(mktemp -d)\ngo build -o \"$w/x\" ./cmd/x && \"$w/x\"\n",
		"the home directory":              "ls ~/data\n",
		"HOME":                            "ls \"$HOME/data\"\n",
		"a program of the home directory": "go vet ./... && hometool run\n",
		"the same in sh -c":               "sh -c 'timeout 5 hometool run'\n",
		"docker":                          "docker ps\n",
		"a file of the tree it writes":    "go vet ./... > vet.log\n",
		"an unreadable text":              "if true\n",
		"a text that begins as an option": "-x\n",
		"no text":                         "echo \x00\n",
		"threads to fill":                 "echo {threads}\n",
		"longer than an argument":         "#" + strings.Repeat("x", argumentLimit) + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			script := filepath.Join(out, "case.sh")
			writeTestFile(t, script, text)
			if line, command := hintLines(t, p, nil, "bash", script); command != "" || !strings.Contains(line, "outside the work tree") {
				t.Fatalf("%q, hint %q", line, command)
			}
		})
	}

	good, python := filepath.Join(out, "good.sh"), filepath.Join(out, "tool.py")
	longest, zsh := filepath.Join(out, "longest.sh"), filepath.Join(out, "zsh.sh")
	bare, noRun, twoWords := filepath.Join(out, "bare.sh"), filepath.Join(out, "no-run.sh"), filepath.Join(out, "two.sh")
	writeTestFile(t, good, goodScript)
	writeTestFile(t, python, "#!/usr/bin/env python3\nprint(1)\n")
	writeTestFile(t, zsh, "#!/usr/bin/env zsh\necho ok\n")
	crlf, pipe := filepath.Join(out, "crlf.sh"), filepath.Join(out, "pipe.sh")
	writeTestFile(t, crlf, "#!/bin/bash\r\necho ok\n")
	writeTestFile(t, bare, "echo ok\n")
	writeTestFile(t, twoWords, "#!/bin/bash -e -u\necho ok\n")
	writeTestFile(t, noRun, goodScript)
	if err := os.Chmod(noRun, 0o644); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, longest, "#"+strings.Repeat("x", argumentLimit-1)+"\n\n")
	for name, argv := range map[string][]string{
		"arguments":                          {"bash", good, "x"},
		"arguments of a program":             {good, "x"},
		"another interpreter":                {"python3", python},
		"a program of another interpreter":   {python},
		"another shell":                      {"zsh", good},
		"a program of another shell":         {zsh},
		"a program with no first line":       {bare},
		"a program that may not run":         {noRun},
		"a program with two options":         {twoWords},
		"only a check":                       {"bash", "-n", good},
		"a text that is the path":            {"bash", "-c", good},
		"a program with a CR in its line":    {crlf},
		"the standard input":                 {"bash", "-s", good},
		"an option graft does not know":      {"bash", "--unknown-option", good},
		"no such file":                       {"bash", filepath.Join(out, "absent.sh")},
		"a directory":                        {"bash", out},
		"another path outside the work tree": {"cat", good},
	} {
		t.Run(name, func(t *testing.T) {
			if line, command := hintLines(t, p, nil, argv...); command != "" || !strings.Contains(line, "on this machine") {
				t.Fatalf("%q, hint %q", line, command)
			}
		})
	}
	if err := syscall.Mkfifo(pipe, 0o644); err != nil {
		t.Fatal(err)
	}
	written := make(chan error, 1)
	go func() { written <- os.WriteFile(pipe, []byte("echo ok\n"), 0) }() // waits for a reader
	if line, command := hintLines(t, p, nil, "bash", pipe); command != "" || !strings.Contains(line, "on this machine") {
		t.Errorf("a pipe: %q, hint %q", line, command)
	}
	reader, err := os.OpenFile(pipe, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(<-written, reader.Close()); err != nil {
		t.Error(err)
	}
	if _, command := hintLines(t, p, nil, "bash", longest); command == "" {
		t.Error("no hint for the longest text an argument takes")
	}

	for name, change := range map[string]func(*Runner){
		"GRAFT_HEAVY of the caller": func(r *Runner) { r.ExecAgain = "" },
		"no work tree":              func(r *Runner) { r.NoTree = true },
		"another reason of the project": func(r *Runner) {
			writeTestLink(t, out, filepath.Join(p.root, "linked"))
			r.Config.Worktree.Link = []config.WorktreeLink{{Paths: []string{"linked"}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			if line, command := hintLines(t, p, change, "bash", good); command != "" || !strings.Contains(line, "on this machine") {
				t.Fatalf("%q, hint %q", line, command)
			}
		})
	}
}

// TestScriptTextHintRemembered: a text that wrote files on the host runs here
// from then on, and graft does not name it again.
func TestScriptTextHintRemembered(t *testing.T) {
	p := newPCFirst(t)
	script := filepath.Join(linkedScripts(t), "check.sh")
	writeTestFile(t, script, goodScript)
	_, command := hintLines(t, p, func(r *Runner) {
		text := config.Step{Argv: []string{"bash", "-c", strings.TrimRight(goodScript, "\n")}}
		r.hostWroteMemory = map[string]string{r.hostWroteKey(text, &config.Task{}): "wrote files on the host: a.txt"}
	}, "bash", script)
	if command != "" {
		t.Fatalf("hint %q", command)
	}
}
