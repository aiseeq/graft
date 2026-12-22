package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/aiseeq/graft/v2/internal/jira"
)

// The key belongs to the item being moved, including a subtask. A parent's
// aggregate time says nothing about when work on this item was logged.
func checkWorklog(ctx context.Context, client *jira.Client, issue jira.Issue, working []string) error {
	since, err := client.WorklogBoundary(ctx, issue, working)
	if err != nil {
		return fmt.Errorf("cannot check worklog: reading changelog: %w", err)
	}
	last, err := client.LastWorklogStart(ctx, issue.Key)
	if err != nil {
		return fmt.Errorf("cannot check worklog: %w", err)
	}
	if last.After(since) {
		return nil
	}
	return fmt.Errorf(`no worklog after %[1]s. Run tl --all --worktime --workweek --grep %[2]s --since %[1]s. The total<TAB>1h 15m line gives Jira time (8h × 5 days, rounded up to 15m). Log the duration with POST /rest/api/2/issue/%[2]s/worklog {"timeSpent":"1h 15m","started":"2026-12-31T10:05:00.000+0000"}`, since.Format(time.RFC3339Nano), issue.Key)
}

// requireWorklog runs at preflight and again at the actual transition.
// A sweep reselects the item from git on the next pass, without adding
// a handover that could bypass the sweep's approval checks.
func (m *noteMover) requireWorklog(ctx context.Context, issue jira.Issue, to, after string) error {
	if !m.cfg.RequiresTime() {
		return nil
	}
	if err := checkWorklog(ctx, m.client, issue, m.cfg.WorkStatuses()); err != nil {
		refusal := fmt.Errorf("%s: NOT MOVED to %s: %w", issue.Key, to, err)
		m.refusals = append(m.refusals, refusal)
		if !m.preflight {
			m.app.warn("%v", refusal)
		}
		if m.sweeping {
			m.blocked = append(m.blocked, issue.Key)
		} else {
			m.held = append(m.held, heldItem{key: issue.Key, after: after})
		}
		return errHeld
	}
	return nil
}

// checkTestMoves follows the release notes' selection without posting notes,
// editing versions, recording holds or moving issues. Keep the issues already
// read here for the estimate check.
func (a *App) checkTestMoves(ctx context.Context, r *deployRun, client *jira.Client, keys []string, held []heldItem, issues map[string]jira.Issue) error {
	me, err := client.Myself(ctx)
	if err != nil {
		return fmt.Errorf("worklog: identify Jira user: %w", err)
	}
	notes := r.cfg.ReleaseNotes.Jira
	head := func(context.Context) (string, error) { return r.head, nil }
	glint := r.glint
	if glint == nil {
		glint, err = newGlintCheck(r, "", head)
		if err != nil {
			return err
		}
	}
	m := &noteMover{app: a, client: client, cfg: r.cfg, conf: r.target.ReleaseNotes, me: me, target: r.name, glint: glint, standing: notes.SkipKeys, readOnly: true, preflight: true}
	sub := &subtaskRun{mover: m, notes: notes, me: me, reached: map[string]string{}, run: r, targetHead: head,
		parents: a.heldParents(r, func(context.Context) (string, []string, error) { return r.head, r.withheld, nil })}
	var judged []string
	for _, key := range keys {
		inspection := a.inspectNote(ctx, r, client, me, key, func(issue jira.Issue) {
			issues[key] = issue
			if !issue.Done {
				sub.delivered = append(sub.delivered, issue)
				sub.reached[key] = issue.Status
			}
		})
		if inspection.err != nil {
			m.refusals = append(m.refusals, fmt.Errorf("%s: cannot check worklog: %w", key, inspection.err))
			continue
		}
		if slices.ContainsFunc(held, func(h heldItem) bool { return h.parent && h.key == key }) {
			continue
		}
		judged = append(judged, key)
		if inspection.stop == noteContinue && !inspection.issue.Done {
			sub.reached[key] = m.delivered(ctx, inspection.issue)
		}
	}
	a.retryHeld(ctx, sub, held, judged)
	if m.conf.Subtasks {
		sub.follow(ctx)
	}
	return errors.Join(m.refusals...)
}

func (m *noteMover) subtaskError(key, parent string, err error) {
	failure := fmt.Errorf("%s not moved after its parent %s: %w", key, parent, err)
	if m.preflight {
		m.refusals = append(m.refusals, failure)
	} else {
		m.app.warn("%v", failure)
	}
}
