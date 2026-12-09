package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestSlice2HistoryAndLightDependencyRefusals(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "unit-started")
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\ntasks:\n" +
			"  unit:\n    cache: tree\n    run: [{sh: " + yamlQuote("touch "+marker) + "}]\n" +
			"  nestedheavy:\n    heavy: true\n    run: [{sh: 'true'}]\n" +
			"  preflight:\n    deps: [unit]\n    cache: tree\n    run: [{sh: 'touch check-started'}]\n",
		"go.mod":      "module projectA\n\ngo 1.23\n",
		"x/x_test.go": "package x\nimport \"testing\"\nfunc TestPROJ123(t *testing.T) {}\n",
	})
	cacheHome := filepath.Join(f.base, "cache")
	userHome := filepath.Join(f.base, "user")
	writeUserConfig(t, userHome, "")
	f.env = append(f.env, "XDG_CACHE_HOME="+cacheHome, "XDG_CONFIG_HOME="+userHome)
	common := filepath.Join(f.work, strings.TrimSpace(f.git("rev-parse", "--git-common-dir")))
	historyPath := filepath.Join(cacheHome, "graft", "stats.jsonl")
	for i := range 5 {
		if err := stats.AppendHeavySample(historyPath, "task", common+"\x00unit", stats.HeavySample{
			Time: time.Now().Add(-time.Duration(5-i) * time.Minute), OwnS: 12, CPUS: 11,
		}); err != nil {
			t.Fatal(err)
		}
	}

	start := time.Now()
	out, code := f.graft("", "unit")
	if elapsed := time.Since(start); code != 1 || elapsed >= time.Second || !strings.Contains(out, "graft unit --heavy") {
		t.Fatalf("history refusal: exit %d after %s\n%s", code, elapsed, out)
	}
	if out, code = f.graft("", "preflight"); code != 1 || !strings.Contains(out, "graft unit --heavy") || !strings.Contains(out, "graft preflight --heavy") {
		t.Fatalf("light dependency refusal: exit %d\n%s", code, out)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("unit step ran before refusal: stat error %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.work, "check-started")); !os.IsNotExist(err) {
		t.Fatalf("check step ran before refusal: stat error %v", err)
	}

	f.env = append(f.env, "GRAFT_NO_CACHE=1")
	out, code = f.graft("", "preflight")
	if code != 1 || strings.Count(out, "graft ") != 1 || !strings.Contains(out, "graft preflight --heavy") || strings.Contains(out, "graft unit") {
		t.Fatalf("no-cache refusal: exit %d\n%s", code, out)
	}
	out, code = f.graft("", "preflight", "--heavy")
	if code != 0 || !fileExists(filepath.Join(f.work, "check-started")) {
		t.Fatalf("explicit heavy parent: exit %d\n%s", code, out)
	}

	out, code = f.graft("", "exec", "--", "go", "test", "./x")
	if code != 1 || !strings.Contains(out, "graft exec --heavy -- go test ./x") {
		t.Fatalf("new known runner form: exit %d\n%s", code, out)
	}
	out, code = f.graft("", "exec", "--", "graft", "nestedheavy")
	if code != 1 || !strings.Contains(out, "graft exec --heavy -- graft nestedheavy") {
		t.Fatalf("nested graft refusal: exit %d\n%s", code, out)
	}
}
