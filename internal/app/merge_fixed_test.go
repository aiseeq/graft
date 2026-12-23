package app

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	akitproc "github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/lock"
)

const (
	fixedTreeConfig = "schema: 1\nversion: {mode: none}\nmerge: {tree: fixed}\n"
	plainTreeConfig = "schema: 1\nversion: {mode: none}\n"
	// deadPID is above the largest pid Linux gives.
	deadPID = 2147483647
)

// fixedMergeFixture is a repository with a remote, a calm machine and a cache
// of its own. Its gate writes the path of every merge tree to log.
type fixedMergeFixture struct {
	*syncPushFixture
	log      string
	branches int
}

func newFixedMergeFixture(t *testing.T, cfg string, files map[string]string) *fixedMergeFixture {
	t.Helper()
	f := &fixedMergeFixture{syncPushFixture: newSyncPushFixture(t, false)}
	f.log = filepath.Join(f.root, "trees")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := writeTestLoadConfig(os.Getenv("XDG_CONFIG_HOME")); err != nil {
		t.Fatal(err)
	}
	machine := t.TempDir()
	calm := "some avg10=0.00 avg60=0.00 avg300=0.00 total=1\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=1\n"
	f.put(filepath.Join(machine, "pressure/io"), calm)
	f.put(filepath.Join(machine, "pressure/memory"), calm)
	f.put(filepath.Join(machine, "vmstat"), "pswpin 7\npswpout 3\n")
	f.put(filepath.Join(machine, "loadavg"), "0.00 0.00 0.00 1/100 1\n")
	f.put(filepath.Join(machine, "stat"), "cpu  1 1 1 1\ncpu0 1 1 1 1\ncpu1 1 1 1 1\nprocs_running 1\n")
	t.Setenv("GRAFT_PROC", machine)
	if !strings.Contains(cfg, "gate:") {
		cfg += "gate: []\n"
	}
	f.put(filepath.Join(f.work, ".graft.yaml"), strings.Replace(cfg, "gate: [", "gate: [{sh: 'pwd >> "+f.log+"'}, ", 1))
	for name, data := range files {
		f.put(filepath.Join(f.work, name), data)
	}
	f.git(f.work, "add", "-A")
	f.git(f.work, "commit", "-q", "--allow-empty", "-m", "config")
	f.git(f.work, "push", "-q", "origin", "main")
	return f
}

