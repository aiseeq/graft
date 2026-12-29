package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func printedExec(t *testing.T, out string) string {
	t.Helper()
	if at := strings.Index(out, "graft: exec: heavy\n"); at < 0 || !strings.Contains(out[:at], "graft exec --heavy") {
		t.Fatalf("no ready command before local admission in\n%s", out)
	}
	if strings.Count(out, "graft exec --heavy") != 1 {
		t.Fatalf("want one ready command in\n%s", out)
	}
	line, _, _ := strings.Cut(out[strings.Index(out, "graft exec --heavy"):], "\n")
	return line
}

func TestLogOutsideTreeHint(t *testing.T) {
	f, state := userRemoteRootRepo(t, "  none:\n    run: ['true']\n")
	log := filepath.Join(state, "test log")
	writeFile(t, filepath.Join(f.work, "check.sh"), "echo check\nexit 17\n")
	for _, flags := range [][]string{{"exec", "--heavy"}, {"exec", "--heavy", "--local"}} {
		out, code := f.graft("", append(flags, "--", "bash", "-c", "sh check.sh > '"+log+"'")...)
		if code != 17 || readFile(t, log) != "check\n" || !strings.Contains(out, "on this machine") {
			t.Fatalf("original exit %d\n%s", code, out)
		}
		command := printedExec(t, out)
		writeFile(t, log, "old")
		out, code = f.exec(f.work, "", "bash", "-c", command)
		if code != 17 || !strings.Contains(out, "heavy, on pc") || readFile(t, log) != "check\n" {
			t.Fatalf("%s: exit %d\n%s", command, code, out)
		}
	}
	for _, text := range []string{"set -e; false; echo ok > log", "echo ok > log; false", "echo a; echo b > log", "echo a >> log", "false && echo b > log", "echo docker > log"} {
		out, _ := f.graft("", "exec", "--heavy", "--", "bash", "-c", strings.Replace(text, " log", " '"+log+"'", 1))
		if strings.Contains(out, "graft exec --heavy") {
			t.Errorf("unsafe hint for %s\n%s", text, out)
		}
	}
}

func TestLocalWithoutNeedPrintsCall(t *testing.T) {
	f, state := userRemoteRootRepo(t, "  none:\n    run: ['true']\n")
	argv := []string{"exec", "--heavy", "--local", "--", "printf", "%s", "a 'word'"}
	out, code := f.graft("", argv...)
	if code != 0 || callsOf(t, state) != "" || !strings.Contains(out, "a 'word'") {
		t.Fatalf("local exit %d\n%s", code, out)
	}
	command := printedExec(t, out)
	out, code = f.exec(f.work, "", "bash", "-c", command)
	if code != 0 || !strings.Contains(out, "heavy, on pc") || !strings.Contains(out, "a 'word'") {
		t.Fatalf("%s: exit %d\n%s", command, code, out)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "mut"), []byte("#!/bin/sh\necho grouped\n"), 0755); err != nil {
		t.Fatal(err)
	}
	f.env = append(f.env, "PATH="+bin+":"+os.Getenv("PATH"))
	out, code = f.graft("", "exec", "--heavy", "--local", "--", "mut", "--group", "sample")
	if code != 0 || !strings.Contains(out, "grouped") || strings.Contains(out, "graft exec --heavy") {
		t.Errorf("group exit %d\n%s", code, out)
	}
	f.env = append(f.env, "GRAFT_HEAVY_BY=parent")
	if out, code := f.graft("", argv...); code != 0 || strings.Contains(out, "graft exec --heavy") {
		t.Errorf("nested exit %d\n%s", code, out)
	}
}
