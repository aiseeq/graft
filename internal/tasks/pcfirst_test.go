package tasks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/testutil"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

// pcFirst is a work tree with the user's remote_heavy on hostA,
// whose run (a worker's: --tree {root} --) records each command it
// gets in calls, a line each, and runs it here, or exits 125 as a busy
// host's run does when broken exists or from the call refuseAt names on.
type pcFirst struct {
	root, calls, broken, refuseAt, run, noRootRun, snapshotRun string
	admitted                                                   int
}

func newPCFirst(t *testing.T) *pcFirst {
	t.Helper()
	p := &pcFirst{root: t.TempDir()}
	gittest.Init(t, p.root)
	state := t.TempDir()
	p.calls, p.broken, p.refuseAt = filepath.Join(state, "calls"), filepath.Join(state, "broken"), filepath.Join(state, "refuse-at")
	p.run, p.noRootRun, p.snapshotRun = filepath.Join(state, "run.sh"), filepath.Join(state, "no-root.sh"), filepath.Join(state, "snapshot.sh")
	writeTestFile(t, p.run, `shift 3`+"\n"+`{ printf '%s' "$*" | tr '\n' ' '; echo; } >> '`+p.calls+`'`+"\n"+
		`[ -e '`+p.refuseAt+`' ] && [ "$(wc -l < '`+p.calls+`')" -ge "$(cat '`+p.refuseAt+`')" ] && touch '`+p.broken+`'`+"\n"+
		`[ -e '`+p.broken+`' ] && { echo "hostA queue longer than 3m" >&2; exit 125; }`+"\n"+`exec "$@"`+"\n")
	writeTestFile(t, p.noRootRun, `{ printf '%s' "$*" | tr '\n' ' '; echo; } >> '`+p.calls+`'`+"\n"+`exec "$@"`+"\n")
	writeTestFile(t, p.snapshotRun, `set -e
with_git=
if [ "$1" = --with-git ]; then with_git=1; shift; fi
root=$2
shift 3
{ printf '%s' "$*" | tr '\n' ' '; echo; } >> '`+p.calls+`'
snapshot=$(mktemp -d)
trap 'rm -rf "$snapshot"' EXIT
cp -a "$root/." "$snapshot/"
[ -n "$with_git" ] || rm -rf "$snapshot/.git"
args=("$@")
for i in "${!args[@]}"; do
  if [ "${args[$i]}" = "$root" ]; then args[$i]="$snapshot"; fi
done
cd "$snapshot"
"${args[@]}"
`)
	cfgDir := t.TempDir()
	writeTestFile(t, filepath.Join(cfgDir, "graft", "config.yaml"),
		"remote_heavy: {host: hostA, up: [/bin/true], run: [sh, '"+p.run+"', --tree, '{root}', --], threads: 4, when: always}\n")
	if err := testutil.ShortSwapWindow(cfgDir); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(p.root, "go.mod"), "module projectA\n\ngo 1.26\n")
	useConfigHome(t, cfgDir)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv(HeavyEnv, "")
	t.Setenv(HeavyByEnv, "")
	t.Setenv(HeavyOriginEnv, "")
	t.Setenv(AdmittedEnv, "")
	// A stand-in /proc with no cgroup: a step here is not moved to a scope,
	// on a machine whose sandbox has no /sys/fs/cgroup too.
	t.Setenv(loadgate.ProcEnv, t.TempDir())
	return p
}

// stubGoTest puts testutil.StubGoTest's go first in PATH.
func stubGoTest(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	if err := testutil.StubGoTest(bin); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func writeTestFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o755); err != nil {
		t.Fatal(err)
	}
}

// runner is a Runner of the tree whose admission here is counted, not
// queued for.
func (p *pcFirst) runner(cfg *config.Config, stdout, stderr io.Writer) *Runner {
	r := NewRunner(p.root, cfg, stdout, stderr)
	r.Stats = stats.NewRecorder(io.Discard)
	r.Load = func() (userconfig.MachineLoad, error) { return userconfig.MachineLoad{Threads: 1}, nil }
	r.admitTask = func(context.Context, string) (loadgate.Admission, func() error, error) {
		p.admitted++
		return loadgate.Admission{}, func() error { return nil }, nil
	}
	return r
}

func (p *pcFirst) sent(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(p.calls)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

// TestExecHeavyScriptGoesToHostFirst: with the user's host under when:
// always, a heavy exec of a script, bash or sh -c, goes to the host without
// waiting here.
func TestExecHeavyScriptGoesToHostFirst(t *testing.T) {
	for name, argv := range map[string][]string{
		"bash script": {"bash", "check.sh"},
		"sh -c":       {"sh", "-c", "echo shell"},
		"script":      {"./check.sh"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			writeTestFile(t, filepath.Join(p.root, "check.sh"), "#!/bin/sh\n# runs the checks\necho checked\n")
			var stderr bytes.Buffer
			r := p.runner(&config.Config{}, io.Discard, &stderr)
			if err := r.Exec(context.Background(), p.root, argv, true, false); err != nil {
				t.Fatalf("exec: %v\n%s", err, stderr.String())
			}
			if !strings.Contains(p.sent(t), strings.Join(argv, " ")) || p.admitted != 0 {
				t.Fatalf("exec %q: sent %q, admitted here %d; want it on the host only\n%s", argv, p.sent(t), p.admitted, stderr.String())
			}
			if !strings.Contains(stderr.String(), "heavy, on hostA (") || !strings.Contains(stderr.String(), "files outside the tree stay there") {
				t.Errorf("exec line does not say it went and files outside the tree stay there:\n%s", stderr.String())
			}
		})
	}
}

// TestExecHeavyRunsHereWhenHostRefuses: run's 125 (the host's queue is
// longer than its timeout) runs the command here, admitted.
func TestExecHeavyRunsHereWhenHostRefuses(t *testing.T) {
	p := newPCFirst(t)
	writeTestFile(t, p.broken, "")
	var stdout, stderr bytes.Buffer
	r := p.runner(&config.Config{}, &stdout, &stderr)
	argv := []string{"sh", "-c", "echo ran-here"}
	if err := r.Exec(context.Background(), p.root, argv, true, false); err != nil {
		t.Fatalf("exec: %v\n%s", err, stderr.String())
	}
	// run exits before it starts the command: only the run here prints.
	if stdout.String() != "ran-here\n" || !strings.Contains(p.sent(t), "sh -c echo ran-here") || p.admitted != 1 {
		t.Fatalf("refused exec: output %q, sent %q, admitted %d\n%s", stdout.String(), p.sent(t), p.admitted, stderr.String())
	}
	if !strings.Contains(stderr.String(), "hostA path broken: run exited 125: hostA queue longer than 3m, running here") {
		t.Errorf("refusal not said:\n%s", stderr.String())
	}
}

// TestBoundWorkStaysHere: a step bound to this machine keeps the task or
// the exec here, and says why.
func TestBoundWorkStaysHere(t *testing.T) {
	no := false
	for name, c := range map[string]struct {
		task  *config.Task
		local bool
		why   string
	}{
		"remote: false": {task: &config.Task{Heavy: true, Remote: &no, Run: []config.Step{{Argv: []string{"sh", "-c", "echo x"}}}}, why: "the task has remote: false"},
		"--local":       {task: &config.Task{Heavy: true, Run: []config.Step{{Argv: []string{"sh", "-c", "echo x"}}}}, local: true, why: "the task must run on this machine"},
		"test_db":       {task: &config.Task{Heavy: true, TestDB: true, Run: []config.Step{{Argv: []string{"go", "test", "./..."}}}}, why: "the task uses the test database"},
		"docker":        {task: &config.Task{Heavy: true, Run: []config.Step{{Argv: []string{"docker", "compose", "up"}}}}, why: `"docker compose up" runs docker: containers run on this machine`},
		"docker in sh":  {task: &config.Task{Heavy: true, Run: []config.Step{{Shell: "docker ps && echo ok", Source: "docker ps && echo ok"}}}, why: `"docker ps && echo ok" runs docker: containers run on this machine`},
		"service":       {task: &config.Task{Heavy: true, Run: []config.Step{{ServiceAction: "restart"}}}, why: "service steps run on this machine"},
		"build":         {task: &config.Task{Heavy: true, Run: []config.Step{{Argv: []string{"go", "run", "./cmd/build"}}}}, why: `"go run ./cmd/build" runs go run, whose program may need this machine; go_run.remote names those that do not, by the path from the root, with no flag before it`},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			var stderr bytes.Buffer
			r := p.runner(&config.Config{}, io.Discard, &stderr)
			r.LocalOnly = c.local
			remote, here, err := r.placeHeavy(context.Background(), "check", c.task, p.root, nil)
			if err != nil || remote || here != c.why {
				t.Fatalf("placement = (%v, %q, %v), want here: %q\n%s", remote, here, err, c.why, stderr.String())
			}
		})
	}
}

