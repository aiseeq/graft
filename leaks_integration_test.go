package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/gittest"
)

// leakRepo is a repository whose origin looks public to the user config,
// while pushes still go to a local bare repository. The private project
// declares SettleInvoice; the terms name a counterparty.
// extra is appended to the leaks section of the user config.
func leakRepo(t *testing.T, publicPrefix, extra string) *fixture {
	t.Helper()
	f, _ := leakRepoWithSource(t, publicPrefix, extra)
	return f
}

func leakRepoWithSource(t *testing.T, publicPrefix, extra string) (*fixture, string) {
	t.Helper()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion:\n  mode: none\ngate: []\n",
		"main.go":     "package main\n\nfunc main() {}\n",
	}, "origin")
	f.git("config", "remote.origin.pushurl", f.remote("origin"))
	f.git("config", "remote.origin.url", "git@github.com:someone/tool.git")

	root := t.TempDir()
	private := filepath.Join(root, "private", "projectA")
	writeFile(t, filepath.Join(private, "go.mod"), "module example.com/projectA\n")
	writeFile(t, filepath.Join(private, "pay.go"), "package pay\n\nfunc (s *Svc) SettleInvoice() error { return nil }\nfunc (s *Svc) PolishWidget() {}\nfunc connectLedger() error { return nil }\n")
	terms := filepath.Join(root, "private-terms")
	writeFile(t, terms, "counterparty: (?i)\\b(acmepay|mergealpha|mergebeta)\\b\n")
	cfgDir := filepath.Join(root, "config")
	writeUserConfig(t, cfgDir, "leaks:\n"+
		"  public_remotes: ["+publicPrefix+"]\n"+
		"  private_sources: ["+yamlQuote(private)+"]\n"+
		"  terms_file: "+yamlQuote(terms)+"\n"+
		"  allow: [{term: PolishWidget}]\n"+extra)
	goroot := filepath.Join(root, "goroot")
	writeFile(t, filepath.Join(goroot, "VERSION"), "go1.99\n")
	writeFile(t, filepath.Join(goroot, "src", "x", "x.go"), "package x\n")
	f.env = append(f.env, "XDG_CONFIG_HOME="+cfgDir, "APPDATA="+cfgDir,
		"XDG_CACHE_HOME="+filepath.Join(root, "cache"), "LOCALAPPDATA="+filepath.Join(root, "cache"),
		"GOROOT="+goroot, "GOMODCACHE="+filepath.Join(root, "mod"))
	f.mustPlainCommit("feat: base")
	return f, private
}

func TestPublicCommitSeesUpdatedPrivateNames(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"committed", "working tree"} {
		t.Run(state, func(t *testing.T) {
			f, private := leakRepoWithSource(t, "/", "")
			f.gitIn(private, "init", "-q")
			f.gitIn(private, "add", ".")
			f.gitIn(private, "commit", "-qm", "initial private source")
			f.write("ordinary.txt", "warm the rules\n")
			if out, code := f.graft("", "commit", "-m", "feat: warm the rules"); code != 0 {
				t.Fatalf("warming the rules: exit %d\n%s", code, out)
			}

			name := "ProjectA" + "RouteInvoice"
			writeFile(t, filepath.Join(private, "pay.go"), "package pay\n\nfunc "+name+"() {}\n")
			if state == "committed" {
				f.gitIn(private, "add", "pay.go")
				f.gitIn(private, "commit", "-qm", "add private route")
			}
			f.write("ordinary.txt", name+"\n")
			out, code := f.graft("", "commit", "-m", "feat: route invoice")
			if code == 0 || !strings.Contains(out, "private name "+name+" (declared in projectA)") {
				t.Fatalf("next public commit did not catch the new name: exit %d\n%s", code, out)
			}
			installGlobalPrePush(f, filepath.Join(f.base, "global-stdin"))
			f.mustPlainCommit("feat: route invoice")
			out, code = f.tryGit("push", "origin", "HEAD:refs/heads/main")
			if code == 0 || !strings.Contains(out, "private name "+name+" (declared in projectA)") {
				t.Fatalf("push did not catch the new name: exit %d\n%s", code, out)
			}
		})
	}
}

func TestCommitRefusesPrivateNamesInPublicRepo(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "github.com/someone/", "")
	f.write("main.go", "package main\n\n// Mirrors s.SettleInvoice of the payment service.\nfunc main() {}\n")
	out, code := f.graft("", "commit", "-m", "feat: settle like AcmePay does")
	if code == 0 {
		t.Fatalf("a private name reached a public repository:\n%s", out)
	}
	for _, want := range []string{
		"main.go:3: private name SettleInvoice (declared in projectA)",
		`commit message:1: private term (counterparty) "AcmePay"`,
		"graft:leak-ok",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q:\n%s", want, out)
		}
	}
	// Leaks have no .graft.yaml exceptions: the hint must not offer them.
	if strings.Contains(out, "checks.*.exceptions") {
		t.Errorf("leak findings offer .graft.yaml exceptions:\n%s", out)
	}

	f.write("main.go", "package main\n\n// Mirrors s.SettleInvoice of the service. graft:leak-ok the public name of the example\n// PolishWidget is allowed in the user config.\nfunc main() {}\n")
	if out, code := f.graft("", "commit", "-m", "feat: settle"); code != 0 {
		t.Errorf("marked line and allowed name: %d\n%s", code, out)
	} else if !strings.Contains(out, "leaks.allow[0] (PolishWidget): no reason given") {
		t.Errorf("the allowed name without a reason is not named:\n%s", out)
	}

	// The repository's own declaration is its vocabulary, not a leak.
	f.write("settle.go", "package main\n\nfunc SettleInvoice() {}\n")
	if out, code := f.graft("", "commit", "-m", "feat: own settle"); code != 0 {
		t.Errorf("own declaration: %d\n%s", code, out)
	}

	// A test mentions a name the private project declares as a function: a
	// leak until the repository declares it, here as a package-level variable.
	f.write("ledger_test.go", "package main\n\n// connectLedger stands in for the ledger.\n")
	if out, code := f.graft("", "commit", "-m", "test: ledger"); code == 0 {
		t.Fatalf("a private name in a test reached a public repository:\n%s", out)
	}
	f.write("ledger.go", "package main\n\nvar (\n\tconnectLedger = func() error { return nil }\n)\n")
	if out, code := f.graft("", "commit", "-m", "test: ledger"); code != 0 {
		t.Errorf("own variable: %d\n%s", code, out)
	}
	// A later commit finds the variable in what is already committed.
	f.write("ledger_more_test.go", "package main\n\n// connectLedger again.\n")
	if out, code := f.graft("", "commit", "-m", "test: more ledger"); code != 0 {
		t.Errorf("own variable committed before: %d\n%s", code, out)
	}
}

