//go:build linux

package testdb

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/lock"
)

// TestServerBroughtUpOutside: a server remote_heavy.test_db brought up
// outside the sandbox is asked on the DSN, docker never: Up creates the
// source and migrates as a refused docker's does, the cgroup is out of
// reach, and a server that does not answer is said to be where
// remote_heavy.test_db brought it up. Hold lets one graft at a time migrate.
func TestServerBroughtUpOutside(t *testing.T) {
	dsn := os.Getenv("GRAFT_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("GRAFT_TEST_PG_DSN is not set: run graft test")
	}
	cfg := socketConfig(t, dsn)
	saved := dockerCheck
	t.Cleanup(func() { dockerCheck = saved })
	dockerCheck = func() (string, error) {
		t.Error("docker asked about a server brought up outside")
		return "", errors.New("docker asked")
	}
	var log bytes.Buffer
	// Up modifies the shared server as graft testdb does: hold its lock, as
	// TestServerWithoutDocker does.
	lockDir, err := config.TestDBDir()
	if err != nil {
		t.Fatal(err)
	}
	lk, err := lock.Acquire(t.Context(), filepath.Join(lockDir, cfg.Container+".lock"), 15*time.Minute, t.Name(), &log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := lk.Release(); err != nil {
			t.Error(err)
		}
	})
	source := sandboxTestSource(t, cfg)
	db := &DB{Cfg: cfg, Log: &log, Source: source, Outside: true}
	ctx := t.Context()
	t.Cleanup(func() {
		conn, err := db.connect(context.Background())
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close(context.Background())
		if _, err := query(context.Background(), conn, "DROP DATABASE IF EXISTS "+source+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	})
	release, err := db.Hold(ctx)
	if err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if second, err := db.Hold(short); err == nil {
		_ = second()
		t.Fatal("a second Hold got the lock the first holds")
	}
	migrated := false
	if err := db.Up(ctx, func(context.Context) error { migrated = true; return nil }); err != nil {
		t.Fatalf("up: %v\n%s", err, log.String())
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	second, err := db.Hold(ctx)
	if err != nil {
		t.Fatalf("Hold after release: %v", err)
	}
	if err := second(); err != nil {
		t.Fatal(err)
	}
	if !migrated || !strings.Contains(log.String(), "answers on") || !strings.Contains(log.String(), "creating "+source) {
		t.Errorf("up, migrated %v:\n%s", migrated, log.String())
	}
	if _, err := db.Cgroup(ctx); !errors.Is(err, ErrNoCgroup) {
		t.Errorf("cgroup: %v", err)
	}
	gone := *cfg
	gone.SocketDir = t.TempDir()
	err = (&DB{Cfg: &gone, Log: &log, Source: gone.Database, Outside: true}).Up(ctx, nil)
	if err == nil || !strings.Contains(err.Error(), "does not answer") || !strings.Contains(err.Error(), "where remote_heavy.test_db brought it up") {
		t.Errorf("up with no server: %v", err)
	}
}
