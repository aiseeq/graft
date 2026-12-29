package tasks

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/stats"
)

// seedGitHEAD gives an initialized test repository a HEAD without touching
// its working files or index.
func seedGitHEAD(t *testing.T, dir string) string {
	t.Helper()
	run := func(input string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Stdin = dir, strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	gittest.Init(t, dir)
	tree := run("", "mktree")
	head := run("initial\n", "-c", "user.name=Probe", "-c", "user.email=probe@example.invalid", "commit-tree", tree)
	run("", "update-ref", "HEAD", head)
	return head
}

func seedGitIndexForRefresh(t *testing.T, dir string) {
	t.Helper()
	parent := seedGitHEAD(t, dir)
	writeTestFile(t, filepath.Join(dir, "tracked.txt"), "tracked\n")
	cmd := exec.Command("git", "hash-object", "-w", "tracked.txt")
	cmd.Dir = dir
	blob, err := cmd.Output()
	if err != nil {
		t.Fatalf("git hash-object: %v", err)
	}
	cmd = exec.Command("git", "update-index", "--add", "--cacheinfo", "100755,"+strings.TrimSpace(string(blob))+",tracked.txt")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git update-index: %v\n%s", err, out)
	}
	cmd = exec.Command("git", "write-tree")
	cmd.Dir = dir
	tree, err := cmd.Output()
	if err != nil {
		t.Fatalf("git write-tree: %v", err)
	}
	cmd = exec.Command("git", "-c", "user.name=Probe", "-c", "user.email=probe@example.invalid", "commit-tree", strings.TrimSpace(string(tree)), "-p", parent)
	cmd.Dir = dir
	commit, err := cmd.Output()
	if err != nil {
		t.Fatalf("git commit-tree: %v", err)
	}
	cmd = exec.Command("git", "update-ref", "HEAD", strings.TrimSpace(string(commit)))
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git update-ref: %v\n%s", err, out)
	}
}

func enablePCFirstGit(t *testing.T) {
	t.Helper()
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "graft", "config.yaml")
	data := strings.Replace(readTestFile(t, path), "  when: always\n", "  when: always\n  git: true\n", 1)
	writeTestFile(t, path, data)
}

func setPCFirstRunGit(t *testing.T, p *pcFirst) string {
	t.Helper()
	state := filepath.Dir(p.snapshotRun)
	markers := filepath.Join(state, "commands")
	run, runGit := filepath.Join(state, "run-only.sh"), filepath.Join(state, "run-git.sh")
	writeTestFile(t, run, "printf 'run\\n' >> '"+markers+"'\nexec bash '"+p.snapshotRun+"' \"$@\"\n")
	writeTestFile(t, runGit, "printf 'run_git\\n' >> '"+markers+"'\nexec bash '"+p.run+"' \"$@\"\n")
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "graft", "config.yaml")
	data := "remote_heavy:\n  host: hostA\n  up: [/bin/true]\n  run: [bash, '" + run + "', --tree, '{root}', --]\n  run_git: [bash, '" + runGit + "', --tree, '{root}', --]\n  threads: 4\n  when: always\n"
	writeTestFile(t, path, data)
	return markers
}

func TestExecHeavySelectsRunGitByText(t *testing.T) {
	for _, tc := range []struct {
		text string
		want string
	}{
		{"echo git", "run_git"},
		{"echo .git/index", "run_git"},
		{"printf plain text", "run"},
		{"echo digit glint gitleaks .github", "run"},
	} {
		t.Run(tc.text, func(t *testing.T) {
			p := newPCFirst(t)
			markers := setPCFirstRunGit(t, p)
			r := p.runner(&config.Config{}, io.Discard, io.Discard)
			if err := r.Exec(context.Background(), p.root, []string{"sh", "-c", tc.text}, true, false); err != nil {
				t.Fatalf("exec: %v", err)
			}
			if got := strings.TrimSpace(readTestFile(t, markers)); got != tc.want || p.callCount(t) != 1 {
				t.Fatalf("commands=%q host calls=%d, want %q/1", got, p.callCount(t), tc.want)
			}
		})
	}
}

func TestRemoteCmdWithGitMetadataSkipsGitDetection(t *testing.T) {
	p := newPCFirst(t)
	setPCFirstRunGit(t, p)
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	r.remoteHeavy = &config.RemoteHeavy{
		Run:    []string{"bash", "--tree", config.RootPlaceholder},
		RunGit: []string{"bash", "--tree", config.RootPlaceholder},
		When:   "always",
	}
	r.userRemote = true

	cmd := r.remoteCmd(context.Background(), exec.Command("git", "status"), nil, map[string]string{}, "")
	w := r.hostLists[cmd]
	if w == nil {
		t.Fatal("remote command did not install the write wrapper")
	}
	if w.detectGit {
		t.Fatal("run_git command detects Git calls")
	}
	if got := cmd.Args[len(cmd.Args)-5]; got != "yes" {
		t.Fatalf("run_git wrapper does not ignore Git index writes: %q", cmd.Args)
	}
}

func TestRemoteCmdUsesRunGitRootPlaceholder(t *testing.T) {
	p := newPCFirst(t)
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	r.remoteHeavy = &config.RemoteHeavy{
		Run:    []string{"bash", "--tree"},
		RunGit: []string{"bash", "--tree", config.RootPlaceholder},
		When:   "always",
	}
	r.userRemote = true
	r.frames = []*frame{{remote: true, heavy: true}}
	stepDir := filepath.Join(p.root, "nested")
	if err := os.MkdirAll(stepDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "status")
	cmd.Dir = stepDir
	remote := r.remoteCmd(context.Background(), cmd, nil, nil, "")
	if remote.Dir != stepDir {
		t.Fatalf("run_git root placeholder used Dir %q, want step dir %q", remote.Dir, stepDir)
	}
}

func TestExecHeavyHostGitMemorySelectsRunGit(t *testing.T) {
	p := newPCFirst(t)
	markers := setPCFirstRunGit(t, p)
	step := config.Step{Argv: []string{"sh", "-c", "echo clean"}, Source: "sh -c echo clean"}
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	seedPrices(t, p.root, []stats.Record{{
		Kind: stats.KindStep, Task: ExecTask, Step: step.Source, Project: p.root,
		Here: WhyHostGit + "status", HostGitRule: hostGitRule,
		HostWroteKey: r.hostWroteMemoryKey(step, ""), Time: time.Now(),
	}})
	var stderr bytes.Buffer
	r = p.runner(&config.Config{}, io.Discard, &stderr)
	if err := r.Exec(context.Background(), p.root, step.Argv, true, false); err != nil {
		t.Fatalf("exec: %v\n%s", err, stderr.String())
	}
	data, readErr := os.ReadFile(markers)
	if readErr != nil {
		t.Fatalf("marker file: %v admissions=%d stderr=%q", readErr, p.admitted, stderr.String())
	}
	if got := strings.TrimSpace(string(data)); got != "run_git" || p.admitted != 0 {
		t.Fatalf("commands=%q admissions=%d stderr=%q, want run_git/0", got, p.admitted, stderr.String())
	}
}

