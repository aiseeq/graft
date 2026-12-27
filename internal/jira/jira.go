// Package jira posts release notes to Jira work items: a comment on every
// open item a deploy delivered that is or was assigned to the token's user,
// and optionally a move to a status. Nothing here can undo a deploy; the
// release is already live when it runs.
package jira

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/akit/v2/pause"
	"github.com/aiseeq/graft/v2/internal/dotenv"
)

// Credentials are read from the user's env file.
type Credentials struct {
	BaseURL string
	Email   string
	Token   string
}

// LoadCredentials reads JIRA_BASE_URL, JIRA_EMAIL and JIRA_API_TOKEN.
func LoadCredentials(envFile string) (Credentials, error) {
	f, err := dotenv.Load(envFile)
	if err != nil {
		return Credentials{}, err
	}
	var c Credentials
	var missing []string
	for key, into := range map[string]*string{"JIRA_BASE_URL": &c.BaseURL, "JIRA_EMAIL": &c.Email, "JIRA_API_TOKEN": &c.Token} {
		v, ok := f.Get(key)
		if !ok || v == "" {
			missing = append(missing, key)
		}
		*into = v
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return Credentials{}, fmt.Errorf("%s: missing %s", envFile, strings.Join(missing, ", "))
	}
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
	return c, nil
}

// APIError is a non-success response from Jira.
type APIError struct {
	Method     string
	Path       string
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s %s: http %d: %s", e.Method, e.Path, e.StatusCode, e.Body)
}

// Client talks to the Jira REST API v3.
type Client struct {
	creds Credentials
	http  *http.Client

	// reads are the answers to the reads of items since KeepReads, by path;
	// nil while none are kept.
	readsMu sync.Mutex
	reads   map[string][]byte
}

// KeepReads answers every repeated read of an item from the first one that
// succeeded, until ForgetReads or the next write of this client: the checks of a deploy
// ask for the same items several times within seconds.
func (c *Client) KeepReads() {
	c.readsMu.Lock()
	defer c.readsMu.Unlock()
	c.reads = map[string][]byte{}
}

// ForgetReads ends KeepReads: from here on an item is read as it is now.
func (c *Client) ForgetReads() {
	c.readsMu.Lock()
	defer c.readsMu.Unlock()
	c.reads = nil
}

// New returns a client with a per-request timeout.
func New(creds Credentials) *Client {
	return &Client{creds: creds, http: &http.Client{Timeout: 15 * time.Second}}
}

// Comment posts a plain-text comment to an item.
func (c *Client) Comment(ctx context.Context, key, text string) error {
	body := map[string]any{"body": map[string]any{
		"type": "doc", "version": 1,
		"content": []any{map[string]any{
			"type":    "paragraph",
			"content": []any{map[string]any{"type": "text", "text": text}},
		}},
	}}
	_, err := c.do(ctx, http.MethodPost, "/rest/api/3/issue/"+key+"/comment", body, http.StatusCreated)
	return err
}

// Myself returns the account id of the user the token belongs to.
func (c *Client) Myself(ctx context.Context) (string, error) {
	data, err := c.do(ctx, http.MethodGet, "/rest/api/3/myself", nil, http.StatusOK)
	if err != nil {
		return "", err
	}
	var me struct {
		AccountID string `json:"accountId"`
	}
	if err := json.Unmarshal(data, &me); err != nil {
		return "", fmt.Errorf("unexpected /myself JSON: %w", err)
	}
	if me.AccountID == "" {
		return "", errors.New("/myself returned no accountId")
	}
	return me.AccountID, nil
}

