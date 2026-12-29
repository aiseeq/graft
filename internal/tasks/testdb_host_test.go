package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/testdb"
)

// hostPort is the port the stand-in ssh of remote_heavy.test_db says the
// server it brought up on the host listens on.
const hostPort = "54321"
const hostSocket = "/tmp"

// hostDSN is the DSN the stand-in graft of the host gives its step: the
// server on the port it got, at the host's 127.0.0.1.
const hostDSN = "postgres://projecta@127.0.0.1:" + hostPort + "/projecta_test"

// testDBHost makes the user's remote_heavy of p bring the test database
// server up with a stand-in ssh (test_db), run as given, and returns the
// file the stand-in writes: its arguments on the first line, then what it
// got on stdin, adding a line to that file's .asks each time; it answers as
// fail says. A graft standing in for the host's is put on PATH:
// it takes graft exec --test-db --, refuses to run before the server
// is up, and runs the rest with the DSN of the port it got in TEST_DB_DSN,
// noting the tree root.
func testDBHost(t *testing.T, p *pcFirst, run string, fail hostFailure) string {
	t.Helper()
	t.Setenv(TestDBSocketEnv, "") // the test's own graft may be a step on a host
	state := t.TempDir()
	server, ssh := filepath.Join(state, "server"), filepath.Join(state, "ssh.sh")
	answer := map[hostFailure]string{
		hostUp:        "echo 'graft: creating test-db' >&2\nif grep -q '\"socket\":true' '" + server + "'; then echo " + hostSocket + "; else echo " + hostPort + "; fi",
		hostFails:     "echo 'docker: cannot connect to the docker daemon' >&2\nexit 1",
		hostNoPort:    "echo started",
		hostHangs:     "exec sleep 5",
		hostBadSocket: "echo relative",
	}[fail]
	writeTestFile(t, ssh, "echo asked >> '"+server+".asks'\necho \"$*\" > '"+server+"'\ncat >> '"+server+"'\n"+answer+"\n")
	writeTestFile(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "graft", "config.yaml"),
		"remote_heavy: {host: hostA, up: [/bin/true], run: "+run+", threads: 4, when: always, test_db: [sh, '"+ssh+"', hostA, graft, testdb, server]}\n")
	bin := t.TempDir()
	writeTestFile(t, filepath.Join(bin, "graft"), `#!/bin/sh
[ "$1 $2 $3" = "exec --test-db --" ] || { echo "host graft: unexpected $*" >&2; exit 2; }
[ -s '`+server+`' ] || { echo "host graft: no server brought up" >&2; exit 2; }
shift 3
echo "host graft: tree $GRAFT_TREE_ROOT, from $GRAFT_HEAVY_ORIGIN" >&2
if [ -n "$`+TestDBSocketEnv+`" ]; then TEST_DB_DSN="postgres://`+testDBConfig().TestDB.User+`@/`+testDBConfig().TestDB.Database+`?host=$`+TestDBSocketEnv+`"; else TEST_DB_DSN="postgres://`+testDBConfig().TestDB.User+`@127.0.0.1:$`+TestDBPortEnv+`/`+testDBConfig().TestDB.Database+`"; fi
export TEST_DB_DSN
exec "$@"
`)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return server
}

// hostFailure is how the stand-in ssh of testDBHost answers.
type hostFailure int

const (
	hostUp        hostFailure = iota // prints hostPort
	hostFails                        // fails as a host whose docker does not answer
	hostNoPort                       // exits 0 printing no port
	hostHangs                        // does not answer, as an ssh whose host went away
	hostBadSocket                    // prints a non-absolute socket directory
)

// testDBPassword is the synthetic password of testDBConfig, built so it
// reads as no secret.
var testDBPassword = "syn" + "thetic-pw"

