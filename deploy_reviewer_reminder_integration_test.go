package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func reviewerReminderFixture(t *testing.T) *deployFixture {
	return reviewerReminderFixtureWithSubtasks(t, false)
}

func reviewerReminderFixtureWithSubtasks(t *testing.T, subtasks bool) *deployFixture {
	t.Helper()
	return newDeployFixture(t, func(state string, q func(string) string) string {
		cfg := deployConfig(state, q)
		cfg = strings.Replace(cfg, "      release_notes: {transitions: [{from: [In Progress], to: Testing}], fix_version: {prefix: \"Product v\"}}\n", "      release_notes: {transitions: [{from: [In Progress], to: Testing}]}\n", 1)
		if subtasks {
			old := "      deployed_sha: {path: " + q("uat-sha") + "}\n      release_notes: {transitions: [{from: [In Progress], to: Testing}]}\n"
			new := "      deployed_sha: {path: " + q("uat-sha") + "}\n      release_notes: {transitions: [{from: [In Progress], to: Testing}], subtasks: true}\n"
			cfg = strings.Replace(cfg, old, new, 1)
		}
		return strings.Replace(cfg, "    uat:\n      env: local\n", "    uat:\n      env: local\n      reviewer_reminder: {statuses: [Testing]}\n", 1)
	})
}

func setupReminderCommits(t *testing.T, d *deployFixture, oldKey, newKey string) {
	t.Helper()
	d.write("reminder-old.txt", oldKey+"\n")
	d.mustPlainCommit("older work " + oldKey)
	previous := strings.TrimSpace(d.git("rev-parse", "HEAD"))
	writeFile(t, filepath.Join(d.state, "uat-sha"), previous+"\n")
	d.write("reminder-new.txt", newKey+"\n")
	d.mustPlainCommit("this release " + newKey)
	d.git("push", "-q", "-u", "origin", "HEAD")
	d.jira.mu.Lock()
	d.jira.statuses[oldKey] = "Testing"
	d.jira.assignees[oldKey] = "anna"
	d.jira.mu.Unlock()
}

func TestDeployReviewerReminderReportsUnmentionedTaskAndSkipsThisRelease(t *testing.T) {
	t.Run("older task", func(t *testing.T) {
		d := reviewerReminderFixture(t)
		setupReminderCommits(t, d, "PROJ-9", "PROJ-1")
		out, code := d.graft("", "deploy", "uat")
		want := "graft: PROJ-9: under review by anna (Testing); post what changed on uat in the task"
		if code != 0 || !strings.Contains(out, want) {
			t.Fatalf("reminder missing: exit %d\n%s", code, out)
		}
	})
	t.Run("named in release", func(t *testing.T) {
		d := reviewerReminderFixture(t)
		setupReminderCommits(t, d, "PROJ-1", "PROJ-1")
		d.jira.mu.Lock()
		d.jira.assignees["PROJ-1"] = "anna"
		d.jira.mu.Unlock()
		out, code := d.graft("", "deploy", "uat")
		if code != 0 || strings.Contains(out, "under review by") {
			t.Fatalf("named task got reminder: exit %d\n%s", code, out)
		}
	})
}

func TestDeployReviewerReminderDoesNotExcludeMentionedBodyKey(t *testing.T) {
	d := reviewerReminderFixture(t)
	d.write("reminder-body-mention-old.txt", "old work\n")
	d.mustPlainCommit("old work PROJ-123")
	previous := strings.TrimSpace(d.git("rev-parse", "HEAD"))
	writeFile(t, filepath.Join(d.state, "uat-sha"), previous+"\n")
	d.write("reminder-body-mention-release.txt", "release work\n")
	d.mustPlainCommit("deploy release\n\nCompared with the prior release, like 19.11 in PROJ-123")
	d.git("push", "-q", "-u", "origin", "HEAD")
	d.jira.mu.Lock()
	d.jira.statuses["PROJ-123"] = "Testing"
	d.jira.assignees["PROJ-123"] = "anna"
	d.jira.mu.Unlock()

	out, code := d.graft("", "deploy", "uat")
	want := "graft: PROJ-123: under review by anna (Testing); post what changed on uat in the task"
	if code != 0 || !strings.Contains(out, want) {
		t.Fatalf("body mention incorrectly excluded task reminder: exit %d\n%s", code, out)
	}
}

func TestDeployReviewerReminderDoesNotExcludeSkipKey(t *testing.T) {
	d := reviewerReminderFixture(t)
	d.write("reminder-skip-old.txt", "old work\n")
	d.mustPlainCommit("old work PROJ-40")
	previous := strings.TrimSpace(d.git("rev-parse", "HEAD"))
	writeFile(t, filepath.Join(d.state, "uat-sha"), previous+"\n")
	d.write("reminder-skip-release.txt", "release work\n")
	d.mustPlainCommit("this release PROJ-40")
	d.git("push", "-q", "-u", "origin", "HEAD")
	d.jira.mu.Lock()
	d.jira.statuses["PROJ-40"] = "Testing"
	d.jira.assignees["PROJ-40"] = "anna"
	d.jira.mu.Unlock()

	out, code := d.graft("", "deploy", "uat")
	want := "graft: PROJ-40: under review by anna (Testing); post what changed on uat in the task"
	if code != 0 || !strings.Contains(out, want) {
		t.Fatalf("skip_keys item was excluded from reminder: exit %d\n%s", code, out)
	}
}

