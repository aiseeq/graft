package tasks

import (
	"context"
	"crypto/rand"
	"errors"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/graft/v2/internal/envs"
	"github.com/aiseeq/graft/v2/internal/execx"
)

// installHostTimeout bounds how long rsync to an install host may go
// without any transfer: install holds the gate meanwhile, and every deploy
// on the machine waits for it.
const installHostTimeout = 60 * time.Second

// installHostConnect are the ssh options of every connection to an install
// host: no prompt and a bounded connect. rsync bounds its own transfer
// (--timeout); the ssh that renames ends a connection that stops answering
// within about installHostTimeout.
const installHostConnect = "-o BatchMode=yes -o ConnectTimeout=10"

func hostSSHArgs(host, command string) []string {
	return append(strings.Fields(installHostConnect+" -o ServerAliveInterval=15 -o ServerAliveCountMax=4"), host, command)
}

// rsyncRemoteShellFailed is rsync's exit code when its ssh fails: the host
// is down or the connection dropped, and another ssh to clean up would only
// keep the gate longer.
const rsyncRemoteShellFailed = 255

// copyInstallToHost puts every candidate in place on host together, in two
// steps. One rsync copies them into a new directory beside the
// destinations; only if it exits 0 one ssh renames them into place, one
// after another, and removes the directory. rsync renames into place
// whatever it got even when it fails (a source gone, a full disk there,
// exit 23), so it never writes the destinations itself: a copy that fails in
// any way leaves the host's files all old, never some new beside some old.
// The renames fail together only as the renames here do (writeInstalls).
// The candidates of an install step share their directory.
func copyInstallToHost(ctx context.Context, host string, candidates []installCandidate, record func(installCandidate) error) (missed []string, reason string, err error) {
	if len(candidates) == 0 {
		return nil, "", nil
	}
	dir := filepath.Dir(candidates[0].destination)
	staging := ".graft-install-" + strings.ToLower(rand.Text())
	stage := filepath.Join(dir, staging)
	args := []string{"--archive", "--mkpath", "--timeout=" + strconv.Itoa(int(installHostTimeout/time.Second)), "-e", "ssh " + installHostConnect}
	for _, candidate := range candidates {
		args = append(args, candidate.source)
	}
	args = append(args, host+":"+stage+"/")
	if out, err := runHostCommand(ctx, "rsync", args); err != nil {
		reason := "rsync: " + commandReason(out, err)
		if exit := (*exec.ExitError)(nil); !errors.As(err, &exit) || exit.ExitCode() != rsyncRemoteShellFailed {
			if out, err := runHostCommand(ctx, "ssh", hostSSHArgs(host, "rm -rf -- "+envs.Quote(stage))); err != nil {
				reason += "; removing " + stage + ": " + commandReason(out, err)
			}
		}
		return installCandidateNames(candidates), reason, nil
	}
	script := []string{"cd -- " + envs.Quote(dir)}
	for _, candidate := range candidates {
		// rsync names the copy by its source, install the destination.
		script = append(script, "mv -f -- "+envs.Quote(staging+"/"+filepath.Base(candidate.source))+" "+envs.Quote(filepath.Base(candidate.destination)))
	}
	script = append(script, "rmdir -- "+envs.Quote(staging))
	if out, err := runHostCommand(ctx, "ssh", hostSSHArgs(host, strings.Join(script, " && "))); err != nil {
		return installCandidateNames(candidates), "ssh: renaming the copies into place: " + commandReason(out, err), nil
	}
	for _, candidate := range candidates {
		if err := record(candidate); err != nil {
			return nil, "", err
		}
	}
	return nil, "", nil
}

// commandReason is every line a failed command printed: rsync's last line
// is its own summary ("unexplained error"), ssh's reason comes before it.
func commandReason(out []byte, err error) string {
	var lines []string
	for line := range strings.SplitSeq(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return err.Error()
	}
	return strings.Join(lines, "; ")
}

// runHostCommand runs rsync or ssh to an install host. It dies with graft
// (Pdeathsig): a killed install leaves no copy going on under deploys that
// no longer wait for it. Pdeathsig follows the thread that started it, so
// the thread stays this goroutine's until it ends.
func runHostCommand(ctx context.Context, name string, args []string) ([]byte, error) {
	cmd, err := execx.CommandContext(ctx, execx.ShortGrace, name, args...)
	if err != nil {
		return []byte(err.Error()), err
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	return cmd.CombinedOutput()
}