func appendForeignHostMemoryStats(t *testing.T) {
	t.Helper()
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	line := []byte("{\"kind\":\"other\",\"padding\":\"" + strings.Repeat("x", 1024) + "\"}\n")
	for n := 0; n < (8<<20)/len(line)+1; n++ {
		if _, err := f.Write(line); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestExecHeavyHostGitMemoryBeyondTail(t *testing.T) {
	p := newPCFirst(t)
	markers := setPCFirstRunGit(t, p)
	step := config.Step{Argv: []string{"sh", "-c", "echo clean"}, Source: "sh -c echo clean"}
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	seedPrices(t, p.root, []stats.Record{{
		Kind: stats.KindStep, Task: ExecTask, Step: step.Source, Project: p.root,
		Here: WhyHostGit + "status", HostGitRule: hostGitRule,
		HostWroteKey: r.hostWroteMemoryKey(step, ""), Time: time.Now(),
	}})
	appendForeignHostMemoryStats(t)
	var stderr bytes.Buffer
	r = p.runner(&config.Config{}, io.Discard, &stderr)
	if err := r.Exec(context.Background(), p.root, step.Argv, true, false); err != nil {
		t.Fatalf("exec: %v\n%s", err, stderr.String())
	}
	if got := strings.TrimSpace(readTestFile(t, markers)); got != "run_git" {
		t.Fatalf("commands=%q, want run_git; stderr=%s", got, stderr.String())
	}
}

// A line written by a graft that kept no index (an older binary) after the
// index was built reaches it from the tail, so the memory outlives the tail.
func TestExecHeavyHostGitMemoryOfAGraftWithoutIndex(t *testing.T) {
	p := newPCFirst(t)
	markers := setPCFirstRunGit(t, p)
	step := config.Step{Argv: []string{"sh", "-c", "echo clean"}, Source: "sh -c echo clean"}
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	r.loadHostWroteMemory() // builds the index before the line is there
	seedPrices(t, p.root, []stats.Record{{
		Kind: stats.KindStep, Task: ExecTask, Step: step.Source, Project: p.root,
		Here: WhyHostGit + "status", HostGitRule: hostGitRule,
		HostWroteKey: r.hostWroteMemoryKey(step, ""), Time: time.Now(),
	}})
	var stderr bytes.Buffer
	r = p.runner(&config.Config{}, io.Discard, &stderr)
	r.loadHostWroteMemory() // a run while the line is in the tail
	appendForeignHostMemoryStats(t)
	r = p.runner(&config.Config{}, io.Discard, &stderr)
	if err := r.Exec(context.Background(), p.root, step.Argv, true, false); err != nil {
		t.Fatalf("exec: %v\n%s", err, stderr.String())
	}
	if got := strings.TrimSpace(readTestFile(t, markers)); got != "run_git" {
		t.Fatalf("commands=%q, want run_git; stderr=%s", got, stderr.String())
	}
}

func TestHostWroteMemoryBeyondTail(t *testing.T) {
	p := newPCFirst(t)
	step := config.Step{Argv: []string{"sh", "-c", "echo clean"}, Source: "sh -c echo clean"}
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	want := WhyHostWrote + "output.txt"
	seedPrices(t, p.root, []stats.Record{{Kind: stats.KindStep, Task: ExecTask, Step: step.Source,
		Project: p.root, Here: want, HostWroteRule: hostWroteRule, HostWroteKey: r.hostWroteMemoryKey(step, ""), Time: time.Now()}})
	appendForeignHostMemoryStats(t)
	if got := r.hostWroteBefore(step, nil); got != want {
		t.Fatalf("host write memory=%q, want %q", got, want)
	}
}

func TestExecHeavyHostGitMemoryIsSharedByRepositoryWorktrees(t *testing.T) {
	p := newPCFirst(t)
	seedGitHEAD(t, p.root)
	worktree := filepath.Join(t.TempDir(), "worktree")
	cmd := exec.Command("git", "worktree", "add", "--detach", worktree, "HEAD")
	cmd.Dir = p.root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v\n%s", err, out)
	}
	setPCFirstRunGit(t, p)
	step := config.Step{Argv: []string{"sh", "-c", "echo clean"}, Source: "sh -c echo clean"}
	repo, err := gitx.Open(p.root)
	if err != nil {
		t.Fatal(err)
	}
	first := p.runner(&config.Config{}, io.Discard, io.Discard)
	first.Repo = repo
	seedPrices(t, p.root, []stats.Record{{
		Kind: stats.KindStep, Task: ExecTask, Step: step.Source, Project: p.root,
		Here: WhyHostGit + "status", HostGitRule: hostGitRule,
		HostWroteKey: first.hostWroteMemoryKey(step, ""), Time: time.Now(),
	}})
	var stderr bytes.Buffer
	second := p.runner(&config.Config{}, io.Discard, &stderr)
	second.Root = worktree
	second.Repo, err = gitx.Open(worktree)
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Exec(context.Background(), worktree, step.Argv, true, false); err != nil {
		t.Fatalf("second worktree exec: %v\n%s", err, stderr.String())
	}
	if got := strings.TrimSpace(readTestFile(t, filepath.Join(filepath.Dir(p.snapshotRun), "commands"))); got != "run_git" {
		t.Fatalf("same repository worktree used %q; want run_git", got)
	}

	sharedCache := os.Getenv("XDG_CACHE_HOME")
	other := newPCFirst(t)
	t.Setenv("XDG_CACHE_HOME", sharedCache)
	seedGitHEAD(t, other.root)
	otherMarkers := setPCFirstRunGit(t, other)
	otherRunner := other.runner(&config.Config{}, io.Discard, io.Discard)
	otherRunner.Repo, err = gitx.Open(other.root)
	if err != nil {
		t.Fatal(err)
	}
	if err := otherRunner.Exec(context.Background(), other.root, step.Argv, true, false); err != nil {
		t.Fatalf("other repository exec: %v", err)
	}
	if got := strings.TrimSpace(readTestFile(t, otherMarkers)); got != "run" {
		t.Fatalf("independent repository used %q; want run", got)
	}
}

func TestHostWroteMemoryReadsLegacyTreeKey(t *testing.T) {
	p := newPCFirst(t)
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	var err error
	r.Repo, err = gitx.Open(p.root)
	if err != nil {
		t.Fatal(err)
	}
	step := config.Step{Argv: []string{"sh", "-c", "echo clean"}, Source: "sh -c echo clean"}
	seedPrices(t, p.root, []stats.Record{{
		Kind: stats.KindStep, Task: ExecTask, Step: step.Source, Project: p.root,
		Here: WhyHostWrote + "legacy.out", HostWroteRule: hostWroteRule, HostWroteKey: r.pathHostWroteMemoryKey(step, ""),
	}})
	reader := p.runner(&config.Config{}, io.Discard, io.Discard)
	reader.Repo, err = gitx.Open(p.root)
	if err != nil {
		t.Fatal(err)
	}
	if got := reader.hostWroteBefore(step, nil); got != WhyHostWrote+"legacy.out" {
		t.Fatalf("legacy tree key reason = %q, want old reason", got)
	}
}

func TestHostWroteMemoryReadsLegacyTreeTextKey(t *testing.T) {
	p := newPCFirst(t)
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	var err error
	r.Repo, err = gitx.Open(p.root)
	if err != nil {
		t.Fatal(err)
	}
	step := config.Step{Argv: []string{"sh", "-c", "echo clean"}, Source: "sh -c echo clean"}
	legacyTextKey := r.pathStepTextHostWroteMemoryKey(step, "")
	r.hostWroteMemory = map[string]string{legacyTextKey: WhyHostWrote + "legacy-text.out"}
	if got := r.hostWroteBefore(step, nil); got != WhyHostWrote+"legacy-text.out" {
		t.Fatalf("legacy tree text key reason = %q, want old reason", got)
	}
}

func TestNoTreeHostGitMarkerRetriesHereAndGitTreeUsesRunGit(t *testing.T) {
	for _, noTree := range []bool{true, false} {
		name := "git-tree"
		if noTree {
			name = "tree-without-git"
		}
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			if !noTree {
				seedGitHEAD(t, p.root)
			}
			markers := setPCFirstRunGit(t, p)
			var stderr bytes.Buffer
			r := p.runner(&config.Config{}, io.Discard, &stderr)
			r.NoTree = noTree
			r.remoteHeavy = &config.RemoteHeavy{
				Host:   "hostA",
				Run:    []string{"bash", filepath.Join(filepath.Dir(p.snapshotRun), "run-only.sh"), "--tree", "{root}", "--"},
				RunGit: []string{"bash", filepath.Join(filepath.Dir(p.snapshotRun), "run-git.sh"), "--tree", "{root}", "--"},
				When:   "always",
			}
			r.userRemote = true
			step := config.Step{Argv: []string{"sh", "-c", `a=gi; b=t; "$a$b" status --short`}, Source: "sh -c indirect git"}
			r.frames = []*frame{{task: "probe", remote: true, heavy: true, hostWroteKey: r.hostWroteKey(step, nil)}}
			r.hostWrote = hostWrote{why: WhyHostGit + "git status"}
			if noTree {
				r.hostWroteMemory = map[string]string{}
				r.hostGitMemory = map[string]string{r.hostWroteKey(step, nil): WhyHostGit + "git status"}
				if got := r.hostWroteBefore(step, nil); got != WhyNoTreeGit {
					t.Fatalf("remembered no-Git reason = %q, want %q", got, WhyNoTreeGit)
				}
				r.hostGitMemory = nil
			}
			retried, err := r.retryHostGit(step.Source, errHostWrote, r.snapshotFrameResults(), func() error {
				if noTree {
					if r.frames[0].remote || r.shouldRunGit(step.Argv, r.Root, nil) {
						t.Fatal("tree without Git retry stayed remote or selected run_git")
					}
					cmd := exec.Command("sh", "-c", `printf 'here\n' >> "$MARKERS"`)
					cmd.Env = append(os.Environ(), "MARKERS="+markers)
					return cmd.Run()
				}
				if !r.frames[0].remote || !r.shouldRunGit(step.Argv, r.Root, nil) {
					t.Fatal("Git tree retry did not select run_git remotely")
				}
				cmd := exec.Command("sh", "-c", `a=gi; b=t; "$a$b" status --short`)
				cmd.Dir = p.root
				cmd.Env = os.Environ()
				cmd = r.remoteCmd(context.Background(), cmd, nil, nil, "")
				return cmd.Run()
			})
			if !retried || err != nil {
				t.Fatalf("retry = %v, %v; want successful retry", retried, err)
			}
			if noTree {
				if got := strings.TrimSpace(readTestFile(t, markers)); got != "here" || !strings.Contains(stderr.String(), "tree has no Git repository") {
					t.Fatalf("markers=%q stderr=%q; want local retry and no run_git", got, stderr.String())
				}
			} else if got := strings.TrimSpace(readTestFile(t, markers)); got != "run_git" || !strings.Contains(stderr.String(), "repeating step via run_git") {
				t.Fatalf("markers=%q stderr=%q; want run_git retry", got, stderr.String())
			}
		})
	}
}

