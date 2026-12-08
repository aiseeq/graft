// Package deploystate keeps graft install from replacing binaries under the
// steps of a running deploy on this machine, with locks the kernel drops
// when their process dies.
//
// gate.lock: an install holds it exclusively while it writes, here and on
// its hosts, and waits for nothing meanwhile; a deploy holds it shared for
// the moment it takes its slot. slot.*.lock: a top-level deploy holds one
// while its steps run (Slot). iwait.*.reserve: an install waiting for slots
// names the slots it waits for; an install inside a deploy goes past a slot
// whose own waiting install waits, through such installs, for this deploy,
// since that one cannot move before this one ends. A deploy of the graft
// before the slots takes part as well: an install in it names it from Env
// in its note. A process is in a deploy
// when the slot's owner is the process or one of its ancestors.
package deploystate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/gofrs/flock"
)

const (
	directory    = "deploys"
	gateName     = "gate.lock"
	slotPattern  = "slot.*.lock"
	iwaitPattern = "iwait.*.reserve"
	askPattern   = "ask.*.reserve"
	// pollEvery is how often a wait looks again.
	pollEvery = 50 * time.Millisecond
)

func CacheDir() (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("getting user cache directory: %w", err)
	}
	return filepath.Join(cache, "graft", directory), nil
}

func gatePath(dir string) string { return filepath.Join(dir, gateName) }

type slotData struct {
	Project string    `json:"project"`
	Target  string    `json:"target"`
	Owner   procID    `json:"owner"`
	Since   time.Time `json:"since"`
}

type slotRow struct {
	name string
	slotData
}

func (s slotRow) describe() string { return fmt.Sprintf("project %s target %s", s.Project, s.Target) }

// iwaitData is an install waiting for slots: Waits are the other deploys'
// slots it has not gone past by itself, and the older graft's deploys by
// oldNode; Old names the older deploys it runs in (Env); Gate that it waits
// for the gate.
type iwaitData struct {
	Proc  procID   `json:"proc"`
	What  string   `json:"what"`
	Waits []string `json:"waits"`
	Old   []string `json:"old,omitempty"`
	Gate  bool     `json:"gate"`
}

// askData is a process asking a person to confirm What; Project and Target
// name its deploy, empty outside one.
type askData struct {
	Proc    procID `json:"proc"`
	Project string `json:"project"`
	Target  string `json:"target"`
	What    string `json:"what"`
}

func readSlots(dir string) ([]slotRow, error) {
	files, err := lock.LiveDataRaw(dir, slotPattern)
	if err != nil {
		return nil, fmt.Errorf("checking running deploys: %w", err)
	}
	rows := make([]slotRow, 0, len(files))
	for _, file := range files {
		row := slotRow{name: filepath.Base(file.Path)}
		if json.Unmarshal(file.Data, &row.slotData) != nil || row.Project == "" {
			// Unreadable, it is waited for as another deploy's.
			row.slotData = slotData{Project: "unknown (" + file.Path + ")", Target: "unknown"}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func readIwaits(dir string) ([]iwaitData, error) {
	files, err := lock.LiveDataRaw(dir, iwaitPattern)
	if err != nil {
		return nil, fmt.Errorf("checking waiting installs: %w", err)
	}
	var rows []iwaitData
	for _, file := range files {
		var row iwaitData
		if json.Unmarshal(file.Data, &row) == nil {
			rows = append(rows, row)
		}
	}
	return rows, nil
}

func readAsks(dir string) ([]askData, error) {
	files, err := lock.LiveDataRaw(dir, askPattern)
	if err != nil {
		return nil, fmt.Errorf("checking confirmations: %w", err)
	}
	var rows []askData
	for _, file := range files {
		var row askData
		if json.Unmarshal(file.Data, &row) == nil {
			rows = append(rows, row)
		}
	}
	return rows, nil
}

// Slot is a top-level deploy's hold on the machine while its steps run.
// Ensure takes it before each step; a deploy inside another one takes none,
// its outer deploy's covers it.
type Slot struct {
	mu              sync.Mutex
	project, target string
	interval        time.Duration
	stderr          io.Writer
	release         func() error
	// asked is set by a confirmation the slot was let go for: the next wait
	// for an install says the person confirmed.
	asked bool
	// ended is set once the deploy's steps are over (EndSteps).
	ended bool
	// world is the machine; tests give their own.
	world func() (world, error)
}

// NewSlot is the slot of a deploy of project to target; interval is how
// often a long wait says so again.
func NewSlot(project, target string, interval time.Duration, stderr io.Writer) *Slot {
	return &Slot{project: project, target: target, interval: interval, stderr: stderr, world: realWorld}
}

// Ensure holds the slot unless it is held or a deploy this process runs in
// holds one. Taking it waits, with no time limit, for an install writing
// binaries; waited gets that interval.
func (s *Slot) Ensure(ctx context.Context, waited func(start, end time.Time)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.release != nil || s.ended {
		return nil
	}
	w, err := s.world()
	if err != nil {
		return err
	}
	rows, err := readSlots(w.dir)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if w.descends(w.self, row.Owner) {
			return nil
		}
	}
	prefix := "graft: waiting for install to finish replacing"
	if s.asked {
		prefix = "graft: confirmed; waiting for install to finish replacing"
	}
	release, err := hold(ctx, w, s.project, s.target, w.self, s.interval, s.stderr, prefix, waited)
	if err != nil {
		return err
	}
	s.release, s.asked = release, false
	return nil
}

// Release lets the slot go; the next Ensure takes it again.
func (s *Slot) Release() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.releaseLocked()
}

func (s *Slot) releaseLocked() error {
	if s.release == nil {
		return nil
	}
	err := s.release()
	s.release = nil
	if err != nil {
		return fmt.Errorf("releasing the deploy slot: %w", err)
	}
	return nil
}

// EndSteps lets the slot go for good: the deploy's steps are over, and what
// it does after them (recording the deployed commit) keeps no install
// waiting.
func (s *Slot) EndSteps() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ended = true
	return s.releaseLocked()
}

