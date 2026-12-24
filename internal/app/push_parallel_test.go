package app

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

// pushMeetingRemotes is a repository with remotes first and second. The
// server hook of each waits up to ten seconds for the other's push to start,
// so only pushes that run at once are both accepted. A remote named in reject
// refuses the push after the meeting.
func pushMeetingRemotes(t *testing.T, reject string) (*gitx.Repo, map[string]string) {
	t.Helper()
	root, meet := t.TempDir(), t.TempDir()
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "config", "user.name", "Synthetic Test")
	gittest.Run(t, root, "config", "user.email", "synthetic@example.invalid")
	gittest.Run(t, root, "commit", "-q", "--allow-empty", "-m", "base")
	urls := map[string]string{}
	for name, other := range map[string]string{"first": "second", "second": "first"} {
		url := t.TempDir()
		gittest.Run(t, url, "init", "--bare", "-q")
		hook := "#!/bin/sh\ntouch '" + filepath.Join(meet, name) + "'\ni=0\n" +
			"while [ ! -f '" + filepath.Join(meet, other) + "' ]; do i=$((i+1)); [ $i -gt 1000 ] && { echo 'the other push did not start' >&2; exit 1; }; sleep 0.01; done\n"
		if name == reject {
			hook += "echo 'refused by the test' >&2\nexit 1\n"
		}
		if err := os.WriteFile(filepath.Join(url, "hooks", "pre-receive"), []byte(hook), 0o700); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, root, "remote", "add", name, url)
		urls[name] = url
	}
	return &gitx.Repo{Root: root, CommonDir: filepath.Join(root, ".git")}, urls
}

