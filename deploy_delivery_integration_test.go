package main

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func deliveryFixture(t *testing.T, dormant, hold bool) *deployFixture {
	t.Helper()
	d := newDeployFixture(t, func(state string, q func(string) string) string {
		cfg := strings.Replace(versionGateConfig(state, q), "envs:", "tasks:\n  probe: {remote: false, run: [echo, probe]}\nenvs:", 1)
		gate := "approved_release: {statuses: [Ready for release, Done], prefix: 'Product v'"
		if dormant {
			gate += ", dormant: [{key: PROJ-123, reason: pilot, disabled_by: FLAG}]"
		}
		move := "from: [Ready for release], to: Done"
		if hold {
			move += ", assign: qa, require_comment: How to check"
		}
		return strings.Replace(cfg, "approved_release: {statuses: [Ready for release, Done]}", gate+"}\n      release_notes: {transitions: [{"+move+"}], subtasks: true}", 1)
	})
	d.env = append(d.env, "XDG_CACHE_HOME="+t.TempDir())
	writeFile(t, d.state+"/gate-sha", d.git("rev-parse", "HEAD")+"\n")
	d.jira.setVersions(productVersions(), map[string][]string{"PROJ-123": {"10030"}, "PROJ-130": {"10030"}})
	d.jira.setApprovers(map[string][]string{"10030": {"APPROVED", "APPROVED"}})
	d.setStatuses(map[string]string{"PROJ-123": "Ready for release", "PROJ-126": "Done", "PROJ-130": "Ready for release"})
	return d
}

func removePilot(t *testing.T, d *deployFixture, sha string) {
	t.Helper()
	if err := os.Remove(d.work + "/pilot.txt"); err != nil {
		t.Fatal(err)
	}
	d.mustFixtureCommit("Revert \"feat: PROJ-123 pilot\"\n\nThis reverts commit " + sha + ".")
}

func TestDeployHandoverDelivery(t *testing.T) {
	for _, kind := range []string{"live", "dormant"} {
		t.Run(kind, func(t *testing.T) {
			for _, source := range []string{"completed child", "restored body key"} {
				t.Run(source, func(t *testing.T) {
					d := deliveryFixture(t, kind == "dormant", false)
					if source == "completed child" {
						d.setParents(map[string]string{"PROJ-126": "PROJ-123"})
						d.commitFile("child.txt", "feat: PROJ-126 child work")
					} else {
						work := d.commitFile("pilot.txt", "feat: pilot\n\nPROJ-123")
						for range 2 {
							d.run(d.work, "git", "-c", "core.hooksPath=/dev/null", "revert", "--no-edit", "HEAD")
						}
						if d.git("rev-parse", "HEAD:pilot.txt") != d.git("rev-parse", work+":pilot.txt") {
							t.Fatal("pilot was not restored")
						}
					}
					writeFile(t, d.state+"/gate-sha", d.git("rev-parse", "HEAD")+"\n")
					out, code := d.graft("", "deploy", "handover", "prod", "PROJ-123")
					_, moved := d.jira.snapshot()
					if code != 0 || d.status("PROJ-123") != "Done" || !slices.Equal(moved, []string{"PROJ-123"}) {
						t.Errorf("exit=%d moved=%v\n%s", code, moved, out)
					}
				})
			}
			t.Run("empty merge", func(t *testing.T) {
				d := deliveryFixture(t, kind == "dormant", false)
				head, tree := d.git("rev-parse", "HEAD"), d.git("rev-parse", "HEAD^{tree}")
				side := d.git("commit-tree", tree, "-p", head, "-m", "feat: unrelated side")
				merge := d.git("commit-tree", tree, "-p", head, "-p", side, "-m", "Merge PROJ-123")
				writeFile(t, d.state+"/gate-sha", merge+"\n")
				out, code := d.graft("", "deploy", "handover", "prod", "PROJ-123")
				if code == 0 || !strings.Contains(out, "has no work commit") || d.status("PROJ-123") != "Ready for release" || len(d.jira.nonGET) != 0 {
					t.Errorf("exit=%d writes=%v\n%s", code, d.jira.nonGET, out)
				}
			})
		})
	}
}

func TestDeployFollowUnknownRevert(t *testing.T) {
	for _, reverted := range []bool{true, false} {
		name := "empty child"
		if reverted {
			name = "reverted child"
		}
		t.Run(name, func(t *testing.T) {
			d := deliveryFixture(t, true, false)
			d.setParents(map[string]string{"PROJ-123": "PROJ-130"})
			const unknown = "ffeeddccbbaa99887766554433221100ffeeddcc"
			prev := d.commitFile("old.txt", "Revert \"unrelated old work\"\n\nThis reverts commit "+unknown+".")
			writeFile(t, d.state+"/gate-sha", prev+"\n")
			if reverted {
				removePilot(t, d, d.commitFile("pilot.txt", "feat: PROJ-123 pilot"))
			}
			d.commitFile("parent.txt", "feat: PROJ-130 parent")
			out := d.mustGraft("deploy", "prod")
			_, moved := d.jira.snapshot()
			if !strings.Contains(out, unknown) || !slices.Equal(moved, []string{"PROJ-130"}) || d.status("PROJ-123") != "Ready for release" || d.status("PROJ-130") != "Done" {
				t.Errorf("moves after unknown revert: %v\n%s", moved, out)
			}
		})
	}
}

func TestDeployCheckHeldRollback(t *testing.T) {
	for _, kind := range []string{"live", "dormant"} {
		t.Run(kind, func(t *testing.T) {
			d := deliveryFixture(t, kind == "dormant", true)
			work := d.commitFile("pilot.txt", "feat: PROJ-123 pilot")
			if out := d.mustGraft("deploy", "prod"); !strings.Contains(out, "PROJ-123: NOT MOVED to Done") {
				t.Fatalf("item not held:\n%s", out)
			}
			d.jira.mu.Lock()
			d.jira.written = map[string][]fakeComment{"PROJ-123": {{author: "me", created: time.Now(), text: "How to check: run it"}}}
			d.jira.nonGET = nil
			d.jira.mu.Unlock()
			removePilot(t, d, work)
			out := d.mustGraft("deploy", "check", "prod")
			if strings.Contains(out, "PROJ-123: Ready for release → Done") || !strings.Contains(out, "its work is not on prod") || len(d.jira.nonGET) != 0 {
				t.Errorf("rollback preview writes=%v\n%s", d.jira.nonGET, out)
			}
			out = d.mustGraft("deploy", "prod")
			if d.status("PROJ-123") != "Ready for release" || len(d.jira.nonGET) != 0 || len(d.jira.assigned) != 0 {
				t.Errorf("rollback writes=%v assigned=%v\n%s", d.jira.nonGET, d.jira.assigned, out)
			}
		})
	}
}