func testDBConfig() *config.Config {
	return &config.Config{
		TestDB: &config.TestDB{Image: "postgres:16-alpine", Container: "projecta-test", DSNVar: "TEST_DB_DSN", Port: 5432,
			Database: "projecta_test", User: "projecta", Password: testDBPassword, Settings: []string{"fsync=off"}},
		Tasks: map[string]*config.Task{
			"itest": {Heavy: true, TestDB: true, Run: []config.Step{{Argv: []string{"sh", "-c", `echo "dsn=$TEST_DB_DSN"`}, Source: "itest"}}},
		},
	}
}

var errBroughtUpHere = errors.New("the test database was brought up here")

// TestTestDBTaskGoesToHost: with remote_heavy's test_db under when: always,
// a test_db task and graft exec --heavy --test-db bring the server up on the
// host with that command before run, outside it, the server part of test_db
// on its stdin and the password not among its arguments; their step goes to
// the host under a graft there, with the tree's root and the port the
// command printed, and sees the DSN of that port; nothing is brought up here.
// A socket database uses its directory only when the command asks for it.
func TestTestDBTaskGoesToHost(t *testing.T) {
	for _, name := range []string{"task", "exec", "socket", "socket port fallback", "remote: true", "no database"} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			run := "[sh, '" + p.run + "', --tree, '{root}', '--socket-dir={test_db}', --]"
			if name == "socket port fallback" {
				run = "[sh, '" + p.run + "', --tree, '{root}', --]"
			}
			server := testDBHost(t, p, run, hostUp)
			var stdout, stderr bytes.Buffer
			cfg, port := testDBConfig(), 5432
			if name == "no database" {
				cfg.Tasks["itest"].TestDB = false
			}
			if name == "socket" || name == "socket port fallback" {
				cfg.TestDB.Socket, cfg.TestDB.SocketDir, cfg.TestDB.Port = true, "/c/s", 0
				if name == "socket" || name == "socket port fallback" {
					port = 0
				}
			}
			if name == "socket" {
				writeSocketRun(t, p)
			}
			if name == "remote: true" {
				cfg.TestDB.Remote = new(true)
			}
			r := p.runner(cfg, &stdout, &stderr)
			r.TestDB = func(context.Context) (TestDB, error) { return TestDB{}, errBroughtUpHere }
			var err error
			if name == "exec" {
				err = r.Exec(context.Background(), p.root, []string{"sh", "-c", `echo "dsn=$TEST_DB_DSN"`}, true, true)
			} else {
				err = r.Run(context.Background(), "itest", nil)
			}
			if err != nil {
				t.Fatalf("%s: %v\n%s", name, err, stderr.String())
			}
			wantDSN := hostDSN
			if name == "socket" {
				wantDSN = strings.Replace(hostDSN, "127.0.0.1:"+hostPort, "", 1) + "?host=" + hostSocket
			} else if name == "no database" {
				wantDSN = ""
			}
			if stdout.String() != "dsn="+wantDSN+"\n" {
				t.Fatalf("step output %q, want the DSN of the host's server\n%s", stdout.String(), stderr.String())
			}
			sent := p.sent(t)
			wantExec := "graft exec -- sh -c"
			if name != "no database" {
				wantExec = "graft exec --test-db -- sh -c"
			}
			if (name != "no database" && (!strings.Contains(sent, wantExec) || !strings.Contains(sent, TreeRootEnv+"="+p.root))) || strings.Contains(sent, testDBPassword) || p.admitted != 0 {
				t.Fatalf("sent %q, admitted here %d: want the step under the host's graft with the tree root, not here\n%s", sent, p.admitted, stderr.String())
			}
			if name == "socket" && (!strings.Contains(sent, TestDBSocketEnv+"="+hostSocket) || !strings.Contains(sent, "--socket-dir="+hostSocket)) {
				t.Fatalf("sent %q: want the socket directory in env and command", sent)
			} else if name != "socket" && name != "no database" && (!strings.Contains(sent, TestDBPortEnv+"="+hostPort) || strings.Contains(sent, "--socket-dir") || strings.Contains(sent, "{test_db}")) {
				t.Fatalf("sent %q: want the original port path", sent)
			} else if name == "no database" && (strings.Contains(sent, "--socket-dir") || strings.Contains(sent, "{test_db}") || strings.Contains(sent, TestDBPortEnv+"=") || strings.Contains(sent, TestDBSocketEnv+"=")) {
				t.Fatalf("sent %q: want the socket directory word dropped without a test database", sent)
			}
			if name == "no database" {
				if _, err := os.Stat(server); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("test database server was requested without a test database: %v", err)
				}
				return
			}
			args, input, _ := strings.Cut(readTestFile(t, server), "\n")
			if args != "hostA graft testdb server" {
				t.Errorf("remote_heavy.test_db got %q, want its own arguments only", args)
			}
			container := cfg.TestDB.Container
			if name != "socket" && cfg.TestDB.Socket {
				container += "-port"
			}
			var got struct {
				Image, Container, Database, User, Password string
				Port                                       int
				Socket                                     bool `json:"socket"`
				FreePort                                   bool `json:"free_port"`
				Settings                                   []string
			}
			if name == "socket port fallback" && strings.Contains(input, `"socket"`) {
				t.Errorf("legacy port server JSON gained a socket field: %s", input)
			}
			if err := json.Unmarshal([]byte(input), &got); err != nil || got.Image != "postgres:16-alpine" || got.Container != container ||
				got.Port != port || got.FreePort != (name == "socket port fallback") || got.Socket != (name == "socket") || got.Database != cfg.TestDB.Database || got.User != cfg.TestDB.User || got.Password != testDBPassword ||
				len(got.Settings) != 1 || got.Settings[0] != "fsync=off" {
				t.Errorf("remote_heavy.test_db stdin %q (%v), want the server part of test_db", input, err)
			}
			if !strings.Contains(stderr.String(), "graft: creating test-db\n") || !strings.Contains(stderr.String(), "host graft: tree "+p.root+", from host") {
				t.Errorf("the server's progress or the host graft's root and origin missing:\n%s", stderr.String())
			}
		})
	}
}

