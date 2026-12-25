package main

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDeployOriginalEstimate(t *testing.T) {
	t.Parallel()
	d := deployRepo(t)
	d.statuses(map[string]string{"PROJ-123": "In Progress", "PROJ-124": "In Progress"}, map[string]string{"PROJ-124": "PROJ-127"})
	d.jira.mu.Lock()
	d.jira.types = map[string]string{"PROJ-124": "Sub-task", "PROJ-125": "Bug", "PROJ-126": "Story", "PROJ-128": "Epic"}
	d.jira.unestimated = []string{"PROJ-123", "PROJ-124", "PROJ-125", "PROJ-126", "PROJ-128", "PROJ-129"}
	d.jira.mu.Unlock()
	d.mustGraft("deploy", "test")
	prev := d.stateFile("test-run")
	d.commitFile("projectA.txt", "fix: PROJ-123 PROJ-124 PROJ-125 PROJ-126 PROJ-128 after PROJ-129")
	for _, args := range [][]string{{"deploy", "check", "test"}, {"deploy", "test"}} {
		out, code := d.graft("", args...)
		if code == 0 || d.stateFile("test-run") != prev {
			t.Fatalf("%v allowed unestimated work: exit %d\n%s", args, code, out)
		}
		for _, key := range []string{"PROJ-123", "PROJ-124", "PROJ-125", "PROJ-126"} {
			wantLines(t, out, []string{key + " has no Original estimate", "PUT /rest/api/2/issue/" + key + ` {"fields":{"timetracking":{"originalEstimate":"4h"}}}`}, []string{"PROJ-128 has no", "PROJ-129 has no"})
		}
	}
	d.jira.mu.Lock()
	d.jira.unestimated = []string{"PROJ-127", "PROJ-128", "PROJ-129"}
	d.jira.mu.Unlock()
	d.mustGraft("deploy", "test")
	if d.stateFile("test-run") == prev {
		t.Fatal("estimated work did not deploy")
	}
}

func TestDeployOriginalEstimateIgnorePaths(t *testing.T) {
	t.Parallel()
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		return strings.Replace(deployConfig(state, q), "approved_release: {statuses: [Ready for release, Done]}", `approved_release: {statuses: [Ready for release, Done], ignore_paths: ["docs/**"]}`, 1)
	})
	d.jira.mu.Lock()
	d.jira.unestimated = []string{"PROJ-123"}
	d.jira.mu.Unlock()
	d.mustGraft("deploy", "test")
	d.commitFile("docs/projectA.txt", "fix: PROJ-123 ignored by both targets")
	d.mustGraft("deploy", "test")
	d.commitFile("docs/other.txt", "fix: PROJ-123 ignored")
	d.commitFile("projectA.md", "fix: PROJ-123 ignored by one target only")
	if out, code := d.graft("", "deploy", "test"); code == 0 || !strings.Contains(out, "PROJ-123 has no Original estimate") {
		t.Fatalf("partially ignored work passed: exit %d\n%s", code, out)
	}
}

func (j *fakeJira) worklog(w http.ResponseWriter, r *http.Request, key string) {
	if r.Method != http.MethodGet {
		http.Error(w, "worklogs are read only", http.StatusMethodNotAllowed)
		return
	}
	if j.failWorklog == key {
		http.Error(w, "worklog unavailable", http.StatusForbidden)
		return
	}
	times, ok := j.worklogs[key]
	if !ok {
		// Existing deploy scenarios have already logged work.
		times = []time.Time{time.Now()}
	}
	entries := make([]map[string]string, 0, len(times))
	for _, at := range times {
		entries = append(entries, map[string]string{"started": at.Format(fakeTimeLayout)})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"startAt": 0, "total": len(entries), "worklogs": entries})
}

