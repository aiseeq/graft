package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readyExecHint(t *testing.T, out string) string {
	t.Helper()
	if strings.Count(out, "graft exec --heavy --") != 1 {
		t.Fatalf("want one ready command in\n%s", out)
	}
	_, line, ok := strings.Cut(out, "to run on ")
	line, _, _ = strings.Cut(line, "\n")
	_, line, found := strings.Cut(line, ": ")
	if !ok || !found {
		t.Fatalf("no line with the command in\n%s", out)
	}
	return line
}

func TestLogOutsideTreeHint(t *testing.T) {
	f, state := userRemoteRootRepo(t, "  none:\n    run: ['true']\n")
	log := filepath.Join(state, "test log")
	writeFile(t, filepath.Join(f.work, "check.sh"), "echo check\nexit 17\n")
	for _, tc := range []struct {
		name, command string
		flags         []string
	}{
		{"redirect", "sh check.sh > '" + log + "'", []string{"exec", "--heavy"}},
		{"local", "sh check.sh > '" + log + "'", []string{"exec", "--heavy", "--local"}},
		{"cd", "cd '" + f.work + "' && sh check.sh > '" + log + "'", []string{"exec", "--heavy"}},
		{"combined stderr", "sh check.sh > '" + log + "' 2>&1; rc=$?; exit $rc", []string{"exec", "--heavy"}},
		{"combined redirect", "sh check.sh &> '" + log + "'", []string{"exec", "--heavy"}},
		{"words", "sh check.sh 'a  b' \"it's\" > '" + log + "' 2>&1", []string{"exec", "--heavy"}},
		{"look at the log", "sh check.sh > '" + log + "' 2>&1; code=$?; if [ \"$code\" -ne 0 ]; then cat '" + log + "' | tail -1; else echo passed; fi; exit \"$code\"", []string{"exec", "--heavy"}},
		{"code of a step", "true; first=$?; sh check.sh > '" + log + "'; exit $((first + $?))", []string{"exec", "--heavy"}},
		{"steps beside", "set -euo pipefail; mkdir -p sub; cd . && rm -f '" + log + "' && sh check.sh > '" + log + "' || exit $(echo 17 | tail -1)", []string{"exec", "--heavy"}},
		{"other name", "sh check.sh > '" + log + "'; status=$?; exit $status", []string{"exec", "--heavy"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, code := f.graft("", append(tc.flags, "--", "bash", "-c", tc.command)...)
			if code != 17 || readFile(t, log) != "check\n" || !strings.Contains(out, "on this machine") {
				t.Fatalf("original exit %d\n%s", code, out)
			}
			if !strings.Contains(out, "--env NAME") {
				t.Errorf("nothing about the caller's variables in\n%s", out)
			}
			command := readyExecHint(t, out)
			writeFile(t, log, "old")
			out, code = f.exec(f.work, "", "bash", "-c", command)
			if code != 17 || !strings.Contains(out, "heavy, on ") || readFile(t, log) != "check\n" {
				t.Fatalf("%s: exit %d\n%s", command, code, out)
			}
			if strings.Contains(readFile(t, log), "graft:") {
				t.Fatalf("graft output leaked into log: %q", readFile(t, log))
			}
		})
	}
}

func TestLocalWithoutNeedPrintsCall(t *testing.T) {
	f, _ := userRemoteRootRepo(t, "  none:\n    run: ['true']\n")
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"spaces and quote", []string{"printf", "<%s>", "a 'word'"}, "<a 'word'>"},
		{"newline", []string{"printf", "<%s>", "a\nb"}, "<a\nb>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, code := f.graft("", append([]string{"exec", "--heavy", "--local", "--env", "READY_HINT_VALUE", "--"}, tc.args...)...)
			if code != 0 || !strings.Contains(out, "on this machine") {
				t.Fatalf("local exit %d\n%s", code, out)
			}
			command := readyExecHint(t, out)
			if !strings.Contains(command, "--env READY_HINT_VALUE") {
				t.Fatalf("--env was lost: %s", command)
			}
			if out, code := f.exec(f.work, "", "bash", "-c", command); code != 0 || !strings.Contains(out, "heavy, on ") || !strings.Contains(out, tc.want) {
				t.Fatalf("%s: exit %d\n%s", command, code, out)
			}
		})
	}
}

