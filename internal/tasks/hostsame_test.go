package tasks

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

// hostSameTree is a tree the host gets a copy of, with files old enough that
// graft knows they did not change here after it sent them.
func hostSameTree(t *testing.T, files map[string]string, script string) *pcFirst {
	t.Helper()
	p := newPCFirst(t)
	setPCFirstRemoteRun(t, []string{"bash", p.snapshotRun, "--tree", "{root}", "--"})
	for name, data := range files {
		writeTestFile(t, filepath.Join(p.root, name), data)
	}
	writeTestFile(t, filepath.Join(p.root, "step.sh"), script)
	// The step reaches the tree here as an editor would, past the host's copy.
	t.Setenv("HERE_T", p.root)
	time.Sleep(2 * hostSentTick)
	return p
}

func (p *pcFirst) execStep(t *testing.T) string {
	t.Helper()
	var stderr bytes.Buffer
	if err := p.runner(&config.Config{}, io.Discard, &stderr).Exec(context.Background(), p.root, []string{"sh", "step.sh"}, true, false); err != nil {
		t.Fatalf("exec: %v\n%s", err, stderr.String())
	}
	return stderr.String()
}

// TestHostFilePutBackIsNoWrite: a step that changes files of the tree and
// puts them back as they were, in place or by a rename, has written nothing:
// the host's run stands and is not remembered.
func TestHostFilePutBackIsNoWrite(t *testing.T) {
	names := []string{"main.go", "dir/a b.txt", "-dash.txt", `dir/back\slash.txt`, "bad\xff.txt", "[x]*.txt"}
	for name, script := range map[string]string{
		"in place": `for f in ./*.go ./*.txt dir/*; do cp -p "$f" "$TMP_T/was"; echo mutant >"$f"; cat "$TMP_T/was" >"$f"; done`,
		"cp -p":    `for f in ./*.go ./*.txt dir/*; do cp -p "$f" "$TMP_T/was"; echo mutant >"$f"; cp -p "$TMP_T/was" "$f"; done`,
		"rename":   `for f in ./*.go ./*.txt dir/*; do cp -p "$f" "$f.was"; echo mutant >"$f"; mv "$f.was" "$f"; done`,
		"mode":     `chmod 600 main.go; chmod 755 main.go`,
	} {
		t.Run(name, func(t *testing.T) {
			files := map[string]string{"empty.txt": ""}
			for _, f := range names {
				files[f] = "content of " + f
			}
			p := hostSameTree(t, files, script)
			t.Setenv("TMP_T", t.TempDir())
			for i := range 2 {
				if stderr := p.execStep(t); p.callCount(t) != i+1 || p.admitted != 0 || strings.Contains(stderr, "running here") || strings.Contains(stderr, hostWroteMarker) {
					t.Fatalf("run %d: host calls %d, admitted here %d; want the host's run to stand\n%s", i+1, p.callCount(t), p.admitted, stderr)
				}
			}
			for _, rec := range stepRecords(t) {
				if rec.Host == "" || rec.Here != "" || rec.HostWroteKey != "" {
					t.Errorf("the accepted run is recorded as one to repeat here: %+v", rec)
				}
			}
		})
	}
}

