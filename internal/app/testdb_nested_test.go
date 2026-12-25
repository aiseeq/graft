package app

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/tasks"
)

// TestTestDBUnderAnotherGraftFollowsItsTree: a graft in a step that a graft
// above gave a DSN migrates the server from its own tree at every call; a
// changed migration gets a database of its own, the old set its first one.
func TestTestDBUnderAnotherGraftFollowsItsTree(t *testing.T) {
	u, _, port, password := testPGSocket(t)
	for _, tc := range []struct{ name, migrations string }{
		{"a database per migration set", "migrations"},
		{"one database", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			migration := filepath.Join(root, "migrations", "001.sql")
			if err := os.Mkdir(filepath.Dir(migration), 0o755); err != nil {
				t.Fatal(err)
			}
			log := filepath.Join(root, "migrated")
			cfg := &config.Config{Lock: config.Lock{Timeout: time.Minute}, TestDB: &config.TestDB{
				Container: "graft-test-pg", Port: 5432, User: u.User.Username(), Password: password, Migrations: tc.migrations,
				Database: strings.TrimPrefix(u.Path, "/"), DSNVar: "PROJECTA_TEST_DSN", ReadyTimeout: 10 * time.Second,
				Migrate: config.TestDBCommand{Argv: []string{"sh", "-c", `cat "$1" >> "$2"`, "sh", migration, log}, Source: "migrate"},
			}}
			t.Setenv(tasks.HeavyOriginEnv, "host")
			t.Setenv(tasks.TestDBSocketEnv, "")
			t.Setenv(tasks.TestDBPortEnv, strconv.Itoa(port))
			call := func(content string) string {
				t.Helper()
				if err := os.WriteFile(migration, []byte(content+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				db, err := (&App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}).testDB(t.Context(), root, cfg)
				if err != nil {
					t.Fatalf("with migration %q: %v", content, err)
				}
				if db.Given {
					t.Errorf("with migration %q: the DSN of the graft above counts as set by a person", content)
				}
				return db.DSN
			}
			outer := call("one")
			// What the graft above sets for its step.
			t.Setenv(cfg.TestDB.DSNVar, outer)
			t.Setenv(tasks.TestDBDSNEnv, tasks.GivenDSN(cfg.TestDB, outer))
			same, changed, back := call("one"), call("two"), call("one")
			if same != outer || back != outer {
				t.Errorf("the same migrations got other databases: %q, then %q, want %q", same, back, outer)
			}
			if own := changed != outer; own != (tc.migrations != "") {
				t.Errorf("a changed migration got %q, the first set %q", changed, outer)
			}
			if data, err := os.ReadFile(log); err != nil || string(data) != "one\none\ntwo\none\n" {
				t.Errorf("migrated with %q, %v; want every call from the tree as it was", data, err)
			}
		})
	}
}

// TestTestDBGivenByAPersonStays: a DSN other than the one a graft above gave
// is taken as it is, with no migrate, and so is one with no graft above, one
// given for the database of another repository, and one in a dsn_var that is
// named as TestDBDSNEnv.
func TestTestDBGivenByAPersonStays(t *testing.T) {
	const dsn = "postgres://user@ci-host/app_test"
	for _, above := range []string{"", "projecta-test postgres://user@127.0.0.1:5432/app_test", "projectb-test " + dsn, dsn} {
		t.Run("above "+above, func(t *testing.T) {
			root := t.TempDir()
			cfg := &config.Config{TestDB: &config.TestDB{Container: "projecta-test", Port: 5432, Database: "app_test", User: "user",
				DSNVar: "PROJECTA_TEST_DSN", Migrate: config.TestDBCommand{Argv: []string{"false"}, Source: "migrate"}}}
			t.Setenv(cfg.TestDB.DSNVar, dsn)
			t.Setenv(tasks.TestDBDSNEnv, above)
			got, err := (&App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}).testDB(t.Context(), root, cfg)
			if err != nil || got.DSN != dsn || !got.Given {
				t.Fatalf("got %+v, %v; want the given DSN", got, err)
			}
		})
	}
}