// TestGateGoesToHostByStep: the gate is split by step
// without waiting here first: its own step and a heavy task's script go to
// the host; its own step
// that writes a file of the tree, a remote: false task and a task whose step
// writes one stay here, admitted twice: once for the gate's own steps
// before the host step, and once again after it, its admission not held
// while check runs on the host (or, refused there, for check's rerun here
// and the steps after it).
func TestGateGoesToHostByStep(t *testing.T) {
	for _, refused := range []bool{false, true} {
		name := "host takes"
		if refused {
			name = "host refuses"
		}
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			if refused {
				writeTestFile(t, p.broken, "")
			}
			writeTestFile(t, filepath.Join(p.root, "check.sh"), "#!/bin/sh\necho checked\n")
			no := false
			cfg := &config.Config{
				GoFmt: config.GoFmt{Enabled: new(false)},
				GoVet: config.GoVet{Enabled: new(false)},
				Gate: []config.Step{
					{Argv: []string{"sh", "-c", "echo own"}, Source: "sh -c 'echo own'"},
					{Shell: "if [ -d .git ]; then echo own-git; fi", Source: "own .git probe"},
					{Argv: []string{"sh", "-c", "echo g >> gate.out"}, Source: "gate writer"},
					{Task: "check"},
					{Task: "local"},
					{Task: "writer"},
				},
				Tasks: map[string]*config.Task{
					"check":  {Heavy: true, Run: []config.Step{{Argv: []string{"bash", "check.sh"}, Source: "bash check.sh"}}},
					"local":  {Heavy: true, Remote: &no, Run: []config.Step{{Argv: []string{"sh", "-c", "echo local > local.out"}, Source: "local"}}},
					"writer": {Heavy: true, Run: []config.Step{{Argv: []string{"sh", "-c", "echo w >> writer.out"}, Source: "writer"}}},
				},
			}
			var stderr bytes.Buffer
			r := p.runner(cfg, io.Discard, &stderr)
			r.repoName = "repo"
			seedPrices(t, p.root, []stats.Record{
				{Kind: stats.KindStep, Task: "check", Profile: "repo:check", Step: "bash check.sh", Project: p.root, WallS: 0.1},
				{Kind: stats.KindStep, Task: "check", Profile: "repo:check", Step: "bash check.sh", Project: p.root, Host: "hostA", WallS: 20},
			})
			if err := r.Gate(context.Background()); err != nil {
				t.Fatalf("gate: %v\n%s", err, stderr.String())
			}
			gate := readGateRecord(t)
			if gate.StepID == "" || gate.Attempt != 1 {
				t.Fatalf("gate ticket: %+v", gate)
			}
			matches := 0
			for _, s := range stepRecords(t) {
				if s.StepID == gate.StepID {
					matches++
					if s.Host != "" || s.Step != cfg.Gate[0].Source || s.Attempt != gate.Attempt {
						t.Fatalf("gate ticket moved to %+v", s)
					}
				}
			}
			if matches != 1 {
				t.Fatalf("gate ticket marked %d steps", matches)
			}
			// The gate's own steps run here; a refused step runs here too.
			sent := p.sent(t)
			if strings.Contains(sent, "echo own") || strings.Contains(sent, "own-git") || !strings.Contains(sent, "bash check.sh") || strings.Contains(sent, "local.out") {
				t.Fatalf("sent %q: want check's script only, not the gate's own steps, not local\n%s", sent, stderr.String())
			}
			for _, file := range []string{"gate.out", "local.out", "writer.out"} {
				if _, err := os.Stat(filepath.Join(p.root, file)); err != nil || strings.Contains(sent, file) {
					t.Fatalf("%s: the step did not run here (%v), or went: %q\n%s", file, err, sent, stderr.String())
				}
			}
			if p.admitted != 2 {
				t.Errorf("admitted here %d times, want twice: before and after the host step\n%s", p.admitted, stderr.String())
			}
			if refused && !strings.Contains(stderr.String(), "hostA path broken: run exited 125") {
				t.Errorf("refusal not said:\n%s", stderr.String())
			}
			if !refused && !strings.Contains(stderr.String(), "graft: gate: single-step process and shell steps of its tasks on hostA, the rest waits for this machine, not held over host steps") {
				t.Errorf("split line missing:\n%s", stderr.String())
			}
		})
	}
}

// TestGateOwnStepsStayHere: the gate's own steps check this tree, often by
// what the host's copy does not have (.git): a gate of them alone runs here,
// and the probe of .git fails here as it should.
func TestGateOwnStepsStayHere(t *testing.T) {
	p := newPCFirst(t)
	cfg := &config.Config{
		GoFmt: config.GoFmt{Enabled: new(false)},
		GoVet: config.GoVet{Enabled: new(false)},
		Gate: []config.Step{
			{Argv: []string{"sh", "-c", "echo own"}, Source: "sh -c 'echo own'"},
			{Shell: "if [ -d .git ]; then false; fi", Source: "no .git here"},
		},
	}
	var stderr bytes.Buffer
	r := p.runner(cfg, io.Discard, &stderr)
	err := r.Gate(context.Background())
	if err == nil || !strings.Contains(err.Error(), `gate failed at "no .git here"`) {
		t.Fatalf("gate: %v, want it failed at the .git probe here\n%s", err, stderr.String())
	}
	if sent := p.sent(t); sent != "" {
		t.Fatalf("sent %q: want the gate's own steps here\n%s", sent, stderr.String())
	}
	if why := r.gateTaskStepHere(cfg.Gate[0], &config.Task{}, stats.GateTask); why != "only built-in go vet and go fix -diff steps can use user remote_heavy" {
		t.Errorf("own step's reason = %q", why)
	}
}

// seedPrices writes recs, fresh and successful, as the stats history.
func seedPrices(t *testing.T, root string, recs []stats.Record) {
	t.Helper()
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	var data []byte
	for _, rec := range recs {
		if rec.Time.IsZero() {
			rec.Time = time.Now().Add(-time.Minute)
		}
		line, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		data = append(append(data, line...), '\n')
	}
	writeTestFile(t, path, string(data))
}

