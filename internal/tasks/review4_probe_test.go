package tasks

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
)

func TestReview4CallerListPreservedWithoutLinks(t *testing.T) {
	own := filepath.Join(t.TempDir(), "trees")
	if err := os.WriteFile(own, []byte("untouched caller data\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WORKER_PC_TREES", own)
	p := newPCFirst(t)
	rh := &config.RemoteHeavy{Host: "hostA", Run: []string{"true"}, TreesEnv: "WORKER_PC_TREES"}
	r := p.runner(&config.Config{RemoteHeavy: rh}, nil, nil)
	r.remoteHeavy = rh
	for _, argv := range [][]string{{"glint", "check", "."}, {"go", "test", "./..."}} {
		task := &config.Task{Run: []config.Step{{Argv: argv}}}
		why, err := r.glintPackagesHere(task)
		if why != "" || err != nil {
			t.Fatalf("placement %q %v", why, err)
		}
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Env = os.Environ()
		remote := r.remoteCmd(context.Background(), cmd, task, nil, "")
		if !strings.Contains(strings.Join(remote.Args, "\x00"), "WORKER_PC_TREES="+own) && !containsEnv(remote.Env, "WORKER_PC_TREES="+own) {
			t.Errorf("%v lost caller setting: args %v env %v", argv, remote.Args, remote.Env)
		}
	}
	data, err := os.ReadFile(own)
	if err != nil || string(data) != "untouched caller data\n" {
		t.Fatalf("caller list changed: %q %v", data, err)
	}
}

func TestReview4ExcludedRootTargetStaysHere(t *testing.T) {
	t.Setenv("WORKER_PC_TREES", "")
	r, task := review3Runner(t, t.TempDir())
	link := filepath.Join(r.Root, "node_modules")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(r.Root, "out", "modules")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	why, err := r.glintPackagesHere(task)
	if err != nil || why == "" {
		t.Fatalf("excluded target placement = %q %v", why, err)
	}
}

func TestReview4ExplicitRemoteGlintRelativePathCarriesTrees(t *testing.T) {
	t.Setenv("WORKER_PC_TREES", "")
	r, task := review3Runner(t, t.TempDir())
	yes := true
	task.Remote = &yes
	task.Run = []config.Step{{Argv: []string{"./glint", "check", "."}}}
	why, err := r.glintPackagesHere(task)
	if why != "" || err != nil {
		t.Fatalf("placement %q %v", why, err)
	}
	plan, ok := r.linkTreesPlan(task)
	if !ok {
		t.Fatal("missing plan")
	}
	r.Stderr = io.Discard
	remote := r.remoteCmd(context.Background(), exec.Command("./glint", "check", "."), task, nil, "")
	if !containsEnv(remote.Env, "WORKER_PC_TREES="+plan.file) {
		t.Fatalf("generated list not in remote glint environment: %v", remote.Env)
	}
}

func TestReview4GeneratedTreesOnlyReachGlintStep(t *testing.T) {
	t.Setenv("WORKER_PC_TREES", "")
	r, task := review3Runner(t, t.TempDir())
	task.Run = []config.Step{{Argv: []string{"glint", "check", "."}}, {Argv: []string{"go", "test", "./..."}}}
	if why, err := r.glintPackagesHere(task); why != "" || err != nil {
		t.Fatalf("placement %q %v", why, err)
	}
	plan, ok := r.linkTreesPlan(task)
	if !ok {
		t.Fatal("missing generated plan")
	}
	for _, argv := range [][]string{{"glint", "check", "."}, {"go", "test", "./..."}} {
		remote := r.remoteCmd(context.Background(), exec.Command(argv[0], argv[1:]...), task, nil, "")
		got := containsEnv(remote.Env, "WORKER_PC_TREES="+plan.file)
		if got != (argv[0] == "glint") {
			t.Errorf("%v generated list env = %v", argv, got)
		}
	}
}

func TestReview4WorkspaceDependencyOutsideTreeStaysHere(t *testing.T) {
	t.Setenv("WORKER_PC_TREES", "")
	base := t.TempDir()
	modules := filepath.Join(base, "node_modules")
	pkg := filepath.Join(base, "packages", "my-pkg")
	if err := os.MkdirAll(modules, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(pkg, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(modules, "@scope"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../packages/my-pkg", filepath.Join(modules, "my-pkg")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../packages/my-pkg", filepath.Join(modules, "@scope", "scoped-pkg")); err != nil {
		t.Fatal(err)
	}
	r, task := review3Runner(t, modules)
	why, err := r.glintPackagesHere(task)
	if err != nil || why != "" {
		t.Fatalf("placement %q %v", why, err)
	}
	plan, ok := r.linkTreesPlan(task)
	if !ok {
		t.Fatal("missing generated list")
	}
	data, err := os.ReadFile(plan.file)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), pkg+"\n") {
		t.Fatalf("workspace package %s absent from list %q", pkg, data)
	}
	if strings.Count(string(data), pkg+"\n") != 1 {
		t.Fatalf("workspace package target was not included exactly once: %q", data)
	}
}

func TestGlintOwnTreesAndExternalLinksStayHereWithoutChanges(t *testing.T) {
	list := filepath.Join(t.TempDir(), "trees")
	original := []byte("this file is not graft's input\n")
	if err := os.WriteFile(list, original, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WORKER_PC_TREES", "")
	r, task := review3Runner(t, t.TempDir())
	task.Env = map[string]string{"WORKER_PC_TREES": list}
	why, err := r.glintPackagesHere(task)
	if err != nil || why != "the task has its own tree list" {
		t.Fatalf("placement %q %v", why, err)
	}
	if _, ok := r.linkTreesPlan(task); ok {
		t.Fatal("own list unexpectedly created a graft plan")
	}
	data, err := os.ReadFile(list)
	if err != nil || string(data) != string(original) {
		t.Fatalf("caller list changed: %q %v", data, err)
	}
}

func TestGlintProcessTreesAndExternalLinksStayHereWithoutChanges(t *testing.T) {
	list := filepath.Join(t.TempDir(), "trees")
	original := []byte("not graft input\n")
	if err := os.WriteFile(list, original, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WORKER_PC_TREES", list)
	r, task := review3Runner(t, t.TempDir())
	why, err := r.glintPackagesHere(task)
	if err != nil || why != "the task has its own tree list" {
		t.Fatalf("placement %q %v", why, err)
	}
	if _, ok := r.linkTreesPlan(task); ok {
		t.Fatal("own list unexpectedly created a graft plan")
	}
	data, err := os.ReadFile(list)
	if err != nil || string(data) != string(original) {
		t.Fatalf("caller list changed: %q %v", data, err)
	}
}

func containsEnv(env []string, value string) bool {
	return slices.Contains(env, value)
}
