package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/aiseeq/graft/v2/internal/gittest"
)

func TestExecTestDB(t *testing.T) {
	t.Parallel()
	if help, code := newRepo(t, nil).graft("", "exec", "-h"); code != 0 || !strings.Contains(help, "--test-db") {
		t.Errorf("exec help omits --test-db: exit %d\n%s", code, help)
	}
	dbConfig := "test_db: {image: postgres:16-alpine, container: projecta-test, port: 5432, database: projecta_test, user: projecta, password: projecta}\n"
	f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: none}\n" + dbConfig})
	dsn := "postgres://projecta:projecta@localhost/projecta_test"
	f.env = append(f.env, "TEST_DB_DSN="+dsn)
	cmd := exec.Command(graftBin, "exec", "--heavy", "--test-db", "--", "sh", "-c", "echo \"$TEST_DB_DSN\"")
	cmd.Dir, cmd.Env = f.work, append(slices.Clone(testEnv), f.env...)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("exec: %v\nstderr: %s", err, stderr.String())
	}
	if stdout.String() != dsn+"\n" {
		t.Errorf("stdout = %q, want only DSN", stdout.String())
	}

	missing := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: none}\n"})
	if out, code := missing.graft("", "exec", "--heavy", "--test-db", "--", "true"); code != 125 || !strings.Contains(out, "exec --test-db: the config has no test_db section") {
		t.Errorf("missing test_db: exit %d\n%s", code, out)
	}
}

func TestExecTestDBStaysHere(t *testing.T) {
	t.Parallel()
	f, state := remoteRepo(t, 8, "")
	calm(t, state)
	f.write(".graft.yaml", strings.Replace(f.read(".graft.yaml"), "tasks:\n", "test_db: {image: postgres:16-alpine, container: projecta-test, port: 5432, database: projecta_test, user: projecta, password: projecta}\ntasks:\n", 1))
	f.env = append(f.env, "TEST_DB_DSN=postgres://projecta:projecta@localhost/projecta_test")
	out := f.mustGraft("exec", "--heavy", "--test-db", "--", "true")
	if !strings.Contains(out, "heavy, on this machine: the task uses the test database") {
		t.Errorf("exec did not report why it stayed here:\n%s", out)
	}
	if calls, err := os.ReadFile(filepath.Join(state, "calls")); (err != nil && !errors.Is(err, os.ErrNotExist)) || len(calls) != 0 {
		t.Errorf("remote command called: %q, %v", calls, err)
	}
}

// TestExecTestDBGoesToHostWithTestDB: with remote_heavy's test_db command
// and a run that names {root}, graft exec --heavy --test-db brings the
// server up on the host with that command and goes there, where a graft
// takes the test database (the host's DSN, as a CI service container gives
// it) and runs the command with it, the tree root and the server's port
// named: the DSN of this machine does not travel.
func TestExecTestDBGoesToHostWithTestDB(t *testing.T) {
	t.Parallel()
	f, state := remoteRepo(t, 8, "")
	calm(t, state)
	host := filepath.Join(state, "host.sh")
	writeFile(t, host, "shift 3\n"+`echo "$*" >> "`+filepath.Join(state, "calls")+`"`+"\n"+
		"export TEST_DB_DSN=postgres://projecta:projecta@hostdb/projecta_test\nexec \"$@\"\n")
	server := filepath.Join(state, "server.sh")
	writeFile(t, server, "cat > /dev/null\necho 54321\n")
	cfg := strings.Replace(f.read(".graft.yaml"), yamlQuote(filepath.Join(state, "run.sh"))+"]",
		yamlQuote(host)+", --tree, '{root}', --], test_db: [sh, "+yamlQuote(server)+"]", 1)
	f.write(".graft.yaml", strings.Replace(cfg, "tasks:\n", "test_db: {image: postgres:16-alpine, container: projecta-test, port: 5432, database: projecta_test, user: projecta, password: projecta}\ntasks:\n", 1))
	f.env = append(f.env, "TEST_DB_DSN=postgres://projecta:projecta@localhost/projecta_test",
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd := exec.Command(graftBin, "exec", "--heavy", "--test-db", "--", "sh", "-c", `echo "dsn=$TEST_DB_DSN"`)
	cmd.Dir, cmd.Env = f.work, append(slices.Clone(testEnv), f.env...)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("exec: %v\nstderr: %s", err, stderr.String())
	}
	if want := "dsn=postgres://projecta:projecta@hostdb/projecta_test\n"; stdout.String() != want {
		t.Errorf("stdout = %q, want %q\nstderr: %s", stdout.String(), want, stderr.String())
	}
	calls := readFile(t, filepath.Join(state, "calls"))
	if !strings.Contains(calls, "GRAFT_TREE_ROOT=") || !strings.Contains(calls, "GRAFT_TESTDB_PORT=54321") || !strings.Contains(calls, "graft exec --test-db -- sh -c") {
		t.Errorf("the host did not get the command under its graft with the server's port: %q\nstderr: %s", calls, stderr.String())
	}
	if out, code := f.graft("", "exec", "--test-db", "--", "true"); code != 125 || !strings.Contains(out, "graft exec [--heavy") {
		t.Errorf("exec --test-db without --heavy off the host: exit %d, want the usage refusal:\n%s", code, out)
	}
	// The host's run admitted the step: its graft does not queue it again.
	if strings.Contains(stderr.String(), "admitted after") {
		t.Errorf("the graft on the host admitted the step a second time:\n%s", stderr.String())
	}
}

