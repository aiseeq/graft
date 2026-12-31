package tasks

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
)

// shellForms are the ways a script is started, SCRIPT its name. Each is read
// the same as the step's own text, as the text of sh -c and as a line of a
// file.
var shellForms = []string{
	"bash SCRIPT",
	"bash ./SCRIPT a b",
	"./SCRIPT",
	". ./SCRIPT",
	"source ./SCRIPT",
	"bash 'SCRIPT'",
	`"bash" "SCRIPT"`,
	"/usr/bin/bash SCRIPT",
	"bash -e SCRIPT",
	"bash +x SCRIPT",
	"bash -l SCRIPT",
	"bash -euo pipefail SCRIPT",
	"bash +eo pipefail SCRIPT",
	"bash -o pipefail -eu SCRIPT",
	"bash -O extglob SCRIPT",
	"bash +O extglob SCRIPT",
	"bash -eO extglob SCRIPT",
	"bash -oO pipefail extglob SCRIPT",
	"bash --rcfile rc SCRIPT",
	"bash --init-file rc SCRIPT",
	"bash --norc SCRIPT",
	"bash --noprofile --norc -euo pipefail SCRIPT",
	"bash --posix SCRIPT",
	"bash -- SCRIPT",
	"bash - SCRIPT",
	"bash -e -- SCRIPT",
	"dash -eu SCRIPT",
	"zsh -o errexit SCRIPT",
	"ksh -eo pipefail SCRIPT",
	"bash < SCRIPT",
	"bash -s a < SCRIPT",
	"X=1 bash SCRIPT",
	"env X=1 bash -euo pipefail SCRIPT",
	"env -i bash SCRIPT",
	"env -u X bash SCRIPT",
	"env -S 'bash SCRIPT'",
	"timeout 60 bash SCRIPT",
	"timeout -k 5 -s KILL 60 bash SCRIPT",
	"timeout --foreground 60 ./SCRIPT",
	"nice bash SCRIPT",
	"nice -n 5 bash SCRIPT",
	"ionice -c3 nice -n 19 bash SCRIPT",
	"nohup bash SCRIPT",
	"setsid -w bash SCRIPT",
	"stdbuf -oL bash SCRIPT",
	"time -p bash SCRIPT",
	"exec bash SCRIPT",
	"command bash SCRIPT",
	"flock lock bash SCRIPT",
	"env X=1 timeout 60 nice -n 5 bash -O extglob SCRIPT",
	"sh -c 'bash SCRIPT'",
	"sh -c 'bash -euo pipefail SCRIPT'",
	"bash -euo pipefail -c 'exec bash -O extglob SCRIPT'",
	"bash -c -o pipefail 'bash SCRIPT'",
	"timeout 60 sh -c 'env X=1 ./SCRIPT'",
	"eval 'bash SCRIPT'",
	"bash <<EOF\nbash SCRIPT\nEOF",
	"true && bash SCRIPT",
	"true; bash -e SCRIPT",
	"if bash -e SCRIPT; then true; fi",
	"! bash -e SCRIPT",
	"(bash -e SCRIPT)",
	"{ bash -e SCRIPT; }",
	"x=$(bash -e SCRIPT)",
	"echo \"$(bash -e SCRIPT)\"",
	"f() { bash -e SCRIPT; }; f",
	"bash -e \\\n  SCRIPT",
	"cd sub && bash ../SCRIPT",
	"(cd sub); bash SCRIPT",
	"(cd sub && true) && bash SCRIPT",
	"D=.; bash \"$D/SCRIPT\"",
	"S=SCRIPT; bash \"$S\"",
}

// unreadForms start a script left unread: the step stays here.
var unreadForms = []string{
	`bash "$SCRIPT"`,
	`bash -euo pipefail "$DIR/d.sh"`,
	`timeout 60 bash "$(cat name)"`,
	`"$DIR/d.sh"`,
	`sh -c "$TEXT"`,
	`eval "$TEXT"`,
	"cat list | bash",
	"cat list | bash -s a",
	"bash < \"$SCRIPT\"",
	"bash <(cat list)",
	"bash --unknown-option x ok.sh",
	`bash "$OPTION" ok.sh`,
	`cd "$DIR" && bash ok.sh`,
	`env -C "$DIR" bash ok.sh`,
}