// TestHostTestDBGetsWorktreeSources: the copy of the tree on the host has no
// git, so the step takes along the migration sets of every work tree here, and
// none when a tree does not say which set it uses.
func TestHostTestDBGetsWorktreeSources(t *testing.T) {
	p := newPCFirst(t)
	testDBHost(t, p, "[sh, '"+p.run+"', --tree, '{root}', --]", hostUp)
	cfg := testDBConfig()
	cfg.TestDB.Database, cfg.TestDB.Migrations = "projecta_test_source", "migrations"
	linked := filepath.Join(t.TempDir(), "linked")
	gittest.Run(t, p.root, "init", "-q")
	gittest.Run(t, p.root, "commit", "--allow-empty", "-m", "PROJ-123")
	gittest.Run(t, p.root, "worktree", "add", "--detach", linked)
	var want []string
	for _, tree := range []string{p.root, linked} {
		if err := os.Mkdir(filepath.Join(tree, "migrations"), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(tree, "migrations", "1.sql"), "-- "+tree)
		source, err := testdb.SourceFor(cfg.TestDB, tree)
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, source)
	}
	slices.Sort(want)
	run := func() string {
		t.Helper()
		if err := os.RemoveAll(p.calls); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		if err := p.runner(cfg, &stdout, &stderr).Run(context.Background(), "itest", nil); err != nil {
			t.Fatalf("%v\n%s", err, stderr.String())
		}
		return p.sent(t)
	}
	if sent := run(); !strings.Contains(sent, TestDBSourcesEnv+"="+strings.Join(want, ",")+" ") {
		t.Errorf("sent %q, want the sources %v", sent, want)
	}
	if err := os.RemoveAll(filepath.Join(linked, "migrations")); err != nil {
		t.Fatal(err)
	}
	if sent := run(); strings.Contains(sent, TestDBSourcesEnv) {
		t.Errorf("sent %q, want no sources when a tree has no migrations", sent)
	}
}

