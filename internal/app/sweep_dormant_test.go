package app

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/jira"
)

func TestSweepMovesDormantAndOrdinaryItems(t *testing.T) {
	var moved []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {

		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/transitions") {
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		moved = append(moved, strings.Split(r.URL.Path, "/")[5])
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	var output bytes.Buffer
	app := &App{Stdout: &output, Stderr: &output}
	transition := config.NoteTransition{From: []string{"Testing", "Ready for release"}, To: "Done"}
	target := &config.DeployTarget{ApprovedRelease: &config.ApprovedRelease{Dormant: []config.DormantReleaseItem{{Key: "PROJ-123", Reason: "test stand"}}}, ReleaseNotes: &config.TargetNotes{Transitions: []config.NoteTransition{transition}}}
	run := &deployRun{name: "prod", target: target, cfg: &config.Config{}}
	client := jira.New(jira.Credentials{BaseURL: server.URL})
	s := &sweepRun{app: app, r: run, conf: &config.Sweep{Days: 30, StaleDays: 3, Done: "Done"}, notes: &config.JiraNotes{}, client: client, me: "owner", now: time.Now(), apply: true,
		issues: map[string]jira.Issue{
			"PROJ-123": {Key: "PROJ-123", Status: "Testing", AssigneeID: "owner", Transitions: []jira.Transition{{ID: "1", To: "Done", Category: "done"}}},
			"PROJ-124": {Key: "PROJ-124", Status: "Ready for release", AssigneeID: "owner", Transitions: []jira.Transition{{ID: "1", To: "Done", Category: "done"}}},
		}, judged: map[string]bool{}, glint: &glintCheck{},
	}
	now := time.Now()
	s.judge(context.Background(), map[string][]sweptCommit{
		"PROJ-123": {{sha: strings.Repeat("a", 40), when: now, onTarget: true}},
		"PROJ-124": {{sha: strings.Repeat("b", 40), when: now, onTarget: true}},
	})
	if !slices.Equal(moved, []string{"PROJ-123", "PROJ-124"}) {
		t.Fatalf("transition requests = %v, want dormant and ordinary items\n%s", moved, output.String())
	}
	if !s.issues["PROJ-123"].Done {
		t.Errorf("dormant item was not marked Done: %+v", s.issues["PROJ-123"])
	}
	if !s.issues["PROJ-124"].Done {
		t.Errorf("ordinary item was not marked Done: %+v", s.issues["PROJ-124"])
	}
	if !strings.Contains(output.String(), fmt.Sprintf("%s moved to Done", "PROJ-124")) {
		t.Errorf("ordinary move not reported:\n%s", output.String())
	}
}

func TestNoteMoverUsesConfiguredTransition(t *testing.T) {
	var moved []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			moved = append(moved, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	var output bytes.Buffer
	app := &App{Stdout: &output, Stderr: &output}
	mover := &noteMover{app: app, client: jira.New(jira.Credentials{BaseURL: server.URL}), conf: &config.TargetNotes{Transitions: []config.NoteTransition{{From: []string{"Testing"}, To: "Done"}}}, me: "owner", glint: &glintCheck{}}
	issue := jira.Issue{Key: "PROJ-123", Status: "Testing", AssigneeID: "owner", Transitions: []jira.Transition{{ID: "1", To: "Done"}}}
	if got := mover.delivered(context.Background(), issue); got != "Done" {
		t.Fatalf("dormant item status = %q", got)
	}
	if len(moved) != 1 {
		t.Fatalf("Jira transition requests = %v, want one", moved)
	}
	if !strings.Contains(output.String(), "PROJ-123 moved to Done") {
		t.Fatalf("missing dormant transition report:\n%s", output.String())
	}
}

func TestSubtaskFollowsParentTransition(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			requests = append(requests, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		fmt.Fprint(w, `{"key":"PROJ-124","fields":{"summary":"synthetic subtask","status":{"name":"In Progress","statusCategory":{"key":"indeterminate"}},"assignee":{"accountId":"owner"},"issuetype":{"name":"Sub-task","subtask":true},"parent":{"key":"PROJ-123"},"labels":[]},"transitions":[{"id":"1","to":{"name":"Testing"}}]}`)
	}))
	t.Cleanup(server.Close)
	var output bytes.Buffer
	app := &App{Stdout: &output, Stderr: &output}
	conf := &config.TargetNotes{Transitions: []config.NoteTransition{{From: []string{"In Progress"}, To: "Testing"}}, Subtasks: true}
	mover := &noteMover{app: app, client: jira.New(jira.Credentials{BaseURL: server.URL}), conf: conf, me: "owner", glint: &glintCheck{}}
	sub := &subtaskRun{mover: mover, notes: &config.JiraNotes{}, me: "owner", reached: map[string]string{"PROJ-123": "Testing"}, delivered: []jira.Issue{{Key: "PROJ-123", Status: "In Progress", Subtasks: []string{"PROJ-124"}}}}
	sub.follow(context.Background())
	if len(requests) != 1 {
		t.Fatalf("subtask did not follow parent: %v", requests)
	}
	if !strings.Contains(output.String(), "PROJ-124 moved to Testing") {
		t.Fatalf("missing dormant subtask transition:\n%s", output.String())
	}
}

