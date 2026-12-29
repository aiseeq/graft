package testdb

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	akitproc "github.com/aiseeq/akit/v2/proc"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/proc"
)

func TestCheckDSN(t *testing.T) {
	cfg := &config.TestDB{Database: "app_test", DSNVar: "TEST_DB_DSN"}
	for dsn, ok := range map[string]bool{
		"postgres://u:p@127.0.0.1:5432/app_test?sslmode=disable": true,
		"postgresql://u@db/app_test":                             true,
		"postgres://u:p@127.0.0.1:5432/app":                      false,
		"postgres://u:p@127.0.0.1:5432/":                         false,
		"host=127.0.0.1 dbname=app_test":                         false,
		"":                                                       false,
		"mysql://u@h/app_test":                                   false,
	} {
		err := CheckDSN(dsn, cfg, cfg.Database)
		if (err == nil) != ok {
			t.Errorf("CheckDSN(%q) = %v", dsn, err)
		}
		if err != nil && !strings.Contains(err.Error(), "; unset TEST_DB_DSN to let graft bring up its own test database") {
			t.Errorf("CheckDSN(%q) refusal does not say what to do: %v", dsn, err)
		}
	}
}

func TestDrift(t *testing.T) {
	d := &DB{Cfg: &config.TestDB{Settings: []string{"fsync=off"}}}
	if got := d.Drift(State{}); got != "" {
		t.Errorf("a missing container has not drifted: %s", got)
	}
	for _, cmd := range [][]string{{"postgres", "-c", "fsync=off"}, {"-c", "fsync=off"}, {"-c", "min_wal_size=32MB", "-c", "fsync=off"}} {
		if got := d.Drift(State{Exists: true, Cmd: cmd}); got != "" {
			t.Errorf("same settings %q reported as drift: %s", cmd, got)
		}
	}
	if got := d.Drift(State{Exists: true, Cmd: []string{"postgres"}}); got != "settings (postgres)" {
		t.Errorf("changed settings: %q", got)
	}
}

func TestDriftTmpfs(t *testing.T) {
	cmd := []string{"-c", "fsync=off"}
	onDisk := &DB{Cfg: &config.TestDB{Settings: []string{"fsync=off"}}}
	inRAM := &DB{Cfg: &config.TestDB{Settings: []string{"fsync=off"}, Tmpfs: "2g"}}
	for _, c := range []struct {
		db    *DB
		tmpfs map[string]string
		want  string
	}{
		{onDisk, nil, ""},
		{inRAM, map[string]string{"/var/lib/postgresql": "rw,size=2g"}, ""},
		{inRAM, map[string]string{"/a": "rw,size=2g", "/b": "rw,size=2g"}, ""},
		{inRAM, nil, "tmpfs (none, the config asks for 2g)"},
		{inRAM, map[string]string{"/var/lib/postgresql": "rw,size=1g"}, "tmpfs (/var/lib/postgresql:rw,size=1g, the config asks for 2g)"},
		{onDisk, map[string]string{"/var/lib/postgresql": "rw,size=2g"}, "tmpfs (/var/lib/postgresql:rw,size=2g, the config asks for none)"},
	} {
		if got := c.db.Drift(State{Exists: true, Cmd: cmd, Tmpfs: c.tmpfs}); got != c.want {
			t.Errorf("config %q, container %v: drift %q, want %q", c.db.Cfg.Tmpfs, c.tmpfs, got, c.want)
		}
	}
	both := inRAM.Drift(State{Exists: true, Cmd: []string{"postgres"}})
	if !strings.HasPrefix(both, "settings (postgres) and tmpfs (") {
		t.Errorf("both drifts: %q", both)
	}
}

