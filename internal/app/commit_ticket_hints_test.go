package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/jira"
	"github.com/aiseeq/graft/v2/internal/message"
)

// commitTicketHints runs the advisory path without a repository for tests that
// only exercise Jira hints and ordinary code paths.
func (a *App) commitTicketHints(ctx context.Context, cfg *config.Config, msg string, paths []string) {
	batch := a.readCommitTicketHints(ctx, cfg, msg)
	a.writeCommitTicketHints(cfg, batch)
	a.writeNonReleaseParentHints(cfg, batch, paths, func() ([]string, error) { return nil, nil })
}

func commitHintConfig() *config.Config {
	return &config.Config{
		Ticket:       &config.Ticket{Regexp: regexp.MustCompile(`[A-Z]+-[0-9]+`)},
		ReleaseNotes: &config.ReleaseNotes{Jira: &config.JiraNotes{ProjectKeys: []string{"PROJ"}}},
		Deploy: &config.Deploy{Targets: map[string]*config.DeployTarget{
			"test": {ReleaseNotes: &config.TargetNotes{Transitions: []config.NoteTransition{{From: []string{"Open"}, To: "In Progress", Types: []string{"Task"}}}}},
		}},
	}
}

func setupCommitHintJira(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	useCommitHintJira(t, server.URL)
	return server
}

func useCommitHintJira(t *testing.T, url string) {
	t.Helper()
	configHome := t.TempDir()
	envFile := filepath.Join(t.TempDir(), "jira.env")
	if err := os.WriteFile(envFile, []byte("JIRA_BASE_URL="+url+"\nJIRA_EMAIL=synthetic@example.invalid\nJIRA_API_TOKEN=synthetic-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(configHome, "graft"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configHome, "graft", "config.yaml"), []byte("jira:\n  env_file: "+envFile+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", configHome)
}

// setupVirtualCommitHintJira is setupCommitHintJira for a synctest bubble:
// server and client talk over in-memory connections, because a read from a
// socket would keep the bubble's clock still. The client is the real one with
// the real http.Transport under it, so a deadline cuts a request as it does
// on the network.
func setupVirtualCommitHintJira(t *testing.T, handler http.Handler) {
	t.Helper()
	l := &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
	server := &httptest.Server{Listener: l, Config: &http.Server{Handler: handler}}
	server.Start()
	t.Cleanup(server.Close)
	old := http.DefaultTransport
	transport := &http.Transport{DialContext: l.dial}
	http.DefaultTransport = transport
	t.Cleanup(func() {
		http.DefaultTransport = old
		transport.CloseIdleConnections()
	})
	useCommitHintJira(t, server.URL)
}

type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.closed:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "jira.example.invalid" }

func commitHintJiraHandler(assigneeID, assigneeName, issueType, issueStatus string, subtask bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/rest/api/3/issue/PROJ-"):
			assignee := "null"
			if assigneeID != "" {
				assignee = fmt.Sprintf(`{"accountId":%q,"displayName":%q}`, assigneeID, assigneeName)
			}
			fmt.Fprintf(w, `{"fields":{"status":{"name":%q,"statusCategory":{"key":"new"}},"assignee":%s,"issuetype":{"name":%q,"subtask":%t}}}`, issueStatus, assignee, issueType, subtask)
		case r.URL.Path == "/rest/api/3/myself":
			fmt.Fprint(w, `{"accountId":"token-user"}`)
		default:
			http.NotFound(w, r)
		}
	}
}

