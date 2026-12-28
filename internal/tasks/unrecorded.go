package tasks

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/taskcache"
)

var errStackChanged = errors.New("stack changed during the run; not recorded")

// notRecorded is why a run leaves no record.
type notRecorded struct {
	reason  string
	stack   bool
	head    string // the commit the run started on
	headErr error  // why head is unknown
}

func whyNotRecorded(err error, head string) *notRecorded {
	return &notRecorded{reason: err.Error(), stack: errors.Is(err, errStackChanged), head: head}
}

// notRecordedHere is why for a run that starts on the commit of the work tree.
func (r *Runner) notRecordedHere(why notRecorded) *notRecorded {
	tree, err := r.content()
	if err != nil {
		why.headErr = err
		return &why
	}
	why.head = tree.Head
	return &why
}

// noteUnrecorded keeps why the failed run of task name left no record, for
// --rerun to tell.
func (r *Runner) noteUnrecorded(name string, why *notRecorded) {
	err := func() error {
		if why.headErr != nil {
			return why.headErr
		}
		dir, err := taskcache.Dir()
		if err != nil {
			return err
		}
		return taskcache.StoreUnrecorded(dir, taskcache.Unrecorded{
			Project: r.project(), Task: name, Time: time.Now(), Head: why.head,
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
	runs, err := taskcache.UnrecordedRuns(l.dir, r.project(), name)
	if err != nil {
		return "", err
	}
	i := slices.IndexFunc(runs, func(u taskcache.Unrecorded) bool {
		// Before the first commit the head is "": every line of the tree follows it.
		return u.Head == "" || u.Head == l.head || l.isAncestor(u.Head, l.head)
	})
	if i < 0 || !runs[i].Time.After(since) {
		return "", nil
	}
	u := runs[i]
	later := false
	err = taskcache.VisitRuns(l.dir, name, r.recordRepo(), func(e taskcache.Entry) bool {
		later = e.Time.After(u.Time) && len(e.Args) == 0 && l.includes(e)
		return !later && e.Time.After(u.Time)
	})
	if err != nil || later {
		return "", err
	}
	// An earlier pass of this tree in the cache would skip the run.
	advice := "run the whole task: " + r.verifyCommand(ctx, name, r.Config.Tasks[name].Cache.CanSkip())
	if u.Stack {
		advice = r.rebuildHint(ctx) + ", then " + advice
	}
	return fmt.Sprintf("its run failed %s ago and is not recorded, so its failed tests are unknown: %s. To have them, %s", ago(u.Time), u.Reason, advice), nil
}
