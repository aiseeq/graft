package main

import (
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/app"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/stats"
	"golang.org/x/sys/unix"
)

type queueAnswer struct {
	Cores int `json:"cores"`
	Waits []struct {
		Kind    string `json:"kind"`
		PID     int    `json:"pid"`
		Alive   bool   `json:"alive"`
		Holder  string `json:"holder"`
		Project string `json:"project"`
		Ticket  string `json:"ticket"`

		Queued *time.Time `json:"queued"`
		CoreS  *float64   `json:"core_s"`
	} `json:"waits"`
}

// TestQueueJSONMarksDeadTickets: a ticket and a rush wait that a dead process
// left are listed as not alive and stay where they are, those of live processes
// carry their pid; outside any project, and without a stats record.
func TestQueueJSONMarksDeadTickets(t *testing.T) {
	t.Parallel()
	f := &fixture{t: t}
	cache := t.TempDir()
	f.env = []string{"XDG_CACHE_HOME=" + cache, "LOCALAPPDATA=" + cache}
	outside := t.TempDir()
	queue := func() (answer queueAnswer, raw string) {
		t.Helper()
		out, code := f.exec(outside, "", graftBin, "queue", "--json")
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		if err := json.Unmarshal([]byte(out), &answer); err != nil {
			t.Fatalf("not one JSON object: %v\n%s", err, out)
		}
		return answer, out
	}
	if answer, out := queue(); answer.Cores < 1 || !strings.HasSuffix(out, ",\"waits\":[]}\n") {
		t.Errorf("no queue yet: %+v\n%s", answer, out)
	}

	dir := filepath.Join(cache, "graft")
	path := filepath.Join(dir, "load.lock")
	// The numbers of dead processes: what tells them is the lock nobody holds.
	deadTicket := path + ".queue.00000000000000000001.dead.lticket"
	writeFile(t, deadTicket, "projectA exec tool, queued since y, pid 7, more, pid 4000001, queued since 2026-01-02T03:04:05Z")
	garbled := path + ".queue.00000000000000000002.garbled.lticket"
	writeFile(t, garbled, "")
	deadHold := filepath.Join(dir, "rush-held.4000002")
	writeFile(t, deadHold, `{"pid":4000002,"project":"projectB","ticket":"PROJ-123"}`+"\n")
	liveTicket, err := lock.JoinFIFO(t.Context(), path, "projectA test", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := liveTicket.Leave(); err != nil {
			t.Error(err)
		}
	}()
	cost := 12.5
	if err := liveTicket.SetQueueState(t.Context(), lock.QueueState{CoreS: &cost}); err != nil {
		t.Fatal(err)
	}
	liveHold := filepath.Join(dir, fmt.Sprintf("rush-held.%d", os.Getpid()))
	writeFile(t, liveHold, fmt.Sprintf(`{"pid":%d,"project":"projectC","ticket":"PROJ-124"}`+"\n", os.Getpid()))
	hold, err := os.Open(liveHold)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close()
	if err := unix.Flock(int(hold.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}

	answer, out := queue()
	var got []string
	for _, w := range answer.Waits {
		got = append(got, fmt.Sprintf("%s %d %t %s%s", w.Kind, w.PID, w.Alive, w.Project, w.Ticket))
	}
	want := []string{
		"ticket 4000001 false ", "ticket 0 false ", fmt.Sprintf("ticket %d true ", os.Getpid()),
		"rush 4000002 false projectBPROJ-123", fmt.Sprintf("rush %d true projectCPROJ-124", os.Getpid()),
	}
	slices.Sort(got[min(3, len(got)):])
	slices.Sort(want[3:])
	if !slices.Equal(got, want) {
		t.Errorf("waits %q, want %q\n%s", got, want, out)
	}
	if len(answer.Waits) > 2 && !strings.HasPrefix(answer.Waits[2].Holder, "projectA test, pid ") {
		t.Errorf("the holder of the live ticket: %q", answer.Waits[2].Holder)
	}
	queuedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for i, w := range answer.Waits {
		switch i {
		case 0:
			if w.Queued == nil || !w.Queued.Equal(queuedAt) {
				t.Errorf("the dead ticket is queued since %v, want %v\n%s", w.Queued, queuedAt, out)
			}
		case 2:
			if w.Queued == nil || time.Since(*w.Queued) > time.Hour {
				t.Errorf("the live ticket is queued since %v\n%s", w.Queued, out)
			}
		default:
			if w.Queued != nil {
				t.Errorf("wait %d is queued since %v, want none\n%s", i, w.Queued, out)
			}
		}
		if live := i == 2; live != (w.CoreS != nil && *w.CoreS == cost) {
			t.Errorf("wait %d has the cost %v, want 12.5 for the live ticket alone\n%s", i, w.CoreS, out)
		}
	}
	for _, name := range []string{deadTicket, garbled, deadHold, liveHold} {
		if !fileExists(name) {
			t.Errorf("%s was removed", filepath.Base(name))
		}
	}
	if fileExists(filepath.Join(dir, "stats.jsonl")) {
		t.Error("a polled command left a stats record")
	}
	history := filepath.Join(dir, "stats.jsonl")
	sent := stats.NewCostKey("projectA:it's; heavy", []string{"tool", "run"})
	sent.Sent = true
	if err := stats.AddCost(history, sent, 40); err != nil {
		t.Fatal(err)
	}
	other := stats.NewCostKey("projectB:check", nil)
	out, code := f.exec(outside, "", graftBin, "queue", "--json", "--cost", url.QueryEscape(sent.String()), "--cost", url.QueryEscape(other.String()), "--cost", "nokey")
	var asked struct{ Costs []stats.CostForecast }
	if err := json.Unmarshal([]byte(out), &asked); err != nil || code != 0 {
		t.Fatalf("queue --cost: exit %d, %v\n%s", code, err, out)
	}
	if len(asked.Costs) != 3 || asked.Costs[0].By != "step" || math.Abs(asked.Costs[0].CoreS-40) > 0.01 || asked.Costs[1].By != stats.ForecastUnknown || asked.Costs[2].By != stats.ForecastUnknown {
		t.Errorf("costs %+v, want 40 by the step and two unknown", asked.Costs)
	}
	if out, code := f.exec(outside, "", graftBin, "queue", "--json", "--cost"); code != 2 {
		t.Errorf("--cost without a key: exit %d, want a usage error:\n%s", code, out)
	}
	if out, code := f.exec(outside, "", graftBin, "locks", "--json"); code != 2 {
		t.Errorf("locks --json: exit %d, want a usage error:\n%s", code, out)
	}
}

// TestWorktreeCheckMergedVerdict: --merged judges the commits of HEAD by the
// rules of worktree clean, whatever is not committed.
func TestWorktreeCheckMergedVerdict(t *testing.T) {
	t.Parallel()
	pkg := func(version, dep string) string {
		return "{\n  \"version\": \"" + version + "\",\n  \"dependencies\": {" + dep + "}\n}\n"
	}
	f, add := newWorktreeCleanFixture(t, map[string]string{
		".graft.yaml":  "schema: 1\nversion: {mode: file, file: VERSION, sync: [{path: package.json, format: json, key: [version]}]}\n",
		"VERSION":      "1.0.0\n",
		"package.json": pkg("1.0.0", ""),
		"code.txt":     "one\n",
	})
	equal := add("equal")
	edited := add("edited")
	unmerged := add("unmerged")
	bumped := add("bumped")
	dependency := add("dependency")
	picked := add("picked")
	unborn := add("unborn")

	writeFile(t, filepath.Join(edited, "sub", "own.txt"), "own\n")
	treeCommit(f, edited, "feat: own")
	writeFile(t, filepath.Join(picked, "code.txt"), "two\n")
	treeCommit(f, picked, "feat: two")
	f.gitIn(f.work, "-c", "core.hooksPath=/dev/null", "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "cherry-pick", "w/edited", "w/picked")
	// The trunk goes on over the line picked changed: only its patch is there.
	writeFile(t, filepath.Join(f.work, "code.txt"), "three\n")
	treeCommit(f, f.work, "feat: three")
	f.git("push", "-q", "origin", "main")
	writeFile(t, filepath.Join(edited, "code.txt"), "not committed\n")
	writeFile(t, filepath.Join(edited, "new.txt"), "not committed\n")

	writeFile(t, filepath.Join(unmerged, "code.txt"), "unique\n")
	treeCommit(f, unmerged, "feat: unique")
	writeFile(t, filepath.Join(bumped, "VERSION"), "1.0.7\n")
	writeFile(t, filepath.Join(bumped, "package.json"), pkg("1.0.7", ""))
	treeCommit(f, bumped, "chore: version")
	writeFile(t, filepath.Join(dependency, "package.json"), pkg("1.0.7", `"toolA": "2.0.0"`))
	treeCommit(f, dependency, "chore: version and dependency")
	f.gitIn(unborn, "checkout", "-q", "--orphan", "w/nothing")

	clean, code := f.graft("", "worktree", "clean", "--min-age", "0s")
	if code != 0 {
		t.Fatalf("clean: exit %d\n%s", code, clean)
	}
	for _, tc := range []struct {
		name, path string
		merged     bool
		clear      bool
	}{
		{"nothing of its own", equal, true, true},
		{"merged, with changes on top", edited, true, false},
		{"commit the trunk lacks", unmerged, false, false},
		{"another version only", bumped, true, true},
		// The check leaves version files out whole, clean only the version.
		{"another version and a dependency", dependency, false, true},
		{"its patch in a trunk that went on", picked, true, true},
		{"no commit", unborn, true, true},
	} {
		out, stderr, code := graftSeparate(f, "worktree", "check", "--json", "--merged", tc.path)
		var answer struct {
			Clear          *bool   `json:"clear"`
			Merged         *bool   `json:"merged"`
			Trunk          string  `json:"trunk"`
			UnmergedReason *string `json:"unmerged_reason"`
		}
		if err := json.Unmarshal([]byte(out), &answer); err != nil || answer.Clear == nil || answer.Merged == nil || answer.UnmergedReason == nil {
			t.Errorf("%s: exit %d, no full answer (%v):\n%s%s", tc.name, code, err, out, stderr)
			continue
		}
		if *answer.Merged != tc.merged || answer.Trunk != "origin/main" || (*answer.UnmergedReason == "") != tc.merged {
			t.Errorf("%s: want merged %t in origin/main:\n%s", tc.name, tc.merged, out)
		}
		if tc.name != "no commit" { // clean does not judge such a tree
			line := outputLineForPath(clean, tc.path)
			byClean := line != "" && !strings.Contains(line, "graft: unmerged ") && !strings.Contains(line, "HEAD not in origin/main")
			if byClean != tc.merged {
				t.Errorf("%s: clean says merged %t:\n%s", tc.name, byClean, clean)
			}
		}
		plain, _, plainCode := graftSeparate(f, "worktree", "check", "--json", tc.path)
		if *answer.Clear != tc.clear || plainCode != code || !strings.HasPrefix(out, strings.TrimSuffix(plain, "}\n")+`,"merged":`) {
			t.Errorf("%s: --merged changed the rest of the answer, exit %d, was %d, want clear %t:\n%s\n%s", tc.name, code, plainCode, tc.clear, out, plain)
		}
	}
	if out, code := f.exec(f.work, "", graftBin, "worktree", "check", "--merged", equal); code != 2 || !strings.Contains(out, "--merged needs --json") {
		t.Errorf("--merged without --json: exit %d\n%s", code, out)
	}
}

// TestWorktreeCheckJSONWithoutFlagIsUnchanged: a tool that keeps a tree for any
// field it does not know gets the answer it always got.
func TestWorktreeCheckJSONWithoutFlagIsUnchanged(t *testing.T) {
	t.Parallel()
	f, add := newWorktreeCleanFixture(t, worktreeCheckFiles())
	path := add("plain")
	writeFile(t, filepath.Join(path, "new.txt"), "x\n")
	out, stderr, code := graftSeparate(f, "worktree", "check", "--json", path)
	want := `{"path":"` + path + `","clear":false,"operation":"","detached_commits":0,"changes":["new.txt"],` +
		`"hidden_changes":[],"nested_worktrees":[],"submodules":[],"roots":[],"more_roots":0,"files":0,"bytes":0,"limited":false}` + "\n"
	if code != app.ExitWorktreeHolds || out != want {
		t.Errorf("exit %d\ngot  %s\nwant %s\n%s", code, out, want, stderr)
	}
}

// journalLine is a journal line with a field no graft knows and an order of
// fields none writes: only the bytes themselves pass for it.
func journalLine(at time.Time, name string) string {
	return `{"later_field":{"b":1, "a":[2]},  "name":"` + name + `","time":"` + at.Format(time.RFC3339Nano) + `"}`
}

func TestJournalOutputAcrossRotation(t *testing.T) {
	t.Parallel()
	for _, journal := range []string{"stats", "admissions"} {
		t.Run(journal, func(t *testing.T) {
			t.Parallel()
			f := &fixture{t: t, work: t.TempDir()}
			cache := t.TempDir()
			f.env = []string{"XDG_CACHE_HOME=" + cache, "LOCALAPPDATA=" + cache}
			if stdout, stderr, code := graftSeparate(f, "stats", "--journal", journal); code != 0 || stdout != "" {
				t.Errorf("no journal yet: exit %d, %q\n%s", code, stdout, stderr)
			}
			since := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
			until := since.Add(30 * time.Minute)
			line := func(after time.Duration, name string) string { return journalLine(since.Add(after), name) }
			oldest, first := line(0, "oldest"), line(time.Minute, "first")
			second, last := line(2*time.Minute, "second"), line(30*time.Minute-time.Nanosecond, "last")
			path := filepath.Join(cache, "graft", journal+".jsonl")
			writeFile(t, path+".2", line(-time.Second, "before")+"\n"+oldest+"\n")
			writeFile(t, path+".1", first+"\n\nnot json\n"+`{"name":"no time"}`+"\n")
			writeFile(t, path, second+"\n"+last+"\n"+line(30*time.Minute, "at the end")+"\n")
			// What the other journal holds is no answer.
			other := map[string]string{"stats": "admissions", "admissions": "stats"}[journal]
			writeFile(t, filepath.Join(cache, "graft", other+".jsonl.1"), line(time.Minute, "other")+"\n")
			stdout, stderr, code := graftSeparate(f, "stats", "--journal", journal, "--since", since.Format(time.RFC3339), "--until", until.Format(time.RFC3339))
			if want := strings.Join([]string{oldest, first, second, last}, "\n") + "\n"; code != 0 || stdout != want {
				t.Errorf("exit %d\ngot\n%swant\n%s%s", code, stdout, want, stderr)
			}
			if !strings.Contains(stderr, "3 line(s) without a readable time left out") {
				t.Errorf("lines left out without a word: %q", stderr)
			}
		})
	}
	f := &fixture{t: t, work: t.TempDir()}
	for _, args := range [][]string{{"--journal", "tests"}, {"--journal", ""}, {"--journal", "stats", "--all"}, {"--journal", "stats", "--admissions"}, {"--journal", "stats", "--task", "x"}} {
		if _, stderr, code := graftSeparate(f, append([]string{"stats"}, args...)...); code != 2 {
			t.Errorf("stats %q: exit %d, want a usage error\n%s", args, code, stderr)
		}
	}
}

func TestJournalOutputLongLine(t *testing.T) {
	t.Parallel()
	f := &fixture{t: t, work: t.TempDir()}
	cache := t.TempDir()
	f.env = []string{"XDG_CACHE_HOME=" + cache, "LOCALAPPDATA=" + cache}
	at := time.Now().Add(-time.Minute)
	want := journalLine(at, "before") + "\n" + journalLine(at, strings.Repeat("x", 5<<20)) + "\n" + journalLine(at, "after") + "\n"
	path := filepath.Join(cache, "graft", "admissions.jsonl")
	// The last line of the older file has no newline yet.
	writeFile(t, path+".1", strings.TrimSuffix(want, "\n"))
	writeFile(t, path, want)
	stdout, stderr, code := graftSeparate(f, "stats", "--journal", "admissions")
	if code != 0 || stdout != want+want {
		t.Errorf("exit %d, %d bytes, want %d\n%.1000s", code, len(stdout), 2*len(want), stderr)
	}
}
