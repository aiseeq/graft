package testdb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/sys/unix"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/testdbowner"
)

// staleAfter is the default lifetime of an unused migration set.
const staleAfter = 7 * 24 * time.Hour

// orphanAfter leaves time for a run queued between its up and its first
// connection: its work tree may have changed its migrations or be gone, or be
// in a separate clone that git worktree list cannot see.
const orphanAfter = 6 * time.Hour

// usedMark starts the comment a source carries: when graft last brought it
// up.
const usedMark = "graft used "

// SourceFor is the source database of the work tree at root: the configured
// database, or with test_db.migrations the one of their hash.
func SourceFor(cfg *config.TestDB, root string) (string, error) {
	if cfg.Migrations == "" {
		return cfg.Database, nil
	}
	h := sha256.New()
	dir := filepath.Join(root, filepath.FromSlash(cfg.Migrations))
	err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "%s\x00%d\x00", filepath.ToSlash(rel), len(data))
		h.Write(data)
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("test_db.migrations: %w", err)
	}
	return cfg.SourceName(hex.EncodeToString(h.Sum(nil))[:config.MigrationHashLen]), nil
}

// cleanupLock is the advisory lock, a two-key one so it is never taken for an
// owner key, under which a run marks its source used and drops what other
// runs left: a run's mark is in place before another run's cleanup reads the
// marks, and a source that cleanup dropped, the configured one too, is created
// again by the next run that uses it.
const cleanupLock = "SELECT pg_advisory_lock(1735551604, 1)" // 1735551604 is "grft"

// cleanupUnlock releases cleanupLock: the connection lives on through the
// migration.
const cleanupUnlock = "SELECT pg_advisory_unlock(1735551604, 1)"

// prepareSource drops orphan copies and stale migration sets first to make
// room on a full disk. It then creates the source this run uses if missing
// (even the configured one) or if its first migration did not finish, and
// marks it used. conn, to postgres so that cleanup can drop the configured
// source, holds holdLock; after an error it is to be closed. The result is
// what the last migration of the source left it in.
func (d *DB) prepareSource(ctx context.Context, conn *pgx.Conn, source string) (sourceState, error) {
	if _, err := query(ctx, conn, cleanupLock); err != nil {
		return "", fmt.Errorf("the test database cleanup lock: %w", err)
	}
	comments, err := databaseComments(ctx, conn)
	if err != nil {
		return "", err
	}
	if err := d.dropStale(ctx, conn, source, comments); err != nil {
		return "", err
	}
	state, err := d.state(ctx, conn, source, comments)
	if err != nil {
		return "", err
	}
	if state == halfMigrated {
		// No run was given this database: whoever is connected to it is what
		// the migration left behind.
		fmt.Fprintf(d.Log, "graft: dropping %s: its first migration did not finish\n", source)
		if _, err := query(ctx, conn, "DROP DATABASE "+source+" WITH (FORCE)"); err != nil {
			return "", err
		}
		state = missing
	}
	if state == missing {
		if err := d.createSource(ctx, conn, source); err != nil {
			return "", err
		}
		state = empty
	}
	if err := markUsed(ctx, conn, source); err != nil {
		return "", err
	}
	_, err = query(ctx, conn, cleanupUnlock)
	return state, err
}

// databaseComments are the comments of the server's databases by name.
func databaseComments(ctx context.Context, conn *pgx.Conn) (map[string]string, error) {
	rows, err := query(ctx, conn, "SELECT datname, coalesce(shobj_description(oid, 'pg_database'), '') FROM pg_database")
	if err != nil {
		return nil, err
	}
	comments := map[string]string{}
	for _, row := range rows {
		comments[row[0]] = row[1]
	}
	return comments, nil
}

func (d *DB) createSource(ctx context.Context, conn *pgx.Conn, source string) error {
	fmt.Fprintf(d.Log, "graft: creating %s\n", source)
	_, err := query(ctx, conn, "CREATE DATABASE "+source)
	return err
}

func markUsed(ctx context.Context, conn *pgx.Conn, source string) error {
	_, err := query(ctx, conn, fmt.Sprintf("COMMENT ON DATABASE %s IS '%s%s'", source, usedMark, time.Now().UTC().Format(time.RFC3339)))
	return err
}

// sourceState is what the migrations so far left a source in.
type sourceState string

