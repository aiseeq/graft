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

func TestExecHeavyHostGitMetadata(t *testing.T) {
	p := newPCFirst(t)
	head := seedGitHEAD(t, p.root)
	setPCFirstRemoteRun(t, []string{"bash", p.snapshotRun, "--with-git", "--tree", "{root}", "--"})
	userConfig := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "graft", "config.yaml")
	writeTestFile(t, userConfig, readTestFile(t, userConfig)+"  git: true\n")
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
	for name, rule := range map[string]int{"unversioned": 0, "previous": hostGitRule - 1, "current": hostGitRule} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			step := config.Step{Argv: []string{"sh", "-c", "echo clean"}, Source: "sh -c echo clean"}
			var stderr bytes.Buffer
			r := p.runner(&config.Config{}, io.Discard, &stderr)
			memoryKey := r.hostWroteMemoryKey(step, "")
			seedPrices(t, p.root, []stats.Record{{
				Kind: stats.KindStep, Task: ExecTask, Step: step.Source, Project: p.root,
				Here: WhyHostGit + "status", HostGitRule: rule, HostWroteKey: memoryKey,
			}})
			if err := r.Exec(context.Background(), p.root, step.Argv, true, false); err != nil {
				t.Fatalf("exec: %v\n%s", err, &stderr)
			}
			wantHost, wantHere := 1, 0
			if rule == hostGitRule {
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
			if rule != hostGitRule && (rec.HostGitRule != 0 || strings.HasPrefix(rec.Here, WhyHostGit)) ||
				rule == hostGitRule && (rec.HostGitRule != rule || rec.HostWroteKey != memoryKey) {
				t.Fatalf("rule %d: wrong renewal: %+v", rule, rec)
			}
		})
	}
}
