package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/message"
	"github.com/aiseeq/graft/v2/internal/testutil"
)

// ticketRecordFixture is projectA on main with an ignored docs/tasks and a
// stand-in for tk that keeps it.
type ticketRecordFixture struct {
	*syncPushFixture
	tk     string
	stderr bytes.Buffer
}

func newTicketRecordFixture(t *testing.T, config string, slugs ...string) *ticketRecordFixture {
	t.Helper()
	quietConfigHome(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("GRAFT_MODULES_HOLD", "1")
	f := &ticketRecordFixture{syncPushFixture: newSyncPushFixture(t, false), tk: t.TempDir()}
	if err := testutil.WriteFakeTK(f.tk); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", f.tk+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.write(".graft.yaml", "schema: 1\ngate: []\ngo_vet: {enabled: false, reason: synthetic}\ngo_fmt: {enabled: false, reason: synthetic}\n"+config)
	f.write(".gitignore", "/docs/tasks/\n/bin/\n")
	f.commit("chore: projectA")
	f.git(f.work, "push", "-q", "origin", "main")
	for _, slug := range slugs {
		f.ticket(slug, "в работе")
	}
	return f
}

func (f *ticketRecordFixture) write(name, content string) {
	f.t.Helper()
	writeTestFile(f.t, filepath.Join(f.work, name), content)
}

// commit commits with plain git, so that no ticket gets the hash.
func (f *ticketRecordFixture) commit(msg string) string {
	f.t.Helper()
	f.git(f.work, "add", "-A")
	f.git(f.work, "commit", "-q", "-m", msg)
	return f.git(f.work, "rev-parse", "HEAD")
}

func (f *ticketRecordFixture) change(msg string) string {
	f.t.Helper()
	f.write("change-"+strings.Map(func(r rune) rune {
		if r == ' ' || r == ':' {
			return '-'
		}
		return r
	}, msg), msg)
	return f.commit(msg)
}

func (f *ticketRecordFixture) ticket(slug, status string, notes ...string) {
	f.t.Helper()
	var text strings.Builder
	text.WriteString("# " + slug + "\n\nСтатус: " + status + "\n\n## Журнал\n")
	for _, note := range notes {
		text.WriteString("- 2026-11-01 10:00 note — graft: 10:00 CET graft " + note + "\n")
	}
	f.write("docs/tasks/"+slug+".md", text.String())
}

// notes are graft's notes in a ticket without their times.
func (f *ticketRecordFixture) notes(slug string) []string {
	f.t.Helper()
	notes, err := readTicketNotes(filepath.Join(f.work, "docs", "tasks", slug+".md"))
	if err != nil {
		f.t.Fatal(err)
	}
	return notes.lines
}

func (f *ticketRecordFixture) wantNotes(slug string, want ...string) {
	f.t.Helper()
	if got := f.notes(slug); !slices.Equal(got, want) {
		f.t.Errorf("notes of %s:\n%s\nwant:\n%s\nstderr: %s", slug, strings.Join(got, "\n"), strings.Join(want, "\n"), f.stderr.String())
	}
}

func (f *ticketRecordFixture) app() *App {
	f.stderr.Reset()
	return &App{Dir: f.work, Stdout: &f.stderr, Stderr: &f.stderr}
}

func (f *ticketRecordFixture) merge(branch, mode string) {
	f.t.Helper()
	if err := f.app().Merge(f.t.Context(), MergeOptions{Branch: branch, Mode: mode}); err != nil {
		f.t.Fatalf("merge: %v\n%s", err, f.stderr.String())
	}
}

func (f *ticketRecordFixture) install() {
	f.t.Helper()
	if err := f.app().Run(f.t.Context(), nil, "install", nil); err != nil {
		f.t.Fatalf("install: %v\n%s", err, f.stderr.String())
	}
}

func (f *ticketRecordFixture) deploy() error {
	f.git(f.work, "push", "-q", "origin", "main")
	return f.app().Deploy(f.t.Context(), DeployOptions{Target: "stage"})
}

func (f *ticketRecordFixture) calls(command string) int {
	data, err := os.ReadFile(filepath.Join(f.tk, "calls"))
	if err != nil && !os.IsNotExist(err) {
		f.t.Fatal(err)
	}
	return strings.Count(string(data), command+"\n")
}

func (f *ticketRecordFixture) head() string { return f.git(f.work, "rev-parse", "--short=12", "HEAD") }

const ticketRecordPlain = "version: {mode: none}\n"

func TestTicketRecordMergeNotesEachTicketOnce(t *testing.T) {
	f := newTicketRecordFixture(t, ticketRecordPlain, "first-fix", "second-fix", "unrelated")
	f.git(f.work, "switch", "-q", "-c", "feature")
	f.change("fix: first-fix is done")
	f.change("fix: first-fix again")
	f.change("fix: second-fix is done")
	f.git(f.work, "switch", "-q", "main")
	f.merge("feature", "merge")
	line := "merge " + f.head() + " of feature into main: gate passed"
	f.wantNotes("first-fix", line)
	f.wantNotes("second-fix", line)
	f.wantNotes("unrelated")
	if got := f.calls("ls"); got != 1 {
		t.Errorf("the merge listed the tickets %d times, want 1", got)
	}
	f.merge("feature", "merge")
	f.wantNotes("first-fix", line)
	f.wantNotes("second-fix", line)
	data, err := os.ReadFile(filepath.Join(f.work, "docs", "tasks", "first-fix.md"))
	if err != nil || !strings.Contains(string(data), "Статус: в работе\n") {
		t.Errorf("the status changed: %v\n%s", err, data)
	}
}

func TestTicketRecordMergeOfABranchNamedAfterItsTicket(t *testing.T) {
	f := newTicketRecordFixture(t, ticketRecordPlain, "first-fix", "old-fix")
	f.ticket("old-fix", "готово")
	f.git(f.work, "switch", "-q", "-c", "topic/first-fix")
	f.change("fix: after old-fix")
	f.git(f.work, "switch", "-q", "main")
	f.merge("topic/first-fix", "merge")
	f.wantNotes("first-fix", "merge "+f.head()+" of topic/first-fix into main: gate passed")
	// A closed ticket a message only mentions is not the commit's.
	f.wantNotes("old-fix")
}

// A hash someone quotes in a ticket is not a commit of the ticket.
func TestTicketRecordTakesHashesFromGraftNotesOnly(t *testing.T) {
	f := newTicketRecordFixture(t, ticketRecordPlain, "quoting")
	f.git(f.work, "switch", "-q", "-c", "feature")
	sha := f.change("fix: one")
	f.ticket("closed-fix", "готово", "commit "+sha[:12]+" on topic: fix: one")
	path := filepath.Join(f.work, "docs", "tasks", "quoting.md")
	f.write("docs/tasks/quoting.md", "Статус: в работе\ngraft commit "+sha[:12]+" on topic: quoted\n- 2026-11-01 10:00 note — someone: see graft commit "+sha[:12]+" on topic\n")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f.git(f.work, "switch", "-q", "main")
	f.merge("feature", "merge")
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
		t.Errorf("a ticket that quotes the hash was noted: %v\n%s", err, after)
	}
	f.wantNotes("closed-fix", "commit "+sha[:12]+" on topic: fix: one", "merge "+f.head()+" of feature into main: gate passed")
}

