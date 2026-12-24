//go:build linux

package iosched

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeManager is a stand-in user systemd manager: busctl and systemctl
// scripts first in PATH that log their calls, fail where the test says, and
// show the unit state the test writes.
type fakeManager struct {
	dir, root, self string
	pid             int
}

const (
	fakeSource = "/user.slice/user-1000.slice/user@1000.service/app.slice/work.scope"
	fakeScope  = "graft-heavy-4242.scope"
	fakeMoved  = "/user.slice/user-1000.slice/user@1000.service/app-graft.slice/" + fakeScope
)

func newFakeManager(t *testing.T) *fakeManager {
	t.Helper()
	m := &fakeManager{dir: t.TempDir(), root: t.TempDir(), pid: 4242}
	bin := t.TempDir()
	busctl := `#!/bin/sh
echo "busctl $*" >> "$FAKE_DIR/calls"
case "$*" in
*graft-heavy-*.scope*)
	if [ -e "$FAKE_DIR/scope-hide" ]; then rm -f "$FAKE_SELF"; fi
	if [ -e "$FAKE_DIR/scope-noconn" ]; then echo "Failed to connect to user scope bus via local transport: No such file or directory" >&2; exit 1; fi
	if [ -e "$FAKE_DIR/scope-fail" ]; then echo "Call failed: synthetic scope refusal" >&2; exit 1; fi
	exit 0 ;;
*StartTransientUnit*|*SetUnitProperties*)
	if [ -e "$FAKE_DIR/slice-fail" ]; then echo "Call failed: synthetic slice refusal" >&2; exit 1; fi
	exit 0 ;;
esac
exit 1
`
	systemctl := `#!/bin/sh
echo "systemctl $*" >> "$FAKE_DIR/calls"
case "$*" in
*" show "*) exec cat "$FAKE_DIR/state" ;;
esac
exit 1
`
	for name, body := range map[string]string{"busctl": busctl, "systemctl": systemctl} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_DIR", m.dir)
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	m.write(t, "meminfo", "MemTotal: 8388608 kB\n")
	m.self = filepath.Join(m.root, "self", "cgroup")
	t.Setenv("FAKE_SELF", m.self)
	m.write(t, "self/cgroup", "0::"+fakeSource+"\n")
	m.write(t, "cgroup"+fakeSource+"/cgroup.procs", "1\n4242\n")
	oldNote, oldEvery, oldPoll, oldNow := enterNote, stateEvery, enterPoll, enterNow
	t.Cleanup(func() { enterNote, stateEvery, enterPoll, enterNow = oldNote, oldEvery, oldPoll, oldNow })
	enterNote, stateEvery, enterPoll = 30*time.Millisecond, 10*time.Millisecond, 2*time.Millisecond
	return m
}

func (m *fakeManager) write(t *testing.T, rel, content string) {
	t.Helper()
	file := filepath.Join(m.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// state sets what systemctl show says of the unit; "" makes it fail.
func (m *fakeManager) state(t *testing.T, s string) {
	t.Helper()
	file := filepath.Join(m.dir, "state")
	if s == "" {
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Error(err)
		}
		return
	}
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, []byte(s), 0o600); err != nil {
		t.Error(err)
		return
	}
	if err := os.Rename(tmp, file); err != nil {
		t.Error(err)
	}
}

func (m *fakeManager) fail(t *testing.T, what string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(m.dir, what), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (m *fakeManager) calls(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(m.dir, "calls"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(b)
}

// stoppedNothing: graft only creates units and reads their state; it never
// stops, kills or resets one, which may by then hold graft itself.
func (m *fakeManager) stoppedNothing(t *testing.T) {
	t.Helper()
	for line := range strings.SplitSeq(strings.TrimSpace(m.calls(t)), "\n") {
		ok := strings.HasPrefix(line, "systemctl --user show ") ||
			strings.HasPrefix(line, "busctl ") && (strings.Contains(line, " StartTransientUnit ") || strings.Contains(line, " SetUnitProperties "))
		if line != "" && !ok {
			t.Errorf("call %q; want only unit creation and state reads", line)
		}
	}
}

// configure places the work on the stand-in machine; a wait that would never
// end fails the test at 20s instead of hanging it.
func (m *fakeManager) configure(ctx context.Context, req Request) (Placement, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return Configure(ctx, m.pid, m.root, req)
}

type notes struct {
	mu    sync.Mutex
	lines []string
}

func (n *notes) note(line string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.lines = append(n.lines, line)
}

func (n *notes) all() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.lines...)
}

