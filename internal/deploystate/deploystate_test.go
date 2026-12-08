package deploystate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	akitproc "github.com/aiseeq/akit/proc"
	"github.com/aiseeq/graft/v2/internal/lock"
)

// TestOthersBefore: outside a deploy an install waits for every deployment;
// inside one, not for its own chain and only for deployments that started
// before the earliest of the chain, so of two deploys installing at the same
// time the earlier one goes on and the later one waits; a marker without a
// start (an older graft's) is waited for.
func TestOthersBefore(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	a := Deployment{Project: "/src/projectA", Target: "test", Started: base}
	b := Deployment{Project: "/src/projectB", Target: "test", Started: base.Add(time.Second)}
	nested := Deployment{Project: "/src/projectC", Target: "test", Started: base.Add(2 * time.Second)}
	old := Deployment{Project: "/src/projectD", Target: "test"}
	// Two started at the same moment: the one of the smaller identity first.
	first, second := a, Deployment{Project: "/src/projectE", Target: "test", Started: base}
	if Identity(second.Project, second.Target) < Identity(first.Project, first.Target) {
		first, second = second, first
	}
	names := func(rows []Deployment) []string {
		var out []string
		for _, row := range rows {
			out = append(out, row.Project)
		}
		return out
	}
	for _, tc := range []struct {
		name string
		env  string
		rows []Deployment
		want []string
	}{
		{"outside a deploy", "", []Deployment{a, b}, []string{a.Project, b.Project}},
		{"the earlier deploy goes on", Identity(a.Project, a.Target), []Deployment{a, b}, nil},
		{"the later deploy waits", Identity(b.Project, b.Target), []Deployment{a, b}, []string{a.Project}},
		{"a nested deploy counts from the outer one", ChildIdentity(Identity(a.Project, a.Target), nested.Project, nested.Target), []Deployment{nested, b, a}, nil},
		{"of two started together the second waits", Identity(second.Project, second.Target), []Deployment{first, second}, []string{first.Project}},
		{"of two started together the first goes on", Identity(first.Project, first.Target), []Deployment{first, second}, nil},
		{"an older marker is waited for", Identity(a.Project, a.Target), []Deployment{a, old}, []string{old.Project}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(Env, tc.env)
			if got := names(othersBefore(tc.rows)); !slices.Equal(got, tc.want) {
				t.Errorf("othersBefore = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestRegisterRecordsTheStart: a live marker carries its project, target and
// the time it started, which orders it among the deployments.
func TestRegisterRecordsTheStart(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	before := time.Now()
	release, err := Register("/src/projectA", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	rows, err := Active()
	if err != nil || len(rows) != 1 {
		t.Fatalf("Active = %+v, %v; want the one marker", rows, err)
	}
	if got := rows[0]; got.Project != "/src/projectA" || got.Target != "test" || got.Started.Before(before) || got.Started.After(time.Now()) {
		t.Errorf("marker = %+v, want projectA test started since %s", got, before)
	}
}

func TestDeploymentRegisteredDuringInstallWaitsForAllCopies(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv(Env, "")
	bin := t.TempDir()
	writeBinaries(t, bin, "old", 0)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	releaseInstall, err := WaitForOthers(ctx, time.Minute, io.Discard, "/bin/tool-a, /bin/tool-b", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseInstall()
	registered := make(chan struct {
		release func() error
		err     error
	}, 1)
	go func() {
		release, err := RegisterWaiting(ctx, "/src/projectA", "prod", io.Discard)
		registered <- struct {
			release func() error
			err     error
		}{release, err}
	}()
	select {
	case got := <-registered:
		if got.release != nil {
			_ = got.release()
		}
		t.Fatalf("deployment registered before install finished: %v", got.err)
	case <-time.After(100 * time.Millisecond):
	}
	writeBinaries(t, bin, "new", 30*time.Millisecond)
	if err := releaseInstall(); err != nil {
		t.Fatal(err)
	}
	var got struct {
		release func() error
		err     error
	}
	select {
	case got = <-registered:
	case <-ctx.Done():
		t.Fatal("deployment did not proceed after install released its markers")
	}
	if got.err != nil {
		t.Fatal(got.err)
	}
	defer got.release()
	if saw := readBinaries(t, bin); saw != "new+new" {
		t.Fatalf("first deployment step saw %s, want new+new", saw)
	}
}

func TestDeploymentDoesNotWaitForInstallWithoutLiveMarker(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir, err := CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	dead, err := markReplacement(dir, "/bin/tool")
	if err != nil {
		t.Fatal(err)
	}
	readyData, _ := json.Marshal(installReady{What: "/bin/tool"})
	deadReady, err := lock.Reserve(dir, installReadyPattern, readyData)
	if err != nil {
		t.Fatal(err)
	}
	if err := dead(); err != nil {
		t.Fatal(err)
	}
	if err := deadReady(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	release, err := RegisterWaiting(ctx, "/src/projectA", "prod", io.Discard)
	if err != nil {
		t.Fatalf("deployment waited for released install markers: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
}

func TestInstallMarkerHelper(t *testing.T) {
	if os.Getenv("GRAFT_TEST_INSTALL_MARKER_CHILD") != "1" {
		return
	}
	dir, err := CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	release, err := markReplacement(dir, "/bin/tool")
	if err != nil {
		t.Fatal(err)
	}
	_ = release
	readyData, err := json.Marshal(installReady{What: "/bin/tool"})
	if err != nil {
		t.Fatal(err)
	}
	readyRelease, err := lock.Reserve(dir, installReadyPattern, readyData)
	if err != nil {
		t.Fatal(err)
	}
	_ = readyRelease
	if err := os.WriteFile(os.Getenv("GRAFT_TEST_INSTALL_MARKER_READY"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for {
		time.Sleep(time.Hour)
		runtime.KeepAlive(release)
		runtime.KeepAlive(readyRelease)
	}
}

func TestDeploymentDoesNotWaitForKilledInstall(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	ready := filepath.Join(t.TempDir(), "install-ready")
	cmd := exec.Command(os.Args[0], "-test.run=^TestInstallMarkerHelper$")
	cmd.Env = append(os.Environ(), "XDG_CACHE_HOME="+cache, "GRAFT_TEST_INSTALL_MARKER_CHILD=1", "GRAFT_TEST_INSTALL_MARKER_READY="+ready)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	finished := false
	defer func() {
		if !finished {
			_ = akitproc.SignalCmd(cmd, syscall.SIGKILL)
			_ = cmd.Wait()
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("install child did not publish its live markers")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := akitproc.SignalCmd(cmd, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("install child exited without the expected kill")
	}
	finished = true
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	release, err := RegisterWaiting(ctx, "/src/projectA", "prod", io.Discard)
	if err != nil {
		t.Fatalf("deployment waited for killed install markers: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
}

func TestNestedDeploymentDoesNotWaitForInstallWaitingOnItsChain(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	parent := Identity("/src/parent", "prod")
	t.Setenv(Env, parent)
	dir, err := CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	installRelease, err := markReplacement(dir, "/bin/tool")
	if err != nil {
		t.Fatal(err)
	}
	defer installRelease()
	readyData, err := json.Marshal(installReady{What: "/bin/tool", Bypass: []string{parent}})
	if err != nil {
		t.Fatal(err)
	}
	readyRelease, err := lock.Reserve(dir, installReadyPattern, readyData)
	if err != nil {
		t.Fatal(err)
	}
	defer readyRelease()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	release, err := RegisterWaiting(ctx, "/src/child", "test", io.Discard)
	if err != nil {
		t.Fatalf("nested deployment waited on its chain's install: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
}

func TestWaitForOthersReportsOneIntervalAfterManyPolls(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	release, err := Register("/src/projectA", "prod")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	const hold = 650 * time.Millisecond
	time.AfterFunc(hold, func() {
		if err := release(); err != nil {
			t.Error(err)
		}
	})
	var intervals []time.Duration
	var output bytes.Buffer
	replacing, err := WaitForOthers(context.Background(), 200*time.Millisecond, &output, "/bin/tool", func(start, end time.Time) {
		intervals = append(intervals, end.Sub(start))
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := replacing(); err != nil {
		t.Fatal(err)
	}
	if len(intervals) != 1 {
		t.Fatalf("reported %d wait intervals, want one: %v", len(intervals), intervals)
	}
	var reported time.Duration
	for line := range strings.SplitSeq(output.String(), "\n") {
		if !strings.Contains(line, "still waiting for deploy") {
			continue
		}
		_, value, ok := strings.Cut(line, "waited ")
		if ok {
			fields := strings.Fields(value)
			if len(fields) > 0 {
				reported, err = time.ParseDuration(fields[0])
				if err == nil {
					break
				}
			}
		}
	}
	if reported < 200*time.Millisecond {
		t.Errorf("reported wait = %s; want at least 200ms in %q", reported, output.String())
	}
	if intervals[0] < hold-50*time.Millisecond || intervals[0] > hold+300*time.Millisecond {
		t.Errorf("reported wait = %s, want about %s", intervals[0], hold)
	}
}

func TestWaitForOthersHonorsContextCancellation(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	release, err := Register("/src/projectA", "prod")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		_, err := WaitForOthers(ctx, time.Minute, waitStartedWriter{started}, "/bin/tool", nil)
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("deploy wait did not report that it started")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("wait cancellation error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("deploy wait did not stop on cancellation")
	}
}

type waitStartedWriter struct{ started chan<- struct{} }

func (w waitStartedWriter) Write(p []byte) (int, error) {
	select {
	case w.started <- struct{}{}:
	default:
	}
	return len(p), nil
}

// confirming runs confirmChain for deployment in the background with a
// confirmation that waits until the returned let is called; asking is
// closed once the person is being asked, done gets confirmChain's result
// and waited the interval it waited for installs.
func confirming(t *testing.T, deployment Deployment, stderr io.Writer) (asking <-chan struct{}, let func(), done <-chan error, waited <-chan time.Duration) {
	t.Helper()
	ask, hold, result, interval := make(chan struct{}), make(chan struct{}), make(chan error, 1), make(chan time.Duration, 1)
	var once sync.Once
	let = func() { once.Do(func() { close(hold) }) }
	t.Cleanup(let)
	go func() {
		result <- confirmChain(context.Background(), []string{Identity(deployment.Project, deployment.Target)}, stderr, func() error {
			close(ask)
			<-hold
			return nil
		}, func(start, end time.Time) { interval <- end.Sub(start) })
	}()
	select {
	case <-ask:
	case <-time.After(5 * time.Second):
		t.Fatal("the confirmation did not start")
	}
	return ask, let, result, interval
}

// writeBinaries stands for an install replacing two files: a step sees
// them whole only when both are the old or both the new content.
func writeBinaries(t *testing.T, dir, content string, pause time.Duration) {
	t.Helper()
	for i, name := range []string{"tool-a", "tool-b"} {
		if i > 0 {
			time.Sleep(pause)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Error(err)
		}
	}
}

func readBinaries(t *testing.T, dir string) string {
	t.Helper()
	var seen []string
	for _, name := range []string{"tool-a", "tool-b"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Error(err)
		}
		seen = append(seen, string(data))
	}
	return strings.Join(seen, "+")
}

// TestInstallGoesPastADeploymentWaitingForConfirmation: an install does not
// wait for a deployment whose person is being asked, says so in one line,
// and the steps after the confirmation start only once the install that
// began meanwhile has replaced every file.
func TestInstallGoesPastADeploymentWaitingForConfirmation(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv(Env, "")
	deployment := Deployment{Project: "/src/projectA", Target: "prod"}
	releaseDeploy, err := Register(deployment.Project, deployment.Target)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseDeploy()
	bin := t.TempDir()
	writeBinaries(t, bin, "old", 0)
	var deployOut bytes.Buffer
	_, let, done, waited := confirming(t, deployment, &deployOut)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var output bytes.Buffer
	replacing, err := WaitForOthers(ctx, time.Minute, &output, "/bin/tool-a, /bin/tool-b", nil)
	if err != nil {
		t.Fatalf("install waited for a deployment waiting for confirmation: %v\n%s", err, output.String())
	}
	want := "graft: install: not waiting for deploy: project /src/projectA target prod: it waits for a person to confirm it\n"
	if output.String() != want {
		t.Errorf("install output = %q, want %q", output.String(), want)
	}
	// The person confirms while the install replaces the files.
	let()
	stepSaw := make(chan string, 1)
	go func() {
		if err := <-done; err != nil {
			t.Error(err)
		}
		stepSaw <- readBinaries(t, bin)
	}()
	writeBinaries(t, bin, "new", 300*time.Millisecond)
	select {
	case saw := <-stepSaw:
		t.Fatalf("a step ran before the install released its files, seeing %s", saw)
	default:
	}
	if err := replacing(); err != nil {
		t.Fatal(err)
	}
	select {
	case saw := <-stepSaw:
		if saw != "new+new" {
			t.Errorf("the step after the confirmation saw %s, want new+new", saw)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the confirmed deployment still waits after the install ended")
	}
	if d := <-waited; d < 250*time.Millisecond {
		t.Errorf("waited for the install %s, want at least the 300ms it wrote", d)
	}
	if !strings.Contains(deployOut.String(), "graft: confirmed; waiting for install to finish replacing /bin/tool-a, /bin/tool-b\n") {
		t.Errorf("deploy output does not name the install it waits for: %q", deployOut.String())
	}
}

// TestInstallWaitsForADeploymentOnceConfirmed: the confirmation gone, the
// deployment runs its steps and install waits for it as before.
func TestInstallWaitsForADeploymentOnceConfirmed(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv(Env, "")
	deployment := Deployment{Project: "/src/projectA", Target: "prod"}
	releaseDeploy, err := Register(deployment.Project, deployment.Target)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseDeploy()
	_, let, done, _ := confirming(t, deployment, io.Discard)
	let()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var output safeBuffer
	result := make(chan error, 1)
	go func() {
		replacing, err := WaitForOthers(context.Background(), time.Minute, &output, "/bin/tool", nil)
		if err == nil {
			err = replacing()
		}
		result <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(output.String(), "graft: install: waiting for deploy: project /src/projectA target prod\n") {
		if time.Now().After(deadline) {
			t.Fatalf("install did not wait for the confirmed deployment: %q", output.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-result:
		t.Fatalf("install went on while the confirmed deployment ran: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := releaseDeploy(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("install did not go on once the deployment ended")
	}
	if strings.Contains(output.String(), "not waiting") {
		t.Errorf("install took the confirmed deployment for one waiting for a person: %q", output.String())
	}
}

// TestConfirmationEndingDuringTheInstallScan: the confirmation ends after
// install marked its files and before the scan that decides: install then
// waits for the deployment, and the deployment, finding the mark, does not
// wait for install in turn; its steps see the old files whole.
func TestConfirmationEndingDuringTheInstallScan(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv(Env, "")
	deployment := Deployment{Project: "/src/projectA", Target: "prod"}
	releaseDeploy, err := Register(deployment.Project, deployment.Target)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseDeploy()
	dir, err := CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	writeBinaries(t, bin, "old", 0)
	_, let, done, _ := confirming(t, deployment, io.Discard)
	var hooked atomic.Bool
	afterReplacementMark = func() {
		if hooked.Swap(true) {
			return
		}
		let()
		for deadline := time.Now().Add(5 * time.Second); ; {
			marks, err := confirmations(dir)
			if err != nil {
				t.Error(err)
				return
			}
			if len(marks) == 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Error("the confirmation mark stayed after the confirmation")
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	t.Cleanup(func() { afterReplacementMark = func() {} })
	var output safeBuffer
	steps := make(chan string, 2)
	go func() {
		if err := <-done; err != nil {
			t.Error(err)
		}
		// The deployment's steps, the second once install says it waits,
		// then its end.
		steps <- readBinaries(t, bin)
		for deadline := time.Now().Add(5 * time.Second); !strings.Contains(output.String(), "install: waiting for deploy"); {
			if time.Now().After(deadline) {
				t.Errorf("install did not say it waits for the confirmed deployment: %q", output.String())
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		steps <- readBinaries(t, bin)
		if err := releaseDeploy(); err != nil {
			t.Error(err)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	replacing, err := WaitForOthers(ctx, time.Minute, &output, "/bin/tool", nil)
	if err != nil {
		t.Fatalf("install: %v\n%s", err, output.String())
	}
	writeBinaries(t, bin, "new", 0)
	if err := replacing(); err != nil {
		t.Fatal(err)
	}
	if !hooked.Load() {
		t.Fatal("the scan with the mark standing did not run")
	}
	for _, step := range []string{"first", "second"} {
		select {
		case saw := <-steps:
			if saw != "old+old" {
				t.Errorf("the %s step saw %s, want old+old: install wrote while the confirmed deployment ran", step, saw)
			}
		default:
			t.Fatalf("install wrote before the deployment's %s step", step)
		}
	}
	if !strings.Contains(output.String(), "graft: install: waiting for deploy: project /src/projectA target prod\n") {
		t.Errorf("install did not say it waits for the confirmed deployment: %q", output.String())
	}
}

// TestAwaitsPerson: a confirmation mark names the deployments of its chain
// that started before it; a later deployment of the same project and
// target, or one outside the chain, is waited for.
func TestAwaitsPerson(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	outer := Deployment{Project: "/src/projectA", Target: "prod", Started: base}
	inner := Deployment{Project: "/src/projectB", Target: "test", Started: base.Add(time.Second)}
	old := Deployment{Project: "/src/projectC", Target: "prod"}
	mark := confirmation{Chain: []string{Identity(outer.Project, outer.Target), Identity(inner.Project, inner.Target), Identity(old.Project, old.Target)}, Since: base.Add(2 * time.Second)}
	for _, tc := range []struct {
		name string
		row  Deployment
		want bool
	}{
		{"the outer deployment of the chain", outer, true},
		{"the inner deployment of the chain", inner, true},
		{"the same start as the mark", Deployment{Project: outer.Project, Target: outer.Target, Started: mark.Since}, true},
		{"a marker without a start", old, true},
		{"a later deployment of the same target", Deployment{Project: outer.Project, Target: outer.Target, Started: base.Add(3 * time.Second)}, false},
		{"a deployment outside the chain", Deployment{Project: "/src/projectD", Target: "prod", Started: base}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := awaitsPerson(tc.row, []confirmation{mark}); got != tc.want {
				t.Errorf("awaitsPerson = %t, want %t", got, tc.want)
			}
		})
	}
}

// TestOnlyATopLevelDeployConfirmationMarks: only a top-level deploy asking
// to confirm its target marks itself as waiting for a person; a
// confirmation outside a deploy, a task's inside one and a nested deploy's
// mark nothing and do not wait for installs.
func TestOnlyATopLevelDeployConfirmationMarks(t *testing.T) {
	parent := Identity("/src/projectA", "prod")
	for _, tc := range []struct {
		name   string
		env    string
		deploy bool
		want   int
	}{
		{"outside a deploy", "", false, 0},
		{"a deploy target outside a deploy chain", "", true, 0},
		{"a task inside a top-level deploy", parent, false, 0},
		{"a nested deploy", ChildIdentity(parent, "/src/projectB", "test"), true, 0},
		{"a task inside a nested deploy", ChildIdentity(parent, "/src/projectB", "test"), false, 0},
		{"a top-level deploy", parent, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			t.Setenv(Env, tc.env)
			dir, err := CacheDir()
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == 0 {
				// An install replacing files: a confirmation that marks
				// nothing does not wait for it.
				replacing, err := markReplacement(dir, "/bin/tool")
				if err != nil {
					t.Fatal(err)
				}
				defer replacing()
			}
			asked := false
			done := make(chan error, 1)
			go func() {
				done <- Confirm(context.Background(), io.Discard, tc.deploy, func() error {
					asked = true
					marks, err := confirmations(dir)
					if err == nil && len(marks) != tc.want {
						t.Errorf("marks while asking = %+v, want %d", marks, tc.want)
					}
					return err
				}, nil)
			}()
			select {
			case err := <-done:
				if err != nil || !asked {
					t.Fatalf("Confirm = %v, asked %t", err, asked)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("a confirmation that marks nothing waited for an install")
			}
		})
	}
}

// TestInstallWaitsForAParentWhileItsChildrenAsk: a task of a deploy and a
// deploy nested in it ask to be confirmed while the parent deploy runs
// other steps; install waits for the parent and the nested deploy, and the
// parent's steps see the old files whole.
func TestInstallWaitsForAParentWhileItsChildrenAsk(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv(Env, "")
	parent := Deployment{Project: "/src/projectA", Target: "prod"}
	nested := Deployment{Project: "/src/projectB", Target: "test"}
	releaseParent, err := Register(parent.Project, parent.Target)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseParent()
	releaseNested, err := Register(nested.Project, nested.Target)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseNested()
	parentID := Identity(parent.Project, parent.Target)
	nestedChain := strings.Split(ChildIdentity(parentID, nested.Project, nested.Target), ",")
	bin := t.TempDir()
	writeBinaries(t, bin, "old", 0)
	hold := make(chan struct{})
	defer func() {
		select {
		case <-hold:
		default:
			close(hold)
		}
	}()
	var asking sync.WaitGroup
	results := make(chan error, 2)
	for _, child := range []struct {
		ids    []string
		deploy bool
	}{{[]string{parentID}, false}, {nestedChain, true}} {
		asking.Add(1)
		go func() {
			results <- confirmAs(context.Background(), child.ids, child.deploy, io.Discard, func() error {
				asking.Done()
				<-hold
				return nil
			}, nil)
		}()
	}
	asking.Wait()
	firstStep := readBinaries(t, bin)
	var output safeBuffer
	result := make(chan error, 1)
	go func() {
		replacing, err := WaitForOthers(context.Background(), time.Minute, &output, "/bin/tool", nil)
		if err == nil {
			writeBinaries(t, bin, "new", 0)
			err = replacing()
		}
		result <- err
	}()
	want := "graft: install: waiting for deploy: project /src/projectA target prod; project /src/projectB target test\n"
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(output.String(), want); {
		if time.Now().After(deadline) {
			t.Fatalf("install did not wait for the parent and the nested deploy: %q", output.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	secondStep := readBinaries(t, bin)
	if firstStep != "old+old" || secondStep != "old+old" {
		t.Errorf("the parent's steps saw %s, then %s; want old+old both", firstStep, secondStep)
	}
	if strings.Contains(output.String(), "not waiting") {
		t.Errorf("install went past a deploy whose child asks: %q", output.String())
	}
	close(hold)
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if err := releaseNested(); err != nil {
		t.Fatal(err)
	}
	if err := releaseParent(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("install did not go on once the deploys ended")
	}
}

// TestFailedConfirmationLeavesNoMark: a refused confirmation takes its mark
// away and returns the refusal without waiting for installs.
func TestFailedConfirmationLeavesNoMark(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir, err := CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	replacing, err := markReplacement(dir, "/bin/tool")
	if err != nil {
		t.Fatal(err)
	}
	defer replacing()
	t.Setenv(Env, Identity("/src/projectA", "prod"))
	refused := errors.New("refused")
	err = Confirm(context.Background(), io.Discard, true, func() error {
		if marks, err := confirmations(dir); err != nil || len(marks) != 1 {
			t.Errorf("confirmations while asking = %+v, %v; want one", marks, err)
		}
		return refused
	}, nil)
	if !errors.Is(err, refused) {
		t.Fatalf("Confirm = %v, want the refusal", err)
	}
	if marks, err := confirmations(dir); err != nil || len(marks) != 0 {
		t.Errorf("confirmations after the refusal = %+v, %v; want none", marks, err)
	}
}

type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
