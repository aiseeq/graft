package installset

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aiseeq/graft/v2/internal/atomicfile"
	"github.com/aiseeq/graft/v2/internal/envs"
	"github.com/aiseeq/graft/v2/internal/execx"
	"github.com/gofrs/flock"
)

// hostTimeout bounds how long rsync to an install host may go without any
// transfer: the gate is held meanwhile, and every deploy on the machine
// waits for it.
const hostTimeout = 60 * time.Second

// hostConnect are the ssh options of every connection to an install host:
// no prompt and a bounded connect. rsync bounds its own transfer
// (--timeout); the ssh of the renames ends a connection that stops
// answering within about hostTimeout.
const hostConnect = "-o BatchMode=yes -o ConnectTimeout=10"

func hostSSHArgs(host, command string) []string {
	return append(strings.Fields(hostConnect+" -o ServerAliveInterval=15 -o ServerAliveCountMax=4"), host, command)
}

// rsyncRemoteShellFailed is rsync's exit code when its ssh fails: the host
// is down or the connection dropped, and another ssh to clean up would only
// keep the gate longer.
const rsyncRemoteShellFailed = 255

// The exit codes of the host script besides 0, finished.
const (
	// hostOvertaken: the set there is not this install's to finish: a
	// destination changed since, or none of its renames began and a part
	// differs; the copies and the journal there are gone.
	hostOvertaken = 3
	// hostBroken: the set there waits for a person (a destination that is
	// not a file, a rename that fails, copies someone removed after a part
	// was renamed, no flock with renames begun); a part may be new.
	hostBroken = 4
	// hostUntouched: nothing was renamed there, and the copies are gone.
	hostUntouched = 5
	// hostLocked: another install held the host's lock a minute; nothing
	// was done there, and like any other code it leaves the host pending
	// for the next run.
	hostLocked = 6
)

