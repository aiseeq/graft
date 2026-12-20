package stats

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestProjectPrefilterMatchesMarshalEncodingAndReports(t *testing.T) {
	root := `/work/project"\\<&>雪`
	when := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	records := []Record{
		{Time: when, Kind: KindTask, Project: root, Task: "build", WallS: 4, Run: "ours"},
		{Time: when, Kind: KindTask, Project: "/work/projectB", Task: "other", WallS: 8},
		{Time: when, Kind: KindTask, Project: root, Task: "failed", Exit: 1, Reason: "broken", Run: "failed"},
		{Time: when, Kind: KindTask, Project: "/work/projectB", Task: "other-failed", Exit: 1, Run: "other-failed"},
	}
	var journal bytes.Buffer
	for _, record := range records {
		line, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		journal.Write(line)
		journal.WriteByte('\n')
	}
	needle, _ := json.Marshal(root)
	journal.WriteString(`{"project":` + string(needle) + `, broken` + "\n")
	journal.WriteString("{torn line\n")

	all, allBad, err := decodeRecords(bytes.NewReader(journal.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	filtered, filteredBad, err := decodeRecordsProject(bytes.NewReader(journal.Bytes()), root)
	if err != nil {
		t.Fatal(err)
	}
	if allBad != 2 || filteredBad != allBad {
		t.Fatalf("malformed counts: all=%d filtered=%d, want both 2", allBad, filteredBad)
	}
	want := []Record{records[0], records[2]}
	if !reflect.DeepEqual(filtered, want) {
		t.Fatalf("filtered records = %#v, want %#v", filtered, want)
	}
	selectRoot := func(rows []Record) []Record {
		var selected []Record
		for _, row := range rows {
			if row.Project == root {
				selected = append(selected, row)
			}
		}
		return selected
	}
	render := func(rows []Record) string {
		taskRows, _ := Summarize(selectRoot(rows), Filter{Project: root})
		var out strings.Builder
		if err := Render(&out, taskRows, "TASK", false); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if got, want := render(all), render(filtered); got != want {
		t.Fatalf("filtered task report differs:\n%s\nwant:\n%s", got, want)
	}
	taskReport := func(rows []Record, malformed int) string {
		taskRows, _ := Summarize(selectRoot(rows), Filter{Project: root, Task: "build"})
		var out strings.Builder
		fmt.Fprintf(&out, "malformed=%d\n", malformed)
		if err := Render(&out, taskRows, "STEP", false); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if got, want := taskReport(all, allBad), taskReport(filtered, filteredBad); got != want {
		t.Fatalf("filtered task breakdown differs:\n%s\nwant:\n%s", got, want)
	}
	failureReport := func(rows []Record, malformed int) string {
		selected := selectRoot(rows)
		failures := FailureRuns(selected, Filter{Project: root})
		var out strings.Builder
		fmt.Fprintf(&out, "malformed=%d\n", malformed)
		for _, failure := range failures {
			fmt.Fprintf(&out, "%s %d %s\n", failure.Task, failure.Exit, failure.Reason)
		}
		return out.String()
	}
	if got, want := failureReport(all, allBad), failureReport(filtered, filteredBad); got != want {
		t.Fatalf("filtered failures differ:\n%s\nwant:\n%s", got, want)
	}

	runs := []PackageRun{
		{Time: when, Project: root, Package: "example/p", Result: ResultPass, WallS: 3},
		{Time: when, Project: "/work/projectB", Package: "other/p", Result: ResultPass, WallS: 9},
	}
	journal.Reset()
	for _, run := range runs {
		line, err := json.Marshal(run)
		if err != nil {
			t.Fatal(err)
		}
		journal.Write(line)
		journal.WriteByte('\n')
	}
	journal.WriteString(`{"project":` + string(needle) + `, broken` + "\n")
	journal.WriteString("{torn line\n")
	allRuns, allBad, err := decodePackageRuns(bytes.NewReader(journal.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	filteredRuns, filteredBad, err := decodePackageRunsProject(bytes.NewReader(journal.Bytes()), root)
	if err != nil {
		t.Fatal(err)
	}
	if allBad != 2 || filteredBad != allBad || len(filteredRuns) != 1 || filteredRuns[0].Project != root {
		t.Fatalf("test prefilter: malformed all/filtered=%d/%d, records=%+v", allBad, filteredBad, filteredRuns)
	}
	selectTestRoot := func(rows []PackageRun) []PackageRun {
		var selected []PackageRun
		for _, row := range rows {
			if row.Project == root {
				selected = append(selected, row)
			}
		}
		return selected
	}
	testReport := func(rows []PackageRun, malformed int) string {
		rep := summarizeTests(selectTestRoot(rows), TestFilter{Project: root}, 20)
		var out strings.Builder
		fmt.Fprintf(&out, "malformed=%d\n", malformed)
		if err := RenderTests(&out, rep, false); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if got, want := testReport(allRuns, allBad), testReport(filteredRuns, filteredBad); got != want {
		t.Fatalf("filtered test report differs:\n%s\nwant:\n%s", got, want)
	}
}

// TestReportShowsTheDatabase: the DB CPU and DB MEM columns appear when a
// task recorded its test database, the median CPU and the largest memory of
// its runs, and stay out of a report without one.
func TestReportShowsTheDatabase(t *testing.T) {
	recs := []Record{
		{Kind: KindTask, Task: "test", WallS: 10, DBCPUS: new(float64(30)), DBMemMB: new(float64(300))},
		{Kind: KindTask, Task: "test", WallS: 12, DBCPUS: new(float64(50)), DBMemMB: new(float64(700))},
		{Kind: KindTask, Task: "test", WallS: 11, DBCPUS: new(float64(40)), DBMemMB: new(float64(500))},
		{Kind: KindTask, Task: "lint", WallS: 3},
	}
	render := func(recs []Record) string {
		t.Helper()
		rows, _ := Summarize(recs, Filter{})
		var b strings.Builder
		if err := Render(&b, rows, "TASK", false); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	got := render(recs)
	if !strings.Contains(got, "DB CPU") || !strings.Contains(got, "DB MEM") {
		t.Fatalf("no database columns:\n%s", got)
	}
	test, lint := line(got, "test"), line(got, "lint")
	if !strings.HasSuffix(test, "40s     700 MB") || !strings.HasSuffix(lint, "-       -") {
		t.Errorf("database columns:\n%s", got)
	}
	if got := render(recs[3:]); strings.Contains(got, "DB CPU") {
		t.Errorf("database columns without a database:\n%s", got)
	}
}

func TestReportShowsLargestCgroupPeak(t *testing.T) {
	recs := []Record{
		{Kind: KindTask, Task: "build", WallS: 1, TreeMemMB: new(400.0), CgroupPeakMB: new(600.0)},
		{Kind: KindTask, Task: "build", WallS: 2, TreeMemMB: new(500.0), CgroupPeakMB: new(900.0)},
	}
	rows, _ := Summarize(recs, Filter{})
	if len(rows) != 1 || rows[0].CgroupPeakMB == nil || *rows[0].CgroupPeakMB != 900 {
		t.Fatalf("largest cgroup peak = %#v; want 900", rows)
	}
	var b strings.Builder
	if err := Render(&b, rows, "TASK", false); err != nil {
		t.Fatal(err)
	}
	got := b.String()
	if strings.Index(got, "TREE MEM") < 0 || strings.Index(got, "CGROUP PEAK") < strings.Index(got, "TREE MEM") ||
		strings.Index(got, "500 MB") < 0 || strings.Index(got, "900 MB") < strings.Index(got, "500 MB") {
		t.Fatalf("report does not show cgroup peak beside tree memory:\n%s", got)
	}
}

func TestReportShowsDiskUse(t *testing.T) {
	value := func(v float64) *float64 { return &v }
	base := func(read, write *float64) Record {
		return Record{Kind: KindTask, Task: "build", WallS: 1, Time: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), ReadMB: read, WriteMB: write}
	}
	render := func(recs []Record) string {
		t.Helper()
		var log strings.Builder
		for _, rec := range recs {
			line, err := json.Marshal(rec)
			if err != nil {
				t.Fatal(err)
			}
			log.Write(line)
			log.WriteByte('\n')
		}
		loaded, malformed, err := decodeRecords(strings.NewReader(log.String()))
		if err != nil || malformed != 0 {
			t.Fatalf("decode stats lines: %v, %d malformed", err, malformed)
		}
		rows, _ := Summarize(loaded, Filter{})
		var b strings.Builder
		if err := Render(&b, rows, "TASK", false); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	recs := []Record{
		base(value(5), value(10)),
		base(value(7), value(30)),
		base(value(9), value(50)),
	}
	got := render(recs)
	if !strings.Contains(got, "READ MAX") || !strings.Contains(got, "WRITE MED") || !strings.Contains(got, "WRITE MAX") {
		t.Fatalf("no disk use columns:\n%s", got)
	}
	if row := line(got, "build"); !strings.HasSuffix(row, "9 MB      30 MB      50 MB") {
		t.Errorf("disk use row = %q", row)
	}
	if got := render([]Record{base(nil, nil)}); strings.Contains(got, "READ MAX") || strings.Contains(got, "WRITE MED") || strings.Contains(got, "WRITE MAX") {
		t.Errorf("disk use columns without measurements:\n%s", got)
	}
	got = render([]Record{base(nil, value(10)), base(value(7), nil), base(nil, value(50))})
	if row := line(got, "build"); !strings.HasSuffix(row, "7 MB      30 MB      50 MB") {
		t.Errorf("mixed disk use row = %q", row)
	}
}

// TestReportReserveShare: how the reservations of admitted tasks ended, in
// English as the rest of graft's output; none, no line.
func TestReportReserveShare(t *testing.T) {
	recs := []Record{
		{Kind: KindTask, Task: "one", ReserveCores: 1, ReserveEnd: "done"},
		{Kind: KindTask, Task: "two", ReserveCores: 2, ReserveEnd: "cap"},
		{Kind: KindTask, Task: "three", ReserveCores: 2, ReserveEnd: "cpu"},
		{Kind: KindTask, Task: "four", ReserveCores: 2, ReserveEnd: "cap"},
		{Kind: KindStep, ReserveCores: 2, ReserveEnd: "cpu"},
		{Kind: KindTask, Task: "five"},
	}
	want := "reserve: 4 tasks, released by CPU 1, at the time limit 2 (50%), ended first 1"
	if got := ReserveSummary(recs); got != want {
		t.Errorf("ReserveSummary = %q, want %q", got, want)
	}
	if got := ReserveSummary(recs[5:]); got != "" {
		t.Errorf("no reservations: %q, want empty", got)
	}
}

func TestReportFiltersTaskByIn(t *testing.T) {
	recs := []Record{
		{Kind: KindTask, Task: "lint", In: "smoke", Run: "r1", WallS: 10},
		{Kind: KindStep, Task: "lint", Step: "check", Run: "r1", WallS: 9},
		{Kind: KindTask, Task: "lint", In: "deploy", Run: "r2", WallS: 20},
		{Kind: KindStep, Task: "lint", Step: "check", Run: "r2", WallS: 19},
		{Kind: KindTask, Task: "lint", Run: "r3", WallS: 30},
		{Kind: KindTask, Task: "test", In: "smoke", Run: "r1", WallS: 40},
	}
	rows, _ := Summarize(recs, Filter{Task: "lint", In: "smoke"})
	got := map[string]Row{}
	for _, row := range rows {
		got[row.Label] = row
	}
	if len(rows) != 2 || got[TaskLabel].Runs != 1 || got[TaskLabel].WallMed != 10 || got["check"].Runs != 1 || got["check"].WallMed != 9 {
		t.Errorf("report rows = %+v, want the lint run in smoke and its step", rows)
	}
}

func line(table, label string) string {
	for l := range strings.Lines(table) {
		if strings.HasPrefix(l, label+" ") {
			return strings.TrimRight(l, " \n")
		}
	}
	return ""
}

// TestFormatSaved counts the skipped runs in words that agree with the
// number.
func TestFormatSaved(t *testing.T) {
	if got := FormatSaved(Saved{Hits: 1, WallS: 2, CPUS: 1}); !strings.HasPrefix(got, "1 run skipped ") {
		t.Errorf("one: %s", got)
	}
	if got := FormatSaved(Saved{Hits: 3, WallS: 2, CPUS: 1}); !strings.HasPrefix(got, "3 runs skipped ") {
		t.Errorf("three: %s", got)
	}
}

// TestOverLimits: the gate row takes the gate's limit, the others the
// task's, both by the median without the waits, so a run that only waited
// long is not over.
func TestOverLimits(t *testing.T) {
	recs := []Record{
		{Kind: KindTask, Task: GateTask, WallS: 70},
		{Kind: KindTask, Task: GateTask, WallS: 79, WaitS: 5},
		{Kind: KindTask, Task: "test", WallS: 400, WaitS: 300},
		{Kind: KindTask, Task: "e2e", WallS: 500},
	}
	rows, _ := Summarize(recs, Filter{})
	over := OverLimitsUsing(rows, func(r *Row) (time.Duration, string) {
		if r.Label == GateTask {
			return time.Minute, "user config limits.gate"
		}
		return 8 * time.Minute, "user config limits.task"
	})
	var got []string
	for _, o := range over {
		got = append(got, FormatOverLimit(o))
	}
	// The gate is 20% over, e2e 4%: the farthest over first.
	want := []string{"over the limit: gate takes 1m12s by median without waits, above 1m0s (user config limits.gate)",
		"over the limit: e2e takes 8m20s by median without waits, above 8m0s (user config limits.task)"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestSummarizeOwnMedSubtractsAllWait(t *testing.T) {
	tests := []struct {
		name     string
		wallS    float64
		waitS    float64
		wantOwn  float64
		wantOver bool
	}{
		{name: "under after wait", wallS: 5, waitS: 3.5, wantOwn: 1.5},
		{name: "over after wait", wallS: 6, waitS: 3.5, wantOwn: 2.5, wantOver: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows, _ := Summarize([]Record{{Kind: KindTask, Task: GateTask, WallS: tt.wallS, WaitS: tt.waitS}}, Filter{})
			if len(rows) != 1 || rows[0].OwnMed != tt.wantOwn {
				t.Fatalf("OwnMed = %+v, want %g", rows, tt.wantOwn)
			}
			over := OverLimitsUsing(rows, func(*Row) (time.Duration, string) { return 2 * time.Second, "limits.gate" })
			if gotOver := len(over) != 0; gotOver != tt.wantOver {
				t.Errorf("over-limit decision = %t, want %t (over=%+v)", gotOver, tt.wantOver, over)
			}
		})
	}
}

func TestSummarizeTaskCPUWithoutNested(t *testing.T) {
	end := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	records := []Record{
		// exec ran a step that started a graft running test, which ran
		// build as a dep in the same graft.
		{Time: end, Kind: KindTask, Project: "projectA", Task: "exec", Run: "outer", WallS: 100, UserS: 50, SysS: 10},
		{Time: end.Add(-time.Second), Kind: KindTask, Project: "projectA", Task: "test", Run: "inner", Parent: "outer", WallS: 90, UserS: 30, SysS: 5},
		{Time: end.Add(-2 * time.Second), Kind: KindTask, Project: "projectA", Task: "build", Run: "inner", In: "test", WallS: 20, UserS: 8, SysS: 2},
		// A nested graft on another machine counts more than the step here.
		{Time: end, Kind: KindTask, Project: "projectA", Task: "gate", Run: "light", WallS: 50, UserS: 1},
		{Time: end.Add(-time.Second), Kind: KindTask, Project: "projectA", Task: "glint", Run: "host", Parent: "light", WallS: 40, UserS: 30},
		// A child the report leaves out (another project, an earlier
		// time) is still out of its parent's own CPU.
		{Time: end.Add(-48 * time.Hour), Kind: KindTask, Project: "projectA", Task: "exec", Run: "old", WallS: 100, UserS: 20},
		{Time: end.Add(-48*time.Hour - time.Second), Kind: KindTask, Project: "projectB", Task: "test", Run: "old-inner", Parent: "old", WallS: 90, UserS: 15},
	}
	cpu := func(f Filter) map[string][2]float64 {
		rows, _ := Summarize(records, f)
		got := map[string][2]float64{}
		for _, r := range rows {
			got[r.Label] = [2]float64{r.CPUMed, r.CPUSum}
		}
		return got
	}
	own := cpu(Filter{Since: end.Add(-time.Hour), Project: "projectA"})
	want := map[string][2]float64{"exec": {25, 25}, "test": {25, 25}, "build": {10, 10}, "gate": {0, 0}, "glint": {30, 30}}
	if !reflect.DeepEqual(own, want) {
		t.Fatalf("own CPU = %v, want %v", own, want)
	}
	full := cpu(Filter{Since: end.Add(-time.Hour), Project: "projectA", NestedCPU: true})
	want = map[string][2]float64{"exec": {60, 60}, "test": {35, 35}, "build": {10, 10}, "gate": {1, 1}, "glint": {30, 30}}
	if !reflect.DeepEqual(full, want) {
		t.Fatalf("CPU with nested = %v, want %v", full, want)
	}
	// A breakdown shows the whole task, its parts on rows below.
	if got := cpu(Filter{Since: end.Add(-time.Hour), Project: "projectA", Task: "test"})[TaskLabel]; got != [2]float64{35, 35} {
		t.Fatalf("broken down test = %v, want 35 with build", got)
	}
	// exec's runs: 25 and 20-15.
	if got := cpu(Filter{Since: end.Add(-72 * time.Hour), Project: "projectA"})["exec"]; got != [2]float64{15, 30} {
		t.Fatalf("exec with a child out of the report = %v, want median 15, sum 30", got)
	}
}
