package app

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/version"
)

// These tests give the decisions of graft commit their facts as values: no
// repository, no process. The scenarios of the root package show that the
// facts read from git are the ones decided on.

func planConfig(t *testing.T, yaml string) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte("schema: 1\n" + yaml))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// planFacts are the facts of a changed work tree on branch, whose version file
// has version current, "" when the plan must not read it.
func planFacts(t *testing.T, branch, current string) commitFacts {
	return commitFacts{
		branch: branch,
		bump: bumpFacts{
			current: func() (version.Semver, error) {
				if current == "" {
					t.Error("the plan reads the version it does not need")
				}
				return version.ParseFile(current)
			},
			tagged: func(tag string) (bool, error) {
				t.Errorf("the plan looks for the tag %s it does not need", tag)
				return false, nil
			},
		},
		takesWork: func(string) (bool, error) { return false, nil },
	}
}

func wantErrorHas(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("error %v, want it to say %q", err, want)
	}
}

func TestDecideCommitCleanTree(t *testing.T) {
	cfg := planConfig(t, "version: {mode: file}\n")
	facts := planFacts(t, "main", "")
	facts.clean = true
	if _, err := decideCommit(cfg, facts, commitRequest{message: "feat: again"}); !errors.Is(err, errNothingToCommit) {
		t.Errorf("a clean tree: %v, want %v", err, errNothingToCommit)
	}

	plan, err := decideCommit(cfg, facts, commitRequest{message: "feat: empty", allowEmpty: true})
	if err != nil || !plan.allowEmpty || plan.bump.next != nil {
		t.Errorf("--allow-empty on a clean tree: %+v, %v; want an empty commit without a bump", plan, err)
	}

	facts = planFacts(t, "main", "1.0.2")
	facts.clean, facts.merge = true, true
	plan, err = decideCommit(cfg, facts, commitRequest{message: "merge: side"})
	if err != nil || plan.bump.describe() != ", version 1.0.3" {
		t.Errorf("a merge that changes nothing: %+v, %v; want it made with a bump", plan, err)
	}

	plan, err = decideCommit(cfg, planFacts(t, "main", "1.0.2"), commitRequest{message: "feat: x", allowEmpty: true})
	if err != nil || plan.allowEmpty || plan.bump.next == nil {
		t.Errorf("--allow-empty with work to commit: %+v, %v; want an ordinary commit", plan, err)
	}
}

func TestDecideCommitMessage(t *testing.T) {
	const ticket = "version: {mode: none}\nticket: {pattern: 'PROJ-[0-9]+', skip_branches: ['agent/*']}\n"
	for _, c := range []struct {
		name, yaml, branch, message string
		takesWork                   bool
		want, smart                 string
	}{
		{name: "branch key", yaml: ticket, branch: "feature/PROJ-42-thing", message: "feat: first", want: "feat: first\n\nPROJ-42\n"},
		{
			name: "branch key goes before the trailers", yaml: ticket, branch: "feature/PROJ-42-thing",
			message: "feat: x\n\nCo-Authored-By: A <a@example.com>", want: "feat: x\n\nPROJ-42\n\nCo-Authored-By: A <a@example.com>\n",
		},
		{name: "skipped branch lends no key", yaml: ticket, branch: "agent/PROJ-4-session", message: "feat: x", want: "feat: x"},
		{name: "no ticket section", yaml: "version: {mode: none}\n", branch: "PROJ-42", message: "feat: #done x", want: "feat: #done x"},
		{name: "Smart Commit token", yaml: ticket, branch: "main", message: "fix: PROJ-1 #done base", want: "fix: PROJ-1 #done base\n", smart: "#done"},
		{name: "Smart Commit token without a key", yaml: ticket, branch: "main", message: "fix: #done base", want: "fix: #done base\n"},
		{name: "Smart Commit token of a revert", yaml: ticket, branch: "main", message: "Revert \"PROJ-1 #done\"", takesWork: true, want: "Revert \"PROJ-1 #done\"\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			facts := planFacts(t, c.branch, "")
			facts.takesWork = func(string) (bool, error) { return c.takesWork, nil }
			plan, err := decideCommit(planConfig(t, c.yaml), facts, commitRequest{message: c.message})
			if err != nil {
				t.Fatal(err)
			}
			if plan.message != c.want || plan.smartCommit != c.smart {
				t.Errorf("message %q, Smart Commit token %q; want %q, %q", plan.message, plan.smartCommit, c.want, c.smart)
			}
		})
	}
}

