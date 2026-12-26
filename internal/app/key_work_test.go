package app

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

// workRepo is a repository whose trunk the target runs; other branches are
// known from the remote alone.
type workRepo struct {
	*withheldRepo
	withheld []string
}

// body is a file of numbered lines with some of them replaced, by number.
func body(lines map[int]string) string {
	var b strings.Builder
	for i := 1; i <= 30; i++ {
		if s, ok := lines[i]; !ok {
			fmt.Fprintf(&b, "line %d\n", i)
		} else if s != "" {
			b.WriteString(s + "\n")
		}
	}
	return b.String()
}

func (r *workRepo) lines(lines map[int]string, subject string) string {
	r.t.Helper()
	return r.commitText("work.txt", body(lines), subject)
}

func (r *workRepo) branch(name string) {
	r.t.Helper()
	r.git("checkout", "-qb", name)
}

func (r *workRepo) trunk() {
	r.t.Helper()
	r.git("checkout", "-q", "trunk")
}

// pushed keeps a branch as the remote has it and drops the local one.
func (r *workRepo) pushed(name string) {
	r.t.Helper()
	r.git("update-ref", "refs/remotes/origin/"+name, name)
	r.trunk()
}

func (r *workRepo) merge(branch, subject string) string {
	r.t.Helper()
	r.trunk()
	r.git("merge", "-q", "--no-ff", "-m", subject, branch)
	return r.head()
}

// rename moves a file or a directory as another item.
func (r *workRepo) rename(from, to string) {
	r.t.Helper()
	r.git("mv", from, to)
	r.commitAll("refactor: PROJ-9 rename")
}

// pickedWithConflict picks a commit of the remote trunk onto a target with
// other text in its place, and reverts it by the hash it has in the trunk,
// leaving left there.
func (r *workRepo) pickedWithConflict(message, left string) {
	r.t.Helper()
	r.branch("release")
	r.lines(map[int]string{5: "old"}, "chore: PROJ-9 old")
	r.trunk()
	c := r.lines(map[int]string{5: "a"}, message)
	r.git("update-ref", "refs/remotes/origin/main", "trunk")
	r.git("checkout", "-q", "release")
	r.lines(map[int]string{5: "old a"}, message+"\n\n(cherry picked from commit "+c+")")
	subject, _, _ := strings.Cut(message, "\n")
	r.lines(map[int]string{5: left}, "Revert \""+subject+"\"\n\nThis reverts commit "+c+".")
	r.git("branch", "-qf", "trunk", "release")
}

// takeOut commits the revert of revs, newest first, under a message of its own.
func (r *workRepo) takeOut(message string, revs ...string) string {
	r.t.Helper()
	r.git(append([]string{"revert", "--no-commit"}, revs...)...)
	return r.commitAll(message)
}

func (s keyWorkState) String() string {
	return [...]string{"unknown", "present", "undone", "missing"}[s]
}

type keyWorkCase struct {
	name string
	make func(r *workRepo)
	want keyWorkState
	// why says why the answer is right.
	why string
}

