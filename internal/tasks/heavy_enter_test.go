//go:build linux

package tasks

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/iosched"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

// heavyMachine is a stand-in machine for a heavy task from its admission to
// its move into its scope: a quiet /proc under procRoot that the load queue
// measures, a cgroup tree with this process in a user scope, and busctl and
// systemctl scripts first in PATH. The scripts answer as the test's
// fakeSystemd does, and only the test moves the process.
type heavyMachine struct {
	procRoot, moved, cache string
}

// fakeSystemd is how the user manager answers: to the start of a heavy scope
// and of its slice, in shell, and about the unit of the scope.
type fakeSystemd struct{ scope, slice, unit string }

var (
	// lateStart queues the start job of the scope and leaves it there.
	lateStart = fakeSystemd{"exit 0", "exit 0", "LoadState=loaded\nActiveState=inactive\nSubState=dead\nResult=success\nJob=9"}
	// activating loses the answer to the call, with the unit on its way up.
	activating = fakeSystemd{`echo "Call failed: synthetic lost answer" >&2; exit 1`, "exit 0", "LoadState=loaded\nActiveState=activating\nSubState=start\nResult=success\nJob="}
	// startFailed loses the answer too, with the unit failed.
	startFailed = fakeSystemd{`echo "Call failed: synthetic lost answer" >&2; exit 1`, "exit 0", "LoadState=loaded\nActiveState=failed\nSubState=failed\nResult=resources\nJob="}
	// scopeRefused makes no unit at all.
	scopeRefused = fakeSystemd{`echo "Call failed: synthetic scope refusal" >&2; exit 1`, "exit 0", "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\nJob="}
	// sliceRefused has no slice for the scope.
	sliceRefused = fakeSystemd{"exit 0", `echo "Call failed: synthetic slice refusal" >&2; exit 1`, "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\nJob="}
)

func newHeavyMachine(t *testing.T, systemd fakeSystemd) *heavyMachine {
	t.Helper()
	m := &heavyMachine{procRoot: t.TempDir(), cache: t.TempDir()}
	const source = "/user.slice/user-1000.slice/user@1000.service/app.slice/work.scope"
	scope := fmt.Sprintf("graft-heavy-%d.scope", os.Getpid())
	m.moved = "/user.slice/user-1000.slice/user@1000.service/app-graft.slice/" + scope
	var stat strings.Builder
	stat.WriteString("cpu  1 1 1 1\n")
	for i := range 22 {
		fmt.Fprintf(&stat, "cpu%d 1 1 1 1\n", i)
	}
	stat.WriteString("procs_running 2\n")
	quiet := "some avg10=0.00 avg60=0.00 avg300=0.00 total=1\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=1\n"
	for rel, content := range map[string]string{
		"meminfo":                           "MemTotal: 8388608 kB\nDirty: 1024 kB\nWriteback: 0 kB\n",
		"stat":                              stat.String(),
		"loadavg":                           "0.00 0.00 0.00 1/100 1\n",
		"pressure/memory":                   quiet,
		"pressure/io":                       quiet,
		"vmstat":                            "nr_free_pages 1\npswpin 7\npswpout 0\n",
		"sys/vm/dirty_background_bytes":     "67108864\n",
		"self/cgroup":                       "0::" + source + "\n",
		"cgroup" + source + "/cgroup.procs": fmt.Sprintf("1\n%d\n", os.Getpid()),
	} {
		m.write(t, rel, content)
	}
	config := t.TempDir()
	if err := os.MkdirAll(filepath.Join(config, "akit"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config, "akit", "pressure.yaml"), []byte("runnable: 22\nmax_io_full: 10\nmax_swap_kbs: 1024\nswap_window: 20ms\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	scripts := map[string]string{
		"busctl": `#!/bin/sh
echo "busctl $*" >> "$FAKE_DIR/calls"
case "$*" in
*graft-heavy-*.scope*) ` + systemd.scope + ` ;;
*-graft.slice*) ` + systemd.slice + ` ;;
esac
exit 0
`,
		"systemctl": `#!/bin/sh
echo "systemctl $*" >> "$FAKE_DIR/calls"
case "$*" in
*" show "*) printf '%s\n' "` + systemd.unit + `" ;;
*) exit 1 ;;
esac
`,
	}
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_DIR", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", m.cache)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", config)
	t.Setenv(loadgate.ProcEnv, m.procRoot)
	t.Setenv(AdmittedEnv, "")
	t.Setenv(loadgate.EnvPriority, "")
	oldConfigure, oldHalf := configureHeavy, halfMode
	configureHeavy = iosched.Configure
	halfMode = func() (int64, int, time.Time, error) { return 0, 0, time.Time{}, nil }
	t.Cleanup(func() { configureHeavy, halfMode = oldConfigure, oldHalf })
	return m
}