const (
	missing sourceState = "missing"
	empty   sourceState = "empty"
	// halfMigrated: its first migration did not finish.
	halfMigrated sourceState = "half migrated"
	// doubtful: it was migrated, and a later migration did not finish.
	doubtful sourceState = "doubtful"
	ready    sourceState = "ready"
)

// unfinishedMark is a setting of a source from before a migration until it
// succeeds: the comment the source had if that was its first one, else
// laterMigration. It is not in the comment, which a graft that does not know
// the mark writes anew, and by which it drops a source whose comment is no
// timestamp.
const (
	unfinishedMark = "graft.unfinished_migration"
	laterMigration = "later"
)

func (d *DB) state(ctx context.Context, conn *pgx.Conn, source string, comments map[string]string) (sourceState, error) {
	comment, exists := comments[source]
	if !exists {
		return missing, nil
	}
	rows, err := query(ctx, conn, "SELECT split_part(setting, '=', 2) FROM pg_db_role_setting s JOIN pg_database d ON d.oid = s.setdatabase, unnest(s.setconfig) setting"+
		" WHERE s.setrole = 0 AND d.datname = '"+source+"' AND split_part(setting, '=', 1) = '"+unfinishedMark+"'")
	switch {
	case err != nil:
		return "", err
	case len(rows) == 0 && comment == "":
		// The image creates the configured database, without a comment.
		return d.stateUnused(ctx, source)
	case len(rows) == 0:
		return ready, nil
	case rows[0][0] == comment:
		return halfMigrated, nil
	}
	// With another comment, a graft that does not know the mark has used the
	// source since and may have migrated it.
	return doubtful, nil
}

// stateUnused tells an empty database from a ready one. PostgreSQL gives the
// objects a user makes ids from 16384 on.
func (d *DB) stateUnused(ctx context.Context, database string) (sourceState, error) {
	conn, err := d.openDatabase(ctx, database)
	if err != nil {
		return "", fmt.Errorf("connecting to %s: %w", database, err)
	}
	defer conn.Close(context.WithoutCancel(ctx))
	rows, err := query(ctx, conn, "SELECT FROM (SELECT oid FROM pg_class UNION ALL SELECT oid FROM pg_type UNION ALL SELECT oid FROM pg_proc UNION ALL SELECT oid FROM pg_namespace) o WHERE oid >= 16384 LIMIT 1")
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return empty, nil
	}
	return ready, nil
}

// migrateSource runs migrate on the source, which prepareSource left in
// state, and marks it unfinished until migrate succeeds. A migration tool may
// refuse a source an earlier migration broke: when migrate fails on a
// doubtful one, the source is created anew, unless it is in use.
func (d *DB) migrateSource(ctx context.Context, conn *pgx.Conn, state sourceState, migrate Migrate) error {
	lock, err := connFile(conn)
	if err != nil {
		return err
	}
	defer lock.Close()
	run := func(state sourceState) error {
		mark := "'" + laterMigration + "'"
		if state == empty {
			comments, err := databaseComments(ctx, conn)
			if err != nil {
				return err
			}
			mark = "'" + comments[d.Source] + "'"
		}
		if _, err := query(ctx, conn, "ALTER DATABASE "+d.Source+" SET "+unfinishedMark+" = "+mark); err != nil {
			return err
		}
		if err := migrate(ctx, lock); err != nil {
			return err
		}
		_, err := query(ctx, conn, "ALTER DATABASE "+d.Source+" RESET "+unfinishedMark)
		return err
	}
	failure := run(state)
	if failure == nil || state != doubtful || ctx.Err() != nil {
		return failure
	}
	if err := d.recreateSource(ctx, conn); err != nil {
		return fmt.Errorf("%w; an earlier migration of %s did not finish either, and %w", failure, d.Source, err)
	}
	return run(empty)
}

