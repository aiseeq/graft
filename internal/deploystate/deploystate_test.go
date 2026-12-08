package deploystate

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	akitproc "github.com/aiseeq/akit/proc"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/gofrs/flock"
)

// hang bounds every wait of these tests: it only catches a hang, no test
// waits for it to pass.
const hang = 20 * time.Second

// tree is a fake process tree: the decisions read it in place of /proc.
type tree struct {
	mu     sync.Mutex
	parent map[procID]procID
}

func newTree() *tree { return &tree{parent: map[procID]procID{}} }

func id(pid int) procID { return procID{PID: pid, Start: uint64(1000 + pid), NS: 4026531836} }

// child adds p under parent.
func (f *tree) child(parent procID, pid int) procID {
	p := id(pid)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.parent[p] = parent
	return p
}

func (f *tree) lineage(p procID) []procID {
	f.mu.Lock()
	defer f.mu.Unlock()
	lineage := []procID{p}
	for {
		next, ok := f.parent[p]
		if !ok {
			return lineage
		}
		lineage = append(lineage, next)
		p = next
	}
}

func (f *tree) world(dir string, self procID) world {
	return world{dir: dir, self: self, lineage: f.lineage, env: os.Getenv(Env)}
}

// slotFor holds a slot of project's deploy to test owned by owner and
// returns its name.
func slotFor(t *testing.T, f *tree, dir string, owner procID, project string) (string, func() error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), hang)
	defer cancel()
	release, err := hold(ctx, f.world(dir, owner), project, "test", owner, time.Minute, io.Discard, "graft: waiting for install to finish replacing", nil, newFinisher())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = release() })
	rows, err := readSlots(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Project == project {
			return row.name, release
		}
	}
	t.Fatalf("no slot of %s among %+v", project, rows)
	return "", nil
}

// waitsFor is install k waiting for slots, at the gate when gate is set.
func waitsFor(t *testing.T, f *tree, dir string, k procID, gate bool, slots ...string) func() error {
	t.Helper()
	note := &iwaitNote{w: f.world(dir, k), what: "/bin/other"}
	if err := note.publish(slots, gate); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = note.drop() })
	return note.drop
}

func testSlot(f *tree, dir string, owner procID, project string, stderr io.Writer) *Slot {
	return &Slot{project: project, target: "test", interval: time.Minute, stderr: stderr, world: func() (world, error) {
		return f.world(dir, owner), nil
	}, finish: newFinisher()}
}

// lines is stderr that tells when a line shows up.
type lines struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	watches []*watch
}

type watch struct {
	text string
	seen chan struct{}
}

// on is closed once text was written.
func (l *lines) on(text string) <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	w := &watch{text: text, seen: make(chan struct{})}
	if strings.Contains(l.buf.String(), text) {
		close(w.seen)
	} else {
		l.watches = append(l.watches, w)
	}
	return w.seen
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n, err := l.buf.Write(p)
	kept := l.watches[:0]
	for _, w := range l.watches {
		if strings.Contains(l.buf.String(), w.text) {
			close(w.seen)
		} else {
			kept = append(kept, w)
		}
	}
	l.watches = kept
	return n, err
}

func (l *lines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func await(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(hang):
		t.Fatalf("%s did not happen", what)
	}
}

// until polls the files of the directory until ok.
func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(hang)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen", what)
		}
		time.Sleep(pollEvery)
	}
}

type installResult struct {
	release func() error
	err     error
}

func startInstall(ctx context.Context, w world, stderr io.Writer, what string) <-chan installResult {
	done := make(chan installResult, 1)
	go func() {
		release, err := waitForOthers(ctx, w, time.Minute, stderr, what, nil)
		done <- installResult{release, err}
	}()
	return done
}

func finished(t *testing.T, done <-chan installResult, what string) func() error {
	t.Helper()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("%s: %v", what, r.err)
		}
		return r.release
	case <-time.After(hang):
		t.Fatalf("%s did not end", what)
		return nil
	}
}

func notYet[T any](t *testing.T, done <-chan T, what string) {
	t.Helper()
	select {
	case r := <-done:
		t.Fatalf("%s: %+v", what, r)
	default:
	}
}

func entering(ctx context.Context, slot *Slot) <-chan error {
	entered := make(chan error, 1)
	go func() { entered <- slot.Ensure(ctx, nil) }()
	return entered
}

func enteredOK(t *testing.T, entered <-chan error) {
	t.Helper()
	select {
	case err := <-entered:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(hang):
		t.Fatal("the deploy did not enter its slot")
	}
}

func names(rows []slotRow) []string {
	var out []string
	for _, row := range rows {
		out = append(out, row.Project)
	}
	slices.Sort(out)
	return out
}

// TestInstallWaitsForARunningSlot: an install waits while another deploy's
// steps run, says so, and writes once the slot is let go.
func TestInstallWaitsForARunningSlot(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	root := id(1)
	y, i := f.child(root, 10), f.child(root, 20)
	_, releaseY := slotFor(t, f, dir, y, "/src/projectY")
	out := &lines{}
	waiting := out.on("graft: install: waiting for deploy: project /src/projectY target test\n")
	done := startInstall(t.Context(), f.world(dir, i), out, "/bin/tool")
	await(t, waiting, "the install's wait")
	notYet(t, done, "the install went on under a running deploy")
	if err := releaseY(); err != nil {
		t.Fatal(err)
	}
	if err := finished(t, done, "install")(); err != nil {
		t.Fatal(err)
	}
}

