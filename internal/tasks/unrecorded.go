package tasks

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/taskcache"
)

var errStackChanged = errors.New("stack changed during the run; not recorded")

// notRecorded is why a run leaves no record.
type notRecorded struct {
	reason string
	stack  bool
}

func whyNotRecorded(err error) *notRecorded {
	return &notRecorded{reason: err.Error(), stack: errors.Is(err, errStackChanged)}
}

// noteUnrecorded keeps why the failed run of task name left no record, for
// --rerun to tell.
func (r *Runner) noteUnrecorded(name string, why *notRecorded) {
	err := func() error {
		dir, err := taskcache.Dir()
		if err != nil {
			return err
		}
		tree, err := r.content()
		if err != nil {
			return err
		}
		return taskcache.StoreUnrecorded(dir, taskcache.Unrecorded{
			Project: r.project(), Task: name, Time: time.Now(), Head: tree.Head,
			Reason: oneLine(strings.TrimSuffix(why.reason, "; not recorded")), Stack: why.stack,
		})
	}()
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: %s: --rerun will not tell of this run: %v\n", name, err)
	}
}

func oneLine(text string) string {
	var lines []string
	for line := range strings.Lines(text) {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "; ")
}

// unrecorded tells of the last failed run of task name in this work tree when
// it is on this line of work, left no record and came after since, and no run
// of the whole task has a record from later. It is "" for none.
func (l workLine) unrecorded(ctx context.Context, name string, since time.Time) (string, error) {
	r := l.runner
	u, found, err := taskcache.LastUnrecorded(l.dir, r.project(), name)
	if err != nil || !found || !u.Time.After(since) || u.Head != l.head && !l.isAncestor(u.Head, l.head) {
		return "", err
	}
	later := false
	err = taskcache.VisitRuns(l.dir, name, r.recordRepo(), func(e taskcache.Entry) bool {
		later = e.Time.After(u.Time) && len(e.Args) == 0 && l.includes(e)
		return !later && e.Time.After(u.Time)
	})
	if err != nil || later {
		return "", err
	}
	advice := "run the whole task: " + r.verifyCommand(ctx, name, false)
	if u.Stack {
		advice = r.rebuildHint(ctx) + ", then " + advice
	}
	return fmt.Sprintf("its run failed %s ago and is not recorded, so its failed tests are unknown: %s. To have them, %s", ago(u.Time), u.Reason, advice), nil
}