func TestCommitTicketHintsAssigneeAndTransitions(t *testing.T) {
	for _, test := range []struct {
		name        string
		assigneeID  string
		assignee    string
		typeName    string
		status      string
		subtask     bool
		transitions bool
		skip        []string
		want        []string
		absent      []string
	}{
		{name: "foreign task", assigneeID: "other", assignee: "Alex Example", typeName: "Task", status: "Open", want: []string{"PROJ-123 is Alex Example 's task", "deploying to test moves PROJ-123 to In Progress"}},
		{name: "own task", assigneeID: "token-user", assignee: "Me", typeName: "Task", status: "Open", absent: []string{"is Me 's task"}, want: []string{"deploying to test moves PROJ-123"}},
		{name: "unassigned task", typeName: "Task", status: "Open", want: []string{"PROJ-123 has no assignee; the commit lands in its Development", "deploying to test moves PROJ-123"}},
		{name: "subtask", assigneeID: "other", assignee: "Alex", typeName: "Sub-task", status: "Open", subtask: true, absent: []string{"deploying to test"}, want: []string{"is Alex 's task"}},
		{name: "no matching target transitions", typeName: "Task", status: "Open", transitions: true, absent: []string{"deploying to test"}},
		{name: "case-insensitive type", typeName: "task", status: "Open", want: []string{"deploying to test moves PROJ-123 to In Progress"}},
		{name: "already at earlier target", typeName: "Task", status: "Testing", transitions: true, absent: []string{"deploying to test"}},
		{name: "skip key", assigneeID: "other", assignee: "Alex", typeName: "Task", status: "Open", skip: []string{"PROJ-123"}, absent: []string{"deploying to test"}, want: []string{"is Alex 's task"}},
		{name: "other skip key", typeName: "Task", status: "Open", skip: []string{"PROJ-9"}, want: []string{"deploying to test moves PROJ-123 to In Progress"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			setupCommitHintJira(t, commitHintJiraHandler(test.assigneeID, test.assignee, test.typeName, test.status, test.subtask))
			cfg := commitHintConfig()
			cfg.ReleaseNotes.Jira.SkipKeys = test.skip
			if test.transitions {
				cfg.Deploy.Targets["test"].ReleaseNotes.Transitions = nil
			}
			if test.name == "already at earlier target" {
				cfg.Deploy.Targets["test"].ReleaseNotes.Transitions = []config.NoteTransition{
					{From: []string{"Open"}, To: "Testing", Types: []string{"Task"}},
					{From: []string{"Testing"}, To: "Done", Types: []string{"Task"}},
				}
			}
			var stderr bytes.Buffer
			(&App{Stderr: &stderr}).commitTicketHints(t.Context(), cfg, "feat: work PROJ-123", nil)
			for _, want := range test.want {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("hint output %q does not contain %q", stderr.String(), want)
				}
			}
			for _, absent := range test.absent {
				if strings.Contains(stderr.String(), absent) {
					t.Errorf("hint output %q unexpectedly contains %q", stderr.String(), absent)
				}
			}
		})
	}
}