// TestPlaceWaitsOutLongStart: the manager answers nothing about the unit at
// first, then keeps its start job queued long past any former bound; the
// work waits, says so every enterNote, and enters the scope when systemd
// moves it. The clock the wait reads runs a minute per look, so a bound of
// the wait at a minute or two would fail it.
func TestPlaceWaitsOutLongStart(t *testing.T) {
	m := newFakeManager(t)
	var ticks atomic.Int64
	base := time.Now()
	enterNow = func() time.Time { return base.Add(time.Duration(ticks.Add(1)) * time.Minute) }
	n := &notes{}
	done := make(chan struct{})
	defer func() { <-done }()
	go func() {
		defer close(done)
		time.Sleep(150 * time.Millisecond)
		m.state(t, "LoadState=loaded\nActiveState=inactive\nSubState=dead\nResult=success\nJob=77\n")
		time.Sleep(250 * time.Millisecond)
		m.write(t, "self/cgroup", "0::"+fakeMoved+"\n")
		m.state(t, "LoadState=loaded\nActiveState=active\nSubState=running\nResult=success\nJob=\n")
	}()
	place, err := m.configure(context.Background(), Request{Value: "1G", Source: "memory_max of task test", Note: n.note})
	if err != nil {
		t.Fatalf("Configure: %v; want the wait to go on until the move", err)
	}
	if !strings.Contains(place.Message, "moved from work.scope to "+fakeScope) || !place.Own || place.Scope != fakeScope || place.Ceiling != 1<<30 {
		t.Fatalf("placement %+v; want the move under 1 GiB", place)
	}
	lines := n.all()
	if len(lines) < 2 {
		t.Fatalf("notes %q; want a line every enterNote of the wait", lines)
	}
	var sawUnread, sawQueued bool
	for _, line := range lines {
		sawUnread = sawUnread || strings.Contains(line, "state of the unit not read")
		sawQueued = sawQueued || strings.Contains(line, "Job=77")
		if !strings.Contains(line, "waiting on") {
			t.Errorf("note %q; want it to say the wait goes on", line)
		}
	}
	if !sawUnread || !sawQueued {
		t.Errorf("notes %q; want the unread and the queued state", lines)
	}
	if calls := m.calls(t); !strings.Contains(calls, "--timeout=infinity call ") {
		t.Errorf("calls %q; want the scope start without a timeout that could leave its job behind", calls)
	}
	m.stoppedNothing(t)
}

// TestPlaceFailedUnitRunsOutside: a unit that failed to start, its job gone,
// never takes the process: the work runs on where it is, said so, and the
// unit is left alone.
func TestPlaceFailedUnitRunsOutside(t *testing.T) {
	m := newFakeManager(t)
	m.state(t, "LoadState=loaded\nActiveState=failed\nSubState=failed\nResult=resources\nJob=\n")
	place, err := m.configure(context.Background(), Request{Value: "1G", Source: "memory_max of task test", High: "512M", HighSource: "memory_high of task test"})
	if err != nil {
		t.Fatalf("Configure: %v; want the work to run outside the scope", err)
	}
	if !strings.Contains(place.Message, "not moved into heavy scope "+fakeScope) || !strings.Contains(place.Message, "ActiveState=failed") || !strings.Contains(place.Message, "runs on in work.scope") {
		t.Fatalf("message %q; want the scope, its failed state and where the work runs", place.Message)
	}
	if place.Ceiling != 0 || place.Scope != "" || place.Own {
		t.Fatalf("placement %+v; want no ceiling held", place)
	}
	if !strings.Contains(place.HighMessage, "not applied") {
		t.Fatalf("high message %q; want it not applied", place.HighMessage)
	}
	m.stoppedNothing(t)
}

// TestPlaceScopeCreateErrorRunsOutside: the start call fails and the
// manager has no unit of the scope: no job of it is left, and the work runs
// on where it is, with the call's error and the unit's state said.
func TestPlaceScopeCreateErrorRunsOutside(t *testing.T) {
	m := newFakeManager(t)
	m.fail(t, "scope-fail")
	m.state(t, "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\nJob=\n")
	place, err := m.configure(context.Background(), Request{})
	if err != nil {
		t.Fatalf("Configure: %v; want the work to run outside the scope", err)
	}
	if !strings.Contains(place.Message, "systemd did not create it") || !strings.Contains(place.Message, "synthetic scope refusal") || !strings.Contains(place.Message, "LoadState=not-found") || place.Ceiling != 0 {
		t.Fatalf("placement %+v; want the refusal and the unit state said, and no ceiling", place)
	}
	if calls := m.calls(t); !strings.Contains(calls, "systemctl --user show ") {
		t.Errorf("calls %q; want the unit's state read before the work runs outside", calls)
	}
	m.stoppedNothing(t)
}