func TestDecideCommitStopsAtAFailedReader(t *testing.T) {
	failed := errors.New("reader failed")
	facts := planFacts(t, "main", "1.0.0")
	facts.takesWork = func(string) (bool, error) { return false, failed }
	if _, err := decideCommit(planConfig(t, "version: {mode: file}\nticket: {pattern: 'PROJ-[0-9]+'}\n"), facts, commitRequest{message: "feat: x"}); !errors.Is(err, failed) {
		t.Errorf("a revert that cannot be looked up: %v", err)
	}
	facts.bump.current = func() (version.Semver, error) { return version.Semver{}, failed }
	_, err := decideCommit(planConfig(t, "version: {mode: file}\n"), facts, commitRequest{message: "feat: x"})
	if !errors.Is(err, failed) {
		t.Errorf("a version that cannot be read: %v", err)
	}
	wantErrorHas(t, err, "reading the version: ")
}

func TestDecideBump(t *testing.T) {
	const yaml = "version: {mode: file, skip_branches: ['w/*'], build_branches: ['hotfix/*']}\n"
	for _, c := range []struct {
		name, yaml, branch, current string
		level                       version.Level
		want                        string // what the commit says of the version
		refusal                     string
	}{
		{name: "patch", yaml: yaml, branch: "main", current: "1.2.3", want: ", version 1.2.4"},
		{name: "minor", yaml: yaml, branch: "main", current: "1.2.3", level: version.Minor, want: ", version 1.3.0"},
		{name: "major", yaml: yaml, branch: "main", current: "1.2.3", level: version.Major, want: ", version 2.0.0"},
		{name: "first build", yaml: yaml, branch: "hotfix/PROJ-7", current: "1.0.1", want: ", version 1.0.1.1"},
		{name: "next build", yaml: yaml, branch: "hotfix/PROJ-7", current: "1.0.1.1", want: ", version 1.0.1.2"},
		{
			name: "minor on a build branch", yaml: yaml, branch: "hotfix/PROJ-7", current: "1.0.1.2", level: version.Minor,
			refusal: "--minor on hotfix/PROJ-7: version.build_branches count builds in the fourth part there; bump on the trunk",
		},
		{
			name: "build version on the trunk", yaml: yaml, branch: "main", current: "1.0.1.2",
			refusal: "VERSION is 1.0.1.2, a build_branches version, on main: a merge took it from a hotfix or release branch; put back the version main had before the merge",
		},
		{name: "skipped branch", yaml: yaml, branch: "w/one", want: ", version untouched on w/one (version.skip_branches)"},
		{
			name: "minor on a skipped branch", yaml: yaml, branch: "w/one", level: version.Minor,
			refusal: "--minor on w/one: version.skip_branches leaves the version alone there; use graft release --minor on the branch the work is merged into",
		},
		{name: "no version file", yaml: "version: {mode: git-tag}\n", branch: "main"},
	} {
		t.Run(c.name, func(t *testing.T) {
			bump, err := decideBump(planConfig(t, c.yaml).Version, c.branch, c.level, planFacts(t, c.branch, c.current).bump)
			if c.refusal != "" {
				if err == nil || err.Error() != c.refusal {
					t.Errorf("error %v, want %q", err, c.refusal)
				}
				return
			}
			if err != nil || bump.describe() != c.want {
				t.Errorf("bump %q, %v; want %q", bump.describe(), err, c.want)
			}
		})
	}
}