func TestExecHeavyLegacyHostGitMemorySelectsRunGit(t *testing.T) {
	p := newPCFirst(t)
	markers := setPCFirstRunGit(t, p)
	step := config.Step{Argv: []string{"sh", "-c", "echo clean"}, Source: "sh -c echo clean"}
	seedPrices(t, p.root, []stats.Record{{
		Kind: stats.KindStep, Task: ExecTask, Step: step.Source, Project: p.root,
		Here: WhyHostGit + "status", HostGitRule: hostGitRule, Time: time.Now(),
	}})
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	if err := r.Exec(context.Background(), p.root, step.Argv, true, false); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(readTestFile(t, markers)); got != "run_git" || p.admitted != 0 {
		t.Fatalf("commands=%q admissions=%d, want run_git/0", got, p.admitted)
	}
}

func TestExecHeavyHostGitMarkerRetriesOnRunGitAndRemembers(t *testing.T) {
	p := newPCFirst(t)
	seedGitHEAD(t, p.root)
	markers := setPCFirstRunGit(t, p)
	argv := []string{"sh", "-c", `a=gi; b=t; "$a$b" status --short`}
	var stderr bytes.Buffer
	for i := range 2 {
		r := p.runner(&config.Config{}, io.Discard, &stderr)
		if err := r.Exec(context.Background(), p.root, argv, true, false); err != nil {
			t.Fatalf("exec %d: %v\n%s", i+1, err, stderr.String())
		}
	}
	if got := strings.Fields(readTestFile(t, markers)); len(got) != 3 || strings.Join(got, ",") != "run,run_git,run_git" || p.admitted != 0 {
		t.Fatalf("commands=%q admissions=%d stderr=%q, want run,run_git,run_git / 0", got, p.admitted, stderr.String())
	}
	if !strings.Contains(stderr.String(), "repeating step via run_git because it used Git on the host") {
		t.Fatalf("missing retry explanation: %q", stderr.String())
	}
	var actual []stats.Record
	for _, rec := range stepRecords(t) {
		if rec.Step == strings.Join(argv, " ") {
			actual = append(actual, rec)
		}
	}
	if len(actual) != 3 { // first attempt, its retry, then the remembered run
		t.Fatalf("want three real step records across two execs, got %+v", actual)
	}
	if actual[0].Host == "" || actual[0].Here != "" {
		t.Errorf("first attempt placement = host %q here %q; want host only", actual[0].Host, actual[0].Here)
	}
	if actual[1].Host != "hostA" || actual[1].Here != "" || actual[1].WallS <= 0 {
		t.Errorf("retry placement = host %q here %q wall=%v; want host with its time", actual[1].Host, actual[1].Here, actual[1].WallS)
	}
	if actual[2].Host == "" || actual[2].Here != "" {
		t.Errorf("remembered placement = host %q here %q; want run_git on host", actual[2].Host, actual[2].Here)
	}
}