func TestTicketRecordFailureLeavesTheMergeAlone(t *testing.T) {
	f := newTicketRecordFixture(t, ticketRecordPlain, "first-fix", "second-fix")
	writeTestFile(t, filepath.Join(f.tk, "fail"), "")
	f.git(f.work, "switch", "-q", "-c", "feature")
	f.change("fix: first-fix and second-fix")
	f.git(f.work, "switch", "-q", "main")
	before := f.head()
	f.merge("feature", "merge")
	if f.head() == before {
		t.Error("the trunk did not move")
	}
	if got := strings.Count(f.stderr.String(), "ticket journal was not written"); got != 1 || !strings.Contains(f.stderr.String(), "ticket journal was not written: first-fix, second-fix: tk note: exit status 1\n") {
		t.Errorf("%d warnings, want one line naming both tickets:\n%s", got, f.stderr.String())
	}
	f.wantNotes("first-fix")
}

func TestTicketRecordProjectWithoutTicketsDoesNotRunTK(t *testing.T) {
	f := newTicketRecordFixture(t, fmt.Sprintf("%stasks:\n  install: {run: [{install: base, to: %q}]}\n", ticketRecordPlain, t.TempDir()))
	f.git(f.work, "switch", "-q", "-c", "feature")
	f.change("fix: one")
	f.git(f.work, "switch", "-q", "main")
	f.merge("feature", "merge")
	f.install()
	if got := f.calls("ls"); got != 0 {
		t.Errorf("tk ran %d times without docs/tasks", got)
	}
	repo, cfg, err := f.app().open()
	if err != nil {
		t.Fatal(err)
	}
	if f.app().runner(repo, cfg).NoteInstalls != nil {
		t.Error("the runner reads installed files for notes without docs/tasks")
	}
}

