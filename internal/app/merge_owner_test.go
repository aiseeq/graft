package app

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/proc"
)

func TestMergeOwnerPidOfAnotherProcess(t *testing.T) {
	repo := newEmptyWithheldRepo(t)
	stat, err := proc.ReadProcessStat(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := writeTestMergeOwner(root, repo.repo.CommonDir, os.Getpid(), stat.StartTime+1); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	a := &App{Stdout: &out, Stderr: &out}
	if err := warnOrphanedMergeRoot(repo.repo, a, root, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "graft merge that is gone") {
		t.Fatalf("missing orphan warning: %s", out.String())
	}
}

func TestMergeOwnerAliveIsLeftAlone(t *testing.T) {
	repo := newEmptyWithheldRepo(t)
	stat, err := proc.ReadProcessStat(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := writeTestMergeOwner(root, repo.repo.CommonDir, os.Getpid(), stat.StartTime); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := warnOrphanedMergeRoot(repo.repo, &App{Stdout: &out, Stderr: &out}, root, nil); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatalf("live owner produced warning: %s", out.String())
	}
}

func TestWorktreeCleanMergeRootOfReusedPid(t *testing.T) {
	repo := newEmptyWithheldRepo(t)
	stat, err := proc.ReadProcessStat(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	dead := filepath.Join(tmp, "graft-merge-reused")
	live := filepath.Join(tmp, "graft-merge-live")
	for _, root := range []string{dead, live} {
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeTestMergeOwner(dead, repo.repo.CommonDir, os.Getpid(), stat.StartTime+1); err != nil {
		t.Fatal(err)
	}
	if err := writeTestMergeOwner(live, repo.repo.CommonDir, os.Getpid(), stat.StartTime); err != nil {
		t.Fatal(err)
	}
	c := &cleaner{repo: repo.repo, opts: WorktreeCleanOptions{Apply: true}, app: &App{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}}
	c.mergeRoots()
	if _, err := os.Stat(dead); !os.IsNotExist(err) {
		t.Fatalf("reused-pid merge root remains: %v", err)
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatalf("live merge root was removed: %v", err)
	}
}

func TestMergeOwnerMarkerFormat(t *testing.T) {
	repo := newEmptyWithheldRepo(t)
	root := t.TempDir()
	if err := writeMergeOwner(root, repo.repo, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, mergeOwnerFile))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != 3 || lines[0] != strconv.Itoa(os.Getpid()) || lines[1] != repo.repo.CommonDir {
		t.Fatalf("unexpected marker format: %q", data)
	}
	legacy := filepath.Join(t.TempDir(), "legacy")
	if err := os.Mkdir(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, mergeOwnerFile), fmt.Appendf(nil, "%d\n%s\n", os.Getpid(), repo.repo.CommonDir), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := readMergeOwner(legacy); err != nil || !ok {
		t.Fatalf("legacy marker not read: ok=%t err=%v", ok, err)
	}
	owner, _, err := readMergeOwner(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if alive, err := owner.alive(); err != nil || !alive {
		t.Fatalf("live owner in legacy marker not recognized: alive=%t err=%v", alive, err)
	}
}

func TestMergeOwnerCutMarkerIsUnreadable(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, mergeOwnerFile), fmt.Appendf(nil, "%d\n%s\n12", os.Getpid(), root), 0o600); err != nil {
		t.Fatal(err)
	}
	if owner, _, err := readMergeOwner(root); err == nil {
		t.Fatalf("a marker cut in its start time was read as %+v", owner)
	}
}

func writeTestMergeOwner(root, commonDir string, pid int, start uint64) error {
	return os.WriteFile(filepath.Join(root, mergeOwnerFile), fmt.Appendf(nil, "%d\n%s\n%d\n", pid, commonDir, start), 0o600)
}
