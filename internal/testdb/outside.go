package testdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/jackc/pgx/v5"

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
	Database     string        `json:"database"`
	User         string        `json:"user"`
	Password     string        `json:"password"`
	Settings     []string      `json:"settings"`
	Tmpfs        string        `json:"tmpfs,omitempty"`
	ReadyTimeout time.Duration `json:"ready_timeout"`
}

// ServerOf is the Server part of cfg.
func ServerOf(cfg *config.TestDB) Server {
	return Server{Image: cfg.Image, Container: cfg.Container, Port: cfg.Port, Database: cfg.Database, User: cfg.User,
		Password: cfg.Password, Settings: cfg.Settings, Tmpfs: cfg.Tmpfs, ReadyTimeout: cfg.ReadyTimeout}
}

// ReadServer reads a Server as JSON from in and makes it a test_db section,
// checked as .graft.yaml's is; a socket database has no Server form.
func ReadServer(in io.Reader) (*config.TestDB, error) {
	var s Server
	dec := json.NewDecoder(in)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("reading the test database server on stdin: %w", err)
	}
	cfg := &config.TestDB{Image: s.Image, Container: s.Container, Port: s.Port, Database: s.Database, User: s.User,
		Password: s.Password, Settings: s.Settings, Tmpfs: s.Tmpfs, ReadyTimeout: s.ReadyTimeout}
	if err := config.ValidateTestDB(cfg); err != nil {
		return nil, fmt.Errorf("the test database server on stdin: %w", err)
	}
	return cfg, nil
}

// holdLock is the advisory lock, a two-key one as cleanupLock, a graft holds
// while it migrates a server brought up outside its sandbox: the file lock
// of testDBLock is in that sandbox's own home, which no other run sees.
const holdLock = "SELECT pg_advisory_lock(1735551604, 2)"

// Hold takes holdLock on the server and returns what releases it: grafts in
// different sandboxes then migrate one at a time, as they do under the
// file lock here.
func (d *DB) Hold(ctx context.Context) (func() error, error) {
	conn, err := pgx.Connect(ctx, d.Cfg.DSN("postgres"))
	if err != nil {
		return nil, fmt.Errorf("connecting to %s for its migration lock: %w", d.Cfg.Container, err)
	}
	if _, err := query(ctx, conn, holdLock); err != nil {
		return nil, errors.Join(fmt.Errorf("the migration lock of %s: %w", d.Cfg.Container, err), conn.Close(context.WithoutCancel(ctx)))
	}
	// Closing the connection releases the lock.
	return func() error { return conn.Close(context.WithoutCancel(ctx)) }, nil
}
