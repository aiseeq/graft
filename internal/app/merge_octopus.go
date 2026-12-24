package app

import (
	"context"
	"fmt"

	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/hooks"
)

// checkMergesCanPush says before the gate what the pre-push leak check would
// say after it: a merge of the branch with more than two parents stops the
// push. The primary remote's refusal ends the merge; a mirror's is a warning,
// since the primary takes the result without it.
func (s *mergeState) checkMergesCanPush() error {
	for _, remote := range s.pushTo {
		refusal := s.mergeRefusedByPush(remote, s.R)
		if refusal == nil {
			continue
		}
		if remote == s.primary {
			return refusal
		}
		s.a.warn("%v", refusal)
	}
	return nil
}

// checkMergeModeCanPush runs before the commits of a branch are replayed: a
// merge commit among them stops that with the advice to use --mode merge,
// which is wrong for a branch whose push would be refused there.
func (s *mergeState) checkMergeModeCanPush() error {
	if s.noRemotes {
		return nil
	}
	refusal := s.mergeRefusedByPush(s.primary, s.F)
	if refusal == nil {
		return nil
	}
	// --mode merge pushes nothing when the trunk has the content already. The
	// replay fails on the merge commit whatever this leaves in the work tree.
	if s.buildMergeCandidate() == nil {
		same, err := mergeTreesEqual(s.w, s.A, "HEAD")
		if err != nil {
			return err
		}
		if same {
			return errSourceHasMerge
		}
	}
	return refusal
}

// mergeRefusedByPush returns the refusal that a push of rev to the remote's
// trunk would meet because of a merge commit of the branch, nil if none. When
// it cannot tell, it warns and leaves the answer to the push.
func (s *mergeState) mergeRefusedByPush(remote, rev string) error {
	refusal, err := s.a.unpushableMerge(s.ctx, s.repo, remote, s.A, rev)
	if err != nil {
		s.a.warn("cannot tell before the gate whether the push to %s takes the branch's merge commits: %v", remote, err)
		return nil
	}
	if refusal == nil {
		return nil
	}
	return fmt.Errorf("the push to %s would be refused: %w; rebuild the branch and merge its branches one at a time, each with its own git merge", remote, refusal)
}

// unpushableMerge asks the pre-push check about the merges in trunk..rev only:
// a mirror may lack some of the trunk's own.
func (a *App) unpushableMerge(ctx context.Context, repo *gitx.Repo, remote, trunk, rev string) (refusal, err error) {
	entries, err := pushedCommits(repo, rev+"\n", []string{trunk}, "", nil)
	if err != nil {
		return nil, err
	}
	suspects := map[string]bool{}
	for _, entry := range entries {
		if unscannableMerge(entry) != nil {
			suspects[entry] = true
		}
	}
	// Most branches end here, before anything asks the remote.
	if len(suspects) == 0 {
		return nil, nil
	}
	active, err := hooks.PrePushActive(repo)
	if err != nil || !active {
		return nil, err
	}
	urls, err := remotePushURLs(repo, remote)
	if err != nil {
		return nil, err
	}
	for _, url := range urls {
		_, checked, err := a.pushLeakSettings(ctx, url)
		if err != nil {
			return nil, err
		}
		if !checked {
			continue
		}
		commits, _, err := unpublishedObjects(repo, url, pushRefs{local: []string{rev}})
		if err != nil {
			return nil, err
		}
		for _, entry := range commits {
			if suspects[entry] {
				return unscannableMerge(entry), nil
			}
		}
	}
	return nil, nil
}