var keyWorkCases = []keyWorkCase{
	{"delivered", func(r *workRepo) {
		r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
	}, keyWorkPresent, "its commit is in the history of the target and nothing touched it since"},

	{"reverted", func(r *workRepo) {
		r.revert(r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a"))
	}, keyWorkUndone, "the revert left the file as it was before the work"},

	{"reverted, then other work changed the same lines", func(r *workRepo) {
		r.revert(r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a"))
		r.lines(map[int]string{5: "b"}, "feat: PROJ-9 b")
	}, keyWorkUndone, "what the other item wrote there does not bring the work back"},

	{"merge reverted against the trunk", func(r *workRepo) {
		r.branch("feature")
		r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.lines(map[int]string{5: "a2"}, "fix: PROJ-123 a2")
		r.trunk()
		r.lines(map[int]string{25: "b"}, "feat: PROJ-9 b")
		r.merge("feature", "Merge branch 'feature'")
		r.git("revert", "--no-edit", "-m", "1", "HEAD")
	}, keyWorkUndone, "the revert took out all the branch brought, both commits"},

	{"merge of several items reverted against the trunk", func(r *workRepo) {
		r.branch("feature")
		r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.lines(map[int]string{5: "b"}, "feat: PROJ-9 b")
		r.trunk()
		r.lines(map[int]string{25: "c"}, "feat: PROJ-8 c")
		r.merge("feature", "Merge branch 'feature'")
		r.git("revert", "--no-edit", "-m", "1", "HEAD")
	}, keyWorkUndone, "the merge went out whole, and the work of the item with it, though another item had changed its line in the branch"},

	{"merge reverted against its branch", func(r *workRepo) {
		r.branch("feature")
		r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.trunk()
		r.lines(map[int]string{25: "b"}, "feat: PROJ-9 b")
		r.merge("feature", "Merge branch 'feature'")
		r.git("revert", "--no-edit", "-m", "2", "HEAD")
	}, keyWorkPresent, "such a revert takes out what the trunk brought and leaves the work of the branch"},

	{"trunk work taken out by a merge reverted against its branch", func(r *workRepo) {
		r.branch("feature")
		r.lines(map[int]string{25: "b"}, "feat: PROJ-9 b")
		r.trunk()
		r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.merge("feature", "Merge branch 'feature'")
		r.git("revert", "--no-edit", "-m", "2", "HEAD")
	}, keyWorkUndone, "the revert took out the trunk's side of the merge, where the work was"},

	{"reverted merge put back", func(r *workRepo) {
		r.branch("feature")
		r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.lines(map[int]string{5: "a2"}, "fix: PROJ-123 a2")
		r.trunk()
		r.lines(map[int]string{25: "b"}, "feat: PROJ-9 b")
		r.merge("feature", "Merge branch 'feature'")
		r.git("revert", "--no-edit", "-m", "1", "HEAD")
		r.revert("HEAD")
		r.lines(map[int]string{5: "c", 25: "b"}, "feat: PROJ-9 c")
	}, keyWorkPresent, "the second revert brought the branch back, and later work built on it"},

	{"revert of a merge names the parent it kept", func(r *workRepo) {
		r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.branch("feature")
		r.lines(map[int]string{5: "b"}, "feat: PROJ-9 b")
		r.merge("feature", "Merge branch 'feature'")
		r.git("revert", "--no-edit", "-m", "1", "HEAD")
		r.lines(map[int]string{5: "c"}, "feat: PROJ-8 c")
	}, keyWorkPresent, "git names the commit the merge was put onto as the one it goes back to, not as one it reverts"},

	{"merge reverted against the trunk that had the work", func(r *workRepo) {
		r.branch("feature")
		r.lines(map[int]string{25: "b"}, "feat: PROJ-9 b")
		r.trunk()
		r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.merge("feature", "Merge branch 'feature'")
		r.git("revert", "--no-edit", "-m", "1", "HEAD")
		r.lines(map[int]string{5: "c"}, "feat: PROJ-8 c")
	}, keyWorkPresent, "the revert went back to the trunk as it was, with the work"},

	{"merge reverted against the trunk that had the work, without a word of it", func(r *workRepo) {
		r.branch("feature")
		r.lines(map[int]string{25: "b"}, "feat: PROJ-9 b")
		r.trunk()
		r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		m := r.merge("feature", "Merge branch 'feature'")
		r.git("revert", "--no-commit", "-m", "1", "HEAD")
		r.commitAll("revert: the merge\n\nThis reverts commit " + m + ".")
		r.lines(map[int]string{5: "c"}, "feat: PROJ-8 c")
	}, keyWorkPresent, "the trees show which side the revert went back to"},

	{"merge reverted with a rest left, onto the work it was merged into", func(r *workRepo) {
		r.branch("feature")
		r.lines(map[int]string{25: "b", 28: "b"}, "feat: PROJ-9 b")
		r.trunk()
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		m := r.merge("feature", "Merge branch 'feature'")
		r.lines(map[int]string{5: "a", 28: "b"}, "revert: the merge\n\nThis reverts commit "+m+", reversing\nchanges made to "+c+".")
		r.lines(map[int]string{5: "c", 28: "b"}, "feat: PROJ-8 c")
	}, keyWorkPresent, "git names the parent the revert left alone, not only what it took out"},

	{"reverted, after a merge that names the item brought it with other work", func(r *workRepo) {
		r.branch("feature")
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.lines(map[int]string{5: "a", 25: "b"}, "feat: PROJ-9 b")
		r.trunk()
		r.merge("feature", "Merge PROJ-123 and more")
		r.revert(c)
	}, keyWorkUndone, "what is left of the merge is the work of the other item"},

	{"revert reverted", func(r *workRepo) {
		r.revert(r.lines(map[int]string{5: "a"}, "feat: a\n\nPROJ-123"))
		r.revert("HEAD")
	}, keyWorkPresent, "the work is back, though only the first message names the item"},

	{"revert reverted, then rewritten", func(r *workRepo) {
		r.revert(r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a"))
		r.revert("HEAD")
		r.lines(map[int]string{5: "b"}, "feat: PROJ-9 b")
	}, keyWorkPresent, "the work came back before other work changed it"},

	{"revert reverted in part", func(r *workRepo) {
		r.revert(r.lines(map[int]string{5: "a", 25: "a"}, "feat: PROJ-123 a"))
		r.lines(map[int]string{5: "a"}, "revert: bring a back\n\nThis reverts commit "+r.head()+".")
	}, keyWorkUnknown, "half of the work came back"},

	{"three reverts titled alike", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		for i := range 3 {
			c = r.takeOut(fmt.Sprintf("revert: PROJ-123 step %d\n\nThis reverts commit %s.", i, c), c)
		}
		r.lines(map[int]string{5: "b"}, "feat: PROJ-9 b")
	}, keyWorkUndone, "out, back and out again: the last one stands"},

	{"revert names a hash nobody knows", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.takeOut("Revert \"feat: PROJ-123 a\"\n\nThis reverts commit "+strings.Repeat("d", 40)+".", c)
	}, keyWorkUndone, "the trees show what the revert took out, whatever hash it names"},

	{"revert with an unknown hash that left another tree", func(r *workRepo) {
		r.lines(map[int]string{5: "a", 6: "a"}, "feat: PROJ-123 a")
		r.lines(map[int]string{6: "a"}, "Revert \"feat: PROJ-123 a\"\n\nThis reverts commit "+strings.Repeat("d", 40)+".")
	}, keyWorkUnknown, "the revert is about the item, and part of the work is still there"},

	{"revert of a commit nobody knows, the only one to name the item", func(r *workRepo) {
		r.lines(map[int]string{5: "a"}, "feat: a without a key")
		r.takeOut("revert: PROJ-123 a\n\nThis reverts commit "+strings.Repeat("d", 40)+".", r.head())
	}, keyWorkUnknown, "whose work it took out nobody can tell here"},

	{"revert that names no hash", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.takeOut("revert: PROJ-123 not in this release", c)
	}, keyWorkUndone, "the trees show what the revert took out"},

	{"revert that names neither a known hash nor an item", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.takeOut("revert: back to what worked\n\nThis reverts commit "+strings.Repeat("d", 40)+".", c)
	}, keyWorkUndone, "the trees show what the revert took out, whatever it does not say"},

	{"one commit of two reverted without a hash", func(r *workRepo) {
		r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		d := r.lines(map[int]string{5: "a", 25: "b"}, "feat: PROJ-123 b")
		r.lines(map[int]string{5: "c", 25: "b"}, "feat: PROJ-9 c")
		r.takeOut("revert: PROJ-123 b", d)
	}, keyWorkUnknown, "a part of the work is out, and whether the rest is enough only a person can tell"},

	{"one commit of two reverted, the other undone by later work", func(r *workRepo) {
		r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.lines(nil, "feat: PROJ-9 no a")
		d := r.lines(map[int]string{25: "b"}, "feat: PROJ-123 b")
		r.takeOut("revert: PROJ-123 b", d)
	}, keyWorkUnknown, "a part of the work is out, and whether the rest is enough only a person can tell"},

	{"two commits reverted by one", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		d := r.lines(map[int]string{5: "a2"}, "fix: PROJ-123 a2")
		r.takeOut("revert: PROJ-123 not in this release", d, c)
	}, keyWorkUndone, "neither alone gives the tree of the revert, both together do"},

	{"one commit of two reverted", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.lines(map[int]string{5: "a", 25: "b"}, "feat: PROJ-123 b")
		r.revert(c)
	}, keyWorkUnknown, "a part of the work is out, and whether the rest is enough only a person can tell"},

	{"reverted on another branch alone", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.branch("release")
		r.revert(c)
		r.pushed("release")
	}, keyWorkPresent, "the target does not run the branch that took it out"},

	{"two of its commits reverted in one, the third by itself", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		d := r.commitText("other.txt", "b\n", "feat: PROJ-123 b")
		e := r.lines(map[int]string{5: "a", 25: "c"}, "feat: PROJ-123 c")
		r.takeOut("revert: PROJ-123 lines", e, c)
		r.revert(d)
	}, keyWorkUndone, "what one revert took out together is told apart from the file it did not touch"},

	{"reverted in part", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a", 25: "a"}, "feat: PROJ-123 a")
		r.lines(map[int]string{25: "a"}, "revert: PROJ-123 a\n\nThis reverts commit "+c+".")
	}, keyWorkUnknown, "half of the work is there, and only a person can tell whether that half is the item"},

	{"revert resolved by hand over later work", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.lines(map[int]string{5: "a and b"}, "feat: PROJ-9 b")
		r.lines(map[int]string{5: "b"}, "revert: PROJ-123 a\n\nThis reverts commit "+c+".")
	}, keyWorkUnknown, "git cannot tell what a clean revert would leave there"},

	{"revert that changes nothing", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.git("commit", "-q", "--allow-empty", "-m", "revert: PROJ-123 a\n\nThis reverts commit "+c+".")
		r.lines(map[int]string{5: "b"}, "feat: PROJ-9 b")
	}, keyWorkUnknown, "the revert names the work, and the trees do not show what became of it"},

	{"revert of another item in the same file", func(r *workRepo) {
		r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		c := r.lines(map[int]string{5: "a", 25: "b"}, "feat: PROJ-9 b")
		r.revert(c)
		r.lines(map[int]string{5: "c"}, "feat: PROJ-8 c")
	}, keyWorkPresent, "the revert took out the work of the other item alone"},

	{"another item reverted with conflicts in the version file alone", func(r *workRepo) {
		r.commitText("VERSION", "1.0.0\n", "chore: version")
		r.writePath("VERSION", new("1.0.1\n"))
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.commitText("VERSION", "1.0.2\n", "chore: version")
		r.writePath("VERSION", new("1.0.3\n"))
		r.lines(nil, "revert: PROJ-123 a\n\nThis reverts commit "+c+".")
	}, keyWorkUndone, "every commit writes the version file, which says nothing of the work"},

	{"the item was to revert other work", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-9 a")
		r.takeOut("revert: PROJ-123 drop a\n\nThis reverts commit "+c+".", c)
	}, keyWorkPresent, "taking the other work out is what the item was for, and it is out"},

	{"the item was to revert other work, and was reverted", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-9 a")
		c = r.takeOut("revert: PROJ-123 drop a\n\nThis reverts commit "+c+".", c)
		r.revert(c)
	}, keyWorkUndone, "the other work is back"},

	{"reverted, then something else under the same message", func(r *workRepo) {
		r.commitText("other.txt", "b\n", "feat: PROJ-9 b")
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		message := "revert: PROJ-123 a\n\nThis reverts commit " + c + "."
		r.takeOut(message, c)
		r.commitPath("other.txt", nil, message)
	}, keyWorkUndone, "a revert that names the work is no work of the item, whatever it changes"},

	{"reverted, then done anew", func(r *workRepo) {
		r.revert(r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a"))
		r.lines(map[int]string{5: "a3"}, "feat: PROJ-123 a, second try")
	}, keyWorkUnknown, "whether the second try has all of the first only a person can tell"},

	{"rebased, then its lines changed by the next commit", func(r *workRepo) {
		r.commitText("VERSION", "1.0.0\n", "chore: version")
		r.branch("feature")
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		d := r.lines(map[int]string{5: "a2"}, "fix: PROJ-123 a2")
		r.pushed("feature")
		r.lines(map[int]string{25: "b"}, "feat: PROJ-9 b")
		for i, s := range []string{c, d} {
			r.git("cherry-pick", s)
			r.writePath("VERSION", new(fmt.Sprintf("1.0.%d\n", i+1)))
			r.git("add", "-A")
			r.git("commit", "-q", "--amend", "--no-edit")
		}
	}, keyWorkPresent, "the trunk has both patches under new hashes, and only the version file differs"},

	{"rebased onto a trunk that changed the lines around", func(r *workRepo) {
		r.branch("feature")
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.pushed("feature")
		r.lines(map[int]string{4: "b"}, "feat: PROJ-9 b")
		r.lines(map[int]string{4: "b", 5: "a"}, "feat: PROJ-123 a")
		r.git("commit", "-q", "--amend", "--reuse-message", c) // a rebase keeps the author and the date
		r.lines(map[int]string{4: "b", 5: "c"}, "feat: PROJ-8 c")
	}, keyWorkPresent, "the change is the same, only the line above it is another"},

	{"rebased, then reverted", func(r *workRepo) {
		r.branch("feature")
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.pushed("feature")
		r.lines(map[int]string{25: "b"}, "feat: PROJ-9 b")
		r.git("cherry-pick", c)
		r.revert("HEAD")
	}, keyWorkUndone, "the commit left on the branch is the one that was taken out, not work still to come"},

	{"rebased, then reverted by the old hash with a rest left", func(r *workRepo) {
		r.branch("feature")
		c := r.lines(map[int]string{5: "a", 6: "a"}, "feat: PROJ-123 a")
		r.pushed("feature")
		r.lines(map[int]string{25: "b"}, "feat: PROJ-9 b")
		r.git("cherry-pick", c)
		r.lines(map[int]string{6: "a", 25: "b"}, "revert: drop a\n\nThis reverts commit "+c+".")
	}, keyWorkUnknown, "the old hash names the same patch, and part of it is still there"},

	{"a pick for a release, the picked one on the target", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.git("switch", "-q", "-c", "release", c+"^")
		r.lines(map[int]string{5: "a for the release"}, "feat: PROJ-123 a\n\n(cherry picked from commit "+c+")")
		r.pushed("release")
	}, keyWorkPresent, "the pick names the commit the target has"},
	{"picked with a conflict resolved", func(r *workRepo) {
		r.branch("feature")
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.pushed("feature")
		r.lines(map[int]string{5: "b"}, "feat: PROJ-9 b")
		r.lines(map[int]string{5: "a and b"}, "feat: PROJ-123 a\n\n(cherry picked from commit "+c+")")
	}, keyWorkPresent, "the pick names the commit it took"},

	{"squashed into a commit of another title", func(r *workRepo) {
		r.branch("feature")
		r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.pushed("feature")
		r.lines(map[int]string{5: "a", 25: "b"}, "feat: all of the branch")
	}, keyWorkPresent, "putting the commit onto the target changes nothing"},

	{"rebased with something left behind", func(r *workRepo) {
		r.branch("feature")
		r.lines(map[int]string{5: "a", 6: "a"}, "feat: PROJ-123 a")
		r.pushed("feature")
		r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
	}, keyWorkMissing, "the branch has a line the trunk never got"},

	{"nowhere in the trunk", func(r *workRepo) {
		r.lines(map[int]string{25: "b"}, "feat: PROJ-123 b")
		r.branch("feature")
		r.lines(map[int]string{5: "a", 25: "b"}, "feat: PROJ-123 a")
		r.pushed("feature")
	}, keyWorkMissing, "one commit of the item is on its branch alone"},

	{"withheld", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.withheld = []string{c}
	}, keyWorkUndone, "the target's own record says it does not run the commit"},

	{"withheld, but also there under another hash", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.revert(c)
		r.git("cherry-pick", c)
		r.withheld = []string{c}
	}, keyWorkPresent, "the record names one commit, and the second one runs"},

	{"rewritten by later work of another item", func(r *workRepo) {
		r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.lines(map[int]string{5: "b"}, "refactor: PROJ-9 b")
	}, keyWorkPresent, "the work was delivered, and the next item went on from it"},

	{"removed by later work of another item", func(r *workRepo) {
		r.commitText("banner.txt", "sale\n", "feat: PROJ-123 banner")
		r.commitPath("banner.txt", nil, "feat: PROJ-9 the sale is over")
	}, keyWorkPresent, "nobody reverted the work: it was delivered and then retired"},

	{"reverted on a branch, there from another", func(r *workRepo) {
		r.branch("release")
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.revert(c)
		r.trunk()
		r.lines(map[int]string{25: "b"}, "feat: PROJ-9 b")
		r.git("cherry-pick", c)
		r.git("merge", "-q", "-m", "Merge branch 'release'", "release")
		r.lines(map[int]string{5: "c", 25: "b"}, "feat: PROJ-8 c")
	}, keyWorkPresent, "the revert is not a descendant of the trunk's commit and took nothing out of the trunk"},

	{"reverted on a release branch merged back with the trunk's tree kept", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.branch("release")
		r.revert(c)
		r.trunk()
		r.git("merge", "-q", "-s", "ours", "-m", "chore: release merged back", "release")
		r.lines(map[int]string{5: "b"}, "feat: PROJ-9 b")
	}, keyWorkPresent, "the revert is in the history of the trunk, but the merge left the work where it was"},

	{"reverted on a branch merged as git merges", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.branch("undo")
		r.revert(c)
		r.trunk()
		r.lines(map[int]string{5: "a", 25: "b"}, "feat: PROJ-9 b")
		r.merge("undo", "Merge branch 'undo'")
		r.lines(map[int]string{5: "c", 25: "b"}, "feat: PROJ-8 c")
	}, keyWorkUndone, "the merge brought the revert into the trunk"},

	{"reverted, then a branch from before the revert merged", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.branch("feature")
		r.commitText("other.txt", "b\n", "feat: PROJ-9 b")
		r.trunk()
		r.revert(c)
		r.merge("feature", "Merge branch 'feature'")
		r.lines(map[int]string{5: "c"}, "feat: PROJ-8 c")
	}, keyWorkUndone, "the branch had the work only as the trunk it started from"},

	{"reverted, then a branch that built on the work merged with the trunk's tree kept", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.branch("feature")
		r.lines(map[int]string{5: "a and b"}, "feat: PROJ-9 b")
		r.trunk()
		r.revert(c)
		r.git("merge", "-q", "-s", "ours", "-m", "Merge branch 'feature'", "feature")
		r.lines(map[int]string{5: "c"}, "feat: PROJ-8 c")
	}, keyWorkUndone, "the trunk was without the work, and the merge left it so"},

	{"reverted on a branch whose merge was changed by hand", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.branch("undo")
		r.revert(c)
		r.trunk()
		r.lines(map[int]string{5: "a", 25: "b"}, "feat: PROJ-9 b")
		r.git("merge", "-q", "--no-commit", "--no-ff", "undo")
		r.lines(map[int]string{5: "a, but less", 25: "b"}, "Merge branch 'undo'")
	}, keyWorkUnknown, "whoever merged put back a part of what git took out"},

	{"reverted on a branch merged by hand", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.branch("undo")
		r.revert(c)
		r.trunk()
		r.lines(map[int]string{5: "a and b"}, "feat: PROJ-9 b")
		r.git("merge", "-q", "-s", "ours", "--no-commit", "undo")
		r.lines(map[int]string{5: "b"}, "Merge branch 'undo'")
	}, keyWorkUnknown, "whoever merged decided what stays, and the trees do not tell what"},

	{"reverted on a branch, a file built on since kept in the merge", func(r *workRepo) {
		r.writePath("new.txt", new("a\n"))
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.branch("undo")
		r.revert(c)
		r.trunk()
		r.commitText("new.txt", "a and b\n", "feat: PROJ-9 b")
		r.git("merge", "-q", "-s", "ours", "--no-commit", "undo")
		r.lines(nil, "Merge branch 'undo'")
	}, keyWorkUnknown, "git left the file to whoever merged, and it stayed"},

	{"version files alone", func(r *workRepo) {
		r.commitText("VERSION", "1.0.1\n", "chore: PROJ-123 version")
	}, keyWorkPresent, "the whole item is a version, and it is in"},

	{"named by a merge that brings nothing", func(r *workRepo) {
		r.branch("feature")
		r.git("commit", "-q", "--allow-empty", "-m", "chore: nothing")
		r.merge("feature", "Merge branch 'feature' of PROJ-123")
	}, keyWorkUnknown, "there is no work to be on the target"},

	{"named by a merge with work and by an empty one", func(r *workRepo) {
		r.branch("feature")
		r.lines(map[int]string{5: "a"}, "feat: a")
		r.merge("feature", "feat: PROJ-123 a")
		r.branch("empty")
		r.git("commit", "-q", "--allow-empty", "-m", "chore: nothing")
		r.merge("empty", "chore: PROJ-123 sync")
	}, keyWorkPresent, "the first merge brought the work"},

	{"named by a merge alone, reverted", func(r *workRepo) {
		r.branch("feature")
		r.lines(map[int]string{5: "a"}, "feat: a")
		r.merge("feature", "feat: PROJ-123 a")
		r.git("revert", "--no-edit", "-m", "1", "HEAD")
	}, keyWorkUndone, "the revert took out what the merge brought"},

	{"reverted, with an empty commit left", func(r *workRepo) {
		r.revert(r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a"))
		r.git("commit", "-q", "--allow-empty", "-m", "chore: PROJ-123 rebuild")
	}, keyWorkUndone, "an empty commit is no work"},

	{"reverted, with docs left", func(r *workRepo) {
		r.commitText("docs/a.md", "a\n", "docs: PROJ-123 a")
		r.revert(r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a"))
	}, keyWorkUnknown, "the target ignores docs, but whether they are the item only a person can tell"},

	{"reverted, with a version bump left", func(r *workRepo) {
		r.revert(r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a"))
		r.commitText("VERSION", "1.0.1\n", "chore: PROJ-123 version")
	}, keyWorkUndone, "a version bump goes with any commit"},

	{"deletion reverted, then the file changed", func(r *workRepo) {
		r.commitText("old.txt", "old\n", "feat: PROJ-9 old")
		r.writePath("old.txt", nil)
		r.revert(r.commitAll("refactor: PROJ-123 no old"))
		r.commitText("old.txt", "newer\n", "feat: PROJ-9 newer")
	}, keyWorkUndone, "the file is back, and changed since"},

	{"squashed together with a version since moved on", func(r *workRepo) {
		r.commitText("VERSION", "1.0.0\n", "chore: version")
		r.branch("feature")
		r.writePath("VERSION", new("1.0.1\n"))
		r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.pushed("feature")
		r.commitText("VERSION", "1.0.2\n", "chore: version")
		r.lines(map[int]string{5: "a", 25: "b"}, "feat: PROJ-9 b")
	}, keyWorkPresent, "only the version differs, and each release writes its own"},

	{"done twice, and reverted on one of the branches", func(r *workRepo) {
		r.branch("feature")
		r.revert(r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a"))
		r.lines(map[int]string{25: "b"}, "feat: PROJ-9 b")
		r.trunk()
		r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a for the trunk")
		r.merge("feature", "Merge branch 'feature'")
		r.lines(map[int]string{5: "c", 25: "b"}, "feat: PROJ-9 c")
	}, keyWorkPresent, "the revert came from a branch that never had the commit of the trunk"},

	{"docs alone", func(r *workRepo) {
		r.commitText("docs/a.md", "a\n", "docs: PROJ-123 a")
	}, keyWorkPresent, "the whole item is files the target ignores, and they are in"},

	{"the longer key of another item", func(r *workRepo) {
		r.lines(map[int]string{5: "a"}, "feat: PROJ-1234 a")
	}, keyWorkUnknown, "PROJ-1234 is another item, and PROJ-123 has no commit"},

	{"first commit of the repository, reverted", func(r *workRepo) {
		r.git("checkout", "-q", "--orphan", "fresh")
		r.git("rm", "-rfq", ".")
		c := r.commitText("only.txt", "a\n", "feat: PROJ-123 a")
		r.revert(c)
		r.git("branch", "-qf", "trunk")
		r.trunk()
	}, keyWorkUndone, "a commit without a parent is reverted to an empty tree"},

	{"on a branch alone, its file renamed on the target", func(r *workRepo) {
		r.branch("feature")
		r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.pushed("feature")
		r.rename("work.txt", "moved.txt")
	}, keyWorkMissing, "putting the commit onto the target changes the file under its new name"},

	{"on a branch alone, a new file of a directory renamed on the target", func(r *workRepo) {
		r.commitText("pkg/a.txt", body(nil), "feat: PROJ-9 a")
		r.commitText("pkg/b.txt", body(map[int]string{1: "b"}), "feat: PROJ-9 b")
		r.branch("feature")
		r.commitText("pkg/new.txt", "new\n", "feat: PROJ-123 new")
		r.pushed("feature")
		r.rename("pkg", "lib")
	}, keyWorkMissing, "the target has no such file in either directory"},

	{"reverted, then its file renamed", func(r *workRepo) {
		r.revert(r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a"))
		r.rename("work.txt", "moved.txt")
	}, keyWorkUndone, "the rename does not bring the work back"},

	{"its file renamed, then reverted", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.rename("work.txt", "moved.txt")
		r.revert(c)
	}, keyWorkUndone, "git takes the change out of the file under its new name, and so did the revert"},

	{"its file renamed, then reverted without a hash", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.rename("work.txt", "moved.txt")
		r.takeOut("revert: PROJ-123 a", c)
	}, keyWorkUndone, "what the revert took out is told by the trees, not by the names of files"},

	{"its file renamed, then reverted by hand with a rest left", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a", 25: "b"}, "feat: PROJ-123 a")
		r.rename("work.txt", "moved.txt")
		r.commitText("moved.txt", body(map[int]string{25: "b"}), "revert: PROJ-123 a\n\nThis reverts commit "+c+".")
	}, keyWorkUnknown, "a revert that names the work took out something of it"},

	{"reverted on a release branch, its file renamed in the trunk, merged back", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.branch("release")
		r.revert(c)
		r.trunk()
		r.rename("work.txt", "moved.txt")
		r.merge("release", "Merge branch 'release'")
	}, keyWorkUndone, "git took the revert into the file under its new name"},

	{"the same line in a second place, on a branch alone", func(r *workRepo) {
		r.commitText("flags.yaml", "a:\n  enabled: false\nb:\n  enabled: false\n", "feat: PROJ-9 flags")
		r.commitText("flags.yaml", "a:\n  enabled: true\nb:\n  enabled: false\n", "feat: PROJ-123 a")
		r.branch("feature")
		r.commitText("flags.yaml", "a:\n  enabled: true\nb:\n  enabled: true\n", "feat: PROJ-123 b")
		r.pushed("feature")
	}, keyWorkMissing, "the lines are the same, the commit and the place are not"},

	{"on a branch alone, another item did the same and went on", func(r *workRepo) {
		flags := func(a, b, subject string) { r.commitText("flags.yaml", "a:\n  on: "+a+"\nb:\n  on: "+b+"\n", subject) }
		flags("no", "no", "feat: PROJ-9 flags")
		r.branch("feature")
		flags("no", "yes", "feat: PROJ-123 b")
		r.pushed("feature")
		flags("no", "yes", "feat: PROJ-9 b")
		flags("yes", "yes", "feat: PROJ-123 a")
		flags("yes", "maybe", "feat: PROJ-9 b again")
	}, keyWorkMissing, "the commit with the same line found the other place already so"},

	{"a commit there, one reverted, one on a branch alone", func(r *workRepo) {
		r.commitText("other.txt", "first\n", "feat: PROJ-123 first part")
		r.revert(r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a"))
		r.branch("feature")
		r.lines(map[int]string{25: "b"}, "feat: PROJ-123 b")
		r.pushed("feature")
	}, keyWorkUnknown, "that more is to come does not hide what was taken out"},

	{"picked with a conflict, then reverted by the hash of the picked one", func(r *workRepo) {
		r.pickedWithConflict("feat: a\n\nPROJ-123", "old")
	}, keyWorkUndone, "the revert means the pick, and left what was before it"},

	{"picked with a conflict, then reverted by the hash of the picked one with a rest left", func(r *workRepo) {
		r.pickedWithConflict("feat: PROJ-123 a", "line 5")
	}, keyWorkUnknown, "the revert means the pick, and left another tree"},

	{"taken back to a release with the work of others, without a word of it", func(r *workRepo) {
		r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.lines(map[int]string{5: "a", 25: "b"}, "feat: PROJ-9 b")
		r.lines(nil, "Revert to release 1.0")
	}, keyWorkUnknown, "the revert says nothing of what it took out, and the work is gone from its tree"},

	{"taken back to a release after others changed the line beside, without a word of it", func(r *workRepo) {
		r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.lines(map[int]string{5: "a", 6: "b"}, "feat: PROJ-9 b")
		r.lines(nil, "Revert to release 1.0")
	}, keyWorkUnknown, "before the revert git could not make the change anew, after it can"},

	{"a revert of others without a word of it, the work left whole", func(r *workRepo) {
		r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.lines(map[int]string{5: "a", 24: "b", 26: "c"}, "feat: PROJ-9 b")
		r.lines(map[int]string{5: "a", 24: "d"}, "Revert to what worked")
		r.lines(map[int]string{5: "e", 24: "d"}, "feat: PROJ-8 e")
	}, keyWorkPresent, "what the revert left has as much of the work as there was before it"},

	{"reverted in capitals", func(r *workRepo) {
		c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
		r.takeOut("REVERT: PROJ-123 a", c)
	}, keyWorkUndone, "the case of the word tells nothing"},

	{"more of it named by a merge alone, and that reverted", func(r *workRepo) {
		r.commitText("other.txt", "first\n", "feat: PROJ-123 first part")
		r.branch("feature")
		r.lines(map[int]string{5: "a"}, "fix the thing")
		r.merge("feature", "Merge PROJ-123 second part")
		r.git("revert", "--no-edit", "-m", "1", "HEAD")
	}, keyWorkUnknown, "a part of the work is out, and whether the rest is enough only a person can tell"},
}

func (tc keyWorkCase) repo(t *testing.T) (*workRepo, *deployRun) {
	t.Helper()
	r := &workRepo{withheldRepo: newEmptyWithheldRepo(t)}
	r.git("checkout", "-qb", "trunk")
	r.lines(nil, "base")
	tc.make(r)
	r.git("update-ref", "refs/remotes/origin/trunk", "trunk")
	cfg := &config.Config{Version: config.Version{Mode: config.ModeFile, File: "VERSION"}}
	cfg.ReleaseNotes = &config.ReleaseNotes{Jira: &config.JiraNotes{ProjectKeys: []string{"PROJ"}}}
	return r, &deployRun{repo: r.repo, cfg: cfg, name: "prod", head: r.git("rev-parse", "trunk"), withheld: r.withheld,
		target: &config.DeployTarget{ApprovedRelease: &config.ApprovedRelease{Ignore: []*regexp.Regexp{regexp.MustCompile(`^docs/`)}}}}
}

func TestKeyWorkOnTarget(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	for _, tc := range keyWorkCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, run := tc.repo(t)
			got := keyWorkOnTarget(context.Background(), run, run.head, run.withheld, []string{"PROJ-123"})
			if work := got["PROJ-123"]; work.state != tc.want || work.why == "" {
				t.Errorf("the work is %s (%s), want %s: %s\n%s", work.state, work.why, tc.want, tc.why, r.git("log", "--graph", "--oneline", "--all"))
			}
		})
	}
}

