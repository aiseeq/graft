package main

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDeployTransitionsDormantIssueAndKeepsItInSummary(t *testing.T) {
	configure := func(state string, q func(string) string) string {
		cfg := deployConfig(state, q)
		cfg = strings.Replace(cfg, "      release_notes: {transitions: [{from: [In Progress], to: Testing}]}\n", "      release_notes: {comment: 'Выкачено на prod', transitions: [{from: [Ready for release], to: Done}]}\n      approved_release: {statuses: [Ready for release], prefix: 'Product v', dormant: [{key: PROJ-123, reason: test-stand}]}\n", 1)
		return cfg
	}
	d := newDeployFixture(t, configure)
	d.mustGraft("deploy", "--unapproved", "test")
	d.jira.statuses["PROJ-123"] = "Ready for release"
	d.jira.setVersions(productVersions(), map[string][]string{"PROJ-123": {"10030"}})
	d.jira.setApprovers(map[string][]string{"10030": {"APPROVED", "APPROVED"}})
	d.write("dormant.txt", "disabled feature stays in build\n")
	d.mustFixtureCommit("feat: PROJ-123 dormant work")
	out := d.mustGraft("deploy", "test")
	comments, moved := d.jira.snapshot()
	if !slices.Contains(comments["PROJ-123"], "Выкачено на prod") || !slices.Contains(moved, "PROJ-123") {
		t.Fatalf("dormant item missed note/transition: comments=%v moved=%v\n%s", comments, moved, out)
	}
	if !strings.Contains(out, "ships dormant: PROJ-123 — test-stand") {
		t.Fatalf("dormant item missing from deploy summary:\n%s", out)
	}
}

func TestDeployUnapprovedPrintsDormantReason(t *testing.T) {
	configure := func(state string, q func(string) string) string {
		cfg := deployConfig(state, q)
		return strings.Replace(cfg, `approved_release: {prefix: "Product v", ignore_paths: ["docs/**", "*.md"]}`, `approved_release: {prefix: "Product v", dormant: [{key: PROJ-123, reason: pilot, disabled_by: FLAG}], ignore_paths: ["docs/**", "*.md"]}`, 1)
	}
	d := newDeployFixture(t, configure)
	d.mustGraft("deploy", "--unapproved", "live")
	d.jira.setVersions(productVersions(), map[string][]string{"PROJ-123": {"10030"}})
	d.jira.setApprovers(map[string][]string{"10030": {"APPROVED", "APPROVED"}})
	d.write("dormant.txt", "disabled work\n")
	d.mustFixtureCommit("feat: PROJ-123 dormant work")
	out := d.mustGraft("deploy", "--unapproved", "live")
	if strings.Count(out, "ships dormant: PROJ-123 — pilot; disabled by FLAG") != 1 {
		t.Fatalf("--unapproved dormant summary should appear once with its reason:\n%s", out)
	}
}

func TestDeployTransitionsSubtaskOfDormantParent(t *testing.T) {
	configure := func(state string, q func(string) string) string {
		cfg := deployConfig(state, q)
		return strings.Replace(cfg, "      release_notes: {transitions: [{from: [In Progress], to: Testing}]}\n", "      release_notes: {transitions: [{from: [In Progress], to: Testing}, {from: [Ready for release], to: Done}], subtasks: true}\n      approved_release: {statuses: [Ready for release], prefix: 'Product v', dormant: [{key: PROJ-123, reason: test-stand}]}\n", 1)
	}
	d := newDeployFixture(t, configure)
	d.mustGraft("deploy", "--unapproved", "test")
	d.jira.mu.Lock()
	d.jira.statuses["PROJ-123"] = "Testing"
	d.jira.statuses["PROJ-124"] = "Ready for release"
	d.jira.parents = map[string]string{"PROJ-124": "PROJ-123"}
	d.jira.mu.Unlock()
	d.jira.setVersions(productVersions(), map[string][]string{"PROJ-123": {"10030"}})
	d.jira.setApprovers(map[string][]string{"10030": {"APPROVED", "APPROVED"}})
	d.write("dormant-child.txt", "disabled feature child work\n")
	d.mustFixtureCommit("feat: PROJ-124 dormant child work")
	out := d.mustGraft("deploy", "test")
	comments, moved := d.jira.snapshot()
	commented := slices.ContainsFunc(comments["PROJ-124"], func(comment string) bool {
		return strings.HasPrefix(comment, "Deployed to test")
	})
	if !slices.Contains(moved, "PROJ-124") || !commented {
		t.Fatalf("dormant-parent subtask missed note/transition: comments=%v moved=%v\n%s", comments, moved, out)
	}
}

