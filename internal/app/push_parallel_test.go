package app

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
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