func TestPushSendsToAllRemotesAtOnce(t *testing.T) {
	repo, urls := pushMeetingRemotes(t, "")
	var stdout, stderr bytes.Buffer
	a := &App{Dir: repo.Root, Stdout: &stdout, Stderr: &stderr}
	if err := a.pushWithUpstreamRemote(repo, []string{"first", "second"}, []string{"HEAD"}, nil, false, false, "second"); err != nil {
		t.Fatalf("push: %v\n%s", err, stderr.String())
	}
	head := strings.TrimSpace(gittest.Run(t, repo.Root, "rev-parse", "HEAD"))
	for name, url := range urls {
		if got := strings.TrimSpace(gittest.Run(t, url, "rev-parse", "refs/heads/main")); got != head {
			t.Fatalf("%s is at %s, want %s", name, got, head)
		}
		if got := strings.TrimSpace(gittest.Run(t, repo.Root, "rev-parse", "refs/remotes/"+name+"/main")); got != head {
			t.Fatalf("tracking branch of %s is at %s, want %s", name, got, head)
		}
	}
	if got := strings.TrimSpace(gittest.Run(t, repo.Root, "rev-parse", "--abbrev-ref", "main@{upstream}")); got != "second/main" {
		t.Fatalf("upstream is %s, want second/main", got)
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	slices.Sort(lines)
	if want := []string{"graft: pushed to first", "graft: pushed to second"}; !slices.Equal(lines, want) {
		t.Fatalf("output %q, want the lines %q", stdout.String(), want)
	}
}

// TestPushToOneRepositoryUnderTwoNames: pushes that would meet at one ref of
// one server run in turn. The hook holds the first long enough for the second
// to have read the old ref, had they run at once.
func TestPushToOneRepositoryUnderTwoNames(t *testing.T) {
	root, shared, other := t.TempDir(), t.TempDir(), t.TempDir()
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "config", "user.name", "Synthetic Test")
	gittest.Run(t, root, "config", "user.email", "synthetic@example.invalid")
	gittest.Run(t, root, "commit", "-q", "--allow-empty", "-m", "base")
	for _, url := range []string{shared, other} {
		gittest.Run(t, url, "init", "--bare", "-q")
	}
	if err := os.WriteFile(filepath.Join(shared, "hooks", "pre-receive"), []byte("#!/bin/sh\nsleep 0.5\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "remote", "add", "first", shared)
	// second shares only its other push URL.
	gittest.Run(t, root, "remote", "add", "second", other)
	gittest.Run(t, root, "remote", "set-url", "--push", "second", other)
	gittest.Run(t, root, "remote", "set-url", "--add", "--push", "second", shared)
	var stderr bytes.Buffer
	a := &App{Dir: root, Stdout: io.Discard, Stderr: &stderr}
	repo := &gitx.Repo{Root: root, CommonDir: filepath.Join(root, ".git")}
	if err := a.push(repo, []string{"first", "second"}, []string{"HEAD"}, false, false); err != nil {
		t.Fatalf("push: %v\n%s", err, stderr.String())
	}
	head := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	for _, url := range []string{shared, other} {
		if got := strings.TrimSpace(gittest.Run(t, url, "rev-parse", "refs/heads/main")); got != head {
			t.Fatalf("%s is at %s, want %s", url, got, head)
		}
	}
}

// TestPushToARemoteThatNamesAURLTwice: git pushes to each URL of a remote in
// turn, one written twice too, so such a remote waits for no push but those of
// the earlier remotes.
func TestPushToARemoteThatNamesAURLTwice(t *testing.T) {
	root, shared, other := t.TempDir(), t.TempDir(), t.TempDir()
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "config", "user.name", "Synthetic Test")
	gittest.Run(t, root, "config", "user.email", "synthetic@example.invalid")
	gittest.Run(t, root, "commit", "-q", "--allow-empty", "-m", "base")
	for name, url := range map[string]string{"first": shared, "second": other, "third": shared} {
		gittest.Run(t, url, "init", "--bare", "-q")
		gittest.Run(t, root, "remote", "add", name, url)
	}
	for _, name := range []string{"first", "third"} {
		gittest.Run(t, root, "config", "--add", "remote."+name+".pushurl", shared)
		gittest.Run(t, root, "config", "--add", "remote."+name+".pushurl", shared)
	}
	var stderr bytes.Buffer
	a := &App{Dir: root, Stdout: io.Discard, Stderr: &stderr}
	repo := &gitx.Repo{Root: root, CommonDir: filepath.Join(root, ".git")}
	remotes := []string{"first", "second", "third"}
	// A remote that waits for itself never ends its push.
	if got, want := samePushURL(repo, remotes), [][]int{nil, nil, {0}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("the remotes wait for %v, want %v", got, want)
	}
	if err := a.push(repo, remotes, []string{"HEAD"}, false, false); err != nil {
		t.Fatalf("push: %v\n%s", err, stderr.String())
	}
	head := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	for _, url := range []string{shared, other} {
		if got := strings.TrimSpace(gittest.Run(t, url, "rev-parse", "refs/heads/main")); got != head {
			t.Fatalf("%s is at %s, want %s", url, got, head)
		}
	}
}

// TestPushFailuresKeepTheOrderOfRemotes: first fails after second has, and
// the error still names them in the order of the remotes. --set-upstream goes
// to the selected remote alone.
func TestPushFailuresKeepTheOrderOfRemotes(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	calls, second := filepath.Join(bin, "calls"), filepath.Join(bin, "second-failed")
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "init", "-q", "-b", "main")
	for _, name := range []string{"first", "second"} {
		gittest.Run(t, root, "remote", "add", name, filepath.Join(root, name+".git"))
	}
	shim := "#!/bin/sh\n[ \"$1\" = push ] || exec '" + realGit + "' \"$@\"\necho \"$*\" >> '" + calls + "'\n" +
		"case \"$*\" in *second*) touch '" + second + "'; exit 1;; esac\n" +
		"i=0; while [ ! -f '" + second + "' ] && [ $i -lt 1000 ]; do i=$((i+1)); sleep 0.01; done; sleep 0.2; exit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(shim), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var stderr bytes.Buffer
	a := &App{Dir: root, Stdout: io.Discard, Stderr: &stderr}
	repo := &gitx.Repo{Root: root, CommonDir: filepath.Join(root, ".git")}
	err = a.pushWithUpstreamRemote(repo, []string{"first", "second"}, []string{"refs/heads/main"}, nil, false, false, "second")
	var pushErr *PushError
	if !errors.As(err, &pushErr) || !slices.Equal(pushErr.Failed, []string{"first", "second"}) {
		t.Fatalf("want a PushError naming first, then second, got %#v", err)
	}
	if told := stderr.String(); strings.Index(told, "push to second FAILED") > strings.Index(told, "push to first FAILED") {
		t.Fatalf("second failed first, so the order is not tested: %q", told)
	}
	data, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("want two pushes, got %q", lines)
	}
	for _, line := range lines {
		if strings.Contains(line, "--set-upstream") != strings.Contains(line, "second") {
			t.Fatalf("--set-upstream is for second alone: %q", lines)
		}
	}
}

func TestPushFailureLeavesTheOtherRemotePushed(t *testing.T) {
	repo, urls := pushMeetingRemotes(t, "first")
	var stdout, stderr bytes.Buffer
	a := &App{Dir: repo.Root, Stdout: &stdout, Stderr: &stderr}
	err := a.push(repo, []string{"first", "second"}, []string{"HEAD"}, false, false)
	var pushErr *PushError
	if !errors.As(err, &pushErr) || !slices.Equal(pushErr.Failed, []string{"first"}) || pushErr.Total != 2 {
		t.Fatalf("want a PushError naming first of 2, got %#v", err)
	}
	if !strings.Contains(stderr.String(), "graft: push to first FAILED: ") || !strings.Contains(stderr.String(), "refused by the test") {
		t.Fatalf("the failure is not told: %q", stderr.String())
	}
	if got := stdout.String(); got != "graft: pushed to second\n" {
		t.Fatalf("output %q, want second pushed only", got)
	}
	head := strings.TrimSpace(gittest.Run(t, repo.Root, "rev-parse", "HEAD"))
	if got := strings.TrimSpace(gittest.Run(t, urls["second"], "rev-parse", "refs/heads/main")); got != head {
		t.Fatalf("second is at %s, want %s", got, head)
	}
}
