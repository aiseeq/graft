package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProgressFailureAndNested(t *testing.T) {
	f := tasksRepo(t, "gate:\n  - task: broken\ntasks:\n  broken:\n    heavy: true\n    run: ["+helperStep("fail")+"]\n  nested:\n    run: [["+yamlQuote(graftBin)+", exec, --heavy, --, "+yamlQuote(helperBin)+", fail]]\n", nil)
	path := filepath.Join(t.TempDir(), "progress")
	f.env = append(f.env, "GRAFT_PROGRESS_FILE="+path, "GRAFT_HEAVY=local")
	for i := 0; i < 2; i++ {
		os.Remove(path)
		out, code := f.graft("", "gate")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if code == 0 || !strings.Contains(string(data), "heavy") || strings.Contains(string(data), "failing on purpose") {
			t.Fatalf("code %d, output %s, progress %s", code, out, data)
		}
		if i == 1 && !strings.Contains(string(data), "same reason as") {
			t.Fatalf("missing repeated failure: %s", data)
		}
		for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
			if !strings.Contains(out, line+"\n") {
				t.Fatalf("progress line not in output: %q\n%s", line, out)
			}
		}
	}
	os.Remove(path)
	out, code := f.graft("", "nested")
	data, err := os.ReadFile(path)
	if err != nil || code == 0 || !strings.Contains(string(data), "heavy, admitted after") || !strings.Contains(out, "heavy, admitted after") {
		t.Fatalf("nested exit %d, error %v, output %s, progress %s", code, err, out, data)
	}
	os.Remove(path)
	_, code = f.graft("", "missing-task")
	if code == 0 {
		t.Fatal("unknown task passed")
	}
	if data, err = os.ReadFile(path); err == nil && len(data) > 0 {
		t.Fatalf("unknown task progress: %s", data)
	}
}

func TestProgressCacheAndErrors(t *testing.T) {
	f := tasksRepo(t, "tasks:\n  verifyunit:\n    cache: tree\n    run: ["+helperStep("ok")+"]\n", nil)
	path := filepath.Join(t.TempDir(), "progress")
	f.env = append(f.env, "GRAFT_PROGRESS_FILE="+path)
	if out, code := f.graft("", "verifyunit"); code != 0 {
		t.Fatalf("first run %d: %s", code, out)
	}
	os.Remove(path)
	out, code := f.graft("", "verifyunit")
	data, err := os.ReadFile(path)
	if code != 0 || err != nil || !strings.Contains(string(data), "passed on this tree") || !strings.Contains(out, string(data)) {
		t.Fatalf("cache %d: %s; file %q: %v", code, out, data, err)
	}
	os.Remove(path)
	out, code = f.graft("", "exec", "--", "graft-missing-command-for-test")
	data, err = os.ReadFile(path)
	if code != 127 || !strings.Contains(out, "graft-missing-command-for-test") || (err == nil && len(data) != 0) {
		t.Fatalf("missing command %d: %s; file %q: %v", code, out, data, err)
	}
}