// TestBoundStep: what keeps a step here, and what does not.
func TestBoundStep(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin := filepath.Join(home, "bin")
	writeTestFile(t, filepath.Join(bin, "hometool"), "#!/bin/sh\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "uses-docker.sh"), "#!/bin/sh\nset -e\ndocker run x\n")
	writeTestFile(t, filepath.Join(root, "says-docker.sh"), "#!/bin/sh\n# no docker here\necho ok\n")
	writeTestFile(t, filepath.Join(root, "Makefile"), "all:\n\tgit describe\n")
	writeTestFile(t, filepath.Join(root, "prog"), "\x7fELF\x00\ndocker run\n")
	writeTestFile(t, filepath.Join(root, "tools", "lib.sh"), "graft exec --heavy -- \"$0\"\n")
	writeTestFile(t, filepath.Join(root, "tools", "sources.sh"), "#!/bin/sh\n. \"$(dirname \"$0\")/lib.sh\"\necho ok\n")
	// One level only, so that a script sourcing itself ends.
	writeTestFile(t, filepath.Join(root, "tools", "two-deep.sh"), "#!/bin/sh\n. tools/sources.sh\necho ok\n")
	writeTestFile(t, filepath.Join(root, "tools", "sources-unknown.sh"), "#!/bin/sh\n. \"$LIB/lib.sh\"\necho ok\n")
	writeTestFile(t, filepath.Join(root, "outer.sh"), "#!/bin/sh\nsh child.sh\n")
	writeTestFile(t, filepath.Join(root, "child.sh"), "#!/bin/sh\nif [ -d .git ]; then exit 1; fi\n")
	writeTestFile(t, filepath.Join(root, "pack.sh"), "mv sample ../\n")
	writeTestFile(t, filepath.Join(root, "build-pack.sh"), "go build ./...\nbash pack.sh\n")
	writeTestFile(t, filepath.Join(root, "build-only.sh"), "go build ./...\n")
	writeTestFile(t, filepath.Join(root, "build-child.sh"), "bash build-only.sh\nmv sample ../\n")
	writeTestFile(t, filepath.Join(root, "says-build.sh"), "# go build ./...\ngo vet ./...\n")
	writeTestFile(t, filepath.Join(root, "build-null.sh"), "go build -o /dev/null ./...\n")
	writeTestFile(t, filepath.Join(root, "cycle-a.sh"), "#!/bin/sh\nsh cycle-b.sh\n")
	writeTestFile(t, filepath.Join(root, "cycle-b.sh"), "#!/bin/sh\nsh cycle-a.sh\n")
	writeTestFile(t, filepath.Join(root, "probe-dir.py"), "import os\nassert os.path.isdir('.git')\n")
	writeTestFile(t, filepath.Join(root, "probe-absolute-git.py"), "import subprocess\nsubprocess.run(['/usr/bin/git', 'status'], check=True)\n")
	relTool, err := filepath.Rel(root, filepath.Join(bin, "hometool"))
	if err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	writeTestFile(t, filepath.Join(other, "x.sh"), "#!/bin/sh\necho ok\n")
	relScript, err := filepath.Rel(root, filepath.Join(other, "x.sh"))
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, "calls-out.sh"), "#!/bin/sh\nsh "+relScript+"\n")
	r := &Runner{Root: root, Config: &config.Config{}, Stderr: io.Discard, remoteHeavy: &config.RemoteHeavy{Host: "hostA"}}
	for _, c := range []struct {
		name  string
		step  config.Step
		bound string // a part of the reason; "" when the step may go
	}{
		{"go test", config.Step{Argv: []string{"go", "test", "./..."}}, ""},
		{"go -C test", config.Step{Argv: []string{"go", "-C", "sub", "test", "./..."}}, ""},
		{"go -C build", config.Step{Argv: []string{"go", "-C=sub", "build", "./cmd/x"}}, "go build writes files"},
		{"go test -coverprofile", config.Step{Argv: []string{"go", "test", "-coverprofile=c.out", "./..."}}, "writes an output file"},
		{"go build", config.Step{Argv: []string{"go", "build", "-o", "bin/x", "./cmd/x"}}, "go build writes files"},
		{"go build of a tree", config.Step{Argv: []string{"go", "build", "./..."}}, ""},
		{"go -C build of a tree", config.Step{Argv: []string{"go", "-C=sub", "build", "-race", "./..."}}, ""},
		{"go build of a tree in shell", config.Step{Shell: "go build ./... && go vet ./..."}, ""},
		{"go build of a tree above", config.Step{Argv: []string{"go", "-C", "../other", "build", "./..."}}, "names ../other, outside the work tree"},
		{"go build of a tree elsewhere", config.Step{Argv: []string{"go", "-C=/srv/other", "build", "./..."}}, "names /srv/other, outside the work tree"},
		{"go build moved away", config.Step{Shell: "go build ./... && mv sample ../"}, "names ../, outside the work tree"},
		{"go build moved away by sh -c", config.Step{Argv: []string{"sh", "-c", "go build ./... && mv sample ../"}}, "names ../, outside the work tree"},
		{"go build moved away under env", config.Step{Argv: []string{"env", "X=1", "sh", "-c", "go build ./... && mv sample ../"}}, "names ../, outside the work tree"},
		{"go build beside a script", config.Step{Shell: "go build ./... && sh pack.sh"}, "names ../, outside the work tree"},
		{"go build in a script beside another", config.Step{Argv: []string{"bash", "build-pack.sh"}}, "(in pack.sh)"},
		{"go build in a child of a script that moves", config.Step{Argv: []string{"bash", "build-child.sh"}}, "(in build-child.sh)"},
		{"go build beside a script under shell options", config.Step{Argv: []string{"bash", "-euo", "pipefail", "-c", "go build ./... && sh pack.sh"}}, "names ../, outside the work tree"},
		{"a script beside go build in a shell step", config.Step{Shell: "sh pack.sh && go build ./..."}, "names ../, outside the work tree"},
		{"go build in a comment of a script", config.Step{Argv: []string{"sh", "says-build.sh"}}, ""},
		{"go build to null in a script", config.Step{Argv: []string{"sh", "build-null.sh"}}, ""},
		{"go build under shell options", config.Step{Argv: []string{"bash", "-euo", "pipefail", "-c", "go build ./... && go vet ./..."}}, ""},
		{"go build of another directory", config.Step{Shell: "cd ../other && go build ./..."}, "names ../other, outside the work tree"},
		{"go build of a directory in a variable", config.Step{Shell: "go -C $D build ./..."}, "go build"},
		{"go build to null and a move", config.Step{Shell: "go build -o /dev/null ./... && mv sample ../"}, "names ../, outside the work tree"},
		{"go build with the shell's own words", config.Step{Argv: []string{"bash", "-c", "set -e; cd sub && go build ./... 2>&1 && go vet ./... && test -z \"$(gofmt -l .)\" && echo ok | tail -1"}}, ""},
		{"go build of a tree into a directory", config.Step{Argv: []string{"go", "build", "-o", "bin", "./..."}}, "go build writes files"},
		{"go build of a tree with -o=", config.Step{Argv: []string{"go", "build", "-o=bin/", "./..."}}, "go build writes files"},
		{"go build of this package", config.Step{Argv: []string{"go", "build"}}, "go build writes files"},
		{"go build to null", config.Step{Argv: []string{"go", "build", "-o", "/dev/null", "./cmd/x"}}, ""},
		{"go fix -diff", config.Step{Argv: []string{"go", "fix", "-diff", "./..."}}, ""},
		{"go generate", config.Step{Argv: []string{"go", "generate", "./..."}}, "go generate writes files"},
		{"gofmt -l", config.Step{Argv: []string{"gofmt", "-l", "."}}, ""},
		{"gofmt -w", config.Step{Argv: []string{"gofmt", "-w", "."}}, "rewrites files"},
		{"git", config.Step{Argv: []string{"git", "diff"}}, "has no .git"},
		{"redirect into the tree", config.Step{Argv: []string{"sh", "-c", "echo here >> out"}}, "writes out where it runs"},
		{"redirect to a device or a variable", config.Step{Shell: `echo x >/dev/null 2>&1; echo y > "$tmp"; echo z >&2`}, ""},
		{"nested graft", config.Step{Argv: []string{"graft", "test"}}, "places its own heavy work"},
		{"wrapped sudo", config.Step{Argv: []string{"env", "A=1", "sudo", "true"}}, "runs sudo"},
		{"docker by path", config.Step{Argv: []string{"/usr/bin/docker", "ps"}}, "runs docker"},
		{"long sh -c text", config.Step{Argv: []string{"sh", "-c", "echo " + strings.Repeat("x", 300)}}, ""},
		{"set -o before the script", config.Step{Argv: []string{"bash", "-o", "pipefail", "uses-docker.sh"}}, "(in uses-docker.sh)"},
		{"set -euo before the script", config.Step{Argv: []string{"bash", "-euo", "pipefail", "uses-docker.sh"}}, "(in uses-docker.sh)"},
		{"set +e before the script", config.Step{Argv: []string{"bash", "+e", "uses-docker.sh"}}, "(in uses-docker.sh)"},
		{"set -euo before sh -c", config.Step{Argv: []string{"bash", "-euo", "pipefail", "-c", "docker ps"}}, "runs docker"},
		{"options in one word with -c", config.Step{Argv: []string{"bash", "-euoc", "pipefail", "docker ps"}}, "runs docker"},
		{"curl in sh -c", config.Step{Argv: []string{"bash", "-ec", "curl -s x | wc -l"}}, "this machine's services or keys"},
		{"script with docker", config.Step{Argv: []string{"./uses-docker.sh"}}, "runs docker: containers run on this machine (in uses-docker.sh)"},
		{"bash script with docker", config.Step{Argv: []string{"bash", "uses-docker.sh"}}, "(in uses-docker.sh)"},
		{"wrapper found by command -v", config.Step{Shell: "$(command -v nice) bash uses-docker.sh"}, "(in uses-docker.sh)"},
		{"wrapper in a variable from command -v", config.Step{Shell: `T=$(command -v timeout); "$T" 5 ./uses-docker.sh`}, "(in uses-docker.sh)"},
		{"wrapper in a variable from command -v unquoted", config.Step{Shell: `T=$(command -v timeout); $T 5 ./uses-docker.sh`}, "(in uses-docker.sh)"},
		{"wrapper in a variable from command -v, a script that may go", config.Step{Shell: `T=$(command -v timeout); "$T" 5 ./says-docker.sh`}, ""},
		{"a script whose name a substitution gives", config.Step{Shell: `S=$(bash -c 'echo uses-docker.sh'); bash "$S"`}, "its name is known only when it runs"},
		{"a script whose name a substitution gives after a source", config.Step{Shell: `. ./says-docker.sh; S=$(cat name.txt); bash "$S"`}, "its name is known only when it runs"},
		{"docker in a comment", config.Step{Argv: []string{"sh", "says-docker.sh"}}, ""},
		{"a program, not a script", config.Step{Argv: []string{"./prog"}}, ""},
		{"sourced from the script's directory", config.Step{Argv: []string{"tools/sources.sh"}}, "runs graft: it places its own heavy work (in tools/lib.sh)"},
		{"recursive source chain", config.Step{Argv: []string{"sh", "tools/two-deep.sh"}}, "runs graft: it places its own heavy work (in tools/lib.sh)"},
		{"launched child checks absent git", config.Step{Argv: []string{"sh", "outer.sh"}}, "names .git, which the host's copy of the tree does not have (in child.sh)"},
		{"python checks .git", config.Step{Argv: []string{"python3", "probe-dir.py"}}, "names .git, which the host's copy of the tree does not have (in probe-dir.py)"},
		{"python calls absolute git", config.Step{Argv: []string{"/usr/bin/python3", "probe-absolute-git.py"}}, "runs git: the host's copy of the tree has no .git (in probe-absolute-git.py)"},
		{"launched script cycle", config.Step{Argv: []string{"sh", "cycle-a.sh"}}, ""},
		{"words glued by shell punctuation", config.Step{Shell: "true;docker ps"}, "runs docker"},
		{"a URL is no path", config.Step{Shell: "go test ./... -args -url=http://example.com/x"}, ""},
		{"sourced by a variable", config.Step{Argv: []string{"tools/sources-unknown.sh"}}, ""},
		{"adjacent words", config.Step{Shell: "env sudo true"}, "runs sudo"},
		{".git probe", config.Step{Shell: "if [ -d .git ]; then false; fi"}, "names .git, which the host's copy of the tree does not have"},
		{".gitignore is no .git", config.Step{Shell: "cat .gitignore"}, ""},
		{"go build in shell", config.Step{Shell: "cd sub && go build ./cmd/x"}, "go build writes files"},
		{"go -C test in shell", config.Step{Shell: "go -C sub test ./..."}, ""},
		{"go -C build in shell", config.Step{Shell: "go -C=sub build ./cmd/x"}, "go build writes files"},
		{"package path is not a command", config.Step{Shell: "go test -count=1 ./cmd/worker/"}, ""},
		{"glint package path is not a command", config.Step{Shell: "glint check ./cmd/worker/"}, "glint here"},
		{"worker command by path", config.Step{Shell: "./bin/worker run"}, "runs worker"},
		{"worker command", config.Step{Shell: "worker run"}, "runs worker"},
		{"quoted words retain main behavior", config.Step{Shell: `echo "not formatted, run graft fmt"`}, ""},
		{"graft command", config.Step{Shell: "graft fmt"}, "runs graft"},
		{"assignment before graft", config.Step{Shell: "x=1; graft fmt"}, "runs graft"},
		{"and before graft", config.Step{Shell: "foo && graft fmt"}, "runs graft"},
		{"echo git retains main behavior", config.Step{Shell: "echo git"}, "runs git"},
		{"printf docker retains main behavior", config.Step{Shell: "printf docker"}, "runs docker"},
		{"argv echo git retains main behavior", config.Step{Argv: []string{"echo", "git"}}, "runs git"},
		{"env docker", config.Step{Shell: "env A=1 docker ps"}, "runs docker"},
		{"timeout ssh", config.Step{Shell: "timeout 5 ssh pc true"}, "runs ssh"},
		{"xargs rsync", config.Step{Shell: "xargs -r rsync"}, "runs rsync"},
		{"xargs shell text from a here string", config.Step{Shell: "xargs sh -c <<< 'date > out.txt'"}, ""},
		{"xargs shell text from a here document", config.Step{Shell: "xargs -I% bash -c '%' <<EOF\ndate > out.txt\nEOF"}, ""},
		{"shell text from a here string", config.Step{Shell: "timeout 5 sh <<< 'date > out.txt'"}, "writes out.txt"},
		{"xargs inside a shell text", config.Step{Shell: "sh -c 'xargs echo' <<< 'date > out.txt'"}, ""},
		{"shell under xargs with a here string of data", config.Step{Shell: "xargs -n1 echo <<< 'a > b'"}, ""},
		{"go fix -diff in shell", config.Step{Shell: "go fix -diff ./... && go vet ./..."}, ""},
		{"go fix -diff redirected in shell", config.Step{Shell: "go fix -diff ./... > /dev/null 2>&1 & wait"}, ""},
		{"go fix -diff to a file of the tree in shell", config.Step{Shell: "go fix -diff ./... > fix.log"}, "writes fix.log where it runs"},
		{"go fix in shell", config.Step{Shell: "go fix ./... > fix.log"}, "go fix writes files"},
		{"go fix -diff=false in shell", config.Step{Shell: "go fix -diff=false ./..."}, "go fix writes files"},
		{"go fix -diff turned off in shell", config.Step{Shell: "go fix -diff -diff=false ./..."}, "go fix writes files"},
		{"go fix -diff and a variable in shell", config.Step{Shell: "go fix -diff $FLAGS ./..."}, "go fix writes files"},
		{"tee", config.Step{Shell: "go test ./... | tee -a test.log"}, "writes test.log where it runs"},
		{"tee to a device", config.Step{Shell: "go test ./... | tee /dev/stderr"}, ""},
		{"glint check --cpuprofile", config.Step{Argv: []string{"glint", "check", "--cpuprofile=cpu.out", "./..."}}, "writes a profile"},
		{"relative tool outside the tree", config.Step{Argv: []string{relTool}}, "names " + filepath.Join(bin, "hometool") + ", outside the work tree"},
		{"program outside the tree", config.Step{Argv: []string{"/opt/tool/run", "x"}}, "names /opt/tool/run, outside the work tree"},
		{"make", config.Step{Argv: []string{"make", "all"}}, "has no .git (in Makefile)"},
		{"tool under home", config.Step{Argv: []string{"hometool", "run"}}, "under the home directory the host hides"},
		{"home in shell", config.Step{Shell: "cat ~/.local/state/x"}, "names the home directory"},
		{"HOME variable", config.Step{Shell: "ls $HOME/x"}, "names the home directory"},
		{"path outside the tree", config.Step{Argv: []string{"sh", "/var/tmp/x.sh"}}, "names /var/tmp/x.sh, outside the work tree"},
		{"path outside the tree in shell", config.Step{Shell: "go test ./... -args /var/tmp/in"}, "names /var/tmp/in"},
		{"flag value outside the tree", config.Step{Argv: []string{"go", "vet", "-vettool=/opt/tool", "./..."}}, "names /opt/tool"},
		{"path in the tree", config.Step{Argv: []string{"sh", filepath.Join(root, "says-docker.sh")}}, ""},
		{"script up from the tree", config.Step{Argv: []string{"sh", relScript}}, "runs " + filepath.Join(other, "x.sh") + ", outside the work tree"},
		{"script up from the tree in shell", config.Step{Shell: "bash " + relScript}, "outside the work tree"},
		{"script up from a directory of the tree", config.Step{Shell: "cd tools && sh ../" + relScript}, "outside the work tree"},
		{"script up from the tree in a script", config.Step{Argv: []string{"sh", "calls-out.sh"}}, "outside the work tree, which the host does not have (in calls-out.sh)"},
		{"script up and back into the tree", config.Step{Shell: "cd tools && sh ../says-docker.sh"}, ""},
		{"system paths", config.Step{Shell: "cat /etc/os-release; /usr/bin/true"}, ""},
		{"awk comparison is no write", config.Step{Shell: "awk 'NR > 1 {n++} END {print n}' go.mod"}, ""},
		{"awk comparison in a condition", config.Step{Shell: `awk '{ if ($2 > 10) print $1 }' go.mod`}, ""},
		{"awk comparison in sh -c", config.Step{Argv: []string{"bash", "-c", "gawk 'NR > 1' go.mod | wc -l"}}, ""},
		{"awk comparison after a print", config.Step{Shell: "awk '{ print $1; if (NR > 1) n++ }' go.mod"}, ""},
		{"awk comparison after an escaped quote", config.Step{Shell: `awk '{ x = "a\"" } NR > 1' go.mod`}, ""},
		{"awk comparison of a name with print in it", config.Step{Shell: "awk 'blueprint > 1' go.mod"}, ""},
		{"awk print to a file", config.Step{Shell: `awk 'NR > 1 { print > "out.txt" }' go.mod`}, ""},
		{"awk printf to a file after a string", config.Step{Shell: `awk '{ printf "%s; {x}\n", $1 > "out.txt" }' go.mod`}, ""},
		{"awk print appended outside the tree", config.Step{Shell: `mawk '{ print >> "/var/tmp/o" }' go.mod`}, "/var/tmp/o"},
		{"a > of another program", config.Step{Shell: `parallel echo {} '>' out ::: a`}, ""},
		{"case pattern after an expansion", config.Step{Shell: `case "$u" in "${TMPDIR:-/tmp}"/*) echo tmp;; esac`}, ""},
		{"case pattern after an expansion in sh -c", config.Step{Argv: []string{"bash", "-c", `case "$u" in "${TMPDIR:-/tmp}"/*) echo t;; esac`}}, ""},
		{"word continued after a quote", config.Step{Shell: `ls "$d"/sub/x`}, ""},
		{"quoted path before a continuation", config.Step{Shell: `cat "/var/tmp"/x`}, "names /var/tmp"},
		{"path after a plain word", config.Step{Shell: `cat x:/var/tmp/y`}, "names /var/tmp/y"},
		{"install", config.Step{Install: &config.InstallStep{Path: "bin/x"}}, "install steps run on this machine"},
		{"service", config.Step{ServiceAction: "restart"}, "service steps run on this machine"},
		{"nested task", config.Step{Task: "other"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := r.boundStep(c.step, root, nil)
			if c.bound == "" && got != "" || c.bound != "" && !strings.Contains(got, c.bound) {
				t.Fatalf("boundStep = %q, want %q", got, c.bound)
			}
		})
	}
}

