package main

// Ticket requirement regression cases use synthetic repositories.

import (
	"maps"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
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

// F1: a work-tree rename (" R") of a short path out of ignore_paths: the
// source "a.c" (3 chars) is dropped, nothing is said though the commit
// deletes a.c outside docs/.
func TestTicketRequiredF1WorktreeRenameShortSource(t *testing.T) {
	f := ticketRepo(t, ticketReqProj, "", ticketDeploy, "[]", map[string]string{"a.c": "int x;\n"})
	f.run(f.work, "sh", "-c", "mkdir docs && mv a.c docs/a.c")
	f.git("add", "-N", "docs/a.c")
	t.Logf("status: %q", f.git("status", "--porcelain"))
	if !f.commitNamesNoItem("chore: move") {
		t.Errorf("a commit deleting a.c (outside docs/**) is not named")
	}
}

// F7: a docs-only work-tree rename is named: the source path is parsed as
// an entry of its own and cut to "s/a.md".
func TestTicketRequiredF7WorktreeRenameDocsOnly(t *testing.T) {
	f := ticketRepo(t, ticketReqProj, "", ticketDeploy, "[]", map[string]string{"docs/a.md": "a\n"})
	f.git("mv", "docs/a.md", "docs/b.md")
	f.git("reset", "-q")
	f.git("add", "-N", "docs/b.md")
	t.Logf("status: %q", f.git("status", "--porcelain"))
	if f.commitNamesNoItem("docs: rename") {
		t.Errorf("a docs-only rename is said to need a work item")
	}
}

// F2: an anchored ticket pattern finds the key in the branch but is matched
// again against the whole message, where ^...$ fails.
func TestTicketRequiredF2AnchoredPattern(t *testing.T) {
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file}\nticket: {pattern: '^PROJ-[0-9]+$', required: true}\nenvs: {local: {}}\n" + ticketDeploy + "gate: []\n",
		"VERSION":     "1.0.0\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	out, code := f.graft("", "commit", "-m", "feat: PROJ-1 base")
	t.Logf("on main, message 'feat: PROJ-1 base': OBSERVED exit %d\n%s", code, out)
	f.git("checkout", "-q", "-b", "PROJ-42")
	f.write("change.txt", "change\n")
	out, code = f.graft("", "commit", "-m", "fix: thing")
	t.Logf("branch PROJ-42, 'fix: thing': OBSERVED exit %d\n%s", code, out)
	if code != 0 || strings.Contains(out, "ticket.required") {
		t.Errorf("the branch PROJ-42 names the item, but ticket.required spoke")
	}
}

// TestSmartCommitTokenIsNamed: a Smart Commit token in the message is named and
// the commit is made with it.
func TestSmartCommitTokenIsNamed(t *testing.T) {
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\nticket: {pattern: 'PROJ-[0-9]+'}\ngate: []\n",
		"base.txt":    "base\n",
	}, "origin")
	if out := f.mustGraft("commit", "-m", "fix: PROJ-1 #done base"); strings.Count(out, "Smart Commit token #done") != 1 {
		t.Errorf("want the token named once:\n%s", out)
	}
	if got := f.git("log", "-1", "--format=%s"); got != "fix: PROJ-1 #done base" {
		t.Errorf("HEAD is %q", got)
	}
}

func TestTicketRequiredFirstCommitWithoutHead(t *testing.T) {
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\nticket: {pattern: 'PROJ-[0-9]+', required: true}\ngate: []\n",
		"base.txt":    "base\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	if out := f.mustGraft("commit", "-m", "chore: base"); !strings.Contains(out, "ticket.required") || f.commitCount() != 1 {
		t.Fatalf("first commit without a key, want it made and named:\n%s", out)
	}
}

