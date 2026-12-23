package app

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/jira"
)

func TestApprovedDoneParentWithOpenSubtaskIsHeld(t *testing.T) {
	parent := jira.Issue{Key: "PROJ-1", Status: "Done", Done: true, Subtasks: []string{"PROJ-2"}}
	gate := &approvalGate{
		conf:   &config.ApprovedRelease{Statuses: []string{"Ready for release", "Done"}},
		target: &config.DeployTarget{ApprovedRelease: &config.ApprovedRelease{Statuses: []string{"Ready for release", "Done"}}},
		issues: map[string]jira.Issue{"PROJ-1": parent, "PROJ-2": {Key: "PROJ-2", Status: "Testing", Parent: "PROJ-1"}},
	}
	pass, err := gate.item(t.Context(), "PROJ-1")
	if err != nil || pass.ok || !strings.Contains(pass.why, "open subtasks PROJ-2 (Testing)") {
		t.Fatalf("parent gate = %+v, %v; want open subtask refusal", pass, err)
	}
}

func TestDormantNeedsApprovedVersionButNotReadyStatus(t *testing.T) {
	conf := &config.ApprovedRelease{Prefix: "Product ", Statuses: []string{"Ready for release"}, Dormant: []config.DormantReleaseItem{{Key: "PROJ-123", Reason: "test fixture"}}}
	issue := jira.Issue{Key: "PROJ-123", Status: "Testing", FixVersions: []jira.Version{{ID: "v1", Name: "Product 1"}}}
	gate := &approvalGate{conf: conf, issues: map[string]jira.Issue{"PROJ-123": issue}, versions: map[string]bool{"v1": true}}
	pass, err := gate.item(t.Context(), "PROJ-123")
	if err != nil || !pass.ok || pass.label != "Product 1" {
		t.Fatalf("dormant gate = %+v, %v; want pass labelled by its version", pass, err)
	}
	gate.versions["v1"] = false
	pass, err = gate.item(t.Context(), "PROJ-123")
	if err != nil || pass.ok || !strings.Contains(pass.why, "(dormant: still needs an approved version)") {
		t.Fatalf("unapproved dormant gate = %+v, %v", pass, err)
	}
}

// An outside entry in an approved version of its own ships as the old
// dormant form; without one, it passes only until the run links it, and
// reads no version by the name the entry gives.
func TestOutsideDormantWaitsForItsLink(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected Jira request %s", r.URL.Path)
		http.NotFound(w, r)
	}))
	defer srv.Close()
	conf := &config.ApprovedRelease{Prefix: "Product ", Statuses: []string{"Ready for release"}, Dormant: []config.DormantReleaseItem{{Key: "PROJ-60", Reason: "disabled", DisabledBy: "checkout.v2", OutsideVersion: "Product 1"}}}
	gate := &approvalGate{client: jira.New(jira.Credentials{BaseURL: srv.URL}), conf: conf, issues: map[string]jira.Issue{
		"PROJ-60": {Key: "PROJ-60", Status: "Testing"},
	}, versions: map[string]bool{"v2": true}}
	pass, err := gate.item(t.Context(), "PROJ-60")
	if err != nil || !pass.ok || !pass.outside || pass.label != "" {
		t.Fatalf("outside item = %+v, %v; want a pass waiting for its link", pass, err)
	}
	gate.issues["PROJ-60"] = jira.Issue{Key: "PROJ-60", Status: "Testing", FixVersions: []jira.Version{{ID: "v2", Name: "Product 2"}}}
	pass, err = gate.item(t.Context(), "PROJ-60")
	if err != nil || !pass.ok || pass.outside || !pass.ownVersion || pass.label != "Product 2" {
		t.Fatalf("outside item in an approved version = %+v, %v; want the old dormant pass", pass, err)
	}
}

