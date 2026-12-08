package installset

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func noRecord(string, string, string) error { return nil }

// set writes the old set a, b into a new directory and returns the
// directory, the journals' directory and the changes to the new set. The
// new files differ from the old ones in size too.
func set(t *testing.T) (dir, journals string, changes []Change) {
	t.Helper()
	dir, journals = filepath.Join(t.TempDir(), "bin"), t.TempDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		dest := filepath.Join(dir, name)
		if err := os.WriteFile(dest, []byte("old "+name), 0o755); err != nil {
			t.Fatal(err)
		}
		changes = append(changes, Change{Name: name, Revision: "0123456789", Dest: dest, Data: []byte("new " + name + "!"), Mode: 0o755})
	}
	return dir, journals, changes
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func holds(t *testing.T, dir, want string) {
	t.Helper()
	for _, name := range []string{"a", "b"} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || !strings.HasPrefix(string(got), want+" "+name) {
			t.Errorf("%s = %q, %v; want it %s", name, got, err, want)
		}
	}
}

// TestFailedInstallWriteLeavesTheOldSet: a write that fails on a later file
// (a full disk) leaves every destination old, the earlier one too, no
// temporary file and no journal behind.
func TestFailedInstallWriteLeavesTheOldSet(t *testing.T) {
	dir, journals, changes := set(t)
	saved := createTemp
	t.Cleanup(func() { createTemp = saved })
	full := errors.New("no space left on device")
	created := 0
	createTemp = func(dir string) (*os.File, error) {
		if created++; created == 2 {
			return nil, full
		}
		return saved(dir)
	}
	if err := Install(t.Context(), journals, changes, Options{Stderr: io.Discard}); !errors.Is(err, full) {
		t.Fatalf("Install = %v, want the failed write", err)
	}
	holds(t, dir, "old")
	if got := names(t, dir); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("directory = %q, want no temporary file left", got)
	}
	if ids, err := Journals(journals); err != nil || len(ids) != 0 {
		t.Errorf("journals = %q, %v; want none", ids, err)
	}

	createTemp = saved
	if err := Install(t.Context(), journals, changes, Options{Stderr: io.Discard}); err != nil {
		t.Fatal(err)
	}
	holds(t, dir, "new")
	if ids, err := Journals(journals); err != nil || len(ids) != 0 {
		t.Errorf("journals = %q, %v; want none after the install", ids, err)
	}
}

// TestFailedTemporaryWriteLeavesNoFile: a write into the temporary file
// that fails (here the file is open read-only, as a full disk fails a write
// into a created file) removes that file and the earlier one, and leaves
// every destination old.
func TestFailedTemporaryWriteLeavesNoFile(t *testing.T) {
	dir, journals, changes := set(t)
	saved := createTemp
	t.Cleanup(func() { createTemp = saved })
	created := 0
	createTemp = func(dir string) (*os.File, error) {
		tmp, err := saved(dir)
		if created++; err != nil || created != 2 {
			return tmp, err
		}
		if err := tmp.Close(); err != nil {
			return nil, err
		}
		return os.Open(tmp.Name())
	}
	err := Install(t.Context(), journals, changes, Options{Stderr: io.Discard})
	if err == nil || !strings.Contains(err.Error(), "writing temporary file") {
		t.Fatalf("Install = %v, want the failed write", err)
	}
	if created != 2 {
		t.Fatalf("created %d temporary files, want 2", created)
	}
	holds(t, dir, "old")
	if got := names(t, dir); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("directory = %q, want no temporary file left", got)
	}
}

// TestADirectoryDestinationIsRefusedBeforeTheJournal: a destination that
// is a directory fails the install before anything is written.
func TestADirectoryDestinationIsRefusedBeforeTheJournal(t *testing.T) {
	dir, journals, changes := set(t)
	if err := os.Remove(filepath.Join(dir, "b")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := Install(t.Context(), journals, changes, Options{Stderr: io.Discard})
	if err == nil || !strings.Contains(err.Error(), filepath.Join(dir, "b")+" is not a file") {
		t.Fatalf("Install = %v, want b refused as not a file", err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "a")); err != nil || string(got) != "old a" {
		t.Errorf("a = %q, %v; want it old", got, err)
	}
	if got := names(t, dir); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("directory = %q, want no temporary file left", got)
	}
	if ids, err := Journals(journals); err != nil || len(ids) != 0 {
		t.Errorf("journals = %q, %v; want none", ids, err)
	}
}

