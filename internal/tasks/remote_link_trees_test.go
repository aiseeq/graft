package tasks

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
)

func TestGlintLinkTreesArePassedToRemoteRun(t *testing.T) {
	p := newPCFirst(t)
	targetDir := t.TempDir()
	targetFile := filepath.Join(t.TempDir(), "package.json")
	if err := os.WriteFile(targetFile, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{
		"node_modules": targetDir,
		"package.json": targetFile,
		"alias":        targetDir,
	} {
		if err := os.Symlink(target, filepath.Join(p.root, name)); err != nil {
			t.Fatal(err)
		}
	}
	ownList := filepath.Join(t.TempDir(), "own-trees")
	shared := t.TempDir()
	if err := os.WriteFile(ownList, []byte(shared+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outputEnv, outputList := filepath.Join(t.TempDir(), "env"), filepath.Join(t.TempDir(), "list")
	bin := t.TempDir()
	writeTestFile(t, filepath.Join(bin, "glint"), "#!/bin/sh\nprintf '%s' \"$WORKER_PC_TREES\" > '"+outputEnv+"'\ncat \"$WORKER_PC_TREES\" > '"+outputList+"'\n")
	t.Setenv("WORKER_PC_TREES", ownList)
	rh := &config.RemoteHeavy{Host: "hostA", Up: []string{"/bin/true"}, Run: []string{"sh", p.run, "--tree", "{root}", "--"}, When: "always", TreesEnv: "WORKER_PC_TREES"}
	cfg := &config.Config{RemoteHeavy: rh, Worktree: config.Worktree{Link: []config.WorktreeLink{{Key: []string{"package-lock.json"}, Paths: []string{"node_modules", "package.json", "alias"}, Setup: "install"}}}}
	task := &config.Task{Run: []config.Step{{Argv: []string{"glint", "check", "./..."}}}}
	r := p.runner(cfg, nil, nil)
	r.remoteHeavy = rh
	defer func() {
		if err := r.cleanupLinkTreesFiles(); err != nil {
			t.Error(err)
		}
	}()
	if why, err := r.stayHere(task, p.root, true); err != nil || why != "" {
		t.Fatalf("stayHere = %q, %v", why, err)
	}
	cmd := exec.Command("glint", "check", "./...")
	cmd.Dir = p.root
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+"/usr/bin:/bin")
	cmd = r.remoteCmd(context.Background(), cmd, task, nil, "")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	gotEnv, err := os.ReadFile(outputEnv)
	if err != nil {
		t.Fatal(err)
	}
	listPath := strings.TrimSpace(string(gotEnv))
	if listPath == ownList || listPath == "" {
		t.Fatalf("run got trees list path %q, want generated list", listPath)
	}
	got, err := os.ReadFile(outputList)
	if err != nil {
		t.Fatal(err)
	}
	want := shared + "\n" + targetDir + "\n" + targetFile + "\n"
	if string(got) != want {
		t.Fatalf("tree list = %q, want %q", got, want)
	}
}

func TestGlintLinkTreesRejectIntermediateAliases(t *testing.T) {
	p := newPCFirst(t)
	final := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(final, alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(alias, filepath.Join(p.root, "node_modules")); err != nil {
		t.Fatal(err)
	}
	rh := &config.RemoteHeavy{TreesEnv: "WORKER_PC_TREES"}
	cfg := &config.Config{RemoteHeavy: rh, Worktree: config.Worktree{Link: []config.WorktreeLink{{Paths: []string{"node_modules"}}}}}
	r := p.runner(cfg, nil, nil)
	r.remoteHeavy = rh
	why, err := r.glintPackagesHere(&config.Task{Run: []config.Step{{Argv: []string{"glint", "check", "."}}}})
	if err != nil || why == "" || !strings.Contains(why, "regular file") {
		t.Fatalf("symlink chain placement = %q, %v; want worker pc boundary rejection", why, err)
	}
}

func TestGlintAbsoluteLinkIntoTreeStaysHereWithoutTreesEnv(t *testing.T) {
	p := newPCFirst(t)
	target := filepath.Join(p.root, "inside")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(p.root, "node_modules")); err != nil {
		t.Fatal(err)
	}
	rh := &config.RemoteHeavy{Host: "hostA"}
	cfg := &config.Config{RemoteHeavy: rh, Worktree: config.Worktree{Link: []config.WorktreeLink{{Paths: []string{"node_modules"}}}}}
	r := p.runner(cfg, nil, nil)
	r.remoteHeavy = rh
	why, err := r.glintPackagesHere(&config.Task{Run: []config.Step{{Argv: []string{"glint", "check", "."}}}})
	if err != nil || why == "" {
		t.Fatalf("absolute internal link placement = %q, %v; want local", why, err)
	}
}

func TestGlintLinkTreesRejectWorkerPCInvalidLists(t *testing.T) {
	p := newPCFirst(t)
	parent := filepath.Join(t.TempDir(), "parent")
	child := filepath.Join(parent, "nested")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(child, filepath.Join(p.root, "node_modules")); err != nil {
		t.Fatal(err)
	}
	rh := &config.RemoteHeavy{Host: "hostA", TreesEnv: "WORKER_PC_TREES"}
	cfg := &config.Config{RemoteHeavy: rh, Worktree: config.Worktree{Link: []config.WorktreeLink{{Paths: []string{"node_modules"}}}}}
	r := p.runner(cfg, nil, nil)
	r.remoteHeavy = rh
	list := filepath.Join(t.TempDir(), "trees")
	cases := []struct{ name, body string }{
		{"nested", parent + "\n"},
		{"missing", filepath.Join(t.TempDir(), "missing") + "\n"},
		{"relative", "relative\n"},
		{"overlap root", p.root + "\n"},
	}
	var tooMany []string
	for range 65 {
		tooMany = append(tooMany, t.TempDir())
	}
	cases = append(cases, struct{ name, body string }{"over 64 entries", strings.Join(tooMany, "\n")})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(list, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("WORKER_PC_TREES", list)
			task := &config.Task{Run: []config.Step{{Argv: []string{"glint", "check", "."}}}}
			why, err := r.stayHere(task, p.root, false)
			if err != nil || why == "" {
				t.Fatalf("invalid worker pc list would be sent to host: stayHere = %q, %v", why, err)
			}
			if tc.name == "nested" && !strings.Contains(why, "entries are nested") {
				t.Fatalf("nested worker pc entries were not rejected as nested: %q", why)
			}
		})
	}
}