// Issue is what release notes need to know about an item.
type Issue struct {
	Key              string
	Summary          string
	Description      string
	DescriptionError error
	Created          time.Time
	Estimated        bool // the item itself has a positive Original estimate
	// Type is the issue type's name, such as Bug.
	Type   string
	Status string
	// Done is true in a status of the done category (Done, Won't do).
	Done bool
	// NotStarted is true in a status of the to-do category (To Do, Backlog).
	NotStarted bool
	// AssigneeID and AssigneeName are empty for an unassigned item.
	AssigneeID   string
	AssigneeName string
	Transitions  []Transition
	// FixVersions carry the id and name of each.
	FixVersions []Version
	// Parent is the key of the item a subtask belongs to, empty for others.
	Parent  string
	Subtask bool
	// Subtasks are the keys of the item's subtasks.
	Subtasks []string
	Labels   []string
}

// FixVersionIDs returns the IDs this issue shares with the given versions.
func (i Issue) FixVersionIDs(ids []string) []string {
	var matching []string
	for _, version := range i.FixVersions {
		if slices.Contains(ids, version.ID) {
			matching = append(matching, version.ID)
		}
	}
	return matching
}

// Transition is a move available from the item's current status; Category
// is the key of the category of the status it leads to ("done" for Done),
// "" when Jira does not say.
type Transition struct {
	ID       string
	To       string
	Category string
}

// Issue reads an item's status, assignee, fix versions and available
// transitions.
func (c *Client) Issue(ctx context.Context, key string) (Issue, error) {
	return c.IssueWithDescription(ctx, key, false)
}

