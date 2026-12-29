package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// fakeMigrate is a migration tool that marks its database dirty for the time
// of a file and refuses a dirty one, over a new connection for each step. At
// the place the file hold names, start or a version, it waits while that exists.
const fakeMigrate = `#!/bin/sh
db=${1#*:app@/}; db=${db%%\?*}
sql() { docker exec -i "$CONTAINER" psql -h 127.0.0.1 -U app -d "$db" -v ON_ERROR_STOP=1 -qtA "$@"; }
pause() {
  [ "$(cat hold 2>/dev/null)" = "$1" ] || return 0
  : > held
  while [ -e hold ]; do sleep 0.05; done
}
echo "start $$" >> runs.txt
pause start
sql -c 'create table if not exists schema_migrations(version int, dirty bool)' || exit 1
if ! dirty=$(sql -c 'select 1 from schema_migrations where dirty'); then
  echo "end $$" >> runs.txt; exit 1
fi
if [ -n "$dirty" ]; then
  echo "Dirty database version" >&2; echo "end $$" >> runs.txt; exit 1
fi
for f in migrations/*.sql; do
  v=$(basename "$f" .sql)
  if ! applied=$(sql -c "select 1 from schema_migrations where version >= $v"); then
    echo "end $$" >> runs.txt; exit 1
  fi
  [ -z "$applied" ] || continue
  sql -c "delete from schema_migrations; insert into schema_migrations values ($v, true)" || exit 1
  pause "$v"
  sql < "$f" || { echo "end $$" >> runs.txt; exit 1; }
  sql -c 'update schema_migrations set dirty = false' || exit 1
done
echo "end $$" >> runs.txt
`

type interruptedDB struct {
	*fixture
	container, cache, base string
}

func newInterruptedDB(t *testing.T) *interruptedDB {
	t.Helper()
	if os.Getenv("GRAFT_TEST_DOCKER") != "1" {
		t.Skip("set GRAFT_TEST_DOCKER=1 to run against docker")
	}
	container := testDBContainer(t, "graft-it-testdb-broken")
	f := tasksRepo(t, "", map[string]string{
		"migrate.sh":         fakeMigrate,
		"migrations/001.sql": "create table a(n int);\n",
		"migrations/002.sql": "create table b(n int);\n",
	})
	cache := shortCache(t)
	f.env = append(f.env, "XDG_CACHE_HOME="+cache, "CONTAINER="+container)
	return &interruptedDB{fixture: f, container: container, cache: cache, base: f.read(".graft.yaml")}
}

// in is d for the subtest t.
func (d *interruptedDB) in(t *testing.T) *interruptedDB {
	f := *d.fixture
	f.t = t
	sub := *d
	sub.fixture = &f
	return &sub
}

// use points the config at database; more are further lines of test_db.
func (d *interruptedDB) use(database, more string) {
	d.t.Helper()
	d.write(".graft.yaml", d.base+fmt.Sprintf(`test_db:
  image: postgres:18-alpine
  container: %s
  socket: true
  database: %s
  user: app
  password: app
%s  migrate: [sh, migrate.sh, '${TEST_DB_DSN}']
`, d.container, database, more))
}

func (d *interruptedDB) psql(db, sql string) string {
	d.t.Helper()
	out, err := exec.Command("docker", "exec", d.container, "psql", "-U", "app", "-d", db, "-tAc", sql).CombinedOutput()
	if err != nil {
		d.t.Fatalf("psql %s: %v\n%s", sql, err, out)
	}
	return strings.TrimSpace(string(out))
}

// source is the database of the last migration set, or the configured one.
func (d *interruptedDB) source(database string) string {
	d.t.Helper()
	stem := strings.TrimSuffix(database, "_source")
	return d.psql("postgres", "select datname from pg_database where datname ~ '^"+stem+"(_[0-9a-f]{8})?(_source)?$' order by length(datname) desc, oid desc limit 1")
}

// wantSchema fails unless the source has the tables of all the migrations.
func (d *interruptedDB) wantSchema(source, want string) {
	d.t.Helper()
	got := d.psql(source, "select string_agg(relname, ',' order by relname) from pg_class where relkind = 'r' and relnamespace = 'public'::regnamespace")
	if got != want {
		d.t.Errorf("tables of %s: %s, want %s", source, got, want)
	}
}

