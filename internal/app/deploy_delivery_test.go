package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
)

func heldDeliveryRun(t *testing.T, w *withheldRepo, head string, held []heldItem) *deployRun {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/rest/api/3/myself":
			fmt.Fprint(rw, `{"accountId":"owner"}`)
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/rest/api/3/issue/"):
			fmt.Fprintf(rw, `{"key":%q,"fields":{"status":{"name":"Ready for release","statusCategory":{"key":"indeterminate"}},"assignee":{"accountId":"owner"},"issuetype":{"name":"Task"}},"transitions":[{"id":"1","to":{"name":"Done","statusCategory":{"key":"done"}}}]}`, filepath.Base(r.URL.Path))
		default:
			t.Errorf("unexpected Jira request %s %s", r.Method, r.URL)
			http.NotFound(rw, r)
		}
	}))
	t.Cleanup(srv.Close)
	setJiraTestEnv(t, srv.URL)
	r := &deployRun{repo: w.repo, name: "prod", prev: head, head: head, glint: &glintCheck{},
		cfg:    &config.Config{ReleaseNotes: &config.ReleaseNotes{Jira: &config.JiraNotes{ProjectKeys: []string{"PROJ"}}}},
		target: &config.DeployTarget{ReleaseNotes: &config.TargetNotes{Transitions: []config.NoteTransition{{From: []string{"Ready for release"}, To: "Done"}}}},
	}
	if err := writeHeld(r, held); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestReleaseNotesPreserveHeldOnUnknownRevert(t *testing.T) {
	w := newWithheldRepo(t, "base")
	w.commitText("pilot", "work", "feat: PROJ-123 pilot")
	head := w.commitText("old", "old", "revert: unrelated\n\nThis reverts commit ffeeddccbbaa99887766554433221100ffeeddcc.")
	r := heldDeliveryRun(t, w, head, []heldItem{{key: "PROJ-123"}})
	var out bytes.Buffer
	a := &App{Stdout: &out, Stderr: &out}
	a.releaseNotes(t.Context(), r)
	held, err := readHeld(r)
	if err != nil || len(held) != 1 || held[0].key != "PROJ-123" || !strings.Contains(out.String(), "ffeeddcc") {
		t.Errorf("held=%v err=%v\n%s", held, err, out.String())
	}
}

// Extend one synthetic history with a side branch and merge every 50
// commits, without starting a separate Git process for each commit.
func deliveryHistory(t *testing.T, w *withheldRepo, base string, n int) string {
	t.Helper()
	var stream bytes.Buffer
	for i := 1; i <= n; i++ {
		parent := fmt.Sprintf(":%d", i-1)
		if i == 1 {
			parent = base
		}
		if i%50 == 49 || i%50 == 0 {
			parent = fmt.Sprintf(":%d", i-2)
		}
		subject := "feat: PROJ-300 unrelated"
		if i%50 == 0 {
			subject = "Merge branch"
		}
		fmt.Fprintf(&stream, "commit refs/heads/history\nmark :%d\ncommitter Test <test@example.invalid> %d +0000\ndata %d\n%s\nfrom %s\n", i, 1700000000+i, len(subject), subject, parent)
		if i%50 == 0 {
			fmt.Fprintf(&stream, "merge :%d\n", i-1)
		}
		fmt.Fprintf(&stream, "M 100644 inline changes.txt\ndata 1\n%d\n\n", i%10)
	}
	if _, err := w.repo.GitInput(&stream, nil, "fast-import", "--quiet"); err != nil {
		t.Fatal(err)
	}
	return w.git("rev-parse", "history")
}

func TestReleaseNotesGitCallsIndependentOfHistory(t *testing.T) {
	w := newWithheldRepo(t, "base")
	head := deliveryHistory(t, w, w.head(), 500)
	var held []heldItem
	for i := range 20 {
		held = append(held, heldItem{key: fmt.Sprintf("PROJ-%d", 200+i)})
	}
	count := func() int {
		t.Helper()
		r := heldDeliveryRun(t, w, head, held)
		trace := filepath.Join(t.TempDir(), "git.jsonl")
		t.Setenv("GIT_TRACE2_EVENT", trace)
		var out bytes.Buffer
		a := &App{Stdout: &out, Stderr: &out}
		a.releaseNotes(t.Context(), r)
		if strings.Count(out.String(), "its work is not on prod") != len(held) {
			t.Fatalf("did not check all held keys:\n%s", out.String())
		}
		raw, err := os.ReadFile(trace)
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		for line := range strings.Lines(string(raw)) {
			var e struct{ Event string }
			if err := json.Unmarshal([]byte(line), &e); err != nil {
				t.Fatal(err)
			}
			if e.Event == "start" {
				calls++
			}
		}
		return calls
	}
	before := count()
	head = deliveryHistory(t, w, head, 2000)
	if after := count(); before == 0 || after != before {
		t.Fatalf("git calls with 20 held keys: %d before, %d after unrelated merges", before, after)
	}
}

