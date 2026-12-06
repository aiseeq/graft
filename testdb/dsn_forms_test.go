package testdb

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// Every DSN form newDB accepts: the DSN NewDSN returns names the copy and
// keeps the other settings, or the source cannot name another database and
// NewDSN refuses it instead of handing out the source.
func TestDatabaseDSNForms(t *testing.T) {
	pw := "PROJ&zq9" + "secret"
	for _, src := range []string{
		"dbname=projectA_test_source host=/tmp user=projectA",
		"host=/tmp user=projectA dbname=projectA_test_source",
		"host=/tmp user=projectA dbname='projectA_test_source'",
		"host=/tmp dbname=projectA_test_source user=projectA password='" + strings.ReplaceAll(pw, "&", "\\'") + "'",
		"host=/tmp dbname=projectA_test_source\tuser=projectA",
		"host=/tmp dbname=projectA_test_source user=projectA\n",
		"  host=/tmp dbname=projectA_test_source",
		"postgres://projectA:" + url.QueryEscape(pw) + "@127.0.0.1/projectA_test_source?sslmode=disable",
		"postgresql://projectA@127.0.0.1/ignored?dbname=projectA_test_source&sslmode=disable",
		"postgres://projectA@127.0.0.1/ignored?database=projectA_test_source",
		"postgres://projectA@127.0.0.1/ignored?db%6Eame=projectA_test_source",
		"postgres://projectA@127.0.0.1/ignored?dbname=projectA_test_source&dbname=projectA_test_source",
		"postgres://projectA@h1:5432,h2:5433/projectA_test_source?target_session_attrs=read-write",
		"postgres://projectA@/projectA_test_source?host=%2Ftmp&options=-c%20search_path%3Dx+y",
		"postgres://projectA@127.0.0.1/projectA%5Ftest%5Fsource",
	} {
		db, err := newDB(src)
		if err != nil {
			t.Fatalf("newDB(%q): %v", src, err)
		}
		srcCfg, err := pgx.ParseConfig(src)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"projectA_test_copy", "projectA_te'st\\copy x", "projectA test+copy%"} {
			dsn, err := databaseDSN(db.dsn, name)
			if err != nil {
				t.Errorf("databaseDSN(%q, %q): %v", src, name, err)
				continue
			}
			cfg, err := pgx.ParseConfig(dsn)
			if err != nil {
				t.Errorf("%q/%q: unparsable DSN: %v", src, name, err)
				continue
			}
			if cfg.Database != name {
				t.Errorf("%q/%q: DSN names database %q: %q", src, name, cfg.Database, dsn)
			}
			if cfg.Password != srcCfg.Password || cfg.User != srcCfg.User || cfg.Host != srcCfg.Host ||
				fmt.Sprint(cfg.RuntimeParams) != fmt.Sprint(srcCfg.RuntimeParams) {
				t.Errorf("%q/%q: settings changed: user=%q host=%q params=%v", src, name, cfg.User, cfg.Host, cfg.RuntimeParams)
			}
		}
	}
}

// A key=value source ending in an empty value or a backslash swallows an
// appended dbname: NewDSN must refuse it rather than return the source.
func TestDatabaseDSNRefusesSourceItCannotRename(t *testing.T) {
	for _, src := range []string{
		"host=/tmp dbname=projectA_test_source user=projectA password=",
		"host=/tmp dbname=projectA_test_source user=projectA application_name=",
		"host=/tmp dbname=projectA_test_source user=projectA application_name=   ",
		"host=/tmp dbname=projectA_test_source user=projectA password=abc\\",
		"host=/tmp dbname=projectA_test_source user=projectA krbsrvname=",
	} {
		db, err := newDB(src)
		if err != nil {
			t.Fatalf("newDB(%q): %v", src, err)
		}
		dsn, err := databaseDSN(db.dsn, "projectA_test_copy")
		if !errors.Is(err, errDSNDatabase) {
			t.Errorf("databaseDSN(%q) = %q, %v; want errDSNDatabase", src, dsn, err)
		}
		if err != nil && strings.Contains(err.Error(), "projectA") {
			t.Errorf("error carries the DSN: %v", err)
		}
	}
}
