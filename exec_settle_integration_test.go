package main

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestExecSettleLetsOtherHeavyPass: a plain heavy task passes while an
// exec holds the separate settling lock.
func TestExecSettleLetsOtherHeavyPass(t *testing.T) {
	skipWaitInShort(t)
	f := execSettleRepo(t)
	_ = startExecSettle(t, f, "30s", 30_000)
	started := time.Now()
	if out, code := f.graft("", "exec", "--heavy", "--", helperBin, "ok"); code != 0 {
		t.Fatalf("plain heavy exec: exit %d\n%s", code, out)
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Errorf("plain heavy exec waited for the separate settle lock: %s", took)
	}
}

// TestExecSettleHoldsNextSettle: an exec with --settle waits for the prior
// --settle holder, while ordinary heavy tasks can pass it.
func TestExecSettleHoldsNextSettle(t *testing.T) {
	skipWaitInShort(t)
	f := execSettleRepo(t)
	_ = startExecSettle(t, f, "700ms", 30_000)
	started := time.Now()
	if out, code := f.graft("", "exec", "--heavy", "--settle", "700ms", "--", helperBin, "ok"); code != 0 {
		t.Fatalf("settled exec: exit %d\n%s", code, out)
	}
	if took := time.Since(started); took < 500*time.Millisecond {
		t.Errorf("next --settle exec waited only %s", took)
	}
}

// TestExecSettleReleasesOnEnd: ending the command releases both locks before
// its requested settling period elapses.
func TestExecSettleReleasesOnEnd(t *testing.T) {
	skipWaitInShort(t)
	f := execSettleRepo(t)
	cmd := startExecSettle(t, f, "1h", 500)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("first exec: %v", err)
	}
	started := time.Now()
	if out, code := f.graft("", "exec", "--heavy", "--settle", "1h", "--", helperBin, "ok"); code != 0 {
		t.Fatalf("next settled exec: exit %d\n%s", code, out)
	}
	if took := time.Since(started); took > 2*time.Second {
		t.Errorf("next --settle exec waited after the command ended: %s", took)
	}
}

func TestExecSettleUsage(t *testing.T) {
	f := execSettleRepo(t)
	for _, args := range [][]string{
		{"exec", "--settle", "1s", "--", helperBin, "ok"},
		{"exec", "--heavy", "--settle", "0s", "--", helperBin, "ok"},
		{"exec", "--heavy", "--settle", "soon", "--", helperBin, "ok"},
		{"exec", "--heavy", "--settle"},
	} {
		if out, code := f.graft("", args...); code != 125 || !strings.Contains(out, "graft exec") && !strings.Contains(out, "--settle") {
			t.Errorf("graft %q: exit %d, want the usage with 125\n%s", args, code, out)
		}
	}
}

func TestExecPastLoadOption(t *testing.T) {
	f := execSettleRepo(t)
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

func execSettleRepo(t *testing.T) *fixture {
	t.Helper()
	f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: none}\n"})
	userConfig := filepath.Join(t.TempDir(), "user-config")
	writeUserConfig(t, userConfig, "")
	f.env = append(f.env, "XDG_CONFIG_HOME="+userConfig, "APPDATA="+userConfig)
	return f
}

func startExecSettle(t *testing.T, f *fixture, settle string, ms int) *exec.Cmd {
	t.Helper()
	logFile := filepath.Join(t.TempDir(), "first.log")
	cmd := exec.Command(graftBin, "exec", "--heavy", "--settle", settle, "--", helperBin, "log", logFile, strconv.Itoa(ms))
	cmd.Dir, cmd.Env = f.work, append(slices.Clone(testEnv), f.env...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopTestChild(cmd); _ = cmd.Wait() })
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if data, _ := os.ReadFile(logFile); strings.HasPrefix(string(data), "start") {
			return cmd
		}
		if time.Now().After(deadline) {
			t.Fatal("the first exec did not start its command")
		}
	}
}

// TestProjectPastLoadKey: past_load in .graft.yaml gives every heavy run of
// the project the --past-load admission with no flag, the gate's tasks too,
// and a flag on the command wins over the key.
func TestProjectPastLoadKey(t *testing.T) {
	reason := "tl 43d8f021:488"
	f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: none}\npast_load: \"" + reason + "\"\n" +
		"tasks:\n  build:\n    heavy: true\n    run: [" + helperStep("ok") + "]\ngate:\n  - task: build\n"})
	userConfig := filepath.Join(t.TempDir(), "user-config")
	writeUserConfig(t, userConfig, "")
	cache := t.TempDir()
	f.env = append(f.env, "XDG_CONFIG_HOME="+userConfig, "APPDATA="+userConfig, "XDG_CACHE_HOME="+cache, "LOCALAPPDATA="+cache)
	keyReason := ".graft.yaml past_load: " + reason
	for _, args := range [][]string{{"gate"}, {"exec", "--heavy", "--", helperBin, "ok"}} {
		if out, code := f.graft("", args...); code != 0 || !strings.Contains(out, "passed CPU load limit by --past-load ("+keyReason+")") {
			t.Fatalf("graft %q with past_load: exit %d\n%s", args, code, out)
		}
	}
	flag := "tl dd4a9367:6208"
	if out, code := f.graft("", "build", "--no-cache", "--past-load", flag); code != 0 || !strings.Contains(out, "passed CPU load limit by --past-load ("+flag+")") || strings.Contains(out, keyReason) {
		t.Fatalf("graft build --past-load over the key: exit %d\n%s", code, out)
	}
	data, err := os.ReadFile(filepath.Join(cache, "graft", "stats.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	tasks := map[string]bool{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		var row struct {
			Kind     string `json:"kind"`
			Task     string `json:"task"`
			PastLoad string `json:"past_load"`
		}
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatalf("decode stats line: %v", err)
		}
		if row.Kind == "task" && row.PastLoad == keyReason {
			tasks[row.Task] = true
		}
	}
	if !tasks["build"] || len(tasks) < 2 {
		t.Errorf("stats.jsonl tasks with the key's past_load = %v; want build and exec", tasks)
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
		if rec.Verdict == "admitted" && rec.PastLoad == keyReason {
			admitted++
		}
	}
	if admitted < 2 {
		t.Errorf("admissions.jsonl: %d admissions with the key's past_load, want gate's build and exec\n%s", admitted, journal)
	}
}

func TestProjectPastLoadKeyWithoutAReason(t *testing.T) {
	f := execSettleRepo(t)
	f.write(".graft.yaml", "schema: 1\nversion: {mode: none}\npast_load: \" \"\n")
	out := f.mustGraft("exec", "--heavy", "--", helperBin, "ok")
	for _, want := range []string{"past_load: no reason given; refer to the user's word", "passed CPU load limit by --past-load (.graft.yaml past_load: no reason given)"} {
		if strings.Count(out, want) != 1 {
			t.Errorf("want %q once in:\n%s", want, out)
		}
	}
}

func TestMergePastLoadIsNotAFlag(t *testing.T) {
	f := execSettleRepo(t)
	for _, args := range [][]string{{"merge", "--past-load", "--", "topic"}} {
		if out, code := f.graft("", args...); code == 0 || !strings.Contains(out, "--past-load requires REASON") {
			t.Errorf("graft %q: exit %d, want usage\n%s", args, code, out)
		}
	}
}
