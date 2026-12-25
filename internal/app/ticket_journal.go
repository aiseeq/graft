package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aiseeq/graft/v2/internal/execx"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

const ticketJournalTimeout = 3 * time.Second

type journalTicket struct {
	Slug     string `json:"slug"`
	Status   string `json:"status"`
	Assignee any    `json:"assignee"`
	Path     string `json:"path"`
}

type ticketJournalTarget struct {
	id, tkID, path string
	root           string
	tk             string
	env            []string
	inTree         bool
}

// ticketJournals are the tickets of a project and the tk that writes to them.
type ticketJournals struct {
	repo     *gitx.Repo
	root, tk string
	env      []string
	tickets  []journalTicket
}

// ticketJournal notes a commit in the ticket its message or branch names.
func (a *App) ticketJournal(ctx context.Context, repo *gitx.Repo, msg, kind string) {
	ctx, cancel := context.WithTimeout(ctx, ticketJournalTimeout)
	defer cancel()
	target, skipped, err := a.findTicketJournalTarget(ctx, repo, msg)
	if err != nil {
		a.warn("ticket journal was not written: finding main checkout: %v", err)
		return
	}
	if skipped {
		a.ticketJournalSkipped()
		return
	}
	if target == nil {
		return
	}
	if target.inTree {
		if filepath.Clean(repo.Root) != filepath.Clean(target.root) {
			a.ticketNotNoted([]string{target.id}, kind)
		}
		return
	}
	if err := target.note(ctx, kind); err != nil {
		a.warn("ticket journal was not written: %v", err)
	}
}

func (a *App) ticketJournalSkipped() {
	fmt.Fprintln(a.Stderr, "graft: ticket journal skipped: separate git dir")
}

// ticketNotNoted names the tickets a note would leave as uncommitted changes.
func (a *App) ticketNotNoted(ids []string, kind string) {
	fmt.Fprintf(a.Stderr, "graft: ticket %s: not noted (docs/tasks is tracked): %s\n", strings.Join(ids, ", "), kind)
}

// note adds a journal line to a ticket outside the repository's tree.
func (t *ticketJournalTarget) note(ctx context.Context, kind string) error {
	note := fmt.Sprintf("%s graft %s", time.Now().Format("15:04 MST"), kind)
	if _, _, err := runTicketCommand(ctx, t.root, t.env, t.tk, "note", t.tkID, note, "--by", "graft"); err != nil {
		return fmt.Errorf("tk note: %w", err)
	}
	return nil
}

// commitTicketNote writes the commit's note into the tracked ticket as base,
// the snapshot of the live index, holds it: tk notes a copy in a scratch
// root, and the result is one of the commit's own paths. The ticket in the
// work tree and the index is not written here.
func (a *App) commitTicketNote(ctx context.Context, repo *gitx.Repo, plan commitPlan, base string) (*ownPath, error) {
	if plan.release {
		return nil, nil
	}
	root, skipped, err := ticketJournalRoot(repo)
	if err != nil || skipped {
		return nil, err
	}
	if filepath.Clean(repo.Root) != filepath.Clean(root) {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, ticketJournalTimeout)
	defer cancel()
	target, _, err := a.findTicketJournalTarget(ctx, repo, plan.message)
	if err != nil || target == nil || !target.inTree || target.id == "" {
		return nil, err
	}
	rel, err := filepath.Rel(repo.Root, target.path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("ticket %s is outside the work tree", target.path)
	}
	rel = filepath.ToSlash(rel)
	mode, blob, content, err := baseFile(repo, base, rel)
	if err != nil {
		return nil, err
	}
	first, _, _ := strings.Cut(plan.message, "\n")
	line := fmt.Sprintf("graft commit on %s: %s", plan.branch, strings.TrimSpace(first))
	if plan.head.sha != "" {
		line = fmt.Sprintf("graft commit after %s on %s: %s", gitx.Short(plan.head.sha), plan.branch, strings.TrimSpace(first))
	}
	noted, err := target.noteCopy(ctx, content, line)
	if err != nil {
		return nil, err
	}
	if bytes.Equal(noted, content) {
		return nil, nil
	}
	next, err := writeBlob(repo, noted)
	if err != nil {
		return nil, err
	}
	return &ownPath{path: rel, mode: mode, base: blob, next: next}, nil
}

