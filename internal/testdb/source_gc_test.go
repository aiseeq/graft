package testdb

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/jackc/pgx/v5"
)

func TestMigrationSetStartupGC(t *testing.T) {
	dsn := os.Getenv("GRAFT_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("GRAFT_TEST_PG_DSN is not set: run graft test")
	}
	parsed, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	// The test server is shared by every graft test run on the machine: a
	// stem of this process keeps two runs from creating the same databases.
	stem := "shop" + strconv.Itoa(os.Getpid()) + "_test"
	cfg := &config.TestDB{Database: stem + config.SourceSuffix, User: parsed.User, Password: parsed.Password,
		Port: int(parsed.Port), Socket: true, SocketDir: parsed.Host}
	a := stem + "_aaaaaaaa"
	aSource, aTemplate := a+config.SourceSuffix, a+"_template"
	dead := a + "_dead_000000000001p00000000001"
	live := a + "_live_000000000abcp00000000002"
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
	if _, err := admin.Exec(context.Background(), "COMMENT ON DATABASE "+aSource+" IS 'graft used "+time.Now().UTC().Format(time.RFC3339)+"'"); err != nil {
		t.Fatal(err)
	}
	db := &DB{Cfg: cfg, Log: os.Stderr, Source: bSource}
	if err := db.prepareSource(context.Background(), db.Source); err != nil {
		t.Fatal(err)
	}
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

// TestConfiguredSourceIsMarkedUsed: a run without test_db.migrations uses the
// configured source and marks it used, so a later run of a migration set
// keeps it.
func TestConfiguredSourceIsMarkedUsed(t *testing.T) {
	dsn := os.Getenv("GRAFT_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("GRAFT_TEST_PG_DSN is not set: run graft test")
	}
	parsed, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	stem := "cart" + strconv.Itoa(os.Getpid()) + "_test" // a stem of this process, as in TestMigrationSetStartupGC
	cfg := &config.TestDB{Database: stem + config.SourceSuffix, User: parsed.User, Password: parsed.Password,
		Port: int(parsed.Port), Socket: true, SocketDir: parsed.Host}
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
	if err := plain.prepareSource(t.Context(), base); err != nil {
		t.Fatal(err)
	}
	withSets := &DB{Cfg: cfg, Log: os.Stderr, Source: set}
	if err := withSets.prepareSource(t.Context(), set); err != nil {
		t.Fatal(err)
	}
	if !exists(base) {
		t.Fatalf("%s was dropped though a run without migrations had just used it", base)
	}
	// A configured source that cleanup dropped comes back for the next run
	// without migrations, which then fills it.
	if _, err := admin.Exec(t.Context(), "DROP DATABASE "+base+" WITH (FORCE)"); err != nil {
		t.Fatal(err)
	}
	if err := plain.prepareSource(t.Context(), base); err != nil {
		t.Fatal(err)
	}
	if !exists(base) {
		t.Fatalf("%s was not created again for a run without migrations", base)
	}
}