// TestBoundStepListedProgram: a program of the home directory that
// remote_heavy.programs names goes while the host has the same one.
func TestBoundStepListedProgram(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	tool := filepath.Join(home, "bin", "hometool")
	writeTestFile(t, tool, "#!/bin/sh\n")
	t.Setenv("PATH", filepath.Dir(tool)+string(os.PathListSeparator)+os.Getenv("PATH"))
	root := t.TempDir()
	step := config.Step{Argv: []string{"hometool", "run"}}
	bound := func(programs ...string) string {
		r := &Runner{Root: root, Config: &config.Config{}, Stderr: io.Discard, remoteHeavy: &config.RemoteHeavy{Host: "hostA", Programs: programs}}
		return r.boundStep(step, root, nil)
	}
	if got := bound("hometool"); !strings.Contains(got, "hometool here (") || !strings.Contains(got, "is not the one install copied to hostA (none)") {
		t.Errorf("no copy on the host: %q", got)
	}
	if err := recordHostCopy("hostA", tool, fmt.Sprintf("%x", sha256.Sum256([]byte("#!/bin/sh\n")))); err != nil {
		t.Fatal(err)
	}
	if got := bound("hometool"); got != "" {
		t.Errorf("the same copy on the host: %q, want it to go", got)
	}
	r := &Runner{Root: root, Config: &config.Config{}, Stderr: io.Discard, remoteHeavy: &config.RemoteHeavy{Host: "hostA", RunGit: []string{"run-git"}, Programs: []string{"hometool"}}}
	if !r.shouldRunGit(step.Argv, r.Root, nil) {
		t.Error("a listed program does not use run_git: it would run twice when it needs Git")
	}
	if got := bound("other"); !strings.Contains(got, "under the home directory the host hides") {
		t.Errorf("a program not listed: %q", got)
	}
	writeTestFile(t, tool, "#!/bin/sh\n# newer\n")
	if got := bound("hometool"); !strings.Contains(got, "is not the one install copied to hostA") {
		t.Errorf("another copy on the host: %q", got)
	}
}

