package deploystate

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	akitproc "github.com/aiseeq/akit/proc"
	"github.com/aiseeq/graft/v2/internal/installset"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/gofrs/flock"
)

// The replacement tests run an install or a deploy entering its slot in a
// child process (this test binary again) and kill it with SIGKILL at a
// named point of the replacement; a deploy entering its slot then must find
// each set whole, old or new, here and on the host.

const (
	childMode  = "DEPLOYSTATE_REPLACE_CHILD"
	childDir   = "DEPLOYSTATE_REPLACE_DIR"
	childSet   = "DEPLOYSTATE_REPLACE_SET"
	childStop  = "DEPLOYSTATE_REPLACE_STOP"
	childHosts = "DEPLOYSTATE_REPLACE_HOSTS"
	// hostRoots is where the stand-in rsync and ssh keep each host's files:
	// <roots>/<host><path>.
	hostRoots = "DEPLOYSTATE_REPLACE_ROOTS"
)

var setNames = []string{"a", "b"}

func noRecord(string, string, string) error { return nil }

// TestReplaceChild is the child: it installs the set's new version holding
// the gate as an install does, or enters a deploy's slot, and stops at its
// point: it says so on stdout and waits to be killed.
func TestReplaceChild(t *testing.T) {
	mode := os.Getenv(childMode)
	if mode == "" {
		return
	}
	dir, set, stop := os.Getenv(childDir), os.Getenv(childSet), os.Getenv(childStop)
	point := func(name string) {
		if name == stop {
			fmt.Printf("stopped %s\n", name)
			select {}
		}
	}
	ctx := context.Background()
	switch mode {
	case "install":
		gate, err := lock.AcquireFIFO(ctx, gatePath(dir), time.Minute, "test install", io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		var hosts []string
		if h := os.Getenv(childHosts); h != "" {
			hosts = strings.Split(h, ",")
		}
		err = installset.Install(ctx, dir, setChanges(set, "new"), installset.Options{Stderr: os.Stderr, Hosts: hosts, Point: point, Record: noRecord})
		fmt.Printf("ended %v\n", err)
		_ = gate.Release()
	case "enter":
		w := newTree().world(dir, id(1))
		f := newFinisher()
		f.point, f.record = point, noRecord
		release, err := hold(ctx, w, "/src/projectA", "test", w.self, time.Minute, os.Stderr, "graft: waiting for install to finish replacing", nil, f)
		if err == nil {
			err = release()
		}
		fmt.Printf("ended %v\n", err)
	}
}

func setChanges(set, version string) []installset.Change {
	var changes []installset.Change
	for _, name := range setNames {
		changes = append(changes, installset.Change{Name: name, Revision: version, Dest: filepath.Join(set, name), Data: []byte(version + " " + name + strings.Repeat("!", len(version))), Mode: 0o755})
	}
	return changes
}

// replaceFixture is a set "old" here and on host pc, stand-in rsync and
// ssh that take pc to a directory, and the cache of the deploys.
type replaceFixture struct {
	dir, set, roots, fake string
}

func newReplaceFixture(t *testing.T) *replaceFixture {
	t.Helper()
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	dir, err := CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f := &replaceFixture{dir: dir, set: filepath.Join(t.TempDir(), "bin"), roots: t.TempDir(), fake: t.TempDir()}
	for _, c := range setChanges(f.set, "old") {
		for _, path := range []string{c.Dest, f.onHost(c.Dest)} {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, c.Data, 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	// rsync copies the sources into the host's directory; ssh runs its
	// command here with the paths after "-- " moved under the host's root,
	// and with the host's own commands (a failing mv) first on PATH. A
	// "<host>.down" file makes the host not answer.
	writeExec(t, filepath.Join(f.fake, "rsync"), `#!/bin/sh
n=$#; i=0; skip=0; srcs=
for a; do
  i=$((i + 1))
  if [ $skip = 1 ]; then skip=0; continue; fi
  case "$a" in -e) skip=1; continue;; -*) continue;; esac
  if [ $i = $n ]; then dst=$a; else srcs="$srcs $a"; fi
done
host=${dst%%:*}
[ -e "$`+hostRoots+`/$host.down" ] && { echo "ssh: connect to host $host: No route to host" >&2; exit 255; }
dir="$`+hostRoots+`/$host${dst#*:}"
mkdir -p "$dir" || exit 1
for s in $srcs; do cp -p "$s" "$dir" || exit 1; done
`)
	writeExec(t, filepath.Join(f.fake, "ssh"), `#!/bin/sh
while [ $# -gt 0 ]; do case "$1" in -o) shift 2;; -*) shift;; *) break;; esac; done
host=$1; shift
root="$`+hostRoots+`/$host"
[ -e "$root.down" ] && { echo "ssh: connect to host $host: No route to host" >&2; exit 255; }
PATH="$root.bin:$PATH"
exec sh -c "$(printf '%s' "$*" | sed "s#-- '/#-- '$root/#g; s#-- /#-- $root/#g")"
`)
	t.Setenv(hostRoots, f.roots)
	t.Setenv("PATH", f.fake+string(os.PathListSeparator)+os.Getenv("PATH"))
	return f
}

func writeExec(t *testing.T, path, script string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func (f *replaceFixture) onHost(path string) string { return filepath.Join(f.roots, "pc", path) }

// child runs the child in mode, stopping at stop, and returns once it
// stopped there; it fails the test if the child ended first.
func (f *replaceFixture) child(t *testing.T, mode, stop string, hosts ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestReplaceChild$", "-test.count=1")
	cmd.Env = append(os.Environ(), childMode+"="+mode, childDir+"="+f.dir, childSet+"="+f.set, childStop+"="+stop, childHosts+"="+strings.Join(hosts, ","))
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = akitproc.StopCmd(cmd, 0, syscall.SIGKILL) })
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "stopped "+stop {
			return cmd
		}
		if strings.HasPrefix(line, "ended ") {
			t.Fatalf("the %s child ended before %q: %s\n%s", mode, stop, line, stderr.String())
		}
	}
	t.Fatalf("the %s child ended before %q:\n%s", mode, stop, stderr.String())
	return nil
}

// kill kills the child at its point, as SIGKILL does: no deferred work.
func kill(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if _, err := akitproc.StopCmd(cmd, 0, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
}

// enter is a deploy entering its slot here, which finishes what an install
// left; it returns what the deploy said and its error.
func (f *replaceFixture) enter(t *testing.T) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), hang)
	defer cancel()
	out := &strings.Builder{}
	fin := newFinisher()
	fin.record = noRecord
	w := newTree().world(f.dir, id(1))
	release, err := hold(ctx, w, "/src/projectA", "test", w.self, time.Minute, out, "graft: waiting for install to finish replacing", nil, fin)
	if err == nil {
		err = release()
	}
	return out.String(), err
}