// TestHostFileLeftOtherIsWrite checks the returned names and durable refusals.
func TestHostFileLeftOtherIsWrite(t *testing.T) {
	for name, c := range map[string]struct {
		script, want string
		repeat       bool
	}{
		"content":           {`f=a.txt; echo mutant >"$f"`, "a.txt", false},
		"same size":         {`f=a.txt; printf B >"$f"`, "a.txt", false},
		"mode":              {`chmod 600 a.txt`, "a.txt", false},
		"added":             {`[ -e new.txt ] || cp -p a.txt new.txt`, "new.txt", false},
		"added, one back":   {`cp -p b.txt b2; mv b2 b.txt; [ -e new.txt ] || cp -p a.txt new.txt`, "new.txt", false},
		"deleted":           {`rm -f a.txt`, "deleted: a.txt", false},
		"link to a copy":    {`cp -p a.txt "$TMP_T/a"; rm -f a.txt; ln -s "$TMP_T/a" a.txt`, "a.txt (symbolic link)", true},
		"swapped":           {`mv a.txt x; mv b.txt a.txt; mv x b.txt`, "a.txt, b.txt", false},
		"one back, one not": {`cp -p b.txt b2; mv b2 b.txt; f=a.txt; echo mutant >"$f"`, "a.txt", false},
		"link recreated":    {`rm link; ln -s a.txt link`, "link (symbolic link)", true},
		"file to directory": {`cp -p b.txt b2; mv b2 b.txt; rm -f a.txt; mkdir -p a.txt`, "a.txt (changed type)", true},
		"directory to file": {`cp -p b.txt b2; mv b2 b.txt; f=empty; [ -f empty ] || rmdir empty; : >"$f"`, "empty (changed type)", true},
		"line break":        {`f=$(printf 'a.txt\nb'); cp -p "$f" x; mv x "$f"`, hostLineBreakNote, true},
	} {
		t.Run(name, func(t *testing.T) {
			p := hostSameTree(t, map[string]string{"a.txt": "A", "b.txt": "b", "a.txt\nb": "c"}, c.script)
			t.Setenv("TMP_T", t.TempDir())
			if err := os.Symlink("a.txt", filepath.Join(p.root, "link")); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(p.root, "empty"), 0o755); err != nil {
				t.Fatal(err)
			}
			time.Sleep(2 * hostSentTick)
			stderr := p.execStep(t)
			if !c.repeat {
				want := "returned 1 path: " + c.want + "\n"
				if name == "swapped" {
					want = "returned 2 paths: " + c.want + "\n"
				}
				if !strings.Contains(stderr, want) || p.callCount(t) != 1 || p.admitted != 0 {
					t.Fatalf("want %q from the host\n%s", want, stderr)
				}
				return
			}
			_, why, _ := strings.Cut(stderr, "hostA exited 0 and wrote files there: ")
			why, _, _ = strings.Cut(why, ", running here")
			if p.callCount(t) != 1 || p.admitted != 1 || why != c.want {
				t.Fatalf("host calls %d, admitted here %d; want a repeat for %q\n%s", p.callCount(t), p.admitted, c.want, stderr)
			}
			if p.execStep(t); p.callCount(t) != 1 || p.admitted != 2 {
				t.Fatalf("the next run: host calls %d, admitted here %d; want it here at once", p.callCount(t), p.admitted)
			}
		})
	}
}

// TestHostFilesOfOneOrderAreAllListed: a locale may order two names as equal;
// the host lists both all the same.
func TestHostFilesOfOneOrderAreAllListed(t *testing.T) {
	const locale = "en_US.UTF-8"
	cmd := exec.Command("locale", "charmap")
	cmd.Env = append(os.Environ(), "LC_ALL="+locale)
	charmap, err := cmd.Output()
	if err != nil {
		t.Fatalf("locale charmap: %v", err)
	}
	if strings.TrimSpace(string(charmap)) != "UTF-8" {
		t.Skip("no locale " + locale + " on this machine")
	}
	const one, two = "bad\xfe.txt", "bad\xff.txt"
	for name, c := range map[string]struct {
		files        map[string]string
		script, want string
	}{
		"first changed":  {map[string]string{one: "A", two: "B"}, `echo mutant >"$ONE"; touch "$TWO"`, one},
		"second changed": {map[string]string{one: "A", two: "B"}, `echo mutant >"$TWO"; touch "$ONE"`, two},
		"renamed":        {map[string]string{one: "A"}, `mv "$ONE" "$TWO"`, "deleted: "},
	} {
		t.Run(name, func(t *testing.T) {
			p := hostSameTree(t, c.files, c.script)
			t.Setenv("LC_ALL", locale)
			t.Setenv("ONE", one)
			t.Setenv("TWO", two)
			stderr := p.execStep(t)
			if p.callCount(t) != 1 || p.admitted != 0 || !strings.Contains(stderr, c.want) {
				t.Fatalf("host calls %d, admitted here %d; want a return for %q\n%q", p.callCount(t), p.admitted, c.want, stderr)
			}
		})
	}
}

