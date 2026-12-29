package tasks

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
)

func TestOutsideFileGoesAlong(t *testing.T) {
	t.Setenv("CLAUDE_CODE_TMPDIR", os.Getenv("GOTMPDIR"))
	p := newPCFirst(t)
	t.Setenv(pcTreesEnv, "")
	dir := t.TempDir()
	data, script, overlay := dir+"/data", dir+"/check.sh", dir+"/overlay.json"
	writeTestFile(t, data, "a line\n")
	writeTestFile(t, dir+"/a file", "a line\n")
	writeTestFile(t, dir+"/read.py", "import sys\nprint(open(sys.argv[1]).read())")
	writeTestFile(t, dir+"/read.js", "console.log(require('fs').readFileSync('"+data+"', 'utf8'))")
	for _, tool := range []string{"python3", "node"} {
		writeTestFile(t, dir+"/"+tool, "#!/bin/sh\ncat "+data+"\n")
	}
	writeTestFile(t, dir+"/.env", "private")
	writeTestFile(t, script, "#!/bin/sh\ncat "+data+"\n")
	writeTestFile(t, overlay, fmt.Sprintf(`{"Replace":{"unused.go":%q,"deleted.go":""}}`, data))
	writeTestFile(t, p.root+"/sub/map.json", fmt.Sprintf(`{"Replace":{"source.go":"../../%s/data"}}`, filepath.Base(dir)))
	writeTestFile(t, p.root+"/map.json", fmt.Sprintf(`{"Replace":{"src.go":"../%s/data"}}`, filepath.Base(dir)))
	writeTestFile(t, dir+"/go", "#!/bin/sh\ncat "+data+"\n")
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	writeTestFile(t, p.run, `shift 3
grep -v '^#' "$WORKER_PC_TREES" > '`+p.calls+`' || exit 1
exec "$@"
`)
	for _, tc := range []struct {
		name       string
		argv, want []string
	}{
		{"input", []string{"cat", data}, []string{data}},
		{"spaces", []string{"cat", dir + "/a file"}, []string{dir + "/a file"}},
		{"wrapped", []string{"env", "LANG=C", "cat", data}, []string{data}},
		{"python", []string{"python3", dir + "/read.py", data}, []string{dir + "/read.py", data}},
		{"node", []string{"node", dir + "/read.js"}, []string{dir + "/read.js", data}},
		{"relative", []string{"cat", "../" + filepath.Base(dir) + "/data"}, []string{data}},
		{"stdin", []string{"bash", "-c", "cat < " + data}, []string{data}},
		{"script", []string{"sh", script}, []string{script, data}},
		{"program", []string{script}, []string{script, data}},
		{"parameter", []string{"bash", "-c", `cat "$1"`, "_", data}, []string{data}},
		{"overlay", []string{"go", "test", "-overlay", overlay, "./..."}, []string{overlay, data}},
		{"overlay after chdir", []string{"go", "-C", "sub", "vet", "-overlay=map.json", "./..."}, []string{data}},
		{"overlay in tree", []string{"bash", "-c", "go vet -overlay=map.json ./..."}, []string{data}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, log bytes.Buffer
			r := p.runner(&config.Config{}, &out, &log)
			r.ExecAgain = "graft exec --heavy"
			p.admitted = 0
			writeTestFile(t, p.calls, "")
			err := r.Exec(t.Context(), p.root, tc.argv, true, false)
			got := strings.Split(strings.TrimSuffix(p.sent(t), "\n"), "\n")
			slices.Sort(got)
			slices.Sort(tc.want)
			if err != nil || p.admitted != 0 || !slices.Equal(got, tc.want) || out.String() != "a line\n" || strings.Contains(log.String(), hintWords) || !strings.Contains(log.String(), "heavy, on hostA") {
				t.Fatalf("sent %q, want %q, stdout %q, err %v\n%s", got, tc.want, out.String(), err, &log)
			}
		})
	}
}

// Task placement precedes all its steps. Each dispatch gets only its own
// inputs, even when the steps use different command forms.
func TestOutsideFilesOfTaskSteps(t *testing.T) {
	t.Setenv("CLAUDE_CODE_TMPDIR", os.Getenv("GOTMPDIR"))
	p := newPCFirst(t)
	t.Setenv(pcTreesEnv, "")
	dir := t.TempDir()
	writeTestFile(t, dir+"/a", "a")
	writeTestFile(t, dir+"/b", "b")
	writeTestFile(t, p.run, `shift 3
echo next >> '`+p.calls+`'
if [ -n "$WORKER_PC_TREES" ]; then grep -v '^#' "$WORKER_PC_TREES" >> '`+p.calls+`'; fi
exec "$@"
`)
	task := &config.Task{Heavy: true, Run: []config.Step{
		{Argv: []string{"cat", "{args}"}},
		{Shell: "cat " + dir + "/b"},
		{Argv: []string{"true"}},
	}}
	var log bytes.Buffer
	r := p.runner(&config.Config{Tasks: map[string]*config.Task{"check": task}}, io.Discard, &log)
	err := r.Run(t.Context(), "check", []string{dir + "/a"})
	want := "next\n" + dir + "/a\nnext\n" + dir + "/b\nnext\n"
	if err != nil || p.sent(t) != want || p.admitted != 0 {
		t.Fatalf("sent %q, want %q, err %v\n%s", p.sent(t), want, err, &log)
	}
}