// TestDeployStartingDuringWriteWaits: a deploy's step that starts while an
// install writes waits for the write to end, and names it.
func TestDeployStartingDuringWriteWaits(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	root := id(1)
	i, d := f.child(root, 20), f.child(root, 30)
	release, err := waitForOthers(t.Context(), f.world(dir, i), time.Minute, io.Discard, "/bin/tool", nil)
	if err != nil {
		t.Fatal(err)
	}
	out := &lines{}
	waiting := out.on("graft: waiting for install to finish replacing /bin/tool\n")
	slot := testSlot(f, dir, d, "/src/projectD", out)
	entered := entering(t.Context(), slot)
	await(t, waiting, "the deploy's wait")
	notYet(t, entered, "the deploy entered its slot during the write")
	if err := release(); err != nil {
		t.Fatal(err)
	}
	enteredOK(t, entered)
	if !slot.Held() {
		t.Error("the slot is not held after Ensure")
	}
}

// TestReviewLaterDeployAlreadyRunning: an install inside deploy A waits for
// an independent deploy B that started after A and runs now.
func TestReviewLaterDeployAlreadyRunning(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	root := id(1)
	a := f.child(root, 10)
	i := f.child(a, 11)
	b := f.child(root, 30)
	slotFor(t, f, dir, a, "/src/projectA")
	_, releaseB := slotFor(t, f, dir, b, "/src/projectB")
	out := &lines{}
	waiting := out.on("graft: install: waiting for deploy: project /src/projectB target test\n")
	done := startInstall(t.Context(), f.world(dir, i), out, "/bin/tool")
	await(t, waiting, "the install's wait for the later deploy")
	notYet(t, done, "the install went on under the later deploy")
	if strings.Contains(out.String(), "projectA") {
		t.Errorf("the install named its own deploy: %q", out.String())
	}
	if err := releaseB(); err != nil {
		t.Fatal(err)
	}
	if err := finished(t, done, "install")(); err != nil {
		t.Fatal(err)
	}
}

