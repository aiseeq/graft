package tasks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/stats"
	"mvdan.cc/sh/v3/syntax"
)

// AdmissionEnv gives the steps of a heavy task that still waits for this
// machine the live file with its verdict: what a graft they start needs this
// machine for waits for that verdict, in place of a ticket of its own.
const AdmissionEnv = "GRAFT_ADMISSION"

// admissionGranted is what the file of AdmissionEnv holds once the task is
// admitted; any other text means not yet.
const admissionGranted = "admitted"

// admissionWait waits until this machine takes a heavy task, as loadgate.Wait
// does.
type admissionWait = func(context.Context) (loadgate.Admission, func() error, error)

// verdictPoll is how often a nested graft reads the file of AdmissionEnv.
var verdictPoll = 500 * time.Millisecond

// earlyStart is a heavy task that runs what needs no admission while its
// ticket is in the queue.
type earlyStart struct {
	frame           *frame
	q               *localQueue
	path            string // the file of AdmissionEnv
	memMax, memHigh string
	leave           func() error // set once a step took the admission
}

// admitted tells whether the queue has let the task in already.
func (e *earlyStart) admitted() bool {
	select {
	case <-e.q.done:
		return e.q.err == nil
	default:
		return false
	}
}

// awaitsOuter tells whether the heavy task around this work, of this graft or
// of the one that started it, still waits for this machine.
func (r *Runner) awaitsOuter() bool {
	return r.heavy == 0 && (r.early != nil || os.Getenv(AdmissionEnv) != "" && os.Getenv(AdmittedEnv) == "")
}

// startsEarly tells whether a heavy task kept here begins before its
// admission: a host takes heavy work first, and what the task does first asks
// for this machine by itself. A lock, a database or a stack must not be held
// for as long as the queue.
func (r *Runner) startsEarly(f *frame, name string, t *config.Task) bool {
	if r.heavy > 0 || r.early != nil || os.Getenv(AdmittedEnv) != "" || f.rerun != nil ||
		r.LocalOnly || os.Getenv(HeavyEnv) == "local" || r.remoteHeavy == nil || r.remoteHeavy.When == "busy" ||
		t.Lock != nil || t.TestDB || t.Confirm != "" || r.Config.StackTask(name) || r.Config.StackBuild(name) {
		return false
	}
	return len(t.Deps) > 0 || len(t.Run) > 0 && admitsItself(t.Run[0])
}

// admitsItself tells whether what step s starts asks for this machine by
// itself: another task, or graft alone on its line. graft exec runs whatever
// it is given, so it does not count.
func admitsItself(s config.Step) bool {
	argv := s.Argv
	if s.Shell != "" {
		argv = loneCommand(s.Shell)
	}
	return s.Task != "" || graftCommand(argv) && !slices.Contains(argv, ExecTask)
}

// loneCommand is the words of a line that runs one program and nothing else,
// not even in a substitution, nil for another; an expansion is left out.
func loneCommand(line string) []string {
	tree, err := parseShell(line)
	if err != nil || len(tree.file.Stmts) != 1 { //nolint:masked-error-in-or-condition // Text graft cannot read is not one command.
		return nil
	}
	stmt := tree.file.Stmts[0]
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || stmt.Background || stmt.Negated || len(stmt.Redirs)+len(call.Assigns) > 0 {
		return nil
	}
	syntax.Walk(tree.file, func(node syntax.Node) bool {
		switch node.(type) {
		case *syntax.CmdSubst, *syntax.ProcSubst:
			ok = false
		}
		return ok
	})
	if !ok {
		return nil
	}
	var argv []string
	for _, word := range call.Args {
		argv = append(argv, literalWord(word.Parts))
	}
	return argv
}

func literalWord(parts []syntax.WordPart) string {
	var text strings.Builder
	for _, part := range parts {
		switch part := part.(type) {
		case *syntax.Lit:
			text.WriteString(part.Value)
		case *syntax.SglQuoted:
			text.WriteString(part.Value)
		case *syntax.DblQuoted:
			text.WriteString(literalWord(part.Parts))
		}
	}
	return text.String()
}