// TestBoundStepTreeUnderHome: a program of a tree that lies under the home
// directory travels with the tree.
func TestBoundStepTreeUnderHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, "git", "projectA")
	writeTestFile(t, filepath.Join(root, "check.sh"), "#!/bin/sh\necho ok\n")
	r := &Runner{Root: root, Config: &config.Config{}, Stderr: io.Discard, remoteHeavy: &config.RemoteHeavy{Host: "hostA"}}
	if got := r.boundStep(config.Step{Argv: []string{"./check.sh"}}, root, nil); got != "" {
		t.Fatalf("boundStep = %q, want it to go", got)
	}
}

// TestLinkOutKeepsNonGoStepsHere: a worktree.link path that links out of the
// tree leads nowhere on the host, so a step that may use it stays here; go
// finds its modules there.
func TestLinkOutKeepsNonGoStepsHere(t *testing.T) {
	t.Setenv(pcTreesEnv, "")
	root, _ := linkedWorktree(t)
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "node_modules")); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Worktree: config.Worktree{Link: []config.WorktreeLink{{Key: []string{"package.json"}, Paths: []string{"node_modules"}}}}}
	r := &Runner{Root: root, Config: cfg, Stderr: io.Discard, remoteHeavy: &config.RemoteHeavy{Host: "hostA"}}
	npm := &config.Task{Run: []config.Step{{Argv: []string{"npm", "test"}}}}
	if got := r.boundTask(npm, root, nil); !strings.Contains(got, "node_modules: target is not the matching path") {
		t.Errorf("npm test: %q, want it here for node_modules", got)
	}
	cfg.GoRun.Remote = []string{"./cmd/check"}
	r.remoteHeavy.RunGit = []string{"rungit"}
	program := &config.Task{Run: []config.Step{{Argv: []string{"go", "run", "./cmd/check"}}}}
	if got := r.boundTask(program, root, nil); !strings.Contains(got, "node_modules: target is not the matching path") {
		t.Errorf("go run of a listed program: %q, want it here for node_modules", got)
	}
	gotest := &config.Task{Run: []config.Step{{Argv: []string{"go", "test", "./..."}}}}
	if got := r.boundTask(gotest, root, nil); got != "" {
		t.Errorf("go test: %q, want it to go", got)
	}
}

// TestExecHeavyWithoutProjectTreeStaysHere: a heavy exec whose tree is no
// project's work tree (a directory outside git, the home directory) runs
// here and never reaches the host, which would get a copy of the whole
// directory.
func TestExecHeavyWithoutProjectTreeStaysHere(t *testing.T) {
	for name, c := range map[string]struct {
		noTree bool
		home   bool
		why    string
	}{
		"outside git": {noTree: true, why: WhyNoTree},
		"home":        {home: true, why: WhyHomeTree},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			if c.home {
				t.Setenv("HOME", p.root)
			}
			var stdout, stderr bytes.Buffer
			r := p.runner(&config.Config{}, &stdout, &stderr)
			r.NoTree = c.noTree
			if err := r.Exec(context.Background(), p.root, []string{"sh", "-c", "echo ran-here"}, true, false); err != nil {
				t.Fatalf("exec: %v\n%s", err, &stderr)
			}
			if p.sent(t) != "" || p.admitted != 1 || stdout.String() != "ran-here\n" {
				t.Fatalf("sent %q, admitted %d, output %q; want it here only\n%s", p.sent(t), p.admitted, stdout.String(), &stderr)
			}
			if !strings.Contains(stderr.String(), c.why) {
				t.Errorf("exec does not say why it stays here (%q):\n%s", c.why, &stderr)
			}
		})
	}
}