func TestCommitChecksPublicPushURLWithPrivateFetchURL(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "github.com/someone/", "")
	publicPush := "git@github.com:someone/tool.git"
	f.git("remote", "set-url", "origin", f.remote("origin"))
	f.git("remote", "set-url", "--push", "origin", publicPush)
	f.write("main.go", "package main\n\n// SettleInvoice\nfunc main() {}\n")
	out, code := f.graft("", "commit", "-m", "feat: ordinary change")
	if code == 0 || !strings.Contains(out, "private name") {
		t.Fatalf("commit with public push URL passed leak check: exit %d\n%s", code, out)
	}
}

func TestCommitChecksSecondPublicPushURL(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "github.com/someone/", "")
	secondPublicPush := "git@github.com:someone/mirror.git"
	f.git("remote", "set-url", "origin", f.remote("origin"))
	f.git("remote", "set-url", "--push", "origin", f.remote("origin"))
	f.git("remote", "set-url", "--add", "--push", "origin", secondPublicPush)
	f.write("main.go", "package main\n\n// SettleInvoice\nfunc main() {}\n")
	out, code := f.graft("", "commit", "-m", "feat: ordinary change")
	if code == 0 || !strings.Contains(out, "private name") {
		t.Fatalf("commit with second public push URL passed leak check: exit %d\n%s", code, out)
	}
}

func TestCommitOnPrivateRemotePasses(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "github.com/someone/", "")
	f.git("remote", "set-url", "origin", f.remote("origin"))
	f.git("remote", "set-url", "--push", "origin", f.remote("origin"))
	f.write("main.go", "package main\n\n// SettleInvoice\nfunc main() {}\n")
	if out, code := f.graft("", "commit", "-m", "feat: ordinary change"); code != 0 {
		t.Fatalf("private remote commit was rejected: exit %d\n%s", code, out)
	}
}

func TestCommitRemovesLeakProofAfterPushResult(t *testing.T) {
	t.Parallel()
	for _, failPush := range []bool{false, true} {
		name := "success"
		if failPush {
			name = "refusal"
		}
		t.Run(name, func(t *testing.T) {
			f := leakRepo(t, "github.com/someone/", "")
			if failPush {
				hook := filepath.Join(f.remote("origin"), "hooks", "pre-receive")
				if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			f.write("ordinary.go", "package main\n\nconst syntheticValue = 1\n")
			out, code := f.graft("", "commit", "-m", "feat: ordinary")
			if failPush && code == 0 {
				t.Fatalf("commit unexpectedly passed a remote push refusal:\n%s", out)
			}
			if !failPush && code != 0 {
				t.Fatalf("commit push failed: exit %d\n%s", code, out)
			}
			proofs, err := filepath.Glob(filepath.Join(f.work, ".git", "graft-leak-check-*"))
			if err != nil {
				t.Fatal(err)
			}
			if len(proofs) != 0 {
				t.Fatalf("one-use leak proof files remain after push: %v", proofs)
			}
		})
	}
}

func TestPrePushScansNewlyOutgoingCommit(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "/", "")
	f.git("push", "origin", "HEAD:refs/heads/main")
	f.write("main.go", "package main\n\n// SettleInvoice\nfunc main() {}\n")
	f.git("add", "main.go")
	f.git("-c", "core.hooksPath="+t.TempDir(), "commit", "--no-verify", "-m", "feat: AcmePay")
	local := f.git("rev-parse", "HEAD")
	remote := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/main")
	input := "refs/heads/main " + local + " refs/heads/main " + remote + "\n"
	out, code := f.exec(f.work, input, graftBin, "hook", "pre-push", "origin", f.remote("origin"))
	if code == 0 || !strings.Contains(out, "main.go:3: private name SettleInvoice") || !strings.Contains(out, "git push --no-verify") {
		t.Fatalf("pre-push exit %d:\n%s", code, out)
	}
}