// version is the version of the whole set at root ("" here), or "mixed".
func (f *replaceFixture) version(t *testing.T, onHost bool) string {
	t.Helper()
	var versions []string
	for _, name := range setNames {
		path := filepath.Join(f.set, name)
		if onHost {
			path = f.onHost(path)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		v, _, _ := strings.Cut(string(data), " ")
		versions = append(versions, v)
	}
	if len(slices.Compact(slices.Clone(versions))) != 1 {
		return "mixed " + strings.Join(versions, "+")
	}
	return versions[0]
}

func (f *replaceFixture) journals(t *testing.T) []string {
	t.Helper()
	ids, err := installset.Journals(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// leftovers are the names in the set's directory besides the set, here or
// on the host.
func (f *replaceFixture) leftovers(t *testing.T, onHost bool) []string {
	t.Helper()
	dir := f.set
	if onHost {
		dir = f.onHost(f.set)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if !slices.Contains(setNames, e.Name()) && e.Name() != ".graft-install.lock" {
			names = append(names, e.Name())
		}
	}
	return names
}

// installPoints are the points of an install with host pc, in order.
var installPoints = []string{"temps", "journal", "renamed a", "renamed b", "here", "copied pc", "renaming pc", "ran pc", "hosts", "removed"}

// TestKilledInstallLeavesAWholeSetAtTheNextDeploy: an install killed at
// any point of its replacement; the next deploy entering its slot finds
// the set whole here and on the host (old before the journal, new after
// it) and nothing of the install left behind but the temporary files of
// an install killed before its journal, which a later install removes.
func TestKilledInstallLeavesAWholeSetAtTheNextDeploy(t *testing.T) {
	for i, stop := range installPoints {
		t.Run(stop, func(t *testing.T) {
			f := newReplaceFixture(t)
			kill(t, f.child(t, "install", stop, "pc"))
			out, err := f.enter(t)
			if err != nil {
				t.Fatalf("the deploy did not enter: %v\n%s", err, out)
			}
			want := "new"
			if i == 0 {
				want = "old"
			}
			if here, host := f.version(t, false), f.version(t, true); here != want || host != want {
				t.Fatalf("killed at %q: here %s, on the host %s; want both %s\n%s", stop, here, host, want, out)
			}
			if ids := f.journals(t); len(ids) != 0 {
				t.Errorf("journals left: %q", ids)
			}
			if left := f.leftovers(t, true); len(left) != 0 {
				t.Errorf("left on the host: %q", left)
			}
			if left := f.leftovers(t, false); i > 0 && len(left) != 0 {
				t.Errorf("left here: %q", left)
			}
		})
	}
}

// finishPoints are the points of a deploy finishing an install killed
// after its first rename: the rest of it here, then the host.
var finishPoints = []string{"renamed b", "here", "copied pc", "renaming pc", "ran pc", "hosts", "removed"}

// TestKilledFinishLeavesAWholeSetAtTheNextDeploy: a deploy killed at any
// point of finishing an install cut short; the deploy after it finishes
// the rest, and two finishes in a row do not part.
func TestKilledFinishLeavesAWholeSetAtTheNextDeploy(t *testing.T) {
	for _, stop := range finishPoints {
		t.Run(stop, func(t *testing.T) {
			f := newReplaceFixture(t)
			kill(t, f.child(t, "install", "renamed a", "pc"))
			kill(t, f.child(t, "enter", stop))
			out, err := f.enter(t)
			if err != nil {
				t.Fatalf("the deploy did not enter: %v\n%s", err, out)
			}
			if here, host := f.version(t, false), f.version(t, true); here != "new" || host != "new" {
				t.Fatalf("finish killed at %q: here %s, on the host %s; want both new\n%s", stop, here, host, out)
			}
			if ids := f.journals(t); len(ids) != 0 {
				t.Errorf("journals left: %q", ids)
			}
			if left := append(f.leftovers(t, false), f.leftovers(t, true)...); len(left) != 0 {
				t.Errorf("left behind: %q", left)
			}
			if again, err := f.enter(t); err != nil || strings.Contains(again, "cut short") {
				t.Errorf("a second deploy: %v\n%s", err, again)
			}
		})
	}
}

// cutHostShort installs the new set with host pc and kills the shell of the
// renames on the host after the first one, a; it returns what the install
// said. The host keeps its journal and b's copy; the journal here keeps pc
// in the middle.
func (f *replaceFixture) cutHostShort(t *testing.T) string {
	t.Helper()
	shell, letGo := filepath.Join(f.roots, "shell"), filepath.Join(f.roots, "hold")
	// The host's mv of b names the shell of the renames and waits for the
	// test, which kills that shell, its descendant; then it moves nothing.
	mv := filepath.Join(f.roots, "pc.bin", "mv")
	writeExec(t, mv, `#!/bin/sh
case "$2$3$4" in *.graft-install-*/b*)
  echo $PPID > `+shell+`.tmp && /bin/mv `+shell+`.tmp `+shell+`
  i=0; while [ ! -e `+letGo+` ] && [ $i -lt 1200 ]; do i=$((i + 1)); sleep 0.05; done
  exit 1;;
esac
exec /bin/mv "$@"
`)
	out := &strings.Builder{}
	done := make(chan error, 1)
	go func() {
		done <- installset.Install(context.Background(), f.dir, setChanges(f.set, "new"), installset.Options{Stderr: out, Hosts: []string{"pc"}, Record: noRecord})
	}()
	until(t, "the renames on the host reaching b", func() bool {
		_, err := os.Stat(shell)
		return err == nil
	})
	data, err := os.ReadFile(shell)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	if err := akitproc.SignalDescendant(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(letGo, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	if host := f.version(t, true); host != "mixed new+old" {
		t.Fatalf("on the host %s; want the renames stopped after a\n%s", host, out)
	}
	if err := os.Remove(mv); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// TestHostScriptKilledMidRenameIsFinished: the shell of the renames on the
// host is killed after the first one; the install says the host may hold
// part of the set, the journal keeps the host in the middle, and the next
// deploy finishes it there.
func TestHostScriptKilledMidRenameIsFinished(t *testing.T) {
	f := newReplaceFixture(t)
	if out := f.cutHostShort(t); !strings.Contains(out, "pc may hold part of the set a, b") {
		t.Errorf("the install did not say pc is in the middle:\n%s", out)
	}
	pending, err := installset.HostPending(f.dir, "pc")
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending = %+v, %v; want pc in the middle", pending, err)
	}
	said, err := f.enter(t)
	if err != nil || f.version(t, true) != "new" || f.version(t, false) != "new" {
		t.Fatalf("after the deploy: %v, here %s, host %s\n%s", err, f.version(t, false), f.version(t, true), said)
	}
	if left := f.leftovers(t, true); len(left) != 0 {
		t.Errorf("left on the host: %q", left)
	}
}

// TestHostFileGoneMidRenameIsFinished: after the renames on the host were
// cut short, b there was removed; the next deploy puts the new b there.
func TestHostFileGoneMidRenameIsFinished(t *testing.T) {
	f := newReplaceFixture(t)
	f.cutHostShort(t)
	if err := os.Remove(f.onHost(filepath.Join(f.set, "b"))); err != nil {
		t.Fatal(err)
	}
	said, err := f.enter(t)
	if err != nil || f.version(t, true) != "new" {
		t.Fatalf("after the deploy: %v, host %s\n%s", err, f.version(t, true), said)
	}
}

// TestHostFileChangedMidRenameIsOvertaken: after the renames on the host
// were cut short, someone else wrote b there, reading the set as it was
// then: the set there is theirs. b is not overwritten, the copies and the
// journal there go, nothing stays pending and a step there goes on.
func TestHostFileChangedMidRenameIsOvertaken(t *testing.T) {
	f := newReplaceFixture(t)
	f.cutHostShort(t)
	b := f.onHost(filepath.Join(f.set, "b"))
	if err := os.WriteFile(b+".w", []byte("third b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(b+".w", b); err != nil {
		t.Fatal(err)
	}
	said, err := f.enter(t)
	if err != nil || !strings.Contains(said, "graft: install to pc: the set there was overtaken (changed since: b)") {
		t.Fatalf("the deploy: %v\n%s", err, said)
	}
	if host := f.version(t, true); host != "mixed new+third" {
		t.Errorf("on the host %s; want b left as written", host)
	}
	if left := f.leftovers(t, true); len(left) != 0 {
		t.Errorf("left on the host: %q", left)
	}
	if ids := f.journals(t); len(ids) != 0 {
		t.Errorf("journals = %q, want none", ids)
	}
	if err := CheckHost(t.Context(), "pc", io.Discard, nil); err != nil {
		t.Errorf("a step on pc: %v", err)
	}
}

// TestHostScriptFailureRefusesAStepThereOnly: the renames on the host fail
// half way (the host answers, its mv fails): the install warns, the
// deploy entering its slot says so and goes on; a step of it on that host
// refuses with the host and the files, one on another host does not. Once
// the cause is gone the next deploy finishes the host.
func TestHostScriptFailureRefusesAStepThereOnly(t *testing.T) {
	f := newReplaceFixture(t)
	writeExec(t, filepath.Join(f.roots, "pc.bin", "mv"), `#!/bin/sh
case "$2$3$4" in *.graft-install-*/b*) echo "mv: cannot move b: Permission denied" >&2; exit 1;; esac
exec /bin/mv "$@"
`)
	installOut := &strings.Builder{}
	if err := installset.Install(t.Context(), f.dir, setChanges(f.set, "new"), installset.Options{Stderr: installOut, Hosts: []string{"pc"}, Record: noRecord}); err != nil {
		t.Fatalf("install: %v\n%s", err, installOut)
	}
	if !strings.Contains(installOut.String(), "graft: warning: install to pc: ") || !strings.Contains(installOut.String(), "Permission denied") || !strings.Contains(installOut.String(), "pc may hold part of the set a, b") {
		t.Errorf("the install did not warn about pc:\n%s", installOut)
	}
	if here, host := f.version(t, false), f.version(t, true); here != "new" || host != "mixed new+old" {
		t.Fatalf("here %s, on the host %s; want new here and the renames there stopped after a", here, host)
	}
	out, err := f.enter(t)
	if err != nil || !strings.Contains(out, "pc may hold part of the set a, b") {
		t.Fatalf("the deploy entering its slot: %v\n%s", err, out)
	}
	err = CheckHost(t.Context(), "pc", io.Discard, nil)
	if err == nil || !strings.Contains(err.Error(), "pc may hold part of an install of a, b") || !strings.Contains(err.Error(), "Permission denied") {
		t.Errorf("a step on pc: %v; want a refusal naming the host, the files and why", err)
	}
	if err := CheckHost(t.Context(), "other", io.Discard, nil); err != nil {
		t.Errorf("a step on another host: %v", err)
	}
	if err := os.Remove(filepath.Join(f.roots, "pc.bin", "mv")); err != nil {
		t.Fatal(err)
	}
	if out, err := f.enter(t); err != nil || f.version(t, true) != "new" {
		t.Fatalf("the deploy after the cause is gone: %v, host %s\n%s", err, f.version(t, true), out)
	}
	if err := CheckHost(t.Context(), "pc", io.Discard, nil); err != nil {
		t.Errorf("a step on pc once finished: %v", err)
	}
	if left := f.leftovers(t, true); len(left) != 0 {
		t.Errorf("left on the host: %q", left)
	}
}

// TestNewDeployWaitsForAnOlderInstall (HIGH 3 of review 3): an install of
// the older graft writes, holding its mark and no gate; a deploy of this
// one takes its slot only once the mark is gone, and says what it waits
// for.
func TestNewDeployWaitsForAnOlderInstall(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	release := oldMark(t, dir, installPattern, replacement{What: "/bin/tool", Since: time.Now()})
	out := &lines{}
	waiting := out.on("graft: waiting for install to finish replacing /bin/tool (an older graft)")
	slot := testSlot(f, dir, f.child(id(1), 10), "/src/projectA", out)
	entered := entering(t.Context(), slot)
	await(t, waiting, "the deploy's wait for the older install")
	notYet(t, entered, "the deploy entered while the older install wrote")
	if err := release(); err != nil {
		t.Fatal(err)
	}
	enteredOK(t, entered)
}

// olderView is the deploys an install of the older graft sees: every
// deploy mark, as that graft reads them (it knows no Gate).
func olderView(t *testing.T, dir string) []Deployment {
	t.Helper()
	files, err := lock.LiveData(dir, oldDeployPattern)
	if err != nil {
		t.Fatal(err)
	}
	var rows []Deployment
	for _, file := range files {
		var row Deployment
		if err := json.Unmarshal(file.Data, &row); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, Deployment{Project: row.Project, Target: row.Target})
	}
	return rows
}

// TestOlderInstallSeesTheSlotAsADeploy (M3 of adversary 4): a deploy of
// this graft holds the older graft's deploy mark exactly while it holds
// its slot: an older install waits for its running steps, not for its
// confirmation; this graft does not take the mark for an older deploy.
func TestOlderInstallSeesTheSlotAsADeploy(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	slot := testSlot(f, dir, f.child(id(1), 10), "/src/projectA", io.Discard)
	if err := slot.Ensure(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if got := olderView(t, dir); !slices.Equal(got, []Deployment{{Project: "/src/projectA", Target: "test"}}) {
		t.Fatalf("an older install sees %+v; want the deploy", got)
	}
	if rows, err := oldDeploys(dir); err != nil || len(rows) != 0 {
		t.Errorf("this graft reads %+v, %v as older deploys; want none", rows, err)
	}
	if err := ask(f.world(dir, f.child(id(1), 10)), slot, "task confirm", false, io.Discard, func() error {
		if got := olderView(t, dir); len(got) != 0 {
			t.Errorf("an older install sees %+v while the deploy asks a person; want none", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := slot.EndSteps(); err != nil {
		t.Fatal(err)
	}
	if got := olderView(t, dir); len(got) != 0 {
		t.Errorf("an older install sees %+v after the steps; want none", got)
	}
}

// TestNewInstallWaitsForAnOlderInstall (L1 of adversary 5): under the gate
// an install of this graft holds the deploy mark an older install looks at
// after its own mark, and waits while an older install writes.
func TestNewInstallWaitsForAnOlderInstall(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	release := oldMark(t, dir, installPattern, replacement{What: "/bin/tool", Since: time.Now()})
	out := &lines{}
	waiting := out.on("graft: install: waiting for an install of /bin/tool (an older graft)")
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), hang)
		defer cancel()
		letGo, err := waitForOthers(ctx, f.world(dir, f.child(id(1), 20)), time.Minute, out, "/bin/other", nil)
		if err == nil {
			if got := olderView(t, dir); !slices.Equal(got, []Deployment{{Project: "install", Target: "/bin/other"}}) {
				t.Errorf("an older install sees %+v while this one writes; want its mark", got)
			}
			err = letGo()
		}
		done <- err
	}()
	await(t, waiting, "the install's wait for the older install")
	notYet(t, done, "the install wrote while the older install wrote")
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := olderView(t, dir); len(got) != 0 {
		t.Errorf("an older install sees %+v after the write; want none", got)
	}
}

// TestFinishingCountsAsTheDeploysWait (L6 of adversary 4): the time a
// deploy spends finishing an install cut short is a wait before its steps.
func TestFinishingCountsAsTheDeploysWait(t *testing.T) {
	f := newReplaceFixture(t)
	kill(t, f.child(t, "install", "renamed a"))
	fin := newFinisher()
	var renamed, start, end time.Time
	fin.record = noRecord
	fin.point = func(name string) {
		if name == "renamed b" {
			renamed = time.Now()
		}
	}
	w := newTree().world(f.dir, id(1))
	release, err := hold(t.Context(), w, "/src/projectA", "test", w.self, time.Minute, io.Discard, "graft: waiting for install to finish replacing", func(s, e time.Time) {
		start, end = s, e
	}, fin)
	if err != nil {
		t.Fatal(err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if renamed.IsZero() || start.IsZero() || renamed.Before(start) || end.Before(renamed) {
		t.Errorf("waited %s to %s, finished b at %s; want the finish inside the wait", start, end, renamed)
	}
	if f.version(t, false) != "new" {
		t.Errorf("here %s; want new", f.version(t, false))
	}
}

// TestBrokenSetFailsTheDeploy: a set here that cannot be finished fails a
// deploy entering its slot, naming the file, and takes no slot.
func TestBrokenSetFailsTheDeploy(t *testing.T) {
	f := newReplaceFixture(t)
	kill(t, f.child(t, "install", "renamed a"))
	b := filepath.Join(f.set, "b")
	if err := os.Remove(b); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(b, 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := f.enter(t)
	if err == nil || !strings.Contains(err.Error(), "deploy: the install set of a, b is broken: "+b+" is not a file; move it away, and the next install or deploy here finishes the set") {
		t.Fatalf("the deploy entered on a broken set: %v\n%s", err, out)
	}
	if rows, err := readSlots(f.dir); err != nil || len(rows) != 0 {
		t.Errorf("slots = %+v, %v; want none", rows, err)
	}
	if err := os.Remove(b); err != nil {
		t.Fatal(err)
	}
	if out, err := f.enter(t); err != nil || f.version(t, false) != "new" {
		t.Fatalf("the deploy once the directory went: %v, here %s\n%s", err, f.version(t, false), out)
	}
}

// TestHostOvertakenIsLeftAsIs (M2 of adversary 4): an install killed while
// the renames on the host were due; then someone else wrote the whole set
// there and here. The next deploy leaves both as they are: the host is not
// taken back to the journal's set.
func TestHostOvertakenIsLeftAsIs(t *testing.T) {
	f := newReplaceFixture(t)
	kill(t, f.child(t, "install", "renaming pc", "pc"))
	for _, c := range setChanges(f.set, "third") {
		for _, path := range []string{c.Dest, f.onHost(c.Dest)} {
			if err := os.WriteFile(path+".w", c.Data, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path+".w", path); err != nil {
				t.Fatal(err)
			}
		}
	}
	out, err := f.enter(t)
	if err != nil {
		t.Fatalf("the deploy: %v\n%s", err, out)
	}
	if here, host := f.version(t, false), f.version(t, true); here != "third" || host != "third" {
		t.Fatalf("here %s, on the host %s; want both left third\n%s", here, host, out)
	}
	for _, want := range []string{"cut short was overtaken", "graft: install to pc: the set there was overtaken"} {
		if !strings.Contains(out, want) {
			t.Errorf("the deploy did not say %q:\n%s", want, out)
		}
	}
	if ids := f.journals(t); len(ids) != 0 {
		t.Errorf("journals left: %q", ids)
	}
	if left := f.leftovers(t, true); len(left) != 0 {
		t.Errorf("left on the host: %q", left)
	}
}

// TestStepOnAHostWaitsForAWriterOfAnotherChain (M2 of review 4, L3 and L5
// of review 5): pc is in the middle of a set. While another chain holds
// the gate to write (here an install inside another deploy), a step on pc
// waits for it, counts that as waiting and then looks; a writer of the
// step's own chain is not waited for.
func TestStepOnAHostWaitsForAWriterOfAnotherChain(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	owner := f.child(id(1), 10)
	_, release := slotFor(t, f, dir, owner, "/src/projectA")
	t.Cleanup(func() { _ = release() })
	other := f.child(id(2), 20)
	_, releaseOther := slotFor(t, f, dir, other, "/src/projectB")
	t.Cleanup(func() { _ = releaseOther() })
	journal := `{"id": "j1", "dir": "/opt/set", "files": [{"name": "a", "dest": "/opt/set/a", "new": "0"}], "hosts": [{"name": "pc", "state": "renaming", "reason": "no answer"}]}`
	if err := os.WriteFile(filepath.Join(dir, "swap.j1.json"), []byte(journal), 0o644); err != nil {
		t.Fatal(err)
	}
	writer := flock.New(gatePath(dir))
	if err := writer.Lock(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Unlock() })
	var waits []time.Duration
	var mu sync.Mutex
	waited := func(start, end time.Time) {
		mu.Lock()
		defer mu.Unlock()
		waits = append(waits, end.Sub(start))
	}
	check := func() <-chan error {
		done := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(t.Context(), hang)
			defer cancel()
			done <- checkHost(ctx, f.world(dir, owner), "pc", io.Discard, waited)
		}()
		return done
	}

	own, err := markReplacement(dir, "install inside the deploy", f.child(owner, 11))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-check():
		if err != nil {
			t.Errorf("a step beside its own chain's install: %v", err)
		}
	case <-time.After(hang):
		t.Fatal("a step waited for its own chain's install")
	}
	if err := own(); err != nil {
		t.Fatal(err)
	}
	if len(waits) != 0 {
		t.Errorf("waits beside its own chain's install = %v, want none", waits)
	}

	foreign, err := markReplacement(dir, "install inside another deploy", f.child(other, 21))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = foreign() })
	done := check()
	time.Sleep(3 * pollEvery)
	notYet(t, done, "a step went on while another chain held the gate")
	if err := writer.Unlock(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "pc may hold part of an install of a (no answer)") {
			t.Errorf("a step after the writer: %v; want the refusal", err)
		}
	case <-time.After(hang):
		t.Fatal("the step did not look after the writer let the gate go")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(waits) != 1 || waits[0] < 3*pollEvery {
		t.Errorf("waits for the other chain's writer = %v, want one of at least %v", waits, 3*pollEvery)
	}
}