// A file without a revision does not say what was installed before.
func TestTicketRecordInstallOfAFileWithoutARevision(t *testing.T) {
	dest := t.TempDir()
	f := newTicketRecordFixture(t, fmt.Sprintf("version: {mode: git-tag}\ntasks:\n  install: {run: [{install: base, to: %q}]}\n", dest), "first-fix", "second-fix")
	place := filepath.Join(dest, "base")
	f.change("fix: first-fix")
	f.git(f.work, "tag", "v1.0.0")
	first := f.head()
	f.install()
	line := fmt.Sprintf("install v1.0.0 to %s: ok (commit %s)", place, first)
	f.wantNotes("first-fix", line)
	f.wantNotes("second-fix")
	f.install()
	f.wantNotes("first-fix", line)

	f.change("fix: second-fix")
	f.git(f.work, "tag", "v1.1.0")
	f.install()
	second := fmt.Sprintf("install v1.1.0 to %s: ok (commit %s)", place, f.head())
	f.wantNotes("first-fix", line)
	f.wantNotes("second-fix", second)

	// Later work of a ticket is not in the install its line names.
	f.change("fix: first-fix, the rest")
	f.git(f.work, "tag", "v1.2.0")
	f.install()
	f.wantNotes("first-fix", line, fmt.Sprintf("install v1.2.0 to %s: ok (commit %s)", place, f.head()))
	f.wantNotes("second-fix", second)
}

// With no commit known before, the whole history comes in: a ticket closed
// long ago hears nothing of it, one still open does.
func TestTicketRecordFirstInstallLeavesClosedTicketsAlone(t *testing.T) {
	dest := t.TempDir()
	f := newTicketRecordFixture(t, fmt.Sprintf("version: {mode: git-tag}\ntasks:\n  install: {run: [{install: base, to: %q}]}\n", dest), "first-fix", "second-fix")
	old := "commit " + f.change("fix: something")[:12] + " on main"
	f.ticket("first-fix", "готово", old)
	f.ticket("second-fix", "в работе", old)
	f.git(f.work, "tag", "v1.0.0")
	f.install()
	f.wantNotes("first-fix", old)
	f.wantNotes("second-fix", old, fmt.Sprintf("install v1.0.0 to %s: ok (commit %s)", filepath.Join(dest, "base"), f.head()))
}

func TestTicketRecordInstallFollowsTheInstalledRevision(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a synthetic Go binary")
	}
	dest := t.TempDir()
	f := newTicketRecordFixture(t, fmt.Sprintf("version: {mode: git-tag}\ntasks:\n  install:\n    run:\n      - [go, build, -o, bin/projecta, .]\n      - {install: bin/projecta, to: %q}\n", dest))
	f.write("go.mod", "module example.test/projecta\n\ngo 1.24\n")
	f.write("main.go", "package main\n\nfunc main() {}\n")
	f.change("fix: earlier-fix")
	f.git(f.work, "tag", "v1.0.0")
	f.install()
	// The ticket of an install graft did not note yet: the binary says that
	// its commit is there already.
	f.ticket("earlier-fix", "в работе")
	f.ticket("new-fix", "в работе")
	f.change("fix: new-fix")
	f.git(f.work, "tag", "v1.1.0")
	f.install()
	line := fmt.Sprintf("install v1.1.0 to %s: ok (commit %s)", filepath.Join(dest, "projecta"), f.head())
	f.wantNotes("earlier-fix")
	f.wantNotes("new-fix", line)

	// Going back and forth brings in nothing for the first time.
	f.git(f.work, "switch", "-q", "--detach", "v1.0.0")
	f.install()
	f.git(f.work, "switch", "-q", "main")
	f.install()
	f.wantNotes("earlier-fix")
	f.wantNotes("new-fix", line)
}

func TestTicketRecordInstallWhoseTaskFailsLater(t *testing.T) {
	dest := t.TempDir()
	f := newTicketRecordFixture(t, fmt.Sprintf("%stasks:\n  install: {run: [{install: base, to: %q}, {install: other, to: %q}, 'false']}\n", ticketRecordPlain, dest, dest), "first-fix")
	f.write("other", "other\n")
	f.change("fix: first-fix")
	if err := f.app().Run(t.Context(), nil, "install", nil); err == nil {
		t.Fatal("the failing task passed")
	}
	got := f.notes("first-fix")
	// One line for both files, in the directory they share.
	if len(got) != 1 || !strings.HasSuffix(got[0], fmt.Sprintf(" to %s: ok, the task failed after it (commit %s)", dest, f.head())) {
		t.Errorf("notes = %q\n%s", got, f.stderr.String())
	}
}