func TestPrePushDoesNotRescanPublishedAncestors(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "/", "")
	f.git("push", "origin", "HEAD:refs/heads/main")
	installGlobalPrePush(f, filepath.Join(f.base, "global-stdin"))

	f.write("main.go", "package main\n\n// SettleInvoice\nfunc main() {}\n")
	f.mustPlainCommit("feat: synthetic leak")
	assertRejected := func(refs ...string) {
		t.Helper()
		out, code := f.tryGit(append([]string{"push", "origin"}, refs...)...)
		if code == 0 || !strings.Contains(out, "main.go:3: private name SettleInvoice") {
			t.Fatalf("push %v: exit %d\n%s", refs, code, out)
		}
	}
	assertRejected("HEAD:refs/heads/main")
	assertRejected("HEAD:refs/heads/new")

	// The same history is outside the scan once it is on the target.
	f.git("push", "--no-verify", "origin", "HEAD:refs/heads/main")
	f.write("ordinary.go", "package main\n\nconst ordinary = 1\n")
	f.mustPlainCommit("feat: ordinary child")
	if out, code := f.tryGit("push", "origin", "HEAD:refs/heads/new"); code != 0 {
		t.Errorf("new branch scanned an already published ancestor: exit %d\n%s", code, out)
	}
	if out, code := f.tryGit("push", "origin", "HEAD:refs/heads/main", "HEAD:refs/heads/another"); code != 0 {
		t.Errorf("mixed push scanned an already published ancestor: exit %d\n%s", code, out)
	}
}

func TestGraftCommitPushUsesProofWithoutRemoteLookup(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "/", "")
	// The global-hook fixture supplies its own Git config to the graft process.
	f.git("config", "user.name", "Test Commit")
	f.git("config", "user.email", "commit-test@example.com")
	target := "refs/heads/" + f.git("branch", "--show-current")
	f.git("push", "origin", "HEAD:"+target)
	installGlobalPrePush(f, filepath.Join(f.base, "global-stdin"))
	trace := filepath.Join(f.base, "git-trace")
	setFixtureEnv(f, "GIT_TRACE="+trace)
	f.write("ordinary.go", "package main\n\nconst ordinary = 1\n")
	if out, code := f.graft("", "commit", "-m", "feat: ordinary child"); code != 0 {
		t.Fatalf("public graft commit: exit %d\n%s", code, out)
	}
	gitTrace := readFile(t, trace)
	if !strings.Contains(gitTrace, "built-in: git push ") || strings.Contains(gitTrace, "built-in: git ls-remote ") {
		t.Fatalf("expected pushes without ls-remote:\n%s", gitTrace)
	}
	if local, remote := f.git("rev-parse", "HEAD"), f.gitIn(f.remote("origin"), "rev-parse", target); local != remote {
		t.Fatalf("commit did not reach %s: local %s, remote %s", target, local, remote)
	}

	f.write("earlier.txt", "SettleInvoice\n")
	f.mustPlainCommit("feat: earlier unchecked change")
	f.write("child.txt", "ordinary\n")
	out, code := f.graft("", "commit", "-m", "feat: clean child")
	if code == 0 || !strings.Contains(out, "push to origin FAILED") || !strings.Contains(out, "private names or terms found") {
		t.Fatalf("graft proof hid the earlier unchecked commit: exit %d\n%s", code, out)
	}
}

func TestPrePushProofDoesNotCoverAnnotatedTag(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "/", "")
	f.git("push", "origin", "HEAD:refs/heads/main")
	installGlobalPrePush(f, filepath.Join(f.base, "global-stdin"))
	f.write("ordinary.txt", "ordinary\n")
	f.mustPlainCommit("feat: checked change")
	f.git("tag", "-a", "v1", "-m", "release for AcmePay")
	token := strings.Repeat("a", 32)
	writeFile(t, filepath.Join(f.work, ".git", "graft-leak-check-"+token), f.git("rev-parse", "HEAD")+"\n"+f.remote("origin")+"\n")
	setFixtureEnv(f, "GRAFT_LEAKS_CHECKED_COMMIT="+token)
	out, code := f.tryGit("push", "origin", "HEAD:refs/heads/main", "refs/tags/v1")
	if code == 0 || !strings.Contains(out, "tag message:1: private term (counterparty)") {
		t.Fatalf("graft proof hid the annotated tag: exit %d\n%s", code, out)
	}
}

func TestPrePushShallowNewBranchOverPublishedBase(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "/", "")
	installGlobalPrePush(f, filepath.Join(f.base, "global-stdin"))
	f.write("published.txt", "SettleInvoice\n")
	f.mustPlainCommit("feat: published base")
	f.git("push", "--no-verify", "origin", "HEAD:refs/heads/main")
	shallow := filepath.Join(f.base, "shallow")
	f.git("clone", "--depth=1", "--branch=main", "file://"+f.remote("origin"), shallow)
	if f.gitIn(shallow, "rev-parse", "--is-shallow-repository") != "true" {
		t.Fatal("expected a shallow clone")
	}
	writeFile(t, filepath.Join(shallow, "ordinary.txt"), "ordinary\n")
	f.gitIn(shallow, "add", "ordinary.txt")
	f.gitIn(shallow, "-c", "core.hooksPath=/dev/null", "commit", "-qm", "feat: clean child")
	out, code := f.exec(shallow, "", "git", "push", "origin", "HEAD:refs/heads/new")
	if code != 0 {
		t.Fatalf("shallow push scanned the published base: exit %d\n%s", code, out)
	}
}