// TestHostTestDBAsksNoGit: the graft that prepares the test database on the
// host, in a tree sent without Git metadata, does not ask Git about it: the
// host counts a refused call as the step using Git and the step runs twice.
// A call of the step itself is still there to count, and a tree sent with
// its metadata is asked for as anywhere.
func TestHostTestDBAsksNoGit(t *testing.T) {
	t.Parallel()
	dir, bin := t.TempDir(), t.TempDir()
	log := filepath.Join(t.TempDir(), "git.log")
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(bin, "git"), "#!/bin/sh\necho \"$*\" >> '"+log+"'\nexec '"+realGit+"' \"$@\"\n")
	if err := os.Chmod(filepath.Join(bin, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, ".graft.yaml"), "schema: 1\nversion: {mode: none}\n"+
		"test_db: {image: postgres:16-alpine, container: projecta-test, port: 5432, database: projecta_test, user: projecta, password: projecta}\n")
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	const dsn = "postgres://projecta:projecta@hostdb/projecta_test"
	for _, tc := range []struct {
		name, dir, step, want string
		git                   bool // the tree came with its Git metadata
	}{
		{name: "the root", dir: dir, step: `echo "dsn=$TEST_DB_DSN"`},
		{name: "a directory of the tree", dir: sub, step: `echo "dsn=$TEST_DB_DSN"`},
		{name: "a step that asks Git", dir: dir, step: `git status --short 2>/dev/null; echo "dsn=$TEST_DB_DSN"`, want: "status --short"},
		{name: "a light exec of graft in the step", dir: dir, step: "'" + graftBin + `' exec -- true && echo "dsn=$TEST_DB_DSN"`},
		// Last: the repository stays in dir.
		{name: "with Git metadata", dir: dir, step: `echo "dsn=$TEST_DB_DSN"`, git: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.git {
				gittest.Run(t, dir, "init", "-q", "-b", "main")
			}
			writeFile(t, log, "")
			cmd := exec.Command(graftBin, "exec", "--test-db", "--", "sh", "-c", tc.step)
			cmd.Dir = tc.dir
			cmd.Env = append(slices.Clone(testEnv), "GRAFT_HEAVY_ORIGIN=host", "GRAFT_TREE_ROOT="+dir, "TEST_DB_DSN="+dsn,
				"GIT_CEILING_DIRECTORIES="+filepath.Dir(dir), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), "dsn="+dsn+"\n") {
				t.Fatalf("exec --test-db in a tree without Git: %v\n%s", err, out)
			}
			var asked []string
			for line := range strings.Lines(readFile(t, log)) {
				// The list of Git's variables is no question about the tree;
				// the host does not count it.
				if line = strings.TrimSpace(line); line != "rev-parse --local-env-vars" {
					asked = append(asked, line)
				}
			}
			if tc.git {
				if len(asked) == 0 || !strings.Contains(asked[0], "--show-toplevel") {
					t.Errorf("Git was asked %q in a tree with its metadata, want its root first\n%s", asked, out)
				}
				return
			}
			if got := strings.Join(asked, "\n"); got != tc.want {
				t.Errorf("Git was asked %q, want %q\n%s", got, tc.want, out)
			}
		})
	}
}