// recreateSource creates the source anew, its template dropped with it: that
// may be of other files with the same version.
func (d *DB) recreateSource(ctx context.Context, conn *pgx.Conn) error {
	stem, derived := strings.CutSuffix(d.Source, config.SourceSuffix)
	if d.Source == d.Cfg.Database && !derived {
		return fmt.Errorf("a configured database without %s in its name is not dropped: graft testdb recreate starts over, without its data", config.SourceSuffix)
	}
	if _, err := query(ctx, conn, cleanupLock); err != nil {
		return fmt.Errorf("the test database cleanup lock: %w", err)
	}
	comments, err := databaseComments(ctx, conn)
	if err != nil {
		return err
	}
	held, err := ownerKeys(ctx, conn)
	if err != nil {
		return err
	}
	names := migrationSets(d.Cfg, comments)[d.Source]
	_, owned := orphanCopies(names, held)
	dropped := false
	if !owned {
		dropped, err = d.dropIdle(ctx, conn, append(names, d.Source), []string{d.Source, stem + "_template"}, "two migrations in a row did not finish")
		if err != nil {
			return err
		}
	}
	if !dropped {
		return errors.New("it is in use: a run after that creates it anew")
	}
	if err := d.createSource(ctx, conn, d.Source); err != nil {
		return err
	}
	if err := markUsed(ctx, conn, d.Source); err != nil {
		return err
	}
	_, err = query(ctx, conn, cleanupUnlock)
	return err
}

// connFile is the socket of conn as a file: the server keeps the session,
// and its locks, until the last process with it open is gone. Not the File of
// the connection: passed to a command, that one makes the socket blocking,
// for conn too, and a query of it would outlast its context.
func connFile(conn *pgx.Conn) (*os.File, error) {
	fail := func(err error) (*os.File, error) {
		return nil, fmt.Errorf("the socket of the migration lock: %w", err)
	}
	socket, ok := conn.PgConn().Conn().(syscall.Conn)
	if !ok {
		return fail(fmt.Errorf("a %T has none", conn.PgConn().Conn()))
	}
	raw, err := socket.SyscallConn()
	if err != nil {
		return fail(err)
	}
	var fd int
	var dupErr error
	if err := raw.Control(func(s uintptr) { fd, dupErr = unix.FcntlInt(s, unix.F_DUPFD_CLOEXEC, 0) }); err != nil {
		return fail(err)
	}
	if dupErr != nil {
		return fail(dupErr)
	}
	return os.NewFile(uintptr(fd), "migration lock"), nil
}

// dropStale removes orphan copies and unused sets. List the databases
// before taking the lock snapshot so a new owner's copies are safe.
func (d *DB) dropStale(ctx context.Context, conn *pgx.Conn, source string, comments map[string]string) error {
	sets := migrationSets(d.Cfg, comments)
	held, err := ownerKeys(ctx, conn)
	if err != nil {
		return err
	}
	// Hash other trees only if their contents can affect a decision.
	worktrees := sync.OnceValue(d.worktreeSources)
	for _, src := range slices.Sorted(maps.Keys(sets)) {
		names := sets[src]
		orphans, owned := orphanCopies(names, held)
		// Whoever else uses the set, a copy is its owner's alone.
		for _, name := range orphans {
			fmt.Fprintf(d.Log, "graft: dropping %s: its owner is no longer running\n", name)
			if _, err := query(ctx, conn, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); err != nil {
				return fmt.Errorf("dropping test database %s: %w", name, err)
			}
		}
		if src == source || owned {
			continue
		}
		reason := d.staleReason(src, comments[src], worktrees)
		if reason == "" {
			continue
		}
		names = slices.DeleteFunc(names, func(name string) bool { return slices.Contains(orphans, name) })
		targets := names
		if src == d.Cfg.Database {
			targets = baseSetNames(comments, src)
		}
		if _, err := d.dropIdle(ctx, conn, names, targets, reason); err != nil {
			return err
		}
	}
	return nil
}

// migrationSets groups databases by source. Keep even unrecognized names
// under the stem for the connection check, but only drop known base names.
func migrationSets(cfg *config.TestDB, comments map[string]string) map[string][]string {
	stem, derived := strings.CutSuffix(cfg.Database, config.SourceSuffix)
	end := "$"
	if derived {
		end = "_"
	}
	prefix := stem + "_"
	family := regexp.MustCompile("^" + regexp.QuoteMeta(prefix) + "([0-9a-f]{" + fmt.Sprint(config.MigrationHashLen) + "})" + end)
	sets := map[string][]string{}
	for name := range comments {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		src := cfg.Database
		if match := family.FindStringSubmatch(name); match != nil {
			src = cfg.SourceName(match[1])
		}
		sets[src] = append(sets[src], name)
	}
	return sets
}

// baseSetNames are the configured source and its template, those that exist.
// A configured database without the source suffix is never dropped.
func baseSetNames(comments map[string]string, src string) []string {
	stem, derived := strings.CutSuffix(src, config.SourceSuffix)
	if !derived {
		return nil
	}
	var names []string
	for _, name := range []string{src, stem + "_template"} {
		if _, ok := comments[name]; ok {
			names = append(names, name)
		}
	}
	return names
}

