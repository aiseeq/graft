package tasks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
)

// TestShellWrites: a redirection to a file keeps the step here wherever the
// shell takes it from, and only a redirection does.
func TestShellWrites(t *testing.T) {
	r := shellFormRunner(t)
	checkShellCases(t, r, []shellCase{
		// Every operator that opens a file to write.
		{"date > out", "writes out"},
		{"date >> out", "writes out"},
		{"date >| out", "writes out"},
		{"date &> out", "writes out"},
		{"date &>> out", "writes out"},
		{"date >& out", "writes out"},
		{"date <> out", "writes out"},
		{"date 2> out", "writes out"},
		{"date {fd}> out", "writes out"},
		{"> out", "writes out"},
		{"date > 'out'", "writes out"},
		{"date > \"out/$X\"", "writes out/$X"},
		// What leaves no file.
		{"date > /dev/null", ""},
		{"date &> /dev/null", ""},
		{"date > \"/dev/null\" 2>&1", ""},
		{"date >&2", ""},
		{"date 2>&-", ""},
		{"date 2>&1-", ""},
		{"date > \"$X\"", ""},
		{"cat < list", ""},
		{"cat <<< list", ""},
		{"cat <<EOF\na\nEOF", ""},
		// Around any command.
		{"{ date; } > out", "writes out"},
		{"(date) > out", "writes out"},
		{"for x in a; do date; done > out", "writes out"},
		{"if true; then date; fi > out", "writes out"},
		{"f() { date; } > out", "writes out"},
		{"x=$(date > out)", "writes out"},
		{"cat <(date > out)", "writes out"},
		{"a[$(date > out)]=1", "writes out"},
		{"echo a > $'out'", "writes out"},
		{"date | sort > out", "writes out"},
		{"date | tee /dev/null out", "writes out"},
		{"date | tee -a out", "writes out"},
		{"date | tee -a /dev/null", ""},
		{"date | tee /dev/stderr", ""},
		{"date | tee \"$X\"", ""},
		{"X=log\ndate | tee \"$X\"; date > \"$X\"", ""},
		{"cat <<EOF > out\na\nEOF", "writes out"},
		{"cat <<EOF\n$(date > out)\nEOF", "writes out"},
		// Beside quotes of any kind.
		{"bash -c 'echo a' > out", "writes out"},
		{"bash -c 'go vet ./...; echo done' > out", "writes out"},
		{"timeout 5 sh -c 'echo a' > out", "writes out"},
		{"xargs -I{} sh -c 'echo {}' > out", "writes out"},
		{`find . -exec sh -c 'echo "$1"' _ {} \; > out`, "writes out"},
		{"eval 'echo a' > out", "writes out"},
		{"trap 'echo bye' EXIT; go vet ./... > out", "writes out"},
		{"bash -c 'echo a'\ndate > out", "writes out"},
		{`echo $'a\'b' > out`, "writes out"},
		{`echo "a" b > out`, "writes out"},
		{`echo "it's" > out`, "writes out"},
		{`echo "a # b" > out`, "writes out"},
		{`echo ${x#a} > out`, "writes out"},
		{"echo a # it's\ndate > out", "writes out"},
		// The text a shell runs.
		{"sh -c 'date > out'", "writes out"},
		{`sh -c "date > out"`, "writes out"},
		{"timeout 5 sh -c 'date > out'", "writes out"},
		{"sh -c \"sh -c 'date > out'\"", "writes out"},
		{"eval 'date > out'", "writes out"},
		{"eval date '>' out", "writes out"},
		{"trap 'date > out' EXIT", "writes out"},
		{"trap -- 'date > out' EXIT", "writes out"},
		{"CMD='date > out'\neval \"$CMD\"", "writes out"},
		{"CMD='date > out'\nsh -c \"$CMD\"", "writes out"},
		{"sh <<'EOF'\ndate > out\nEOF", "writes out"},
		{"sh <<< 'date > out'", "writes out"},
		{"sh -c 'sh -c \"$1\"' _ 'date > out'", "writes out"},
		{"\"$X\" sh -c 'date > out'", "writes out"},
		{"sh -c 'echo \"a > b\"'", ""},
		{"timeout 5 sh -c 'echo \"a > b\"'", ""},
		{"trap 'echo \"a > b\"' EXIT", ""},
		{"eval 'echo \"a > b\"'", ""},
		{"eval echo '\"a > b\"'", ""},
		{"exec > >(cat)", ""},
		{"echo a > 1", "writes 1"},
		{"trap 'rm -f \"$tmp\" > /dev/null' EXIT", ""},
	})
}