func TestDormantParentDisablesSubtaskAndBypassesOpenSubtasks(t *testing.T) {
	conf := &config.ApprovedRelease{Prefix: "Product ", Statuses: []string{"Ready for release"}, Dormant: []config.DormantReleaseItem{{Key: "PROJ-123", Reason: "disabled parent"}}}
	parent := jira.Issue{Key: "PROJ-123", Status: "Testing", FixVersions: []jira.Version{{ID: "v1", Name: "Product 1"}}, Subtasks: []string{"PROJ-124"}}
	child := jira.Issue{Key: "PROJ-124", Parent: parent.Key, Status: "In Progress"}
	gate := &approvalGate{conf: conf, issues: map[string]jira.Issue{parent.Key: parent, child.Key: child}, versions: map[string]bool{"v1": true}}
	for _, key := range []string{parent.Key, child.Key} {
		pass, err := gate.item(t.Context(), key)
		if err != nil || !pass.ok {
			t.Errorf("dormant parent gate for %s = %+v, %v; want pass", key, pass, err)
		}
	}
}

func TestDormantParentAdviceOnlyRemindsForDoneFeature(t *testing.T) {
	conf := &config.ApprovedRelease{Statuses: []string{"Ready for release", "Done"}, Dormant: []config.DormantReleaseItem{{Key: "PROJ-123", Reason: "disabled parent"}}}
	for _, tc := range []struct {
		status string
		done   bool
		want   string
	}{
		{"Ready for release", false, ""},
		{"Done", true, "PROJ-123 is Done: its dormant entry describes the disabled feature; remove it once the feature is enabled and checked"},
	} {
		var output bytes.Buffer
		parent := jira.Issue{Key: "PROJ-123", Status: tc.status, Done: tc.done}
		gate := &gateRun{app: &App{Stdout: &output}, conf: conf, gate: &approvalGate{conf: conf, issues: map[string]jira.Issue{"PROJ-124": {Key: "PROJ-124", Parent: parent.Key}, parent.Key: parent}}}
		gate.dormantAdvice(t.Context(), []string{"PROJ-124"})
		if tc.want != "" && !strings.Contains(output.String(), tc.want) {
			t.Errorf("advice = %q, want %q", output.String(), tc.want)
		}
		if !tc.done && output.Len() != 0 {
			t.Errorf("Ready item got obsolete close advice: %s", output.String())
		}
	}
}

func TestApprovedPrefixHoldsOpenSubtasksRegardlessOfParentStatus(t *testing.T) {
	gate := &approvalGate{
		conf: &config.ApprovedRelease{Prefix: "Product v", Version: &config.ApprovedReleaseVersion{}},
		issues: map[string]jira.Issue{
			"PROJ-1": {Key: "PROJ-1", Status: "In Progress", Subtasks: []string{"PROJ-2"}},
			"PROJ-2": {Key: "PROJ-2", Status: "Testing", Parent: "PROJ-1"},
		},
	}
	pass, err := gate.item(t.Context(), "PROJ-1")
	if err != nil || pass.ok || !strings.Contains(pass.why, "open subtasks PROJ-2 (Testing)") {
		t.Fatalf("prefix parent gate = %+v, %v; want open subtask refusal", pass, err)
	}
	pass, err = gate.item(t.Context(), "PROJ-2")
	if err != nil || pass.ok || !strings.Contains(pass.why, "open subtasks PROJ-2 (Testing)") {
		t.Fatalf("prefix subtask gate = %+v, %v; want its parent to hold it", pass, err)
	}
}

