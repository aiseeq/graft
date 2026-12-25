package main

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExecPastLoadOption(t *testing.T) {
	f := execHeavyRepo(t)
	cache := t.TempDir()
	f.env = append(f.env, "XDG_CACHE_HOME="+cache, "LOCALAPPDATA="+cache)
	if out, code := f.graft("", "exec", "--past-load", "asked for", "--", helperBin, "ok"); code != 0 || !strings.Contains(out, "--past-load has no effect without --heavy") {
		t.Fatalf("light exec with --past-load: exit %d\n%s", code, out)
	}
	if out, code := f.graft("", "exec", "--heavy", "--past-load", "", "--", helperBin, "ok"); code != 0 || !strings.Contains(out, "passed CPU load limit by --past-load (no reason given)") {
		t.Fatalf("exec with a blank reason: exit %d\n%s", code, out)
	}
	reason := "tl dd4a9367:6208"
	if out, code := f.graft("", "exec", "--heavy", "--past-load", reason, "--", helperBin, "ok"); code != 0 || !strings.Contains(out, "passed CPU load limit by --past-load ("+reason+")") {
		t.Fatalf("authorized exec: exit %d\n%s", code, out)
	}
	statsFile, err := os.Open(filepath.Join(cache, "graft", "stats.jsonl"))
	if err != nil {
		t.Fatalf("open stats.jsonl: %v", err)
	}
	defer statsFile.Close()
	seen := map[string]bool{}
	scanner := bufio.NewScanner(statsFile)
	for scanner.Scan() {
		var row struct {
			Kind     string `json:"kind"`
			PastLoad string `json:"past_load"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &row); err != nil {
			t.Fatalf("decode stats line: %v", err)
		}
		if row.PastLoad == reason {
			seen[row.Kind] = true
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read stats.jsonl: %v", err)
	}
	if !seen["task"] || !seen["step"] {
		t.Errorf("stats.jsonl past_load kinds = %v; want task and step", seen)
	}
	for _, args := range [][]string{
		{"exec", "--heavy", "--past-load"},
		{"exec", "--heavy", "--past-load", "--", helperBin, "ok"},
		{"exec", "--heavy", "--past-load", "--future-option", "--", helperBin, "ok"},
	} {
		if out, code := f.graft("", args...); code != 125 || !strings.Contains(out, "graft exec") {
			t.Errorf("graft %q: exit %d, want usage with 125\n%s", args, code, out)
		}
	}
}

func execHeavyRepo(t *testing.T) *fixture {
	t.Helper()
	f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: none}\n"})
	userConfig := filepath.Join(t.TempDir(), "user-config")
	writeUserConfig(t, userConfig, "")
	f.env = append(f.env, "XDG_CONFIG_HOME="+userConfig, "APPDATA="+userConfig)
	return f
}

// TestTaskPastLoadOption: --past-load on a task admits every heavy task of
// its run, a dependency too, with the reason in the journal.
func TestTaskPastLoadOption(t *testing.T) {
	f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: none}\n" +
		"tasks:\n  build:\n    heavy: true\n    run: [" + helperStep("ok") + "]\n  all:\n    deps: [build]\n    run: [" + helperStep("ok") + "]\n"})
	userConfig := filepath.Join(t.TempDir(), "user-config")
	writeUserConfig(t, userConfig, "")
	cache := t.TempDir()
	f.env = append(f.env, "XDG_CONFIG_HOME="+userConfig, "APPDATA="+userConfig, "XDG_CACHE_HOME="+cache, "LOCALAPPDATA="+cache)
	reason := "tl dd4a9367:6208"
	for _, task := range []string{"build", "all"} {
		if out, code := f.graft("", task, "--heavy", "--past-load", reason); code != 0 || !strings.Contains(out, "passed CPU load limit by --past-load ("+reason+")") {
			t.Fatalf("graft %s --past-load: exit %d\n%s", task, code, out)
		}
	}
	journal, err := os.ReadFile(filepath.Join(cache, "graft", "admissions.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	admitted := 0
	for line := range strings.SplitSeq(strings.TrimSpace(string(journal)), "\n") {
		var rec struct {
			Verdict  string `json:"verdict"`
			PastLoad string `json:"past_load"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode admission %q: %v", line, err)
		}
		if rec.Verdict == "admitted" && rec.PastLoad == reason {
			admitted++
		}
	}
	if admitted < 2 {
		t.Errorf("admissions.jsonl: %d admissions with the reason, want one for each run\n%s", admitted, journal)
	}
}

func TestMergePastLoadIsNotAFlag(t *testing.T) {
	f := execHeavyRepo(t)
	for _, args := range [][]string{{"merge", "--past-load", "--", "topic"}} {
		if out, code := f.graft("", args...); code == 0 || !strings.Contains(out, "--past-load requires REASON") {
			t.Errorf("graft %q: exit %d, want usage\n%s", args, code, out)
		}
	}
}