func TestPlacedStepHostGitMarkerRetriesOnRunGit(t *testing.T) {
	p := newPCFirst(t)
	seedGitHEAD(t, p.root)
	markers := setPCFirstRunGit(t, p)
	var stderr bytes.Buffer
	r := p.runner(&config.Config{}, io.Discard, &stderr)
	r.remoteHeavy = &config.RemoteHeavy{
		Host: "hostA", Run: []string{"bash", filepath.Join(filepath.Dir(p.snapshotRun), "run-only.sh"), "--tree", "{root}", "--"},
		RunGit: []string{"bash", filepath.Join(filepath.Dir(p.snapshotRun), "run-git.sh"), "--tree", "{root}", "--"}, When: "always",
	}
	r.userRemote = true
	step := config.Step{Argv: []string{"sh", "-c", `a=gi; b=t; "$a$b" status --short`}, Source: "sh -c indirect git"}
	task := &config.Task{}
	r.frames = []*frame{{task: "probe", remote: true, heavy: true, hostWroteKey: r.hostWroteKey(step, task)}}
	if err := r.placedStep(context.Background(), step, task, nil, "", false); err != nil {
		t.Fatalf("placed step: %v\n%s", err, stderr.String())
	}
	if got := strings.Join(strings.Fields(readTestFile(t, markers)), ","); got != "run,run_git" || r.retryingHostGit {
		t.Fatalf("commands=%s retrying=%v, want run,run_git and reset flag", got, r.retryingHostGit)
	}
	if !strings.Contains(stderr.String(), "repeating step via run_git because it used Git on the host") {
		t.Fatalf("missing retry explanation: %q", stderr.String())
	}
}

func TestExecHeavyTreeWriteWinsOverHostGitMarker(t *testing.T) {
	p := newPCFirst(t)
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	r.hostLists = map[*exec.Cmd]*hostWrites{}
	r.hostLists[cmd] = &hostWrites{refusal: "!result.txt (symbolic link)", git: []string{"status"}}
	err := r.noteHostWrites(t.Context(), cmd, "step", &config.Task{}, nil)
	if !errors.Is(err, errHostWrote) {
		t.Fatalf("noteHostWrites error = %v, want tree-write fallback", err)
	}
	if !strings.HasPrefix(r.hostWrote.why, WhyHostWrote) || strings.HasPrefix(r.hostWrote.why, WhyHostGit) {
		t.Fatalf("reason = %q, want file-write reason to win", r.hostWrote.why)
	}
}

func TestExecHeavyFailedRunGitRetryIsRemembered(t *testing.T) {
	p := newPCFirst(t)
	seedGitHEAD(t, p.root)
	markers := setPCFirstRunGit(t, p)
	runGit := filepath.Join(filepath.Dir(p.snapshotRun), "run-git.sh")
	writeTestFile(t, runGit, "printf 'run_git\\n' >> '"+markers+"'\nexec bash '"+p.run+"' \"$@\"\n")
	argv := []string{"sh", "-c", `a=gi; b=t; "$a$b" status --short; exit 7`}
	var stderr bytes.Buffer
	r := p.runner(&config.Config{}, io.Discard, &stderr)
	for i := range 2 {
		if err := r.Exec(context.Background(), p.root, argv, true, false); err == nil {
			t.Fatalf("exec %d unexpectedly succeeded", i+1)
		}
		if i == 0 && len(r.hostGitMemory) == 0 {
			t.Fatal("failed run_git retry was not remembered in this runner")
		}
	}
	if got := strings.Join(strings.Fields(readTestFile(t, markers)), ","); got != "run,run_git,run_git" {
		t.Fatalf("commands=%s, want run,run_git,run_git", got)
	}
}

func TestRetryHostGitFailureIsRemembered(t *testing.T) {
	p := newPCFirst(t)
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	r.remoteHeavy = &config.RemoteHeavy{RunGit: []string{"run_git"}}
	r.frames = []*frame{{hostWroteKey: "retry-key"}}
	r.hostWrote = hostWrote{why: WhyHostGit + "git status"}
	wantErr := errors.New("run_git failed")
	retried, err := r.retryHostGit("git status", errHostWrote, r.snapshotFrameResults(), func() error { return wantErr })
	if !retried || !errors.Is(err, wantErr) {
		t.Fatalf("retry = %v, %v; want true and %v", retried, err, wantErr)
	}
	if r.hostGitMemory["retry-key"] == "" {
		t.Fatal("failed run_git retry was not remembered")
	}
	if r.retryingHostGit {
		t.Fatal("retryingHostGit was not reset")
	}
}

func TestExecHeavyRunGitRetryBrokenFallsBackHere(t *testing.T) {
	p := newPCFirst(t)
	seedGitHEAD(t, p.root)
	markers := setPCFirstRunGit(t, p)
	runGit := filepath.Join(filepath.Dir(p.snapshotRun), "run-git.sh")
	writeTestFile(t, runGit, "printf 'run_git\\n' >> '"+markers+"'\nprintf '%s\\n' \"$*\" >> '"+p.calls+"'\necho 'hostA queue longer than 3m' >&2\nexit 125\n")
	argv := []string{"sh", "-c", `a=gi; b=t; "$a$b" status --short`}
	var stderr bytes.Buffer
	r := p.runner(&config.Config{}, io.Discard, &stderr)
	if err := r.Exec(context.Background(), p.root, argv, true, false); err != nil {
		t.Fatalf("exec: %v", err)
	}
	if got := strings.Fields(readTestFile(t, markers)); len(got) != 2 || strings.Join(got, ",") != "run,run_git" || p.admitted != 1 {
		t.Fatalf("commands=%q admissions=%d stderr=%q, want run,run_git / 1", got, p.admitted, stderr.String())
	}
}

func useGitSnapshot(t *testing.T, p *pcFirst, markers string) {
	t.Helper()
	writeTestFile(t, filepath.Join(filepath.Dir(p.snapshotRun), "run-git.sh"), "echo run_git >> '"+markers+"'\nexec bash '"+p.snapshotRun+"' --with-git \"$@\"\n")
}