func shellFormRunner(t *testing.T) *Runner {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "d.sh"), "docker ps\n")
	writeTestFile(t, filepath.Join(root, "ok.sh"), "go vet ./...\n")
	writeTestFile(t, filepath.Join(root, "rc"), "true\n")
	writeTestFile(t, filepath.Join(root, "list"), "a\n")
	writeTestFile(t, filepath.Join(root, "sub", "in-sub.sh"), "docker ps\n")
	writeTestFile(t, filepath.Join(root, "sub", "in-sub-ok.sh"), "go vet ./...\n")
	return &Runner{Root: root, Config: &config.Config{}, Stderr: io.Discard, remoteHeavy: &config.RemoteHeavy{Host: "hostA"}}
}

// shellFormCarriers puts shell text where a step may have it.
func shellFormCarriers(t *testing.T, r *Runner, at int, text string) map[string]config.Step {
	t.Helper()
	file := "wrap" + strconv.Itoa(at) + ".sh"
	writeTestFile(t, filepath.Join(r.Root, file), "#!/usr/bin/env bash\nset -e\n"+text+"\n")
	return map[string]config.Step{
		"sh step":         {Shell: text},
		"sh -c":           {Argv: []string{"sh", "-c", text}},
		"script":          {Argv: []string{"bash", file}},
		"script by path":  {Argv: []string{"./" + file}},
		"wrapped sh -c":   {Argv: []string{"env", "X=1", "timeout", "60", "bash", "-euo", "pipefail", "-c", text}},
		"wrapped script":  {Argv: []string{"nice", "-n", "5", "bash", "-O", "extglob", file}},
		"script with { }": {Shell: "{ bash " + file + "; }"},
	}
}

// TestShellCallForms: a script started in any form is read, and what it needs
// decides: one with docker stays here, one without goes.
func TestShellCallForms(t *testing.T) {
	r := shellFormRunner(t)
	for i, form := range shellForms {
		for script, want := range map[string]string{"d.sh": "(in d.sh)", "ok.sh": ""} {
			text := strings.ReplaceAll(form, "SCRIPT", script)
			for where, step := range shellFormCarriers(t, r, i, text) {
				t.Run(where+"/"+text, func(t *testing.T) {
					got := r.boundStep(step, r.Root, nil)
					if want == "" && got != "" || !strings.Contains(got, want) {
						t.Fatalf("boundStep = %q, want %q", got, want)
					}
				})
			}
		}
	}
}

// TestShellCallArgv: the same for the words of a step.
func TestShellCallArgv(t *testing.T) {
	r := shellFormRunner(t)
	for _, argv := range [][]string{
		{"bash", "-O", "extglob", "SCRIPT"},
		{"bash", "--rcfile", "rc", "SCRIPT"},
		{"bash", "--norc", "SCRIPT"},
		{"bash", "--", "SCRIPT"},
		{"bash", "-e", "--", "SCRIPT"},
		{"bash", "-euo", "pipefail", "SCRIPT"},
		{"env", "X=1", "bash", "-euo", "pipefail", "SCRIPT"},
		{"timeout", "60", "bash", "SCRIPT"},
		{"timeout", "60", "./SCRIPT"},
		{"nice", "-n", "5", "bash", "SCRIPT"},
		{"sh", "-c", "bash SCRIPT"},
		{"sh", "-c", "bash -euo pipefail SCRIPT"},
		{"bash", "-c", "-o", "pipefail", "bash SCRIPT"},
		{"env", "X=1", "sh", "-c", "timeout 60 bash SCRIPT"},
		{"bash", "{args}"},
	} {
		for script, want := range map[string]string{"d.sh": "(in d.sh)", "ok.sh": ""} {
			step := config.Step{}
			for _, w := range argv {
				step.Argv = append(step.Argv, strings.ReplaceAll(w, "SCRIPT", script))
			}
			t.Run(strings.Join(step.Argv, " ")+"/"+script, func(t *testing.T) {
				got := r.boundStep(step, r.Root, []string{script})
				if want == "" && got != "" || !strings.Contains(got, want) {
					t.Fatalf("boundStep = %q, want %q", got, want)
				}
			})
		}
	}
}