// noteCopy is the ticket's content with the note tk adds to a copy of it in a
// scratch root.
func (t *ticketJournalTarget) noteCopy(ctx context.Context, content []byte, line string) ([]byte, error) {
	scratch, err := os.MkdirTemp("", "graft-ticket-")
	if err != nil {
		return nil, fmt.Errorf("a directory for the ticket note: %w", err)
	}
	defer os.RemoveAll(scratch)
	copyPath := filepath.Join(scratch, "docs", "tasks", filepath.Base(t.path))
	if err := os.MkdirAll(filepath.Dir(copyPath), 0o700); err != nil {
		return nil, fmt.Errorf("a directory for the ticket note: %w", err)
	}
	if err := os.WriteFile(copyPath, content, 0o600); err != nil {
		return nil, fmt.Errorf("copying the ticket for its note: %w", err)
	}
	if _, _, err := runTicketCommand(ctx, scratch, t.env, t.tk, "note", t.tkID, line, "--by", "graft"); err != nil {
		return nil, fmt.Errorf("tk note: %w", err)
	}
	noted, err := os.ReadFile(copyPath)
	if err != nil {
		return nil, fmt.Errorf("reading the noted ticket: %w", err)
	}
	return noted, nil
}

func (a *App) findTicketJournalTarget(ctx context.Context, repo *gitx.Repo, msg string) (*ticketJournalTarget, bool, error) {
	journals, skipped, err := loadTicketJournals(ctx, repo)
	if err != nil || journals == nil {
		return nil, skipped, err
	}
	branch, err := repo.Branch()
	if err != nil {
		return nil, false, fmt.Errorf("reading branch: %w", err)
	}
	selected := chooseJournalTicketNamed(journals.tickets, msg, branch, journals.root)
	if selected == nil {
		return nil, false, nil
	}
	target, err := journals.resolve(selected.ticket, selected.tkID)
	return target, false, err
}

// loadTicketJournals lists the tickets of the main checkout, with args for
// tk ls. It is nil without docs/tasks, without tk, or with a separate git
// directory, which skipped tells.
func loadTicketJournals(ctx context.Context, repo *gitx.Repo, args ...string) (journals *ticketJournals, skipped bool, err error) {
	root, skipped, err := ticketJournalRoot(repo)
	if err != nil || skipped {
		return nil, skipped, err
	}
	tasks := filepath.Join(root, "docs", "tasks")
	st, err := os.Stat(tasks)
	if os.IsNotExist(err) || err == nil && !st.IsDir() {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("checking docs/tasks: %w", err)
	}
	tk, err := journalTKPath()
	if err != nil || tk == "" {
		return nil, false, err
	}
	env, err := journalEnv()
	if err != nil {
		return nil, false, err
	}
	out, said, err := runTicketCommand(ctx, root, env, tk, append([]string{"ls", "--json", "--root", root}, args...)...)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, fmt.Errorf("tk ls timed out")
		}
		return nil, false, fmt.Errorf("tk ls: %w", err)
	}
	tickets, err := parseJournalTickets(out)
	if err != nil {
		err = fmt.Errorf("tk ls returned invalid JSON: %w", err)
		if said != "" {
			err = fmt.Errorf("%w: %s", err, said)
		}
		return nil, false, err
	}
	return &ticketJournals{repo: repo, root: root, tk: tk, env: env, tickets: tickets}, false, nil
}

type journalTicketSelection struct {
	slug, tkID string
	ticket     journalTicket
}

func (j *ticketJournals) resolve(ticket journalTicket, tkID string) (*ticketJournalTarget, error) {
	path := j.path(ticket)
	resolved, err := resolveTicketPath(path)
	if err != nil {
		return nil, err
	}
	resolvedRoot, err := filepath.EvalSymlinks(j.root)
	if err != nil {
		return nil, fmt.Errorf("resolving repository root: %w", err)
	}
	within := resolved == resolvedRoot || strings.HasPrefix(resolved, resolvedRoot+string(filepath.Separator))
	ignored, err := journalPathIgnored(j.repo, j.root, path, within)
	if err != nil {
		return nil, err
	}
	return &ticketJournalTarget{id: ticket.Slug, tkID: tkID, path: path, root: j.root, tk: j.tk, env: j.env, inTree: within && !ignored}, nil
}

