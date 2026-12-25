package main

import (
	"strings"
	"testing"
)

func TestDeployDormantMergeKeyAppearsInSummary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		unapproved bool
	}{
		{name: "approved deploy"},
		{name: "unapproved deploy", unapproved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDeployFixture(t, func(state string, q func(string) string) string {
				cfg := strings.Replace(deployConfig(state, q),
					`approved_release: {prefix: "Product v", ignore_paths: ["docs/**", "*.md"]}`,
					`approved_release: {prefix: "Product v", ignore_paths: ["docs/**", "*.md", "dormant.txt"], dormant: [{key: PROJ-123, reason: feature remains disabled, disabled_by: flag feature.v2, outside_version: "Product v1.2.9"}]}`,
					1)
				return cfg
			})
			root := d.git("rev-parse", "HEAD")
			tree := d.git("rev-parse", "HEAD^{tree}")
			base := d.git("commit-tree", tree, "-p", root, "-m", "chore: fixture baseline")
			d.git("reset", "--hard", base)
			d.git("push", "-q", "origin", "HEAD")
			d.mustGraft("deploy", "--unapproved", "live")
			d.jira.setVersions(productVersions(), map[string][]string{"PROJ-123": {"10030"}})
			d.jira.setApprovers(map[string][]string{"10030": {"APPROVED", "APPROVED"}})
			d.jira.mu.Lock()
			d.jira.statuses["PROJ-123"] = "Done"
			d.jira.mu.Unlock()

			base = d.git("rev-parse", "HEAD")
			side := d.plainCommitFile("dormant.txt", "feat: disabled feature implementation")
			d.git("reset", "--hard", base)
			tree = d.git("rev-parse", side+"^{tree}")
			merge := d.git("commit-tree", tree, "-p", base, "-p", side, "-m", "Merge PROJ-123")
			d.git("reset", "--hard", merge)
			d.git("push", "-q", "origin", "HEAD")

			args := []string{"deploy", "live"}
			if tc.unapproved {
				args = []string{"deploy", "--unapproved", "live"}
			}
			out := d.mustGraft(args...)
			if !strings.Contains(out, "ships dormant: PROJ-123 — feature remains disabled") {
				t.Errorf("merge-key dormant item missing from deploy summary:\n%s", out)
			}
		})
	}
}