func (f *fixedMergeFixture) put(path, data string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// branch commits edit, or a new file, on a new branch.
func (f *fixedMergeFixture) branch(edit func()) string {
	f.t.Helper()
	f.branches++
	name := fmt.Sprintf("feature/PROJ-%d", f.branches)
	f.git(f.work, "checkout", "-q", "-b", name)
	if edit == nil {
		edit = func() { f.put(filepath.Join(f.work, fmt.Sprintf("new/%d", f.branches)), name) }
	}
	edit()
	f.git(f.work, "add", "-A")
	f.git(f.work, "commit", "-q", "-m", "edit")
	f.git(f.work, "checkout", "-q", "main")
	return name
}

func (f *fixedMergeFixture) merge(branch string) (string, error) {
	var out bytes.Buffer
	err := (&App{Dir: f.work, Stdout: &out, Stderr: &out}).Merge(context.Background(), MergeOptions{Branch: branch})
	return out.String(), err
}

// merged merges a new branch and returns the output and where its tree was.
func (f *fixedMergeFixture) merged(edit func()) (out, tree string) {
	f.t.Helper()
	out, err := f.merge(f.branch(edit))
	if err != nil {
		f.t.Fatalf("merge: %v\n%s", err, out)
	}
	return out, f.lastTree()
}

func (f *fixedMergeFixture) lastTree() string {
	f.t.Helper()
	data, err := os.ReadFile(f.log)
	if err != nil {
		f.t.Fatal(err)
	}
	lines := strings.Fields(string(data))
	return lines[len(lines)-1]
}

func (f *fixedMergeFixture) repo() *gitx.Repo {
	f.t.Helper()
	repo, err := gitx.Open(f.work)
	if err != nil {
		f.t.Fatal(err)
	}
	return repo
}

func (f *fixedMergeFixture) fixedRoot() string {
	f.t.Helper()
	root, err := fixedMergeRoot(f.repo())
	if err != nil {
		f.t.Fatal(err)
	}
	return root
}

func (f *fixedMergeFixture) clean(o WorktreeCleanOptions) string {
	f.t.Helper()
	var out bytes.Buffer
	o.Trunk = "origin/main"
	if err := (&App{Dir: f.work, Stdout: &out, Stderr: &out}).WorktreeClean(context.Background(), o); err != nil {
		f.t.Fatalf("worktree clean: %v\n%s", err, out.String())
	}
	return out.String()
}

// killedMerge leaves what a merge killed by pid's end leaves.
func (f *fixedMergeFixture) killedMerge(pid int) string {
	f.t.Helper()
	root := f.fixedRoot()
	if err := os.MkdirAll(root, 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := writeMergeOwner(root, f.repo(), pid); err != nil {
		f.t.Fatal(err)
	}
	tree := filepath.Join(root, "tree")
	f.git(f.work, "worktree", "add", "-q", "--detach", tree, "main")
	f.put(filepath.Join(tree, "left"), "by the killed merge\n")
	return tree
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// TestMergeTreeSetting: merge.tree of the trunk decides, else the user's, and
// without either the tree is temporary as before.
func TestMergeTreeSetting(t *testing.T) {
	for _, tc := range []struct {
		name, project, user string
		fixed               bool
	}{
		{"neither", "", "", false},
		{"project", "merge: {tree: fixed}\n", "", true},
		{"user", "", "merge: {tree: fixed}\n", true},
		{"user, project has other merge keys", "merge: {deps: []}\n", "merge: {tree: fixed}\n", true},
		{"project overrides user", "merge: {tree: temporary}\n", "merge: {tree: fixed}\n", false},
		{"project overrides user back", "merge: {tree: fixed}\n", "merge: {tree: temporary}\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixedMergeFixture(t, plainTreeConfig+tc.project, nil)
			f.put(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "graft/config.yaml"), testLoadConfig+tc.user)
			out, tree := f.merged(nil)
			want := os.TempDir()
			if tc.fixed {
				want = f.fixedRoot()
			}
			if !pathWithin(want, tree) || strings.Contains(out, "warning") {
				t.Errorf("tree %s, want it in %s\n%s", tree, want, out)
			}
			if exists(tree) || strings.Count(f.git(f.work, "worktree", "list"), "\n") != 0 {
				t.Errorf("the merge tree is left behind")
			}
			if exists(filepath.Dir(f.fixedRoot())) != tc.fixed {
				t.Errorf("the directory of fixed trees: there is %v", !tc.fixed)
			}
		})
	}
}

// TestMergeTreeSettingUnread: the gate refuses a broken user config, but a
// merge gets there in a temporary tree, as before the setting.
func TestMergeTreeSettingUnread(t *testing.T) {
	f := newFixedMergeFixture(t, plainTreeConfig, nil)
	f.put(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "graft/config.yaml"), testLoadConfig+"merge: {tree: kept}\n")
	out, err := f.merge(f.branch(nil))
	if err == nil || !strings.Contains(err.Error(), "merge gate failed") || exists(filepath.Dir(f.fixedRoot())) ||
		!strings.Contains(out, "merge.tree: using a temporary tree: ") || !strings.Contains(out, `"kept" is neither fixed nor temporary`) {
		t.Errorf("err %v\n%s", err, out)
	}
}

// TestMergeFixedTreeReusesGoTestResults: the second merge takes the result of
// a test that reads files from go test's cache, and a file changed in place
// with its size kept brings the test back.
func TestMergeFixedTreeReusesGoTestResults(t *testing.T) {
	allow := filepath.Join(t.TempDir(), "allow")
	f := newFixedMergeFixture(t, fixedTreeConfig+"gate: [[go, test, ./...], {sh: 'test ! -e "+allow+".not'}]\n", map[string]string{
		"go.mod": "module example.invalid/projecta\n\ngo 1.22\n",
		"root_test.go": `package projecta

import (
	"os"
	"testing"
)

func TestRoot(t *testing.T) {
	if _, err := os.ReadDir("."); err != nil {
		t.Fatal(err)
	}
}
`,
		"reader/testdata/sub/in": "v1\n",
		"reader/reader_test.go": `package reader

import (
	"os"
	"strings"
	"testing"
)

func TestRead(t *testing.T) {
	if _, err := os.ReadDir("testdata"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat("testdata/link"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile("testdata/link")
	if err != nil || !strings.HasPrefix(string(data), "v") {
		t.Fatalf("%q, %v", data, err)
	}
}
`,
	})
	if err := os.Symlink("sub/in", filepath.Join(f.work, "reader/testdata/link")); err != nil {
		t.Fatal(err)
	}
	line := func(out, pkg string) string {
		t.Helper()
		for l := range strings.SplitSeq(out, "\n") {
			if strings.Contains(l, "example.invalid/"+pkg+"\t") {
				return l
			}
		}
		t.Fatalf("no result of %s\n%s", pkg, out)
		return ""
	}
	cached := func(out, pkg string, want bool) {
		t.Helper()
		if l := line(out, pkg); strings.Contains(l, "(cached)") != want {
			t.Errorf("%q, want cached %v", l, want)
		}
	}
	out, _ := f.merged(func() {}) // the symlink
	cached(out, "projecta/reader", false)
	out, _ = f.merged(nil)
	cached(out, "projecta/reader", true)
	in := filepath.Join(f.work, "reader/testdata/sub/in")
	out, _ = f.merged(func() { f.put(in, "v2\n") })
	cached(out, "projecta/reader", false)

	// A merge repeated after a failed later step has the same tree.
	f.put(allow+".not", "")
	again := f.branch(nil)
	if out, err := f.merge(again); err == nil {
		t.Fatalf("the gate passed\n%s", out)
	}
	if err := os.Remove(allow + ".not"); err != nil {
		t.Fatal(err)
	}
	out, err := f.merge(again)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	cached(out, "projecta", true)
	cached(out, "projecta/reader", true)

	if out, err := f.merge(f.branch(func() { f.put(in, "x2\n") })); err == nil {
		t.Errorf("a merge passed on the result of the former testdata\n%s", out)
	}
}

