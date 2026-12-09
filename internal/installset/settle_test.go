package installset

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The tests of review 4 and of the rule after it: a state a race, a kill,
// a host that stopped answering or another writer leaves is settled by the
// next install or deploy; only what a person has to fix waits for one.

// version is the set a, b of version v in dir.
func version(dir, v string) []Change {
	var changes []Change
	for _, name := range []string{"a", "b"} {
		changes = append(changes, Change{Name: name, Revision: v, Dest: filepath.Join(dir, name), Data: []byte(v + " " + name), Mode: 0o755})
	}
	return changes
}

func wantSet(t *testing.T, dir, a, b string) {
	t.Helper()
	if gotA, gotB := readString(t, filepath.Join(dir, "a")), readString(t, filepath.Join(dir, "b")); gotA != a || gotB != b {
		t.Errorf("set = %q, %q; want %q, %q", gotA, gotB, a, b)
	}
}

func wantNoJournal(t *testing.T, journals string) {
	t.Helper()
	if ids, err := Journals(journals); err != nil || len(ids) != 0 {
		t.Errorf("journals = %q, %v; want none", ids, err)
	}
}

// TestRollbackOverACutShortInstallIsWhole (H1 of review 4, probe
// TestProbeStaleUnchangedAfterFinish): an install of v2 killed after a's
// rename, then an install of v1. The second takes the journal over and
// writes v1 whole: b, which is v1 still, is unchanged, a is written back.
func TestRollbackOverACutShortInstallIsWhole(t *testing.T) {
	dir, journals := filepath.Join(t.TempDir(), "bin"), t.TempDir()
	if err := Install(t.Context(), journals, version(dir, "v1"), Options{Stderr: io.Discard}); err != nil {
		t.Fatal(err)
	}
	stopAt(t, journals, version(dir, "v2"), Options{}, "renamed a")
	out := &strings.Builder{}
	if err := Install(t.Context(), journals, version(dir, "v1"), Options{Stderr: out}); err != nil {
		t.Fatalf("the install of v1: %v\n%s", err, out)
	}
	if !strings.Contains(out.String(), "graft: an install of a, b was cut short; this install replaces it\n") || !strings.Contains(out.String(), "graft: install: b v1 unchanged: ") {
		t.Errorf("the install of v1 said:\n%s", out)
	}
	wantSet(t, dir, "v1 a", "v1 b")
	wantNoJournal(t, journals)
	if got := names(t, dir); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("directory = %q, want the set alone", got)
	}
}

// TestTwoInstallsInARowLeaveTheLaterWhole (H1 of review 4, probe
// TestProbeStaleUnchangedRace): Y writes v2, then X writes v3, whose b is
// v1's. X reads the destinations under the gate, not before it: b is
// written back to v1's bytes.
func TestTwoInstallsInARowLeaveTheLaterWhole(t *testing.T) {
	dir, journals := filepath.Join(t.TempDir(), "bin"), t.TempDir()
	if err := Install(t.Context(), journals, version(dir, "v1"), Options{Stderr: io.Discard}); err != nil {
		t.Fatal(err)
	}
	x := version(dir, "v3")
	x[1].Data = []byte("v1 b")
	if err := Install(t.Context(), journals, version(dir, "v2"), Options{Stderr: io.Discard}); err != nil {
		t.Fatal(err)
	}
	if err := Install(t.Context(), journals, x, Options{Stderr: io.Discard}); err != nil {
		t.Fatal(err)
	}
	wantSet(t, dir, "v3 a", "v1 b")
	wantNoJournal(t, journals)
}

// TestOlderWriterOverAPendingHostIsOvertaken (H2 of review 4): v2 is
// whole here, pc stopped answering in the middle (renaming). An older
// graft then writes a only, reading the set as v2. When pc answers, the
// next deploy finds a changed beside b done: the set is the older graft's,
// left as is, and pc finishes only renames it began (overtaken mode).
func TestOlderWriterOverAPendingHostIsOvertaken(t *testing.T) {
	logs := hostCommands(t)
	dir, journals := filepath.Join(t.TempDir(), "bin"), t.TempDir()
	o := Options{Stderr: io.Discard, Hosts: []string{"pc"}, Record: noRecord}
	exitWith(t, logs, "ssh", "255")
	if err := Install(t.Context(), journals, version(dir, "v2"), o); err != nil {
		t.Fatal(err)
	}
	if ids, _ := Journals(journals); len(ids) != 1 {
		t.Fatalf("journals = %q, want the one pc left", ids)
	}
	replaceWith(t, filepath.Join(dir, "a"), "v3 a")
	exitWith(t, logs, "ssh", "")
	runsOf(t, logs, "ssh")
	outcomes, err := Finish(t.Context(), journals, Options{Stderr: io.Discard, Record: noRecord})
	if err != nil || len(outcomes) != 1 || outcomes[0].Broken != nil || len(outcomes[0].Pending) != 0 {
		t.Fatalf("Finish = %+v, %v; want the set overtaken and pc done", outcomes, err)
	}
	if sshs := runsOf(t, logs, "ssh"); len(sshs) != 1 || !strings.Contains(strings.Join(sshs[0], "\n"), " overtaken a ") {
		t.Errorf("ssh runs = %q, want one in overtaken mode", sshs)
	}
	wantSet(t, dir, "v3 a", "v2 b")
	wantNoJournal(t, journals)
}

