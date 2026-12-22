package jira

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"time"
)

// LastWorklogStart returns the latest started time, or zero for an empty
// worklog. Jira pages by creation time, so a backdated entry can come last.
func (c *Client) LastWorklogStart(ctx context.Context, key string) (time.Time, error) {
	var latest time.Time
	for start := 0; ; {
		path := fmt.Sprintf("/rest/api/3/issue/%s/worklog?startAt=%d&maxResults=100", key, start)
		data, err := c.do(ctx, http.MethodGet, path, nil, http.StatusOK)
		if err != nil {
			return time.Time{}, err
		}
		var page struct {
			StartAt  *int `json:"startAt"`
			Total    *int `json:"total"`
			Worklogs []struct {
				Started string `json:"started"`
			} `json:"worklogs"`
		}
		if err := json.Unmarshal(data, &page); err != nil {
			return time.Time{}, fmt.Errorf("%s: unexpected worklog JSON: %w", key, err)
		}
		next := start + len(page.Worklogs)
		if page.Total == nil || page.StartAt != nil && *page.StartAt != start || next > *page.Total || next == start && next < *page.Total {
			return time.Time{}, fmt.Errorf("%s: incomplete worklog page at %d", key, start)
		}
		for _, entry := range page.Worklogs {
			at, err := time.Parse(timeLayout, entry.Started)
			if err != nil {
				return time.Time{}, fmt.Errorf("%s: invalid worklog started: %w", key, err)
			}
			if at.After(latest) {
				latest = at
			}
		}
		if next == *page.Total {
			return latest, nil
		}
		start = next
	}
}

// WorklogBoundary is the last transition into a working status. An issue
// created in that status can have no such entry in its history.
func (c *Client) WorklogBoundary(ctx context.Context, issue Issue, working []string) (time.Time, error) {
	var since time.Time
	if len(working) > 0 {
		changes, err := c.StatusChanges(ctx, issue.Key)
		if err != nil {
			return time.Time{}, err
		}
		for _, change := range changes {
			if slices.Contains(working, change.To) && change.When.After(since) {
				since = change.When
			}
		}
	}
	if since.IsZero() {
		since = issue.Created
	}
	if since.IsZero() {
		return time.Time{}, fmt.Errorf("%s has no entry into a working status or creation time", issue.Key)
	}
	return since, nil
}
