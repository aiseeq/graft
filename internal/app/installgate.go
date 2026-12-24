package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/tasks"
)

// installGate is the gate of an install whose runner stands in main or in a
// clean clone of one of its commits; raised is the module raise gate of this
// run.
func (a *App) installGate(ctx context.Context, main *gitx.Repo, r *tasks.Runner, raised installRaiseGate) error {
	if r.Root == main.Root {
		// A later edit, a different base or an ignored source needs its own
		// gate: the binary is built with what the tree has now.
		base, _ := gateBase(main, r.Config, "")
		covered, err := raiseGateCovers(ctx, r, base, raised)
		if err != nil {
			a.passNotUsed(err)
		}
		if covered {
			a.writeRaiseGateHit(main, raised)
			return nil
		}
		return a.gate(ctx, true)
	}
	return a.cloneGate(ctx, main, r, raised)
}

// cloneGate gates the clean clone r stands in with the base the main tree's
// gate would take: a detached clone knows no branch point of its own.
//
// Three passes stand in for the gate. Of the main tree, while it is still at
// this commit (mainGateHead): the raise gate of this run and the pass of graft gate
// and graft release (keys name the main tree's root for that). Of an earlier
// clone of this commit: its own pass, kept apart from the main tree's, since
// the clone has none of the files git ignores.
func (a *App) cloneGate(ctx context.Context, main *gitx.Repo, r *tasks.Runner, raised installRaiseGate) error {
	out, err := r.Repo.Git("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return fmt.Errorf("install: reading HEAD of the clean clone: %w", err)
	}
	head := strings.TrimSpace(out)
	base, note := gateBaseOf(main, r.Config, head)
	previous := r.GateBase
	r.GateBase = base
	defer func() { r.GateBase = previous }()
	run := func() error {
		if _, err := r.WaitGateRush(ctx); err != nil {
			return err
		}
		if note != "" {
			fmt.Fprintln(a.Stdout, note)
		}
		return r.Gate(ctx)
	}
	state, err := prepareGatePass(ctx, r.Repo, r.Config, r, base, main.Root)
	if err != nil {
		if !errors.Is(err, errGatePassIneligible) {
			a.passNotUsed(err)
		}
		return run()
	}
	mainDir := state.dir
	state.dir = filepath.Join(mainDir, "install")
	mainHead, err := mainGateHead(main)
	if err != nil {
		a.passNotUsed(err)
	}
	if mainHead == head {
		covered, err := raiseGateCovers(ctx, r, base, raised)
		if err != nil {
			a.passNotUsed(err)
		}
		if covered {
			a.writeRaiseGateHit(main, raised)
			a.keepGatePass(ctx, r.Repo, r.Config, r, base, state, raised.findings, false)
			return nil
		}
		if !a.NoCache && !a.NoCacheEnv {
			p, ok, err := lookupGatePass(mainDir, state.key, state.tree, base, time.Now())
			if err != nil {
				a.passNotUsed(err)
			}
			if ok && p.provesInstall(false) {
				a.writeGatePassHit(main.Root, p, state.head)
				return nil
			}
		}
	}
	lk, err := lock.Acquire(ctx, filepath.Join(state.dir, state.key+".lock"), r.Config.Lock.Timeout, "graft gate pass", a.Stderr)
	if err != nil {
		a.passNotUsed(err)
		return run()
	}
	defer lk.Release()
	return a.runWithGatePass(ctx, r.Repo, r.Config, r, base, state, func() error {
		err := run()
		if err == nil {
			return nil
		}
		// The next install must not take the main tree's older pass instead.
		if removeErr := removeGatePass(mainDir, state.key); removeErr != nil {
			a.passNotUsed(removeErr)
		}
		return err
	})
}

// mainGateHead is the commit of the main tree when a gate that tree passed may
// stand for a clone of the commit, "" under a config that is not the commit's.
// Another edit is a later one: a pass is kept only of a clean tree and says
// whether it had sources git ignores, and the raise is gated in a tree of its
// own.
func mainGateHead(main *gitx.Repo) (string, error) {
	edited, err := main.ChangedFilesIncludingSubmodules()
	if err != nil {
		return "", fmt.Errorf("listing changed files: %w", err)
	}
	if slices.Contains(edited, config.FileName) {
		return "", nil
	}
	return headCommit(main)
}

// raiseGateCovers reports whether the module raise of this run gated the
// commit, the base and the inputs r stands at.
func raiseGateCovers(ctx context.Context, r *tasks.Runner, base string, raised installRaiseGate) (bool, error) {
	if raised.head == "" {
		return false, nil
	}
	key, err := installGateKey(ctx, r, base)
	if err != nil {
		return false, fmt.Errorf("the module raise's gate: %w", err)
	}
	key.findings = raised.findings
	return key == raised, nil
}

func (a *App) writeRaiseGateHit(main *gitx.Repo, raised installRaiseGate) {
	fmt.Fprintf(a.Stderr, "graft: gate: passed in this install's module raise run on this tree %s, skipped\n", gitx.Short(raised.head))
	if a.stats != nil {
		a.stats.Write(stats.CacheHitRecord(time.Now(), main.Root, raised.head))
	}
}