func TestHostTestDBPlaceholderLeavesTaskEnvAlone(t *testing.T) {
	p := newPCFirst(t)
	run := "[sh, '" + p.run + "', --tree, '{root}', '{test_db}', --]"
	writeSocketRun(t, p)
	server := testDBHost(t, p, run, hostUp)
	cfg := testDBConfig()
	cfg.TestDB.Socket = true
	cfg.Tasks["itest"].Run[0].Argv = []string{"sh", "-c", "echo $LITERAL"}
	cfg.Tasks["itest"].Env = map[string]string{"LITERAL": "x{test_db}y"}
	var stdout, stderr bytes.Buffer
	r := p.runner(cfg, &stdout, &stderr)
	if err := r.Run(t.Context(), "itest", nil); err != nil {
		t.Fatalf("run: %v\n%s", err, stderr.String())
	}
	if stdout.String() != "x{test_db}y\n" {
		t.Fatalf("step output %q, want the literal task variable\n%s", stdout.String(), stderr.String())
	}
	if !strings.Contains(readTestFile(t, server), `"socket":true`) {
		t.Fatalf("server request did not select the socket: %s", readTestFile(t, server))
	}
}

func TestHostTestDBPlaceholderDropsForTaskWithoutDB(t *testing.T) {
	p := newPCFirst(t)
	run := "[sh, '" + p.run + "', --tree, '{root}', '{test_db}', --]"
	writeSocketRun(t, p)
	testDBHost(t, p, run, hostUp)
	cfg := testDBConfig()
	cfg.TestDB.Socket = true
	second := *cfg.Tasks["itest"]
	second.TestDB = false
	cfg.Tasks["itest2"] = &second
	cfg.Tasks["all"] = &config.Task{Heavy: true, Run: []config.Step{{Task: "itest"}, {Task: "itest2"}}}
	var stdout, stderr bytes.Buffer
	r := p.runner(cfg, &stdout, &stderr)
	if err := r.Run(t.Context(), "all", nil); err != nil {
		t.Fatalf("run: %v\n%s", err, stderr.String())
	}
	calls := strings.Split(strings.TrimSpace(readTestFile(t, p.calls)), "\n")
	if strings.Count(strings.Join(calls, "\\n"), " "+p.root+" "+hostSocket+" --") != 1 {
		t.Fatalf("wrapper calls %q, want one socket word for the first task only\n%s", calls, stderr.String())
	}
}

func TestHostTestDBReturnsFiles(t *testing.T) {
	p := newPCFirst(t)
	testDBHost(t, p, "[bash, '"+p.snapshotRun+"', --tree, '{root}', --]", hostUp)
	cfg := testDBConfig()
	cfg.Tasks["itest"].Run[0].Argv = []string{"sh", "-c", `f=result; echo "$TEST_DB_DSN" > "$f"`}
	var log bytes.Buffer
	if err := p.runner(cfg, &log, &log).Run(t.Context(), "itest", nil); err != nil || p.callCount(t) != 1 || p.admitted != 0 ||
		readTestFile(t, filepath.Join(p.root, "result")) != hostDSN+"\n" || !strings.Contains(log.String(), "returned 1 path: result") {
		t.Fatalf("test_db: %v\n%s", err, log.String())
	}
}

func writeSocketRun(t *testing.T, p *pcFirst) {
	t.Helper()
	writeTestFile(t, p.run, `runargs=$*; printf '%s\n' "$runargs" >> '`+p.calls+`'; shift 2; while [ "$#" -gt 0 ] && [ "$1" != -- ]; do shift; done; [ "$#" -eq 0 ] || shift`+"\n"+`exec "$@"`+"\n")
}

