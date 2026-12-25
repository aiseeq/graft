package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// octopusRepo is a trunk whose origin is public, or the remotes in public, for
// the user's leak settings, with graft's pre-push hook installed. The branch
// topic merges the branches one, two and three with one git merge, or, with
// oneByOne, with a git merge each. The gate leaves a mark when it starts.
func octopusRepo(t *testing.T, oneByOne bool, public []string, remotes ...string) *fixture {
	t.Helper()
	f := mergeRepo(t, remotes...)
	f.write(".graft.yaml", "schema: 1\nversion: {mode: none, reason: 'no version'}\ngate:\n  - [sh, -c, "+yamlQuote("echo ran >> "+yamlQuote(filepath.ToSlash(gateMark(f))))+"]\n")
	f.mustPlainCommit("chore: gate")
	for _, r := range remotes {
		f.git("push", "-q", r, "main")
	}
	for _, name := range []string{"one", "two", "three"} {
		f.git("switch", "-q", "-c", name, "main")
		f.write(name+".txt", name+"\n")
		f.mustPlainCommit("feat: " + name)
	}
	f.git("switch", "-q", "-c", "topic", "main")
	if oneByOne {
		for _, name := range []string{"one", "two", "three"} {
			f.git("merge", "-q", "--no-ff", "--no-edit", name)
		}
	} else {
		f.git("merge", "-q", "--no-ff", "--no-edit", "one", "two", "three")
	}
	f.git("switch", "-q", "main")

	terms := filepath.Join(f.base, "private-terms")
	writeFile(t, terms, "counterparty: (?i)\\bacmepay\\b\n")
	prefixes := []string{"example.com/public/"}
	for _, r := range public {
		prefixes = append(prefixes, yamlQuote(filepath.ToSlash(f.remote(r))))
	}
	octopusUserConfig(f, "leaks:\n  public_remotes: ["+strings.Join(prefixes, ", ")+"]\n  terms_file: "+yamlQuote(terms)+"\n")
	installGlobalPrePush(f, filepath.Join(f.base, "global-stdin"))
	// The leak check takes the names of the public modules of this cache as
	// common: with the user's own it would read every module there.
	setFixtureEnv(f, "GOMODCACHE="+filepath.Join(f.base, "no-modules"))
	// The global config the hook is in replaces the tests' one with its author.
	f.git("config", "user.name", "T")
	f.git("config", "user.email", "t@example.com")
	return f
}

func octopusUserConfig(f *fixture, body string) {
	f.t.Helper()
	dir := filepath.Join(f.base, "octopus-config")
	writeUserConfig(f.t, dir, body)
	setFixtureEnv(f, "XDG_CONFIG_HOME="+dir, "APPDATA="+dir)
}

func gateMark(f *fixture) string { return filepath.Join(f.base, "gate-ran") }

func gateRan(f *fixture) bool {
	f.t.Helper()
	_, err := os.Stat(gateMark(f))
	if err != nil && !os.IsNotExist(err) {
		f.t.Fatal(err)
	}
	return err == nil
}

func moveTrunkAhead(f *fixture) {
	f.t.Helper()
	f.write("trunk.txt", "ahead\n")
	f.mustPlainCommit("feat: trunk moved")
	f.git("push", "-q", "origin", "main")
}

// wantOctopusRefused merges topic and wants the refusal before the gate: the
// merge commit, what to do about it, and no advice that leads to it again.
func wantOctopusRefused(t *testing.T, f *fixture, args ...string) {
	t.Helper()
	trunk, octopus := f.git("rev-parse", "main"), f.git("rev-parse", "topic")
	out, code := f.graft("", append([]string{"merge"}, append(args, "topic")...)...)
	if code == 0 || !strings.Contains(out, octopus) || !strings.Contains(out, "merge its branches one at a time") {
		t.Errorf("want a refusal that names %s and the way out, exit %d:\n%s", octopus, code, out)
	}
	for _, wrong := range []string{"--mode merge", "git fetch, then graft merge again"} {
		if strings.Contains(out, wrong) {
			t.Errorf("the advice %q leads to the same refusal:\n%s", wrong, out)
		}
	}
	if gateRan(f) {
		t.Errorf("the gate ran before the refusal:\n%s", out)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "main"); got != trunk {
		t.Errorf("origin's trunk moved to %s", got)
	}
}

