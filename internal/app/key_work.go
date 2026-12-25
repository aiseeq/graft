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
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/gitx"
)

// keyWorkState answers whether a target has the work of an item.
type keyWorkState uint8

const (
	// keyWorkUnknown: git does not settle it, somebody has to look.
	keyWorkUnknown keyWorkState = iota
	// keyWorkPresent: the work reached the target and no revert took any of
	// it out; that later work changed the same lines does not count against
	// it.
	keyWorkPresent
	// keyWorkUndone: all that reached the target was taken out again.
	keyWorkUndone
	// keyWorkMissing: a commit of the item never reached the target.
	keyWorkMissing
)

// commitFate is what became of one commit of an item on the target.
type commitFate uint8

const (
	commitThere commitFate = iota
	// commitIdle ships nothing to the target and is not in its history.
	commitIdle
	commitMissing
	// commitUndone is taken out, or takes work of the item out itself.
	commitUndone
	commitUnsure
)

// keyWork is the answer for one item with its reason.
type keyWork struct {
	state keyWorkState
	why   string
	// commits are the commits of the item by hash, its reverts among them;
	// merges only when it has no others.
	commits map[string]commitFate
	// counted is how many of them are work rather than its reverts, missing
	// those of these the target never had, newest first.
	counted int
	missing []string
	// out says what of the work is taken out or in doubt, whatever the rest.
	out string
	// none tells that no commit here is its work.
	none bool
}

// count is how many commits of the item met fate.
func (w keyWork) count(fate commitFate) int {
	n := 0
	for _, f := range w.commits {
		if f == fate {
			n++
		}
	}
	return n
}

// fate is what became of commit c of the item. One not judged is there: a
// merge brings what the commits of its branch do, and a commit released from
// an earlier hold is told of by the release; unless git could not be read.
func (w keyWork) fate(c deliveredCommit) commitFate {
	if fate, ok := w.commits[c.sha]; ok || !w.unread() {
		return fate
	}
	return commitUnsure
}

// unread tells that git could not be read; why says the reason.
func (w keyWork) unread() bool { return w.commits == nil }

// off says that the work is not on target, or that it is unknown and is to be
// looked at by hand; "" when it is there.
func (w keyWork) off(target string) string {
	switch w.state {
	case keyWorkPresent:
		return ""
	case keyWorkMissing:
		short := make([]string, len(w.missing))
		for i, sha := range w.missing {
			short[i] = gitx.Short(sha)
		}
		return fmt.Sprintf("its commits not on %s: %s", target, strings.Join(short, ", "))
	case keyWorkUndone:
		return fmt.Sprintf("its work is not on %s: %s", target, w.why)
	case keyWorkUnknown:
	}
	return fmt.Sprintf("whether its work is on %s is unknown, look at it by hand: %s", target, w.why)
}

// gone is off for an item a deploy brought work of: what of it other branches
// have keeps nothing back.
func (w keyWork) gone(target string) string {
	if w.none || w.state == keyWorkMissing && w.count(commitThere) > 0 {
		return ""
	}
	return w.off(target)
}

// keyWorkOnTarget tells of each of keys whether head, the commit the target
// runs, has its work. Whether a commit is there is read from the trees, never
// from titles:
//
//   - a commit is on the target when the history of head has it, or has it
//     under another hash (sameWork), or when putting it onto head changes
//     nothing in any file, whatever its name there;
//   - it is undone when a commit that says it is a revert left the very tree
//     that taking the change out with git gives, no later revert took that
//     revert out in the same way, and no merge on the way to head kept the
//     change; or when withheld names it.
//
// What a revert says only makes it worth checking: which commits it took out
// is what the trees show, so a hash nobody knows, the parent a merge was
// reverted against and a chain of reverts of any length need no rule of their
// own. The answer is unknown when a revert means a commit and left another tree,
// when a part of the work is out and the rest is there, and when git cannot be
// read or its history is cut short: without a proof the work is not said to be
// on the target.
//
// The runs of git do not grow with the history, which the run reads once.
func keyWorkOnTarget(ctx context.Context, r *deployRun, head string, withheld, keys []string) map[string]keyWork {
	h := r.workHistory(head, withheld)
	err := h.answer(ctx, keys)
	answers := map[string]keyWork{}
	for _, key := range keys {
		answer, ok := h.answers[key]
		if !ok {
			answer = keyWork{why: err.Error()}
		}
		answers[key] = answer
	}
	return answers
}