func plainWorkRepo(t *testing.T) (*workRepo, *deployRun) {
	t.Helper()
	return keyWorkCase{make: func(*workRepo) {}}.repo(t)
}

func TestKeyWorkOnTargetGivesTheReason(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	r, run := plainWorkRepo(t)
	c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
	r.revert(c)
	got := keyWorkOnTarget(context.Background(), run, r.head(), nil, []string{"PROJ-123", "PROJ-9"})
	want := gitx.Short(c) + " is taken out by " + gitx.Short(r.head())
	if work := got["PROJ-123"]; work.state != keyWorkUndone || work.why != want {
		t.Errorf("the reverted work is %s (%s), want undone (%s)", work.state, work.why, want)
	}
	if got["PROJ-9"].state != keyWorkUnknown {
		t.Errorf("an item without a commit is %s, want unknown", got["PROJ-9"].state)
	}
}

func TestKeyWorkOnTargetReadsAttributedCommits(t *testing.T) {
	r, run := plainWorkRepo(t)
	c := r.lines(map[int]string{5: "a"}, "feat: a without a key")
	run.target.ApprovedRelease = &config.ApprovedRelease{Attributed: map[string]config.Attribution{c: {Commit: c, Item: "PROJ-123"}}}
	got := keyWorkOnTarget(context.Background(), run, c, nil, []string{"PROJ-123"})
	if work := got["PROJ-123"]; work.state != keyWorkPresent {
		t.Errorf("the work of an attributed commit is %s (%s), want present", work.state, work.why)
	}
}

