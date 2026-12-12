package tasks

import (
	"context"
	"fmt"
	"github.com/aiseeq/graft/v2/internal/config"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func review3Runner(t *testing.T, target string) (*Runner, *config.Task) {
	t.Helper()
	p := newPCFirst(t)
	if err := os.Symlink(target, filepath.Join(p.root, "node_modules")); err != nil {
		t.Fatal(err)
	}
	rh := &config.RemoteHeavy{Host: "hostA", Run: []string{"true"}, TreesEnv: "WORKER_PC_TREES"}
	cfg := &config.Config{RemoteHeavy: rh, Worktree: config.Worktree{Link: []config.WorktreeLink{{Paths: []string{"node_modules"}}}}}
	r := p.runner(cfg, nil, nil)
	r.remoteHeavy = rh
	t.Cleanup(func() {
		if err := r.cleanupLinkTreesFiles(); err != nil {
			t.Error(err)
		}
	})
	return r, &config.Task{Run: []config.Step{{Argv: []string{"glint", "check", "."}}}}
}

func TestReview3OtherStepDoesNotSendListToHost(t *testing.T) {
	t.Setenv("WORKER_PC_TREES", "")
	r, task := review3Runner(t, t.TempDir())
	own := filepath.Join(t.TempDir(), "trees")
	if err := os.WriteFile(own, []byte(t.TempDir()+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	task.Env = map[string]string{"WORKER_PC_TREES": own}
	if why, err := r.glintPackagesHere(task); why != "" || err != nil {
		t.Fatalf("%q %v", why, err)
	}
	vars, env, err := r.stepEnv(context.Background(), task, "", "")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("true")
	cmd.Env = env
	remote := r.remoteCmd(context.Background(), cmd, task, vars, "")
	for _, arg := range remote.Args {
		if arg == "WORKER_PC_TREES="+own {
			t.Fatalf("other step forwards local list to host: %v", remote.Args)
		}
	}
	for _, item := range remote.Env {
		if item == "WORKER_PC_TREES="+own {
			t.Fatalf("other step keeps local list in remote command environment: %v", remote.Env)
		}
	}
}

func TestReview3CallerListCommentsAllowed(t *testing.T) {
	t.Setenv("WORKER_PC_TREES", "")
	r, task := review3Runner(t, t.TempDir())
	own := filepath.Join(t.TempDir(), "trees")
	if err := os.WriteFile(own, []byte("# worker pc comment\n  "+t.TempDir()+"  \n"), 0600); err != nil {
		t.Fatal(err)
	}
	task.Env = map[string]string{"WORKER_PC_TREES": own}
	if why, err := r.glintPackagesHere(task); why == "" || err != nil || !strings.Contains(why, "line 1") {
		t.Fatalf("comment entry must stay local with its list line in the reason: %q %v", why, err)
	}
}

func TestReview3GitCannotAdd65thTree(t *testing.T) {
	t.Setenv("WORKER_PC_TREES", "")
	r, task := review3Runner(t, t.TempDir())
	r.remoteHeavy.Git = true
	var lines []string
	for i := 0; i < 63; i++ {
		p := filepath.Join(t.TempDir(), fmt.Sprint(i))
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, p)
	}
	own := filepath.Join(t.TempDir(), "trees")
	if err := os.WriteFile(own, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	task.Env = map[string]string{"WORKER_PC_TREES": own}
	if why, err := r.glintPackagesHere(task); why == "" || err != nil {
		t.Fatalf("64 records plus --git root exceed worker pc limit: placement %q %v", why, err)
	}
}

func TestReview3DuplicateCallerTargetAllowed(t *testing.T) {
	t.Setenv("WORKER_PC_TREES", "")
	target := t.TempDir()
	r, task := review3Runner(t, target)
	own := filepath.Join(t.TempDir(), "trees")
	if err := os.WriteFile(own, []byte(target+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	task.Env = map[string]string{"WORKER_PC_TREES": own}
	if why, err := r.glintPackagesHere(task); why == "" || err != nil || !strings.Contains(why, "line 1") {
		t.Fatalf("caller target duplicate must stay local with its list line in the reason: %q %v", why, err)
	}
}

func TestReview3RelativeListUsesActualRunDir(t *testing.T) {
	t.Setenv("WORKER_PC_TREES", "")
	r, task := review3Runner(t, t.TempDir())
	task.Dir = "sub"
	if err := os.Mkdir(filepath.Join(r.Root, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	own := filepath.Join(r.Root, "trees")
	if err := os.WriteFile(own, []byte(t.TempDir()+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	task.Env = map[string]string{"WORKER_PC_TREES": "trees"}
	if why, err := r.glintPackagesHere(task); why != "" || err != nil {
		t.Fatalf("run without {root} starts in %s, placement %q %v", r.Root, why, err)
	}
}

func TestReview3NestedDepsDoNotRemoveParentList(t *testing.T) {
	t.Setenv("WORKER_PC_TREES", "")
	r, task := review3Runner(t, t.TempDir())
	if why, err := r.glintPackagesHere(task); why != "" || err != nil {
		t.Fatalf("%q %v", why, err)
	}
	plan, ok := r.linkTreesPlan(task)
	if !ok {
		t.Fatal("missing parent plan")
	}
	if err := r.RunDeps(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if _, ok = r.linkTreesPlan(task); !ok {
		t.Fatalf("nested RunDeps deleted active parent plan and file %s", plan.file)
	}
	if _, err := os.Stat(plan.file); err != nil {
		t.Fatalf("parent list deleted: %v", err)
	}
}

func TestReview3ExecCleansPreparedList(t *testing.T) {
	p := newPCFirst(t)
	t.Setenv("WORKER_PC_TREES", "")
	if err := os.Symlink(t.TempDir(), filepath.Join(p.root, "node_modules")); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	writeTestFile(t, filepath.Join(bin, "glint"), "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	rh := &config.RemoteHeavy{Host: "hostA", Up: []string{"/bin/true"}, Run: []string{"sh", p.run, "--tree", "{root}", "--"}, When: "always", TreesEnv: "WORKER_PC_TREES"}
	cfg := &config.Config{RemoteHeavy: rh, Worktree: config.Worktree{Link: []config.WorktreeLink{{Paths: []string{"node_modules"}}}}}
	r := p.runner(cfg, io.Discard, io.Discard)
	defer r.cleanupLinkTreesFiles()
	if err := r.Exec(context.Background(), p.root, []string{"glint", "check", "."}, true, false); err != nil {
		t.Fatal(err)
	}
	if len(r.linkTreesTemps) != 0 {
		t.Fatalf("Exec left temporary list directories: %v", r.linkTreesTemps)
	}
}

func TestReview3GitRootLimitCountsGitDirectory(t *testing.T) {
	t.Setenv("WORKER_PC_TREES", "")
	r, task := review3Runner(t, t.TempDir())
	r.remoteHeavy.Git = true
	f, err := os.Create(filepath.Join(r.Root, ".git", "oversize"))
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Truncate((4 << 30) + 1); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	if why, err := r.glintPackagesHere(task); why == "" || err != nil {
		t.Fatalf("worker --git includes .git in its 4 GiB count, placement = %q %v", why, err)
	}
}

func TestReview3WorkerRefusesCallerHomeTree(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("WORKER_PC_TREES", "")
	r, task := review3Runner(t, t.TempDir())
	own := filepath.Join(t.TempDir(), "trees")
	if err := os.WriteFile(own, []byte(home+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	task.Env = map[string]string{"WORKER_PC_TREES": own}
	if why, err := r.glintPackagesHere(task); why == "" || err != nil {
		t.Fatalf("worker pc rejects HOME as tree; placement %q %v", why, err)
	}
}

func TestReview3CallerMayIncludeRootAsGitTree(t *testing.T) {
	t.Setenv("WORKER_PC_TREES", "")
	r, task := review3Runner(t, t.TempDir())
	own := filepath.Join(t.TempDir(), "trees")
	if err := os.WriteFile(own, []byte(r.Root+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	task.Env = map[string]string{"WORKER_PC_TREES": own}
	if why, err := r.glintPackagesHere(task); why == "" || err != nil || !strings.Contains(why, "line 1") {
		t.Fatalf("root entry must stay local with its list line in the reason: %q %v", why, err)
	}
}

func TestReview3WorkerIgnoresRootOutFile(t *testing.T) {
	t.Setenv("WORKER_PC_TREES", "")
	r, task := review3Runner(t, t.TempDir())
	f, err := os.Create(filepath.Join(r.Root, "out"))
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Truncate((4 << 30) + 1); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	if why, err := r.glintPackagesHere(task); why != "" || err != nil {
		t.Fatalf("worker pc excludes root out file: placement %q %v", why, err)
	}
}

func TestReview3ExternalAliasToInternalTargetStaysHere(t *testing.T) {
	t.Setenv("WORKER_PC_TREES", "")
	r, task := review3Runner(t, t.TempDir())
	link := filepath.Join(r.Root, "node_modules")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(r.Root, "inside")
	if err := os.Mkdir(inside, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(inside, alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(alias, link); err != nil {
		t.Fatal(err)
	}
	if why, err := r.glintPackagesHere(task); why == "" || err != nil {
		t.Fatalf("outside alias is absent on worker pc although resolved target is inside: placement %q %v", why, err)
	}
}
