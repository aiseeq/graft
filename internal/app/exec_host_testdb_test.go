package app

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/tasks"
)

// TestExecTestDBOnHostTreeWithoutGit: a graft that remote_heavy's host runs
// a test_db step under (graft exec --test-db, GRAFT_HEAVY_ORIGIN=host)
// finds the project by the tree root it is given, the copy there having no
// Git metadata, and takes the test database there; elsewhere the root
// variable is not read.
func TestExecTestDBOnHostTreeWithoutGit(t *testing.T) {
	tree := t.TempDir()
	dbConfig := "schema: 1\nversion: {mode: none}\ntest_db: {image: postgres:16-alpine, container: projecta-test, port: 5432, database: projecta_test, user: projecta, password: projecta}\n"
	if err := os.WriteFile(filepath.Join(tree, ".graft.yaml"), []byte(dbConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(tree, "pkg")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	const dsn = "postgres://projecta:projecta@hostdb/projecta_test"
	t.Setenv("TEST_DB_DSN", dsn)
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(tree))
	t.Setenv(tasks.TreeRootEnv, tree)
	opts := ExecOptions{Heavy: true, TestDB: true}
	a := &App{Dir: sub, Stdout: io.Discard, Stderr: io.Discard}

	t.Setenv(tasks.HeavyOriginEnv, "host")
	root, cfg, repo, err := a.execProject(opts)
	if err != nil || root != tree || repo != nil || cfg.TestDB == nil {
		t.Fatalf("execProject on the host = (%q, test_db %v, repo %v, %v), want the tree %q and its test_db", root, cfg != nil && cfg.TestDB != nil, repo, err, tree)
	}
	r := tasks.NewRunner(root, cfg, io.Discard, io.Discard)
	if err := a.configureExecRunner(r, root, cfg, opts); err != nil {
		t.Fatal(err)
	}
	db, err := r.TestDB(context.Background())
	if err != nil || db.DSN != dsn {
		t.Fatalf("test database on the host = %q, %v; want %q", db.DSN, err, dsn)
	}

	t.Setenv(tasks.HeavyOriginEnv, "")
	if root, cfg, _, err := a.execProject(opts); err != nil || root != sub || cfg.TestDB != nil {
		t.Fatalf("execProject off the host = (%q, %v), want the directory without a project", root, err)
	}
	t.Setenv(tasks.HeavyOriginEnv, "host")
	a.Dir = t.TempDir()
	if root, cfg, _, err := a.execProject(opts); err != nil || root == tree || cfg.TestDB != nil {
		t.Fatalf("execProject outside the named tree = (%q, %v), want no project", root, err)
	}
}

// TestHostServer: a test_db step on remote_heavy's host whose server
// remote_heavy.test_db brought up takes the port it was given, the rest of
// test_db as configured; elsewhere, or without the port, the configured
// server stands; a port that is none is refused. A socket database is
// reached on the port too.
func TestHostServer(t *testing.T) {
	cfg := &config.TestDB{Image: "postgres:16-alpine", Container: "projecta-test", Port: 5432, Database: "projecta_test", User: "projecta"}
	t.Setenv(tasks.HeavyOriginEnv, "host")
	t.Setenv(tasks.TestDBSocketEnv, "")
	t.Setenv(tasks.TestDBPortEnv, "54321")
	got, err := hostServer(cfg)
	if err != nil || got == nil || got.Port != 54321 || got.Container != cfg.Container || cfg.Port != 5432 {
		t.Fatalf("hostServer = %+v, %v; want the configured server on 54321, the config unchanged", got, err)
	}
	if got.DSN(got.Database) != "postgres://projecta:@127.0.0.1:54321/projecta_test?sslmode=disable" {
		t.Errorf("DSN %q, want the host's 127.0.0.1 on the port given", got.DSN(got.Database))
	}
	for _, port := range []string{"0", "65536", "x"} {
		t.Setenv(tasks.TestDBPortEnv, port)
		if got, err := hostServer(cfg); err == nil {
			t.Errorf("port %q: %+v, want an error", port, got)
		}
	}
	t.Setenv(tasks.TestDBPortEnv, "54321")
	socket := *cfg
	socket.Socket, socket.Port = true, 0
	socket.SocketDir = "/c/s"
	if got, err := hostServer(&socket); err != nil || got == nil ||
		got.DSN(got.Database) != "postgres://projecta:@127.0.0.1:54321/projecta_test?sslmode=disable" || !socket.Socket {
		t.Errorf("socket: %+v, %v, want the host's 127.0.0.1 on the port given, the config unchanged", got, err)
	}
	t.Setenv(tasks.HeavyOriginEnv, "")
	if got, err := hostServer(cfg); got != nil || err != nil {
		t.Errorf("off the host: %+v, %v, want the configured server", got, err)
	}
	t.Setenv(tasks.HeavyOriginEnv, "host")
	t.Setenv(tasks.TestDBPortEnv, "")
	if got, err := hostServer(cfg); got != nil || err != nil {
		t.Errorf("without the port: %+v, %v, want the configured server", got, err)
	}
}

// TestStepTestDBTakesSentSources: only a step on remote_heavy's host takes the
// sources of the work trees from the machine that sent it.
func TestStepTestDBTakesSentSources(t *testing.T) {
	cfg := &config.Config{TestDB: &config.TestDB{Image: "postgres:16-alpine", Container: "projecta-test", Port: 5432, Database: "projecta_test", User: "projecta"}}
	a := &App{Stderr: io.Discard}
	t.Setenv(tasks.TestDBSocketEnv, "")
	t.Setenv(tasks.TestDBPortEnv, "54321")
	t.Setenv(tasks.TestDBSourcesEnv, "source_a,source_b")
	t.Setenv(tasks.HeavyOriginEnv, "host")
	db, err := a.stepTestDB(cfg, "source_a", t.TempDir())
	if err != nil || !db.Outside || !slices.Equal(db.LiveSources, []string{"source_a", "source_b"}) {
		t.Fatalf("on the host: outside=%v sources=%q, %v", db.Outside, db.LiveSources, err)
	}
	t.Setenv(tasks.HeavyOriginEnv, "")
	if db, err = a.stepTestDB(cfg, "source_a", t.TempDir()); err != nil || db.Outside || db.LiveSources != nil {
		t.Fatalf("on this machine: outside=%v sources=%q, %v", db.Outside, db.LiveSources, err)
	}
}