func TestHostTestDBSocketOutputUsesLastLine(t *testing.T) {
	for _, test := range []struct {
		output string
		want   string
	}{
		{output: "started\n/tmp/socket\n", want: "/tmp/socket"},
		{output: "relative\n", want: ""},
		{output: "54321\n", want: ""},
	} {
		r := NewRunner(t.TempDir(), testDBConfig(), &bytes.Buffer{}, &bytes.Buffer{})
		t.Cleanup(func() { _ = r.Close() })
		r.Config.TestDB.Socket = true
		r.remoteHeavy = &config.RemoteHeavy{Host: "remote", TestDB: []string{"sh", "-c", "printf '%s' '" + test.output + "'"}}
		path, down := r.bringHostTestDBSocket(t.Context())
		if path != test.want || (test.want == "" && !strings.Contains(down, "printed no")) || (test.want != "" && down != "") {
			t.Errorf("output %q: path %q, down %q", test.output, path, down)
		}
	}
}

// TestTestDBTaskStaysWhenHostCannot: a test_db task stays here, its database
// brought up here, when test_db says remote: false, graft exec --test-db
// too, when remote_heavy names no test_db command, when run
// names no {root} to carry .graft.yaml, and when the test_db command did not bring the server up, or not within
// ready_timeout and the time to pull the image.
func TestTestDBTaskStaysWhenHostCannot(t *testing.T) {
	saved := hostTestDBPull
	t.Cleanup(func() { hostTestDBPull = saved })
	for name, c := range map[string]struct {
		hostTestDB, noRoot  bool
		remoteFalse, asExec bool
		remoteTask          bool // the task says remote: true
		socket              bool
		fail                hostFailure
		why                 string
	}{
		"no test_db on the host":     {why: "the task uses the test database"},
		"remote: false":              {hostTestDB: true, remoteFalse: true, why: "the task uses the test database, and test_db has remote: false"},
		"remote: false, remote task": {hostTestDB: true, remoteFalse: true, remoteTask: true, why: "the task uses the test database, and test_db has remote: false"},
		"remote: false, exec":        {hostTestDB: true, remoteFalse: true, asExec: true, why: "the task uses the test database, and test_db has remote: false"},
		"run without the root":       {hostTestDB: true, noRoot: true, why: "the task uses the test database, and remote_heavy.run names no {root} to carry its .graft.yaml to the host"},
		"server not brought up":      {hostTestDB: true, fail: hostFails, why: "hostA did not bring the test database up (docker: cannot connect to the docker daemon)"},
		"no port printed":            {hostTestDB: true, fail: hostNoPort, why: "hostA did not bring the test database up (sh SSH hostA graft testdb server printed no port: strconv.Atoi: parsing \"started\": invalid syntax)"},
		"server command hangs":       {hostTestDB: true, fail: hostHangs, why: "hostA did not bring the test database up (sh SSH hostA graft testdb server did not finish in 300ms)"},
		"bad socket directory":       {hostTestDB: true, socket: true, fail: hostBadSocket},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			run := "[sh, '" + p.run + "', --tree, '{root}', --]"
			if c.noRoot {
				run = "[sh, '" + p.noRootRun + "']"
			}
			if c.socket {
				run = "[sh, '" + p.run + "', --tree, '{root}', '--socket-dir={test_db}', --]"
			}
			why := c.why
			if c.hostTestDB {
				server := testDBHost(t, p, run, c.fail)
				why = strings.ReplaceAll(why, "SSH", filepath.Join(filepath.Dir(server), "ssh.sh"))
			}
			cfg := testDBConfig()
			if c.socket {
				cfg.TestDB.Socket, cfg.TestDB.SocketDir, cfg.TestDB.Port = true, "/c/s", 0
			}
			if c.remoteFalse {
				cfg.TestDB.Remote = new(false)
			}
			if c.remoteTask {
				cfg.Tasks["itest"].Remote = new(true)
			}
			hostTestDBPull = saved
			if c.fail == hostHangs {
				cfg.TestDB.ReadyTimeout, hostTestDBPull = 100*time.Millisecond, 200*time.Millisecond
			}
			var stdout, stderr bytes.Buffer
			r := p.runner(cfg, &stdout, &stderr)
			r.TestDB = func(context.Context) (TestDB, error) { return TestDB{DSN: "postgres://here/projecta_test"}, nil }
			var err error
			if c.asExec {
				err = r.Exec(context.Background(), p.root, []string{"sh", "-c", `echo "dsn=$TEST_DB_DSN"`}, true, true)
			} else {
				err = r.Run(context.Background(), "itest", nil)
			}
			if err != nil {
				t.Fatalf("run: %v\n%s", err, stderr.String())
			}
			if stdout.String() != "dsn=postgres://here/projecta_test\n" || p.sent(t) != "" {
				t.Fatalf("output %q, sent %q: want it here with the DSN here\n%s", stdout.String(), p.sent(t), stderr.String())
			}
			if c.fail == hostBadSocket {
				if !strings.Contains(stderr.String(), "printed no absolute socket directory") {
					t.Errorf("socket validation reason missing:\n%s", stderr.String())
				}
				return
			}
			if !strings.Contains(stderr.String(), "heavy, on this machine: "+why+"\n") {
				t.Errorf("reason missing, want %q:\n%s", why, stderr.String())
			}
		})
	}
}

