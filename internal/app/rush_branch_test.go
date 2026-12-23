package app

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/loadgate"
)

// workBranchGate is a gate that adds the branch it works for to a file.
func workBranchGate(t *testing.T) (gate, seen string) {
	t.Helper()
	t.Setenv(loadgate.WorkBranchEnv, "outer")
	seen = filepath.Join(t.TempDir(), "branch")
	return "gate: [{sh: " + strconv.Quote(`echo "$`+loadgate.WorkBranchEnv+`" >> '`+seen+`'`) + "}]\n", seen
}

func checkWorkBranch(t *testing.T, seen, want string) {
	t.Helper()
	data, err := os.ReadFile(seen)
	if err != nil || strings.TrimSpace(string(data)) != want {
		t.Errorf("the gate worked for %q, %v; want %q", data, err, want)
	}
	if got := os.Getenv(loadgate.WorkBranchEnv); got != "outer" {
		t.Errorf("the branch after the command = %q, want the one before it", got)
	}
}

// The tree a merge is checked in has a detached HEAD: a rush for hotfix/*
// knows by the variable that it works for the branch being merged.
func TestMergeGateWorksForItsBranch(t *testing.T) {
	gate, seen := workBranchGate(t)
	f := prepareMergeAfter(t, "  after: [projecta]\n", "true")
	config := filepath.Join(f.work, ".graft.yaml")
	data, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, append(data, gate...), 0o600); err != nil {
		t.Fatal(err)
	}
	f.git(f.work, "commit", "-q", "-am", "chore: gate")
	f.git(f.work, "push", "-q", "origin", "main")
	f.git(f.work, "branch", "-m", "feature", "hotfix/x")
	var stderr bytes.Buffer
	if err := (&App{Dir: f.work, Stdout: io.Discard, Stderr: &stderr}).Merge(t.Context(), MergeOptions{Branch: "hotfix/x"}); err != nil {
		t.Fatalf("Merge: %v\nstderr: %s", err, stderr.String())
	}
	checkWorkBranch(t, seen, "hotfix/x")
}

func TestRaiseGateWorksForItsBranch(t *testing.T) {
	gate, seen := workBranchGate(t)
	root, _ := modulesHoldProject(t)
	useNewerModuleTags(t)
	t.Setenv("GRAFT_MODULES_HOLD", "false")
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}
	repo, _, err := app.open()
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(root, ".graft.yaml")
	data, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(data), "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "gate:") {
			lines[i] = gate
			gate = ""
		}
	}
	writeTestFile(t, config, strings.Join(lines, "")+gate)
	for _, args := range [][]string{{"switch", "-q", "-c", "hotfix/x"}, {"commit", "-q", "-am", "chore: gate"}} {
		if _, err := repo.Git(args...); err != nil {
			t.Fatal(err)
		}
	}
	_, cfg, err := app.open()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := app.raiseModules(t.Context(), repo, cfg, raiseOptions{}); err != nil {
		t.Fatalf("raise modules: %v", err)
	}
	checkWorkBranch(t, seen, "hotfix/x")
}
