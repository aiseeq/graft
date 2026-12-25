package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestBusyGateNestedRemoteTaskWritesCheaperHereToStats(t *testing.T) {
	t.Setenv(HeavyEnv, "")
	r := busyGateRunner(t)
	remote := true
	r.repoName = "repo"
	r.remoteHeavy = &config.RemoteHeavy{Host: "pc"}
	r.Config.Gate = []config.Step{{Task: "smoke"}}
	const one = "go test -json -p {threads} ./one"
	const two = "go test -json -p {threads} ./two"
	const oneFilled = "go test -json -p 1 ./one"
	const twoFilled = "go test -json -p 1 ./two"
	r.Config.Tasks = map[string]*config.Task{
		"smoke": {Run: []config.Step{{Task: "smoke-go"}}},
		"smoke-go": {Remote: &remote, Run: []config.Step{
			{Source: one, Argv: strings.Fields(one)},
			{Source: two, Argv: strings.Fields(two)},
		}},
	}
	goBin := t.TempDir()
	goStub := "#!/bin/sh\nif [ \"$1\" = env ]; then printf '{\"GOFLAGS\":\"\",\"GOROOT\":\"/usr/local/go\"}'; fi\nexit 0\n"
	if err := os.WriteFile(filepath.Join(goBin, "go"), []byte(goStub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", goBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	userConfig := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "graft", "config.yaml")
	if err := os.WriteFile(userConfig, []byte("remote_heavy:\n  host: pc\n  up: [true]\n  run: [true]\n  when: busy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	var history []byte
	for _, source := range []string{oneFilled, twoFilled} {
		for i := range 2 {
			row, err := json.Marshal(stats.Record{Time: now.Add(-time.Duration(i+1) * time.Minute), Kind: stats.KindStep, Task: "smoke-go", Profile: "repo:smoke-go", Step: source, Project: r.Root, Exit: 0, WallS: 2})
			if err != nil {
				t.Fatal(err)
			}
			history = append(append(history, row...), '\n')
		}
	}
	for i := range 2 {
		row, err := json.Marshal(stats.Record{Time: now.Add(-time.Duration(i+1) * time.Minute), Kind: stats.KindStep, Task: stats.GateTask, Profile: "repo:gate", Step: "go test ./...", Project: r.Root, Host: "pc", Exit: 0, WallS: 20})
		if err != nil {
			t.Fatal(err)
		}
		history = append(append(history, row...), '\n')
	}
	if err := os.WriteFile(path, history, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := r.loadGateStepCosts([]gateStep{{step: r.Config.Gate[0], task: &config.Task{}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{oneFilled, twoFilled} {
		if got := loaded.local[gateCostKey("repo:smoke-go", source)]; !got.ok || got.here != 2 {
			t.Fatalf("loaded local price for %q = %+v", source, got)
		}
	}
	if !loaded.hasFee || loaded.fee != 20 {
		t.Fatalf("loaded host fee = %+v, want 20", loaded)
	}
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		return loadgate.Admission{}, func() error { return nil }, nil
	}
	if err := r.Gate(context.Background()); err != nil {
		t.Fatalf("busy gate: %v", err)
	}
	var records []stats.Record
	for _, rec := range readNestedGateStepRecords(t) {
		if rec.Time.After(now) {
			records = append(records, rec)
		}
	}
	if len(records) != 2 {
		t.Fatalf("recorded nested steps = %d, want 2", len(records))
	}
	for _, rec := range records {
		if rec.Here != "cheaper here: 2.0s here, 20.0s on pc" {
			t.Errorf("nested step stats = %+v", rec)
		}
	}
}

func TestBusyGateNestedRemoteStepsRecordHostPlacement(t *testing.T) {
	t.Setenv(HeavyEnv, "")
	remote := true
	r := busyGateRunner(t)
	r.repoName = "repo"
	r.remoteHeavy = &config.RemoteHeavy{Host: "pc"}
	const one = "go test -json -p {threads} ./one"
	const two = "go test -json -p {threads} ./two"
	r.Config.Tasks = map[string]*config.Task{
		"smoke": {Run: []config.Step{{Task: "smoke-go"}}},
		"smoke-go": {Remote: &remote, Run: []config.Step{
			{Source: one, Argv: strings.Fields(one)},
			{Source: two, Argv: strings.Fields(two)},
		}},
	}
	r.gateCosts = &gateStepCosts{local: map[string]gateStepCost{}, host: "pc", hasFee: true, fee: 10, remote: &config.RemoteHeavy{Host: "pc"}}
	for _, source := range []string{one, two} {
		step := config.Step{Source: source, Argv: strings.Fields(source)}
		stepText := r.gateCostStepText(step, r.Config.Tasks["smoke-go"])
		r.gateCosts.local[gateCostKey("repo:smoke-go", stepText)] = gateStepCost{here: 30, ok: true}
		remote, reason, err := r.gateStepPlacement(step, r.Config.Tasks["smoke-go"], "smoke-go", false)
		if err != nil || !remote || reason != "" {
			t.Errorf("nested step %q placement = (%v, %q, %v), want host placement", source, remote, reason, err)
		}
		if got := r.recordedGateCostReason(&frame{task: "smoke-go"}, source, false); got != "" {
			t.Errorf("nested step %q got here reason %q despite host placement", source, got)
		}
		r.frames = []*frame{{task: stats.GateTask}, {task: "smoke"}, {task: "smoke-go", remote: true}}
		r.recordStep(source, stats.Usage{Wall: time.Second}, 0, "")
	}
	records := readNestedGateStepRecords(t)
	if len(records) != 2 {
		t.Fatalf("recorded nested steps = %d, want 2", len(records))
	}
	for _, rec := range records {
		if rec.Host != "pc" || rec.Here != "" {
			t.Errorf("nested step %q stats placement = host %q, here %q; want host decision", rec.Step, rec.Host, rec.Here)
		}
	}
}

func TestBusyGateNestedRemoteStepUsesThreadsAtItsPlacement(t *testing.T) {
	for _, tc := range []struct {
		name       string
		localPrice float64
		want       string
		remote     bool
	}{
		{name: "remote host", localPrice: 30, want: "7", remote: true},
		{name: "here", localPrice: 1, want: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(HeavyEnv, "")
			r := busyGateRunner(t)
			stderr := &bytes.Buffer{}
			r.Stderr = stderr
			r.repoName = "repo"
			remote := true
			capture := filepath.Join(t.TempDir(), "remote-argv")
			r.remoteHeavy = &config.RemoteHeavy{
				Host: "pc", Threads: 7,
				Run: []string{"sh", "-c", "printf '%s\\n' \"$@\" > " + capture + "; case \"$*\" in *'false 7'*) exit 3;; esac", "sh", "{root}"},
			}
			step := config.Step{Source: "printf %s {threads}", Shell: "printf %s {threads}"}
			task := &config.Task{Remote: &remote, Run: []config.Step{step}}
			r.Config.Tasks = map[string]*config.Task{"smoke-go": task}
			r.gateCosts = &gateStepCosts{
				local: map[string]gateStepCost{}, host: "pc", hasFee: true, fee: 10,
				remote: r.remoteHeavy,
			}
			key := gateCostKey("repo:smoke-go", r.gateCostStepText(step, task))
			if key != gateCostKey("repo:smoke-go", "printf %s 1") {
				t.Fatalf("history price key = %q, want key for the existing local step text", key)
			}
			r.gateCosts.local[key] = gateStepCost{here: tc.localPrice, ok: true}
			r.gateSplit = true
			f := r.begin(context.Background(), "smoke-go")
			if err := r.steps(f.ctx, "smoke-go", task, nil); err != nil {
				t.Fatalf("nested steps: %v", err)
			}
			r.end(f, nil)

			records := readNestedGateStepRecords(t)
			if len(records) != 1 {
				t.Fatalf("recorded nested steps = %d, want 1", len(records))
			}
			if records[0].Step != "printf %s "+tc.want {
				t.Errorf("recorded step = %q, want command with %s threads", records[0].Step, tc.want)
			}
			if !r.gateCostStepMatchesSource(step, task, records[0].Step) {
				t.Errorf("history lookup does not match recorded step %q", records[0].Step)
			}
			if tc.remote {
				argv, err := os.ReadFile(capture)
				if err != nil {
					t.Fatalf("read remote argv: %v", err)
				}
				if !strings.Contains(string(argv), "printf %s 7") {
					t.Errorf("remote host command %q does not contain host thread count 7", argv)
				}
			} else if _, err := os.Stat(capture); !os.IsNotExist(err) {
				t.Errorf("remote host command ran for local placement: stat err %v", err)
			}
			if !strings.Contains(stderr.String(), "graft: smoke-go: printf %s "+tc.want) {
				t.Errorf("step log %q does not name the command with %s threads", stderr.String(), tc.want)
			}

			failing := config.Step{Source: "false {threads}", Shell: "false {threads}"}
			task.Run = []config.Step{failing}
			r.gateCosts.local[gateCostKey("repo:smoke-go", "false 1")] = gateStepCost{here: tc.localPrice, ok: true}
			f = r.begin(context.Background(), "smoke-go")
			err := r.steps(f.ctx, "smoke-go", task, nil)
			r.end(f, err)
			if err == nil || !strings.Contains(err.Error(), `failed at "false `+tc.want+`"`) {
				t.Errorf("error %v does not name the failed command with %s threads", err, tc.want)
			}
		})
	}
}

// The gate prints a numbered line for each of its own steps; a second one
// naming the same command is noise.
func TestBusyGateOwnStepsAreNamedOnce(t *testing.T) {
	t.Setenv(HeavyEnv, "")
	r := busyGateRunner(t)
	stderr := &bytes.Buffer{}
	r.Stderr = stderr
	r.repoName = "repo"
	r.remoteHeavy = &config.RemoteHeavy{Host: "pc", Threads: 7, Run: []string{"true"}}
	r.gateCosts = &gateStepCosts{local: map[string]gateStepCost{}, host: "pc", remote: r.remoteHeavy}
	r.gateSplit = true
	f := r.begin(context.Background(), stats.GateTask)
	err := r.step(f.ctx, config.Step{Source: "printf %s {threads}", Shell: "printf %s {threads}"}, &config.Task{}, nil, "", false)
	r.end(f, err)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stderr.String(), "graft: gate: printf") {
		t.Errorf("the gate named its step again:\n%s", stderr)
	}
}

func readNestedGateStepRecords(t *testing.T) []stats.Record {
	t.Helper()
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var records []stats.Record
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var rec stats.Record
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatal(err)
		}
		if rec.Kind == stats.KindStep && rec.Profile == "repo:smoke-go" {
			records = append(records, rec)
		}
	}
	return records
}

func TestGateStepCostsDeepensOnceForMissingPrice(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now().UTC()
	rows := []stats.Record{
		{Time: now.Add(-time.Hour), Kind: stats.KindStep, Task: "gate", Project: "/repo/tree", Profile: "repo:gate", Step: "old", Run: "a", Exit: 0, WallS: 1},
		{Time: now.Add(-time.Minute), Kind: stats.KindStep, Task: "gate", Project: "/repo/tree", Profile: "repo:unit", Step: "new", Run: "b", Exit: 0, WallS: 3},
		{Time: now, Kind: stats.KindStep, Task: "gate", Project: "/repo/tree", Profile: "repo:gate", Step: "go vet", Run: "c", Host: "pc", Exit: 0, WallS: 40},
	}
	var data []byte
	for _, row := range rows {
		b, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		data = append(append(data, b...), '\n')
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	costs := &gateStepCosts{local: map[string]gateStepCost{}, host: "pc", path: path, project: "/repo/tree", now: now}
	costs.deepMatches = []stats.RecordMatch{{Profile: "repo:unit", Step: "new"}}
	if err := costs.deepen(); err != nil {
		t.Fatal(err)
	}
	if !costs.deepened || costs.local[gateCostKey("repo:unit", "new")] != (gateStepCost{here: 3, ok: true}) || !costs.hasFee || costs.fee != 40 {
		t.Fatalf("deepened prices = %+v", costs)
	}
	rows[1].WallS = 9
	data = nil
	for _, row := range rows {
		b, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		data = append(append(data, b...), '\n')
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := costs.deepen(); err != nil {
		t.Fatal(err)
	}
	if costs.local[gateCostKey("repo:unit", "new")].here != 3 {
		t.Fatal("second miss repeated deepening")
	}
}

func TestGateStepCostsDeepenOnlyMissingKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now().UTC()
	var data []byte
	appendRow := func(rec stats.Record) {
		b, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		data = append(append(data, b...), '\n')
	}
	for i, wall := range []float64{20, 20, 20} {
		appendRow(stats.Record{Time: now.Add(-time.Hour), Kind: stats.KindStep, Task: "gate", Project: "/repo", Profile: "repo:gate", Step: "known", Run: fmt.Sprintf("old%d", i), WallS: wall, Exit: 0})
	}
	appendRow(stats.Record{Time: now, Kind: stats.KindStep, Task: "gate", Project: "/repo", Profile: "repo:gate", Step: "missing", Run: "miss", WallS: 3, Exit: 0})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	costs := &gateStepCosts{local: map[string]gateStepCost{"repo:gate\x00known": gateLocalPrice([]float64{1, 2})}, host: "pc", path: path, project: "/repo", now: now, deepMatches: []stats.RecordMatch{{Profile: "repo:gate", Step: "known"}, {Profile: "repo:gate", Step: "missing"}}}
	if err := costs.deepen(); err != nil {
		t.Fatal(err)
	}
	if got := costs.local[gateCostKey("repo:gate", "known")].here; got != 1.5 {
		t.Fatalf("tail price after deepening = %v, want 1.5", got)
	}
	remote, _ := gateCostPlacement(costs.local[gateCostKey("repo:gate", "known")], 10, "pc")
	if remote {
		t.Fatal("key with the fresh tail median was sent to the host after deepening")
	}
	if got := costs.local[gateCostKey("repo:gate", "missing")]; !got.ok || got.here != 3 {
		t.Fatalf("missing key was not filled: %+v", got)
	}
}

func TestMergeMissingGatePricesKeepsTailMedian(t *testing.T) {
	current := map[string]gateStepCost{"known": gateLocalPrice([]float64{1, 2})}
	mergeMissingGatePrices(current, map[string]gateStepCost{
		"known":  gateLocalPrice([]float64{20, 20, 20, 1, 2}),
		"missed": gateLocalPrice([]float64{3}),
	})
	if got := current["known"].here; got != 1.5 {
		t.Fatalf("deep window changed tail median to %v, want 1.5", got)
	}
	if got := current["missed"]; !got.ok || got.here != 3 {
		t.Fatalf("deep window did not fill missing key: %+v", got)
	}
	remote, _ := gateCostPlacement(current["known"], 10, "pc")
	if remote {
		t.Fatal("tail-priced key moved to the host after deepening")
	}
}

func TestGateDeepeningDoesNotCountHostRowsForLocalPrice(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now().UTC()
	encode := func(rec stats.Record) []byte {
		t.Helper()
		data, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		return append(data, '\n')
	}
	local := stats.Record{Time: now.Add(-time.Hour), Kind: stats.KindStep, Task: "gate", Project: "/repo", Profile: "repo:gate", Step: "go vet ./...", Run: "local", Exit: 0, WallS: 1.25}
	if err := os.WriteFile(path+".1", encode(local), 0o600); err != nil {
		t.Fatal(err)
	}
	var newest []byte
	for i := range 6 {
		newest = append(newest, encode(stats.Record{Time: now.Add(time.Duration(i) * time.Second), Kind: stats.KindStep, Task: "gate", Project: "/repo", Profile: "repo:gate", Step: "go vet ./...", Run: fmt.Sprintf("host-%d", i), Host: "pc", Exit: 0, WallS: 40 + float64(i)})...)
	}
	if err := os.WriteFile(path, newest, 0o600); err != nil {
		t.Fatal(err)
	}
	costs := &gateStepCosts{local: map[string]gateStepCost{}, host: "pc", project: "/repo", path: path, now: now, hasFee: true, fee: 40, deepMatches: []stats.RecordMatch{{Profile: "repo:gate", Step: "go vet ./..."}}}
	if err := costs.deepen(); err != nil {
		t.Fatal(err)
	}
	if got := costs.local[gateCostKey("repo:gate", "go vet ./...")]; !got.ok || got.here != 1.25 {
		t.Fatalf("deep scan failed to find old local price behind host rows: %+v", got)
	}
}

func TestGateCostPlacementRules(t *testing.T) {
	if gateStatsDeepBytes != 256<<20 {
		t.Fatalf("deep scan cap = %d, want 256 MiB", gateStatsDeepBytes)
	}
	if got := gateLocalPrice([]float64{2}); got != (gateStepCost{here: 2, ok: true}) {
		t.Fatalf("one fresh local value = %+v", got)
	}
	remote, why := gateCostPlacement(gateStepCost{}, 10, "pc")
	if remote || why != "price probe here: no fresh local price, 10.0s on pc" {
		t.Fatalf("unknown local price placement = %v, %q", remote, why)
	}
	remote, why = gateCostPlacement(gateStepCost{here: 2, ok: true}, 10, "pc")
	if remote || why != "cheaper here: 2.0s here, 10.0s on pc" {
		t.Fatalf("cheap local price placement = %v, %q", remote, why)
	}
	remote, why = gateCostPlacement(gateStepCost{here: 12, ok: true}, 10, "pc")
	if !remote || why != "" {
		t.Fatalf("expensive local price placement = %v, %q", remote, why)
	}
}

func TestGateCostFreshnessUsesSevenDays(t *testing.T) {
	now := time.Now()
	const sevenDays = 7 * 24 * time.Hour
	fresh := stats.Record{Time: now.Add(-sevenDays + time.Nanosecond)}
	if !freshGateCostRecord(&fresh, now) {
		t.Fatal("value just younger than seven days expired")
	}
	old := stats.Record{Time: now.Add(-sevenDays - time.Nanosecond)}
	if freshGateCostRecord(&old, now) {
		t.Fatal("value just older than seven days remained fresh")
	}
}

func TestGateCostWindowDeduplicatesRepeatedRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now().UTC()
	rec := stats.Record{Time: now, Kind: stats.KindStep, Task: "gate", Project: "/repo", Profile: "repo:gate", Step: "check", Run: "same", Exit: 0, WallS: 1}
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(append(append([]byte{}, b...), '\n'), append(b, '\n')...), 0o600); err != nil {
		t.Fatal(err)
	}
	rows, _, err := stats.LoadWindow(path, time.Time{}, "repo:", int64(len(b)*2+2))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("duplicate records = %d, want one", len(rows))
	}
}
