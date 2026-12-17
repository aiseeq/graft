package app

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStatsAdmissionsWindowAndPrivacy(t *testing.T) {
	dir := t.TempDir()
	logs := map[string]string{
		"admissions.jsonl": `{"time":"2026-01-01T00:00:00Z","verdict":"admitted","kind":"projectA:gate","candidate":3,"live_reserve":2,"waits":{"queue":3600}}
{"time":"2026-01-01T00:01:00Z","step_id":"first","attempt":1,"verdict":"admitted","kind":"projectA:exec:go","runnable":15.333,"la1":0,"since_last_s":10,"waited_s":1800,"waits":{"queue":1800}}
{"time":"2026-01-01T00:02:00Z","verdict":"withdrawn","waits":{"queue":900}}
{"time":"2026-01-01T00:03:00Z","verdict":"admitted","waits":{"queue":3600}}
bad
`,
		"stats.jsonl": `{"time":"2026-01-01T00:05:00Z","step_id":"first","attempt":1,"kind":"step","step":"synthetic command","task":"exec","here":"GRAFT_HEAVY=local (--local)"}
`,
	}
	for name, data := range logs {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	a := &App{Stdout: &out, Stderr: &out}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := a.statsAdmissions(filepath.Join(dir, "stats.jsonl"), "", start, start.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	text := strings.Join(strings.Fields(out.String()), " ")
	for _, want := range []string{"runnable 15.33, LA1 0.00, seconds since last admission 10.00, waited 1800.000s", "C1 1 0.500000", "U 1 1.000000", "admitted 2 1.500000", "withdrawn 1 0.250000", "balanced", "1 malformed", "local READY or refusal receipt", "Delivery delay"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %s", want, text)
		}
	}
	if strings.Contains(text, "projectA") || strings.Contains(text, "synthetic") || strings.Contains(text, "GRAFT_HEAVY") {
		t.Errorf("identifying output: %s", text)
	}
}