func TestDeployWorklog(t *testing.T) {
	t.Parallel()
	d := deployRepo(t)
	if err := os.WriteFile(filepath.Join(d.state, "tl"), []byte("#!/bin/sh\ntouch \"$0.called\"\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	d.env = append(d.env, "PATH="+d.state+":"+binDir+":"+os.Getenv("PATH"))
	d.mustGraft("deploy", "test")
	prev := d.stateFile("test-run")
	d.commitFile("projectA.txt", "feat: PROJ-123 first change")
	at := time.Date(2026, 10, 1, 11, 12, 13, 456000000, time.UTC)
	d.statuses(map[string]string{"PROJ-123": "In Progress"}, nil)
	d.jira.mu.Lock()
	d.jira.statusMoves = map[string][]fakeStatusMove{"PROJ-123": {
		{at: at.Add(-2 * time.Hour), from: "To Do", to: "In Progress"},
		{at: at.Add(-time.Hour), from: "In Progress", to: "Testing"},
		{at: at, from: "Testing", to: "In Progress"},
	}}
	d.jira.worklogs = map[string][]time.Time{"PROJ-123": nil}
	d.jira.mu.Unlock()
	for _, logs := range [][]time.Time{nil, {at.Add(-90 * time.Minute)}, {at.Add(-time.Minute)}, {at}} {
		d.jira.mu.Lock()
		d.jira.worklogs["PROJ-123"] = logs
		d.jira.mu.Unlock()
		for _, args := range [][]string{{"deploy", "check", "test"}, {"deploy", "test"}} {
			out, code := d.graft("", args...)
			if code == 0 || prev != d.stateFile("test-run") {
				t.Fatalf("deployed with worklogs %v: exit %d\n%s", logs, code, out)
			}
			wantLines(t, out, []string{"PROJ-123: NOT MOVED to Testing", "tl --all --worktime --workweek --grep PROJ-123 --since 2026-10-01T11:12:13.456Z", `POST /rest/api/2/issue/PROJ-123/worklog {"timeSpent":"1h 15m","started":"2026-12-31T10:05:00.000+0000"}`}, []string{"4.2", "divide the total"})
		}
	}
	d.jira.mu.Lock()
	if len(d.jira.nonGET) > 0 {
		t.Errorf("writes during refusal: %v", d.jira.nonGET)
	}
	d.jira.worklogs["PROJ-123"] = []time.Time{at.Add(time.Millisecond)}
	d.jira.mu.Unlock()
	d.mustGraft("deploy", "check", "test")
	out := d.mustGraft("deploy", "test")
	if d.status("PROJ-123") != "Testing" || d.stateExists("tl.called") || prev == d.stateFile("test-run") {
		t.Fatalf("expected Testing without running tl\n%s", out)
	}
	d.jira.mu.Lock()
	defer d.jira.mu.Unlock()
	for _, write := range d.jira.nonGET {
		if strings.Contains(write, "/worklog") {
			t.Errorf("graft wrote worklog: %s", write)
		}
	}
}

func TestDeployWorklogJiraFailure(t *testing.T) {
	t.Parallel()
	d := deployRepo(t)
	d.mustGraft("deploy", "test")
	prev := d.stateFile("test-run")
	d.commitFile("projectA.txt", "feat: PROJ-123 change")
	d.statuses(map[string]string{"PROJ-123": "In Progress"}, nil)
	for _, fail := range []string{"issue", "changelog", "worklog"} {
		d.jira.mu.Lock()
		d.jira.failIssues = nil
		d.jira.changelogDown = fail == "changelog"
		d.jira.failWorklog = ""
		switch fail {
		case "issue":
			d.jira.failIssues = map[string]int{"PROJ-123": 403}
		case "worklog":
			d.jira.failWorklog = "PROJ-123"
		}
		d.jira.mu.Unlock()
		out, code := d.graft("", "deploy", "test")
		if code == 0 || prev != d.stateFile("test-run") || !strings.Contains(out, "PROJ-123") || !strings.Contains(out, "http ") || !strings.Contains(out, fail) {
			t.Fatalf("failed %s: exit %d\n%s", fail, code, out)
		}
	}
}

func TestDeployWorklogSubtask(t *testing.T) {
	t.Parallel()
	d := deployRepo(t)
	d.mustGraft("deploy", "test")
	d.statuses(map[string]string{"PROJ-123": "In Progress", "PROJ-124": "In Progress"}, map[string]string{"PROJ-124": "PROJ-123"})
	d.commitFile("projectA.txt", "fix: PROJ-124 work")
	d.jira.mu.Lock()
	d.jira.worklogs = map[string][]time.Time{"PROJ-124": nil}
	d.jira.mu.Unlock()
	out, code := d.graft("", "deploy", "test")
	if code == 0 || !strings.Contains(out, "POST /rest/api/2/issue/PROJ-124/worklog") {
		t.Fatalf("parent time covered the subtask: exit %d\n%s", code, out)
	}
	d.jira.mu.Lock()
	d.jira.worklogs = map[string][]time.Time{"PROJ-123": nil}
	d.jira.mu.Unlock()
	d.mustGraft("deploy", "test")
	if d.status("PROJ-124") != "Testing" {
		t.Fatal("subtask with its own worklog did not move")
	}
}

func TestDeployWorklogSweep(t *testing.T) {
	t.Parallel()
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		cfg := strings.Replace(sweepConfig(state, q), "    prod:\n", "    other:\n", 1)
		cfg = strings.ReplaceAll(cfg, "swept", "prod")
		return strings.Replace(cfg, "sweep: {}", "sweep: {apply: true}", 1)
	})
	d.git("remote", "set-head", "origin", d.git("branch", "--show-current"))
	d.statuses(map[string]string{"PROJ-123": "Ready for release", "PROJ-124": "Ready for release", "PROJ-125": "Ready for release"}, nil)
	d.jira.mu.Lock()
	at := time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)
	d.jira.statusMoves = map[string][]fakeStatusMove{}
	for _, key := range []string{"PROJ-124", "PROJ-125"} {
		d.jira.statusMoves[key] = []fakeStatusMove{
			{at: at, from: "To Do", to: "In Progress", authorID: "me"},
			{at: at.Add(2 * time.Hour), from: "In Progress", to: "Testing", authorID: "me"},
			{at: at.Add(3 * time.Hour), from: "Testing", to: "Ready for release", authorID: "reviewer"},
		}
	}
	d.jira.worklogs = map[string][]time.Time{"PROJ-123": nil, "PROJ-124": {at.Add(-time.Minute)}, "PROJ-125": {at.Add(time.Hour)}}
	d.jira.mu.Unlock()
	d.commitFile("projectA.txt", "feat: PROJ-123 PROJ-124 PROJ-125 sweep")
	out := d.mustGraft("deploy", "prod")
	wantLines(t, out, []string{"warning: sweep prod: WORKLOG REQUIRED, NOT MOVED: PROJ-123, PROJ-124", "tl --all --worktime --workweek --grep PROJ-123", "POST /rest/api/2/issue/PROJ-124/worklog", "graft deploy sweep prod --apply"}, nil)
	if d.status("PROJ-123") != "Ready for release" || d.status("PROJ-124") != "Ready for release" || d.status("PROJ-125") != "Done" || !d.stateExists("prod-run") {
		t.Fatalf("prod should move only the logged item\n%s", out)
	}
	d.jira.mu.Lock()
	d.jira.worklogs["PROJ-123"] = []time.Time{at}
	d.jira.worklogs["PROJ-124"] = []time.Time{at.Add(time.Hour)}
	d.jira.mu.Unlock()
	out = d.mustGraft("deploy", "sweep", "prod", "--apply")
	if d.status("PROJ-123") != "Done" || d.status("PROJ-124") != "Done" {
		t.Fatalf("sweep did not revisit blocked items\n%s", out)
	}
}

