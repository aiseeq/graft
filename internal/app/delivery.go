package app

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/aiseeq/graft/v2/internal/gitx"
)

// A subtask with no commits can follow its parent. One whose work was
// withheld, quiet or taken out cannot. A hold needs positive evidence.
type deliveryState uint8

const (
	noWork deliveryState = iota
	workWithheld
	workQuiet
	workReverted
	workPresent
)

// targetDelivery is shared by all decisions on one deployed revision and
// withheld marker. An unsuccessful query must never look like noWork.
type targetDelivery struct {
	run   *deployRun
	state map[string]deliveryState
	err   error
}

func deliveryAt(r *deployRun, head string, withheld []string) *targetDelivery {
	snapshot := *r
	snapshot.prev, snapshot.head, snapshot.withheld = "", head, withheld
	return &targetDelivery{run: &snapshot, state: map[string]deliveryState{}}
}

func (d *targetDelivery) check(keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	if d.err != nil || d.run.head == "" {
		return d.err
	}
	wanted := map[string]deliveryState{}
	for _, key := range keys {
		if _, ok := d.state[key]; !ok {
			wanted[key] = noWork
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	commits, err := d.candidates(wanted)
	if err == nil {
		err = classifyDelivery(d.run, commits, wanted)
	}
	if err != nil {
		d.err = fmt.Errorf("checking delivered work on %s: %w", d.run.name, err)
		return d.err
	}
	maps.Copy(d.state, wanted)
	return nil
}

// Git filters for the whole batch. Reverts can omit the key entirely,
// including when they restore a commit with a key only in its body.
// workKeys below still decides whether each match is work or a reference.
func (d *targetDelivery) candidates(wanted map[string]deliveryState) ([]deliveredCommit, error) {
	r := d.run
	args := []string{"--fixed-strings", "--grep=This reverts commit "}
	for _, key := range slices.Sorted(maps.Keys(wanted)) {
		args = append(args, "--grep="+key)
	}
	commits, err := logCommits(r.repo, append(args, r.head)...)
	if err != nil {
		return nil, err
	}
	if conf := r.target.ApprovedRelease; conf != nil {
		for sha, at := range conf.Attributed {
			if _, ok := wanted[at.Item]; !ok {
				continue
			}
			onTarget, err := r.repo.IsAncestor(sha, r.head)
			if err != nil {
				return nil, err
			}
			if onTarget {
				c, err := oneCommit(r.repo, sha)
				if err != nil {
					return nil, err
				}
				commits = append(commits, c)
			}
		}
	}
	return commits, nil
}

// classifyDelivery applies the same precedence to a release range and to a
// targeted history query. An empty result map asks for all keys in the range.
func classifyDelivery(r *deployRun, commits []deliveredCommit, result map[string]deliveryState) error {
	all := len(result) == 0
	undone, err := undoneBy(r.repo, commits)
	if err != nil {
		return err
	}
	keyRe := projectKeyRe(r.cfg)
	var merges []deliveredCommit
	for _, c := range commits {
		state := workPresent
		switch {
		case slices.Contains(r.withheld, c.sha) || withholds(c.body, r.withheld):
			state = workWithheld
		case undone(c):
			state = workReverted
		case c.merge:
			merges = append(merges, c)
			continue
		case isQuiet(c):
			state = workQuiet
		}
		for _, key := range workKeys(keyRe, r.target.ApprovedRelease, c) {
			if old, ok := result[key]; (all || ok) && state > old {
				result[key] = state
			}
		}
	}
	// Only a key without evidence from the branch's own commits needs
	// the merge inspected. Unrelated merges cost no additional Git calls.
	for _, c := range merges {
		keys := workKeys(keyRe, r.target.ApprovedRelease, c)
		keys = slices.DeleteFunc(keys, func(key string) bool {
			state, ok := result[key]
			return !all && !ok || state != noWork
		})
		if len(keys) == 0 {
			continue
		}
		changes, err := mergeChanges(r, c, undone)
		if err != nil {
			return err
		}
		for _, key := range keys {
			result[key] = workQuiet
			if changes {
				result[key] = workPresent
			}
		}
	}
	return nil
}

func hasRevertSubject(c deliveredCommit) bool {
	return isRevert(c.subject) || strings.HasPrefix(c.subject, `Reapply "`) || strings.HasPrefix(c.subject, `Revert "`)
}

// A release may contain only the return, with the removal and the original
// on the other side of prev. Include the linked commits so their cancellation
// and their work keys are decided the same way as in a target query.
func withRevertTargets(repo *gitx.Repo, commits []deliveredCommit) ([]deliveredCommit, error) {
	seen := map[string]bool{}
	for _, c := range commits {
		seen[c.sha] = true
	}
	for i := 0; i < len(commits); i++ {
		c := commits[i]
		if !hasRevertSubject(c) {
			continue
		}
		for _, m := range revertsRe.FindAllStringSubmatch(c.body, -1) {
			if seen[m[1]] {
				continue
			}
			target, err := oneCommit(repo, m[1])
			if err != nil {
				return nil, fmt.Errorf("%s reverts %s: %w", gitx.Short(c.sha), m[1], err)
			}
			if !seen[target.sha] {
				seen[target.sha] = true
				commits = append(commits, target)
			}
		}
	}
	return commits, nil
}

// revertLinks resolves abbreviated IDs and checks for missing objects in
// one Git process, including targets outside the range or with no key.
func revertLinks(repo *gitx.Repo, commits []deliveredCommit) (map[string][]string, error) {
	var refs, sources []string
	for _, c := range commits {
		if !hasRevertSubject(c) {
			continue
		}
		for _, m := range revertsRe.FindAllStringSubmatch(c.body, -1) {
			refs = append(refs, m[1])
			sources = append(sources, c.sha)
		}
	}
	if len(refs) == 0 {
		return nil, nil
	}
	out, err := repo.GitInput(strings.NewReader(strings.Join(refs, "\n")+"\n"), nil, "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != len(refs) {
		return nil, fmt.Errorf("git cat-file returned %d results for %d revert targets", len(lines), len(refs))
	}
	links := map[string][]string{}
	for i, line := range lines {
		sha, ok := strings.CutSuffix(line, " commit")
		if !ok {
			return nil, fmt.Errorf("%s reverts %s, which is unknown here (git fetch?)", gitx.Short(sources[i]), refs[i])
		}
		links[sha] = append(links[sha], sources[i])
	}
	return links, nil
}

// Only an active revert cancels its target. Evaluate from the newest
// reversal down each chain, independently of log order and commit dates.
func undoneBy(repo *gitx.Repo, commits []deliveredCommit) (func(deliveredCommit) bool, error) {
	links, err := revertLinks(repo, commits)
	if err != nil {
		return nil, err
	}
	cancelled := map[string]bool{}
	visiting := map[string]bool{}
	var visit func(string) error
	visit = func(sha string) error {
		if _, ok := cancelled[sha]; ok {
			return nil
		}
		if visiting[sha] {
			return fmt.Errorf("cyclic revert at %s", gitx.Short(sha))
		}
		visiting[sha] = true
		removed := false
		for _, by := range links[sha] {
			if err := visit(by); err != nil {
				return err
			}
			if !cancelled[by] {
				removed = true
			}
		}
		cancelled[sha] = removed
		visiting[sha] = false
		return nil
	}
	for sha := range links {
		if err := visit(sha); err != nil {
			return nil, err
		}
	}
	restoring := map[string]bool{}
	for _, c := range commits {
		if isRevert(c.subject) {
			for _, by := range links[c.sha] {
				restoring[by] = true
			}
		}
	}
	return func(c deliveredCommit) bool {
		return cancelled[c.sha] || isRevert(c.subject) && !restoring[c.sha]
	}, nil
}