func TestOutsideFileStaysHere(t *testing.T) {
	p := newPCFirst(t)
	t.Setenv(pcTreesEnv, "")
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	file := func(name, text string) string {
		path := filepath.Join(dir, name)
		writeTestFile(t, path, text)
		return path
	}
	data := file("data", "old")
	if why := r.hostStepHere(config.Step{Argv: []string{"cat", data}}, p.root, nil, &config.Task{}); why != "" {
		t.Fatalf("plain input stays here: %s", why)
	}
	writeTestLink(t, data, dir+"/link")
	writeTestLink(t, dir, dir+"/parent")
	if err := syscall.Mkfifo(dir+"/pipe", 0600); err != nil {
		t.Fatal(err)
	}
	large := func(name string, n int64) string {
		path := file(name, "")
		if err := os.Truncate(path, n); err != nil {
			t.Fatal(err)
		}
		return path
	}
	many := []string{"cat"}
	for i := range 65 {
		many = append(many, file(fmt.Sprint(i), ""))
	}
	for name, argv := range map[string][]string{
		"directory":       {"cat", dir},
		"link":            {"cat", dir + "/link"},
		"linked parent":   {"cat", dir + "/parent/data"},
		"script output":   {"python3", file("read.py", "print('ok')"), "-o", data},
		"masked redirect": {"bash", "-c", "cat " + data + "; echo x > " + data + " || true"},
		"masked sed":      {"bash", "-c", "sed -Ei s/a/z/ " + data + " || true"},
		"masked script":   {"bash", "-c", "python3 " + file("save.py", "import sys\nopen(sys.argv[1], 'w').close()") + " " + data + " || true"},
		"missing test":    {"test", "-f", dir + "/absent"},
		"missing bracket": {"bash", "-c", "[ -f " + dir + "/absent ]"},
		"missing":         {"cat", dir + "/absent"},
		"pipe":            {"cat", dir + "/pipe"},
		"unknown":         {"bash", "-c", "cat " + dir + "/$name"},
		"glob":            {"bash", "-c", "cat " + dir + "/*"},
		"binary":          {"cat", file("program", "\x7fELF")},
		"size":            {"cat", large("big", 64<<20+1)},
		"total":           {"cat", large("one", 64<<20), large("two", 64<<20), data},
		"count":           many,
		"secret":          {"cat", file(".env", "key")},
		"git":             {"cat", file(".git/config", "")},
		"home":            {"cat", file(".config/file", "")},
		"out":             {"bash", "-c", "echo x >" + data},
		"append":          {"bash", "-c", "echo x >>" + data},
		"both":            {"bash", "-c", "echo x &>" + data},
		"tee":             {"tee", data},
		"flag":            {"tool", "-o", data},
		"cp":              {"cp", "in", data},
		"mv":              {"mv", "in", data},
		"install":         {"install", "in", data},
		"uncertain":       {"tool", data},
		"shell parameter": {"bash", file("save.sh", `echo hi > "$1"`), data},
		"docker":          {"sh", file("container.sh", "docker ps")},
		"ssh":             {"sh", file("connect.sh", "ssh example")},
		"curl":            {"sh", file("download.sh", "curl example.test")},
		"script home":     {"sh", file("home.sh", "ls ~/dir")},
		"script out":      {"sh", file("write.sh", "echo x >"+data)},
	} {
		t.Run(name, func(t *testing.T) {
			if why := r.hostStepHere(config.Step{Argv: argv}, p.root, nil, &config.Task{}); why == "" {
				t.Errorf("would send %q", argv)
			}
		})
	}
	// These are attempts on the host now. The result, including failures
	// to open a neighbouring file, is checked in outsidehost_test.go.
	for name, argv := range map[string][]string{
		"python":        {"python3", file("save.py", "import sys\nopen(sys.argv[1], 'w').close()"), data},
		"node":          {"node", file("save.js", "require('fs').writeFileSync(process.argv[2], '')"), data},
		"self":          {"sh", file("self.sh", `echo "$0"`)},
		"bash source":   {"bash", file("source.sh", `echo "${BASH_SOURCE[0]}"`)},
		"file":          {"python", file("self.py", "print(__file__)")},
		"dirname":       {"node", file("self.js", "console.log(__dirname)")},
		"require":       {"node", file("req.js", "require('./lib')")},
		"meta":          {"node", file("meta.mjs", "console.log(import.meta.url)")},
		"import":        {"node", file("use.mjs", "import x from './x.js'")},
		"python import": {"python3", file("use.py", "from . import helper")},
		"test":          {"test", "-f", data},
		"bracket":       {"bash", "-c", "[ -f " + data + " ]"},
	} {
		t.Run("try "+name, func(t *testing.T) {
			task := &config.Task{}
			if why := r.hostStepHere(config.Step{Argv: argv}, p.root, nil, task); why != "" {
				t.Errorf("would keep %q here: %s", argv, why)
			}
		})
	}
	for _, name := range []string{".settings.json", "other/.bash_history", "other/.zsh_history", "other/fish_history", "other/auth.json", "other/wg0.conf", "other/wireguard/vpn.conf", "other/cookies.txt", "other/.private/k"} {
		t.Run(name, func(t *testing.T) {
			if why := r.boundStep(config.Step{Argv: []string{"cat", file(name, "")}}, p.root, nil); why == "" {
				t.Error("private file sent")
			}
			writeTestFile(t, p.root+"/"+name, "ok")
			if why := r.boundStep(config.Step{Argv: []string{"cat", name}}, p.root, nil); why != "" {
				t.Error(why)
			}
		})
	}
	t.Run("temporary root", func(t *testing.T) {
		t.Setenv("CLAUDE_CODE_TMPDIR", dir+"/.cache/scratch")
		if why := r.boundStep(config.Step{Argv: []string{"cat", file(".cache/scratch/in", "")}}, p.root, nil); why != "" {
			t.Error(why)
		}
		for _, top := range []string{dir, dir + "/.config"} {
			t.Setenv("CLAUDE_CODE_TMPDIR", top)
			t.Setenv("TMPDIR", top)
			if why := r.boundStep(config.Step{Argv: []string{"cat", file(".config/in", "")}}, p.root, nil); why == "" {
				t.Error("settings treated as temporary")
			}
		}
		tmp := filepath.Join(dir, ".cache", "tmp", "job")
		t.Setenv("TMPDIR", tmp)
		for _, name := range []string{".cache/tmp/job/in", ".cache/tmp/other/in"} {
			if why := r.boundStep(config.Step{Argv: []string{"cat", file(name, "ok")}}, p.root, nil); why != "" {
				t.Errorf("temporary input: %s", why)
			}
		}
		if why := r.boundStep(config.Step{Argv: []string{"cat", file(".cache/other/in", "")}}, p.root, nil); why == "" {
			t.Error("all of .cache treated as temporary")
		}
	})
	t.Run("overlay", func(t *testing.T) {
		writeTestFile(t, p.root+"/map.json", fmt.Sprintf(`{"Replace":{"a":%q,"b":%q}}`, data, dir+"/.env"))
		if why := r.boundStep(config.Step{Argv: []string{"go", "test", "-overlay=map.json"}}, p.root, nil); !strings.Contains(why, ".env") {
			t.Errorf("missing overlay reason in %q", why)
		}
	})
	t.Run("caller", func(t *testing.T) {
		t.Setenv(pcTreesEnv, dir+"/paths")
		if why := r.hostStepHere(config.Step{Argv: []string{"cat", data}}, p.root, nil, &config.Task{}); !strings.Contains(why, pcTreesEnv) {
			t.Errorf("no reason for caller's list in %q", why)
		}
	})
	t.Run("overlap", func(t *testing.T) {
		linked, main := linkedWorktree(t)
		r := worktreeLinkRunner(t, linked, main)
		input := filepath.Join(main, "node_modules", "data")
		writeTestFile(t, input, "")
		if why := r.hostStepHere(config.Step{Argv: []string{"cat", input}}, linked, nil, &config.Task{}); why == "" {
			t.Error("file would be writable in a mounted directory")
		}
	})
	t.Run("changed before transfer", func(t *testing.T) {
		p := newPCFirst(t)
		input := file("changed", "old")
		writeTestFile(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "graft", "config.yaml"),
			"remote_heavy: {host: hostA, up: [sh, -c, 'printf new > "+input+"'], run: [sh, '"+p.run+"', --tree, '{root}', --], threads: 4, when: always}\n")
		writeTestFile(t, p.run, `shift 3
if [ -n "$WORKER_PC_TREES" ]; then cat "$WORKER_PC_TREES" > '`+p.calls+`'; fi
exec "$@"
`)
		var out, log bytes.Buffer
		r := p.runner(&config.Config{}, &out, &log)
		err := r.Exec(t.Context(), p.root, []string{"cat", input}, true, false)
		if err != nil || out.String() != "new" || p.admitted != 1 || p.sent(t) != "" {
			t.Fatalf("sent %q, output %q, admissions %d, err %v\n%s", p.sent(t), &out, p.admitted, err, &log)
		}
	})
	t.Run("changed during transfer", func(t *testing.T) {
		writeTestFile(t, p.run, `shift 3
printf new > '`+data+`'
exec "$@"
`)
		var out, log bytes.Buffer
		r := p.runner(&config.Config{}, &out, &log)
		err := r.Exec(t.Context(), p.root, []string{"cat", data}, true, false)
		if err != nil || out.String() != "new" || p.admitted != 1 || !strings.Contains(log.String(), data) {
			t.Fatalf("want only local output after mismatch, got %q, admissions %d, err %v\n%s", &out, p.admitted, err, &log)
		}
	})
}