// TestHostListCutShortRepeats: files the host changed but whose lines did not
// come are not known to be as they were. The repeat says nothing of the step,
// so the next run tries the host again.
func TestHostListCutShortRepeats(t *testing.T) {
	const other, back = `f=a.txtz; printf A >"$f"; touch a.txt`, `touch a.txt a.txtz`
	for name, c := range map[string]struct{ script, edit, want string }{
		"a line":    {other, `sed '/graft-host-wrote:=.* a\.txtz$/d'`, "1 of 2"},
		"all lines": {other, `sed '/graft-host-wrote:=/d'`, "0 of 2"},
		"the count": {back, `sed '/graft-host-wrote:#/d'`, "2 of 0"},
		// The last line then has the state and the name of a file here.
		"the end": {other, `sed '/graft-host-wrote:=.* a\.txtz$/q' | head -c -2`, "1 of 2"},
	} {
		t.Run(name, func(t *testing.T) {
			p := hostSameTree(t, map[string]string{"a.txt": "A", "a.txtz": "B"}, c.script)
			cut := filepath.Join(t.TempDir(), "cut.sh")
			writeTestFile(t, cut, `bash '`+p.snapshotRun+`' "$@" 2>"$0.err"; c=$?; export LC_ALL=C; { `+c.edit+`; } <"$0.err" >&2; exit $c`)
			setPCFirstRemoteRun(t, []string{"sh", cut, "--tree", "{root}", "--"})
			for i := range 2 {
				writeTestFile(t, filepath.Join(p.root, "a.txt"), "A") // the run here changed one of them
				writeTestFile(t, filepath.Join(p.root, "a.txtz"), "B")
				time.Sleep(2 * hostSentTick)
				if stderr := p.execStep(t); p.callCount(t) != i+1 || p.admitted != i+1 || !strings.Contains(stderr, "hostA exited 0 and its list of changed files did not come whole: "+c.want+", running here") {
					t.Fatalf("run %d: host calls %d, admitted here %d; want a repeat for the cut list\n%s", i+1, p.callCount(t), p.admitted, stderr)
				}
			}
		})
	}
}

// TestHostFileChangedHereRepeats: the host's file is compared only with one
// that did not change here since graft sent it. The repeat says nothing of
// the step, so the next run tries the host again.
func TestHostFileChangedHereRepeats(t *testing.T) {
	for name, change := range map[string]string{
		"other content": `echo edited >"$HERE_T/a.txt"`,
		"same content":  `printf A >"$HERE_T/a.txt"`,
		"deleted":       `rm "$HERE_T/a.txt"`,
	} {
		t.Run(name, func(t *testing.T) {
			// Only the host's copy has the step's own change.
			p := hostSameTree(t, map[string]string{"a.txt": "A"}, `[ "$(pwd -P)" = "$HERE_T" ] && exit; cp -p a.txt x; mv x a.txt; [ -e "$TMP_T/done" ] || `+change+`; : >"$TMP_T/done"`)
			t.Setenv("TMP_T", t.TempDir())
			if stderr := p.execStep(t); p.callCount(t) != 1 || p.admitted != 1 || !strings.Contains(stderr, "hostA exited 0 and "+WhyHostChangedHere+"a.txt, running here") {
				t.Fatalf("host calls %d, admitted here %d; want a repeat for the file changed here\n%s", p.callCount(t), p.admitted, stderr)
			}
			writeTestFile(t, filepath.Join(p.root, "a.txt"), "A")
			time.Sleep(2 * hostSentTick)
			if stderr := p.execStep(t); p.callCount(t) != 2 || p.admitted != 1 {
				t.Fatalf("host calls %d, admitted here %d; want the next run on the host\n%s", p.callCount(t), p.admitted, stderr)
			}
		})
	}
}