// orphanCopies also reports whether a live owner keeps the rest of the set.
func orphanCopies(names []string, held map[int64]bool) ([]string, bool) {
	var orphans []string
	owned := false
	for _, name := range names {
		if key, ok := testdbowner.Key(name); ok {
			if held[key] {
				owned = true
			} else {
				orphans = append(orphans, name)
			}
		}
	}
	return orphans, owned
}

func ownerKeys(ctx context.Context, conn *pgx.Conn) (map[int64]bool, error) {
	rows, err := query(ctx, conn, `SELECT (classid::bigint << 32) | objid::bigint FROM pg_locks
		WHERE locktype = 'advisory' AND objsubid = 1 AND granted
		AND database = (SELECT oid FROM pg_database WHERE datname = 'postgres')`)
	if err != nil {
		return nil, err
	}
	held := map[int64]bool{}
	for _, row := range rows {
		key, err := strconv.ParseInt(row[0], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("the owner keys held: %w", err)
		}
		held[key] = true
	}
	return held, nil
}

// dropIdle drops targets unless something is connected to a database of the
// set, and says whether it did: a run in another clone can use the source
// directly, without an owner lock.
func (d *DB) dropIdle(ctx context.Context, conn *pgx.Conn, names, targets []string, reason string) (bool, error) {
	const activity = "SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = ANY($1::text[]))"
	var busy bool
	if err := conn.QueryRow(ctx, activity, names).Scan(&busy); err != nil {
		return false, fmt.Errorf("checking test database connections: %w", err)
	}
	if busy {
		return false, nil
	}
	for _, name := range slices.Sorted(slices.Values(targets)) {
		// A connection can arrive after the activity check. Let PostgreSQL
		// refuse the drop and leave the rest of this set for a later run.
		_, err := query(ctx, conn, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize())
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "55006" { // object_in_use
			fmt.Fprintf(d.Log, "graft: keeping %s: it is in use\n", name)
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("dropping test database %s: %w", name, err)
		}
		fmt.Fprintf(d.Log, "graft: dropping %s: %s\n", name, reason)
	}
	return true, nil
}

// worktreeSources returns nil when we cannot tell which sets are still in
// use. In that case every set keeps the full staleAfter lifetime.
func (d *DB) worktreeSources() map[string]bool {
	if d.Cfg.Migrations == "" || d.Root == "" {
		return nil
	}
	const skip = "graft: skipping early cleanup of migration sets: %v\n"
	out, err := gitx.InOtherStrict(d.Root, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		fmt.Fprintf(d.Log, skip, err)
		return nil
	}
	sources := map[string]bool{}
	for field := range strings.SplitSeq(out, "\x00") {
		root, ok := strings.CutPrefix(field, "worktree ")
		if !ok {
			continue
		}
		// git lists a tree whose directory was deleted until it is pruned.
		if _, err := os.Lstat(root); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		// Another branch may use a different path or be switching branches.
		// WalkDir in SourceFor would also skip a symlink at the root.
		path := filepath.Join(root, filepath.FromSlash(d.Cfg.Migrations))
		dir, err := os.Lstat(path)
		if err != nil {
			fmt.Fprintf(d.Log, skip, err)
			return nil
		}
		if !dir.IsDir() {
			fmt.Fprintf(d.Log, skip, path+" is not a migrations directory")
			return nil
		}
		src, err := SourceFor(d.Cfg, root)
		if err != nil {
			fmt.Fprintf(d.Log, skip, err)
			return nil
		}
		sources[src] = true
	}
	if len(sources) == 0 {
		return nil
	}
	return sources
}

// staleReason is empty while a migration set should be kept.
func (d *DB) staleReason(src, comment string, worktrees func() map[string]bool) string {
	used, err := time.Parse(time.RFC3339, strings.TrimPrefix(comment, usedMark))
	age := time.Since(used)
	switch {
	case err != nil:
		// Only a readable timestamp starts a retention period.
		return "its migration set has no valid last-use timestamp"
	case age >= staleAfter:
		return fmt.Sprintf("its migration set was not used for %s", staleAfter)
	case src == d.Cfg.Database || age < orphanAfter:
		return ""
	}
	if live := worktrees(); live == nil || live[src] {
		return ""
	}
	return fmt.Sprintf("its migration set was not used for %s", orphanAfter)
}
