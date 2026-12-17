package app

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
)

func TestPublishReleasePageCollectsDormantMergeKey(t *testing.T) {
	setFreezeGitConfig(t)
	repo, _, _ := freezeTrunkFixture(t)
	base := freezeGit(t, repo.Root, "rev-parse", "HEAD")
	writeFreezeCommit(t, repo.Root, "feat: disabled feature implementation")
	side := freezeGit(t, repo.Root, "rev-parse", "HEAD")
	main := freezeGit(t, repo.Root, "commit-tree", base+"^{tree}", "-p", base, "-m", "chore: branch point")
	merge := freezeGit(t, repo.Root, "commit-tree", side+"^{tree}", "-p", main, "-p", side, "-m", "Merge PROJ-123")
	freezeGit(t, repo.Root, "reset", "--hard", merge)

	var published string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/project/PROJ/versions":
			fmt.Fprint(w, `[]`)
		case r.Method == http.MethodGet && r.URL.Path == "/wiki/api/v2/pages/500":
			fmt.Fprint(w, `{"id":"500","spaceId":"space-1"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/wiki/api/v2/pages":
			fmt.Fprint(w, `{"results":[]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/wiki/api/v2/pages":
			var body struct {
				Title string `json:"title"`
				Body  struct {
					Value string `json:"value"`
				} `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode created page: %v", err)
				http.Error(w, "invalid page", http.StatusBadRequest)
				return
			}
			published = body.Body.Value
			fmt.Fprintf(w, `{"id":"501","title":%q,"spaceId":"space-1","version":{"number":1},"body":{"storage":{"value":%q}}}`, body.Title, body.Body.Value)
		default:
			t.Errorf("unexpected Jira request %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	setJiraTestEnv(t, server.URL)

	item := config.DormantReleaseItem{Key: "PROJ-123", Reason: "feature remains disabled"}
	target := &config.DeployTarget{
		ApprovedRelease: &config.ApprovedRelease{Dormant: []config.DormantReleaseItem{item}},
		ReleasePage:     &config.ReleasePage{Parent: "500", Title: "{release}: notes"},
	}
	r := &deployRun{
		name: "prod", version: "test-build", repo: repo, prev: base, head: merge,
		approvedVersions: []string{"Product 1.2.3"}, target: target,
		cfg: &config.Config{ReleaseNotes: &config.ReleaseNotes{Jira: &config.JiraNotes{ProjectKeys: []string{"PROJ"}}}},
	}
	if err := (&App{Stdout: io.Discard, Stderr: io.Discard}).publishReleasePage(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(published, "<h3>ships dormant</h3>") || !strings.Contains(published, "ships dormant: PROJ-123 — feature remains disabled") {
		t.Fatalf("published page omitted dormant key named only by the merge:\n%s", published)
	}
	if len(r.dormantItems) != 1 || r.dormantItems[0].Key != item.Key {
		t.Fatalf("collected dormant items = %+v, want %s", r.dormantItems, item.Key)
	}
}