// TestShellCallUnread: a script left unread keeps the step here, and the
// reason says so.
func TestShellCallUnread(t *testing.T) {
	r := shellFormRunner(t)
	for i, text := range unreadForms {
		for where, step := range shellFormCarriers(t, r, i, text) {
			t.Run(where+"/"+text, func(t *testing.T) {
				if got := r.boundStep(step, r.Root, nil); !strings.Contains(got, "left unread") {
					t.Fatalf("boundStep = %q, want it kept as unread", got)
				}
			})
		}
	}
}

// TestShellCallReading: what the reader makes of the text around a script.
func TestShellCallReading(t *testing.T) {
	r := shellFormRunner(t)
	for file, text := range map[string]string{
		"run-args.sh":      "exec \"$@\"\n",
		"run-first.sh":     "bash \"$1\"\n",
		"run-shifted.sh":   "shift\nbash \"$1\"\n",
		"tools/self.sh":    "HERE=\"$(cd \"$(dirname \"${BASH_SOURCE[0]}\")\" && pwd)\"\nbash -e \"$HERE/lib.sh\"\n",
		"tools/self2.sh":   "cd \"$(dirname \"$0\")\"\nbash -e ./lib.sh\n",
		"tools/self3.sh":   "bash \"$(dirname \"$(readlink -f \"$0\")\")/lib.sh\"\n",
		"tools/lib.sh":     "docker ps\n",
		"tools/self-ok.sh": "HERE=\"$(cd \"$(dirname \"$0\")\" && pwd)\"\nbash -e \"$HERE/lib-ok.sh\"\n",
		"tools/lib-ok.sh":  "go vet ./...\n",
		"call.py":          "import subprocess\nsubprocess.run([\"timeout\", \"60\", \"bash\", \"-euo\", \"pipefail\", \"d.sh\"])\n",
		"call-ok.py":       "import subprocess\nsubprocess.run([\"timeout\", \"60\", \"bash\", \"-euo\", \"pipefail\", \"ok.sh\"])\nsubprocess.run([\"bash\", script])\n",
		"env-shebang":      "#!/usr/bin/env -S bash -e\nbash -e d.sh\n",
		"py-shebang":       "#!/usr/bin/env python3\nimport os\nos.system(\"bash -e d.sh\")\n",
		"mk/Makefile":      "SH := bash\nall:\n\t@timeout 60 bash -euo pipefail \\\n\t\tin-mk.sh\n",
		"mk/in-mk.sh":      "docker ps\n",
		"mk-ok/Makefile":   "all:\n\t-@for f in $(wildcard *.go); do echo $$f; done\n\t$(GO) test ./...\n\tbash -e in-mk.sh\n",
		"mk-ok/in-mk.sh":   "go vet ./...\n",
		"mk-var/Makefile":  "all:\n\tbash -e $(SCRIPT)\n",
		"mk-shell.mk":      "all:\n\t$(SHELL) -e d.sh\n",
		"mk-shell-ok.mk":   "all:\n\t$(SHELL) -e $(PWD)/ok.sh\n",
		"call-var.py":      "import os\nos.system(\"bash $HOOK\")\n",
		"self.sh":          "bash -e self.sh\n",
	} {
		writeTestFile(t, filepath.Join(r.Root, file), text)
	}
	// A link elsewhere to a script that finds its directory by readlink -f.
	writeTestFile(t, filepath.Join(r.Root, "links", "lib.sh"), "go vet ./...\n")
	if err := os.Symlink(filepath.Join("..", "tools", "self3.sh"), filepath.Join(r.Root, "links", "run.sh")); err != nil {
		t.Fatal(err)
	}
	for at := range scriptDepthLimit + 2 {
		next := "bash -e deep" + strconv.Itoa(at+1) + ".sh\n"
		if at == scriptDepthLimit+1 {
			next = "docker ps\n"
		}
		writeTestFile(t, filepath.Join(r.Root, "deep"+strconv.Itoa(at)+".sh"), next)
	}
	for _, c := range []struct{ text, want string }{
		// The arguments of a script and of sh -c.
		{"bash run-args.sh bash -e d.sh", "(in d.sh)"},
		{"bash run-args.sh ./d.sh", "(in d.sh)"},
		{"bash run-args.sh ./ok.sh", ""},
		{"bash run-first.sh d.sh", "(in d.sh)"},
		{"bash run-first.sh ok.sh", ""},
		{"bash run-shifted.sh ok.sh d.sh", "left unread"},
		{`sh -c 'exec "$@"' _ ./d.sh`, "(in d.sh)"},
		{`sh -c 'bash "$1"' _ d.sh`, "(in d.sh)"},
		{`sh -c 'bash "$1"' _ ok.sh`, ""},
		{`sh -c 'bash "$1"' ok.sh`, "left unread"},
		{`sh -c "bash -e d.sh $X"`, "(in d.sh)"},
		{`sh -c "bash -e ok.sh $X"`, ""},
		{"run() { \"$@\"; }; run ./d.sh", "(in d.sh)"},
		{"run() { \"$@\"; }; run ./ok.sh", ""},
		{"run() { timeout 60 \"$@\"; }; run ./d.sh", "(in d.sh)"},
		{"eval \"export $X\"", "left unread"},
		{"eval \"$X; export Y\"", "left unread"},
		{"eval export X=1", ""},
		{"unknown-program bash -e d.sh", ""},
		{"unknown-program bash -e ok.sh", ""},
		{"grep bash \"$X\"", ""},
		{"which bash", ""},
		{"bash --version", ""},
		{"$SHELL -e d.sh", "(in d.sh)"},
		{"bash -n d.sh", ""},
		{"bash -s d.sh < ok.sh", ""},
		{"bash -s ok.sh < d.sh", "(in d.sh)"},
		{"bash - d.sh", "(in d.sh)"},
		{"bash - ok.sh", ""},
		{"bash $OPTS ok.sh", "left unread"},
		{"zsh -O x ok.sh", "left unread"},
		{"bash -$OPTS ok.sh", "left unread"},
		{"bash -o", "left unread"},
		{"bash -i --rcfile d.sh ok.sh", "(in d.sh)"},
		{"bash --rcfile d.sh ok.sh", ""},
		{"bash --version --rcfile d.sh -i", ""},
		{"bash --rcfile d.sh --help -i", ""},
		{"alias x=y; bash -e d.sh", "(in d.sh)"},
		// Directories.
		{"cd sub && bash -e in-sub.sh", "(in sub/in-sub.sh)"},
		{"cd sub && bash -e in-sub-ok.sh", ""},
		{"cd sub; cd ..; bash -e d.sh", "(in d.sh)"},
		{"env -C sub bash -e in-sub.sh", "(in sub/in-sub.sh)"},
		{"env --chdir=sub ./in-sub.sh", "(in sub/in-sub.sh)"},
		{"env -C sub bash -e in-sub-ok.sh", ""},
		{"(cd \"$X\" && true); bash -e ok.sh", ""},
		{"(cd \"$X\" && bash -e ok.sh)", "left unread"},
		{"sh -c 'cd \"$X\"'; bash -e ok.sh", ""},
		{"cd \"$X\" && bash -e \"$PWD/ok.sh\"", "left unread"},
		{"cd \"$X\"; cd sub; bash -e in-sub-ok.sh", "left unread"},
		{"cd \"$X\"; cd '" + r.Root + "'; bash -e ok.sh", ""},
		{"cd missing; bash -e ok.sh", ""},
		{"cd ok.sh/sub; bash -e ok.sh", "left unread"},
		{"cd \"$(git rev-parse --show-toplevel)\" && bash -e ok.sh", "runs git"},
		{"bash tools/self.sh", "(in tools/lib.sh)"},
		{"bash tools/self2.sh", "(in tools/lib.sh)"},
		{"bash tools/self3.sh", "(in tools/lib.sh)"},
		{"bash links/run.sh", "(in tools/lib.sh)"},
		{"bash tools/self-ok.sh", ""},
		// Variables.
		{"S=ok.sh; S=d.sh; bash \"$S\"", "left unread"},
		{"S=ok.sh; read S; bash \"$S\"", "left unread"},
		{"S=ok.sh\n. ./rc\nbash \"$S\"", ""},
		{"S=\nbash \"$S\"", ""},
		{"S=ok.sh; . ./rc\nbash \"$S\"", "left unread"},
		{"S=d.sh\n. ./rc\nbash \"$S\"", "(in d.sh)"},
		{"S=ok.sh\n. ./rc\nread S\nbash \"$S\"", "left unread"},
		{"[ -n \"$S\" ] || S=ok.sh\n. ./rc\nbash \"$S\"", "left unread"},
		{"bash ./sub/*.sh", "(in sub/in-sub.sh)"},
		{"bash ./tools/*-ok.sh", ""},
		// Other languages and make.
		{"python3 call.py", "(in d.sh)"},
		{"python3 call-ok.py", ""},
		{"python3 call-var.py", ""},
		{"timeout 60 python3 call.py", "(in d.sh)"},
		{"python3 \"$X\"", "left unread"},
		{"./env-shebang", "(in d.sh)"},
		{"./py-shebang", "(in d.sh)"},
		{"make -C mk all", "(in mk/in-mk.sh)"},
		{"make -s --directory=mk-ok all", ""},
		{"make -f mk-var/Makefile", "left unread"},
		{"make -f mk-shell.mk", "(in d.sh)"},
		{"make -f mk-shell-ok.mk", ""},
		{"make --file=mk-shell.mk", "(in d.sh)"},
		{"make --makefile=mk-shell.mk", "(in d.sh)"},
		{"make -fmk-shell.mk", "(in d.sh)"},
		{"make -f mk-shell-ok.mk -f mk-shell.mk", "(in d.sh)"},
		{"make -f mk-shell.mk -f mk-shell-ok.mk", "(in d.sh)"},
		{"make --file=mk-shell-ok.mk", ""},
		// go build with a quoted directory.
		{`go -C "$D" build ./cmd/x`, "go build"},
		{`go -C "$D" build ./...`, "go build"},
		{`go -C "sub" build ./cmd/x`, "go build"},
		{`go -C "sub" build ./...`, ""},
		{`go -C "sub" build ./... && mv sample ../`, "names ../, outside the work tree"},
		{`cd "../other" && go -C "sub" build ./...`, "names ../other, outside the work tree"},
		{`go -C "$D" test ./...`, ""},
		// Cycles end, a chain too long to follow stays.
		{"bash self.sh", ""},
		{"bash deep2.sh", "(in deep9.sh)"},
		{"bash deep0.sh", "left unread"},
		{"bash missing.sh", ""},
	} {
		t.Run(c.text, func(t *testing.T) {
			got := r.boundStep(config.Step{Shell: c.text}, r.Root, nil)
			if c.want == "" && got != "" || !strings.Contains(got, c.want) {
				t.Fatalf("boundStep = %q, want %q", got, c.want)
			}
		})
	}
}