// Held tells whether the slot is held.
func (s *Slot) Held() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.release != nil
}

// hold enters the gate shared, which waits for an install writing, takes a
// slot owned by owner and leaves the gate.
func hold(ctx context.Context, w world, project, target string, owner procID, interval time.Duration, stderr io.Writer, prefix string, waited func(start, end time.Time)) (func() error, error) {
	gate, err := enterGate(ctx, w.dir, interval, stderr, prefix, waited)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(slotData{Project: project, Target: target, Owner: owner, Since: time.Now()})
	if err != nil {
		return nil, errors.Join(fmt.Errorf("encoding the deploy slot: %w", err), gate.Unlock())
	}
	release, err := lock.Reserve(w.dir, slotPattern, data)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("taking the deploy slot: %w", err), gate.Unlock())
	}
	if err := gate.Unlock(); err != nil {
		return nil, errors.Join(fmt.Errorf("leaving the install gate: %w", err), release())
	}
	return release, nil
}

// enterGate takes the gate shared, waiting while an install writes.
func enterGate(ctx context.Context, dir string, interval time.Duration, stderr io.Writer, prefix string, waited func(start, end time.Time)) (*flock.Flock, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("creating %s: %w", dir, err)
	}
	if interval <= 0 {
		interval = time.Minute
	}
	path := gatePath(dir)
	fl := flock.New(path)
	var start, next time.Time
	var shown string
	defer func() {
		if waited != nil && !start.IsZero() {
			waited(start, time.Now())
		}
	}()
	for {
		ok, err := fl.TryRLock()
		if err != nil {
			return nil, fmt.Errorf("entering the install gate: %w", err)
		}
		if ok {
			return fl, nil
		}
		whats, err := replacing(dir)
		if err != nil {
			return nil, err
		}
		name := strings.Join(whats, "; ")
		if name == "" {
			name = "(" + lock.Describe(path) + ")"
		}
		now := time.Now()
		if start.IsZero() {
			start, next = now, now.Add(interval)
		}
		if name != shown {
			fmt.Fprintf(stderr, "%s %s\n", prefix, name)
			shown = name
		}
		if !now.Before(next) {
			fmt.Fprintf(stderr, "graft: still waiting for install to finish replacing %s, waited %s\n", name, now.Sub(start).Round(time.Millisecond))
			next = now.Add(interval)
		}
		if err := pause(ctx); err != nil {
			return nil, err
		}
	}
}

