package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/message"
)

const carryTicket = "docs/tasks/PROJ-123.md"

func carryFixture(t *testing.T, branchText, dirtyText string) (*syncPushFixture, string) {
	return carryFixturePath(t, carryTicket, "# PROJ-123\n\nСтатус: открыта\n\n## Журнал\n- начало\n", branchText, dirtyText)
}

func carryFixtureBase(t *testing.T, base, branchText, dirtyText string) (*syncPushFixture, string) {
	return carryFixturePath(t, carryTicket, base, branchText, dirtyText)
}

func carryFixturePath(t *testing.T, ticketPath, base, branchText, dirtyText string) (*syncPushFixture, string) {
	t.Helper()
	f := newSyncPushFixture(t, false)
	path := filepath.Join(f.work, ticketPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(base), 0o600); err != nil {
		t.Fatal(err)
	}
	f.git(f.work, "add", ticketPath)
	f.git(f.work, "commit", "-q", "-m", "ticket base")
	baseHead := f.git(f.work, "rev-parse", "HEAD")
	f.git(f.work, "push", "-q", "origin", "main")
	f.git(f.work, "checkout", "-q", "-b", "PROJ-123")
	if err := os.WriteFile(path, []byte(branchText), 0o600); err != nil {
		t.Fatal(err)
	}
	f.git(f.work, "add", ticketPath)
	f.git(f.work, "commit", "-q", "-m", "ticket branch")
	f.git(f.work, "checkout", "-q", "main")
	if dirtyText != "" {
		if err := os.WriteFile(path, []byte(dirtyText), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return f, baseHead
}

func runCarryMerge(t *testing.T, f *syncPushFixture) error {
	t.Helper()
	a := &App{Dir: f.work, Stdout: io.Discard, Stderr: io.Discard}
	a.runCommitGate = func(context.Context, *gitx.Repo, *config.Config, string, string) error { return nil }
	return a.Merge(context.Background(), MergeOptions{Branch: "PROJ-123"})
}

func assertCarryIndex(t *testing.T, f *syncPushFixture, expected []byte, unstaged bool) {
	t.Helper()
	cmd := exec.Command("git", "show", ":"+carryTicket)
	cmd.Dir = f.work
	got, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, expected) {
		t.Errorf("index = %q; want %q", got, expected)
	}
	status := f.git(f.work, "status", "--porcelain", "--", carryTicket)
	if unstaged && !strings.HasPrefix(status, "M ") {
		t.Errorf("status = %q; want unstaged ticket", status)
	}
}

func TestMergeCarriesUnstagedTicketJournalAndKeepsIndexAtResult(t *testing.T) {
	base := "# PROJ-123\n\nСтатус: открыта\n\n## Журнал\n- начало\n"
	branch := strings.Replace(base, "Статус: открыта", "Статус: в работе", 1)
	dirty := base + "- trunk note\n"
	f, head := carryFixture(t, branch, dirty)
	if err := runCarryMerge(t, f); err != nil {
		t.Fatalf("Merge: %v", err)
	}
	expected := branch + "- trunk note\n"
	got, err := os.ReadFile(filepath.Join(f.work, carryTicket))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, []byte(expected)) {
		t.Errorf("ticket = %q; want %q", got, expected)
	}
	if got := f.git(f.work, "rev-parse", "HEAD"); got == head {
		t.Errorf("HEAD did not advance: %s", got)
	}
	assertCarryIndex(t, f, []byte(branch), true)
}

func TestMergeTicketCarryRefusesWhenMainCheckoutOwnsTkJournal(t *testing.T) {
	base := "# PROJ-123\n\nСтатус: открыта\n\n## Журнал\n- начало\n"
	branch := strings.Replace(base, "Статус: открыта", "Статус: в работе", 1)
	f, head := carryFixture(t, branch, "")
	linked := filepath.Join(f.root, "linked")
	f.git(f.work, "checkout", "-q", "-b", "parked")
	f.git(f.work, "worktree", "add", "-q", linked, "main")
	primaryDirty := base + "- primary note\n"
	linkedDirty := base + "- linked note\n"
	if err := os.WriteFile(filepath.Join(f.work, carryTicket), []byte(primaryDirty), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linked, carryTicket), []byte(linkedDirty), 0600); err != nil {
		t.Fatal(err)
	}
	err := (&App{Dir: linked, Stdout: io.Discard, Stderr: io.Discard}).Merge(context.Background(), MergeOptions{Branch: "PROJ-123"})
	if err == nil || !strings.Contains(err.Error(), "nothing published") {
		t.Fatalf("Merge error = %v, want pre-publication refusal", err)
	}
	for _, copy := range []struct{ root, dirty string }{{f.work, primaryDirty}, {linked, linkedDirty}} {
		got, readErr := os.ReadFile(filepath.Join(copy.root, carryTicket))
		if readErr != nil || !bytes.Equal(got, []byte(copy.dirty)) {
			t.Errorf("%s ticket = %q, %v; want original bytes", copy.root, got, readErr)
		}
		if gotHead := f.git(copy.root, "rev-parse", "HEAD"); gotHead != head {
			t.Errorf("%s HEAD = %s; want %s", copy.root, gotHead, head)
		}
		index, indexErr := exec.Command("git", "-C", copy.root, "show", ":"+carryTicket).Output()
		if indexErr != nil || !bytes.Equal(index, []byte(base)) {
			t.Errorf("%s index = %q, %v; want base bytes", copy.root, index, indexErr)
		}
	}
	if gotRemote := f.git(f.work, "rev-parse", "origin/main"); gotRemote != head {
		t.Errorf("origin/main advanced before refusal: %s -> %s", head, gotRemote)
	}
}