// hostScript runs on a host in the set's directory with "-- dir id mode",
// the pairs "name sum" of the set and, after "--stale", this machine's
// staging directories left there before. It takes the host's install lock,
// checks each copy against its sum, writes the journal of the host beside
// the staging directory (the key of each destination, as key does here,
// and the copy's device and inode), syncs it, renames by it and removes
// the staging directory, then the journal. It syncs only its own files and
// the directory ("sync -- paths"), never the whole machine. A sync whose
// usage names no FILE takes no paths (an old busybox one ignores them and
// syncs everything): it is not run, the renames stay safe from a killed
// process, only a power loss on the host may lose the journal. Run again
// it finishes by the journal as finishHere does here. Mode "overtaken" is a set someone
// else's here since: renames the host began are finished by their journal
// as ever, none is begun. It holds no single quote and no backslash: a
// login shell of any kind passes it to sh unchanged.
const hostScript = `set -u
shift
d=$1
id=$2
mode=$3
shift 3
want=
while [ $# -gt 0 ] && [ "$1" != --stale ]; do
  want="$want$2 $1
"
  shift 2
done
[ $# -gt 0 ] && shift
s=.graft-install-$id
j=$s.journal
cd -- "$d" || exit 5
drop() { rm -rf -- "$s" && rm -f -- "$j.tmp" "$j"; }
flushes=0
sync --help 2>&1 | grep -q FILE && flushes=1
flush() { [ $flushes = 0 ] || sync -- "$@" 2>/dev/null || :; }
if ! command -v flock >/dev/null 2>&1; then
  if [ -e "$j" ]; then
    echo "no flock on the host and the renames of $d/$j began: install flock there" >&2
    exit 4
  fi
  echo "no flock on the host: two installs into $d at once could mix the set" >&2
  drop
  exit 5
fi
if ! (: >>.graft-install.lock) 2>/dev/null; then
  echo "cannot open $d/.graft-install.lock: fix it there" >&2
  [ -e "$j" ] && exit 4
  drop
  exit 5
fi
exec 9>>.graft-install.lock
flock -w 60 9 || { echo "another install holds $d/.graft-install.lock" >&2; exit 6; }
fsum() { sha256sum < "$1" | cut -c1-64; }
key() {
  if [ -L "$1" ]; then
    echo "$(stat -c %d:%i -- "$1") link:$(readlink -- "$1" | sha256sum | cut -c1-64)"
  elif [ -f "$1" ]; then
    echo "$(stat -c %d:%i -- "$1") $(fsum "$1")"
  elif [ -e "$1" ]; then
    echo "other -"
  else
    echo "none -"
  fi
}
if [ ! -e "$j" ]; then
  if [ "$mode" = overtaken ]; then
    drop || exit 4
    echo "the set was overtaken where the install ran, its renames here not begun" >&2
    exit 3
  fi
  if [ ! -d "$s" ]; then
    rm -f -- "$j.tmp"
    all=1
    none=1
    while read -r w name; do
      [ -n "$name" ] || continue
      if [ -f "$name" ] && [ ! -L "$name" ] && [ "$(fsum "$name")" = "$w" ]; then none=0; else all=0; fi
    done <<EOF
$want
EOF
    [ $all = 1 ] && exit 0
    [ $none = 1 ] && { echo "no copy of the set is here" >&2; exit 5; }
    echo "a part of the set differs and no rename of this install began here: the set belongs to someone else" >&2
    exit 3
  fi
  (: > "$j.tmp") 2>/dev/null || { drop; exit 5; }
  while read -r w name; do
    [ -n "$name" ] || continue
    if [ "$(key "$name")" = "other -" ]; then
      echo "$d/$name is not a file: move it away and install again" >&2
      drop
      exit 5
    fi
    if [ ! -f "$s/$name" ] || [ "$(fsum "$s/$name")" != "$w" ]; then
      echo "the copy of $name is missing or differs from the set" >&2
      drop
      exit 5
    fi
    echo "$(stat -c %d:%i -- "$s/$name") $w $(key "$name") $name" >> "$j.tmp" || { drop; exit 5; }
    flush "$s/$name"
  done <<EOF
$want
EOF
  flush "$j.tmp" "$s"
  mv -f -- "$j.tmp" "$j" || { drop; exit 5; }
  flush .
fi
done_=0
changed=
broken=
gone=
while read -r staged w oldid oldsum name; do
  k=$(key "$name")
  if [ "${k%% *}" = "$staged" ] && [ "${k#* }" = "$w" ]; then
    done_=$((done_ + 1))
  elif [ "$k" = "other -" ]; then
    broken="$broken $d/$name is not a file;"
  elif [ "$k" = "$oldid $oldsum" ] || [ "$k" = "none -" ]; then
    if [ ! -f "$s/$name" ] || [ "$(stat -c %d:%i -- "$s/$name")" != "$staged" ]; then
      gone="$gone $name"
    fi
  else
    changed="$changed $name"
  fi
done < "$j"
if [ -n "$changed" ]; then
  echo "changed since:$changed" >&2
  drop || exit 4
  exit 3
fi
if [ -n "$broken" ]; then
  echo "the set waits for a person:$broken move it away, and the next install or deploy finishes the set" >&2
  exit 4
fi
if [ -n "$gone" ]; then
  if [ $done_ = 0 ]; then
    echo "the copies of$gone are gone, nothing renamed" >&2
    drop || exit 4
    exit 5
  fi
  echo "the copies of$gone in $d/$s are gone after a part of the set was renamed: install the set again" >&2
  exit 4
fi
while read -r staged w oldid oldsum name; do
  if [ -f "$s/$name" ] && [ "$(stat -c %d:%i -- "$s/$name")" = "$staged" ]; then
    mv -f -- "$s/$name" "$name" || { echo "renaming $d/$name failed: fix it there, and the next install or deploy finishes the set" >&2; exit 4; }
  fi
done < "$j"
flush .
drop || exit 4
for x; do
  case "$x" in .graft-install-*) [ -e "$x.journal" ] || rm -rf -- "$x" "$x.journal.tmp" ;; esac
done
exit 0
`

func hostCommand(j *journal, stale []string) string {
	mode := "finish"
	if j.Overtaken {
		mode = "overtaken"
	}
	words := []string{"sh", "-c", hostScript, "graft-install", "--", j.Dir, j.ID, mode}
	for _, f := range j.Files {
		words = append(words, filepath.Base(f.Dest), f.New)
	}
	words = append(words, "--stale")
	words = append(words, stale...)
	return envs.QuoteArgs(words)
}

