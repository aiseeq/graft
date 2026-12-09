// Package installset replaces the files of one install step together, here
// and on the install hosts, so that a deploy step never runs on a part of
// them.
//
// A replacement is written forward from a journal: the new files go beside
// their destinations first, then the journal, synced, names them; renames
// follow and the journal goes last. Whoever holds the install gate next (an
// install, or a deploy entering its slot) finds a journal its writer left
// and finishes it before anything runs: the destinations here, then each
// host by one ssh. A set someone else wrote over since the journal (any
// of its destinations changed) is overtaken: it is left as it is and the
// journal's new files go. Every state a crash, a race or a host that
// stopped answering leaves is settled so by the next install or deploy;
// only what a person has to fix (a destination that is not a file, access,
// a full disk, new files someone removed after a part was renamed) stops a
// deploy, and the error names the file and what to do.
//
// The caller holds the gate exclusively for Install and Finish.
package installset

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
)

const (
	// TempPrefix starts the names an install gives its temporary files and
	// its staging directories on hosts.
	TempPrefix     = ".graft-install-"
	journalPattern = "swap.*.json"
	// tempAge is how old a temporary file with no journal is before a later
	// install removes it: an older graft writes ones of the same name
	// without the gate.
	tempAge = time.Hour
)

// Change is one file of an install step: its destination, absolute, and
// what goes there; Revision is what the lines print for it. Install itself
// tells under the gate whether the destination holds it already.
type Change struct {
	Name, Revision string
	Dest           string
	Data           []byte
	Mode           os.FileMode
}

// Options are what Install and Finish need besides the files.
type Options struct {
	Stderr io.Writer
	// Hosts are install.hosts: Install copies the step's files to each.
	Hosts []string
	// Record notes a file copied to a host (hosts.json); nil records with
	// RecordHostCopy.
	Record func(host, dest, sum string) error
	// Point is called at each named point of a replacement; a test stops
	// the process there.
	Point func(name string)
}

func (o Options) point(name string) {
	if o.Point != nil {
		o.Point(name)
	}
}

func (o Options) record(host, dest, sum string) error {
	if o.Record != nil {
		return o.Record(host, dest, sum)
	}
	return RecordHostCopy(host, dest, sum)
}

// fileEntry is a file of a journal. Old is the destination's key when the
// journal was written; Temp and TempID the new file beside it, empty for a
// file unchanged here, which is done while its destination holds Old.
type fileEntry struct {
	Name     string `json:"name"`
	Revision string `json:"revision,omitempty"`
	Dest     string `json:"dest"`
	New      string `json:"new"`
	Temp     string `json:"temp,omitempty"`
	TempID   string `json:"temp_id,omitempty"`
	Old      string `json:"old,omitempty"`
}

// Host states: the copy to the host's staging directory runs, the renames
// there run, or the host is done with (finished or left as it was).
const (
	stateCopying  = "copying"
	stateRenaming = "renaming"
)

type hostEntry struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

type journal struct {
	ID    string      `json:"id"`
	Dir   string      `json:"dir"`
	Files []fileEntry `json:"files"`
	Hosts []hostEntry `json:"hosts,omitempty"`
	// Overtaken: the destinations here changed since, the set here is left
	// as it is; the hosts still finish by their own journals.
	Overtaken bool `json:"overtaken,omitempty"`
	// Replaces are the ids of the journals of installs cut short that held
	// destinations of this one when it was written. Whoever advances this
	// journal first takes them over (takeOver); until then they stay as
	// they were, and nobody finishes them by themselves.
	Replaces []string `json:"replaces,omitempty"`
	path     string
}

func (j *journal) names() []string {
	names := make([]string, 0, len(j.Files))
	for _, f := range j.Files {
		names = append(names, f.Name)
	}
	return names
}

func (j *journal) dests() []string {
	dests := make([]string, 0, len(j.Files))
	for _, f := range j.Files {
		dests = append(dests, f.Dest)
	}
	return dests
}