func TestExecHeavyRunGitTreeWriteComesBack(t *testing.T) {
	p := newPCFirst(t)
	markers := setPCFirstRunGit(t, p)
	useGitSnapshot(t, p, markers)
	var stderr bytes.Buffer
	r := p.runner(&config.Config{}, io.Discard, &stderr)
	if err := r.Exec(context.Background(), p.root, []string{"python3", "-c", `import pathlib; pathlib.Path("output.txt").write_text("git")`}, true, false); err != nil {
		t.Fatalf("exec: %v\n%s", err, stderr.String())
	}
	data, readErr := os.ReadFile(markers)
	if readErr != nil {
		t.Fatalf("marker file: %v admissions=%d stderr=%q", readErr, p.admitted, stderr.String())
	}
	if got := strings.TrimSpace(string(data)); got != "run_git" || p.admitted != 0 || !strings.Contains(stderr.String(), "returned 1 path: output.txt") || readTestFile(t, filepath.Join(p.root, "output.txt")) != "git" {
		t.Fatalf("commands=%q admissions=%d stderr=%q, want the write from run_git", got, p.admitted, stderr.String())
	}
}

func TestExecHeavyHostGitMetadata(t *testing.T) {
	p := newPCFirst(t)
	head := seedGitHEAD(t, p.root)
	setPCFirstRemoteRun(t, []string{"bash", p.snapshotRun, "--with-git", "--tree", "{root}", "--"})
	enablePCFirstGit(t)
	writeTestFile(t, filepath.Join(p.root, "child.sh"), "test -d .git || exit 1\ncommand -v git\n")
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	r := p.runner(&config.Config{}, &stdout, &stderr)
	steps := [][]string{{"sh", "child.sh"}, {"/usr/bin/git", "rev-parse", "HEAD"}}
	var memory []stats.Record
	for _, argv := range steps {
		// Even a current Git memory must not hold or renew the step.
		step := config.Step{Argv: argv, Source: strings.Join(argv, " ")}
		memory = append(memory, stats.Record{
			Kind: stats.KindStep, Task: ExecTask, Step: step.Source, Project: p.root,
			Here: WhyHostGit + "status", HostGitRule: hostGitRule,
			HostWroteKey: r.hostWroteMemoryKey(step, ""),
		})
	}
	seedPrices(t, p.root, memory)
	for _, argv := range steps {
		if err := r.Exec(context.Background(), p.root, argv, true, false); err != nil {
			t.Fatalf("exec %q: %v\n%s", argv, err, &stderr)
		}
	}
	if p.callCount(t) != 2 || p.admitted != 0 || stdout.String() != git+"\n"+head+"\n" ||
		strings.Contains(stderr.String(), WhyHostGit) || strings.Contains(stderr.String(), hostGitMarker) {
		t.Fatalf("host calls=%d admissions=%d stdout=%q stderr=%q", p.callCount(t), p.admitted, &stdout, &stderr)
	}
	recs := stepRecords(t)
	if len(recs) != len(memory)+len(steps) {
		t.Fatalf("want one new record per step, got %+v", recs)
	}
	for _, rec := range recs[len(memory):] {
		if rec.Host != "hostA" || rec.HostGitRule != 0 || rec.HostWroteKey != "" {
			t.Fatalf("Git metadata step left memory or ran here: %+v", rec)
		}
	}
}

func TestExecHeavyGitMetadataIndexWritesAreIgnored(t *testing.T) {
	for _, argv := range [][]string{
		{"git", "status", "--porcelain"},
		{"git", "diff", "--quiet"},
		{"git", "describe", "--always", "--dirty"},
	} {
		t.Run(strings.Join(argv[1:], "_"), func(t *testing.T) {
			p := newPCFirst(t)
			seedGitIndexForRefresh(t, p.root)
			t.Setenv("PATH", "/usr/bin:/bin")
			setPCFirstRemoteRun(t, []string{"bash", p.snapshotRun, "--with-git", "--tree", "{root}", "--"})
			enablePCFirstGit(t)
			var stderr bytes.Buffer
			for range 2 {
				r := p.runner(&config.Config{}, io.Discard, &stderr)
				if err := r.Exec(context.Background(), p.root, argv, true, false); err != nil {
					t.Fatalf("exec %q: %v\n%s", argv, err, stderr.String())
				}
			}
			if p.callCount(t) != 2 || p.admitted != 0 || strings.Contains(stderr.String(), "wrote files there:") || strings.Contains(stderr.String(), WhyHostGit) {
				t.Fatalf("host calls=%d admissions=%d stderr=%q", p.callCount(t), p.admitted, stderr.String())
			}
			for _, rec := range stepRecords(t) {
				if rec.Host != "hostA" || rec.HostWroteKey != "" || rec.HostGitRule != 0 {
					t.Fatalf("git metadata created retry memory: %+v", rec)
				}
			}
		})
	}
}

func TestExecHeavyGitIndexWithParentSymlinkIsIgnored(t *testing.T) {
	p := newPCFirst(t)
	seedGitIndexForRefresh(t, p.root)
	t.Setenv("PATH", "/usr/bin:/bin")
	setPCFirstLinkedSnapshotRun(t, p, "parent", true)
	enablePCFirstGit(t)
	var stderr bytes.Buffer
	for range 2 {
		r := p.runner(&config.Config{}, io.Discard, &stderr)
		if err := r.Exec(context.Background(), p.root, []string{"git", "status", "--porcelain"}, true, false); err != nil {
			t.Fatalf("exec: %v\n%s", err, stderr.String())
		}
	}
	if p.callCount(t) != 2 || p.admitted != 0 || strings.Contains(stderr.String(), "wrote files there:") {
		t.Fatalf("host calls=%d admissions=%d stderr=%q", p.callCount(t), p.admitted, stderr.String())
	}
}

func TestExecHeavyNestedGitIndexWritesAreIgnored(t *testing.T) {
	p := newPCFirst(t)
	nested := filepath.Join(p.root, "vendor", "lib")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	seedGitIndexForRefresh(t, nested)
	t.Setenv("PATH", "/usr/bin:/bin")
	setPCFirstRemoteRun(t, []string{"bash", p.snapshotRun, "--with-git", "--tree", "{root}", "--"})
	enablePCFirstGit(t)
	var stderr bytes.Buffer
	for range 2 {
		r := p.runner(&config.Config{}, io.Discard, &stderr)
		if err := r.Exec(context.Background(), p.root, []string{"git", "-C", "vendor/lib", "status", "--porcelain"}, true, false); err != nil {
			t.Fatalf("exec: %v\n%s", err, stderr.String())
		}
	}
	if p.callCount(t) != 2 || p.admitted != 0 || strings.Contains(stderr.String(), "wrote files there:") {
		t.Fatalf("host calls=%d admissions=%d stderr=%q", p.callCount(t), p.admitted, stderr.String())
	}
}