// TestLaterInstallOverAPendingHostTakesItOver (H2 of review 4, probe
// TestProbeLaterInstallOverPendingHost): v2 left pc renaming; an install
// of v3, whose b is v2's, takes the journal over. Once pc answers, every
// journal goes and nothing waits for a person.
func TestLaterInstallOverAPendingHostTakesItOver(t *testing.T) {
	logs := hostCommands(t)
	dir, journals := filepath.Join(t.TempDir(), "bin"), t.TempDir()
	o := Options{Stderr: io.Discard, Hosts: []string{"pc"}, Record: noRecord}
	exitWith(t, logs, "ssh", "255")
	if err := Install(t.Context(), journals, version(dir, "v2"), o); err != nil {
		t.Fatal(err)
	}
	v3 := version(dir, "v3")
	v3[1].Data = []byte("v2 b")
	runsOf(t, logs, "ssh")
	if err := Install(t.Context(), journals, v3, o); err != nil {
		t.Fatal(err)
	}
	if sshs := runsOf(t, logs, "ssh"); len(sshs) == 0 || !strings.Contains(strings.Join(sshs[0], "\n"), " overtaken a ") {
		t.Errorf("ssh runs = %q, want the journal taken over first, in overtaken mode", sshs)
	}
	exitWith(t, logs, "ssh", "")
	for i := range 2 {
		outcomes, err := Finish(t.Context(), journals, Options{Stderr: io.Discard, Record: noRecord})
		if err != nil {
			t.Fatal(err)
		}
		for _, out := range outcomes {
			if out.Broken != nil || len(out.Pending) != 0 {
				t.Errorf("finish %d: %+v; want every journal done", i, out)
			}
		}
	}
	wantSet(t, dir, "v3 a", "v2 b")
	wantNoJournal(t, journals)
}

// tempsIn are the new files an install left in dir.
func tempsIn(t *testing.T, dir string) []string {
	t.Helper()
	var temps []string
	for _, name := range names(t, dir) {
		if strings.HasPrefix(name, TempPrefix) {
			temps = append(temps, filepath.Join(dir, name))
		}
	}
	return temps
}

// TestNewFilesGoneBeforeAnyRenameLeaveTheSetOld: the new files of a
// journal are gone and none was renamed: the set is whole and old, the
// journal goes.
func TestNewFilesGoneBeforeAnyRenameLeaveTheSetOld(t *testing.T) {
	dir, journals, changes := set(t)
	stopAt(t, journals, changes, Options{}, "journal")
	for _, temp := range tempsIn(t, dir) {
		if err := os.Remove(temp); err != nil {
			t.Fatal(err)
		}
	}
	out := &strings.Builder{}
	outcomes, err := Finish(t.Context(), journals, Options{Stderr: out})
	if err != nil || len(outcomes) != 1 || outcomes[0].Broken != nil {
		t.Fatalf("Finish = %+v, %v", outcomes, err)
	}
	if !strings.Contains(out.String(), "lost its new files before any rename") {
		t.Errorf("the finish said:\n%s", out)
	}
	holds(t, dir, "old")
	wantNoJournal(t, journals)
}

// TestNewFileGoneAfterARenameWaitsForTheNextInstall: b's new file is gone
// after a's rename (someone removed it). The deploy cannot finish the set
// and says to install it again; the next install replaces it whole.
func TestNewFileGoneAfterARenameWaitsForTheNextInstall(t *testing.T) {
	dir, journals, changes := set(t)
	stopAt(t, journals, changes, Options{}, "renamed a")
	temps := tempsIn(t, dir)
	if len(temps) != 1 {
		t.Fatalf("new files = %q, want b's", temps)
	}
	if err := os.Remove(temps[0]); err != nil {
		t.Fatal(err)
	}
	outcomes, err := Finish(t.Context(), journals, Options{Stderr: io.Discard})
	if err != nil || len(outcomes) != 1 || outcomes[0].Broken == nil || !strings.Contains(outcomes[0].Broken.Error(), temps[0]+" are gone after a part of the set was renamed; install the set again") {
		t.Fatalf("Finish = %+v, %v; want the set waiting for an install", outcomes, err)
	}
	if err := Install(t.Context(), journals, changes, Options{Stderr: io.Discard}); err != nil {
		t.Fatal(err)
	}
	holds(t, dir, "new")
	wantNoJournal(t, journals)
}

// TestJournalSyncFailureLeavesNothing (L1 of review 4): the journal is
// renamed into place, the sync of its directory fails. The install fails,
// and neither the journal nor a new file is left: the set is old, nothing
// waits.
func TestJournalSyncFailureLeavesNothing(t *testing.T) {
	dir, journals, changes := set(t)
	saved := syncDir
	t.Cleanup(func() { syncDir = saved })
	failed := errors.New("input/output error")
	syncDir = func(d string) error {
		if d == journals {
			return failed
		}
		return saved(d)
	}
	if err := Install(t.Context(), journals, changes, Options{Stderr: io.Discard}); !errors.Is(err, failed) {
		t.Fatalf("Install = %v, want the failed sync", err)
	}
	holds(t, dir, "old")
	wantNoJournal(t, journals)
	if got := names(t, dir); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("directory = %q, want no new file left", got)
	}
}