func TestDeployOriginalEstimateRange(t *testing.T) {
	t.Parallel()
	for _, base := range []string{"first", "unknown", "known"} {
		t.Run(base, func(t *testing.T) {
			d := deployRepo(t)
			switch base {
			case "unknown":
				writeFile(t, filepath.Join(d.state, "test-sha"), strings.Repeat("f", 40)+"\n")
			case "known":
				d.mustGraft("deploy", "test")
			}
			d.jira.mu.Lock()
			d.jira.unestimated = []string{"PROJ-123"}
			d.jira.mu.Unlock()
			d.commitFile("projectA.txt", "feat: PROJ-123 earlier change")
			d.commitFile("other.txt", "fix: PROJ-124 latest change")
			for _, args := range [][]string{{"deploy", "check", "test"}, {"deploy", "test"}} {
				out, code := d.graft("", args...)
				if code == 0 || !strings.Contains(out, "PROJ-123 has no Original estimate") {
					t.Fatalf("%v missed unestimated non-HEAD work: exit %d\n%s", args, code, out)
				}
				if strings.Contains(out, "not checked: Original estimate") {
					t.Errorf("%v says it did not check the estimates it refused by:\n%s", args, out)
				}
			}
		})
	}
}

// A recorded commit graft could not read is no first deploy: the refusal is
// the failed read, and no estimate is asked of work the target may already
// run.
func TestDeployOriginalEstimateUnreadRecord(t *testing.T) {
	t.Parallel()
	check, live := []string{"deploy", "check", "test"}, []string{"deploy", "test"}
	const refusedRead = "not checked: Original estimate and worklog of the work this deploy brings — closed by the refusal reading "
	for _, tc := range []struct {
		name string
		// config rewrites the target's record, sudo is the stand-in for it.
		old, config, sudo string
		runs              [][]string
		refusal, unread   string
	}{
		{"permissions", "", "", "", [][]string{check, live, {"deploy", "test", "--redeploy"}}, "Permission denied", refusedRead},
		{"sudo password", "test-sha'}", "test-sha', sudo: true}", `echo "a password is required" >&2; exit 1`, [][]string{check}, "a password is required", refusedRead},
		{"after a refusal", "test-sha'}", "test-sha', sudo: true}\n      requires: uat", "exit 1", [][]string{live}, "uat runs version 0.0.1, not ",
			"not checked: Original estimate and worklog of the work this deploy brings — a refusal came first, and reading "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDeployFixture(t, func(state string, q func(string) string) string {
				config := deployConfig(state, q)
				if tc.old == "" {
					return config
				}
				config = strings.Replace(config, "    uat:\n      env: local\n", "    uat:\n      env: local\n      version: 'echo 0.0.1'\n", 1)
				if !strings.Contains(config, tc.old) {
					t.Fatalf("no %q in the config:\n%s", tc.old, config)
				}
				return strings.Replace(config, tc.old, tc.config, 1)
			})
			shipped := d.commitFile("projectA.txt", "feat: PROJ-123 shipped work")
			sha := filepath.Join(d.state, "test-sha")
			writeFile(t, sha, shipped+"\n")
			d.jira.mu.Lock()
			d.jira.unestimated = []string{"PROJ-123"}
			d.jira.mu.Unlock()
			d.commitFile("other.txt", "fix: PROJ-124 new work")
			if tc.sudo == "" {
				if err := os.Chmod(sha, 0); err != nil {
					t.Fatal(err)
				}
			} else {
				d.fakeSudoScript(t, tc.sudo)
			}
			for _, args := range tc.runs {
				out, code := d.graft("", args...)
				if code == 0 || d.stateExists("test-run") {
					t.Errorf("%v: exit %d with the record unread\n%s", args, code, out)
				}
				wantLines(t, out, []string{tc.refusal, tc.unread + sha}, []string{"has no Original estimate", "no previously deployed commit recorded"})
			}
		})
	}
}

