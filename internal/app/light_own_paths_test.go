package app

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/message"
)

// newVersionedLightRepo is a file mode repository at version 1.0.0 with no
// remote and no gate: a light commit bumps it to 1.0.1.
func newVersionedLightRepo(t *testing.T) (string, func(...string) string) {
	t.Helper()
	root := t.TempDir()
	git := func(args ...string) string { return strings.TrimSpace(gittest.Run(t, root, args...)) }
	git("init", "-q", "-b", "main")
	git("config", "user.name", "Synthetic Test")
	git("config", "user.email", "synthetic@example.invalid")
	for path, content := range map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: file, file: VERSION}\ncommit: {conventional: false}\ngate: []\n",
		"VERSION":     "1.0.0\n",
		"tracked.txt": "before\n",
	} {
		writeLightFile(t, root, path, content)
	}
	git("add", ".")
	git("commit", "-q", "-m", "base")
	return root, git
}

func writeLightFile(t *testing.T, root, path, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readLightFile(t *testing.T, root, path string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(path)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func lightSecret() string {
	return "const token = \"AKIA" + strings.Repeat("Q", 16) + "\"\n"
}

func lightCommit(app *App, subject string) error {
	return app.Commit(context.Background(), CommitOptions{Message: message.Source{Parts: []string{subject}}})
}

// lateWrite is another writer acting in the window after the snapshot.
func lateWrite(t *testing.T, root string, files map[string]string, stage ...string) func(*gitx.Repo, string) error {
	t.Helper()
	return func(repo *gitx.Repo, _ string) error {
		for path, content := range files {
			writeLightFile(t, root, path, content)
		}
		if len(stage) == 0 {
			return nil
		}
		_, err := repo.Git(append([]string{"add", "--"}, stage...)...)
		return err
	}
}

func checkVersionAt(t *testing.T, root string, git func(...string) string, head, index, work string) {
	t.Helper()
	if got := git("show", "HEAD:VERSION"); got != head {
		t.Errorf("HEAD:VERSION=%q, want %q", got, head)
	}
	if got := git("show", ":VERSION"); got != index {
		t.Errorf("index VERSION=%q, want %q", got, index)
	}
	if got := strings.TrimSpace(readLightFile(t, root, "VERSION")); got != work {
		t.Errorf("work tree VERSION=%q, want %q", got, work)
	}
}

func TestLightBumpSuccessLeavesVersionFilesAsHead(t *testing.T) {
	root, git := newVersionedLightRepo(t)
	writeLightFile(t, root, "tracked.txt", "work\n")
	writeLightFile(t, root, "new.txt", "new\n")
	var stderr bytes.Buffer
	if err := lightCommit(&App{Dir: root, Stdout: io.Discard, Stderr: &stderr, Command: "commit"}, "feat: PROJ-123 work"); err != nil {
		t.Fatal(err)
	}
	checkVersionAt(t, root, git, "1.0.1", "1.0.1", "1.0.1")
	if got := git("ls-tree", "--name-only", "HEAD"); got != ".graft.yaml\nVERSION\nnew.txt\ntracked.txt" {
		t.Fatalf("HEAD paths=%q", got)
	}
	if got := git("status", "--porcelain"); got != "" {
		t.Fatalf("status after commit=%q, want clean", got)
	}
	if strings.Contains(stderr.String(), "HEAD has graft's new version") {
		t.Fatalf("plain commit warned about another writer: %q", stderr.String())
	}
}

func TestLightBumpRefusalLeavesVersionFilesAlone(t *testing.T) {
	root, git := newVersionedLightRepo(t)
	before := git("rev-parse", "HEAD")
	writeLightFile(t, root, "secret.txt", lightSecret())
	err := lightCommit(&App{Dir: root, Stdout: io.Discard, Stderr: io.Discard, Command: "commit"}, "feat: PROJ-123 work")
	if err == nil || !strings.Contains(err.Error(), "secret") {
		t.Fatalf("commit err=%v, want secret refusal", err)
	}
	if got := git("rev-parse", "HEAD"); got != before {
		t.Fatalf("HEAD moved on refusal: %s", got)
	}
	checkVersionAt(t, root, git, "1.0.0", "1.0.0", "1.0.0")
	if got := git("diff", "--cached", "--name-only"); got != "" {
		t.Fatalf("staged after refusal=%q, want the index as it was", got)
	}
}

func TestLightBumpRefusalKeepsLateStagedPath(t *testing.T) {
	root, git := newVersionedLightRepo(t)
	writeLightFile(t, root, "secret.txt", lightSecret())
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard, Command: "commit"}
	app.afterLightTree = lateWrite(t, root, map[string]string{"late.txt": "late\n"}, "late.txt")
	if err := lightCommit(app, "feat: PROJ-123 work"); err == nil {
		t.Fatal("secret was committed")
	}
	if got := git("diff", "--cached", "--name-only"); got != "late.txt" {
		t.Fatalf("staged after refusal=%q, want only the late writer's late.txt", got)
	}
	checkVersionAt(t, root, git, "1.0.0", "1.0.0", "1.0.0")
}

func TestLightBumpRefusalKeepsLateStagedVersionEdit(t *testing.T) {
	root, git := newVersionedLightRepo(t)
	writeLightFile(t, root, "secret.txt", lightSecret())
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard, Command: "commit"}
	app.afterLightTree = lateWrite(t, root, map[string]string{"VERSION": "1.0.9\n"}, "VERSION")
	if err := lightCommit(app, "feat: PROJ-123 work"); err == nil {
		t.Fatal("secret was committed")
	}
	checkVersionAt(t, root, git, "1.0.0", "1.0.9", "1.0.9")
}

