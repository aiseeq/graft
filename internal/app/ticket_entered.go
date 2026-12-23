package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/tasks"
)

// ticketEntry is a merge, an install or a deploy to note in the tickets
// whose commits it brought in.
type ticketEntry struct {
	// line is the note; place, for an install or a deploy, is where the
	// commits got to, as ticketPlace gives it.
	line, place string
	// head without what is reachable from prevs is what came in. With no
	// prev the repository knows, it is all of head.
	head  string
	prevs []string
	// names is text, besides the commits' messages, that names tickets.
	names string
	// alone looks at head and at no other commit.
	alone bool
	// failure is noted in the tickets of head though it was there before.
	failure bool
	// withheld are commits of head that a release holds back, released
	// those held back earlier that it lets out.
	withheld, released []string
}

// graftNoteRE is a journal line tk wrote for graft: its text without the time.
var graftNoteRE = regexp.MustCompile(`(?m)^- \d{4}-\d{2}-\d{2} \d{2}:\d{2} note — graft: \S+ \S+ graft (.+)$`)

// commitNoteRE is a note of a commit of the ticket or of the trunk commit
// its branch was merged as.
var commitNoteRE = regexp.MustCompile(`^(commit|merge) ([0-9a-f]{12,40}) (?:on|of) `)

// placeNoteRE is a note of an install or of a deploy that went live.
var placeNoteRE = regexp.MustCompile(`^(?:(install) \S+ to (.+?)|(deploy) (\S+) \S+): (?:ok|live)\b.*?(?:\(commit ([0-9a-f]{12,40})\))?(?: \[.*\])?$`)

var commitHashRE = regexp.MustCompile(`^[0-9a-fA-F]{7,40}$`)

func ticketPlace(kind, place string) string { return kind + " " + place }

func noteCommit(sha string) string { return sha[:min(12, len(sha))] }

// ticketNotes is what graft has written in a ticket's journal.
type ticketNotes struct {
	lines           []string
	commits, merges []string
	// places are the commits a place got, by ticketPlace.
	places map[string][]string
}

func readTicketNotes(path string) (ticketNotes, error) {
	notes := ticketNotes{places: map[string][]string{}}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return notes, nil
	}
	if err != nil {
		return notes, fmt.Errorf("reading the ticket: %w", err)
	}
	for _, m := range graftNoteRE.FindAllStringSubmatch(string(data), -1) {
		line := m[1]
		notes.lines = append(notes.lines, line)
		if m := commitNoteRE.FindStringSubmatch(line); m != nil {
			if m[1] == "commit" {
				notes.commits = append(notes.commits, m[2])
			} else {
				notes.merges = append(notes.merges, m[2])
			}
		}
		if m := placeNoteRE.FindStringSubmatch(line); m != nil {
			place := ticketPlace(m[1]+m[3], m[2]+m[4])
			notes.places[place] = append(notes.places[place], m[5])
		}
	}
	return notes, nil
}

// has tells whether the line is in the journal; tk may have put a mark in
// brackets after it.
func (n ticketNotes) has(line string) bool {
	return slices.ContainsFunc(n.lines, func(l string) bool { return l == line || strings.HasPrefix(l, line+" [") })
}

// enteredCommits are the commits a ticketEntry brought in.
type enteredCommits struct {
	commits map[string]deliveredCommit
	byShort map[string]string
	// text is all the messages, to look for a name once.
	text string
	// sincePrev is set when the commit before the entry is known.
	sincePrev bool
	reach     map[string]map[string]bool
}

func readEnteredCommits(repo *gitx.Repo, e ticketEntry) (*enteredCommits, error) {
	s := &enteredCommits{commits: map[string]deliveredCommit{}, byShort: map[string]string{}, reach: map[string]map[string]bool{}}
	var text strings.Builder
	add := func(args ...string) error {
		list, err := logCommits(repo, args...)
		if err != nil {
			return err
		}
		for _, c := range list {
			if _, ok := s.commits[c.sha]; ok {
				continue
			}
			s.commits[c.sha], s.byShort[noteCommit(c.sha)] = c, c.sha
			text.WriteString(c.subject + "\n" + c.body + "\n")
		}
		return nil
	}
	if e.alone || e.failure {
		if err := add("-1", e.head); err != nil {
			return nil, err
		}
	}
	if e.alone {
		s.text = text.String()
		return s, nil
	}
	for _, prev := range uniqueSorted(e.prevs) {
		if !commitHashRE.MatchString(prev) {
			continue // none recorded
		}
		known, err := repo.RefExists(prev + "^{commit}")
		if err != nil {
			return nil, err
		}
		if !known {
			continue
		}
		s.sincePrev = true
		if err := add(prev + ".." + e.head); err != nil {
			return nil, err
		}
	}
	if !s.sincePrev {
		if err := add(e.head); err != nil {
			return nil, err
		}
	}
	if len(e.released) > 0 {
		if err := add(append([]string{"--no-walk"}, e.released...)...); err != nil {
			return nil, err
		}
	}
	s.text = text.String()
	return s, nil
}