// TestShellWriteWords: a > within a word redirects nothing when the word is
// compared or goes to the screen; another program may run it or write by it.
func TestShellWriteWords(t *testing.T) {
	r := shellFormRunner(t)
	checkShellCases(t, r, []shellCase{
		{`echo "usage: x <name> -- <command>"`, ""},
		{`echo "usage: x <name> -- <command>" >&2`, ""},
		{`timeout 5 echo "a > b"`, ""},
		{`echo "a > b" | grep a`, ""},
		{`echo "$(printf 'a > %s' b)"`, ""},
		{"cat <<EOF\nusage: x <name> -- <command>\nEOF", ""},
		{"{ echo 'a > b'; } 2> /dev/null", ""},
		{`[[ "$a" > "b" ]]`, ""},
		{`[[ $a =~ "x > y" ]]`, ""},
		{`[ "$a" = "b -> c" ]`, ""},
		{`if (( a > b && c >= d )); then :; fi`, ""},
		{`x=$((a > b))`, ""},
		{"echo a # date > out", ""},
		// Text that another program gets.
		{`awk '{ print > "out" }' list`, "writes out"},
		{`perl -e 'open(F, "> out")'`, "writes out"},
		{"ls | parallel 'date > out'", "writes out"},
		{"ls | parallel echo {} '>' out", "writes out"},
		{"args=(echo {} '>' out)\nls | parallel \"${args[@]}\"", "writes out"},
		{"echo() { parallel \"$@\"; }; echo 'date > out'", "writes out"},
		{"f() { echo 'date > out'; }; f | parallel", "writes out"},
		{"f() { echo 'a > b'; }; f | cat", ""},
		{"c=('date > out'); ls | parallel \"${c[0]}\"", "writes out"},
		{"for c in 'date > out'; do ls | parallel \"$c\"; done", "writes out"},
		{"{ true | echo 'date > out'; } > \"$tmp\"", "writes out"},
		{"echo 'date > out' | { parallel; cat; }", "writes out"},
		{"parallel <<< 'date > out'", "writes out"},
		{"ls | parallel \"date > out\"", "writes out"},
		{"ls | parallel \"${X:-date > out}\"", "writes out"},
		{"watch echo 'date > out'", "writes out"},
		{"ls | xargs echo 'a > b'", ""},
		{"echo 'a > b' >&\"$fd\"", ""},
		{"sh <<'EOF'\necho 'a > b'\nEOF", ""},
		{"flock list sh -c 'echo \"a > b\"'", ""},
		{"trap \"echo 'a > b' $X\" EXIT", ""},

		{"python3 - <<EOF\nos.system('date > out')\nEOF", "writes out"},
		{"CMD='date > out' ./ok.sh", "writes out"},
		{"CMD='date > out'\nls | parallel \"$CMD\"", "writes out"},
		{": ${CMD:='date > out'}; ls | parallel \"$CMD\"", "writes out"},
		{"cmd=(parallel 'date > out')\n\"${cmd[@]}\"", "writes out"},
		{"ls | parallel \"$(echo 'date > out')\"", "writes out"},
		{"echo 'date > out' | parallel", "writes out"},
		{"{ echo 'date > out'; } | parallel", "writes out"},
		{"cat <<EOF | parallel\ndate > out\nEOF", "writes out"},
		{"echo 'date > out' > \"$tmp\"; . \"$tmp\"", "writes out"},
		{"{ echo 'date > out'; } > \"$tmp\"; . \"$tmp\"", "writes out"},
		{"x=$(echo 'date > out'); ls | parallel \"$x\"", "writes out"},
		{"parallel < <(echo 'date > out')", "writes out"},
	})
	for _, c := range []struct {
		argv []string
		want string
	}{
		{[]string{"echo", "a", ">", "out"}, ""},
		{[]string{"sh", "-c", "date > out"}, "writes out"},
		{[]string{"sh", "-c", "echo 'a > b'"}, ""},
		{[]string{"xvfb-run", "sh", "-c", "date > out"}, "writes out"},
		{[]string{"parallel", "echo", ">", "out"}, "writes out"},
		{[]string{"echo", "a # ~/x"}, ""},
	} {
		t.Run(strings.Join(c.argv, " "), func(t *testing.T) { checkShellStep(t, r, config.Step{Argv: c.argv}, c.want) })
	}
}

