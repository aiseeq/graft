package tasks

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"os/exec"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/iosched"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestReviewProcessWaitAcrossRunner(t *testing.T) {
	parent := &Runner{Stdout: io.Discard, Stderr: io.Discard}
	child := &Runner{Stdout: io.Discard, Stderr: io.Discard}
	pf := parent.begin(context.Background(), "install")
	ctx := parent.waitsContext(context.Background())
	cf := child.begin(ctx, "gate-child")
	start := time.Now()
	spans := []stats.WaitSpan{stats.NewWaitSpan(start, start.Add(30*time.Millisecond), WhyLock)}
	data, _ := json.Marshal(spans)
	script := "sleep 0.05; echo " + base64.StdEncoding.EncodeToString(append(data, '\n')) + " | base64 -d >> \"$GRAFT_CHILD_WAITS\""
	cmd := exec.Command("sh", "-c", script)
	_, err := child.measureWithCapture(ctx, cmd, "nested exec", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	cu := child.end(cf, nil)
	pu := parent.end(pf, nil)
	t.Logf("child wait=%s parent wait=%s", cu.Wait, pu.Wait)
	if cu.Wait < 29*time.Millisecond || pu.Wait < 29*time.Millisecond {
		t.Errorf("nested process wait lost")
	}
}

func TestReviewTwoLevelsAndOverlap(t *testing.T) {
	a := &Runner{Stdout: io.Discard, Stderr: io.Discard}
	b := &Runner{Stdout: io.Discard, Stderr: io.Discard}
	c := &Runner{Stdout: io.Discard, Stderr: io.Discard}
	af := a.begin(context.Background(), "install")
	bc := a.waitsContext(context.Background())
	bf := b.begin(bc, "gate")
	cc := b.waitsContext(bc)
	cf := c.begin(cc, "task")
	start := time.Now()
	time.Sleep(30 * time.Millisecond)
	end := time.Now()
	c.waitedBetween(WhyLock, start, end)
	b.waitedBetween(WhyLock, start, end)
	cu := c.end(cf, nil)
	bu := b.end(bf, nil)
	au := a.end(af, nil)
	t.Logf("interval=%s child=%s middle=%s parent=%s", end.Sub(start), cu.Wait, bu.Wait, au.Wait)
	if au.Wait != end.Sub(start) || bu.Wait != end.Sub(start) || cu.Wait != end.Sub(start) {
		t.Fatal("wait union or propagation failed")
	}
}

func TestReviewGateObserverCleared(t *testing.T) {
	r := &Runner{Root: t.TempDir(), Config: &config.Config{}, Stdout: io.Discard, Stderr: io.Discard}
	calls := 0
	ctx := context.WithValue(context.Background(), waitObserverKey{}, func(stats.WaitSpan) { calls++ })
	_ = r.GateWithAdvisory(ctx, nil, nil)
	r.Waited(WhyLock, time.Millisecond)
	t.Logf("calls after gate=%d", calls)
	if calls != 0 {
		t.Fatal("observer survived")
	}
}

func TestReviewConcurrentGateObservers(t *testing.T) {
	r := &Runner{Root: t.TempDir(), Config: &config.Config{}, Stdout: io.Discard, Stderr: io.Discard}
	start := make(chan struct{})
	done := make(chan struct{}, 2)
	for range 2 {
		go func() {
			<-start
			for range 20 {
				ctx := context.WithValue(context.Background(), waitObserverKey{}, func(stats.WaitSpan) {})
				_ = r.GateWithAdvisory(ctx, nil, nil)
			}
			done <- struct{}{}
		}()
	}
	close(start)
	<-done
	<-done
}

func TestReviewNearestObserver(t *testing.T) {
	r := &Runner{Stdout: io.Discard, Stderr: io.Discard}
	outer, inner := 0, 0
	c1 := context.WithValue(context.Background(), waitObserverKey{}, func(stats.WaitSpan) { outer++ })
	c2 := context.WithValue(context.Background(), waitObserverKey{}, func(stats.WaitSpan) { inner++ })
	f1 := r.begin(c1, "outer")
	f2 := r.begin(c2, "inner")
	r.Waited(WhyLock, time.Millisecond)
	r.end(f2, nil)
	r.end(f1, nil)
	t.Logf("outer callbacks=%d nearest callbacks=%d", outer, inner)
	if outer != 0 || inner != 1 {
		t.Error("wrong observer")
	}
}