// find gives the full hash of an entered commit by the one in a note.
func (s *enteredCommits) find(hash string) (string, bool) {
	full, ok := s.byShort[noteCommit(hash)]
	return full, ok && strings.HasPrefix(full, hash)
}

// reached are the entered commits a commit contains, none when it is not
// one of them itself.
func (s *enteredCommits) reached(hash string) map[string]bool {
	from, ok := s.find(hash)
	if !ok {
		return nil
	}
	if seen := s.reach[from]; seen != nil {
		return seen
	}
	seen := map[string]bool{from: true}
	for next := []string{from}; len(next) > 0; {
		c := s.commits[next[0]]
		next = next[1:]
		for parent := range strings.FieldsSeq(c.parents) {
			if _, ok := s.commits[parent]; ok && !seen[parent] {
				seen[parent] = true
				next = append(next, parent)
			}
		}
	}
	s.reach[from] = seen
	return seen
}

// ticketCommits are the entered commits of a ticket: those graft noted in
// it, itself or as a merge, and those whose message names it.
func (s *enteredCommits) ticketCommits(ticket journalTicket, notes ticketNotes) []string {
	var found []string
	for _, hash := range slices.Concat(notes.commits, notes.merges) {
		if sha, ok := s.find(hash); ok {
			found = append(found, sha)
		}
	}
	if ticketNamedIn(ticket, s.text) != "" {
		for sha, c := range s.commits {
			if ticketNamedIn(ticket, c.subject+"\n"+c.body) != "" {
				found = append(found, sha)
			}
		}
	}
	return uniqueSorted(found)
}

// firstIn leaves the commits of a ticket the place gets for the first time.
// A ticket with a commit held back is not out, whatever merge brought it.
func (s *enteredCommits) firstIn(e ticketEntry, commits []string, notes ticketNotes) []string {
	if slices.ContainsFunc(commits, func(sha string) bool { return slices.Contains(e.withheld, sha) }) {
		return nil
	}
	return slices.DeleteFunc(commits, func(sha string) bool {
		if e.place == "" || e.failure && sha == e.head || slices.Contains(e.released, sha) {
			return false
		}
		return slices.ContainsFunc(notes.places[e.place], func(at string) bool { return s.reached(at)[sha] })
	})
}

// hasTicketFolder is one stat: a project without docs/tasks pays no more
// than that for its notes.
func hasTicketFolder(repo *gitx.Repo) bool {
	st, err := os.Stat(filepath.Join(filepath.Dir(repo.CommonDir), "docs", "tasks"))
	return err == nil && st.IsDir() || err != nil && !errors.Is(err, fs.ErrNotExist)
}

// tkID names the ticket to tk: a slug two tickets share does not.
func (j *ticketJournals) tkID(ticket journalTicket) string {
	for _, other := range j.tickets {
		if other.Slug == ticket.Slug && other.Path != ticket.Path {
			return filepath.Base(ticket.Path)
		}
	}
	return ticket.Slug
}

// noteEntered adds the line of each entry to every ticket whose commits it
// brought in for the first time. It lists and reads the tickets once. A
// failure is one warning and does not reach the command.
func (a *App) noteEntered(ctx context.Context, repo *gitx.Repo, entries ...ticketEntry) {
	if len(entries) == 0 || !hasTicketFolder(repo) {
		return
	}
	// What is noted has happened, though the command be interrupted.
	ctx = context.WithoutCancel(ctx)
	listCtx, cancel := context.WithTimeout(ctx, ticketJournalTimeout)
	defer cancel()
	journals, skipped, err := loadTicketJournals(listCtx, repo, "--all")
	if err != nil {
		a.warn("ticket journal was not written: %v", err)
		return
	}
	if skipped {
		a.ticketJournalSkipped()
	}
	if journals == nil {
		return
	}
	n := &entryNoter{a: a, journals: journals, notes: map[string]ticketNotes{}}
	for _, ticket := range journals.tickets {
		if ticket.Slug == "" || !ticketInRootTasks(ticket.Path, journals.root) {
			continue
		}
		notes, err := readTicketNotes(journals.path(ticket))
		if err != nil {
			n.failed(ticket.Slug, err)
			continue
		}
		n.notes[ticket.Path] = notes
	}
	for _, e := range entries {
		n.note(ctx, e)
	}
	if len(n.missed) > 0 {
		reason := strings.Join(strings.Fields(n.err.Error()), " ")
		a.warn("ticket journal was not written: %s: %s", strings.Join(uniqueSorted(n.missed), ", "), reason)
	}
}

// entryNoter writes the entries of one command.
type entryNoter struct {
	a        *App
	journals *ticketJournals
	notes    map[string]ticketNotes // by the ticket's path
	missed   []string
	err      error // the first failure
	stopped  bool  // tk did not answer: the rest is not tried
}

func (n *entryNoter) failed(slug string, err error) {
	n.missed = append(n.missed, slug)
	if n.err == nil {
		n.err = err
	}
}