func TestDecideBumpTag(t *testing.T) {
	cfg := planConfig(t, "version: {mode: file, tag_on_commit: true}\n").Version
	facts := planFacts(t, "main", "0.9.0").bump
	for _, taken := range []bool{false, true} {
		var asked string
		facts.tagged = func(tag string) (bool, error) { asked = tag; return taken, nil }
		bump, err := decideBump(cfg, "main", version.Patch, facts)
		if asked != "v0.9.1" {
			t.Errorf("looked for the tag %q, want v0.9.1", asked)
		}
		if taken {
			wantErrorHas(t, err, "tag v0.9.1 already exists: the version file is behind the tags")
		} else if err != nil || bump.tag != "v0.9.1" {
			t.Errorf("tag %q, %v; want v0.9.1", bump.tag, err)
		}
	}
}

func TestCheckCommitRequest(t *testing.T) {
	const none = "version: {mode: none}\n"
	for _, c := range []struct {
		name, yaml string
		user       bool
		req        commitRequest
		want       string
	}{
		{name: "any subject by default", yaml: none, req: commitRequest{message: "bad subject"}},
		{name: "user config", yaml: none, user: true, req: commitRequest{message: "bad subject"}, want: `the subject "bad subject" is not Conventional Commits (user config commit.conventional)`},
		{name: "project turns it on", yaml: none + "commit: {conventional: true}\n", req: commitRequest{message: "bad subject"}, want: `the subject "bad subject" is not Conventional Commits (project .graft.yaml commit.conventional)`},
		{name: "project turns it off", yaml: none + "commit: {conventional: false}\n", user: true, req: commitRequest{message: "bad subject"}},
		{name: "a conventional subject", yaml: none, user: true, req: commitRequest{message: "feat: add a"}},
		{name: "level without a version file", yaml: "version: {mode: git-tag}\n", req: commitRequest{message: "feat: x", level: version.Minor}, want: "--minor needs version.mode file; with git-tag, versions come from graft release"},
		{name: "level with a version file", yaml: "version: {mode: file}\n", req: commitRequest{message: "feat: x", level: version.Minor}},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := checkCommitRequest(planConfig(t, c.yaml), c.user, c.req)
			if c.want == "" {
				if err != nil {
					t.Error(err)
				}
				return
			}
			wantErrorHas(t, err, c.want)
		})
	}
}

const (
	planTicket   = "ticket: {pattern: 'PROJ-[0-9]+', required: true}\n"
	planProjects = "release_notes: {jira: {project_keys: [PROJ]}}\n"
	planProd     = "    prod: {env: local, run: [sh, d.sh], deployed_sha: {path: /x/prod}, approved_release: {statuses: [Done], ignore_paths: ['docs/**']}}\n"
	planTargets  = planProjects + "envs: {local: {}}\ndeploy:\n  remote: origin\n  targets:\n"
	planDeploy   = planTargets + planProd
)

