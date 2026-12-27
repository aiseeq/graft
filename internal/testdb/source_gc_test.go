package testdb

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/jackc/pgx/v5"
)

func TestMigrationSetStartupGC(t *testing.T) {
	dsn := os.Getenv("GRAFT_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("GRAFT_TEST_PG_DSN is not set: run graft test")
	}
	stem := "graft_testdb_" + runID() + "_shop"
	cfg := serverConfig(t, dsn)
	cfg.Database = stem + config.SourceSuffix
	a := stem + "_aaaaaaaa"
	aSource, aTemplate := a+config.SourceSuffix, a+"_template"
	dead := a + "_000000000001p00000000001"
	live := a + "_000000000abcp00000000002"
	baseSource, baseTemplate := stem+config.SourceSuffix, stem+"_template"
	baseCopy := stem + "_legacy_copy"                       // no owner key: not a copy graft can judge
	baseOrphan := stem + "_x_000000000def" + "p00000000003" // a copy of the configured source, owner gone
	foreign := stem + "_extra" + config.SourceSuffix        // another database under the stem
	keyConfig, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	keyConfig.Database = "postgres"
	keyConn, err := pgx.ConnectConfig(context.Background(), keyConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer keyConn.Close(context.Background())
	if _, err := keyConn.Exec(context.Background(), "SELECT pg_advisory_lock($1)", int64(0xabc)); err != nil {
		t.Fatal(err)
	}
	held, err := ownerKeys(context.Background(), keyConn)
	if err != nil {
		t.Fatal(err)
	}
	if !held[0xabc] {
		t.Fatalf("owner key 0xabc is not visible to cleanup")
	}
	admin, err := pgx.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	bSource := stem + "_bbbbbbbb" + config.SourceSuffix
	created := []string{aSource, aTemplate, dead, live, baseSource, baseTemplate, baseCopy, baseOrphan, foreign, bSource}
	for _, name := range created {
		if _, err := admin.Exec(context.Background(), "CREATE DATABASE "+name); err != nil {
			t.Fatal(err)
		}
		name := name
		t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") })
	}
	// Even a set past the full retention period keeps a live owner's copy.
	if _, err := admin.Exec(context.Background(), "COMMENT ON DATABASE "+aSource+" IS 'graft used "+time.Now().Add(-8*24*time.Hour).UTC().Format(time.RFC3339)+"'"); err != nil {
		t.Fatal(err)
	}
	db := &DB{Cfg: cfg, Log: os.Stderr, Source: bSource}
	prepare(t, db)
	for name, want := range map[string]bool{
		dead: false, live: true, aSource: true, aTemplate: true,
		baseSource: false, baseTemplate: false, baseCopy: true, baseOrphan: false, foreign: true,
	} {
		var count int
		if err := admin.QueryRow(context.Background(), "SELECT count(*) FROM pg_database WHERE datname=$1", name).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if (count == 1) != want {
			t.Errorf("%s exists=%v, want %v", name, count == 1, want)
		}
	}
}

type migrationGC struct {
	db    *DB
	admin *pgx.Conn
}

// runID tells the databases of this run from those of other test runs on the
// server; a pid would not, every sandbox has pids of its own.
var runID = sync.OnceValue(func() string { return fmt.Sprintf("%08x", rand.Uint32()) })

// serverConfig is the config of the server dsn names, on a socket or a port.
func serverConfig(t *testing.T, dsn string) *config.TestDB {
	t.Helper()
	parsed, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	return &config.TestDB{Container: "graft-test-pg", User: parsed.User, Password: parsed.Password, Database: parsed.Database,
		Port: int(parsed.Port), Socket: filepath.IsAbs(parsed.Host), SocketDir: parsed.Host,
		Settings: config.DefaultTestDBSettings, ReadyTimeout: 10 * time.Second}
}

func newMigrationGC(t *testing.T) *migrationGC {
	t.Helper()
	dsn := os.Getenv("GRAFT_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("GRAFT_TEST_PG_DSN is not set: run graft test")
	}
	ctx := t.Context()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	stem := "projecta_test_" + runID()
	cfg := serverConfig(t, dsn)
	cfg.Database, cfg.Migrations = stem+config.SourceSuffix, "migrations"
	root := t.TempDir()
	current := writeMigrationSet(t, cfg, root, "SELECT 1")
	gc := &migrationGC{db: New(cfg, os.Stderr, current, root), admin: admin}
	gc.create(t, current)
	return gc
}

func writeMigrationSet(t *testing.T, cfg *config.TestDB, root, sql string) string {
	t.Helper()
	dir := filepath.Join(root, cfg.Migrations)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "1.sql"), []byte(sql), 0o600); err != nil {
		t.Fatal(err)
	}
	src, err := SourceFor(cfg, root)
	if err != nil {
		t.Fatal(err)
	}
	return src
}

