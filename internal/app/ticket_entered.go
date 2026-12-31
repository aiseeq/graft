package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/aiseeq/akit/v2/gitroot"
	"github.com/aiseeq/akit/v2/taskstate"
	"github.com/aiseeq/akit/v2/ticketref"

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
var commitNoteRE = regexp.MustCompile(`^(?:commit|merge) ([0-9a-f]{12,40}) (?:on|of) `)

// placeNoteRE is a note of an install or of a deploy that went live.
var placeNoteRE = regexp.MustCompile(`^(?:(install) \S+ to (.+?)|(deploy) (\S+) \S+): (?:ok|live)\b.*?(?:\(commit ([0-9a-f]{12,40})\))?(?: \[.*\])?$`)

var commitHashRE = regexp.MustCompile(`^[0-9a-fA-F]{7,40}$`)

func ticketPlace(kind, place string) string { return kind + " " + place }

func noteCommit(sha string) string { return sha[:min(12, len(sha))] }

// ticketNotes is what graft has written in a ticket's journal.
type ticketNotes struct {
	// commits are those noted as the ticket's own and as merges of it.
	lines, commits []string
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
			notes.commits = append(notes.commits, m[1])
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

// enteredCommits are the commits a ticketEntry brought in and those it names
// as withheld.
type enteredCommits struct {
	commits map[string]deliveredCommit
	byNote  map[string]string // full hashes by noteCommit
	// sincePrev is set when the commit before the entry is known.
	sincePrev bool
}

func readEnteredCommits(repo *gitx.Repo, e ticketEntry) (*enteredCommits, error) {
	s := &enteredCommits{commits: map[string]deliveredCommit{}, byNote: map[string]string{}}
	single := append([]string{"--no-walk"}, e.withheld...)
	if e.failure {
		single = append(single, e.head)
	}
	var logs [][]string
	if !e.alone {
		single = append(single, e.released...)
		for _, prev := range e.prevs {
			if !commitHashRE.MatchString(prev) {
				continue // none recorded
			}
			known, err := repo.RefExists(prev + "^{commit}")
			if err != nil {
				return nil, err
			}
			if known {
				s.sincePrev = true
				logs = append(logs, []string{prev + ".." + e.head})
			}
		}
		if !s.sincePrev {
			logs = append(logs, []string{e.head})
		}
	}
	if len(single) > 1 {
		logs = append(logs, single)
	}
	for _, args := range logs {
		commits, err := logCommits(repo, args...)
		if err != nil {
			return nil, err
		}
		for _, c := range commits {
			s.commits[c.sha], s.byNote[noteCommit(c.sha)] = c, c.sha
		}
	}
	return s, nil
}

// reached are the entered commits that the noted ones contain.
func (s *enteredCommits) reached(noted []string) map[string]bool {
	seen := map[string]bool{}
	var next []string
	visit := func(sha string) {
		if _, ok := s.commits[sha]; ok && !seen[sha] {
			seen[sha] = true
			next = append(next, sha)
		}
	}
	for _, hash := range noted {
		visit(s.byNote[noteCommit(hash)])
	}
	for len(next) > 0 {
		c := s.commits[next[0]]
		next = next[1:]
		for parent := range strings.FieldsSeq(c.parents) {
			visit(parent)
		}
	}
	return seen
}

// firstIn are the commits of a ticket the place gets for the first time:
// those graft noted in it and those whose message names it. With one of them
// withheld the ticket is not out, whatever merge brought the others; the
// release that lets it out tells the ticket. A message that names a closed
// ticket may only mention it: it holds the line back and never gives one.
func (s *enteredCommits) firstIn(e ticketEntry, ticket journalTicket, notes ticketNotes) []string {
	var found []string
	for _, hash := range notes.commits {
		if sha, ok := s.byNote[noteCommit(hash)]; ok {
			found = append(found, sha)
		}
	}
	for sha, c := range s.commits {
		if (!taskstate.ClosedStatus(ticket.Status) || slices.Contains(e.withheld, sha)) && ticketNameIn(ticket, c.subject+"\n"+c.body) != "" {
			found = append(found, sha)
		}
	}
	if slices.ContainsFunc(found, func(sha string) bool { return slices.Contains(e.withheld, sha) }) {
		return nil
	}
	had := s.reached(notes.places[e.place])
	return slices.DeleteFunc(found, func(sha string) bool {
		return had[sha] && !(e.failure && sha == e.head)
	})
}

// hasTicketFolder is one stat: a project without docs/tasks pays no more
// than that for its notes. Without a main checkout around .git there are none.
func hasTicketFolder(repo *gitx.Repo) bool {
	main := gitroot.MainFromCommon(repo.CommonDir)
	if main == "" {
		return false
	}
	st, err := os.Stat(filepath.Join(main, "docs", "tasks"))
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
// brought in for the first time. A failure is one warning and does not reach
// the command.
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
	n := &entryNoter{a: a, journals: journals}
	for i := range entries {
		n.note(ctx, entries[i])
	}
	if n.err == nil {
		return
	}
	where := ""
	if missed := uniqueSorted(n.missed); len(missed) > 0 {
		where = " in " + plural(len(missed), "ticket") + ": " + strings.Join(missed, ", ")
	}
	a.warn("ticket journal was not written%s: %s", where, strings.Join(strings.Fields(n.err.Error()), " "))
}

// entryNoter writes the entries of one command.
type entryNoter struct {
	a        *App
	journals *ticketJournals
	missed   []string // the tickets left without a line
	err      error    // the first failure
	stopped  bool     // tk did not answer: the rest is not tried
}

func (n *entryNoter) failed(err error, tickets ...string) {
	n.missed = append(n.missed, tickets...)
	if n.err == nil {
		n.err = err
	}
}

func (n *entryNoter) note(ctx context.Context, e ticketEntry) {
	entered, err := readEnteredCommits(n.journals.repo, e)
	if err != nil {
		n.failed(err)
		return
	}
	var tracked []string
	for _, ticket := range n.journals.tickets {
		if ticket.Slug == "" || !ticketref.InTasks(ticket.Path, n.journals.root) {
			continue
		}
		if !entered.sincePrev && !e.alone && taskstate.ClosedStatus(ticket.Status) {
			continue // the whole history came in: old work is no news
		}
		id := n.journals.tkID(ticket)
		notes, err := readTicketNotes(n.journals.path(ticket))
		if err != nil {
			n.failed(err, id)
			continue
		}
		first := entered.firstIn(e, ticket, notes)
		if notes.has(e.line) || len(first) == 0 && ticketNamedIn(ticket, e.names) == "" {
			continue
		}
		target, err := n.journals.resolve(ticket, id)
		if err != nil {
			n.failed(err, id)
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
		if err := n.write(ctx, target, e.line); err != nil {
			n.failed(err, id)
		}
	}
	if len(tracked) > 0 {
		n.a.ticketNotNoted(tracked, e.line)
	}
}

func (n *entryNoter) write(ctx context.Context, target *ticketJournalTarget, line string) error {
	if n.stopped {
		return n.err
	}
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
	for _, in := range installed {
		byHead[in.Head] = append(byHead[in.Head], in)
	}
	var entries []ticketEntry
	for _, head := range slices.Sorted(maps.Keys(byHead)) {
		entries = append(entries, installEntry(head, byHead[head]))
	}
	a.noteEntered(context.Background(), repo, entries...) //nolint:context-first // Runner.Close has no context; ticket notes run after installation completes.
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
