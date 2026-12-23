package main

// Ticket requirement regression cases use synthetic repositories.

import (
	"maps"
	"strings"
	"testing"
)

const ticketDeploy = `deploy:
  remote: origin
  targets:
    prod: {env: local, run: [sh, d.sh], deployed_sha: {path: /x/prod}, approved_release: {statuses: [Done], ignore_paths: ["docs/**"]}}
release_notes: {jira: {project_keys: [PROJ]}}
`

func ticketRepo(t *testing.T, ticket, extraVersion, deploy, gate string, files map[string]string) *fixture {
	t.Helper()
	all := map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file" + extraVersion + "}\nticket: " + ticket + "\nenvs: {local: {}}\n" + deploy + "gate: " + gate + "\n",
		"VERSION":     "1.0.0\n",
	}
	maps.Copy(all, files)
	f := newRepo(t, all, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("feat: PROJ-1 base")
	f.git("push", "-q", "-u", "origin", "HEAD")
	return f
}

const ticketReqProj = "{pattern: 'PROJ-[0-9]+', required: true}"

// commitNamesNoItem makes a commit, which ticket.required never stops, and
// tells whether graft said it names no work item.
func (f *fixture) commitNamesNoItem(msg string) bool {
	f.t.Helper()
	out := f.mustGraft("commit", "-m", msg)
	f.t.Logf("%q: %s", msg, out)
	return strings.Contains(out, "names no work item (ticket.required)")
}

// F3/F9: a version.sync file is dropped whole: a dependency change in
// package.json plus a doc passes without a key.
func TestTicketRequiredF3SyncFileHidesEdits(t *testing.T) {
	sync := ", sync: [{path: package.json, format: json, key: [version]}]"
	f := ticketRepo(t, ticketReqProj, sync, ticketDeploy, "[]", map[string]string{
		"package.json": "{\n  \"version\": \"1.0.0\",\n  \"dependencies\": {}\n}\n",
	})
	f.write("package.json", "{\n  \"version\": \"1.0.1\",\n  \"dependencies\": {\"left-pad\": \"1.0.0\"}\n}\n")
	f.write("docs/x.md", "x\n")
	out, code := f.graft("", "commit", "-m", "chore: deps")
	t.Logf("OBSERVED exit %d\n%s", code, out)
	if code == 0 {
		t.Logf("committed package.json diff:\n%s", f.git("show", "--format=", "HEAD", "--", "package.json"))
		t.Errorf("a dependency change passed without a work item")
	}
}

// F4: the check runs before the gate; files the gate writes are added by
// git add -A and never checked.
func TestTicketRequiredF4GateWritesFiles(t *testing.T) {
	f := ticketRepo(t, ticketReqProj, "", ticketDeploy, "[[sh, -c, 'ls docs > gen.go 2>/dev/null; true']]", nil)
	f.write("docs/guide.md", "g\n")
	out, code := f.graft("", "commit", "-m", "docs: guide")
	t.Logf("OBSERVED exit %d\n%s", code, out)
	files := f.git("show", "--name-only", "--format=", "HEAD")
	t.Logf("committed files: %s", files)
	if !strings.Contains(out, "ticket.required") && strings.Contains(files, "gen.go") {
		t.Errorf("gen.go (outside docs/**) went in without a work item, unnamed")
	}
}

// F5: a staged change undone in the work tree (MM) is listed though git add
// -A drops it: a docs-only commit is named.
func TestTicketRequiredF5StagedThenReverted(t *testing.T) {
	f := ticketRepo(t, ticketReqProj, "", ticketDeploy, "[]", map[string]string{"code.txt": "c\n"})
	f.write("code.txt", "c2\n")
	f.git("add", "code.txt")
	f.write("code.txt", "c\n")
	f.write("docs/guide.md", "g\n")
	t.Logf("status: %q", f.git("status", "--porcelain"))
	if f.commitNamesNoItem("docs: guide") {
		t.Errorf("a commit of docs/ alone is said to need a work item")
	}
}

func TestCommitDoesNotRunGateForNewFiles(t *testing.T) {
	const marker = "GRAFT_GATE_RAN"
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\ngate:\n" + gateStep("print", marker),
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("chore: base")
	f.write("new.txt", "new\n")
	f.write("staged.txt", "staged\n")
	f.git("add", "staged.txt")
	out := f.mustGraft("commit", "-m", "feat: add file")
	if !strings.Contains(out, "graft: commit adds new files: new.txt, staged.txt\n") {
		t.Errorf("the commit does not name its new files, staged and not:\n%s", out)
	}
	if strings.Contains(out, marker) {
		t.Fatalf("light commit ran configured gate:\n%s", out)
	}
	if !strings.Contains(f.git("show", "--name-only", "--format=", "HEAD"), "new.txt") {
		t.Fatal("new file was not included in the commit")
	}
}

func TestLightCommitIgnoresFailingGateAndKeepsIndexClean(t *testing.T) {
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\ngate: []\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("chore: base")
	f.write(".graft.yaml", "schema: 1\nversion: {mode: none}\ngate: [[sh, -c, 'exit 1']]\n")
	f.write("new.txt", "new\n")
	if out, code := f.graft("", "commit", "-m", "feat: light commit"); code != 0 {
		t.Fatalf("light commit ran the failing gate: %s", out)
	}
	if _, code := f.tryGit("diff", "--cached", "--quiet"); code != 0 {
		t.Fatalf("failed gate left staged changes: %s", f.git("diff", "--cached", "--name-only"))
	}
}

func TestLightGateSeesStagedNewFiles(t *testing.T) {
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\ngate: [[sh, -c, 'test ! -e new.txt || git ls-files | grep -qx new.txt']]\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("chore: base")
	f.write("new.txt", "new\n")
	f.git("add", "new.txt")
	if out, code := f.graft("", "gate"); code != 0 {
		t.Fatalf("gate did not see the staged new file (exit %d):\n%s", code, out)
	}
}

// graft amend checks the amended commit whole, against its parent: docs added
// to a commit of code that names no item do not hide it.
func TestTicketRequiredAmendChecksWholeCommit(t *testing.T) {
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\nticket: {pattern: 'PROJ-[0-9]+', required: true, skip_branches: ['wip/*']}\nenvs: {local: {}}\n" + ticketDeploy + "gate: []\n",
	})
	f.git("checkout", "-q", "-b", "wip/x")
	f.write("code.txt", "c\n")
	f.mustPlainCommit("feat: code")
	f.git("branch", "-m", "feature-x")
	f.write("docs/guide.md", "g\n")
	if out := f.mustGraft("amend"); !strings.Contains(out, "ticket.required") {
		t.Fatalf("an amend of code without a key is not named:\n%s", out)
	}
	if got := f.git("show", "--name-only", "--format=", "HEAD"); !strings.Contains(got, "docs/guide.md") {
		t.Errorf("the amend was not made: HEAD has %q", got)
	}
}