func (n *entryNoter) note(ctx context.Context, e ticketEntry) {
	entered, err := readEnteredCommits(n.journals.repo, e)
	if err != nil {
		n.failed("commits of "+noteCommit(e.head), err)
		return
	}
	var tracked []string
	for _, ticket := range n.journals.tickets {
		notes, ok := n.notes[ticket.Path]
		if !ok || notes.has(e.line) {
			continue
		}
		if !entered.sincePrev && !e.alone && ticketClosed(ticket.Status) {
			continue // the whole history came in: old work is no news
		}
		first := entered.firstIn(e, entered.ticketCommits(ticket, notes), notes)
		if len(first) == 0 && ticketNamedIn(ticket, e.names) == "" {
			continue
		}
		target, err := n.journals.resolve(ticket, n.journals.tkID(ticket))
		if err != nil {
			n.failed(ticket.Slug, err)
			continue
		}
		if target.inTree {
			// Its journal cannot tell what was there before: without the
			// commit before, only head surely came in.
			if entered.sincePrev || slices.Contains(first, e.head) {
				tracked = append(tracked, target.id)
			}
			continue
		}
		if n.stopped {
			n.missed = append(n.missed, ticket.Slug)
			continue
		}
		if err := n.write(ctx, target, e.line); err != nil {
			n.failed(ticket.Slug, err)
		}
	}
	if len(tracked) > 0 {
		n.a.ticketNotNoted(tracked, e.line)
	}
}

func (n *entryNoter) write(ctx context.Context, target *ticketJournalTarget, line string) error {
	ctx, cancel := context.WithTimeout(ctx, ticketJournalTimeout)
	defer cancel()
	err := target.note(ctx, line)
	n.stopped = ctx.Err() != nil
	return err
}

// mergeEntry is the note of a merge that is on the trunk. The commits are
// the source's own: a rebase puts copies of them on the trunk.
func (s *mergeState) mergeEntry() ticketEntry {
	gate := "gate passed"
	if len(s.advisoryFailed) > 0 {
		gate += ", advisory failed: " + strings.Join(s.advisoryFailed, ", ")
	}
	return ticketEntry{
		line:  fmt.Sprintf("merge %s of %s into %s: %s", noteCommit(s.R), s.opts.Branch, s.trunk, gate),
		head:  s.F,
		prevs: []string{s.A},
		names: s.opts.Branch + "\n" + s.message,
	}
}

// noteInstalls notes what one command installed: a line for each commit it
// installed, with every place it went to.
func (a *App) noteInstalls(repo *gitx.Repo, installed []tasks.Installed) {
	byHead := map[string][]tasks.Installed{}
	var heads []string
	for _, in := range installed {
		if byHead[in.Head] == nil {
			heads = append(heads, in.Head)
		}
		byHead[in.Head] = append(byHead[in.Head], in)
	}
	entries := make([]ticketEntry, 0, len(heads))
	for _, head := range heads {
		entries = append(entries, installEntry(head, byHead[head]))
	}
	a.noteEntered(context.Background(), repo, entries...)
}

func installEntry(head string, installed []tasks.Installed) ticketEntry {
	files := map[string][]string{}
	e := ticketEntry{head: head}
	version, result := installed[0].Version, "ok"
	if version == "" {
		version = noteCommit(head)
	}
	for _, in := range installed {
		dir := filepath.Dir(in.Destination)
		files[dir] = append(files[dir], in.Destination)
		if in.Previous != "" {
			e.prevs = append(e.prevs, in.Previous)
		}
		if in.TaskFailed {
			result = "ok, the task failed after it"
		}
	}
	var places []string
	for dir, names := range files {
		if names = uniqueSorted(names); len(names) == 1 {
			dir = names[0]
		}
		places = append(places, dir)
	}
	place := strings.Join(uniqueSorted(places), ", ")
	e.place = ticketPlace("install", place)
	e.line = fmt.Sprintf("install %s to %s: %s (commit %s)", version, place, result, noteCommit(head))
	return e
}

// noteDeployJournal notes a live deploy in the tickets that came in with it,
// and a failed one in the tickets of the deployed commit.
func (a *App) noteDeployJournal(ctx context.Context, r *deployRun, deployErr error) {
	if r.head == "" {
		return
	}
	identity := r.version
	if identity == "" {
		identity = gitx.Short(r.head)
	}
	result := "ok"
	switch {
	case deployErr == nil:
	case r.trunkMergeFailed:
		result = "live, the merge into the trunk failed"
	case r.live:
		result = "live, a step after it failed"
	default:
		result = "failed"
	}
	a.noteEntered(ctx, r.repo, ticketEntry{
		line:     fmt.Sprintf("deploy %s %s: %s (commit %s)", r.name, identity, result, noteCommit(r.head)),
		place:    ticketPlace("deploy", r.name),
		head:     r.head,
		prevs:    []string{r.prev},
		alone:    !r.live,
		failure:  deployErr != nil,
		withheld: r.withheld,
		released: r.released,
	})
}
