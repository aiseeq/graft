package tasks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/envx"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/gofrs/flock"
)

// preQueueGoFixTimeout bounds go fix before the queue: past it the gate goes
// its ordinary way, with nothing lost, since go fix is a step of it.
var preQueueGoFixTimeout = 60 * time.Second

// preQueueWaitNoticeDelay keeps short waits quiet while making a long one visible.
var preQueueWaitNoticeDelay = 10 * time.Second

// preQueueWaitContext bounds the wait for the machine turn; a test sees
// through it when that bound has passed.
var preQueueWaitContext = context.WithTimeout

// preQueueBusy names what keeps go fix from running before the queue: the
// disk, the writeback, the swap or quiet mode. The CPU does not count: a busy
// CPU is what makes the queue long, and the check takes two of its threads,
// one check on the machine at a time.
var preQueueBusy = func(ctx context.Context, r *Runner) (string, error) {
	load, err := r.Load()
	if err != nil {
		return "", fmt.Errorf("reading the load limits: %w", err)
	}
	return loadgate.NewDiskBusyChecker(stats.GateTask, r.kind(stats.GateTask), load, io.Discard).Why(ctx)
}

// goDiff is the head of a file's diff in the output of go fix -diff.
var goDiff = regexp.MustCompile(`(?m)^(diff |--- )`)

// preQueueGoChecks runs the gate's gofmt and go fix over what changed against
// HEAD before the gate queues: their findings are seen in seconds, and a gate
// that finds them after the queue loses its wait. Whatever keeps a check from
// running leaves it to the gate, which runs both over everything.
func (r *Runner) preQueueGoChecks(ctx context.Context, steps []gateStep, f *frame) error {
	var gofmt *gateStep
	var fixes []*gateStep
	for i := range steps {
		gs := &steps[i]
		switch {
		case gs.run != nil && gs.step.Source == GoFmtSource:
			gofmt = gs
		case gs.builtin && isBuiltinGoFixDiff(gs.step):
			fixes = append(fixes, gs)
		}
	}
	if gofmt == nil && len(fixes) == 0 {
		return nil
	}
	changed, err := r.changedGoPaths()
	if err != nil {
		if len(fixes) > 0 {
			r.recordGatePreQueueSkip("error")
		}
		var checks []string
		if gofmt != nil {
			checks = append(checks, "gofmt")
		}
		if len(fixes) > 0 {
			checks = append(checks, "go fix")
		}
		fmt.Fprintf(r.Stderr, "graft: gate: %s not checked before the queue: %v\n", strings.Join(checks, " and "), err)
		return nil
	}
	if len(changed) == 0 {
		return nil
	}
	if gofmt != nil {
		if err := r.preQueueGoFmt(ctx, gofmt, changed, f); err != nil {
			return err
		}
	}
	if len(fixes) > 0 {
		return r.preQueueGoFix(ctx, fixes, changed, f)
	}
	return nil
}

func (r *Runner) preQueueGoFmt(ctx context.Context, gs *gateStep, changed map[string]bool, f *frame) error {
	_, goMods, err := r.gateFiles()
	if err != nil {
		return fmt.Errorf("gate: %w", err)
	}
	modules, err := r.goModules(goMods)
	if err != nil {
		return fmt.Errorf("gate: %w", err)
	}
	bad, err := r.goFmtFiles(ctx, modules, changed)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		fmt.Fprintf(r.Stderr, "graft: gate: gofmt not checked before the queue: %v\n", err)
		return nil
	}
	if len(bad) == 0 {
		return nil
	}
	fmt.Fprintln(r.Stdout, strings.Join(bad, "\n"))
	found := goFmtFailure(bad)
	return r.failPreQueueGate(f, gs, found.Error(), found)
}

// failPreQueueGate refuses the gate with what its step gs would have said,
// the gate's record with the step's reason and the time till now.
func (r *Runner) failPreQueueGate(f *frame, gs *gateStep, reason string, err error) error {
	r.recordGatePreQueue(time.Now())
	f.exit, f.reason = 1, reason
	return fmt.Errorf("gate failed at %q (see graft stats --failures): %w\n%s", gs.step.Source, err, gs.hint)
}

// changedGoPaths are the Go files in the tree that differ from HEAD, untracked
// ones with them; none on a branch without a commit, whose gate checks them all.
func (r *Runner) changedGoPaths() (map[string]bool, error) {
	repo, err := r.repo()
	if err != nil {
		return nil, err
	}
	hasHead, err := repo.HasHead()
	if err != nil {
		return nil, fmt.Errorf("looking for HEAD: %w", err)
	}
	if !hasHead {
		return nil, nil
	}
	base := r.GateBase
	if base == "" {
		base = "HEAD"
	}
	tracked, err := repo.Git("diff", "--name-status", "-z", "-M", base, "--")
	if err != nil {
		return nil, fmt.Errorf("listing changed files: %w", err)
	}
	files, err := parseChangedGoFiles(tracked)
	if err != nil {
		return nil, err
	}
	changed := make(map[string]bool)
	for _, file := range files {
		changed[file.destination] = true
	}
	untracked, err := repo.Git("ls-files", "--others", "--exclude-standard", "-z", "--", "*.go")
	if err != nil {
		return nil, fmt.Errorf("listing untracked files: %w", err)
	}
	for name := range strings.SplitSeq(untracked, "\x00") {
		if name != "" {
			changed[name] = true
		}
	}
	return changed, nil
}