func TestHandoverDeliveryRevertChain(t *testing.T) {
	w := newWithheldRepo(t, "base")
	work := w.commitText("pilot", "work", "feat: pilot\n\nPROJ-123")
	r := &deployRun{repo: w.repo, cfg: &config.Config{ReleaseNotes: &config.ReleaseNotes{Jira: &config.JiraNotes{ProjectKeys: []string{"PROJ"}}}}, target: &config.DeployTarget{}}
	check := func(want deliveryState, withheld ...string) {
		t.Helper()
		d := deliveryAt(r, w.head(), withheld)
		if err := d.check([]string{"PROJ-123", "PROJ-124"}); err != nil {
			t.Fatal(err)
		}
		if d.state["PROJ-123"] != want || d.state["PROJ-124"] != noWork {
			t.Fatalf("work=%v, want PROJ-123=%v and no PROJ-124 work", d.state, want)
		}
	}
	check(workPresent)
	check(workWithheld, work)
	for _, want := range []deliveryState{workReverted, workPresent, workReverted, workPresent} {
		w.revert(w.head())
		check(want)
	}
	w.commitText("another", "change", "feat: PROJ-123 follow-up after PROJ-124")
	check(workPresent, work)
}

func TestHandoverDeliveryGitError(t *testing.T) {
	w := newWithheldRepo(t, "base")
	d := deliveryAt(&deployRun{repo: w.repo, name: "prod", target: &config.DeployTarget{}}, "missing-revision", nil)
	for _, key := range []string{"PROJ-123", "PROJ-124"} {
		if err := d.check([]string{key}); err == nil || !strings.Contains(err.Error(), "missing-revision") {
			t.Fatalf("delivery of %s after Git failure: %v", key, err)
		}
	}
}

func TestReleaseNotesOlderWorkAcrossDeploys(t *testing.T) {
	w := newWithheldRepo(t, "base")
	work := w.commitText("pilot", "work", "feat: pilot\n\nPROJ-123")
	head := deliveryHistory(t, w, work, 600)
	tree := w.git("rev-parse", head+"^{tree}")
	r := &deployRun{repo: w.repo, name: "prod", cfg: &config.Config{ReleaseNotes: &config.ReleaseNotes{Jira: &config.JiraNotes{ProjectKeys: []string{"PROJ"}}}}, target: &config.DeployTarget{}}
	check := func(want deliveryState, withheld ...string) {
		t.Helper()
		d := deliveryAt(r, head, withheld)
		if err := d.check([]string{"PROJ-123", "PROJ-124"}); err != nil {
			t.Fatal(err)
		}
		if d.state["PROJ-123"] != want || d.state["PROJ-124"] != noWork {
			t.Fatalf("work=%v, want PROJ-123=%v only", d.state, want)
		}
	}
	check(workPresent)
	check(workWithheld, work)
	// Neither the revert nor the return names the original key.
	head = w.git("commit-tree", tree, "-p", head, "-m", "revert: take out pilot\n\nThis reverts commit "+work[:12]+".")
	check(workReverted)
	head = w.git("commit-tree", tree, "-p", head, "-m", "revert: return pilot\n\nThis reverts commit "+head+".")
	check(workPresent)
}

func TestReleaseNotesReturnAcrossPreviousDeploy(t *testing.T) {
	w := newWithheldRepo(t, "base")
	work := w.commitText("pilot", "work", "feat: pilot\n\nPROJ-123")
	w.revert(work)
	prev := w.head()
	w.revert(prev)
	r := &deployRun{repo: w.repo, prev: prev, head: w.head(), cfg: &config.Config{ReleaseNotes: &config.ReleaseNotes{Jira: &config.JiraNotes{ProjectKeys: []string{"PROJ"}}}}, target: &config.DeployTarget{}}
	keys, reverted, _, err := deliveredKeys(r)
	if err != nil || len(keys) != 1 || keys[0] != "PROJ-123" || len(reverted) != 0 {
		t.Fatalf("keys=%v reverted=%v err=%v", keys, reverted, err)
	}
}