// TestHostTestDBAskedOncePerRun: the test_db tasks of one run share the
// server remote_heavy.test_db brought up, and its failure: the command runs
// once, whichever way it ended.
func TestHostTestDBAskedOncePerRun(t *testing.T) {
	for name, c := range map[string]struct {
		fail hostFailure
		dsn  string
	}{"up": {hostUp, hostDSN}, "fails": {hostFails, "postgres://here/projecta_test"}} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			server := testDBHost(t, p, "[sh, '"+p.run+"', --tree, '{root}', --]", c.fail)
			cfg := testDBConfig()
			second := *cfg.Tasks["itest"]
			cfg.Tasks["itest2"] = &second
			cfg.Tasks["all"] = &config.Task{Heavy: true, Run: []config.Step{{Task: "itest"}, {Task: "itest2"}}}
			var stdout, stderr bytes.Buffer
			r := p.runner(cfg, &stdout, &stderr)
			r.TestDB = func(context.Context) (TestDB, error) { return TestDB{DSN: "postgres://here/projecta_test"}, nil }
			if err := r.Run(context.Background(), "all", nil); err != nil {
				t.Fatalf("run: %v\n%s", err, stderr.String())
			}
			if want := strings.Repeat("dsn="+c.dsn+"\n", 2); stdout.String() != want {
				t.Fatalf("output %q, want %q\n%s", stdout.String(), want, stderr.String())
			}
			if asks := readTestFile(t, server+".asks"); asks != "asked\n" {
				t.Errorf("remote_heavy.test_db ran %d times, want once\n%s", strings.Count(asks, "\n"), stderr.String())
			}
		})
	}
}

// TestHostTestDBPortWithChildLeftBehind: a remote_heavy.test_db command that
// printed the port and exited has answered, though a child of it still holds
// its output, as an ssh kept for later connections does.
func TestHostTestDBPortWithChildLeftBehind(t *testing.T) {
	childDone := filepath.Join(t.TempDir(), "child-done")
	var log bytes.Buffer
	r := NewRunner(t.TempDir(), testDBConfig(), &log, &log)
	t.Cleanup(func() { _ = r.Close() })
	r.remoteHeavy = &config.RemoteHeavy{Host: "hostA", TestDB: []string{"sh", "-c", "{ sleep 10; : > '" + childDone + "'; } 2>/dev/null & printf 'notice\\n%s\\n' " + hostPort}}
	port, down := r.bringHostTestDB(t.Context())
	if strconv.Itoa(port) != hostPort || down != "" {
		t.Errorf("port %d, down %q, want port %s\n%s", port, down, hostPort, log.String())
	}
	if _, err := os.Stat(childDone); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the run waited for the command's child: %v", err)
	}
}

