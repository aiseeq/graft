package tasks

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestGateStaticcheckSkipThenTreeChangesDuringHost: the root module has nothing to
// check when the gate begins; while the host runs go vet, a line of the root
// module changes here. The root staticcheck must not pass free.
func TestGateStaticcheckSkipThenTreeChangesDuringHost(t *testing.T) {
	g := newStaticcheckGate(t)
	g.cfg.GoFix.Enabled = false
	g.changeSub(t)
	other := filepath.Join(g.root, "other", "o.go")
	// Runs on the host stand-in during go vet of the root.
	g.host(t, `printf 'package other\n\nvar O = 2\n' > '`+other+`'; "$@"`)
	// The run here finds an issue on the changed line of other/o.go, only in the root.
	g.put(t, "here", `case $PWD in */sub) exit 0;; esac
`+finding(other, "3"))
	var out, log bytes.Buffer
	err := g.runner(g.cfg, &out, &log).Gate(context.Background())
	if err == nil || !strings.Contains(out.String(), "other/o.go:3: SA4006") {
		t.Fatalf("gate: %v, want the finding of the run here\nanalyzed %q\n%s%s", err, g.analyzed(t), out.String(), log.String())
	}
	t.Logf("analyzed %q\n%s", g.analyzed(t), log.String())
}

// TestGateStaticcheckRecordWithConfigAddedDuringHost: a full pass planned before a
// staticcheck.conf appeared must not record this machine's key.
func TestGateStaticcheckRecordWithConfigAddedDuringHost(t *testing.T) {
	g := newStaticcheckGate(t)
	g.cfg.GoFix.Enabled = false
	g.changeSub(t)
	record := staticcheckVersionRecordForTest(t, g.root, "sub")
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(g.root, "sub", "staticcheck.conf")
	g.host(t, `printf 'checks = ["all"]\n' > '`+conf+`'; "$@"`)
	var out, log bytes.Buffer
	err := g.runner(g.cfg, &out, &log).Gate(context.Background())
	t.Logf("gate: %v\nanalyzed %q\n%s%s", err, g.analyzed(t), out.String(), log.String())
	data, readErr := os.ReadFile(record)
	t.Logf("record after gate: %q %v", data, readErr)
	if strings.Contains(log.String(), "staticcheck of hostA not used") == false {
		t.Errorf("host answer used although the config changed during the gate")
	}
}