func TestSweepTransitionsDormantParentAndChildWithDoneStatus(t *testing.T) {
	var moved []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			moved = append(moved, strings.Split(r.URL.Path, "/")[5])
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	var output bytes.Buffer
	app := &App{Stdout: &output, Stderr: &output}
	ar := &config.ApprovedRelease{Dormant: []config.DormantReleaseItem{{Key: "PROJ-123", Reason: "parent disabled"}, {Key: "PROJ-126", Reason: "subtask disabled"}}}
	target := &config.DeployTarget{ApprovedRelease: ar, ReleaseNotes: &config.TargetNotes{Transitions: []config.NoteTransition{{From: []string{"Ready for release"}, To: "Done"}}}}
	cfg := &config.Config{Deploy: &config.Deploy{Targets: map[string]*config.DeployTarget{"prod": target}}}
	commits := map[string][]sweptCommit{
		"PROJ-123": {{when: time.Now(), onTarget: true}},
		"PROJ-124": {{when: time.Now(), onTarget: true}},
	}
	s := &sweepRun{app: app, r: &deployRun{name: "prod", target: target, cfg: cfg}, conf: &config.Sweep{Days: 30, StaleDays: 3, Done: "Done"}, notes: &config.JiraNotes{}, client: jira.New(jira.Credentials{BaseURL: server.URL}), me: "owner", now: time.Now(), apply: true, win: &sweepWindow{older: map[string]bool{}, local: map[string]bool{}, read: true}, items: commits,
		issues: map[string]jira.Issue{
			"PROJ-123": {Key: "PROJ-123", Status: "Ready for release", AssigneeID: "owner", Subtasks: []string{"PROJ-124"}, Transitions: []jira.Transition{{ID: "1", To: "Done", Category: "done"}}},
			"PROJ-124": {Key: "PROJ-124", Status: "Done", Done: true, AssigneeID: "owner", Parent: "PROJ-123"},
		}, judged: map[string]bool{}, glint: &glintCheck{},
	}
	s.judge(context.Background(), commits)
	if !slices.Equal(moved, []string{"PROJ-123"}) {
		t.Fatalf("sweep transitions = %v, want dormant parent only (child already Done)", moved)
	}
	if !s.issues["PROJ-123"].Done {
		t.Fatalf("dormant parent was not marked Done: %+v", s.issues["PROJ-123"])
	}
}

