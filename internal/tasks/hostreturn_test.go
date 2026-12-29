package tasks

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestHostWritesComeBack(t *testing.T) {
	for _, code := range []int{0, 7} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			p := hostSameTree(t, map[string]string{"old": "before", "gone/file": "remove"}, `
echo run >> "$RUN_LOG"
[ "$(pwd -P)" != "$HERE_T" ] || exit 99
echo host
echo detail >&2
mkdir -m 700 private
f=private/tool
printf %s "$HERE_T/old" > "$f"
chmod 751 "$f"
f=old; printf after > "$f"
rm gone/file; rmdir gone
exit `+strconv.Itoa(code))
			log := filepath.Join(t.TempDir(), "runs")
			t.Setenv("RUN_LOG", log)
			var stdout, stderr bytes.Buffer
			err := p.runner(&config.Config{}, &stdout, &stderr).Exec(t.Context(), p.root, []string{"sh", "step.sh"}, true, false)
			t.Log(stderr.String())
			if (code == 0) != (err == nil) || code != 0 && testExitCode(err) != code ||
				p.callCount(t) != 1 || p.admitted != 0 || readTestFile(t, log) != "run\n" || stdout.String() != "host\n" {
				t.Fatalf("exit %v, calls %d, admitted %d, stdout %q", err, p.callCount(t), p.admitted, stdout.String())
			}
			if strings.Contains(stderr.String(), "\x1e") || !strings.Contains(stderr.String(), "detail\n") ||
				!strings.Contains(stderr.String(), "returned 5 paths") || !strings.Contains(stderr.String(), "private/tool") {
				t.Fatalf("stderr %q", stderr.String())
			}
			if _, err := os.Stat(filepath.Join(p.root, "gone")); !os.IsNotExist(err) ||
				readTestFile(t, filepath.Join(p.root, "old")) != "after" ||
				readTestFile(t, filepath.Join(p.root, "private/tool")) != p.root+"/old" {
				t.Fatal("tree does not match the host")
			}
			for path, perm := range map[string]os.FileMode{"private": 0700, "private/tool": 0751} {
				if info, err := os.Stat(filepath.Join(p.root, path)); err != nil || info.Mode().Perm() != perm {
					t.Errorf("%s: %v, %v", path, info, err)
				}
			}
		})
	}
}