func (j *journal) staging() string { return TempPrefix + j.ID }

// Outcome is what became of a journal Finish found.
type Outcome struct {
	ID string
	// Dests are the journal's destinations here.
	Dests []string
	// Broken says why the set here cannot be finished until a person acts:
	// a destination is not a file, a destination or a new file cannot be
	// read or renamed, or new files are gone after a part of the set was
	// renamed. It names the file and the action. The journal stays.
	Broken error
	// Pending are the hosts whose renames may have stopped half way: the
	// host did not answer or its renames failed. The journal stays.
	Pending []Pending
}

// Pending is a host left in the middle of the renames.
type Pending struct {
	Host, Reason string
	Files        []string
}

// Journals lists the journals in dir by id.
func Journals(dir string) ([]string, error) {
	paths, err := filepath.Glob(filepath.Join(dir, journalPattern))
	if err != nil {
		return nil, fmt.Errorf("listing install journals: %w", err)
	}
	ids := make([]string, 0, len(paths))
	for _, path := range paths {
		ids = append(ids, journalID(path))
	}
	sort.Strings(ids)
	return ids, nil
}

func journalID(path string) string {
	return strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "swap."), ".json")
}

func readJournals(dir string) ([]*journal, error) {
	paths, err := filepath.Glob(filepath.Join(dir, journalPattern))
	if err != nil {
		return nil, fmt.Errorf("listing install journals: %w", err)
	}
	sort.Strings(paths)
	journals := make([]*journal, 0, len(paths))
	for _, path := range paths {
		j, err := readJournal(path)
		if err != nil {
			return nil, err
		}
		if j != nil {
			journals = append(journals, j)
		}
	}
	return journals, nil
}

// readJournal reads the journal at path; nil when there is none.
func readJournal(path string) (*journal, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading install journal %s: %w", path, err)
	}
	j := &journal{path: path}
	if err := json.Unmarshal(data, j); err != nil {
		return nil, fmt.Errorf("decoding install journal %s: %w", path, err)
	}
	return j, nil
}

// save writes the journal through a synced temporary file and syncs its
// directory: once save returns, a crash finds this content or none newer.
func (j *journal) save() error {
	data, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding install journal: %w", err)
	}
	return syncedWrite(j.path, append(data, '\n'))
}

func syncedWrite(path string, data []byte) (err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	defer func() {
		if err != nil {
			if e := os.Remove(tmp.Name()); e != nil && !errors.Is(e, os.ErrNotExist) {
				err = errors.Join(err, e)
			}
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		return errors.Join(fmt.Errorf("writing %s: %w", tmp.Name(), err), tmp.Close())
	}
	if err := tmp.Sync(); err != nil {
		return errors.Join(fmt.Errorf("syncing %s: %w", tmp.Name(), err), tmp.Close())
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("writing %s: %w", tmp.Name(), err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("replacing %s: %w", path, err)
	}
	return syncDir(dir)
}

// syncDir syncs a directory's entries; a test makes it fail.
var syncDir = func(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("opening %s to sync it: %w", dir, err)
	}
	if err := d.Sync(); err != nil {
		return errors.Join(fmt.Errorf("syncing %s: %w", dir, err), d.Close())
	}
	return d.Close()
}

func (j *journal) remove() error {
	if err := os.Remove(j.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing install journal: %w", err)
	}
	return nil
}

// key names what a path holds: "dev:ino sum" for a file, "dev:ino
// link:sum" for a symlink (the sum of its target), "none -" for nothing
// and "other -" for anything else. A host computes the same in its script.
func key(path string) (string, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "none -", nil
	}
	if err != nil {
		return "", fmt.Errorf("checking %s: %w", path, err)
	}
	id, err := fileID(fi)
	if err != nil {
		return "", fmt.Errorf("checking %s: %w", path, err)
	}
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(path)
		if err != nil {
			return "", fmt.Errorf("reading the link %s: %w", path, err)
		}
		return id + " link:" + sum([]byte(target+"\n")), nil
	case fi.Mode().IsRegular():
		data, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("reading %s: %w", path, err)
		}
		return id + " " + sum(data), nil
	default:
		return "other -", nil
	}
}