// finishHost takes a host of the journal as far as it goes: the copy into
// its staging directory, then the renames there. A host left as it was is
// done with (State ""); one that may hold a part of the set stays in
// stateRenaming with its reason. The error is the journal's own.
func (j *journal) finishHost(ctx context.Context, dir string, h *hostEntry, o Options, live bool) error {
	if h.State == stateCopying {
		if j.Overtaken {
			// The files here are not the set any more: nothing to copy.
			h.State, h.Reason = "", ""
			return errors.Join(j.save(), addStale(dir, h.Name, j.Dir, j.staging()))
		}
		if reason := j.copyTo(ctx, dir, h.Name); reason != "" {
			fmt.Fprintf(o.Stderr, "graft: warning: install to %s: %s; not there: %s\n", h.Name, reason, strings.Join(j.names(), ", "))
			h.State, h.Reason = "", ""
			return j.save()
		}
		o.point("copied " + h.Name)
		h.State = stateRenaming
		if err := j.save(); err != nil {
			return err
		}
		o.point("renaming " + h.Name)
	}
	stale, err := staleFor(dir, h.Name, j.Dir)
	if err != nil {
		return err
	}
	out, err := runHostCommand(ctx, "ssh", hostSSHArgs(h.Name, hostCommand(j, stale)))
	o.point("ran " + h.Name)
	reason := commandReason(out, err)
	code := 0
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		code = exit.ExitCode()
	case err != nil:
		// Not run, or killed by a signal: nothing says how far it went.
		code = -1
	}
	switch code {
	case 0:
		if err := dropStale(dir, h.Name, j.Dir, stale); err != nil {
			return err
		}
		for _, f := range j.Files {
			if err := o.record(h.Name, f.Dest, f.New); err != nil {
				return err
			}
			if live {
				fmt.Fprintf(o.Stderr, "graft: install: %s %s -> %s:%s\n", f.Name, f.Revision, h.Name, f.Dest)
			} else {
				fmt.Fprintf(o.Stderr, "graft: install: finished %s -> %s:%s\n", f.Name, h.Name, f.Dest)
			}
		}
		h.State, h.Reason = "", ""
	case hostOvertaken:
		fmt.Fprintf(o.Stderr, "graft: install to %s: the set there was overtaken (%s); left as is\n", h.Name, reason)
		h.State, h.Reason = "", ""
	case hostUntouched:
		fmt.Fprintf(o.Stderr, "graft: warning: install to %s: %s; not there: %s\n", h.Name, reason, strings.Join(j.names(), ", "))
		h.State, h.Reason = "", ""
	case hostBroken, hostLocked:
		// The set there waits for a person, or for another install's
		// lock: kept like a host that stopped answering, for a later run.
		fallthrough
	default:
		h.Reason = reason
		fmt.Fprintf(o.Stderr, "graft: warning: install to %s: %s; %s may hold part of the set %s: the next install or deploy here finishes it\n", h.Name, reason, h.Name, strings.Join(j.names(), ", "))
	}
	return j.save()
}

// copyTo copies the set from here into the host's staging directory and
// says why it failed, "" when it did not. The files here are checked
// against the journal first: rsync sends what the destinations hold now.
func (j *journal) copyTo(ctx context.Context, dir, host string) string {
	for _, f := range j.Files {
		if d, err := decide(f); err != nil {
			return "the files here are not the set: " + err.Error()
		} else if d != isDone {
			return "the files here are not the set: " + f.Dest + " changed since"
		}
	}
	stage := filepath.Join(j.Dir, j.staging())
	// --copy-dest=.. takes the files the host holds in the set's directory
	// as the basis: an unchanged file is copied there, not sent, and a
	// changed one goes as a delta. --checksum tells unchanged by content:
	// a rebuilt file of the same size and second is not the old one. The
	// copy is a new file; the script checks it against the set's sum
	// before its journal.
	args := []string{"--archive", "--mkpath", "--copy-dest=..", "--checksum", "--timeout=" + strconv.Itoa(int(hostTimeout/time.Second)), "-e", "ssh " + hostConnect}
	for _, f := range j.Files {
		args = append(args, f.Dest)
	}
	args = append(args, host+":"+stage+"/")
	out, err := runHostCommand(ctx, "rsync", args)
	if err == nil {
		return ""
	}
	reason := "rsync: " + commandReason(out, err)
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) && exit.ExitCode() == rsyncRemoteShellFailed {
		if e := addStale(dir, host, j.Dir, j.staging()); e != nil {
			reason += "; " + e.Error()
		}
		return reason
	}
	if out, err := runHostCommand(ctx, "ssh", hostSSHArgs(host, "rm -rf -- "+envs.Quote(stage))); err != nil {
		reason += "; removing " + stage + ": " + commandReason(out, err)
		if e := addStale(dir, host, j.Dir, j.staging()); e != nil {
			reason += "; " + e.Error()
		}
	}
	return reason
}

