package tasks

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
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
	run("", "init", "-q")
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
			cmd := `a=gi; b=t; tail=it; root=$PWD; cd /; ` + script + `; exit 0`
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
		`a=gi; b=t; env -i PATH="$PATH" "$a$b" -C "$TMPDIR/repo" rev-parse HEAD`+"\n")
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