// workHistory is the history of head and the remote branches, read once a run
// of graft for the same head and withheld commits.
func (r *deployRun) workHistory(head string, withheld []string) *workHistory {
	id := strings.Join(append([]string{head}, withheld...), " ")
	if r.histories == nil {
		r.histories = map[string]*workHistory{}
	}
	if r.histories[id] == nil {
		r.histories[id] = &workHistory{r: r, rev: head, withheld: withheld, answers: map[string]keyWork{}, paths: map[string]map[string]bool{}}
	}
	return r.histories[id]
}

// workCommit is a commit of the history the answer is read from.
type workCommit struct {
	deliveredCommit
	when time.Time
	// at is its place in the history, children before parents.
	at      int
	tree    string
	parents []*workCommit
	onHead  bool
	// cut tells that a shallow clone has no parents of it.
	cut bool
	// files are those it changes against its first parent but the version
	// files and the ones the target ignores; bumps tells that it changes a
	// version file, idle that it changes an ignored one.
	files     []string
	bumps     bool
	idle      bool
	filesRead bool
	// before marks the commits in its history, by place.
	before []bool
	// revert tells that it says it reverts something: named are the commits
	// it names, kept the parents of the merges it says it went back to;
	// silent tells that it names neither a commit nor an item, lost that it
	// names a commit nobody knows here.
	revert       bool
	named        []*workCommit
	kept         []*workCommit
	silent, lost bool
	// origin is who wrote it, when and under what subject, which a rebase and a
	// pick keep; patch identifies its change whatever the hash and the place,
	// "" for none.
	origin, patch string
}

// workHistory is the history of the target and the remote branches.
type workHistory struct {
	r        *deployRun
	rev      string
	withheld []string
	answers  map[string]keyWork

	read    bool
	readErr error
	commits []*workCommit
	head    *workCommit
	// reverts are the commits of head that say they revert something.
	reverts []*workCommit
	bySHA   []*workCommit
	byKey   map[string][]*workCommit
	keyRe   *regexp.Regexp
	trees   *treePipe
	empty   string
	// paths are the files of the trees asked, by tree.
	paths map[string]map[string]bool
	// shallow tells that the history is cut: older work may be missing.
	shallow bool
}

// pickedRe is the line git cherry-pick -x adds; a commit that takes another
// in a shape of its own can name it the same way.
var pickedRe = regexp.MustCompile(`(?m)^\(cherry picked from commit ([0-9a-f]{7,40})\)\s*$`)

// saysRevertRe opens the subject of a commit that says it reverts another or
// takes such a revert back.
var saysRevertRe = regexp.MustCompile(`(?i)^(revert|reapply)[\s:(!]`)

// hashRe is a commit hash, whole or short, anywhere in a message.
var hashRe = regexp.MustCompile(`\b[0-9a-f]{7,40}\b`)

// mainlineRe is where git names the parent a merge was reverted against, which
// the revert leaves alone.
var mainlineRe = regexp.MustCompile(`reversing\s+changes made to [0-9a-f]{7,40}`)

// answer judges those of keys not judged yet.
func (h *workHistory) answer(ctx context.Context, keys []string) error {
	keys = slices.DeleteFunc(slices.Clone(keys), func(key string) bool { _, ok := h.answers[key]; return ok })
	if err := h.load(); err != nil || len(keys) == 0 {
		return err
	}
	var err error
	if h.trees, err = openTreePipe(ctx, h.r.repo); err != nil {
		return err
	}
	items := make([]*workItem, len(keys))
	for i, key := range keys {
		items[i] = h.item(key)
	}
	err = h.readPatches(ctx, items)
	answers := map[string]keyWork{}
	for _, item := range items {
		answer := item.judge()
		if h.shallow {
			answer.state, answer.none, answer.why = keyWorkUnknown, false, "the history here is cut short, a shallow clone: git fetch --unshallow"
		}
		answers[item.key] = answer
	}
	// A failure leaves what is known of the commits wrong: no more is asked.
	if h.readErr = errors.Join(err, h.trees.close()); h.readErr == nil {
		maps.Copy(h.answers, answers)
	}
	return h.readErr
}