func TestExecHeavyOutsideGoModulePlacement(t *testing.T) {
	for _, tc := range []struct {
		name       string
		command    []string
		setup      func(*testing.T, string, string)
		wantRemote bool
		why        string // {parent} is the directory above the module; "" is WhyNoTree
	}{
		{name: "module of a worker", command: []string{"go", "test", "./..."}, wantRemote: true, setup: func(t *testing.T, _, _ string) { t.Setenv("WORKER_JOB", "worker-123") }},
		{name: "module of a session inside home", command: []string{"go", "test", "./..."}, wantRemote: true, setup: func(t *testing.T, parent, _ string) { t.Setenv("HOME", parent) }},
		{name: "go vet module of a session", command: []string{"go", "vet", "./..."}, wantRemote: true},
		{name: "go -C of the same directory", command: []string{"go", "-C", ".", "test", "./..."}, wantRemote: true},
		{name: "go vet -C= of the same directory", command: []string{"go", "vet", "-C=.", "./..."}, wantRemote: true},
		{name: "go test -C of the same directory", command: []string{"go", "test", "-C", ".", "./..."}, wantRemote: true},
		{name: "cwd is home", why: "its directory is the home directory or holds it", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) { t.Setenv("HOME", cwd) }},
		{name: "cwd is home through a link", why: "its directory is the home directory or holds it", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, parent, cwd string) {
			link := filepath.Join(parent, "home-link")
			if err := os.Symlink(cwd, link); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", link)
		}},
		{name: "cwd holds home", why: "its directory is the home directory or holds it", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) {
			home := filepath.Join(cwd, "users", "me")
			if err := os.MkdirAll(home, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", home)
		}},
		{name: "env file in tree", why: "sub/.env may hold keys, passwords or tokens", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) { writeTestFile(t, filepath.Join(cwd, "sub", ".env"), "A=1\n") }},
		{name: "local env file in tree", why: ".env.local may hold keys, passwords or tokens", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) { writeTestFile(t, filepath.Join(cwd, ".env.local"), "A=1\n") }},
		{name: "no go.mod", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) { _ = os.Remove(filepath.Join(cwd, "go.mod")) }},
		{name: "no go.mod, a flag and a key file", command: []string{"go", "test", "-C", "sub", "./..."}, setup: func(t *testing.T, _, cwd string) {
			_ = os.Remove(filepath.Join(cwd, "go.mod"))
			writeTestFile(t, filepath.Join(cwd, ".env"), "A=1\n")
		}},
		{name: "subdirectory of a module", why: "the command runs in a subdirectory, not in its root {parent}", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, parent, cwd string) {
			if err := os.Rename(filepath.Join(cwd, "go.mod"), filepath.Join(parent, "go.mod")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "go.mod is a directory", why: "go.mod cannot be read (is a directory)", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) {
			_ = os.Remove(filepath.Join(cwd, "go.mod"))
			writeTestFile(t, filepath.Join(cwd, "go.mod", "x"), "x")
		}},
		{name: "go.mod with two errors", why: "go.mod does not parse: go.mod:1: unknown directive: one", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) {
			writeTestFile(t, filepath.Join(cwd, "go.mod"), "one x\ntwo x\n")
		}},
		{name: "go.work in the module", why: "go.work may make it part of a workspace", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) {
			writeTestFile(t, filepath.Join(cwd, "go.work"), "go 1.26\n")
		}},
		{name: "unreadable directory", why: "sub cannot be read (permission denied)", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) {
			writeTestFile(t, filepath.Join(cwd, "sub", "x"), "x")
			denyRead(t, filepath.Join(cwd, "sub"))
		}},
		{name: "unreadable source", why: "sample_test.go cannot be read (permission denied)", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) {
			denyRead(t, filepath.Join(cwd, "sample_test.go"))
		}},
		{name: "name with a line break", why: `"a\nb.env" may hold keys, passwords or tokens`, command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) {
			writeTestFile(t, filepath.Join(cwd, "a\nb.env"), "A=1\n")
		}},
		{name: "home is not found", why: "it may hold the home directory, which is not found (lstat {parent}/absent: no such file or directory)", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, parent, _ string) {
			t.Setenv("HOME", filepath.Join(parent, "absent"))
		}},
		{name: "GOWORK set empty", why: `GOWORK is "", not off`, command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, _ string) { t.Setenv("GOWORK", "") }},
		{name: "GOWORK off", command: []string{"go", "test", "./..."}, wantRemote: true, setup: func(t *testing.T, _, _ string) { t.Setenv("GOWORK", "off") }},
		{name: "go -C elsewhere build", command: []string{"go", "-C", "/elsewhere", "build", "./..."}},
		{name: "go.work above", why: "../go.work may make it part of a workspace", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, parent, _ string) {
			writeTestFile(t, filepath.Join(parent, "go.work"), "go 1.26\n")
		}},
		{name: "link inside the tree", command: []string{"go", "test", "./..."}, wantRemote: true, setup: func(t *testing.T, _, cwd string) {
			writeTestLink(t, "sample_test.go", filepath.Join(cwd, "linked.txt"))
		}},
		{name: "link out of the tree", why: "the link linked.txt leads out of the module to {parent}", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, parent, cwd string) {
			writeTestFile(t, filepath.Join(parent, "data.txt"), "x")
			writeTestLink(t, "../data.txt", filepath.Join(cwd, "linked.txt"))
		}},
		{name: "absolute link into the tree", why: "the link linked.txt names the absolute path {parent}/copy/sample_test.go", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) {
			writeTestLink(t, filepath.Join(cwd, "sample_test.go"), filepath.Join(cwd, "linked.txt"))
		}},
		{name: "link to nothing", why: "the link linked.txt does not lead to a file: absent.txt", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) {
			writeTestLink(t, "absent.txt", filepath.Join(cwd, "linked.txt"))
		}},
		{name: "root out entry", why: "out at its root is not copied to the host", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) {
			if err := os.Mkdir(filepath.Join(cwd, "out"), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "root pc-out entry", why: "pc-out at its root is not copied to the host", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) {
			if err := os.Mkdir(filepath.Join(cwd, "pc-out"), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "too many tree entries", why: "it has more than 3 files and directories", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) {
			old := outsideGoMaxEntries
			outsideGoMaxEntries = 3
			t.Cleanup(func() { outsideGoMaxEntries = old })
			for i := range 2 {
				writeTestFile(t, filepath.Join(cwd, "extra", string(rune('a'+i))), "x")
			}
		}},
		{name: "too large tree", why: "its files take more than 1 MiB", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) {
			old := outsideGoMaxBytes
			outsideGoMaxBytes = 1 << 20
			t.Cleanup(func() { outsideGoMaxBytes = old })
			writeTestFile(t, filepath.Join(cwd, "large.txt"), strings.Repeat("x", 1<<20))
		}},
		{name: "local replace", why: "go.mod replaces example.com/dep with the directory ../x", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) {
			writeTestFile(t, filepath.Join(cwd, "go.mod"), "module sample\n\ngo 1.26\n\nreplace example.com/dep => ../x\n")
		}},
		{name: "local replace of the parent", why: "go.mod replaces example.com/dep with the directory ..", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) {
			writeTestFile(t, filepath.Join(cwd, "go.mod"), "module sample\n\ngo 1.26\n\nreplace example.com/dep => ..\n")
		}},
		{name: "replace inside the module", why: "go.mod replaces example.com/dep with the directory ./dep", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) {
			writeTestFile(t, filepath.Join(cwd, "go.mod"), "module sample\n\ngo 1.26\n\nreplace example.com/dep => ./dep\n")
		}},
		{name: "replace by an absolute path", why: "go.mod replaces example.com/dep with the directory {parent}/dep", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, parent, cwd string) {
			writeTestFile(t, filepath.Join(cwd, "go.mod"), "module sample\n\ngo 1.26\n\nreplace example.com/dep => "+parent+"/dep\n")
		}},
		{name: "replace by a version", command: []string{"go", "test", "./..."}, wantRemote: true, setup: func(t *testing.T, _, cwd string) {
			writeTestFile(t, filepath.Join(cwd, "go.mod"), "module sample\n\ngo 1.26\n\nreplace example.com/dep => example.com/fork v1.0.0\n")
		}},
		{name: "modfile word", why: "-modfile names another go.mod", command: []string{"go", "test", "-modfile", "alt.mod", "./..."}},
		{name: "modfile with two dashes", why: "--modfile names another go.mod", command: []string{"go", "test", "--modfile=../alt.mod", "./..."}},
		{name: "go test -C", why: "-C runs go in another directory", command: []string{"go", "test", "-C", "sub", "./..."}},
		{name: "go test -C above", why: "-C runs go in another directory", command: []string{"go", "test", "-C", "..", "./..."}},
		{name: "go vet -C=", why: "-C runs go in another directory", command: []string{"go", "vet", "-C=sub", "./..."}},
		{name: "package above", why: "../other/... is above the module", command: []string{"go", "test", "../other/..."}},
		{name: "package of the parent", why: ".. is above the module", command: []string{"go", "vet", ".."}},
		{name: "socket-like entry", why: "pipe is no regular file", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) {
			if err := syscall.Mkfifo(filepath.Join(cwd, "pipe"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "key file", why: "conf/Server.PEM may hold keys, passwords or tokens", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) { writeTestFile(t, filepath.Join(cwd, "conf", "Server.PEM"), "x") }},
		{name: "named env file", why: "prod.env may hold keys, passwords or tokens", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) { writeTestFile(t, filepath.Join(cwd, "prod.env"), "A=1\n") }},
		{name: "credentials file", why: "credentials.json may hold keys, passwords or tokens", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) { writeTestFile(t, filepath.Join(cwd, "credentials.json"), "{}") }},
		{name: "netrc", why: ".netrc may hold keys, passwords or tokens", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) { writeTestFile(t, filepath.Join(cwd, ".netrc"), "x") }},
		{name: "nested repository", why: "nested/.git may hold keys, passwords or tokens", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) {
			writeTestFile(t, filepath.Join(cwd, "nested", ".git", "config"), "x")
		}},
		{name: "example env file", command: []string{"go", "test", "./..."}, wantRemote: true, setup: func(t *testing.T, _, cwd string) { writeTestFile(t, filepath.Join(cwd, ".env.example"), "A=\n") }},
		{name: "test reads above the module", why: "sub/above_test.go names {parent}/shared/data.txt, which the host does not have", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, parent, cwd string) {
			writeTestFile(t, filepath.Join(cwd, "sub", "above_test.go"), "package sub\n\nvar file = \"../../shared/data.txt\"\n")
			writeTestFile(t, filepath.Join(parent, "shared", "data.txt"), "x")
		}},
		{name: "test joins a path above the module", why: "sub/above_test.go names {parent}/data.txt, which the host does not have", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, parent, cwd string) {
			writeTestFile(t, filepath.Join(cwd, "sub", "above_test.go"), "package sub\n\nimport \"path/filepath\"\n\nvar file = filepath.Join(\"..\", \"..\", \"data.txt\")\n")
			writeTestFile(t, filepath.Join(parent, "data.txt"), "x")
		}},
		{name: "test opens the parent of the module", why: "above_test.go names {parent}, which the host does not have", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, cwd string) {
			writeTestFile(t, filepath.Join(cwd, "above_test.go"), "package sample\n\nimport \"path/filepath\"\n\nvar root, err = filepath.Abs(\"..\")\n")
		}},
		{name: "test compares with the parent", command: []string{"go", "test", "./..."}, wantRemote: true, setup: func(t *testing.T, _, cwd string) {
			writeTestFile(t, filepath.Join(cwd, "above_test.go"), "package sample\n\nimport \"strings\"\n\nfunc up(p string) bool { return p == \"..\" || strings.HasPrefix(p, \"../\") }\n")
		}},
		{name: "test globs above the module", why: "sub/above_test.go names {parent}/shared/data.json, which the host does not have", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, parent, cwd string) {
			writeTestFile(t, filepath.Join(cwd, "sub", "above_test.go"), "package sub\n\nimport \"path/filepath\"\n\nvar files, err = filepath.Glob(\"../../shared/*.json\")\n")
			writeTestFile(t, filepath.Join(parent, "shared", "data.json"), "x")
		}},
		{name: "test globs above the module and finds nothing", command: []string{"go", "test", "./..."}, wantRemote: true, setup: func(t *testing.T, parent, cwd string) {
			writeTestFile(t, filepath.Join(cwd, "sub", "above_test.go"), "package sub\n\nimport \"path/filepath\"\n\nvar files, err = filepath.Glob(\"../../shared/*.txt\")\n")
			writeTestFile(t, filepath.Join(parent, "shared", "data.json"), "x")
		}},
		{name: "test formats a path above the module", why: "sub/above_test.go names {parent}/shared/data.json, which the host does not have", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, parent, cwd string) {
			writeTestFile(t, filepath.Join(cwd, "sub", "above_test.go"), "package sub\n\nimport \"fmt\"\n\nfunc file(n string) string { return fmt.Sprintf(\"../../shared/%s.json\", n) }\n")
			writeTestFile(t, filepath.Join(parent, "shared", "data.json"), "x")
		}},
		{name: "test joins a path above to its source's directory", why: "sub/above_test.go names {parent}/shared/data.json, which the host does not have", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, parent, cwd string) {
			writeTestFile(t, filepath.Join(cwd, "sub", "above_test.go"), "package sub\n\nimport \"path/filepath\"\n\nfunc file(me string) string { return filepath.Join(filepath.Dir(me), \"..\", \"..\", \"shared\", \"data.json\") }\n")
			writeTestFile(t, filepath.Join(parent, "shared", "data.json"), "x")
		}},
		{name: "test joins a path inside to its source's directory", command: []string{"go", "test", "./..."}, wantRemote: true, setup: func(t *testing.T, parent, cwd string) {
			writeTestFile(t, filepath.Join(cwd, "sub", "above_test.go"), "package sub\n\nimport \"path/filepath\"\n\nfunc file(me string) string { return filepath.Join(filepath.Dir(me), \"..\", \"shared\", \"data.json\") }\n")
			writeTestFile(t, filepath.Join(parent, "shared", "data.json"), "x")
		}},
		{name: "link leaves the tree and returns", why: "the link linked.txt leads out of the module to {parent}", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, parent, cwd string) {
			writeTestLink(t, "copy/sample_test.go", filepath.Join(parent, "hop"))
			writeTestLink(t, "../hop", filepath.Join(cwd, "linked.txt"))
		}},
		{name: "link names the tree from above", why: "the link linked.txt leads out of the module to {parent}", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, parent, cwd string) {
			writeTestLink(t, "../copy/sample_test.go", filepath.Join(cwd, "linked.txt"))
		}},
		{name: "link through a linked directory", command: []string{"go", "test", "./..."}, wantRemote: true, setup: func(t *testing.T, parent, cwd string) {
			writeTestFile(t, filepath.Join(cwd, "sub", "data.txt"), "x")
			writeTestLink(t, "sub", filepath.Join(cwd, "dir"))
			writeTestLink(t, "dir/data.txt", filepath.Join(cwd, "linked.txt"))
		}},
		{name: "test names an absent file above the module", command: []string{"go", "test", "./..."}, wantRemote: true, setup: func(t *testing.T, _, cwd string) {
			writeTestFile(t, filepath.Join(cwd, "sub", "above_test.go"), "package sub\n\nvar file = \"../../shared/data.txt\"\n")
		}},
		{name: "test joins a path above its own directory", command: []string{"go", "test", "./..."}, wantRemote: true, setup: func(t *testing.T, _, cwd string) {
			writeTestFile(t, filepath.Join(cwd, "above_test.go"), "package sample\n\nimport \"path/filepath\"\n\nfunc up(run string) string { return filepath.Join(run, \"../..\") }\n")
		}},
		{name: "test reads inside the module", command: []string{"go", "test", "./..."}, wantRemote: true, setup: func(t *testing.T, _, cwd string) {
			writeTestFile(t, filepath.Join(cwd, "sub", "in_test.go"), "package sub\n\nvar file, all = \"../testdata/x\", []string{\"./...\"}\n")
		}},
		{name: "vet of a test that reads above", command: []string{"go", "vet", "./..."}, wantRemote: true, setup: func(t *testing.T, parent, cwd string) {
			writeTestFile(t, filepath.Join(cwd, "above_test.go"), "package sample\n\nvar file = \"../data.txt\"\n")
			writeTestFile(t, filepath.Join(parent, "data.txt"), "x")
		}},
		{name: "modfile flag", why: "-modfile names another go.mod", command: []string{"go", "test", "-modfile=alt.mod", "./..."}},
		{name: "GOFLAGS modfile", why: "GOFLAGS has -modfile", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, _ string) { t.Setenv("GOFLAGS", "-modfile=alt.mod") }},
		{name: "GOWORK enabled", why: "GOWORK is /some/work/go.work, not off", command: []string{"go", "test", "./..."}, setup: func(t *testing.T, _, _ string) { t.Setenv("GOWORK", "/some/work/go.work") }},
		{name: "shell command", command: []string{"sh", "-c", "go test ./..."}},
		{name: "go build", command: []string{"go", "build", "./..."}},
		{name: "go -C elsewhere", why: "-C runs go in another directory", command: []string{"go", "-C", "/elsewhere", "test", "./..."}},
		{name: "go --C elsewhere", why: "-C runs go in another directory", command: []string{"go", "--C", "/elsewhere", "test", "./..."}},
		{name: "go --C= elsewhere", why: "-C runs go in another directory", command: []string{"go", "--C=/elsewhere", "test", "./..."}},
		{name: "go -C= elsewhere", why: "-C runs go in another directory", command: []string{"go", "-C=/elsewhere", "test", "./..."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetStatsWorkerJobAfterTest(t)
			p := newPCFirst(t)
			stubGoTest(t)
			t.Setenv(stats.EnvWorkerJob, "")
			parent := t.TempDir()
			cwd := filepath.Join(parent, "copy")
			if err := os.MkdirAll(cwd, 0o755); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(cwd, "go.mod"), "module sample\n\ngo 1.26\n")
			writeTestFile(t, filepath.Join(cwd, "sample_test.go"), "package sample\nimport \"testing\"\nfunc TestSample(t *testing.T) {}\n")
			t.Setenv("WORKER_JOB", "")
			unsetTestEnv(t, "GOWORK")
			unsetTestEnv(t, "GOFLAGS")
			if tc.setup != nil {
				tc.setup(t, parent, cwd)
			}
			if err := stats.StartRun(); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			r := p.runner(&config.Config{}, &stdout, &stderr)
			r.Root, r.NoTree = cwd, true
			if tc.wantRemote {
				if err := r.Exec(context.Background(), cwd, tc.command, true, false); err != nil {
					t.Fatalf("exec: %v\n%s", err, stderr.String())
				}
				sent := p.sent(t)
				if !strings.Contains(stderr.String(), "only this directory is sent") {
					t.Errorf("the run does not say what is sent:\n%s", stderr.String())
				}
				// The stub knows go test and go vet; go -C goes to the real go.
				if out := stdout.String(); !strings.Contains(out, "stub-go "+tc.command[1]) && !strings.Contains(out, "ok  \tsample") {
					t.Errorf("the step did not run: %q", stdout.String())
				}
				if !strings.Contains(sent, cwd) || !strings.Contains(sent, strings.Join(tc.command, " ")) || p.admitted != 0 {
					t.Fatalf("sent %q, admitted %d; want host tree %q\n%s", sent, p.admitted, cwd, stderr.String())
				}
			} else {
				task := &config.Task{Run: []config.Step{{Argv: tc.command}}}
				remote, why, err := r.placeHeavy(context.Background(), ExecTask, task, cwd, nil)
				want := WhyNoTree
				if tc.why != "" {
					want = "it runs outside a git work tree, and its Go module is not sent to the host: " + strings.ReplaceAll(tc.why, "{parent}", parent)
				}
				if err != nil || remote || why != want || p.sent(t) != "" {
					t.Fatalf("placement = (%v, %q, %v), sent %q; want here with %q\n%s", remote, why, err, p.sent(t), want, stderr.String())
				}
				if !strings.Contains(stderr.String(), "graft: exec: heavy, on this machine: "+want+"\n") {
					t.Errorf("the run does not say %q:\n%s", want, stderr.String())
				}
			}
		})
	}
}