func TestRunArgs(t *testing.T) {
	cfg := &config.TestDB{Image: "postgres:18-alpine", Container: "app-test-pg", Port: 55432, Settings: []string{"fsync=off"}}
	want := []string{"run", "-d", "--name", "app-test-pg", "--restart", "unless-stopped",
		"-e", "POSTGRES_USER", "-e", "POSTGRES_PASSWORD", "-e", "POSTGRES_DB", "-e", "POSTGRES_INITDB_ARGS",
		"-p", "127.0.0.1:55432:5432", "postgres:18-alpine", "-c", "min_wal_size=32MB", "-c", "fsync=off"}
	if got := (&DB{Cfg: cfg}).runArgs(nil); !slices.Equal(got, want) {
		t.Errorf("on disk:\n got %q\nwant %q", got, want)
	}
	free := *cfg
	free.Port, free.FreePort = 0, true
	if got := strings.Join((&DB{Cfg: &free}).runArgs(nil), " "); !strings.Contains(got, " -p 127.0.0.1::5432 postgres") {
		t.Errorf("free port: %q, want docker to pick the port", got)
	}
	cfg.Tmpfs = "2g"
	want = slices.Insert(want, 16, "--tmpfs", "/var/lib/postgresql:rw,size=2g", "--tmpfs", "/x:rw,size=2g")
	if got := (&DB{Cfg: cfg}).runArgs([]string{"/var/lib/postgresql", "/x"}); !slices.Equal(got, want) {
		t.Errorf("tmpfs:\n got %q\nwant %q", got, want)
	}
}

func TestWaitReadyContinuesPastReportInterval(t *testing.T) {
	started := time.Now()
	var log strings.Builder
	ready := false
	err := waitReadyWith(t.Context(), 15*time.Millisecond, time.Millisecond,
		func() (bool, error) {
			if time.Since(started) >= 60*time.Millisecond {
				ready = true
			}
			if !ready {
				return false, errors.New("database is initializing")
			}
			return true, nil
		},
		func() (bool, error) { return true, nil }, &log, "test-db")
	if err != nil {
		t.Fatalf("waitReadyWith: %v", err)
	}
	if got := log.String(); !strings.Contains(got, "waiting for test database readiness") || !strings.Contains(got, "database is initializing") {
		t.Fatalf("wait log = %q, want periodic message with last check error", got)
	}
}

func TestWaitReadyFailsWhenContainerStops(t *testing.T) {
	var log strings.Builder
	readyCalled := false
	err := waitReadyWith(t.Context(), time.Second, time.Millisecond,
		func() (bool, error) { readyCalled = true; return false, errors.New("not ready") },
		func() (bool, error) {
			return false, errors.New("container stopped")
		}, &log, "test-db")
	if err == nil || !strings.Contains(err.Error(), "container stopped") {
		t.Fatalf("waitReadyWith error = %v, want stopped-container error", err)
	}
	if readyCalled {
		t.Fatal("readiness checked after container stopped")
	}
}

func TestServerStateDoesNotWaitWithoutContainerLiveness(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	db := &DB{Cfg: &config.TestDB{
		Container: "external-test-db",
		Socket:    true,
		SocketDir: t.TempDir(),
		User:      "graft",
		Database:  "graft",
	}}
	state, err := db.serverState(ctx, &proc.RefusedError{Path: "docker", Message: "docker cannot start here"})
	if err != nil {
		t.Fatalf("serverState: %v", err)
	}
	if state.Unreachable == nil {
		t.Fatalf("serverState = %+v, want the unreachable external server", state)
	}
}

// TestRunArgsSocket: a socket database runs without a network, so docker
// gives it no veth on the host, and serves the socket in a bind mount next
// to the image's own directory.
func TestRunArgsSocket(t *testing.T) {
	cfg := &config.TestDB{Image: "postgres:18-alpine", Container: "app-test-pg", Socket: true, SocketDir: "/c/graft/testdb/app-test-pg",
		Settings: []string{"fsync=off"}}
	want := []string{"run", "-d", "--name", "app-test-pg", "--restart", "unless-stopped",
		"-e", "POSTGRES_USER", "-e", "POSTGRES_PASSWORD", "-e", "POSTGRES_DB", "-e", "POSTGRES_INITDB_ARGS",
		"--network", "none", "-v", "/c/graft/testdb/app-test-pg:/run/graft-testdb:z", "postgres:18-alpine",
		"-c", "min_wal_size=32MB", "-c", "fsync=off", "-c", "unix_socket_directories=/var/run/postgresql,/run/graft-testdb"}
	if got := (&DB{Cfg: cfg}).runArgs(nil); !slices.Equal(got, want) {
		t.Errorf("\n got %q\nwant %q", got, want)
	}
}