func TestMergeCarriesNestedTicketPath(t *testing.T) {
	base := "# PROJ-123\n\nСтатус: открыта\n\n## Журнал\n- начало\n"
	branch := strings.Replace(base, "Статус: открыта", "Статус: в работе", 1)
	path := "docs/tasks/projectA/PROJ-123.md"
	f, _ := carryFixturePath(t, path, base, branch, base+"- nested note\n")
	if err := runCarryMerge(t, f); err != nil {
		t.Fatalf("Merge: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(f.work, path))
	if err != nil || !bytes.Equal(got, []byte(branch+"- nested note\n")) {
		t.Fatalf("nested ticket = %q, %v", got, err)
	}
	index, err := exec.Command("git", "-C", f.work, "show", ":"+path).Output()
	if err != nil || !bytes.Equal(index, []byte(branch)) {
		t.Fatalf("nested index = %q, %v; want result bytes", index, err)
	}
}

func TestMergeTicketCarryUsesCheckoutBytesWithCRLFFilters(t *testing.T) {
	base := "# PROJ-123\n\nСтатус: открыта\n\n## Журнал\n- начало\n"
	branch := strings.Replace(base, "Статус: открыта", "Статус: в работе", 1)
	f := newSyncPushFixture(t, false)
	f.git(f.work, "config", "core.autocrlf", "true")
	if err := os.MkdirAll(filepath.Join(f.work, "docs", "tasks"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.work, carryTicket), []byte(base), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.work, ".gitattributes"), []byte("docs/tasks/PROJ-123.md text eol=crlf\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.git(f.work, "add", carryTicket, ".gitattributes")
	f.git(f.work, "commit", "-q", "-m", "ticket base")
	f.git(f.work, "push", "-q", "origin", "main")
	f.git(f.work, "checkout", "-q", "-b", "PROJ-123")
	if err := os.WriteFile(filepath.Join(f.work, carryTicket), []byte(branch), 0600); err != nil {
		t.Fatal(err)
	}
	f.git(f.work, "add", carryTicket)
	f.git(f.work, "commit", "-q", "-m", "ticket branch")
	f.git(f.work, "checkout", "-q", "main")
	baseCRLF := bytes.ReplaceAll([]byte(base), []byte("\n"), []byte("\r\n"))
	work := append(append([]byte(nil), baseCRLF...), []byte("- trunk note\r\n")...)
	if err := os.WriteFile(filepath.Join(f.work, carryTicket), work, 0600); err != nil {
		t.Fatal(err)
	}
	if err := runCarryMerge(t, f); err != nil {
		t.Fatalf("Merge with checkout filters: %v", err)
	}
	branchCRLF := bytes.ReplaceAll([]byte(branch), []byte("\n"), []byte("\r\n"))
	want := append(branchCRLF, []byte("- trunk note\r\n")...)
	got, err := os.ReadFile(filepath.Join(f.work, carryTicket))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("ticket bytes = %q, %v; want %q", got, err, want)
	}
	assertCarryIndex(t, f, []byte(branch), true)
}

func TestMergeTicketCarryLongPathBackupUsesNumberedNames(t *testing.T) {
	base := "# PROJ-123\n\nСтатус: открыта\n\n## Журнал\n- начало\n"
	branch := strings.Replace(base, "Статус: открыта", "Статус: в работе", 1)
	path := "docs/tasks/" + strings.Repeat("a", 90) + "/" + strings.Repeat("b", 90) + "/PROJ-123.md"
	success, _ := carryFixturePath(t, path, base, branch, base+"- W\n")
	if err := runCarryMerge(t, success); err != nil {
		t.Fatalf("long path Merge: %v", err)
	}
	carried, err := os.ReadFile(filepath.Join(success.work, path))
	if err != nil || !bytes.Equal(carried, []byte(branch+"- W\n")) {
		t.Fatalf("long path ticket = %q, %v", carried, err)
	}
	f, _ := carryFixturePath(t, path, base, branch, base+"- W\n")
	mergeCarryFailpoint = func(stage string) error {
		if stage == "base" {
			return os.ErrPermission
		}
		return nil
	}
	err = runCarryMerge(t, f)
	mergeCarryFailpoint = nil
	if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "reservation") || !strings.Contains(err.Error(), "manifest.json") || strings.Contains(err.Error(), "git merge --ff-only") {
		t.Fatalf("base failure message = %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(f.work, ".git/graft-merge-carry"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("reservation entries = %v, %v", entries, err)
	}
	backup, err := os.ReadFile(filepath.Join(f.work, ".git/graft-merge-carry", entries[0].Name(), "files", "0001"))
	if err != nil || !bytes.Equal(backup, []byte(base+"- W\n")) {
		t.Fatalf("numbered backup = %q, %v", backup, err)
	}
}

func TestMergeTicketCarryLateFailureWithoutRemoteDoesNotSayPublished(t *testing.T) {
	base := "# PROJ-123\n\nСтатус: открыта\n\n## Журнал\n- начало\n"
	branch := strings.Replace(base, "Статус: открыта", "Статус: в работе", 1)
	f, _ := carryFixture(t, branch, base+"- W\n")
	f.git(f.work, "remote", "remove", "origin")
	mergeCarryFailpoint = func(stage string) error {
		if stage == "lock-attempt" {
			return os.ErrPermission
		}
		return nil
	}
	err := runCarryMerge(t, f)
	mergeCarryFailpoint = nil
	if err == nil || !strings.Contains(err.Error(), "checked") || strings.Contains(err.Error(), "published") {
		t.Fatalf("late no-remote failure = %v", err)
	}
}

func TestMergeRecheckDirtyPathKeepsNothingPublishedSuffix(t *testing.T) {
	base := "# PROJ-123\n\nСтатус: открыта\n\n## Журнал\n- начало\n"
	branch := strings.Replace(base, "Статус: открыта", "Статус: в работе", 1)
	f, head := carryFixture(t, branch, "")
	f.git(f.work, "checkout", "-q", "PROJ-123")
	if err := os.WriteFile(filepath.Join(f.work, "base"), []byte("branch change\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.git(f.work, "add", "base")
	f.git(f.work, "commit", "-q", "--amend", "--no-edit")
	f.git(f.work, "checkout", "-q", "main")
	if err := os.WriteFile(filepath.Join(f.work, carryTicket), []byte(base+"- W\n"), 0600); err != nil {
		t.Fatal(err)
	}
	mergeCarryFailpoint = func(stage string) error {
		if stage == "after-recheck-carry" {
			return os.WriteFile(filepath.Join(f.work, "base"), []byte("late trunk edit\n"), 0600)
		}
		return nil
	}
	err := runCarryMerge(t, f)
	mergeCarryFailpoint = nil
	if err == nil || !strings.Contains(err.Error(), "merge changes dirty paths: base; nothing published") {
		t.Fatalf("recheck error = %v; want restored nothing-published suffix", err)
	}
	if got := f.git(f.work, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD changed during recheck refusal: %s -> %s", head, got)
	}
}

func TestMergeCarryCombinesOnlyFinalJournalAppend(t *testing.T) {
	base := "# PROJ-123\r\n\r\nСтатус: открыта\r\n\r\n## Журнал\r\n- начало\r\n"
	branch := base + "- ветка\r\n  продолжение\r\n"
	work := base + "- trunk\r\n  заметка\r\n"
	if _, mergeErr := mergeTicketBytes([]byte(strings.TrimSuffix(base, "\r\n")+"\r\n"), []byte(work), []byte(branch)); mergeErr != nil {
		t.Fatalf("mergeTicketBytes: %v", mergeErr)
	}
	f, _ := carryFixtureBase(t, base, branch, work)
	err := runCarryMerge(t, f)
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	expected := base + "- ветка\r\n  продолжение\r\n- trunk\r\n  заметка\r\n"
	got, readErr := os.ReadFile(filepath.Join(f.work, carryTicket))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !bytes.Equal(got, []byte(expected)) {
		t.Errorf("ticket = %q; want %q", got, expected)
	}
	assertCarryIndex(t, f, []byte(branch), true)
}

func TestMergeTicketCarryMergeFileDuplicateAndRejectsUnsafeShapes(t *testing.T) {
	base := []byte("# Ticket\n## Журнал\n- base\n")
	same := []byte("# Ticket\n## Журнал\n- base\n- same\n")
	got, err := mergeTicketBytes(base, same, same)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count(got, []byte("- same\n")) != 1 {
		t.Fatalf("identical insertion count = %d: %q", bytes.Count(got, []byte("- same\n")), got)
	}
	noFinalLF := []byte("# Ticket\r\n## Журнал\r\n- base\r\n")
	noFinalLFWork := []byte("# Ticket\r\n## Журнал\r\n- base\r\n- W")
	noFinalLFResult := []byte("# Ticket\r\n## Журнал\r\n- base\r\n- R")
	got, err = mergeTicketBytes(noFinalLF, noFinalLFWork, noFinalLFResult)
	if err != nil {
		t.Fatalf("merge append without final LF: %v", err)
	}
	if want := []byte("# Ticket\r\n## Журнал\r\n- base\r\n- R\r\n- W"); !bytes.Equal(got, want) {
		t.Fatalf("no-final-LF merge = %q; want %q", got, want)
	}
	noFinalLFCRWork := []byte("# Ticket\r\n## Журнал\r\n- base\r\n- W\r")
	noFinalLFCRResult := []byte("# Ticket\r\n## Журнал\r\n- base\r\n- R\r")
	got, err = mergeTicketBytes(noFinalLF, noFinalLFCRWork, noFinalLFCRResult)
	if err != nil {
		t.Fatalf("merge append with terminal CR: %v", err)
	}
	if want := []byte("# Ticket\r\n## Журнал\r\n- base\r\n- R\r\r\n- W\r"); !bytes.Equal(got, want) {
		t.Fatalf("terminal-CR merge = %q; want %q", got, want)
	}
	for name, sides := range map[string][3][]byte{
		"journal-not-last": {[]byte("## Журнал\n- base\n## Другой\n"), []byte("## Журнал\n- base\n## Другой\n- W\n"), []byte("## Журнал\n- base\n## Другой\n- R\n")},
	} {
		t.Run(name, func(t *testing.T) {
			if _, e := mergeTicketBytes(sides[0], sides[1], sides[2]); e == nil {
				t.Fatal("expected conservative conflict refusal")
			}
		})
	}
}

func TestMergeTicketCarryPreservesMarkerLikeJournalLines(t *testing.T) {
	base := "# PROJ-123\n\nСтатус: открыта\n\n## Журнал\n- начало\n"
	result := base + "- R\n|| base\n==\n- extra\n"
	work := base + "- W\n"
	got, err := mergeTicketBytes([]byte(base), []byte(work), []byte(result))
	if err != nil {
		t.Fatalf("mergeTicketBytes: %v", err)
	}
	want := []byte(result + "- W\n")
	if !bytes.Equal(got, want) {
		t.Fatalf("merged bytes = %q; want %q", got, want)
	}
	f, _ := carryFixture(t, result, work)
	if err := runCarryMerge(t, f); err != nil {
		t.Fatalf("Merge: %v", err)
	}
	got, err = os.ReadFile(filepath.Join(f.work, carryTicket))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("carried ticket = %q, %v; want %q", got, err, want)
	}
}

func TestMergeTicketCarryPreservesRepeatedCRBeforeLF(t *testing.T) {
	base := []byte("# PROJ-123\r\n## Журнал\r\n- начало\r\n")
	work := append(append([]byte(nil), base...), []byte("- W\r\r\n")...)
	result := append(append([]byte(nil), base...), []byte("- R\r\r\n")...)
	got, err := mergeTicketBytes(base, work, result)
	if err != nil {
		t.Fatalf("mergeTicketBytes: %v", err)
	}
	want := append(append(append([]byte(nil), base...), []byte("- R\r\r\n")...), []byte("- W\r\r\n")...)
	if !bytes.Equal(got, want) {
		t.Fatalf("merged bytes = %q; want %q", got, want)
	}
}

func TestMergeTicketCarryCombinesJournalInsertionsAfterHeaderChange(t *testing.T) {
	base := []byte("# PROJ-123\n\nСтатус: открыта\n\n## Журнал\n- начало\n")
	work := append(append([]byte(nil), base...), []byte("- W\n")...)
	result := append([]byte(nil), base...)
	result = bytes.Replace(result, []byte("Статус: открыта"), []byte("Статус: готово"), 1)
	result = append(result, []byte("- R\n")...)
	got, err := mergeTicketBytes(base, work, result)
	if err != nil {
		t.Fatalf("mergeTicketBytes: %v", err)
	}
	want := append(append([]byte(nil), result...), []byte("- W\n")...)
	if !bytes.Equal(got, want) {
		t.Fatalf("merged bytes = %q; want %q", got, want)
	}
}

func TestMergeTicketCarryFailureLeavesManifestAndRefusesCommitOrMerge(t *testing.T) {
	base := "# PROJ-123\n\nСтатус: открыта\n\n## Журнал\n- начало\n"
	branch := strings.Replace(base, "Статус: открыта", "Статус: в работе", 1)
	f, _ := carryFixture(t, branch, base+"- trunk\n")
	mergeCarryFailpoint = func(stage string) error {
		if stage == "fast-forward" {
			return os.ErrPermission
		}
		return nil
	}
	defer func() { mergeCarryFailpoint = nil }()
	if err := runCarryMerge(t, f); err == nil {
		t.Fatal("expected injected failure")
	} else if !strings.Contains(err.Error(), "local trunk is already at") || !strings.Contains(err.Error(), "ticket carry is incomplete") || !strings.Contains(err.Error(), "reservation") || !strings.Contains(err.Error(), carryTicket) || strings.Contains(err.Error(), "working copy was not moved") {
		t.Fatalf("post-fast-forward error is misleading: %v", err)
	}
	if err := runCarryMerge(t, f); err == nil || !strings.Contains(err.Error(), "pending ticket merge carry") {
		t.Fatalf("second merge error = %v", err)
	}
	app := &App{Dir: f.work, Stdout: io.Discard, Stderr: io.Discard}
	if err := app.Commit(context.Background(), CommitOptions{}); err == nil || !strings.Contains(err.Error(), "pending ticket merge carry") {
		t.Fatalf("commit error = %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(f.work, ".git", "graft-merge-carry"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("carry manifest missing: %v, %v", entries, err)
	}
}

func TestMergeCarryErrorWithoutRemotesDoesNotSayPublished(t *testing.T) {
	base := "# PROJ-123\n\nСтатус: открыта\n\n## Журнал\n- начало\n"
	branch := strings.Replace(base, "Статус: открыта", "Статус: в работе", 1)
	f, head := carryFixture(t, branch, base+"- trunk\n")
	f.git(f.work, "remote", "remove", "origin")
	mergeCarryFailpoint = func(stage string) error {
		if stage == "fast-forward" {
			return os.ErrPermission
		}
		return nil
	}
	err := runCarryMerge(t, f)
	mergeCarryFailpoint = nil
	if err == nil || !strings.Contains(err.Error(), "checked") || !strings.Contains(err.Error(), "local trunk is already at") || !strings.Contains(err.Error(), "reservation") || strings.Contains(err.Error(), "published") {
		t.Fatalf("no-remotes error = %v", err)
	}
	if got := f.git(f.work, "rev-parse", "HEAD"); got == head {
		t.Fatalf("HEAD did not advance before injected post-fast-forward failure: %s", head)
	}
}

func TestMergeTicketCarryRejectsHeaderConflictBeforePublication(t *testing.T) {
	base := "# PROJ-123\n\nСтатус: открыта\n\n## Журнал\n- начало\n"
	branch := strings.Replace(base, "Статус: открыта", "Статус: готово", 1)
	work := strings.Replace(base, "Статус: открыта", "Статус: в работе", 1) + "- trunk\n"
	f, head := carryFixture(t, branch, work)
	if err := runCarryMerge(t, f); err == nil {
		t.Fatal("expected header conflict refusal")
	}
	if got := f.git(f.work, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD changed: %s -> %s", head, got)
	}
	got, err := os.ReadFile(filepath.Join(f.work, carryTicket))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, []byte(work)) {
		t.Fatalf("working ticket changed: %q", got)
	}
	assertCarryIndex(t, f, []byte(base), true)
}

func TestMergeTicketCarryWaitsForTkFolderLockAndKeepsNewRename(t *testing.T) {
	base := "# PROJ-123\n\nСтатус: открыта\n\n## Журнал\n- начало\n"
	branch := strings.Replace(base, "Статус: открыта", "Статус: в работе", 1)
	f, _ := carryFixture(t, branch, base+"- original\n")
	tasks := filepath.Join(f.work, "docs", "tasks")
	lock, err := os.Open(tasks)
	if err != nil {
		t.Fatal(err)
	}
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{}, 1)
	acquired := make(chan struct{}, 1)
	var attempted sync.Once
	mergeCarryFailpoint = func(stage string) error {
		if stage == "lock-attempt" {
			attempted.Do(func() { entered <- struct{}{} })
		}
		return nil
	}
	mergeCarryLockAcquired = func(string) { acquired <- struct{}{} }
	defer func() {
		mergeCarryFailpoint = nil
		mergeCarryLockAcquired = nil
	}()
	done := make(chan error, 1)
	go func() { done <- runCarryMerge(t, f) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("merge did not reach ticket lock")
	}
	select {
	case <-acquired:
		t.Fatal("merge acquired ticket lock while writer held it")
	case err := <-done:
		t.Fatalf("merge finished while writer held ticket lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	path := filepath.Join(f.work, carryTicket)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tmp := path + ".tk-test"
	if err = os.WriteFile(tmp, append(body, []byte("- concurrent tk note\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	_ = lock.Close()
	select {
	case <-acquired:
	case <-time.After(10 * time.Second):
		t.Fatal("merge did not acquire ticket lock after writer released it")
	}
	if err = <-done; err != nil {
		t.Fatalf("Merge: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := branch + "- original\n- concurrent tk note\n"
	if !bytes.Equal(got, []byte(want)) {
		t.Fatalf("ticket = %q; want %q", got, want)
	}
}

func TestMergeTicketCarryCASPreservesMismatchedDirectWriteAndBackup(t *testing.T) {
	base := "# PROJ-123\n\nСтатус: открыта\n\n## Журнал\n- начало\n"
	branch := strings.Replace(base, "Статус: открыта", "Статус: в работе", 1)
	f, _ := carryFixture(t, branch, base+"- trunk\n")
	path := filepath.Join(f.work, carryTicket)
	injected := false
	mergeCarryFailpoint = func(stage string) error {
		if stage == "before-cas-rename" && !injected {
			injected = true
			b, e := os.ReadFile(path)
			if e != nil {
				return e
			}
			return os.WriteFile(path, append(b, []byte("- direct write\n")...), 0o600)
		}
		return nil
	}
	err := runCarryMerge(t, f)
	mergeCarryFailpoint = nil
	if err == nil || !strings.Contains(err.Error(), "ticket carry is incomplete") || !strings.Contains(err.Error(), "reservation") {
		t.Fatalf("Merge error = %v", err)
	}
	got, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	if !bytes.Contains(got, []byte("- direct write\n")) {
		t.Fatalf("direct write lost: %q", got)
	}
	if gotHead := f.git(f.work, "rev-parse", "HEAD"); gotHead == f.git(f.work, "rev-parse", "origin/main") {
		t.Fatal("expected published result to differ from local HEAD after interrupted carry")
	}
	assertCarryIndex(t, f, []byte(base), true)
	repo, e := gitx.Open(f.work)
	if e != nil {
		t.Fatal(e)
	}
	backup := refusePendingMergeCarry(repo)
	if backup == nil || !strings.Contains(backup.Error(), "pending ticket merge carry") {
		t.Fatalf("pending backup guard = %v", backup)
	}
}

func TestMergeTicketCarryRefusesOtherDirtyAndStagedOrUntrackedTicketPaths(t *testing.T) {
	base := "# PROJ-123\n\nСтатус: открыта\n\n## Журнал\n- начало\n"
	branch := strings.Replace(base, "Статус: открыта", "Статус: в работе", 1)
	for _, tc := range []struct {
		name string
		prep func(*testing.T, *syncPushFixture)
		path string
		data []byte
	}{
		{name: "other-dirty", path: "README.md", data: []byte("uncommitted unrelated\n"), prep: func(t *testing.T, f *syncPushFixture) {
			baseTicket := "# PROJ-123\n\nСтатус: открыта\n\n## Журнал\n- начало\n"
			if err := os.WriteFile(filepath.Join(f.work, carryTicket), []byte(baseTicket), 0600); err != nil {
				t.Fatal(err)
			}
			f.git(f.work, "checkout", "-q", "PROJ-123")
			if err := os.WriteFile(filepath.Join(f.work, "README.md"), []byte("branch README\n"), 0600); err != nil {
				t.Fatal(err)
			}
			f.git(f.work, "add", "README.md")
			f.git(f.work, "commit", "-q", "--amend", "--no-edit")
			f.git(f.work, "checkout", "-q", "main")
			if err := os.WriteFile(filepath.Join(f.work, carryTicket), []byte(baseTicket+"- W\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(f.work, "README.md"), []byte("uncommitted unrelated\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "staged-ticket", path: carryTicket, data: []byte("# PROJ-123\n\nСтатус: staged\n\n## Журнал\n- начало\n"), prep: func(t *testing.T, f *syncPushFixture) {
			if err := os.WriteFile(filepath.Join(f.work, carryTicket), []byte("# PROJ-123\n\nСтатус: staged\n\n## Журнал\n- начало\n"), 0600); err != nil {
				t.Fatal(err)
			}
			f.git(f.work, "add", carryTicket)
		}},
		{name: "untracked-ticket", path: "docs/tasks/PROJ-123-extra.md", data: []byte("untracked\n"), prep: func(t *testing.T, f *syncPushFixture) {
			p := filepath.Join(f.work, "docs/tasks/PROJ-123-extra.md")
			baseTicket := "# PROJ-123\n\nСтатус: открыта\n\n## Журнал\n- начало\n"
			if err := os.WriteFile(filepath.Join(f.work, carryTicket), []byte(baseTicket), 0600); err != nil {
				t.Fatal(err)
			}
			f.git(f.work, "checkout", "-q", "PROJ-123")
			if err := os.WriteFile(p, []byte("branch file\n"), 0600); err != nil {
				t.Fatal(err)
			}
			f.git(f.work, "add", "docs/tasks/PROJ-123-extra.md")
			f.git(f.work, "commit", "-q", "--amend", "--no-edit")
			f.git(f.work, "checkout", "-q", "main")
			if err := os.WriteFile(filepath.Join(f.work, carryTicket), []byte(baseTicket+"- W\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("untracked\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, head := carryFixture(t, branch, base+"- W\n")
			tc.prep(t, f)
			before := f.git(f.work, "status", "--porcelain")
			if err := runCarryMerge(t, f); err == nil {
				t.Fatal("expected refusal")
			}
			if got := f.git(f.work, "rev-parse", "HEAD"); got != head {
				t.Fatalf("HEAD changed: %s -> %s", head, got)
			}
			if got := f.git(f.work, "status", "--porcelain"); got != before {
				t.Fatalf("status changed: %q -> %q", before, got)
			}
			if tc.path == carryTicket {
				cmd := exec.Command("git", "show", ":"+carryTicket)
				cmd.Dir = f.work
				index, e := cmd.Output()
				if e != nil {
					t.Fatal(e)
				}
				if !bytes.Equal(index, tc.data) {
					t.Fatalf("index = %q; want %q", index, tc.data)
				}
			}
		})
	}
}

func TestMergeTicketCarryRefusesDeleteOrArchiveAndConcurrentArchive(t *testing.T) {
	base := "# PROJ-123\n\nСтатус: открыта\n\n## Журнал\n- начало\n"
	branch := strings.Replace(base, "Статус: открыта", "Статус: в работе", 1)
	for _, move := range []string{"delete", "archive"} {
		t.Run(move, func(t *testing.T) {
			dirty := base + "- W\n"
			f, head := carryFixture(t, branch, dirty)
			if err := os.WriteFile(filepath.Join(f.work, carryTicket), []byte(base), 0600); err != nil {
				t.Fatal(err)
			}
			f.git(f.work, "checkout", "-q", "PROJ-123")
			if move == "delete" {
				f.git(f.work, "rm", carryTicket)
			} else {
				if err := os.MkdirAll(filepath.Join(f.work, "docs/tasks-archive"), 0700); err != nil {
					t.Fatal(err)
				}
				f.git(f.work, "mv", carryTicket, "docs/tasks-archive/PROJ-123.md")
			}
			f.git(f.work, "commit", "-q", "--amend", "--no-edit")
			f.git(f.work, "checkout", "-q", "main")
			if err := os.WriteFile(filepath.Join(f.work, carryTicket), []byte(dirty), 0600); err != nil {
				t.Fatal(err)
			}
			if err := runCarryMerge(t, f); err == nil {
				t.Fatal("expected pre-publication refusal")
			}
			if got := f.git(f.work, "rev-parse", "HEAD"); got != head {
				t.Fatalf("HEAD changed: %s -> %s", head, got)
			}
			if got, err := os.ReadFile(filepath.Join(f.work, carryTicket)); err != nil || !bytes.Equal(got, []byte(dirty)) {
				t.Fatalf("working ticket = %q, %v", got, err)
			}
			assertCarryIndex(t, f, []byte(base), true)
		})
	}
	t.Run("concurrent-archive", func(t *testing.T) {
		f, _ := carryFixture(t, branch, base+"- W\n")
		lock, err := os.Open(filepath.Join(f.work, "docs/tasks"))
		if err != nil {
			t.Fatal(err)
		}
		if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		entered, resume := make(chan struct{}), make(chan struct{})
		mergeCarryFailpoint = func(stage string) error {
			if stage == "before-lock" {
				close(entered)
				<-resume
			}
			return nil
		}
		done := make(chan error, 1)
		go func() { done <- runCarryMerge(t, f) }()
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("merge did not reach lock")
		}
		if err := os.MkdirAll(filepath.Join(f.work, "docs/tasks-archive"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(f.work, carryTicket), filepath.Join(f.work, "docs/tasks-archive/PROJ-123.md")); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
			t.Fatal(err)
		}
		_ = lock.Close()
		close(resume)
		mergeCarryFailpoint = nil
		if err := <-done; err == nil || !strings.Contains(err.Error(), "published") || !strings.Contains(err.Error(), "ticket carry is incomplete") {
			t.Fatalf("Merge error = %v", err)
		}
		archived, err := os.ReadFile(filepath.Join(f.work, "docs/tasks-archive/PROJ-123.md"))
		if err != nil || !bytes.Equal(archived, []byte(base+"- W\n")) {
			t.Fatalf("archived bytes = %q, %v", archived, err)
		}
	})
}

func TestMergeTicketCarryFailuresKeepEveryWorkVersionRecoverable(t *testing.T) {
	baseA := "# PROJ-123\n\nСтатус: открыта\n\n## Журнал\n- начало A\n"
	baseB := "# PROJ-456\n\nСтатус: открыта\n\n## Журнал\n- начало B\n"
	workA, workB := baseA+"- work A\n", baseB+"- work B\n"
	branchA := strings.Replace(baseA, "Статус: открыта", "Статус: в работе", 1)
	branchB := strings.Replace(baseB, "Статус: открыта", "Статус: готово", 1)
	for _, stage := range []string{"manifest", "base", "fast-forward", "first-file"} {
		t.Run(stage, func(t *testing.T) {
			f := newSyncPushFixture(t, false)
			for path, content := range map[string]string{"docs/tasks/PROJ-123.md": baseA, "docs/tasks/PROJ-456.md": baseB} {
				full := filepath.Join(f.work, path)
				if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
				f.git(f.work, "add", path)
			}
			f.git(f.work, "commit", "-q", "-m", "two ticket bases")
			baseHead := f.git(f.work, "rev-parse", "HEAD")
			f.git(f.work, "push", "-q", "origin", "main")
			f.git(f.work, "checkout", "-q", "-b", "PROJ-123")
			for path, content := range map[string]string{"docs/tasks/PROJ-123.md": branchA, "docs/tasks/PROJ-456.md": branchB} {
				if err := os.WriteFile(filepath.Join(f.work, path), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
				f.git(f.work, "add", path)
			}
			f.git(f.work, "commit", "-q", "-m", "change both tickets")
			resultHead := f.git(f.work, "rev-parse", "HEAD")
			f.git(f.work, "checkout", "-q", "main")
			for path, content := range map[string]string{"docs/tasks/PROJ-123.md": workA, "docs/tasks/PROJ-456.md": workB} {
				if err := os.WriteFile(filepath.Join(f.work, path), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			mergeCarryFailpoint = func(at string) error {
				if at == stage {
					return os.ErrPermission
				}
				return nil
			}
			err := runCarryMerge(t, f)
			mergeCarryFailpoint = nil
			if err == nil {
				t.Fatal("expected injected failure")
			}
			if stage == "base" || stage == "fast-forward" {
				for _, want := range []string{"manifest.json", "docs/tasks/PROJ-123.md", "docs/tasks/PROJ-456.md"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("%s failure message omits %q: %v", stage, want, err)
					}
				}
				if strings.Contains(err.Error(), "git merge --ff-only") {
					t.Errorf("%s failure recommends losing working edits: %v", stage, err)
				}
			}
			wantHead := baseHead
			if stage == "fast-forward" || stage == "first-file" {
				wantHead = resultHead
			}
			if got := f.git(f.work, "rev-parse", "HEAD"); got != wantHead {
				t.Fatalf("HEAD = %s; want %s", got, wantHead)
			}
			entries, e := os.ReadDir(filepath.Join(f.work, ".git/graft-merge-carry"))
			if e != nil || len(entries) != 1 {
				t.Fatalf("manifest dirs = %v, %v", entries, e)
			}
			manifest, e := readCarryManifest(filepath.Join(f.work, ".git/graft-merge-carry", entries[0].Name()))
			if e != nil || len(manifest.Files) != 2 {
				t.Fatalf("manifest = %+v, %v", manifest, e)
			}
			for path, work := range map[string][]byte{"docs/tasks/PROJ-123.md": []byte(workA), "docs/tasks/PROJ-456.md": []byte(workB)} {
				backed := false
				for i, mf := range manifest.Files {
					if mf.Path == path {
						data, e := os.ReadFile(filepath.Join(f.work, ".git/graft-merge-carry", entries[0].Name(), "files", fmt.Sprintf("%04d", i+1)))
						if e != nil || !bytes.Equal(data, work) {
							t.Fatalf("backup for %s = %q, %v", path, data, e)
						}
						backed = true
					}
				}
				if !backed {
					t.Fatalf("manifest omitted %s", path)
				}
				body, e := os.ReadFile(filepath.Join(f.work, path))
				if e != nil {
					t.Fatal(e)
				}
				if !bytes.Equal(body, work) && !bytes.Equal(body, []byte(baseA)) && !bytes.Equal(body, []byte(baseB)) && !bytes.Equal(body, []byte(branchA)) && !bytes.Equal(body, []byte(branchB)) && !bytes.Contains(body, []byte("- work ")) {
					t.Fatalf("unrecoverable bytes at %s: %q", path, body)
				}
				cmd := exec.Command("git", "show", ":"+path)
				cmd.Dir = f.work
				index, e := cmd.Output()
				if e != nil {
					t.Fatal(e)
				}
				wantIndex := []byte(baseA)
				if path == "docs/tasks/PROJ-456.md" {
					wantIndex = []byte(baseB)
				}
				if stage == "fast-forward" || stage == "first-file" {
					if path == "docs/tasks/PROJ-123.md" {
						wantIndex = []byte(branchA)
					} else {
						wantIndex = []byte(branchB)
					}
				}
				if !bytes.Equal(index, wantIndex) {
					t.Fatalf("index for %s = %q; want %q", path, index, wantIndex)
				}
			}
		})
	}
}

func TestMergeTicketCarryWriteFailureMessageTracksRemoteStage(t *testing.T) {
	base := "# PROJ-123\n\nСтатус: открыта\n\n## Журнал\n- начало\n"
	branch := strings.Replace(base, "Статус: открыта", "Статус: в работе", 1)
	for _, remotes := range []bool{true, false} {
		t.Run(fmt.Sprintf("remotes-%t", remotes), func(t *testing.T) {
			f, _ := carryFixture(t, branch, base+"- W\n")
			if !remotes {
				f.git(f.work, "remote", "remove", "origin")
			}
			mergeCarryFailpoint = func(stage string) error {
				if stage == "write-file" {
					return os.ErrPermission
				}
				return nil
			}
			err := runCarryMerge(t, f)
			mergeCarryFailpoint = nil
			if err == nil {
				t.Fatal("expected injected file write failure")
			}
			if remotes && !strings.Contains(err.Error(), "published") {
				t.Fatalf("remote error lacks published stage: %v", err)
			}
			if !remotes && (strings.Contains(err.Error(), "published") || !strings.Contains(err.Error(), "checked")) {
				t.Fatalf("no-remote error has wrong stage: %v", err)
			}
			if !strings.Contains(err.Error(), "ticket carry is incomplete") || !strings.Contains(err.Error(), "reservation") {
				t.Fatalf("write failure lacks recovery details: %v", err)
			}
		})
	}
}

func TestMergeAndCommitRecheckCarryManifestAfterRepositoryLock(t *testing.T) {
	base := "# PROJ-123\n\nСтатус: открыта\n\n## Журнал\n- начало\n"
	branch := strings.Replace(base, "Статус: открыта", "Статус: в работе", 1)
	for _, action := range []string{"merge", "commit"} {
		t.Run(action, func(t *testing.T) {
			f, _ := carryFixture(t, branch, base+"- W\n")
			atManifest, continueFirst := make(chan struct{}), make(chan struct{})
			secondPassedInitialCheck := make(chan struct{})
			var before sync.Once
			var lockChecks atomic.Int32
			mergeCarryFailpoint = func(stage string) error {
				if stage == "repo-lock-pending-check" && lockChecks.Add(1) == 2 {
					close(secondPassedInitialCheck)
				}
				if stage == "before-manifest" {
					before.Do(func() {
						close(atManifest)
						<-continueFirst
					})
				}
				if stage == "manifest" {
					return os.ErrPermission
				}
				return nil
			}
			firstDone := make(chan error, 1)
			go func() { firstDone <- runCarryMerge(t, f) }()
			select {
			case <-atManifest:
			case <-time.After(10 * time.Second):
				t.Fatal("first merge did not reach manifest creation")
			}
			secondStarted, secondDone := make(chan struct{}), make(chan error, 1)
			go func() {
				close(secondStarted)
				if action == "merge" {
					secondDone <- runCarryMerge(t, f)
					return
				}
				app := &App{Dir: f.work, Stdout: io.Discard, Stderr: io.Discard}
				secondDone <- app.Commit(context.Background(), CommitOptions{Message: message.Source{Parts: []string{"fix: PROJ-123 carry guard"}}})
			}()
			<-secondStarted
			select {
			case <-secondPassedInitialCheck:
			case <-time.After(10 * time.Second):
				t.Fatalf("second %s did not finish its pre-lock manifest check", action)
			}
			repo, err := gitx.Open(f.work)
			if err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(10 * time.Second)
			for {
				queued, err := filepath.Glob(repoLock(repo) + ".queue.*.lticket")
				if err != nil {
					t.Fatal(err)
				}
				if len(queued) > 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("second %s did not queue for repository lock", action)
				}
				time.Sleep(10 * time.Millisecond)
			}
			close(continueFirst)
			if err := <-firstDone; err == nil {
				t.Fatal("first merge should stop after creating its manifest")
			}
			select {
			case err := <-secondDone:
				if err == nil || !strings.Contains(err.Error(), "pending ticket merge carry") {
					t.Fatalf("second %s error = %v; want pending manifest refusal", action, err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("second %s did not finish after repository lock release", action)
			}
			got, err := os.ReadFile(filepath.Join(f.work, carryTicket))
			if err != nil || !bytes.Equal(got, []byte(base+"- W\n")) {
				t.Fatalf("working ticket = %q, %v; want preserved W", got, err)
			}
		})
	}
}