// TestOutsideGoOwnDir: a directory of another user, and one that is gone, are
// not sent, and the reason says which it is.
func TestOutsideGoOwnDir(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if got := outsideGoOwnDir(t.TempDir()); got != "" {
		t.Errorf("own directory kept here: %q", got)
	}
	if got, want := outsideGoOwnDir(filepath.Join(t.TempDir(), "gone")), "its directory cannot be read (no such file or directory)"; got != want {
		t.Errorf("absent directory: %q, want %q", got, want)
	}
	if os.Geteuid() == 0 {
		t.Skip("root owns the system directories")
	}
	if got, want := outsideGoOwnDir("/usr"), "its directory belongs to another user"; got != want {
		t.Errorf("/usr: %q, want %q", got, want)
	}
}

// TestOutsideGoKeeps: every name under which tools keep keys stays here in any
// case; a source or a page about them, or an example, goes.
func TestOutsideGoKeeps(t *testing.T) {
	for _, name := range []string{
		".env", ".env.local", ".env-prod", "env.local", "Prod.ENV", ".envrc", ".git",
		"server.pem", "Server.KEY", "id_rsa", "ID_ECDSA", "id_dsa", "id_ed25519", "a.jks", "a.keystore", "a.p8", "a.ppk", "a.kdbx",
		".netrc", ".npmrc", ".pypirc", ".pgpass", ".htpasswd", ".git-credentials", ".vault-token", ".docker", ".aws",
		"credentials", "credentials.json", "token", "token.txt", "secrets.yaml", "secret.json", "client_secret_123.json",
		"credentials.csv", "credentials.enc", "credentials.db", "secret.properties", "secrets.yaml.bak", "password.txt", "id_ecdsa_work",
		"service-account.json", "application_default_credentials.json", "kubeconfig", "terraform.tfstate", "prod.tfvars",
		"credentials.py", "secret.sh", "Secrets.py", "token.sh", "passwords.py",
	} {
		if !outsideGoKeeps(name, false) {
			t.Errorf("%s would be sent", name)
		}
	}
	for _, name := range []string{"secret.go", "secrets_test.go", "credentials.md", "tokenizer.go", "token.go", "tokenizer.py", "check_secrets.sh", "test_credentials.py", "token.ts", ".env.example", "environment.go", "id_rsa.pub", "data.json", "keys.go", ".gitignore"} {
		if outsideGoKeeps(name, false) {
			t.Errorf("%s keeps the tree here", name)
		}
	}
	for name, want := range map[string]bool{"secretmask": false, "secrets": false, "admin-token": false, ".git": true, ".aws": true, "credentials": true} {
		if outsideGoKeeps(name, true) != want {
			t.Errorf("directory %s kept here = %t, want %t", name, !want, want)
		}
	}
}