func TestReviewRealGateNestedTask(t *testing.T) {
	oldConfigureHeavy := configureHeavy
	t.Cleanup(func() { configureHeavy = oldConfigureHeavy })
	configureHeavy = func(context.Context, int, string, iosched.Request) (iosched.Placement, error) {
		return iosched.Placement{}, nil
	}
	root := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %s: %v", out, err)
	}
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	off := false
	cfg := &config.Config{GoVet: config.GoVet{Enabled: &off}, GoFmt: config.GoFmt{Enabled: &off}, Gate: []config.Step{{Task: "gate-task"}}, Tasks: map[string]*config.Task{"gate-task": {Run: []config.Step{{ServiceAction: "start"}}}}}
	parent := &Runner{Stdout: io.Discard, Stderr: io.Discard}
	child := NewRunner(root, cfg, io.Discard, io.Discard)
	child.Repo = repo
	child.heavy = 1
	child.Service = func(context.Context, string, string) error {
		time.Sleep(30 * time.Millisecond)
		child.Waited(WhyLock, 30*time.Millisecond)
		return nil
	}
	f := parent.begin(context.Background(), "install")
	err = child.GateWithAdvisory(parent.waitsContext(context.Background()), nil, nil)
	use := parent.end(f, err)
	t.Logf("gate err=%v parent wait=%s", err, use.Wait)
	if err != nil || use.Wait < 29*time.Millisecond {
		t.Fatal("gate task wait did not reach parent")
	}
}

func TestReviewExecInsideTask(t *testing.T) {
	r := NewRunner(t.TempDir(), &config.Config{}, io.Discard, io.Discard)
	r.noRepoName = true
	f := r.begin(context.Background(), "parent")
	start := time.Now()
	spans := []stats.WaitSpan{stats.NewWaitSpan(start, start.Add(30*time.Millisecond), WhyLock)}
	data, _ := json.Marshal(spans)
	script := "sleep 0.05; echo " + base64.StdEncoding.EncodeToString(append(data, '\n')) + " | base64 -d >> \"$GRAFT_CHILD_WAITS\""
	err := r.Exec(context.Background(), r.Root, []string{"sh", "-c", script}, false, false)
	use := r.end(f, err)
	t.Logf("exec err=%v parent wait=%s", err, use.Wait)
	if err != nil || use.Wait < 29*time.Millisecond {
		t.Fatal("exec wait did not reach parent task")
	}
}

func TestReviewEntryRushAcrossRunner(t *testing.T) {
	root := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %s: %v", out, err)
	}
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	off := false
	cfg := &config.Config{GoVet: config.GoVet{Enabled: &off}, GoFmt: config.GoFmt{Enabled: &off}, Gate: []config.Step{{Argv: []string{"echo", "work"}}}}
	p := &Runner{Stdout: io.Discard, Stderr: io.Discard}
	c := NewRunner(root, cfg, io.Discard, io.Discard)
	t.Cleanup(func() { _ = c.Close() })
	c.Repo = repo
	c.gateHistory = &gateHistory{loaded: true}
	f := p.begin(context.Background(), "install")
	ctx := p.waitsContext(context.Background())
	waited, err := c.waitGateRush(ctx, func(context.Context, string, string, func() (bool, error)) ([]stats.WaitSpan, error) {
		start := time.Now()
		return []stats.WaitSpan{stats.NewWaitSpan(start, start.Add(30*time.Millisecond), loadgate.WhyQuiet)}, nil
	})
	u := p.end(f, err)
	t.Logf("stubbed quiet hold waited=%v err=%v parent wait=%s", waited, err, u.Wait)
	if err != nil || !waited || u.Wait < 29*time.Millisecond {
		t.Error("entry quiet wait did not reach parent")
	}
}