func TestKeyWorkOnTargetDoesNotKnowAnUnknownCommit(t *testing.T) {
	_, run := plainWorkRepo(t)
	for head, want := range map[string]string{strings.Repeat("d", 40): "is unknown here", "": "is not recorded"} {
		if got := keyWorkOnTarget(context.Background(), run, head, nil, []string{"PROJ-123"})["PROJ-123"]; got.state != keyWorkUnknown || !strings.Contains(got.why, want) {
			t.Errorf("a target on commit %q is %s (%s), want unknown: %s", head, got.state, got.why, want)
		}
	}
}

func TestKeyWorkOnTargetDoesNotKnowWhenGitFails(t *testing.T) {
	r, run := plainWorkRepo(t)
	c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
	r.lines(map[int]string{5: "a", 25: "b"}, "feat: PROJ-9 b")
	tree := r.git("rev-parse", c+"^{tree}")
	if err := os.Remove(filepath.Join(run.repo.CommonDir, "objects", tree[:2], tree[2:])); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"PROJ-123", "PROJ-9"} {
		work := keyWorkOnTarget(context.Background(), run, r.head(), nil, []string{key})[key]
		if work.state != keyWorkUnknown || !strings.Contains(work.why, "git diff-tree") {
			t.Errorf("%s without a tree in the repository is %s (%s), want unknown", key, work.state, work.why)
		}
	}
}

