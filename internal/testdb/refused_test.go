package testdb

import (
	"strings"
	"testing"
)

func TestRefusedConnection(t *testing.T) {
	for said, want := range map[string]bool{
		"error: pq: sorry, too many clients already":                                                            true,
		"FATAL: remaining connection slots are reserved for roles with the SUPERUSER attribute":                 true,
		`FATAL: too many connections for role "app"`:                                                            true,
		"failed to connect: server error (FATAL: es sind bereits zu viele Verbindungen offen (SQLSTATE 53300))": true,
		"ERROR: syntax error at or near \"tabel\" (SQLSTATE 42601)":                                             false,
		"INSERT 0 53300\nerror: Dirty database version 53300. Fix and force version.":                           false,
		"": false,
	} {
		if got := RefusedConnection(strings.NewReader(said)); got != want {
			t.Errorf("RefusedConnection(%q) = %v", said, got)
		}
	}
}