func TestLightBumpRefusalKeepsLateWorkTreeVersionEdit(t *testing.T) {
	root, git := newVersionedLightRepo(t)
	writeLightFile(t, root, "secret.txt", lightSecret())
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard, Command: "commit"}
	app.afterLightTree = lateWrite(t, root, map[string]string{"VERSION": "1.0.9\n"})
	if err := lightCommit(app, "feat: PROJ-123 work"); err == nil {
		t.Fatal("secret was committed")
	}
	checkVersionAt(t, root, git, "1.0.0", "1.0.0", "1.0.9")
}

func TestLightBumpSuccessKeepsLateStagedVersionEdit(t *testing.T) {
	root, git := newVersionedLightRepo(t)
	writeLightFile(t, root, "tracked.txt", "work\n")
	var stderr bytes.Buffer
	app := &App{Dir: root, Stdout: io.Discard, Stderr: &stderr, Command: "commit"}
	app.afterLightTree = lateWrite(t, root, map[string]string{"VERSION": "1.0.9\n"}, "VERSION")
	if err := lightCommit(app, "feat: PROJ-123 work"); err != nil {
		t.Fatal(err)
	}
	checkVersionAt(t, root, git, "1.0.1", "1.0.9", "1.0.9")
	if got := strings.Count(stderr.String(), "graft: VERSION: HEAD has graft's new version, the index and the work tree keep"); got != 1 {
		t.Fatalf("warning lines=%d in %q, want one naming the index and the work tree", got, stderr.String())
	}
}

func TestLightBumpSuccessKeepsLateWorkTreeVersionEdit(t *testing.T) {
	root, git := newVersionedLightRepo(t)
	writeLightFile(t, root, "tracked.txt", "work\n")
	var stderr bytes.Buffer
	app := &App{Dir: root, Stdout: io.Discard, Stderr: &stderr, Command: "commit"}
	app.afterLightTree = lateWrite(t, root, map[string]string{"VERSION": "1.0.9\n"})
	if err := lightCommit(app, "feat: PROJ-123 work"); err != nil {
		t.Fatal(err)
	}
	checkVersionAt(t, root, git, "1.0.1", "1.0.1", "1.0.9")
	if got := strings.Count(stderr.String(), "graft: VERSION: HEAD has graft's new version, the work tree keeps"); got != 1 {
		t.Fatalf("warning lines=%d in %q, want one naming the work tree", got, stderr.String())
	}
}

