// Package installset replaces the files of one install step together, here
// and on the install hosts, so that a deploy step never runs on a part of
// them.
//
// A replacement is written forward from a journal: the new files go beside
// their destinations first, then the journal, synced, names them; renames
// follow and the journal goes last. Whoever holds the install gate next (an
// install, or a deploy entering its slot) finds a journal its writer left
// and finishes it before anything runs: the destinations here, then each
// host by one ssh. A destination someone else changed since the journal
// was written is left alone: the whole set changed is overtaken, a part of
// it a broken set the deploy refuses to run on.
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
// what goes there; Revision is what the lines print for it. Unchanged says
// the destination holds Data already: it is not written here, only copied
// to the hosts.
type Change struct {
	Name, Revision string
	Dest           string
	Data           []byte
	Mode           os.FileMode
	Unchanged      bool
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
// file unchanged here.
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
	path      string
}

func (j *journal) names() []string {
	names := make([]string, 0, len(j.Files))
	for _, f := range j.Files {
		names = append(names, f.Name)
	}
	return names
}

func (j *journal) staging() string { return TempPrefix + j.ID }

// Outcome is what became of a journal Finish found.
type Outcome struct {
	ID string
	// Dests are the journal's destinations here.
	Dests []string
	// Broken says why the set here cannot be finished: a destination is
	// not a file, a new file is gone, or a part of the set changed since.
	// The journal stays; a person removes the cause.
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
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading install journal %s: %w", path, err)
		}
		j := &journal{path: path}
		if err := json.Unmarshal(data, j); err != nil {
			return nil, fmt.Errorf("decoding install journal %s: %w", path, err)
		}
		journals = append(journals, j)
	}
	return journals, nil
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