// TestShellWritesUnparsed: in a text the parser refuses every > counts.
func TestShellWritesUnparsed(t *testing.T) {
	r := shellFormRunner(t)
	writeTestFile(t, filepath.Join(r.Root, "call.py"), "import subprocess\nsubprocess.run(\"date > out\", shell=True)\n")
	writeTestFile(t, filepath.Join(r.Root, "write.mk"), "all:\n\t@date > out\n")
	checkShellCases(t, r, []shellCase{
		{"if date > out", "writes out"},
		{"python3 call.py", "writes out"},
		{"make -f write.mk", "writes out"},
	})
}

// TestShellCommentMarks: a # within a word begins no comment, so what comes
// after it counts.
func TestShellCommentMarks(t *testing.T) {
	r := shellFormRunner(t)
	checkShellCases(t, r, []shellCase{
		{`echo "step #1"; docker ps`, "runs docker"},
		{`echo "step # 1"; docker ps`, "runs docker"},
		{"echo 'a\n# b'; docker ps", "runs docker"},
		{"echo a # docker ps", ""},
		{"# docker ps\ngo vet ./... # docker ps", ""},
		{"# docker ps\ngo vet ./...", ""},
		{"sh -c '\n# docker ps\ngo vet ./...'", ""},
		{"cat <<EOF\n# docker ps\nEOF", ""},
		{`\docker ps`, "runs docker"},
		{`do'ck'er ps`, "runs docker"},
		{"cd ~; ls", "home directory"},
	})
}