func TestSweepClosesLiveParentForDeployedDormantSubtask(t *testing.T) {
	var moved []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			moved = append(moved, strings.Split(r.URL.Path, "/")[5])
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	var output bytes.Buffer
	app := &App{Stdout: &output, Stderr: &output}
	ar := &config.ApprovedRelease{Dormant: []config.DormantReleaseItem{{Key: "PROJ-124", Reason: "child disabled", DisabledBy: "FLAG"}}}
	target := &config.DeployTarget{ApprovedRelease: ar, ReleaseNotes: &config.TargetNotes{Transitions: []config.NoteTransition{{From: []string{"Ready for release"}, To: "Done"}}}}
	cfg := &config.Config{Deploy: &config.Deploy{Targets: map[string]*config.DeployTarget{"prod": target}}}
	commits := map[string][]sweptCommit{
		"PROJ-123": {{when: time.Now(), onTarget: true}},
		"PROJ-124": {{when: time.Now(), onTarget: true}},
	}
	s := &sweepRun{app: app, r: &deployRun{name: "prod", target: target, cfg: cfg}, conf: &config.Sweep{Days: 30, StaleDays: 3, Done: "Done"}, notes: &config.JiraNotes{}, client: jira.New(jira.Credentials{BaseURL: server.URL}), me: "owner", now: time.Now(), apply: true, win: &sweepWindow{older: map[string]bool{}, local: map[string]bool{}, read: true}, items: commits,
		issues: map[string]jira.Issue{
			"PROJ-123": {Key: "PROJ-123", Status: "Ready for release", AssigneeID: "owner", Subtasks: []string{"PROJ-124"}, Transitions: []jira.Transition{{ID: "1", To: "Done", Category: "done"}}},
			"PROJ-124": {Key: "PROJ-124", Status: "Done", Done: true, AssigneeID: "owner", Parent: "PROJ-123"},
		}, judged: map[string]bool{}, glint: &glintCheck{},
	}
	s.judge(context.Background(), commits)
	if !slices.Equal(moved, []string{"PROJ-123"}) {
		t.Fatalf("transition requests = %v, want live parent only; dormant completed child is already Done\n%s", moved, output.String())
	}
	if !s.issues["PROJ-123"].Done {
		t.Fatalf("live parent was not marked Done: %+v", s.issues["PROJ-123"])
	}
}

func TestHeldSubtaskMovesDuringHandoverRetry(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			requests = append(requests, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		fmt.Fprint(w, `{"key":"PROJ-124","fields":{"summary":"synthetic subtask","status":{"name":"In Progress","statusCategory":{"key":"indeterminate"}},"assignee":{"accountId":"owner"},"issuetype":{"name":"Sub-task","subtask":true},"parent":{"key":"PROJ-123"},"labels":[]},"transitions":[{"id":"1","to":{"name":"Testing"}}]}`)
	}))
	t.Cleanup(server.Close)
	var output bytes.Buffer
	app := &App{Stdout: &output, Stderr: &output}
	mover := &noteMover{app: app, client: jira.New(jira.Credentials{BaseURL: server.URL}), conf: &config.TargetNotes{Transitions: []config.NoteTransition{{From: []string{"In Progress"}, To: "Testing"}}}, me: "owner", glint: &glintCheck{}}
	sub := &subtaskRun{mover: mover, notes: &config.JiraNotes{}, reached: map[string]string{}}
	if unread := app.retryHeld(context.Background(), sub, []heldItem{{key: "PROJ-124", after: "PROJ-123"}}, nil); len(unread) != 0 {
		t.Fatalf("unread held tasks: %v", unread)
	}
	if len(requests) != 1 {
		t.Fatalf("handover retry did not transition dormant subtask: %v", requests)
	}
	if !strings.Contains(output.String(), "PROJ-124 moved to Testing") {
		t.Fatalf("missing dormant handover transition:\n%s", output.String())
	}
}

func TestHeldItemWithoutDeliveredWorkIsNotRetried(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			requests = append(requests, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		fmt.Fprint(w, `{"key":"PROJ-123","fields":{"summary":"held item","status":{"name":"In Progress","statusCategory":{"key":"indeterminate"}},"assignee":{"accountId":"owner"},"issuetype":{"name":"Task","subtask":false},"labels":[]},"transitions":[{"id":"1","to":{"name":"Testing"}}]}`)
	}))
	t.Cleanup(server.Close)
	var output bytes.Buffer
	app := &App{Stdout: &output, Stderr: &output}
	mover := &noteMover{app: app, client: jira.New(jira.Credentials{BaseURL: server.URL}), conf: &config.TargetNotes{Transitions: []config.NoteTransition{{From: []string{"In Progress"}, To: "Testing"}}}, me: "owner", glint: &glintCheck{}}
	sub := &subtaskRun{mover: mover, reached: map[string]string{}, delivery: deliveryAt(&deployRun{}, "", nil)}
	if unread := app.retryHeld(context.Background(), sub, []heldItem{{key: "PROJ-123"}}, nil); len(unread) != 0 {
		t.Fatalf("undelivered held item remained held: %v", unread)
	}
	if len(requests) != 0 {
		t.Fatalf("undelivered held item was retried: %v", requests)
	}
	if !strings.Contains(output.String(), "PROJ-123 is held no more: its work is not on") {
		t.Fatalf("missing release of stale hold:\n%s", output.String())
	}
}
