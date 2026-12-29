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

	"github.com/aiseeq/akit/v2/pause"
	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/progress"
	"github.com/aiseeq/graft/v2/internal/stats"
	"mvdan.cc/sh/v3/syntax"
)

// AdmissionEnv gives the steps of a heavy task that still waits for this
// machine the live file with its verdict: what a graft they start needs this
// machine for waits for that verdict, in place of a ticket of its own.
const AdmissionEnv = "GRAFT_ADMISSION"

// admissionGranted is what the file of AdmissionEnv holds once the task is
// admitted; any other text means not yet: admissionPending, and on the next line
// what the task waits for.
const (
	admissionGranted = "admitted"
	admissionPending = "waiting"
)

// admissionWait waits until this machine takes a heavy task, as loadgate.Wait
// does.
type admissionWait = func(context.Context) (loadgate.Admission, func() error, error)

// verdictPoll is how often a nested graft reads the file of AdmissionEnv.
var verdictPoll = 500 * time.Millisecond

// earlyStart is a heavy task that runs what needs no admission while its
// ticket is in the queue.
type earlyStart struct {
	frame  *frame
	q      *localQueue
	path   string // the file of AdmissionEnv
	memMax string
	leave  func() error // set once a step took the admission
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
		r.LocalOnly || os.Getenv(HeavyEnv) == "local" || r.remoteHeavy == nil ||
		t.Lock != nil || t.TestDB || t.Confirm != "" || r.Config.StackTask(name) || r.Config.StackBuild(name) {
		return false
	}
	return (len(t.Deps) > 0 || len(t.Run) > 0 && admitsItself(t.Run[0])) && !r.holdsThroughQueue(t)
}

// holdsThroughQueue tells whether t, begun before its admission, could wait for
// it inside a task that holds a lock, a database, a stack or a confirmation, by
// the dependencies and the steps the config names. A task that stays here by its
// config waits before it takes anything.
func (r *Runner) holdsThroughQueue(t *config.Task) bool {
	steps := t.Run
	if i := slices.IndexFunc(steps, func(s config.Step) bool { return !admitsItself(s) }); i >= 0 {
		steps = steps[:i] // this step waits, and the rest runs admitted
	}
	seen := map[string]bool{}
	var holds func(names []string) bool
	holds = func(names []string) bool {
		for _, name := range names {
			dep := r.Config.Tasks[name]
			if dep == nil || seen[name] {
				continue
			}
			seen[name] = true
			stack := r.Config.StackTask(name) || r.Config.StackBuild(name)
			if dep.Heavy && (stack || dep.Remote != nil && !*dep.Remote) {
				continue
			}
			holder := stack || dep.Lock != nil || dep.Confirm != "" || dep.TestDB && !dep.Heavy
			if holder && r.stepsWait(dep.Run) || holds(dep.Deps) || holds(r.tasksOf(dep.Run)) {
				return true
			}
		}
		return false
	}
	return holds(t.Deps) || holds(r.tasksOf(steps))
}

// stepsWait tells whether steps may ask for this machine: a heavy task the
// config does not send to the host, or a graft whose task it does not name.
func (r *Runner) stepsWait(steps []config.Step) bool {
	blind := func(s config.Step) bool { return namesGraft(s) && len(r.stepTasks(s)) == 0 }
	return slices.ContainsFunc(steps, blind) || slices.ContainsFunc(r.tasksOf(steps), func(name string) bool {
		return taskInGraph(r.Config, name, func(t *config.Task) bool {
			return t.Heavy && (t.Remote == nil || !*t.Remote) || slices.ContainsFunc(t.Run, blind)
		})
	})
}

func (r *Runner) tasksOf(steps []config.Step) []string {
	var names []string
	for _, s := range steps {
		names = append(names, r.stepTasks(s)...)
	}
	return names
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
		argv = append(argv, literalWord(word))
	}
	return argv
}

func literalWord(word *syntax.Word) string {
	if value, ok := shellcmd.WordValue(word); ok {
		return value
	}
	var text strings.Builder
	for _, part := range word.Parts {
		switch part := part.(type) {
		case *syntax.Lit:
			text.WriteString(part.Value)
		case *syntax.SglQuoted:
			text.WriteString(part.Value)
		case *syntax.DblQuoted:
			for _, inner := range part.Parts {
				if lit, ok := inner.(*syntax.Lit); ok {
					text.WriteString(lit.Value)
				} else {
					text.WriteByte(0)
				}
			}
		default:
			text.WriteByte(0)
		}
	}
	return text.String()
}

// enterEarly queues a heavy task and lets it go on; leave withdraws the ticket
// if nothing needed this machine.
func (r *Runner) enterEarly(ctx context.Context, f *frame, name, memMax string) (func() error, error) {
	// The host's steps have helpers here: they too run under the ceiling.
	if err := r.holdCeiling(ctx, name, memMax); err != nil {
		return nil, err
	}
	q, err := r.queueLocal(name)
	if err != nil {
		return nil, err
	}
	queue, err := LoadLock()
	if err != nil {
		return nil, err
	}
	dir, pattern := filepath.Dir(queue), "outer.*.admission"
	if _, err := lock.LiveDataRaw(dir, pattern); err != nil { // removes those of killed grafts
		return nil, err
	}
	path, forget, err := lock.ReserveNamed(dir, pattern, []byte(admissionPending))
	if err != nil {
		return nil, err
	}
	wait := q.wait
	q.wait = func(ctx context.Context) (loadgate.Admission, func() error, error) {
		adm, release, err := wait(ctx)
		q.log.settle()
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
	progress.Printf(r.Stderr, "graft: %s: waits for this machine in the queue; the steps that do not need it start now\n", name)
	// What it waits for is said by the graft that stands because of it, and by
	// this one once it stands itself: a task at work has nothing to say.
	q.log.holdBut(func(reason string) error {
		return os.WriteFile(path, []byte(admissionPending+"\n"+reason), 0o600)
	})
	q.resume(ctx)
	e := &earlyStart{frame: f, q: q, path: path, memMax: memMax}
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
	leave, err := r.admitHeavy(ctx, e.frame.task, e.memMax)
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

// outerVerdict waits until the task whose live file is at path is admitted, and
// says what that task waits for as often as this changes;
// false when that task is gone or its file cannot be watched.
func outerVerdict(ctx context.Context, path, name string, log io.Writer) (bool, error) {
	said := ""
	for first := true; ; first = false {
		alive, err := lock.Alive(path)
		if err != nil {
			fmt.Fprintf(log, "graft: %s: queues for itself: %v\n", name, err)
		}
		if !alive {
			return false, nil
		}
		// The owner rewrites the file in place: half a word is no verdict, and
		// half a line no reason.
		data, err := os.ReadFile(path)
		if err == nil && string(data) == admissionGranted {
			return true, nil
		}
		if first {
			progress.Printf(log, "graft: %s: waiting for this machine in the queue place of the heavy task around it\n", name)
		}
		if _, reason, _ := strings.Cut(string(data), "\n"); reason != said && strings.HasSuffix(reason, "\n") {
			progress.Printf(log, "%s", reason)
			said = reason
		}
		if pause.For(ctx, verdictPoll) != nil {
			return false, ctx.Err()
		}
	}
}
