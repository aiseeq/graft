package tasks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"sync/atomic"
	"time"

	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/progress"
	"github.com/aiseeq/graft/v2/internal/stats"
	"golang.org/x/sys/unix"
)

// Each worker has a private connection. Only the coordinator may answer
// READY. Local admission never signals a running worker.
type workerControl struct {
	repeat           func() *exec.Cmd
	stopWorker       context.CancelFunc
	unwatch          func() bool
	queue            *localQueue // nil on the initial attempt
	goSent           atomic.Bool
	readyAt          atomic.Pointer[time.Time]
	cancelledByLocal atomic.Bool
	decision         time.Time
	writeErr         error
}

func (c *workerControl) start(ctx context.Context, cmd *exec.Cmd) (func(), error) {
	if c == nil {
		return func() {}, cmd.Start()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("worker control socket: %w", err)
	}
	child := os.NewFile(uintptr(fds[1]), "worker")
	defer child.Close()
	// A pollable parent end lets Close interrupt a pending read even if
	// another process inherited the worker end.
	if err := unix.SetNonblock(fds[0], true); err != nil {
		unix.Close(fds[0])
		return nil, fmt.Errorf("worker control socket: %w", err)
	}
	parent := os.NewFile(uintptr(fds[0]), "graft")
	cmd.ExtraFiles = append([]*os.File{child}, cmd.ExtraFiles...)
	if err := cmd.Start(); err != nil {
		parent.Close()
		return nil, fmt.Errorf("starting worker: %w", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.decide(ctx, parent)
	}()
	return func() {
		parent.Close()
		<-done
		if c.unwatch != nil {
			c.unwatch()
		}
		c.stopWorker()
	}, nil
}

func (c *workerControl) decide(ctx context.Context, socket *os.File) {
	ready := make(chan bool, 1)
	go func() {
		var line [len("READY\n")]byte
		_, err := io.ReadFull(socket, line[:])
		ok := err == nil && string(line[:]) == "READY\n"
		if ok {
			now := time.Now()
			c.readyAt.Store(&now)
		}
		ready <- ok
	}()
	var local <-chan struct{}
	if c.queue != nil {
		local = c.queue.done
	}
	pc := choosePC(ctx, ready, local)
	c.decision = time.Now()
	reply := "CANCEL\n"
	if pc && ctx.Err() == nil {
		c.goSent.Store(true)
		reply = "GO\n"
	} else if ctx.Err() == nil && c.queue != nil {
		select {
		case <-c.queue.done:
			c.cancelledByLocal.Store(true)
		default:
		}
	}
	_, c.writeErr = io.WriteString(socket, reply)
	c.unwatch = context.AfterFunc(ctx, c.stopWorker)
	if c.goSent.Load() && c.queue != nil {
		c.queue.pause(c.decision)
	}
}

// If local admission has completed by the time we handle READY, its
// admission wins even when select could have picked either channel.
func choosePC(ctx context.Context, ready <-chan bool, local <-chan struct{}) bool {
	select {
	case <-ctx.Done():
		return false
	case <-local:
		return false
	case pc := <-ready:
		select {
		case <-local:
			return false
		default:
			return pc
		}
	}
}

// localQueue owns one FIFO position across attempts. Only one local wait
// may be active. A local winner holds its admission through CANCEL.
type localQueue struct {
	wait       admissionWait
	cancel     context.CancelFunc
	done       chan struct{}
	log        *stepLog
	adm        loadgate.Admission
	release    func() error
	err        error
	releaseErr error
}

func (r *Runner) joinLocal(ctx context.Context, name string) (*localQueue, error) {
	q, err := r.queueLocal(name)
	if err == nil {
		q.resume(ctx)
	}
	return q, err
}

// queueLocal prepares a place in the queue, taken on resume.
func (r *Runner) queueLocal(name string) (*localQueue, error) {
	line, err := r.heavyStartLine(name)
	if err != nil {
		return nil, err
	}
	progress.Printf(r.Stderr, "%s\n", line)
	log := &stepLog{dst: r.Stderr}
	wait, err := r.prepareAdmission(name, log, loadgate.DeferVerdict())
	if err != nil {
		return nil, err
	}
	return &localQueue{wait: wait, log: log}, nil
}

func (q *localQueue) resume(ctx context.Context) {
	ctx, q.cancel = context.WithCancel(ctx)
	q.done = make(chan struct{})
	go func() {
		defer close(q.done)
		q.adm, q.release, q.err = q.wait(ctx)
	}()
}

// GO can still lose to the worker's queue timeout. Stop consuming local
// resources now, but keep the FIFO position and defer the journal verdict
// until the worker publishes its status.
func (q *localQueue) pause(at time.Time) {
	if q.cancel == nil {
		return
	}
	q.cancel()
	<-q.done
	q.cancel = nil
	if q.err == nil && q.release != nil {
		q.releaseErr = q.release()
		q.release = nil
	}
	clipWaits(q.adm.WaitSpans, at)
}

func (q *localQueue) finish(ctx context.Context, remoteWon bool, err error) {
	q.pause(time.Now())
	if q.adm.Resolve == nil {
		return
	}
	// A failed payload can still have won placement. A parent cancellation
	// ends the whole race, including when it arrived after GO.
	if remoteWon {
		err = nil
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	q.adm.Resolve(remoteWon, err)
}

// runQueued repeats just this step. The usual step machinery owns the
// streams, test reports, host markers and stats of each attempt.
func (r *Runner) runQueued(ctx context.Context, cmd *exec.Cmd, prior []frameResult, run func(*exec.Cmd) error) (*exec.Cmd, error) {
	c := r.remoteControls[cmd]
	err := run(cmd)
	if c == nil || len(r.frames) == 0 {
		return cmd, err
	}
	top := r.frames[len(r.frames)-1]
	if ctx.Err() != nil {
		r.remoteBrokenReason = ""
		return cmd, errors.Join(err, ctx.Err())
	}
	name := top.task
	// A light split remainder holds a ceiling but no heavy admission.
	// enterSplit drops it only if this fallback actually runs here.
	// Under a task still in the queue the ticket is that task's.
	nested := r.awaitsOuter() || r.heavy > 0 && !(r.gateSplit && r.lightRemainder && r.heavy == 1)
	if !c.retryable(r.remoteStatuses[cmd]) || top.remoteStarted || r.retryingHostGit || nested || os.Getenv(AdmittedEnv) != "" || !r.gateSplit && r.LightByHistory[name] {
		return cmd, err
	}
	reason := r.remoteBrokenReason
	r.remoteBrokenReason = ""
	restoreFrameResults(prior)
	if err := r.journalRemoteBroken(top.task, reason); err != nil {
		return cmd, err
	}
	progress.Printf(r.Stderr, "graft: %s: %s: %s, waiting here and retrying on the host\n", top.task, r.remoteHeavy.Host, reason)
	q, err := r.joinLocal(ctx, name)
	if err != nil {
		return cmd, err
	}
	return r.raceQueues(ctx, q, cmd, c.repeat, prior, run, reason)
}

// Before READY only a queue refusal, a CANCEL or a broken control channel is
// temporary. After GO any confirmed
// non-start restores the same choice between local and remote admission.
func (c *workerControl) retryable(result remoteWorkerStatusResult) bool {
	return result.valid && !result.status.Started && (c.goSent.Load() || result.status.Reason == "queue_timeout" || result.status.Reason == "cancelled" || result.status.Reason == "control")
}

// waitLocal returns false when the next PC attempt is due. Recheck the
// local queue after the timer fires so a completed admission wins.
func (q *localQueue) waitLocal(ctx context.Context, retry bool, delay time.Duration) (bool, error) {
	var after <-chan time.Time
	if retry {
		if delay == 0 {
			delay = time.Minute + rand.N(15*time.Second)
		}
		after = time.After(delay)
	}
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-q.done:
	case <-after:
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	select {
	case <-q.done:
		return true, q.err
	default:
		return false, nil
	}
}

func (r *Runner) raceQueues(ctx context.Context, q *localQueue, cmd *exec.Cmd, repeat func() *exec.Cmd, prior []frameResult, run func(*exec.Cmd) error, reason string) (last *exec.Cmd, err error) {
	top := r.frames[len(r.frames)-1]
	remoteWon := false
	defer func() {
		if top.queued != q {
			q.finish(ctx, remoteWon, err)
			r.waitedFor(q.adm)
			err = errors.Join(err, q.releaseErr)
		}
	}()
	retry := true
	var c *workerControl
	for {
		local, waitErr := q.waitLocal(ctx, retry, r.remoteRetryDelay)
		if waitErr != nil {
			return cmd, waitErr
		}
		if local {
			q.cancel()
			top.queued = q
			if r.gateSplit && c.busy(reason) {
				r.remoteBusyReason = reason
			} else {
				r.remoteBrokenReason = reason
			}
			return cmd, fmt.Errorf("worker queue: %s", reason)
		}
		cmd, c, err = r.repeatBesideQueue(q, cmd, repeat, run)
		result := r.remoteStatuses[cmd]
		r.remoteBrokenReason = ""
		// Only a failure before Start succeeded is safe to retry without
		// a status. Keep the existing admission or pending FIFO ticket.
		if err != nil && cmd.Process == nil {
			if ctx.Err() != nil {
				return cmd, ctx.Err()
			}
			reason = "run could not start: " + err.Error()
			// There is no process step record when Start fails.
			if logErr := r.journalRemoteBroken(top.task, reason); logErr != nil {
				fmt.Fprintf(q.log, "graft: recording failed retry: %v\n", logErr)
			}
			fmt.Fprintf(q.log, "graft: %s: %s retry could not start: %v, keeping local queue position\n", top.task, r.remoteHeavy.Host, err)
			continue
		}
		if c == nil || !result.valid || result.status.Started {
			remoteWon = c != nil && result.valid && c.goSent.Load()
			return cmd, errors.Join(err, ctx.Err())
		}
		restoreFrameResults(prior)
		reason = refusalReason(result.status)
		if err := r.journalRemoteBroken(top.task, reason); err != nil {
			return cmd, err
		}
		if c.goSent.Load() {
			if q.releaseErr != nil || ctx.Err() != nil {
				return cmd, errors.Join(err, ctx.Err())
			}
			q.resume(ctx)
		}
		retry = c.retryable(result)
	}
}

// busy tells a refusal of the worker's queue, or of the attempt c a local
// admission cancelled, from a broken path to the host.
func (c *workerControl) busy(reason string) bool {
	return reason == "queue_timeout" || reason == "control" || reason == "cancelled" && c != nil && c.cancelledByLocal.Load() && c.writeErr == nil
}

// repeatBesideQueue runs the next attempt on the host after last while q waits,
// and returns it with its control, which run takes out of the runner.
// The queue and the worker can share stderr. Drain the worker live and
// serialize the queue diagnostics after this attempt.
func (r *Runner) repeatBesideQueue(q *localQueue, last *exec.Cmd, repeat func() *exec.Cmd, run func(*exec.Cmd) error) (*exec.Cmd, *workerControl, error) {
	q.log.hold()
	delete(r.hostLists, last)
	delete(r.remoteStatuses, last)
	cmd := repeat()
	c := r.remoteControls[cmd]
	if c != nil {
		c.queue = q
	}
	err := run(cmd)
	if logErr := q.log.flush(); logErr != nil {
		fmt.Fprintf(r.Stderr, "graft: queue diagnostics: %v\n", logErr)
	}
	return cmd, c, err
}

func (r *Runner) journalFallback(f *frame, reason string) error {
	if f.queued != nil {
		return nil // already journalled on joining the queue
	}
	return r.journalRemoteBroken(f.task, reason)
}

// The worker owns stdout only after GO. Its queue diagnostics on stderr
// remain visible even on refusals.
type workerOutput struct {
	control *workerControl
	dst     io.Writer
}

func (w workerOutput) Write(p []byte) (int, error) {
	if !w.control.goSent.Load() {
		return len(p), nil
	}
	return w.dst.Write(p)
}

// The reported wait may include cancellation and cleanup after the choice.
// Keep nested command waits intact.
func clipWaits(spans []stats.WaitSpan, end time.Time) {
	for i := range spans {
		if spans[i].End.After(end) {
			spans[i].End = end
			if spans[i].Start.After(end) {
				spans[i].Start = end
			}
		}
	}
}

// checkStatus reports a contradiction between our decision and the
// worker's result. Neither placement can be tried again in that case. The step
// began at start.
func (c *workerControl) checkStatus(result remoteWorkerStatusResult, start time.Time, use *stats.Usage, code *int, reason *string, errp *error) bool {
	for i, span := range use.WaitSpans {
		if span.Why == WhyHost {
			clipWaits(use.WaitSpans[i:i+1], c.decision)
		}
	}
	use.UnionWaits()
	// The worker can still time out before accepting GO.
	if result.valid && (!result.status.Started || c.goSent.Load()) {
		return false
	}
	if c.writeErr != nil {
		*errp = errors.Join(*errp, fmt.Errorf("worker control reply: %w", c.writeErr))
	}
	if !result.valid {
		return false
	}
	// A worker stopped in the queue says "started" and no wait of its own. The
	// command had no GO, so until our decision the step waited.
	use.WaitSpans = append(use.WaitSpans, stats.NewWaitSpan(start, c.decision, WhyHost))
	use.UnionWaits()
	*reason = "worker reported started after CANCEL"
	*errp = errors.Join(*errp, errors.New(*reason))
	if *code == 0 {
		*code = 1
	}
	return true
}