func fileID(fi os.FileInfo) (string, error) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return "", errors.New("no device and inode")
	}
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino), nil
}

func sum(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

// Install replaces the step's files in dir's journal way. Under the gate it
// first settles the journals installs left cut short: the ones that hold
// any of its destinations it replaces, the rest are finished. Then it reads each
// destination: one holding the same bytes and mode is unchanged and only
// copied to the hosts; every other file is written beside its destination
// and synced, the journal follows, the renames, then the copies to the
// hosts. The journals it replaces are taken over only once its own is on
// disk: their new files for its destinations go, the rest of them is
// finished. A failure before the journal leaves the destinations and the
// journals it would replace as they were and no file behind; one after it
// leaves the journal, which the next holder of the gate finishes. dir is
// the directory of the gate and the journals.
func Install(ctx context.Context, dir string, changes []Change, o Options) (err error) {
	if len(changes) == 0 {
		return nil
	}
	dests := make([]string, 0, len(changes))
	for _, c := range changes {
		dests = append(dests, c.Dest)
	}
	replaces, err := settle(ctx, dir, dests, o)
	if err != nil {
		return err
	}
	setDir := filepath.Dir(changes[0].Dest)
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		return fmt.Errorf("creating destination directory: %w", err)
	}
	j := &journal{ID: strings.ToLower(rand.Text()), Dir: setDir, Replaces: replaces}
	j.path = filepath.Join(dir, "swap."+j.ID+".json")
	written := false
	defer func() {
		if err != nil && !written {
			err = errors.Join(err, j.removeNewFiles())
		}
	}()
	changed := false
	for _, c := range changes {
		f, addErr := j.add(c, setDir, o)
		if addErr != nil {
			return addErr
		}
		changed = changed || f.Temp != ""
	}
	for _, host := range o.Hosts {
		j.Hosts = append(j.Hosts, hostEntry{Name: host, State: stateCopying})
	}
	if !changed && len(j.Hosts) == 0 && len(j.Replaces) == 0 {
		return nil
	}
	o.point("temps")
	if err := j.save(); err != nil {
		// A journal left on disk names the new files: they stay for the
		// next holder of the gate. One that is gone takes them along.
		if e := j.remove(); e != nil {
			written = true
			return fmt.Errorf("%w; %w: the next install or deploy here finishes it", err, e)
		}
		return err
	}
	written = true
	o.point("journal")
	out := advance(ctx, dir, j, o, true, nil)
	if out.Broken != nil {
		return out.Broken
	}
	if j.Overtaken {
		return fmt.Errorf("install of %s: someone else wrote over the set while this install did; it is left as it is: install again", strings.Join(j.names(), ", "))
	}
	return removeOldTemps(dir, setDir)
}

// removeNewFiles removes the new files of a journal never written.
func (j *journal) removeNewFiles() error {
	var errs []error
	for _, f := range j.Files {
		if f.Temp == "" {
			continue
		}
		if err := os.Remove(f.Temp); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("removing temporary file: %w", err))
		}
	}
	return errors.Join(errs...)
}

