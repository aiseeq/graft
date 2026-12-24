package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aiseeq/graft/v2/internal/jira"
)

// checkTestIssues is shared by deploy and deploy check, before any deps run.
func (a *App) checkTestIssues(ctx context.Context, r *deployRun) error {
	if !strings.EqualFold(r.name, "test") || !r.cfg.RequiresTime() {
		return nil
	}
	known := false
	var err error
	if r.prev != "" {
		known, err = r.repo.RevExists(r.prev)
		if err != nil {
			return err
		}
	}
	var keys []string
	if r.prevUnread != "" {
		// What goes out is unknown, not all of the history.
		r.noteNotCheckedWhy("Original estimate and worklog of the work this deploy brings", r.prevUnread)
	} else if keys, err = estimateKeys(ctx, r, known); err != nil {
		return fmt.Errorf("select work items for Original estimate: %w", err)
	}
	var moves []string
	var held []heldItem
	if n := r.target.ReleaseNotes; n != nil && len(n.Transitions) > 0 {
		if known {
			delivered, err := deliveredKeys(ctx, r)
			if err != nil {
				return fmt.Errorf("select work items for worklog: %w", err)
			}
			moves = delivered.keys
		}
		held, err = readHeld(r)
		if err != nil {
			return err
		}
	}
	checkMoves := len(moves) > 0 || len(held) > 0
	if len(keys) == 0 && !checkMoves {
		return nil
	}
	client, err := jiraClient()
	if err != nil {
		return fmt.Errorf("cannot check Original estimate or worklog: %w", err)
	}
	var moveErr error
	issues := map[string]jira.Issue{}
	if checkMoves {
		moveErr = a.checkTestMoves(ctx, r, client, moves, held, issues)
	}
	return errors.Join(moveErr, checkEstimates(ctx, client, keys, issues))
}

func checkEstimates(ctx context.Context, client *jira.Client, keys []string, issues map[string]jira.Issue) error {
	var missing []error
	for _, key := range keys {
		issue, ok := issues[key]
		if !ok {
			var err error
			issue, err = client.Issue(ctx, key)
			if err != nil {
				missing = append(missing, fmt.Errorf("%s: cannot check Original estimate: %w", key, err))
				continue
			}
		}
		if issue.Type == "" && !issue.Subtask {
			missing = append(missing, fmt.Errorf("%s: cannot check Original estimate: Jira returned no issue type", key))
		} else if requiresEstimate(issue) && !issue.Estimated {
			missing = append(missing, fmt.Errorf(`%[1]s has no Original estimate. Set it with PUT /rest/api/2/issue/%[1]s {"fields":{"timetracking":{"originalEstimate":"4h"}}}`, key))
		}
	}
	return errors.Join(missing...)
}

func requiresEstimate(issue jira.Issue) bool {
	return issue.Subtask || strings.EqualFold(issue.Type, "Task") || strings.EqualFold(issue.Type, "Bug") || strings.EqualFold(issue.Type, "Story")
}

func estimateKeys(ctx context.Context, r *deployRun, known bool) ([]string, error) {
	// Without a usable baseline every ancestor of HEAD could be new.
	var err error
	var commits []deliveredCommit
	if !known {
		commits, err = logCommits(r.repo, r.head)
	} else {
		commits, err = goingOut(r)
	}
	if err != nil {
		return nil, err
	}
	// Refuse only when a shallow boundary actually cuts the incoming
	// history. A complete range on top of a shallow clone is fine.
	shallow, err := os.ReadFile(filepath.Join(r.repo.CommonDir, "shallow"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read shallow boundaries: %w", err)
	}
	for sha := range strings.FieldsSeq(string(shallow)) {
		if slices.ContainsFunc(commits, func(c deliveredCommit) bool { return c.sha == sha }) {
			return nil, errors.New("incomplete history in a shallow clone: git fetch --unshallow before deploying to test")
		}
	}
	keyRe := projectKeyRe(r.cfg)
	var all, keys []string
	for _, c := range commits {
		all = append(all, workKeys(keyRe, r.target.ApprovedRelease, c)...)
	}
	works := keyWorkOnTarget(ctx, r, r.head, r.withheld, uniqueSorted(all))
	for key, work := range works {
		if work.unread() {
			return nil, fmt.Errorf("what of %s goes out is unknown: %s", key, work.why)
		}
	}
	for _, c := range commits {
		named := slices.DeleteFunc(workKeys(keyRe, r.target.ApprovedRelease, c), func(key string) bool { return works[key].fate(c) >= commitUndone })
		if len(named) == 0 || withholds(c.body, r.withheld) || slices.Contains(r.withheld, c.sha) {
			continue
		}
		out, err := r.repo.Git("diff-tree", "--no-commit-id", "--name-only", "-r", "-z", "--no-renames", "--root", "--diff-merges=first-parent", c.sha)
		if err != nil {
			return nil, err
		}
		files, _ := classifyShipChanges(strings.Split(out, "\x00"), r.cfg.VersionFiles(), nil)
		if len(files) != 0 && !r.cfg.ShipsNothing(files) {
			keys = append(keys, named...)
		}
	}
	return uniqueSorted(keys), nil
}