// Sudo that cannot work at all leaves the record unread before any read.
func TestDeployOriginalEstimateRefusedSudo(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("setpriv"); err != nil {
		t.Skipf("setpriv is unavailable: %v", err)
	}
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		return strings.Replace(deployConfig(state, q), "test-sha'}", "test-sha', sudo: true}", 1)
	})
	d.commitFile("projectA.txt", "feat: PROJ-123 shipped work")
	d.jira.mu.Lock()
	d.jira.unestimated = []string{"PROJ-123"}
	d.jira.mu.Unlock()
	prependSetuidSudo(t, d)
	out, code := d.exec(d.work, "", "timeout", "25s", "setpriv", "--no-new-privs", graftBin, "deploy", "check", "test")
	if code == 0 || code == 124 {
		t.Fatalf("want the refusal of sudo, exit %d:\n%s", code, out)
	}
	wantLines(t, out, []string{"outside the sandbox", "not checked: Original estimate and worklog of the work this deploy brings — closed by the refusal of sudo"},
		[]string{"has no Original estimate", "no previously deployed commit recorded"})
}

func TestDeployOriginalEstimateVersionOnly(t *testing.T) {
	t.Parallel()
	d := deployRepo(t)
	d.mustGraft("deploy", "test")
	d.jira.mu.Lock()
	d.jira.unestimated = []string{"PROJ-123"}
	d.jira.mu.Unlock()
	d.mustFixtureCommit("chore: PROJ-123 bump version")
	d.mustGraft("deploy", "test")
}