// What goes out for a check is not known to be nothing when git fails.
func TestEstimateRefusesWhenTheWorkCannotBeRead(t *testing.T) {
	r, run := plainWorkRepo(t)
	run.prev = r.head()
	run.head = r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
	if keys, err := estimateKeys(context.Background(), run, true); err != nil || !slices.Equal(keys, []string{"PROJ-123"}) {
		t.Fatalf("what goes out is %v, %v; want PROJ-123", keys, err)
	}
	run.histories = nil
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if keys, err := estimateKeys(ctx, run, true); err == nil || !strings.Contains(err.Error(), "what of PROJ-123 goes out is unknown: ") {
		t.Errorf("with git stopped it is %v, %v; want a refusal with the reason", keys, err)
	}
}

func TestKeyWorkOnTargetRunsGitAsOftenOnALongHistory(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	runs := func(reverts int) int {
		r, run := plainWorkRepo(t)
		var keys []string
		for i := range reverts {
			keys = append(keys, fmt.Sprintf("PROJ-%d", i))
			r.revert(r.lines(map[int]string{5: "a"}, "feat: "+keys[i]+" a"))
		}
		trace := filepath.Join(t.TempDir(), "trace")
		t.Setenv("GIT_TRACE", trace)
		keyWorkOnTarget(context.Background(), run, r.head(), nil, keys)
		t.Setenv("GIT_TRACE", "0")
		data, err := os.ReadFile(trace)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(data), "trace: built-in: git ")
	}
	if few, many := runs(1), runs(12); few == 0 || few != many {
		t.Errorf("one revert took %d runs of git, twelve took %d", few, many)
	}
}