func TestStampTree(t *testing.T) {
	f := newFixedMergeFixture(t, plainTreeConfig, map[string]string{
		"a": "one\n", "dir/same": "one\n", "b": "two\n", "dir/sub/c": "three\n", "with space\nand line": "x",
	})
	if err := os.Symlink("a", filepath.Join(f.work, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", filepath.Join(f.work, "dangling")); err != nil {
		t.Fatal(err)
	}
	f.git(f.work, "add", "-A")
	f.git(f.work, "commit", "-q", "-m", "links")
	stamp := func(name string) map[string]time.Time {
		t.Helper()
		dir := filepath.Join(f.root, name)
		f.git(f.work, "worktree", "add", "-q", "--detach", dir, "main")
		tree, err := gitx.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, dirs := range []bool{false, true} {
			if err := stampTree(tree, dirs); err != nil {
				t.Fatal(err)
			}
		}
		// diff-files compares with the index as it is: a line is a file
		// git status would have to read.
		if out := f.git(dir, "diff-files"); out != "" {
			t.Errorf("the index has other times:\n%s", out)
		}
		if out := f.git(dir, "status", "--porcelain"); out != "" {
			t.Errorf("status: %s", out)
		}
		times := map[string]time.Time{}
		for _, path := range []string{".", "a", "b", "dir", "dir/same", "dir/sub", "dir/sub/c", "link", "dangling", "with space\nand line"} {
			info, err := os.Lstat(filepath.Join(dir, path))
			if err != nil {
				t.Fatal(err)
			}
			times[path] = info.ModTime()
			if y := info.ModTime().UTC().Year(); y < 2000 || y > 2018 {
				t.Errorf("%q has the time %s", path, info.ModTime())
			}
		}
		return times
	}
	first, second := stamp("one"), stamp("two")
	for path, at := range first {
		if !second[path].Equal(at) {
			t.Errorf("%q: %s in one tree, %s in the other", path, at, second[path])
		}
	}
	if !first["a"].Equal(first["dir/same"]) || first["a"].Equal(first["b"]) || first["a"].Equal(first["link"]) {
		t.Errorf("times do not follow the content: %v", first)
	}

	f.put(filepath.Join(f.work, "dir/sub/c"), "THREE\n")
	f.git(f.work, "commit", "-qam", "edit")
	third := stamp("three")
	for path, at := range first {
		changed := path == "." || path == "dir" || path == "dir/sub" || path == "dir/sub/c"
		if third[path].Equal(at) == changed {
			t.Errorf("%q: time %s, before the edit of dir/sub/c %s", path, third[path], at)
		}
	}

	// The same blobs may be written differently now.
	f.put(filepath.Join(f.work, "dir/.gitattributes"), "* -text\n")
	f.git(f.work, "add", "-A")
	f.git(f.work, "commit", "-qm", "attributes")
	if fourth := stamp("four"); fourth["b"].Equal(third["b"]) {
		t.Error("new attributes keep the time of a file")
	}
}

// TestStampTreeRefusesChangedFile: a file that is not its blob would lend the
// blob's time to other content.
func TestStampTreeRefusesChangedFile(t *testing.T) {
	f := newFixedMergeFixture(t, plainTreeConfig, map[string]string{"a": "one\n"})
	f.put(filepath.Join(f.work, "a"), "two\n")
	if err := stampTree(f.repo(), false); err == nil || !strings.Contains(err.Error(), "a: needs update") {
		t.Errorf("err = %v", err)
	}
}

// TestMergeFixedTreeSetupEdit: a file worktree.setup writes keeps its own
// time, never the one of the committed content.
func TestMergeFixedTreeSetupEdit(t *testing.T) {
	f := newFixedMergeFixture(t, fixedTreeConfig+"worktree: {setup: [edit]}\ntasks: {edit: {run: [{sh: 'echo two > a'}]}}\ngate: [{sh: 'stat -c %Y a b > "+filepath.Join(t.TempDir(), "times")+"'}]\n",
		map[string]string{"a": "one\n", "b": "one\n"})
	if out, err := f.merge(f.branch(nil)); err == nil || !strings.Contains(out+err.Error(), "changed the temporary tree") {
		t.Fatalf("err = %v\n%s", err, out)
	}
	cfg, err := os.ReadFile(filepath.Join(f.work, ".graft.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	_, path, _ := strings.Cut(string(cfg), "a b > ")
	path, _, _ = strings.Cut(path, "'")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var a, b int64
	if _, err := fmt.Sscan(string(data), &a, &b); err != nil {
		t.Fatal(err)
	}
	if time.Since(time.Unix(a, 0)) > time.Hour || time.Since(time.Unix(b, 0)) < 24*time.Hour {
		t.Errorf("edited file %s, the other %s", time.Unix(a, 0), time.Unix(b, 0))
	}
}

// TestMergeFixedTreeAfterKilledMerge: what a dead merge left goes, whatever
// state it is in, and the merge runs in the fixed directory.
func TestMergeFixedTreeAfterKilledMerge(t *testing.T) {
	for name, damage := range map[string]func(f *fixedMergeFixture, tree string){
		"whole":  func(*fixedMergeFixture, string) {},
		"no git": func(f *fixedMergeFixture, tree string) { f.remove(filepath.Join(tree, ".git")) },
		"read-only directory": func(f *fixedMergeFixture, tree string) {
			f.put(filepath.Join(tree, "mod/x/a"), "a")
			if err := os.Chmod(filepath.Join(tree, "mod/x"), 0o555); err != nil {
				f.t.Fatal(err)
			}
		},
		"only registered": func(f *fixedMergeFixture, tree string) { f.remove(filepath.Dir(tree)) },
		"empty directory": func(f *fixedMergeFixture, tree string) {
			f.git(f.work, "worktree", "remove", "--force", tree)
			f.remove(filepath.Join(filepath.Dir(tree), mergeOwnerFile))
		},
		"killed worktree add": func(f *fixedMergeFixture, tree string) {
			f.git(f.work, "worktree", "lock", "--reason", "initializing", tree)
		},
		"links into the main tree": func(f *fixedMergeFixture, tree string) {
			if err := os.Symlink(f.work, filepath.Join(tree, "to-main")); err != nil {
				f.t.Fatal(err)
			}
		},
		"unfinished merge on a branch": func(f *fixedMergeFixture, tree string) {
			f.git(tree, "checkout", "-q", "-b", "other")
			f.commit(tree, "precious")
			f.put(f.git(tree, "rev-parse", "--path-format=absolute", "--git-path", "MERGE_HEAD"), f.git(tree, "rev-parse", "HEAD")+"\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixedMergeFixture(t, fixedTreeConfig+"gate: [{sh: 'test ! -e left && test ! -e mod'}]\n", nil)
			branch := f.branch(nil)
			left := f.killedMerge(deadPID)
			damage(f, left)
			branches := f.git(f.work, "for-each-ref", "refs/heads/other")
			out, err := f.merge(branch)
			if err != nil || strings.Contains(out, "warning") || f.lastTree() != left {
				t.Fatalf("err %v, tree %s, want %s\n%s", err, f.lastTree(), left, out)
			}
			if exists(filepath.Dir(left)) || strings.Contains(f.git(f.work, "worktree", "list"), left) {
				t.Error("the tree is left behind")
			}
			if now := f.git(f.work, "for-each-ref", "refs/heads/other"); now != branches {
				t.Errorf("a branch moved: %q, was %q", now, branches)
			}
			if !exists(filepath.Join(f.work, "base")) {
				t.Error("the main worktree lost a file")
			}
		})
	}
}

func (f *fixedMergeFixture) remove(path string) {
	f.t.Helper()
	if err := os.RemoveAll(path); err != nil {
		f.t.Fatal(err)
	}
}

// TestMergeFixedTreeTaken: a directory in use or not graft's stays as it is;
// the merge runs in a temporary tree and says why in one line.
func TestMergeFixedTreeTaken(t *testing.T) {
	run := func(f *fixedMergeFixture, dir string, args ...string) int {
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = dir
		if err := cmd.Start(); err != nil {
			f.t.Fatal(err)
		}
		f.t.Cleanup(func() {
			_, _ = akitproc.StopChild(cmd.Process.Pid, 0, func() error { return cmd.Process.Kill() })
			_ = cmd.Wait()
		})
		return cmd.Process.Pid
	}
	for _, tc := range []struct {
		name  string
		taken func(f *fixedMergeFixture) (keep string)
		why   string
	}{
		{"a process works there", func(f *fixedMergeFixture) string {
			tree := f.killedMerge(deadPID)
			run(f, tree, "sleep", "300")
			return filepath.Join(tree, "left")
		}, "a process works in"},
		{"a process has the path", func(f *fixedMergeFixture) string {
			tree := f.killedMerge(deadPID)
			run(f, f.root, "tail", "-f", "--retry", filepath.Join(tree, "later"))
			return filepath.Join(tree, "left")
		}, "a process works in"},
		{"a process has the path in its environment", func(f *fixedMergeFixture) string {
			tree := f.killedMerge(deadPID)
			run(f, f.root, "env", "GOTMPDIR="+filepath.Join(tree, "tmp"), "sleep", "300")
			return filepath.Join(tree, "left")
		}, "a process works in"},
		{"a process of a removed tree", func(f *fixedMergeFixture) string {
			tree := f.killedMerge(deadPID)
			run(f, tree, "sleep", "300")
			f.git(f.work, "worktree", "remove", "--force", tree)
			f.remove(filepath.Dir(tree))
			return ""
		}, "a process works in"},
		{"the owner lives", func(f *fixedMergeFixture) string {
			return filepath.Join(f.killedMerge(run(f, f.root, "sleep", "300")), "left")
		}, "still runs"},
		{"another repository", func(f *fixedMergeFixture) string {
			tree := f.killedMerge(deadPID)
			f.put(filepath.Join(filepath.Dir(tree), mergeOwnerFile), fmt.Sprintf("%d\n/elsewhere/.git\n", deadPID))
			return filepath.Join(tree, "left")
		}, "belongs to the repository /elsewhere/.git"},
		{"no marker", func(f *fixedMergeFixture) string {
			f.put(filepath.Join(f.fixedRoot(), "mine"), "")
			return filepath.Join(f.fixedRoot(), "mine")
		}, "no merge owner marker"},
		{"a broken marker", func(f *fixedMergeFixture) string {
			f.put(filepath.Join(f.fixedRoot(), mergeOwnerFile), "")
			return filepath.Join(f.fixedRoot(), mergeOwnerFile)
		}, "malformed owner marker"},
		{"a locked worktree", func(f *fixedMergeFixture) string {
			tree := f.killedMerge(deadPID)
			f.git(f.work, "worktree", "lock", "--reason", "mine", tree)
			return filepath.Join(tree, "left")
		}, "is locked"},
		{"a symlink", func(f *fixedMergeFixture) string {
			target := filepath.Join(f.root, "target")
			f.put(filepath.Join(target, "mine"), "")
			if err := writeMergeOwner(target, f.repo(), deadPID); err != nil {
				f.t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(f.fixedRoot()), 0o700); err != nil {
				f.t.Fatal(err)
			}
			if err := os.Symlink(target, f.fixedRoot()); err != nil {
				f.t.Fatal(err)
			}
			return filepath.Join(target, "mine")
		}, "is not a directory"},
		{"a file for the parent", func(f *fixedMergeFixture) string {
			parent := filepath.Dir(f.fixedRoot())
			f.put(parent, "")
			return parent
		}, "creating the merge tree directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixedMergeFixture(t, fixedTreeConfig, nil)
			branch := f.branch(nil)
			keep := tc.taken(f)
			out, err := f.merge(branch)
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if tree := f.lastTree(); !pathWithin(os.TempDir(), tree) || pathWithin(f.fixedRoot(), tree) {
				t.Errorf("the tree is %s", tree)
			}
			if keep != "" && !exists(keep) {
				t.Errorf("%s is gone", keep)
			}
			var warned []string
			for l := range strings.SplitSeq(out, "\n") {
				if strings.Contains(l, "merge.tree") || strings.Contains(l, "warning") {
					warned = append(warned, l)
				}
			}
			if len(warned) != 1 || !strings.Contains(warned[0], tc.why) || strings.Count(warned[0], ", pid ") > 1 || !strings.Contains(warned[0], "using a temporary tree") {
				t.Errorf("want one warning with %q:\n%s", tc.why, strings.Join(warned, "\n"))
			}
		})
	}
}

// TestMergeFixedTreeOldDirectory: a shell that once was in the tree does not
// use it.
func TestMergeFixedTreeOldDirectory(t *testing.T) {
	f := newFixedMergeFixture(t, fixedTreeConfig, nil)
	branch := f.branch(nil)
	tree := f.killedMerge(deadPID)
	cmd := exec.Command("sleep", "300")
	cmd.Env = append(os.Environ(), "OLDPWD="+tree+"/")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = akitproc.StopChild(cmd.Process.Pid, 0, func() error { return cmd.Process.Kill() })
		_ = cmd.Wait()
	})
	if out, err := f.merge(branch); err != nil || f.lastTree() != tree {
		t.Errorf("err %v, tree %s, want %s\n%s", err, f.lastTree(), tree, out)
	}
}

