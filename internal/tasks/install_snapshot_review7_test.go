package tasks

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
)

func TestInstallRetryRejectsMissingGateHead(t *testing.T) {
	root, _, _, _ := snapshotProject(t, map[string]string{
		".graft.yaml": `schema: 1
version: {mode: none}
tasks:
  build:
    run: [{sh: "mkdir -p bin; printf note >> docs/tasks/x.md; go build -o bin/tool ."}]
  install:
    deps: [build]
    run: [{install: bin/tool, to: 'DEST'}]
`,
		"main.go": "package main\n\nfunc main() {}\n",
	})
	wrapper, signal, release, count := t.TempDir(), filepath.Join(t.TempDir(), "checked"), filepath.Join(t.TempDir(), "continue"), filepath.Join(t.TempDir(), "status-count")
	writeTestFile(t, filepath.Join(wrapper, "git"), "#!/bin/sh\n/usr/bin/git \"$@\"\nrc=$?\ncase \"$*\" in *porcelain=v2*) n=$(cat '"+count+"' 2>/dev/null || echo 0); n=$((n + 1)); echo \"$n\" > '"+count+"'; if [ \"$n\" -eq 2 ]; then : > '"+signal+"'; while [ ! -e '"+release+"' ]; do sleep 0.01; done; fi;; esac\nexit $rc\n")
	t.Setenv("PATH", wrapper+string(os.PathListSeparator)+os.Getenv("PATH"))
	var out bytes.Buffer
	r := snapshotRunner(t, root, &out)
	defer func() { _ = r.Close() }()
	done := make(chan error, 1)
	go func() { done <- r.Run(context.Background(), "install", nil) }()
	select {
	case <-time.After(2 * time.Minute):
		_ = os.WriteFile(release, nil, 0o600)
		err := <-done
		t.Fatalf("install never reached the post-build tree check: %v\n%s", err, out.String())
	case <-waitForFile(signal):
	}
	r.installGateMu.Lock()
	r.installGateHead = ""
	r.installGateMu.Unlock()
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err := <-done
	if err == nil || !strings.Contains(err.Error(), "tree changed after the gate") {
		doc, _ := os.ReadFile(filepath.Join(root, "docs/tasks/x.md"))
		t.Fatalf("install with a missing gate HEAD = %v; want refusal\n%s\njournal=%q", err, out.String(), doc)
	}
}

func waitForFile(path string) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if _, err := os.Stat(path); err == nil {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	return done
}

func TestSnapshotRequiredHeadOverridesEarlyReturn(t *testing.T) {
	root, _, _, head := snapshotProject(t, nil)
	writeFile(t, filepath.Join(root, "docs/tasks/x.md"), "# PROJ-123\nchanged\n")
	var out bytes.Buffer
	r := snapshotRunner(t, root, &out)
	defer func() { _ = r.Close() }()
	leave, err := r.enterInstallSnapshotContextAtHead(context.Background(), "install", r.Config.Tasks["install"], true, head)
	if err != nil {
		t.Fatal(err)
	}
	if r.snapshotHead != head {
		t.Fatalf("snapshot HEAD = %q; want required %q", r.snapshotHead, head)
	}
	if err := leave(nil); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotRequiredHeadRejectsActiveSnapshot(t *testing.T) {
	r := &Runner{snapshotHead: "already-active"}
	_, err := r.enterInstallSnapshotContextAtHead(context.Background(), "install", &config.Task{Run: []config.Step{{Install: &config.InstallStep{Path: "x", To: "y"}}}}, false, "required")
	if err == nil || !strings.Contains(err.Error(), "tree changed after the gate") {
		t.Fatalf("active snapshot error = %v; want gate-change refusal", err)
	}
}

func TestSnapshotRequiredHeadRejectsExistingSnapshot(t *testing.T) {
	r := &Runner{Root: t.TempDir(), Config: &config.Config{Tasks: map[string]*config.Task{"install": {}}}}
	r.installSnapshots.snapshot = &installSnapshot{
		root: t.TempDir(), head: "existing", cfg: &config.Config{Tasks: map[string]*config.Task{"install": {}}},
	}
	_, err := r.enterInstallSnapshotContextAtHead(context.Background(), "install", &config.Task{}, false, "required")
	if err == nil || !strings.Contains(err.Error(), "tree changed after the gate") {
		t.Fatalf("existing snapshot error = %v; want gate-change refusal", err)
	}
}

func TestSnapshotRequiredHeadRejectsRepositoryWithoutHead(t *testing.T) {
	root := t.TempDir()
	gittest.Run(t, root, "init", "-q", "-b", "main")
	r := &Runner{Root: root, Config: &config.Config{Tasks: map[string]*config.Task{"install": {}}}}
	_, err := r.enterInstallSnapshotContextAtHead(context.Background(), "install", r.Config.Tasks["install"], false, "required")
	if err == nil || !strings.Contains(err.Error(), "tree changed after the gate") {
		t.Fatalf("repository without HEAD error = %v; want gate-change refusal", err)
	}
}

func TestSnapshotRequiredHeadRejectsDifferentHead(t *testing.T) {
	root, _, _, _ := snapshotProject(t, nil)
	var out bytes.Buffer
	r := snapshotRunner(t, root, &out)
	defer func() { _ = r.Close() }()
	_, err := r.enterInstallSnapshotContextAtHead(context.Background(), "install", r.Config.Tasks["install"], false, "different-head")
	if err == nil || !strings.Contains(err.Error(), "tree changed after the gate") {
		t.Fatalf("different HEAD error = %v; want gate-change refusal", err)
	}
}

func TestInstallRetryNestedInstallReusesActiveClone(t *testing.T) {
	t.Setenv(HeavyEnv, "")
	root, dest, tmp, _ := snapshotProject(t, map[string]string{
		".graft.yaml": `schema: 1
version: {mode: none}
tasks:
  build:
    run:
      - sh: "mkdir -p bin; printf '%s' \"$PWD\" > bin/where; printf tool > bin/tool; if [ \"$PWD\" = 'ROOT' ]; then printf note >> 'ROOT/docs/tasks/x.md'; fi"
  nested:
    run: [{install: bin/where, to: 'DEST'}]
  install:
    deps: [build]
    run:
      - {install: bin/tool, to: 'DEST'}
      - {task: nested}
`,
	})
	var out bytes.Buffer
	r := snapshotRunner(t, root, &out)
	defer func() { _ = r.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx, "install", nil) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("install retry with nested install: %v\n%s", err, out.String())
		}
	case <-ctx.Done():
		t.Fatalf("nested install did not finish before the active-clone deadline; likely re-locked installSnapshots.mu")
	}

	got, err := os.ReadFile(filepath.Join(dest, "where"))
	if err != nil {
		t.Fatalf("nested install did not put its artifact in DEST: %v\n%s", err, out.String())
	}
	cloneRoot := strings.TrimSpace(string(got))
	if cloneRoot == root || !strings.HasPrefix(cloneRoot, tmp+string(os.PathSeparator)) {
		t.Fatalf("nested install used build root %q; want the clean clone under %q\n%s", cloneRoot, tmp, out.String())
	}
}