func commitTicketNonReleaseHint(t *testing.T, parent string, configure bool, paths []string) string {
	t.Helper()
	setupCommitHintJira(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/api/3/issue/PROJ-2":
			fmt.Fprintf(w, `{"fields":{"status":{"name":"Open","statusCategory":{"key":"new"}},"issuetype":{"name":"Sub-task","subtask":true},"parent":{"key":%q}}}`, parent)
		case "/rest/api/3/myself":
			fmt.Fprint(w, `{"accountId":"token-user"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	cfg := commitHintConfig()
	target := &config.DeployTarget{ApprovedRelease: &config.ApprovedRelease{NonReleaseParents: []string{"PROJ-1"}}}
	if configure {
		target.ApprovedRelease.Ignore = []*regexp.Regexp{regexp.MustCompile(`^ignored/`)}
		cfg.Deploy.Targets["prod"] = target
	}
	var stderr bytes.Buffer
	(&App{Stderr: &stderr}).commitTicketHints(t.Context(), cfg, "PROJ-2", paths)
	return stderr.String()
}

func TestCommitTicketHintsNonReleaseParentWarnsForCode(t *testing.T) {
	out := commitTicketNonReleaseHint(t, "PROJ-1", true, []string{"src/app.go"})
	want := "graft: PROJ-2 is a subtask of PROJ-1, which does not go to release (approved_release.non_release_parents of prod); code for the release goes under a subtask of the release task"
	if !strings.Contains(out, want) {
		t.Fatalf("output %q does not contain %q", out, want)
	}
}

func TestCommitTicketHintsCombineTargetsForOneSubtask(t *testing.T) {
	setupCommitHintJira(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/api/3/issue/PROJ-2":
			fmt.Fprint(w, `{"fields":{"status":{"name":"Open","statusCategory":{"key":"new"}},"issuetype":{"name":"Sub-task","subtask":true},"parent":{"key":"PROJ-1"}}}`)
		case "/rest/api/3/myself":
			fmt.Fprint(w, `{"accountId":"token-user"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	cfg := commitHintConfig()
	for _, name := range []string{"prod", "stage"} {
		cfg.Deploy.Targets[name] = &config.DeployTarget{ApprovedRelease: &config.ApprovedRelease{NonReleaseParents: []string{"PROJ-1"}}}
	}
	var stderr bytes.Buffer
	(&App{Stderr: &stderr}).commitTicketHints(t.Context(), cfg, "PROJ-2", []string{"src/app.go"})
	const warning = "PROJ-2 is a subtask of PROJ-1, which does not go to release"
	if strings.Count(stderr.String(), warning) != 1 || !strings.Contains(stderr.String(), "approved_release.non_release_parents of prod, stage)") {
		t.Fatalf("expected one warning listing both targets, got %q", stderr.String())
	}
}

func TestCommitTicketHintsNonReleaseParentIgnoresIgnoredPaths(t *testing.T) {
	out := commitTicketNonReleaseHint(t, "PROJ-1", true, []string{"ignored/notes.md"})
	if strings.Contains(out, "does not go to release") {
		t.Fatalf("ignored-only commit warned: %q", out)
	}
}

func TestCommitTicketHintsNonReleaseParentRequiresConfiguredParent(t *testing.T) {
	out := commitTicketNonReleaseHint(t, "PROJ-3", true, []string{"src/app.go"})
	if strings.Contains(out, "does not go to release") {
		t.Fatalf("different parent warned: %q", out)
	}
}

func TestCommitTicketHintsNonReleaseParentWithoutSettingStaysQuiet(t *testing.T) {
	out := commitTicketNonReleaseHint(t, "PROJ-1", false, []string{"src/app.go"})
	if strings.Contains(out, "does not go to release") {
		t.Fatalf("unconfigured target warned: %q", out)
	}
}

func TestCommitTicketHintsJiraFailuresAreBounded(t *testing.T) {
	for _, test := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{name: "server error", handler: func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "private-data-token-xyz", http.StatusInternalServerError)
		}},
		{name: "timeout", handler: func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				setupVirtualCommitHintJira(t, test.handler)
				var stderr bytes.Buffer
				start := time.Now()
				(&App{Stderr: &stderr}).commitTicketHints(t.Context(), commitHintConfig(), "feat: work PROJ-123", nil)
				elapsed := time.Since(start)
				if !strings.Contains(stderr.String(), "graft: PROJ-123 not checked in Jira:") {
					t.Fatalf("failure hint = %q", stderr.String())
				}
				if test.name == "server error" && (!strings.Contains(stderr.String(), "HTTP 500") || strings.Contains(stderr.String(), "private-data-token-xyz")) {
					t.Fatalf("failure hint should expose only HTTP class: %q", stderr.String())
				}
				if test.name == "timeout" && elapsed > commitTicketHintTimeout+500*time.Millisecond {
					t.Fatalf("hint took %s, want at most %s plus 500ms", elapsed, commitTicketHintTimeout)
				}
			})
		})
	}
}

func TestCommitTicketHintsTimeoutKeepsCompletedKeyResults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		setupVirtualCommitHintJira(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/rest/api/3/issue/PROJ-123":
				fmt.Fprint(w, `{"fields":{"status":{"name":"Open","statusCategory":{"key":"new"}},"assignee":{"accountId":"other","displayName":"Alex"},"issuetype":{"name":"Task","subtask":false}}}`)
			case "/rest/api/3/issue/PROJ-124":
				<-r.Context().Done()
			case "/rest/api/3/myself":
				fmt.Fprint(w, `{"accountId":"token-user"}`)
			default:
				http.NotFound(w, r)
			}
		}))
		var stderr bytes.Buffer
		start := time.Now()
		(&App{Stderr: &stderr}).commitTicketHints(t.Context(), commitHintConfig(), "PROJ-123 PROJ-124", nil)
		if elapsed := time.Since(start); elapsed > commitTicketHintTimeout+500*time.Millisecond {
			t.Fatalf("hint read took %s, want at most timeout plus 500ms", elapsed)
		}
		for _, want := range []string{
			"PROJ-123 is Alex 's task",
			"deploying to test moves PROJ-123 to In Progress",
			"PROJ-124 not checked in Jira: timeout",
		} {
			if !strings.Contains(stderr.String(), want) {
				t.Errorf("output %q does not contain %q", stderr.String(), want)
			}
		}
		if strings.Contains(stderr.String(), "PROJ-123 not checked in Jira") {
			t.Fatalf("successful key was reported unchecked: %q", stderr.String())
		}
	})
}

