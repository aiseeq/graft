package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/taskcache"
)

// deployDepsPassAge is how long the pass of a deploy's deps stands. The key
// holds what the deps read from the tree, but not what they read outside it:
// a test database, a module proxy, a service, the target itself. A refused
// confirmation is answered within hours, the next day at the latest; by
// then such state may have moved, and the deps run again.
const deployDepsPassAge = 24 * time.Hour

// deployDepsPass is what the deps of a deploy passed on: this work tree at
// this commit, for this target. A deploy whose confirmation was refused keeps
// it, so the next deploy of the same commit and tree asks at once instead of
// running the deps again.
type deployDepsPass struct {
	dir, key string
}

// deployDepsKey identifies what the deps of r run on: the project and the
// target, the deps, the commit and every file git would commit, the last
// move of HEAD (a checkout away and back leaves the tree as it was but not
// the ignored files the deps built), the .env file and the graft that ran
// them. Without a HEAD reflog the moves cannot be told, and nothing is kept.
func deployDepsKey(r *deployRun) (string, error) {
	head, err := r.repo.Git("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", err
	}
	tree, err := r.repo.WorkTreeID()
	if err != nil {
		return "", err
	}
	moved, err := r.repo.Git("log", "-g", "-1", "--date=raw", "--format=%H %gD %gs", "HEAD")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(moved) == "" {
		return "", errors.New("HEAD has no reflog to tell a checkout away and back")
	}
	dotenv := "none"
	if r.cfg.DotEnv != "" {
		data, err := os.ReadFile(filepath.Join(r.repo.Root, r.cfg.DotEnv))
		switch {
		case errors.Is(err, os.ErrNotExist):
			dotenv = "absent"
		case err != nil:
			return "", err
		default:
			dotenv = hashGatePart(string(data))
		}
	}
	return hashGatePart("deploy deps", r.repo.Root, r.name, strings.Join(r.target.Deps, "\x00"),
		strings.TrimSpace(head), tree, strings.TrimSpace(moved), dotenv, r.tasks.GraftVersion), nil
}

// depsPass reads the key before the deps; an error leaves the deps to run
// and keeps nothing.
func (a *App) depsPass(r *deployRun) *deployDepsPass {
	key, err := deployDepsKey(r)
	var dir string
	if err == nil {
		dir, err = taskcache.Dir()
	}
	if err != nil {
		a.warn("deploy %s: the pass of its deps is not looked up or kept: %s", r.name, strings.Join(strings.Fields(err.Error()), " "))
		return nil
	}
	return &deployDepsPass{dir: dir, key: key}
}

// passed finds a pass of the same key younger than deployDepsPassAge.
func (p *deployDepsPass) passed(r *deployRun) (time.Time, bool) {
	if p == nil || r.tasks.NoCache {
		return time.Time{}, false
	}
	e, ok, err := taskcache.Lookup(p.dir, p.key)
	if err != nil {
		r.a.warn("deploy %s: reading the pass of its deps: %s", r.name, strings.Join(strings.Fields(err.Error()), " "))
		return time.Time{}, false
	}
	if !ok || e.Project != r.repo.Root || e.Task != "deploy "+r.name || time.Since(e.Time) > deployDepsPassAge {
		return time.Time{}, false
	}
	return e.Time, true
}

// keep stores the pass, unless what the key covers changed while the deps
// ran: they passed on something else.
func (p *deployDepsPass) keep(r *deployRun) {
	if p == nil {
		return
	}
	after, err := deployDepsKey(r)
	if err == nil && after != p.key {
		r.a.printf("deploy %s: its deps passed, but the tree or HEAD changed while they ran: the pass is not kept", r.name)
		return
	}
	if err == nil {
		err = taskcache.Store(p.dir, p.key, taskcache.Entry{Project: r.repo.Root, Task: "deploy " + r.name, Time: time.Now()})
	}
	if err != nil {
		r.a.warn("deploy %s: its deps passed, but the pass is not kept: %s", r.name, strings.Join(strings.Fields(err.Error()), " "))
	}
}

// skipMessage names the deps a kept pass skips.
func skipMessage(r *deployRun, at time.Time) string {
	return fmt.Sprintf("deploy %s: %s passed on this commit and tree %s, not run again (--no-cache runs them)",
		r.name, strings.Join(r.target.Deps, ", "), at.Local().Format("2006-01-02 15:04"))
}