// skip_keys keeps an item out of review; a release still waits for its
// subtasks, whether the list names the parent or the subtask.
func TestSkipKeysDoNotReleaseOpenSubtasks(t *testing.T) {
	for _, skip := range []string{"PROJ-1", "PROJ-2"} {
		t.Run(skip, func(t *testing.T) {
			target := &config.DeployTarget{ApprovedRelease: &config.ApprovedRelease{Statuses: []string{"Ready for release"}, Version: &config.ApprovedReleaseVersion{}}}
			cfg := &config.Config{Deploy: &config.Deploy{}, ReleaseNotes: &config.ReleaseNotes{Jira: &config.JiraNotes{SkipKeys: []string{skip}}}}
			parent := jira.Issue{Key: "PROJ-1", Status: "Ready for release", Subtasks: []string{"PROJ-2"}}
			gate := newApprovalGate(jira.New(jira.Credentials{}), cfg, target, map[string]jira.Issue{
				"PROJ-1": parent, "PROJ-2": {Key: "PROJ-2", Status: "Testing", Parent: "PROJ-1"},
			})
			why, err := gate.openParent(t.Context(), parent)
			if err != nil || !strings.Contains(why, "PROJ-2 (Testing)") {
				t.Fatalf("openParent = %q, %v; want the open subtask named", why, err)
			}
			v := &releaseVersionCheck{
				gate: &gateRun{conf: target.ApprovedRelease, gate: gate},
				tops: map[string]jira.Issue{"PROJ-1": parent}, umbrellas: map[string]bool{"PROJ-1": true},
			}
			if !v.checkUmbrellas(t.Context()) || len(v.failures) != 1 || !strings.Contains(v.failures[0].Error(), "PROJ-2 (Testing)") {
				t.Fatalf("umbrella failures = %v; want the open subtask named", v.failures)
			}

			// A parent that only collects work of many releases holds none.
			target.ApprovedRelease.NonReleaseParents, v.failures = []string{"PROJ-1"}, nil
			if why, err := gate.openParent(t.Context(), parent); err != nil || why != "" {
				t.Fatalf("a parent that does not ship: openParent = %q, %v", why, err)
			}
			if v.checkUmbrellas(t.Context()) || len(v.failures) != 0 {
				t.Fatalf("a parent that does not ship: umbrella failures = %v", v.failures)
			}
		})
	}
}

func TestApprovedVersionReadTopsAddsNamedParentToUmbrellas(t *testing.T) {
	conf := &config.ApprovedRelease{Version: &config.ApprovedReleaseVersion{}}
	gate := &approvalGate{conf: conf, issues: map[string]jira.Issue{
		"PROJ-1": {Key: "PROJ-1", Subtasks: []string{"PROJ-2"}},
	}}
	v := &releaseVersionCheck{gate: &gateRun{conf: conf, gate: gate, activeKeys: map[string]bool{"PROJ-1": true}}, tops: map[string]jira.Issue{}, umbrellas: map[string]bool{}}
	if v.readTops(t.Context()) || !v.umbrellas["PROJ-1"] {
		t.Fatalf("umbrellas = %v; want directly named parent", v.umbrellas)
	}
}

func TestApprovedVersionKeepsEverySubtaskSourceForOutsideAdvice(t *testing.T) {
	conf := &config.ApprovedRelease{Version: &config.ApprovedReleaseVersion{Match: "^Product"}}
	parent := jira.Issue{Key: "PROJ-170", Subtasks: []string{"PROJ-171", "PROJ-172"}}
	gate := &approvalGate{conf: conf, issues: map[string]jira.Issue{
		"PROJ-170": parent,
		"PROJ-171": {Key: "PROJ-171", Parent: parent.Key, Subtask: true},
		"PROJ-172": {Key: "PROJ-172", Parent: parent.Key, Subtask: true},
	}}
	v := newReleaseVersionCheck(&gateRun{conf: conf, gate: gate, activeKeys: map[string]bool{"PROJ-171": true, "PROJ-172": true}}, false)
	if v.readTops(t.Context()) {
		t.Fatalf("read tops failed: %v", v.failures)
	}
	if got := v.sources[parent.Key]; !slices.Equal(got, []string{"PROJ-171", "PROJ-172"}) {
		t.Fatalf("sources = %v", got)
	}
}

