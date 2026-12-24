package app

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/aiseeq/graft/v2/internal/envs"
	"github.com/aiseeq/graft/v2/internal/jira"
)

// reviewUnderWay is an item another Jira account is reviewing.
type reviewUnderWay struct {
	key, status, name string
}

// reviewerReminder reports work that is already on the target but was not
// named by the deployment whose release notes just ran.
func (a *App) reviewerReminder(ctx context.Context, r *deployRun) ([]reviewUnderWay, error) {
	if r.target.ReviewerReminder == nil || r.name == "prod" {
		return nil, nil
	}
	keys, err := reviewCommitKeysThrough(ctx, r, r.head)
	if err != nil {
		return nil, fmt.Errorf("read deployed commit keys: %w", err)
	}
	deployedKeys, err := reviewerReminderExcludedKeys(ctx, r)
	if err != nil {
		return nil, fmt.Errorf("read this deployment's commit keys: %w", err)
	}
	if len(keys) == 0 {
		return nil, nil
	}
	deployed := make(map[string]bool, len(deployedKeys))
	for _, key := range deployedKeys {
		deployed[key] = true
	}
	client, err := jiraClient()
	if err != nil {
		return nil, fmt.Errorf("Jira unavailable: %w", err)
	}
	issues, err := reviewReminderIssues(ctx, client, keys)
	if err != nil {
		return nil, err
	}
	issues = filterReminderIssues(issues, deployed)
	if len(issues) == 0 {
		return nil, nil
	}
	me, err := client.Myself(ctx)
	if err != nil {
		return nil, fmt.Errorf("identify Jira user: %w", err)
	}
	return issuesUnderReview(issues, r.target.ReviewerReminder.Statuses, me), nil
}

func reviewReminderIssues(ctx context.Context, client *jira.Client, keys []string) ([]*jira.Issue, error) {
	all := map[string]*jira.Issue{}
	parents := make([]string, 0, len(keys))
	for _, batch := range reviewKeyBatches(keys, 100) {
		items, err := client.ReviewSearchIssues(ctx, "key in ("+strings.Join(batch, ",")+")")
		if err != nil {
			return nil, fmt.Errorf("read deployed Jira tasks: %w", err)
		}
		for i := range items {
			issue := &items[i]
			all[issue.Key] = issue
			if issue.Parent != "" {
				parents = append(parents, issue.Parent)
			}
		}
	}
	for _, batch := range reviewKeyBatches(uniqueSorted(parents), 100) {
		items, err := client.ReviewSearchIssues(ctx, "key in ("+strings.Join(batch, ",")+")")
		if err != nil {
			return nil, fmt.Errorf("read parent Jira tasks: %w", err)
		}
		for i := range items {
			issue := &items[i]
			all[issue.Key] = issue
		}
	}
	result := make([]*jira.Issue, 0, len(all))
	for _, issue := range all {
		result = append(result, issue)
	}
	slices.SortFunc(result, func(a, b *jira.Issue) int { return strings.Compare(a.Key, b.Key) })
	return result, nil
}

func filterReminderIssues(issues []*jira.Issue, excluded map[string]bool) []*jira.Issue {
	filtered := issues[:0]
	for _, issue := range issues {
		if !excluded[issue.Key] {
			filtered = append(filtered, issue)
		}
	}
	return filtered
}

func reviewCommitKeysBetween(r *deployRun, lower, upper string) ([]string, error) {
	output, err := r.repo.Git("log", "--format=%B", lower+".."+upper)
	if err != nil {
		return nil, err
	}
	return uniqueSorted(projectKeyRe(r.cfg).FindAllString(output, -1)), nil
}

// reviewerReminderExcludedKeys are the work items this deploy delivers
// through release notes, including released commits and subtasks moved by
// their parent. Standing and withheld items stay eligible for reminders.
func reviewerReminderExcludedKeys(ctx context.Context, r *deployRun) ([]string, error) {
	delivered, err := deliveredKeys(ctx, r)
	if err != nil {
		return nil, err
	}
	keys := append(delivered.keys, r.reminderMoved...)
	standing := map[string]bool{}
	if r.cfg.ReleaseNotes != nil && r.cfg.ReleaseNotes.Jira != nil {
		for _, key := range r.cfg.ReleaseNotes.Jira.SkipKeys {
			standing[key] = true
		}
	}
	return slices.DeleteFunc(uniqueSorted(keys), func(key string) bool { return standing[key] }), nil
}

func issuesUnderReview(issues []*jira.Issue, statuses []string, me string) []reviewUnderWay {
	var active []reviewUnderWay
	for _, issue := range issues {
		if item, ok := issueReviewer(issue, statuses, me); ok {
			active = append(active, item)
		}
	}
	return active
}

func issueReviewer(issue *jira.Issue, statuses []string, me string) (reviewUnderWay, bool) {
	if issue.AssigneeID == "" || issue.AssigneeID == me || !slices.Contains(statuses, issue.Status) {
		return reviewUnderWay{}, false
	}
	name := issue.AssigneeName
	if name == "" {
		name = issue.AssigneeID
	}
	return reviewUnderWay{key: issue.Key, status: issue.Status, name: name}, true
}

func reviewKeyBatches(items []string, size int) [][]string {
	var batches [][]string
	for len(items) > 0 {
		n := min(size, len(items))
		batches = append(batches, items[:n])
		items = items[n:]
	}
	return batches
}

func reviewCommitKeysThrough(ctx context.Context, r *deployRun, upper string) ([]string, error) {
	base := ""
	if r.target.Requires != "" {
		req := r.cfg.Deploy.Targets[r.target.Requires]
		if req != nil && req.DeployedSHA != nil {
			env, err := deployEnv(r, req.Env)
			if err != nil {
				return nil, err
			}
			base, err = r.readSHA(ctx, env, req.DeployedSHA)
			if err != nil {
				return nil, err
			}
		}
	}
	if base == "" && r.cfg.Deploy.Targets["prod"] != nil && r.cfg.Deploy.Targets["prod"].DeployedSHA != nil {
		prod := r.cfg.Deploy.Targets["prod"]
		env, err := deployEnv(r, prod.Env)
		if err != nil {
			return nil, err
		}
		base, err = r.readSHA(ctx, env, prod.DeployedSHA)
		if err != nil {
			return nil, err
		}
	}
	pattern := projectKeyRe(r.cfg)
	if base != "" {
		return reviewCommitKeysBetween(r, base, upper)
	}
	// With no reference target, inspect ancestors newest first and retain
	// at most the first 500 commits that contain a project key.
	out, e := r.repo.Git("rev-list", upper)
	if e != nil {
		return nil, e
	}
	commits := strings.Fields(out)
	var keys []string
	keyedCommits := 0
	for _, sha := range commits {
		body, e := r.repo.Git("show", "-s", "--format=%B", sha)
		if e != nil {
			return nil, e
		}
		found := pattern.FindAllString(body, -1)
		if len(found) == 0 {
			continue
		}
		keyedCommits++
		keys = append(keys, found...)
		if keyedCommits >= 500 {
			break
		}
	}
	return uniqueSorted(keys), nil
}

func deployEnv(r *deployRun, name string) (*envs.Env, error) {
	return envs.Get(r.cfg, r.repo.Root, name)
}