func TestExecHeavyNestedGitFileIndexWritesAreIgnored(t *testing.T) {
	p := newPCFirst(t)
	nested := filepath.Join(p.root, "vendor", "lib")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	seedGitIndexForRefresh(t, nested)
	// A submodule's .git file names its Git directory relative to itself.
	store := filepath.Join(p.root, ".gitstore", "lib")
	if err := os.MkdirAll(filepath.Dir(store), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(nested, ".git"), store); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, ".git"), []byte("gitdir: ../../.gitstore/lib\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "/usr/bin:/bin")
	setPCFirstRemoteRun(t, []string{"bash", p.snapshotRun, "--with-git", "--tree", "{root}", "--"})
	enablePCFirstGit(t)
	var stderr bytes.Buffer
	for range 2 {
		r := p.runner(&config.Config{}, io.Discard, &stderr)
		if err := r.Exec(context.Background(), p.root, []string{"git", "-C", "vendor/lib", "status", "--porcelain"}, true, false); err != nil {
			t.Fatalf("exec: %v\n%s", err, stderr.String())
		}
	}
	if p.callCount(t) != 2 || p.admitted != 0 || strings.Contains(stderr.String(), "wrote files there:") {
		t.Fatalf("host calls=%d admissions=%d stderr=%q", p.callCount(t), p.admitted, stderr.String())
	}
}

func TestExecHeavyGitDirectoryListingFailureRunsHere(t *testing.T) {
	p := newPCFirst(t)
	setPCFirstRemoteRun(t, []string{"sh", p.run, "--tree", "{root}", "--"})
	enablePCFirstGit(t)
	locked := filepath.Join(p.root, "locked")
	if err := os.MkdirAll(filepath.Join(locked, "inner"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(locked, 0o755); err != nil {
			t.Error(err)
		}
	})
	var stderr bytes.Buffer
	err := p.runner(&config.Config{}, io.Discard, &stderr).Exec(context.Background(), p.root, []string{"sh", "-c", "echo STEP-RAN >&2"}, true, false)
	out := stderr.String()
	if err != nil || !strings.Contains(out, "listing failed:find git") || !strings.Contains(out, "locked") ||
		strings.Contains(out, "path broken") || strings.Count(out, "STEP-RAN") != 2 {
		t.Fatalf("err=%v calls=%d stderr=%q", err, p.callCount(t), out)
	}
}

func TestExecHeavyGitWorktreeIndexWritesAreIgnored(t *testing.T) {
	p := newPCFirst(t)
	seedGitIndexForRefresh(t, p.root)
	if err := os.Rename(filepath.Join(p.root, ".git"), filepath.Join(p.root, ".gitmeta")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.root, ".git"), []byte("gitdir: .gitmeta\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "/usr/bin:/bin")
	setPCFirstRemoteRun(t, []string{"bash", p.snapshotRun, "--with-git", "--tree", "{root}", "--"})
	enablePCFirstGit(t)
	var stderr bytes.Buffer
	for range 2 {
		r := p.runner(&config.Config{}, io.Discard, &stderr)
		if err := r.Exec(context.Background(), p.root, []string{"git", "status", "--porcelain"}, true, false); err != nil {
			t.Fatalf("exec: %v\n%s", err, stderr.String())
		}
	}
	if p.callCount(t) != 2 || p.admitted != 0 || strings.Contains(stderr.String(), "wrote files there:") {
		t.Fatalf("host calls=%d admissions=%d stderr=%q", p.callCount(t), p.admitted, stderr.String())
	}
}

func TestExecHeavyGitMetadataWritesRunHere(t *testing.T) {
	for name, argv := range map[string][]string{
		"tag":        {"git", "tag", "zz"},
		"commit":     {"git", "commit", "--allow-empty", "-m", "x"},
		"update-ref": {"git", "update-ref", "refs/heads/zz", "HEAD"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			seedGitHEAD(t, p.root)
			for _, args := range [][]string{{"config", "user.name", "Probe"}, {"config", "user.email", "probe@example.invalid"}} {
				cmd := exec.Command("git", args...)
				cmd.Dir = p.root
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			t.Setenv("PATH", "/usr/bin:/bin")
			setPCFirstRemoteRun(t, []string{"bash", p.snapshotRun, "--with-git", "--tree", "{root}", "--"})
			enablePCFirstGit(t)
			var stderr bytes.Buffer
			r := p.runner(&config.Config{}, io.Discard, &stderr)
			if err := r.Exec(context.Background(), p.root, argv, true, false); err != nil {
				t.Fatalf("exec %q: %v\n%s", argv, err, stderr.String())
			}
			if p.callCount(t) != 1 || p.admitted != 1 || !strings.Contains(stderr.String(), "wrote files there:") || !strings.Contains(stderr.String(), ".git/") {
				t.Fatalf("host calls=%d admissions=%d stderr=%q", p.callCount(t), p.admitted, stderr.String())
			}
			var host, here bool
			for _, rec := range stepRecords(t) {
				host = host || rec.Host == "hostA"
				here = here || rec.Host == "" && strings.HasPrefix(rec.Here, WhyHostWrote) && strings.Contains(rec.Here, ".git/")
			}
			if !host || !here {
				t.Fatalf("git metadata write lacks host and local records: %+v", stepRecords(t))
			}
		})
	}
}

func TestExecHeavyGitOutsideTreeStaysOnHost(t *testing.T) {
	for name, script := range map[string]string{
		"cwd":         `d=$(mktemp -d); trap 'rm -rf "$d"' EXIT; (cd "$d" && "$a$b" rev-parse --show-toplevel)`,
		"C":           `d=$(mktemp -d); trap 'rm -rf "$d"' EXIT; "$a$b" -c core.abbrev=7 -C "$d" -C "" rev-parse --show-toplevel`,
		"same prefix": `d=$(mktemp -d "$PWD-extra.XXXXXX"); trap 'rm -rf "$d"' EXIT; "$a$b" -C "$d" rev-parse --show-toplevel`,
	} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			setPCFirstRemoteRun(t, []string{"bash", p.snapshotRun, "--tree", "{root}", "--"})
			var stderr bytes.Buffer
			argv := []string{"sh", "-c", `a=gi; b=t; ` + script + `; status=$?; [ "$status" -eq 128 ] || exit 1; exit 0`}
			for range 2 {
				r := p.runner(&config.Config{}, io.Discard, &stderr)
				if err := r.Exec(context.Background(), p.root, argv, true, false); err != nil {
					t.Fatalf("exec: %v\n%s", err, &stderr)
				}
			}
			if p.callCount(t) != 2 || p.admitted != 0 || strings.Contains(stderr.String(), WhyHostGit) ||
				strings.Contains(stderr.String(), hostGitMarker) || !strings.Contains(stderr.String(), "not a git repository") {
				t.Fatalf("host calls=%d admissions=%d stderr=%q", p.callCount(t), p.admitted, &stderr)
			}
			for _, rec := range stepRecords(t) {
				if rec.Host != "hostA" || rec.Exit != 0 || rec.HostWroteKey != "" {
					t.Fatalf("outside lookup left memory or changed the result: %+v", rec)
				}
			}
		})
	}
}

