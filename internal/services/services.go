// Package services starts and stops the project's long-running local
// processes: units of systemd --user.
package services

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/dotenv"
	"github.com/aiseeq/graft/v2/internal/execx"
	"github.com/aiseeq/graft/v2/internal/proc"
	"github.com/aiseeq/graft/v2/internal/tasks"
)

// Manager runs the services of one project.
type Manager struct {
	Root   string
	Config *config.Config
	// Runner builds services and holds their locks.
	Runner *tasks.Runner
	Log    io.Writer
	lookup *dotenv.Lookup
}

// logf writes one line of the manager's log.
func (m *Manager) logf(format string, args ...any) {
	fmt.Fprintf(m.Log, format, args...)
}

// New prepares a manager.
func New(root string, cfg *config.Config, runner *tasks.Runner, log io.Writer) *Manager {
	return &Manager{Root: root, Config: cfg, Runner: runner, Log: log, lookup: dotenv.NewLookup(filepath.Join(root, cfg.DotEnv))}
}

// Names resolves the services a command acts on: the one named, or all.
func (m *Manager) Names(name string) ([]string, error) {
	if len(m.Config.Services) == 0 {
		return nil, errors.New("no services in .graft.yaml")
	}
	if name == "" {
		return slices.Sorted(maps.Keys(m.Config.Services)), nil
	}
	if _, ok := m.Config.Services[name]; !ok {
		return nil, fmt.Errorf("unknown service %q", name)
	}
	return []string{name}, nil
}

// State is what is known about a service.
type State struct {
	Name string
	// PID is the running process, 0 when the service is stopped.
	PID  int
	Addr string
	// Listening is whether Addr accepts connections.
	Listening bool
	// Log is the journalctl command of the unit.
	Log string
}

// State reports the state of a service.
func (m *Manager) State(ctx context.Context, name string) (State, error) {
	s := m.Config.Services[name]
	st := State{Name: name, Log: "journalctl --user -u " + s.SystemdUnit}
	var err error
	if st.PID, _, err = unitState(ctx, s.SystemdUnit); err != nil {
		return st, err
	}
	if s.Addr != "" {
		addr, err := m.addr(s)
		if err != nil {
			return st, err
		}
		st.Addr = addr
		if st.Listening, err = listening(addr); err != nil {
			return st, err
		}
	}
	return st, nil
}

// Start starts a service unless it runs, and waits until it is ready: its
// unit is active and its address, if it has one, accepts connections.
func (m *Manager) Start(ctx context.Context, name string) error {
	return m.locked(ctx, name, func() error { return m.startUnit(ctx, name, m.Config.Services[name], true) })
}

// Stop stops a service and waits for its address to be released.
func (m *Manager) Stop(ctx context.Context, name string) error {
	return m.locked(ctx, name, func() error { return m.stopUnit(ctx, name, m.Config.Services[name]) })
}

// Restart stops a service if it runs and starts it. One that runs is built
// first: a build that is refused, waits or fails leaves it up.
func (m *Manager) Restart(ctx context.Context, name string) error {
	return m.locked(ctx, name, func() error {
		s := m.Config.Services[name]
		running, err := m.IsRunning(ctx, name)
		if err != nil {
			return err
		}
		if running {
			if err := m.build(ctx, name, s); err != nil {
				return fmt.Errorf("%w\n%s still runs on its previous build. If the build has to write over the file that runs, use graft stop %s, then graft start %s", err, name, name, name)
			}
		}
		if err := m.stopUnit(ctx, name, s); err != nil {
			return err
		}
		return m.startUnit(ctx, name, s, !running)
	})
}

// locked holds the service's own lock, so two sessions never start it twice.
func (m *Manager) locked(ctx context.Context, name string, fn func() error) error {
	release, err := m.Runner.Hold(ctx, "service "+name, &config.TaskLock{Name: "service-" + name, Mode: "write"})
	if err != nil {
		return err
	}
	return errors.Join(fn(), release())
}

// IsRunning reports the state that startUnit uses to decide whether a build
// is needed.
func (m *Manager) IsRunning(ctx context.Context, name string) (bool, error) {
	_, state, err := unitState(ctx, m.Config.Services[name].SystemdUnit)
	return state == "active", err
}

// prepareStart refuses an address something else listens on and, with build,
// runs the build task; it returns the address to wait for, empty without one.
func (m *Manager) prepareStart(ctx context.Context, name string, s *config.Service, build bool) (string, error) {
	var addr string
	if s.Addr != "" {
		var err error
		if addr, err = m.addr(s); err != nil {
			return "", err
		}
		busy, err := listening(addr)
		if err != nil {
			return "", err
		}
		if busy {
			return "", fmt.Errorf("%s: %s is already in use by a process graft did not start", name, addr)
		}
	}
	if build {
		if err := m.build(ctx, name, s); err != nil {
			return "", err
		}
	}
	return addr, nil
}

// build runs the service's build task, if it has one.
func (m *Manager) build(ctx context.Context, name string, s *config.Service) error {
	if s.Build == "" {
		return nil
	}
	if err := m.Runner.Run(ctx, s.Build, nil); err != nil {
		return fmt.Errorf("%s: build: %w", name, err)
	}
	return nil
}

// addrRelease is how long the address of a stopped service gets to be free.
const addrRelease = 10 * time.Second

// stopped waits for the service's address to be released and reports.
func (m *Manager) stopped(ctx context.Context, name string, s *config.Service) error {
	if s.Addr != "" {
		addr, err := m.addr(s)
		if err != nil {
			return err
		}
		released, err := waitReleased(ctx, addr)
		if err != nil {
			return err
		}
		if !released {
			return fmt.Errorf("%s stopped, but %s is still in use (a child it left behind?)", name, addr)
		}
	}
	m.logf("graft: stopped %s\n", name)
	return nil
}

// Logs prints the last lines of a service's journal; with follow it goes on
// printing what is appended until ctx ends (Ctrl-C).
func (m *Manager) Logs(ctx context.Context, name string, lines int, follow bool, w io.Writer) error {
	unit := m.Config.Services[name].SystemdUnit
	args := []string{"--user", "-u", unit, "-n", strconv.Itoa(lines), "--no-pager"}
	if follow {
		args = append(args, "-f")
	}
	cmd, err := execx.CommandContext(ctx, execx.ShortGrace, "journalctl", args...)
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Run(); err != nil && ctx.Err() == nil {
		return fmt.Errorf("journalctl --user -u %s: %w", unit, err)
	}
	return nil
}

func (m *Manager) addr(s *config.Service) (string, error) {
	addr, err := dotenv.Expand(s.Addr, m.lookup)
	if err != nil {
		return "", fmt.Errorf("addr: %w", err)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("addr %q: %w", addr, err)
	}
	if host == "" {
		host = "localhost"
	}
	return net.JoinHostPort(host, port), nil
}

// listening reports whether addr accepts connections. Only a refused
// connection means no: a timeout or a name that does not resolve is an
// error, not a free port.
func listening(addr string) (bool, error) {
	c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
	if proc.ConnRefused(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("probing %s: %w", addr, err)
	}
	return true, c.Close()
}

// waitReleased waits up to addrRelease until nothing listens on addr.
func waitReleased(ctx context.Context, addr string) (bool, error) {
	deadline := time.Now().Add(addrRelease)
	for {
		up, err := listening(addr)
		if err != nil {
			return false, err
		}
		if !up {
			return true, nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false, nil
		}
		timer := time.NewTimer(min(remaining, 100*time.Millisecond))
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, ctx.Err()
		case <-timer.C:
		}
	}
}