// TestShellCallPlaceholder: {args} of a shell step is read as the run fills it.
func TestShellCallPlaceholder(t *testing.T) {
	r := shellFormRunner(t)
	step := config.Step{Shell: "bash -e {args}"}
	if got := r.boundStep(step, r.Root, []string{"d.sh"}); !strings.Contains(got, "(in d.sh)") {
		t.Fatalf("boundStep = %q, want d.sh read", got)
	}
	if got := r.boundStep(step, r.Root, []string{"ok.sh"}); got != "" {
		t.Fatalf("boundStep = %q, want it to go", got)
	}
	inWord := config.Step{Shell: "bash -e ./{args}"}
	if got := r.boundStep(inWord, r.Root, []string{"ok.sh", "x"}); !strings.Contains(got, "refuses its arguments") {
		t.Fatalf("boundStep = %q, want the refusal of two arguments", got)
	}
}

// TestShellCallFindsItsFile: a makefile named in one word with its flag, and a
// script beside the one a link leads to.
func TestShellCallFindsItsFile(t *testing.T) {
	r := shellFormRunner(t)
	writeTestFile(t, filepath.Join(r.Root, "x.mk"), "all:\n\tbash d.sh\n")
	writeTestFile(t, filepath.Join(r.Root, "tools", "self.sh"), `bash "$(dirname "$(readlink -f "$0")")/lib.sh"`+"\n")
	writeTestFile(t, filepath.Join(r.Root, "tools", "lib.sh"), "docker ps\n")
	if err := os.MkdirAll(filepath.Join(r.Root, "links"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "tools", "self.sh"), filepath.Join(r.Root, "links", "run.sh")); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ text, want string }{
		{"make --file=x.mk", "(in d.sh)"},
		{"make -fx.mk", "(in d.sh)"},
		{"bash links/run.sh", "(in tools/lib.sh)"},
	} {
		t.Run(test.text, func(t *testing.T) {
			if got := r.boundStep(config.Step{Shell: test.text}, r.Root, nil); !strings.Contains(got, test.want) {
				t.Fatalf("boundStep = %q, want %s", got, test.want)
			}
		})
	}
}