func TestExecHeavyGitLookupIntoTreeRunsHere(t *testing.T) {
	for name, script := range map[string]string{
		"C":             `env -i PATH="$PATH" "$a$b" -C / -C "$root" -C sub rev-parse --show-toplevel`,
		"GIT_DIR":       `GIT_DIR="$root/.g$tail" "$a$b" rev-parse --show-toplevel`,
		"GIT_WORK_TREE": `GIT_WORK_TREE="$root" "$a$b" rev-parse --show-toplevel`,
	} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			writeTestFile(t, filepath.Join(p.root, "sub", "input"), "projectA\n")
			setPCFirstRemoteRun(t, []string{"bash", p.snapshotRun, "--tree", "{root}", "--"})
			var stderr bytes.Buffer
			r := p.runner(&config.Config{}, io.Discard, &stderr)
			cmd := `a=$(printf gi); b=t; tail=it; root=$PWD; cd /; ` + script + `; exit 0`
			if err := r.Exec(context.Background(), p.root, []string{"sh", "-c", cmd}, true, false); err != nil {
				t.Fatalf("exec: %v\n%s", err, &stderr)
			}
			if p.callCount(t) != 1 || p.admitted != 1 || !strings.Contains(stderr.String(), WhyHostGit) {
				t.Fatalf("host calls=%d admissions=%d stderr=%q", p.callCount(t), p.admitted, &stderr)
			}
		})
	}
}

func TestExecHeavyGitDirOutsideTreeStaysOnHost(t *testing.T) {
	for name, gitDir := range map[string]string{"outside": `$(mktemp -d)/missing`, "inside": `"$PWD/.g$tail"`} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			setPCFirstRemoteRun(t, []string{"bash", p.snapshotRun, "--tree", "{root}", "--"})
			var stderr bytes.Buffer
			r := p.runner(&config.Config{}, io.Discard, &stderr)
			cmd := `a=gi; b=t; tail=it; GIT_DIR=` + gitDir + ` "$a$b" rev-parse --show-toplevel; exit 0`
			if err := r.Exec(context.Background(), p.root, []string{"sh", "-c", cmd}, true, false); err != nil {
				t.Fatalf("exec: %v\n%s", err, stderr.String())
			}
			marked := strings.Contains(stderr.String(), WhyHostGit)
			if p.callCount(t) != 1 || marked != (name == "inside") || p.admitted != map[bool]int{true: 1, false: 0}[name == "inside"] {
				t.Fatalf("GIT_DIR %s: calls=%d admissions=%d stderr=%q", name, p.callCount(t), p.admitted, stderr.String())
			}
		})
	}
}

func TestExecHeavyHostGitWithEmptyEnvironment(t *testing.T) {
	p := newPCFirst(t)
	// The embedded git path and wrapper directory include apostrophes.
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "it's [a] path")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(dir, "repo")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	head := seedGitHEAD(t, repo)
	if err := os.Symlink(git, filepath.Join(dir, "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMPDIR", dir)
	setPCFirstRemoteRun(t, []string{"bash", p.snapshotRun, "--tree", "{root}", "--"})
	writeTestFile(t, filepath.Join(p.root, "child.sh"),
		`a=$(printf gi); b=t; env -i PATH="$PATH" "$a$b" -C "$TMPDIR/repo" rev-parse HEAD`+"\n")
	var stdout, stderr bytes.Buffer
	r := p.runner(&config.Config{}, &stdout, &stderr)
	if err := r.Exec(context.Background(), p.root, []string{"sh", "child.sh"}, true, false); err != nil {
		t.Fatalf("exec: %v\n%s", err, &stderr)
	}
	if p.callCount(t) != 1 || p.admitted != 0 || stdout.String() != head+"\n" || strings.Contains(stderr.String(), WhyHostGit) {
		t.Fatalf("host calls=%d admissions=%d stdout=%q stderr=%q", p.callCount(t), p.admitted, &stdout, &stderr)
	}
}

func TestExecHeavyHostGitMemoryRule(t *testing.T) {
	for name, rule := range map[string]int{"unversioned": 0, "previous": hostGitRule - 1, "current": hostGitRule, "expired": hostGitRule} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			step := config.Step{Argv: []string{"sh", "-c", "echo clean"}, Source: "sh -c echo clean"}
			var stderr bytes.Buffer
			r := p.runner(&config.Config{}, io.Discard, &stderr)
			memoryKey := r.hostWroteMemoryKey(step, "")
			hostRecord := stats.Record{
				Kind: stats.KindStep, Task: ExecTask, Step: step.Source, Project: p.root,
				Here: WhyHostGit + "status", HostGitRule: rule, HostWroteKey: memoryKey,
			}
			if name == "expired" {
				hostRecord.Time = time.Now().Add(-stats.Retention - time.Hour)
			} else if name == "current" {
				hostRecord.Time = time.Now().Add(-24 * time.Hour)
			}
			seedPrices(t, p.root, []stats.Record{hostRecord})
			if err := r.Exec(context.Background(), p.root, step.Argv, true, false); err != nil {
				t.Fatalf("exec: %v\n%s", err, &stderr)
			}
			wantHost, wantHere := 1, 0
			if rule == hostGitRule && name != "expired" {
				wantHost, wantHere = 0, 1
			}
			if p.callCount(t) != wantHost || p.admitted != wantHere {
				t.Fatalf("rule %d: host calls=%d admissions=%d, want %d/%d\n%s", rule, p.callCount(t), p.admitted, wantHost, wantHere, &stderr)
			}
			recs := stepRecords(t)
			if len(recs) != 2 {
				t.Fatalf("want one new step record, got %+v", recs)
			}
			rec := recs[1]
			remembered := rule == hostGitRule && name != "expired"
			if rec.HostGitRule != 0 || remembered && (rec.HostWroteKey != memoryKey || !strings.HasPrefix(rec.Here, WhyHostGit)) ||
				!remembered && (rec.HostWroteKey != "" || strings.HasPrefix(rec.Here, WhyHostGit)) {
				t.Fatalf("rule %d: wrong renewal: %+v", rule, rec)
			}
			if remembered && (!recs[0].Time.Equal(hostRecord.Time) || !rec.Time.After(recs[0].Time)) {
				t.Fatalf("local replay changed or renewed host memory time: source=%s replay=%s", recs[0].Time, rec.Time)
			}
		})
	}
}

func TestIsDirectGoTestRecognizesWrappersAndShells(t *testing.T) {
	for _, tc := range []struct {
		name string
		argv []string
		want bool
	}{
		{"direct", []string{"go", "test", "./..."}, true},
		{"nice", []string{"nice", "go", "test", "./..."}, true},
		{"nice priority", []string{"nice", "-n", "5", "go", "test", "./..."}, true},
		{"env", []string{"env", "X=1", "go", "test", "./..."}, true},
		{"shell", []string{"sh", "-c", "go test ./..."}, true},
		{"shell cd and and", []string{"bash", "-c", "cd x && go test ./..."}, true},
		{"chdir", []string{"go", "-C", "x", "test", "./..."}, true},
		{"chdir in one word", []string{"go", "-C=x", "test", "./..."}, true},
		{"chdir behind nice", []string{"nice", "go", "-C", "x", "test", "./..."}, true},
		{"chdir to a directory called test", []string{"go", "-C", "test", "vet", "./..."}, false},
		{"unrelated", []string{"echo", "go test ./..."}, false},
		{"unparsed shell", []string{"sh", "-c", "if then go test"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isDirectGoTest(tc.argv); got != tc.want {
				t.Fatalf("isDirectGoTest(%q)=%v, want %v", tc.argv, got, tc.want)
			}
		})
	}
}