func TestTicketRequiredHint(t *testing.T) {
	const note = "graft: warning: the commit names no work item (ticket.required): put a key matching PROJ-[0-9]+ in the message or commit from a branch named for the item; only a revert and changes ignored by every approved_release target need none\n"
	const prelude = "graft: warning: the hooks are out of date (core.hooksPath is \"\", not \".githooks\"; .githooks/pre-commit is missing; .githooks/prepare-commit-msg is missing; .githooks/post-merge is missing); run graft init\n"
	for _, tc := range []struct {
		name string
		hint string
		want string
	}{
		{name: "configured", hint: ", hint: 'Find a key, such as PROJ-123.'", want: prelude + note + "Find a key, such as PROJ-123.\n"},
		{name: "unset", want: prelude + note},
		{name: "whitespace", hint: ", hint: '   '", want: prelude + note},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRepo(t, map[string]string{
				".graft.yaml": "schema: 1\nversion: {mode: none, reason: test}\nticket: {pattern: 'PROJ-[0-9]+', required: true" + tc.hint + "}\ngate: []\n",
				"base.txt":    "base\n",
			}, "origin")
			f.git("checkout", "-q", "-b", "main")
			f.mustPlainCommit("feat: PROJ-1 base")
			f.write("change.txt", "change\n")
			out := withoutCommitAdds(f.mustGraft("commit", "-m", "fix: missing ticket"))
			if rest, ok := strings.CutPrefix(out, tc.want); !ok || !strings.HasPrefix(rest, "graft: committed ") {
				t.Errorf("commit said %q, want %q and the commit made", out, tc.want)
			}
		})
	}
}

func TestTicketRequiredHashPattern(t *testing.T) {
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\nticket: {pattern: '#[0-9]+', required: true}\ngate: []\n",
		"base.txt":    "base\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("chore: #1 base")
	f.write("change.txt", "change\n")
	if f.commitNamesNoItem("feat: #123 task") {
		t.Error("the key #123 is not found")
	}
}