const ticketRecordDeploy = "version: {mode: none}\nenvs: {local: {}}\ndeploy:\n  remote: origin\n  targets:\n    stage: {env: local, run: [sh, deploy.sh], deployed_sha: {path: %q}}\n"

func TestTicketRecordDeployNotesEveryTicketOfTheRelease(t *testing.T) {
	f := newTicketRecordFixture(t, fmt.Sprintf(ticketRecordDeploy, filepath.Join(t.TempDir(), "sha")), "first-fix", "second-fix", "third-fix")
	f.write("deploy.sh", "exit 0\n")
	f.change("fix: first-fix")
	f.change("fix: second-fix")
	if err := f.deploy(); err != nil {
		t.Fatalf("deploy: %v\n%s", err, f.stderr.String())
	}
	line := fmt.Sprintf("deploy stage %s: ok (commit %s)", f.git(f.work, "rev-parse", "--short", "HEAD"), f.head())
	for _, slug := range []string{"first-fix", "second-fix"} {
		if got := f.notes(slug); len(got) != 1 || !strings.HasPrefix(got[0], "deploy stage ") || !strings.HasSuffix(got[0], ": ok (commit "+f.head()+")") {
			t.Errorf("notes of %s = %q, want %q", slug, got, line)
		}
	}
	first := f.notes("first-fix")
	if err := f.app().Deploy(t.Context(), DeployOptions{Target: "stage", Redeploy: true}); err != nil {
		t.Fatalf("redeploy: %v\n%s", err, f.stderr.String())
	}
	f.wantNotes("first-fix", first...)

	// A failed deploy put nothing there: only the deployed commit's ticket
	// hears of it, and once.
	f.write("deploy.sh", "exit 1\n")
	f.change("fix: second-fix, more")
	f.change("fix: third-fix")
	for range 2 {
		if err := f.deploy(); err == nil {
			t.Fatal("the failing deploy passed")
		}
	}
	if got := f.notes("second-fix"); len(got) != 1 {
		t.Errorf("notes of second-fix after a failed deploy = %q", got)
	}
	if got := f.notes("third-fix"); len(got) != 1 || !strings.HasSuffix(got[0], ": failed (commit "+f.head()+")") {
		t.Errorf("notes of third-fix after a failed deploy = %q", got)
	}
	f.write("deploy.sh", "exit 0\n")
	f.commit("chore: the script works")
	if err := f.deploy(); err != nil {
		t.Fatalf("deploy: %v\n%s", err, f.stderr.String())
	}
	f.wantNotes("first-fix", first...)
	for _, slug := range []string{"second-fix", "third-fix"} {
		if got := f.notes(slug); len(got) != 2 || !strings.HasSuffix(got[1], ": ok (commit "+f.head()+")") {
			t.Errorf("notes of %s = %q", slug, got)
		}
	}
}

// What a release holds back is not deployed, though its merge is in head;
// the release that lets it out brings it in.
func TestTicketRecordWithheldCommits(t *testing.T) {
	f := newTicketRecordFixture(t, ticketRecordPlain, "out")
	base := f.head()
	f.git(f.work, "switch", "-q", "-c", "topic")
	held := f.change("fix: one")
	f.git(f.work, "switch", "-q", "main")
	f.git(f.work, "merge", "-q", "--no-ff", "-m", "merge", "topic")
	merged := f.head()
	f.ticket("held", "готово", "commit "+held[:12]+" on topic: fix: one", "merge "+merged+" of topic into main: gate passed")
	f.change("fix: out")
	repo, _, err := f.app().open()
	if err != nil {
		t.Fatal(err)
	}
	f.app().noteDeployJournal(t.Context(), &deployRun{repo: repo, name: "prod", version: "1.0.0", head: f.git(f.work, "rev-parse", "HEAD"), prev: base, live: true, withheld: []string{held}}, nil)
	line := "deploy prod 1.0.0: ok (commit " + f.head() + ")"
	f.wantNotes("out", line)
	before := f.notes("held")
	if len(before) != 2 {
		t.Errorf("the withheld ticket was noted: %q", before)
	}
	prev := f.git(f.work, "rev-parse", "HEAD")
	f.change("chore: more")
	f.app().noteDeployJournal(t.Context(), &deployRun{repo: repo, name: "prod", version: "1.1.0", head: f.git(f.work, "rev-parse", "HEAD"), prev: prev, live: true, released: []string{held}}, nil)
	f.wantNotes("out", line)
	f.wantNotes("held", append(before, "deploy prod 1.1.0: ok (commit "+f.head()+")")...)
}