func TestGlintLinkTreesRefreshesChangedTargets(t *testing.T) {
	p := newPCFirst(t)
	first, second := t.TempDir(), t.TempDir()
	link := filepath.Join(p.root, "node_modules")
	if err := os.Symlink(first, link); err != nil {
		t.Fatal(err)
	}
	rh := &config.RemoteHeavy{Host: "hostA", TreesEnv: "WORKER_PC_TREES"}
	cfg := &config.Config{RemoteHeavy: rh, Worktree: config.Worktree{Link: []config.WorktreeLink{{Paths: []string{"node_modules"}}}}}
	r := p.runner(cfg, nil, nil)
	r.remoteHeavy = rh
	task := &config.Task{Run: []config.Step{{Argv: []string{"glint", "check", "."}}}}
	readTargets := func() string {
		t.Helper()
		file, _, err := r.prepareLinkTrees(task)
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if got := readTargets(); !strings.Contains(got, first+"\n") {
		t.Fatalf("first target missing from list: %q", got)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(second, link); err != nil {
		t.Fatal(err)
	}
	if got := readTargets(); !strings.Contains(got, second+"\n") || strings.Contains(got, first+"\n") {
		t.Fatalf("updated targets = %q; want only %s", got, second)
	}
	if err := r.cleanupLinkTreesFiles(); err != nil {
		t.Fatal(err)
	}
}

func TestGlintLinkTreesPlacementUsesTaskEnvironment(t *testing.T) {
	p := newPCFirst(t)
	if err := os.Symlink(t.TempDir(), filepath.Join(p.root, "node_modules")); err != nil {
		t.Fatal(err)
	}
	rh := &config.RemoteHeavy{Host: "hostA", TreesEnv: "WORKER_PC_TREES"}
	cfg := &config.Config{RemoteHeavy: rh, Worktree: config.Worktree{Link: []config.WorktreeLink{{Paths: []string{"node_modules"}}}}}
	r := p.runner(cfg, nil, nil)
	r.remoteHeavy = rh
	valid := filepath.Join(t.TempDir(), "valid")
	if err := os.WriteFile(valid, []byte(t.TempDir()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	invalid := filepath.Join(t.TempDir(), "invalid")
	if err := os.WriteFile(invalid, []byte("relative\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WORKER_PC_TREES", valid)
	task := &config.Task{
		Env: map[string]string{"WORKER_PC_TREES": invalid},
		Run: []config.Step{{Argv: []string{"glint", "check", "."}}},
	}
	why, err := r.stayHere(task, p.root, false)
	if err != nil || why == "" {
		t.Fatalf("task's invalid list was ignored in favor of process environment: %q, %v", why, err)
	}
}

func TestRemoteTreesEnvIsTaskScopedAndTaskValueStaysLocal(t *testing.T) {
	p := newPCFirst(t)
	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(p.root, "node_modules")); err != nil {
		t.Fatal(err)
	}
	rh := &config.RemoteHeavy{Host: "hostA", Run: []string{"true"}, TreesEnv: "WORKER_PC_TREES"}
	cfg := &config.Config{RemoteHeavy: rh, Worktree: config.Worktree{Link: []config.WorktreeLink{{Paths: []string{"node_modules"}}}}}
	r := p.runner(cfg, nil, nil)
	r.remoteHeavy = rh
	own := filepath.Join(t.TempDir(), "own")
	shared := t.TempDir()
	if err := os.WriteFile(own, []byte(shared+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	task := &config.Task{Env: map[string]string{"WORKER_PC_TREES": own}, Run: []config.Step{{Argv: []string{"glint", "check", "."}}}}
	if why, err := r.glintPackagesHere(task); err != nil || why != "" {
		t.Fatalf("placement: %q %v", why, err)
	}
	cmd := exec.Command("glint", "check", ".")
	cmd.Env = os.Environ()
	remote := r.remoteCmd(context.Background(), cmd, task, map[string]string{"WORKER_PC_TREES": own}, "")
	var generated string
	for _, env := range remote.Env {
		if name, value, ok := strings.Cut(env, "="); ok && name == "WORKER_PC_TREES" {
			generated = value
		}
	}
	if generated == "" || generated == own {
		t.Fatalf("run list = %q, want a generated task list", generated)
	}
	data, err := os.ReadFile(generated)
	if err != nil || !strings.Contains(string(data), shared+"\n") || !strings.Contains(string(data), target+"\n") {
		t.Fatalf("generated list %q = %q, %v; want caller and link targets", generated, data, err)
	}
	for _, arg := range remote.Args {
		if arg == "WORKER_PC_TREES="+own {
			t.Fatalf("local list path passed to host: %v", remote.Args)
		}
	}
	other := &config.Task{}
	remote = r.remoteCmd(context.Background(), exec.Command("true"), other, nil, "")
	for _, env := range remote.Env {
		if strings.HasPrefix(env, "WORKER_PC_TREES=") && env != "WORKER_PC_TREES=" {
			t.Fatalf("unrelated task receives generated list: %v", remote.Env)
		}
	}
	var dirs []string
	for _, dir := range r.linkTreesTemps {
		dirs = append(dirs, dir)
	}
	if err := r.cleanupLinkTreesFiles(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range dirs {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("temporary list directory remains: %s", dir)
		}
	}
}

func TestGlintLinkTreesRequireTreesEnv(t *testing.T) {
	p := newPCFirst(t)
	if err := os.Symlink(t.TempDir(), filepath.Join(p.root, "node_modules")); err != nil {
		t.Fatal(err)
	}
	rh := &config.RemoteHeavy{Host: "hostA", Run: []string{"true"}}
	cfg := &config.Config{RemoteHeavy: rh, Worktree: config.Worktree{Link: []config.WorktreeLink{{Key: []string{"lock"}, Paths: []string{"node_modules"}, Setup: "install"}}}}
	r := p.runner(cfg, nil, nil)
	r.remoteHeavy = rh
	why, err := r.glintPackagesHere(&config.Task{Run: []config.Step{{Argv: []string{"glint", "check", "./..."}}}})
	if err != nil || why != "worktree.link links out of the work tree" {
		t.Fatalf("glintPackagesHere = %q, %v; want legacy stay reason", why, err)
	}
}

func TestBrokenGlintLinkStaysHere(t *testing.T) {
	p := newPCFirst(t)
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing"), filepath.Join(p.root, "node_modules")); err != nil {
		t.Fatal(err)
	}
	rh := &config.RemoteHeavy{Host: "hostA", TreesEnv: "WORKER_PC_TREES"}
	cfg := &config.Config{RemoteHeavy: rh, Worktree: config.Worktree{Link: []config.WorktreeLink{{Key: []string{"lock"}, Paths: []string{"node_modules"}, Setup: "install"}}}}
	r := p.runner(cfg, nil, nil)
	r.remoteHeavy = rh
	why, err := r.glintPackagesHere(&config.Task{Run: []config.Step{{Argv: []string{"glint", "check", "./..."}}}})
	if err != nil || !strings.Contains(why, "cannot be prepared") {
		t.Fatalf("glintPackagesHere = %q, %v; want broken-link stay reason", why, err)
	}
}

func TestGlintLinkTreesExtraInvalidListStaysHere(t *testing.T) {
	p := newPCFirst(t)
	if err := os.Symlink(t.TempDir(), filepath.Join(p.root, "node_modules")); err != nil {
		t.Fatal(err)
	}
	rh := &config.RemoteHeavy{TreesEnv: "WORKER_PC_TREES"}
	cfg := &config.Config{RemoteHeavy: rh, Worktree: config.Worktree{Link: []config.WorktreeLink{{Paths: []string{"node_modules"}}}}}
	r := p.runner(cfg, nil, nil)
	r.remoteHeavy = rh
	r.Extra = map[string]string{"WORKER_PC_TREES": "relative-list"}
	why, err := r.glintPackagesHere(&config.Task{Run: []config.Step{{Argv: []string{"glint", "check", "."}}}})
	if err != nil || why == "" {
		t.Fatalf("Extra invalid list placement = %q, %v; want local", why, err)
	}
}

func TestGlintLinkTreesRelativeCallerListUsesTaskDirectory(t *testing.T) {
	p := newPCFirst(t)
	if err := os.Mkdir(filepath.Join(p.root, "run"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(p.root, "node_modules")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.root, "run", "trees"), []byte(t.TempDir()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rh := &config.RemoteHeavy{TreesEnv: "WORKER_PC_TREES"}
	cfg := &config.Config{RemoteHeavy: rh, Worktree: config.Worktree{Link: []config.WorktreeLink{{Paths: []string{"node_modules"}}}}}
	r := p.runner(cfg, nil, nil)
	r.remoteHeavy = rh
	t.Setenv("WORKER_PC_TREES", "")
	task := &config.Task{Dir: "run", Env: map[string]string{"WORKER_PC_TREES": "trees"}, Run: []config.Step{{Argv: []string{"glint", "check", "."}}}}
	if why, err := r.glintPackagesHere(task); err != nil || why != "" {
		t.Fatalf("relative task list placement = %q, %v; want remote", why, err)
	}
}

func TestGlintLinkTreesPreparationFailureStaysHere(t *testing.T) {
	p := newPCFirst(t)
	if err := os.Symlink(t.TempDir(), filepath.Join(p.root, "node_modules")); err != nil {
		t.Fatal(err)
	}
	rh := &config.RemoteHeavy{TreesEnv: "WORKER_PC_TREES"}
	cfg := &config.Config{RemoteHeavy: rh, Worktree: config.Worktree{Link: []config.WorktreeLink{{Paths: []string{"node_modules"}}}}}
	r := p.runner(cfg, nil, nil)
	r.remoteHeavy = rh
	var stderr bytes.Buffer
	r.Stderr = &stderr
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	task := &config.Task{Run: []config.Step{{Argv: []string{"glint", "check", "."}}}}
	remote, why, err := r.placeHeavy(context.Background(), "test", task, p.root, nil)
	if err != nil || remote || !strings.Contains(why, "cannot be prepared") || !strings.Contains(stderr.String(), why) {
		t.Fatalf("failed list preparation placement = (%v, %q), %v; stderr %q; want local with graft reason", remote, why, err, stderr.String())
	}
}

func TestGlintLinkTreesRejectUnencodableTarget(t *testing.T) {
	p := newPCFirst(t)
	target := filepath.Join(t.TempDir(), "line\nbreak")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(p.root, "node_modules")); err != nil {
		t.Fatal(err)
	}
	rh := &config.RemoteHeavy{TreesEnv: "WORKER_PC_TREES"}
	cfg := &config.Config{RemoteHeavy: rh, Worktree: config.Worktree{Link: []config.WorktreeLink{{Paths: []string{"node_modules"}}}}}
	r := p.runner(cfg, nil, nil)
	r.remoteHeavy = rh
	why, err := r.glintPackagesHere(&config.Task{Run: []config.Step{{Argv: []string{"glint", "check", "."}}}})
	if err != nil || why == "" {
		t.Fatalf("newline target placement = %q, %v; want local", why, err)
	}
}

func TestGlintLinkTreesRejectWorkerPCTreeOverLimit(t *testing.T) {
	p := newPCFirst(t)
	target := filepath.Join(t.TempDir(), "large")
	f, err := os.Create(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(workerPCTreeMaxBytes + 1); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(p.root, "node_modules")); err != nil {
		t.Fatal(err)
	}
	rh := &config.RemoteHeavy{TreesEnv: "WORKER_PC_TREES"}
	cfg := &config.Config{RemoteHeavy: rh, Worktree: config.Worktree{Link: []config.WorktreeLink{{Paths: []string{"node_modules"}}}}}
	r := p.runner(cfg, nil, nil)
	r.remoteHeavy = rh
	why, err := r.glintPackagesHere(&config.Task{Run: []config.Step{{Argv: []string{"glint", "check", "."}}}})
	if err != nil || !strings.Contains(why, "4 GiB") {
		t.Fatalf("oversized target placement = %q, %v; want local with size reason", why, err)
	}
}

func TestRemotePassEnvDoesNotForwardWorkerPCTreesPath(t *testing.T) {
	p := newPCFirst(t)
	rh := &config.RemoteHeavy{Host: "hostA", Run: []string{"true"}, TreesEnv: "WORKER_PC_TREES"}
	r := p.runner(&config.Config{RemoteHeavy: rh}, nil, nil)
	r.remoteHeavy = rh
	localList := filepath.Join(t.TempDir(), "trees")
	t.Setenv("WORKER_PC_TREES", localList)
	t.Setenv(PassEnvEnv, "WORKER_PC_TREES")
	cmd := r.remoteCmd(context.Background(), exec.Command("glint", "check", "."), &config.Task{}, nil, "")
	for _, arg := range cmd.Args {
		if arg == "WORKER_PC_TREES="+localList {
			t.Fatalf("local caller list path forwarded to host: %v", cmd.Args)
		}
	}
}