// later runs f after d, and the test does not end while f runs: f reports to
// the test.
func later(t *testing.T, d time.Duration, f func()) {
	t.Helper()
	done := make(chan struct{})
	timer := time.AfterFunc(d, func() {
		defer close(done)
		f()
	})
	t.Cleanup(func() {
		if !timer.Stop() {
			<-done
		}
	})
}

// TestPlaceCallErrorWithQueuedJobWaits: the start call fails, yet the manager
// made the unit and queued its job before it did; the work waits on as after
// a call that succeeded, and enters the scope when systemd moves it.
func TestPlaceCallErrorWithQueuedJobWaits(t *testing.T) {
	m := newFakeManager(t)
	m.fail(t, "scope-fail")
	m.state(t, "LoadState=loaded\nActiveState=inactive\nSubState=dead\nResult=success\nJob=77\n")
	n := &notes{}
	later(t, 300*time.Millisecond, func() {
		m.write(t, "self/cgroup", "0::"+fakeMoved+"\n")
		m.state(t, "LoadState=loaded\nActiveState=active\nSubState=running\nResult=success\nJob=\n")
	})
	place, err := m.configure(context.Background(), Request{Value: "1G", Source: "memory_max of task test", Note: n.note})
	if err != nil {
		t.Fatalf("Configure: %v; want the wait to go on until the move", err)
	}
	if !place.Own || place.Scope != fakeScope || place.Ceiling != 1<<30 {
		t.Fatalf("placement %+v; want the move under 1 GiB", place)
	}
	saw := false
	for _, line := range n.all() {
		saw = saw || strings.Contains(line, "Job=77")
	}
	if !saw {
		t.Errorf("notes %q; want the queued job said", n.all())
	}
	m.stoppedNothing(t)
}

// TestPlaceBusUnreachableRunsOutside: busctl never reached the manager, so no
// job exists; the work runs on where it is without waiting on a unit.
func TestPlaceBusUnreachableRunsOutside(t *testing.T) {
	m := newFakeManager(t)
	m.fail(t, "scope-noconn")
	place, err := m.configure(context.Background(), Request{})
	if err != nil {
		t.Fatalf("Configure: %v; want the work to run outside the scope", err)
	}
	if !strings.Contains(place.Message, "systemd did not create it") || !strings.Contains(place.Message, "Failed to connect") || place.Ceiling != 0 {
		t.Fatalf("placement %+v; want the failed connection said and no ceiling", place)
	}
	m.stoppedNothing(t)
}

// TestPlaceUnreadCgroupWaits: systemd has moved the work and its job is done,
// but the process's cgroup file cannot be read for a while; the wait decides
// nothing by it, says so, and finds the work in the scope at the next read.
func TestPlaceUnreadCgroupWaits(t *testing.T) {
	m := newFakeManager(t)
	m.state(t, "LoadState=loaded\nActiveState=active\nSubState=running\nResult=success\nJob=\n")
	// The process's cgroup file goes unreadable as systemd starts the scope.
	m.fail(t, "scope-hide")
	n := &notes{}
	later(t, 200*time.Millisecond, func() { m.write(t, "self/cgroup", "0::"+fakeMoved+"\n") })
	place, err := m.configure(context.Background(), Request{Value: "1G", Source: "memory_max of task test", Note: n.note})
	if err != nil {
		t.Fatalf("Configure: %v; want the wait to go on until the cgroup reads", err)
	}
	if !place.Own || place.Scope != fakeScope {
		t.Fatalf("placement %+v; want the work in its scope", place)
	}
	saw := false
	for _, line := range n.all() {
		saw = saw || strings.Contains(line, "read own cgroup")
	}
	if !saw {
		t.Errorf("notes %q; want the unread cgroup said", n.all())
	}
	m.stoppedNothing(t)
}