func TestLightAmendRefusalKeepsLateStagedPath(t *testing.T) {
	root, git := newAllowEmptyCommitRepo(t)
	before := strings.TrimSpace(git("rev-parse", "HEAD"))
	writeLightFile(t, root, "secret.txt", lightSecret())
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard, Command: "amend"}
	app.afterLightTree = lateWrite(t, root, map[string]string{"late.txt": "late\n"}, "late.txt")
	if err := app.Amend(context.Background(), false); err == nil || !strings.Contains(err.Error(), "secret") {
		t.Fatalf("amend err=%v, want secret refusal", err)
	}
	if got := strings.TrimSpace(git("rev-parse", "HEAD")); got != before {
		t.Fatalf("HEAD moved on refusal: %s", got)
	}
	if got := strings.TrimSpace(git("diff", "--cached", "--name-only")); got != "late.txt" {
		t.Fatalf("staged after refusal=%q, want only the late writer's late.txt", got)
	}
}

func TestLightAmendHeadMovedBeforeRefKeepsLateStagedPath(t *testing.T) {
	root, git := newAllowEmptyCommitRepo(t)
	oldHead := strings.TrimSpace(git("rev-parse", "HEAD"))
	writeLightFile(t, root, "tracked.txt", "amended\n")
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard, Command: "amend"}
	app.afterLightTree = lateWrite(t, root, map[string]string{"late.txt": "late\n"}, "late.txt")
	app.beforeLightRef = func(repo *gitx.Repo) error {
		moved, err := repo.Git("commit-tree", oldHead+"^{tree}", "-p", oldHead, "-m", "external")
		if err != nil {
			return err
		}
		_, err = repo.Git("update-ref", "HEAD", strings.TrimSpace(moved), oldHead)
		return err
	}
	if err := app.Amend(context.Background(), false); err == nil || !strings.Contains(err.Error(), "HEAD moved while creating") {
		t.Fatalf("amend err=%v, want compare-and-swap refusal", err)
	}
	if got := strings.TrimSpace(git("diff", "--cached", "--name-only", "HEAD")); !strings.Contains(got, "late.txt") {
		t.Fatalf("staged after refusal=%q, want late.txt kept", got)
	}
}

func TestLightCommitLeavesOutPathsWrittenDuringChecks(t *testing.T) {
	root, git := newAllowEmptyCommitRepo(t)
	writeLightFile(t, root, "tracked.txt", "commit\n")
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard, Command: "commit"}
	app.afterLightTree = lateWrite(t, root, map[string]string{"late.txt": "late\n"})
	if err := lightCommit(app, "feat: PROJ-123 checked"); err != nil {
		t.Fatal(err)
	}
	if got := git("ls-tree", "--name-only", "HEAD"); strings.Contains(got, "late.txt") {
		t.Fatalf("late.txt entered commit: %q", got)
	}
	if got := strings.TrimSpace(git("status", "--short")); got != "?? late.txt" {
		t.Fatalf("late worktree path status=%q, want untracked late.txt", got)
	}
}

func TestLightAmendLeavesOutPathsWrittenDuringChecks(t *testing.T) {
	root, git := newAllowEmptyCommitRepo(t)
	writeLightFile(t, root, "tracked.txt", "amended\n")
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard, Command: "amend"}
	app.afterLightTree = lateWrite(t, root, map[string]string{"late.txt": "late\n"})
	if err := app.Amend(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if got := git("ls-tree", "--name-only", "HEAD"); strings.Contains(got, "late.txt") {
		t.Fatalf("late.txt entered amended commit: %q", got)
	}
	if got := strings.TrimSpace(git("status", "--short")); got != "?? late.txt" {
		t.Fatalf("late worktree path status=%q, want untracked late.txt", got)
	}
}

