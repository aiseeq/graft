//go:build linux

package testdb

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/aiseeq/graft/v2/internal/config"
)

// TestOpenWaitsForAFreeConnection: a server that has no connection free or
// still starts is asked again, and the wait is said once an interval; any
// other refusal ends it, as the end of ctx does.
func TestOpenWaitsForAFreeConnection(t *testing.T) {
	const other = "28P01"
	db, log := refusingServer(t, tooManyConnections, cannotConnectNow, tooManyConnections, other)
	_, err := db.open(t.Context())
	if err == nil || !strings.Contains(err.Error(), other) {
		t.Errorf("open: %v, want the refusal %s after the server was busy three times", err, other)
	}
	if got := strings.Count(log.String(), "takes no connection now (refused with "+tooManyConnections+")"); got != 1 || strings.Count(log.String(), "\n") != 1 {
		t.Errorf("log %q, want one line about the wait", log.String())
	}
	db, _ = refusingServer(t, tooManyConnections)
	ctx, cancel := context.WithTimeout(t.Context(), 3*busyRetry)
	defer cancel()
	if _, err := db.open(ctx); err == nil || !strings.Contains(err.Error(), context.DeadlineExceeded.Error()) {
		t.Errorf("open of a server that stays busy: %v, want the end of ctx", err)
	}
}

// refusingServer refuses each connection with the next of codes, and all
// after them with the last.
func refusingServer(t *testing.T, codes ...string) (*DB, *bytes.Buffer) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for i := 0; ; i++ {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			refuse(conn, codes[min(i, len(codes)-1)])
		}
	}()
	log := &bytes.Buffer{}
	cfg := &config.TestDB{Container: "projecta-test", Port: ln.Addr().(*net.TCPAddr).Port, Database: "projecta_test", User: "projecta"}
	return &DB{Cfg: cfg, Log: log, HoldInterval: time.Hour}, log
}

func refuse(conn net.Conn, code string) {
	defer conn.Close()
	backend := pgproto3.NewBackend(conn, conn)
	if _, err := backend.ReceiveStartupMessage(); err != nil {
		return
	}
	backend.Send(&pgproto3.ErrorResponse{Severity: "FATAL", Code: code, Message: "refused with " + code})
	if err := backend.Flush(); err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, conn)
}

// TestStartMakesTheSocketDir: docker would make the missing socket directory
// of a stopped container for root alone, and the server could not write there.
func TestStartMakesTheSocketDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "testdb", "projecta-test")
	cfg := &config.TestDB{Container: "projecta-test", Socket: true, SocketDir: dir, ReadyTimeout: time.Minute}
	db := &DB{Cfg: cfg, Log: &bytes.Buffer{}}
	fakeContainer(t, db, false, `start) stat -c %a "`+dir+`" > "$0.mode"; : > "$0.started" ;;`)
	if err := db.UpServer(t.Context()); err != nil {
		t.Fatal(err)
	}
	script, err := dockerCheck()
	if err != nil {
		t.Fatal(err)
	}
	if mode, err := os.ReadFile(script + ".mode"); err != nil || strings.TrimSpace(string(mode)) != "777" {
		t.Errorf("the socket directory at docker start: mode %q, %v; want 777", mode, err)
	}
}

// fakeContainer makes docker a script that shows the container of db as its
// config asks, running or once "$0.started" is there; cases handle its other
// commands.
func fakeContainer(t *testing.T, db *DB, running bool, cases string) {
	t.Helper()
	show := func(running bool) string {
		out, err := json.Marshal([]any{map[string]any{
			"State":      map[string]any{"Running": running, "Pid": 1},
			"Config":     map[string]any{"Cmd": db.wantArgs()},
			"HostConfig": map[string]any{"NetworkMode": "none", "Binds": []string{db.socketBind()}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	script := filepath.Join(t.TempDir(), "docker")
	text := "#!/bin/sh\ncase $1 in\ninspect) if [ -e \"$0.started\" ]; then echo '" + show(true) + "'; else echo '" + show(running) + "'; fi ;;\nexec) ;;\n" + cases + "\n*) exit 9 ;;\nesac\n"
	if err := os.WriteFile(script, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
	saved := dockerCheck
	t.Cleanup(func() { dockerCheck = saved })
	dockerCheck = func() (string, error) { return script, nil }
}

// TestServesOnItsSocket: a container that runs as the config asks serves only
// where its socket answers; a socket directory without the server is an error
// with the way out.
func TestServesOnItsSocket(t *testing.T) {
	dsn := os.Getenv("GRAFT_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("GRAFT_TEST_PG_DSN is not set: run graft test")
	}
	cfg := serverConfig(t, dsn)
	if !cfg.Socket {
		t.Skipf("%s is not a socket database", dsn)
	}
	db := &DB{Cfg: cfg, Log: &bytes.Buffer{}, Served: true}
	fakeContainer(t, db, true, "")
	if !db.Serves(t.Context()) {
		t.Error("a server that answers on its socket does not serve")
	}
	if err := db.CheckSocket(t.Context()); err != nil {
		t.Error(err)
	}
	empty := *cfg
	empty.SocketDir = t.TempDir()
	db = &DB{Cfg: &empty, Log: &bytes.Buffer{}, Served: true}
	fakeContainer(t, db, true, "")
	if db.Serves(t.Context()) {
		t.Error("a server serves on a socket that is not there")
	}
	if err := db.CheckSocket(t.Context()); err == nil || !strings.Contains(err.Error(), "does not answer on "+empty.Where()) || !strings.Contains(err.Error(), "docker rm -f -v "+cfg.Container) {
		t.Errorf("a socket directory without a server: %v", err)
	}
	fakeContainer(t, &DB{Cfg: cfg}, false, "")
	if (&DB{Cfg: cfg, Log: &bytes.Buffer{}}).Serves(t.Context()) {
		t.Error("a stopped container serves")
	}
}
