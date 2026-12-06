package testdb

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// pgx parse errors retain the original DSN and can quote portions of it even
// in their redacted text. The database name is available only after parsing.
var errInvalidDSN = errors.New("parse database DSN: invalid PostgreSQL connection configuration")

// config returns the source's connection settings for another database.
func (db *DB) config(name string) *pgx.ConnConfig {
	cfg := db.base.ConnConfig.Copy()
	cfg.Database = name
	return cfg
}

// copyDSN serializes a connection config for the public NewDSN API. pgx
// callers inside this package use the config directly, including its TLS
// callbacks. The parsed config does not retain certificate file names.
func copyDSN(cfg *pgx.ConnConfig) (string, error) {
	query := make(url.Values, len(cfg.RuntimeParams)+10)
	for key, value := range cfg.RuntimeParams {
		query.Set(key, value)
	}
	if cfg.StatementCacheCapacity != 512 {
		query.Set("statement_cache_capacity", strconv.Itoa(cfg.StatementCacheCapacity))
	}
	if cfg.DescriptionCacheCapacity != 512 {
		query.Set("description_cache_capacity", strconv.Itoa(cfg.DescriptionCacheCapacity))
	}
	if cfg.DefaultQueryExecMode != pgx.QueryExecModeCacheStatement {
		query.Set("default_query_exec_mode", strings.ReplaceAll(cfg.DefaultQueryExecMode.String(), " ", "_"))
	}
	if cfg.ConnectTimeout != 0 {
		query.Set("connect_timeout", strconv.FormatInt(int64(cfg.ConnectTimeout/time.Second), 10))
	}

	hosts := []string{cfg.Host}
	ports := []string{strconv.Itoa(int(cfg.Port))}
	host, port := cfg.Host, cfg.Port
	for _, fallback := range cfg.Fallbacks {
		if fallback.Host != host || fallback.Port != port {
			host, port = fallback.Host, fallback.Port
			hosts = append(hosts, host)
			ports = append(ports, strconv.Itoa(int(port)))
		}
	}
	query.Set("host", strings.Join(hosts, ","))
	query.Set("port", strings.Join(ports, ","))

	mode, err := sslMode(cfg)
	if err != nil {
		return "", err
	}
	query.Set("sslmode", mode)
	if cfg.SSLNegotiation != "" {
		query.Set("sslnegotiation", cfg.SSLNegotiation)
	}
	if cfg.SSLCertMode != "allow" {
		query.Set("sslcertmode", cfg.SSLCertMode)
	}
	if cfg.ChannelBinding != "prefer" {
		query.Set("channel_binding", cfg.ChannelBinding)
	}
	if cfg.RequireAuth != "" {
		query.Set("require_auth", cfg.RequireAuth)
	}

	// libpq decodes percent escapes and treats a bare plus as a plus.
	u := url.URL{Scheme: "postgres", Path: "/" + cfg.Database, RawQuery: strings.ReplaceAll(query.Encode(), "+", "%20")}
	if cfg.Password == "" {
		u.User = url.User(cfg.User)
	} else {
		u.User = url.UserPassword(cfg.User, cfg.Password)
	}
	return u.String(), nil
}

func sslMode(cfg *pgx.ConnConfig) (string, error) {
	host, port, tlsCfg := cfg.Host, cfg.Port, cfg.TLSConfig
	fallbacks := cfg.Fallbacks
	if network, _ := pgconn.NetworkAddress(host, port); network == "unix" {
		// Socket connections ignore sslmode. Use the first TCP target to
		// choose the mode for a list that starts with a socket directory.
		for i, next := range fallbacks {
			if network, _ := pgconn.NetworkAddress(next.Host, next.Port); network == "tcp" {
				host, port, tlsCfg = next.Host, next.Port, next.TLSConfig
				fallbacks = fallbacks[i+1:]
				break
			}
		}
	}
	mode := "disable"
	if tlsCfg != nil {
		mode = "require"
	}
	if len(fallbacks) != 0 {
		first := fallbacks[0]
		if first.Host == host && first.Port == port {
			if tlsCfg != nil && first.TLSConfig == nil {
				mode = "prefer"
			}
			if tlsCfg == nil && first.TLSConfig != nil {
				mode, tlsCfg = "allow", first.TLSConfig
			}
		}
	}
	if tlsCfg != nil && (tlsCfg.RootCAs != nil || tlsCfg.VerifyPeerCertificate != nil ||
		tlsCfg.GetClientCertificate != nil || len(tlsCfg.Certificates) != 0) {
		return "", fmt.Errorf("database %q: custom TLS certificates require a connection config", cfg.Database)
	}
	if tlsCfg != nil && !tlsCfg.InsecureSkipVerify {
		mode = "verify-full"
	}
	return mode, nil
}

func connectionAddress(cfg *pgx.ConnConfig) string {
	network, address := pgconn.NetworkAddress(cfg.Host, cfg.Port)
	if network == "unix" {
		return cfg.Host
	}
	return address
}
