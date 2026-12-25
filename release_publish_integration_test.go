package main

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The rule these tests hold release to: it publishes (pushes the branch and
// the tag) only a commit that passed the gate as it is published, and that
// either some remote had already or is release's own commit (the module raise
// or the version commit) over a published HEAD.

const publishGoConfig = "go_vet: {enabled: false, reason: synthetic test project}\ngo_fmt: {enabled: false, reason: synthetic test project}\n"

// publishedRepo is a project with mode and gate whose first commit is on
// origin.
func publishedRepo(t *testing.T, mode, gate string, files map[string]string) *fixture {
	t.Helper()
	all := map[string]string{
		".graft.yaml": "schema: 1\nversion:\n  mode: " + mode + "\ngate:\n  - {sh: " + yamlQuote(gate) + "}\n" + publishGoConfig,
		"main.go":     "package main\n",
	}
	maps.Copy(all, files)
	f := newRepo(t, all, "origin")
	f.mustPlainCommit("feat: x")
	f.git("push", "-q", "-u", "origin", "HEAD")
	return f
}

// remoteBranchTip is the commit of the current branch on origin.
func (f *fixture) remoteBranchTip() string {
	f.t.Helper()
	return f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/"+f.git("symbolic-ref", "--short", "HEAD"))
}

func (f *fixture) requireNoRemoteTag() {
	f.t.Helper()
	if got := f.gitIn(f.remote("origin"), "tag", "--list"); got != "" {
		f.t.Errorf("remote tags = %q, want none", got)
	}
}

// TestReleaseFileTagNeedsPublishedHead: a file-mode release without a step
// tags the committed version; a HEAD no remote has is refused like in
// git-tag mode, and nothing goes out.
func TestReleaseFileTagNeedsPublishedHead(t *testing.T) {
	t.Parallel()
	f := publishedRepo(t, "file", "true", map[string]string{"VERSION": "1.0.0\n"})
	published := f.git("rev-parse", "HEAD")
	f.write("main.go", "package main // local\n")
	f.mustPlainCommit("feat: local only")
	out, code := f.graft("", "release")
	if code == 0 || !strings.Contains(out, "is not on origin yet") {
		t.Errorf("release of an unpublished HEAD: exit %d\n%s", code, out)
	}
	if got := f.remoteBranchTip(); got != published {
		t.Errorf("remote branch = %s, want %s", got, published)
	}
	f.requireNoRemoteTag()
}

// TestReleaseFileTagRunsTheGate: a file-mode release without a step gates
// the HEAD it tags; a red gate leaves it untagged.
func TestReleaseFileTagRunsTheGate(t *testing.T) {
	t.Parallel()
	f := publishedRepo(t, "file", "exit 1", map[string]string{"VERSION": "1.0.0\n"})
	out, code := f.graft("", "release")
	if code == 0 || !strings.Contains(out, "gate failed") {
		t.Errorf("release over a red gate: exit %d\n%s", code, out)
	}
	if got := f.git("tag", "--list"); got != "" {
		t.Errorf("local tags = %q, want none", got)
	}
	f.requireNoRemoteTag()
}

func TestReleaseRefusesUntrackedWhenGitStatusHidesIt(t *testing.T) {
	t.Parallel()
	f := publishedRepo(t, "git-tag", "true", nil)
	f.git("config", "status.showUntrackedFiles", "no")
	f.write("local-only.txt", "untracked\n")
	out, code := f.graft("", "release")
	if code == 0 || !strings.Contains(out, "work tree is dirty") {
		t.Errorf("release with hidden untracked file: exit %d\n%s", code, out)
	}
	f.requireNoRemoteTag()
}

func TestReleaseMarkDetectsUntrackedCreatedByGateWhenGitStatusHidesIt(t *testing.T) {
	t.Parallel()
	f := publishedRepo(t, "git-tag", "touch gate-output.txt", nil)
	f.git("config", "status.showUntrackedFiles", "no")
	out, code := f.graft("", "release")
	if code == 0 || !strings.Contains(out, "work tree is dirty") {
		t.Errorf("release after gate created a hidden untracked file: exit %d\n%s", code, out)
	}
	f.requireNoRemoteTag()
}

func TestReleaseREADMEListsSupportedRaiseFiles(t *testing.T) {
	t.Parallel()
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	var line string
	for candidate := range strings.SplitSeq(string(readme), "\n") {
		if strings.HasPrefix(candidate, "| `graft release` |") {
			line = candidate
			break
		}
	}
	if !strings.Contains(line, "package.json` or `package-lock.json") || strings.Contains(line, "package*.json") {
		t.Errorf("release README raise files do not match the supported files: %s", line)
	}
}

// TestReleaseRefusesACommitTheGateMade: a commit made while the gate ran is
// gated again, but no remote has it: release refuses it rather than push it.
func TestReleaseRefusesACommitTheGateMade(t *testing.T) {
	t.Parallel()
	gate := "if [ ! -e .once ]; then touch .once; git add .once; git -c core.hooksPath=/dev/null commit -q -m B; fi"
	f := publishedRepo(t, "git-tag", gate, nil)
	published := f.git("rev-parse", "HEAD")
	out, code := f.graft("", "release")
	if code == 0 || !strings.Contains(out, "is not on origin yet") {
		t.Errorf("release of the gate's commit: exit %d\n%s", code, out)
	}
	if got := f.remoteBranchTip(); got != published {
		t.Errorf("remote branch = %s, want %s", got, published)
	}
	if got := f.git("tag", "--list"); got != "" {
		t.Errorf("local tags = %q, want none", got)
	}
	f.requireNoRemoteTag()
}

// TestReleaseRejectsUnmarkedRaiseCommits: manually made dependency-shaped
// commits lack graft's provenance ref and must take the gated commit path.
func TestReleaseRejectsUnmarkedRaiseCommits(t *testing.T) {
	t.Parallel()
	const raised = "module example.com/projecta\n\ngo 1.21\n\nrequire example.com/own/lib v0.2.0\n"
	t.Run("raise", func(t *testing.T) {
		f := publishedRepo(t, "git-tag", "true", map[string]string{"go.mod": "module example.com/projecta\n\ngo 1.21\n"})
		f.write("go.mod", raised)
		f.mustPlainCommit("build(deps): raise modules\n\ngo.mod")
		out, code := f.graft("", "release")
		if code == 0 || !strings.Contains(out, "is not on origin yet") || !strings.Contains(out, "no dependency-update provenance record at ref refs/graft/raise/") || !strings.Contains(out, "must go through the gate") || !strings.Contains(out, "branch with a clean tree") || !strings.Contains(out, "graft commit --allow-empty -m \"release prep\"") {
			t.Fatalf("release over a manually made raise: exit %d\n%s", code, out)
		}
		if got := f.remoteBranchTip(); got != f.git("rev-parse", "HEAD^") {
			t.Fatalf("remote branch = %s, want the published parent", got)
		}
		f.requireNoRemoteTag()
		out, code = f.graft("", "commit", "--allow-empty", "-m", "release prep")
		if code != 0 {
			t.Fatalf("suggested gated commit command: exit %d\n%s", code, out)
		}
		out, code = f.graft("", "release")
		if code != 0 {
			t.Fatalf("release after the suggested gated commit: exit %d\n%s", code, out)
		}
	})
	// A commit with the raise shape is not graft's raise without its
	// provenance ref, including commits that alter dependency-adjacent code.
	for _, tc := range []struct {
		name string
		make func(f *fixture)
	}{
		{"not only dependency files", func(f *fixture) {
			f.write("go.mod", raised)
			f.write("main.go", "package main // more\n")
			f.mustPlainCommit("build(deps): raise modules\n\ngo.mod")
		}},
		{"another subject", func(f *fixture) {
			f.write("go.mod", raised)
			f.mustPlainCommit("build(deps): bump lib")
		}},
		{"new module", func(f *fixture) {
			f.write("sub/go.mod", "module example.com/projecta/sub\n\ngo 1.21\n")
			f.mustPlainCommit("build(deps): raise modules\n\nsub/go.mod")
		}},
		{"no change", func(f *fixture) {
			f.run(f.work, "git", "-c", "core.hooksPath=/dev/null", "commit", "-q", "--allow-empty", "-m", "build(deps): raise modules")
		}},
		{"vendor code", func(f *fixture) {
			f.write("go.mod", raised)
			f.write("vendor/example.com/projecta/evil/evil.go", "package evil\n")
			f.mustPlainCommit("build(deps): raise modules\n\ngo.mod")
		}},
		{"package scripts", func(f *fixture) {
			f.write("go.mod", raised)
			f.write("package.json", "{\"scripts\":{\"postinstall\":\"exit 1\"}}\n")
			f.mustPlainCommit("build(deps): raise modules\n\ngo.mod")
		}},
		{"merge", func(f *fixture) {
			f.git("checkout", "-q", "-b", "side")
			f.write("main.go", "package main // side\n")
			f.mustPlainCommit("feat: side")
			f.git("checkout", "-q", "-")
			f.run(f.work, "git", "-c", "core.hooksPath=/dev/null", "merge", "-q", "--no-ff", "--no-commit", "side")
			f.git("checkout", "HEAD", "--", "main.go")
			f.write("go.mod", raised)
			f.git("add", "go.mod")
			f.run(f.work, "git", "-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "build(deps): raise modules\n\ngo.mod")
			if got := f.git("diff-tree", "-r", "--name-only", "HEAD^1", "HEAD"); got != "go.mod" {
				f.t.Fatalf("merge changes %q over its first parent, want go.mod", got)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := publishedRepo(t, "git-tag", "true", map[string]string{"go.mod": "module example.com/projecta\n\ngo 1.21\n"})
			published := f.git("rev-parse", "HEAD")
			tc.make(f)
			out, code := f.graft("", "release")
			if code == 0 || !strings.Contains(out, "is not on origin yet") {
				t.Errorf("release over a commit that is no raise: exit %d\n%s", code, out)
			}
			if got := f.remoteBranchTip(); got != published {
				t.Errorf("remote branch = %s, want %s", got, published)
			}
			f.requireNoRemoteTag()
		})
	}
}

func TestReleaseRefusalTextMatchesCommitKind(t *testing.T) {
	t.Parallel()
	t.Run("ordinary unpublished commit", func(t *testing.T) {
		f := publishedRepo(t, "git-tag", "true", nil)
		f.write("local.txt", "local\n")
		f.mustPlainCommit("feat: local")
		out, code := f.graft("", "release")
		if code == 0 || !strings.Contains(out, "push it first (graft commit pushes it)") || strings.Contains(out, "dependency-update provenance record") {
			t.Fatalf("ordinary commit refusal: exit %d\n%s", code, out)
		}
	})

	t.Run("detached manual raise", func(t *testing.T) {
		f := publishedRepo(t, "git-tag", "true", map[string]string{"go.mod": "module example.com/projecta\n\ngo 1.21\n"})
		f.git("checkout", "-q", "--detach", "HEAD")
		f.write("go.mod", "module example.com/projecta\n\ngo 1.21\n\nrequire example.com/own/lib v0.2.0\n")
		f.mustPlainCommit("build(deps): raise modules\n\ngo.mod")
		out, code := f.graft("", "release")
		if code == 0 || !strings.Contains(out, "no dependency-update provenance record") || !strings.Contains(out, "check out a branch first") {
			t.Fatalf("detached raise refusal: exit %d\n%s", code, out)
		}
	})

	t.Run("staged work", func(t *testing.T) {
		f := publishedRepo(t, "git-tag", "true", map[string]string{"go.mod": "module example.com/projecta\n\ngo 1.21\n"})
		f.write("go.mod", "module example.com/projecta\n\ngo 1.21\n\nrequire example.com/own/lib v0.2.0\n")
		f.mustPlainCommit("build(deps): raise modules\n\ngo.mod")
		f.write("staged.txt", "staged\n")
		f.git("add", "staged.txt")
		out, code := f.graft("", "release")
		if code == 0 || !strings.Contains(out, "no dependency-update provenance record") || !strings.Contains(out, "branch with a clean tree") {
			t.Fatalf("dirty raise refusal omits the clean-tree condition: exit %d\n%s", code, out)
		}
	})
}

// TestReleaseFileRefusesGateChanges: the release commit holds what the gate
// checked; a gate that changes a tracked file, one of the release commit's
// or another, stops it before anything is committed or pushed.
func TestReleaseFileRefusesGateChanges(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, gate, path string }{
		{"version file", "printf '\\n' >> VERSION", "VERSION"},
		{"other file", "printf '// gate\\n' >> main.go", "main.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := publishedRepo(t, "file", tc.gate, map[string]string{"VERSION": "1.0.0\n"})
			published := f.git("rev-parse", "HEAD")
			out, code := f.graft("", "release", "--minor")
			if code == 0 || !strings.Contains(out, "the gate changed "+tc.path) {
				t.Errorf("release over a gate that changes %s: exit %d\n%s", tc.path, code, out)
			}
			if got := f.git("rev-parse", "HEAD"); got != published {
				t.Errorf("HEAD = %s, want %s: a release commit was made", got, published)
			}
			if got := f.remoteBranchTip(); got != published {
				t.Errorf("remote branch = %s, want %s", got, published)
			}
			if got := f.git("tag", "--list"); got != "" {
				t.Errorf("local tags = %q, want none", got)
			}
			f.requireNoRemoteTag()
		})
	}
}

// logGateRuns adds a first gate step that appends "<HEAD> <top level>" of
// every gate run to a log outside the work tree, and returns the log's path.
func (f *fixture) logGateRuns() string {
	f.t.Helper()
	log := filepath.Join(f.base, "gate-runs.log")
	step := `printf '%s %s\n' "$(git rev-parse HEAD)" "$(git rev-parse --show-toplevel)" >> '` + log + `'`
	f.write(".graft.yaml", strings.Replace(f.read(".graft.yaml"), "gate:\n", "gate:\n  - {sh: "+yamlQuote(step)+"}\n", 1))
	return log
}

// requirePreparatoryGate fails the test unless a gate checked the raise
// commit outside the work tree: the gate of the temporary worktree, before
// the branch advanced to the raise.
func (f *fixture) requirePreparatoryGate(log, raise string) {
	f.t.Helper()
	data, err := os.ReadFile(log)
	if err != nil {
		f.t.Fatalf("reading the gate runs: %v", err)
	}
	top := f.git("rev-parse", "--show-toplevel")
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		if sha, dir, ok := strings.Cut(line, " "); ok && sha == raise && dir != top {
			return
		}
	}
	f.t.Errorf("no gate of the raise commit %s outside %s; gate runs:\n%s", raise, top, data)
}

