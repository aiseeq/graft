package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/akit/pressure"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/iosched"
	"github.com/aiseeq/graft/v2/internal/loadgate"
)

// TestRushDirOfTree: the work tree the admission asks the rush mode about is
// the task's: projectA's own tree, one of its directories, a linked work tree
// and a clean clone that stands in for it are in its rush; a clone of it,
// projectB and a directory of no repository are not.
func TestRushDirOfTree(t *testing.T) {
	base := t.TempDir()
	root, linked, clone, other, outside := filepath.Join(base, "projectA"), filepath.Join(base, "linked"), filepath.Join(base, "clone"), filepath.Join(base, "projectB"), filepath.Join(base, "outside")
	writeFile(t, filepath.Join(root, "docs/tasks/20260101-1000-HIGH-ARCH-proj-123.md"), "# PROJ-123\n\nСтатус: в работе\n## Журнал\n")
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-q", "-m", "projectA")
	gittest.Run(t, root, "worktree", "add", "-q", linked)
	gittest.Run(t, base, "clone", "-q", root, clone)
	writeFile(t, filepath.Join(other, "x"), "")
	gittest.Run(t, other, "init", "-q")
	writeFile(t, filepath.Join(outside, "x"), "")
	for _, tc := range []struct {
		name, root, snapshotTree string
		want                     string
	}{
		{"tree", root, "", "pass"},
		{"directory", filepath.Join(root, "docs"), "", "pass"},
		{"linked work tree", linked, "", "pass"},
		{"clean clone", clone, root, "pass"},
		{"clean clone of a linked work tree", clone, linked, "pass"},
		{"clone", clone, "", ""},
		{"clean clone of another project", root, other, ""},
		{"another project", other, "", ""},
		{"outside git", outside, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newHeavyMachine(t, lateStart)
			path, err := pressure.RushPath()
			if err != nil {
				t.Fatal(err)
			}
			if err := pressure.SetRush(path, pressure.Rush{Project: root, Ticket: "proj-123", TicketStamp: "20260101-1000", Since: time.Now()}); err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			r := m.runner(&stderr)
			r.Root, r.snapshotTree = tc.root, tc.snapshotTree
			// Check which project gets rush priority on a later admission,
			// after the runner has already started work.
			r.startRushRun()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			for _, task := range []string{ExecTask, "build"} {
				_, release, err := r.admit(ctx, task)
				if err != nil {
					t.Fatalf("%s: %v\n%s", task, err, stderr.String())
				}
				if err := release(); err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(filepath.Join(m.cache, "graft", "admissions.jsonl"))
				if err != nil {
					t.Fatal(err)
				}
				lines := strings.Split(strings.TrimSpace(string(data)), "\n")
				var rec struct {
					Verdict string `json:"verdict"`
					Rush    string `json:"rush"`
				}
				if err := json.Unmarshal([]byte(lines[len(lines)-1]), &rec); err != nil {
					t.Fatal(err)
				}
				if rec.Verdict != "admitted" || rec.Rush != tc.want {
					t.Errorf("%s: admission = %+v; want rush %q\n%s", task, rec, tc.want, stderr.String())
				}
			}
		})
	}
}

// TestRushStateIsIsolated: the rush mode of the machine does not reach these
// tests.
func TestRushStateIsIsolated(t *testing.T) {
	state, err := pressure.RushPath()
	if err != nil {
		t.Fatal(err)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(state, cache+string(filepath.Separator)) {
		t.Fatalf("rush mode state %s is not under the tests' own %s", state, cache)
	}
}

func TestRushSecondAdmissionContinues(t *testing.T) {
	m := newHeavyMachine(t, lateStart)
	configureHeavy = func(context.Context, int, string, iosched.Request) (iosched.Placement, error) {
		return iosched.Placement{}, nil
	}
	t.Setenv(loadgate.RootEnv, "")
	t.Setenv(AdmittedEnv, "")
	base := t.TempDir()
	projectA, projectB := filepath.Join(base, "projectA"), filepath.Join(base, "projectB")
	writeFile(t, filepath.Join(projectA, "docs/tasks/20260101-1000-HIGH-ARCH-proj-123.md"), "# PROJ-123\n\nСтатус: в работе\n## Журнал\n")
	gittest.Run(t, projectA, "init", "-q")
	if err := os.Mkdir(projectB, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, projectB, "init", "-q")
	path, err := pressure.RushPath()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	r := m.runner(&stderr)
	r.Root = projectB
	firstCtx, firstCancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer firstCancel()
	leave, err := r.enterHeavy(firstCtx, ExecTask, "", "")
	if err != nil {
		t.Fatalf("first admission: %v\n%s", err, &stderr)
	}
	if err := leave(); err != nil {
		t.Fatal(err)
	}
	if err := pressure.SetRush(path, pressure.Rush{Project: projectA, Ticket: "proj-123", TicketStamp: "20260101-1000", Since: time.Now()}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	leave, err = r.enterHeavy(ctx, ExecTask, "", "")
	if err != nil {
		t.Fatalf("second admission: %v\n%s", err, &stderr)
	}
	if err := leave(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stderr.String(), "waits for the end of rush") {
		t.Fatal(stderr.String())
	}
}
