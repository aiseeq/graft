package tasks

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/iosched"
	"github.com/aiseeq/graft/v2/internal/loadgate"
)

// R6-P1a: keep_going lets a later step restore the journal before the retry;
// the retry then does not enter a clone, deps stay done from the dirty build,
// and the Go binary built with the journal note embedded is installed.
func TestR6KeepGoingJournalRestoredRetryInstallsDirtyGoBuild(t *testing.T) {
	wrap := t.TempDir()
	root, dest, _, head := snapshotProject(t, map[string]string{
		".graft.yaml": strings.ReplaceAll(`schema: 1
version: {mode: none}
tasks:
  build:
    run: [{sh: "PATH=WRAP:$PATH go build -o bin/tool ."}]
  install:
    deps: [build]
    keep_going: true
    run:
      - {install: bin/tool, to: 'DEST'}
      - {sh: "git checkout -- docs/tasks/x.md"}
`, "WRAP", wrap),
		"main.go": r5EmbedDirMain,
	})
	script := "#!/bin/sh\n/usr/bin/git \"$@\"\nrc=$?\ncase \"$*\" in *'status --porcelain'*) printf UNGATED >> '" + filepath.Join(root, "docs/tasks/x.md") + "';; esac\nexit $rc\n"
	if err := os.WriteFile(filepath.Join(wrap, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := runInstall(t, root)
	t.Logf("err=%v\n%s", err, out)
	if err != nil {
		if !strings.Contains(err.Error(), "tree changed after the gate") {
			t.Fatalf("unexpected retry result: %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(dest, "tool")); !os.IsNotExist(statErr) {
			t.Fatalf("installed from dirty build after retry refusal: %v", statErr)
		}
		return
	}
	got, _ := exec.Command(filepath.Join(dest, "tool")).CombinedOutput()
	rev, mod := installedRevision(t, dest)
	t.Logf("installed output %q rev %s head %s modified %s", got, rev, head, mod)
	if strings.Contains(string(got), "UNGATED") {
		t.Fatalf("PROBE HIT: installed Go binary embeds journal bytes not in HEAD")
	}
}

func TestInstallRetryStaysLocalWithRemoteHeavy(t *testing.T) {
	t.Setenv(loadgate.ProcEnv, t.TempDir())
	oldConfigure, oldHalf := configureHeavy, halfMode
	configureHeavy = func(context.Context, int, string, iosched.Request) (iosched.Placement, error) {
		return iosched.Placement{}, nil
	}
	halfMode = func() (int64, int, time.Time, error) { return 0, 0, time.Time{}, nil }
	t.Cleanup(func() { configureHeavy, halfMode = oldConfigure, oldHalf })
	var admitted, released int
	r := &Runner{Stderr: io.Discard, frames: []*frame{{remote: true, here: "remote_heavy"}}}
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		admitted++
		return loadgate.Admission{}, func() error { released++; return nil }, nil
	}
	restore, leave, err := r.enterInstallRetryHere(context.Background(), "install", &config.Task{Heavy: true})
	if err != nil {
		t.Fatal(err)
	}
	if r.frames[0].remote || r.frames[0].here != "install retry in a clean clone" {
		t.Fatalf("retry placement = remote %t, here %q", r.frames[0].remote, r.frames[0].here)
	}
	if err := leave(); err != nil {
		t.Fatal(err)
	}
	restore()
	if !r.frames[0].remote || r.frames[0].here != "remote_heavy" || r.heavy != 0 || admitted != 1 || released != 1 {
		t.Fatalf("placement/admission was not restored: frame=%+v heavy=%d admissions=%d releases=%d", r.frames[0], r.heavy, admitted, released)
	}
}

func TestInstallRetryLeavesRemoteHeavyAndRestoresFrame(t *testing.T) {
	const taskConfig = `schema: 1
version: {mode: none}
tasks:
  build:
    run: [{sh: "printf note >> ROOT/docs/tasks/x.md; go build -o bin/tool ."}]
  install:
    heavy: true
    remote: true
    deps: [build]
    run: [{install: bin/tool, to: 'DEST'}]
`
	root, _, _, _ := snapshotProject(t, map[string]string{".graft.yaml": taskConfig})
	state := t.TempDir()
	calls := filepath.Join(state, "remote-calls")
	remoteRun := filepath.Join(state, "remote.sh")
	writeTestFile(t, remoteRun, "#!/bin/sh\nshift 3\nprintf x >> '"+calls+"'\nexec \"$@\"\n")
	cfgHome := t.TempDir()
	writeTestFile(t, filepath.Join(cfgHome, "graft", "config.yaml"),
		"remote_heavy: {host: hostA, up: [/bin/true], run: [/bin/sh, '"+remoteRun+"', --tree, '{root}', --], threads: 4, when: always}\n")
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv(HeavyEnv, "")
	t.Setenv(HeavyByEnv, "")
	t.Setenv(HeavyOriginEnv, "")
	t.Setenv(LightParentEnv, "")
	cfg, err := config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	r := NewRunner(root, cfg, &out, &out)
	defer func() { _ = r.Close() }()
	var admitted, released int
	var retryFrame *frame
	r.admitTask = func(_ context.Context, name string) (loadgate.Admission, func() error, error) {
		if name == "install" {
			admitted++
			if n := len(r.frames); n == 0 || r.frames[n-1].remote || r.frames[n-1].here != "install retry in a clean clone" {
				t.Errorf("retry admission frame = %+v; want local clean-clone retry", r.frames)
			} else {
				retryFrame = r.frames[n-1]
			}
		}
		return loadgate.Admission{}, func() error {
			if name == "install" {
				released++
			}
			return nil
		}, nil
	}
	if err := r.Run(context.Background(), "install", nil); err != nil {
		t.Fatalf("install retry: %v\n%s", err, out.String())
	}
	if admitted != 1 || released != 1 {
		t.Errorf("retry queue admission/release = %d/%d; want 1/1\n%s", admitted, released, out.String())
	}
	if retryFrame == nil || !retryFrame.remote || retryFrame.here != "" {
		t.Errorf("remote placement frame was not restored after retry: %+v\n%s", retryFrame, out.String())
	}
	if got, err := os.ReadFile(calls); err != nil || string(got) != "x" {
		t.Errorf("remote host calls = %q, %v; want only the original install, retry should run here", got, err)
	}
}

// R6-P1b: no keep_going; the journal note is undone (another process) right
// after install's status check. The retry finds a clean tree, stays in the
// work tree, skips the done dep and installs the dep's dirty-time output.
func TestR6JournalUndoneBeforeRetryInstallsDirtyNonGo(t *testing.T) {
	root, dest, _, _ := snapshotProject(t, map[string]string{
		".graft.yaml": `schema: 1
version: {mode: none}
tasks:
  build:
    run: [{sh: "mkdir -p bin; printf note >> docs/tasks/x.md; cat docs/tasks/x.md > bin/out.txt"}]
  install:
    deps: [build]
    run: [{install: bin/out.txt, to: 'DEST'}]
`,
	})
	wrap := t.TempDir()
	tmp := filepath.Join(wrap, "out")
	script := "#!/bin/sh\n/usr/bin/git \"$@\" > '" + tmp + "'\nrc=$?\ncat '" + tmp + "'\ncase \"$*\" in *porcelain=v2*) if [ -s '" + tmp + "' ]; then /usr/bin/git -C '" + root + "' checkout -q -- docs/tasks/x.md; fi;; esac\nexit $rc\n"
	if err := os.WriteFile(filepath.Join(wrap, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", wrap+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := runInstall(t, root)
	t.Logf("err=%v\n%s", err, out)
	data, readErr := os.ReadFile(filepath.Join(dest, "out.txt"))
	t.Logf("installed %q %v", data, readErr)
	if err != nil {
		if !strings.Contains(err.Error(), "tree changed after the gate") {
			t.Fatalf("unexpected retry result: %v", err)
		}
		return
	}
	if err == nil && strings.Contains(string(data), "note") {
		t.Fatalf("PROBE HIT: installed bytes not in HEAD after a retry without clone")
	}
}

// R6-P2: the error of a failed retry is printed twice.
func TestR6RetryFailureErrorText(t *testing.T) {
	const cfg = `schema: 1
version: {mode: none}
tasks:
  build:
    run: [{sh: "printf UNGATED > docs/tasks/PROJ-124.md; go build -o bin/tool ."}]
  install:
    deps: [build]
    run: [{install: bin/tool, to: 'DEST'}]
`
	root, _, _, _ := snapshotProject(t, map[string]string{".graft.yaml": cfg, "main.go": r5EmbedDirMain})
	out, err := runInstall(t, root)
	t.Logf("out:\n%s", out)
	t.Logf("err:\n%v", err)
	if err == nil {
		t.Fatal("no error")
	}
	if n := strings.Count(err.Error(), "the tree changed after the gate"); n != 1 {
		t.Fatalf("PROBE HIT: error names the refusal %d times", n)
	}
}

// R6-P3: keep_going runs the steps after a retry-refused install in the
// work tree before the retry, and prints the retry sentinel as a failure.
func TestR6KeepGoingStepsAfterInstallRunTwice(t *testing.T) {
	mark := filepath.Join(t.TempDir(), "mark")
	cfg := strings.ReplaceAll(`schema: 1
version: {mode: none}
tasks:
  build:
    run: [{sh: "printf note >> 'ROOT/docs/tasks/x.md'; go build -o bin/tool ."}]
  install:
    deps: [build]
    keep_going: true
    run:
      - {install: bin/tool, to: 'DEST'}
      - {sh: "printf '%s\\n' \"$PWD\" >> 'MARK'"}
`, "MARK", mark)
	root, _, _, _ := snapshotProject(t, map[string]string{".graft.yaml": cfg})
	out, err := runInstall(t, root)
	data, _ := os.ReadFile(mark)
	t.Logf("err=%v\nout:\n%s\nmark:\n%s", err, out, data)
	if strings.Count(string(data), "\n") != 1 || strings.Contains(out, `failed: install: retry task in a clean clone`) {
		t.Fatalf("PROBE HIT: step after install ran %d times; sentinel in output=%v", strings.Count(string(data), "\n"), strings.Contains(out, "retry task in a clean clone"))
	}
}

// R6-P4: the normal retry: deps rerun in the clone; print the lines.
func TestR6RetryLines(t *testing.T) {
	count := filepath.Join(t.TempDir(), "count")
	cfg := strings.ReplaceAll(`schema: 1
version: {mode: none}
tasks:
  build:
    run: [{sh: "printf '%s\\n' \"$PWD\" >> 'COUNT'; printf note >> 'ROOT/docs/tasks/x.md'; go build -o bin/tool ."}]
  install:
    deps: [build]
    run: [{install: bin/tool, to: 'DEST'}]
`, "COUNT", count)
	root, dest, _, head := snapshotProject(t, map[string]string{".graft.yaml": cfg})
	out, err := runInstall(t, root)
	data, _ := os.ReadFile(count)
	t.Logf("err=%v\nout:\n%s\nbuild dirs:\n%s", err, out, data)
	if err != nil {
		t.Fatal(err)
	}
	rev, mod := installedRevision(t, dest)
	if rev != head || mod != "false" {
		t.Fatalf("installed %s %s", rev, mod)
	}
}

// R6-P5: install task with deps [build] where only the dep writes the binary
// and the journal; another task in the graph after it reuses the tree build.
func TestR6OuterTaskNestedInstallRetry(t *testing.T) {
	count := filepath.Join(t.TempDir(), "count")
	cfg := strings.ReplaceAll(`schema: 1
version: {mode: none}
tasks:
  build:
    run: [{sh: "printf '%s\\n' \"$PWD\" >> 'COUNT'; printf note >> 'ROOT/docs/tasks/x.md'; go build -o bin/tool ."}]
  inst:
    deps: [build]
    run: [{install: bin/tool, to: 'DEST'}]
  install:
    run: [{task: inst}, {task: inst}]
`, "COUNT", count)
	root, dest, _, head := snapshotProject(t, map[string]string{".graft.yaml": cfg})
	out, err := runInstall(t, root)
	data, _ := os.ReadFile(count)
	t.Logf("err=%v\nout:\n%s\nbuild dirs:\n%s", err, out, data)
	if err != nil {
		t.Fatal(err)
	}
	rev, mod := installedRevision(t, dest)
	if rev != head || mod != "false" {
		t.Fatalf("installed %s %s", rev, mod)
	}
}

// R6-P6: keep_going and a nested task step after the install step: the nested
// run resets the retry flag, so the outer task fails with the sentinel
// instead of repeating in the clone.
func TestR6KeepGoingNestedTaskAfterInstallLosesRetry(t *testing.T) {
	cfg := `schema: 1
version: {mode: none}
tasks:
  build:
    run: [{sh: "printf note >> 'ROOT/docs/tasks/x.md'; go build -o bin/tool ."}]
  noop:
    run: [{sh: "true"}]
  install:
    deps: [build]
    keep_going: true
    run:
      - {install: bin/tool, to: 'DEST'}
      - {task: noop}
`
	root, dest, _, _ := snapshotProject(t, map[string]string{".graft.yaml": cfg})
	out, err := runInstall(t, root)
	_, statErr := os.Stat(filepath.Join(dest, "tool"))
	t.Logf("err=%v\nout:\n%s\ninstalled stat=%v", err, out, statErr)
	if err != nil {
		t.Fatalf("PROBE HIT: journal-only change during build refused instead of a clone retry: %v", err)
	}
}