// A deploy whose later step failed is live: the next one starts from it, so
// this one tells every ticket.
func TestTicketRecordDeployLiveButNotFinished(t *testing.T) {
	f := newTicketRecordFixture(t, ticketRecordPlain, "first-fix")
	base := f.head()
	f.change("fix: first-fix")
	f.change("chore: more")
	repo, _, err := f.app().open()
	if err != nil {
		t.Fatal(err)
	}
	r := &deployRun{repo: repo, name: "stage", version: "1.0.0", head: f.git(f.work, "rev-parse", "HEAD"), prev: base, live: true}
	f.app().noteDeployJournal(t.Context(), r, errors.New("the assignee is not set"))
	line := "deploy stage 1.0.0: live, a step after it failed (commit " + f.head() + ")"
	f.wantNotes("first-fix", line)
	f.app().noteDeployJournal(t.Context(), r, nil)
	f.wantNotes("first-fix", line)
}

// A deploy again of what the target has brings in nothing, but the ticket of
// the deployed commit hears that it failed.
func TestTicketRecordRedeployThatFails(t *testing.T) {
	f := newTicketRecordFixture(t, ticketRecordPlain, "first-fix", "second-fix")
	base := f.head()
	f.change("fix: first-fix")
	f.change("fix: second-fix")
	repo, _, err := f.app().open()
	if err != nil {
		t.Fatal(err)
	}
	head := f.git(f.work, "rev-parse", "HEAD")
	note := func(prev string, live, trunkMergeFailed bool, err error) {
		f.app().noteDeployJournal(t.Context(), &deployRun{repo: repo, name: "prod", version: "1.0.0", head: head, prev: prev, live: live, trunkMergeFailed: trunkMergeFailed}, err)
	}
	note(base, true, false, nil)
	note(head, false, false, errors.New("the script failed"))
	note(head, true, true, errors.New("the merge failed"))
	suffix := " (commit " + f.head() + ")"
	f.wantNotes("first-fix", "deploy prod 1.0.0: ok"+suffix)
	f.wantNotes("second-fix", "deploy prod 1.0.0: ok"+suffix, "deploy prod 1.0.0: failed"+suffix, "deploy prod 1.0.0: live, the merge into the trunk failed"+suffix)
}