// add reads the destination of c and writes c's new file beside it unless
// the destination holds it already; the file goes into the journal either
// way, Temp set when a new file was written.
func (j *journal) add(c Change, setDir string, o Options) (fileEntry, error) {
	f := fileEntry{Name: c.Name, Revision: c.Revision, Dest: c.Dest, New: sum(c.Data)}
	var err error
	if f.Old, err = key(c.Dest); err != nil {
		return f, fmt.Errorf("install %s: %w", c.Name, err)
	}
	if f.Old == "other -" {
		return f, fmt.Errorf("install %s: %s is not a file; move it away and install again", c.Name, c.Dest)
	}
	same, err := holdsAlready(c, f.Old)
	if err != nil {
		return f, fmt.Errorf("install %s: %w", c.Name, err)
	}
	if same {
		fmt.Fprintf(o.Stderr, "graft: install: %s %s unchanged: %s\n", c.Name, c.Revision, c.Dest)
		j.Files = append(j.Files, f)
		return f, nil
	}
	f.Temp, f.TempID, err = writeTemp(setDir, c.Data, c.Mode)
	if f.Temp != "" {
		j.Files = append(j.Files, f)
	}
	if err != nil {
		return f, fmt.Errorf("install %s to %s: %w", c.Name, c.Dest, err)
	}
	return f, nil
}

// holdsAlready tells whether the destination, whose key is cur, is a
// regular file holding c's bytes, executable when c's mode is and only
// then. A symlink never is (its key holds "link:" and the target's hash):
// it may lead to the build output, which the next build changes behind the
// install, so the rename replaces the link with a file.
func holdsAlready(c Change, cur string) (bool, error) {
	if _, content, _ := strings.Cut(cur, " "); content != sum(c.Data) {
		return false, nil
	}
	fi, err := os.Lstat(c.Dest)
	if err != nil {
		return false, fmt.Errorf("checking %s: %w", c.Dest, err)
	}
	return (fi.Mode().Perm()&0o111 != 0) == (c.Mode&0o111 != 0), nil
}

// settle takes the journals installs left cut short in dir out of the way
// of an install of dests, under the gate, and returns the ids of those it
// replaces: the ones that hold any of dests. They
// are left as they are: the install takes them over only once its own
// journal is on disk, so an install that fails before it leaves them for
// the next holder of the gate. Any other is finished; one that cannot be
// is warned about, this install makes it no worse.
func settle(ctx context.Context, dir string, dests []string, o Options) ([]string, error) {
	if err := removeJournalTemps(dir); err != nil {
		return nil, err
	}
	journals, err := readJournals(dir)
	if err != nil {
		return nil, err
	}
	var replaces []string
	for _, j := range unreplaced(journals) {
		if overlaps(j.dests(), dests) {
			replaces = append(replaces, j.ID)
			continue
		}
		fmt.Fprintf(o.Stderr, "graft: an install of %s was cut short; finishing it\n", strings.Join(j.names(), ", "))
		if out := advance(ctx, dir, j, o, false, nil); out.Broken != nil {
			fmt.Fprintf(o.Stderr, "graft: warning: %v\n", out.Broken)
		}
	}
	return replaces, nil
}

// unreplaced leaves out the journals another one replaces: that one takes
// them over when it is advanced.
func unreplaced(journals []*journal) []*journal {
	replaced := map[string]bool{}
	for _, j := range journals {
		for _, id := range j.Replaces {
			replaced[id] = true
		}
	}
	return slices.DeleteFunc(journals, func(j *journal) bool { return replaced[j.ID] })
}

// takeOver takes the journal id over for a journal on disk whose
// destinations, with those of the journals replacing it, are protect: its
// new files for them go and it gives them up; the rest of it is finished
// as ever. Holding none of the rest it is overtaken: its hosts finish only
// the renames they began. Done again after a crash it does the same.
func takeOver(ctx context.Context, dir, id string, protect []string, o Options, live bool) error {
	j, err := readJournal(filepath.Join(dir, "swap."+id+".json"))
	if err != nil || j == nil {
		return err
	}
	var given, rest []fileEntry
	for _, f := range j.Files {
		if slices.Contains(protect, f.Dest) {
			given = append(given, f)
		} else {
			rest = append(rest, f)
		}
	}
	who := "a later install"
	if live {
		who = "this install"
	}
	switch {
	case j.Overtaken || len(given) == 0:
	case len(rest) == 0:
		fmt.Fprintf(o.Stderr, "graft: an install of %s was cut short; %s replaces it\n", strings.Join(j.names(), ", "), who)
	default:
		fmt.Fprintf(o.Stderr, "graft: an install of %s was cut short; %s replaces %s of it and finishes the rest\n", strings.Join(j.names(), ", "), who, strings.Join((&journal{Files: given}).names(), ", "))
	}
	if err := (&journal{Files: given}).removeTemps(); err != nil {
		return fmt.Errorf("taking over the install of %s: %w", strings.Join(j.names(), ", "), err)
	}
	o.point("took over " + id)
	if len(rest) == 0 {
		j.Overtaken = true
	} else {
		j.Files = rest
	}
	if err := j.save(); err != nil {
		return err
	}
	return advance(ctx, dir, j, o, false, protect).Broken
}