// TestReleaseRefusesUnpublishedHeadBeforeTheGate: a HEAD no remote has is
// refused before the gate and before a raise, whatever the release makes of it.
func TestReleaseRefusesUnpublishedHeadBeforeTheGate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, mode string
		args       []string
	}{
		{"git-tag", "git-tag", []string{"release"}},
		{"file", "file", []string{"release"}},
		{"file with a step", "file", []string{"release", "--minor"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			count := filepath.Join(t.TempDir(), "gate-count")
			f := publishedRepo(t, tc.mode, "printf x >> '"+count+"'", map[string]string{"VERSION": "1.0.0\n"})
			published := f.git("rev-parse", "HEAD")
			f.write("main.go", "package main // local\n")
			f.mustPlainCommit("feat: local only")
			local := f.git("rev-parse", "HEAD")
			out, code := f.graft("", tc.args...)
			if code == 0 || !strings.Contains(out, "is not on origin yet") {
				t.Errorf("%s of an unpublished HEAD: exit %d\n%s", strings.Join(tc.args, " "), code, out)
			}
			if _, err := os.Stat(count); err == nil {
				t.Errorf("the gate ran before the refusal")
			}
			if got := f.git("rev-parse", "HEAD"); got != local {
				t.Errorf("HEAD = %s, want %s", got, local)
			}
			if got := f.remoteBranchTip(); got != published {
				t.Errorf("remote branch = %s, want %s", got, published)
			}
			f.requireNoRemoteTag()
		})
	}
}
