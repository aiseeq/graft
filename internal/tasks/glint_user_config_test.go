package tasks

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
)

// TestGlintUserConfigGoesToHost: a bare glint check with a glint user config
// here goes to the host with the config directory and its tickets_dir as
// WORKER_PC_TREES entries; the host wrapper runs glint when it finds the same
// config there and hands the step back when it does not. A config graft
// cannot read, or a tickets_dir it cannot name for the host, keeps the step
// here.
func TestGlintUserConfigGoesToHost(t *testing.T) {
	for _, name := range []string{"sent", "no_tickets", "tickets_absent", "merge", "host_differs", "host_tickets_present", "relative_tickets", "unparsable"} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			state := filepath.Dir(p.snapshotRun)
			treesOut := filepath.Join(state, "trees")
			run := filepath.Join(state, "trees.sh")
			writeTestFile(t, run, `if [ -n "${WORKER_PC_TREES:-}" ]; then cat "$WORKER_PC_TREES" > '`+treesOut+`'; fi
exec bash '`+p.snapshotRun+`' "$@"
`)
			setPCFirstRemoteRun(t, []string{"bash", run, "--tree", "{root}", "--"})
			bin := t.TempDir()
			tool := filepath.Join(bin, "glint")
			body := []byte("#!/bin/sh\nprintf 'GLINT\\n'\n")
			writeTestFile(t, tool, string(body))
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("GOENV", "off")
			t.Setenv("GOWORK", "off")
			t.Setenv("WORKER_PC_TREES", "")
			if err := recordHostCopy("hostA", tool, fmt.Sprintf("%x", sha256.Sum256(body))); err != nil {
				t.Fatal(err)
			}
			cfgDir := os.Getenv("XDG_CONFIG_HOME")
			glintDir := filepath.Join(cfgDir, "glint")
			tickets := t.TempDir()
			writeTestFile(t, filepath.Join(tickets, "20260101-0100-HIGH-sample.md"), "Статус: отклонён\n")
			userConfig := "tickets_dir: " + tickets + "\n"
			want := []string{glintDir, tickets}
			calls, admitted := 1, 0
			switch name {
			case "no_tickets":
				userConfig = "# no tickets\n"
				want = []string{glintDir}
			case "tickets_absent":
				userConfig = "tickets_dir: " + filepath.Join(tickets, "missing") + "\n"
				want = []string{glintDir}
			case "merge":
				other := t.TempDir()
				list := filepath.Join(t.TempDir(), "task.paths")
				writeTestFile(t, list, "# the task's own entries\n"+other+"\n"+cfgDir+"\n")
				t.Setenv("WORKER_PC_TREES", list)
				want = []string{other, cfgDir, tickets}
			case "host_differs":
				hostConfig := t.TempDir()
				writeTestFile(t, filepath.Join(hostConfig, "glint", "config.yaml"), "tickets_dir: /projectA-host-tickets\n")
				writeTestFile(t, p.snapshotRun, "export XDG_CONFIG_HOME='"+hostConfig+"'\n"+readTestFile(t, p.snapshotRun))
				admitted = 1
			case "host_tickets_present":
				missing := filepath.Join(tickets, "missing")
				userConfig = "tickets_dir: " + missing + "\n"
				want = []string{glintDir}
				writeTestFile(t, p.snapshotRun, "mkdir -p '"+missing+"'\n"+readTestFile(t, p.snapshotRun))
				admitted = 1
			case "relative_tickets":
				userConfig = "tickets_dir: tasks/glint\n"
				want, calls, admitted = nil, 0, 1
			case "unparsable":
				userConfig = "tickets_dir: [\n"
				want, calls, admitted = nil, 0, 1
			}
			writeTestFile(t, filepath.Join(glintDir, "config.yaml"), userConfig)
			var out, log bytes.Buffer
			r := p.runner(&config.Config{}, &out, &log)
			err := r.Exec(t.Context(), p.root, []string{"glint", "check", "."}, true, false)
			if err != nil {
				t.Fatalf("exec: %v\n%s", err, log.String())
			}
			var trees []string
			if data, err := os.ReadFile(treesOut); err == nil {
				for line := range strings.Lines(string(data)) {
					if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
						trees = append(trees, line)
					}
				}
			}
			slices.Sort(trees)
			slices.Sort(want)
			if out.String() != "GLINT\n" || p.callCount(t) != calls || p.admitted != admitted || !slices.Equal(trees, want) {
				t.Fatalf("output=%q host calls=%d (want %d) local admissions=%d (want %d)\ntrees=%q\nwant=%q\n%s",
					out.String(), p.callCount(t), calls, p.admitted, admitted, trees, want, log.String())
			}
		})
	}
}
