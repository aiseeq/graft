package tasks

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/graft/v2/internal/config"
)

// shellCase is shell text and what keeps it here, "" for text that goes.
type shellCase struct{ text, want string }

// checkShellCases reads each text as a step's own and as a line of a script.
func checkShellCases(t *testing.T, r *Runner, cases []shellCase) {
	t.Helper()
	for i, c := range cases {
		file := fmt.Sprintf("case%d.sh", i)
		writeTestFile(t, filepath.Join(r.Root, file), "#!/bin/bash\n"+c.text+"\n")
		for where, step := range map[string]config.Step{"step": {Shell: c.text}, "script": {Argv: []string{"bash", file}}} {
			t.Run(where+"/"+c.text, func(t *testing.T) { checkShellStep(t, r, step, c.want) })
		}
	}
}

// checkShellStep fails too when graft waits for input that never comes.
func checkShellStep(t *testing.T, r *Runner, step config.Step, want string) {
	t.Helper()
	answer := make(chan string, 1)
	go func() { answer <- r.boundStep(step, r.Root, nil) }()
	select {
	case got := <-answer:
		if want == "" && got != "" || !strings.Contains(got, want) {
			t.Fatalf("boundStep = %q, want %q", got, want)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("boundStep waits for input, want %q", want)
	}
}

// TestShellProgramWord: the program of a command is its whole first word, also
// when a directory in it has the name of the file.
func TestShellProgramWord(t *testing.T) {
	r := shellFormRunner(t)
	for _, file := range []string{"run.sh.d/run.sh", "pkg.d/pkg", "a b/run.sh", "x-run/run"} {
		writeTestFile(t, filepath.Join(r.Root, file), "docker ps\n")
	}
	writeTestFile(t, filepath.Join(r.Root, "test", "test"), "go vet ./...\n")
	checkShellCases(t, r, []shellCase{
		{"./run.sh.d/run.sh", "(in run.sh.d/run.sh)"},
		{"./pkg.d/pkg x", "(in pkg.d/pkg)"},
		{"timeout 60 ./x-run/run", "(in x-run/run)"},
		{"true && (./pkg.d/pkg)", "(in pkg.d/pkg)"},
		{"echo `./pkg.d/pkg`", "(in pkg.d/pkg)"},
		{`"./a b/run.sh" x`, "(in a b/run.sh)"},
		{`./a\ b/run.sh`, "(in a b/run.sh)"},
		{`./"pkg.d/pkg"`, "(in pkg.d/pkg)"},
		{`eval "./pkg.d/pkg"`, "(in pkg.d/pkg)"},
		{`eval "./pkg.d/pkg x" && echo "y"`, "(in pkg.d/pkg)"},
		{"D=.\n\"$D/pkg.d/pkg\"", "(in pkg.d/pkg)"},
		{"D=.\n\"$D/run.sh.d/run.sh\" x/run.sh", "(in run.sh.d/run.sh)"},
		{"D=.\nX=a/pkg timeout 60 $D/pkg.d/pkg", "(in pkg.d/pkg)"},
		{"D=.\n${D}/ok.sh sub/d.sh", ""},
		{"D=.\nenv X=a/pkg $D/pkg.d/pkg", "(in pkg.d/pkg)"},
		{"$(cat name)/d.sh", "left unread"},
		{"./test/test", ""},
		{"./test/test && ./ok.sh", ""},
		{"./test", ""},
		{`CMD="bash d.sh"; $CMD`, "(in d.sh)"},
		{`CMD="bash ok.sh"; $CMD x`, ""},
		{"CMD=\"bash d.sh\"\n. ./rc\n$CMD", "(in d.sh)"},
		{"CMD='true; ./d.sh'\neval \"$CMD\"", "(in d.sh)"},
		{"CMD='./d.sh'\neval \"$CMD\"", "(in d.sh)"},
		{"CMD='./ok.sh'\neval \"$CMD\"", ""},
	})
}

// TestShellMakefile: make hands its shell a recipe after a tab or a ;, with
// the variables and the defines put in and without the signs before it.
func TestShellMakefile(t *testing.T) {
	r := shellFormRunner(t)
	for name, c := range map[string]struct{ text, want, args string }{
		"semicolon":           {text: "all: ; ./d.sh\n", want: "(in d.sh)"},
		"semicolon-bash":      {text: "all: ok.sh ; @bash d.sh\n", want: "(in d.sh)"},
		"semicolon-ok":        {text: "all: ; bash ok.sh\n"},
		"double-colon":        {text: "all:: ; X=1 ./d.sh\n", want: "(in d.sh)"},
		"define":              {text: "define X\n./d.sh\nendef\nall:\n\t$(X)\n", want: "(in d.sh)"},
		"define-prefixed":     {text: "define X =\n@true\n-@bash d.sh\nendef\nall: ; $(X)\n", want: "(in d.sh)"},
		"define-call":         {text: "define run\n@bash $(1)\nendef\nall:\n\t$(call run,d.sh)\n", want: "(in d.sh)"},
		"define-call-ok":      {text: "define run\n@bash $(1)\nendef\nall:\n\t$(call run,ok.sh)\n"},
		"define-template":     {text: "define rule\n$(1):\n\t./d.sh\nendef\n$(eval $(call rule,a))\n", want: "(in d.sh)"},
		"define-call-target":  {text: "define run\n@bash $@ $(1)\nendef\nd.sh:\n\t$(call run,x)\n", want: "(in d.sh)"},
		"define-call-nested":  {text: "define run\n@bash $(1)\nendef\nall:\n\t$(call run,$(if $(filter x,y z),ok.sh,d.sh))\n", want: "(in d.sh)"},
		"define-text":         {text: "define HELP\nUse $(1) as \"x\nendef\nall: ; bash ok.sh\n"},
		"quiet":               {text: "Q=@\nall:\n\t$(Q)bash d.sh\n", want: "(in d.sh)"},
		"quiet-path":          {text: "Q=@\nall:\n\t$(Q)./d.sh\n", want: "(in d.sh)"},
		"quiet-ok":            {text: "Q=@\nall:\n\t$(Q)./ok.sh\n\t$(Q)bash ok.sh\n"},
		"quiet-unset":         {text: "all:\n\t$(Q)bash d.sh\n", want: "(in d.sh)"},
		"quiet-unset-ok":      {text: "all:\n\t$(Q)./ok.sh\n"},
		"call-quiet-unset":    {text: "run = echo run; $(1)\nall:\n\t$(call run,$(Q)bash d.sh)\n", want: "(in d.sh)"},
		"call-quiet-unset-ok": {text: "run = echo run; $(1)\nall:\n\t$(call run,$(Q)bash ok.sh)\n"},
		"call-quiet-set":      {text: "Q=@\nrun = $(1)\nall:\n\t$(call run,$(Q)bash d.sh)\n", want: "(in d.sh)"},
		"call-shell-variable": {text: "S = ok.sh\nrun = $(1)\nall:\n\t$(call run,S=d.sh; bash $$S)\n", want: "(in d.sh)"},
		"quiet-conditional":   {text: "ifeq ($(V),1)\nQ :=\nelse\nQ := @\nendif\nall:\n\t$(Q)bash d.sh\n", want: "(in d.sh)"},
		"quiet-if":            {text: "Q = $(if $(V),,@)\nall:\n\t$(Q)bash ok.sh\n\t$(Q)bash d.sh\n", want: "(in d.sh)"},
		"if-argument":         {text: "all:\n\tbash $(if $(CI),ok.sh,d.sh)\n", want: "(in d.sh)"},
		"if-argument-ok":      {text: "all:\n\tbash $(if $(CI),ok.sh,./ok.sh)\n"},
		"signs":               {text: "all:\n\t-+@ ./d.sh\n", want: "(in d.sh)"},
		"variable":            {text: "S := d.sh\nall:\n\tbash $(S)\n", want: "(in d.sh)"},
		"variable-ok":         {text: "S := ok.sh\nall:\n\tbash ${S}\n"},
		"variable-command":    {text: "RUN = bash d.sh\nall:\n\t$(RUN)\n", want: "(in d.sh)"},
		"variable-two":        {text: "ifdef CI\nS = ok.sh\nelse\nS = d.sh\nendif\nall:\n\tbash $(S)\n", want: "(in d.sh)"},
		"variable-target":     {text: "all: S = d.sh\nall:\n\tbash $(S)\n", want: "(in d.sh)"},
		"variable-append":     {text: "RUN = bash\nRUN += d.sh\nall: ; $(RUN)\n", want: "(in d.sh)"},
		"variable-argument":   {text: "S = ok.sh\nall:\n\tbash $(S)\n", want: "(in d.sh)", args: "S=d.sh"},
		"argument-ok":         {text: "S = d.sh\nall:\n\tbash $(S)\n", args: "S=ok.sh"},
		"variable-loop":       {text: "A = $(B)$(B)$(B)\nB = $(A)$(A)$(A)\nall:\n\tbash $(A)\n", want: "left unread"},
		"variable-unknown":    {text: "all:\n\tbash $(S)\n", want: "left unread"},
		"variable-shell":      {text: "X != ./d.sh\nall: ; true\n", want: "(in d.sh)"},
		"shell-function":      {text: "X := $(shell ./d.sh)\nall: ; echo $(X)\n", want: "(in d.sh)"},
		"shell-function-ok":   {text: "X := $(shell ls *.go)\nD := $(shell pwd)\nall: ; bash $(D)/ok.sh\n"},
		"other-function":      {text: "all:\n\t$(foreach s,d.sh,bash d.sh;)\n", want: "(in d.sh)"},
		"target-name":         {text: "d.sh:\n\tbash $@\n", want: "(in d.sh)"},
		"first-prerequisite":  {text: "all: d.sh ok.sh\n\tbash $<\n", want: "(in d.sh)"},
		"target-conditional":  {text: "d.sh:\nifeq \"x\" \"a:b\"\n\tbash $@\nendif\n", want: "(in d.sh)"},
		"pattern":             {text: "%.sh:\n\tbash $@\n", want: "left unread"},
		"pattern-ok":          {text: "%.o: %.c\n\tcc -o $@ $<\n"},
		"one-shell":           {text: ".ONESHELL:\nall:\n\tcd sub\n\t./in-sub.sh\n", want: "(in sub/in-sub.sh)"},
		"other-prefix":        {text: ".RECIPEPREFIX = +\nall:\n+bash d.sh\n", want: "(in d.sh)"},
		"include":             {text: "include rules.mk\n", want: "(in d.sh)"},
		"include-words":       {text: "include docker.mk\n", want: "(in docker.mk)"},
		"include-directory":   {text: "include sub\nall: ; bash ok.sh\n"},
		"include-missing":     {text: "-include missing.mk $(DEPS)\nall: ; bash ok.sh\n"},
		"comment":             {text: "# all: ; ./d.sh\n# $(shell ./d.sh)\nall: ok.sh # ; ./d.sh\n\tbash ok.sh\n"},
		"loop-ok":             {text: "all:\n\t@for f in a b; do \\\n\t\techo $$f; \\\n\tdone\n"},
		"submake":             {text: "all:\n\t$(MAKE) -C quiet-sub\n", want: "(in d.sh)"},
	} {
		writeTestFile(t, filepath.Join(r.Root, name+".mk"), c.text)
		t.Run(name, func(t *testing.T) {
			step := config.Step{Argv: append([]string{"make", "-f", name + ".mk"}, strings.Fields(c.args)...)}
			writeTestFile(t, filepath.Join(r.Root, "rules.mk"), "S := d.sh\nrule: ; bash $(S)\n")
			writeTestFile(t, filepath.Join(r.Root, "docker.mk"), "rule: ; docker ps\n")
			writeTestFile(t, filepath.Join(r.Root, "quiet-sub", "Makefile"), "all:\n\tbash ../d.sh\n")
			checkShellStep(t, r, step, c.want)
		})
	}
}

// TestShellCurrentDirectory: $(pwd) is the directory the script was in when it
// asked, whatever cd comes after it.
func TestShellCurrentDirectory(t *testing.T) {
	r := shellFormRunner(t)
	writeTestFile(t, filepath.Join(r.Root, "run-first.sh"), "cd \"$X\"\nbash \"$1\"\n")
	checkShellCases(t, r, []shellCase{
		{`root=$(pwd); (cd "$X" && bash "$root/ok.sh")`, ""},
		{`root=$(pwd); (cd "$X" && bash "$root/d.sh")`, "(in d.sh)"},
		{"root=\"$PWD\"\ncd \"$X\"; \"$root/d.sh\"", "(in d.sh)"},
		{"root=\"$PWD\"\ncd \"$X\"; \"$root/ok.sh\"", ""},
		{"root=${PWD}\ncd \"$X\"; . \"$root/d.sh\"", "(in d.sh)"},
		{`root=$(pwd)/sub; cd "$X"; bash "$root/in-sub.sh"`, "(in sub/in-sub.sh)"},
		{`root=$(pwd); cd "$X"; cd "$root/sub"; bash ./in-sub.sh`, "(in sub/in-sub.sh)"},
		{`root=$(pwd); cd "$X"; cd "$root"; bash ok.sh`, ""},
		{`root=$(pwd); cd "$X"; env -C "$root/sub" bash in-sub.sh`, "(in sub/in-sub.sh)"},
		{"root=$(pwd)\ncd \"$X\"; bash -c \"bash $root/d.sh\"", "(in d.sh)"},
		{"root=$(pwd)\ncd \"$X\"; bash -c \"bash $root/ok.sh\"", ""},
		{`root=$(pwd); bash run-first.sh "$root/d.sh"`, "(in d.sh)"},
		{`root=$(pwd); bash run-first.sh "$root/ok.sh"`, ""},
		{`cd sub; root=$(pwd); cd "$X"; bash "$root/in-sub.sh"`, "(in sub/in-sub.sh)"},
		{`cd "$X"; root=$(pwd); bash "$root/ok.sh"`, "left unread"},
		{`cd "$X"; root=$(pwd); cd sub; bash "$root/ok.sh"`, "left unread"},
		{`(cd "$X"); root=$(pwd); cd "$Y"; bash "$root/ok.sh"`, ""},
		{`cd "$X" && bash "$(pwd)/ok.sh"`, "left unread"},
		{"r1=$(pwd)\ncd sub\nr2=$(pwd)\ncd \"$X\"\nbash \"$r1/ok.sh\"\nbash \"$r2/in-sub.sh\"", "(in sub/in-sub.sh)"},
		{`bash "$PWD/ok.sh"`, ""},
		{`[ -z "$X" ] || cd sub; bash d.sh`, "(in d.sh)"},
		{"r=$(pwd)\ncd sub\n[ -z \"$X\" ] || cd \"$r/other\"\nbash in-sub.sh", "(in sub/in-sub.sh)"},
		{`[ -z "$X" ] || cd sub; bash in-sub.sh`, "(in sub/in-sub.sh)"},
	})
}

// TestShellChainedVariables: a variable made of others has their values.
func TestShellChainedVariables(t *testing.T) {
	r := shellFormRunner(t)
	var doubled strings.Builder
	doubled.WriteString("V0=x\n")
	for i := range 60 {
		fmt.Fprintf(&doubled, "V%d=\"$V%d$V%d\"\n", i+1, i, i)
	}
	checkShellCases(t, r, []shellCase{
		{"HERE=.\nS=\"$HERE/d.sh\"\nbash \"$S\"", "(in d.sh)"},
		{"HERE=.\nS=\"$HERE/ok.sh\"\nbash \"$S\"", ""},
		{"root=$(pwd)\nD=\"$root/sub\"\nS=$D/in-sub.sh\ncd \"$X\"\nbash \"$S\"", "(in sub/in-sub.sh)"},
		{"root=$(pwd)\nD=sub\nS=\"$root/$D/in-sub-ok.sh\"\ncd \"$X\"\nbash \"$S\"", ""},
		{"S=\"$HERE/ok.sh\"\nHERE=.\nbash \"$S\"", "left unread"},
		{"S=\"x$PWD/ok.sh\"\nbash \"$S\"", "left unread"},
		{"S=\"$S/ok.sh\"\nbash \"$S\"", "left unread"},
		{doubled.String() + "bash \"$V60\"", "left unread"},
		{doubled.String() + "bash \"$V3\"", ""},
	})
}

// TestShellPrintedWords: a > in what echo prints is no redirection.
func TestShellPrintedWords(t *testing.T) {
	r := shellFormRunner(t)
	checkShellCases(t, r, []shellCase{
		{`echo "usage: x.sh <name> -- <command> [arguments]" >&2`, ""},
		{`usage() { echo 'x.sh <name> file' >&2; exit 2; }`, ""},
		{`printf '%s <- %s -> x\n' a b`, ""},
		{`echo a "b > c"; go vet ./...`, ""},
		{`echo "usage: <name>" > out`, "writes out"},
		{`echo "<name> x"; go vet ./... > out`, "writes out"},
		{`echo "$(go vet ./... > out)"`, "writes out"},
		{`echo a; eval "go vet ./... > out"`, ""},
		{`bash -c "go vet ./... > out"`, "writes out"},
	})
}

// TestShellLintModules: a step that calls a wrapper of the tree by the path it
// took before it went into each module goes to the host.
func TestShellLintModules(t *testing.T) {
	r := shellFormRunner(t)
	writeTestFile(t, filepath.Join(r.Root, "tools", "notice.sh"), `#!/usr/bin/env bash
set -uo pipefail
usage() { echo "usage: notice.sh <name> -- <command> [arguments]" >&2; exit 2; }
[ "$#" -ge 3 ] && [ "$2" = -- ] || usage
name=$1
shift 2
out=${NOTICE_OUT:-/dev/stderr}
"$@" &
pid=$!
trap 'kill "$pid" 2>/dev/null' TERM
wait "$pid" || echo "$name: failed" >> "$out"
`)
	step := config.Step{Shell: `root=$(pwd); rc=0
mods=$(find tools -name go.mod | sort)
for m in $mods; do d=$(dirname "$m"); (cd "$d" && bash "$root/tools/notice.sh" "lint $d" -- lint-tool run --concurrency 4 ./...) || rc=1; done
exit $rc`}
	checkShellStep(t, r, step, "")
	writeTestFile(t, filepath.Join(r.Root, "tools", "notice.sh"), "shift 2\n\"$@\"\nbash ./d.sh\n. \"$root/lib.sh\"\ndocker ps\n")
	checkShellStep(t, r, step, "(in tools/notice.sh)")
}

// TestShellOnlyRegularFiles: what has its data for the command that opens it
// is not opened.
func TestShellOnlyRegularFiles(t *testing.T) {
	r := shellFormRunner(t)
	if err := syscall.Mkfifo(filepath.Join(r.Root, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(r.Root, "include.mk"), "include pipe\n")
	writeTestFile(t, filepath.Join(r.Root, "include-dev.mk"), "-include /dev/fd/7\n")
	writeTestFile(t, filepath.Join(r.Root, "include-null.mk"), "include /dev/null\nall: ; true\n")
	checkShellCases(t, r, []shellCase{
		{". /dev/stdin", "left unread"},
		{"source /dev/stdin <<EOF\n./ok.sh\nEOF", ""},
		{"source /dev/stdin <<EOF\n./d.sh\nEOF", "(in d.sh)"},
		{". /dev/stdin < d.sh", "(in d.sh)"},
		{"bash /dev/stdin < d.sh", "(in d.sh)"},
		{"bash < /dev/stdin", "left unread"},
		{"source /dev/fd/3 3< ok.sh", "left unread"},
		{". /proc/self/fd/0", "left unread"},
		{". /proc/self/fd/7", "left unread"},
		{"bash /proc/self/fd/7", "left unread"},
		{"bash /dev/fd/7", "left unread"},
		{". ./pipe", "left unread"},
		{"bash pipe", "left unread"},
		{"./pipe", "left unread"},
		{"bash < pipe", "left unread"},
		{"python3 pipe", "left unread"},
		{"make -f pipe", "left unread"},
		{"make -f /dev/stdin", "left unread"},
		{"make -f -", "left unread"},
		{"make -f include.mk", "left unread"},
		{"make -f include-dev.mk", "left unread"},
		{"make -f include-null.mk", ""},
		{". /dev/null", ""},
		{"bash --rcfile /dev/null -i ok.sh", ""},
		{"bash ./sub", ""},
	})
}

// TestInterpreterInlineCode: the code of a one-line program is no file.
func TestInterpreterInlineCode(t *testing.T) {
	r := shellFormRunner(t)
	writeTestFile(t, filepath.Join(r.Root, "call.txt"), "system(\"bash d.sh\")\n")
	checkShellCases(t, r, []shellCase{
		{`perl -ne 'print $F[0]' f`, ""},
		{`perl -lane 'print $F[0]' f`, ""},
		{`perl -pe 's/a$/b/' f`, ""},
		{`perl -we 'print $x'`, ""},
		{`perl -0777 -ne 'print $x' f`, ""},
		{`perl -0pe 's/a$/b/' f`, ""},
		{`perl -MFile::Spec -E 'say $x'`, ""},
		{`perl -F: -lane 'print $F[0]' f`, ""},
		{`perl -I lib -e 'print $x'`, ""},
		{`ruby -ne 'puts $_' f`, ""},
		{`ruby -rjson -e 'puts $x'`, ""},
		{`ruby -r json -ane 'puts $F' f`, ""},
		{`python3 -uc 'print("$x")'`, ""},
		{`python3 -Ic 'print("$x")'`, ""},
		{`python3 -W error -c 'print("$x")'`, ""},
		{`python3 -Im pytest "$X"`, ""},
		{`python3 -Im "$X"`, ""},
		{"node -pe '`${a}`'", ""},
		{"node --eval='`${a}`' \"$X\"", ""},
		{"node -r ./x.js -p '`${a}`'", ""},
		{`perl call.txt`, "(in d.sh)"},
		{`perl -w -I lib call.txt`, "(in d.sh)"},
		{`perl -MEnglish call.txt`, "(in d.sh)"},
		{`ruby -W0 call.txt`, "(in d.sh)"},
		{`ruby -r ./x.rb call.txt`, "(in d.sh)"},
		{`ruby --encoding utf-8 call.txt`, "(in d.sh)"},
		{`ruby --encoding=utf-8 call.txt`, "(in d.sh)"},
		{`python3 -uB call.txt`, "(in d.sh)"},
		{`python3 -Wd -X dev call.txt`, "(in d.sh)"},
		{`python3 -W ignore call.txt`, "(in d.sh)"},
		{`python3 -uX dev call.txt`, "(in d.sh)"},
		{`node --require ./x.js call.txt`, "(in d.sh)"},
		{`python3 -u "$X"`, "left unread"},
	})
}

// TestInterpreterProgramPlace: the value of an option is no program, and the
// program may stand in the word that ends a group of letters.
func TestInterpreterProgramPlace(t *testing.T) {
	r := shellFormRunner(t)
	for _, file := range []string{"call.txt", "0", "value"} {
		writeTestFile(t, filepath.Join(r.Root, file), "system(\"bash d.sh\")\n")
	}
	writeTestFile(t, filepath.Join(r.Root, "plain.txt"), "x\n")
	checkShellCases(t, r, []shellCase{
		{`ruby -X dir call.txt`, "(in d.sh)"},
		{`ruby -X value plain.txt`, ""},
		{`perl -de 0`, ""},
		{`node --title value plain.txt`, ""},
		{`node --env-file-if-exists value plain.txt`, ""},
	})
}

// TestInterpreterOptionVariable: the letters of a variable's name in an option
// are no options, whatever the name.
func TestInterpreterOptionVariable(t *testing.T) {
	r := shellFormRunner(t)
	writeTestFile(t, filepath.Join(r.Root, "call.txt"), "system(\"bash d.sh\")\n")
	cases := []shellCase{
		{`node -$X call.txt`, "(in d.sh)"},
		{`perl -M$X call.txt`, "(in d.sh)"},
		{`perl -I"$e/lib" call.txt`, "(in d.sh)"},
		{`perl -w"${e:-X}" call.txt`, "(in d.sh)"},
		{"ruby -W`e` call.txt", "(in d.sh)"},
		{`ruby -W$(e) call.txt`, "(in d.sh)"},
		{`python3 -W$X call.txt`, "(in d.sh)"},
		{`perl -${X}e 'system("docker ps")'`, "docker"},
		{`perl -e "$X"`, ""},
		{`perl -e$X call.txt`, ""},
		{`python3 -c "$X"`, ""},
		{`python3 -Im "$X"`, ""},
		{`ruby -W$X -- -$X`, "left unread"},
		{`perl -I$X -ne 'print $F[0]' f`, ""},
		{`perl -F'$' -lane 'print $F[0]' f`, ""},
		{`node -r$X -e 'x()'`, ""},
		// The variable may hold an option with a value.
		{`ruby -$r json call.txt`, "(in d.sh)"},
		{`perl -w$name lib call.txt`, "(in d.sh)"},
		{`node -$name ./x.js call.txt`, "(in d.sh)"},
		{`node --$name ./x.js call.txt`, "(in d.sh)"},
		{`python3 -$X dev call.txt`, "(in d.sh)"},
		{`ruby -$X json -w$X lib call.txt`, "left unread"},
		{`ruby -W${X}/r call.txt`, "(in d.sh)"},
		{`perl -${I}e call.txt`, "(in d.sh)"},
		{`perl -${X}e 'print 1'`, "left unread"},
		{`python3 -"u$X" call.txt`, "(in d.sh)"},
		{`python3 -u''$X call.txt`, "(in d.sh)"},
		{`python3 -u${X:-${Y}} call.txt`, "(in d.sh)"},
		{`python3 -u$((X+1)) call.txt`, "(in d.sh)"},
		{`ruby -W$(f "$(g)" -e) call.txt`, "(in d.sh)"},
	}
	for _, name := range []string{"X", "C", "E", "I", "r", "e", "name"} {
		for _, command := range []string{"ruby -$", "ruby -W$", "ruby -K$", "ruby -d$", "perl -w$", "python3 -$", "python3 -u$"} {
			cases = append(cases, shellCase{command + name + " call.txt", "(in d.sh)"})
		}
	}
	checkShellCases(t, r, cases)
	for _, text := range []string{
		`python3 -$X 'import os; os.system("docker ps")'`, `ruby -$X 'system("docker ps")'`, `node -$e 'execSync("docker ps")'`,
	} {
		if why, err := r.containerHere(config.Step{Shell: text}, r.Root, nil); err != nil || why == "" {
			t.Errorf("containerHere(%s) = %q, %v, want its container", text, why, err)
		}
	}
}

// TestShellOtherArguments: the arguments of a program are no command it
// starts; "$@" of a script is the command its caller gives.
func TestShellOtherArguments(t *testing.T) {
	r := shellFormRunner(t)
	for file, text := range map[string]string{
		"run-args.sh":    "exec \"$@\"\n",
		"run-shifted.sh": "shift\n\"$@\"\n",
		"grep.py":        "import subprocess\nsubprocess.run([\"grep\", \"-n\", \"bash\", \"d.sh\"])\nos.system(\"grep -n bash d.sh\")\n",
		"note.py":        "note = \"./d.sh is old\"\n",
		"list.py":        "cmd = [\"/bin/bash\", \"d.sh\"]\n",
		"string.py":      "cmd = \"timeout 60 bash d.sh\"\n",
		"call.rb":        "system \"bash\", \"d.sh\"\n",
	} {
		writeTestFile(t, filepath.Join(r.Root, file), text)
	}
	checkShellCases(t, r, []shellCase{
		{"shellcheck -s bash d.sh", ""},
		{"shellcheck -s sh ./d.sh", ""},
		{"grep -n bash d.sh", ""},
		{"echo sh d.sh", ""},
		{"./ok.sh bash d.sh", ""},
		{"bash run-args.sh grep -n bash d.sh", ""},
		{"bash run-args.sh timeout 60 bash d.sh", "(in d.sh)"},
		{"bash run-shifted.sh name ./d.sh", "(in d.sh)"},
		{"bash run-shifted.sh name bash d.sh", "(in d.sh)"},
		{"\"$X\" bash d.sh", "(in d.sh)"},
		{"\"$X\" -n bash d.sh", "(in d.sh)"},
		{"\"$X\" name bash d.sh", ""},
		{"xargs bash d.sh < list", "(in d.sh)"},
		{"python3 grep.py", ""},
		{"python3 note.py", ""},
		{"python3 list.py", "(in d.sh)"},
		{"python3 string.py", "(in d.sh)"},
		{"ruby call.rb", "(in d.sh)"},
	})
}

// TestShellManyVariables: the text is looked through once, not for each
// variable: reading it takes a few times what parsing it does.
func TestShellManyVariables(t *testing.T) {
	root := t.TempDir()
	var text strings.Builder
	text.WriteString(". ./lib\n")
	for i := range 2000 {
		fmt.Fprintf(&text, "V%d=a\necho \"$V%d\"\n", i, i)
	}
	writeTestFile(t, filepath.Join(root, "lib"), "true\n")
	writeTestFile(t, filepath.Join(root, "x.sh"), text.String())
	r := &Runner{Root: root, Config: &config.Config{}, Stderr: io.Discard, remoteHeavy: &config.RemoteHeavy{Host: "hostA"}}
	start := time.Now()
	for range 3 {
		if _, err := shellcmd.Calls(text.String()); err != nil {
			t.Fatal(err)
		}
		if _, err := shellcmd.Assigns(text.String()); err != nil {
			t.Fatal(err)
		}
	}
	parsing := time.Since(start) / 3
	start = time.Now()
	checkShellStep(t, r, config.Step{Argv: []string{"bash", "x.sh"}}, "")
	if reading := time.Since(start); reading > 20*parsing {
		t.Fatalf("reading took %s, parsing %s", reading, parsing)
	}
}