// TestRenameFailureKeepsTheJournalUntilTheCauseIsGone (HIGH 2 of review 3):
// the second rename fails (a directory took b's place after the journal);
// the install fails naming b, the journal stays, a finish refuses while
// the directory stands and finishes the set once it is gone.
func TestRenameFailureKeepsTheJournalUntilTheCauseIsGone(t *testing.T) {
	dir, journals, changes := set(t)
	b := filepath.Join(dir, "b")
	point := func(name string) {
		if name != "renamed a" {
			return
		}
		if err := os.Remove(b); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(b, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	err := Install(t.Context(), journals, changes, Options{Stderr: io.Discard, Point: point})
	if err == nil || !strings.Contains(err.Error(), "replacing "+b) {
		t.Fatalf("Install = %v, want the failed rename of b", err)
	}
	ids, err := Journals(journals)
	if err != nil || len(ids) != 1 {
		t.Fatalf("journals = %q, %v; want the install's", ids, err)
	}
	outcomes, err := Finish(t.Context(), journals, Options{Stderr: io.Discard})
	if err != nil || len(outcomes) != 1 || outcomes[0].Broken == nil || !strings.Contains(outcomes[0].Broken.Error(), b+" is not a file") {
		t.Fatalf("Finish = %+v, %v; want the set broken at b", outcomes, err)
	}
	if !outcomes[0].Overlaps([]string{b}) || outcomes[0].Overlaps([]string{filepath.Join(dir, "c")}) {
		t.Errorf("the outcome's destinations = %q", outcomes[0].Dests)
	}
	if err := os.Remove(b); err != nil {
		t.Fatal(err)
	}
	if outcomes, err = Finish(t.Context(), journals, Options{Stderr: io.Discard}); err != nil || outcomes[0].Broken != nil {
		t.Fatalf("Finish after the directory went = %+v, %v", outcomes, err)
	}
	holds(t, dir, "new")
	if got := names(t, dir); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("directory = %q, want the set alone", got)
	}
}

// stopAt runs Install until point and stops it there as a kill would: the
// rest of Install does not run.
func stopAt(t *testing.T, journals string, changes []Change, o Options, point string) {
	t.Helper()
	o.Stderr = io.Discard
	if o.Record == nil {
		o.Record = noRecord
	}
	o.Point = func(name string) {
		if name == point {
			panic(stopped{})
		}
	}
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(stopped); !ok {
				panic(r)
			}
		}
	}()
	err := Install(t.Context(), journals, changes, o)
	t.Fatalf("Install ended (%v) before %q", err, point)
}

type stopped struct{}

