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
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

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

// prepareSource drops orphan copies and stale migration sets first to make
// room on a full disk. It then creates the source this run uses if missing
// (even the configured one) and marks it used.
func (d *DB) prepareSource(ctx context.Context, source string) error {
	// Work through postgres so cleanup can drop the configured source database.
	conn, err := pgx.Connect(ctx, d.Cfg.DSN("postgres"))
	if err != nil {
		return fmt.Errorf("connecting to postgres for test database cleanup: %w", err)
	}
	// Closing the connection releases cleanupLock.
	defer conn.Close(context.WithoutCancel(ctx))
	if _, err := query(ctx, conn, cleanupLock); err != nil {
		return fmt.Errorf("the test database cleanup lock: %w", err)
	}
	rows, err := query(ctx, conn, "SELECT datname, coalesce(shobj_description(oid, 'pg_database'), '') FROM pg_database")
	if err != nil {
		return err
	}
	comments := map[string]string{}
	for _, row := range rows {
		comments[row[0]] = row[1]
	}
	if err := d.dropStale(ctx, conn, source, comments); err != nil {
		return err
	}
	if _, exists := comments[source]; !exists {
		fmt.Fprintf(d.Log, "graft: creating %s\n", source)
		if _, err := query(ctx, conn, "CREATE DATABASE "+source); err != nil {
			return err
		}
	}
	_, err = query(ctx, conn, fmt.Sprintf("COMMENT ON DATABASE %s IS '%s%s'", source, usedMark, time.Now().UTC().Format(time.RFC3339)))
	return err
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
		if err := d.dropIdle(ctx, conn, names, targets, reason); err != nil {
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
// set: a run in another clone can use the source directly, without an owner
// lock.
func (d *DB) dropIdle(ctx context.Context, conn *pgx.Conn, names, targets []string, reason string) error {
	const activity = "SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = ANY($1::text[]))"
	var busy bool
	if err := conn.QueryRow(ctx, activity, names).Scan(&busy); err != nil {
		return fmt.Errorf("checking test database connections: %w", err)
	}
	if busy {
		return nil
	}
	for _, name := range slices.Sorted(slices.Values(targets)) {
		// A connection can arrive after the activity check. Let PostgreSQL
		// refuse the drop and leave the rest of this set for a later run.
		if _, err := query(ctx, conn, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()); err != nil {
			if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "55006" { // object_in_use
				fmt.Fprintf(d.Log, "graft: keeping %s: it is in use\n", name)
				return nil
			}
			return fmt.Errorf("dropping test database %s: %w", name, err)
		}
		fmt.Fprintf(d.Log, "graft: dropping %s: %s\n", name, reason)
	}
	return nil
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