// removeJournalTemps removes the temporary files of journals whose writer
// was cut short (syncedWrite's): under the gate held exclusively nobody
// writes one.
func removeJournalTemps(dir string) error {
	paths, err := filepath.Glob(filepath.Join(dir, journalPattern+".*.tmp"))
	if err != nil {
		return fmt.Errorf("listing install journals: %w", err)
	}
	var errs []error
	for _, path := range paths {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("removing %s: %w", path, err))
		}
	}
	return errors.Join(errs...)
}

// writeTemp writes data with mode to a new synced file in dir and returns
// its name and its device and inode.
func writeTemp(dir string, data []byte, mode os.FileMode) (name, id string, err error) {
	tmp, err := createTemp(dir)
	if err != nil {
		return "", "", fmt.Errorf("creating temporary file: %w", err)
	}
	defer func() {
		if err == nil {
			return
		}
		if e := os.Remove(tmp.Name()); e != nil && !errors.Is(e, os.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("removing temporary file: %w", e))
		}
	}()
	if _, err = tmp.Write(data); err != nil {
		return "", "", errors.Join(fmt.Errorf("writing temporary file: %w", err), tmp.Close())
	}
	if err = tmp.Chmod(mode); err != nil {
		return "", "", errors.Join(fmt.Errorf("setting mode %s: %w", mode, err), tmp.Close())
	}
	if err = tmp.Sync(); err != nil {
		return "", "", errors.Join(fmt.Errorf("syncing temporary file: %w", err), tmp.Close())
	}
	fi, err := tmp.Stat()
	if err != nil {
		return "", "", errors.Join(fmt.Errorf("checking temporary file: %w", err), tmp.Close())
	}
	if id, err = fileID(fi); err != nil {
		return "", "", errors.Join(err, tmp.Close())
	}
	if err = tmp.Close(); err != nil {
		return "", "", fmt.Errorf("closing temporary file: %w", err)
	}
	return tmp.Name(), id, nil
}

// createTemp creates a temporary file of an install in dir; a test makes
// one of them fail.
var createTemp = func(dir string) (*os.File, error) {
	return os.CreateTemp(dir, TempPrefix+"*")
}

// Finish finishes every journal in dir a writer left: under the gate held
// exclusively no writer is alive. Each outcome says whether the set here
// waits for a person and which hosts it left half way.
func Finish(ctx context.Context, dir string, o Options) ([]Outcome, error) {
	if err := removeJournalTemps(dir); err != nil {
		return nil, err
	}
	journals, err := readJournals(dir)
	if err != nil {
		return nil, err
	}
	journals = unreplaced(journals)
	outcomes := make([]Outcome, 0, len(journals))
	for _, j := range journals {
		fmt.Fprintf(o.Stderr, "graft: an install of %s was cut short; finishing it\n", strings.Join(j.names(), ", "))
		outcomes = append(outcomes, advance(ctx, dir, j, o, false, nil))
	}
	return outcomes, nil
}

// decision is what a file of a journal needs.
type decision int