func TestKeyWorkOnTargetDoesNotKnowInAShallowClone(t *testing.T) {
	r, run := plainWorkRepo(t)
	c := r.lines(map[int]string{5: "a"}, "feat: PROJ-123 a")
	if err := os.WriteFile(filepath.Join(run.repo.CommonDir, "shallow"), []byte(c+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	work := keyWorkOnTarget(context.Background(), run, c, nil, []string{"PROJ-123"})["PROJ-123"]
	if work.state != keyWorkUnknown || !strings.Contains(work.why, "git fetch --unshallow") {
		t.Errorf("a history cut short is %s (%s), want unknown", work.state, work.why)
	}
	if work.commits[c] != commitUnsure {
		t.Errorf("the commit the history is cut at is %v, want unsure", work.commits[c])
	}
}

func TestKeyWorkOnTargetTellsOfEachCommit(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	r, run := plainWorkRepo(t)
	kept := r.lines(map[int]string{25: "b"}, "feat: PROJ-123 b")
	c := r.lines(map[int]string{5: "a", 25: "b"}, "feat: PROJ-123 a")
	r.revert(c)
	first := r.head()
	r.revert(first)
	back := r.head()
	r.revert(back)
	last := r.head()
	fates := func(head string) map[string]commitFate {
		return keyWorkOnTarget(context.Background(), run, head, nil, []string{"PROJ-123"})["PROJ-123"].commits
	}
	for _, tc := range []struct {
		head string
		want map[string]commitFate
	}{
		{first, map[string]commitFate{kept: commitThere, c: commitUndone, first: commitUndone}},
		{back, map[string]commitFate{kept: commitThere, c: commitThere, first: commitUndone, back: commitThere}},
		{last, map[string]commitFate{kept: commitThere, c: commitUndone, first: commitUndone, back: commitUndone, last: commitUndone}},
	} {
		if got := fates(tc.head); !maps.Equal(got, tc.want) {
			t.Errorf("at %s the commits are %v, want %v\n%s", gitx.Short(tc.head), got, tc.want, r.git("log", "--oneline"))
		}
	}
}