// Tests that change WORKER_JOB model a fresh graft process. Restore the stats
// snapshot after t.Setenv has restored the parent environment.
func resetStatsWorkerJobAfterTest(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		if err := stats.StartRun(); err != nil {
			t.Errorf("restore stats worker job: %v", err)
		}
	})
}

// denyRead takes the read right to path from the user until the test ends.
func denyRead(t *testing.T, path string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(path, 0o700); err != nil {
			t.Errorf("restore the rights to %s: %v", path, err)
		}
	})
}

func writeTestLink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

func unsetTestEnv(t *testing.T, key string) {
	t.Helper()
	value, set := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unset %s: %v", key, err)
	}
	t.Cleanup(func() {
		if set {
			_ = os.Setenv(key, value)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}

func TestExecHeavyOutsideGoModuleWriteComesBack(t *testing.T) {
	resetStatsWorkerJobAfterTest(t)
	p := newPCFirst(t)
	setPCFirstRemoteRun(t, []string{"bash", p.snapshotRun, "--tree", "{root}", "--"})
	t.Setenv(stats.EnvWorkerJob, "")
	tmp := t.TempDir()
	if err := os.Chmod(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	cwd := filepath.Join(tmp, "copy")
	if err := os.Mkdir(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(cwd, "go.mod"), "module sample\n\ngo 1.26\n")
	writeTestFile(t, filepath.Join(cwd, "sample_test.go"), `package sample
import (
	"os"
	"testing"
)
func TestWrite(t *testing.T) {
	f, err := os.OpenFile("output.txt", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil { t.Fatal(err) }
	if _, err := f.WriteString("run\n"); err != nil { t.Fatal(err) }
	if err := f.Close(); err != nil { t.Fatal(err) }
}
`)
	t.Setenv("TMPDIR", tmp)
	t.Setenv("WORKER_JOB", "worker-123")
	unsetTestEnv(t, "GOWORK")
	unsetTestEnv(t, "GOFLAGS")
	if err := stats.StartRun(); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	r := p.runner(&config.Config{}, &stdout, &stderr)
	r.Root, r.NoTree = cwd, true
	err := r.Exec(context.Background(), cwd, []string{"go", "test", "-count=1", "./..."}, true, false)
	if err != nil {
		t.Fatalf("exec: %v\n%s", err, stderr.String())
	}
	if got := p.sent(t); !strings.Contains(got, "go test -count=1 ./...") || p.admitted != 0 || !strings.Contains(stderr.String(), "returned 1 path: output.txt") {
		t.Fatalf("sent %q, admitted %d; want a single host run\n%s", got, p.admitted, stderr.String())
	}
	if data, err := os.ReadFile(filepath.Join(cwd, "output.txt")); err != nil || string(data) != "run\n" {
		t.Fatalf("returned output = %q, %v\n%s", data, err, stderr.String())
	}
}
