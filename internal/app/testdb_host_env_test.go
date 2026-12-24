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

// TestHostTestDBLeavesDotEnv: a graft on remote_heavy's host takes the
// server remote_heavy.test_db brought up on the port it is given and leaves
// the .env there as it is: the tree is a copy, a write would count as the
// step's.
func TestHostTestDBLeavesDotEnv(t *testing.T) {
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
	cfg := &config.Config{DotEnv: ".env", Lock: config.Lock{Timeout: time.Minute}, TestDB: &config.TestDB{
		Container: "graft-test-pg", Port: 5432, User: u.User.Username(), Password: password, Database: strings.TrimPrefix(u.Path, "/"),
		Settings: config.DefaultTestDBSettings, DSNVar: "PROJECTA_TEST_DSN", ReadyTimeout: 10 * time.Second}}
	root := t.TempDir()
	env := filepath.Join(root, ".env")
	const before = "PROJECTA_TEST_DSN=postgres://kept/projecta_test\n"
	if err := os.WriteFile(env, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(tasks.HeavyOriginEnv, "host")
	t.Setenv(tasks.TestDBPortEnv, strconv.Itoa(port))
	got, err := (&App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}).testDB(t.Context(), root, cfg)
	if err != nil || !strings.Contains(got.DSN, "@127.0.0.1:"+strconv.Itoa(port)+"/") {
		t.Fatalf("test database on the host: %v, want the server on port %d", err, port)
	}
	if after, err := os.ReadFile(env); err != nil || string(after) != before {
		t.Errorf(".env on the host changed (%v)", err)
	}
}

func TestHostServerNamesSocketPortContainer(t *testing.T) {
	t.Setenv(tasks.TestDBPortEnv, "55432")
	t.Setenv(tasks.HeavyOriginEnv, "host")
	got, err := hostServer(&config.TestDB{Container: "projecta-test-pg", Socket: true, SocketDir: "/tmp/projecta-test-pg"})
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Container != "projecta-test-pg-port" || got.Port != 55432 || got.Socket {
		t.Fatalf("hostServer = %+v, want the -port container on port 55432", got)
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