func (m *heavyMachine) write(t *testing.T, rel, content string) {
	t.Helper()
	file := filepath.Join(m.procRoot, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// records are the live reserve and admitted records of the load queue.
func (m *heavyMachine) records(t *testing.T) (reserves, admitted []string) {
	t.Helper()
	dir := filepath.Join(m.cache, "graft")
	reserves, err := filepath.Glob(filepath.Join(dir, "load.lock.*.reserve"))
	if err != nil {
		t.Fatal(err)
	}
	admitted, err = filepath.Glob(filepath.Join(dir, "load.lock.*.admitted"))
	if err != nil {
		t.Fatal(err)
	}
	return reserves, admitted
}

// settle is the reserve cap of these runs: a reserve not held ends at it.
const settle = 50 * time.Millisecond

func (m *heavyMachine) runner(stderr io.Writer) *Runner {
	return &Runner{
		Root: m.cache, Stderr: stderr, noRepoName: true, ExecCores: 2,
		Load: func() (userconfig.MachineLoad, error) {
			return userconfig.MachineLoad{Settle: settle, Poll: 10 * time.Millisecond}, nil
		},
	}
}

// TestHeavyTaskWaitsForLateScopeEntry: systemd moves a heavy task into its
// scope long after its admission and past the reserve cap; the real reserve
// of the admission stays whole until then, and the task goes on in the
// scope.
func TestHeavyTaskWaitsForLateScopeEntry(t *testing.T) {
	m := newHeavyMachine(t, lateStart)
	type seen struct {
		reserves, admitted []string
		record             string
	}
	atMove := make(chan seen, 1)
	// systemd runs the start job of the scope well after it accepted it.
	late := time.AfterFunc(8*settle, func() {
		var s seen
		s.reserves, s.admitted = m.records(t)
		for _, file := range s.admitted {
			if b, err := os.ReadFile(file); err == nil {
				s.record += string(b)
			}
		}
		atMove <- s
		m.write(t, "self/cgroup", "0::"+m.moved+"\n")
	})
	defer late.Stop()
	var stderr bytes.Buffer
	r := m.runner(&stderr)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	leave, err := r.enterHeavy(ctx, ExecTask, "", "")
	if err != nil {
		t.Fatalf("enterHeavy: %v; want the task to go on once in its scope", err)
	}
	if !strings.Contains(stderr.String(), "moved from work.scope to graft-heavy-") || !r.heavyScopeOwned {
		t.Fatalf("stderr %q, owned %v; want the move", stderr.String(), r.heavyScopeOwned)
	}
	s := <-atMove
	if len(s.reserves) != 1 || len(s.admitted) == 0 {
		t.Fatalf("records when systemd moved the task: reserves %q, admitted %q; want the reserve whole", s.reserves, s.admitted)
	}
	if !strings.Contains(s.record, `"waiting":true`) {
		t.Fatalf("admitted record while waiting %q; want it waiting", s.record)
	}
	if err := leave(); err != nil {
		t.Fatal(err)
	}
	if reserves, admitted := m.records(t); len(reserves)+len(admitted) != 0 {
		t.Fatalf("records after the task: %q %q; want none", reserves, admitted)
	}
}

// TestHeavyTaskRunsOutsideScopeSystemdRefuses: systemd refuses the heavy
// scope and has no unit of it; the task runs on where it is, says so, and
// keeps its admission until it ends.
func TestHeavyTaskRunsOutsideScopeSystemdRefuses(t *testing.T) {
	m := newHeavyMachine(t, scopeRefused)
	var stderr bytes.Buffer
	r := m.runner(&stderr)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	leave, err := r.enterHeavy(ctx, ExecTask, "", "")
	if err != nil {
		t.Fatalf("enterHeavy: %v; want the task to run outside the scope", err)
	}
	if !strings.Contains(stderr.String(), "not moved into heavy scope") || !strings.Contains(stderr.String(), "synthetic scope refusal") || r.heavyScopeOwned {
		t.Fatalf("stderr %q, owned %v; want the refusal said and no scope", stderr.String(), r.heavyScopeOwned)
	}
	if _, admitted := m.records(t); len(admitted) == 0 {
		t.Fatal("no admitted record while the task runs; want its admission kept")
	}
	if err := leave(); err != nil {
		t.Fatal(err)
	}
	if reserves, admitted := m.records(t); len(reserves)+len(admitted) != 0 {
		t.Fatalf("records after the task: %q %q; want none", reserves, admitted)
	}
}

func TestHeavyAdmissionNoticeWithInheritedAdmission(t *testing.T) {
	m := newHeavyMachine(t, scopeRefused)
	t.Setenv(AdmittedEnv, "1")
	var stderr bytes.Buffer
	r := m.runner(&stderr)
	leave, err := r.enterHeavy(context.Background(), "nested", "", "")
	if err != nil {
		t.Fatalf("enterHeavy: %v", err)
	}
	if got := stderr.String(); !strings.Contains(got, "graft: nested: heavy, admitted after 0.000s\n") {
		t.Fatalf("inherited admission notice %q; want zero-duration notice", got)
	}
	if err := leave(); err != nil {
		t.Fatal(err)
	}
}

// TestHeavyAdmissionNoticeInsideHeavyTask: a heavy task started by another
// heavy task of the same graft prints its own admitted line.
func TestHeavyAdmissionNoticeInsideHeavyTask(t *testing.T) {
	m := newHeavyMachine(t, scopeRefused)
	var stderr bytes.Buffer
	r := m.runner(&stderr)
	r.heavy = 1
	leave, err := r.enterHeavy(context.Background(), "inner", "", "")
	if err != nil {
		t.Fatalf("enterHeavy: %v", err)
	}
	if got := stderr.String(); !strings.Contains(got, "graft: inner: heavy, admitted after 0.000s\n") {
		t.Fatalf("nested heavy notice %q; want zero-duration notice", got)
	}
	if err := leave(); err != nil {
		t.Fatal(err)
	}
}

// TestHeavyTaskPanicInPlacementGivesAdmissionUp: a panic while the task is
// placed, recovered above, leaves no held reserve or admission behind.
func TestHeavyTaskPanicInPlacementGivesAdmissionUp(t *testing.T) {
	m := newHeavyMachine(t, lateStart)
	configureHeavy = func(context.Context, int, string, iosched.Request) (iosched.Placement, error) {
		panic("synthetic placement panic")
	}
	var stderr bytes.Buffer
	r := m.runner(&stderr)
	func() {
		defer func() {
			if p := recover(); p == nil {
				t.Error("enterHeavy returned; want the placement's panic")
			}
		}()
		_, _ = r.enterHeavy(context.Background(), ExecTask, "", "")
	}()
	if reserves, admitted := m.records(t); len(reserves)+len(admitted) != 0 {
		t.Fatalf("records after the panic: %q %q; want the admission given up", reserves, admitted)
	}
}

// panicOnResume is a log that panics at the line of a reserve whose record
// could not be written again as it started, the queue's folder writable again.
type panicOnResume struct{ dir string }

func (w panicOnResume) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "stays marked waiting") {
		if err := os.Chmod(w.dir, 0o700); err != nil {
			return 0, fmt.Errorf("make the queue's folder writable: %w", err)
		}
		panic("synthetic reserve start panic")
	}
	return len(p), nil
}