// heldUp starts graft testdb up and returns once its migration waits at place.
func (d *interruptedDB) heldUp(place string) *runningGraft {
	d.t.Helper()
	d.write("hold", place)
	if err := os.RemoveAll(d.path("held")); err != nil {
		d.t.Fatal(err)
	}
	g := startGraft(d.t, d.fixture, "testdb", "up")
	for deadline := time.Now().Add(graftRunLimit); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(d.path("held")); err == nil {
			return g
		}
		if time.Now().After(deadline) {
			d.t.Fatalf("the migration did not reach %s:\n%s", place, g.out.String())
		}
	}
}

func (d *interruptedDB) letGo() {
	d.t.Helper()
	if err := os.Remove(d.path("hold")); err != nil {
		d.t.Fatal(err)
	}
}

// TestTestDBInterruptedMigration: a run stopped in the middle of its
// migration leaves nothing the next one stumbles over, for the source of a
// migration set, a configured one and one of a plain name alike.
func TestTestDBInterruptedMigration(t *testing.T) {
	d := newInterruptedDB(t)
	for _, tc := range []struct{ name, database, more string }{
		// The first: the image creates this database, not graft.
		{"plain", "plain_test", ""},
		{"configured", "conf_test_source", ""},
		{"set", "sets_test_source", "  migrations: migrations\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := d.in(t)
			d.use(tc.database, tc.more)
			g := d.heldUp("002")
			if err := g.cmd.Process.Signal(syscall.SIGTERM); err != nil { //nolint:raw-process-kill // The test verifies what a graft stopped by this very signal leaves.
				t.Fatal(err)
			}
			select {
			case err := <-g.done:
				if err == nil {
					t.Errorf("an interrupted up succeeded:\n%s", g.out.String())
				}
			case <-time.After(graftRunLimit):
				t.Fatalf("an interrupted up still ran after %s:\n%s", graftRunLimit, g.out.String())
			}
			d.letGo()
			out := d.mustGraft("testdb", "up")
			d.wantSchema(d.source(tc.database), "a,b,schema_migrations")
			if !strings.Contains(out, "an earlier migration did not finish") {
				t.Errorf("up does not say why it created the source again:\n%s", out)
			}
		})
	}
}