func TestPrePushUpdateAfterMergingPublishedMain(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "/", "")
	installGlobalPrePush(f, filepath.Join(f.base, "global-stdin"))
	main := f.git("branch", "--show-current")
	f.git("switch", "-qc", "merge-probe")
	f.write("ordinary.txt", "ordinary\n")
	f.mustPlainCommit("feat: feature branch")
	f.git("push", "--no-verify", "origin", "HEAD:refs/heads/merge-probe")
	f.git("switch", "-q", main)
	f.write("published.txt", "SettleInvoice\n")
	f.mustPlainCommit("feat: published main")
	f.git("push", "--no-verify", "origin", "HEAD:refs/heads/main")
	f.git("switch", "-q", "merge-probe")
	f.git("merge", "--no-edit", main)
	if out, code := f.tryGit("push", "origin", "HEAD:refs/heads/merge-probe"); code != 0 {
		t.Fatalf("push after merge scanned a commit already on main: exit %d\n%s", code, out)
	}
}

func TestPrePushUsesFreshTargetRefsInsteadOfTrackingRefs(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "/", "")
	base := f.git("rev-parse", "HEAD")
	f.git("push", f.remote("origin"), "HEAD:refs/heads/main")
	f.git("fetch", f.remote("origin"), "refs/heads/main:refs/remotes/origin/main")
	f.write("main.go", "package main\n\n// SettleInvoice\nfunc main() {}\n")
	f.git("add", "main.go")
	f.git("-c", "core.hooksPath="+t.TempDir(), "commit", "--no-verify", "-m", "feat: AcmePay")
	local := f.git("rev-parse", "HEAD")
	f.git("push", f.remote("origin"), "HEAD:refs/heads/main")
	f.git("fetch", f.remote("origin"), "refs/heads/main:refs/remotes/origin/main")
	f.gitIn(f.remote("origin"), "update-ref", "refs/heads/main", base)
	input := "refs/heads/main " + local + " refs/heads/main " + strings.Repeat("0", 40) + "\n"
	out, code := f.graft(input, "hook", "pre-push", "origin", f.remote("origin"))
	if code == 0 || !strings.Contains(out, "main.go:3: private name SettleInvoice") {
		t.Fatalf("stale tracking ref did not protect the target: exit %d\n%s", code, out)
	}
}

func TestPrePushScansLeakingAncestorWhenPushingCleanChild(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "/", "")
	f.write("main.go", "package main\n\n// SettleInvoice\nfunc main() {}\n")
	f.git("add", "main.go")
	f.git("-c", "core.hooksPath="+t.TempDir(), "commit", "--no-verify", "-m", "feat: private change")
	f.write("ordinary.go", "package main\n\nconst value = 1\n")
	f.git("add", "ordinary.go")
	f.git("-c", "core.hooksPath="+t.TempDir(), "commit", "--no-verify", "-m", "feat: ordinary child")
	local := f.git("rev-parse", "HEAD")
	input := "refs/heads/main " + local + " refs/heads/main " + strings.Repeat("0", 40) + "\n"
	out, code := f.graft(input, "hook", "pre-push", "origin", f.remote("origin"))
	if code == 0 || !strings.Contains(out, "main.go:3: private name SettleInvoice") {
		t.Fatalf("leaking ancestor was not scanned: exit %d\n%s", code, out)
	}
}

func setFixtureEnv(f *fixture, values ...string) {
	f.t.Helper()
	keys := make(map[string]bool, len(values))
	for _, value := range values {
		key, _, _ := strings.Cut(value, "=")
		keys[key] = true
	}
	filtered := f.env[:0]
	for _, value := range f.env {
		key, _, _ := strings.Cut(value, "=")
		if !keys[key] {
			filtered = append(filtered, value)
		}
	}
	f.env = append(filtered, values...)
}

func installGlobalPrePush(f *fixture, capture string) {
	f.t.Helper()
	global := filepath.Join(f.base, "global.gitconfig")
	if err := gittest.WriteGlobalConfig(global, ""); err != nil {
		f.t.Fatal(err)
	}
	setFixtureEnv(f, "GIT_CONFIG_GLOBAL="+global)
	if out, code := f.graft("", "init", "--global"); code != 0 {
		f.t.Fatalf("graft init --global: exit %d\n%s", code, out)
	}
	bin := filepath.Join(f.base, "graft-wrapper")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		f.t.Fatal(err)
	}
	wrapper := filepath.Join(bin, "graft")
	writeFile(f.t, wrapper, "#!/bin/sh\ncat > \"$GRAFT_STDIN_CAPTURE\"\nprintf '%s\\n' \"$@\" > \"$GRAFT_ARGS_CAPTURE\"\nexec \"$GRAFT_REAL\" \"$@\" < \"$GRAFT_STDIN_CAPTURE\"\n")
	if err := os.Chmod(wrapper, 0o755); err != nil {
		f.t.Fatal(err)
	}
	path := bin + string(os.PathListSeparator) + os.Getenv("PATH")
	setFixtureEnv(f, "PATH="+path, "GRAFT_STDIN_CAPTURE="+capture,
		"GRAFT_ARGS_CAPTURE="+capture+".args", "GRAFT_REAL="+graftBin)
}

