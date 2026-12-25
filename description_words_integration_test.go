package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestDeployDescriptionWordsReminder(t *testing.T) {
	t.Parallel()
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		return strings.Replace(deployConfig(state, q), "    skip_keys: [PROJ-40]\n", "    skip_keys: [PROJ-40]\n    description_words: [internal, gate, гейт]\n", 1)
	})
	d.jira.descriptions = map[string]any{
		"PROJ-1": map[string]any{"type": "doc", "version": 1, "content": []any{map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": "Internal gate details"}}}}},
		"PROJ-2": "A clear description for readers.",
		"PROJ-3": "",
		"PROJ-4": "subtask gate",
		"PROJ-5": "Navigate through the menu.",
		"PROJ-6": "Исправлено гейтом.",
	}
	d.jira.parents = map[string]string{"PROJ-4": "PROJ-1"}
	d.jira.assignees = map[string]string{"PROJ-3": "me", "PROJ-4": "me"}
	d.jira.statuses = map[string]string{"PROJ-4": "In Progress"}
	d.mustGraft("deploy", "uat")
	d.jira.mu.Lock()
	d.jira.issueReads = nil
	d.jira.issueFields = nil
	d.jira.mu.Unlock()
	d.commits("fix: PROJ-1 poor description", "fix: PROJ-2 clear description", "fix: PROJ-3 empty description", "fix: PROJ-4 subtask", "fix: PROJ-5 navigate", "fix: PROJ-6 гейтом")
	out, code := d.graft("", "deploy", "check", "uat")
	if code != 0 {
		t.Fatalf("description reminder changed deploy check exit: %d\n%s", code, out)
	}
	wantLines(t, out, []string{
		`release_notes.jira.description_words: PROJ-1: found "Internal"; please rewrite the description for the reader`,
		`release_notes.jira.description_words: PROJ-6: found "гейтом"; please rewrite the description for the reader`,
		"release_notes.jira.description_words: PROJ-3: the description has no text; please write it for the reader",
	}, []string{"PROJ-2: found", "PROJ-4: found", "PROJ-5: found"})
}

func TestDeployDescriptionWordsIgnoresOtherOwners(t *testing.T) {
	t.Parallel()
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		return strings.Replace(deployConfig(state, q), "    skip_keys: [PROJ-40]\n", "    skip_keys: [PROJ-40]\n    description_words: [gate]\n", 1)
	})
	d.jira.descriptions = map[string]any{"PROJ-1": "gate details"}
	d.jira.assignees = map[string]string{"PROJ-1": "anna"}
	d.mustGraft("deploy", "uat")
	d.jira.mu.Lock()
	d.jira.issueReads = nil
	d.jira.issueFields = nil
	d.jira.mu.Unlock()
	d.commits("fix: PROJ-1 foreign task description")
	out, code := d.graft("", "deploy", "check", "uat")
	if code != 0 || strings.Contains(out, "description_words") {
		t.Fatalf("foreign task got a description reminder: exit %d\n%s", code, out)
	}
}

func TestDeployDescriptionWordsKeepsReadWarning(t *testing.T) {
	t.Parallel()
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		return strings.Replace(deployConfig(state, q), "    skip_keys: [PROJ-40]\n", "    skip_keys: [PROJ-40]\n    description_words: [gate]\n", 1)
	})
	d.mustGraft("deploy", "uat")
	d.jira.failIssues = map[string]int{"PROJ-1": http.StatusInternalServerError}
	d.commits("fix: PROJ-1 task description")
	out, _ := d.graft("", "deploy", "uat")
	if !strings.Contains(out, "release note for PROJ-1 not posted:") {
		t.Fatalf("missing release note failure warning:\n%s", out)
	}
	if strings.Contains(out, "description_words") {
		t.Fatalf("reported a description reminder after issue read failure:\n%s", out)
	}
}

func TestDeployDescriptionWordsParseErrorDoesNotBlockComment(t *testing.T) {
	t.Parallel()
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		return strings.Replace(deployConfig(state, q), "    skip_keys: [PROJ-40]\n", "    skip_keys: [PROJ-40]\n    description_words: [gate]\n", 1)
	})
	d.mustGraft("deploy", "uat")
	d.jira.descriptions = map[string]any{"PROJ-1": map[string]any{"type": "doc", "content": "malformed"}}
	d.commits("fix: PROJ-1 task description")
	out, _ := d.graft("", "deploy", "uat")
	if !strings.Contains(out, "could not read the description of PROJ-1:") {
		t.Fatalf("missing description parse error:\n%s", out)
	}
	if got := len(d.jira.comments["PROJ-1"]); got != 1 {
		t.Fatalf("comments for PROJ-1 = %d, want one despite description parse error", got)
	}
}

func TestDeployDescriptionWordsReminderOnceOnDeploy(t *testing.T) {
	t.Parallel()
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		return strings.Replace(deployConfig(state, q), "    skip_keys: [PROJ-40]\n", "    skip_keys: [PROJ-40]\n    description_words: [gate]\n", 1)
	})
	d.mustGraft("deploy", "uat")
	d.jira.descriptions = map[string]any{"PROJ-1": "gate details"}
	d.commits("fix: PROJ-1 poor description")
	out, _ := d.graft("", "deploy", "uat")
	want := `release_notes.jira.description_words: PROJ-1: found "gate"; please rewrite the description for the reader`
	if strings.Count(out, want) != 1 {
		t.Fatalf("reminder count = %d, want one:\n%s", strings.Count(out, want), out)
	}
}

func TestDeployDescriptionWordsOmittedWithoutConfig(t *testing.T) {
	t.Parallel()
	d := workKeysRepo(t)
	d.jira.descriptions = map[string]any{"PROJ-1": "internal gate"}
	d.mustGraft("deploy", "uat")
	d.jira.mu.Lock()
	d.jira.issueReads = nil
	d.jira.issueFields = nil
	d.jira.mu.Unlock()
	d.commits("fix: PROJ-1 description")
	out, code := d.graft("", "deploy", "check", "uat")
	if code != 0 || strings.Contains(out, "description_words") {
		t.Fatalf("without configuration, description reminder changed check: exit %d\n%s", code, out)
	}
	d.jira.mu.Lock()
	reads := d.jira.issueReads["PROJ-1"]
	fields := d.jira.issueFields["PROJ-1"]
	d.jira.mu.Unlock()
	if reads != 1 {
		t.Fatalf("PROJ-1 Jira issue reads = %d, want one", reads)
	}
	if strings.Contains(fields, "description") {
		t.Fatalf("description field requested without configuration: %q", fields)
	}
}