// TestHeavyTaskPanicInReserveStartGivesAdmissionUp: the work is placed, and
// the start of its real reserve panics; recovered above, no reserve or
// admission is left behind.
func TestHeavyTaskPanicInReserveStartGivesAdmissionUp(t *testing.T) {
	m := newHeavyMachine(t, lateStart)
	dir := filepath.Join(m.cache, "graft")
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Error(err)
		}
	})
	configureHeavy = func(context.Context, int, string, iosched.Request) (iosched.Placement, error) {
		// The record of the started reserve cannot be written from here on.
		return iosched.Placement{}, os.Chmod(dir, 0o500)
	}
	r := m.runner(panicOnResume{dir: dir})
	var caught any
	func() {
		defer func() { caught = recover() }()
		_, _ = r.enterHeavy(context.Background(), ExecTask, "", "")
	}()
	if caught != "synthetic reserve start panic" {
		t.Fatalf("recovered %v; want the reserve start's panic", caught)
	}
	if reserves, admitted := m.records(t); len(reserves)+len(admitted) != 0 {
		t.Fatalf("records after the panic: %q %q; want the admission given up", reserves, admitted)
	}
}

type panicOnAdmissionNotice struct{ bytes.Buffer }

func (w *panicOnAdmissionNotice) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "heavy, admitted after") {
		panic("synthetic admission notice panic")
	}
	return w.Buffer.Write(p)
}