func installLocalPrePush(t *testing.T, f *fixture, capture string) {
	t.Helper()
	hooks := filepath.Join(f.base, "repo-hooks")
	hook := filepath.Join(hooks, "pre-push")
	writeFile(t, hook, "#!/bin/sh\ncat > \"$LOCAL_STDIN_CAPTURE\"\n[ \"$LOCAL_HOOK_EXIT\" != 1 ]\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	f.git("config", "core.hooksPath", hooks)
	setFixtureEnv(f, "LOCAL_STDIN_CAPTURE="+capture, "LOCAL_HOOK_EXIT=0")
}

func TestPrePushGlobalHookRunsWithRepositoryHookAndChecksTwoRefs(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "/", "")
	f.git("push", "origin", "HEAD:refs/heads/main")
	globalCapture := filepath.Join(f.base, "global-stdin")
	localCapture := filepath.Join(f.base, "local-stdin")
	installGlobalPrePush(f, globalCapture)
	installLocalPrePush(t, f, localCapture)

	base := f.git("rev-parse", "HEAD")
	f.git("switch", "-q", "-c", "leaking")
	f.write("main.go", "package main\n\n// SettleInvoice\nfunc main() {}\n")
	f.git("add", "main.go")
	f.git("-c", "core.hooksPath="+t.TempDir(), "commit", "--no-verify", "-m", "feat: AcmePay")
	f.git("switch", "-q", "-c", "clean", base)
	f.write("ordinary.go", "package main\n\nconst value = 1\n")
	f.git("add", "ordinary.go")
	f.git("-c", "core.hooksPath="+t.TempDir(), "commit", "--no-verify", "-m", "feat: ordinary")
	out, code := f.tryGit("push", "origin", "leaking:refs/heads/leaking", "clean:refs/heads/clean")
	if code == 0 || !strings.Contains(out, "main.go:3: private name SettleInvoice") {
		t.Fatalf("global hook did not reject a leak in the second ref: exit %d\n%s", code, out)
	}
	globalInput, localInput := readFile(t, globalCapture), readFile(t, localCapture)
	if globalInput != localInput || strings.Count(strings.TrimSpace(globalInput), "\n") != 1 ||
		!strings.Contains(globalInput, "refs/heads/leaking") || !strings.Contains(globalInput, "refs/heads/clean") {
		t.Fatalf("hooks did not receive the same two-ref stdin:\nglobal: %q\nlocal:  %q", globalInput, localInput)
	}
	if out, code := f.tryGit("push", "origin", "clean:refs/heads/clean"); code != 0 {
		t.Fatalf("clean push: exit %d\n%s", code, out)
	}
	if strings.Count(strings.TrimSpace(readFile(t, globalCapture)), "\n") != 0 || readFile(t, globalCapture) != readFile(t, localCapture) {
		t.Fatalf("hooks did not both run for clean push: global=%q local=%q", readFile(t, globalCapture), readFile(t, localCapture))
	}
	setFixtureEnv(f, "LOCAL_HOOK_EXIT=1")
	out, code = f.tryGit("push", "origin", "clean:refs/heads/blocked")
	if code == 0 {
		t.Fatalf("repository hook refusal did not cancel push: exit %d\n%s", code, out)
	}
	if input := readFile(t, localCapture); !strings.Contains(input, "refs/heads/blocked") {
		t.Fatalf("repository hook did not receive refused push: %q", input)
	}
	if _, refCode := f.exec(f.remote("origin"), "", "git", "show-ref", "--verify", "--quiet", "refs/heads/blocked"); refCode == 0 {
		t.Fatal("repository hook refusal still created the remote branch")
	}
}

func TestPrePushGlobalHookSkipsNonPublicTarget(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "github.com/someone/", "")
	capture := filepath.Join(f.base, "global-stdin")
	installGlobalPrePush(f, capture)
	f.write("main.go", "package main\n\n// SettleInvoice\nfunc main() {}\n")
	f.git("add", "main.go")
	f.git("-c", "core.hooksPath="+t.TempDir(), "commit", "--no-verify", "-m", "feat: AcmePay")
	if out, code := f.tryGit("push", "origin", "HEAD:refs/heads/main"); code != 0 {
		t.Fatalf("non-public target should accept the push: exit %d\n%s", code, out)
	}
}

func TestPrePushScansCommitPublishedElsewhere(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "/", "")
	other := filepath.Join(f.base, "other-public.git")
	if err := os.CopyFS(other, os.DirFS(bareTemplate)); err != nil {
		t.Fatal(err)
	}
	f.write("main.go", "package main\n\n// SettleInvoice\nfunc main() {}\n")
	f.git("add", "main.go")
	f.git("-c", "core.hooksPath="+t.TempDir(), "commit", "--no-verify", "-m", "feat: AcmePay")
	local := f.git("rev-parse", "HEAD")
	f.git("push", f.remote("origin"), "HEAD:refs/heads/main")
	input := "refs/heads/main " + local + " refs/heads/main " + strings.Repeat("0", 40) + "\n"
	out, code := f.graft(input, "hook", "pre-push", "origin", other)
	if code == 0 || !strings.Contains(out, "private name SettleInvoice") {
		t.Fatalf("commit present in another public repository was not scanned: exit %d\n%s", code, out)
	}
}

func TestPrePushScansMergeParentsForEmptyTarget(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "/", "")
	start := f.git("branch", "--show-current")
	f.git("switch", "-q", "-c", "private-side")
	f.write("private.go", "package main\n\n// SettleInvoice\nfunc privateChange() {}\n")
	f.git("add", "private.go")
	f.git("-c", "core.hooksPath="+t.TempDir(), "commit", "--no-verify", "-m", "feat: AcmePay")
	f.git("switch", "-q", start)
	f.write("ordinary.go", "package main\n\nconst ordinary = 1\n")
	f.git("add", "ordinary.go")
	f.git("-c", "core.hooksPath="+t.TempDir(), "commit", "--no-verify", "-m", "feat: ordinary")
	f.git("merge", "--no-ff", "-m", "merge branches", "private-side")
	local := f.git("rev-parse", "HEAD")
	input := "refs/heads/main " + local + " refs/heads/main " + strings.Repeat("0", 40) + "\n"
	out, code := f.graft(input, "hook", "pre-push", "origin", f.remote("origin"))
	if code == 0 || !strings.Contains(out, "private name SettleInvoice") {
		t.Fatalf("leaking merge parent was not scanned: exit %d\n%s", code, out)
	}
}

