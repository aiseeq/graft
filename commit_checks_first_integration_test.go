package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// checksFirstRepo is a repository whose gate leaves a line in the file at mark
// for each run, then runs the steps in gate. Its HEAD is a commit to a.txt.
func checksFirstRepo(t *testing.T, gate string) (f *fixture, gateRuns func() int) {
	t.Helper()
	mark := filepath.Join(t.TempDir(), "gate-runs")
	f = newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file, sync: [{path: app.txt, format: regex, pattern: 'version: ([0-9.]*)'}]}\ngate:\n  - [sh, -c, " + yamlQuote("echo ran >> "+mark) + "]\n" + gate,
		"VERSION":     "1.0.0\n",
		"app.txt":     "version: 1.0.0\n",
		"a.txt":       "1\n2\n3\n",
	})
	f.mustPlainCommit("feat: base")
	f.write("a.txt", "1\ntwo\n3\n")
	f.mustPlainCommit("feat: merged work")
	return f, func() int {
		data, err := os.ReadFile(mark)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.Count(string(data), "ran")
	}
}

// TestCommitChecksBeforeTheGate: what the content checks refuse is refused
// before the gate, which can wait long for the machine, with the index as it
// was; the same work passes once the message says it is meant.
// TestReleaseChecksBeforeTheGate: a release bumps before its checks and its
// gate; the refusal puts the version files back.
func TestReleaseChecksBeforeTheGate(t *testing.T) {
	f, gateRuns := checksFirstRepo(t, "checks: {large_files: {max_text_bytes: 1024}}\n")
	f.write("app.txt", "version: 1.0.0\n"+strings.Repeat("x\n", 1024))
	f.mustPlainCommit("feat: a large file")
	head := f.git("rev-parse", "HEAD")
	out, code := f.graft("", "release", "--minor")
	if code == 0 || !strings.Contains(out, "staged changes failed the checks") || !strings.Contains(out, "app.txt") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if n := gateRuns(); n != 0 {
		t.Errorf("the gate ran %d times before the refusal", n)
	}
	if got := f.git("status", "--porcelain"); got != "" {
		t.Errorf("left in the tree: %q", got)
	}
	if got := f.git("rev-parse", "HEAD"); got != head || strings.TrimSpace(f.read("VERSION")) != "1.0.0" {
		t.Errorf("HEAD %s, VERSION %q", got, f.read("VERSION"))
	}
}

// TestAmendChecksBeforeTheGate: an amend is refused before its gate too.
func TestAmendChecksBeforeTheGate(t *testing.T) {
	f, gateRuns := checksFirstRepo(t, "")
	head := f.git("rev-parse", "HEAD")
	f.write("b.txt", "b\n")
	f.mustPlainCommit("feat: b")
	f.write("a.txt", "1\n2\n3\n")
	out, code := f.graft("", "amend")
	if code == 0 || !strings.Contains(out, "a.txt: takes back "+head[:12]) {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if n := gateRuns(); n != 0 {
		t.Errorf("the gate ran %d times before the refusal", n)
	}
}

// TestCommitChecksWhatTheGateLeaves: the checks before the gate do not stand in
// for those after it, and leave to them the version files a gate step syncs.