func TestDeployReviewerReminderFiltersAssigneeAndStatus(t *testing.T) {
	for _, tc := range []struct {
		name, assignee, status string
	}{
		{name: "graft account", assignee: "me", status: "Testing"},
		{name: "other status", assignee: "anna", status: "Done"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := reviewerReminderFixture(t)
			setupReminderCommits(t, d, "PROJ-9", "PROJ-1")
			d.jira.mu.Lock()
			d.jira.assignees["PROJ-9"] = tc.assignee
			d.jira.statuses["PROJ-9"] = tc.status
			d.jira.mu.Unlock()
			out, code := d.graft("", "deploy", "uat")
			if code != 0 || strings.Contains(out, "under review by") {
				t.Fatalf("filtered task got reminder: exit %d\n%s", code, out)
			}
		})
	}
}

func TestDeployReviewerReminderDoesNotIncludeUncommittedSubtasks(t *testing.T) {
	d := reviewerReminderFixture(t)
	setupReminderCommits(t, d, "PROJ-9", "PROJ-1")
	d.jira.mu.Lock()
	d.jira.parents = map[string]string{"PROJ-10": "PROJ-9"}
	d.jira.statuses["PROJ-10"] = "Testing"
	d.jira.assignees["PROJ-10"] = "anna"
	d.jira.mu.Unlock()
	out, code := d.graft("", "deploy", "uat")
	if code != 0 || strings.Contains(out, "PROJ-10: under review by") {
		t.Fatalf("uncommitted subtask got a reminder: exit %d\n%s", code, out)
	}
}

func TestDeployReviewerReminderExcludesSubtaskMovedWithItsParent(t *testing.T) {
	d := reviewerReminderFixtureWithSubtasks(t, true)
	d.write("reminder-follow-old.txt", "child work\n")
	d.mustPlainCommit("child work PROJ-10")
	previous := strings.TrimSpace(d.git("rev-parse", "HEAD"))
	writeFile(t, filepath.Join(d.state, "uat-sha"), previous+"\n")
	d.write("reminder-follow-parent.txt", "parent work\n")
	d.mustPlainCommit("parent work PROJ-1")
	d.git("push", "-q", "-u", "origin", "HEAD")
	d.jira.mu.Lock()
	d.jira.parents = map[string]string{"PROJ-10": "PROJ-1"}
	d.jira.statuses["PROJ-1"] = "In Progress"
	d.jira.statuses["PROJ-10"] = "In Progress"
	d.jira.assignees["PROJ-1"] = "me"
	d.jira.assignees["PROJ-10"] = "anna"
	d.jira.handedOver = append(d.jira.handedOver, "PROJ-10")
	d.jira.mu.Unlock()

	out, code := d.graft("", "deploy", "uat")
	_, moved := d.jira.snapshot()
	if code != 0 || !slices.Contains(moved, "PROJ-10") || strings.Contains(out, "PROJ-10: under review by") {
		t.Fatalf("followed subtask got a reviewer reminder: exit %d, moved %v\n%s\nconfig:\n%s", code, moved, out, d.read(".graft.yaml"))
	}
}

func TestDeployReviewerReminderExcludesCurrentReleaseParent(t *testing.T) {
	d := reviewerReminderFixture(t)
	setupReminderCommits(t, d, "PROJ-9", "PROJ-1")
	d.jira.mu.Lock()
	d.jira.parents = map[string]string{"PROJ-9": "PROJ-1"}
	d.jira.statuses["PROJ-9"] = "Done"
	d.jira.statuses["PROJ-1"] = "Testing"
	d.jira.assignees["PROJ-1"] = "anna"
	d.jira.mu.Unlock()
	out, code := d.graft("", "deploy", "uat")
	if code != 0 || strings.Contains(out, "PROJ-1: under review by") {
		t.Fatalf("current release parent got a reminder: exit %d\n%s", code, out)
	}
}

func TestDeployReviewerReminderKeepsParentOfNamedSubtask(t *testing.T) {
	d := reviewerReminderFixture(t)
	setupReminderCommits(t, d, "PROJ-9", "PROJ-1")
	d.jira.mu.Lock()
	d.jira.parents = map[string]string{"PROJ-1": "PROJ-9"}
	d.jira.mu.Unlock()
	out, code := d.graft("", "deploy", "uat")
	if code != 0 || !strings.Contains(out, "graft: PROJ-9: under review by anna (Testing)") {
		t.Fatalf("parent without a release note was excluded: exit %d\n%s", code, out)
	}
}

func TestDeployReviewerReminderWithoutKeysAndOnJiraFailure(t *testing.T) {
	t.Run("no keys", func(t *testing.T) {
		d := reviewerReminderFixture(t)
		d.write("reminder-no-key.txt", "change\n")
		d.mustPlainCommit("change without a task key")
		d.git("push", "-q", "-u", "origin", "HEAD")
		out, code := d.graft("", "deploy", "uat")
		d.jira.mu.Lock()
		requests := d.jira.requests
		d.jira.mu.Unlock()
		if code != 0 || strings.Contains(out, "under review by") || requests != 0 {
			t.Fatalf("empty task range changed deploy: exit %d, Jira requests %d\n%s", code, requests, out)
		}
	})
	t.Run("Jira unavailable", func(t *testing.T) {
		d := reviewerReminderFixture(t)
		setupReminderCommits(t, d, "PROJ-9", "PROJ-1")
		d.jira.mu.Lock()
		if d.jira.failIssues == nil {
			d.jira.failIssues = map[string]int{}
		}
		d.jira.failIssues["PROJ-9"] = 503
		d.jira.mu.Unlock()
		out, code := d.graft("", "deploy", "uat")
		if code != 0 || !d.stateExists("uat-run") || !strings.Contains(out, "graft: warning: reviewer reminder skipped:") {
			t.Fatalf("Jira failure changed deploy result: exit %d\n%s", code, out)
		}
	})
}
