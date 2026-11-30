package testdb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/testdbowner"
)

// staleAfter is how long a source of another migration set may go unused
// before it is dropped with the databases made from it.
const staleAfter = 7 * 24 * time.Hour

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

// prepareSource drops the copies whose owner is gone and the sources of other
// sets unused for staleAfter with every database made from them, first, so a
// full disk has room for what follows; then creates the source this run uses
// if it is missing, the configured one too, which the migrations fill, and
// marks it used.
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

// dropStale drops orphan copies across migration sets and drops sets unused
// for staleAfter when no copy still has a live owner.
func (d *DB) dropStale(ctx context.Context, conn *pgx.Conn, source string, comments map[string]string) error {
	hash := "[0-9a-f]{" + fmt.Sprint(config.MigrationHashLen) + "}"
	stem, derived := strings.CutSuffix(d.Cfg.Database, config.SourceSuffix)
	family := "^(" + regexp.QuoteMeta(d.Cfg.Database) + "_" + hash + ")$"
	if derived {
		family = "^(" + regexp.QuoteMeta(stem) + "_" + hash + ")_"
	}
	sets := migrationSets(comments, regexp.MustCompile(family))
	// Migration-set copies are shared across worktrees. Remove copies whose
	// owner lock is gone, regardless of which set created them. Take the list
	// before the lock snapshot so owners starting concurrently retain safety.
	copies := migrationCopies(comments, stem)
	held, err := ownerKeys(ctx, conn)
	if err != nil {
		return err
	}
	if err := d.dropOrphanCopies(ctx, conn, copies, held); err != nil {
		return err
	}
	// The configured source and its template are a set of their own; its
	// copies (stem_<test>_<owner>) were dropped above when their owner is
	// gone, and a live one keeps the set.
	baseSource := stem + config.SourceSuffix
	if derived && !baseCopyLive(comments, stem, hash, held) {
		if baseNames := baseSetNames(comments, stem); len(baseNames) != 0 {
			sets[baseSource] = baseNames
		}
	}
	return d.dropUnusedSets(ctx, conn, source, baseSource, sets, comments, held, derived)
}

// baseSetNames are the configured source and its template, those that exist:
// only these two names, so no other database starting with the stem goes
// with them.
func baseSetNames(comments map[string]string, stem string) []string {
	var names []string
	for _, name := range []string{stem + config.SourceSuffix, stem + "_template"} {
		if _, ok := comments[name]; ok {
			names = append(names, name)
		}
	}
	return names
}

// baseCopyLive says whether a copy of the configured source, one outside
// every migration set, has an owner still running.
func baseCopyLive(comments map[string]string, stem, hash string, held map[int64]bool) bool {
	set := regexp.MustCompile("^" + regexp.QuoteMeta(stem) + "_" + hash + "_")
	for name := range comments {
		if !strings.HasPrefix(name, stem+"_") || set.MatchString(name) {
			continue
		}
		if key, ok := testdbowner.Key(name); ok && held[key] {
			return true
		}
	}
	return false
}

func migrationSets(comments map[string]string, family *regexp.Regexp) map[string][]string {
	sets := map[string][]string{}
	for name := range comments {
		if match := family.FindStringSubmatch(name); match != nil {
			sets[match[1]] = append(sets[match[1]], name)
		}
	}
	return sets
}

func migrationCopies(comments map[string]string, stem string) []string {
	var copies []string
	for name := range comments {
		if strings.HasPrefix(name, stem+"_") {
			copies = append(copies, name)
		}
	}
	slices.Sort(copies)
	return copies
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

func (d *DB) dropOrphanCopies(ctx context.Context, conn *pgx.Conn, copies []string, held map[int64]bool) error {
	for _, name := range copies {
		key, ok := testdbowner.Key(name)
		if !ok || held[key] {
			continue
		}
		fmt.Fprintf(d.Log, "graft: dropping %s: its owner is no longer running\n", name)
		if _, err := query(ctx, conn, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); err != nil {
			return fmt.Errorf("dropping orphan test database %s: %w", name, err)
		}
	}
	return nil
}

func (d *DB) dropUnusedSets(ctx context.Context, conn *pgx.Conn, source, baseSource string, sets map[string][]string, comments map[string]string, held map[int64]bool, derived bool) error {
	setNames := slices.Sorted(maps.Keys(sets))
	for _, set := range setNames {
		names := sets[set]
		src := set
		if set != baseSource && derived {
			src += config.SourceSuffix
		}
		if src == source {
			continue
		}
		liveCopy := false
		for _, name := range names {
			if key, ok := testdbowner.Key(name); ok && held[key] {
				liveCopy = true
				break
			}
		}
		if liveCopy {
			continue
		}
		used, err := time.Parse(time.RFC3339, strings.TrimPrefix(comments[src], usedMark))
		if err == nil && time.Since(used) < staleAfter {
			continue
		}
		for _, db := range names {
			fmt.Fprintf(d.Log, "graft: dropping %s: its migration set was not used for %s\n", db, staleAfter)
			if _, err := query(ctx, conn, "DROP DATABASE IF EXISTS "+pgx.Identifier{db}.Sanitize()+" WITH (FORCE)"); err != nil {
				return fmt.Errorf("dropping stale test database %s: %w", db, err)
			}
		}
	}
	return nil
}
