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

// TestReleaseChecksBeforeTheGate: a release bumps before its checks and its
// gate; the refusal puts the version files back.
func TestCommitChecksBeforeTheGate(t *testing.T) {
	t.Parallel()
	f, gateRuns := checksFirstRepo(t, "")
	head := f.git("rev-parse", "HEAD")
	f.write("a.txt", "1\n2\n3\n")
	f.write("new.txt", "new\n")
	f.write("half.txt", "staged\n")
	f.git("add", "half.txt")
	f.write("half.txt", "staged\nnot staged\n")
	out, code := f.graft("", "commit", "-m", "feat: other work")
	if code == 0 || !strings.Contains(out, "a.txt: takes back "+head[:12]) {
		t.Fatalf("revert was not refused, exit %d\n%s", code, out)
	}
	if got := f.git("diff", "--cached", "--name-only"); got != "half.txt" {
		t.Errorf("staged paths after refusal = %q, want half.txt", got)
	}
	if got := strings.TrimSpace(f.git("show", ":half.txt")); got != "staged" {
		t.Errorf("staged half.txt = %q", got)
	}
	f.mustGraft("commit", "-m", "feat: undo "+head[:7])
	if n := gateRuns(); n != 0 {
		t.Errorf("light commits ran the gate %d times", n)
	}
	f.write("secret.txt", "const id = \"AKIA"+strings.Repeat("Q", 16)+"\"\n")
	before := f.git("rev-parse", "HEAD")
	if out, code := f.graft("", "commit", "-m", "feat: key"); code == 0 || !strings.Contains(out, "secret.txt") {
		t.Errorf("secret was not refused, exit %d\n%s", code, out)
	}
	if got := f.git("rev-parse", "HEAD"); got != before {
		t.Errorf("secret refusal changed HEAD from %s to %s", before, got)
	}
	if n := gateRuns(); n != 0 {
		t.Errorf("light commit ran the gate %d times", n)
	}
}

func TestCommitChecksVersionRollback(t *testing.T) {
	t.Parallel()
	f, _ := checksFirstRepo(t, "")
	before := f.git("rev-parse", "HEAD")
	f.write("app.txt", "version: 0.9.0\n")
	f.write("ordinary.txt", "change\n")
	out, code := f.graft("", "commit", "-m", "feat: drift")
	if code == 0 || !strings.Contains(strings.ToLower(out), "version") {
		t.Fatalf("version rollback was not refused, exit %d\n%s", code, out)
	}
	if got := f.git("rev-parse", "HEAD"); got != before {
		t.Errorf("version refusal changed HEAD from %s to %s", before, got)
	}
}

// TestLargeFileIsPrintedAndCommitted: a file over a size limit is named once
// by graft check and by the commit, and refuses neither.
func TestLargeFileIsPrintedAndCommitted(t *testing.T) {
	t.Parallel()
	f, _ := checksFirstRepo(t, "checks: {large_files: {max_text_bytes: 1024}}\n")
	f.write("big.txt", strings.Repeat("x\n", 1024))
	f.git("add", "big.txt")
	const found = "graft: large file: big.txt: 2.0 KiB exceeds the limit of 1.0 KiB\n"
	for _, args := range [][]string{{"check"}, {"commit", "-m", "feat: a large file"}} {
		if out := f.mustGraft(args...); strings.Count(out, found) != 1 {
			t.Errorf("graft %q, want %q once in:\n%s", args, found, out)
		}
	}
	if got := f.git("ls-tree", "--name-only", "HEAD", "big.txt"); got != "big.txt" {
		t.Errorf("HEAD has %q, want the large file", got)
	}
}

func TestReleaseChecksBeforeTheGate(t *testing.T) {
	t.Parallel()
	f, gateRuns := checksFirstRepo(t, "")
	f.write("app.txt", "version: 1.0.0\n\x00\n")
	f.mustPlainCommit("feat: a binary file")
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
	t.Parallel()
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