// A commit before that the repository does not have, or no hash at all,
// leaves the whole history; a git that fails notes nothing.
func TestTicketRecordUnknownCommitBefore(t *testing.T) {
	f := newTicketRecordFixture(t, ticketRecordPlain, "first-fix")
	f.change("fix: first-fix")
	repo, _, err := f.app().open()
	if err != nil {
		t.Fatal(err)
	}
	head := f.git(f.work, "rev-parse", "HEAD")
	for _, prev := range []string{"", "not a hash", strings.Repeat("a", 40)} {
		entered, err := readEnteredCommits(repo, ticketEntry{head: head, prevs: []string{prev}})
		if err != nil || entered.sincePrev || len(entered.commits) < 3 {
			t.Errorf("before %q: %+v, %v; want the whole history", prev, entered, err)
		}
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	// Only the look for the commit before fails: the history still reads.
	writeTestFile(t, filepath.Join(f.tk, "git"), fmt.Sprintf("#!/bin/sh\ncase \"$*\" in *'rev-parse --verify'*) exit 128 ;; esac\nexec %q \"$@\"\n", git))
	if err := os.Chmod(filepath.Join(f.tk, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := readEnteredCommits(repo, ticketEntry{head: head, prevs: []string{head}}); err == nil {
		t.Error("a git that failed passed for an unknown commit")
	}
}

// Notes would leave tracked tickets as uncommitted changes: they are named
// on one line, and only when they surely came in now.
func TestTicketRecordTrackedTicketsAreNamed(t *testing.T) {
	f := newTicketRecordFixture(t, fmt.Sprintf("%stasks:\n  install: {run: [{install: base, to: %q}]}\n", ticketRecordPlain, t.TempDir()), "first-fix", "second-fix")
	f.write(".gitignore", "/bin/\n")
	f.commit("chore: track the tickets")
	f.git(f.work, "push", "-q", "origin", "main")
	f.git(f.work, "switch", "-q", "-c", "feature")
	f.change("fix: first-fix")
	f.change("fix: second-fix")
	f.git(f.work, "switch", "-q", "main")
	f.merge("feature", "rebase")
	if want := "graft: ticket first-fix, second-fix: not noted (docs/tasks is tracked): merge " + f.head(); strings.Count(f.stderr.String(), want) != 1 {
		t.Errorf("want one line %q:\n%s", want, f.stderr.String())
	}
	f.install()
	if want := "graft: ticket second-fix: not noted (docs/tasks is tracked): install "; strings.Count(f.stderr.String(), want) != 1 {
		t.Errorf("want one line %q:\n%s", want, f.stderr.String())
	}
	if got := f.git(f.work, "status", "--porcelain"); got != "" {
		t.Errorf("the tree changed:\n%s", got)
	}
}

func TestTicketRecordNamesATicketToTKByItsFileWhenTheSlugIsShared(t *testing.T) {
	first := journalTicket{Slug: "fix", Path: "docs/tasks/1-fix.md"}
	j := &ticketJournals{tickets: []journalTicket{first, {Slug: "fix", Path: "docs/tasks/2-fix.md"}, {Slug: "other", Path: "docs/tasks/3-other.md"}}}
	if got := j.tkID(first); got != "1-fix.md" {
		t.Errorf("the shared slug gives %q", got)
	}
	if got := j.tkID(j.tickets[2]); got != "other" {
		t.Errorf("a slug of its own gives %q", got)
	}
}

// merge.after may install: the note of the merge, whose hash is all that
// ties a rebased commit to its ticket, comes before it.
func TestTicketRecordMergeAfterInstallsARebasedBranch(t *testing.T) {
	dest := t.TempDir()
	f := newTicketRecordFixture(t, fmt.Sprintf("%smerge: {after: [install]}\ntasks:\n  install: {run: [{install: base, to: %q}]}\n", ticketRecordPlain, dest))
	f.git(f.work, "switch", "-q", "-c", "topic")
	sha := f.change("fix: one")
	commit := "commit " + sha[:12] + " on topic: fix: one"
	f.ticket("first-fix", "в работе", commit)
	f.git(f.work, "switch", "-q", "main")
	f.change("fix: the trunk moved on")
	f.git(f.work, "push", "-q", "origin", "main")
	f.merge("topic", "rebase")
	if got := f.notes("first-fix"); len(got) != 3 || got[1] != "merge "+f.head()+" of topic into main: gate passed" || !strings.HasPrefix(got[2], "install ") {
		t.Errorf("notes = %q\n%s", got, f.stderr.String())
	}
}

// The notes of the real tk are read back as the stand-in's are.
func TestTicketJournalRealTKEntryNotes(t *testing.T) {
	tk, err := exec.LookPath("tk")
	if err != nil {
		t.Skip("tk is not in PATH")
	}
	f := newTicketRecordFixture(t, ticketRecordPlain)
	if err := os.Remove(filepath.Join(f.tk, "tk")); err != nil {
		t.Fatal(err)
	}
	env, err := isolatedRealTKEnv(t, f.root)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWD", f.work)
	if err := os.MkdirAll(filepath.Join(f.work, "docs", "tasks"), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(tk, "new", "first-fix", "--to", f.work, "--title", "First", "--by", "graft")
	cmd.Dir, cmd.Env = f.work, envWithValue(env, "PWD", f.work)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("tk new: %v\n%s", err, out)
	}
	f.git(f.work, "switch", "-q", "-c", "topic/first-fix")
	f.write("change", "one\n")
	if err := f.app().Commit(context.Background(), CommitOptions{Message: message.Source{Parts: []string{"fix: one"}}}); err != nil {
		t.Fatalf("commit: %v\n%s", err, f.stderr.String())
	}
	f.git(f.work, "branch", "-q", "batch")
	f.git(f.work, "switch", "-q", "main")
	f.merge("batch", "merge")
	files, err := filepath.Glob(filepath.Join(f.work, "docs", "tasks", "*first-fix.md"))
	if err != nil || len(files) != 1 {
		t.Fatalf("ticket files %q, %v", files, err)
	}
	notes, err := readTicketNotes(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(notes.commits) != 1 || len(notes.merges) != 1 || notes.merges[0] != f.head() {
		t.Errorf("notes = %+v\n%s", notes, f.stderr.String())
	}
}