func pause(ctx context.Context) error {
	timer := time.NewTimer(pollEvery)
	select {
	case <-ctx.Done():
		timer.Stop()
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Register holds a slot for project and target owned by this process until
// release: a running deploy, for tests and tools. A deploy uses Slot.
func Register(ctx context.Context, project, target string) (func() error, error) {
	w, err := realWorld()
	if err != nil {
		return nil, err
	}
	return hold(ctx, w, project, target, w.self, time.Minute, os.Stderr, "graft: waiting for install to finish replacing", nil)
}

// RegisterAs is Register with the slot owned by process pid: a deploy of
// another process, for tests that run install in this one or its children.
func RegisterAs(ctx context.Context, pid int, project, target string) (func() error, error) {
	w, err := realWorld()
	if err != nil {
		return nil, err
	}
	owner, err := processID(pid)
	if err != nil {
		return nil, fmt.Errorf("reading process %d: %w", pid, err)
	}
	return hold(ctx, w, project, target, owner, time.Minute, os.Stderr, "graft: waiting for install to finish replacing", nil)
}

// Ask runs confirm, which waits for a person (a sudo password, a finger on
// the reader), and says so to the installs waiting meanwhile. slot is the
// deploy's, nil outside a deploy. A top-level deploy that holds its slot
// and runs no step (stepsRunning false: its earlier steps ended, its next
// has not begun) lets the slot go while it asks, so the person keeps no
// install waiting; its next step takes it again (Ensure). Asking with a
// step running keeps the slot: the step may run binaries after the answer.
func Ask(slot *Slot, what string, stepsRunning bool, stderr io.Writer, confirm func() error) error {
	w, err := realWorld()
	if err != nil {
		return err
	}
	return ask(w, slot, what, stepsRunning, stderr, confirm)
}

func ask(w world, slot *Slot, what string, stepsRunning bool, stderr io.Writer, confirm func() error) error {
	note := askData{Proc: w.self, What: what}
	if slot != nil {
		note.Project, note.Target = slot.project, slot.target
		slot.mu.Lock()
		var err error
		if slot.release != nil && stepsRunning {
			fmt.Fprintf(stderr, "graft: %s: the deploy keeps installs waiting while it asks: a step of it runs\n", what)
		} else {
			err = slot.releaseLocked()
		}
		slot.mu.Unlock()
		if err != nil {
			return err
		}
	}
	data, err := json.Marshal(note)
	if err != nil {
		return fmt.Errorf("encoding the confirmation note: %w", err)
	}
	release, err := lock.Reserve(w.dir, askPattern, data)
	if err != nil {
		return fmt.Errorf("noting the confirmation: %w", err)
	}
	err = confirm()
	if releaseErr := release(); releaseErr != nil {
		err = errors.Join(err, fmt.Errorf("removing the confirmation note: %w", releaseErr))
	}
	if err == nil && slot != nil {
		// The next wait for an install says the person confirmed.
		slot.mu.Lock()
		slot.asked = slot.release == nil
		slot.mu.Unlock()
	}
	return err
}

// view is one look at the machine from an install.
type view struct {
	// blockers are other deploys' slots the install waits for; cycled
	// those whose own waiting install waits for this install's deploy.
	blockers, cycled []slotRow
	// foreign names every other deploy's slot and, by oldNode, every older
	// deploy the install would wait for: the waits of its note.
	foreign []string
	// asking are deploys asking a person with no slot held; inside maps a
	// blocker's slot to what asks a person within it.
	asking []string
	inside map[string][]string
	// oldWaiting, oldCycled and oldConfirming are an older graft's deploys,
	// sorted as blockers, cycled and asking.
	oldWaiting, oldCycled, oldConfirming []Deployment
}

func look(w world) (view, error) {
	slots, err := readSlots(w.dir)
	if err != nil {
		return view{}, err
	}
	iwaits, err := readIwaits(w.dir)
	if err != nil {
		return view{}, err
	}
	asks, err := readAsks(w.dir)
	if err != nil {
		return view{}, err
	}
	var v view
	oldOwn, oldPend, oldConfirming, err := oldPending(w.dir, w.env)
	if err != nil {
		return view{}, err
	}
	v.oldConfirming = oldConfirming
	own := map[string]bool{}
	for _, s := range slots {
		if w.descends(w.self, s.Owner) {
			own[s.name] = true
		}
	}
	// An older deploy has no owner process: an install runs in it by Env.
	for _, identity := range oldOwn {
		own[oldNode(identity)] = true
	}
	edges := waitEdges(w, slots, iwaits)
	for _, s := range slots {
		if own[s.name] {
			continue
		}
		v.foreign = append(v.foreign, s.name)
		// An install outside any deploy has no own slot: no path ends there.
		if reaches(edges, s.name, own) {
			v.cycled = append(v.cycled, s)
		} else {
			v.blockers = append(v.blockers, s)
		}
	}
	for _, d := range oldPend {
		node := oldNode(Identity(d.Project, d.Target))
		v.foreign = append(v.foreign, node)
		if reaches(edges, node, own) {
			v.oldCycled = append(v.oldCycled, d)
		} else {
			v.oldWaiting = append(v.oldWaiting, d)
		}
	}
	v.asking, v.inside = asking(w, slots, own, asks)
	return v, nil
}

// waitEdges leads from a deploy to what a waiting install run in it waits
// for: from a slot whose owner the install descends from, and from an older
// deploy named in the install's Env. Only an install that waits is an edge:
// it cannot get past the gate while this install writes, so its deploy
// stands meanwhile.
func waitEdges(w world, slots []slotRow, iwaits []iwaitData) map[string][]string {
	edges := map[string][]string{}
	for _, k := range iwaits {
		if k.Proc == w.self {
			continue
		}
		lineage := w.lineage(k.Proc)
		for _, s := range slots {
			if s.Owner.PID != 0 && slices.Contains(lineage, s.Owner) {
				edges[s.name] = append(edges[s.name], k.Waits...)
			}
		}
		for _, identity := range k.Old {
			edges[oldNode(identity)] = append(edges[oldNode(identity)], k.Waits...)
		}
	}
	return edges
}

// asking sorts the confirmations: a deploy asking with no slot held, and
// what asks inside another deploy's slot.
func asking(w world, slots []slotRow, own map[string]bool, asks []askData) (outside []string, inside map[string][]string) {
	inside = map[string][]string{}
	for _, a := range asks {
		var in *slotRow
		for i := range slots {
			if w.descends(a.Proc, slots[i].Owner) {
				in = &slots[i]
				break
			}
		}
		switch {
		case in == nil && a.Project != "":
			outside = append(outside, fmt.Sprintf("project %s target %s", a.Project, a.Target))
		case in != nil && !own[in.name]:
			what := a.What
			if a.Project != "" {
				// A deploy nested in the slot's: its own project.
				what = fmt.Sprintf("%s (project %s)", a.What, a.Project)
			}
			inside[in.name] = append(inside[in.name], what)
		}
	}
	return outside, inside
}

// reaches tells whether a path of edges leads from start to a slot of own.
func reaches(edges map[string][]string, start string, own map[string]bool) bool {
	seen := map[string]bool{start: true}
	queue := []string{start}
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		for _, to := range edges[next] {
			if own[to] {
				return true
			}
			if !seen[to] {
				seen[to] = true
				queue = append(queue, to)
			}
		}
	}
	return false
}

func (v view) waiting() []string {
	var names []string
	for _, s := range v.blockers {
		names = append(names, s.describe())
	}
	for _, d := range v.oldWaiting {
		names = append(names, fmt.Sprintf("project %s target %s", d.Project, d.Target))
	}
	return sortedUnique(names)
}

func sortedUnique(names []string) []string {
	sort.Strings(names)
	return slices.Compact(names)
}

// iwaitNote is the waiting install's live note; a change is a new note
// taken before the old one goes, so another install always sees one.
type iwaitNote struct {
	w       world
	what    string
	data    []byte
	release func() error
}

func (n *iwaitNote) publish(waits []string, gate bool) error {
	waits = sortedUnique(slices.Clone(waits))
	var chain []string
	if n.w.env != "" {
		chain = strings.Split(n.w.env, ",")
	}
	data, err := json.Marshal(iwaitData{Proc: n.w.self, What: n.what, Waits: waits, Old: chain, Gate: gate})
	if err != nil {
		return fmt.Errorf("encoding the install wait note: %w", err)
	}
	if n.release != nil && bytes.Equal(data, n.data) {
		return nil
	}
	release, err := lock.Reserve(n.w.dir, iwaitPattern, data)
	if err != nil {
		return fmt.Errorf("noting the install wait: %w", err)
	}
	old := n.release
	n.release, n.data = release, data
	if old != nil {
		return old()
	}
	return nil
}

func (n *iwaitNote) drop() error {
	if n.release == nil {
		return nil
	}
	err := n.release()
	n.release = nil
	return err
}

// reporter says what an install waits for, each line once until it changes.
type reporter struct {
	stderr                              io.Writer
	interval                            time.Duration
	start, next                         time.Time
	waiting, asking, cycled, insideLine string
}

func (r *reporter) passed(v view) {
	asking := v.asking
	for _, d := range v.oldConfirming {
		asking = append(asking, fmt.Sprintf("project %s target %s", d.Project, d.Target))
	}
	if names := strings.Join(sortedUnique(asking), "; "); names != "" && names != r.asking {
		fmt.Fprintf(r.stderr, "graft: install: not waiting for deploy: %s: it waits for a person to confirm it\n", names)
		r.asking = names
	}
	var cycled []string
	for _, s := range v.cycled {
		cycled = append(cycled, s.describe())
	}
	for _, d := range v.oldCycled {
		cycled = append(cycled, fmt.Sprintf("project %s target %s", d.Project, d.Target))
	}
	if names := strings.Join(sortedUnique(cycled), "; "); names != "" && names != r.cycled {
		fmt.Fprintf(r.stderr, "graft: install: not waiting for deploy: %s: its install waits for this deploy\n", names)
		r.cycled = names
	}
}

func (r *reporter) wait(v view) {
	r.passed(v)
	now := time.Now()
	if r.start.IsZero() {
		r.start, r.next = now, now.Add(r.interval)
	}
	names := strings.Join(v.waiting(), "; ")
	if names != r.waiting {
		fmt.Fprintf(r.stderr, "graft: install: waiting for deploy: %s\n", names)
		r.waiting = names
	}
	var inside []string
	for _, s := range v.blockers {
		for _, what := range sortedUnique(v.inside[s.name]) {
			inside = append(inside, fmt.Sprintf("%s waits for a person to confirm it inside a step of deploy %s", what, s.describe()))
		}
	}
	if line := strings.Join(inside, "; "); line != "" && line != r.insideLine {
		fmt.Fprintf(r.stderr, "graft: install: %s\n", line)
		r.insideLine = line
	}
	if !now.Before(r.next) {
		fmt.Fprintf(r.stderr, "graft: install: still waiting for deploy: %s, waited %s\n", names, now.Sub(r.start).Round(time.Millisecond))
		r.next = now.Add(r.interval)
	}
}

// WaitForOthers waits, holding nothing, until every other deploy's slot is
// gone or stands waiting for this one, then takes the gate exclusively and
// returns: the caller writes here and on its hosts and calls release. Under
// the gate no deploy takes a slot, so the look that lets the install go is
// made under it, twice. waited gets the interval spent waiting for deploys.
// The wait has no time limit; every interval it names what it waits for.
func WaitForOthers(ctx context.Context, interval time.Duration, stderr io.Writer, what string, waited func(time.Time, time.Time)) (release func() error, err error) {
	w, err := realWorld()
	if err != nil {
		return nil, err
	}
	return waitForOthers(ctx, w, interval, stderr, what, waited)
}

// afterGate runs once the install holds the gate, before its final look: a
// test starts a deploy there.
var afterGate = func() {}

func waitForOthers(ctx context.Context, w world, interval time.Duration, stderr io.Writer, what string, waited func(time.Time, time.Time)) (release func() error, err error) {
	if interval <= 0 {
		interval = time.Minute
	}
	note := &iwaitNote{w: w, what: what}
	rep := &reporter{stderr: stderr, interval: interval}
	defer func() {
		err = errors.Join(err, note.drop())
		if waited != nil && !rep.start.IsZero() {
			waited(rep.start, time.Now())
		}
	}()
	for {
		v, err := look(w)
		if err != nil {
			return nil, err
		}
		if len(v.blockers) == 0 && len(v.oldWaiting) == 0 {
			var release func() error
			if release, v, err = enterAsWriter(ctx, w, note, v, interval, stderr, what); err != nil {
				return nil, err
			}
			if release != nil {
				rep.passed(v)
				return release, nil
			}
		} else if err := note.publish(v.foreign, false); err != nil {
			return nil, err
		}
		rep.wait(v)
		if err := pause(ctx); err != nil {
			return nil, err
		}
	}
}

// enterAsWriter takes the gate exclusively and looks twice under it; release
// is nil when a deploy it must wait for showed up, with the gate let go.
func enterAsWriter(ctx context.Context, w world, note *iwaitNote, v view, interval time.Duration, stderr io.Writer, what string) (func() error, view, error) {
	// The note stays while it waits for the gate: an install it goes past
	// sees this one still waiting for it.
	if err := note.publish(v.foreign, true); err != nil {
		return nil, v, err
	}
	gate, err := lock.AcquireFIFO(ctx, gatePath(w.dir), interval, "install task "+what, stderr)
	if err != nil {
		return nil, v, err
	}
	afterGate()
	// The older graft's deploy, once confirmed, waits for this mark: it is
	// taken before the final look, as that graft took it.
	mark, err := markReplacement(w.dir, what)
	if err != nil {
		return nil, v, errors.Join(err, gate.Release())
	}
	for range 2 {
		if v, err = look(w); err != nil {
			return nil, v, errors.Join(err, mark(), gate.Release())
		}
		if len(v.blockers) > 0 || len(v.oldWaiting) > 0 {
			return nil, v, errors.Join(mark(), gate.Release())
		}
	}
	if err := note.drop(); err != nil {
		return nil, v, errors.Join(err, mark(), gate.Release())
	}
	return func() error {
		return errors.Join(mark(), gate.Release())
	}, v, nil
}