// TestReviewNewDeploySameIdentityAsSkipped: an install of chain A goes past
// deploy Y whose install waits for A; Y ends and a new deploy of the same
// project and target starts while A's install writes: it waits for the
// write, and is waited for afterwards, not taken for the skipped one.
func TestReviewNewDeploySameIdentityAsSkipped(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	root := id(1)
	a := f.child(root, 10)
	i := f.child(a, 11)
	y := f.child(root, 30)
	k := f.child(y, 31)
	nameA, _ := slotFor(t, f, dir, a, "/src/projectA")
	_, releaseY := slotFor(t, f, dir, y, "/src/projectY")
	dropK := waitsFor(t, f, dir, k, false, nameA)
	out := &lines{}
	release, err := waitForOthers(t.Context(), f.world(dir, i), time.Minute, out, "/bin/tool", nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := "graft: install: not waiting for deploy: project /src/projectY target test: its install waits for this deploy\n"; !strings.Contains(out.String(), want) {
		t.Errorf("output = %q, want %q", out.String(), want)
	}
	if err := errors.Join(dropK(), releaseY()); err != nil {
		t.Fatal(err)
	}
	again := f.child(root, 40)
	deployOut := &lines{}
	waiting := deployOut.on("graft: waiting for install to finish replacing /bin/tool\n")
	slot := testSlot(f, dir, again, "/src/projectY", deployOut)
	entered := entering(t.Context(), slot)
	await(t, waiting, "the new deploy's wait")
	notYet(t, entered, "the new deploy of the skipped identity entered during the write")
	if err := release(); err != nil {
		t.Fatal(err)
	}
	enteredOK(t, entered)
	v, err := look(f.world(dir, i))
	if err != nil {
		t.Fatal(err)
	}
	if got := names(v.blockers); !slices.Equal(got, []string{"/src/projectY"}) || len(v.cycled) != 0 {
		t.Errorf("blockers = %q, cycled = %q; want the new deploy waited for", got, names(v.cycled))
	}
}

// TestTopLevelInstallNeverSkipsAChain: an install outside any deploy waits
// for a deploy even while that deploy's own install waits at the gate.
func TestTopLevelInstallNeverSkipsAChain(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	root := id(1)
	y := f.child(root, 30)
	k := f.child(y, 31)
	i := f.child(root, 50)
	slotFor(t, f, dir, y, "/src/projectY")
	x := f.child(root, 40)
	nameX, _ := slotFor(t, f, dir, x, "/src/projectX")
	waitsFor(t, f, dir, k, true, nameX)
	v, err := look(f.world(dir, i))
	if err != nil {
		t.Fatal(err)
	}
	if got := names(v.blockers); !slices.Equal(got, []string{"/src/projectX", "/src/projectY"}) || len(v.cycled) != 0 {
		t.Errorf("blockers = %q, cycled = %q; want both deploys waited for", got, names(v.cycled))
	}
}

// TestNoFalseCycleThroughAParallelLockHolder (p6): chain A runs install I
// and, in parallel, a step H holding a lock that a step P of chain Y waits
// for. Y does not stand on I: no install of Y waits, so I waits for Y. An
// install of A waiting for Y and an install outside Y waiting for A make no
// edge from Y either.
func TestNoFalseCycleThroughAParallelLockHolder(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	root := id(1)
	a := f.child(root, 10)
	i := f.child(a, 11)
	f.child(a, 12) // H, holding lock L
	y := f.child(root, 30)
	f.child(y, 31) // P, waiting for lock L
	nameA, _ := slotFor(t, f, dir, a, "/src/projectA")
	nameY, _ := slotFor(t, f, dir, y, "/src/projectY")
	waitsFor(t, f, dir, f.child(a, 13), false, nameY)
	waitsFor(t, f, dir, f.child(root, 60), false, nameA)
	v, err := look(f.world(dir, i))
	if err != nil {
		t.Fatal(err)
	}
	if got := names(v.blockers); !slices.Equal(got, []string{"/src/projectY"}) || len(v.cycled) != 0 {
		t.Errorf("blockers = %q, cycled = %q; want Y waited for", got, names(v.cycled))
	}
}

// TestRefusedAdvisoryConfirmReentersTheSlot: the owner lets its slot go
// while a person is asked; refused, the deploy goes on (an advisory task)
// and its next step enters the slot through the gate, after an install
// writing meanwhile.
func TestRefusedAdvisoryConfirmReentersTheSlot(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	root := id(1)
	d := f.child(root, 10)
	out := &lines{}
	slot := testSlot(f, dir, d, "/src/projectA", out)
	if err := slot.Ensure(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	refused := errors.New("refused")
	err := ask(f.world(dir, d), slot, "task deps", false, out, func() error {
		if slot.Held() {
			t.Error("the slot is held while the person is asked")
		}
		return refused
	})
	if !errors.Is(err, refused) {
		t.Fatalf("ask = %v, want the refusal", err)
	}
	i := f.child(root, 50)
	release, err := waitForOthers(t.Context(), f.world(dir, i), time.Minute, io.Discard, "/bin/tool", nil)
	if err != nil {
		t.Fatal(err)
	}
	waiting := out.on("graft: waiting for install to finish replacing /bin/tool\n")
	entered := entering(t.Context(), slot)
	await(t, waiting, "the next step's wait")
	notYet(t, entered, "the step after the refusal entered during the write")
	if err := release(); err != nil {
		t.Fatal(err)
	}
	enteredOK(t, entered)
	if strings.Contains(out.String(), "confirmed") {
		t.Errorf("a refusal is called confirmed: %q", out.String())
	}
}

// TestNoCycleThroughTargetLockAndGate (H1 of round 1, M1 of round 1): a
// waiting install holds no gate, so a deploy holding its target's lock
// enters its slot meanwhile and a nested deploy waiting for that lock is
// not stuck behind the install.
func TestNoCycleThroughTargetLockAndGate(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	root := id(1)
	z := f.child(root, 30)
	i := f.child(root, 50)
	_, releaseZ := slotFor(t, f, dir, z, "/src/projectZ")
	out := &lines{}
	waiting := out.on("graft: install: waiting for deploy: project /src/projectZ target test\n")
	done := startInstall(t.Context(), f.world(dir, i), out, "/bin/tool")
	await(t, waiting, "the install's wait")
	x := f.child(root, 40)
	slot := testSlot(f, dir, x, "/src/projectX", io.Discard)
	ctx, cancel := context.WithTimeout(t.Context(), hang)
	defer cancel()
	if err := slot.Ensure(ctx, nil); err != nil {
		t.Fatalf("a deploy could not enter its slot while an install waits: %v", err)
	}
	notYet(t, done, "the install went on under running deploys")
	if err := errors.Join(releaseZ(), slot.EndSteps()); err != nil {
		t.Fatal(err)
	}
	if err := finished(t, done, "install")(); err != nil {
		t.Fatal(err)
	}
}

// runChains runs an install in each chain at once: whichever writes ends
// its install and then its deploy; every install has to get through.
func runChains(t *testing.T, f *tree, dir string, chains, installs map[string]procID, slots map[string]func() error) {
	t.Helper()
	type result struct {
		chain string
		installResult
	}
	results := make(chan result, len(chains))
	for chain := range chains {
		go func() {
			release, err := waitForOthers(t.Context(), f.world(dir, installs[chain]), time.Minute, io.Discard, "/bin/"+chain, nil)
			results <- result{chain, installResult{release, err}}
		}()
	}
	for range chains {
		select {
		case r := <-results:
			if r.err != nil {
				t.Fatalf("install of %s: %v", r.chain, r.err)
			}
			if err := errors.Join(r.release(), slots[r.chain]()); err != nil {
				t.Fatal(err)
			}
		case <-time.After(hang):
			t.Fatal("the installs stand on each other")
		}
	}
}

// TestTwoChainsInstallingAtOnce: two deploys, each running an install, do
// not stand on each other: one writes, then the other.
func TestTwoChainsInstallingAtOnce(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	root := id(1)
	chains, installs, slots := map[string]procID{}, map[string]procID{}, map[string]func() error{}
	for n, chain := range []string{"projectA", "projectB"} {
		chains[chain] = f.child(root, 10*(n+1))
		installs[chain] = f.child(chains[chain], 10*(n+1)+1)
		_, slots[chain] = slotFor(t, f, dir, chains[chain], "/src/"+chain)
	}
	runChains(t, f, dir, chains, installs, slots)
}

// TestThreeChainCycle: A's install waits for B, B's for C, C's for A: A
// goes past B. Without C's install waiting for A the path is broken and A
// waits for B. Three installs at once all get through.
func TestThreeChainCycle(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	root := id(1)
	a, b, c := f.child(root, 10), f.child(root, 20), f.child(root, 30)
	i := f.child(a, 11)
	nameA, _ := slotFor(t, f, dir, a, "/src/projectA")
	slotFor(t, f, dir, b, "/src/projectB")
	nameC, _ := slotFor(t, f, dir, c, "/src/projectC")
	waitsFor(t, f, dir, f.child(b, 21), false, nameC)
	dropC := waitsFor(t, f, dir, f.child(c, 31), false, nameA)
	v, err := look(f.world(dir, i))
	if err != nil {
		t.Fatal(err)
	}
	if got := names(v.cycled); !slices.Equal(got, []string{"/src/projectB", "/src/projectC"}) || len(v.blockers) != 0 {
		t.Errorf("cycled = %q, blockers = %q; want B and C gone past", got, names(v.blockers))
	}
	if err := dropC(); err != nil {
		t.Fatal(err)
	}
	if v, err = look(f.world(dir, i)); err != nil {
		t.Fatal(err)
	}
	if got := names(v.blockers); !slices.Equal(got, []string{"/src/projectB", "/src/projectC"}) || len(v.cycled) != 0 {
		t.Errorf("blockers = %q, cycled = %q; want B and C waited for", got, names(v.cycled))
	}

	dir, f = t.TempDir(), newTree()
	chains, installs, slots := map[string]procID{}, map[string]procID{}, map[string]func() error{}
	for n, chain := range []string{"projectA", "projectB", "projectC"} {
		chains[chain] = f.child(root, 10*(n+1))
		installs[chain] = f.child(chains[chain], 10*(n+1)+1)
		_, slots[chain] = slotFor(t, f, dir, chains[chain], "/src/"+chain)
	}
	runChains(t, f, dir, chains, installs, slots)
}

// TestPartnerInGateQueueStaysAnEdge: installs of two chains that went past
// each other queue for the gate; each keeps its note meanwhile, so the
// other still sees it waiting.
func TestPartnerInGateQueueStaysAnEdge(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	root := id(1)
	a, b := f.child(root, 10), f.child(root, 20)
	i, j := f.child(a, 11), f.child(b, 21)
	_, releaseA := slotFor(t, f, dir, a, "/src/projectA")
	_, releaseB := slotFor(t, f, dir, b, "/src/projectB")
	// A third install writes: the two queue behind it.
	gate, err := lock.AcquireFIFO(t.Context(), gatePath(dir), time.Minute, "install task /bin/held", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	doneI := startInstall(t.Context(), f.world(dir, i), io.Discard, "/bin/a")
	doneJ := startInstall(t.Context(), f.world(dir, j), io.Discard, "/bin/b")
	until(t, "both installs at the gate", func() bool {
		rows, err := readIwaits(dir)
		if err != nil {
			t.Fatal(err)
		}
		at := 0
		for _, row := range rows {
			if row.Gate {
				at++
			}
		}
		return at == 2
	})
	for self, other := range map[procID]string{i: "/src/projectB", j: "/src/projectA"} {
		v, err := look(f.world(dir, self))
		if err != nil {
			t.Fatal(err)
		}
		if got := names(v.cycled); !slices.Equal(got, []string{other}) {
			t.Errorf("cycled = %q, want %s", got, other)
		}
	}
	if err := gate.Release(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		select {
		case r := <-doneI:
			if r.err != nil {
				t.Fatal(r.err)
			}
			if err := errors.Join(r.release(), releaseA()); err != nil {
				t.Fatal(err)
			}
		case r := <-doneJ:
			if r.err != nil {
				t.Fatal(r.err)
			}
			if err := errors.Join(r.release(), releaseB()); err != nil {
				t.Fatal(err)
			}
		case <-time.After(hang):
			t.Fatal("the installs stand on each other")
		}
	}
}

// TestInstallInDepsOfTheOwner: an install run by the deploy itself, or
// deeper under it, goes past its own deploy.
func TestInstallInDepsOfTheOwner(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	root := id(1)
	a := f.child(root, 10)
	slotFor(t, f, dir, a, "/src/projectA")
	deep := f.child(f.child(f.child(a, 11), 12), 13)
	for _, self := range []procID{a, deep} {
		v, err := look(f.world(dir, self))
		if err != nil {
			t.Fatal(err)
		}
		if len(v.blockers) != 0 || len(v.foreign) != 0 {
			t.Errorf("an install of the deploy waits for %q", names(v.blockers))
		}
	}
}

// TestForeignPidnsIsForeign: the owner's pid seen in another PID namespace,
// or an ancestry that cannot be read, is another chain's.
func TestForeignPidnsIsForeign(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	root := id(1)
	a := f.child(root, 10)
	slotFor(t, f, dir, a, "/src/projectA")
	other := a
	other.NS++
	i := f.child(other, 11)
	v, err := look(f.world(dir, i))
	if err != nil {
		t.Fatal(err)
	}
	if got := names(v.blockers); !slices.Equal(got, []string{"/src/projectA"}) {
		t.Errorf("blockers = %q, want the deploy of the other namespace", got)
	}
	w := f.world(dir, f.child(a, 12))
	w.lineage = func(procID) []procID { return nil }
	if v, err = look(w); err != nil {
		t.Fatal(err)
	}
	if got := names(v.blockers); !slices.Equal(got, []string{"/src/projectA"}) {
		t.Errorf("blockers = %q, want the deploy waited for with no ancestry read", got)
	}
}

// TestOnlyTheOwnerReleasesOnConfirm: the owner asking with no step running
// lets its slot go, and its next wait says it was confirmed. A nested
// deploy asking inside a step keeps the chain's slot and the waiting
// install says why; a confirmation outside a deploy changes nothing.
func TestOnlyTheOwnerReleasesOnConfirm(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	root := id(1)
	owner := f.child(root, 10)
	i := f.child(root, 50)
	out := &lines{}
	slot := testSlot(f, dir, owner, "/src/projectA", out)
	if err := slot.Ensure(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	err := ask(f.world(dir, owner), slot, "the deploy to prod", false, out, func() error {
		v, err := look(f.world(dir, i))
		if err != nil {
			return err
		}
		if len(v.blockers) != 0 || !slices.Equal(v.asking, []string{"project /src/projectA target test"}) {
			t.Errorf("blockers = %q, asking = %q; want the deploy asking, not waited for", names(v.blockers), v.asking)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	release, err := waitForOthers(t.Context(), f.world(dir, i), time.Minute, io.Discard, "/bin/tool", nil)
	if err != nil {
		t.Fatal(err)
	}
	confirmed := out.on("graft: confirmed; waiting for install to finish replacing /bin/tool\n")
	entered := entering(t.Context(), slot)
	await(t, confirmed, "the confirmed deploy's wait")
	if err := release(); err != nil {
		t.Fatal(err)
	}
	enteredOK(t, entered)

	nested := f.child(f.child(owner, 11), 12)
	inner := testSlot(f, dir, nested, "/src/projectB", out)
	if err := inner.Ensure(t.Context(), nil); err != nil || inner.Held() {
		t.Fatalf("a nested deploy took a slot of its own (held %t, %v)", inner.Held(), err)
	}
	installOut := &lines{}
	inside := installOut.on("graft: install: the deploy to test (project /src/projectB) waits for a person to confirm it inside a step of deploy project /src/projectA target test\n")
	var done <-chan installResult
	err = ask(f.world(dir, nested), inner, "the deploy to test", false, out, func() error {
		if !slot.Held() {
			t.Error("a nested confirmation let the chain's slot go")
		}
		done = startInstall(t.Context(), f.world(dir, i), installOut, "/bin/tool")
		await(t, inside, "the install's line about the nested confirmation")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	notYet(t, done, "the install went on under a nested confirmation")
	if err := slot.EndSteps(); err != nil {
		t.Fatal(err)
	}
	if err := finished(t, done, "install")(); err != nil {
		t.Fatal(err)
	}

	err = ask(f.world(dir, f.child(root, 60)), nil, "task t", false, out, func() error {
		v, err := look(f.world(dir, i))
		if err != nil {
			return err
		}
		if len(v.asking) != 0 || len(v.blockers) != 0 {
			t.Errorf("asking = %q, blockers = %q; want nothing from a confirmation outside a deploy", v.asking, names(v.blockers))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestOwnerWithARunningStepKeepsTheSlot: the owner asking while a step of
// it runs keeps its slot and says so.
func TestOwnerWithARunningStepKeepsTheSlot(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	root := id(1)
	owner := f.child(root, 10)
	i := f.child(root, 50)
	out := &lines{}
	slot := testSlot(f, dir, owner, "/src/projectA", out)
	if err := slot.Ensure(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	err := ask(f.world(dir, owner), slot, "task deps", true, out, func() error {
		v, err := look(f.world(dir, i))
		if err != nil {
			return err
		}
		if !slot.Held() || !slices.Equal(names(v.blockers), []string{"/src/projectA"}) {
			t.Errorf("held %t, blockers %q; want the slot kept", slot.Held(), names(v.blockers))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := "graft: task deps: the deploy keeps installs waiting while it asks: a step of it runs\n"; !strings.Contains(out.String(), want) {
		t.Errorf("output = %q, want %q", out.String(), want)
	}
}

// TestLongWaitNamesTheHolder: each long wait says again, every interval,
// what it waits for: the install the deploy, the deploy the install.
func TestLongWaitNamesTheHolder(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	root := id(1)
	y, i := f.child(root, 10), f.child(root, 20)
	_, releaseY := slotFor(t, f, dir, y, "/src/projectY")
	out := &lines{}
	still := out.on("graft: install: still waiting for deploy: project /src/projectY target test, waited ")
	done := make(chan installResult, 1)
	go func() {
		release, err := waitForOthers(t.Context(), f.world(dir, i), pollEvery, out, "/bin/tool", nil)
		done <- installResult{release, err}
	}()
	await(t, still, "the install's repeated line")
	if err := releaseY(); err != nil {
		t.Fatal(err)
	}
	release := finished(t, done, "install")
	slotOut := &lines{}
	slot := testSlot(f, dir, f.child(root, 30), "/src/projectD", slotOut)
	slot.interval = pollEvery
	stillDeploy := slotOut.on("graft: still waiting for install to finish replacing /bin/tool, waited ")
	entered := entering(t.Context(), slot)
	await(t, stillDeploy, "the deploy's repeated line")
	if err := release(); err != nil {
		t.Fatal(err)
	}
	enteredOK(t, entered)
}

// lockedChild runs a process that holds path locked (exclusively or
// shared) and returns once it does; it is the test's own child.
func lockedChild(t *testing.T, path string, exclusive bool) *exec.Cmd {
	t.Helper()
	open, mode := `exec 9<"$1"`, "-s"
	if exclusive {
		open, mode = `exec 9>"$1"`, "-x"
	}
	cmd := exec.Command("sh", "-c", open+` && flock `+mode+` 9 && echo locked && exec sleep 600`, "sh", path)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = akitproc.StopCmd(cmd, 0, syscall.SIGKILL) })
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || line != "locked\n" {
		t.Fatalf("the child did not lock %s: %q, %v", path, line, err)
	}
	return cmd
}

// TestKilledInstallFreesTheGate: the gate of an install killed while it
// writes is free; the deploy waiting for it goes on.
func TestKilledInstallFreesTheGate(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	writer := lockedChild(t, gatePath(dir), true)
	out := &lines{}
	waiting := out.on("graft: waiting for install to finish replacing")
	slot := testSlot(f, dir, f.child(id(1), 10), "/src/projectD", out)
	entered := entering(t.Context(), slot)
	await(t, waiting, "the deploy's wait for the writing install")
	notYet(t, entered, "the deploy entered during the write")
	if _, err := akitproc.StopCmd(writer, 0, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	enteredOK(t, entered)
}

// TestKilledWaiterLeavesNoEdge: the note of a waiting install that was
// killed makes no edge: its deploy is waited for again.
func TestKilledWaiterLeavesNoEdge(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	root := id(1)
	a, y := f.child(root, 10), f.child(root, 30)
	i, k := f.child(a, 11), f.child(y, 31)
	nameA, _ := slotFor(t, f, dir, a, "/src/projectA")
	slotFor(t, f, dir, y, "/src/projectY")
	data, err := json.Marshal(iwaitData{Proc: k, What: "/bin/other", Waits: []string{nameA}})
	if err != nil {
		t.Fatal(err)
	}
	note := filepath.Join(dir, "iwait.killed.reserve")
	if err := os.WriteFile(note, data, 0o600); err != nil {
		t.Fatal(err)
	}
	waiter := lockedChild(t, note, false)
	v, err := look(f.world(dir, i))
	if err != nil {
		t.Fatal(err)
	}
	if got := names(v.cycled); !slices.Equal(got, []string{"/src/projectY"}) {
		t.Fatalf("cycled = %q; want Y gone past while its install waits", got)
	}
	if _, err := akitproc.StopCmd(waiter, 0, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if v, err = look(f.world(dir, i)); err != nil {
		t.Fatal(err)
	}
	if got := names(v.blockers); !slices.Equal(got, []string{"/src/projectY"}) || len(v.cycled) != 0 {
		t.Errorf("blockers = %q, cycled = %q; want Y waited for once its install is gone", got, names(v.cycled))
	}
}

// oldMark is an older graft's live mark.
func oldMark(t *testing.T, dir, pattern string, row any) func() error {
	t.Helper()
	data, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	release, err := lock.Reserve(dir, pattern, data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = release() })
	return release
}

// TestLegacyConfirmMarkerIsPassed: an older deploy asking a person (its
// confirm mark) is not waited for, and said so once.
func TestLegacyConfirmMarkerIsPassed(t *testing.T) {
	t.Setenv(Env, "")
	dir, f := t.TempDir(), newTree()
	base := time.Now()
	oldMark(t, dir, oldDeployPattern, Deployment{Project: "/src/projectL", Target: "prod", Started: base})
	oldMark(t, dir, confirmPattern, confirmation{Chain: []string{Identity("/src/projectL", "prod")}, Since: base.Add(time.Second)})
	out := &lines{}
	release, err := waitForOthers(t.Context(), f.world(dir, f.child(id(1), 50)), time.Minute, out, "/bin/tool", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(out.String(), "graft: install: not waiting for deploy: project /src/projectL target prod: it waits for a person to confirm it\n"); got != 1 {
		t.Errorf("output = %q, want the line once", out.String())
	}
}

// TestLegacyOwnMarkerIsSkippedByEnv: an install run inside an older deploy
// (its name in Env) goes past that deploy's mark; any other install waits.
func TestLegacyOwnMarkerIsSkippedByEnv(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	oldMark(t, dir, oldDeployPattern, Deployment{Project: "/src/projectL", Target: "prod", Started: time.Now()})
	t.Setenv(Env, ChildIdentity("", "/src/projectL", "prod"))
	w := f.world(dir, f.child(id(1), 50))
	v, err := look(w)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.oldWaiting) != 0 {
		t.Errorf("an install inside the older deploy waits for it: %+v", v.oldWaiting)
	}
	t.Setenv(Env, "")
	if v, err = look(f.world(dir, w.self)); err != nil {
		t.Fatal(err)
	}
	if len(v.oldWaiting) != 1 {
		t.Errorf("waiting = %+v, want the older deploy", v.oldWaiting)
	}
}

// TestLegacyConfirmedDeployWaitsForTheNewInstall: a writing install holds
// the older graft's install mark, which an older deploy waits for once
// confirmed; the mark comes before the final look, so an older deploy
// marking itself at that moment is waited for, and the mark is let go.
func TestLegacyConfirmedDeployWaitsForTheNewInstall(t *testing.T) {
	t.Setenv(Env, "")
	dir, f := t.TempDir(), newTree()
	w := f.world(dir, f.child(id(1), 50))
	var late func() error
	var once sync.Once
	saved := afterGate
	t.Cleanup(func() { afterGate = saved })
	afterGate = func() {
		once.Do(func() {
			data, err := json.Marshal(Deployment{Project: "/src/projectL", Target: "prod", Started: time.Now()})
			if err == nil {
				late, err = lock.Reserve(dir, oldDeployPattern, data)
			}
			if err != nil {
				t.Error(err)
			}
		})
	}
	out := &lines{}
	waiting := out.on("graft: install: waiting for deploy: project /src/projectL target prod\n")
	done := startInstall(t.Context(), w, out, "/bin/tool")
	await(t, waiting, "the install's wait for the older deploy")
	if whats, err := replacing(dir); err != nil || len(whats) != 0 {
		t.Errorf("replacing = %q, %v; want no mark while the install waits", whats, err)
	}
	if err := late(); err != nil {
		t.Fatal(err)
	}
	release := finished(t, done, "install")
	if whats, err := replacing(dir); err != nil || !slices.Equal(whats, []string{"/bin/tool"}) {
		t.Errorf("replacing = %q, %v; want the install's mark while it writes", whats, err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if whats, err := replacing(dir); err != nil || len(whats) != 0 {
		t.Errorf("replacing = %q, %v; want no mark after the write", whats, err)
	}
}

func TestAwaitsPerson(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	outer := Deployment{Project: "/src/projectA", Target: "prod", Started: base}
	inner := Deployment{Project: "/src/projectB", Target: "test", Started: base.Add(time.Second)}
	old := Deployment{Project: "/src/projectC", Target: "prod"}
	mark := confirmation{Chain: []string{Identity(outer.Project, outer.Target), Identity(inner.Project, inner.Target), Identity(old.Project, old.Target)}, Since: base.Add(2 * time.Second)}
	for _, tc := range []struct {
		name string
		row  Deployment
		want bool
	}{
		{"the outer deployment of the chain", outer, true},
		{"the inner deployment of the chain", inner, true},
		{"the same start as the mark", Deployment{Project: outer.Project, Target: outer.Target, Started: mark.Since}, true},
		{"a marker without a start", old, true},
		{"a later deployment of the same target", Deployment{Project: outer.Project, Target: outer.Target, Started: base.Add(3 * time.Second)}, false},
		{"a deployment outside the chain", Deployment{Project: "/src/projectD", Target: "prod", Started: base}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := awaitsPerson(tc.row, []confirmation{mark}); got != tc.want {
				t.Errorf("awaitsPerson = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestWaitForOthersReportsOneIntervalAfterManyPolls(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	root := id(1)
	_, release := slotFor(t, f, dir, f.child(root, 10), "/src/projectA")
	const hold = 650 * time.Millisecond
	time.AfterFunc(hold, func() {
		if err := release(); err != nil {
			t.Error(err)
		}
	})
	var intervals []time.Duration
	var output bytes.Buffer
	replacing, err := waitForOthers(context.Background(), f.world(dir, f.child(root, 20)), 200*time.Millisecond, &output, "/bin/tool", func(start, end time.Time) {
		intervals = append(intervals, end.Sub(start))
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := replacing(); err != nil {
		t.Fatal(err)
	}
	if len(intervals) != 1 {
		t.Fatalf("reported %d wait intervals, want one: %v", len(intervals), intervals)
	}
	var reported time.Duration
	for line := range strings.SplitSeq(output.String(), "\n") {
		if !strings.Contains(line, "still waiting for deploy") {
			continue
		}
		_, value, ok := strings.Cut(line, "waited ")
		if ok {
			fields := strings.Fields(value)
			if len(fields) > 0 {
				reported, err = time.ParseDuration(fields[0])
				if err == nil {
					break
				}
			}
		}
	}
	if reported < 200*time.Millisecond {
		t.Errorf("reported wait = %s; want at least 200ms in %q", reported, output.String())
	}
	if intervals[0] < hold-50*time.Millisecond || intervals[0] > hold+300*time.Millisecond {
		t.Errorf("reported wait = %s, want about %s", intervals[0], hold)
	}
}

func TestWaitForOthersHonorsContextCancellation(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	root := id(1)
	slotFor(t, f, dir, f.child(root, 10), "/src/projectA")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		_, err := waitForOthers(ctx, f.world(dir, f.child(root, 20)), time.Minute, waitStartedWriter{started}, "/bin/tool", nil)
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("deploy wait did not report that it started")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("wait cancellation error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("deploy wait did not stop on cancellation")
	}
}

type waitStartedWriter struct{ started chan<- struct{} }

func (w waitStartedWriter) Write(p []byte) (int, error) {
	select {
	case w.started <- struct{}{}:
	default:
	}
	return len(p), nil
}

// TestGateIsFreeWhileTheInstallWaits: nothing of a waiting install shuts
// the gate; the gate is a plain lock file a deploy takes shared.
func TestGateIsFreeWhileTheInstallWaits(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	root := id(1)
	_, releaseY := slotFor(t, f, dir, f.child(root, 10), "/src/projectY")
	out := &lines{}
	waiting := out.on("graft: install: waiting for deploy: project /src/projectY target test\n")
	done := startInstall(t.Context(), f.world(dir, f.child(root, 20)), out, "/bin/tool")
	await(t, waiting, "the install's wait")
	fl := flock.New(gatePath(dir))
	ok, err := fl.TryRLock()
	if err != nil || !ok {
		t.Fatalf("the gate is shut while the install waits (%t, %v)", ok, err)
	}
	if err := errors.Join(fl.Unlock(), releaseY()); err != nil {
		t.Fatal(err)
	}
	if err := finished(t, done, "install")(); err != nil {
		t.Fatal(err)
	}
}

// TestSlotTakenBeforeTheGateIsWaitedFor: a deploy that took its slot after
// the install's last look without the gate, just before the install took
// the gate, is seen by the look under the gate: the install lets the gate go
// and waits for it.
func TestSlotTakenBeforeTheGateIsWaitedFor(t *testing.T) {
	dir, f := t.TempDir(), newTree()
	root := id(1)
	late := f.child(root, 30)
	var releaseLate func() error
	var once sync.Once
	saved := afterGate
	t.Cleanup(func() { afterGate = saved })
	afterGate = func() {
		once.Do(func() {
			data, err := json.Marshal(slotData{Project: "/src/projectLate", Target: "test", Owner: late, Since: time.Now()})
			if err == nil {
				releaseLate, err = lock.Reserve(dir, slotPattern, data)
			}
			if err != nil {
				t.Error(err)
			}
		})
	}
	out := &lines{}
	waiting := out.on("graft: install: waiting for deploy: project /src/projectLate target test\n")
	done := startInstall(t.Context(), f.world(dir, f.child(root, 50)), out, "/bin/tool")
	await(t, waiting, "the install's wait for the late deploy")
	fl := flock.New(gatePath(dir))
	ok, err := fl.TryRLock()
	if err != nil || !ok {
		t.Fatalf("the install kept the gate while it waits (%t, %v)", ok, err)
	}
	if err := errors.Join(fl.Unlock(), releaseLate()); err != nil {
		t.Fatal(err)
	}
	if err := finished(t, done, "install")(); err != nil {
		t.Fatal(err)
	}
}

// transition is an older graft's deploy A running an install of this graft
// (A in its Env) and a deploy B of this graft holding a slot, its install
// under it: install A waits for B's slot, install B for A's older mark.
type transition struct {
	dir, slotB string
	f          *tree
	a, b       world
	markA      func() error
	slotEnd    func() error
}

func newTransition(t *testing.T) transition {
	t.Helper()
	t.Setenv(Env, "")
	dir, f := t.TempDir(), newTree()
	root := id(1)
	tr := transition{dir: dir, f: f}
	tr.markA = oldMark(t, dir, oldDeployPattern, Deployment{Project: "/src/projectA", Target: "prod", Started: time.Now()})
	ownerB := f.child(root, 20)
	tr.slotB, tr.slotEnd = slotFor(t, f, dir, ownerB, "/src/projectB")
	tr.a = f.world(dir, f.child(f.child(root, 10), 11))
	tr.a.env = ChildIdentity("", "/src/projectA", "prod")
	tr.b = f.world(dir, f.child(ownerB, 21))
	// A deploy of this graft still names itself in Env for an older install.
	tr.b.env = ChildIdentity("", "/src/projectB", "test")
	return tr
}

// TestTransitionCycleThroughAnOlderDeploy: install B goes past older deploy
// A, whose install waits for B, and says so; install A then still waits for
// B's slot until it ends. An older deploy whose install does not wait is
// waited for.
func TestTransitionCycleThroughAnOlderDeploy(t *testing.T) {
	tr := newTransition(t)
	installA := &iwaitNote{w: tr.a, what: "/bin/toolA"}
	vA, err := look(tr.a)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(vA.blockers); !slices.Equal(got, []string{"/src/projectB"}) {
		t.Fatalf("install A waits for %q, want B's slot", got)
	}
	if err := installA.publish(vA.foreign, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = installA.drop() })

	// Install B waiting names A in its note: install A sees the cycle too.
	vB, err := look(tr.b)
	if err != nil {
		t.Fatal(err)
	}
	installB := &iwaitNote{w: tr.b, what: "/bin/toolB"}
	if err := installB.publish(vB.foreign, false); err != nil {
		t.Fatal(err)
	}
	if vA, err = look(tr.a); err != nil {
		t.Fatal(err)
	}
	if got := names(vA.cycled); !slices.Equal(got, []string{"/src/projectB"}) || len(vA.blockers) != 0 {
		t.Errorf("install A: cycled = %q, blockers = %q; want B gone past while B's install waits for A", got, names(vA.blockers))
	}
	if err := installB.drop(); err != nil {
		t.Fatal(err)
	}

	out := &lines{}
	release := finished(t, startInstall(t.Context(), tr.b, out, "/bin/toolB"), "install B")
	if !strings.Contains(out.String(), "graft: install: not waiting for deploy: project /src/projectA target prod: its install waits for this deploy\n") {
		t.Errorf("install B does not say why it goes past A:\n%s", out)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}

	stillA := &lines{}
	waitingB := stillA.on("graft: install: waiting for deploy: project /src/projectB target test\n")
	doneA := startInstall(t.Context(), tr.a, stillA, "/bin/toolA")
	await(t, waitingB, "install A's wait for B")
	notYet(t, doneA, "install A wrote under B's running steps")
	if err := tr.slotEnd(); err != nil {
		t.Fatal(err)
	}
	if err := finished(t, doneA, "install A")(); err != nil {
		t.Fatal(err)
	}

	if err := installA.drop(); err != nil {
		t.Fatal(err)
	}
	if vB, err = look(tr.b); err != nil {
		t.Fatal(err)
	}
	if len(vB.oldWaiting) != 1 || len(vB.oldCycled) != 0 {
		t.Errorf("waiting = %+v, cycled = %+v; want A waited for once its install is gone", vB.oldWaiting, vB.oldCycled)
	}
}

// TestTransitionChainsInstallingAtOnce: both installs run at once, in either
// order; each deploy ends after its install, and both get through.
func TestTransitionChainsInstallingAtOnce(t *testing.T) {
	for range 5 {
		tr := newTransition(t)
		type result struct {
			name string
			installResult
		}
		results := make(chan result, 2)
		for name, w := range map[string]world{"A": tr.a, "B": tr.b} {
			go func() {
				release, err := waitForOthers(t.Context(), w, time.Minute, io.Discard, "/bin/tool"+name, nil)
				results <- result{name, installResult{release, err}}
			}()
		}
		ends := map[string]func() error{"A": tr.markA, "B": tr.slotEnd}
		for range 2 {
			select {
			case r := <-results:
				if r.err != nil {
					t.Fatalf("install %s: %v", r.name, r.err)
				}
				if err := errors.Join(r.release(), ends[r.name]()); err != nil {
					t.Fatal(err)
				}
			case <-time.After(hang):
				t.Fatal("the installs of the older and the newer deploy stand on each other")
			}
		}
	}
}