// TestMergeFixedTreeFilter: a git filter may write other content for the same
// blob, so go test must not take the result of the former content.
func TestMergeFixedTreeFilter(t *testing.T) {
	// The gate copies the time of the tree's directory to at.
	at := filepath.Join(t.TempDir(), "at")
	filtered := func(t *testing.T, files map[string]string) *fixedMergeFixture {
		t.Helper()
		files["go.mod"] = "module example.invalid/projecta\n\ngo 1.22\n"
		files["in.txt"] = "raw\n"
		files["in_test.go"] = `package projecta

import (
	"os"
	"testing"
)

func TestRead(t *testing.T) {
	data, err := os.ReadFile("in.txt")
	if err != nil {
		t.Fatal(err)
	}
	if string(data) == "bad\n" {
		t.Fatalf("%q", data)
	}
}
`
		return newFixedMergeFixture(t, fixedTreeConfig+"gate: [[go, test, ./...], {sh: 'touch -r . "+at+"'}]\n", files)
	}
	smudge := func(f *fixedMergeFixture, content string) {
		f.t.Helper()
		f.git(f.work, "config", "filter.make.clean", "echo raw")
		f.git(f.work, "config", "filter.make.smudge", "echo "+content)
	}
	why := `using a temporary tree: a git filter may write other content for the same commit: "in.txt" has one`
	for name, assign := range map[string]func(f *fixedMergeFixture) func(){
		"tracked": func(f *fixedMergeFixture) func() {
			return func() { f.put(filepath.Join(f.work, ".gitattributes"), "[attr]made filter=make\n*.txt made\n") }
		},
		"local": func(f *fixedMergeFixture) func() {
			f.put(filepath.Join(f.work, ".git/info/attributes"), "*.txt filter=make\n")
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := filtered(t, map[string]string{})
			smudge(f, "one")
			// The branch brings the filter, so only the result shows it.
			out, tree := f.merged(assign(f))
			if pathWithin(f.fixedRoot(), tree) || !pathWithin(os.TempDir(), tree) || strings.Count(out, why) != 1 || strings.Count(out, "warning") != 1 {
				t.Errorf("tree %s, want one line %q\n%s", tree, why, out)
			}
			if exists(tree) || exists(f.fixedRoot()) || strings.Count(f.git(f.work, "worktree", "list"), "\n") != 0 {
				t.Error("a merge tree is left behind")
			}
			if info, err := os.Stat(at); err != nil || time.Since(info.ModTime()) > time.Hour {
				t.Errorf("the temporary tree has a time of the fixed one: %v, %v", info, err)
			}
			smudge(f, "bad")
			if out, err := f.merge(f.branch(nil)); err == nil {
				t.Errorf("a merge passed on the result of the former content\n%s", out)
			}
		})
	}
	t.Run("other attributes", func(t *testing.T) {
		f := filtered(t, map[string]string{".gitattributes": "*.txt text -filter\n"})
		if out, tree := f.merged(nil); !pathWithin(f.fixedRoot(), tree) || strings.Contains(out, "warning") {
			t.Errorf("tree %s\n%s", tree, out)
		}
	})
	t.Run("git does not say", func(t *testing.T) {
		f := filtered(t, map[string]string{".gitattributes": "*.txt text\n"})
		git, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		bin := t.TempDir()
		f.put(filepath.Join(bin, "git"), "#!/bin/sh\ncase \"$*\" in *attr:*) echo no such magic >&2; exit 128;; esac\nexec "+git+" \"$@\"\n")
		if err := os.Chmod(filepath.Join(bin, "git"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		if out, tree := f.merged(nil); pathWithin(f.fixedRoot(), tree) || !strings.Contains(out, "using a temporary tree: ") || !strings.Contains(out, "no such magic") {
			t.Errorf("tree %s\n%s", tree, out)
		}
	})
}

func TestMergeFixedTreeUnderSymlinkedCache(t *testing.T) {
	f := newFixedMergeFixture(t, fixedTreeConfig, nil)
	real, alias := t.TempDir(), filepath.Join(t.TempDir(), "cache")
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CACHE_HOME", alias)
	_, first := f.merged(nil)
	f.killedMerge(deadPID)
	out, second := f.merged(nil)
	if first != second || !pathWithin(real, second) || strings.Contains(out, "warning") {
		t.Errorf("trees %s and %s, the cache is %s\n%s", first, second, real, out)
	}
	left := f.killedMerge(deadPID)
	if out := f.clean(WorktreeCleanOptions{Apply: true}); !strings.Contains(out, "removed   "+filepath.Dir(left)) || exists(filepath.Dir(left)) {
		t.Errorf("clean:\n%s", out)
	}
}

// TestMergeFixedTreeCacheInsideRepository: git in a merge tree that lost its
// .git would work on the worktree around it, so there is no fixed tree there.
func TestMergeFixedTreeCacheInsideRepository(t *testing.T) {
	f := newFixedMergeFixture(t, fixedTreeConfig+"gate: [{sh: 'rm .git'}]\n", map[string]string{".gitignore": ".cache\n", "note": "a\n"})
	t.Setenv("XDG_CACHE_HOME", filepath.Join(f.work, ".cache"))
	branch := f.branch(nil)
	f.put(filepath.Join(f.work, "note"), "uncommitted\n")
	head := f.git(f.work, "rev-parse", "HEAD")
	out, err := f.merge(branch)
	if err == nil || !strings.Contains(out, "is inside the worktree") || !pathWithin(os.TempDir(), f.lastTree()) {
		t.Errorf("err %v, tree %s\n%s", err, f.lastTree(), out)
	}
	if data, err := os.ReadFile(filepath.Join(f.work, "note")); err != nil || string(data) != "uncommitted\n" {
		t.Errorf("the uncommitted edit is %q, %v", data, err)
	}
	if now := f.git(f.work, "rev-parse", "HEAD"); now != head {
		t.Errorf("HEAD moved from %s to %s", head, now)
	}
}

// TestMergeFixedTreeSurroundings: nothing of one merge reaches the next, and
// go.work neighbours, worktree.copy, link and setup work as in a temporary
// tree and lose nothing when the tree is removed.
func TestMergeFixedTreeSurroundings(t *testing.T) {
	f := newFixedMergeFixture(t, fixedTreeConfig+`worktree: {copy: [.env], setup: [ready], link: [{paths: [node_modules], key: [lock.json], setup: ready}]}
tasks: {ready: {run: [{sh: 'mkdir -p node_modules && touch ready node_modules/own'}]}}
gate: [{sh: 'test -f ../projectA/go.mod && test -f .env && test -f ready && test -f node_modules/own && test ! -e ../marker && test ! -e junk && touch ../marker junk'}]
`, map[string]string{
		".gitignore": ".env\nnode_modules\nready\njunk\n", "lock.json": "1\n",
		"go.work": "go 1.22\n\nuse .\nuse ../projectA\n",
		"go.mod":  "module example.invalid/w\n\ngo 1.22\n", "w.go": "package w\n",
	})
	neighbour := filepath.Join(f.root, "projectA")
	f.put(filepath.Join(neighbour, "go.mod"), "module example.invalid/a\n\ngo 1.22\n")
	f.put(filepath.Join(neighbour, "a.go"), "package a\n")
	f.put(filepath.Join(f.work, ".env"), "secret")
	f.put(filepath.Join(f.work, "node_modules/precious"), "p")
	_, first := f.merged(nil)
	// The next one also removes a killed merge's links.
	root := f.fixedRoot()
	if err := os.MkdirAll(filepath.Dir(first), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeMergeOwner(root, f.repo(), deadPID); err != nil {
		t.Fatal(err)
	}
	f.git(f.work, "worktree", "add", "-q", "--detach", first, "main")
	for at, to := range map[string]string{
		filepath.Join(filepath.Dir(first), "projectA"): neighbour,
		filepath.Join(first, "node_modules"):           filepath.Join(f.work, "node_modules"),
	} {
		if err := os.Symlink(to, at); err != nil {
			t.Fatal(err)
		}
	}
	out, second := f.merged(func() { f.put(filepath.Join(f.work, "lock.json"), "2\n") })
	if first != second || !pathWithin(root, second) || strings.Contains(out, "warning") {
		t.Errorf("trees %s and %s\n%s", first, second, out)
	}
	for _, path := range []string{filepath.Join(neighbour, "go.mod"), filepath.Join(f.work, ".env"), filepath.Join(f.work, "node_modules/precious")} {
		if !exists(path) {
			t.Errorf("%s is gone", path)
		}
	}
	// Without the neighbour the tree lies elsewhere in the same directory.
	if _, third := f.merged(func() {
		f.git(f.work, "rm", "-q", "go.work")
		f.put(filepath.Join(f.work, ".graft.yaml"), fixedTreeConfig+"gate: [{sh: 'pwd >> "+f.log+"'}]\n")
	}); !pathWithin(root, third) {
		t.Errorf("tree %s", third)
	}
}

func TestMergeFixedTreeAfterFailedMerge(t *testing.T) {
	f := newFixedMergeFixture(t, fixedTreeConfig, map[string]string{"note": "a\n"})
	ours, theirs := f.branch(func() { f.put(filepath.Join(f.work, "note"), "b\n") }), f.branch(func() { f.put(filepath.Join(f.work, "note"), "c\n") })
	if out, err := f.merge(ours); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if out, err := f.merge(theirs); err == nil {
		t.Fatalf("no conflict\n%s", out)
	}
	if exists(f.fixedRoot()) {
		t.Error("the failed merge left its tree")
	}
	f.merged(nil)
	if data, err := os.ReadFile(filepath.Join(f.work, "note")); err != nil || string(data) != "b\n" {
		t.Errorf("note is %q, %v", data, err)
	}
}

func TestWorktreeCleanFixedMergeTree(t *testing.T) {
	f := newFixedMergeFixture(t, fixedTreeConfig, nil)
	if out := f.clean(WorktreeCleanOptions{Apply: true}); strings.Contains(out, "merge.tree") {
		t.Errorf("with no merge tree:\n%s", out)
	}
	left := f.killedMerge(deadPID)
	root := filepath.Dir(left)
	keeps := func(what string, o WorktreeCleanOptions, want string) {
		t.Helper()
		out := f.clean(o)
		if strings.Count(out, "(merge.tree: fixed)") != 1 || strings.Contains(out, left) || !strings.Contains(out, want) || !exists(filepath.Join(left, "left")) {
			t.Errorf("%s: want one line with %q, the tree there %v\n%s", what, want, exists(left), out)
		}
	}
	keeps("dry run", WorktreeCleanOptions{}, "would remove "+root+" (merge.tree: fixed): left by a graft merge that is gone")
	keeps("fresh", WorktreeCleanOptions{Apply: true, MinAge: time.Hour}, "in work   "+root)
	lk, err := lock.TryAcquire(repoLock(f.repo()), "graft merge")
	if err != nil || lk == nil {
		t.Fatal(lk, err)
	}
	keeps("a merge runs", WorktreeCleanOptions{Apply: true}, "the repository lock is held")
	if err := lk.Release(); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sleep", "300")
	cmd.Dir = left
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	keeps("a process works there", WorktreeCleanOptions{Apply: true}, "not removed: a process works in ")
	_, _ = akitproc.StopChild(cmd.Process.Pid, 0, func() error { return cmd.Process.Kill() })
	_ = cmd.Wait()
	f.remove(filepath.Join(left, ".git"))
	if out := f.clean(WorktreeCleanOptions{Apply: true}); !strings.Contains(out, "removed   "+root) || exists(root) {
		t.Errorf("clean:\n%s", out)
	}
	if list := f.git(f.work, "worktree", "list"); strings.Contains(list, root) {
		t.Errorf("still registered:\n%s", list)
	}
}

// TestMergeNamesOrphanedFixedTree: with merge.tree taken back nothing else
// would name the leftover.
func TestMergeNamesOrphanedFixedTree(t *testing.T) {
	f := newFixedMergeFixture(t, plainTreeConfig, nil)
	branch := f.branch(nil)
	left := f.killedMerge(deadPID)
	out, err := f.merge(branch)
	if err != nil || !strings.Contains(out, "temporary worktree "+left+" is left by a graft merge that is gone") || !exists(left) {
		t.Errorf("err %v, the tree there %v\n%s", err, exists(left), out)
	}
}