func TestApprovedVersionStatusAdviceDoesNotTargetSubtask(t *testing.T) {
	conf := &config.ApprovedRelease{Statuses: []string{"Ready for release", "Done"}, Version: &config.ApprovedReleaseVersion{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"issues":[{"key":"PROJ-2"}],"isLast":true}`))
	}))
	defer server.Close()
	v := &releaseVersionCheck{
		gate:     &gateRun{conf: conf, gate: &approvalGate{conf: conf, client: jira.New(jira.Credentials{BaseURL: server.URL}), issues: map[string]jira.Issue{"PROJ-2": {Key: "PROJ-2", Parent: "PROJ-1", Status: "Testing"}}}},
		collect:  true,
		tops:     map[string]jira.Issue{"PROJ-2": {Key: "PROJ-2", Parent: "PROJ-1", Status: "Testing"}},
		selected: jira.Version{ID: "v1", Name: "Product 1"},
	}
	if v.checkItems(t.Context()) || len(v.failures) != 1 || !strings.Contains(v.failures[0].Error(), "version-subtasks") || strings.Contains(v.failures[0].Error(), "version-status") {
		t.Fatalf("checkItems failures = %v; want only version-subtasks", v.failures)
	}
}

func TestFreezeIgnoresSubtaskOwnFixVersion(t *testing.T) {
	at := time.Time{}
	gate := &approvalGate{
		issues: map[string]jira.Issue{
			"PROJ-2": {Key: "PROJ-2", Parent: "PROJ-1", FixVersions: []jira.Version{{ID: "v1"}}},
			"PROJ-1": {Key: "PROJ-1"},
		},
		history: map[string]fixVersionHistoryResult{
			"PROJ-2\x00v1\x00" + at.Format(time.RFC3339Nano): {hasAddition: true},
		},
	}
	var matched []string
	if err := checkFreezeIssue(t.Context(), gate, &activeFreeze{versionIDs: []string{"v1"}}, "PROJ-2", &matched); err != nil {
		t.Fatal(err)
	}
	if len(matched) != 0 {
		t.Fatalf("freeze matched %v by the subtask's own version", matched)
	}
}

func TestApprovedVersionUmbrellaAddsNamedTopLevelItem(t *testing.T) {
	conf := &config.ApprovedRelease{Version: &config.ApprovedReleaseVersion{}}
	v := &releaseVersionCheck{
		gate:      &gateRun{conf: conf, gate: &approvalGate{conf: conf, issues: map[string]jira.Issue{"PROJ-2": {Key: "PROJ-2", Status: "Testing"}}}},
		tops:      map[string]jira.Issue{"PROJ-1": {Key: "PROJ-1", Subtasks: []string{"PROJ-2"}}},
		umbrellas: map[string]bool{"PROJ-1": true},
	}
	if !v.checkUmbrellas(t.Context()) || len(v.failures) != 1 || !strings.Contains(v.failures[0].Error(), "PROJ-2") {
		t.Fatalf("umbrella failures = %v; want open subtask refusal", v.failures)
	}
}

// A subtask is done once its code is in the trunk, before the release: it
// goes out by its parent's status and labels alone, never its own.
func TestApprovedSubtaskPassesByItsParentAlone(t *testing.T) {
	for _, tc := range []struct {
		name            string
		subtask, parent jira.Issue
		statuses        []string
		want            bool
	}{
		{name: "done subtask with done approved, parent in progress",
			subtask:  jira.Issue{Key: "PROJ-2", Status: "Done", Done: true, Parent: "PROJ-1"},
			parent:   jira.Issue{Key: "PROJ-1", Status: "In Progress", Subtasks: []string{"PROJ-2"}},
			statuses: []string{"Ready for release", "Done"}},
		{name: "done subtask, parent in progress",
			subtask: jira.Issue{Key: "PROJ-2", Status: "Done", Done: true, Parent: "PROJ-1"},
			parent:  jira.Issue{Key: "PROJ-1", Status: "In Progress", Subtasks: []string{"PROJ-2"}}},
		{name: "labelled subtask in its label's status, parent in progress",
			subtask: jira.Issue{Key: "PROJ-2", Status: "Done", Done: true, Parent: "PROJ-1", Labels: []string{"internal"}},
			parent:  jira.Issue{Key: "PROJ-1", Status: "In Progress", Subtasks: []string{"PROJ-2"}}},
		{name: "done subtask, parent ready",
			subtask: jira.Issue{Key: "PROJ-2", Status: "Done", Done: true, Parent: "PROJ-1"},
			parent:  jira.Issue{Key: "PROJ-1", Status: "Ready for release", Subtasks: []string{"PROJ-2"}},
			want:    true},
		{name: "done subtask, parent ready with another subtask open",
			subtask: jira.Issue{Key: "PROJ-2", Status: "Done", Done: true, Parent: "PROJ-1"},
			parent:  jira.Issue{Key: "PROJ-1", Status: "Ready for release", Subtasks: []string{"PROJ-2", "PROJ-3"}}},
		{name: "subtask in progress, parent ready",
			subtask: jira.Issue{Key: "PROJ-2", Status: "In Progress", Parent: "PROJ-1"},
			parent:  jira.Issue{Key: "PROJ-1", Status: "Ready for release", Subtasks: []string{"PROJ-2"}}},
		{name: "subtask of a labelled parent in the label's status",
			subtask: jira.Issue{Key: "PROJ-2", Status: "Done", Done: true, Parent: "PROJ-1"},
			parent:  jira.Issue{Key: "PROJ-1", Status: "Done", Done: true, Labels: []string{"internal"}, Subtasks: []string{"PROJ-2"}},
			want:    true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			approved := &config.ApprovedRelease{
				Statuses:      []string{"Ready for release"},
				LabelStatuses: map[string][]string{"internal": {"Done"}},
			}
			if tc.statuses != nil {
				approved.Statuses = tc.statuses
			}
			gate := &approvalGate{
				conf:   approved,
				target: &config.DeployTarget{ApprovedRelease: approved},
				issues: map[string]jira.Issue{"PROJ-1": tc.parent, "PROJ-2": tc.subtask,
					"PROJ-3": {Key: "PROJ-3", Status: "In Progress", Parent: "PROJ-1"}},
			}
			pass, err := gate.item(t.Context(), "PROJ-2")
			if err != nil {
				t.Fatal(err)
			}
			if pass.ok != tc.want {
				t.Fatalf("subtask passes = %t (%q), want %t", pass.ok, pass.why, tc.want)
			}
		})
	}
}

// An approved subtask version cannot replace its parent's version.
func TestApprovedSubtaskIgnoresOwnVersion(t *testing.T) {
	gate := &approvalGate{
		conf:     &config.ApprovedRelease{Prefix: "Product v", Version: &config.ApprovedReleaseVersion{}},
		versions: map[string]bool{"2": true},
		issues: map[string]jira.Issue{
			"PROJ-1": {Key: "PROJ-1", Status: "In Progress"},
			"PROJ-2": {Key: "PROJ-2", Status: "Ready for release", Parent: "PROJ-1", FixVersions: []jira.Version{{ID: "2", Name: "Product v1"}}},
		},
	}
	pass, err := gate.item(t.Context(), "PROJ-2")
	if err != nil {
		t.Fatal(err)
	}
	if pass.ok {
		t.Fatalf("subtask passed by its own approved version: %+v", pass)
	}
}

// A subtask's prefix refusal and description name its parent's versions, not
// its own approved one, with and without approved_release.version.
func TestApprovedSubtaskPrefixRefusalNamesItsParent(t *testing.T) {
	for _, version := range []*config.ApprovedReleaseVersion{nil, {}} {
		gate := &approvalGate{
			conf:     &config.ApprovedRelease{Prefix: "Product", Version: version},
			versions: map[string]bool{"2": true},
			issues: map[string]jira.Issue{
				"PROJ-1": {Key: "PROJ-1", Status: "Ready for release", Subtasks: []string{"PROJ-2"}},
				"PROJ-2": {Key: "PROJ-2", Status: "Done", Done: true, Parent: "PROJ-1", FixVersions: []jira.Version{{ID: "2", Name: "Product 2"}}},
			},
		}
		pass, err := gate.item(t.Context(), "PROJ-2")
		if err != nil {
			t.Fatal(err)
		}
		want := `PROJ-2 goes out with its parent PROJ-1, which is not in an approved "Product" version`
		if pass.ok || pass.why != want {
			t.Errorf("version %v: pass %+v, want refusal %q", version != nil, pass, want)
		}
		if got, want := gate.versionsOfRelease(gate.issues["PROJ-2"]), `goes out with its parent PROJ-1: in no "Product" version`; got != want {
			t.Errorf("description %q, want %q", got, want)
		}
		parent := gate.issues["PROJ-1"]
		parent.FixVersions = []jira.Version{{ID: "1", Name: "Product 1"}}
		if got, want := gate.fixVersions(parent), "fix versions Product 1 (approval not read)"; got != want {
			t.Errorf("unread approval %q, want %q", got, want)
		}
	}
}