// TestTestDBTaskBrokenHostRunsHere: a run that could not carry the step
// (125) runs the task here, its database brought up here.
func TestTestDBTaskBrokenHostRunsHere(t *testing.T) {
	p := newPCFirst(t)
	testDBHost(t, p, "[sh, '"+p.run+"', --tree, '{root}', --]", hostUp)
	writeTestFile(t, p.broken, "")
	var stdout, stderr bytes.Buffer
	r := p.runner(testDBConfig(), &stdout, &stderr)
	r.TestDB = func(context.Context) (TestDB, error) { return TestDB{DSN: "postgres://here/projecta_test"}, nil }
	if err := r.Run(context.Background(), "itest", nil); err != nil {
		t.Fatalf("run: %v\n%s", err, stderr.String())
	}
	if stdout.String() != "dsn=postgres://here/projecta_test\n" || p.admitted != 1 {
		t.Fatalf("output %q, admitted %d: want it here with the DSN here\n%s", stdout.String(), p.admitted, stderr.String())
	}
}

// TestTestDBGateStepBringsServerUp: a step of a split gate that would go to
// the host brings the server of its test_db task up there first, once, and
// stays here when that failed.
func TestTestDBGateStepBringsServerUp(t *testing.T) {
	for name, fail := range map[string]hostFailure{"up": hostUp, "fails": hostFails} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			server := testDBHost(t, p, "[sh, '"+p.run+"', --tree, '{root}', --]", fail)
			cfg := testDBConfig()
			var stdout, stderr bytes.Buffer
			r := p.runner(cfg, &stdout, &stderr)
			rh, _, err := RemoteHeavySettings(cfg)
			if err != nil {
				t.Fatal(err)
			}
			r.remoteHeavy, r.userRemote = rh, true
			r.frames = []*frame{{task: "itest"}}
			task := cfg.Tasks["itest"]
			remote, why, _, err := r.chooseGateStepPlacement(context.Background(), task.Run[0], task, "itest", false)
			if err != nil {
				t.Fatal(err)
			}
			if fail == hostUp {
				if !remote || r.hostDB.port != 54321 || readTestFile(t, server) == "" {
					t.Fatalf("remote %v (%q), port %d: want the step on the host with its server up\n%s", remote, why, r.hostDB.port, stderr.String())
				}
				return
			}
			if remote || why != "hostA did not bring the test database up (docker: cannot connect to the docker daemon)" {
				t.Fatalf("remote %v, why %q: want the step here, said why\n%s", remote, why, stderr.String())
			}
		})
	}
}

// TestStepTellsTheDSNGraftGave: a step gets the DSN graft brought up in
// TestDBDSNEnv too, and one set from outside only in dsn_var.
func TestStepTellsTheDSNGraftGave(t *testing.T) {
	const dsn = "postgres://here/projecta_test"
	for given, want := range map[bool]string{false: "projecta-test " + dsn, true: ""} {
		r := &Runner{Config: &config.Config{TestDB: &config.TestDB{Container: "projecta-test", DSNVar: "TEST_DB_DSN"}}}
		r.TestDB = func(context.Context) (TestDB, error) { return TestDB{DSN: dsn, Given: given}, nil }
		vars := map[string]string{}
		if err := r.testDBVar(t.Context(), vars); err != nil {
			t.Fatal(err)
		}
		if vars["TEST_DB_DSN"] != dsn || vars[TestDBDSNEnv] != want {
			t.Errorf("given %v: the step gets %v", given, vars)
		}
	}
	// A dsn_var named as the mark is the DSN, not the mark.
	r := &Runner{Config: &config.Config{TestDB: &config.TestDB{Container: "projecta-test", DSNVar: TestDBDSNEnv}}}
	r.TestDB = func(context.Context) (TestDB, error) { return TestDB{DSN: dsn}, nil }
	vars := map[string]string{}
	if err := r.testDBVar(t.Context(), vars); err != nil || vars[TestDBDSNEnv] != dsn {
		t.Errorf("a dsn_var with the mark's name: %v, %v", vars, err)
	}
}
