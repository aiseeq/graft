package app

import (
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/tasks"
)

func testPGSocket(t *testing.T) (*url.URL, string, int, string) {
	t.Helper()
	dsn := os.Getenv("GRAFT_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("GRAFT_TEST_PG_DSN is not set: run graft test")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	socketDir := u.Query().Get("host")
	if socketDir == "" {
		t.Skipf("%s is not a socket database", dsn)
	}
	port := forwardToSocket(t, filepath.Join(socketDir, ".s.PGSQL.5432"))
	password, _ := u.User.Password()
	return u, socketDir, port, password
}

// TestHostTestDBLeavesDotEnv: a graft on remote_heavy's host takes the
// server remote_heavy.test_db brought up on the port it is given and leaves
// the .env there as it is: the tree is a copy, a write would count as the
// step's.
func TestHostTestDBLeavesDotEnv(t *testing.T) {
	u, socketDir, port, password := testPGSocket(t)
	cfg := &config.Config{DotEnv: ".env", Lock: config.Lock{Timeout: time.Minute}, TestDB: &config.TestDB{
		Container: "graft-test-pg", Port: 5432, User: u.User.Username(), Password: password, Database: strings.TrimPrefix(u.Path, "/"),
		Settings: config.DefaultTestDBSettings, DSNVar: "PROJECTA_TEST_DSN", ReadyTimeout: 10 * time.Second}}
	for _, mode := range []string{"port", "socket"} {
		t.Run(mode, func(t *testing.T) {
			root, cache := t.TempDir(), t.TempDir()
			env := filepath.Join(root, ".env")
			const before = "PROJECTA_TEST_DSN=postgres://kept/projecta_test\n"
			if err := os.WriteFile(env, []byte(before), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("XDG_CACHE_HOME", cache)
			t.Setenv(tasks.HeavyOriginEnv, "host")
			if mode == "socket" {
				t.Setenv(tasks.TestDBPortEnv, "")
				t.Setenv(tasks.TestDBSocketEnv, socketDir)
			} else {
				t.Setenv(tasks.TestDBSocketEnv, "")
				t.Setenv(tasks.TestDBPortEnv, strconv.Itoa(port))
			}
			got, err := (&App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}).testDB(t.Context(), root, cfg)
			if err != nil {
				t.Fatalf("test database on the host: %v", err)
			}
			if mode == "socket" {
				gotURL, err := url.Parse(got.DSN)
				if err != nil || gotURL.Query().Get("host") != socketDir {
					t.Fatalf("test database DSN %q, want socket directory %q", got.DSN, socketDir)
				}
			}
			if mode == "port" && !strings.Contains(got.DSN, "@127.0.0.1:"+strconv.Itoa(port)+"/") {
				t.Fatalf("test database DSN %q, want port %d", got.DSN, port)
			}
			lock := filepath.Join(cache, "graft", "testdb", cfg.TestDB.Container+".lock")
			if _, err := os.Stat(lock); !os.IsNotExist(err) {
				t.Errorf("host database created sandbox lock %s: %v", lock, err)
			}
			if after, err := os.ReadFile(env); err != nil || string(after) != before {
				t.Errorf(".env on the host changed (%v)", err)
			}
		})
	}
}

func TestHostServerNamesSocketPortContainer(t *testing.T) {
	t.Setenv(tasks.TestDBPortEnv, "55432")
	t.Setenv(tasks.TestDBSocketEnv, "")
	t.Setenv(tasks.HeavyOriginEnv, "host")
	got, err := hostServer(&config.TestDB{Container: "projecta-test-pg", Socket: true, SocketDir: "/tmp/projecta-test-pg"})
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Container != "projecta-test-pg-port" || got.Port != 55432 || got.Socket {
		t.Fatalf("hostServer = %+v, want the -port container on port 55432", got)
	}
}

func TestHostServerUsesSocketDirectory(t *testing.T) {
	t.Setenv(tasks.TestDBPortEnv, "")
	t.Setenv(tasks.TestDBSocketEnv, "/tmp/host-socket")
	t.Setenv(tasks.HeavyOriginEnv, "host")
	got, err := hostServer(&config.TestDB{Container: "db", Port: 5432})
	if err != nil || got == nil || got.Container != "db" || !got.Socket || got.SocketDir != "/tmp/host-socket" || got.Port != 0 {
		t.Fatalf("hostServer = %+v, %v", got, err)
	}
	u, err := url.Parse(got.DSN("database"))
	if err != nil || u.Query().Get("host") != "/tmp/host-socket" || u.Port() != "" {
		t.Fatalf("host socket DSN = %q", got.DSN("database"))
	}
	t.Setenv(tasks.TestDBSocketEnv, "relative")
	if _, err := hostServer(&config.TestDB{Container: "db"}); err == nil {
		t.Fatal("hostServer accepted a relative socket directory")
	}
}

func TestTestDBServerAddress(t *testing.T) {
	if got := testDBServerAddress(&config.TestDB{Socket: true, SocketDir: "/tmp/db-socket"}, 0); got != "/tmp/db-socket" {
		t.Fatalf("testDBServerAddress(socket) = %q, want socket directory", got)
	}
	if got := testDBServerAddress(&config.TestDB{}, 5432); got != "5432" {
		t.Fatalf("testDBServerAddress(port) = %q, want published port", got)
	}
}

// forwardToSocket serves the unix socket at path on a port of 127.0.0.1, as
// the host's server is reached, and returns the port.
func forwardToSocket(t *testing.T, path string) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("unix", path)
			if err != nil {
				_ = client.Close()
				continue
			}
			go func() { _, _ = io.Copy(server, client); _ = server.Close() }()
			go func() { _, _ = io.Copy(client, server); _ = client.Close() }()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}