func (j *ticketJournals) path(ticket journalTicket) string {
	if filepath.IsAbs(ticket.Path) {
		return ticket.Path
	}
	return filepath.Join(j.root, ticket.Path)
}

func resolveTicketPath(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if errors.Is(err, os.ErrNotExist) {
		parent, parentErr := filepath.EvalSymlinks(filepath.Dir(path))
		if parentErr == nil {
			return filepath.Join(parent, filepath.Base(path)), nil
		}
	}
	if err != nil {
		return "", fmt.Errorf("resolving ticket path: %w", err)
	}
	return resolved, nil
}

func journalPathIgnored(repo *gitx.Repo, root, path string, within bool) (bool, error) {
	if !within {
		return false, nil
	}
	_, err := repo.Git("-C", root, "check-ignore", "--quiet", "--", path)
	if err == nil {
		return true, nil
	}
	if gitx.ExitCode(err) == 1 {
		return false, nil
	}
	return false, fmt.Errorf("checking whether ticket is ignored: %w", err)
}

func chooseJournalTicketNamed(tickets []journalTicket, msg, branch, root string) *journalTicketSelection {
	text := msg + "\n" + branch
	for _, ticket := range tickets {
		if !ticketInRootTasks(ticket.Path, root) {
			continue
		}
		if id := ticketNamedIn(ticket, text); id != "" {
			return &journalTicketSelection{slug: ticket.Slug, tkID: id, ticket: ticket}
		}
	}
	return nil
}

// ticketNamedIn is ticketNameIn for an open ticket, "" for a closed one.
func ticketNamedIn(ticket journalTicket, text string) string {
	if ticketClosed(ticket.Status) {
		return ""
	}
	return ticketNameIn(ticket, text)
}

// ticketNameIn is the name, slug or file name, by which text names a ticket,
// "" when it does not. A slug of one word is an ordinary word, not a name.
func ticketNameIn(ticket journalTicket, text string) string {
	if strings.Contains(ticket.Slug, "-") && containsWholeSlug(text, ticket.Slug) {
		return ticket.Slug
	}
	if name := filepath.Base(ticket.Path); ticket.Slug != "" && containsWholeSlug(text, name) {
		return name
	}
	return ""
}

func ticketJournalRoot(repo *gitx.Repo) (string, bool, error) {
	root := repo.Root
	if filepath.Clean(repo.GitDir) == filepath.Clean(repo.CommonDir) {
		if filepath.Clean(repo.CommonDir) != filepath.Clean(filepath.Join(root, ".git")) {
			return "", true, nil
		}
		return root, false, nil
	}
	var err error
	root, err = repo.MainWorktree()
	if err != nil {
		return "", false, fmt.Errorf("finding main checkout: %w", err)
	}
	separateCheckout, err := hasSeparateGitDirCheckout(repo.CommonDir)
	if err != nil {
		return "", false, fmt.Errorf("checking separate git dir checkout: %w", err)
	}
	if separateCheckout {
		return "", true, nil
	}
	configPath := filepath.Join(root, ".graft.yaml")
	configInfo, err := os.Stat(configPath)
	if errors.Is(err, os.ErrNotExist) || err == nil && !configInfo.Mode().IsRegular() {
		return "", true, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("checking main checkout config %s: %w", configPath, err)
	}
	if filepath.Clean(repo.CommonDir) != filepath.Clean(filepath.Join(root, ".git")) {
		return "", true, nil
	}
	return root, false, nil
}