// IssueWithDescription reads an item, including its description only when requested.
func (c *Client) IssueWithDescription(ctx context.Context, key string, withDescription bool) (Issue, error) {
	data, err := c.do(ctx, http.MethodGet, issuePath(key, withDescription), nil, http.StatusOK)
	if err != nil {
		return Issue{}, err
	}
	var raw struct {
		Fields struct {
			Summary          string          `json:"summary"`
			Description      json.RawMessage `json:"description"`
			Created          string          `json:"created"`
			OriginalEstimate int64           `json:"timeoriginalestimate"`
			TimeTracking     struct {
				OriginalSeconds int64 `json:"originalEstimateSeconds"`
			} `json:"timetracking"`
			Status struct {
				Name     string `json:"name"`
				Category struct {
					Key string `json:"key"`
				} `json:"statusCategory"`
			} `json:"status"`
			Assignee *struct {
				AccountID   string `json:"accountId"`
				DisplayName string `json:"displayName"`
			} `json:"assignee"`
			FixVersions []Version `json:"fixVersions"`
			IssueType   struct {
				Name    string `json:"name"`
				Subtask bool   `json:"subtask"`
			} `json:"issuetype"`
			Parent *struct {
				Key string `json:"key"`
			} `json:"parent"`
			Subtasks []struct {
				Key string `json:"key"`
			} `json:"subtasks"`
			Labels []string `json:"labels"`
		} `json:"fields"`
		Transitions []struct {
			ID string `json:"id"`
			To struct {
				Name     string `json:"name"`
				Category struct {
					Key string `json:"key"`
				} `json:"statusCategory"`
			} `json:"to"`
		} `json:"transitions"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return Issue{}, fmt.Errorf("%s: unexpected issue JSON: %w", key, err)
	}
	if raw.Fields.Status.Category.Key == "" {
		return Issue{}, fmt.Errorf("%s: the status has no category", key)
	}
	var created time.Time
	if raw.Fields.Created != "" {
		created, err = time.Parse(timeLayout, raw.Fields.Created)
		if err != nil {
			return Issue{}, fmt.Errorf("%s: invalid created time %q: %w", key, raw.Fields.Created, err)
		}
	}
	description, descriptionErr := descriptionText(raw.Fields.Description)
	issue := Issue{Key: key, Summary: raw.Fields.Summary, Description: description, DescriptionError: descriptionErr, Created: created, Type: raw.Fields.IssueType.Name, Subtask: raw.Fields.IssueType.Subtask, Status: raw.Fields.Status.Name, Done: raw.Fields.Status.Category.Key == "done", NotStarted: raw.Fields.Status.Category.Key == "new", FixVersions: raw.Fields.FixVersions, Labels: raw.Fields.Labels}
	issue.Estimated = raw.Fields.OriginalEstimate > 0 || raw.Fields.TimeTracking.OriginalSeconds > 0
	if a := raw.Fields.Assignee; a != nil {
		if a.AccountID == "" {
			return Issue{}, fmt.Errorf("%s: the assignee has no accountId", key)
		}
		issue.AssigneeID, issue.AssigneeName = a.AccountID, a.DisplayName
	}
	for _, t := range raw.Transitions {
		issue.Transitions = append(issue.Transitions, Transition{ID: t.ID, To: t.To.Name, Category: t.To.Category.Key})
	}
	if raw.Fields.IssueType.Subtask && raw.Fields.Parent != nil {
		issue.Parent = raw.Fields.Parent.Key
	}
	for _, st := range raw.Fields.Subtasks {
		issue.Subtasks = append(issue.Subtasks, st.Key)
	}
	return issue, nil
}

func issuePath(key string, withDescription bool) string {
	fields := "summary,created,status,assignee,fixVersions,issuetype,parent,subtasks,labels,timeoriginalestimate,timetracking"
	if withDescription {
		fields += ",description"
	}
	return "/rest/api/3/issue/" + key + "?fields=" + fields + "&expand=transitions"
}

// PrefetchDeployIssues reads the items at once, for the checks that ask for
// them one by one after KeepReads. An item Jira does not have is left to them;
// any other failure ends the reads, so that a Jira out of order costs the wait
// for one, not for each.
func (c *Client) PrefetchDeployIssues(ctx context.Context, keys []string) error {
	return c.prefetchDeployReads(ctx, keys, func(key string) string { return issuePath(key, false) })
}

// PrefetchDeployHistories does the same for the histories of the items.
func (c *Client) PrefetchDeployHistories(ctx context.Context, keys []string) error {
	return c.prefetchDeployReads(ctx, keys, func(key string) string {
		return fmt.Sprintf("/rest/api/3/issue/%s/changelog?startAt=0&maxResults=%d", key, changelogPage)
	})
}

func (c *Client) prefetchDeployReads(ctx context.Context, keys []string, endpoint func(string) string) error {
	keys = slices.Clone(keys)
	slices.Sort(keys)
	keys = slices.Compact(keys)
	readCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	slots := make(chan struct{}, 8)
	var workers sync.WaitGroup
	for _, key := range keys {
		slots <- struct{}{}
		workers.Go(func() {
			defer func() { <-slots }()
			if readCtx.Err() != nil {
				return
			}
			_, err := c.cachedGet(readCtx, endpoint(key), http.StatusOK)
			if apiErr, ok := errors.AsType[*APIError](err); err != nil && (!ok || apiErr.StatusCode != http.StatusNotFound) {
				cancel(err)
			}
		})
	}
	workers.Wait()
	return context.Cause(readCtx)
}

// changelogPage is how many history entries one request reads.
const changelogPage = 100

func (c *Client) changelog(ctx context.Context, key string, visit func(json.RawMessage) (bool, error)) error {
	for start := 0; ; {
		data, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/rest/api/3/issue/%s/changelog?startAt=%d&maxResults=%d", key, start, changelogPage), nil, http.StatusOK)
		if err != nil {
			return err
		}
		var page struct {
			StartAt *int              `json:"startAt"`
			Total   *int              `json:"total"`
			IsLast  bool              `json:"isLast"`
			Values  []json.RawMessage `json:"values"`
		}
		if err := json.Unmarshal(data, &page); err != nil {
			return fmt.Errorf("%s: unexpected changelog JSON: %w", key, err)
		}
		if page.StartAt != nil && *page.StartAt != start {
			return fmt.Errorf("%s: changelog page starts at %d, requested %d", key, *page.StartAt, start)
		}
		if page.Total == nil {
			return fmt.Errorf("%s: changelog page at %d has no total; completeness cannot be verified", key, start)
		}
		readThrough := start + len(page.Values)
		if *page.Total < readThrough || page.IsLast && *page.Total != readThrough || !page.IsLast && *page.Total <= readThrough {
			return fmt.Errorf("%s: changelog page at %d is incomplete or inconsistent: read %d of %d entries (isLast=%t)", key, start, readThrough, *page.Total, page.IsLast)
		}
		for _, value := range page.Values {
			stop, err := visit(value)
			if err != nil {
				return err
			}
			if stop {
				return nil
			}
		}
		if page.IsLast {
			return nil
		}
		if len(page.Values) == 0 {
			return fmt.Errorf("%s: changelog page at %d is empty but not the last", key, start)
		}
		start += len(page.Values)
	}
}

// StatusChange is one status transition from an issue's changelog.
type StatusChange struct {
	From, To, AuthorID, AuthorName string
	When                           time.Time
}

// StatusChanges reads every status transition, preserving its author and time.
func (c *Client) StatusChanges(ctx context.Context, key string) ([]StatusChange, error) {
	var changes []StatusChange
	err := c.changelog(ctx, key, func(value json.RawMessage) (bool, error) {
		var entry struct {
			Created string `json:"created"`
			Author  struct {
				AccountID   string `json:"accountId"`
				DisplayName string `json:"displayName"`
			} `json:"author"`
			Items []struct {
				FieldID    string `json:"fieldId"`
				Field      string `json:"field"`
				FromString string `json:"fromString"`
				ToString   string `json:"toString"`
			} `json:"items"`
		}
		if err := json.Unmarshal(value, &entry); err != nil {
			return false, fmt.Errorf("%s: unexpected changelog entry: %w", key, err)
		}
		for _, item := range entry.Items {
			if cmp.Or(item.FieldID, item.Field) != "status" {
				continue
			}
			changed, err := time.Parse(timeLayout, entry.Created)
			if err != nil {
				return false, fmt.Errorf("%s: invalid status changelog time %q: %w", key, entry.Created, err)
			}
			changes = append(changes, StatusChange{From: item.FromString, To: item.ToString, AuthorID: entry.Author.AccountID, AuthorName: entry.Author.DisplayName, When: changed})
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	// Jira returns changelog records from oldest to newest. Keep that order, as
	// well as the order of status items within each record: equal timestamps
	// are common and can represent sequential status transitions.
	return changes, nil
}

// WasAssignedTo reports whether the item's history shows it assigned to the
// account at some point: handed over from it or to it.
func (c *Client) WasAssignedTo(ctx context.Context, key, accountID string) (bool, error) {
	found := false
	err := c.changelog(ctx, key, func(value json.RawMessage) (bool, error) {
		var entry struct {
			Items []struct {
				FieldID string  `json:"fieldId"`
				From    *string `json:"from"`
				To      *string `json:"to"`
			} `json:"items"`
		}
		if err := json.Unmarshal(value, &entry); err != nil {
			return false, fmt.Errorf("%s: unexpected changelog entry: %w", key, err)
		}
		for _, it := range entry.Items {
			if it.FieldID != "assignee" {
				continue
			}
			if (it.From != nil && *it.From == accountID) || (it.To != nil && *it.To == accountID) {
				found = true
				return true, nil
			}
		}
		return false, nil
	})
	return found, err
}

// FixVersionHistoryAfter reports whether a version was added after at and
// whether the history contains any addition of that version.
func (c *Client) FixVersionHistoryAfter(ctx context.Context, key, versionID string, at time.Time) (added, hasAddition bool, retErr error) {
	var latest time.Time
	err := c.changelog(ctx, key, func(value json.RawMessage) (bool, error) {
		var entry struct {
			Created string `json:"created"`
			Items   []struct {
				FieldID string `json:"fieldId"`
				From    string `json:"from"`
				To      string `json:"to"`
			} `json:"items"`
		}
		if err := json.Unmarshal(value, &entry); err != nil {
			return false, fmt.Errorf("%s: unexpected changelog entry: %w", key, err)
		}
		changed, err := time.Parse(timeLayout, entry.Created)
		if err != nil {
			return false, fmt.Errorf("%s: invalid changelog time %q: %w", key, entry.Created, err)
		}
		for _, item := range entry.Items {
			if item.FieldID == "fixVersions" && item.To == versionID && item.From != versionID {
				hasAddition = true
				if changed.After(latest) {
					latest = changed
				}
			}
		}
		return false, nil
	})
	return latest.After(at), hasAddition, err
}

// FixVersionRemoval is the latest change of an item's history that took a
// fix version out.
type FixVersionRemoval struct {
	// Version is the name of the version taken out; Who, the author's name;
	// When, the time of the change.
	Version, Who, When string
}

// LastFixVersionRemoval reads key's history for the latest change that took
// out a fix version removed accepts (by id and name); ok is false when there
// is none.
func (c *Client) LastFixVersionRemoval(ctx context.Context, key string, removed func(id, name string) bool) (out FixVersionRemoval, ok bool, retErr error) {
	var latest time.Time
	err := c.changelog(ctx, key, func(value json.RawMessage) (bool, error) {
		var entry struct {
			Created string `json:"created"`
			Author  struct {
				DisplayName string `json:"displayName"`
			} `json:"author"`
			Items []struct {
				FieldID    string `json:"fieldId"`
				From       string `json:"from"`
				FromString string `json:"fromString"`
				To         string `json:"to"`
			} `json:"items"`
		}
		if err := json.Unmarshal(value, &entry); err != nil {
			return false, fmt.Errorf("%s: unexpected changelog entry: %w", key, err)
		}
		changed, err := time.Parse(timeLayout, entry.Created)
		if err != nil {
			return false, fmt.Errorf("%s: invalid changelog time %q: %w", key, entry.Created, err)
		}
		for _, item := range entry.Items {
			if item.FieldID != "fixVersions" || item.From == "" || item.To != "" || !removed(item.From, item.FromString) || ok && changed.Before(latest) {
				continue
			}
			latest, ok = changed, true
			out = FixVersionRemoval{Version: item.FromString, Who: entry.Author.DisplayName, When: changed.Format("2006-01-02 15:04")}
		}
		return false, nil
	})
	return out, ok, err
}

// transitionID finds the offered transition to a status.
func transitionID(issue Issue, to string) (string, error) {
	for _, t := range issue.Transitions {
		if t.To == to {
			return t.ID, nil
		}
	}
	return "", fmt.Errorf("%s: no transition from %q to %q", issue.Key, issue.Status, to)
}

// TransitionAvailable checks whether Jira offers a transition without changing the issue.
func TransitionAvailable(issue Issue, to string) error {
	_, err := transitionID(issue, to)
	return err
}

// Transition moves an item to the status named to.
func (c *Client) Transition(ctx context.Context, issue Issue, to string) error {
	id, err := transitionID(issue, to)
	if err != nil {
		return err
	}
	body := map[string]any{"transition": map[string]string{"id": id}}
	_, err = c.do(ctx, http.MethodPost, "/rest/api/3/issue/"+issue.Key+"/transitions", body, http.StatusNoContent)
	return err
}

// Assign hands an item over to the account.
func (c *Client) Assign(ctx context.Context, key, accountID string) error {
	_, err := c.do(ctx, http.MethodPut, "/rest/api/3/issue/"+key+"/assignee", map[string]string{"accountId": accountID}, http.StatusNoContent)
	return err
}

func (c *Client) do(ctx context.Context, method, path string, body any, want int) ([]byte, error) {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return nil, fmt.Errorf("encoding the %s %s body: %w", method, path, err)
		}
	}
	if method != http.MethodGet {
		data, _, err := c.once(ctx, method, path, payload, want)
		c.readsMu.Lock()
		clear(c.reads)
		c.readsMu.Unlock()
		return data, err
	}
	if !strings.HasPrefix(path, "/rest/api/3/issue/") {
		return c.readGet(ctx, path, want)
	}
	return c.cachedGet(ctx, path, want)
}

func (c *Client) cachedGet(ctx context.Context, path string, want int) ([]byte, error) {
	c.readsMu.Lock()
	kept, ok := c.reads[path]
	c.readsMu.Unlock()
	if ok {
		return kept, nil
	}
	data, err := c.readGet(ctx, path, want)
	if err != nil {
		return nil, err
	}
	c.readsMu.Lock()
	defer c.readsMu.Unlock()
	if c.reads != nil {
		c.reads[path] = data
	}
	return data, nil
}

func (c *Client) readGet(ctx context.Context, path string, want int) ([]byte, error) {
	// A read is repeated while Jira answers with a passing failure (429, 502,
	// 503, 504 or a broken connection), with a growing pause, Retry-After
	// honoured, until readRetryBudget is spent: every attempt ends by then. A
	// write is sent once: a repeated comment or transition is a duplicate.
	readCtx, cancel := context.WithTimeout(ctx, readRetryBudget)
	defer cancel()
	deadline, _ := readCtx.Deadline()
	backoff := readRetryPause
	var previous error
	for {
		data, wait, err := c.once(readCtx, http.MethodGet, path, nil, want)
		if err == nil {
			return data, nil
		}
		// An attempt cut by the budget or the caller keeps Jira's last
		// answer in the error, even when a broken connection came between.
		if previous != nil && readCtx.Err() != nil {
			return nil, errors.Join(previous, err)
		}
		// once returns wait >= 0 for a failed send and for a passing status
		// alike; -1 means the failure must not be repeated.
		if wait < 0 {
			return nil, err
		}
		wait = max(wait, backoff)
		// A pause that would end past the budget or the caller's deadline is
		// not started: the caller gets Jira's answer, not its own timeout.
		if time.Now().Add(wait).After(deadline) {
			return nil, err
		}
		if apiErr := (*APIError)(nil); errors.As(err, &apiErr) || previous == nil {
			previous = err
		}
		if pauseErr := pause.For(readCtx, wait); pauseErr != nil {
			return nil, errors.Join(err, ctx.Err())
		}
		backoff = min(backoff*2, readRetryPauseMax)
	}
}

// readRetryBudget bounds the retries of one read; readRetryPause is the first
// pause, doubled up to readRetryPauseMax. Tests shorten them.
var (
	readRetryBudget   = time.Minute
	readRetryPause    = 500 * time.Millisecond
	readRetryPauseMax = 8 * time.Second
)

// once sends one request. retry is the pause Jira asked for (Retry-After, or 0)
// when the failure is passing and the request may be repeated, and -1 when it
// may not.
func (c *Client) once(ctx context.Context, method, path string, payload []byte, want int) (_ []byte, retry time.Duration, _ error) {
	var reader io.Reader
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.creds.BaseURL+path, reader)
	if err != nil {
		return nil, -1, fmt.Errorf("building %s %s: %w", method, path, err)
	}
	req.SetBasicAuth(c.creds.Email, c.creds.Token)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, -1, fmt.Errorf("jira %s %s: %w", method, path, err)
		}
		return nil, 0, fmt.Errorf("jira %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, 0, fmt.Errorf("jira %s %s: reading the response: %w", method, path, err)
	}
	if resp.StatusCode != want {
		apiErr := &APIError{Method: method, Path: path, StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(data[:min(len(data), 300)]))}
		switch resp.StatusCode {
		case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return nil, retryAfter(resp.Header.Get("Retry-After")), apiErr
		}
		return nil, -1, apiErr
	}
	return data, 0, nil
}

// retryAfter reads a Retry-After header, in seconds or as an HTTP date; an
// absent or unreadable header asks for no particular pause.
func retryAfter(header string) time.Duration {
	header = strings.TrimSpace(header)
	if seconds, err := strconv.Atoi(header); err == nil {
		return time.Duration(max(seconds, 0)) * time.Second
	}
	if at, err := http.ParseTime(header); err == nil {
		return max(time.Until(at), 0)
	}
	return 0
}