func TestDeployFollowDoesNotCloseRevertedSubtask(t *testing.T) {
	for _, dormant := range []bool{false, true} {
		name := "live"
		if dormant {
			name = "dormant"
		}
		t.Run(name, func(t *testing.T) {
			configure := func(state string, q func(string) string) string {
				cfg := deployConfig(state, q)
				if dormant {
					needle := "      deployed_sha: {path: " + q("sub-sha") + "}\n      release_notes:"
					replacement := "      deployed_sha: {path: " + q("sub-sha") + "}\n      approved_release: {prefix: \"Product v\", dormant: [{key: PROJ-124, reason: disabled, disabled_by: FLAG}]}\n      release_notes:"
					cfg = strings.Replace(cfg, needle, replacement, 1)
				}
				return cfg
			}
			d := newDeployFixture(t, configure)
			d.jira.mu.Lock()
			d.jira.statuses["PROJ-123"] = "Ready for release"
			d.jira.statuses["PROJ-124"] = "Ready for release"
			d.jira.parents = map[string]string{"PROJ-124": "PROJ-123"}
			d.jira.mu.Unlock()
			d.mustGraft("deploy", "--unapproved", "sub")
			d.write("child.txt", "reverted child work\n")
			d.mustFixtureCommit("feat: PROJ-124 child work")
			work := d.git("rev-parse", "HEAD")
			d.run(d.work, "git", "-c", "core.hooksPath=/dev/null", "revert", "--no-edit", work)
			d.write("parent.txt", "parent work\n")
			d.mustFixtureCommit("feat: PROJ-123 parent work")
			out := d.mustGraft("deploy", "--unapproved", "sub")
			_, moved := d.jira.snapshot()
			if !slices.Contains(moved, "PROJ-123") || slices.Contains(moved, "PROJ-124") || d.status("PROJ-124") != "Ready for release" {
				t.Errorf("reverted subtask followed parent: moved=%v child status=%q\n%s", moved, d.status("PROJ-124"), out)
			}
			if !strings.Contains(out, "PROJ-124 stays Ready for release after its parent PROJ-123: its work is not on sub") {
				t.Errorf("missing delivery explanation for child:\n%s", out)
			}
		})
	}
}

func TestDeployCheckShowsDormantLineAndStatusAdvice(t *testing.T) {
	configure := func(state string, q func(string) string) string {
		cfg := deployConfig(state, q)
		cfg = strings.Replace(cfg, "      requires: test\n      confirm: sudo\n", "      deployed_sha: {path: "+q("prod-sha")+"}\n", 1)
		return strings.Replace(cfg, "      deployed_sha: {path: "+q("prod-sha")+"}\n", `      deployed_sha: {path: `+q("prod-sha")+`}
      release_notes: {transitions: [{from: ["In Progress"], to: Testing}, {from: ["Ready for release"], to: Done}]}
      approved_release: {statuses: ["Ready for release", Done], prefix: "Product v", dormant: [{key: PROJ-123, reason: ready-fixture}, {key: PROJ-124, reason: done-fixture}, {key: PROJ-125, reason: not-in-release}], ignore_paths: ["docs/**", "*.md"]}
`, 1)
	}
	d := newDeployFixture(t, configure)
	writeFile(t, filepath.Join(d.state, "prod-sha"), d.git("rev-parse", "HEAD")+"\n")
	d.jira.setVersions(productVersions(), map[string][]string{"PROJ-123": {"10030"}, "PROJ-124": {"10030"}})
	d.jira.setApprovers(map[string][]string{"10030": {"APPROVED", "APPROVED"}})
	d.jira.mu.Lock()
	maps.Copy(d.jira.statuses, map[string]string{"PROJ-123": "Ready for release", "PROJ-124": "Done"})
	d.jira.mu.Unlock()
	d.write("dormant-summary.txt", "fixture\n")
	d.mustFixtureCommit("feat: PROJ-123 PROJ-124 dormant work")
	out, code := d.graft("", "deploy", "check", "prod")
	if code != 0 {
		t.Fatalf("deploy check refused dormant items: code=%d\n%s", code, out)
	}
	for _, want := range []string{
		"ships dormant: PROJ-123 — ready-fixture", "ships dormant: PROJ-124 — done-fixture",
		"- PROJ-123: Ready for release → Done",
		"PROJ-124 is Done: its dormant entry describes the disabled feature; remove it once the feature is enabled and checked",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "not-in-release") {
		t.Errorf("reported dormant item outside this release:\n%s", out)
	}
	if strings.Contains(out, "would refuse") {
		t.Errorf("status advice became a refusal:\n%s", out)
	}
	if strings.Contains(out, "drop it from approved_release.dormant to let the deploy close it") {
		t.Errorf("obsolete ready advice remains:\n%s", out)
	}
	if strings.Contains(out, "PROJ-123 is Ready for release:") {
		t.Errorf("obsolete ready-specific advice remains:\n%s", out)
	}
}
