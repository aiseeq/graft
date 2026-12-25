package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// workCase is work of PROJ-12 in the trunk and on the branch it came from,
// with what was done to it since.
type workCase struct {
	name string
	// work leaves the trunk checked out and pushed.
	work func(d *deployFixture)
	// done tells whether the target has the work once it runs the trunk;
	// why, what graft says of it when not.
	done bool
	why  string
}

var workCases = []workCase{
	{"a merge reverted against the trunk", func(d *deployFixture) {
		d.workBranch(func() {
			d.git("-c", "core.hooksPath=/dev/null", "merge", "-q", "--no-ff", "-m", "Merge branch 'work'", "work")
		})
		d.revertHead("-m", "1")
	}, false, "its work is not on "},

	{"the revert reverted, its lines changed since", func(d *deployFixture) {
		d.workBranch(func() { d.git("cherry-pick", "work") })
		d.revertHead()
		d.revertHead()
		d.writeLines("later")
		d.mustPlainCommit("feat: PROJ-90 later")
	}, true, ""},

	{"rebased, its lines changed since", func(d *deployFixture) {
		d.workBranch(func() { d.git("cherry-pick", "work") })
		d.writeLines("later")
		d.mustPlainCommit("feat: PROJ-90 later")
	}, true, ""},

	{"a revert that left a part of it", func(d *deployFixture) {
		d.writeLines("work", "more")
		d.mustPlainCommit("feat: PROJ-12 work")
		work := d.git("rev-parse", "HEAD")
		d.writeLines("line", "more")
		d.mustPlainCommit("revert: drop work\n\nThis reverts commit " + work + ".")
	}, false, "is unknown, look at it by hand: "},

	{"reverted, its file renamed since", func(d *deployFixture) {
		d.writeLines("work")
		d.mustPlainCommit("feat: PROJ-12 work")
		d.revertHead()
		d.git("mv", "lines.txt", "moved.txt")
		d.mustPlainCommit("refactor: PROJ-90 move")
	}, false, "its work is not on "},

	{"most of it reverted, its notes left", func(d *deployFixture) {
		d.write("notes.txt", "notes\n")
		d.mustPlainCommit("feat: PROJ-12 notes")
		d.writeLines("work")
		d.mustPlainCommit("feat: PROJ-12 work")
		d.revertHead()
	}, false, "the rest of it is there"},
}

// writeLines writes a file whose middle lines are given, the rest the same.
func (d *deployFixture) writeLines(middle ...string) {
	for len(middle) < 2 {
		middle = append(middle, "line")
	}
	around := strings.Repeat("line\n", 5)
	d.write("lines.txt", around+strings.Join(middle, "\n")+"\n"+around)
}

// workBranch pushes a branch with one commit, of PROJ-12 by its body, and
// takes it into the trunk, which has moved on.
func (d *deployFixture) workBranch(take func()) {
	trunk := d.git("branch", "--show-current")
	d.git("switch", "-q", "-c", "work")
	d.writeLines("work")
	d.mustPlainCommit("feat: work\n\nPROJ-12")
	d.git("push", "-q", "origin", "work")
	d.git("switch", "-q", trunk)
	d.write("other.txt", "other\n")
	d.mustPlainCommit("feat: PROJ-90 other")
	take()
}

func (d *deployFixture) revertHead(args ...string) {
	d.git(append([]string{"-c", "core.hooksPath=/dev/null", "revert", "--no-edit"}, append(args, "HEAD")...)...)
}

// run does the work and pushes the trunk.
func (tc workCase) run(d *deployFixture) {
	d.t.Helper()
	d.writeLines()
	d.mustPlainCommit("chore: lines")
	tc.work(d)
	d.git("push", "-q", "origin", d.git("branch", "--show-current"))
}

// check compares what became of PROJ-12, Ready for release before, with what
// the target has of its work.
func (tc workCase) check(d *deployFixture, out string) {
	d.t.Helper()
	want := "Ready for release"
	if tc.done {
		want = "Done"
	}
	if got := d.statusOf("PROJ-12"); got != want {
		d.t.Errorf("PROJ-12 is %s, want %s\n%s", got, want, out)
	}
	says := func(line string) bool { return strings.Contains(line, "PROJ-12") && strings.Contains(line, tc.why) }
	if !slices.ContainsFunc(strings.Split(out, "\n"), says) {
		d.t.Errorf("no line of PROJ-12 with %q:\n%s", tc.why, out)
	}
}

