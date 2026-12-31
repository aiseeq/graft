package testdb

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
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

	"github.com/aiseeq/akit/v2/gitroot"
	"github.com/aiseeq/akit/v2/pause"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/progress"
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
// (even the configured one) and marks it used. conn, to postgres so that
// cleanup can drop the configured source, holds holdLock; after an error it is
// to be closed. The result is what earlier migrations left the source in.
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
	state := empty
	if comment, exists := comments[source]; !exists {
		err = d.createSource(ctx, conn, source)
	} else if state, err = d.state(ctx, conn, source, comment); err == nil {
		err = markUsed(ctx, conn, source)
	}
	if err != nil {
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
	if _, err := query(ctx, conn, "CREATE DATABASE "+source); err != nil {
		return err
	}
	return markUsed(ctx, conn, source)
}

func markUsed(ctx context.Context, conn *pgx.Conn, source string) error {
	_, err := query(ctx, conn, fmt.Sprintf("COMMENT ON DATABASE %s IS '%s%s'", source, usedMark, time.Now().UTC().Format(time.RFC3339)))
	return err
}

// sourceState is what the migrations so far left a source in.
type sourceState string

const (
	empty sourceState = "empty"
	// unfinished: no migration has succeeded yet. An older graft, which does
	// not know unfinishedMark, or a person may have migrated it since.
	unfinished sourceState = "unfinished"
	ready      sourceState = "ready"
)

// unfinishedMark is a setting of a source from before its first migration until
// one succeeds. It is not in the comment, which an older graft writes anew, and by
// which it drops a source whose comment is no timestamp.
const unfinishedMark = "graft.unfinished_migration"

func (d *DB) state(ctx context.Context, conn *pgx.Conn, source, comment string) (sourceState, error) {
	rows, err := query(ctx, conn, "SELECT FROM pg_db_role_setting s JOIN pg_database d ON d.oid = s.setdatabase, unnest(s.setconfig) setting"+
		" WHERE s.setrole = 0 AND d.datname = '"+source+"' AND starts_with(setting, '"+unfinishedMark+"=')")
	switch {
	case err != nil:
		return "", err
	case len(rows) > 0:
		return unfinished, nil
	case comment == "":
		// The image creates the configured database, without a comment.
		return d.stateUnused(ctx, source)
	}
	return ready, nil
}

// setMark sets or resets unfinishedMark. A role that is no superuser may not:
// it works without the mark.
func (d *DB) setMark(ctx context.Context, conn *pgx.Conn, change string) error {
	_, err := query(ctx, conn, "ALTER DATABASE "+d.Source+" "+change)
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "42501" { // insufficient_privilege
		return nil
	}
	return err
}

// stateUnused tells an empty database from a ready one. PostgreSQL gives the
// objects a user makes ids from 16384 on.
func (d *DB) stateUnused(ctx context.Context, database string) (sourceState, error) {
	conn, err := d.openDatabase(ctx, database)
	if err != nil {
		return "", fmt.Errorf("connecting to %s: %w", database, err)
	}
	defer conn.Close(context.WithoutCancel(ctx))
	rows, err := query(ctx, conn, "SELECT EXISTS (SELECT FROM (SELECT oid FROM pg_class UNION ALL SELECT oid FROM pg_type UNION ALL SELECT oid FROM pg_proc UNION ALL SELECT oid FROM pg_namespace) o WHERE oid >= 16384)")
	if err != nil {
		return "", err
	}
	if rows[0][0] == "t" {
		return ready, nil
	}
	return empty, nil
}

// migrateSource runs migrate on the source, which prepareSource left in
// state. A migration tool may refuse a source an earlier migration broke: when
// migrate fails on an unfinished one, the source is created anew, unless it is
// in use. A source once migrated never is: a run may wait for its turn to use
// it, and a person may keep data there. A migration the server had no
// connection for runs again once there is one, under the same lock: on a source
// created anew, or on the ready one as it is.
func (d *DB) migrateSource(ctx context.Context, conn *pgx.Conn, state sourceState, migrate Migrate) error {
	held, err := connFile(conn)
	if err != nil {
		return err
	}
	defer held.Close()
	run := func() error {
		if state == ready {
			return migrate(ctx, held)
		}
		if err := d.setMark(ctx, conn, "SET "+unfinishedMark+" = 'on'"); err != nil {
			return err
		}
		if err := migrate(ctx, held); err != nil {
			return err
		}
		return d.setMark(ctx, conn, "RESET "+unfinishedMark)
	}
	for {
		failure := run()
		if failure == nil || ctx.Err() != nil {
			return failure
		}
		refused := errors.Is(failure, ErrNoConnection)
		if refused {
			if err := d.awaitConnection(ctx); err != nil {
				return errors.Join(failure, err)
			}
		}
		switch {
		case refused && state == ready:
		case refused, state == unfinished:
			recreate := d.recreateSource
			if refused {
				recreate = d.recreateOnceIdle
			}
			if err := recreate(ctx, conn); err != nil {
				return fmt.Errorf("%w; %s is left half migrated, and %w", failure, d.Source, err)
			}
			state = empty
		case state == ready:
			// Not graft testdb recreate: that takes the databases of other runs
			// too, and only on this machine.
			return fmt.Errorf("%w; if %s is broken itself, DROP DATABASE IF EXISTS %s, then %s, in %s on %s: the next run creates them, without the data",
				failure, d.Source, templateOf(d.Source), d.Source, d.Cfg.Container, dockerMachine())
		default:
			return failure
		}
	}
}

