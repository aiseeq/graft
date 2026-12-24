package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestReview1MessageInput(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	a, repo := newGatePassAppFixture(t, gatePassShellConfig(`test -z "$GRAFT_COMMIT_MESSAGE_FILE" || ! grep -q REJECT "$GRAFT_COMMIT_MESSAGE_FILE"`))
	gittest.Run(t, repo.Root, "tag", "v1.0.0")
	_, cfg, err := a.open()
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Gate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(gatePassFiles(t)) != 1 {
		t.Fatal("ordinary gate did not seed a pass")
	}
	for _, base := range []string{"HEAD", ""} {
		if _, _, err := a.gateForMessage(t.Context(), repo, cfg, "main", "REJECT", base, false); err == nil {
			t.Errorf("ordinary pass accepted REJECT with explicit base %q", base)
		}
	}
}

func reviewSnapshot(t *testing.T, gate, tasks string) (*gatePassTestApp, *gitx.Repo) {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	data := gatePassShellConfig(gate) + fmt.Sprintf(`tasks:
  install:
    run: [{sh: "test -f .gate-ok"}, {install: source.txt, to: %q}]
`, t.TempDir())
	if tasks != "" {
		data = strings.Replace(data, fmt.Sprintf("{sh: %q}", gate), "{task: verify}", 1) + tasks
	}
	a, repo := newGatePassAppFixture(t, data)
	writeTestFile(t, filepath.Join(repo.Root, "go.mod"), "module example.test/review\n\ngo 1.24\n")
	writeTestFile(t, filepath.Join(repo.Root, ".gitignore"), ".gate-ok\nbad.go\n")
	gittest.Run(t, repo.Root, "add", ".gitignore", "go.mod")
	gittest.Run(t, repo.Root, "commit", "-m", "install fixture")
	writeTestFile(t, filepath.Join(repo.Root, "source.txt"), "dirty\n")
	return a, repo
}

func TestReview1SnapshotIgnoredSource(t *testing.T) {
	a, repo := reviewSnapshot(t, "test ! -f bad.go && touch .gate-ok", "")
	writeTestFile(t, filepath.Join(repo.Root, "bad.go"), "invalid go source")
	if err := a.Run(t.Context(), nil, "install", nil); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(repo.Root, "source.txt"), "A\n")
	if err := a.Gate(t.Context()); err == nil {
		t.Fatal("snapshot pass hid ignored bad.go in main checkout")
	}
}

func TestReview1SnapshotGateOutput(t *testing.T) {
	a, _ := reviewSnapshot(t, "touch .gate-ok", "")
	for i := range 2 {
		if err := a.Run(t.Context(), nil, "install", nil); err != nil {
			t.Fatalf("snapshot %d needs its own .gate-ok: %v\n%s", i+1, err, a.stderr.String())
		}
	}
}

func TestReview1SnapshotTaskCacheAndStats(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "runs")
	step := "touch .gate-ok && printf 'run\\n' >> '" + counter + "'"
	a, repo := reviewSnapshot(t, step, fmt.Sprintf("  verify:\n    cache: tree\n    run: [{sh: %q}]\n", step))
	writeTestFile(t, filepath.Join(repo.Root, "source.txt"), "A\n")
	_, cfg, err := a.open()
	if err != nil {
		t.Fatal(err)
	}
	r := a.runner(repo, cfg)
	defer r.Close()
	r.GateBase, _ = gateBase(repo, cfg, "")
	if err := r.Run(t.Context(), "verify", nil); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(repo.Root, "source.txt"), "dirty\n")
	if err := a.Run(t.Context(), nil, "install", nil); err != nil {
		t.Errorf("install after task cache seed: %v\n%s", err, a.stderr.String())
	}
	if got := countGatePassRuns(t, counter); got != 2 {
		t.Errorf("verify ran %d times, want seed and snapshot", got)
	}
	if rec, ok := a.LastTaskRecord("gate"); !ok || rec.Repo != repo.CommonDir || rec.GateKey == "" {
		t.Errorf("snapshot gate repo %q, key %q, want %q and a key", rec.Repo, rec.GateKey, repo.CommonDir)
	}
}

// The gate of the module raise stands for the gate of the clone, except when
// the main tree holds an ignored source: then the clone is gated on its own,
// without that source.
func TestInstallRaisedGateContent(t *testing.T) {
	for _, different := range []bool{false, true} {
		t.Run(fmt.Sprintf("different=%t", different), func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			count := filepath.Join(t.TempDir(), "runs")
			root, _, _ := installRaiseProject(t, "none", fmt.Sprintf("[{sh: %q}]", "pwd >> '"+count+"' && test ! -f bad.go"))
			// A previous build in the ignored output directory is normal.
			writeTestFile(t, filepath.Join(root, "bin/previous"), "previous build")
			if different {
				writeTestFile(t, filepath.Join(root, ".git/info/exclude"), "bad.go\n")
				writeTestFile(t, filepath.Join(root, "bad.go"), "package main\n")
			}
			a := newGatePassAppForRoot(root)
			err := a.Run(t.Context(), nil, "install", nil)
			if err != nil {
				t.Fatalf("install error = %v\n%s", err, a.stderr.String())
			}
			got, err := os.ReadFile(count)
			if err != nil || !strings.Contains(string(got), "graft-raise-") {
				t.Fatalf("missing raise gate: %q, %v", got, err)
			}
			if different {
				if roots := strings.Fields(string(got)); len(roots) != 2 || roots[1] == root {
					t.Fatalf("gate ran in %q, want the raise and the clone", roots)
				}
				return
			}
			if strings.Count(string(got), "\n") != 1 {
				t.Errorf("install repeated gate: %s", got)
			}
			if !strings.Contains(a.stderr.String(), "passed in this install's module raise run on this tree") {
				t.Errorf("install gate reuse was silent: %s", a.stderr.String())
			}
			data, err := os.ReadFile(filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "stats.jsonl"))
			if err != nil {
				t.Errorf("reading stats: %v", err)
			} else {
				var hits []stats.Record
				for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
					var rec stats.Record
					if json.Unmarshal([]byte(line), &rec) == nil && rec.Kind == stats.KindCacheHit && rec.Project == root {
						hits = append(hits, rec)
					}
				}
				if len(hits) != 1 {
					t.Errorf("install gate reuse stats for %s = %d hits", root, len(hits))
				}
			}
			if err := a.Gate(t.Context()); err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(count); err != nil || strings.Count(string(data), "\n") != 2 {
				t.Fatalf("runs after independent gate = %q, %v, want 2", data, err)
			}
		})
	}
}

// A file edited in the main tree while the raise waits and is gated is not in
// the raised commit: its gate still stands for the install. An edited config
// may be the one the raise was gated by.
func TestInstallRaisedGateStandsOverLaterEdits(t *testing.T) {
	for name, runs := range map[string]int{"note.md": 1, ".graft.yaml": 2} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			count := filepath.Join(t.TempDir(), "runs")
			root, _, _ := installRaiseProject(t, "none", fmt.Sprintf("[{sh: %q}]", `printf 'run\n' >> '`+count+`' && echo '# edited' >> "$EDITED"`))
			t.Setenv("EDITED", filepath.Join(root, name))
			a := newGatePassAppForRoot(root)
			if err := a.Run(t.Context(), nil, "install", nil); err != nil {
				t.Fatalf("install: %v\n%s", err, a.stderr.String())
			}
			if got := countGatePassRuns(t, count); got != runs {
				t.Errorf("the gate ran %d times, want %d\n%s", got, runs, a.stderr.String())
			}
		})
	}
}
