package services

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/pause"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/execx"
	"github.com/aiseeq/graft/v2/internal/progress"
)

// systemctl runs systemctl --user and returns its output.
func systemctl(ctx context.Context, args ...string) (string, error) {
	cmd, err := execx.CommandContext(ctx, execx.ShortGrace, "systemctl", append([]string{"--user"}, args...)...)
	if err != nil {
		return "", err
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("systemctl --user %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// unitState returns the main pid of a unit (0 when it does not run) and its
// ActiveState: active, inactive, failed, activating, ...
func unitState(ctx context.Context, unit string) (int, string, error) {
	out, err := systemctl(ctx, "show", "--property=MainPID,ActiveState", unit)
	if err != nil {
		return 0, "", err
	}
	var pid int
	var state string
	for line := range strings.SplitSeq(out, "\n") {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch key {
		case "MainPID":
			if pid, err = strconv.Atoi(value); err != nil {
				return 0, "", fmt.Errorf("systemctl show %s: MainPID %q: %w", unit, value, err)
			}
		case "ActiveState":
			state = value
		}
	}
	if state == "" {
		return 0, "", fmt.Errorf("systemctl show %s: no ActiveState in %q", unit, out)
	}
	return pid, state, nil
}

// startReport is how often a service that is starting still is reported.
var startReport = 30 * time.Second

var errServiceExitedBeforeReady = errors.New("service exited before readiness")

type serviceExitedBeforeReadyError struct{ message string }

func (e serviceExitedBeforeReadyError) Error() string { return e.message }
func (e serviceExitedBeforeReadyError) Unwrap() error { return errServiceExitedBeforeReady }

// startUnit starts a service unless it runs; build says whether its build
// task has yet to run.
func (m *Manager) startUnit(ctx context.Context, name string, s *config.Service, build bool) error {
	pid, state, err := unitState(ctx, s.SystemdUnit)
	if err != nil {
		return err
	}
	if state == "active" {
		m.logf("graft: %s is already running (%s, pid %d)\n", name, s.SystemdUnit, pid)
		return nil
	}
	addr, err := m.prepareStart(ctx, name, s, build)
	if err != nil {
		return err
	}
	if err := m.reloadIfChanged(ctx, s.SystemdUnit); err != nil {
		return err
	}
	if _, err := systemctl(ctx, "start", s.SystemdUnit); err != nil {
		return fmt.Errorf("%s: %w (see graft logs %s)", name, err, name)
	}
	startedAt := time.Now()
	nextReport := startedAt.Add(startReport)
	lastErr := fmt.Errorf("%s is not ready", s.SystemdUnit)
	for {
		ready, stateErr := checkUnitReadiness(ctx, name, s.SystemdUnit, addr)
		if stateErr != nil {
			if errors.Is(stateErr, errServiceExitedBeforeReady) {
				return stateErr
			}
			lastErr = stateErr
		} else if ready {
			break
		} else if addr != "" {
			lastErr = fmt.Errorf("not listening on %s", addr)
		}
		if !time.Now().Before(nextReport) {
			progress.Printf(m.Log, "graft: waiting for service readiness (%s): waited %s; last check: %v\n", s.SystemdUnit, time.Since(startedAt).Round(100*time.Millisecond), lastErr)
			nextReport = time.Now().Add(startReport)
		}
		if pause.For(ctx, 100*time.Millisecond) != nil {
			return ctx.Err()
		}
	}
	m.logf("graft: started %s (%s)\n", name, s.SystemdUnit)
	return nil
}

func checkUnitReadiness(ctx context.Context, name, unit, addr string) (bool, error) {
	_, state, err := unitState(ctx, unit)
	if err != nil {
		return false, err
	}
	if state == "failed" || state == "inactive" {
		return false, serviceExitedBeforeReadyError{message: fmt.Sprintf("%s: %s %s (see graft logs %s)", name, unit, state, name)}
	}
	if state != "active" {
		return false, nil
	}
	if addr == "" {
		return true, nil
	}
	return listening(addr)
}

func (m *Manager) stopUnit(ctx context.Context, name string, s *config.Service) error {
	_, state, err := unitState(ctx, s.SystemdUnit)
	if err != nil {
		return err
	}
	if state == "inactive" || state == "failed" {
		m.logf("graft: %s is not running (%s is %s)\n", name, s.SystemdUnit, state)
		return nil
	}
	if _, err := systemctl(ctx, "stop", s.SystemdUnit); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return m.stopped(ctx, name, s)
}

// reloadIfChanged runs daemon-reload when the unit file changed since
// systemd read it: starting it otherwise runs the old definition.
func (m *Manager) reloadIfChanged(ctx context.Context, unit string) error {
	out, err := systemctl(ctx, "show", "--property=NeedDaemonReload", unit)
	if err != nil {
		return err
	}
	switch strings.TrimSpace(out) {
	case "NeedDaemonReload=no":
		return nil
	case "NeedDaemonReload=yes":
		m.logf("graft: %s changed on disk, systemctl --user daemon-reload\n", unit)
		_, err := systemctl(ctx, "daemon-reload")
		return err
	default:
		return fmt.Errorf("systemctl show %s: unexpected %q", unit, strings.TrimSpace(out))
	}
}