// TestJournalTemporaryFilesGo (L2 of review 4): the temporary file of a
// journal whose writer was killed goes at the next finish.
func TestJournalTemporaryFilesGo(t *testing.T) {
	journals := t.TempDir()
	tmp := filepath.Join(journals, "swap.x1.json.123.tmp")
	if err := os.WriteFile(tmp, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Finish(t.Context(), journals, Options{Stderr: io.Discard}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stat %s: %v; want it gone", tmp, err)
	}
}

// TestJournalTemporaryFilesGoBeforeAnInstall (a surviving mutant of review
// 5): an install takes the temporary file of a killed journal writer away
// too, not only a deploy's finish.
func TestJournalTemporaryFilesGoBeforeAnInstall(t *testing.T) {
	dir, journals := filepath.Join(t.TempDir(), "bin"), t.TempDir()
	tmp := filepath.Join(journals, "swap.x1.json.123.tmp")
	if err := os.WriteFile(tmp, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Install(t.Context(), journals, version(dir, "v1"), Options{Stderr: io.Discard}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stat %s: %v; want it gone", tmp, err)
	}
}

// TestJournalKeptWhenItCannotBeRemoved (a surviving mutant of review 5):
// the journal is written, the sync of its directory fails and so does its
// removal: the journal and its new files stay, and the next finish makes
// the set whole and new.
func TestJournalKeptWhenItCannotBeRemoved(t *testing.T) {
	dir, journals, changes := set(t)
	saved := syncDir
	t.Cleanup(func() {
		syncDir = saved
		_ = os.Chmod(journals, 0o755)
	})
	failed := errors.New("input/output error")
	syncDir = func(d string) error {
		if d != journals {
			return saved(d)
		}
		// The journal cannot be removed either.
		if err := os.Chmod(journals, 0o555); err != nil {
			t.Fatal(err)
		}
		return failed
	}
	if err := Install(t.Context(), journals, changes, Options{Stderr: io.Discard}); !errors.Is(err, failed) {
		t.Fatalf("Install = %v, want the failed sync", err)
	}
	syncDir = saved
	if err := os.Chmod(journals, 0o755); err != nil {
		t.Fatal(err)
	}
	holds(t, dir, "old")
	outcomes, err := Finish(t.Context(), journals, Options{Stderr: io.Discard})
	if err != nil || len(outcomes) != 1 || outcomes[0].Broken != nil {
		t.Fatalf("Finish = %+v, %v; want the set finished", outcomes, err)
	}
	holds(t, dir, "new")
	wantNoJournal(t, journals)
}

// writeJournal writes j into journals as an install would have.
func writeJournal(t *testing.T, journals string, j *journal) {
	t.Helper()
	j.path = filepath.Join(journals, "swap."+j.ID+".json")
	if err := j.save(); err != nil {
		t.Fatal(err)
	}
}

// TestOldNewFileNamedInAJournalStays (a surviving mutant of review 4): a
// new file older than an hour that another set's journal names (that set
// waits for a person: x is a directory) stays when an install into the
// same directory collects old temporary files.
func TestOldNewFileNamedInAJournalStays(t *testing.T) {
	dir, journals, changes := set(t)
	x := filepath.Join(dir, "x")
	if err := os.Mkdir(x, 0o755); err != nil {
		t.Fatal(err)
	}
	temp := filepath.Join(dir, TempPrefix+"named")
	if err := os.WriteFile(temp, []byte("new x"), 0o755); err != nil {
		t.Fatal(err)
	}
	tk, err := key(temp)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(temp, old, old); err != nil {
		t.Fatal(err)
	}
	tid, _, _ := strings.Cut(tk, " ")
	writeJournal(t, journals, &journal{ID: "other", Dir: dir, Files: []fileEntry{{Name: "x", Dest: x, New: sum([]byte("new x")), Temp: temp, TempID: tid, Old: "none -"}}})
	out := &strings.Builder{}
	if err := Install(t.Context(), journals, changes, Options{Stderr: out}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "graft: warning: the install set of x is broken: "+x+" is not a file; move it away") {
		t.Errorf("the install did not warn about the other set:\n%s", out)
	}
	if _, err := os.Stat(temp); err != nil {
		t.Errorf("the named new file: %v; want it kept", err)
	}
}

// TestOvertakenSetCopyingToAHostListsItsStaging (a surviving mutant of
// review 4): a set overtaken while its copy to pc ran sends nothing more,
// and the staging directory the copy may have left there goes on the list
// the next renames on pc remove.
func TestOvertakenSetCopyingToAHostListsItsStaging(t *testing.T) {
	logs := hostCommands(t)
	dir, journals := filepath.Join(t.TempDir(), "bin"), t.TempDir()
	writeJournal(t, journals, &journal{ID: "cut1", Dir: dir, Overtaken: true, Files: []fileEntry{{Name: "a", Dest: filepath.Join(dir, "a"), New: sum([]byte("x"))}}, Hosts: []hostEntry{{Name: "pc", State: stateCopying}}})
	if _, err := Finish(t.Context(), journals, Options{Stderr: io.Discard, Record: noRecord}); err != nil {
		t.Fatal(err)
	}
	if runs := append(runsOf(t, logs, "rsync"), runsOf(t, logs, "ssh")...); len(runs) != 0 {
		t.Errorf("ran %q; want nothing sent", runs)
	}
	if stale, err := staleFor(journals, "pc", dir); err != nil || !slices.Equal(stale, []string{TempPrefix + "cut1"}) {
		t.Errorf("stale = %q, %v; want the staging directory listed", stale, err)
	}
	wantNoJournal(t, journals)
}

// runScript runs the host script in dir with the set's names and sums, the
// mode and the stale staging directories, on PATH path, and returns its
// exit code and output.
func runScript(t *testing.T, path, dir, id, mode string, set map[string]string, stale ...string) (int, string) {
	t.Helper()
	args := []string{"-c", hostScript, "graft-install", "--", dir, id, mode}
	for _, name := range slices.Sorted(maps.Keys(set)) {
		args = append(args, name, set[name])
	}
	args = append(args, "--stale")
	args = append(args, stale...)
	cmd := exec.Command("sh", args...)
	cmd.Env = append(os.Environ(), "PATH="+path)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, string(out)
	case errors.As(err, &exit):
		return exit.ExitCode(), string(out)
	default:
		t.Fatal(err)
		return 0, ""
	}
}

// hostPath is a PATH of the host's commands, without flock when bare.
func hostPath(t *testing.T, bare bool) string {
	t.Helper()
	bin := t.TempDir()
	names := []string{"sh", "cut", "sha256sum", "stat", "readlink", "mv", "rm", "sync", "cat", "grep"}
	if !bare {
		names = append(names, "flock")
	}
	for _, name := range names {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Skipf("%s is not installed", name)
		}
		if err := os.Symlink(path, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	return bin
}

// hostSet writes files into a new host directory and returns it with the
// sums of want.
func hostSet(t *testing.T, files, want map[string]string) (string, map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	sums := map[string]string{}
	for name, data := range want {
		sums[name] = sum([]byte(data))
	}
	return dir, sums
}

// TestHostWithoutJournalOrCopiesIsDoneWith (M1 of review 4, probe
// TestProbeHostDoneThenForeignPartial): a host with neither a journal nor
// staging was finished (its answer lost) or never touched. All new: done;
// none: untouched; a part (someone installed there since): overtaken.
// None of them stays pending.
func TestHostWithoutJournalOrCopiesIsDoneWith(t *testing.T) {
	path := hostPath(t, false)
	want := map[string]string{"a": "v2 a", "b": "v2 b"}
	for _, c := range []struct {
		files map[string]string
		code  int
	}{
		{want, 0},
		{map[string]string{"a": "v1 a", "b": "v1 b"}, hostUntouched},
		{map[string]string{"a": "v3 a", "b": "v2 b"}, hostOvertaken},
	} {
		dir, sums := hostSet(t, c.files, want)
		if code, out := runScript(t, path, dir, "id1", "finish", sums); code != c.code {
			t.Errorf("host holding %q: exit %d, want %d\n%s", c.files, code, c.code, out)
		}
	}
}

// TestHostWithoutFlockFinishesNothingBegun (L3 of review 4): a host
// without flock whose journal says renames began stays pending (exit 4,
// naming flock), not crossed out as untouched; its journal stays.
func TestHostWithoutFlockFinishesNothingBegun(t *testing.T) {
	dir, sums := hostSet(t, map[string]string{"a": "v2 a", "b": "v1 b"}, map[string]string{"a": "v2 a", "b": "v2 b"})
	journal := filepath.Join(dir, TempPrefix+"id1.journal")
	if err := os.WriteFile(journal, []byte("1:2 x 3:4 y a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out := runScript(t, hostPath(t, true), dir, "id1", "finish", sums)
	if code != hostBroken || !strings.Contains(out, "install flock there") {
		t.Errorf("exit %d, want %d naming flock:\n%s", code, hostBroken, out)
	}
	if _, err := os.Stat(journal); err != nil {
		t.Errorf("the host journal: %v; want it kept", err)
	}
	// With no renames begun the copy goes and nothing is touched.
	staging := filepath.Join(dir, TempPrefix+"id2")
	if err := os.MkdirAll(staging, 0o755); err != nil {
		t.Fatal(err)
	}
	code, out = runScript(t, hostPath(t, true), dir, "id2", "finish", sums)
	if code != hostUntouched {
		t.Errorf("exit %d, want %d:\n%s", code, hostUntouched, out)
	}
	if _, err := os.Stat(staging); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the copy with no renames begun: %v; want it gone", err)
	}
}

// TestHostLeftoversGoWithTheirSet (L2 of review 4 and a surviving mutant):
// a set overtaken on a host takes its half-written journal along; a stale
// staging directory goes with its half-written journal unless a journal
// stands beside it, which its own finish needs.
func TestHostLeftoversGoWithTheirSet(t *testing.T) {
	path := hostPath(t, false)
	dir, sums := hostSet(t, map[string]string{"a": "v1 a"}, map[string]string{"a": "v2 a"})
	for _, name := range []string{TempPrefix + "id1.journal.tmp", TempPrefix + "s1/a", TempPrefix + "s1.journal.tmp", TempPrefix + "s2/a", TempPrefix + "s2.journal"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if code, out := runScript(t, path, dir, "id1", "overtaken", sums); code != hostOvertaken {
		t.Fatalf("overtaken: exit %d\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(dir, TempPrefix+"id1.journal.tmp")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the half-written journal of the overtaken set: %v; want it gone", err)
	}
	// A finished install into the directory collects the stale staging.
	if err := os.MkdirAll(filepath.Join(dir, TempPrefix+"id2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, TempPrefix+"id2", "a"), []byte("v2 a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if code, out := runScript(t, path, dir, "id2", "finish", sums, TempPrefix+"s1", TempPrefix+"s2"); code != 0 {
		t.Fatalf("finish: exit %d\n%s", code, out)
	}
	if got := names(t, dir); !slices.Equal(got, []string{TempPrefix + "s2", TempPrefix + "s2.journal", ".graft-install.lock", "a"}) {
		t.Errorf("host directory = %q, want s1 and its half-written journal gone, s2 beside its journal kept", got)
	}
	if got := readString(t, filepath.Join(dir, "a")); got != "v2 a" {
		t.Errorf("a = %q, want the set renamed", got)
	}
}

// realHost puts the stand-in ssh of a host under root here, with a real
// rsync, on PATH; prefix runs before the command on the host.
func realHost(t *testing.T, root, prefix string) {
	t.Helper()
	if _, err := exec.LookPath("rsync"); err != nil {
		t.Skip("rsync is not installed")
	}
	bin := t.TempDir()
	ssh := strings.Replace(localSSH, "exec sh -c ", prefix+"sh -c ", 1)
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(ssh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SSH_ROOT", root)
}

// TestHostCopySendsOnlyWhatChanged (M4 of review 4): the copy to a host
// takes the files there as its basis: a big file unchanged since the last
// install is not sent again, and a changed one of the same size and time
// is. rsync here logs what it sent.
func TestHostCopySendsOnlyWhatChanged(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	rsync, err := exec.LookPath("rsync")
	if err != nil {
		t.Skip("rsync is not installed")
	}
	realHost(t, root, "")
	log := filepath.Join(state, "rsync.log")
	wrap := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = --server ]; then exec " + rsync + " \"$@\"; fi\nexec " + rsync + " --log-file=" + log + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(wrap, "rsync"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", wrap+string(os.PathListSeparator)+os.Getenv("PATH"))
	sent := func() []int {
		t.Helper()
		var bytes []int
		for line := range strings.SplitSeq(readString(t, log), "\n") {
			_, rest, ok := strings.Cut(line, "] sent ")
			if !ok {
				continue
			}
			n, err := strconv.Atoi(strings.Fields(rest)[0])
			if err != nil {
				t.Fatal(err)
			}
			bytes = append(bytes, n)
		}
		return bytes
	}
	dir, journals := filepath.Join(t.TempDir(), "bin"), t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
		t.Fatal(err)
	}
	big := make([]byte, 1<<20)
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	changes := version(dir, "v1")
	changes[0].Data = big
	o := Options{Stderr: io.Discard, Hosts: []string{"pc"}, Record: noRecord}
	if err := Install(t.Context(), journals, changes, o); err != nil {
		t.Fatal(err)
	}
	if got := sent(); len(got) != 1 || got[0] < 1<<20 {
		t.Fatalf("the first copy sent %v bytes; want the big file", got)
	}
	// The new b has the size and the time of the old one on the host:
	// rsync's quick check alone would take the old one for it.
	changes[1].Data = []byte("v2 b")
	hostB, err := os.Stat(filepath.Join(root, dir, "b"))
	if err != nil {
		t.Fatal(err)
	}
	o.Point = func(name string) {
		if name != "journal" {
			return
		}
		temps, err := filepath.Glob(filepath.Join(dir, TempPrefix+"*"))
		if err != nil || len(temps) != 1 {
			t.Fatalf("new files %q, %v; want b's", temps, err)
		}
		if err := os.Chtimes(temps[0], hostB.ModTime(), hostB.ModTime()); err != nil {
			t.Fatal(err)
		}
	}
	if err := Install(t.Context(), journals, changes, o); err != nil {
		t.Fatal(err)
	}
	if got := sent(); len(got) != 2 || got[1] > 256<<10 {
		t.Errorf("the copies sent %v bytes; want the unchanged big file left out of the second", got)
	}
	if got := readString(t, filepath.Join(root, dir, "b")); got != "v2 b" {
		t.Errorf("b on the host = %q", got)
	}
	if got, err := os.ReadFile(filepath.Join(root, dir, "a")); err != nil || !slices.Equal(got, big) {
		t.Errorf("a on the host differs: %v", err)
	}
	wantNoJournal(t, journals)
}

// TestHostSyncsOnlyItsOwnFiles (ticket of 08.12, a sync of the whole
// machine): every sync the host script runs names paths; a sync that takes
// none (an old busybox one, which syncs everything whatever it is given)
// is not run at all.
func TestHostSyncsOnlyItsOwnFiles(t *testing.T) {
	for _, c := range []struct {
		name, usage string
		some        bool
	}{
		{"paths", "Usage: sync [OPTION] [FILE]...", true},
		{"no paths", "Usage: sync", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, state := t.TempDir(), t.TempDir()
			calls := filepath.Join(state, "sync")
			fake := t.TempDir()
			script := "#!/bin/sh\nif [ \"$1\" = --help ]; then echo \"" + c.usage + "\" >&2; exit 1; fi\necho $# >> " + calls + "\n"
			if err := os.WriteFile(filepath.Join(fake, "sync"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			realHost(t, root, "PATH="+fake+":$PATH ")
			dir, journals := filepath.Join(t.TempDir(), "bin"), t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := Install(t.Context(), journals, version(dir, "v1"), Options{Stderr: io.Discard, Hosts: []string{"pc"}, Record: noRecord}); err != nil {
				t.Fatal(err)
			}
			if got := readString(t, filepath.Join(root, dir, "a")); got != "v1 a" {
				t.Fatalf("a on the host = %q", got)
			}
			data, err := os.ReadFile(calls)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			lines := strings.Fields(string(data))
			if c.some && len(lines) == 0 {
				t.Fatal("the host script synced nothing")
			}
			if !c.some && len(lines) != 0 {
				t.Fatalf("sync calls by argument count = %q; want none with a sync that takes no paths", lines)
			}
			for _, n := range lines {
				if count, err := strconv.Atoi(n); err != nil || count == 0 {
					t.Errorf("sync calls by argument count = %q; want every one with paths", lines)
					break
				}
			}
		})
	}
}

// TestHostJournalNamesCheckedCopies: a copy on the host that differs from
// the set's sum (a basis rsync took for unchanged and was not) renames
// nothing there: the host stays old and is crossed out.
func TestHostJournalNamesCheckedCopies(t *testing.T) {
	dir, sums := hostSet(t, map[string]string{"a": "v1 a"}, map[string]string{"a": "v2 a"})
	staging := filepath.Join(dir, TempPrefix+"id1")
	if err := os.MkdirAll(staging, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staging, "a"), []byte("v1 a"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, out := runScript(t, hostPath(t, false), dir, "id1", "finish", sums)
	if code != hostUntouched || !strings.Contains(out, "differs from the set") {
		t.Errorf("exit %d, want %d:\n%s", code, hostUntouched, out)
	}
	if got := names(t, dir); !slices.Equal(got, []string{".graft-install.lock", "a"}) {
		t.Errorf("host directory = %q, want the copies gone", got)
	}
}

// TestUnchangedFileWrittenSinceIsOvertaken (a surviving mutant): a is the
// same in the new set, so the journal holds it with no new file. Someone
// writes a after the journal: the set is theirs, b is not renamed.
func TestUnchangedFileWrittenSinceIsOvertaken(t *testing.T) {
	dir, journals, changes := set(t)
	changes[0].Data = []byte("old a")
	stopAt(t, journals, changes, Options{}, "journal")
	replaceWith(t, filepath.Join(dir, "a"), "other a")
	out := &strings.Builder{}
	outcomes, err := Finish(t.Context(), journals, Options{Stderr: out})
	if err != nil || len(outcomes) != 1 || outcomes[0].Broken != nil {
		t.Fatalf("Finish = %+v, %v", outcomes, err)
	}
	if !strings.Contains(out.String(), "was overtaken") {
		t.Errorf("the finish did not say the set was overtaken:\n%s", out)
	}
	wantSet(t, dir, "other a", "old b")
	wantNoJournal(t, journals)
	if temps := tempsIn(t, dir); len(temps) != 0 {
		t.Errorf("new files left: %q", temps)
	}
}

// TestInstallOvertakenWhileItRunsSaysSo (a surviving mutant): someone
// writes b while the install has its journal: the install leaves the set
// as it is and fails, asking to install again.
func TestInstallOvertakenWhileItRunsSaysSo(t *testing.T) {
	dir, journals, changes := set(t)
	o := Options{Stderr: io.Discard, Point: func(name string) {
		if name == "journal" {
			replaceWith(t, filepath.Join(dir, "b"), "other b")
		}
	}}
	err := Install(t.Context(), journals, changes, o)
	if err == nil || !strings.Contains(err.Error(), "install again") {
		t.Fatalf("Install = %v; want it to ask to install again", err)
	}
	wantSet(t, dir, "old a", "other b")
	wantNoJournal(t, journals)
}

// TestInstallTellsUnchangedByFileAndMode (surviving mutants): a
// destination holding the new bytes is left only when it is a regular
// file with the new set's execute bit; a link to such a file, or the file
// without the bit, is replaced.
func TestInstallTellsUnchangedByFileAndMode(t *testing.T) {
	dir, journals, changes := set(t)
	target := filepath.Join(t.TempDir(), "built")
	if err := os.WriteFile(target, changes[0].Data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(changes[0].Dest); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, changes[0].Dest); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(changes[1].Dest, changes[1].Data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(changes[1].Dest, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Install(t.Context(), journals, changes, Options{Stderr: io.Discard}); err != nil {
		t.Fatal(err)
	}
	for _, c := range changes {
		fi, err := os.Lstat(c.Dest)
		if err != nil {
			t.Fatal(err)
		}
		if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
			t.Errorf("%s is %v; want an executable regular file", c.Name, fi.Mode())
		}
	}
	wantSet(t, dir, "new a!", "new b!")
}

// TestHostFileChangedSinceItsJournalIsOvertaken (a surviving mutant): on a
// host whose journal began the renames, b was written since: the set there
// is someone else's, its copies and journal go (exit 3), b stays.
func TestHostFileChangedSinceItsJournalIsOvertaken(t *testing.T) {
	path := hostPath(t, false)
	dir, sums := hostSet(t, map[string]string{"a": "v1 a", "b": "v3 b"}, map[string]string{"a": "v2 a", "b": "v2 b"})
	staging := filepath.Join(dir, TempPrefix+"id1")
	journal := hostJournal(t, dir, staging, sums, map[string]string{"a": "v1 a", "b": "v1 b"})
	code, out := runScript(t, path, dir, "id1", "finish", sums)
	if code != hostOvertaken || !strings.Contains(out, "changed since: b") {
		t.Fatalf("exit %d, want %d naming b:\n%s", code, hostOvertaken, out)
	}
	for _, p := range []string{staging, journal} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: %v; want it gone", p, err)
		}
	}
	wantSet(t, dir, "v1 a", "v3 b")
}

// TestHostCopiesGoneBeforeAnyRenameLeaveItUntouched (a surviving
// mutant): the copies on a host are gone and none was renamed: the host's
// set is old and whole, its journal goes (exit 5), nothing waits.
func TestHostCopiesGoneBeforeAnyRenameLeaveItUntouched(t *testing.T) {
	path := hostPath(t, false)
	dir, sums := hostSet(t, map[string]string{"a": "v1 a", "b": "v1 b"}, map[string]string{"a": "v2 a", "b": "v2 b"})
	staging := filepath.Join(dir, TempPrefix+"id1")
	journal := hostJournal(t, dir, staging, sums, map[string]string{"a": "v1 a", "b": "v1 b"})
	if err := os.RemoveAll(staging); err != nil {
		t.Fatal(err)
	}
	code, out := runScript(t, path, dir, "id1", "finish", sums)
	if code != hostUntouched {
		t.Fatalf("exit %d, want %d:\n%s", code, hostUntouched, out)
	}
	if _, err := os.Stat(journal); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the host journal: %v; want it gone", err)
	}
	wantSet(t, dir, "v1 a", "v1 b")
}

// hostJournal writes the copies of want into staging and the host journal
// beside it as the script writes it, the destinations as old holds them,
// and returns the journal's path.
func hostJournal(t *testing.T, dir, staging string, sums, old map[string]string) string {
	t.Helper()
	if err := os.MkdirAll(staging, 0o755); err != nil {
		t.Fatal(err)
	}
	var lines strings.Builder
	for _, name := range slices.Sorted(maps.Keys(sums)) {
		copyPath := filepath.Join(staging, name)
		data := "v2 " + name
		if err := os.WriteFile(copyPath, []byte(data), 0o755); err != nil {
			t.Fatal(err)
		}
		staged, err := key(copyPath)
		if err != nil {
			t.Fatal(err)
		}
		stagedID, _, _ := strings.Cut(staged, " ")
		oldKey := "none -"
		if data, ok := old[name]; ok {
			// The key the destination had: its inode now, the old sum.
			cur, err := key(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			id, _, _ := strings.Cut(cur, " ")
			oldKey = id + " " + sum([]byte(data))
		}
		fmt.Fprintf(&lines, "%s %s %s %s\n", stagedID, sums[name], oldKey, name)
	}
	journal := staging + ".journal"
	if err := os.WriteFile(journal, []byte(lines.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return journal
}

// v2CutShort installs v1 of a, b into a new directory and an install of
// v2 killed after it renamed a: a is v2, b v1, the journal of v2 waits.
func v2CutShort(t *testing.T) (dir, journals string) {
	t.Helper()
	dir, journals = filepath.Join(t.TempDir(), "bin"), t.TempDir()
	if err := Install(t.Context(), journals, version(dir, "v1"), Options{Stderr: io.Discard}); err != nil {
		t.Fatal(err)
	}
	stopAt(t, journals, version(dir, "v2"), Options{}, "renamed a")
	wantSet(t, dir, "v2 a", "v1 b")
	return dir, journals
}

// finishedWhole finishes what is left as a deploy entering does, wants
// the set whole as want and returns what the finish said.
func finishedWhole(t *testing.T, dir, journals, want string) string {
	t.Helper()
	said := &strings.Builder{}
	outcomes, err := Finish(t.Context(), journals, Options{Stderr: said})
	if err != nil {
		t.Fatal(err)
	}
	for _, out := range outcomes {
		if out.Broken != nil || len(out.Pending) > 0 {
			t.Fatalf("Finish = %+v", outcomes)
		}
	}
	wantSet(t, dir, want+" a", want+" b")
	wantNoJournal(t, journals)
	return said.String()
}

// TestInstallFailingBeforeItsJournalLeavesTheOneItWouldReplace (HIGH of
// review 5, probes P1-P3): an install over a set cut short in the middle
// (a v2, b v1) fails before its own journal is on disk: killed while it
// writes its new files, a full disk, a destination that is not a file.
// The journal cut short is still there, untouched: the next deploy
// finishes it and sees v2 whole, never the mix.
func TestInstallFailingBeforeItsJournalLeavesTheOneItWouldReplace(t *testing.T) {
	t.Run("killed", func(t *testing.T) {
		dir, journals := v2CutShort(t)
		stopAt(t, journals, version(dir, "v3"), Options{}, "temps")
		finishedWhole(t, dir, journals, "v2")
	})
	t.Run("full disk", func(t *testing.T) {
		dir, journals := v2CutShort(t)
		saved := createTemp
		t.Cleanup(func() { createTemp = saved })
		full := errors.New("no space left on device")
		createTemp = func(string) (*os.File, error) { return nil, full }
		if err := Install(t.Context(), journals, version(dir, "v3"), Options{Stderr: io.Discard}); !errors.Is(err, full) {
			t.Fatalf("Install = %v, want the full disk", err)
		}
		createTemp = saved
		finishedWhole(t, dir, journals, "v2")
	})
	t.Run("not a file", func(t *testing.T) {
		dir, journals := v2CutShort(t)
		if err := os.MkdirAll(filepath.Join(dir, "c"), 0o755); err != nil {
			t.Fatal(err)
		}
		v3 := append(version(dir, "v3"), Change{Name: "c", Revision: "v3", Dest: filepath.Join(dir, "c"), Data: []byte("v3 c"), Mode: 0o755})
		if err := Install(t.Context(), journals, v3, Options{Stderr: io.Discard}); err == nil || !strings.Contains(err.Error(), "is not a file") {
			t.Fatalf("Install = %v, want the refusal", err)
		}
		finishedWhole(t, dir, journals, "v2")
	})
}

// TestInstallKilledWhileTakingOverIsFinishedByItsJournal (L1 of review
// 5): an install with its journal on disk is killed while it takes the
// journal cut short over, its new files for a and b gone, the journal cut
// short not yet saved as given up. The next deploy finishes the later
// journal, which takes the earlier over again: v3 whole.
func TestInstallKilledWhileTakingOverIsFinishedByItsJournal(t *testing.T) {
	dir, journals := v2CutShort(t)
	first, err := Journals(journals)
	if err != nil || len(first) != 1 {
		t.Fatalf("journals = %q, %v", first, err)
	}
	stopAt(t, journals, version(dir, "v3"), Options{}, "took over "+first[0])
	if ids, _ := Journals(journals); len(ids) != 2 {
		t.Fatalf("journals = %q, want both", ids)
	}
	finishedWhole(t, dir, journals, "v3")
}

// TestInstallKilledAfterItsJournalBeforeTakingOver: killed between its
// journal and the takeover, the later install is finished by the next
// deploy with the earlier taken over, never finished by itself: v3 whole.
func TestInstallKilledAfterItsJournalBeforeTakingOver(t *testing.T) {
	dir, journals := v2CutShort(t)
	stopAt(t, journals, version(dir, "v3"), Options{}, "journal")
	said := finishedWhole(t, dir, journals, "v3")
	if n := strings.Count(said, "finishing it"); n != 1 || !strings.Contains(said, "graft: an install of a, b was cut short; a later install replaces it\n") {
		t.Errorf("the finish said:\n%s\nwant one set finished, the earlier replaced by the later", said)
	}
}

// TestReplacedJournalIsFinishedOnlyThroughItsReplacer: v2 of a, x and
// then v3 of a are killed after their journals; v3's replaces v2's, whose
// journal sorts first. A deploy entering, or an install of another file
// there, finishes v3's, which takes v2's over: a v3, x v2. Finished by
// itself first, v2's would rename a and leave v3's overtaken.
func TestReplacedJournalIsFinishedOnlyThroughItsReplacer(t *testing.T) {
	for _, by := range []string{"deploy", "install"} {
		t.Run(by, func(t *testing.T) {
			dir, journals := filepath.Join(t.TempDir(), "bin"), t.TempDir()
			ax := func(v string) []Change {
				changes := version(dir, v)[:1]
				return append(changes, Change{Name: "x", Revision: v, Dest: filepath.Join(dir, "x"), Data: []byte(v + " x"), Mode: 0o755})
			}
			if err := Install(t.Context(), journals, ax("v1"), Options{Stderr: io.Discard}); err != nil {
				t.Fatal(err)
			}
			stopAt(t, journals, ax("v2"), Options{}, "journal")
			stopAt(t, journals, version(dir, "v3")[:1], Options{}, "journal")
			all, err := readJournals(journals)
			if err != nil || len(all) != 2 {
				t.Fatalf("journals = %v, %v", all, err)
			}
			if len(all[0].Replaces) != 0 {
				all[0], all[1] = all[1], all[0]
			}
			if !slices.Equal(all[1].Replaces, []string{all[0].ID}) {
				t.Fatalf("replaces = %q, want %q", all[1].Replaces, all[0].ID)
			}
			for _, j := range all {
				if err := os.Remove(j.path); err != nil {
					t.Fatal(err)
				}
			}
			all[0].ID, all[1].ID, all[1].Replaces = "j0", "j1", []string{"j0"}
			for _, j := range all {
				writeJournal(t, journals, j)
			}
			if by == "deploy" {
				if _, err := Finish(t.Context(), journals, Options{Stderr: io.Discard}); err != nil {
					t.Fatal(err)
				}
			} else {
				y := []Change{{Name: "y", Revision: "v1", Dest: filepath.Join(dir, "y"), Data: []byte("v1 y"), Mode: 0o755}}
				if err := Install(t.Context(), journals, y, Options{Stderr: io.Discard}); err != nil {
					t.Fatal(err)
				}
			}
			if a, x := readString(t, filepath.Join(dir, "a")), readString(t, filepath.Join(dir, "x")); a != "v3 a" || x != "v2 x" {
				t.Errorf("a, x = %q, %q; want v3 a, v2 x", a, x)
			}
			wantNoJournal(t, journals)
			if temps := tempsIn(t, dir); len(temps) != 0 {
				t.Errorf("new files left: %q", temps)
			}
		})
	}
}

// TestTakeoverFinishesTheRestOfTheSetCutShort (L2 of review 5): the set
// cut short is a, x, a renamed; the next install writes a only. It gives
// up a, and x, which that set began, is finished too: a v3, x v2.
func TestTakeoverFinishesTheRestOfTheSetCutShort(t *testing.T) {
	dir, journals := filepath.Join(t.TempDir(), "bin"), t.TempDir()
	ax := func(v string) []Change {
		changes := version(dir, v)[:1]
		return append(changes, Change{Name: "x", Revision: v, Dest: filepath.Join(dir, "x"), Data: []byte(v + " x"), Mode: 0o755})
	}
	if err := Install(t.Context(), journals, ax("v1"), Options{Stderr: io.Discard}); err != nil {
		t.Fatal(err)
	}
	stopAt(t, journals, ax("v2"), Options{}, "renamed a")
	out := &strings.Builder{}
	if err := Install(t.Context(), journals, version(dir, "v3")[:1], Options{Stderr: out}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "graft: an install of a, x was cut short; this install replaces a of it and finishes the rest\n") {
		t.Errorf("the install did not say what it replaces:\n%s", out)
	}
	if a, x := readString(t, filepath.Join(dir, "a")), readString(t, filepath.Join(dir, "x")); a != "v3 a" || x != "v2 x" {
		t.Errorf("a, x = %q, %q; want v3 a, v2 x", a, x)
	}
	wantNoJournal(t, journals)
	if temps := tempsIn(t, dir); len(temps) != 0 {
		t.Errorf("new files left: %q", temps)
	}
}

// TestTakeoverOfASetWaitingForAPersonWarns (a surviving mutant of review
// 5): the rest of a set taken over waits for a person (x is a directory
// now): the install writes its own set, warns naming x and leaves that
// rest for the person.
func TestTakeoverOfASetWaitingForAPersonWarns(t *testing.T) {
	dir, journals := filepath.Join(t.TempDir(), "bin"), t.TempDir()
	ax := func(v string) []Change {
		changes := version(dir, v)[:1]
		return append(changes, Change{Name: "x", Revision: v, Dest: filepath.Join(dir, "x"), Data: []byte(v + " x"), Mode: 0o755})
	}
	if err := Install(t.Context(), journals, ax("v1"), Options{Stderr: io.Discard}); err != nil {
		t.Fatal(err)
	}
	stopAt(t, journals, ax("v2"), Options{}, "renamed a")
	x := filepath.Join(dir, "x")
	if err := os.Remove(x); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(x, 0o755); err != nil {
		t.Fatal(err)
	}
	out := &strings.Builder{}
	if err := Install(t.Context(), journals, version(dir, "v3")[:1], Options{Stderr: out}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "graft: warning: the install set of x is broken: "+x+" is not a file") {
		t.Errorf("the install did not warn of the rest:\n%s", out)
	}
	if a := readString(t, filepath.Join(dir, "a")); a != "v3 a" {
		t.Errorf("a = %q, want v3 a", a)
	}
	outcomes, err := Finish(t.Context(), journals, Options{Stderr: io.Discard})
	if err != nil || len(outcomes) != 1 || outcomes[0].Broken == nil || !slices.Equal(outcomes[0].Dests, []string{x}) {
		t.Fatalf("Finish = %+v, %v; want x waiting for a person", outcomes, err)
	}
}

// TestHostLockThatCannotBeOpenedKeepsBegunRenames (a surviving mutant of
// review 5): the host's install lock cannot be opened (a directory in its
// place). Renames begun by a journal there stay pending (exit 4) with the
// journal; with none begun the copy goes and the host is untouched.
func TestHostLockThatCannotBeOpenedKeepsBegunRenames(t *testing.T) {
	path := hostPath(t, false)
	dir, sums := hostSet(t, map[string]string{"a": "v2 a", "b": "v1 b"}, map[string]string{"a": "v2 a", "b": "v2 b"})
	if err := os.Mkdir(filepath.Join(dir, ".graft-install.lock"), 0o755); err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(dir, TempPrefix+"id1.journal")
	if err := os.WriteFile(journal, []byte("1:2 x 3:4 y a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := runScript(t, path, dir, "id1", "finish", sums); code != hostBroken {
		t.Errorf("with renames begun: exit %d, want %d:\n%s", code, hostBroken, out)
	}
	if _, err := os.Stat(journal); err != nil {
		t.Errorf("the host journal: %v; want it kept", err)
	}
	staging := filepath.Join(dir, TempPrefix+"id2")
	if err := os.MkdirAll(staging, 0o755); err != nil {
		t.Fatal(err)
	}
	if code, out := runScript(t, path, dir, "id2", "finish", sums); code != hostUntouched {
		t.Errorf("with none begun: exit %d, want %d:\n%s", code, hostUntouched, out)
	}
	if _, err := os.Stat(staging); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the copy with no renames begun: %v; want it gone", err)
	}
}

// TestInstallOfWhatIsThereReplacesACutShortSet: an install of the set as
// the destinations hold it now (a v2, b v1) changes no file, yet it
// replaces the journal cut short there: the set stays as installed, the
// next deploy does not finish b to v2.
func TestInstallOfWhatIsThereReplacesACutShortSet(t *testing.T) {
	dir, journals := v2CutShort(t)
	now := version(dir, "v2")
	now[1].Data = []byte("v1 b")
	if err := Install(t.Context(), journals, now, Options{Stderr: io.Discard}); err != nil {
		t.Fatal(err)
	}
	if _, err := Finish(t.Context(), journals, Options{Stderr: io.Discard}); err != nil {
		t.Fatal(err)
	}
	wantSet(t, dir, "v2 a", "v1 b")
	wantNoJournal(t, journals)
	if temps := tempsIn(t, dir); len(temps) != 0 {
		t.Errorf("new files left: %q", temps)
	}
}

// TestReplacedJournalGoneBeforeItsReplacerIsFinished: the journal an
// install replaced is gone (taken over whole, no host of its own) while
// the install's own waits for pc. Finishing it later finds nothing to take
// over and says nothing of it.
func TestReplacedJournalGoneBeforeItsReplacerIsFinished(t *testing.T) {
	dir, journals := v2CutShort(t)
	logs := hostCommands(t)
	exitWith(t, logs, "ssh", "255")
	o := Options{Stderr: io.Discard, Hosts: []string{"pc"}, Record: noRecord}
	if err := Install(t.Context(), journals, version(dir, "v3"), o); err != nil {
		t.Fatal(err)
	}
	if ids, _ := Journals(journals); len(ids) != 1 {
		t.Fatalf("journals = %q, want the install's own, waiting for pc", ids)
	}
	exitWith(t, logs, "ssh", "")
	said := &strings.Builder{}
	outcomes, err := Finish(t.Context(), journals, Options{Stderr: said, Record: noRecord})
	if err != nil || len(outcomes) != 1 || outcomes[0].Broken != nil || len(outcomes[0].Pending) != 0 {
		t.Fatalf("Finish = %+v, %v; want the install finished on pc", outcomes, err)
	}
	if strings.Contains(said.String(), "warning") {
		t.Errorf("the finish warned:\n%s", said)
	}
	wantSet(t, dir, "v3 a", "v3 b")
	wantNoJournal(t, journals)
}
