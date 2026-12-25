package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/testutil"
)

func TestSlice2HistoryAndLightDependencyRefusals(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "unit-started")
	parentMarker := filepath.Join(t.TempDir(), "check-started")
	continuedMarker := filepath.Join(t.TempDir(), "continued")
	depHitMarker := filepath.Join(t.TempDir(), "dependency-cache-hit")
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\ntasks:\n" +
			"  unit:\n    cache: tree\n    run: [{sh: " + yamlQuote("touch "+marker) + "}]\n" +
			"  cachedheavy:\n    heavy: true\n    cache: tree\n    run: [{sh: 'true'}]\n" +
			"  uncachedheavy:\n    heavy: true\n    run: [{sh: 'true'}]\n" +
			"  nestedheavy:\n    heavy: true\n    run: [{sh: 'true'}]\n" +
			"  markedlight:\n    heavy: true\n    run: [{sh: 'graft nestedheavy'}]\n" +
			"  tempfail:\n    run: [{sh: 'exit 75'}]\n" +
			"  keeprefusal:\n    keep_going: true\n    run: [{sh: 'graft nestedheavy'}, {sh: " + yamlQuote("touch "+continuedMarker) + "}]\n" +
			"  keepfailure:\n    keep_going: true\n    run: [{sh: 'exit 75'}, {sh: 'exit 3'}]\n" +
			"  nestedexec:\n    run: [{sh: 'graft exec -- go test ./x'}]\n" +
			"  markedlightdep:\n    heavy: true\n    run: [{task: nestedheavy}]\n" +
			"  checkmarked:\n    deps: [markedlightdep]\n    run: [{sh: 'true'}]\n" +
			"  checkcached:\n    deps: [cachedheavy]\n    cache: tree\n    run: [{sh: " + yamlQuote("touch "+depHitMarker) + "}]\n" +
			"  checkuncached:\n    deps: [uncachedheavy]\n    run: [{sh: 'true'}]\n" +
			"  preflight:\n    deps: [unit]\n    cache: tree\n    run: [{sh: " + yamlQuote("touch "+parentMarker) + "}]\n",
		"go.mod":      "module projectA\n\ngo 1.23\n",
		"x/x_test.go": "package x\nimport \"testing\"\nfunc TestPROJ123(t *testing.T) {}\n",
	})
	cacheHome := filepath.Join(f.base, "cache")
	userHome := filepath.Join(f.base, "user")
	writeUserConfig(t, userHome, "")
	bin := t.TempDir()
	if err := testutil.StubGoTest(bin); err != nil {
		t.Fatal(err)
	}
	f.env = append(f.env, "XDG_CACHE_HOME="+cacheHome, "XDG_CONFIG_HOME="+userHome,
		"PATH="+bin+string(os.PathListSeparator)+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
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
		if err := stats.AppendHeavySample(historyPath, "task", common+"\x00markedlightdep", stats.HeavySample{
			Time: time.Now().Add(-time.Duration(5-i) * time.Minute), OwnS: 1, CPUS: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}

	start := time.Now()
	out, code := f.graft("", "unit")
	if elapsed := time.Since(start); code != 75 || elapsed >= time.Second || !strings.Contains(out, "graft unit --heavy") {
		t.Fatalf("history refusal: exit %d after %s\n%s", code, elapsed, out)
	}
	if out, code = f.graft("", "preflight"); code != 75 || !strings.Contains(out, "graft unit --heavy") || !strings.Contains(out, "graft preflight --heavy") {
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
	if code != 75 || strings.Count(out, "graft ") != 1 || !strings.Contains(out, "graft preflight --heavy") || strings.Contains(out, "graft unit") {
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
	out, code = f.graft("", "checkuncached")
	if code != 75 || !strings.Contains(out, "heavy dependency uncachedheavy cannot be skipped") || !strings.Contains(out, "graft checkuncached --heavy") {
		t.Fatalf("uncacheable heavy dependency refusal: exit %d\n%s", code, out)
	}
	out, code = f.graft("", "checkuncached", "--heavy")
	if code != 0 {
		t.Fatalf("printed uncacheable dependency command: exit %d\n%s", code, out)
	}

	out, code = f.graft("", "exec", "--", "go", "test", "./x")
	if code != 75 || !strings.Contains(out, "graft exec --heavy -- go test ./x") {
		t.Fatalf("new known runner form: exit %d\n%s", code, out)
	}
	out, code = f.graft("", "exec", "--", "graft", "nestedheavy")
	if code != 75 || !strings.Contains(out, "graft exec --heavy -- graft nestedheavy") {
		t.Fatalf("nested graft refusal: exit %d\n%s", code, out)
	}
	// A false GRAFT_EXEC_HEAVY is no heavy parent: a heavy task under it is refused.
	for _, env := range []string{"GRAFT_EXEC_HEAVY=0", "GRAFT_EXEC_HEAVY=false"} {
		f.env = append(f.env, env)
		out, code = f.graft("", "exec", "--", "graft", "nestedheavy")
		f.env = f.env[:len(f.env)-1]
		if code != 75 || !strings.Contains(out, "graft exec --heavy -- graft nestedheavy") {
			t.Fatalf("nested graft refusal with %s: exit %d\n%s", env, code, out)
		}
	}
	for _, env := range []string{"GRAFT_ADMITTED=1", "GRAFT_EXEC_HEAVY=1", "GRAFT_DEPLOY_ACTIVE=1", "GRAFT_GATE_BASE=1"} {
		f.env = append(f.env, env)
		out, code = f.graft("", "unit")
		if code != 0 || strings.Contains(out, "refused") {
			t.Fatalf("heavy refusal bypass %s: exit %d\n%s", env, code, out)
		}
		out, code = f.graft("", "exec", "--", "go", "test", "./x")
		if code != 0 || strings.Contains(out, "refused") || !strings.Contains(out, "stub-go test") {
			t.Fatalf("exec refusal bypass %s: exit %d\n%s", env, code, out)
		}
		f.env = f.env[:len(f.env)-1]
	}
	out, code = f.graft("", "markedlight")
	if code != 75 || !strings.Contains(out, "nested task nestedheavy is heavy under light task markedlight") || !strings.Contains(out, "graft markedlight --heavy") {
		t.Fatalf("marked light nested refusal: exit %d\n%s", code, out)
	}
	out, code = f.graft("", "tempfail")
	if code != 1 || strings.Contains(out, "refused") {
		t.Fatalf("light step exiting 75: exit %d\n%s", code, out)
	}
	out, code = f.graft("", "keeprefusal")
	if code != 75 || !strings.Contains(out, "nestedheavy") || !strings.Contains(out, "refused") || !fileExists(continuedMarker) {
		t.Fatalf("keep going after refusal: exit %d\n%s", code, out)
	}
	out, code = f.graft("", "keepfailure")
	if code != 1 || strings.Contains(out, "refused") {
		t.Fatalf("keep going without refusal: exit %d\n%s", code, out)
	}
	out, code = f.graft("", "nestedexec")
	if code != 75 || !strings.Contains(out, "refused") {
		t.Fatalf("nested exec refusal: exit %d\n%s", code, out)
	}
	// A heavy run gives its steps no light parent, so a step's own 75 is an
	// ordinary failure and not a refusal.
	out, code = f.graft("", "tempfail", "--heavy")
	if code != 1 || strings.Contains(out, "refused") {
		t.Fatalf("heavy step exiting 75: exit %d\n%s", code, out)
	}
	out, code = f.graft("", "checkmarked", "--no-cache")
	if code != 75 || !strings.Contains(out, "checkmarked --heavy") {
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
	t.Parallel()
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
	if code != 75 || !strings.Contains(out, "graft exec --heavy -- sh -c true") {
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

func TestExecRefusalsDoNotCreateLightHistory(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\n",
		"go.mod":      "module projectA\n\ngo 1.23\n",
	})
	cacheHome, userHome := filepath.Join(f.base, "cache"), filepath.Join(f.base, "user")
	writeUserConfig(t, userHome, "")
	bin := filepath.Join(f.base, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	goShim := filepath.Join(bin, "go")
	goPath, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(goShim, []byte("#!/bin/sh\nif [ \"$1\" = env ]; then exec '"+strings.ReplaceAll(goPath, "'", "'\\''")+"' \"$@\"; fi\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	f.env = append(f.env, "XDG_CACHE_HOME="+cacheHome, "XDG_CONFIG_HOME="+userHome, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if out, code := f.graft("", "exec", "--heavy", "--", "go", "test", "./x"); code != 0 {
		t.Fatalf("seed exec did not run: exit %d\n%s", code, out)
	}
	for i := range 4 {
		out, code := f.graft("", "exec", "--", "go", "test", "./x")
		if code != 75 || !strings.Contains(out, "refused:") {
			t.Fatalf("refusal %d: exit %d\n%s", i+1, code, out)
		}
	}
	out, code := f.graft("", "exec", "--", "go", "test", "./x")
	if code != 75 || !strings.Contains(out, "refused:") {
		t.Fatalf("refused execs became light history: exit %d\n%s", code, out)
	}
}

func TestHeavyRefusalExitCode(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "exec-started")
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\ntasks:\n" +
			"  unit:\n    run: [{sh: 'true'}]\n",
		"go.mod":      "module projectA\n\ngo 1.23\n",
		"x/x_test.go": "package x\nimport (\"os\"; \"testing\")\nfunc TestStartMarker(t *testing.T) { if err := os.WriteFile(\"" + marker + "\", nil, 0600); err != nil { t.Fatal(err) } }\n",
	})
	cacheHome, userHome := filepath.Join(f.base, "cache"), filepath.Join(f.base, "user")
	writeUserConfig(t, userHome, "")
	f.env = append(f.env, "XDG_CACHE_HOME="+cacheHome, "XDG_CONFIG_HOME="+userHome)
	common := filepath.Join(f.work, strings.TrimSpace(f.git("rev-parse", "--git-common-dir")))
	historyPath := filepath.Join(cacheHome, "graft", "stats.jsonl")
	for i := range 5 {
		if err := stats.AppendHeavySample(historyPath, "exec", common+"\x00go test\x00go test ./x", stats.HeavySample{
			Time: time.Now().Add(-time.Duration(5-i) * time.Minute), OwnS: 12, CPUS: 11,
		}); err != nil {
			t.Fatal(err)
		}
		if err := stats.AppendHeavySample(historyPath, "task", common+"\x00unit", stats.HeavySample{
			Time: time.Now().Add(-time.Duration(5-i) * time.Minute), OwnS: 12, CPUS: 11,
		}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("exec form history refuses before start", func(t *testing.T) {
		out, code := f.graft("", "exec", "--", "go", "test", "./x")
		if code != 75 || !strings.Contains(out, "refused:") {
			t.Fatalf("history refusal: exit %d\n%s", code, out)
		}
		if fileExists(marker) {
			t.Fatal("refused command started")
		}
		// a false GRAFT_EXEC_HEAVY is no heavy parent: the form is refused all the same
		for _, env := range []string{"GRAFT_EXEC_HEAVY=0", "GRAFT_EXEC_HEAVY=false"} {
			f.env = append(f.env, env)
			out, code := f.graft("", "exec", "--", "go", "test", "./x")
			f.env = f.env[:len(f.env)-1]
			if code != 75 || !strings.Contains(out, "refused:") || fileExists(marker) {
				t.Fatalf("history refusal with %s: exit %d\n%s", env, code, out)
			}
		}
		// a GRAFT_EXEC_HEAVY that does not parse is graft's own error, not a refusal
		f.env = append(f.env, "GRAFT_EXEC_HEAVY=invalid")
		out, code = f.graft("", "exec", "--", "go", "test", "./x")
		f.env = f.env[:len(f.env)-1]
		if code != 125 || strings.Contains(out, "refused:") {
			t.Fatalf("invalid GRAFT_EXEC_HEAVY: exit %d\n%s", code, out)
		}
	})
	t.Run("nested refusal survives false or dropped admission markers", func(t *testing.T) {
		for _, tc := range []struct{ env, cmd string }{
			{"GRAFT_EXEC_HEAVY=0", graftBin + " exec -- go test ./x"},
			{"GRAFT_EXEC_HEAVY=false", "env " + graftBin + " exec -- go test ./x"},
			{"GRAFT_ADMITTED=1", "env -u GRAFT_ADMITTED " + graftBin + " exec -- go test ./x"},
			{"GRAFT_HEAVY_ORIGIN=host", "env -u GRAFT_HEAVY_ORIGIN " + graftBin + " exec -- go test ./x"},
		} {
			f.env = append(f.env, tc.env)
			out, code := f.graft("", "exec", "--", "sh", "-c", tc.cmd)
			f.env = f.env[:len(f.env)-1]
			if code != 75 || !strings.Contains(out, "refused:") {
				t.Errorf("light exec with %s, %s: exit %d\n%s", tc.env, tc.cmd, code, out)
			}
		}
	})
	t.Run("heavy command keeps its own failure status", func(t *testing.T) {
		out, code := f.graft("", "exec", "--heavy", "--", "sh", "-c", "exit 1")
		if code != 1 || strings.Contains(out, "refused:") {
			t.Fatalf("command failure: exit %d\n%s", code, out)
		}
	})
	t.Run("unmarked heavy task uses refusal status", func(t *testing.T) {
		out, code := f.graft("", "unit")
		if code != 75 || !strings.Contains(out, "refused:") {
			t.Fatalf("task history refusal: exit %d\n%s", code, out)
		}
	})
	t.Run("marker write failure reports error and retains refusal", func(t *testing.T) {
		f.env = append(f.env, "GRAFT_REFUSAL_MARKER="+filepath.Join(f.base, "missing", "refused"))
		defer func() { f.env = f.env[:len(f.env)-1] }()
		out, code := f.graft("", "unit")
		if code != 75 || !strings.Contains(out, "writing refusal marker:") {
			t.Fatalf("marker write failure: exit %d\n%s", code, out)
		}
	})
}

func TestSlice2RefusalMarkerPathsAndExecStatus(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\ntasks:\n" +
			"  nestedheavy:\n    heavy: true\n    run: [{sh: 'true'}]\n" +
			"  relative:\n    dir: x\n    run: [{sh: 'graft nestedheavy'}]\n" +
			"  pass:\n    run: [{sh: 'true'}]\n" +
			"  twice:\n    run: [{sh: 'true'}, {sh: 'true'}]\n" +
			"  fail:\n    run: [{sh: 'exit 3'}]\n" +
			"  nested:\n    run: [{sh: 'graft nestedheavy'}]\n",
		"x/.keep": "",
	})
	userHome := filepath.Join(f.base, "user")
	writeUserConfig(t, userHome, "")
	f.env = append(f.env, "XDG_CACHE_HOME="+filepath.Join(f.base, "cache"), "XDG_CONFIG_HOME="+userHome)
	if err := os.Mkdir(filepath.Join(f.work, "tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	f.env = append(f.env, "TMPDIR=tmp")
	if out, code := f.graft("", "relative"); code != 75 || !strings.Contains(out, "refused") {
		t.Fatalf("relative TMPDIR and task directory: exit %d\n%s", code, out)
	}
	f.env[len(f.env)-1] = "TMPDIR=" + filepath.Join(f.base, "missing")
	for _, tc := range []struct {
		task string
		code int
	}{{"pass", 0}, {"fail", 1}, {"nested", 1}} {
		if out, code := f.graft("", tc.task); code != tc.code {
			t.Errorf("unavailable TMPDIR, %s: exit %d, want %d\n%s", tc.task, code, tc.code, out)
		}
	}
	if out, code := f.graft("", "twice"); code != 0 || strings.Count(out, "refusal marker unavailable") != 1 {
		t.Fatalf("unavailable TMPDIR warning: exit %d\n%s", code, out)
	}
	f.env = f.env[:len(f.env)-1]
	if out, code := f.graft("", "exec", "--", "sh", "-c", "exit 75"); code != 1 || !strings.Contains(out, "75 is reserved for a refusal by graft") {
		t.Fatalf("light exec exit 75: exit %d\n%s", code, out)
	}
	if out, code := f.graft("", "exec", "--heavy", "--", "sh", "-c", "exit 75"); code != 75 {
		t.Fatalf("heavy exec exit 75: exit %d\n%s", code, out)
	}
	// An exec without --heavy maps its command's own 75 to 1 wherever it
	// runs: under a heavy exec, through env or a shell, or with admission
	// markers in its environment. Only a nested graft's refusal marker
	// makes a light run exit 75.
	for _, inner := range [][]string{
		{graftBin, "exec", "--", "sh", "-c", "exit 75"},
		{"env", graftBin, "exec", "--", "sh", "-c", "exit 75"},
		{"sh", "-c", graftBin + " exec -- sh -c 'exit 75'"},
	} {
		args := append([]string{"exec", "--heavy", "--"}, inner...)
		if out, code := f.graft("", args...); code != 1 || !strings.Contains(out, "75 is reserved for a refusal by graft") {
			t.Fatalf("exec inside a heavy exec %q, exit 75: exit %d\n%s", inner, code, out)
		}
	}
	for _, marker := range []string{"GRAFT_ADMITTED=1", "GRAFT_ADMITTED=0", "GRAFT_HEAVY_ORIGIN=host"} {
		f.env = append(f.env, marker)
		out, code := f.graft("", "exec", "--", "sh", "-c", "exit 75")
		f.env = f.env[:len(f.env)-1]
		if code != 1 {
			t.Fatalf("light exec exit 75 with %s: exit %d\n%s", marker, code, out)
		}
	}
}

func TestExecRefusalIsBypassedOnHeavyRemoteHost(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\n",
		"go.mod":      "module projectA\n\ngo 1.23\n",
	})
	bin := filepath.Join(f.base, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	f.env = append(f.env, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "GRAFT_HEAVY_ORIGIN=host")
	out, code := f.graft("", "exec", "--", "go", "vet", "./x")
	if code != 0 || strings.Contains(out, "refused:") {
		t.Fatalf("remote heavy host refused exec: exit %d\n%s", code, out)
	}
}

// A marked parent admits before its dependencies run: a graft nested in one of
// them is inside admitted heavy work and is not refused as under a light
// parent (README.md, Checking tasks and run records). A marked dependency light
// by the history of its own runs lets a light command through and runs without
// the queue.
func TestSlice2DependencyAdmission(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\ntasks:\n" +
			"  nestedheavy:\n    heavy: true\n    run: [{sh: 'true'}]\n" +
			"  prep:\n    run: [{sh: 'graft nestedheavy'}]\n" +
			"  outer:\n    heavy: true\n    deps: [prep]\n    run: [{sh: 'true'}]\n" +
			"  lightmarked:\n    heavy: true\n    run: [{sh: 'true'}]\n" +
			"  usesld:\n    deps: [lightmarked]\n    run: [{sh: 'true'}]\n",
	})
	cacheHome, userHome := filepath.Join(f.base, "cache"), filepath.Join(f.base, "user")
	writeUserConfig(t, userHome, "")
	f.env = append(f.env, "XDG_CACHE_HOME="+cacheHome, "XDG_CONFIG_HOME="+userHome)
	out, code := f.graft("", "outer")
	if code != 0 || strings.Contains(out, "refused") {
		t.Fatalf("graft nested in a dependency of a marked parent: exit %d\n%s", code, out)
	}
	out, code = f.graft("", "usesld")
	if code != 75 || !strings.Contains(out, "its heavy dependency lightmarked cannot be skipped") {
		t.Fatalf("marked dependency without history: exit %d\n%s", code, out)
	}
	for i := range 5 {
		if out, code := f.graft("", "lightmarked"); code != 0 {
			t.Fatalf("run %d of lightmarked: exit %d\n%s", i+1, code, out)
		}
	}
	out, code = f.graft("", "usesld")
	if code != 0 || strings.Contains(out, "refused") || !strings.Contains(out, "lightmarked: light by its history") || strings.Contains(out, "lightmarked: heavy") {
		t.Fatalf("marked dependency light by its runs: exit %d\n%s", code, out)
	}
}

// graft stats says "refused without --heavy" exactly when a run without
// --heavy refuses, and "runs without the queue" exactly when a marked task
// runs without it, with slow runs on the remote_heavy host in the history.
func TestSlice2StatsLinesMatchAdmission(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\ntasks:\n" +
			"  slowhost:\n    run: [{sh: 'true'}]\n" +
			"  slowhere:\n    run: [{sh: 'true'}]\n" +
			"  markedhost:\n    heavy: true\n    run: [{sh: 'true'}]\n",
	})
	cacheHome, userHome := filepath.Join(f.base, "cache"), filepath.Join(f.base, "user")
	writeUserConfig(t, userHome, "")
	f.env = append(f.env, "XDG_CACHE_HOME="+cacheHome, "XDG_CONFIG_HOME="+userHome)
	// One real run of each puts the task in the journal graft stats reads.
	for _, task := range []string{"slowhost", "slowhere", "markedhost"} {
		if out, code := f.graft("", task, "--heavy"); code != 0 {
			t.Fatalf("seed run of %s: exit %d\n%s", task, code, out)
		}
	}
	common := filepath.Join(f.work, strings.TrimSpace(f.git("rev-parse", "--git-common-dir")))
	historyPath := filepath.Join(cacheHome, "graft", "stats.jsonl")
	add := func(task string, own, cpu float64, n int, host bool) {
		t.Helper()
		for range n {
			if err := stats.AppendHeavySample(historyPath, "task", common+"\x00"+task, stats.HeavySample{Time: time.Now(), OwnS: own, CPUS: cpu, Host: host}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Quick here, the three latest slow on the host: heavy by all runs.
	add("slowhost", 1, 1, 5, false)
	add("slowhost", 12, 0, 3, true)
	add("markedhost", 1, 1, 5, false)
	add("markedhost", 12, 0, 3, true)
	// Slow here among many quick host runs: not heavy by all runs.
	add("slowhere", 20, 10, 5, false)
	add("slowhere", 2, 0, 50, true)

	report, code := f.graft("", "stats")
	if code != 0 {
		t.Fatalf("graft stats: exit %d\n%s", code, report)
	}
	for _, task := range []string{"slowhost", "slowhere"} {
		out, code := f.graft("", task)
		refused := code == 75 && strings.Contains(out, "refused: "+task+" is heavy by its history")
		reported := strings.Contains(report, "unmarked over 10s: "+task+" ") && strings.Contains(report, "refused without --heavy")
		if refused != reported || refused != (task == "slowhost") {
			t.Fatalf("%s: run refused=%v (exit %d), stats reports refusal=%v\nrun:\n%s\nstats:\n%s", task, refused, code, reported, out, report)
		}
	}
	out, code := f.graft("", "markedhost")
	light := strings.Contains(out, "markedhost: light by its history")
	reported := strings.Contains(report, "marked under 8s: markedhost ")
	if code != 0 || light || reported {
		t.Fatalf("markedhost: exit %d, ran light=%v, stats reports light=%v\nrun:\n%s\nstats:\n%s", code, light, reported, out, report)
	}
}