func TestCommitTicketHintsCheckAllKeysInParallelAndLimitFive(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]bool{}
	setupCommitHintJira(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/rest/api/3/issue/"):
			mu.Lock()
			seen[strings.TrimPrefix(r.URL.Path, "/rest/api/3/issue/")] = true
			mu.Unlock()
			fmt.Fprint(w, `{"fields":{"status":{"name":"Open","statusCategory":{"key":"new"}},"assignee":{"accountId":"other","displayName":"Alex"},"issuetype":{"name":"Task","subtask":false}}}`)
		case r.URL.Path == "/rest/api/3/myself":
			fmt.Fprint(w, `{"accountId":"token-user"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	var stderr bytes.Buffer
	(&App{Stderr: &stderr}).commitTicketHints(t.Context(), commitHintConfig(), "PROJ-123 PROJ-124 PROJ-125 PROJ-126 PROJ-127 PROJ-128", nil)
	if len(seen) != commitTicketHintMaxKeys {
		t.Fatalf("read keys %v, want exactly %d", seen, commitTicketHintMaxKeys)
	}
	for _, key := range []string{"PROJ-123", "PROJ-124", "PROJ-125", "PROJ-126", "PROJ-127"} {
		if !seen[key] || !strings.Contains(stderr.String(), key+" is Alex 's task") {
			t.Errorf("key %s was not checked and hinted; requests=%v, output=%q", key, seen, stderr.String())
		}
	}
	if seen["PROJ-128"] || strings.Contains(stderr.String(), "PROJ-128") {
		t.Fatalf("more than five keys were checked: %v; output=%q", seen, stderr.String())
	}
}

func TestLightCommitSkipsJiraHints(t *testing.T) {
	for _, test := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{name: "server error", handler: func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unavailable", http.StatusInternalServerError)
		}},
		{name: "timeout", handler: func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }},
	} {
		t.Run(test.name, func(t *testing.T) {
			var mu sync.Mutex
			calls := 0
			setupCommitHintJira(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				calls++
				mu.Unlock()
				test.handler(w, r)
			}))
			root := t.TempDir()
			git := func(args ...string) string { return gittest.Run(t, root, args...) }
			git("init", "-q", "-b", "main")
			git("config", "user.name", "Commit Hint Test")
			git("config", "user.email", "commit-hint@example.invalid")
			projectConfig := "schema: 1\nversion: {mode: none}\ncommit: {conventional: false}\nticket:\n  pattern: 'PROJ-[0-9]+'\nrelease_notes:\n  jira:\n    project_keys: [PROJ]\n"
			if err := os.WriteFile(filepath.Join(root, ".graft.yaml"), []byte(projectConfig), 0o600); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(root, "tracked.txt")
			if err := os.WriteFile(file, []byte("before\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			git("add", ".")
			git("commit", "-q", "-m", "base")
			if err := os.WriteFile(file, []byte("after\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			err := (&App{Dir: root, Stdout: io.Discard, Stderr: &stderr}).Commit(context.Background(), CommitOptions{
				Message: message.Source{Parts: []string{"feat: PROJ-123 change"}},
			})
			if err != nil {
				t.Fatalf("Commit: %v (stderr: %s)", err, stderr.String())
			}
			if strings.Contains(stderr.String(), "PROJ-123 not checked in Jira") {
				t.Fatalf("light commit wrote Jira advisory: %q", stderr.String())
			}
			mu.Lock()
			defer mu.Unlock()
			if calls != 0 {
				t.Fatalf("light commit made %d Jira requests", calls)
			}
		})
	}
}

func TestCommitHintStagedVersionDependency(t *testing.T) {
	root := t.TempDir()
	git := func(args ...string) string { return gittest.Run(t, root, args...) }
	git("init", "-q", "-b", "main")
	git("config", "user.name", "Test")
	git("config", "user.email", "test@example.invalid")
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("VERSION", "1.0.0\n")
	write("package.json", `{"name":"projectA","version":"1.0.0","dependencies":{"projectA":"1.0.0"}}`+"\n")
	git("add", ".")
	git("commit", "-q", "-m", "base")
	head := strings.TrimSpace(git("rev-parse", "HEAD"))
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg := commitHintConfig()
	cfg.Version = config.Version{Mode: config.ModeFile, File: "VERSION", Sync: []config.SyncFile{{Path: "package.json", Format: config.FormatJSON, Key: []string{"version"}}}}
	cfg.Deploy.Targets["prod"] = &config.DeployTarget{ApprovedRelease: &config.ApprovedRelease{NonReleaseParents: []string{"PROJ-1"}}}
	batch := commitTicketHintBatch{keys: []string{"PROJ-2"}, issues: map[string]commitHintRead{"PROJ-2": {issue: jira.Issue{Subtask: true, Parent: "PROJ-1"}}}}
	for _, tc := range []struct {
		name, dependency string
		warn             bool
	}{{"only version", "1.0.0", false}, {"dependency", "2.0.0", true}} {
		t.Run(tc.name, func(t *testing.T) {
			write("VERSION", "1.0.1\n")
			write("package.json", `{"name":"projectA","version":"1.0.1","dependencies":{"projectA":"`+tc.dependency+`"}}`+"\n")
			git("add", ".")
			paths := []string{"VERSION", "package.json"}
			var stderr bytes.Buffer
			bumped, err := stagedVersionBumps(repo, cfg, head, paths)
			if err != nil {
				t.Fatal(err)
			}
			(&App{Stderr: &stderr}).writeNonReleaseParentHints(cfg, batch, paths, func() ([]string, error) { return bumped, nil })
			if got := strings.Contains(stderr.String(), "does not go to release"); got != tc.warn {
				t.Fatalf("warning = %v, want %v: %s", got, tc.warn, stderr.String())
			}
		})
	}
}

func TestNonReleaseParentHintsLoadVersionFilesOnlyWhenNeeded(t *testing.T) {
	for _, tc := range []struct {
		name    string
		parents []string
		subtask bool
		parent  string
		want    int
	}{
		{name: "no non release parents", subtask: true, parent: "PROJ-1"},
		{name: "other parent", parents: []string{"PROJ-3"}, subtask: true, parent: "PROJ-1"},
		{name: "not a subtask", parents: []string{"PROJ-1"}, parent: "PROJ-1"},
		{name: "matching parent", parents: []string{"PROJ-1"}, subtask: true, parent: "PROJ-1", want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := commitHintConfig()
			cfg.Version = config.Version{Mode: config.ModeFile, File: "VERSION"}
			cfg.Deploy.Targets["prod"] = &config.DeployTarget{ApprovedRelease: &config.ApprovedRelease{NonReleaseParents: tc.parents}}
			batch := commitTicketHintBatch{keys: []string{"PROJ-2"}, issues: map[string]commitHintRead{"PROJ-2": {issue: jira.Issue{Subtask: tc.subtask, Parent: tc.parent}}}}
			calls := 0
			var stderr bytes.Buffer
			(&App{Stderr: &stderr}).writeNonReleaseParentHints(cfg, batch, []string{"VERSION"}, func() ([]string, error) { calls++; return []string{"VERSION"}, nil })
			if calls != tc.want {
				t.Fatalf("version comparison called %d times, want %d", calls, tc.want)
			}
		})
	}
}

func TestCommitHintNamesJiraAnswerWhenTheRetryHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls sync.Map
		setupVirtualCommitHintJira(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n, _ := calls.LoadOrStore(r.URL.Path, new(atomic.Int32))
			if n.(*atomic.Int32).Add(1) == 1 {
				http.Error(w, "busy", http.StatusServiceUnavailable)
				return
			}
			// Every retry hangs past the hint deadline.
			<-r.Context().Done()
		}))
		var stderr bytes.Buffer
		a := &App{Stderr: &stderr, Stdout: io.Discard}
		a.commitTicketHints(context.Background(), commitHintConfig(), "feat: PROJ-123 change", nil)
		if !strings.Contains(stderr.String(), "PROJ-123 not checked in Jira: HTTP 503") {
			t.Fatalf("hint = %q; want Jira's 503, not a timeout", stderr.String())
		}
	})
}
