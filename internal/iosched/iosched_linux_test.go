//go:build linux

package iosched

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestHalfMode(t *testing.T) {
	oldPath, oldRead, oldNow, oldThreads := halfPath, halfRead, halfNow, halfThreads
	t.Cleanup(func() { halfPath, halfRead, halfNow, halfThreads = oldPath, oldRead, oldNow, oldThreads })
	until := time.Date(2026, 11, 14, 10, 30, 0, 0, time.UTC)
	halfPath = func() (string, error) { return "half-state", nil }
	halfRead = func(string) (time.Time, error) { return until, nil }
	halfNow = func() time.Time { return until.Add(-time.Minute) }
	config := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", config)
	limits := filepath.Join(config, "akit", "pressure.yaml")
	if err := os.MkdirAll(filepath.Dir(limits), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, limits string
		threads      int
		quota        int64
		procs        int
	}{
		{"no limits file", "", 7, 3_500_000, 4},
		{"no runnable key", "max_io_full: 20\n", 22, 11_000_000, 11},
		{"half the user's limit, not half the threads", "runnable: 12\n", 22, 6_000_000, 6},
		{"half-mode ceiling is machine threads", "runnable: 100\n", 22, 22_000_000, 22},
		{"a fraction of the user's limit", "runnable: 5\n", 22, 2_500_000, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.limits != "" {
				if err := os.WriteFile(limits, []byte(tc.limits), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			halfThreads = func() (int, error) { return tc.threads, nil }
			quota, procs, gotUntil, err := HalfMode()
			if err != nil || quota != tc.quota || procs != tc.procs || !gotUntil.Equal(until) {
				t.Fatalf("HalfMode = %d, %d, %s, %v; want %d, %d, %s", quota, procs, gotUntil, err, tc.quota, tc.procs, until)
			}
		})
	}
	if err := os.WriteFile(limits, []byte("runnable: many\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if quota, procs, _, err := HalfMode(); err == nil || quota != 0 || procs != 0 {
		t.Errorf("HalfMode with unreadable limits = %d, %d, %v; want an error and no ceiling", quota, procs, err)
	}
	halfNow = func() time.Time { return until }
	if quota, procs, gotUntil, err := HalfMode(); err != nil || quota != 0 || procs != 0 || !gotUntil.IsZero() {
		t.Errorf("expired HalfMode = %d, %d, %s, %v; want no mode", quota, procs, gotUntil, err)
	}
}

func TestMemoryPeak(t *testing.T) {
	root := t.TempDir()
	write := func(name, data string) {
		t.Helper()
		file := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("self/cgroup", "0::/user.slice/graft-heavy-7.scope\n")
	write("cgroup/user.slice/graft-heavy-7.scope/memory.peak", "629145600\n")
	got, err := MemoryPeakMB(root)
	if err != nil || got != 600 {
		t.Fatalf("MemoryPeakMB = %g, %v; want 600 MiB", got, err)
	}
	if err := os.Remove(filepath.Join(root, "cgroup/user.slice/graft-heavy-7.scope/memory.peak")); err != nil {
		t.Fatal(err)
	}
	if _, err := MemoryPeakMB(root); err == nil {
		t.Fatal("MemoryPeakMB succeeded without memory.peak")
	}
}

func TestPIDsEventsAndPeak(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "cgroup/user.slice/graft-heavy-7.scope")
	if err := os.MkdirAll(filepath.Join(root, "self"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "self/cgroup"), []byte("0::/user.slice/graft-heavy-7.scope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "pids.events"), []byte("max 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "pids.peak"), []byte("117\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	events, err := PIDsEvents(root)
	if err != nil || events["max"] != 3 {
		t.Fatalf("PIDsEvents = %v, %v", events, err)
	}
	peak, err := PIDsPeak(root)
	if err != nil || peak != 117 {
		t.Fatalf("PIDsPeak = %d, %v", peak, err)
	}
}

func TestDecide(t *testing.T) {
	const scope = "/user.slice/user-1000.slice/user@1000.service/agents.slice/console.scope"
	const session = "/user.slice/user-1000.slice/user@1000.service/agents.slice/agent-probe-77-r2.scope"
	tests := []struct {
		name, cgroup string
		limits       map[string]string
		sole         bool
		wantSlice    string
		wantSource   string
		wantLimited  string
	}{
		{name: "outside user manager", cgroup: "/system.slice/console.scope"},
		{name: "service", cgroup: "/user.slice/user@1000.service/agents.slice/agent.service"},
		{name: "already in graft slice", cgroup: "/user.slice/user@1000.service/agents-graft.slice/graft-heavy-1.scope"},
		{name: "memory max limit", cgroup: scope, limits: map[string]string{"memory.max": "1G"}, wantLimited: "memory.max"},
		{name: "memory high limit", cgroup: scope, limits: map[string]string{"memory.high": "2G"}, wantLimited: "memory.high"},
		{name: "cpu limit", cgroup: scope, limits: map[string]string{"cpu.max": "100000 100000"}, wantLimited: "cpu.max"},
		{name: "unlimited scope", cgroup: scope, limits: map[string]string{"memory.max": "max", "memory.high": "max", "cpu.max": "max 100000"}, wantSlice: "agents-graft.slice", wantSource: "console.scope"},
		{name: "cpu.max file absent", cgroup: scope, limits: map[string]string{"memory.max": "max", "memory.high": "max"}, wantSlice: "agents-graft.slice", wantSource: "console.scope"},
		{name: "alone in its scope", cgroup: scope, limits: map[string]string{}, sole: true},
		{name: "nested slice", cgroup: "/user.slice/user@1000.service/agents-x.slice/console.scope", limits: map[string]string{}, wantSlice: "agents-x-graft.slice", wantSource: "console.scope"},
		{name: "agent session with memory ceiling", cgroup: session, limits: map[string]string{"memory.max": "2G", "memory.high": "1800M"}, wantSlice: "agents-graft.slice", wantSource: "agent-probe-77-r2.scope"},
		{name: "agent session with cpu limit", cgroup: session, limits: map[string]string{"memory.max": "2G", "cpu.max": "100000 100000"}, wantLimited: "cpu.max"},
		{name: "agent-named scope outside agents.slice", cgroup: "/user.slice/user@1000.service/app.slice/agent-probe-77.scope", limits: map[string]string{"memory.max": "2G"}, wantLimited: "memory.max"},
		{name: "other scope in agents.slice", cgroup: "/user.slice/user@1000.service/agents.slice/probe-77.scope", limits: map[string]string{"memory.max": "2G"}, wantLimited: "memory.max"},
		{name: "agent-named scope without a pid", cgroup: "/user.slice/user@1000.service/agents.slice/agent-foreign.scope", limits: map[string]string{"memory.max": "2G"}, wantLimited: "memory.max"},
		{name: "agent session with swap ceiling only", cgroup: session, limits: map[string]string{"memory.swap.max": "1G"}, wantSlice: "agents-graft.slice", wantSource: "agent-probe-77-r2.scope"},
		{name: "swap ceiling only", cgroup: scope, limits: map[string]string{"memory.max": "max", "memory.swap.max": "0"}, wantSlice: "agents-graft.slice", wantSource: "console.scope"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, move := decide(tt.cgroup, tt.limits, tt.sole, 42, 7)
			if tt.wantSlice == "" && move {
				t.Fatalf("unexpected move: %+v", got)
			}
			if tt.wantSlice != "" && (!move || got.slice != tt.wantSlice || got.source != tt.wantSource || got.scope != "graft-heavy-42.scope") {
				t.Fatalf("decide() = %+v, move %v", got, move)
			}
			if got.limited != tt.wantLimited {
				t.Fatalf("limited = %q, want %q", got.limited, tt.wantLimited)
			}
			if move {
				want := []string{"10", "PIDs", "au", "1", "42", "Slice", "s", tt.wantSlice,
					"PartOf", "as", "1", tt.wantSource, "After", "as", "1", tt.wantSource,
					"CollectMode", "s", "inactive-or-failed", "IOAccounting", "b", "true",
					"MemoryMax", "t", "7", "MemorySwapMax", "t", "0", "OOMPolicy", "s", "continue", "TasksMax", "t", "4096", "0"}
				if properties := scopeProperties(got, 42); !reflect.DeepEqual(properties, want) {
					t.Fatalf("scope properties = %q, want %q", properties, want)
				}
			}
		})
	}
	if got, want := sliceProperties(2), []string{"2", "IOWeight", "t", "10", "MemoryMax", "t", "2", "0"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("slice properties = %q, want %q", got, want)
	}
	if got := sliceCeiling(100); got != 50 {
		t.Errorf("slice ceiling = %d, want 50%% of RAM", got)
	}

}

func TestDecideSession(t *testing.T) {
	uid := os.Getuid()
	cg := "/user.slice/user-" + strconv.Itoa(uid) + ".slice/session-7.scope"
	move, ok := decideSession(cg, map[string]string{}, 42, 7, uid)
	if !ok || move.slice != "app-graft.slice" || move.source != "session-7.scope" || move.scope != "graft-heavy-42.scope" || move.linkSource {
		t.Fatalf("session plan = %+v, move %v", move, ok)
	}
	want := []string{"8", "PIDs", "au", "1", "42", "Slice", "s", "app-graft.slice", "CollectMode", "s", "inactive-or-failed", "IOAccounting", "b", "true",
		"MemoryMax", "t", "7", "MemorySwapMax", "t", "0", "OOMPolicy", "s", "continue", "TasksMax", "t", "4096", "0"}
	if got := scopeProperties(move, 42); !reflect.DeepEqual(got, want) {
		t.Fatalf("session scope properties = %q, want %q", got, want)
	}
	if got, ok := decideSession(cg, map[string]string{}, 42, 7, uid+1); ok || got.scope != "" {
		t.Errorf("foreign session scope planned: %+v, %v", got, ok)
	}
	if got, ok := decideSession(cg, map[string]string{"memory.max": "1G"}, 42, 7, uid); ok || got.limited != "memory.max" {
		t.Errorf("limited session scope = %+v, %v", got, ok)
	}
	if got := noUserManager(uid, false, false, "34% of RAM, the default"); !strings.Contains(got.Message, "no memory ceiling: no user manager runs") || !strings.Contains(got.Message, "uid "+strconv.Itoa(uid)) || strings.Contains(got.Message, "not applied") {
		t.Errorf("missing manager message = %q", got.Message)
	}
	if got := noUserManager(uid, false, true, "--memory-max 1G"); !strings.Contains(got.Message, "--memory-max 1G not applied") {
		t.Errorf("an asked ceiling is not named as not applied: %q", got.Message)
	}
	if got := noUserManager(uid, true, false, "34% of RAM, the default"); got.Message != "" {
		t.Errorf("a parent's memory.max holds the work, yet: %q", got.Message)
	}
	if got := noUserManager(uid, true, true, "--memory-max 1G"); strings.Contains(got.Message, "no memory ceiling") || !strings.Contains(got.Message, "--memory-max 1G not applied") {
		t.Errorf("a parent's memory.max with an asked ceiling: %q", got.Message)
	}
	root := t.TempDir()
	if running, err := hasUserManager(root, uid); err != nil || running {
		t.Fatalf("missing user manager cgroup detected: %v, %v", running, err)
	}
	manager := path.Join(root, "cgroup", "user.slice", "user-"+strconv.Itoa(uid)+".slice", "user@"+strconv.Itoa(uid)+".service")
	if err := os.MkdirAll(manager, 0o755); err != nil {
		t.Fatal(err)
	}
	if running, err := hasUserManager(root, uid); err != nil || !running {
		t.Fatalf("existing user manager cgroup not detected: %v, %v", running, err)
	}
}

func TestEnterSystemd(t *testing.T) {
	if testing.Short() {
		t.Skip("live systemd test is disabled in short mode")
	}
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Skipf("cannot inspect current cgroup: %v", err)
	}
	var cg string
	for line := range strings.SplitSeq(string(b), "\n") {
		fields := strings.SplitN(line, ":", 3)
		if len(fields) == 3 && fields[0] == "0" && fields[1] == "" {
			cg = fields[2]
		}
	}
	if _, ok := decide(cg, nil, false, os.Getpid(), 1); !ok {
		t.Skip("test process is not in a scope under a user manager")
	}
	base := path.Join("/sys/fs/cgroup", cg)
	limits, err := readLimits(base)
	if err != nil {
		t.Fatal(err)
	}
	procs, err := os.ReadFile(path.Join(base, "cgroup.procs"))
	if err != nil {
		t.Fatalf("cannot read the processes of the scope: %v", err)
	}
	if _, ok := decide(cg, limits, soleProcess(string(procs), os.Getpid()), os.Getpid(), 1); !ok {
		t.Skip("test process is alone in its scope or the scope has a limit")
	}
	place, err := Configure(context.Background(), os.Getpid(), "", Request{Value: "1G", Source: "memory_max of task test"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(place.Message, "moved from") || place.Ceiling != 1<<30 {
		t.Fatalf("placement %+v, want a move under 1 GiB", place)
	}
	b, err = os.ReadFile("/proc/self/cgroup")
	if err != nil || !strings.Contains(string(b), "-graft.slice/graft-heavy-") {
		t.Fatalf("cgroup after the move %q, %v", b, err)
	}
	moved := path.Join("/sys/fs/cgroup", unifiedCgroup(string(b)))
	for file, want := range map[string]string{"memory.max": "1073741824", "memory.swap.max": "0"} {
		if got, err := os.ReadFile(path.Join(moved, file)); err != nil || strings.TrimSpace(string(got)) != want {
			t.Errorf("%s = %q, %v; want %s", file, got, err, want)
		}
	}
	// A later heavy task of the process asking for more raises the ceiling.
	if place, err = Configure(context.Background(), os.Getpid(), "", Request{Value: "2G", Source: "memory_max of task more"}); err != nil || place.Ceiling != 2<<30 {
		t.Fatalf("raise: %+v, %v", place, err)
	}
	if got, err := os.ReadFile(path.Join(moved, "memory.max")); err != nil || strings.TrimSpace(string(got)) != "2147483648" {
		t.Errorf("memory.max after the raise = %q, %v", got, err)
	}
}

// TestReadUnit: the wait asks the manager what it holds of the unit, here one
// it does not know.
func TestReadUnit(t *testing.T) {
	if testing.Short() {
		t.Skip("talks to the user systemd manager")
	}
	if _, err := os.Stat(fmt.Sprintf("/run/user/%d/systemd/private", os.Getuid())); err != nil {
		t.Skipf("no user systemd manager: %v", err)
	}
	u, err := readUnit(context.Background(), "graft-no-such-unit.scope")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(u.text, "LoadState=not-found") || u.pending() {
		t.Fatalf("readUnit = %+v, want LoadState=not-found and nothing pending", u)
	}
}

// TestReadUnitBounded: a manager that does not answer does not hold one look
// at the unit past the bound; the wait goes on after it.
func TestReadUnitBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out the bound of a look at a unit")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\nexec sleep 60\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	start := time.Now()
	_, err := readUnit(context.Background(), "any.scope")
	if took := time.Since(start); took > 2*stateWait {
		t.Fatalf("readUnit took %s, bound %s", took, stateWait)
	}
	if err == nil {
		t.Fatal("readUnit of a silent manager succeeded")
	}
}

func TestLateNote(t *testing.T) {
	if got := lateNote(slowEnter - time.Millisecond); got != "" {
		t.Errorf("in time: %q, want none", got)
	}
	if got := lateNote(6600 * time.Millisecond); !strings.Contains(got, "took 6.6s") {
		t.Errorf("late: %q, want the wait", got)
	}
}

// TestHolds: graft raises a scope it holds, sets a ceiling on a user scope it
// is alone in without limits, and leaves the rest to placement.
func TestHolds(t *testing.T) {
	const user = "/user.slice/user-1000.slice/user@1000.service/"
	for _, c := range []struct {
		name, cgroup, owned string
		limits              map[string]string
		sole                bool
		want                held
	}{
		{name: "heavy scope", cgroup: user + "agents-graft.slice/graft-heavy-7.scope", limits: map[string]string{"memory.max": "1073741824"}, want: heavyHeld},
		{name: "own sole scope with ceiling", cgroup: user + "app.slice/run-1.scope", owned: "run-1.scope", limits: map[string]string{"memory.max": "1073741824"}, sole: true, want: heavyHeld},
		{name: "alone without limits", cgroup: user + "app.slice/run-1.scope", limits: map[string]string{"memory.max": "max"}, sole: true, want: soleScope},
		{name: "alone with caller's limit", cgroup: user + "app.slice/run-1.scope", limits: map[string]string{"memory.max": "3221225472"}, sole: true, want: notHeld},
		{name: "alone with cpu limit", cgroup: user + "app.slice/run-1.scope", limits: map[string]string{"cpu.max": "100000 100000"}, sole: true, want: notHeld},
		{name: "alone in a session scope", cgroup: "/user.slice/user-1000.slice/session-3.scope", sole: true, want: notHeld},
		{name: "alone in a service", cgroup: user + "app.slice/worker-1.service", sole: true, want: notHeld},
		{name: "shared scope", cgroup: user + "agents.slice/agent-1.scope", want: notHeld},
		{name: "scope named like heavy outside the graft slice", cgroup: user + "agents.slice/graft-heavy-7.scope", want: notHeld},
		{name: "a parent graft's sole scope", cgroup: user + "app.slice/run-1.scope", owned: "run-1.scope", limits: map[string]string{"memory.max": "314572800"}, want: heavyHeld},
		{name: "a parent graft's scope, another one here", cgroup: user + "app.slice/run-2.scope", owned: "run-1.scope", limits: map[string]string{"memory.max": "314572800"}, want: notHeld},
	} {
		if got := holds(c.cgroup, c.limits, c.sole, "", c.owned); got != c.want {
			t.Errorf("%s: holds = %d, want %d", c.name, got, c.want)
		}
	}
}

// TestRaise: the ceiling of a held scope goes up to a larger request, never
// down, and a scope without one gets it.
func TestRaise(t *testing.T) {
	var set []int64
	setCeiling = func(_ context.Context, _ string, ceiling int64) error { set = append(set, ceiling); return nil }
	t.Cleanup(func() { setCeiling = setScope })
	const cg = "/user.slice/user-1000.slice/user@1000.service/agents-graft.slice/graft-heavy-7.scope"
	for _, c := range []struct {
		current  string
		ceiling  int64
		explicit bool
		want     int64
		set      bool
	}{
		{"4294967296", 8 << 30, true, 8 << 30, true},
		{"8589934592", 4 << 30, true, 8 << 30, false},
		{"max", 4 << 30, true, 4 << 30, true},
		// The default leaves a lower ceiling a parent asked for, and sets
		// one where there is none.
		{"1073741824", 40 << 30, false, 1 << 30, false},
		{"max", 40 << 30, false, 40 << 30, true},
	} {
		set = nil
		p, err := raise(context.Background(), cg, map[string]string{"memory.max": c.current}, c.ceiling, "memory_max of task t 8G", 100<<30, c.explicit)
		if err != nil || p.Ceiling != c.want || (len(set) > 0) != c.set || p.Slice != "agents-graft.slice" || p.SliceMax != 50<<30 {
			t.Errorf("raise from %s to %d: %+v, %v, set %v", c.current, c.ceiling, p, err, set)
		}
	}
	if _, err := raise(context.Background(), cg, map[string]string{"memory.max": "lots"}, 1, "", 100, true); err == nil {
		t.Error("raise accepted an unreadable memory.max")
	}
}

// TestCeilingOf: the default is a share of RAM; a request is resolved and
// cited with its source.
func TestCeilingOf(t *testing.T) {
	if got, source, err := ceilingOf(Request{}, 100<<30); err != nil || got != DefaultPercent<<30 || !strings.Contains(source, "default") {
		t.Errorf("default = %d, %q, %v", got, source, err)
	}
	if got, source, err := ceilingOf(Request{Value: "12G", Source: "--memory-max"}, 100<<30); err != nil || got != 12<<30 || source != "--memory-max 12G" {
		t.Errorf("12G = %d, %q, %v", got, source, err)
	}
	if _, _, err := ceilingOf(Request{Value: "12GB", Source: "--memory-max"}, 100<<30); err == nil {
		t.Error("12GB accepted")
	}
	// The graft exec that started this graft asked for more or less: the
	// larger holds, with its source.
	outer := Request{Value: "300M", Source: "--memory-max", Outer: "1G", OuterSource: "outer"}
	if got, source, err := ceilingOf(outer, 100<<30); err != nil || got != 1<<30 || source != "outer 1G" {
		t.Errorf("300M inside 1G = %d, %q, %v", got, source, err)
	}
	outer.Value, outer.Outer = "1G", "300M"
	if got, source, err := ceilingOf(outer, 100<<30); err != nil || got != 1<<30 || source != "--memory-max 1G" {
		t.Errorf("1G inside 300M = %d, %q, %v", got, source, err)
	}
	if got, _, err := ceilingOf(Request{Outer: "45%", OuterSource: "outer"}, 100<<30); err != nil || got != 45<<30 {
		t.Errorf("45%% outer, none here = %d, %v", got, err)
	}
	if _, _, err := ceilingOf(Request{Outer: "x", OuterSource: "outer"}, 100<<30); err == nil {
		t.Error("bad outer accepted")
	}
}

func TestMemoryHighPropertiesAndValidation(t *testing.T) {
	req := Request{High: "2G", HighSource: "memory_high of task scan"}
	got, source, err := highOf(req, 8<<30)
	if err != nil || got != 2<<30 || source != "memory_high of task scan 2G" {
		t.Fatalf("highOf = %d, %q, %v", got, source, err)
	}
	p := plan{source: "console.scope", slice: "agents-graft.slice", scope: "graft-heavy-42.scope", ceiling: 7, memoryHigh: 2 << 30, linkSource: true}
	properties := scopeProperties(p, 42)
	if properties[0] != "11" || !strings.Contains(strings.Join(properties, " "), "MemoryHigh t 2147483648") {
		t.Fatalf("scope properties = %q", properties)
	}
	if _, _, err := highOf(Request{High: "9G", HighSource: "--memory-high"}, 8<<30); err != nil {
		t.Fatal(err)
	}
	if err := validateHigh(9<<30, 8<<30, "--memory-high 9G", "34% of RAM, the default"); err == nil || !strings.Contains(err.Error(), "9.0 GiB") || !strings.Contains(err.Error(), "8.0 GiB") {
		t.Errorf("high above ceiling error = %v", err)
	}
}

// TestEnterStandInMachine: a test's stand-in /proc without a cgroup file has
// no user manager, so nothing moves and nothing fails.
func TestEnterStandInMachine(t *testing.T) {
	place, err := Configure(context.Background(), os.Getpid(), t.TempDir(), Request{})
	if err != nil || place != (Placement{}) {
		t.Fatalf("Configure = %+v, %v; want nothing", place, err)
	}
}

func TestMemoryHighNotAppliedWithoutScope(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "meminfo"), []byte("MemTotal: 8388608 kB\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	place, err := Configure(context.Background(), os.Getpid(), root, Request{High: "2G", HighSource: "--memory-high"})
	if err != nil || !strings.Contains(place.HighMessage, "memory high 2.0 GiB not applied") {
		t.Fatalf("Configure = %+v, %v", place, err)
	}
}

// TestEnterWithoutHierarchy: a process whose cgroup file names a scope, in
// a sandbox that mounts no cgroup hierarchy (worker pc's bwrap), is not
// moved and does not fail; a hierarchy that is mounted but lacks the scope
// still fails, and memory high says it is not applied.
func TestEnterWithoutHierarchy(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "self"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "self", "cgroup"), []byte("0::/user.slice/user-1000.slice/session-1.scope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "meminfo"), []byte("MemTotal: 8388608 kB\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	place, err := Configure(context.Background(), os.Getpid(), root, Request{})
	if err != nil || place != (Placement{}) {
		t.Fatalf("Configure = %+v, %v; want nothing", place, err)
	}
	place, err = Configure(context.Background(), os.Getpid(), root, Request{High: "2G", HighSource: "--memory-high"})
	if err != nil || place.HighMessage != "memory high 2.0 GiB not applied: no cgroup hierarchy here" {
		t.Fatalf("Configure with high = %+v, %v", place, err)
	}
	if err := os.MkdirAll(filepath.Join(root, "cgroup"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "cgroup", "cgroup.controllers"), []byte("cpu memory\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Configure(context.Background(), os.Getpid(), root, Request{}); err == nil || !strings.Contains(err.Error(), "read the processes of the scope") {
		t.Fatalf("Configure with the hierarchy but not the scope: %v, want the read error", err)
	}
}

func TestMemoryHighAboveDefaultFailsBeforePlacement(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "self"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "self", "cgroup"), []byte("0::/user.slice/user-1000.slice/session-1.scope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "meminfo"), []byte("MemTotal: 1024000 kB\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Configure(context.Background(), os.Getpid(), root, Request{High: "500M", HighSource: "memory_high of task scan"})
	if err == nil || !strings.Contains(err.Error(), "500 MiB") || !strings.Contains(err.Error(), "340 MiB") {
		t.Fatalf("Configure error = %v, want high above 34%% default", err)
	}
}

// TestSoleProcess: only the process itself in cgroup.procs is alone.
func TestSoleProcess(t *testing.T) {
	for _, c := range []struct {
		procs string
		want  bool
	}{{"42\n", true}, {"", true}, {"7\n42\n", false}, {"42\n43\n", false}} {
		if got := soleProcess(c.procs, 42); got != c.want {
			t.Errorf("soleProcess(%q) = %v, want %v", c.procs, got, c.want)
		}
	}
}

// TestScopePropertiesCount: the count busctl reads first is the number of
// properties that follow, with and without the link to the source scope; a
// wrong count fails StartTransientUnit with too few parameters.
func TestHalfModeQuotaProperty(t *testing.T) {
	until := time.Date(2026, 11, 14, 10, 30, 0, 0, time.UTC)
	if got, want := cpuCeilingNote(3_500_000, until), ", CPU ceiling 3.5 threads: half until 10:30"; got != want {
		t.Errorf("CPU ceiling note = %q, want %q", got, want)
	}
	if got := cpuCeilingNote(0, until); got != "" {
		t.Errorf("no-quota note = %q, want empty", got)
	}
	p := plan{source: "console.scope", slice: "agents-graft.slice", scope: "graft-heavy-42.scope", ceiling: 7, linkSource: true, cpuQuotaUSec: 3_500_000, halfUntil: time.Date(2026, 11, 14, 10, 30, 0, 0, time.UTC)}
	got := scopeProperties(p, 42)
	if !strings.Contains(strings.Join(got, " "), "CPUQuotaPerSecUSec t 3500000") {
		t.Fatalf("scope properties lack half CPU quota: %q", got)
	}
	if got[0] != "11" {
		t.Errorf("property count = %s, want 11", got[0])
	}
}

func TestScopePropertiesCount(t *testing.T) {
	names := map[string]bool{"PIDs": true, "Slice": true, "PartOf": true, "After": true, "CollectMode": true, "IOAccounting": true, "MemoryMax": true, "MemorySwapMax": true, "OOMPolicy": true, "TasksMax": true}
	for _, linked := range []bool{true, false} {
		p := plan{source: "app-x.scope", slice: "app-graft.slice", scope: "graft-heavy-42.scope", ceiling: 7, linkSource: linked}
		properties := scopeProperties(p, 42)
		found := 0
		for _, word := range properties[1:] {
			if names[word] {
				found++
			}
		}
		if properties[0] != strconv.Itoa(found) {
			t.Errorf("linked %v: count %s, %d properties follow: %q", linked, properties[0], found, properties)
		}
	}
}