func TestDeployOriginalEstimateShallow(t *testing.T) {
	t.Parallel()
	d := deployRepo(t)
	base := d.git("rev-parse", "HEAD")
	writeFile(t, filepath.Join(d.state, "test-sha"), base+"\n")
	head := d.commitFile("projectA.txt", "feat: PROJ-123 work")
	shallow := filepath.Join(d.work, ".git", "shallow")
	writeFile(t, shallow, head+"\n")
	if out, code := d.graft("", "deploy", "test"); code == 0 || !strings.Contains(out, "incomplete history in a shallow clone") || d.stateExists("test-run") {
		t.Fatalf("incomplete incoming history: exit %d\n%s", code, out)
	}
	writeFile(t, shallow, base+"\n")
	d.mustGraft("deploy", "test")
}

func TestDeployOriginalEstimateUnreadable(t *testing.T) {
	t.Parallel()
	d := deployRepo(t)
	d.commitFile("projectA.txt", "feat: PROJ-123 first deploy")
	d.jira.setFailing()
	out, code := d.graft("", "deploy", "test")
	if code == 0 || !strings.Contains(out, "PROJ-123: cannot check Original estimate") || !strings.Contains(out, "http 500") || d.stateExists("test-run") {
		t.Fatalf("estimate read failure: exit %d\n%s", code, out)
	}
}

func TestDeployWorklogFollowingSubtask(t *testing.T) {
	t.Parallel()
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		return strings.Replace(deployConfig(state, q), "release_notes: {transitions:", "release_notes: {subtasks: true, transitions:", 1)
	})
	d.mustGraft("deploy", "test")
	d.statuses(map[string]string{"PROJ-123": "In Progress", "PROJ-124": "In Progress"}, map[string]string{"PROJ-124": "PROJ-123"})
	prev := d.stateFile("test-run")
	d.commitFile("projectA.txt", "fix: PROJ-123 work")
	d.jira.mu.Lock()
	d.jira.worklogs = map[string][]time.Time{"PROJ-124": nil}
	d.jira.mu.Unlock()
	out, code := d.graft("", "deploy", "test")
	if code == 0 || d.stateFile("test-run") != prev || !strings.Contains(out, "PROJ-124: NOT MOVED to Testing") {
		t.Fatalf("missing worklog of a following subtask: exit %d\n%s", code, out)
	}
}