func TestPrePushUsesPushURLForVisibilityAndRange(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "/", "")
	public := filepath.Join(f.base, "public-target.git")
	if err := os.CopyFS(public, os.DirFS(bareTemplate)); err != nil {
		t.Fatal(err)
	}
	var configPath string
	for _, value := range f.env {
		if after, ok := strings.CutPrefix(value, "XDG_CONFIG_HOME="); ok {
			configPath = filepath.Join(after, "graft", "config"+".yaml")
		}
	}
	config, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	// The fixture's initial public prefix is replaced with the target push path.
	old := "public_remotes: [/]"
	updated := "public_remotes: [" + yamlQuote(filepath.ToSlash(public)) + "]"
	if !strings.Contains(string(config), old) {
		t.Fatalf("fixture config lacks %q", old)
	}
	if err := os.WriteFile(configPath, []byte(strings.Replace(string(config), old, updated, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	f.git("config", "remote.origin.url", f.remote("origin"))
	f.git("config", "--unset-all", "remote.origin.pushurl")
	f.git("config", "--add", "remote.origin.pushurl", public)
	capture := filepath.Join(f.base, "global-stdin")
	installGlobalPrePush(f, capture)
	f.write("main.go", "package main\n\n// SettleInvoice\nfunc main() {}\n")
	f.git("add", "main.go")
	f.git("-c", "core.hooksPath="+t.TempDir(), "commit", "--no-verify", "-m", "feat: AcmePay")
	out, code := f.tryGit("push", "origin", "HEAD:refs/heads/main")
	if code == 0 || !strings.Contains(out, "private name SettleInvoice") {
		t.Fatalf("public pushurl was not checked: exit %d\n%s", code, out)
	}
	if !strings.Contains(readFile(t, capture+".args"), public) {
		t.Fatalf("global hook did not receive push URL %q: %q", public, readFile(t, capture+".args"))
	}
}

func TestPrePushDeleteRefSkipsCommitScan(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "/", "")
	f.git("push", "origin", "HEAD:refs/heads/main")
	remote := f.gitIn(f.remote("origin"), "rev-parse", "refs/heads/main")
	input := "refs/heads/main " + strings.Repeat("0", 40) + " refs/heads/main " + remote + "\n"
	out, code := f.graft(input, "hook", "pre-push", "origin", f.remote("origin"))
	if code != 0 || strings.Contains(out, "commits scanned") {
		t.Fatalf("delete-ref hook: exit %d, output %q", code, out)
	}
}

func TestPrePushExistingTargetTagSkipsCommitScan(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "/", "")
	f.git("push", "origin", "HEAD:refs/heads/main")
	local := f.git("rev-parse", "HEAD")
	f.git("tag", "v1", local)
	input := "refs/tags/v1 " + local + " refs/tags/v1 " + strings.Repeat("0", 40) + "\n"
	out, code := f.graft(input, "hook", "pre-push", "origin", f.remote("origin"))
	if code != 0 || strings.Contains(out, "commits scanned") {
		t.Fatalf("published tag hook: exit %d, output %q", code, out)
	}
}

func TestPrePushFallsBackWhenRemoteObjectIsMissing(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "/", "")
	f.git("push", "origin", "HEAD:refs/heads/main")
	local := f.git("rev-parse", "HEAD")
	missing := strings.Repeat("f", len(local))
	input := "refs/heads/main " + local + " refs/heads/main " + missing + "\n"
	out, code := f.graft(input, "hook", "pre-push", "origin", f.remote("origin"))
	if code != 0 || strings.Contains(out, "commits scanned") {
		t.Fatalf("pre-push did not find the published commit using the remote: exit %d\n%s", code, out)
	}
}

func TestCommitToPrivateRepoSkipsTheLeakCheck(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "github.com/somebody-else/", "")
	f.write("main.go", "package main\n\n// SettleInvoice, AcmePay\nfunc main() {}\n")
	if out, code := f.graft("", "commit", "-m", "feat: AcmePay"); code != 0 {
		t.Errorf("private repository: %d\n%s", code, out)
	}
}

// A repository under a public prefix and under a narrower private one is
// private: the narrower prefix wins.
func TestCommitToPrivateRemoteUnderPublicPrefixSkipsTheLeakCheck(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "github.com/someone/", "  private_remotes: [github.com/someone/secret-tool]\n")
	f.git("config", "remote.origin.url", "git@github.com:someone/secret-tool.git")
	f.write("main.go", "package main\n\n// SettleInvoice, AcmePay\nfunc main() {}\n")
	if out, code := f.graft("", "commit", "-m", "feat: AcmePay"); code != 0 {
		t.Errorf("private repository under a public prefix: %d\n%s", code, out)
	}
}

// private_remotes leaves the other repositories under the public prefix
// checked.
func TestCommitBesidePrivateRemoteIsStillChecked(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "github.com/someone/", "  private_remotes: [github.com/someone/secret-tool]\n")
	f.write("main.go", "package main\n\n// SettleInvoice\nfunc main() {}\n")
	if out, code := f.graft("", "commit", "-m", "feat: settle"); code == 0 || !strings.Contains(out, "private name SettleInvoice") {
		t.Errorf("public repository beside a private prefix: %d\n%s", code, out)
	}
}