func wantTopicMerged(t *testing.T, f *fixture, args ...string) string {
	t.Helper()
	topic := f.git("rev-parse", "topic")
	out, code := f.graft("", append([]string{"merge"}, append(args, "topic")...)...)
	if code != 0 || !gateRan(f) {
		t.Fatalf("want topic merged after the gate, exit %d:\n%s", code, out)
	}
	f.gitIn(f.remote("origin"), "merge-base", "--is-ancestor", topic, "main")
	return out
}

func TestMergeOctopusToPublicRemoteRefusedBeforeGate(t *testing.T) {
	t.Run("trunk is an ancestor", func(t *testing.T) {
		wantOctopusRefused(t, octopusRepo(t, false, []string{"origin"}, "origin"))
	})
	t.Run("trunk is ahead, rebase", func(t *testing.T) {
		f := octopusRepo(t, false, []string{"origin"}, "origin")
		moveTrunkAhead(f)
		wantOctopusRefused(t, f)
	})
	t.Run("trunk is ahead, mode merge", func(t *testing.T) {
		f := octopusRepo(t, false, []string{"origin"}, "origin")
		moveTrunkAhead(f)
		wantOctopusRefused(t, f, "--mode", "merge")
	})
}

// The push of these takes the octopus merge, so graft merge takes it too.
func TestMergeOctopusThatPushAcceptsIsMerged(t *testing.T) {
	t.Parallel()
	t.Run("private remote", func(t *testing.T) {
		wantTopicMerged(t, octopusRepo(t, false, nil, "origin"))
	})
	t.Run("no leaks section", func(t *testing.T) {
		f := octopusRepo(t, false, []string{"origin"}, "origin")
		octopusUserConfig(f, "")
		wantTopicMerged(t, f)
	})
	t.Run("already on the remote in another branch", func(t *testing.T) {
		f := octopusRepo(t, false, []string{"origin"}, "origin")
		f.git("push", "-q", "origin", "topic:refs/heads/shared")
		wantTopicMerged(t, f)
	})
	t.Run("already on the remote, trunk is ahead", func(t *testing.T) {
		f := octopusRepo(t, false, []string{"origin"}, "origin")
		f.git("push", "-q", "origin", "topic:refs/heads/shared")
		moveTrunkAhead(f)
		if out, code := f.graft("", "merge", "topic"); code == 0 || !strings.Contains(out, "retry with --mode merge") {
			t.Errorf("a rebase of a mergeable branch, exit %d:\n%s", code, out)
		}
		wantTopicMerged(t, f, "--mode", "merge")
	})
	t.Run("no pre-push hook", func(t *testing.T) {
		f := octopusRepo(t, false, []string{"origin"}, "origin")
		if out, code := f.exec(f.work, "", "git", "config", "--global", "hook.graft-leaks.enabled", "false"); code != 0 {
			t.Fatalf("disabling the hook: exit %d\n%s", code, out)
		}
		if out := wantTopicMerged(t, f); strings.Contains(out, "cannot tell") {
			t.Errorf("a disabled hook is no failure:\n%s", out)
		}
	})
	t.Run("a pre-push file that skips the check for origin", func(t *testing.T) {
		f := octopusRepo(t, false, []string{"origin"}, "origin")
		if out, code := f.exec(f.work, "", "git", "config", "--global", "hook.graft-leaks.enabled", "false"); code != 0 {
			t.Fatalf("disabling the hook: exit %d\n%s", code, out)
		}
		path := filepath.Join(f.work, ".git", "hooks", "pre-push")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\n[ \"$1\" = upstream ] || exit 0\nexec graft hook pre-push \"$@\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		wantTopicMerged(t, f)
	})
	t.Run("no remotes, trunk is ahead", func(t *testing.T) {
		f := octopusRepo(t, false, []string{"origin"}, "origin")
		f.git("remote", "remove", "origin")
		f.write("trunk.txt", "ahead\n")
		f.mustPlainCommit("feat: trunk moved")
		out, code := f.graft("", "merge", "topic")
		if code == 0 || !strings.Contains(out, "retry with --mode merge") || strings.Contains(out, "cannot tell") {
			t.Errorf("rebase: exit %d\n%s", code, out)
		}
	})
}

// git push stops when the hook refuses any push URL of the remote.
func TestMergeOctopusRefusedForSecondPushURL(t *testing.T) {
	t.Parallel()
	f := octopusRepo(t, false, []string{"mirror"}, "origin", "mirror")
	f.git("remote", "remove", "mirror")
	f.git("config", "--add", "remote.origin.pushurl", f.remote("origin"))
	f.git("config", "--add", "remote.origin.pushurl", f.remote("mirror"))
	wantOctopusRefused(t, f)
}

// A push target that does not answer before the gate is left to the push.
func TestMergeOctopusUnansweredIsLeftToPush(t *testing.T) {
	t.Parallel()
	f := octopusRepo(t, false, []string{"gone"}, "origin")
	f.git("config", "remote.origin.pushurl", f.remote("gone"))
	out, code := f.graft("", "merge", "topic")
	if code == 0 || !gateRan(f) || !strings.Contains(out, "cannot tell before the gate whether the push to origin") {
		t.Errorf("want a warning, the gate and a failed push, exit %d:\n%s", code, out)
	}
}

// With nothing to push there is no refusal: the trunk has the content already.
func TestMergeOctopusAlreadyMergedByContent(t *testing.T) {
	t.Parallel()
	f := octopusRepo(t, false, []string{"origin"}, "origin")
	f.git("merge", "-q", "--squash", "topic")
	f.mustPlainCommit("feat: topic squashed")
	f.git("push", "-q", "origin", "main")
	if out, code := f.graft("", "merge", "topic"); code == 0 || !strings.Contains(out, "retry with --mode merge") {
		t.Errorf("rebase: exit %d\n%s", code, out)
	}
	if out, code := f.graft("", "merge", "--mode", "merge", "topic"); code != 0 || !strings.Contains(out, "already merged by content") {
		t.Errorf("mode merge: exit %d\n%s", code, out)
	}
}

// A mirror that refuses the merge does not keep the primary remote from it:
// graft merge says so before the gate and goes on.
func TestMergeOctopusRefusedByMirrorOnlyWarnsBeforeGate(t *testing.T) {
	t.Parallel()
	f := octopusRepo(t, false, []string{"mirror"}, "origin", "mirror")
	topic := f.git("rev-parse", "topic")
	out, code := f.graft("", "merge", "topic")
	warning, gate := strings.Index(out, "merge its branches one at a time"), strings.Index(out, "merge gate passed")
	if code == 0 || warning < 0 || gate < warning {
		t.Errorf("want a warning about the mirror before the gate and its failure after, exit %d:\n%s", code, out)
	}
	if got := f.gitIn(f.remote("origin"), "rev-parse", "main"); got != topic {
		t.Errorf("origin's trunk = %s, want %s:\n%s", got, topic, out)
	}
}

// A mirror behind the trunk lacks the trunk's own octopus merges: no fault of
// the branch being merged.
func TestMergeOctopusOfTrunkIsNotBlamedOnBranch(t *testing.T) {
	t.Parallel()
	f := octopusRepo(t, false, []string{"mirror"}, "origin", "mirror")
	f.git("merge", "-q", "--ff-only", "topic")
	f.git("push", "-q", "origin", "main")
	out, _ := f.graft("", "merge", "feature/PROJ-42", "--mode", "merge")
	if !gateRan(f) || strings.Contains(out, "merge its branches one at a time") {
		t.Errorf("the branch is blamed for the trunk's merge:\n%s", out)
	}
}

func TestMergeOrdinaryMergesToPublicRemote(t *testing.T) {
	t.Run("trunk is an ancestor", func(t *testing.T) {
		wantTopicMerged(t, octopusRepo(t, true, []string{"origin"}, "origin"))
	})
	t.Run("trunk is ahead", func(t *testing.T) {
		f := octopusRepo(t, true, []string{"origin"}, "origin")
		moveTrunkAhead(f)
		if out, code := f.graft("", "merge", "topic"); code == 0 || !strings.Contains(out, "retry with --mode merge") {
			t.Errorf("rebase: exit %d\n%s", code, out)
		}
		wantTopicMerged(t, f, "--mode", "merge")
	})
}