// The admission is owned as soon as admit returns, including while the
// admission notice is written to stderr.
func TestHeavyTaskPanicAfterAdmissionGivesAdmissionUp(t *testing.T) {
	m := newHeavyMachine(t, scopeRefused)
	r := m.runner(&panicOnAdmissionNotice{})
	var caught any
	func() {
		defer func() { caught = recover() }()
		_, _ = r.enterHeavy(context.Background(), ExecTask, "", "")
	}()
	if caught != "synthetic admission notice panic" {
		t.Fatalf("recovered %v; want the admission notice panic", caught)
	}
	if reserves, admitted := m.records(t); len(reserves)+len(admitted) != 0 {
		t.Fatalf("records after the panic: %q %q; want the admission given up", reserves, admitted)
	}
}

// A step refused admission keeps the reserve record of an earlier heavy step
// in the same frame: it took nothing that could be given up.
func TestHeavyTaskRefusedAdmissionKeepsFrameReserve(t *testing.T) {
	m := newHeavyMachine(t, lateStart)
	r := m.runner(io.Discard)
	earlier := &frame{task: ExecTask, reserveCores: 2, releaseAdmission: func() error { return nil }}
	r.frames = append(r.frames, earlier)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.enterHeavy(ctx, ExecTask, "", ""); err == nil {
		t.Fatal("entered with a cancelled context; want the admission refused")
	}
	if earlier.releaseAdmission == nil {
		t.Fatal("the earlier step's reserve record is gone")
	}
}