func TestLightCommitLeavesChecksWritesUnderStartPathOut(t *testing.T) {
	root, git := newVersionedLightRepo(t)
	writeLightFile(t, root, "tracked.txt", "checked\n")
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard, Command: "commit"}
	app.afterLightTree = lateWrite(t, root, map[string]string{"tracked.txt": "writer\n"})
	if err := lightCommit(app, "feat: PROJ-123 checked"); err != nil {
		t.Fatal(err)
	}
	if got := git("show", "HEAD:tracked.txt"); got != "checked" {
		t.Fatalf("committed start-path content=%q, want checked", got)
	}
	if got := readLightFile(t, root, "tracked.txt"); got != "writer\n" {
		t.Fatalf("worktree writer content=%q", got)
	}
	if got := git("status", "--porcelain"); got != "M tracked.txt" {
		t.Fatalf("status=%q, want only the writer's tracked.txt", got)
	}
}

func TestLightAmendCommitsStartPathContentWhenChecksWriteIt(t *testing.T) {
	root, git := newAllowEmptyCommitRepo(t)
	writeLightFile(t, root, "tracked.txt", "checked\n")
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard, Command: "amend"}
	app.afterLightTree = lateWrite(t, root, map[string]string{"tracked.txt": "writer\n"})
	if err := app.Amend(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(git("show", "HEAD:tracked.txt")); got != "checked" {
		t.Fatalf("amended start-path content=%q, want checked", got)
	}
	if got := readLightFile(t, root, "tracked.txt"); got != "writer\n" {
		t.Fatalf("worktree writer content=%q", got)
	}
}

func TestLightMergeFromSubdirectoryRecordsBothParents(t *testing.T) {
	root, git := newAllowEmptyCommitRepo(t)
	writeLightFile(t, root, "sub/inner.txt", "base\n")
	git("add", "sub")
	git("commit", "-q", "-m", "sub")
	git("switch", "-q", "-c", "side")
	writeLightFile(t, root, "side.txt", "side\n")
	git("add", "side.txt")
	git("commit", "-q", "-m", "side")
	side := strings.TrimSpace(git("rev-parse", "HEAD"))
	git("switch", "-q", "main")
	writeLightFile(t, root, "main.txt", "main\n")
	git("add", "main.txt")
	git("commit", "-q", "-m", "main")
	mainHead := strings.TrimSpace(git("rev-parse", "HEAD"))
	git("merge", "-q", "--no-ff", "--no-commit", side)
	repo := mustOpenLightRepo(t, root)
	if _, err := os.Stat(filepath.Join(repo.GitDir, "MERGE_HEAD")); err != nil {
		t.Fatalf("fixture has no merge in progress: %v", err)
	}
	app := &App{Dir: filepath.Join(root, "sub"), Stdout: io.Discard, Stderr: io.Discard, Command: "commit"}
	if err := lightCommit(app, "merge side PROJ-123"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(git("rev-list", "--parents", "-n", "1", "HEAD")); len(got) != 3 || got[1] != mainHead || got[2] != side {
		t.Fatalf("merge commit parents=%q, want %s and %s", got, mainHead, side)
	}
	if _, err := os.Stat(filepath.Join(repo.GitDir, "MERGE_HEAD")); !os.IsNotExist(err) {
		t.Fatalf("MERGE_HEAD after the merge commit: %v", err)
	}
	if got := git("reflog", "-1", "--format=%gs", "HEAD"); !strings.HasPrefix(got, "commit (merge): merge side PROJ-123") {
		t.Fatalf("merge reflog=%q", got)
	}
	if got := git("show", "HEAD:side.txt"); got != "side" {
		t.Fatalf("merge commit lacks the merged file: %q", got)
	}
}

// trackedJournalLight is a tracked ticket fixture whose stub tk notes the
// ticket in the root it runs in.
func trackedJournalLight(t *testing.T) (*syncPushFixture, string, []byte) {
	t.Helper()
	f := trackedJournalFixture(t)
	trackedJournalTK(t)
	t.Setenv("TK_TICKET_FILE", filepath.Join("docs", "tasks", "proj-123-fix.md"))
	ticket := filepath.Join(f.work, "docs", "tasks", "proj-123-fix.md")
	before, err := os.ReadFile(ticket)
	if err != nil {
		t.Fatal(err)
	}
	return f, ticket, before
}

func TestLightJournalRefusalKeepsLateStagedPath(t *testing.T) {
	f, ticket, before := trackedJournalLight(t)
	writeLightFile(t, f.work, "secret.txt", lightSecret())
	app := &App{Dir: f.work, Stdout: io.Discard, Stderr: io.Discard, Command: "commit"}
	app.afterLightTree = lateWrite(t, f.work, map[string]string{"late.txt": "late\n"}, "late.txt")
	if err := lightCommit(app, "fix: proj-123-fix thing"); err == nil || !strings.Contains(err.Error(), "secret") {
		t.Fatalf("commit err=%v, want secret refusal", err)
	}
	if got := f.git(f.work, "diff", "--cached", "--name-only"); got != "late.txt" {
		t.Fatalf("staged after refusal=%q, want only the late writer's late.txt", got)
	}
	if after, err := os.ReadFile(ticket); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("ticket bytes changed after refusal: %q, %v", after, err)
	}
}