// TestShellUnknownProgram: the command after a program only the run knows is
// read as started: the variable may hold a wrapper, or nothing.
func TestShellUnknownProgram(t *testing.T) {
	r := shellFormRunner(t)
	writeTestFile(t, filepath.Join(r.Root, "tool.py"), "import os\nos.system(\"bash d.sh\")\n")
	writeTestFile(t, filepath.Join(r.Root, "plain"), "#!/bin/sh\ndocker ps\n")
	writeTestFile(t, filepath.Join(r.Root, "data.txt"), "bash d.sh\n")
	writeTestFile(t, filepath.Join(r.Root, "marked"), "docker ps\n")
	for name, mode := range map[string]os.FileMode{"marked": 0o755, "data.txt": 0o644, "plain": 0o644} {
		if err := os.Chmod(filepath.Join(r.Root, name), mode); err != nil {
			t.Fatal(err)
		}
	}
	checkShellCases(t, r, []shellCase{
		{"$SUDO ./d.sh", "(in d.sh)"},
		{"$SUDO ./ok.sh", ""},
		{"$SUDO bash d.sh", "(in d.sh)"},
		{"$SUDO $NICE ./d.sh", "(in d.sh)"},
		{"$SUDO X=1 ./d.sh", "(in d.sh)"},
		{"X=1 $SUDO ./d.sh", "(in d.sh)"},
		{"${SUDO:-} ./d.sh", "(in d.sh)"},
		{"\"$SUDO\" \"${OPTS[@]}\" bash d.sh", "(in d.sh)"},
		{"$(command -v nice) ./d.sh", "(in d.sh)"},
		{"$(command -v nice) ./ok.sh", ""},
		{"\"$(which timeout)\" 60 ./d.sh", "(in d.sh)"},
		{"$TIMEOUT -k 5s 1.5m ./d.sh", "(in d.sh)"},
		{"$SUDO timeout 60 ./d.sh", "(in d.sh)"},
		{"$SUDO -u user ./d.sh", "(in d.sh)"},
		{"$SUDO -u user -- bash d.sh", "(in d.sh)"},
		{"$SUDO -u user cp d.sh sub/", ""},
		{"$SUDO ./plain", "(in plain)"},
		{"\"$SHELL_BIN\" d.sh", "(in d.sh)"},
		{"\"$PYTHON\" tool.py", "(in d.sh)"},
		{"\"$PYTHON\" -u tool.py x", "(in d.sh)"},
		{"\"$CAT\" data.txt", ""},
		{"\"$TOOL\" run d.sh", ""},
		{"$SUDO cp d.sh sub/", ""},
		{"$SUDO bash \"$X\"", "left unread"},
		{"$SUDO \"$X/run.sh\"", "left unread"},
		{"\"$GO\" test \"$X\"", ""},
		{"cd \"$X\"; $SUDO ./ok.sh", "left unread"},
		{"${Q}${V}bash d.sh", "(in d.sh)"},
		{"${Q}${V}bash ok.sh", ""},
		{"$Q\"$V\"./d.sh", "(in d.sh)"},
		{"${DIR}run.sh", "left unread"},
		{"${DIR}/run", ""},
		{"\"$BIN/timeout\" 60 ./d.sh", "(in d.sh)"},
		{"\"$BIN/tool\" ./d.sh", ""},
		{"\"$@\" ./d.sh", "(in d.sh)"},
		{"eval true ';' \"$X\"", "left unread"},
		{"ls | xargs -I{} sh -c {}", "left unread"},
		{"bash -c 'set --; bash \"$1\"' _ ok.sh", "left unread"},
		{"${X#./d.sh}", ""},
		{"$SUDO FOO=\"a b\" ./d.sh", "(in d.sh)"},
		{"\"$TOOL\" -o \"$OUT.sh\"", ""},
		{"readonly S=d.sh\n. ./rc\nbash \"$S\"", "(in d.sh)"},
		{"export S=d.sh\n. ./rc\nbash \"$S\"", "(in d.sh)"},
		{"S=$(cat name)\n. ./rc\nbash \"$S\"", "left unread"},
		{"S=$(bash ok.sh)\n. ./rc\nbash \"$S\"", "left unread"},
		{"$Q./'d.sh'", "(in d.sh)"},
		{"T=60\ncmd=./d.sh\ntimeout $T $cmd a", "(in d.sh)"},
		// Every value the text gives the variable is tried.
		{"RUN='bash ok.sh'\n[ -z \"$CI\" ] || RUN='bash d.sh'\n$RUN", "(in d.sh)"},
		{"RUN='bash ok.sh'\n[ -z \"$CI\" ] || RUN='bash ./ok.sh'\n$RUN", ""},
		{"T=\n[ -z \"$CI\" ] || T='timeout 60'\n$T ./d.sh", "(in d.sh)"},
		{"D=sub\n$D/in-sub.sh", "(in sub/in-sub.sh)"},
		{"D=sub\n$D/in-sub-ok.sh", ""},
		{"${X:-bash} d.sh", "(in d.sh)"},
		{"${X:=./d.sh}", "(in d.sh)"},
		{"${X:+bash d.sh}", "(in d.sh)"},
		{"\"$SH\" -c 'bash d.sh'", "(in d.sh)"},
		{"\"$SH\" -ec 'bash ok.sh'", ""},
		{"\"$PY\" -c 'import os; os.getcwd()'", ""},
		{"f() { \"$@\" ./d.sh; }; f nice", "(in d.sh)"},
		{"$SUDO ./marked", "(in marked)"},
		{"cmd=\"./d.sh\"\n$cmd", "(in d.sh)"},
		{"cmd=\"./d.sh\"; timeout 60 $cmd a", "(in d.sh)"},
		{"cmd=bash; cmd+=\" d.sh\"; $cmd", "(in d.sh)"},
		{"cmd='./ok.sh'; $cmd", ""},
		{"for s in ./ok.sh ./d.sh; do $s; done", "(in d.sh)"},
		{"for s in ./ok.sh; do $s; done", ""},
		// A command in an array.
		{"cmd=(bash d.sh); \"${cmd[@]}\"", "(in d.sh)"},
		{"cmd=(bash ok.sh); \"${cmd[@]}\"", ""},
		{"cmd=(bash -e d.sh --x); \"${cmd[@]}\" || exit 1", "(in d.sh)"},
		{"cmd=(./d.sh); \"${cmd[@]}\"", "(in d.sh)"},
		{"cmd=(./d.sh); ${cmd[*]}", "(in d.sh)"},
		{"cmd=(); cmd+=(./d.sh); \"${cmd[@]}\"", "(in d.sh)"},
		{"cmd=(timeout 60); cmd+=(bash); cmd+=(d.sh); \"${cmd[@]}\"", "(in d.sh)"},
		{"cmd=(bash); \"${cmd[@]}\" d.sh", "(in d.sh)"},
		{"cmd[0]=bash; cmd[1]=d.sh; \"${cmd[@]}\"", "(in d.sh)"},
		{"declare -a cmd=(./d.sh a); exec \"${cmd[@]}\"", "(in d.sh)"},
		{"f() { local cmd=(bash d.sh); timeout 60 \"${cmd[@]}\"; }; f", "(in d.sh)"},
		{"if true; then cmd=(bash ok.sh); else cmd=(bash d.sh); fi; \"${cmd[@]}\"", "(in d.sh)"},
		{"cmd=(\"$SUDO\" ./d.sh); \"${cmd[@]}\"", "(in d.sh)"},
		// What an argument holds is read as well.
		{"cmd=(bash d.sh); $SUDO \"${cmd[@]}\"", "(in d.sh)"},
		{"cmd=(bash ok.sh); $SUDO \"${cmd[@]}\"", ""},
		{"cmd=(bash d.sh); bash -c '\"$@\"' _ \"${cmd[@]}\"", "(in d.sh)"},
		{"cmd=(ok.sh); cmd=(d.sh); bash \"${cmd[@]}\"", "(in d.sh)"},
		{"CMD='bash d.sh'; $SUDO $CMD", "(in d.sh)"},
		{"CMD=bash; CMD='bash -e'; $SUDO $CMD d.sh", "(in d.sh)"},
		{"cmd=(sh -c 'bash d.sh'); $SUDO \"${cmd[@]}\"", "(in d.sh)"},
		{"X=\"it's\"; echo $X", ""},
		{"args=(generate ./...); go \"${args[@]}\"", "go generate"},
		{": ${CMD:=./d.sh}; $CMD", "(in d.sh)"},
		{"${CMD:-./d.sh}$Q", "(in d.sh)"},
		{"for s in ok.sh d.sh; do bash $s; done", "(in d.sh)"},
		{"for s in ok.sh; do bash $s; done", "left unread"},
		{"cmd=(.)\ncmd=(d.sh)\n\"${cmd[@]}\"", ""},
		{"cmd=(bash \"$X\"); \"${cmd[@]}\"", "left unread"},
		{"cmd=(\"${cmd[@]}\"); \"${cmd[@]}\"", ""},
		{"args=(d.sh); echo \"${args[@]}\"", ""},
	})
}