// TestDecideTicketNote: a commit names a work item in its message; a revert and
// a change to files that ship nothing need none.
func TestDecideTicketNote(t *testing.T) {
	const file, none = "version: {mode: file}\n", "version: {mode: none}\n"
	const anyProject = "ticket: {pattern: '[A-Z][A-Z]+-[0-9]+', required: true}\n"
	for _, c := range []struct {
		name, yaml, message string
		files               []string
		takesWork           bool
		noted               bool
	}{
		{name: "code", yaml: file + planTicket + planDeploy, message: "fix: no item", files: []string{"VERSION", "a.txt"}, noted: true},
		{name: "a file moved into an ignored path", yaml: file + planTicket + planDeploy, message: "chore: move", files: []string{"VERSION", "a.c", "docs/a.c"}, noted: true},
		{name: "a rename inside an ignored path", yaml: file + planTicket + planDeploy, message: "docs: rename", files: []string{"VERSION", "docs/a.md", "docs/b.md"}},
		{name: "an empty commit", yaml: none + planTicket + planDeploy, message: "chore: empty", noted: true},
		{name: "no deploy section", yaml: none + planTicket, message: "chore: base", files: []string{"base.txt"}, noted: true},
		{name: "a revert", yaml: none + planTicket, message: `Revert "fix: x"`, files: []string{"a.txt"}, takesWork: true},
		{name: "not required", yaml: none + "ticket: {pattern: 'PROJ-[0-9]+'}\n", message: "chore: base", files: []string{"base.txt"}},

		{name: "a key with a hash", yaml: none + "ticket: {pattern: '#[0-9]+', required: true}\n", message: "feat: #123 task", files: []string{"a.txt"}},
		{name: "a word like a key of another project", yaml: file + anyProject + planDeploy, message: "fix: SHA-256 digest", files: []string{"a.txt"}, noted: true},
		{name: "a key inside a longer word", yaml: file + planTicket + planDeploy, message: "fix: XPROJ-1 thing", files: []string{"a.txt"}, noted: true},
		{name: "a key after a word like one", yaml: file + anyProject + planDeploy, message: "fix: SHA-256 digest for PROJ-12", files: []string{"a.txt"}},
		{name: "a key in the scope", yaml: file + anyProject + planDeploy, message: "fix(PROJ-13): b", files: []string{"a.txt"}},

		{
			name: "one target ignores nothing", message: "docs: no item", files: []string{"VERSION", "docs/x.md"}, noted: true,
			yaml: file + planTicket + planDeploy + "    stage: {env: local, run: [sh, d.sh], deployed_sha: {path: /x/stage}, approved_release: {statuses: [Done]}}\n",
		},
		{
			name: "each target ignores another part", message: "docs: no item", files: []string{"README.md", "VERSION", "docs/a.txt"}, noted: true,
			yaml: file + planTicket + planDeploy + "    stage: {env: local, run: [sh, d.sh], deployed_sha: {path: /x/stage}, approved_release: {statuses: [Done], ignore_paths: ['README.md']}}\n",
		},
		{
			name: "docs beside a target without approved_release", message: "docs: reword", files: []string{"VERSION", "docs/a.md"},
			yaml: file + planTicket + planDeploy + "    test: {env: local, run: [sh, d.sh]}\n",
		},
		{
			name: "code beside a target without approved_release", message: "feat: code", files: []string{"VERSION", "code.txt"}, noted: true,
			yaml: file + planTicket + planDeploy + "    test: {env: local, run: [sh, d.sh]}\n",
		},
		{
			name: "no target has approved_release", message: "docs: reword", files: []string{"VERSION", "docs/a.md"}, noted: true,
			yaml: file + planTicket + planTargets + "    test: {env: local, run: [sh, d.sh]}\n",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			note, err := decideTicketNote(planConfig(t, c.yaml), c.message, false,
				func(string) (bool, error) { return c.takesWork, nil }, func() ([]string, error) { return c.files, nil })
			if err != nil {
				t.Fatal(err)
			}
			if (note != "") != c.noted {
				t.Errorf("%q changing %v: note %q, want one: %v", c.message, c.files, note, c.noted)
			}
		})
	}
}

// TestDecideTicketNoteAfterBranchKey: an anchored pattern finds the key in the
// branch, and the message the plan makes of it is one that names the item.
func TestDecideTicketNoteAfterBranchKey(t *testing.T) {
	cfg := planConfig(t, "version: {mode: file}\nticket: {pattern: '^PROJ-[0-9]+$', required: true}\n"+planDeploy)
	plan, err := decideCommit(cfg, planFacts(t, "PROJ-42", "1.0.0"), commitRequest{message: "fix: thing"})
	if err != nil {
		t.Fatal(err)
	}
	unread := func() ([]string, error) {
		t.Error("the files of a commit that names its item are read")
		return []string{"change.txt"}, nil
	}
	note, err := decideTicketNote(cfg, plan.message, false, func(string) (bool, error) { return false, nil }, unread)
	if err != nil || note != "" {
		t.Errorf("message %q: note %q, %v; want none", plan.message, note, err)
	}
}

func TestDecideTicketNoteText(t *testing.T) {
	const note = "the commit names no work item (ticket.required): put a key matching PROJ-[0-9]+ in the message or commit from a branch named for the item; only a revert and changes ignored by every approved_release target need none"
	for _, c := range []struct{ name, hint, want string }{
		{"configured", ", hint: 'Find a key, such as PROJ-123.'", note + "\nFind a key, such as PROJ-123."},
		{"unset", "", note},
		{"whitespace", ", hint: '   '", note},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := planConfig(t, "version: {mode: none}\nticket: {pattern: 'PROJ-[0-9]+', required: true"+c.hint+"}\n")
			got, err := decideTicketNote(cfg, "fix: missing ticket", false,
				func(string) (bool, error) { return false, nil }, func() ([]string, error) { return []string{"change.txt"}, nil })
			if err != nil || got != c.want {
				t.Errorf("note %q, %v; want %q", got, err, c.want)
			}
		})
	}
}