// followRepo is a repo whose target sub runs the trunk with the work done, of
// a subtask nothing moved.
func followRepo(t *testing.T, tc workCase) *deployFixture {
	t.Helper()
	d := deployRepo(t)
	d.statuses(map[string]string{"PROJ-10": "Ready for release", "PROJ-12": "Ready for release"}, map[string]string{"PROJ-12": "PROJ-10"})
	tc.run(d)
	d.mustGraft("deploy", "sub")
	d.pushCommits("feat: PROJ-10 parent")
	return d
}

func TestFollowGoesByTheWorkOnTheTarget(t *testing.T) {
	t.Parallel()
	for _, tc := range workCases {
		t.Run(tc.name, func(t *testing.T) {
			d := followRepo(t, tc)
			out := d.mustGraft("deploy", "sub")
			if d.statusOf("PROJ-10") != "Done" {
				t.Fatalf("the parent did not move:\n%s", out)
			}
			tc.check(d, out)
		})
	}
}

func TestSweepGoesByTheWorkOnTheTarget(t *testing.T) {
	t.Parallel()
	for _, tc := range workCases {
		t.Run(tc.name, func(t *testing.T) {
			d := sweepRepo(t)
			d.env = append(d.env, "XDG_CACHE_HOME="+t.TempDir())
			d.statuses(map[string]string{"PROJ-12": "Ready for release"}, nil)
			tc.run(d)
			d.mustGraft("deploy", "swept")
			tc.check(d, d.mustGraft("deploy", "sweep", "swept", "--apply"))
		})
	}
}

// An item closed though its work was taken out is told of, and stays.
func TestSweepTellsOfADoneItemWhoseWorkIsGone(t *testing.T) {
	t.Parallel()
	d := sweepRepo(t)
	d.env = append(d.env, "XDG_CACHE_HOME="+t.TempDir())
	d.statuses(map[string]string{"PROJ-12": "Done"}, nil)
	workCases[0].run(d)
	d.mustGraft("deploy", "swept")
	out := d.mustGraft("deploy", "sweep", "swept", "--apply")
	if got := d.statusOf("PROJ-12"); got != "Done" {
		t.Errorf("PROJ-12 is %s\n%s", got, out)
	}
	wantLines(t, out, []string{"PROJ-12 is Done, but its work is not on swept: "}, nil)
}

// The items a deploy brings go by the same answer, and deploy check foretells
// it.
func TestDeployNotesGoByTheWorkOnTheTarget(t *testing.T) {
	t.Parallel()
	for _, tc := range workCases {
		t.Run(tc.name, func(t *testing.T) {
			d := deployRepo(t)
			d.statuses(map[string]string{"PROJ-12": "Ready for release"}, nil)
			d.mustGraft("deploy", "sub")
			tc.run(d)
			if tc.why == "its work is not on " {
				tc.why = "release note for PROJ-12 not posted: this deploy only takes its work out"
			}
			preview, _ := d.graft("", "deploy", "check", "sub")
			if says := strings.Contains(preview, "PROJ-12: Ready for release → Done"); says != tc.done {
				t.Errorf("deploy check foretells a move of PROJ-12: %t, want %t\n%s", says, tc.done, preview)
			}
			if !tc.done && !strings.HasPrefix(tc.why, "release note") && !strings.Contains(preview, tc.why) {
				t.Errorf("deploy check does not say %q:\n%s", tc.why, preview)
			}
			tc.check(d, d.mustGraft("deploy", "sub"))
		})
	}
}