func TestExecHeavyGoTestGitMemoryFromIndexRecognizesWrappers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		argv   []string
		source string
	}{
		{"nice", []string{"nice", "go", "test", "./..."}, "nice go test ./..."},
		{"nice priority", []string{"nice", "-n", "5", "go", "test", "./..."}, "nice -n 5 go test ./..."},
		{"env", []string{"env", "X=1", "go", "test", "./..."}, "env X=1 go test ./..."},
		{"shell cd", []string{"sh", "-c", "cd x && go test ./..."}, "sh -c 'cd x && go test ./...'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPCFirst(t)
			markers := setPCFirstRunGit(t, p)
			writeTestFile(t, filepath.Join(p.root, "probe_test.go"), "package probe\n")
			writeTestFile(t, filepath.Join(p.root, "x", "probe_test.go"), "package probe\n")
			record := stats.Record{Kind: stats.KindStep, Task: ExecTask, Step: tc.source, Project: p.root, Host: "hostA", Here: WhyHostGit + "status", HostGitRule: hostGitRule, Time: time.Now()}
			seedPrices(t, p.root, []stats.Record{record})
			r := p.runner(&config.Config{}, io.Discard, io.Discard)
			r.loadHostWroteMemory()         // compact the host record into the index
			appendForeignHostMemoryStats(t) // make it unavailable in the bounded journal tail
			var stderr bytes.Buffer
			r = p.runner(&config.Config{}, io.Discard, &stderr)
			if err := r.Exec(context.Background(), p.root, tc.argv, true, false); err != nil {
				t.Fatalf("exec: %v\n%s", err, stderr.String())
			}
			if got := strings.TrimSpace(readTestFile(t, markers)); got != "run_git" {
				t.Fatalf("commands=%q, want run_git; stderr=%s", got, stderr.String())
			}
		})
	}
}

// TestExecHeavyGoTestGitMemoryIgnoresFlags: one go test under graft exec that
// used Git on the host sends every later one of the repository through
// run_git, so a new -run or -timeout does not run the tests twice. What
// another repository, a task or another command did says nothing about it.
func TestExecHeavyGoTestGitMemoryIgnoresFlags(t *testing.T) {
	goTest := []string{"go", "test", "-timeout", "25m", "./..."}
	for _, tc := range []struct {
		name, task, step, project, host string
		rule                            int
		argv                            []string
		now                             string
		want                            string
	}{
		{"another timeout and packages", ExecTask, "go test -timeout 10m ./a", "", "hostA", hostGitRule, goTest, ExecTask, "run_git"},
		{"another directory", ExecTask, "go -C x test -run ^(TestA|TestB)$ ./a", "", "hostA", hostGitRule, []string{"go", "-C", "x", "test", "-run", "^(TestC|TestD)$", "./a"}, ExecTask, "run_git"},
		{"another repository", ExecTask, "go test -timeout 10m ./a", "/other/.git", "hostA", hostGitRule, goTest, ExecTask, "run"},
		{"a task's step", "unit", "go test -timeout 10m ./a", "", "hostA", hostGitRule, goTest, ExecTask, "run"},
		{"another command used Git", ExecTask, "go vet ./a", "", "hostA", hostGitRule, goTest, ExecTask, "run"},
		{"an older rule", ExecTask, "go test -timeout 10m ./a", "", "hostA", hostGitRule - 1, goTest, ExecTask, "run"},
		{"a record by the tree's path", ExecTask, "go test -timeout 10m ./a", "tree", "hostA", hostGitRule, goTest, ExecTask, "run_git"},
		{"the repeat did not start on the host", ExecTask, "go test -timeout 10m ./a", "", "", hostGitRule, goTest, ExecTask, "run"},
		{"a task's step now", ExecTask, "go test -timeout 10m ./a", "", "hostA", hostGitRule, goTest, "unit", "run"},
		{"another command now", ExecTask, "go test -timeout 10m ./a", "", "hostA", hostGitRule, []string{"go", "vet", "./..."}, ExecTask, "run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPCFirst(t)
			markers := setPCFirstRunGit(t, p)
			bin := t.TempDir()
			writeTestFile(t, filepath.Join(bin, "go"), "#!/bin/sh\nexit 0\n")
			if err := os.Chmod(filepath.Join(bin, "go"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			cfg := &config.Config{Tasks: map[string]*config.Task{"unit": {Heavy: true, Run: []config.Step{{Argv: tc.argv, Source: strings.Join(tc.argv, " ")}}}}}
			r := p.runner(cfg, io.Discard, io.Discard)
			project := tc.project
			switch project {
			case "":
				project = r.hostWroteMemoryProject()
			case "tree":
				project = r.project()
			}
			seedPrices(t, p.root, []stats.Record{{
				Kind: stats.KindStep, Task: tc.task, Step: tc.step, Project: project, Host: tc.host, HostGitRule: tc.rule, Time: time.Now(),
				HostWroteKey: r.hostWroteMemoryKeyForProject(config.Step{Source: tc.step}, "", project),
			}})
			var stderr bytes.Buffer
			r = p.runner(cfg, io.Discard, &stderr)
			run := func() error { return r.Exec(context.Background(), p.root, tc.argv, true, false) }
			if tc.now != ExecTask {
				run = func() error { return r.Run(context.Background(), tc.now, nil) }
			}
			if err := run(); err != nil {
				t.Fatalf("%s: %v\n%s", tc.now, err, &stderr)
			}
			if got := strings.TrimSpace(readTestFile(t, markers)); got != tc.want || p.admitted != 0 {
				t.Fatalf("commands=%q admissions=%d, want %s/0\n%s", got, p.admitted, tc.want, &stderr)
			}
		})
	}
}

// Git asked about a tree without a repository counts, on the host, as the
// step using Git, and the step is repeated.
func TestHostWriteMemoryAsksNoGitWithoutATree(t *testing.T) {
	calls := filepath.Join(t.TempDir(), "calls")
	bin := t.TempDir()
	writeTestFile(t, filepath.Join(bin, "git"), "#!/bin/sh\necho \"$*\" >> "+calls+"\nexit 128\n")
	if err := os.Chmod(filepath.Join(bin, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	r := &Runner{Root: t.TempDir(), NoTree: true}
	if got := r.hostWroteMemoryProject(); got != r.Root {
		t.Errorf("project = %q, want %q", got, r.Root)
	}
	if data, err := os.ReadFile(calls); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("git was asked: %s (%v)", data, err)
	}
}
