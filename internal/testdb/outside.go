package testdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/aiseeq/graft/v2/internal/config"
)

// Server is the part of a test_db section that brings the server up, all
// remote_heavy.test_db gets on stdin: the image, the container and how it
// listens. What comes from a work tree, the migrations and the source
// database, stays with the step.
type Server struct {
	Image        string        `json:"image"`
	Container    string        `json:"container"`
	Port         int           `json:"port"`
	FreePort     bool          `json:"free_port,omitempty"`
	Socket       bool          `json:"socket,omitempty"`
	Database     string        `json:"database"`
	User         string        `json:"user"`
	Password     string        `json:"password"`
	Settings     []string      `json:"settings"`
	Tmpfs        string        `json:"tmpfs,omitempty"`
	ReadyTimeout time.Duration `json:"ready_timeout"`
}

// freePortSuffix is of the container that serves a socket database on a port:
// the one under the config's own name serves the socket to runs there.
const freePortSuffix = "-port"

// OutsideContainer is the container remote_heavy.test_db serves cfg from.
func OutsideContainer(cfg *config.TestDB) string {
	if cfg.Socket {
		return cfg.Container + freePortSuffix
	}
	return cfg.Container
}

// ServerOf is the Server part of cfg. A socket database uses a port only when
// the remote command cannot receive its socket directory.
func ServerOf(cfg *config.TestDB, socket bool) Server {
	wantSocket := cfg.Socket && socket
	container := cfg.Container
	if cfg.Socket && !wantSocket {
		container = OutsideContainer(cfg)
	}
	return Server{Image: cfg.Image, Container: container, Port: cfg.Port, FreePort: cfg.Socket && !wantSocket, Socket: wantSocket, Database: cfg.Database, User: cfg.User,
		Password: cfg.Password, Settings: cfg.Settings, Tmpfs: cfg.Tmpfs, ReadyTimeout: cfg.ReadyTimeout}
}

// ReadServer reads a Server as JSON from in and makes it a test_db section,
// checked as .graft.yaml's is.
func ReadServer(in io.Reader) (*config.TestDB, error) {
	var s Server
	dec := json.NewDecoder(in)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("reading the test database server on stdin: %w", err)
	}
	cfg := &config.TestDB{Image: s.Image, Container: s.Container, Port: s.Port, FreePort: s.FreePort, Socket: s.Socket, Database: s.Database, User: s.User,
		Password: s.Password, Settings: s.Settings, Tmpfs: s.Tmpfs, ReadyTimeout: s.ReadyTimeout}
	if err := config.ValidateTestDB(cfg); err != nil {
		return nil, fmt.Errorf("the test database server on stdin: %w", err)
	}
	return cfg, nil
}

// holdLock is the advisory lock, a two-key one as cleanupLock, all grafts
// hold while they migrate a database: the file lock may be in another home.
const holdLock = "SELECT pg_advisory_lock(1735551604, 2)"

// holdLockHolder is the server process that holds holdLock and the name its
// client gave, if any.
const holdLockHolder = "SELECT concat_ws(' ', a.pid, nullif(a.application_name, '')) FROM pg_locks l JOIN pg_stat_activity a USING (pid)" +
	" WHERE l.locktype = 'advisory' AND l.classid = 1735551604 AND l.objid = 2 AND l.objsubid = 2 AND l.granted"

// lockNotAvailable is the SQLSTATE of a statement lock_timeout ended.
const lockNotAvailable = "55P03"

// Hold takes holdLock on the server and returns what releases it: grafts in
// different sandboxes migrate one at a time. It waits as for that one, until
// ctx ends, saying so every interval.
func (d *DB) Hold(ctx context.Context, interval time.Duration) (func() error, error) {
	conn, err := d.open(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s does not answer on %s: %w", d.Cfg.Container, d.Cfg.Where(), err)
	}
	if err := d.waitHoldLock(ctx, conn, interval); err != nil {
		return nil, errors.Join(fmt.Errorf("the migration lock of %s: %w", d.Cfg.Container, err), conn.Close(context.WithoutCancel(ctx)))
	}
	// Closing the connection releases the lock.
	return func() error { return conn.Close(context.WithoutCancel(ctx)) }, nil
}

// waitHoldLock takes holdLock on conn. The server ends the wait every
// interval (lock_timeout), for a line about it, and the wait starts again.
func (d *DB) waitHoldLock(ctx context.Context, conn *pgx.Conn, interval time.Duration) error {
	// 0 would turn the timeout off, and the server takes no more than an int32.
	ms := min(max(interval.Milliseconds(), 1), math.MaxInt32)
	// A statement_timeout of the config's settings would end the wait.
	if _, err := query(ctx, conn, fmt.Sprintf("SET lock_timeout = %d; SET statement_timeout = 0", ms)); err != nil {
		return err
	}
	start := time.Now()
	for {
		_, err := query(ctx, conn, holdLock)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != lockNotAvailable {
			return err
		}
		rows, err := query(ctx, conn, holdLockHolder)
		if err != nil {
			return err
		}
		held := ""
		if len(rows) > 0 {
			held = " (held by server process " + rows[0][0] + ")"
		}
		fmt.Fprintf(d.Log, "graft: still waiting for the migration lock of %s%s, waited %s\n", d.Cfg.Container, held, time.Since(start).Round(time.Millisecond))
	}
}