func TestDeployWorklogHandover(t *testing.T) {
	t.Parallel()
	d := deployRepo(t)
	d.statuses(map[string]string{"PROJ-123": "In Progress"}, nil)
	head := d.commitFile("projectA.txt", "fix: PROJ-123 work")
	writeFile(t, filepath.Join(d.state, "test-sha"), head+"\n")
	d.jira.mu.Lock()
	d.jira.worklogs = map[string][]time.Time{"PROJ-123": nil}
	d.jira.mu.Unlock()
	out, code := d.graft("", "deploy", "handover", "test", "PROJ-123")
	if code == 0 || d.status("PROJ-123") != "In Progress" || !strings.Contains(out, "PROJ-123: NOT MOVED to Testing") {
		t.Fatalf("handover without worklog: exit %d\n%s", code, out)
	}
	d.jira.mu.Lock()
	d.jira.worklogs = nil
	d.jira.mu.Unlock()
	d.mustGraft("deploy", "handover", "test", "PROJ-123")
	if d.status("PROJ-123") != "Testing" {
		t.Fatal("handover with worklog did not move")
	}
}

// TestDeployRequireTimeOff: without the setting nothing asks for time.
func TestDeployRequireTimeOff(t *testing.T) {
	t.Parallel()
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		return strings.Replace(sweepConfig(state, q), "    require_time: true\n", "", 1)
	})
	d.git("remote", "set-head", "origin", d.git("branch", "--show-current"))
	d.mustGraft("deploy", "test")
	d.statuses(map[string]string{"PROJ-123": "In Progress", "PROJ-124": "Ready for release"}, nil)
	d.commitFile("projectA.txt", "feat: PROJ-123 PROJ-124 no time")
	d.jira.mu.Lock()
	d.jira.unestimated = []string{"PROJ-123", "PROJ-124"}
	d.jira.worklogs = map[string][]time.Time{"PROJ-123": nil, "PROJ-124": nil}
	d.jira.mu.Unlock()
	d.mustGraft("deploy", "test")
	if got := d.status("PROJ-123"); got != "Testing" {
		t.Errorf("PROJ-123 is %s after the test deploy", got)
	}
	d.mustGraft("deploy", "swept")
	d.mustGraft("deploy", "sweep", "swept", "--apply")
	if got := d.status("PROJ-124"); got != "Done" {
		t.Errorf("PROJ-124 is %s after the sweep", got)
	}
}

func TestDeployWorklogStart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		entered bool
	}{
		{"first entry", true},
		{"created in work and later assigned", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := deployRepo(t)
			d.mustGraft("deploy", "test")
			prev := d.stateFile("test-run")
			d.commitFile("projectA.txt", "feat: PROJ-123 work")
			d.statuses(map[string]string{"PROJ-123": "In Progress"}, nil)
			since := time.Date(2026, 8, 1, 8, 0, 0, 0, time.UTC)
			d.jira.mu.Lock()
			d.jira.created = map[string]time.Time{"PROJ-123": since}
			if tc.entered {
				since = since.Add(time.Hour)
				d.jira.statusMoves = map[string][]fakeStatusMove{"PROJ-123": {{at: since, from: "Open", to: "In Progress"}}}
			} else {
				d.jira.handedOver = []string{"PROJ-123"}
				d.jira.assignees = map[string]string{"PROJ-123": "reviewer"}
			}
			d.jira.mu.Unlock()
			for _, logs := range [][]time.Time{nil, {since.Add(-time.Minute)}} {
				d.jira.mu.Lock()
				d.jira.worklogs = map[string][]time.Time{"PROJ-123": logs}
				d.jira.mu.Unlock()
				out, code := d.graft("", "deploy", "test")
				if code == 0 || prev != d.stateFile("test-run") || !strings.Contains(out, "--since "+since.Format(time.RFC3339)) {
					t.Fatalf("invalid worklogs %v, exit %d\n%s", logs, code, out)
				}
			}
			d.jira.mu.Lock()
			d.jira.worklogs["PROJ-123"] = []time.Time{since.Add(time.Minute)}
			d.jira.mu.Unlock()
			out := d.mustGraft("deploy", "test")
			if d.status("PROJ-123") != "Testing" {
				t.Fatalf("logged work did not move\n%s", out)
			}
		})
	}
}