func TestHostWritesNotBroughtBack(t *testing.T) {
	t.Setenv("RANDOM_SOURCE", "/dev/urandom")
	for _, tc := range []struct {
		name, setup, host, filter, reason string
		remember                          bool
	}{
		{"list", "", ":", "sed '/graft-host-wrote:=/d'", WhyHostListCut, false},
		{"all lost", "", ":", "sed d", WhyHostListCut, false},
		{"archive cut", "", ":", "head -c -10", "archive", false},
		{"id", "", ":", "sed 's/graft-archive:/&wrong/'", "another run", false},
		{"sum", "", ":", "sed 's/\\(graft-archive-end:[^ ]* \\)/\\1bad/'", "SHA-256", false},
		{"list altered", "", ":", "sed '/graft-host-wrote:=/s/first/other/'", "list", false},
		{"too large", "", "head -c 4500000 \"$RANDOM_SOURCE\" > \"$f\"", "cat", "4 MiB", true},
		{"symlink", "", "ln -s first link", "", "link", true},
		{"fifo", "", "mkfifo pipe", "", "special", true},
		{"git", "", "g=git; mkdir -p sub/.$g; touch sub/.$g/x", "", ".git", true},
		{"newline", "", "touch 'x\ny'", "", "line break", true},
		{"edit", "", "echo edit >> \"$HERE_T/first\"", "", WhyHostChangedHere, false},
		{"delete edited", "", "rm other; touch \"$HERE_T/other\"", "", WhyHostChangedHere, false},
		{"hard link", "ln first alias", ":", "", "hard link", true},
		{"local hard link", "mkdir out; ln first out/alias", ":", "", "first: hard link", true},
		{"deleted hard link", "ln other alias", "rm other", "", "hard link", true},
		{"append", "mkdir out; echo initial > out/log", "mkdir out; f=out/log; echo next >> \"$f\"", "", "out/log", true},
		{"missing input", "mkdir out; touch out/input", "mkdir out; test -f out/input || touch out/answer", "", "not empty", true},
		{"empty on host", "mkdir out; touch out/input", "touch out/answer", "", "not empty", true},
		{"extra file", "mkdir dir", "rmdir dir; touch \"$HERE_T/dir/extra\"", "", WhyHostChangedHere, false},
		{"extra file before", "mkdir dir; touch dir/.eslintcache", "rm dir/.eslintcache; rmdir dir", "", "not empty", true},
		{"directory mode", "mkdir -m 755 dir", "chmod 711 dir; chmod 700 \"$HERE_T/dir\"", "", WhyHostChangedHere, false},
		{"deleted directory mode", "mkdir -m 755 dir", "rmdir dir; chmod 700 \"$HERE_T/dir\"", "", WhyHostChangedHere, false},
		{"type changed", "", "f=late; echo x > \"$f\"; mkdir \"$HERE_T/late\"", "", WhyHostChangedHere, false},
		{"directory made here", "", "mkdir -m 755 late; mkdir -m 700 \"$HERE_T/late\"", "", WhyHostChangedHere, false},
		{"link made here", "", "mkdir late; f=late/x; echo x > \"$f\"; ln -s . \"$HERE_T/late\"", "", WhyHostChangedHere, false},
		{"directory here", "mkdir -m 700 out", "mkdir -m 755 out", "", "different permissions", true},
		{"other type here", "touch out", "mkdir out", "", "different file type", true},
		{"local symlink", "mkdir real; ln -s real out", "mkdir out; touch out/file", "", "symbolic link", true},
		{"stopped", "", ":", "cat <\"$0.err\" >&2; kill -TERM $$", "", false},
		{"linked target", "", "touch \"$LINK_TARGET/answer\"", "", "linked directory", true},
		{"deleted link", "ln -s first link", "rm link", "", "symbolic link", true},
		{"broken host", "", "exit 125", "", "path broken", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := hostSameTree(t, map[string]string{"first": "before", "other": "other"}, `
set -e
if [ "$(pwd -P)" = "$HERE_T" ]; then
  test ! -e added
  test ! -e out/answer
  test ! -e real/file
  test ! -e out/log || test "$(cat out/log)" = initial
  test "$(cat other)" = other
  test "$(head -c 6 first)" = before
  echo here
  exit
fi
touch added
f=first; echo changed > "$f"
`+tc.host)
			if tc.setup != "" {
				cmd := exec.Command("sh", "-ec", tc.setup)
				cmd.Dir = p.root
				if err := cmd.Run(); err != nil {
					t.Fatal(err)
				}
				time.Sleep(2 * hostSentTick)
			}
			script := readTestFile(t, p.snapshotRun)
			if tc.name == "linked target" {
				t.Setenv("LINK_TARGET", t.TempDir())
				script = strings.Replace(script, `cd "$snapshot"`, `for i in "${!args[@]}"; do
  if [ "${args[$i]}" = graft-host-wrote ]; then
    args=("${args[@]:0:i+5}" 1 "$LINK_TARGET" "${args[@]:i+6}")
    break
  fi
done
cd "$snapshot"`, 1)
			}
			exclude := "rm -rf out"
			if tc.name == "empty on host" {
				exclude += "; mkdir out"
			}
			writeTestFile(t, p.snapshotRun, strings.Replace(script, "cd \"$snapshot\"", "cd \"$snapshot\"\n"+exclude, 1))
			cut := filepath.Join(t.TempDir(), "filter")
			if tc.filter != "" {
				writeTestFile(t, cut, `bash '`+p.snapshotRun+`' "$@" 2>"$0.err"; c=$?; LC_ALL=C `+tc.filter+` <"$0.err" >&2; exit $c`)
				setPCFirstRemoteRun(t, []string{"sh", cut, "--tree", "{root}", "--"})
			}
			var stdout, stderr bytes.Buffer
			err := p.runner(&config.Config{}, &stdout, &stderr).Exec(t.Context(), p.root, []string{"sh", "step.sh"}, true, false)
			if tc.name == "stopped" {
				if _, e := os.Stat(filepath.Join(p.root, "added")); err == nil || p.admitted != 0 || p.callCount(t) != 1 || !os.IsNotExist(e) || readTestFile(t, filepath.Join(p.root, "first")) != "before" {
					t.Fatalf("stopped: %v\n%s", err, stderr.String())
				}
				return
			}
			if err != nil || p.admitted != 1 || p.callCount(t) != 1 || stdout.String() != "here\n" ||
				!strings.Contains(stderr.String(), tc.reason) || strings.Contains(stderr.String(), WhyHostWrote) ||
				strings.Contains(stderr.String(), "wrote files there:") != tc.remember {
				t.Fatalf("err %v, admitted %d, calls %d, out %q, stderr %.500q", err, p.admitted, p.callCount(t), stdout.String(), stderr.String())
			}
			if tc.name == "too large" {
				if info, err := os.Stat(cut + ".err"); err != nil || info.Size() >= hostArchiveBytes {
					t.Fatalf("oversize archive sent: %v %v", info, err)
				}
			}
			t.Log(stderr.String())
		})
	}
}