func hasSeparateGitDirCheckout(commonDir string) (bool, error) {
	metadataParent := filepath.Dir(commonDir)
	searchDir := filepath.Dir(metadataParent)
	entries, err := os.ReadDir(searchDir)
	if err != nil {
		return false, fmt.Errorf("reading %s: %w", searchDir, err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		candidate := filepath.Join(searchDir, entry.Name())
		gitPath := filepath.Join(candidate, ".git")
		gitInfo, err := os.Lstat(gitPath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("checking %s: %w", gitPath, err)
		}
		if !gitInfo.Mode().IsRegular() {
			continue
		}
		gitFile, err := os.ReadFile(gitPath)
		if err != nil {
			return false, fmt.Errorf("reading %s: %w", gitPath, err)
		}
		line := strings.TrimSpace(string(gitFile))
		target, ok := strings.CutPrefix(line, "gitdir:")
		if !ok {
			continue
		}
		target = strings.TrimSpace(target)
		if !filepath.IsAbs(target) {
			target = filepath.Join(candidate, target)
		}
		if filepath.Clean(target) == filepath.Clean(commonDir) {
			return true, nil
		}
	}
	return false, nil
}

// runTicketCommand returns the stdout of tk and what tk said on stderr, which
// is in the error too when it fails.
func runTicketCommand(ctx context.Context, dir string, env []string, tk string, args ...string) (out []byte, said string, err error) {
	cmd, err := execx.CommandContext(ctx, 0, tk, args...)
	if err != nil {
		return nil, "", fmt.Errorf("preparing tk command: %w", err)
	}
	cmd.Dir, cmd.Env, cmd.WaitDelay = dir, env, time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	said = strings.TrimSpace(stderr.String())
	if err != nil && said != "" {
		err = fmt.Errorf("%w: %s", err, said)
	}
	return stdout.Bytes(), said, err
}

func ticketInRootTasks(ticketPath, root string) bool {
	if ticketPath == "" {
		return false
	}
	if !filepath.IsAbs(ticketPath) {
		ticketPath = filepath.Join(root, ticketPath)
	}
	want := filepath.Clean(filepath.Join(root, "docs", "tasks"))
	return filepath.Clean(filepath.Dir(ticketPath)) == want
}

func containsWholeSlug(text, slug string) bool {
	for offset := 0; offset < len(text); {
		rel := strings.Index(text[offset:], slug)
		if rel < 0 {
			return false
		}
		start, end := offset+rel, offset+rel+len(slug)
		leftOK := start == 0 || !slugWordRune(runeBefore(text, start))
		rightOK := end == len(text) || !slugWordRune(runeAt(text, end))
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
	return false
}

func runeBefore(text string, byteOffset int) rune {
	r, _ := utf8.DecodeLastRuneInString(text[:byteOffset])
	return r
}

func runeAt(text string, byteOffset int) rune {
	r, _ := utf8.DecodeRuneInString(text[byteOffset:])
	return r
}

func slugWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r) || r == '-' || r == '_'
}

func journalTKPath() (string, error) {
	tk, err := exec.LookPath("tk")
	if errors.Is(err, exec.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("finding tk: %w", err)
	}
	return tk, nil
}

func journalEnv() ([]string, error) {
	drop, err := gitx.LocalEnvVars()
	if err != nil {
		return nil, err
	}
	return gitx.Without(os.Environ(), drop), nil
}

func parseJournalTickets(data []byte) ([]journalTicket, error) {
	var shape any
	if err := json.Unmarshal(data, &shape); err != nil {
		return nil, fmt.Errorf("decoding ticket JSON shape: %w", err)
	}
	switch shape.(type) {
	case []any:
		var tickets []journalTicket
		if err := json.Unmarshal(data, &tickets); err != nil {
			return nil, fmt.Errorf("decoding ticket list: %w", err)
		}
		return tickets, nil
	case map[string]any:
		var envelope struct {
			Tickets []journalTicket `json:"tickets"`
		}
		if err := json.Unmarshal(data, &envelope); err != nil {
			return nil, fmt.Errorf("decoding ticket envelope: %w", err)
		}
		return envelope.Tickets, nil
	default:
		return nil, fmt.Errorf("expected array or tickets object")
	}
}

func ticketClosed(status string) bool {
	s := strings.ToLower(strings.TrimSpace(status))
	return s == "готово" || s == "закрыт" || s == "закрыта" || s == "закрыто" || s == "closed" || s == "done" || s == "отклонён" || s == "отклонена" || s == "отклонено" || s == "rejected"
}