// TestMetadataChangesKeepTheSetFinishable (probes p1 and p2 of adversary
// 5): after the first rename, b is touched, its mode set again, linked and
// unlinked; it holds the same bytes and inode, so the finish renames it.
func TestMetadataChangesKeepTheSetFinishable(t *testing.T) {
	dir, journals, changes := set(t)
	stopAt(t, journals, changes, Options{}, "renamed a")
	b := filepath.Join(dir, "b")
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(b, later, later); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(b, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(b, b+".bak"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(b + ".bak"); err != nil {
		t.Fatal(err)
	}
	outcomes, err := Finish(t.Context(), journals, Options{Stderr: io.Discard})
	if err != nil || len(outcomes) != 1 || outcomes[0].Broken != nil {
		t.Fatalf("Finish = %+v, %v", outcomes, err)
	}
	holds(t, dir, "new")
}

// overtakenOnce finishes the journals and wants the one there overtaken:
// no error, nothing broken, the line said, the journal and the new files
// beside dir's destinations gone.
func overtakenOnce(t *testing.T, dir, journals string) {
	t.Helper()
	out := &strings.Builder{}
	outcomes, err := Finish(t.Context(), journals, Options{Stderr: out})
	if err != nil || len(outcomes) != 1 || outcomes[0].Broken != nil || len(outcomes[0].Pending) != 0 {
		t.Fatalf("Finish = %+v, %v; want the set overtaken", outcomes, err)
	}
	if !strings.Contains(out.String(), "cut short was overtaken: ") {
		t.Errorf("the finish did not say the set was overtaken:\n%s", out)
	}
	if ids, _ := Journals(journals); len(ids) != 0 {
		t.Errorf("journals = %q, want none", ids)
	}
	if got := names(t, dir); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("directory = %q, want the new files gone", got)
	}
}

func readString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// replaceWith puts data at path as another writer does: a new file renamed
// over it.
func replaceWith(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path+".other", []byte(data), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".other", path); err != nil {
		t.Fatal(err)
	}
}

// TestPartOfTheSetChangedIsOvertaken (H2 of review 4): after the first
// rename b is rewritten by someone else, who wrote after this journal and
// read the set as it was then. The set is theirs: the finish renames
// nothing more, removes the new files and the journal, and no deploy
// waits for a person.
func TestPartOfTheSetChangedIsOvertaken(t *testing.T) {
	dir, journals, changes := set(t)
	stopAt(t, journals, changes, Options{}, "renamed a")
	replaceWith(t, filepath.Join(dir, "b"), "other b")
	overtakenOnce(t, dir, journals)
	if got := readString(t, filepath.Join(dir, "b")); got != "other b" {
		t.Errorf("b = %q, want the other writer's", got)
	}
}

// TestDoneNeedsTheNewContent (L7 of adversary 5): a after its rename is
// rewritten in place: the same inode, other bytes. It is not taken for
// done: the set is someone else's, and b is not renamed.
func TestDoneNeedsTheNewContent(t *testing.T) {
	dir, journals, changes := set(t)
	stopAt(t, journals, changes, Options{}, "renamed a")
	if err := os.WriteFile(filepath.Join(dir, "a"), []byte("other a!"), 0o755); err != nil {
		t.Fatal(err)
	}
	overtakenOnce(t, dir, journals)
	if got := readString(t, filepath.Join(dir, "b")); got != "old b" {
		t.Errorf("b = %q, want it left old", got)
	}
}

// TestDoneNeedsTheNewFileItself (a surviving mutant of review 4): a after
// its rename is replaced by another file with the same bytes. Someone else
// wrote it, reading the set as it was: b is not renamed.
func TestDoneNeedsTheNewFileItself(t *testing.T) {
	dir, journals, changes := set(t)
	stopAt(t, journals, changes, Options{}, "renamed a")
	replaceWith(t, filepath.Join(dir, "a"), "new a!")
	overtakenOnce(t, dir, journals)
	if got := readString(t, filepath.Join(dir, "b")); got != "old b" {
		t.Errorf("b = %q, want it left old", got)
	}
}