// TestHeavyExecRunsToItsEnd: graft exec --heavy whose scope systemd starts
// late, past the reserve cap, fails or refuses, still runs its command to the
// end, stops no unit and leaves no record behind.
func TestHeavyExecRunsToItsEnd(t *testing.T) {
	const moved = "moved from work.scope to graft-heavy-"
	for name, tt := range map[string]struct {
		systemd fakeSystemd
		want    string
	}{
		"queued job":    {lateStart, moved},
		"activating":    {activating, moved},
		"failed":        {startFailed, "ActiveState=failed"},
		"scope refused": {scopeRefused, "synthetic scope refusal"},
		"slice refused": {sliceRefused, "synthetic slice refusal"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newHeavyMachine(t, tt.systemd)
			enters := tt.want == moved
			atMove := make(chan []string, 1)
			if enters {
				late := time.AfterFunc(8*settle, func() {
					reserves, _ := m.records(t)
					atMove <- reserves
					m.write(t, "self/cgroup", "0::"+m.moved+"\n")
				})
				defer late.Stop()
			}
			var stderr bytes.Buffer
			r := m.runner(&stderr)
			dir := t.TempDir()
			done := filepath.Join(dir, "done")
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			if err := r.Exec(ctx, dir, []string{"sh", "-c", `cat "` + m.procRoot + `/self/cgroup" > "` + done + `"`}, true, false); err != nil {
				t.Fatalf("Exec: %v\n%s", err, stderr.String())
			}
			ranIn, err := os.ReadFile(done)
			if err != nil {
				t.Fatalf("the command did not run: %v\n%s", err, stderr.String())
			}
			if enters {
				if reserves := <-atMove; len(reserves) != 1 {
					t.Fatalf("reserves when systemd moved the task: %q; want the reserve whole", reserves)
				}
				if string(ranIn) != "0::"+m.moved+"\n" {
					t.Fatalf("the command ran in %q; want it after the move to %q", ranIn, m.moved)
				}
			}
			if !strings.Contains(stderr.String(), tt.want) {
				t.Fatalf("stderr %q; want %q", stderr.String(), tt.want)
			}
			calls, err := os.ReadFile(filepath.Join(os.Getenv("FAKE_DIR"), "calls"))
			if err != nil {
				t.Fatal(err)
			}
			for _, verb := range []string{"stop", "kill", "StopUnit", "KillUnit", "AbandonScope"} {
				if strings.Contains(string(calls), verb) {
					t.Fatalf("calls %q; want no %s", calls, verb)
				}
			}
			if reserves, admitted := m.records(t); len(reserves)+len(admitted) != 0 {
				t.Fatalf("records after the task: %q %q; want none", reserves, admitted)
			}
		})
	}
}

func TestHeavyExecLateScopeWithCPUCompletes(t *testing.T) {
	m := newHeavyMachine(t, lateStart)
	atMove := make(chan []string, 1)
	late := time.AfterFunc(8*settle, func() {
		reserves, _ := m.records(t)
		atMove <- reserves
		m.write(t, "self/cgroup", "0::"+m.moved+"\n")
	})
	defer late.Stop()
	var stderr bytes.Buffer
	r := m.runner(&stderr)
	dir := t.TempDir()
	done, cpu := filepath.Join(dir, "done"), filepath.Join(dir, "cpu")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := []string{"/usr/bin/time", "-f", "%U", "-o", cpu, "sh", "-c", `i=0; while [ "$i" -lt 1000000 ]; do i=$((i + 1)); done; cat "` + m.procRoot + `/self/cgroup" > "` + done + `"`}
	if err := r.Exec(ctx, dir, cmd, true, false); err != nil {
		t.Fatalf("Exec: %v\n%s", err, stderr.String())
	}
	reserves := <-atMove
	if len(reserves) != 1 {
		t.Fatalf("reserves when systemd moved the task: %q; want the reserve whole", reserves)
	}
	if got, err := os.ReadFile(done); err != nil || string(got) != "0::"+m.moved+"\n" {
		t.Fatalf("command completion marker = %q, %v; want completion in the heavy scope", got, err)
	}
	cpuText, err := os.ReadFile(cpu)
	if err != nil {
		t.Fatalf("reading command CPU time: %v", err)
	}
	cpuSeconds, err := strconv.ParseFloat(strings.TrimSpace(string(cpuText)), 64)
	if err != nil || cpuSeconds <= 0 {
		t.Fatalf("command CPU time = %q, %v; want nonzero CPU", cpuText, err)
	}
	if reserves, admitted := m.records(t); len(reserves)+len(admitted) != 0 {
		t.Fatalf("records after the task: %q %q; want none", reserves, admitted)
	}
}