// F8: the unanchored pattern counts SHA-256 / XPROJ-1 as a work item.
func TestTicketRequiredF8FalseKey(t *testing.T) {
	f := ticketRepo(t, "{pattern: '[A-Z][A-Z]+-[0-9]+', required: true}", "", ticketDeploy, "[]", nil)
	f.write("a.txt", "a\n")
	if !f.commitNamesNoItem("fix: SHA-256 digest") {
		t.Errorf("SHA-256 passed as a work item")
	}
	g := ticketRepo(t, ticketReqProj, "", ticketDeploy, "[]", nil)
	g.write("a.txt", "a\n")
	if !g.commitNamesNoItem("fix: XPROJ-1 thing") {
		t.Errorf("XPROJ-1 passed as a PROJ work item")
	}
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

// F6: ignore_paths of all targets are merged; the deploy gate checks each
// target against its own list.
func TestTicketRequiredF6UnionOfTargets(t *testing.T) {
	cases := []struct {
		name, deploy string
		files        map[string]string
	}{
		{"stage without ignore_paths", `deploy:
  remote: origin
  targets:
    prod: {env: local, run: [sh, d.sh], deployed_sha: {path: /x/prod}, approved_release: {statuses: [Done], ignore_paths: ["docs/**"]}}
    stage: {env: local, run: [sh, d.sh], deployed_sha: {path: /x/stage}, approved_release: {statuses: [Done]}}
release_notes: {jira: {project_keys: [PROJ]}}
`, map[string]string{"docs/x.md": "x\n"}},
		{"split between targets", `deploy:
  remote: origin
  targets:
    prod: {env: local, run: [sh, d.sh], deployed_sha: {path: /x/prod}, approved_release: {statuses: [Done], ignore_paths: ["docs/**"]}}
    stage: {env: local, run: [sh, d.sh], deployed_sha: {path: /x/stage}, approved_release: {statuses: [Done], ignore_paths: ["README.md"]}}
release_notes: {jira: {project_keys: [PROJ]}}
`, map[string]string{"docs/a.txt": "a\n", "README.md": "r\n"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := ticketRepo(t, ticketReqProj, "", c.deploy, "[]", nil)
			for k, v := range c.files {
				f.write(k, v)
			}
			if f.commitNamesNoItem("docs: no item") {
				return
			}
			cfg, err := config.Load(f.work)
			if err != nil {
				t.Fatal(err)
			}
			var files []string
			for p := range strings.FieldsSeq(f.git("show", "--name-only", "--format=", "HEAD")) {
				if p != "VERSION" {
					files = append(files, p)
				}
			}
			var held []string
			for _, n := range []string{"prod", "stage"} {
				if !cfg.Deploy.Targets[n].ApprovedRelease.Ignored(files) {
					held = append(held, n)
				}
			}
			t.Logf("commit files %v; deploy gate (per-target Ignored) holds it on: %v", files, held)
			if len(held) > 0 {
				t.Errorf("ticket.required said nothing, but approved_release holds it on %v", held)
			}
		})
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
	out := f.mustGraft("commit", "-m", "feat: add file")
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

// A key after a word the pattern also matches (SHA-256) still names the item,
// and so does a key in the scope of the subject.
func TestTicketRequiredKeyAfterFalseKey(t *testing.T) {
	f := ticketRepo(t, "{pattern: '[A-Z][A-Z]+-[0-9]+', required: true}", "", ticketDeploy, "[]", nil)
	f.write("a.txt", "a\n")
	if f.commitNamesNoItem("fix: SHA-256 digest for PROJ-12") {
		t.Error("the key after SHA-256 is not found")
	}
	f.write("b.txt", "b\n")
	if f.commitNamesNoItem("fix(PROJ-13): b") {
		t.Error("the key in the scope is not found")
	}
}

func TestLightCommitNamesStagedAndUnstagedNewFiles(t *testing.T) {
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\n",
	}, "origin")
	f.git("checkout", "-q", "-b", "main")
	f.mustPlainCommit("chore: base")
	f.write("staged.txt", "staged\n")
	f.git("add", "staged.txt")
	f.write("unstaged.txt", "unstaged\n")
	out := f.mustGraft("commit", "-m", "feat: add files")
	for _, name := range []string{"staged.txt", "unstaged.txt"} {
		if !strings.Contains(out, name) {
			t.Errorf("commit output does not name %s: %s", name, out)
		}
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

// A target without approved_release takes every commit with no work item to
// tie it to, so it does not stop a change to ignore_paths needing none; the
// exception still needs one target that has the list.
func TestTicketRequiredIgnorePathsWithATargetWithoutApprovedRelease(t *testing.T) {
	const deploy = `deploy:
  remote: origin
  targets:
    test: {env: local, run: [sh, d.sh]}
    prod: {env: local, run: [sh, d.sh], deployed_sha: {path: /x/prod}, approved_release: {statuses: [Done], ignore_paths: ["docs/**"]}}
release_notes: {jira: {project_keys: [PROJ]}}
`
	f := ticketRepo(t, ticketReqProj, "", deploy, "[]", map[string]string{"docs/a.md": "a\n"})
	f.write("docs/a.md", "b\n")
	if f.commitNamesNoItem("docs: reword") {
		t.Errorf("a docs commit is said to need a work item for the target without approved_release")
	}
	f.write("code.txt", "code\n")
	if !f.commitNamesNoItem("feat: code") {
		t.Errorf("a commit outside ignore_paths without a work item is not named")
	}

	const noList = `deploy:
  remote: origin
  targets:
    test: {env: local, run: [sh, d.sh]}
`
	g := ticketRepo(t, ticketReqProj, "", noList, "[]", map[string]string{"docs/a.md": "a\n"})
	g.write("docs/a.md", "b\n")
	if !g.commitNamesNoItem("docs: reword") {
		t.Errorf("no target has approved_release, yet the commit without a work item is not named")
	}
}