func syncDir(dir string) error {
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

// Install replaces the step's files in dir's journal way: every changed
// file written beside its destination and synced, the journal, the
// renames, then the copies to the hosts. A failure before the journal
// leaves the destinations as they were and no file behind; one after it
// leaves the journal, which the next holder of the gate finishes. A host
// that cannot be reached is warned about and left as it was. dir is the
// directory of the gate and the journals.
func Install(ctx context.Context, dir string, changes []Change, o Options) (err error) {
	if len(changes) == 0 {
		return nil
	}
	setDir := filepath.Dir(changes[0].Dest)
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		return fmt.Errorf("creating destination directory: %w", err)
	}
	j := &journal{ID: strings.ToLower(rand.Text()), Dir: setDir}
	j.path = filepath.Join(dir, "swap."+j.ID+".json")
	written := false
	defer func() {
		if err == nil || written {
			return
		}
		for _, f := range j.Files {
			if f.Temp == "" {
				continue
			}
			if e := os.Remove(f.Temp); e != nil && !errors.Is(e, os.ErrNotExist) {
				err = errors.Join(err, fmt.Errorf("removing temporary file: %w", e))
			}
		}
	}()
	changed := false
	for _, c := range changes {
		f := fileEntry{Name: c.Name, Revision: c.Revision, Dest: c.Dest, New: sum(c.Data)}
		if !c.Unchanged {
			changed = true
			if f.Old, err = key(c.Dest); err != nil {
				return fmt.Errorf("install %s: %w", c.Name, err)
			}
			if f.Old == "other -" {
				return fmt.Errorf("install %s: %s is not a file", c.Name, c.Dest)
			}
			if f.Temp, f.TempID, err = writeTemp(setDir, c.Data, c.Mode); err != nil {
				j.Files = append(j.Files, f)
				return fmt.Errorf("install %s to %s: %w", c.Name, c.Dest, err)
			}
		}
		j.Files = append(j.Files, f)
	}
	for _, host := range o.Hosts {
		j.Hosts = append(j.Hosts, hostEntry{Name: host, State: stateCopying})
	}
	if !changed && len(j.Hosts) == 0 {
		return nil
	}
	o.point("temps")
	if err := j.save(); err != nil {
		return err
	}
	written = true
	o.point("journal")
	out := advance(ctx, dir, j, o, true)
	if out.Broken != nil {
		return fmt.Errorf("%w; the next install or deploy here finishes it once the cause is gone", out.Broken)
	}
	return removeOldTemps(dir, setDir)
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
// is broken and which hosts it left half way.
func Finish(ctx context.Context, dir string, o Options) ([]Outcome, error) {
	journals, err := readJournals(dir)
	if err != nil {
		return nil, err
	}
	outcomes := make([]Outcome, 0, len(journals))
	for _, j := range journals {
		fmt.Fprintf(o.Stderr, "graft: an install of %s was cut short; finishing it\n", strings.Join(j.names(), ", "))
		outcomes = append(outcomes, advance(ctx, dir, j, o, false))
	}
	return outcomes, nil
}

// decision is what a file of a journal needs.
type decision int

const (
	isDone decision = iota
	toRename
	isChanged
	isBroken
)

// decide reads what the destination holds against the journal: the new
// file (done), the destination as it was or gone with the new file beside
// it (to rename), something else (changed since) or nothing a rename can
// fix.
func decide(f fileEntry) (decision, string, error) {
	cur, err := key(f.Dest)
	if err != nil {
		return isBroken, "", err
	}
	id, content, _ := strings.Cut(cur, " ")
	switch {
	case f.Temp == "" && content == f.New:
		return isDone, "", nil
	case f.Temp != "" && id == f.TempID && content == f.New:
		return isDone, "", nil
	case f.Temp != "" && (cur == f.Old || cur == "none -"):
		// A destination gone since takes the new file too: nobody's file
		// is overwritten, and a person who removed what blocked the
		// rename (a directory in its place) lets the set finish.
		temp, err := key(f.Temp)
		if err != nil {
			return isBroken, "", err
		}
		if tid, _, _ := strings.Cut(temp, " "); tid != f.TempID {
			return isBroken, "its new file " + f.Temp + " is gone", nil
		}
		return toRename, "", nil
	case cur == "other -":
		return isBroken, f.Dest + " is not a file", nil
	default:
		return isChanged, "", nil
	}
}

// advance takes a journal as far as it goes: the set here, then each host.
// live is the install that wrote it: it says what it installed as install
// always did.
func advance(ctx context.Context, dir string, j *journal, o Options, live bool) Outcome {
	out := Outcome{ID: j.ID}
	for _, f := range j.Files {
		out.Dests = append(out.Dests, f.Dest)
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

// finishHere renames what is left here; overtaken is true when every file
// of the set changed since the journal: the set is someone else's now.
func (j *journal) finishHere(o Options, live bool) (overtaken bool, err error) {
	decisions := make([]decision, len(j.Files))
	var changed, broken []string
	for i, f := range j.Files {
		d, why, err := decide(f)
		if err != nil {
			return false, fmt.Errorf("install of %s: %w", strings.Join(j.names(), ", "), err)
		}
		decisions[i] = d
		switch d {
		case isChanged:
			changed = append(changed, f.Dest)
		case isBroken:
			broken = append(broken, why)
		}
	}
	if len(broken) == 0 && len(changed) == len(j.Files) {
		if err := j.removeTemps(); err != nil {
			return false, err
		}
		fmt.Fprintf(o.Stderr, "graft: an install of %s cut short was overtaken: %s changed since; left as is\n", strings.Join(j.names(), ", "), strings.Join(changed, ", "))
		return true, nil
	}
	if len(changed) > 0 {
		broken = append(broken, strings.Join(changed, ", ")+" changed since, the rest of the set did not")
	}
	if len(broken) > 0 {
		return false, fmt.Errorf("the install set of %s is broken: %s", strings.Join(j.names(), ", "), strings.Join(broken, "; "))
	}
	renamed := false
	for i, f := range j.Files {
		if decisions[i] != toRename {
			continue
		}
		if err := os.Rename(f.Temp, f.Dest); err != nil {
			return false, fmt.Errorf("the install set of %s is broken: replacing %s: %w", strings.Join(j.names(), ", "), f.Dest, err)
		}
		renamed = true
		o.point("renamed " + f.Name)
		if live {
			fmt.Fprintf(o.Stderr, "graft: install: %s %s -> %s\n", f.Name, f.Revision, f.Dest)
		} else {
			fmt.Fprintf(o.Stderr, "graft: install: finished %s -> %s\n", f.Name, f.Dest)
		}
	}
	if renamed {
		if err := syncDir(j.Dir); err != nil {
			return false, err
		}
	}
	return false, nil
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