// preQueueGoFix runs the gate's go fix steps over the packages of changed.
func (r *Runner) preQueueGoFix(ctx context.Context, fixes []*gateStep, changed map[string]bool, f *frame) error {
	unlock, err := r.preQueueTurn(ctx)
	if ctx.Err() != nil {
		if unlock != nil {
			// A turn taken as the context ended is given back at once.
			return errors.Join(ctx.Err(), unlock())
		}
		return ctx.Err()
	}
	if err != nil {
		r.recordGatePreQueueSkip("error")
		fmt.Fprintf(r.Stderr, "graft: gate: go fix not checked before the queue: %v\n", err)
		return nil
	}
	if unlock == nil {
		return nil
	}
	defer func() {
		if err := unlock(); err != nil {
			fmt.Fprintf(r.Stderr, "graft: gate: releasing the lock of the check before the queue: %v\n", err)
		}
	}()
	checkCtx, cancel := context.WithTimeout(ctx, preQueueGoFixTimeout)
	defer cancel()
	for _, gs := range fixes {
		diff, err := r.preQueueGoFixModule(checkCtx, gs, changed)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if checkCtx.Err() != nil {
			r.recordGatePreQueueSkip("timeout")
			fmt.Fprintf(r.Stderr, "graft: gate: go fix before the queue took over %s, left to the gate\n", preQueueGoFixTimeout)
			return nil
		}
		if err != nil {
			r.recordGatePreQueueSkip("error")
			fmt.Fprintf(r.Stderr, "graft: gate: go fix not checked before the queue: %v\n", err)
			continue
		}
		if diff != "" {
			fmt.Fprint(r.Stdout, diff)
			return r.failPreQueueGate(f, gs, stats.CleanReason(diff), errors.New("exit status 1"))
		}
	}
	return nil
}

// preQueueGoFixModule is the diff go fix -diff makes of the packages of the
// module of gs that changed, "" for none. Only exit status 1 with a diff is a
// finding; a package that does not compile is the gate's to report.
func (r *Runner) preQueueGoFixModule(ctx context.Context, gs *gateStep, changed map[string]bool) (string, error) {
	_, env, err := r.stepEnv(ctx, gs.task, "", "")
	if err != nil {
		return "", err
	}
	env = envx.Set(env, "GOMAXPROCS", "2")
	set, err := r.staticcheckPackages(ctx, gs.task.Dir, env)
	if err != nil {
		return "", err
	}
	files := make(map[string]map[int]bool, len(changed))
	for file := range changed {
		files[file] = nil
	}
	packages, err := staticcheckChangedPackages(gs.task.Dir, files, set)
	if err != nil || len(packages) == 0 {
		return "", err
	}
	args := []string{"go", "fix", "-diff", "-p", "2"}
	for _, pkg := range packages {
		if pkg != "." {
			pkg = "./" + pkg
		}
		args = append(args, pkg)
	}
	trimmed, err := r.builtinTrimPath(ctx, gs.step, gs.task, true, args, env)
	if err != nil {
		return "", err
	}
	if trimmed != nil {
		args = trimmed
	}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Dir, cmd.Env = filepath.Join(r.Root, filepath.FromSlash(gs.task.Dir)), env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	r.stopLocalCommandWithin(cmd, true, readOnlyStopGrace)
	err = cmd.Run()
	if err == nil {
		return "", nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 && goDiff.Match(stdout.Bytes()) {
		return stdout.String(), nil
	}
	line, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n")
	return "", fmt.Errorf("go fix: %w: %s", err, line)
}

// preQueueTurn takes the machine's turn to check before the queue, waiting for
// another go fix check to finish. A busy machine still leaves the check to gate.
func (r *Runner) preQueueTurn(ctx context.Context) (func() error, error) {
	why, err := preQueueBusy(ctx, r)
	if err != nil {
		return nil, err
	}
	if why != "" {
		reason := "busy: " + why
		r.recordGatePreQueueSkip(reason)
		fmt.Fprintf(r.Stderr, "graft: gate: go fix not checked before the queue: machine busy (%s)\n", why)
		return nil, nil
	}
	path, err := loadLock()
	if err != nil {
		return nil, fmt.Errorf("finding the machine's locks: %w", err)
	}
	turn := flock.New(path + ".prequeue.lock")
	locked, err := turn.TryLock()
	if err != nil || locked {
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("locking the machine's go fix turn: %w", err)
		}
		return turn.Unlock, nil
	}
	waitStart := time.Now()
	waitCtx, cancel := preQueueWaitContext(ctx, 2*preQueueGoFixTimeout)
	defer cancel()
	waiting := make(chan struct{})
	noticeDone := make(chan struct{})
	go func() {
		defer close(noticeDone)
		timer := time.NewTimer(preQueueWaitNoticeDelay)
		defer timer.Stop()
		select {
		case <-timer.C:
			fmt.Fprintln(r.Stderr, "graft: gate: waiting for another go fix check before the queue")
		case <-waiting:
		}
	}()
	locked, err = turn.TryLockContext(waitCtx, 100*time.Millisecond)
	close(waiting)
	<-noticeDone
	r.Waited("prequeue turn", time.Since(waitStart))
	if err == nil && locked {
		// Taken at the limit is still taken: the caller unlocks it.
		return turn.Unlock, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
		r.recordGatePreQueueSkip("turn")
		fmt.Fprintf(r.Stderr, "graft: gate: go fix not checked before the queue: machine lock wait exceeded %s\n", 2*preQueueGoFixTimeout)
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("locking the machine's go fix turn: %w", err)
	}
	return nil, errors.New("locking the machine's go fix turn: lock was not acquired")
}

// goFmtFailure is the failure of the gofmt step over files, sorted.
func goFmtFailure(files []string) error {
	if len(files) == 1 {
		return fmt.Errorf("Go files need formatting: %s", files[0])
	}
	return fmt.Errorf("Go files need formatting: %s and %d more", files[0], len(files)-1)
}