func TestReadyExecHintDoesNotPrintWhenUnsafe(t *testing.T) {
	f, state := userRemoteRootRepo(t, "  none:\n    run: ['true']\n")
	log := filepath.Join(state, "test log")
	writeFile(t, filepath.Join(f.work, "check.sh"), "echo check\n")
	writeFile(t, filepath.Join(f.work, "setup"), "true\n")
	writeFile(t, filepath.Join(f.work, "sub", "check.sh"), "echo check\n")
	f.env = append(f.env, "READY_HINT_CODE=1")
	writeFile(t, filepath.Join(state, "outside.sh"), "echo outside\n")
	if err := os.Symlink(filepath.Join(f.work, "sub"), filepath.Join(f.work, "alias")); err != nil {
		t.Fatal(err)
	}
	up, err := filepath.Rel(f.work, filepath.Join(state, "outside.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{
		"export READY_HINT_VALUE=x; sh check.sh > '" + log + "'",
		"declare -x READY_HINT_VALUE=x; sh check.sh > '" + log + "'",
		"set -a; READY_HINT_VALUE=x; set +a; sh check.sh > '" + log + "'",
		". ./setup; sh check.sh > '" + log + "'",
		"source ./setup; sh check.sh > '" + log + "'",
		"READY_HINT_VALUE=x; sh check.sh > '" + log + "'",
		"READY_HINT_VALUE=x sh check.sh > '" + log + "'",
		"eval 'sh check.sh' > '" + log + "'",
		"sh check.sh > '" + log + "' &",
		"sh check.sh | cat > '" + log + "'",
		"printf x | sh check.sh > '" + log + "'",
		"sh check.sh < check.sh > '" + log + "'",
		"sh check.sh 2>&1 > '" + log + "'",
		"sh check.sh > '" + log + "' 2> errors.txt",
		"sh check.sh $READY_HINT_VALUE > '" + log + "'",
		"go build ./... && sh check.sh > '" + log + "'",
		"echo $(sh check.sh > '" + log + "')",
		"if sh check.sh > '" + log + "'; then echo passed; fi",
		"cd alias; cd ..; sh " + up + " > '" + log + "'",
		"READY_HINT_CODE=$?; sh check.sh > '" + log + "'",
		"false && cd sub; sh check.sh > '" + log + "'",
		"false || cd sub && sh check.sh > '" + log + "'",
		"sh check.sh > '" + log + "'; sort big.txt",
		"if true; then go build ./...; fi; sh check.sh > '" + log + "'",
		"cd /tmp && sh check.sh > '" + log + "'",
		"{ sh check.sh; } > '" + log + "'",
		"mut --group sample > '" + log + "'",
		"mut --group=sample > '" + log + "'",
		"sh check.sh > \"$READY_HINT_LOG\"",
	} {
		out, _ := f.graft("", "exec", "--heavy", "--", "bash", "-c", text)
		if strings.Contains(out, "graft exec --heavy --") {
			t.Errorf("unsafe hint for %s\n%s", text, out)
		}
	}
	out, _ := f.graft("", "exec", "--heavy", "--local", "--", "printf", "%s", "export")
	if !strings.Contains(out, "graft exec --heavy --") {
		t.Errorf("word used as an argument suppressed a hint\n%s", out)
	}
	for _, input := range []struct {
		name, redirect string
	}{
		{"pipe", "printf input | "},
		{"file", "cat input.txt | "},
	} {
		t.Run(input.name, func(t *testing.T) {
			out, _ := f.graft("input", "exec", "--heavy", "--", "bash", "-c", input.redirect+"cat > '"+log+"'")
			if strings.Contains(out, "graft exec --heavy --") {
				t.Errorf("hint for piped input\n%s", out)
			}
		})
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "mut"), []byte("#!/bin/sh\necho grouped\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.env = append(f.env, "PATH="+bin+":"+os.Getenv("PATH"))
	out, _ = f.graft("", "exec", "--heavy", "--local", "--", "mut", "--group", "sample")
	if strings.Contains(out, "graft exec --heavy --") {
		t.Errorf("hint for mut --group\n%s", out)
	}
	f.env = append(f.env, "GRAFT_HEAVY_BY=parent")
	out, _ = f.graft("", "exec", "--heavy", "--", "printf", "ok")
	if strings.Contains(out, "graft exec --heavy --") {
		t.Errorf("hint for nested exec\n%s", out)
	}
}