const (
	isDone decision = iota
	toRename
	// isChanged: someone else wrote the destination since the journal.
	isChanged
	// isGone: the destination is as it was, its new file is gone.
	isGone
	// notFile: the destination is a directory or another non-file.
	notFile
)

// decide reads what the destination holds against the journal: the new
// file, or for a file unchanged here what it held (done); the destination
// as it was or gone, with the new file beside it (to rename) or without
// it (gone); a non-file; or anything else, written since (changed).
func decide(f fileEntry) (decision, error) {
	cur, err := key(f.Dest)
	if err != nil {
		return 0, err
	}
	if cur == "other -" {
		return notFile, nil
	}
	if f.Temp == "" {
		if cur == f.Old {
			return isDone, nil
		}
		return isChanged, nil
	}
	id, content, _ := strings.Cut(cur, " ")
	switch {
	case id == f.TempID && content == f.New:
		return isDone, nil
	case cur == f.Old || cur == "none -":
		// A destination gone since takes the new file too: nobody's file
		// is overwritten, and a person who removed what blocked the
		// rename (a directory in its place) lets the set finish.
		temp, err := key(f.Temp)
		if err != nil {
			return 0, err
		}
		if tid, _, _ := strings.Cut(temp, " "); tid != f.TempID {
			return isGone, nil
		}
		return toRename, nil
	default:
		return isChanged, nil
	}
}

// advance takes a journal as far as it goes: the journals it replaces,
// the set here, then each host. live is the install that wrote it: it says
// what it installed as install always did. protect are the destinations
// of the journals replacing this one, which its takeovers leave alone too.
func advance(ctx context.Context, dir string, j *journal, o Options, live bool, protect []string) Outcome {
	out := Outcome{ID: j.ID, Dests: j.dests()}
	protect = append(slices.Clone(protect), j.dests()...)
	for _, id := range j.Replaces {
		// One that cannot be finished waits for a person by itself; this
		// set goes on, as an install beside a broken set does.
		if err := takeOver(ctx, dir, id, protect, o, live); err != nil {
			fmt.Fprintf(o.Stderr, "graft: warning: %v\n", err)
		}
	}
	if !j.Overtaken {
		overtaken, err := j.finishHere(o, live)
		if err != nil {
			out.Broken = err
			return out
		}
		if overtaken {
			j.Overtaken = true
			if err := j.save(); err != nil {
				out.Broken = err
				return out
			}
		}
	}
	o.point("here")
	for i := range j.Hosts {
		h := &j.Hosts[i]
		if h.State == "" {
			continue
		}
		if err := j.finishHost(ctx, dir, h, o, live); err != nil {
			out.Broken = err
			return out
		}
		if h.State == stateRenaming {
			out.Pending = append(out.Pending, Pending{Host: h.Name, Reason: h.Reason, Files: j.names()})
		}
	}
	o.point("hosts")
	if len(out.Pending) > 0 {
		return out
	}
	if err := j.remove(); err != nil {
		out.Broken = err
	}
	o.point("removed")
	return out
}