// TestHostFileStateFailuresRepeat: states the host cannot tell, or too many
// of them, leave the files written.
func TestHostFileStateFailuresRepeat(t *testing.T) {
	for _, utility := range []string{"stat", "sha256sum", "xargs", "awk", "paste"} {
		t.Run(utility, func(t *testing.T) {
			p := hostSameTree(t, map[string]string{"a.txt": "A"}, `cp -p a.txt x; mv x a.txt`)
			bin := t.TempDir()
			writeTestFile(t, filepath.Join(bin, utility), "#!/bin/sh\nexit 1\n")
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			if stderr := p.execStep(t); p.admitted != 1 || !strings.Contains(stderr, "listing failed") || !strings.Contains(stderr, "running here") {
				t.Fatalf("admitted here %d; want a repeat\n%s", p.admitted, stderr)
			}
		})
	}
	t.Run("many files", func(t *testing.T) {
		files := map[string]string{}
		for i := range hostStateFiles + 1 {
			files[fmt.Sprintf("d/%04d.txt", i)] = "x"
		}
		p := hostSameTree(t, files, `touch d/*`)
		if stderr := p.execStep(t); p.admitted != 1 || !strings.Contains(stderr, fmt.Sprintf(", and %d more, running here", hostStateFiles+1-hostWroteShown)) {
			t.Fatalf("admitted here %d; want a repeat\n%s", p.admitted, stderr)
		}
	})
	t.Run("large file", func(t *testing.T) {
		p := hostSameTree(t, map[string]string{"big": ""}, `touch big`)
		if err := os.Truncate(filepath.Join(p.root, "big"), hostStateBytes+1); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * hostSentTick)
		if stderr := p.execStep(t); p.admitted != 1 || !strings.Contains(stderr, "wrote files there: ") || !strings.Contains(stderr, "/big, running here") {
			t.Fatalf("admitted here %d; want a repeat\n%s", p.admitted, stderr)
		}
	})
}

// TestHostManyFilesLeftOtherAreCounted: files told by their states are named
// as the wrapper names others, the rest counted.
func TestHostManyFilesLeftOtherAreCounted(t *testing.T) {
	files := map[string]string{}
	for i := range hostWroteShown + 5 {
		files[fmt.Sprintf("d/%02d.txt", i)] = "x"
	}
	p := hostSameTree(t, files, `for f in d/*; do echo y >"$f"; done`)
	if stderr := p.execStep(t); p.admitted != 0 || !strings.Contains(stderr, "returned 25 paths: d/00.txt") || !strings.Contains(stderr, "d/19.txt, and 5 more\n") {
		t.Fatalf("admitted here %d; want 20 names and the count\n%s", p.admitted, stderr)
	}
}

// TestHostLinkTargetFilePutBackIsWrite: what the target of a linked directory
// held before the step is not listed, so a changed file there stays a write.
func TestHostLinkTargetFilePutBackIsWrite(t *testing.T) {
	root, target := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(root, "a.txt"), "A")
	writeTestFile(t, filepath.Join(target, "lib.js"), "L")
	time.Sleep(2 * hostSentTick)
	cmd := exec.Command("sh", "-c", hostWrapScript, "graft-host-wrote", root, "no", "no", "ID", "1", target,
		"sh", "-c", `touch "$1" "$2"`, "sh", filepath.Join(root, "a.txt"), filepath.Join(target, "lib.js"))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("wrapper: %v\n%s", err, stderr.String())
	}
	if got := stderr.String(); strings.Contains(got, hostWroteMarker+hostStateMark) || !strings.Contains(got, hostWroteMarker+"!"+filepath.Join(target, "lib.js")+" (linked directory)\n") {
		t.Fatalf("a write in the link's target is not listed as one:\n%q", got)
	}
}

// TestHostWroteMemoryOfOlderRuleIsTriedAgain: a record made before a file put
// back stopped counting as written does not keep the step here.
func TestHostWroteMemoryOfOlderRuleIsTriedAgain(t *testing.T) {
	for rule, want := range map[int]int{hostWroteRule - 1: 1, hostWroteRule: 0} {
		p := hostSameTree(t, nil, `:`)
		step := config.Step{Argv: []string{"sh", "step.sh"}, Source: "sh step.sh"}
		key := p.runner(&config.Config{}, io.Discard, io.Discard).hostWroteMemoryKey(step, "")
		seedPrices(t, p.root, []stats.Record{{Kind: stats.KindStep, Task: ExecTask, Step: step.Source, Project: p.root,
			Here: WhyHostWrote + "a.txt", HostWroteKey: key, HostWroteRule: rule, Time: time.Now()}})
		if stderr := p.execStep(t); p.callCount(t) != want || p.admitted != 1-want {
			t.Errorf("record of rule %d: host calls %d, admitted here %d\n%s", rule, p.callCount(t), p.admitted, stderr)
		}
	}
}
