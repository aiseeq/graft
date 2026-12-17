package tasks

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
)

func recordedGlint(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "glint")
	writeTestFile(t, path, body)
	t.Setenv("PATH", filepath.Dir(path)+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := recordHostCopy("hostA", path, fmt.Sprintf("%x", sha256.Sum256([]byte(body)))); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDirectGlintSnapshot(t *testing.T) {
	p := newPCFirst(t)
	setPCFirstRemoteRun(t, []string{"bash", p.snapshotRun, "--tree", "{root}", "--"})
	tool := recordedGlint(t, `#!/bin/sh
set -eu
printf '%s\n' "$@"
for arg do
  case "$arg" in
    */...) for file in "${arg%/...}"/*/*.go; do
      printf '%s: ' "$file"
      cat "$file"
    done ;;
  esac
done
echo 'internal/b/b.go:2: diagnostic' >&2
exit 7
`)
	writeTestFile(t, filepath.Join(p.root, "cmd/a/a.go"), "package a\n")
	writeTestFile(t, filepath.Join(p.root, "internal/b/b.go"), "package b\n// PROJ-123\n")
	argv := []string{tool, "check", "-o", "json", "./cmd/...", "./internal/...", "--no-color"}
	want := strings.Join(argv[1:], "\n") + "\n./cmd/a/a.go: package a\n./internal/b/b.go: package b\n// PROJ-123\n"
	for _, local := range []bool{false, true} {
		var out, diag bytes.Buffer
		r := p.runner(&config.Config{}, &out, &diag)
		r.LocalOnly = local
		err := r.Exec(t.Context(), p.root, slices.Clone(argv), true, false)
		if testExitCode(err) != 7 || out.String() != want || strings.Count(diag.String(), "internal/b/b.go:2: diagnostic\n") != 1 {
			t.Fatalf("local=%v: %v, stdout %q, stderr %q", local, err, out.String(), diag.String())
		}
		if p.callCount(t) != 1 || !strings.Contains(p.sent(t), strings.Join(argv, " ")) || (p.admitted == 1) != local {
			t.Fatalf("local=%v: admissions %d, host calls %q, stderr %s", local, p.admitted, p.sent(t), diag.String())
		}
	}
}

func TestDirectGlintStays(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"profile", []string{"--cpuprofile", "cpu.out"}},
		{"inline profile", []string{"--cpuprofile=cpu.out"}},
		{"unknown output", []string{"--output=report.txt"}},
		{"outside", nil},
		{"system path", []string{"/etc"}},
		{"changed directory", []string{"-C", "..", "./..."}},
		{"relative escape", []string{"../..."}},
		{"linked root", []string{"./pkg/..."}},
		{"linked dependencies", []string{"."}},
		{"indirect link", []string{"."}},
		{"shadow", []string{"."}},
		{"other absolute", []string{"."}},
		{"missing package", []string{"./missing/..."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPCFirst(t)
			cfg := &config.Config{}
			const body = "#!/bin/sh\nprintf '%s\\n' \"$0\" \"$@\"\n"
			tool := recordedGlint(t, body)
			argv0 := tool
			switch tc.name {
			case "outside":
				tc.args = []string{tool}
			case "linked root", "linked dependencies", "indirect link":
				path := filepath.Join(p.root, "pkg")
				if err := os.Symlink(t.TempDir(), path); err != nil {
					t.Fatal(err)
				}
				if tc.name != "linked root" {
					dep := "pkg"
					if tc.name == "indirect link" {
						dep = "deps"
						if err := os.Symlink("pkg", filepath.Join(p.root, dep)); err != nil {
							t.Fatal(err)
						}
					}
					cfg.Worktree.Link = []config.WorktreeLink{{Paths: []string{dep}}}
				}
			case "shadow", "other absolute":
				tool = filepath.Join(t.TempDir(), "glint")
				writeTestFile(t, tool, body+"# other copy\n")
				argv0 = tool
				if tc.name == "shadow" {
					t.Setenv("PATH", filepath.Dir(tool)+":"+os.Getenv("PATH"))
					argv0 = "glint"
				}
			}
			argv := append([]string{argv0, "check"}, tc.args...)
			var out, diag bytes.Buffer
			err := p.runner(cfg, &out, &diag).Exec(t.Context(), p.root, argv, true, false)
			if err != nil || p.admitted != 1 || p.callCount(t) != 0 || out.String() != tool+"\ncheck\n"+strings.Join(tc.args, "\n")+"\n" {
				t.Fatalf("exec: %v, admissions %d, host calls %q, stdout %q, stderr %s", err, p.admitted, p.sent(t), out.String(), diag.String())
			}
		})
	}
}

