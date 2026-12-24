package testdb

import (
	"crypto/subtle"
	"errors"
	"maps"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var errInvalidDSN = errors.New("parse database DSN: invalid PostgreSQL connection configuration")

// config returns the source's connection settings for another database.
func (db *DB) config(name string) *pgx.ConnConfig {
	cfg := db.base.ConnConfig.Copy()
	cfg.Database = name
	return cfg
}

// errDSNDatabase is a source DSN whose text cannot name another database
// without changing its other settings, such as key=value text that ends in an
// empty value or a backslash.
var errDSNDatabase = errors.New("cannot name a test copy in this DSN without changing its other settings; end a key=value DSN with a complete, non-empty value")

// databaseDSN keeps the caller's connection options intact while changing
// only the database selected for a test copy. The result is parsed back: it
// must name the copy and keep every other setting of the source, so a test
// never gets the source database.
func databaseDSN(source, name string) (string, error) {
	dsn, err := replaceDatabase(source, name)
	if err != nil {
		return "", err
	}
	want, err := pgx.ParseConfig(source)
	if err != nil {
		return "", errInvalidDSN
	}
	got, err := pgx.ParseConfig(dsn)
	if err == nil && got.Password == "" && want.Password != "" {
		// A password file names the source, not its copies.
		dsn = withPassword(dsn, want.User, want.Password)
		got, err = pgx.ParseConfig(dsn)
	}
	if err != nil {
		return "", errDSNDatabase
	}
	if got.Database != name || got.User != want.User || subtle.ConstantTimeCompare([]byte(got.Password), []byte(want.Password)) != 1 ||
		got.Host != want.Host || got.Port != want.Port || len(got.Fallbacks) != len(want.Fallbacks) ||
		!maps.Equal(got.RuntimeParams, want.RuntimeParams) {
		return "", errDSNDatabase
	}
	return dsn, nil
}

// withPassword is dsn, which holds no password, with user's password in it.
func withPassword(dsn, user, password string) string {
	if u, err := url.Parse(dsn); err == nil && (u.Scheme == "postgres" || u.Scheme == "postgresql") {
		u.User = url.UserPassword(user, password)
		return u.String()
	}
	return dsn + " password='" + strings.NewReplacer("\\", "\\\\", "'", "\\'").Replace(password) + "'"
}

// replaceDatabase is source with only its database changed to name.
func replaceDatabase(source, name string) (string, error) {
	if strings.HasPrefix(source, "postgres://") || strings.HasPrefix(source, "postgresql://") {
		u, err := url.Parse(source)
		if err != nil {
			return "", errInvalidDSN
		}
		u.Path = "/" + name
		u.RawPath = ""
		if u.RawQuery != "" {
			parts := strings.Split(u.RawQuery, "&")
			for i, part := range parts {
				key, _, _ := strings.Cut(part, "=")
				decodedKey, err := url.QueryUnescape(key)
				if err != nil {
					return "", errInvalidDSN
				}
				if decodedKey != "dbname" && decodedKey != "database" {
					continue
				}
				parts[i] = key + "=" + strings.ReplaceAll(url.QueryEscape(name), "+", "%20")
			}
			u.RawQuery = strings.Join(parts, "&")
		}
		return u.String(), nil
	}
	return source + " dbname='" + strings.NewReplacer("\\", "\\\\", "'", "\\'").Replace(name) + "'", nil
}

func connectionAddress(cfg *pgx.ConnConfig) string {
	network, address := pgconn.NetworkAddress(cfg.Host, cfg.Port)
	if network == "unix" {
		return cfg.Host
	}
	return address
}