func TestShellTextAfterPlusC(t *testing.T) {
	got := readShellArgs("bash", []string{"+c", "printf hello"})
	if got.from != shellRunsText || got.script != "printf hello" {
		t.Fatalf("readShellArgs = %#v", got)
	}
}

func TestShellOptionsEndAtScript(t *testing.T) {
	for _, tc := range []struct {
		args   []string
		from   int
		unread bool
	}{
		{[]string{"-n", "x.sh", "--foo"}, shellRunsNothing, false},
		{[]string{"x.sh", "--foo"}, shellRunsFile, false},
		{[]string{"--foo", "x.sh"}, shellRunsNothing, true},
	} {
		got := readShellArgs("bash", tc.args)
		if got.from != tc.from || (got.unread != "") != tc.unread {
			t.Errorf("readShellArgs(%q) = %#v", tc.args, got)
		}
	}
}

func TestKshAndFishScriptAndOptions(t *testing.T) {
	for _, tc := range []struct {
		shell  string
		args   []string
		from   int
		script string
		params []string
	}{
		{"fish", []string{"f.fish", "--foo"}, shellRunsFile, "f.fish", []string{"--foo"}},
		{"fish", []string{"-n", "f.fish"}, shellRunsNothing, "", nil},
		{"fish", []string{"-in", "f.fish"}, shellRunsFile, "f.fish", nil},
		{"fish", []string{"-c", "текст"}, shellRunsText, "текст", nil},
		{"fish", []string{"--help", "-c", "текст"}, shellRunsText, "текст", nil},
		{"fish", []string{"--help", "f.fish"}, shellRunsNothing, "", nil},
		{"fish", []string{"-o", "--help", "f.fish"}, shellRunsFile, "f.fish", nil},
		{"bash", []string{"--version", "x.sh"}, shellRunsNothing, "", nil},
		{"ksh", []string{"-eo", "pipefail", "x.sh", "a"}, shellRunsFile, "x.sh", []string{"a"}},
		{"ksh", []string{"-eo", "noexec", "x.sh"}, shellRunsNothing, "", nil},
		{"ksh", []string{"+c", "x.sh", "a"}, shellRunsFile, "x.sh", []string{"a"}},
		{"ksh", []string{"+s", "x.sh"}, shellRunsFile, "x.sh", nil},
		{"ksh", []string{"-s", "+c", "x.sh"}, shellRunsInput, "", []string{"x.sh"}},
	} {
		got := readShellArgs(tc.shell, tc.args)
		if got.unread != "" || got.from != tc.from || got.script != tc.script || !slices.Equal(got.params, tc.params) {
			t.Errorf("readShellArgs(%s, %q) = %#v", tc.shell, tc.args, got)
		}
	}
	if got := readShellArgs("fish", []string{"-C", "go test ./...", "f.fish"}); got.unread == "" {
		t.Errorf("the text fish runs before the script is passed over: %#v", got)
	}
}