// enterEarly queues a heavy task and lets it go on; leave withdraws the ticket
// if nothing needed this machine.
func (r *Runner) enterEarly(ctx context.Context, f *frame, name, memMax, memHigh string) (func() error, error) {
	// The host's steps have helpers here: they too run under the ceiling.
	if err := r.holdCeiling(ctx, name, memMax, memHigh); err != nil {
		return nil, err
	}
	q, err := r.queueLocal(name)
	if err != nil {
		return nil, err
	}
	queue, err := loadLock()
	if err != nil {
		return nil, err
	}
	dir, pattern := filepath.Dir(queue), "outer.*.admission"
	if _, err := lock.LiveDataRaw(dir, pattern); err != nil { // removes those of killed grafts
		return nil, err
	}
	path, forget, err := lock.ReserveNamed(dir, pattern, []byte("waiting"))
	if err != nil {
		return nil, err
	}
	wait := q.wait
	q.wait = func(ctx context.Context) (loadgate.Admission, func() error, error) {
		adm, release, err := wait(ctx)
		if err != nil {
			// Without the file a nested graft queues for itself.
			return adm, release, errors.Join(err, forget())
		}
		if adm.Resolve != nil {
			adm.Resolve(false, nil)
			adm.Resolve = nil
		}
		if err := os.WriteFile(path, []byte(admissionGranted), 0o600); err != nil {
			fmt.Fprintf(q.log, "graft: %s: admission not passed on, nested work takes a ticket of its own: %v\n", name, errors.Join(err, forget()))
		}
		return adm, sync.OnceValue(release), nil
	}
	fmt.Fprintf(r.Stderr, "graft: %s: waits for this machine in the queue; the steps that do not need it start now\n", name)
	q.log.hold()
	q.resume(ctx)
	e := &earlyStart{frame: f, q: q, path: path, memMax: memMax, memHigh: memHigh}
	r.early = e
	return func() error {
		r.early = nil
		if e.leave != nil {
			return errors.Join(e.leave(), forget())
		}
		q.finish(ctx, true, nil)
		return errors.Join(q.releaseErr, q.log.flush(), forget())
	}, nil
}

// takeEarly waits for the admission of the task that started early, before
// the first thing that needs this machine; the task holds it from then on.
func (r *Runner) takeEarly(ctx context.Context) error {
	e := r.early
	if e == nil {
		return nil
	}
	stood := time.Now()
	if err := e.q.log.flush(); err != nil {
		return err
	}
	if _, err := e.q.waitLocal(ctx, false, 0); err != nil {
		return err
	}
	e.q.cancel()
	keepWaitsAfter(&e.q.adm, stood)
	e.frame.waitedBehind = e.q.adm.WaitedBehind
	e.frame.queued = e.q
	leave, err := r.admitHeavy(ctx, e.frame.task, e.memMax, e.memHigh)
	if err != nil {
		return err
	}
	e.leave, r.early = leave, nil
	return nil
}

// keepWaitsAfter leaves in adm the waits from start on: before it the task
// was at work.
func keepWaitsAfter(adm *loadgate.Admission, start time.Time) {
	var spans []stats.WaitSpan
	waits := loadgate.Waits{}
	for _, span := range adm.WaitSpans {
		if !span.End.After(start) {
			continue
		}
		if span.Start.Before(start) {
			span.Start = start
		}
		spans = append(spans, span)
		waits[span.Why] += span.End.Sub(span.Start)
	}
	if adm.WaitSpans, adm.Waits = spans, waits; len(spans) == 0 {
		adm.WaitedBehind = ""
	}
}

// outerAdmission is own, a wait in the queue, for a graft that a waiting task
// started: it waits for that task's verdict, in the file at path, and joins
// the queue only once the task is gone.
func outerAdmission(path, name string, log io.Writer, own admissionWait) admissionWait {
	return func(ctx context.Context) (loadgate.Admission, func() error, error) {
		start := time.Now()
		granted, err := outerVerdict(ctx, path, name, log)
		waited := loadgate.Admission{Waits: loadgate.Waits{}}
		if end := time.Now(); end.Sub(start) >= verdictPoll {
			waited.WaitSpans = []stats.WaitSpan{stats.NewWaitSpan(start, end, loadgate.WhyQueue)}
			waited.Waits[loadgate.WhyQueue] = end.Sub(start)
		}
		if granted || err != nil {
			return waited, func() error { return nil }, err
		}
		adm, release, err := own(ctx)
		waits := maps.Clone(waited.Waits)
		for why, d := range adm.Waits {
			waits[why] += d
		}
		adm.WaitSpans, adm.Waits = append(waited.WaitSpans, adm.WaitSpans...), waits
		return adm, release, err
	}
}

// outerVerdict waits until the task whose live file is at path is admitted;
// false when that task is gone or its file cannot be watched.
func outerVerdict(ctx context.Context, path, name string, log io.Writer) (bool, error) {
	for said := false; ; said = true {
		alive, err := lock.Alive(path)
		if err != nil {
			fmt.Fprintf(log, "graft: %s: queues for itself: %v\n", name, err)
		}
		if !alive {
			return false, nil
		}
		// The owner rewrites the file in place: half a word is no verdict.
		if word, err := os.ReadFile(path); err == nil && string(word) == admissionGranted {
			return true, nil
		}
		if !said {
			fmt.Fprintf(log, "graft: %s: waiting for this machine in the queue place of the heavy task around it\n", name)
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(verdictPoll):
		}
	}
}