// TestTestDBBrokenMigration: the error of a broken file is in the output of
// every run until the file is fixed: on a new source, and in a file that a
// migrated set gets.
func TestTestDBBrokenMigration(t *testing.T) {
	d := newInterruptedDB(t)
	broken := func(d *interruptedDB, file string) {
		d.t.Helper()
		d.write(file, "create tabel c(n int);\n")
		for run := 1; run <= 3; run++ {
			d.write("runs.txt", "")
			out, code := d.graft("", "testdb", "up")
			if ran := len(d.lines("runs.txt")); run == 1 && ran != 2 {
				d.t.Errorf("the first run with a broken %s did not migrate once: %d lines\n%s", file, ran, out)
			}
			if code == 0 || !strings.Contains(out, `syntax error at or near "tabel"`) {
				d.t.Errorf("run %d with a broken %s: exit %d\n%s", run, file, code, out)
			}
		}
	}
	for _, tc := range []struct{ name, database, more string }{
		{"configured", "conf_test_source", ""},
		{"set", "sets_test_source", "  migrations: migrations\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := d.in(t)
			d.use(tc.database, tc.more)
			broken(d, "migrations/002.sql")
			d.write("migrations/002.sql", "create table b(n int);\n")
			d.mustGraft("testdb", "up")
			d.wantSchema(d.source(tc.database), "a,b,schema_migrations")
			if tc.more == "" {
				return
			}
			broken(d, "migrations/003.sql")
			d.write("migrations/003.sql", "create table c(n int);\n")
			d.mustGraft("testdb", "up")
			d.wantSchema(d.source(tc.database), "a,b,c,schema_migrations")
			if err := os.Remove(d.path("migrations/003.sql")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestTestDBKilledDuringMigration: the migration of a graft killed outright
// goes on; the next run waits for its end and then migrates.
func TestTestDBKilledDuringMigration(t *testing.T) {
	d := newInterruptedDB(t)
	d.use("sets_test_source", "  migrations: migrations\n")
	g := d.heldUp("002")
	if err := g.cmd.Process.Kill(); err != nil { //nolint:raw-process-kill // The test kills graft alone: its migration must stay alive.
		t.Fatal(err)
	}
	// g.done waits for the output, which the migration still holds open.
	next := startGraft(t, d.fixture, "testdb", "up")
	for deadline := time.Now().Add(graftRunLimit); ; time.Sleep(50 * time.Millisecond) {
		if d.psql("postgres", "select count(*) from pg_locks where locktype = 'advisory' and not granted") != "0" {
			break
		}
		if time.Now().After(deadline) || len(d.lines("runs.txt")) > 1 {
			t.Fatalf("the next run did not wait for the migration left alive, runs %q:\n%s", d.lines("runs.txt"), next.out.String())
		}
	}
	d.letGo()
	next.end(t)
	runs := d.lines("runs.txt")
	if len(runs) != 4 || runs[1] != strings.Replace(runs[0], "start", "end", 1) || runs[3] != strings.Replace(runs[2], "start", "end", 1) {
		t.Errorf("the migrations ran side by side, or not twice: %q", runs)
	}
	d.wantSchema(d.source("sets_test_source"), "a,b,schema_migrations")
}

// TestTestDBReadySourceStays: a run on a migrated source migrates it again
// and keeps it with its data.
func TestTestDBReadySourceStays(t *testing.T) {
	d := newInterruptedDB(t)
	for i, tc := range []struct{ name, database, more string }{
		{"plain", "plain_test", ""},
		{"configured", "conf_test_source", ""},
		{"set", "sets_test_source", "  migrations: migrations\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := d.in(t)
			d.use(tc.database, tc.more)
			d.mustGraft("testdb", "up")
			source := d.source(tc.database)
			d.psql(source, "insert into a values (42)")
			d.mustGraft("testdb", "up")
			if got := d.psql(source, "select n from a"); got != "42" {
				t.Errorf("the data after a second run: %q", got)
			}
			if runs := d.lines("runs.txt"); len(runs) != 4*(i+1) {
				t.Errorf("the migrations did not run each time: %q", runs)
			}
		})
	}
}

// TestTestDBMigrationOnFullServer: a migration refused a connection runs again
// once the server has one: a new source, left half migrated, is whole after
// that, and a migrated one keeps its data.
func TestTestDBMigrationOnFullServer(t *testing.T) {
	d := newInterruptedDB(t)
	settings := "  settings: [fsync=off, max_connections=8]\n"
	// says waits for up to print words, while it goes on.
	says := func(d *interruptedDB, g *runningGraft, words string) {
		d.t.Helper()
		for deadline := time.Now().Add(graftRunLimit); !strings.Contains(g.out.String(), words); time.Sleep(20 * time.Millisecond) {
			select {
			case err := <-g.done:
				d.t.Fatalf("up ended without %q: %v\n%s", words, err, g.out.String())
			default:
			}
			if time.Now().After(deadline) {
				d.t.Fatalf("up does not say %q:\n%s", words, g.out.String())
			}
		}
	}
	// lingering is a source a session of the refused migration stays in.
	refusedUp := func(d *interruptedDB, place, lingering string) {
		d.t.Helper()
		g := d.heldUp(place)
		leave := func() {}
		if lingering != "" {
			conn, err := pgx.Connect(d.t.Context(), d.dsn(d.source(lingering)))
			if err != nil {
				d.t.Fatal(err)
			}
			leave = func() { _ = conn.Close(context.Background()) }
			d.t.Cleanup(leave)
		}
		release := d.fillServer()
		d.letGo()
		says(d, g, "had no connection free")
		release()
		if lingering != "" {
			says(d, g, "is still connected to")
		}
		leave()
		g.end(d.t)
		if !strings.Contains(g.out.String(), "too many clients already") {
			d.t.Errorf("up does not show the words of the server:\n%s", g.out.String())
		}
	}
	t.Run("new", func(t *testing.T) {
		d := d.in(t)
		d.use("sets_test_source", "  migrations: migrations\n"+settings)
		refusedUp(d, "002", "sets_test_source")
		starts := 0
		for _, line := range d.lines("runs.txt") {
			if strings.HasPrefix(line, "start") {
				starts++
			}
		}
		if starts != 2 {
			t.Errorf("%d migrations, want the refused one and one on a source created anew", starts)
		}
		d.wantSchema(d.source("sets_test_source"), "a,b,schema_migrations")
	})
	t.Run("migrated", func(t *testing.T) {
		d := d.in(t)
		d.use("conf_test_source", settings)
		d.mustGraft("testdb", "up")
		d.psql("conf_test_source", "insert into a values (42)")
		refusedUp(d, "start", "")
		if got := d.psql("conf_test_source", "select n from a"); got != "42" {
			t.Errorf("the data after a refused run: %q", got)
		}
	})
}

func (d *interruptedDB) dsn(database string) string {
	return fmt.Sprintf("host=%s user=app password=app dbname=%s", filepath.Join(d.cache, "graft", "testdb", d.container), database)
}

// fillServer takes every connection the server has left, until release.
func (d *interruptedDB) fillServer() (release func()) {
	d.t.Helper()
	var taken []*pgx.Conn
	release = func() {
		for _, conn := range taken {
			_ = conn.Close(context.Background())
		}
		taken = nil
	}
	d.t.Cleanup(release)
	for {
		conn, err := pgx.Connect(d.t.Context(), d.dsn("postgres"))
		if refusal, ok := errors.AsType[*pgconn.PgError](err); ok && refusal.Code == "53300" {
			return release
		}
		if err != nil {
			d.t.Fatal(err)
		}
		taken = append(taken, conn)
	}
}

// TestTestDBMoreStepsThanConnections: steps on a host, which share no file
// lock, all finish on a server with fewer connections than there are steps.
func TestTestDBMoreStepsThanConnections(t *testing.T) {
	d := newInterruptedDB(t)
	d.use("sets_test_source", "  migrations: migrations\n  settings: [fsync=off, max_connections=8]\n")
	d.mustGraft("testdb", "up")
	d.write("migrations/003.sql", "create table c(n int);\n")
	d.env = append(d.env, "GRAFT_HEAVY_ORIGIN=host", "GRAFT_TESTDB_SOCKET="+filepath.Join(d.cache, "graft", "testdb", d.container))
	steps := make([]*runningGraft, 12)
	for i := range steps {
		steps[i] = startGraft(t, d.fixture, "exec", "--test-db", "--", helperBin, "ok")
	}
	limit := time.After(2 * time.Minute)
	for i, g := range steps {
		select {
		case err := <-g.done:
			if err != nil {
				t.Errorf("step %d: %v\n%s", i, err, g.out.String())
			}
		case <-limit:
			t.Fatalf("step %d did not finish:\n%s", i, g.out.String())
		}
	}
	d.wantSchema(d.source("sets_test_source"), "a,b,c,schema_migrations")
}

// TestTestDBMissingProgram: a migrate that cannot start, for want of its
// program or of a variable, does not touch the database however often it runs.
func TestTestDBMissingProgram(t *testing.T) {
	d := newInterruptedDB(t)
	d.use("conf_test_source", "")
	d.mustGraft("testdb", "up")
	d.psql("conf_test_source", "insert into a values (42)")
	good := d.read(".graft.yaml")
	for _, tc := range []struct{ migrate, want string }{
		{"[no-such-migration-tool]", "no-such-migration-tool"},
		{"[./no-such-migration-tool]", "no-such-migration-tool"},
		{"[sh, migrate.sh, '${NO_SUCH_VARIABLE}']", "NO_SUCH_VARIABLE"},
	} {
		d.write(".graft.yaml", strings.Replace(good, "[sh, migrate.sh, '${TEST_DB_DSN}']", tc.migrate, 1))
		for range 3 {
			if out, code := d.graft("", "testdb", "up"); code == 0 || !strings.Contains(out, tc.want) {
				t.Errorf("migrate %s: exit %d\n%s", tc.migrate, code, out)
			}
		}
		if got := d.psql("conf_test_source", "select n from a"); got != "42" {
			t.Fatalf("the data after migrate %s: %q", tc.migrate, got)
		}
		if mark := d.psql("postgres", "select count(*) from pg_db_role_setting"); mark != "0" {
			t.Errorf("migrate %s left a mark", tc.migrate)
		}
	}
}