// awaitConnection returns once the server takes a connection again. The pause
// before keeps a migration that needs more connections than the server has
// from running without a break.
func (d *DB) awaitConnection(ctx context.Context) error {
	fmt.Fprintf(d.Log, "graft: %s had no connection free for the migration of %s, which runs again once there is one\n", d.Cfg.Container, d.Source)
	if err := pause.For(ctx, seatRetry); err != nil {
		return fmt.Errorf("waiting for a free connection: %w", err)
	}
	conn, err := d.open(ctx)
	if err != nil {
		return err
	}
	return conn.Close(context.WithoutCancel(ctx))
}

// recreateOnceIdle is recreateSource for a source whose migration has just
// ended: the server may still run what that asked for, so a source in use is
// waited for until ctx ends, which is said every HoldInterval.
func (d *DB) recreateOnceIdle(ctx context.Context, conn *pgx.Conn) error {
	interval := cmp.Or(d.HoldInterval, time.Minute)
	start := time.Now()
	next := start
	for {
		err := d.recreateSource(ctx, conn)
		if !errors.Is(err, errInUse) {
			return err
		}
		if now := time.Now(); !now.Before(next) {
			progress.Printf(d.Log, "graft: %s is still connected to, waiting to create it anew, waited %s\n", d.Source, now.Sub(start).Round(time.Millisecond))
			next = now.Add(interval)
		}
		if err := pause.For(ctx, seatRetry); err != nil {
			return fmt.Errorf("waiting for %s to be free: %w", d.Source, err)
		}
	}
}

var errInUse = errors.New("it is in use: a run after that creates it anew")

// recreateSource creates the source anew, its template dropped with it: that
// may be of other files with the same version.
func (d *DB) recreateSource(ctx context.Context, conn *pgx.Conn) error {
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
		dropped, err = d.dropIdle(ctx, conn, append(names, d.Source), baseSetNames(comments, d.Source), "an earlier migration did not finish")
		if err != nil {
			return err
		}
	}
	if !dropped {
		_, err := query(ctx, conn, cleanupUnlock)
		return errors.Join(errInUse, err)
	}
	if err := d.createSource(ctx, conn, d.Source); err != nil {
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
	worktrees := sync.OnceValue(func() map[string]bool {
		// A list without our own source is of another repository: a graft
		// started by its step inherits the variable.
		if !slices.Contains(d.LiveSources, d.Source) {
			return WorktreeSources(d.Cfg, d.Root, d.Log)
		}
		live := map[string]bool{}
		for _, src := range d.LiveSources {
			live[src] = true
		}
		return live
	})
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
			if !strings.HasSuffix(src, config.SourceSuffix) {
				continue
			}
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

func templateOf(src string) string {
	return strings.TrimSuffix(src, config.SourceSuffix) + "_template"
}

// baseSetNames are the source and its template, those that exist.
func baseSetNames(comments map[string]string, src string) []string {
	var names []string
	for _, name := range []string{src, templateOf(src)} {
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
	targets = slices.Sorted(slices.Values(targets))
	slices.Reverse(targets) // the source after its template, which nothing drops without it
	for _, name := range targets {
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

// WorktreeSources are the sources of the work trees of the repository at root.
// It returns nil when we cannot tell which sets are still in use. In that case
// every set keeps the full staleAfter lifetime.
func WorktreeSources(cfg *config.TestDB, root string, log io.Writer) map[string]bool {
	if cfg.Migrations == "" || root == "" {
		return nil
	}
	const skip = "graft: skipping early cleanup of migration sets: %v\n"
	out, err := gitx.InOtherStrict(root, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		fmt.Fprintf(log, skip, err)
		return nil
	}
	trees, err := gitroot.ParseWorktrees(out)
	if err != nil {
		fmt.Fprintf(log, skip, err)
		return nil
	}
	sources := map[string]bool{}
	for _, w := range trees {
		tree := w.Path
		// git lists a tree whose directory was deleted until it is pruned.
		if _, err := os.Lstat(tree); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		// Another branch may use a different path or be switching branches.
		// WalkDir in SourceFor would also skip a symlink at its root.
		path := filepath.Join(tree, filepath.FromSlash(cfg.Migrations))
		dir, err := os.Lstat(path)
		if err != nil {
			fmt.Fprintf(log, skip, err)
			return nil
		}
		if !dir.IsDir() {
			fmt.Fprintf(log, skip, path+" is not a migrations directory")
			return nil
		}
		src, err := SourceFor(cfg, tree)
		if err != nil {
			fmt.Fprintf(log, skip, err)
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
