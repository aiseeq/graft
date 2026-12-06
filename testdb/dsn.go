package testdb

import (
	"errors"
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

// databaseDSN keeps the caller's connection options intact while changing
// only the database selected for a test copy.
func databaseDSN(source, name string) (string, error) {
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