func TestLeaksScansHistory(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "github.com/somebody-else/", "")
	f.write("main.go", "package main\n\n// SettleInvoice\nfunc main() {}\n")
	f.mustGraft("commit", "-m", "feat: leak")
	out, code := f.graft("", "leaks", "HEAD")
	if code == 0 || !strings.Contains(out, "main.go:3: private name SettleInvoice") || !strings.Contains(out, "2 commits scanned") {
		t.Errorf("exit %d:\n%s", code, out)
	}
}

func TestLeaksScansMergeCommit(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "github.com/somebody-else/", "")
	f.write("main.go", "package main\n\nconst value = \"base\"\n")
	f.mustPlainCommit("feat: base value")
	f.git("switch", "-q", "-c", "side")
	f.write("main.go", "package main\n\nconst value = \"side\"\n")
	f.write("ordinary.go", "package main\n\nconst ordinary = \"branch change\"\n")
	f.mustPlainCommit("feat: side changes")
	f.git("switch", "-q", "-")
	f.write("main.go", "package main\n\nconst value = \"main\"\n")
	f.mustPlainCommit("feat: main change")
	if out, code := f.tryGit("merge", "--no-ff", "side"); code == 0 {
		t.Fatalf("merge should conflict, exit %d:\n%s", code, out)
	}
	f.write("main.go", "package main\n\nconst value = \"MergeAlpha\"\n")
	f.git("add", "main.go")
	f.mustPlainCommit("MergeBeta merge resolution")

	out, code := f.graft("", "leaks", "--all")
	if code == 0 || !strings.Contains(out, "main.go:3: private term (counterparty) \"MergeAlpha\"") ||
		!strings.Contains(out, "commit message:1: private term (counterparty) \"MergeBeta\"") {
		t.Errorf("merge findings, exit %d:\n%s", code, out)
	}
	if strings.Contains(out, "ordinary.go") || strings.Contains(out, "branch change") {
		t.Errorf("ordinary second-parent change was reported:\n%s", out)
	}

	clean := leakRepo(t, "github.com/somebody-else/", "")
	clean.write("base.go", "package main\n\nconst base = 1\n")
	clean.mustPlainCommit("feat: base")
	clean.git("switch", "-q", "-c", "side")
	clean.write("side.go", "package main\n\nconst side = 1\n")
	clean.mustPlainCommit("feat: side")
	clean.git("switch", "-q", "-")
	clean.write("main.go", "package main\n\nconst mainValue = 1\n")
	clean.mustPlainCommit("feat: main")
	clean.run(clean.work, "git", "merge", "--no-ff", "-m", "merge clean branches", "side")
	if out, code := clean.graft("", "leaks", "--all"); code != 0 {
		t.Errorf("clean merge should have no findings, exit %d:\n%s", code, out)
	}

	// git's remerge diff skips an octopus merge: graft refuses it by name.
	octo := leakRepo(t, "github.com/somebody-else/", "")
	octo.write("base.go", "package main\n\nconst base = 1\n")
	octo.mustPlainCommit("feat: base")
	start := octo.git("branch", "--show-current")
	for _, b := range []string{"x", "y"} {
		octo.git("switch", "-q", "-c", b, start)
		octo.write(b+".go", "package main\n\nconst "+b+" = 1\n")
		octo.mustPlainCommit("feat: " + b)
	}
	octo.git("switch", "-q", start)
	octo.run(octo.work, "git", "merge", "--no-ff", "-m", "octopus", "x", "y")
	head := octo.git("rev-parse", "HEAD")
	if out, code := octo.graft("", "leaks", "--all"); code == 0 || !strings.Contains(out, head) || !strings.Contains(out, "3 parents") {
		t.Errorf("octopus merge should be refused by name, exit %d:\n%s", code, out)
	}
}

// TestLeaksNamesAnyFileName: git quotes a path with a quote, and with
// core.quotePath=false leaves a byte outside UTF-8 raw inside the quotes,
// which Go's unquoting would turn into U+FFFD. The name goes straight into the
// index: not every file system takes it.
func TestLeaksNamesAnyFileName(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "github.com/somebody-else/", "")
	f.git("config", "core.quotePath", "false")
	f.write("blob", "AcmePay\n")
	blob := f.git("hash-object", "-w", "blob")
	name := "bad\xff\"q.txt"
	f.git("update-index", "--add", "--cacheinfo", "100644,"+blob+","+name)
	f.run(f.work, "git", "-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "feat: odd name")
	out, code := f.graft("", "leaks", "HEAD")
	if code == 0 || !strings.Contains(out, "  "+name+":1: private term (counterparty) \"AcmePay\"") {
		t.Errorf("exit %d:\n%q", code, out)
	}
}

// TestLeaksTakesAnyRevisions: every argument goes to git rev-list, so --all
// reaches a commit only a tag holds.
func TestLeaksTakesAnyRevisions(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "github.com/somebody-else/", "")
	f.git("switch", "-q", "-c", "side")
	f.write("side.go", "package main\n\n// SettleInvoice\n")
	f.mustPlainCommit("feat: side")
	f.git("tag", "-a", "v9.9.9", "-m", "side tag")
	f.git("switch", "-q", "-")
	f.git("branch", "-D", "side")

	out, code := f.graft("", "leaks", "HEAD")
	if code != 0 {
		t.Fatalf("HEAD alone holds no leak, exit %d:\n%s", code, out)
	}
	out, code = f.graft("", "leaks", "--all")
	if code == 0 || !strings.Contains(out, "side.go:3: private name SettleInvoice") {
		t.Errorf("--all must reach the tag-only commit, exit %d:\n%s", code, out)
	}
	out, code = f.graft("", "leaks", "v9.9.9", "^HEAD")
	if code == 0 || !strings.Contains(out, "side.go:3") || !strings.Contains(out, "1 commits scanned") {
		t.Errorf("several revisions go to rev-list together, exit %d:\n%s", code, out)
	}
	if out, code := f.graft("", "leaks"); code == 0 {
		t.Errorf("no revision must stay a usage error:\n%s", out)
	}
	if out, code := f.graft("", "leaks", "--bogus-flag"); code == 0 {
		t.Errorf("an option rev-list rejects must fail:\n%s", out)
	}
}