func TestDriftListening(t *testing.T) {
	tcp := &DB{Cfg: &config.TestDB{Port: 55432}}
	free := &DB{Cfg: &config.TestDB{FreePort: true}}
	sock := &DB{Cfg: &config.TestDB{Socket: true, SocketDir: "/c/s"}}
	sockCmd := []string{"-c", "unix_socket_directories=/var/run/postgresql,/run/graft-testdb"}
	for _, c := range []struct {
		db   *DB
		s    State
		want string
	}{
		{tcp, State{Exists: true, Network: "bridge"}, ""},
		{tcp, State{Exists: true, Running: true, Network: "bridge", Port: 55432}, ""},
		{tcp, State{Exists: true, Running: true, Network: "bridge", Port: 55999}, "listening (network bridge, port 55999, the config asks for 127.0.0.1:55432)"},
		{tcp, State{Exists: true, Running: true, Network: "bridge"}, "listening (network bridge, the config asks for 127.0.0.1:55432)"},
		{tcp, State{Exists: true, Running: true, Refused: outsideRefusal}, ""},
		{free, State{Exists: true, Running: true, Network: "bridge", Port: 55999}, ""},
		{free, State{Exists: true, Running: true, Network: "bridge"}, "listening (network bridge, the config asks for a free port of 127.0.0.1)"},
		{free, State{Exists: true, Network: "none"}, "listening (network none, the config asks for a free port of 127.0.0.1)"},
		{sock, State{Exists: true, Running: true, Cmd: sockCmd, Network: "none", Binds: []string{"/c/s:/run/graft-testdb:z"}}, ""},
		{tcp, State{Exists: true, Network: "none"}, "listening (network none, the config asks for 127.0.0.1:55432)"},
		{sock, State{Exists: true, Cmd: sockCmd, Network: "none", Binds: []string{"/c/s:/run/graft-testdb:z"}}, ""},
		{sock, State{Exists: true, Cmd: sockCmd, Network: "bridge"}, "listening (network bridge, the config asks for a unix socket in /c/s)"},
		{sock, State{Exists: true, Cmd: sockCmd, Network: "none", Binds: []string{"/old/s:/run/graft-testdb:z"}},
			"listening (network none, binds /old/s:/run/graft-testdb:z, the config asks for a unix socket in /c/s)"},
	} {
		if got := c.db.Drift(c.s); got != c.want {
			t.Errorf("%+v: drift %q, want %q", c.s, got, c.want)
		}
	}
}

// The image's entrypoint initializes the cluster with a server listening on
// the socket only: readiness is asked over TCP, the way migrate connects.
func TestReadyArgs(t *testing.T) {
	d := &DB{Cfg: &config.TestDB{Container: "c", User: "app", Database: "app_test"}}
	want := []string{"exec", "c", "pg_isready", "-h", "127.0.0.1", "-U", "app", "-d", "postgres"}
	if got := d.readyArgs(); !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestUnifiedPath: the container's cgroup is the 0:: line; a host on cgroup
// v1 has none, which is no error.
func TestUnifiedPath(t *testing.T) {
	got := akitproc.ParseCgroup("0::/system.slice/docker-c2.scope\n")
	if got != "/system.slice/docker-c2.scope" {
		t.Errorf("v2: %q", got)
	}
	if got := akitproc.ParseCgroup("12:memory:/docker/c2\n1:name=systemd:/docker/c2\n"); got != "" {
		t.Errorf("v1: %q", got)
	}
}

// The advice for a container that serves steps from another machine names docker
// on the host: no .graft.yaml there holds its config for graft testdb recreate.
func TestApplyConfig(t *testing.T) {
	free := &DB{Cfg: &config.TestDB{Container: "projecta-test-port", FreePort: true}}
	if got := free.applyConfig(); !strings.Contains(got, "docker rm -f -v projecta-test-port") || strings.Contains(got, "recreate") {
		t.Errorf("free port: %q", got)
	}
	served := &DB{Cfg: &config.TestDB{Container: "projecta-test", Socket: true}, Served: true}
	if got := served.applyConfig(); !strings.Contains(got, "docker rm -f -v projecta-test on ") || strings.Contains(got, "recreate") {
		t.Errorf("a socket for steps from another machine: %q", got)
	}
	if got := (&DB{Cfg: &config.TestDB{Container: "projecta-test", Port: 5433}}).applyConfig(); got != "graft testdb recreate applies the config" {
		t.Errorf("a port of the config: %q", got)
	}
}