func (gc *migrationGC) create(t *testing.T, name string) {
	t.Helper()
	if _, err := gc.admin.Exec(t.Context(), "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := gc.admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name); err != nil {
			t.Error(err)
		}
	})
}

func templateName(src string) string {
	return strings.TrimSuffix(src, config.SourceSuffix) + "_template"
}

func (gc *migrationGC) markUsed(t *testing.T, src string, age time.Duration) {
	t.Helper()
	used := time.Now().Add(-age).UTC().Format(time.RFC3339)
	if _, err := gc.admin.Exec(t.Context(), "COMMENT ON DATABASE "+src+" IS 'graft used "+used+"'"); err != nil {
		t.Fatal(err)
	}
}

func (gc *migrationGC) createSet(t *testing.T, src string, age time.Duration) {
	t.Helper()
	gc.create(t, src)
	gc.create(t, templateName(src))
	gc.markUsed(t, src, age)
}

func (gc *migrationGC) checkSet(t *testing.T, src string, want bool, copies ...string) {
	t.Helper()
	for _, name := range append([]string{src, templateName(src)}, copies...) {
		if exists := gc.exists(t, name); exists != want {
			t.Errorf("%s exists=%v, want %v", name, exists, want)
		}
	}
}

func (gc *migrationGC) exists(t *testing.T, name string) bool {
	t.Helper()
	var exists bool
	if err := gc.admin.QueryRow(t.Context(), "SELECT EXISTS (SELECT FROM pg_database WHERE datname=$1)", name).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	return exists
}

// prepare runs prepareSource for the source of db, without holdLock.
func prepare(t *testing.T, db *DB) {
	t.Helper()
	conn, err := db.open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if _, err := db.prepareSource(t.Context(), conn, db.Source); err != nil {
		t.Fatal(err)
	}
}

func (gc *migrationGC) run(t *testing.T) {
	t.Helper()
	prepare(t, gc.db)
}

func TestMigrationSetWorktrees(t *testing.T) {
	gc := newMigrationGC(t)
	root, cfg := gc.db.Root, gc.db.Cfg
	unused, recent, expired := cfg.SourceName("aaaaaaaa"), cfg.SourceName("bbbbbbbb"), cfg.SourceName("cccccccc")
	gc.createSet(t, unused, 7*time.Hour)
	gc.createSet(t, recent, 5*time.Hour)
	gc.createSet(t, expired, 8*24*time.Hour)
	gc.createSet(t, cfg.Database, 7*time.Hour)

	// A tree copied without .git gives no evidence that a set is unused.
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(root))
	gc.run(t)
	gc.checkSet(t, unused, true)
	gc.checkSet(t, expired, false)

	// The sources of the trees on the machine the copy came from do.
	sent, dropped := cfg.SourceName("eeeeeeee"), cfg.SourceName("ffffffff")
	gc.createSet(t, sent, 7*time.Hour)
	gc.createSet(t, dropped, 7*time.Hour)
	gc.db.LiveSources = []string{unused, sent} // without the source of this run: of another repository
	gc.run(t)
	gc.checkSet(t, dropped, true)
	gc.db.LiveSources = []string{unused, sent, gc.db.Source}
	gc.run(t)
	gc.db.LiveSources = nil
	gc.checkSet(t, unused, true)
	gc.checkSet(t, sent, true)
	gc.checkSet(t, dropped, false)
	gc.checkSet(t, recent, true)

	gittest.Run(t, root, "init", "-q")
	gittest.Run(t, root, "commit", "--allow-empty", "-m", "PROJ-123")
	other := filepath.Join(t.TempDir(), "projectA linked")
	gittest.Run(t, root, "worktree", "add", "--detach", other)
	// Until the linked tree has its migrations, only the seven-day rule applies.
	old := cfg.SourceName("dddddddd")
	gc.createSet(t, old, 8*24*time.Hour)
	gc.run(t)
	gc.checkSet(t, unused, true)
	gc.checkSet(t, old, false)

	// Nor does a link in their place say which set the tree uses.
	link := filepath.Join(other, cfg.Migrations)
	if err := os.Symlink(filepath.Join(root, cfg.Migrations), link); err != nil {
		t.Fatal(err)
	}
	gc.run(t)
	gc.checkSet(t, unused, true)
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}

	// A deleted tree that git still lists holds no set.
	gone := filepath.Join(t.TempDir(), "gone")
	gittest.Run(t, root, "worktree", "add", "--detach", gone)
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	live := writeMigrationSet(t, cfg, other, "SELECT 2")
	gc.createSet(t, live, 7*time.Hour)
	// An inherited hook environment must not redirect worktree discovery.
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "missing"))
	gc.run(t)
	gc.checkSet(t, unused, false)
	gc.checkSet(t, recent, true)
	gc.checkSet(t, live, true)
	gc.checkSet(t, cfg.Database, true)

	gc.markUsed(t, live, 8*24*time.Hour)
	gc.run(t)
	gc.checkSet(t, live, false)
}

