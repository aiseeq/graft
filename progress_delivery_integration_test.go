package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var progressNumbers = regexp.MustCompile(`[0-9]+(?:\.[0-9]+)?`)

func TestProgressStderrUnchanged(t *testing.T) {
	f := tasksRepo(t, "tasks:\n  good:\n    heavy: true\n    run: ["+helperStep("ok")+"]\n  bad:\n    heavy: true\n    run: ["+helperStep("fail")+"]\n  nested:\n    run: [["+yamlQuote(graftBin)+", exec, --heavy, --, "+yamlQuote(helperBin)+", fail]]\n", nil)
	f.env = append(f.env, "GRAFT_HEAVY=local")
	path := filepath.Join(t.TempDir(), "progress")
	run := func(name string, file bool) (string, int) {
		cmd := exec.Command(graftBin, name)
		cmd.Dir = f.work
		cmd.Env = append(slices.Clone(testEnv), f.env...)
		if file {
			cmd.Env = append(cmd.Env, "GRAFT_PROGRESS_FILE="+path)
		} else {
			cmd.Env = append(cmd.Env, "GRAFT_PROGRESS_FILE=")
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err := cmd.Run()
		code := 0
		if e, ok := err.(*exec.ExitError); ok {
			code = e.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return progressNumbers.ReplaceAllString(stderr.String(), "#"), code
	}
	for _, name := range []string{"good", "bad", "nested"} {
		run(name, false)
		run(name, false)
		without, first := run(name, false)
		with, second := run(name, true)
		if first != second || without != with {
			t.Errorf("%s: exits %d %d\nwithout: %s\nwith: %s", name, first, second, without, with)
		}
	}
}

func TestProgressIdenticalFailuresAfterLockWait(t *testing.T) {
	cache := t.TempDir()
	f := tasksRepo(t, "tasks:\n  bad:\n    heavy: true\n    run: ["+helperStep("fail")+"]\n", nil)
	f.env = append(f.env, "XDG_CACHE_HOME="+cache, fakeMachine(t, filepath.Join(t.TempDir(), "proc"), 0), "GRAFT_HEAVY=local")
	path := filepath.Join(t.TempDir(), "progress")
	f.env = append(f.env, "GRAFT_PROGRESS_FILE="+path)
	for i := 0; i < 2; i++ {
		f.graft("", "bad")
	}
	os.Remove(path)
	first, code := f.graft("", "bad")
	if code == 0 {
		t.Fatal("first run passed")
	}
	p1, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(path)
	release := waitGuardHoldLock(t, filepath.Join(cache, "graft", "load.lock"))
	cmd, out := f.start(f.work, "bad")
	waitFor(t, func() bool {
		return strings.Contains(out.String(), "waiting for the write lock load.lock") || strings.Contains(out.String(), "waiting in the load.lock queue")
	})
	release()
	if err := cmd.Wait(); err == nil {
		t.Fatal("second run passed")
	}
	second := out.String()
	p2, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	subtract := func(output string, data []byte) string {
		for _, line := range strings.SplitAfter(string(data), "\n") {
			if line != "" {
				output = strings.Replace(output, line, "", 1)
			}
		}
		return progressNumbers.ReplaceAllString(output, "#")
	}
	if !strings.Contains(string(p2), "same reason as") || !strings.Contains(string(p2), "waiting") {
		t.Fatalf("missing progress: %s", p2)
	}
	if a, b := subtract(first, p1), subtract(second, p2); a != b {
		t.Fatalf("first %q\nsecond %q\nprogress %s", a, b, p2)
	}
}

func TestProgressAdmissionFromHost(t *testing.T) {
	f, state := remoteRepo(t, 4, "  work:\n    heavy: true\n    run: [[sh, -c, 'echo command-result >&2']]\n")
	run := filepath.Join(state, "run.sh")
	writeFile(t, run, "unset GRAFT_PROGRESS_FILE\nprintf 'graft: work: heavy, admitted after 2.500s\\n' >&2\nexec \"$@\"\n")
	path := filepath.Join(t.TempDir(), "progress")
	f.env = append(f.env, "GRAFT_PROGRESS_FILE="+path)
	out, code := f.graft("", "work")
	data, err := os.ReadFile(path)
	const line = "graft: work: heavy, admitted after 2.500s\n"
	if code != 0 || err != nil || strings.Count(out, line) != 1 || strings.Count(string(data), line) != 1 || strings.Contains(string(data), "command-result") {
		t.Fatalf("exit %d; stderr %q; progress %q; error %v", code, out, data, err)
	}
}