// load reads the history, once.
func (h *workHistory) load() error {
	if !h.read {
		h.read, h.readErr = true, h.readCommits()
	}
	return h.readErr
}

func (h *workHistory) readCommits() error {
	repo := h.r.repo
	if h.rev == "" {
		return fmt.Errorf("the commit %s runs is not recorded", h.r.name)
	}
	full, err := repo.Git("rev-parse", "--verify", "--quiet", h.rev+"^{commit}")
	if err != nil {
		return fmt.Errorf("%s runs %s, which is unknown here (git fetch?)", h.r.name, gitx.Short(h.rev))
	}
	out, err := repo.Git("log", "--topo-order", "--format=%H%x1f%P%x1f%T%x1f%ct%x1f%an <%ae> %at %s%x1f%s%x1f%b%x1e", "--remotes", h.rev)
	if err != nil {
		return fmt.Errorf("reading the history: %w", err)
	}
	shallow, err := os.ReadFile(filepath.Join(repo.CommonDir, "shallow"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("reading where the history is cut: %w", err)
	}
	h.keyRe = projectKeyRe(h.r.cfg)
	bySHA := map[string]*workCommit{}
	parents := map[*workCommit][]string{}
	for rec := range strings.SplitSeq(out, "\x1e") {
		rec = strings.TrimLeft(rec, "\n")
		if rec == "" {
			continue
		}
		c, parentSHAs, err := parseWorkCommit(rec)
		if err != nil {
			return err
		}
		c.at, parents[c] = len(h.commits), parentSHAs
		bySHA[c.sha] = c
		h.commits = append(h.commits, c)
	}
	for sha := range strings.FieldsSeq(string(shallow)) {
		if c := bySHA[sha]; c != nil {
			c.cut, h.shallow = true, true
		}
	}
	h.head = bySHA[strings.TrimSpace(full)]
	h.head.onHead = true
	h.bySHA = slices.SortedFunc(maps.Values(bySHA), func(a, b *workCommit) int { return strings.Compare(a.sha, b.sha) })
	h.byKey = map[string][]*workCommit{}
	for _, c := range h.commits {
		for _, p := range parents[c] {
			parent := bySHA[p]
			if parent == nil {
				return fmt.Errorf("the history of %s stops at %s", gitx.Short(h.rev), gitx.Short(c.sha))
			}
			parent.onHead = parent.onHead || c.onHead
			c.parents = append(c.parents, parent)
		}
		for _, key := range workKeys(h.keyRe, h.r.target.ApprovedRelease, c.deliveredCommit) {
			h.byKey[key] = append(h.byKey[key], c)
		}
		if c.revert {
			h.readNamed(c)
			if c.onHead {
				h.reverts = append(h.reverts, c)
			}
		}
	}
	if h.empty, err = repo.GitInput(strings.NewReader(""), nil, "hash-object", "-t", "tree", "--stdin"); err != nil {
		return err
	}
	h.empty = strings.TrimSpace(h.empty)
	return nil
}

// parseWorkCommit reads a record of the log readCommits asks for: the commit
// and the hashes of its parents.
func parseWorkCommit(rec string) (*workCommit, []string, error) {
	f := strings.SplitN(rec, "\x1f", 7)
	if len(f) != 7 {
		return nil, nil, fmt.Errorf("unexpected git log record %q", rec)
	}
	sec, err := strconv.ParseInt(f[3], 10, 64)
	if err != nil {
		return nil, nil, fmt.Errorf("unexpected commit time %q of %s", f[3], f[0])
	}
	parents := strings.Fields(f[1])
	c := &workCommit{deliveredCommit: deliveredCommit{sha: f[0], subject: f[5], body: f[6], merge: len(parents) > 1}, when: time.Unix(sec, 0), tree: f[2], origin: f[4]}
	c.revert = !c.merge && (saysRevertRe.MatchString(c.subject) || strings.Contains(c.body, "This reverts commit "))
	return c, parents, nil
}

// since are the items with a commit, not a merge, made after from, each with
// the time of its newest one.
func (h *workHistory) since(from time.Time) (map[string]time.Time, error) {
	if err := h.load(); err != nil {
		return nil, err
	}
	newest := map[string]time.Time{}
	for key, commits := range h.byKey {
		for _, c := range commits {
			if !c.merge && !c.when.Before(from) && c.when.After(newest[key]) {
				newest[key] = c.when
			}
		}
	}
	return newest, nil
}

// item gives an item its commits. Merges are its work only when no other
// commit is: a merge brings what the commits of its branch do.
func (h *workHistory) item(key string) *workItem {
	w := &workItem{h: h, key: key, undoing: map[*workCommit]undoing{}}
	for _, c := range h.byKey[key] {
		switch {
		case c.revert:
			w.reverts = append(w.reverts, c)
		case !c.merge:
			w.commits = append(w.commits, c)
		case c.onHead:
			w.merges = append(w.merges, c)
		}
	}
	if len(w.commits) == 0 {
		w.commits, w.merges = w.merges, nil
	}
	for _, c := range slices.Concat(w.commits, w.merges, w.reverts) {
		h.readFiles(c)
	}
	return w
}

// base is the tree the change of c starts from.
func (h *workHistory) base(c *workCommit) string {
	if len(c.parents) == 0 {
		return h.empty
	}
	return c.parents[0].tree
}

func (h *workHistory) readFiles(c *workCommit) {
	if c.filesRead {
		return
	}
	changed := h.trees.diff(h.base(c), c.tree)
	var ignored []string
	c.files, ignored = classifyShipChanges(changed, h.r.cfg.VersionFiles(), h.r.target.ApprovedRelease)
	c.idle, c.bumps, c.filesRead = len(ignored) > 0, len(changed) > len(c.files)+len(ignored), true
}

// ships leaves the version files and those the target ignores out of paths.
func (h *workHistory) ships(paths []string) []string {
	files, _ := classifyShipChanges(paths, h.r.cfg.VersionFiles(), h.r.target.ApprovedRelease)
	return files
}

// readPatches identifies the changes of the items with a commit on the target
// and one that is not, or that a revert or the deploy may have taken out: only
// there it matters whether one is the other under a new hash. The
// lines around a change do not count: the trunk a branch was put onto may have
// changed them.
func (h *workHistory) readPatches(ctx context.Context, items []*workItem) error {
	byHash := map[string]*workCommit{}
	for _, item := range items {
		on := func(c *workCommit) bool { return c.onHead }
		off := func(c *workCommit) bool { return !c.onHead || slices.Contains(h.withheld, c.sha) }
		if !slices.ContainsFunc(item.commits, on) || len(item.reverts) == 0 && !slices.ContainsFunc(item.commits, off) {
			continue
		}
		for _, c := range item.commits {
			byHash[c.sha] = c
		}
	}
	if len(byHash) == 0 {
		return nil
	}
	var exclude []string
	for _, f := range h.r.cfg.VersionFiles() {
		exclude = append(exclude, ":(exclude)"+f)
	}
	ids, err := patchIDsOf(ctx, h.r.repo, slices.Sorted(maps.Keys(byHash)), 0, exclude)
	if err != nil {
		return err
	}
	for sha, c := range byHash {
		c.patch = ids[sha]
	}
	return nil
}

// has tells whether c has old in its history, itself left out.
func (h *workHistory) has(c, old *workCommit) bool {
	if c.before == nil {
		c.before = make([]bool, len(h.commits))
		for i := c.at; i < len(h.commits); i++ {
			if i == c.at || c.before[i] {
				for _, p := range h.commits[i].parents {
					c.before[p.at] = true
				}
			}
		}
	}
	return c.before[old.at]
}

// after marks the commits that have old in their history, by place.
func (h *workHistory) after(old *workCommit) []bool {
	after := make([]bool, len(h.commits))
	for i := old.at - 1; i >= 0; i-- {
		for _, p := range h.commits[i].parents {
			after[i] = after[i] || p == old || after[p.at]
		}
	}
	return after
}

// readNamed resolves the hashes a revert names; one that means no commit
// here, or several, is lost.
func (h *workHistory) readNamed(r *workCommit) {
	resolve := func(text string) (found []*workCommit) {
		for _, hash := range hashRe.FindAllString(text, -1) {
			i, _ := slices.BinarySearchFunc(h.bySHA, hash, func(c *workCommit, hash string) int { return strings.Compare(c.sha, hash) })
			is := func(i int) bool { return i < len(h.bySHA) && strings.HasPrefix(h.bySHA[i].sha, hash) }
			if is(i) && !is(i+1) {
				found = append(found, h.bySHA[i])
			}
		}
		return found
	}
	text := r.subject + "\n" + r.body
	r.kept = resolve(strings.Join(mainlineRe.FindAllString(text, -1), "\n"))
	text = mainlineRe.ReplaceAllString(text, "")
	r.named = resolve(text)
	r.silent = len(r.named) == 0 && !h.keyRe.MatchString(text)
	r.lost = len(r.named) == 0 && revertsRe.MatchString(text)
}

// change is what turns one tree into another.
type change struct{ before, after string }

func (h *workHistory) change(c *workCommit) change { return change{h.base(c), c.tree} }

func (ch change) back() change { return change{ch.after, ch.before} }

// put makes a change to a tree as git merges it, into a renamed file too, and
// tells which files it changed there or could not merge. None means the tree
// has the change already. Every answer below is read from these files, not
// from those of the commits, whose names may be of another time. Version files
// and those the target ignores do not count.
func (h *workHistory) put(ch change, tree string) (result string, files []string, clean bool) {
	m := h.trees.mergeTrees(ch.before, tree, ch.after)
	conflicts := h.ships(m.conflicts)
	return m.tree, append(conflicts, h.ships(h.trees.diff(tree, m.tree))...), len(conflicts) == 0
}

// share is how much of a change a tree has.
type share uint8

const (
	// shareNone: the change can be made there anew.
	shareNone share = iota
	// shareSome: git finds neither the change nor its place.
	shareSome
	shareAll
)

func (h *workHistory) share(tree string, ch change) share {
	switch _, files, clean := h.put(ch, tree); {
	case len(files) == 0:
		return shareAll
	case clean:
		return shareNone
	}
	return shareSome
}

func (h *workHistory) holds(tree string, ch change) bool { return h.share(tree, ch) == shareAll }

// tookOut tells which of the changes, given newest first, the commit took
// out: git, taking them out of its parent one after another, comes to the
// tree the commit left, in the files it changed for that. A change the parent
// did not have is not taken out, and none is when git finds a conflict or
// comes to another tree.
func (h *workHistory) tookOut(c *workCommit, changes ...change) []bool {
	none, took := make([]bool, len(changes)), make([]bool, len(changes))
	var files []string
	tree := h.base(c)
	for i, ch := range changes {
		next, changed, clean := h.put(ch.back(), tree)
		// The tree of a conflict has its marks, so no commit left such a one:
		// the rest of a long list needs no merges.
		if !clean {
			return none
		}
		took[i] = len(changed) > 0
		files, tree = append(files, changed...), next
	}
	if meet(h.trees.diff(tree, c.tree), files) {
		return none
	}
	return took
}

// lands are the files of c by the names they have in tree. Git looks for
// another name of a file only when it is gone, so while all are there no merge
// is asked.
func (h *workHistory) lands(c *workCommit, tree string) []string {
	h.readFiles(c)
	if h.paths[tree] == nil {
		h.paths[tree] = map[string]bool{}
		for _, path := range h.trees.diff(h.empty, tree) {
			h.paths[tree][path] = true
		}
	}
	if !slices.ContainsFunc(c.files, func(path string) bool { return !h.paths[tree][path] }) {
		return c.files
	}
	_, there, _ := h.put(h.change(c), tree)
	_, gone, _ := h.put(h.change(c).back(), tree)
	return slices.Concat(there, gone)
}

// touches tells whether r changed a file of c.
func (h *workHistory) touches(r, c *workCommit) bool {
	h.readFiles(r)
	return meet(h.lands(c, h.base(r)), r.files)
}

// lessens tells whether r left less of c than there was before it.
func (h *workHistory) lessens(r, c *workCommit) bool {
	return h.share(r.tree, h.change(c)) < h.share(h.base(r), h.change(c))
}

// keptSide is the parent of merge m that r went back to when it reverted the
// merge, by the trees; nil when they do not tell.
func (h *workHistory) keptSide(r, m *workCommit) *workCommit {
	if m.merge && h.has(r, m) {
		for _, p := range m.parents {
			if h.tookOut(r, change{p.tree, m.tree})[0] {
				return p
			}
		}
	}
	return nil
}

func meet(a, b []string) bool {
	return slices.ContainsFunc(a, func(s string) bool { return slices.Contains(b, s) })
}

// reached tells whether what revert r did to c came to the head. A merge with
// a side that has c and not r decides: it may keep that side, as the merge of
// a release branch back into the trunk does, or take the revert, as git does
// by itself; a merge by hand leaves it open.
func (h *workHistory) reached(r, c *workCommit) undoState {
	states := make([]undoState, len(h.commits))
	states[r.at] = surelyUndone
	hasRevert, hasChange := h.after(r), h.after(c)
	for i := r.at - 1; i >= h.head.at; i-- {
		x := h.commits[i]
		if !x.onHead || !hasRevert[i] {
			continue
		}
		state := surelyUndone
		var with, without []*workCommit
		for _, p := range x.parents {
			switch {
			case states[p.at] != notUndone:
				with = append(with, p)
				state = min(state, states[p.at])
			case p == c || hasChange[p.at]:
				without = append(without, p)
			}
		}
		if len(with) > 0 && len(without) > 0 {
			state = min(state, h.tookSide(x, c, with, without))
		}
		if len(with) > 0 {
			states[i] = state
		}
	}
	return states[h.head.at]
}

// tookSide tells whether merge x has what c changed as the parents in with
// have it, or as git merges them with those in without.
func (h *workHistory) tookSide(x, c *workCommit, with, without []*workCommit) undoState {
	files := h.lands(c, x.tree)
	as := func(tree string) bool { return !meet(h.trees.diff(x.tree, tree), files) }
	same := func(p *workCommit) bool { return as(p.tree) }
	switch {
	case slices.ContainsFunc(with, same):
		return surelyUndone
	case slices.ContainsFunc(without, same):
		return notUndone
	case len(x.parents) == 2:
		m := h.trees.merge(x.parents[0].sha + " " + x.parents[1].sha)
		if !meet(m.conflicts, files) && as(m.tree) {
			return surelyUndone
		}
	}
	return maybeUndone
}

// undoing tells whether a commit is taken out, and by which.
type undoing struct {
	state undoState
	by    *workCommit
}

type undoState uint8

const (
	notUndone undoState = iota
	// maybeUndone: a revert says so and the trees do not show it.
	maybeUndone
	surelyUndone
)

// workItem judges the work of one item.
type workItem struct {
	h   *workHistory
	key string
	// commits are its work, reverts the reverts that name it, newest first;
	// merges name it too, and bring what others of its commits may not name.
	commits []*workCommit
	reverts []*workCommit
	merges  []*workCommit
	undoing map[*workCommit]undoing
}

func (w *workItem) judge() keyWork {
	answer := keyWork{commits: map[string]commitFate{}}
	commits := w.work(answer.commits)
	answer.counted, answer.none = len(commits), len(answer.commits)+len(commits) == 0
	tally := workTally{whys: map[commitFate][]string{}}
	for i, c := range slices.Concat(commits, w.merges) {
		fate, why := w.fate(c, commits)
		answer.commits[c.sha] = fate
		switch {
		case i >= len(commits) && fate == commitThere:
			// What a merge brought is there by the commits it brought.
		case fate == commitMissing:
			answer.missing = append(answer.missing, c.sha)
		case why != "":
			if !slices.Contains(tally.whys[fate], why) {
				tally.whys[fate] = append(tally.whys[fate], why)
			}
		case len(c.files) == 0:
			tally.idle, tally.bumps = tally.idle || c.idle, tally.bumps || c.bumps
		default:
			tally.present = true
		}
	}
	tally.conclude(&answer)
	return answer
}

// workTally is what the commits of an item came to: why some are not there or
// may not be, and what the rest changes.
type workTally struct {
	whys                 map[commitFate][]string
	present, idle, bumps bool
}

func (t workTally) conclude(answer *keyWork) {
	answer.out = strings.Join(slices.Concat(t.whys[commitUnsure], t.whys[commitUndone]), "; ")
	switch {
	case answer.out != "" && t.present:
		answer.why = answer.out + "; the rest of it is there"
	case answer.out != "" && t.idle:
		answer.why = answer.out + "; what is left of it changes only files the target ignores"
	case len(t.whys[commitUnsure]) > 0:
		answer.why = answer.out
	case len(answer.missing) > 0:
		answer.state, answer.why = keyWorkMissing, "not on the target under any hash"
	case answer.out != "":
		answer.state, answer.why = keyWorkUndone, answer.out
	case t.present:
		answer.state, answer.why = keyWorkPresent, "it reached the target, and no revert took it out"
	case t.idle || t.bumps:
		answer.state, answer.why = keyWorkPresent, "its commits change only version files and files the target ignores"
	case answer.counted > 0:
		answer.why = "its commits change nothing"
	default:
		answer.why = "no commit on the target or a remote branch is its work"
	}
}

// work are the commits of the item and those of its reverts that neither name
// nor take out a commit of it: to take out the work of others was the item.
// Of the other reverts it tells whether they bring work back or take it out.
func (w *workItem) work(fates map[string]commitFate) []*workCommit {
	commits := slices.Clone(w.commits)
	brings := map[*workCommit]bool{}
	for _, c := range slices.Concat(w.commits, w.merges) {
		brings[c] = true
	}
	for i, r := range slices.Backward(w.reverts) {
		own, removes := true, false
		for _, c := range slices.Concat(w.commits, w.merges, w.reverts[i+1:]) {
			if w.takes(r, c) != notUndone || w.names(r, c) {
				own, removes = false, removes || brings[c]
			}
		}
		brings[r] = own || !removes
		switch {
		case own:
			commits = append(commits, r)
		case removes:
			fates[r.sha] = commitUndone
		default:
			fates[r.sha] = [...]commitFate{notUndone: commitThere, maybeUndone: commitUnsure, surelyUndone: commitUndone}[w.undoneBy(r).state]
		}
	}
	slices.SortFunc(commits, func(a, b *workCommit) int { return a.at - b.at })
	return commits
}

// fate tells what became of c, a commit of the item, and why it is not there:
// it is when any of commits that is its work under another hash is.
func (w *workItem) fate(c *workCommit, commits []*workCommit) (commitFate, string) {
	fate, why := w.ownFate(c)
	if fate == commitThere || fate == commitIdle {
		return fate, why
	}
	for _, on := range commits {
		if on == c || !on.onHead || !w.h.sameWork(on, c) {
			continue
		}
		other, otherWhy := w.ownFate(on)
		if other == commitThere {
			return commitThere, ""
		}
		if fate == commitMissing {
			fate, why = other, otherWhy
		}
	}
	return fate, why
}

// ownFate is the fate of c by itself.
func (w *workItem) ownFate(c *workCommit) (commitFate, string) {
	switch {
	case c.cut || c.lost:
		return commitUnsure, gitx.Short(c.sha) + " changes what is not known here"
	case len(c.files) == 0 && c.onHead:
		return commitThere, ""
	case len(c.files) == 0:
		return commitIdle, ""
	case slices.Contains(w.h.withheld, c.sha):
		return commitUndone, gitx.Short(c.sha) + " is withheld from the target"
	}
	// A commit in the history of the target is there unless a revert says
	// otherwise; its trees are merged only then.
	var u undoing
	if c.onHead {
		u = w.undoneBy(c)
	}
	switch {
	case c.onHead && u.state == notUndone || w.h.holds(w.h.head.tree, w.h.change(c)):
		return commitThere, ""
	case !c.onHead:
		return commitMissing, ""
	case u.state == surelyUndone:
		return commitUndone, gitx.Short(c.sha) + " is taken out by " + gitx.Short(u.by.sha)
	}
	return commitUnsure, fmt.Sprintf("%s is a revert and may have taken %s out: it left another tree than a clean revert gives", gitx.Short(u.by.sha), gitx.Short(c.sha))
}

// sameWork tells whether two commits are one under two hashes: one says it is
// the pick of the other, or both make the same patch. The patch alone does not
// do, for the same line may go to two places: a rebase keeps the origin too,
// and one ported by hand is in the tree of the other and was not before.
func (h *workHistory) sameWork(a, b *workCommit) bool {
	picks := func(pick, c *workCommit) bool {
		return slices.ContainsFunc(pickedRe.FindAllStringSubmatch(pick.body, -1), func(m []string) bool { return strings.HasPrefix(c.sha, m[1]) })
	}
	return picks(a, b) || picks(b, a) || a.patch != "" && a.patch == b.patch &&
		(a.origin == b.origin || h.holds(a.tree, h.change(b)) && !h.holds(h.base(a), h.change(b)))
}

// undoneBy tells whether a commit of the target's history is taken out: a
// revert counts unless it is taken out itself.
func (w *workItem) undoneBy(c *workCommit) undoing {
	if u, ok := w.undoing[c]; ok {
		return u
	}
	var found undoing
	for _, r := range w.h.reverts {
		state := w.takes(r, c)
		if state <= found.state {
			continue
		}
		// surelyUndone but for a doubt whether r stands.
		if state = min(state, surelyUndone-w.undoneBy(r).state); state > found.state {
			state = min(state, w.h.reached(r, c))
		}
		if state > found.state {
			found = undoing{state, r}
		}
	}
	w.undoing[c] = found
	return found
}

// takes tells whether revert r takes out c. Only a revert that may mean c is
// asked: one that names it, a merge that brought it or the item, or names
// nothing at all. That it left c alone needs a proof as that it took c out
// does: without either nobody knows.
func (w *workItem) takes(r, c *workCommit) undoState {
	names, ofItem := w.names(r, c), slices.Contains(w.reverts, r)
	switch {
	case !w.h.has(r, c) || !names && (!ofItem && !r.silent || !w.h.touches(r, c) || !ofItem && !w.h.lessens(r, c)):
		return notUndone
	case w.proven(r, c):
		return surelyUndone
	case names:
		// The trees may show the side a revert went back to when it does not
		// name it.
		if slices.ContainsFunc(r.named, func(m *workCommit) bool {
			kept := w.h.keptSide(r, m)
			return kept != nil && (kept == c || w.h.has(kept, c))
		}) {
			return notUndone
		}
	// Which one it means shows only from what it took out.
	case slices.ContainsFunc(slices.Concat(r.named, w.commits, w.reverts), func(other *workCommit) bool {
		return other != c && w.h.has(r, other) && w.proven(r, other)
	}):
		return notUndone
	}
	return maybeUndone
}

// names tells whether c is among the commits r names: itself, by the hash it
// had before a rebase or a pick, or with a merge that brought it, unless r went
// back to the side that had it.
func (w *workItem) names(r, c *workCommit) bool {
	kept := slices.ContainsFunc(r.kept, func(p *workCommit) bool { return p == c || w.h.has(p, c) })
	return slices.ContainsFunc(r.named, func(n *workCommit) bool {
		return n == c || n.merge && !kept && w.brought(n, c) || !n.onHead && w.h.sameWork(c, n)
	})
}

// brought tells whether merge m brought c, from any of its sides.
func (w *workItem) brought(m, c *workCommit) bool {
	return w.h.has(m, c) && slices.ContainsFunc(m.parents, func(p *workCommit) bool { return p != c && !w.h.has(p, c) })
}

// proven tells whether the trees show that r took c out: alone, with a merge
// that brought it, or with the other work of the item r took out.
func (w *workItem) proven(r, c *workCommit) bool {
	if !w.h.touches(r, c) {
		return false
	}
	if w.h.tookOut(r, w.h.change(c))[0] || slices.ContainsFunc(r.named, func(m *workCommit) bool {
		if !m.merge || !w.brought(m, c) {
			return false
		}
		kept := w.h.keptSide(r, m)
		return kept != nil && kept != c && !w.h.has(kept, c)
	}) {
		return true
	}
	at := -1
	var changes []change
	for _, other := range w.commits {
		if w.h.has(r, other) && w.h.touches(r, other) {
			if other == c {
				at = len(changes)
			}
			changes = append(changes, w.h.change(other))
		}
	}
	return at >= 0 && w.h.tookOut(r, changes...)[at]
}