// finishHere renames what is left here. overtaken is true when the set is
// someone else's now: a destination changed since the journal, or the new
// files went before any of them was renamed. Then the journal's new files
// go and the set stays as it is. The error is what a person has to fix.
func (j *journal) finishHere(o Options, live bool) (overtaken bool, err error) {
	set := strings.Join(j.names(), ", ")
	decisions := make([]decision, len(j.Files))
	var changed, gone, notFiles []string
	renamed := false
	for i, f := range j.Files {
		d, err := decide(f)
		if err != nil {
			return false, fmt.Errorf("the install set of %s is broken: %w; fix it, and the next install or deploy here finishes the set", set, err)
		}
		decisions[i] = d
		switch d {
		case isChanged:
			changed = append(changed, f.Dest)
		case isGone:
			gone = append(gone, f.Temp)
		case notFile:
			notFiles = append(notFiles, f.Dest)
		case isDone:
			renamed = renamed || f.Temp != ""
		}
	}
	switch {
	case len(changed) > 0:
		if err := j.removeTemps(); err != nil {
			return false, err
		}
		fmt.Fprintf(o.Stderr, "graft: an install of %s cut short was overtaken: %s changed since; left as is\n", set, strings.Join(changed, ", "))
		return true, nil
	case len(notFiles) > 0:
		return false, fmt.Errorf("the install set of %s is broken: %s is not a file; move it away, and the next install or deploy here finishes the set", set, strings.Join(notFiles, ", "))
	case len(gone) > 0 && !renamed:
		if err := j.removeTemps(); err != nil {
			return false, err
		}
		fmt.Fprintf(o.Stderr, "graft: an install of %s cut short lost its new files before any rename (%s); left as it was\n", set, strings.Join(gone, ", "))
		return true, nil
	case len(gone) > 0:
		return false, fmt.Errorf("the install set of %s is broken: its new files %s are gone after a part of the set was renamed; install the set again, which replaces it", set, strings.Join(gone, ", "))
	}
	return false, j.renameRest(decisions, o, live)
}

// renameRest renames the files decisions call to rename, then syncs the
// directory.
func (j *journal) renameRest(decisions []decision, o Options, live bool) error {
	renamed := false
	for i, f := range j.Files {
		if decisions[i] != toRename {
			continue
		}
		if err := os.Rename(f.Temp, f.Dest); err != nil {
			return fmt.Errorf("the install set of %s is broken: replacing %s: %w; fix it, and the next install or deploy here finishes the set", strings.Join(j.names(), ", "), f.Dest, err)
		}
		renamed = true
		o.point("renamed " + f.Name)
		if live {
			fmt.Fprintf(o.Stderr, "graft: install: %s %s -> %s\n", f.Name, f.Revision, f.Dest)
		} else {
			fmt.Fprintf(o.Stderr, "graft: install: finished %s -> %s\n", f.Name, f.Dest)
		}
	}
	if !renamed {
		return nil
	}
	return syncDir(j.Dir)
}

// removeTemps removes the journal's new files still beside their
// destinations: a set overtaken.
func (j *journal) removeTemps() error {
	for _, f := range j.Files {
		if f.Temp == "" {
			continue
		}
		tk, err := key(f.Temp)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(tk, f.TempID+" ") {
			// Gone, or another file in its place: not ours to remove.
			continue
		}
		if err := os.Remove(f.Temp); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("removing %s: %w", f.Temp, err)
		}
	}
	return nil
}

// removeOldTemps removes the temporary files in setDir no journal names
// that are older than tempAge: an install or a host copy cut short before
// its journal. Directories stay: they are other machines' copies to this
// one, which their own journals finish.
func removeOldTemps(dir, setDir string) error {
	journals, err := readJournals(dir)
	if err != nil {
		return err
	}
	named := map[string]bool{}
	for _, j := range journals {
		for _, f := range j.Files {
			named[f.Temp] = true
		}
	}
	entries, err := os.ReadDir(setDir)
	if err != nil {
		return fmt.Errorf("listing %s: %w", setDir, err)
	}
	var errs []error
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, TempPrefix) || strings.Contains(name, ".journal") || !e.Type().IsRegular() {
			continue
		}
		path := filepath.Join(setDir, name)
		info, err := e.Info()
		if errors.Is(err, os.ErrNotExist) {
			// Gone since the listing: nothing to remove.
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("checking %s: %w", path, err))
			continue
		}
		if named[path] || time.Since(info.ModTime()) < tempAge {
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("removing %s: %w", path, err))
		}
	}
	return errors.Join(errs...)
}

// overlaps tells whether two lists of destinations share one.
func overlaps(a, b []string) bool {
	return slices.ContainsFunc(a, func(s string) bool { return slices.Contains(b, s) })
}

// Overlaps tells whether the outcome's set shares a destination with dests.
func (o Outcome) Overlaps(dests []string) bool { return overlaps(o.Dests, dests) }
