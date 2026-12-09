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
	parentMarker := filepath.Join(t.TempDir(), "check-started")
	depHitMarker := filepath.Join(t.TempDir(), "dependency-cache-hit")
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\ntasks:\n" +
			"  unit:\n    cache: tree\n    run: [{sh: " + yamlQuote("touch "+marker) + "}]\n" +
			"  cachedheavy:\n    heavy: true\n    cache: tree\n    run: [{sh: 'true'}]\n" +
			"  nestedheavy:\n    heavy: true\n    run: [{sh: 'true'}]\n" +
			"  markedlight:\n    heavy: true\n    run: [{sh: 'graft nestedheavy'}]\n" +
			"  checkmarked:\n    deps: [markedlight]\n    cache: tree\n    run: [{sh: 'true'}]\n" +
			"  checkcached:\n    deps: [cachedheavy]\n    cache: tree\n    run: [{sh: " + yamlQuote("touch "+depHitMarker) + "}]\n" +
			"  preflight:\n    deps: [unit]\n    cache: tree\n    run: [{sh: " + yamlQuote("touch "+parentMarker) + "}]\n",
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
	for i := range 5 {
		if err := stats.AppendHeavySample(historyPath, "task", common+"\x00markedlight", stats.HeavySample{
			Time: time.Now().Add(-time.Duration(5-i) * time.Minute), OwnS: 1, CPUS: 1,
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
	if _, err := os.Stat(parentMarker); !os.IsNotExist(err) {
		t.Fatalf("check step ran before refusal: stat error %v", err)
	}

	f.env = append(f.env, "GRAFT_NO_CACHE=1")
	out, code = f.graft("", "preflight")
	if code != 1 || strings.Count(out, "graft ") != 1 || !strings.Contains(out, "graft preflight --heavy") || strings.Contains(out, "graft unit") {
		t.Fatalf("no-cache refusal: exit %d\n%s", code, out)
	}
	out, code = f.graft("", "preflight", "--heavy")
	if code != 0 || !fileExists(parentMarker) {
		t.Fatalf("explicit heavy parent: exit %d\n%s", code, out)
	}
	f.env = f.env[:len(f.env)-1] // GRAFT_NO_CACHE no longer applies.
	out, code = f.graft("", "cachedheavy", "--heavy")
	if code != 0 {
		t.Fatalf("explicit heavy dependency run: exit %d\n%s", code, out)
	}
	out, code = f.graft("", "checkcached")
	if code != 0 || !fileExists(depHitMarker) {
		t.Fatalf("cached heavy dependency should pass: exit %d\n%s", code, out)
	}

	out, code = f.graft("", "exec", "--", "go", "test", "./x")
	if code != 1 || !strings.Contains(out, "graft exec --heavy -- go test ./x") {
		t.Fatalf("new known runner form: exit %d\n%s", code, out)
	}
	out, code = f.graft("", "exec", "--", "graft", "nestedheavy")
	if code != 1 || !strings.Contains(out, "graft exec --heavy -- graft nestedheavy") {
		t.Fatalf("nested graft refusal: exit %d\n%s", code, out)
	}
	for _, env := range []string{"GRAFT_ADMITTED=1", "GRAFT_EXEC_HEAVY=1", "GRAFT_DEPLOY_ACTIVE=1", "GRAFT_GATE_BASE=1"} {
		f.env = append(f.env, env)
		out, code = f.graft("", "unit")
		if code != 0 || strings.Contains(out, "refused") {
			t.Fatalf("heavy refusal bypass %s: exit %d\n%s", env, code, out)
		}
		out, code = f.graft("", "exec", "--", "go", "test", "./x")
		if code != 0 || strings.Contains(out, "refused") {
			t.Fatalf("exec refusal bypass %s: exit %d\n%s", env, code, out)
		}
		f.env = f.env[:len(f.env)-1]
	}
	out, code = f.graft("", "markedlight")
	if code != 1 || !strings.Contains(out, "nested task nestedheavy is heavy under light task markedlight") || !strings.Contains(out, "graft markedlight --heavy") {
		t.Fatalf("marked light nested refusal: exit %d\n%s", code, out)
	}
	out, code = f.graft("", "checkmarked")
	if code != 1 || !strings.Contains(out, "checkmarked --heavy") {
		t.Fatalf("marked light dependency refusal: exit %d\n%s", code, out)
	}
	for _, args := range [][]string{{"unit", "--heavy"}, {"markedlight", "--heavy"}, {"exec", "--heavy", "--", "go", "test", "./x"}, {"exec", "--heavy", "--", "graft", "nestedheavy"}} {
		out, code = f.graft("", args...)
		if code != 0 {
			t.Fatalf("printed explicit command %q: exit %d\n%s", args, code, out)
		}
		if strings.Join(args, " ") == "markedlight --heavy" && strings.Contains(out, "waiting in the load.lock queue") {
			t.Fatalf("nested heavy task took a second ticket:\n%s", out)
		}
	}
}

func TestExecClassHistoryIsMachineWideAndLightFormOverrides(t *testing.T) {
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\n",
		"go.mod":      "module projectA\n\ngo 1.23\n",
		"x/x_test.go": "package x\nimport \"testing\"\nfunc TestPROJ123(t *testing.T) {}\n",
	})
	cacheHome := filepath.Join(f.base, "cache")
	userHome := filepath.Join(f.base, "user")
	writeUserConfig(t, userHome, "")
	f.env = append(f.env, "XDG_CACHE_HOME="+cacheHome, "XDG_CONFIG_HOME="+userHome)
	path := filepath.Join(cacheHome, "graft", "stats.jsonl")
	for i := range 5 {
		if err := stats.AppendHeavySample(path, "exec", "sh", stats.HeavySample{Time: time.Now().Add(-time.Duration(5-i) * time.Minute), OwnS: 12, CPUS: 11}); err != nil {
			t.Fatal(err)
		}
	}
	out, code := f.graft("", "exec", "--", "sh", "-c", "true")
	if code != 1 || !strings.Contains(out, "graft exec --heavy -- sh -c true") {
		t.Fatalf("machine wide class refusal: exit %d\n%s", code, out)
	}
	common := filepath.Join(f.work, strings.TrimSpace(f.git("rev-parse", "--git-common-dir")))
	for i := range 5 {
		if err := stats.AppendHeavySample(path, "exec", common+"\x00sh\x00sh", stats.HeavySample{Time: time.Now().Add(-time.Duration(5-i) * time.Minute), OwnS: 1, CPUS: 1}); err != nil {
			t.Fatal(err)
		}
	}
	out, code = f.graft("", "exec", "--", "sh", "-c", "true")
	if code != 0 || strings.Contains(out, "refused") {
		t.Fatalf("light local form did not override class history: exit %d\n%s", code, out)
	}
}