// Work an item got by a merge alone, no commit of it named, and taken out in
// the same deploy is not delivered, whatever of the item runs already.
func TestDeployOnlyTakesOutWorkNamedByAMerge(t *testing.T) {
	t.Parallel()
	d := deployRepo(t)
	d.writeLines()
	d.mustPlainCommit("feat: PROJ-12 first part")
	d.git("push", "-q", "origin", d.git("branch", "--show-current"))
	d.mustGraft("deploy", "sub")
	d.statuses(map[string]string{"PROJ-12": "Ready for release"}, nil)
	trunk := d.git("branch", "--show-current")
	d.git("switch", "-q", "-c", "work")
	d.writeLines("work")
	d.mustPlainCommit("fix the thing")
	d.git("switch", "-q", trunk)
	d.git("-c", "core.hooksPath=/dev/null", "merge", "-q", "--no-ff", "-m", "Merge PROJ-12 second part", "work")
	d.revertHead("-m", "1")
	d.git("push", "-q", "origin", trunk)
	out := d.mustGraft("deploy", "sub")
	if got := d.statusOf("PROJ-12"); got != "Ready for release" {
		t.Errorf("PROJ-12 is %s\n%s", got, out)
	}
	wantLines(t, out, []string{"release note for PROJ-12 not posted: this deploy only takes its work out"}, nil)
}

// In a history cut short git tells nothing of the work: the deploy goes on
// and says so.
func TestDeployInAShallowCloneLeavesTheWorkUnknown(t *testing.T) {
	t.Parallel()
	d := followRepo(t, workCases[2])
	cut := d.git("rev-parse", "HEAD~2")
	writeFile(t, filepath.Join(d.work, ".git", "shallow"), cut+"\n")
	out := d.mustGraft("deploy", "sub")
	if got := d.statusOf("PROJ-12"); got != "Ready for release" {
		t.Errorf("PROJ-12 is %s\n%s", got, out)
	}
	wantLines(t, out, []string{"PROJ-12 stays Ready for release after its parent PROJ-10: whether its work is on sub is unknown, look at it by hand: the history here is cut short, a shallow clone: git fetch --unshallow"}, nil)
}

// An item held for its comment is not handed over once its work is gone; what
// of it a branch still has keeps nothing back.
func TestHandoverGoesByTheWorkOnTheTarget(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		then   func(d *deployFixture)
		status string
		line   string
	}{
		{"taken out since", func(d *deployFixture) { d.revertHead() }, "In Progress", "graft: PROJ-12 is still held: its work is not on sub: "},
		{"taken out in part", func(d *deployFixture) {
			work := d.git("rev-parse", "HEAD")
			d.writeLines("line", "more")
			d.mustPlainCommit("revert: drop work\n\nThis reverts commit " + work + ".")
		}, "In Progress", "graft: PROJ-12 is still held: whether its work is on sub is unknown, look at it by hand: "},
		{"more on a branch", func(d *deployFixture) {
			trunk := d.git("branch", "--show-current")
			d.git("switch", "-q", "-c", "work")
			d.pushCommits("feat: PROJ-12 more")
			d.git("switch", "-q", trunk)
		}, "Testing", "graft: PROJ-12 moved to Testing\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDeployFixture(t, func(state string, q func(string) string) string {
				return strings.Replace(deployConfig(state, q), "keep_assignee_labels: [internal]}", "keep_assignee_labels: [internal], require_comment: How to check}", 1)
			})
			d.env = append(d.env, "XDG_CACHE_HOME="+t.TempDir())
			d.statuses(map[string]string{"PROJ-12": "In Progress"}, nil)
			deploy := func() string {
				d.git("push", "-q", "origin", d.git("branch", "--show-current"))
				return d.mustGraft("deploy", "sub")
			}
			d.writeLines()
			d.mustPlainCommit("chore: lines")
			deploy()
			d.writeLines("work", "more")
			d.mustPlainCommit("feat: PROJ-12 work")
			if out := deploy(); !strings.Contains(out, "PROJ-12: NOT MOVED") {
				t.Fatalf("PROJ-12 is not held:\n%s", out)
			}
			tc.then(d)
			d.jira.mu.Lock()
			d.jira.written = map[string][]fakeComment{"PROJ-12": {{author: "me", created: time.Now(), text: "How to check: run it"}}}
			d.jira.mu.Unlock()
			out := deploy()
			if got := d.statusOf("PROJ-12"); got != tc.status {
				t.Errorf("PROJ-12 is %s, want %s\n%s", got, tc.status, out)
			}
			wantLines(t, out, []string{tc.line}, nil)
		})
	}
}