func TestMigrationSetConnections(t *testing.T) {
	gc := newMigrationGC(t)
	root, cfg := gc.db.Root, gc.db.Cfg
	gittest.Run(t, root, "init", "-q")
	src := cfg.SourceName("aaaaaaaa")
	stem := strings.TrimSuffix(src, config.SourceSuffix)
	orphan := stem + "_dead_000000000001" + "p00000000001"
	legacy := stem + "_legacy"
	gc.createSet(t, src, 7*time.Hour)
	gc.create(t, legacy)
	for _, tc := range []struct {
		label, database string
		age             time.Duration
	}{
		{"source", src, 7 * time.Hour},
		{"template", templateName(src), 8 * 24 * time.Hour},
		{"legacy", legacy, 8 * 24 * time.Hour},
	} {
		t.Run(tc.label, func(t *testing.T) {
			gc.markUsed(t, src, tc.age)
			gc.create(t, orphan)
			conn, err := pgx.Connect(t.Context(), cfg.DSN(tc.database))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(context.Background())
			gc.run(t)
			gc.checkSet(t, src, true, legacy)
			// A connection elsewhere in the set does not keep a dead run's copy.
			if gc.exists(t, orphan) {
				t.Errorf("%s was kept", orphan)
			}
			if err := conn.Ping(t.Context()); err != nil {
				t.Errorf("cleanup disconnected %s: %v", tc.database, err)
			}
		})
	}
	// The same set is dropped as soon as it is idle.
	gc.markUsed(t, src, 7*time.Hour)
	gc.run(t)
	gc.checkSet(t, src, false, legacy)
}

func TestMigrationSetInvalidMark(t *testing.T) {
	gc := newMigrationGC(t)
	src := gc.db.Cfg.SourceName("aaaaaaaa")
	gc.create(t, src)
	gc.create(t, templateName(src))
	if _, err := gc.admin.Exec(t.Context(), "COMMENT ON DATABASE "+src+" IS 'graft used invalid'"); err != nil {
		t.Fatal(err)
	}
	gc.run(t)
	gc.checkSet(t, src, false)
}

// TestConfiguredSourceIsMarkedUsed: a run without test_db.migrations uses the
// configured source and marks it used, so a later run of a migration set
// keeps it.
func TestConfiguredSourceIsMarkedUsed(t *testing.T) {
	dsn := os.Getenv("GRAFT_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("GRAFT_TEST_PG_DSN is not set: run graft test")
	}
	stem := "graft_testdb_" + runID() + "_cart"
	cfg := serverConfig(t, dsn)
	cfg.Database = stem + config.SourceSuffix
	admin, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	base, set := stem+config.SourceSuffix, stem+"_cccccccc"+config.SourceSuffix
	for _, name := range []string{base, set} {
		if _, err := admin.Exec(t.Context(), "CREATE DATABASE "+name); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") })
	}
	exists := func(name string) bool {
		var n int
		if err := admin.QueryRow(t.Context(), "SELECT count(*) FROM pg_database WHERE datname=$1", name).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	plain := &DB{Cfg: cfg, Log: os.Stderr, Source: base}
	prepare(t, plain)
	withSets := &DB{Cfg: cfg, Log: os.Stderr, Source: set}
	prepare(t, withSets)
	if !exists(base) {
		t.Fatalf("%s was dropped though a run without migrations had just used it", base)
	}
	// A configured source that cleanup dropped comes back for the next run
	// without migrations, which then fills it.
	if _, err := admin.Exec(t.Context(), "DROP DATABASE "+base+" WITH (FORCE)"); err != nil {
		t.Fatal(err)
	}
	prepare(t, plain)
	if !exists(base) {
		t.Fatalf("%s was not created again for a run without migrations", base)
	}
}