// TestPlaceIncompleteStateWaits: systemctl show answers without the job and
// load state; the wait takes it for no answer and goes on, and the work
// enters the scope later.
func TestPlaceIncompleteStateWaits(t *testing.T) {
	m := newFakeManager(t)
	m.state(t, "ActiveState=inactive\n")
	n := &notes{}
	later(t, 200*time.Millisecond, func() {
		m.write(t, "self/cgroup", "0::"+fakeMoved+"\n")
		m.state(t, "LoadState=loaded\nActiveState=active\nSubState=running\nResult=success\nJob=\n")
	})
	place, err := m.configure(context.Background(), Request{Value: "1G", Source: "memory_max of task test", Note: n.note})
	if err != nil {
		t.Fatalf("Configure: %v; want the wait to go on past an incomplete answer", err)
	}
	if !place.Own || place.Scope != fakeScope {
		t.Fatalf("placement %+v; want the work in its scope", place)
	}
	saw := false
	for _, line := range n.all() {
		saw = saw || strings.Contains(line, "state of the unit not read") && strings.Contains(line, "no LoadState")
	}
	if !saw {
		t.Errorf("notes %q; want the incomplete answer said", n.all())
	}
	m.stoppedNothing(t)
}

// TestEnterHasNoDeadline: nothing on the path from place bounds the wait for
// the move by time: no clock but enterNow, no timer, sleep or context
// deadline, and tickers only of the poll and the note. readUnit bounds one
// read of the state, whose failure the wait goes on past.
func TestEnterHasNoDeadline(t *testing.T) {
	fset := token.NewFileSet()
	funcs := map[string]*ast.FuncDecl{}
	for _, name := range []string{"iosched.go", "iosched_linux.go"} {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil {
				funcs[fn.Name.Name] = fn
			}
		}
	}
	banned := map[string]bool{
		"time.Now": true, "time.Since": true, "time.Until": true, "time.After": true, "time.NewTimer": true,
		"time.AfterFunc": true, "time.Tick": true, "time.Sleep": true, "context.WithTimeout": true,
		"context.WithDeadline": true, "context.WithTimeoutCause": true, "context.WithDeadlineCause": true,
	}
	allowedTicks := map[string]bool{"enterPoll": true, "enterNote": true}
	seen := map[string]bool{"readUnit": true}
	queue := []string{"place"}
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		if seen[name] {
			continue
		}
		seen[name] = true
		fn, ok := funcs[name]
		if !ok {
			t.Fatalf("func %s not found", name)
		}
		ast.Inspect(fn, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.Ident:
				if _, ok := funcs[n.Name]; ok && n.Name != name {
					queue = append(queue, n.Name)
				}
			case *ast.SelectorExpr:
				pkg, ok := n.X.(*ast.Ident)
				if !ok {
					return true
				}
				sel := pkg.Name + "." + n.Sel.Name
				if banned[sel] {
					t.Errorf("%s: %s uses %s; want no bound on the wait for the move", fset.Position(n.Pos()), name, sel)
				}
			case *ast.CallExpr:
				if sel, ok := n.Fun.(*ast.SelectorExpr); ok {
					if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "time" && sel.Sel.Name == "NewTicker" {
						arg, ok := n.Args[0].(*ast.Ident)
						if !ok || !allowedTicks[arg.Name] {
							t.Errorf("%s: %s ticks by other than enterPoll or enterNote", fset.Position(n.Pos()), name)
						}
					}
				}
			}
			return true
		})
	}
	for _, name := range []string{"enter", "inScope", "startScope", "notEntered"} {
		if !seen[name] {
			t.Errorf("%s not on the path from place; want it checked", name)
		}
	}
}

// TestPlaceSliceErrorRunsOutside: the shared slice cannot be set up: no scope
// is asked for, and the work runs on where it is.
func TestPlaceSliceErrorRunsOutside(t *testing.T) {
	m := newFakeManager(t)
	m.fail(t, "slice-fail")
	place, err := m.configure(context.Background(), Request{})
	if err != nil {
		t.Fatalf("Configure: %v; want the work to run outside the scope", err)
	}
	if !strings.Contains(place.Message, "slice app-graft.slice not set up") || !strings.Contains(place.Message, "synthetic slice refusal") || place.Ceiling != 0 {
		t.Fatalf("placement %+v; want the slice failure said and no ceiling", place)
	}
	if calls := m.calls(t); strings.Contains(calls, fakeScope) {
		t.Errorf("calls %q; want no scope without its slice", calls)
	}
	m.stoppedNothing(t)
}

// TestPlaceWaitEndsWithContext: an interrupt ends the wait as an error of the
// run, not as work outside the scope.
func TestPlaceWaitEndsWithContext(t *testing.T) {
	m := newFakeManager(t)
	m.state(t, "LoadState=loaded\nActiveState=inactive\nJob=77\n")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := m.configure(ctx, Request{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Configure = %v; want the context's end", err)
	}
	m.stoppedNothing(t)
}