// TestTestDBServerOutsideTree: graft testdb server, which remote_heavy.test_db
// runs on the host, needs no work tree: it brings up the server the JSON on
// its stdin names, under the user's lock of the container, the password
// handed to docker by name only, and prints the port the container publishes,
// the config's or the one it was created with; a container that publishes
// none is an error, and input that is no test database is refused before
// docker is asked.
func TestTestDBServerOutsideTree(t *testing.T) {
	t.Parallel()
	dir, bin, cache := t.TempDir(), t.TempDir(), t.TempDir()
	log, created := filepath.Join(dir, "docker.log"), filepath.Join(dir, "created")
	writeFile(t, filepath.Join(bin, "docker"), "#!/bin/sh\n"+
		`echo "$* POSTGRES_PASSWORD=${POSTGRES_PASSWORD:+set}" >> '`+log+"'\n"+
		`case "$1" in`+"\n"+
		`inspect) [ -e '`+created+`' ] || { echo "Error: No such object: $4" >&2; exit 1; }`+"\n"+
		`  echo '[{"State":{"Running":true,"Pid":0},"Config":{"Cmd":["-c","fsync=off"]},"HostConfig":{"NetworkMode":"bridge"},"NetworkSettings":{"Ports":{"5432/tcp":['"$(cat '`+created+`')"']}}}]';;`+"\n"+
		`run) echo '{"HostIp":"127.0.0.1","HostPort":"5433"}' > '`+created+`';;`+"\n"+
		"esac\n")
	if err := os.Chmod(filepath.Join(bin, "docker"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := append(slices.Clone(testEnv), "XDG_CACHE_HOME="+cache, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	password := "syn" + "thetic-pw"
	run := func(input string) (string, string, error) {
		cmd := exec.Command(graftBin, "testdb", "server")
		cmd.Dir, cmd.Env, cmd.Stdin = dir, env, strings.NewReader(input)
		var stdout, stderr strings.Builder
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		return stdout.String(), stderr.String(), err
	}
	if _, stderr, err := run(`{"image":"postgres:16-alpine","container":"projecta-test","port":5433,"database":"projecta_test","user":"projecta"}`); err == nil ||
		!strings.Contains(stderr, "test_db.password: required") {
		t.Errorf("a server without a password: %v\n%s", err, stderr)
	}
	if _, err := os.Stat(log); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("docker asked about input that is no test database: %v", err)
	}
	server := `{"image":"postgres:16-alpine","container":"projecta-test","port":5433,"database":"projecta_test","user":"projecta","password":"` +
		password + `","settings":["fsync=off"],"ready_timeout":60000000000}`
	stdout, stderr, err := run(server)
	if err != nil || stdout != "5433\n" || strings.Contains(stderr, "warning") {
		t.Fatalf("graft testdb server = %q, %v, want the port\n%s", stdout, err, stderr)
	}
	calls := readFile(t, log)
	if !strings.Contains(calls, "run -d --name projecta-test --restart unless-stopped") || !strings.Contains(calls, "-p 127.0.0.1:5433:5432 postgres:16-alpine -c fsync=off POSTGRES_PASSWORD=set") ||
		!strings.Contains(calls, "exec projecta-test pg_isready") || strings.Contains(calls, password) {
		t.Errorf("docker calls:\n%s", calls)
	}
	if _, err := os.Stat(filepath.Join(cache, "graft", "testdb", "projecta-test.lock")); err != nil {
		t.Errorf("the container's lock is not the user's: %v", err)
	}
	writeFile(t, created, `{"HostIp":"127.0.0.1","HostPort":"55999"}`)
	if stdout, stderr, err := run(server); err != nil || stdout != "55999\n" || !strings.Contains(stderr, "port 55999, the config asks for 127.0.0.1:5433") {
		t.Errorf("graft testdb server = %q, %v for a container created on 55999, want its port and a warning\n%s", stdout, err, stderr)
	}
	writeFile(t, created, "")
	if stdout, stderr, err := run(server); err == nil || stdout != "" || !strings.Contains(stderr, "projecta-test publishes no port on 127.0.0.1, test_db.port asks for 5433") {
		t.Errorf("graft testdb server = %q, %v for a container without a port, want a refusal\n%s", stdout, err, stderr)
	}
}

// TestTestDBServerOnAFreePort: for a socket database graft testdb server
// creates the container on a port docker picks, which the server answers
// on, and the next run prints the same port without a warning.
func TestTestDBServerOnAFreePort(t *testing.T) {
	t.Parallel()
	if os.Getenv("GRAFT_TEST_DOCKER") != "1" {
		t.Skip("set GRAFT_TEST_DOCKER=1 to run against docker")
	}
	container := testDBContainer(t, "graft-it-testdb-free")
	server := func() (string, string) {
		cmd := exec.Command(graftBin, "testdb", "server")
		cmd.Dir, cmd.Env = t.TempDir(), testEnv
		cmd.Stdin = strings.NewReader(`{"image":"postgres:18-alpine","container":"` + container +
			`","port":0,"free_port":true,"database":"app_test","user":"app","password":"app"}`)
		var stdout, stderr strings.Builder
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("graft testdb server: %v\n%s", err, stderr.String())
		}
		return stdout.String(), stderr.String()
	}
	port, _ := server()
	conn, err := pgx.Connect(t.Context(), "postgres://app:app@127.0.0.1:"+strings.TrimSpace(port)+"/app_test?sslmode=disable")
	if err != nil {
		t.Fatalf("the server on port %q: %v", port, err)
	}
	if err := conn.Close(t.Context()); err != nil {
		t.Error(err)
	}
	if again, stderr := server(); again != port || strings.Contains(stderr, "warning") {
		t.Errorf("the next run printed %q after %q:\n%s", again, port, stderr)
	}
}

// TestExecTestDBBringsUpTheDatabase: with no DSN in the environment graft
// exec --test-db brings the container up as a test_db task does and hands
// the command its DSN, the command's stdout left as it is.
func TestExecTestDBBringsUpTheDatabase(t *testing.T) {
	t.Parallel()
	if os.Getenv("GRAFT_TEST_DOCKER") != "1" {
		t.Skip("set GRAFT_TEST_DOCKER=1 to run against docker")
	}
	container := testDBContainer(t, "graft-it-exectestdb")
	f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: none}\n" + fmt.Sprintf(`test_db:
  image: postgres:18-alpine
  container: %s
  socket: true
  database: app_test
  user: app
  password: app
  dsn_var: APP_DSN
  migrate: [sh, -c, "echo migrated"]
`, container)})
	cache := shortCache(t)
	f.env = append(f.env, "XDG_CACHE_HOME="+cache, "LOCALAPPDATA="+cache)
	cmd := exec.Command(graftBin, "exec", "--heavy", "--test-db", "--", "sh", "-c", `echo "dsn=$APP_DSN"`)
	cmd.Dir = f.work
	for _, kv := range append(slices.Clone(testEnv), f.env...) {
		if !strings.HasPrefix(kv, "APP_DSN=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("exec: %v\nstderr: %s", err, stderr.String())
	}
	if want := "dsn=" + socketDSN(cache, container) + "\n"; stdout.String() != want {
		t.Errorf("stdout = %q, want %q\nstderr: %s", stdout.String(), want, stderr.String())
	}
	f.mustGraft("testdb", "down")
}

// TestHostGraftSkipsDailyChecks: a graft a step on remote_heavy's host
// starts, in a copy of the tree, runs no daily sweep: this machine does it.
// The broken config makes a sweep that runs say so.
func TestHostGraftSkipsDailyChecks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	gittest.Run(t, dir, "init", "-q", "-b", "main")
	writeFile(t, filepath.Join(dir, ".graft.yaml"), "tasks: [")
	run := func(env ...string) string {
		cmd := exec.Command(graftBin, "exec", "--", "true")
		cmd.Dir, cmd.Env = dir, append(slices.Clone(testEnv), append(env, "GIT_CEILING_DIRECTORIES="+filepath.Dir(dir))...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("exec: %v\n%s", err, out)
		}
		return string(out)
	}
	if out := run(); !strings.Contains(out, "warning: sweep:") {
		t.Fatalf("a graft here did not warn of the config, the check below proves nothing:\n%s", out)
	}
	if out := run("GRAFT_HEAVY_ORIGIN=host"); strings.Contains(out, "sweep") {
		t.Errorf("a graft on the host ran the daily sweep:\n%s", out)
	}
}

// A graft exec refused before its command started has no task record to take
// the repository from: its line in the stats still names it.
func TestRefusedExecRecordsItsRepository(t *testing.T) {
	t.Parallel()
	f, statsFile := statsRepo(t, "")
	if out, code := f.graft("", "exec", "--heavy", "--test-db", "--", "true"); code == 0 || !strings.Contains(out, "no test_db section") {
		t.Fatalf("exec --test-db without the section: exit %d\n%s", code, out)
	}
	lines := readStats(t, statsFile)
	want := filepath.Join(f.work, ".git")
	if len(lines) != 1 || lines[0].Kind != "command" || lines[0].Repo != want {
		t.Errorf("stats = %+v, want one command line of %s", lines, want)
	}
}

// TestHostTreeRefusalAsksNoGit: a graft on the host that refuses the tree's
// config does not ask Git about the tree either, or the refusal would be
// repeated with the metadata. Outside the host's step the variable of the
// tree root alone changes nothing.
func TestHostTreeRefusalAsksNoGit(t *testing.T) {
	t.Parallel()
	dir, bin := t.TempDir(), t.TempDir()
	log := filepath.Join(t.TempDir(), "git.log")
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(bin, "git"), "#!/bin/sh\necho \"$*\" >> '"+log+"'\nexec '"+realGit+"' \"$@\"\n")
	if err := os.Chmod(filepath.Join(bin, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, ".graft.yaml"), "schema: 1\ngraft: \">=999.0.0\"\nversion: {mode: none}\n"+
		"test_db: {image: postgres:16-alpine, container: projecta-test, port: 5432, database: projecta_test, user: projecta, password: projecta}\n")
	for _, tc := range []struct {
		name, origin, says string
		flags              []string
		asks               bool
	}{
		{"on the host", "host", "999.0.0", []string{"--test-db"}, false},
		{"not on the host", "", "no test_db section", []string{"--heavy", "--test-db"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeFile(t, log, "")
			cmd := exec.Command(graftBin, slices.Concat([]string{"exec"}, tc.flags, []string{"--", "true"})...)
			cmd.Dir = dir
			cmd.Env = append(slices.Clone(testEnv), "GRAFT_HEAVY_ORIGIN="+tc.origin, "GRAFT_TREE_ROOT="+dir,
				"GIT_CEILING_DIRECTORIES="+filepath.Dir(dir), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), tc.says) {
				t.Fatalf("exec --test-db: %v, want a refusal with %q\n%s", err, tc.says, out)
			}
			if asked := strings.Contains(readFile(t, log), "--show-toplevel"); asked != tc.asks {
				t.Errorf("Git was asked about the tree: %v, want %v: %s", asked, tc.asks, readFile(t, log))
			}
		})
	}
}