// TestShellMakePrefix: the same in a recipe, where a variable that is not set
// is mostly nothing.
func TestShellMakePrefix(t *testing.T) {
	r := shellFormRunner(t)
	for i, c := range []shellCase{
		{"$(Q)$(V)bash d.sh", "(in d.sh)"},
		{"@$(Q)$(V)bash d.sh", "(in d.sh)"},
		{"@$(Q)$(V)bash ok.sh", ""},
		{"$(Q)$(V)./d.sh", "(in d.sh)"},
		{"$(SUDO) ./d.sh", "(in d.sh)"},
		{"$(SUDO) ./ok.sh", ""},
		{"X=1 $(ENV) ./d.sh", "(in d.sh)"},
		{"$(T) ./d.sh", "(in d.sh)"},
		{"$(T) ./ok.sh", ""},
		{"$(firstword $(T) nice) ./d.sh", "(in d.sh)"},
		{"$(Q)bash $(S)", "left unread"},
		{"$(GO) test ./...", ""},
		{"$(BIN)/tool d.sh", ""},
	} {
		file := "prefix" + string(rune('a'+i)) + ".mk"
		writeTestFile(t, filepath.Join(r.Root, file), "T := $(shell command -v timeout)\nall:\n\t"+c.text+"\n")
		t.Run(c.text, func(t *testing.T) { checkShellStep(t, r, config.Step{Argv: []string{"make", "-f", file}}, c.want) })
	}
}

// TestShellMakeIncludeOnce: a Makefile is read once, however many lines and
// files include it.
func TestShellMakeIncludeOnce(t *testing.T) {
	r := shellFormRunner(t)
	writeTestFile(t, filepath.Join(r.Root, "loop.mk"), "include loop.mk loop.mk loop.mk\nall: ; bash d.sh\n")
	for i := range scriptDepthLimit + 1 {
		next := "tree" + string(rune('a'+i+1)) + ".mk"
		writeTestFile(t, filepath.Join(r.Root, "tree"+string(rune('a'+i))+".mk"), "include "+strings.Repeat(next+" ", 8)+"\n")
	}
	writeTestFile(t, filepath.Join(r.Root, "tree"+string(rune('a'+scriptDepthLimit+1))+".mk"), "all: ; bash d.sh\n")
	for _, file := range []string{"loop.mk", "treea.mk"} {
		t.Run(file, func(t *testing.T) {
			checkShellStep(t, r, config.Step{Argv: []string{"make", "-f", file}}, "(in d.sh)")
		})
	}
}
