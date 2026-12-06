package testdb

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testCertificates(t *testing.T) (ca, cert, key string) {
	t.Helper()
	dir := t.TempDir()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "projectA CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	clientKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clientTemplate := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "projectA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	clientDER, err := x509.CreateCertificate(rand.Reader, clientTemplate, caTemplate, &clientKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(clientKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, cert, key = filepath.Join(dir, "ca.pem"), filepath.Join(dir, "client.pem"), filepath.Join(dir, "client.key")
	for path, block := range map[string]*pem.Block{
		ca:   {Type: "CERTIFICATE", Bytes: caDER},
		cert: {Type: "CERTIFICATE", Bytes: clientDER},
		key:  {Type: "EC PRIVATE KEY", Bytes: keyDER},
	} {
		if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return ca, cert, key
}

func TestNewDSNParams(t *testing.T) {
	ca, cert, key := testCertificates(t)
	passfile := filepath.Join(t.TempDir(), "pgpass")
	if err := os.WriteFile(passfile, []byte("*:*:*:projectA:PROJ&"+"zq9secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	params := []string{
		"sslmode=verify-ca",
		"sslmode=verify-full&sslrootcert=" + ca,
		"sslmode=require&sslrootcert=" + ca,
		"sslmode=verify-full&sslrootcert=system",
		"sslmode=require&sslcert=" + cert + "&sslkey=" + key,
		"target_session_attrs=read-write",
		"pool_max_conns=3",
		"krbsrvname=projectA",
		"sslsni=0",
		"passfile=" + passfile,
	}
	for _, param := range params {
		t.Run(param, func(t *testing.T) {
			for _, test := range []struct{ dsn, separator string }{
				{"postgres://projectA@127.0.0.1:5432/projectA_test_source?" + encodeURLQuery(param), "&"},
				{"dbname=projectA_test_source user=projectA host=127.0.0.1 " + strings.ReplaceAll(param, "&", " "), " "},
			} {
				newDSN, err := databaseDSN(test.dsn, "projectA_test_copy")
				if err != nil {
					t.Fatalf("databaseDSN(%s): %v", param, err)
				}
				for field := range strings.SplitSeq(param, test.separator) {
					key, _, _ := strings.Cut(field, "=")
					if !strings.Contains(newDSN, key) {
						t.Errorf("parameter %s missing from returned DSN", key)
					}
				}
				parsed, err := pgx.ParseConfig(newDSN)
				if err != nil {
					t.Fatalf("returned DSN does not parse: %v", err)
				}
				if parsed.Database != "projectA_test_copy" {
					t.Errorf("database = %q, want projectA_test_copy", parsed.Database)
				}
				if strings.HasPrefix(test.dsn, "postgres://") && strings.Contains(param, "pool_max_conns") {
					pool, err := pgxpool.ParseConfig(newDSN)
					if err != nil || pool.MaxConns != 3 {
						t.Errorf("pool_max_conns = %v, err=%v", pool, err)
					}
				}
				if strings.Contains(param, "target_session_attrs") && parsed.ValidateConnect == nil {
					t.Error("target_session_attrs did not reach pgx config")
				}
				if strings.Contains(param, "krbsrvname") && parsed.KerberosSrvName != "projectA" {
					t.Errorf("krbsrvname = %q", parsed.KerberosSrvName)
				}
				if strings.Contains(param, "passfile") && parsed.Password == "" {
					t.Error("passfile was not used by pgx")
				}
			}
		})
	}
}

func TestNewDSNKeyValueOverridesLeadingDatabaseAndEscapesQuote(t *testing.T) {
	dsn, err := databaseDSN("dbname=projectA_test_source user=projectA host=localhost", "projectA_test_co'py")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Database != "projectA_test_co'py" {
		t.Fatalf("database = %q", parsed.Database)
	}
}

func TestNewDSNURLQueryDatabaseOverridesPath(t *testing.T) {
	dsn, err := databaseDSN("postgres://projectA@localhost/ignored?dbname=projectA_test_source&application_name=projectA", "projectA_test_co' py")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Database != "projectA_test_co' py" || parsed.RuntimeParams["application_name"] != "projectA" {
		t.Fatalf("database=%q application_name=%q", parsed.Database, parsed.RuntimeParams["application_name"])
	}
}

func encodeURLQuery(query string) string {
	parts := strings.Split(query, "&")
	for i, part := range parts {
		key, value, _ := strings.Cut(part, "=")
		parts[i] = key + "=" + strings.ReplaceAll(url.QueryEscape(value), "+", "%20")
	}
	return strings.Join(parts, "&")
}