func TestHostWritesFailedHalfway(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"one", "two", "three"} {
		writeTestFile(t, filepath.Join(dir, name), "old")
		if name != "two" {
			writeTestFile(t, filepath.Join(dir, name+".tmp"), "new")
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	changes := []hostChange{
		{name: "one", tmp: "one.tmp"},
		{name: "two", tmp: "two.tmp"},
		{name: "three", tmp: "three.tmp"},
	}
	err = placeHostFiles(root, changes, time.Now().Add(time.Hour))
	if err == nil || !strings.Contains(err.Error(), "returned: one") || !strings.Contains(err.Error(), "not returned: two, three") {
		t.Fatalf("partial return: %v", err)
	}
	t.Log(err)
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 3 || readTestFile(t, filepath.Join(dir, "one")) != "new" ||
		readTestFile(t, filepath.Join(dir, "two")) != "old" || readTestFile(t, filepath.Join(dir, "three")) != "old" {
		t.Fatalf("files after failed rename: %v, %v", files, err)
	}
}

func TestHostWritesKeepAnEditMadeWhileTheyArePlaced(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"one", "two"} {
		writeTestFile(t, filepath.Join(dir, name), "old")
		writeTestFile(t, filepath.Join(dir, name+".tmp"), "host")
	}
	time.Sleep(hostSentTick)
	sent := time.Now()
	time.Sleep(hostSentTick)
	writeTestFile(t, filepath.Join(dir, "two"), "user")
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	err = placeHostFiles(root, []hostChange{{name: "one", tmp: "one.tmp"}, {name: "two", tmp: "two.tmp"}}, sent)
	if !errors.Is(err, errChangedHere) || !strings.Contains(err.Error(), "not returned: two") ||
		readTestFile(t, filepath.Join(dir, "one")) != "host" || readTestFile(t, filepath.Join(dir, "two")) != "user" {
		t.Fatalf("placed over the edit: %v", err)
	}
}

func TestOldHostWriteMemoryDoesNotKeepHere(t *testing.T) {
	p := hostSameTree(t, nil, "touch output")
	step := config.Step{Argv: []string{"sh", "step.sh"}, Source: "sh step.sh"}
	key := p.runner(&config.Config{}, io.Discard, io.Discard).hostWroteMemoryKey(step, "")
	seedPrices(t, p.root, []stats.Record{{Kind: stats.KindStep, Task: ExecTask, Step: step.Source, Project: p.root,
		Here: WhyHostWrote + "output", HostWroteKey: key, HostWroteRule: 1, Time: time.Now()}})
	if stderr := p.execStep(t); p.callCount(t) != 1 || p.admitted != 0 || !strings.Contains(stderr, "returned") {
		t.Fatalf("calls %d, admitted %d\n%s", p.callCount(t), p.admitted, stderr)
	}
}

func TestHostReturnCache(t *testing.T) {
	p := hostSameTree(t, nil, "f=result; echo generated > \"$f\"")
	cfg, err := config.Parse([]byte("schema: 1\nversion: {mode: none}\ntasks:\n  gen: {heavy: true, cache: tree, run: [[sh, step.sh]]}\n"))
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{1, 2, 2} {
		var log bytes.Buffer
		r := p.runner(cfg, io.Discard, &log)
		if err := r.Run(t.Context(), "gen", nil); err != nil || p.admitted != 0 || p.callCount(t) != want ||
			readTestFile(t, filepath.Join(p.root, "result")) != "generated\n" {
			t.Fatalf("run %d: %v, host calls %d, admitted %d\n%s", i, err, p.callCount(t), p.admitted, log.String())
		}
		if i == 0 && !strings.Contains(log.String(), "not kept in the cache") {
			t.Fatalf("cached the old tree\n%s", log.String())
		}
		time.Sleep(2 * hostSentTick)
	}
}

func TestHostReturnDirectories(t *testing.T) {
	p := hostSameTree(t, map[string]string{"existing/input": "x"}, `mkdir -m 755 parent
mkdir -m 700 parent/child
chmod 711 existing
f=parent/child/-; printf output > "$f"
f=-; printf data > "$f"
f=--help; printf help > "$f"`)
	log := p.execStep(t)
	if p.admitted != 0 || p.callCount(t) != 1 || readTestFile(t, filepath.Join(p.root, "parent/child/-")) != "output" ||
		readTestFile(t, filepath.Join(p.root, "-")) != "data" || readTestFile(t, filepath.Join(p.root, "--help")) != "help" {
		t.Fatal(log)
	}
	for name, mode := range map[string]os.FileMode{"existing": 0711, "parent": 0755, "parent/child": 0700} {
		if info, err := os.Stat(filepath.Join(p.root, name)); err != nil || info.Mode().Perm() != mode {
			t.Fatalf("%s: %v %v\n%s", name, info, err, log)
		}
	}
}

func TestHostLargeFilePutBack(t *testing.T) {
	p := hostSameTree(t, nil, "touch large")
	random, err := os.Open("/dev/urandom")
	if err != nil {
		t.Fatal(err)
	}
	defer random.Close()
	data := make([]byte, hostArchiveBytes+1)
	if _, err := io.ReadFull(random, data); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(p.root, "large"), string(data))
	time.Sleep(2 * hostSentTick)
	if log := p.execStep(t); p.admitted != 0 || p.callCount(t) != 1 || strings.Contains(log, "returned") {
		t.Fatalf("unchanged large file\n%s", log)
	}
}