func TestContentFiles(t *testing.T) {
	cfg := planConfig(t, "version: {mode: file, sync: [{path: package.json, format: json, key: [version]}]}\n")
	for _, c := range []struct {
		files, content       []string
		release, versionOnly bool
	}{
		{files: []string{"VERSION", "package.json"}, release: true, versionOnly: true},
		{files: []string{"VERSION", "package.json"}},
		{files: []string{"VERSION", "a.txt"}, content: []string{"a.txt"}, release: true},
		{release: true},
	} {
		content, versionOnly := contentFiles(cfg, c.files, c.release)
		if !slices.Equal(content, c.content) || versionOnly != c.versionOnly {
			t.Errorf("%v, release %v: %v, %v; want %v, %v", c.files, c.release, content, versionOnly, c.content, c.versionOnly)
		}
	}
}

func TestVersionNote(t *testing.T) {
	for _, c := range []struct {
		name, version string
		tagged        bool
		err           error
		want          string
	}{
		{name: "none without a reason", version: "{mode: none}", want: "the project has no version (version.mode none): pick git-tag or file, or say why in version.reason"},
		{name: "none with a reason", version: "{mode: none, reason: 'notes, never released'}"},
		{name: "git-tag without tags", version: "{mode: git-tag}", want: "the project has no version yet: no v* version tag reachable from HEAD; graft release tags the first, v0.1.0"},
		{name: "git-tag, another prefix", version: "{mode: git-tag, tag_prefix: rel-}", want: "the project has no version yet: no rel-* version tag reachable from HEAD; graft release tags the first, rel-0.1.0"},
		{name: "git-tag with a tag", version: "{mode: git-tag}", tagged: true},
		{name: "git-tag, unreadable tags", version: "{mode: git-tag}", err: errors.New("tag v1: bad"), want: "cannot tell the project's version from its v* tags: tag v1: bad"},
		{name: "file", version: "{mode: file}"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := planConfig(t, "version: "+c.version+"\n").Version
			got := versionNote(cfg, func() (bool, error) {
				if cfg.Mode != config.ModeGitTag {
					t.Error("the tags are read in mode " + cfg.Mode)
				}
				return c.tagged, c.err
			})
			if got != c.want {
				t.Errorf("note %q, want %q", got, c.want)
			}
		})
	}
}

func TestFirstCommitNote(t *testing.T) {
	const before = "no remote is configured; Git can choose the author email based on a remote URL. For this commit, "
	const after = ". If that is wrong, add a remote and run graft amend --reset-author."
	for _, c := range []struct {
		email string
		set   bool
		err   error
		want  string
	}{
		{want: "user.email is not set"},
		{email: "\n", set: true, want: "user.email is set but empty"},
		{email: "author@example.com\n", set: true, want: "user.email is author@example.com"},
		{err: errors.New("bad config line 1"), want: "user.email could not be read (bad config line 1)"},
	} {
		if got := firstCommitNote(c.email, c.set, c.err); got != before+c.want+after {
			t.Errorf("email %q, set %v, %v: %q, want %q in it", c.email, c.set, c.err, got, c.want)
		}
	}
}

func TestNewFilesNote(t *testing.T) {
	for _, c := range []struct {
		paths []string
		want  string
	}{
		{nil, ""},
		{[]string{"staged.txt", "unstaged.txt"}, "commit adds new files: staged.txt, unstaged.txt"},
		{[]string{"a\nb"}, `commit adds new files: a\nb`},
		{[]string{"1", "2", "3", "4", "5"}, "commit adds new files: 1, 2, 3, 4, 5"},
		{[]string{"1", "2", "3", "4", "5", "6"}, "commit adds 6 new files (first 5): 1, 2, 3, 4, 5"},
	} {
		if got := newFilesNote(c.paths); got != c.want {
			t.Errorf("%q: %q, want %q", c.paths, got, c.want)
		}
	}
}