func TestDirectGlintChangedBeforeOffer(t *testing.T) {
	p := newPCFirst(t)
	tool := recordedGlint(t, "#!/bin/sh\necho original\n")
	// The host probe runs between placement and construction of the offer.
	up := filepath.Join(t.TempDir(), "up")
	writeTestFile(t, up, "#!/bin/sh\necho 'echo changed' >> '"+tool+"'\n")
	cfg := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "graft", "config.yaml")
	writeTestFile(t, cfg, strings.Replace(readTestFile(t, cfg), "/bin/true", up, 1))
	var out, diag bytes.Buffer
	err := p.runner(&config.Config{}, &out, &diag).Exec(t.Context(), p.root, []string{"glint", "check", "."}, true, false)
	if err != nil || p.admitted != 1 || p.callCount(t) != 0 || out.String() != "original\nchanged\n" {
		t.Fatalf("exec: %v, admissions %d, host calls %q, stdout %q, stderr %s", err, p.admitted, p.sent(t), out.String(), diag.String())
	}
}

func TestDirectGlintRepeat(t *testing.T) {
	p := newPCFirst(t)
	queueWorker(t, p, "direct")
	tool := recordedGlint(t, "#!/bin/sh\nexit 0\n")
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	rh, _, err := RemoteHeavySettings(r.Config)
	if err != nil {
		t.Fatal(err)
	}
	r.remoteHeavy, r.userRemote = rh, true
	cmd := exec.Command("glint", "check", "--output=summary", "./...")
	cmd.Dir = p.root
	first := r.remoteCmd(t.Context(), cmd, nil, nil, "")
	control := r.remoteControls[first]
	if control == nil || !slices.Contains(first.Args, tool) {
		t.Fatalf("first offer lacks verified tool: %q", first.Args)
	}
	defer control.stopWorker()
	defer r.discardRemoteStatusPath(first)
	for _, args := range [][]string{{"--cpuprofile=cpu.out"}, {"--output=report.txt"}, {"./missing/..."}, {tool}} {
		effective := exec.Command(tool, append([]string{"check"}, args...)...)
		effective.Dir = p.root
		if _, why := r.hostArgs(effective); why == "" {
			t.Errorf("dispatch accepted arguments %q", args)
		}
	}
	if err := recordHostCopy("hostA", tool, strings.Repeat("0", 64)); err != nil {
		t.Fatal(err)
	}
	next := control.repeat()
	defer r.discardRemoteStatusPath(next)
	if c := r.remoteControls[next]; c != nil {
		c.stopWorker()
	}
	if next.Err == nil {
		t.Fatalf("stale install record allowed another offer: %q", next.Args)
	}
	// Complete local admission during repeat, never before the retry.
	q := &localQueue{done: make(chan struct{}), cancel: func() {}, log: &stepLog{dst: io.Discard}}
	top := &frame{task: ExecTask, remote: true}
	r.frames = []*frame{top}
	r.remoteRetryDelay = -1
	_, err = r.raceQueues(t.Context(), q, first, func() *exec.Cmd {
		close(q.done)
		return next
	}, nil, func(*exec.Cmd) error {
		t.Fatal("ineligible retry reached the worker")
		return nil
	}, "queue_timeout")
	if !errors.Is(err, next.Err) || top.queued != q {
		t.Fatalf("local ticket lost: %v, queued=%p", err, top.queued)
	}
}