// TestPrePushFromBareRepository: the global hook runs in bare repositories
// too (git push --mirror from a mirror clone): without leak settings or to a
// target that is not public it lets the push through, and to a public one it
// scans the commits.
func TestPrePushFromBareRepository(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "/", "")
	installGlobalPrePush(f, filepath.Join(f.base, "global-stdin"))
	f.write("main.go", "package main\n\n// SettleInvoice\nfunc main() {}\n")
	f.git("add", "main.go")
	f.git("-c", "core.hooksPath="+t.TempDir(), "commit", "--no-verify", "-m", "feat: leak")
	mirror := filepath.Join(f.base, "mirror.git")
	f.git("clone", "-q", "--mirror", f.work, mirror)
	newTarget := func(name string) string {
		target := filepath.Join(f.base, name)
		if err := os.CopyFS(target, os.DirFS(bareTemplate)); err != nil {
			t.Fatal(err)
		}
		return target
	}
	out, code := f.exec(mirror, "", "git", "push", "--mirror", newTarget("public.git"))
	if code == 0 || !strings.Contains(out, "private name SettleInvoice") {
		t.Fatalf("mirror push of a leak to a public target: exit %d\n%s", code, out)
	}
	empty := filepath.Join(f.base, "no-config")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	setFixtureEnv(f, "XDG_CONFIG_HOME="+empty, "APPDATA="+empty)
	if out, code := f.exec(mirror, "", "git", "push", "--mirror", newTarget("unchecked.git")); code != 0 {
		t.Fatalf("mirror push without leak settings: exit %d\n%s", code, out)
	}
}

// TestPrePushScansAnnotatedTagMessage: an annotated tag's message is scanned
// even when the commit it tags is at the target already, and a push of a
// tree is refused rather than let through unread.
func TestPrePushScansAnnotatedTagMessage(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "/", "")
	f.git("push", "origin", "HEAD:refs/heads/main")
	f.git("tag", "-a", "v1", "-m", "release for AcmePay")
	tag := f.git("rev-parse", "v1")
	zero := strings.Repeat("0", 40)
	out, code := f.graft("refs/tags/v1 "+tag+" refs/tags/v1 "+zero+"\n", "hook", "pre-push", "origin", f.remote("origin"))
	if code == 0 || !strings.Contains(out, "tag v1") || !strings.Contains(out, `tag message:1: private term (counterparty) "AcmePay"`) {
		t.Fatalf("tag message hook: exit %d\n%s", code, out)
	}
	tree := f.git("rev-parse", "HEAD^{tree}")
	out, code = f.graft("refs/tags/t "+tree+" refs/tags/t "+zero+"\n", "hook", "pre-push", "origin", f.remote("origin"))
	if code == 0 || !strings.Contains(out, "a tree: graft scans commits and tag messages only") {
		t.Fatalf("tree push hook: exit %d\n%s", code, out)
	}
}

// TestGitHubVisibilityDecidesTheCheck: with leaks.github_visibility, a
// repository gh calls private is not checked by graft commit or the pre-push
// hook, and one it calls public is.
func TestGitHubVisibilityDecidesTheCheck(t *testing.T) {
	t.Parallel()
	f := leakRepo(t, "github.com/someone/", "  github_visibility: true\n")
	bin := filepath.Join(f.base, "fake-gh")
	writeFile(t, filepath.Join(bin, "gh"), "#!/bin/sh\ncat \"$FAKE_GH_ANSWER\"\n")
	if err := os.Chmod(filepath.Join(bin, "gh"), 0o755); err != nil {
		t.Fatal(err)
	}
	answer := filepath.Join(f.base, "gh-answer")
	setFixtureEnv(f, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "FAKE_GH_ANSWER="+answer)
	zero := strings.Repeat("0", 40)

	writeFile(t, answer, "private\n")
	f.write("main.go", "package main\n\n// SettleInvoice\nfunc main() {}\n")
	if out, code := f.graft("", "commit", "-m", "feat: private one"); code != 0 {
		t.Fatalf("commit to a private repository: exit %d\n%s", code, out)
	}
	head := f.git("rev-parse", "HEAD")
	if out, code := f.graft("refs/heads/x "+head+" refs/heads/x "+zero+"\n", "hook", "pre-push", "origin", "git@github.com:someone/tool.git"); code != 0 || strings.Contains(out, "commits scanned") {
		t.Fatalf("pre-push to a private repository: exit %d\n%s", code, out)
	}

	// Visibility is cached by repository for 24 hours. Use a second repository
	// to exercise a public response instead of changing the cached answer.
	f.git("remote", "set-url", "origin", "git@github.com:someone/other-tool.git")
	writeFile(t, answer, "public\n")
	f.write("main.go", "package main\n\n// SettleInvoice again\nfunc main() {}\n")
	if out, code := f.graft("", "commit", "-m", "feat: public one"); code == 0 || !strings.Contains(out, "private name SettleInvoice") {
		t.Fatalf("commit to a public repository: exit %d\n%s", code, out)
	}
}