// commandReason is every line a failed command printed: rsync's last line
// is its own summary ("unexplained error"), ssh's reason comes before it.
func commandReason(out []byte, err error) string {
	if err == nil {
		return ""
	}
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

// staleName is the file of the staging directories this machine left on
// its hosts: the next renames on that host into that directory remove them.
const staleName = "host-stale.json"

type staleDirs map[string]map[string][]string

func readStale(dir string) (staleDirs, error) {
	data, err := os.ReadFile(filepath.Join(dir, staleName))
	if errors.Is(err, os.ErrNotExist) {
		return staleDirs{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", staleName, err)
	}
	stale := staleDirs{}
	if err := json.Unmarshal(data, &stale); err != nil {
		return nil, fmt.Errorf("decoding %s: %w", staleName, err)
	}
	return stale, nil
}

func writeStale(dir string, stale staleDirs) error {
	data, err := json.MarshalIndent(stale, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding %s: %w", staleName, err)
	}
	return atomicfile.Write(filepath.Join(dir, staleName), append(data, '\n'), 0o644)
}

func addStale(dir, host, setDir, name string) error {
	stale, err := readStale(dir)
	if err != nil {
		return err
	}
	if stale[host] == nil {
		stale[host] = map[string][]string{}
	}
	if slices.Contains(stale[host][setDir], name) {
		return nil
	}
	stale[host][setDir] = append(stale[host][setDir], name)
	return writeStale(dir, stale)
}

func staleFor(dir, host, setDir string) ([]string, error) {
	stale, err := readStale(dir)
	if err != nil {
		return nil, err
	}
	return stale[host][setDir], nil
}

func dropStale(dir, host, setDir string, removed []string) error {
	if len(removed) == 0 {
		return nil
	}
	stale, err := readStale(dir)
	if err != nil {
		return err
	}
	stale[host][setDir] = slices.DeleteFunc(stale[host][setDir], func(name string) bool { return slices.Contains(removed, name) })
	if len(stale[host][setDir]) == 0 {
		delete(stale[host], setDir)
	}
	if len(stale[host]) == 0 {
		delete(stale, host)
	}
	return writeStale(dir, stale)
}

// HostPending names the journals in dir that left host half way: the files
// and why.
func HostPending(dir, host string) ([]Pending, error) {
	journals, err := readJournals(dir)
	if err != nil {
		return nil, err
	}
	var pending []Pending
	for _, j := range journals {
		for _, h := range j.Hosts {
			if h.Name == host && h.State != "" {
				pending = append(pending, Pending{Host: h.Name, Reason: h.Reason, Files: j.names()})
			}
		}
	}
	return pending, nil
}

// HostCopiesPath is hosts.json: what install copied to each host, by path,
// with its SHA-256.
func HostCopiesPath() (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locating the user cache: %w", err)
	}
	return filepath.Join(cache, "graft", "hosts.json"), nil
}

// RecordHostCopy notes in the registry of host copies (HostCopiesPath) that
// host holds the file of sum at path.
func RecordHostCopy(host, path, sum string) error {
	file, err := HostCopiesPath()
	if err != nil {
		return fmt.Errorf("locating host copy registry: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return fmt.Errorf("creating host copy registry: %w", err)
	}
	fl := flock.New(file + ".lock")
	if err := fl.Lock(); err != nil {
		return fmt.Errorf("locking host copy registry: %w", err)
	}
	defer fl.Unlock()
	copies := map[string]map[string]string{}
	data, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reading host copy registry: %w", err)
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &copies); err != nil {
			return fmt.Errorf("decoding host copy registry: %w", err)
		}
	}
	if copies == nil {
		copies = map[string]map[string]string{}
	}
	if copies[host] == nil {
		copies[host] = map[string]string{}
	}
	copies[host][path] = sum
	data, err = json.MarshalIndent(copies, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding host copy registry: %w", err)
	}
	if err := atomicfile.Write(file, append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("writing host copy registry: %w", err)
	}
	return nil
}