// TestWholeSetChangedIsOvertaken: before any rename both files are
// replaced by someone else; the finish leaves them, removes its temporary
// files and the journal, and says so.
func TestWholeSetChangedIsOvertaken(t *testing.T) {
	dir, journals, changes := set(t)
	stopAt(t, journals, changes, Options{}, "journal")
	for _, name := range []string{"a", "b"} {
		tmp := filepath.Join(dir, "x"+name)
		if err := os.WriteFile(tmp, []byte("other "+name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	out := &strings.Builder{}
	outcomes, err := Finish(t.Context(), journals, Options{Stderr: out})
	if err != nil || len(outcomes) != 1 || outcomes[0].Broken != nil {
		t.Fatalf("Finish = %+v, %v", outcomes, err)
	}
	if !strings.Contains(out.String(), "was overtaken") {
		t.Errorf("the finish did not say the set was overtaken:\n%s", out)
	}
	holds(t, dir, "other")
	if got := names(t, dir); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("directory = %q, want the temporary files gone", got)
	}
	if ids, _ := Journals(journals); len(ids) != 0 {
		t.Errorf("journals = %q, want none", ids)
	}
}

// TestOldTemporaryFilesGoTheRestStays: an install removes the temporary
// files in its directory older than an hour that no journal names; a
// younger one (an older graft writing now), a journal of the host side and
// a staging directory of another machine stay.
func TestOldTemporaryFilesGoTheRestStays(t *testing.T) {
	dir, journals, changes := set(t)
	old := time.Now().Add(-2 * time.Hour)
	paths := map[string]bool{
		TempPrefix + "old":         false,
		TempPrefix + "young":       true,
		TempPrefix + "x.journal":   true,
		TempPrefix + "y/a":         true,
		TempPrefix + "y.journal":   true,
		TempPrefix + "z.journal.t": true,
	}
	for name := range paths {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if name != TempPrefix+"young" {
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.Chtimes(filepath.Join(dir, TempPrefix+"y"), old, old); err != nil {
		t.Fatal(err)
	}
	if err := Install(t.Context(), journals, changes, Options{Stderr: io.Discard}); err != nil {
		t.Fatal(err)
	}
	for name, stays := range paths {
		_, err := os.Stat(filepath.Join(dir, name))
		if stays != (err == nil) {
			t.Errorf("%s: stat %v; want it there: %v", name, err, stays)
		}
	}
}

// TestHostScriptHasNoQuote: the host's login shell gets the script in
// single quotes: a quote or a backslash in it would part it there, and fish
// reads a backslash in quotes.
func TestHostScriptHasNoQuote(t *testing.T) {
	if strings.ContainsAny(hostScript, `'\`) {
		t.Fatal("the host script holds a single quote or a backslash")
	}
	j := &journal{ID: "id1", Dir: "/opt/tools", Files: []fileEntry{{Name: "a", Dest: "/opt/tools/a", New: "s1"}}}
	cmd := hostCommand(j, []string{TempPrefix + "old"})
	if !strings.HasPrefix(cmd, "sh -c '") || !strings.Contains(cmd, "' graft-install -- /opt/tools id1 finish a s1 --stale "+TempPrefix+"old") {
		t.Errorf("host command = %q", cmd)
	}
	j.Overtaken = true
	if cmd := hostCommand(j, nil); !strings.Contains(cmd, "' graft-install -- /opt/tools id1 overtaken a s1 --stale") {
		t.Errorf("host command of a set overtaken = %q", cmd)
	}
}

// localSSH is a stand-in ssh for a host whose files lie under $SSH_ROOT
// here: it runs its command past the options and the host as one shell
// command, with the directory after "-- " and rsync's target after ". "
// moved under the root.
const localSSH = "#!/bin/sh\n" +
	"while [ $# -gt 0 ]; do case \"$1\" in -o) shift 2;; -*) shift;; *) break;; esac; done\n" +
	"shift\n" +
	"exec sh -c \"$(printf '%s' \"$*\" | sed \"s#-- '/#-- '$SSH_ROOT/#g; s#-- /#-- $SSH_ROOT/#g; s# \\. /# . $SSH_ROOT/#g\")\"\n"

// TestInstallToAHostWithARealRsync: a real rsync over a stand-in ssh to a
// host whose files lie in a directory here. The host's directory refuses
// the copy first: the host keeps its set old with nothing beside it, and
// the install warns; then the set arrives new there.
func TestInstallToAHostWithARealRsync(t *testing.T) {
	if _, err := exec.LookPath("rsync"); err != nil {
		t.Skip("rsync is not installed")
	}
	if os.Geteuid() == 0 {
		t.Skip("root writes into a directory without write permission")
	}
	bin, root := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(localSSH), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SSH_ROOT", root)
	dir, journals, changes := set(t)
	hostDir := filepath.Join(root, dir)
	if err := os.MkdirAll(hostDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(hostDir, name), []byte("old "+name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(hostDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(hostDir, 0o755) })
	var recorded []string
	o := Options{Stderr: &strings.Builder{}, Hosts: []string{"pc"}, Record: func(host, dest, sum string) error {
		recorded = append(recorded, host+":"+filepath.Base(dest))
		return nil
	}}
	if err := Install(t.Context(), journals, changes, o); err != nil {
		t.Fatal(err)
	}
	out := o.Stderr.(*strings.Builder).String()
	if !strings.Contains(out, "graft: warning: install to pc: rsync: ") || !strings.Contains(out, "not there: a, b") || len(recorded) != 0 {
		t.Errorf("a refused copy: recorded %q, said:\n%s", recorded, out)
	}
	holds(t, hostDir, "old")
	if got := names(t, hostDir); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("host directory = %q, want a and b alone", got)
	}
	if err := os.Chmod(hostDir, 0o755); err != nil {
		t.Fatal(err)
	}
	changes[0].Data, changes[1].Data = []byte("new a!!"), []byte("new b!!")
	if err := Install(t.Context(), journals, changes, o); err != nil {
		t.Fatal(err)
	}
	holds(t, hostDir, "new")
	if got := names(t, hostDir); !slices.Equal(got, []string{".graft-install.lock", "a", "b"}) {
		t.Errorf("host directory = %q, want the set and the host's install lock", got)
	}
	if !slices.Equal(recorded, []string{"pc:a", "pc:b"}) {
		t.Errorf("recorded = %q, want both", recorded)
	}
}

// hostCommands puts a stand-in rsync and ssh on PATH: each logs its
// arguments, one per line, then "---", to its own file, and exits with the
// number in its exit file, 0 without one.
func hostCommands(t *testing.T) (dir string) {
	t.Helper()
	bin, dir := t.TempDir(), t.TempDir()
	for _, name := range []string{"rsync", "ssh"} {
		log, exit := filepath.Join(dir, name), filepath.Join(dir, name+".exit")
		script := "#!/bin/sh\nfor a do printf '%s\\n' \"$a\"; done >> " + log + "\necho --- >> " + log + "\n" +
			"if [ -e " + exit + " ]; then echo 'ssh: connect to host pc: Connection timed out' >&2; exit $(cat " + exit + "); fi\n"
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

// runsOf reads the runs a stand-in logged and empties its log.
func runsOf(t *testing.T, dir, name string) [][]string {
	t.Helper()
	path := filepath.Join(dir, name)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	var runs [][]string
	for run := range strings.SplitSeq(strings.TrimSuffix(string(data), "---\n"), "---\n") {
		runs = append(runs, strings.Split(strings.TrimSuffix(run, "\n"), "\n"))
	}
	return runs
}

func exitWith(t *testing.T, dir, name, code string) {
	t.Helper()
	path := filepath.Join(dir, name+".exit")
	if code == "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return
	}
	if err := os.WriteFile(path, []byte(code), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestInstallHostCopyIsOneRsyncThenOneSSH: every file goes to a host in
// one bounded rsync (--timeout, batch ssh) into a staging directory beside
// the destinations; one ssh then renames them into place by the host's
// journal. A failed rsync renames nothing and removes the staging
// directory unless its ssh failed; then the next renames on that host
// into that directory remove it.
func TestInstallHostCopyIsOneRsyncThenOneSSH(t *testing.T) {
	logs := hostCommands(t)
	_, journals, changes := set(t)
	o := Options{Stderr: io.Discard, Hosts: []string{"pc"}, Record: noRecord}
	if err := Install(t.Context(), journals, changes, o); err != nil {
		t.Fatal(err)
	}
	rsyncs, sshs := runsOf(t, logs, "rsync"), runsOf(t, logs, "ssh")
	if len(rsyncs) != 1 || len(sshs) != 1 {
		t.Fatalf("rsync ran %d times, ssh %d; want once each", len(rsyncs), len(sshs))
	}
	args := rsyncs[0]
	for _, want := range []string{"--timeout=60", "ssh -o BatchMode=yes -o ConnectTimeout=10", changes[0].Dest, changes[1].Dest} {
		if !slices.Contains(args, want) {
			t.Errorf("rsync args lack %s: %q", want, args)
		}
	}
	dir := filepath.Dir(changes[0].Dest)
	stage := strings.TrimPrefix(args[len(args)-1], "pc:")
	if !strings.HasPrefix(stage, filepath.Join(dir, TempPrefix)) || !strings.HasSuffix(stage, "/") {
		t.Fatalf("rsync destination = %s, want a staging directory beside the destinations on pc", args[len(args)-1])
	}
	// The script spans lines: the log holds the arguments one per line.
	ssh := strings.Join(sshs[0], "\n")
	if !strings.HasPrefix(ssh, "-o\nBatchMode=yes\n-o\nConnectTimeout=10\n") || !strings.Contains(ssh, "\npc\nsh -c '") || !strings.Contains(ssh, "' graft-install -- "+dir+" ") {
		t.Errorf("ssh args = %q, want batch ssh to pc running the host script in %s", ssh, dir)
	}

	for _, c := range []struct {
		rsync string
		stale bool
	}{{rsync: "23"}, {rsync: "255", stale: true}} {
		exitWith(t, logs, "rsync", c.rsync)
		if err := Install(t.Context(), journals, changes, o); err != nil {
			t.Fatal(err)
		}
		runsOf(t, logs, "rsync")
		sshs = runsOf(t, logs, "ssh")
		switch {
		case !c.stale && (len(sshs) != 1 || !strings.HasPrefix(sshs[0][len(sshs[0])-1], "rm -rf -- "+filepath.Join(dir, TempPrefix))):
			t.Errorf("rsync exit %s: ssh runs = %q, want one removing the staging directory", c.rsync, sshs)
		case c.stale && len(sshs) != 0:
			t.Errorf("rsync exit %s, its ssh failed: ssh ran %q, want no other connection", c.rsync, sshs)
		}
		if ids, _ := Journals(journals); len(ids) != 0 {
			t.Errorf("rsync exit %s: journals %q, want none: the host is left as it was", c.rsync, ids)
		}
	}
	stale, err := staleFor(journals, "pc", dir)
	if err != nil || len(stale) != 1 {
		t.Fatalf("stale = %q, %v; want the staging directory of the failed ssh", stale, err)
	}
	exitWith(t, logs, "rsync", "")
	if err := Install(t.Context(), journals, changes, o); err != nil {
		t.Fatal(err)
	}
	if sshs = runsOf(t, logs, "ssh"); len(sshs) != 1 || !strings.HasSuffix(strings.Join(sshs[0], "\n"), " --stale "+stale[0]) {
		t.Errorf("ssh runs = %q, want the renames to remove %s", sshs, stale[0])
	}
	if left, err := staleFor(journals, "pc", dir); err != nil || len(left) != 0 {
		t.Errorf("stale after the renames = %q, %v; want none", left, err)
	}
}

// TestHostCopyChecksTheFilesHereFirst (L6 of adversary 5): rsync sends what
// the destinations here hold; one rewritten after its rename is not sent:
// the host is left as it was and the install warns.
func TestHostCopyChecksTheFilesHereFirst(t *testing.T) {
	logs := hostCommands(t)
	dir, journals, changes := set(t)
	out := &strings.Builder{}
	point := func(name string) {
		if name == "here" {
			if err := os.WriteFile(filepath.Join(dir, "a"), []byte("other a"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := Install(t.Context(), journals, changes, Options{Stderr: out, Hosts: []string{"pc"}, Record: noRecord, Point: point}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "graft: warning: install to pc: the files here are not the set: "+filepath.Join(dir, "a")+" changed since; not there: a, b") {
		t.Errorf("the install did not warn:\n%s", out)
	}
	if runs := runsOf(t, logs, "rsync"); len(runs) != 0 {
		t.Errorf("rsync ran %q; want nothing sent", runs)
	}
}

// TestHostWithoutFlockIsLeftOld (L4 of adversary 5): a host without flock
// renames nothing: its set stays old with nothing beside it, and the
// install warns.
func TestHostWithoutFlockIsLeftOld(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root")
	}
	hostBin, bin, root := t.TempDir(), t.TempDir(), t.TempDir()
	for _, name := range []string{"sh", "rsync", "cut", "sha256sum", "stat", "readlink", "mv", "rm", "sync", "mkdir", "cat"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Skipf("%s is not installed", name)
		}
		if err := os.Symlink(path, filepath.Join(hostBin, name)); err != nil {
			t.Fatal(err)
		}
	}
	// The host's commands are those of hostBin, without flock.
	ssh := strings.Replace(localSSH, "exec sh -c ", "exec env PATH="+hostBin+" sh -c ", 1)
	if ssh == localSSH {
		t.Fatal("the stand-in ssh changed: no exec to give the host's PATH")
	}
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(ssh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SSH_ROOT", root)
	dir, journals, changes := set(t)
	hostDir := filepath.Join(root, dir)
	if err := os.MkdirAll(hostDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(hostDir, name), []byte("old "+name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	out := &strings.Builder{}
	if err := Install(t.Context(), journals, changes, Options{Stderr: out, Hosts: []string{"pc"}, Record: noRecord}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "no flock on the host") || !strings.Contains(out.String(), "not there: a, b") {
		t.Errorf("the install did not warn:\n%s", out)
	}
	holds(t, hostDir, "old")
	if got := names(t, hostDir); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("host directory = %q, want a and b alone", got)
	}
	if ids, _ := Journals(journals); len(ids) != 0 {
		t.Errorf("journals = %q, want none", ids)
	}
}

// TestUnchangedFileCountsAsDone: a file of the step the destination holds
// already is in the journal without a new file; an install killed before
// its renames is finished by renaming the rest.
func TestUnchangedFileCountsAsDone(t *testing.T) {
	dir, journals, changes := set(t)
	changes[0].Data = []byte("old a")
	stopAt(t, journals, changes, Options{}, "journal")
	outcomes, err := Finish(t.Context(), journals, Options{Stderr: io.Discard})
	if err != nil || len(outcomes) != 1 || outcomes[0].Broken != nil {
		t.Fatalf("Finish = %+v, %v", outcomes, err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "b")); err != nil || string(got) != "new b!" {
		t.Errorf("b = %q, %v; want it new", got, err)
	}
}

// TestOvertakenSetIsNotLookedAtAgain: a set found overtaken is someone
// else's for good: a finish cut short after that, then b put back as it
// was, removes the journal; it does not find a set whose new file b is
// gone after a was renamed.
func TestOvertakenSetIsNotLookedAtAgain(t *testing.T) {
	dir, journals, changes := set(t)
	stopAt(t, journals, changes, Options{}, "renamed a")
	for _, name := range []string{"b"} {
		path := filepath.Join(dir, name)
		if err := os.Rename(path, path+".bak"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("other "+name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(stopped); !ok {
					panic(r)
				}
			}
		}()
		_, _ = Finish(t.Context(), journals, Options{Stderr: io.Discard, Point: func(name string) {
			if name == "here" {
				panic(stopped{})
			}
		}})
		t.Fatal("the finish was not cut short")
	}()
	for _, name := range []string{"b"} {
		path := filepath.Join(dir, name)
		if err := os.Rename(path+".bak", path); err != nil {
			t.Fatal(err)
		}
	}
	outcomes, err := Finish(t.Context(), journals, Options{Stderr: io.Discard})
	if err != nil || len(outcomes) != 1 || outcomes[0].Broken != nil {
		t.Fatalf("Finish = %+v, %v", outcomes, err)
	}
	if got := readString(t, filepath.Join(dir, "b")); got != "old b" {
		t.Errorf("b = %q, want it as put back", got)
	}
	if ids, _ := Journals(journals); len(ids) != 0 {
		t.Errorf("journals = %q, want none", ids)
	}
}
