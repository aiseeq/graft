package main

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

func TestDeployTransitionsDormantIssueAndKeepsItInSummary(t *testing.T) {
	t.Parallel()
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

func TestDeployTransitionsSubtaskOfDormantParent(t *testing.T) {
	t.Parallel()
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

func TestDeployCheckShowsDormantLineAndStatusAdvice(t *testing.T) {
	t.Parallel()
	configure := func(state string, q func(string) string) string {
		cfg := deployConfig(state, q)
		return strings.Replace(cfg, `approved_release: {prefix: "Product v", ignore_paths: ["docs/**", "*.md"]}`, `release_notes: {transitions: [{from: [In Progress], to: Testing}]}
      approved_release: {statuses: [Ready for release, Done], prefix: "Product v", dormant: [{key: PROJ-123, reason: ready-fixture}, {key: PROJ-124, reason: done-fixture}, {key: PROJ-125, reason: not-in-release}], ignore_paths: ["docs/**", "*.md"]}`, 1)
	}
	d := newDeployFixture(t, configure)
	d.mustGraft("deploy", "--unapproved", "live")
	d.jira.setVersions(productVersions(), map[string][]string{"PROJ-123": {"10030"}, "PROJ-124": {"10030"}})
	d.jira.setApprovers(map[string][]string{"10030": {"APPROVED", "APPROVED"}})
	d.jira.mu.Lock()
	maps.Copy(d.jira.statuses, map[string]string{"PROJ-123": "Ready for release", "PROJ-124": "Done"})
	d.jira.mu.Unlock()
	d.write("dormant-summary.txt", "fixture\n")
	d.mustFixtureCommit("feat: PROJ-123 PROJ-124 dormant work")
	out, code := d.graft("", "deploy", "check", "live")
	if code != 0 {
		t.Fatalf("deploy check refused dormant items: code=%d\n%s", code, out)
	}
	for _, want := range []string{
		"ships dormant: PROJ-123 — ready-fixture", "ships dormant: PROJ-124 — done-fixture",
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

func TestDeployReadsIssueAnewAfterTheScript(t *testing.T) {
	t.Parallel()
	configure := func(state string, q func(string) string) string {
		return strings.Replace(deployConfig(state, q), "      release_notes: {transitions: [{from: [In Progress], to: Testing}]}\n", "      release_notes: {transitions: [{from: [Ready for release], to: Done}]}\n      approved_release: {statuses: [Ready for release]}\n", 1)
	}
	d := newDeployFixture(t, configure)
	d.mustGraft("deploy", "--unapproved", "test")
	d.write("item.txt", "work of the item\n")
	d.mustFixtureCommit("feat: PROJ-123 work")
	// The checks read the item once; it is reopened before the next read.
	d.jira.mu.Lock()
	d.jira.statuses["PROJ-123"] = "Ready for release"
	d.jira.issueReads = map[string]int{}
	d.jira.changeIssueRead = map[string]int{"PROJ-123": 1}
	d.jira.changeStatus = map[string]string{"PROJ-123": "Reopened"}
	d.jira.mu.Unlock()
	out := d.mustGraft("deploy", "test")
	if _, moved := d.jira.snapshot(); slices.Contains(moved, "PROJ-123") {
		t.Fatalf("an item reopened while the deploy ran was closed by the status its checks read: moved=%v\n%s", moved, out)
	}
	d.jira.mu.Lock()
	defer d.jira.mu.Unlock()
	if got := d.jira.issueReads["PROJ-123"]; got < 2 {
		t.Fatalf("the item was read %d time(s); want a read after the checks\n%s", got, out)
	}
}