func TestLightJournalHeadMovedLeavesTicketAsItWas(t *testing.T) {
	f, ticket, before := trackedJournalLight(t)
	writeLightFile(t, f.work, "change", "change\n")
	oldHead := f.git(f.work, "rev-parse", "HEAD")
	var external string
	app := &App{Dir: f.work, Stdout: io.Discard, Stderr: io.Discard, Command: "commit"}
	app.beforeLightRef = func(repo *gitx.Repo) error {
		moved, err := repo.Git("commit-tree", oldHead+"^{tree}", "-p", oldHead, "-m", "external")
		if err != nil {
			return err
		}
		external = strings.TrimSpace(moved)
		_, err = repo.Git("update-ref", "HEAD", external, oldHead)
		return err
	}
	if err := lightCommit(app, "fix: proj-123-fix thing"); err == nil || !strings.Contains(err.Error(), "HEAD moved while creating") {
		t.Fatalf("commit err=%v, want compare-and-swap refusal", err)
	}
	if got := f.git(f.work, "rev-parse", "HEAD"); got != external {
		t.Fatalf("HEAD=%s, want the external commit %s", got, external)
	}
	if after, err := os.ReadFile(ticket); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("ticket bytes changed after refusal: %q, %v", after, err)
	}
	if got := f.git(f.work, "diff", "--cached", "--", "docs/tasks/proj-123-fix.md"); got != "" {
		t.Fatalf("ticket note staged after refusal:\n%s", got)
	}
}

func TestLightJournalSuccessKeepsLateTicketEdit(t *testing.T) {
	f, ticket, before := trackedJournalLight(t)
	writeLightFile(t, f.work, "change", "change\n")
	late := string(before) + "late edit\n"
	var stderr bytes.Buffer
	app := &App{Dir: f.work, Stdout: io.Discard, Stderr: &stderr, Command: "commit"}
	app.afterLightTree = lateWrite(t, f.work, map[string]string{"docs/tasks/proj-123-fix.md": late})
	if err := lightCommit(app, "fix: proj-123-fix thing"); err != nil {
		t.Fatal(err)
	}
	committed := f.git(f.work, "show", "HEAD:docs/tasks/proj-123-fix.md")
	if !strings.Contains(committed, "graft commit after ") || strings.Contains(committed, "late edit") {
		t.Fatalf("committed ticket=%q, want the note without the late edit", committed)
	}
	if got := f.git(f.work, "show", ":docs/tasks/proj-123-fix.md"); got != committed {
		t.Fatalf("index ticket=%q, want HEAD's %q", got, committed)
	}
	if got, err := os.ReadFile(ticket); err != nil || string(got) != late {
		t.Fatalf("work tree ticket=%q, %v; want the late edit kept", got, err)
	}
	if got := strings.Count(stderr.String(), "graft: docs/tasks/proj-123-fix.md: HEAD has graft's new version, the work tree keeps"); got != 1 {
		t.Fatalf("warning lines=%d in %q", got, stderr.String())
	}
}
