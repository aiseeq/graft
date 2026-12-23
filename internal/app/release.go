package app

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/deploy"
	"github.com/aiseeq/graft/v2/internal/envs"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/jira"
)

// EnvNow, when set (RFC 3339), is the time deploy judges windows by: for
// tests, and for rehearsing a release.
const EnvNow = "GRAFT_NOW"

func deployNow() (time.Time, error) {
	v := os.Getenv(EnvNow)
	if v == "" {
		return time.Now(), nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Time{}, fmt.Errorf("%s=%q: %w", EnvNow, v, err)
	}
	return t, nil
}

// Records graft keeps beside a target's deployed_sha file.
const (
	// withheldSuffix lists the commits a release branch reverted: the trunk
	// still has them, and the next release checks them.
	withheldSuffix = ".withheld"
)

func sibling(rec *config.DeployedSHA, suffix string) *config.DeployedSHA {
	return &config.DeployedSHA{Path: rec.Path + suffix, Sudo: rec.Sudo}
}

func (r *deployRun) readWithheld(ctx context.Context) ([]string, error) {
	out, err := r.readSHA(ctx, r.env, sibling(r.target.DeployedSHA, withheldSuffix))
	if err != nil {
		return nil, err
	}
	return strings.Fields(out), nil
}

// checkWindow refuses a target with a window outside it.
func (a *App) checkWindow(r *deployRun) error {
	w := r.target.Window
	if w == nil {
		return nil
	}
	if deploy.Open(w, r.now) {
		a.printf("release window %s is open", deploy.Describe(w))
		return nil
	}
	next := deploy.Next(w, r.now)
	hint := ""
	if h := r.cfg.Deploy.Hotfix; h != nil {
		hint = fmt.Sprintf("; a hotfix branch (%s) goes any time", strings.Join(h.Branches, ", "))
	}
	return fmt.Errorf("deploy %s: nothing was deployed: outside the release window (%s); the next one opens %s%s",
		r.name, deploy.Describe(w), next.Start.Format("Mon 02.01 15:04"), hint)
}

// checkHotfix lets a hotfix branch out: it starts from the commit the base
// target runs, and every commit names an item with the hotfix label.
func (a *App) checkHotfix(ctx context.Context, r *deployRun) error {
	h := r.cfg.Deploy.Hotfix
	refuse := func(format string, args ...any) error {
		return fmt.Errorf("deploy %s: nothing was deployed: hotfix %s: "+format, append([]any{r.name, r.branch}, args...)...)
	}
	baseSHA, err := hotfixBase(ctx, r)
	if err != nil {
		return refuse("%w", err)
	}
	commits, err := deliveredCommits(r.repo, baseSHA, r.head)
	if err != nil {
		return refuse("%w", err)
	}
	if len(commits) == 0 {
		return refuse("no commits on top of %s, which %s runs", gitx.Short(baseSHA), h.Base)
	}
	outside, items, err := unlabelled(ctx, r, commits)
	if err != nil {
		return refuse("%w", err)
	}
	r.hotfixItems = items
	if len(outside) > 0 {
		return refuse("every commit must name an item labelled %s:\n  %s", h.Label, strings.Join(outside, "\n  "))
	}
	a.printf("hotfix %s: %d commits on top of %s, which %s runs, for %s; the release window and approved_release do not apply",
		r.branch, len(commits), gitx.Short(baseSHA), h.Base, strings.Join(items, ", "))
	return nil
}

// hotfixBase reads the commit the hotfix base target runs and checks that
// HEAD starts from it.
func hotfixBase(ctx context.Context, r *deployRun) (string, error) {
	base := r.cfg.Deploy.Hotfix.Base
	baseSHA := r.prev
	if base != r.name {
		bt := r.cfg.Deploy.Targets[base]
		env, err := envs.Get(r.cfg, r.repo.Root, bt.Env)
		if err != nil {
			return "", err
		}
		if baseSHA, err = r.readSHA(ctx, env, bt.DeployedSHA); err != nil {
			return "", err
		}
	}
	if baseSHA == "" {
		return "", fmt.Errorf("%s has no deployed commit recorded to start from", base)
	}
	known, err := r.repo.RevExists(baseSHA)
	if err != nil {
		return "", err
	}
	if !known {
		return "", fmt.Errorf("%s runs %s, unknown here (git fetch?)", base, gitx.Short(baseSHA))
	}
	from, err := r.repo.IsAncestor(baseSHA, r.head)
	if err != nil {
		return "", err
	}
	if !from {
		return "", fmt.Errorf("does not start from %s, which %s runs: branch from it (git switch -c %s %s) and bring the fix over", gitx.Short(baseSHA), base, r.branch, gitx.Short(baseSHA))
	}
	return baseSHA, nil
}

// unlabelled lists the hotfix commits that name no item with the hotfix
// label, and the labelled items the others name.
func unlabelled(ctx context.Context, r *deployRun, commits []deliveredCommit) (outside, items []string, err error) {
	client, err := jiraClient()
	if err != nil {
		return nil, nil, err
	}
	return unlabelledWithClient(ctx, r, commits, client)
}

func unlabelledWithClient(ctx context.Context, r *deployRun, commits []deliveredCommit, client *jira.Client) (outside, items []string, err error) {
	h := r.cfg.Deploy.Hotfix
	keyRe := projectKeyRe(r.cfg)
	conf := r.cfg.Deploy.Targets[h.Base].ApprovedRelease
	for _, c := range commits {
		takesWork, err := isWorkRemovingRevert(r.repo, c, commits, unknownRevertTargetUsesSubject)
		if err != nil {
			return nil, nil, err
		}
		if takesWork {
			continue
		}
		keys := itemKeys(keyRe, conf, c)
		labelled, err := labelledItems(ctx, client, keys, h.Label)
		if err != nil {
			return nil, nil, err
		}
		if len(labelled) > 0 {
			for _, key := range labelled {
				if !slices.Contains(items, key) {
					items = append(items, key)
				}
			}
			continue
		}
		if conf != nil {
			ignored, _, err := shipsNothing(ctx, r.repo, r.cfg, conf, c.sha)
			if err != nil {
				return nil, nil, err
			}
			if ignored {
				continue
			}
		}
		why := "names no item"
		if len(keys) > 0 {
			why = fmt.Sprintf("%s without the label %s", strings.Join(keys, ", "), h.Label)
		}
		outside = append(outside, gitx.Short(c.sha)+" "+c.subject+": "+why)
	}
	return outside, items, nil
}

// labelledItems names every item with the label when each has it; none otherwise.
func labelledItems(ctx context.Context, client *jira.Client, keys []string, label string) ([]string, error) {
	var labelled []string
	for _, key := range keys {
		issue, err := client.Issue(ctx, key)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(issue.Labels, label) {
			return nil, nil
		} else {
			labelled = append(labelled, key)
		}
	}
	return labelled, nil
}

// checkContainsDeployed refuses a release that would take back what the
// target runs: a hotfix or a release branch not merged into the branch
// deployed now.
func (a *App) checkContainsDeployed(r *deployRun) error {
	if r.prev == "" || r.prev == r.head {
		return nil
	}
	known, err := r.repo.RevExists(r.prev)
	if err != nil || !known {
		// checkApproved reports an unknown deployed commit.
		return err
	}
	in, err := r.repo.IsAncestor(r.prev, r.head)
	if err != nil || in {
		return err
	}
	out, err := r.repo.Git("branch", "-r", "--contains", r.prev, "--format=%(refname:short)")
	if err != nil {
		return err
	}
	var merges []string
	for b := range strings.FieldsSeq(out) {
		_, name, _ := strings.Cut(b, "/")
		switch {
		case r.cfg.Deploy.IsHotfix(name):
			merges = append(merges, "git merge --no-ff "+b+"   # a hotfix: its fix must reach "+r.branch)
		case config.BranchMatches(r.cfg.Version.Build, name):
			merges = append(merges, "git merge -s ours --no-edit "+b+"   # a release branch: "+r.branch+" keeps its own code, the reverted commits stay withheld")
		}
	}
	if len(merges) == 0 {
		merges = append(merges, "no hotfix or release branch on a remote has it: find where it came from (git branch -a --contains "+gitx.Short(r.prev)+")")
	}
	subject, err := r.repo.Git("log", "-1", "--format=%s", r.prev)
	if err != nil {
		return err
	}
	return fmt.Errorf("deploy %s: nothing was deployed: %s runs %s %s, which %s lacks; merge it first, then push:\n  %s\n(a conflict in the version files: keep %s's, git checkout --ours -- %s)",
		r.name, r.name, gitx.Short(r.prev), strings.TrimSpace(subject), r.branch, strings.Join(merges, "\n  "), r.branch, strings.Join(r.cfg.VersionFiles(), " "))
}

// recordWithheld writes the commits the release branch withheld; the
// release is live by then, so a failure is returned for the exit status.
func (a *App) recordWithheld(ctx context.Context, r *deployRun) error {
	if !r.gated {
		return nil
	}
	content := strings.Join(r.withheld, "\n")
	if err := deploy.WriteDeployedSHA(ctx, r.env, sibling(r.target.DeployedSHA, withheldSuffix), content); err != nil {
		return fmt.Errorf("the withheld commits are not recorded (the next release will not check them): %s: %w", strings.Join(r.withheld, " "), err)
	}
	if len(r.withheld) > 0 {
		a.printf("%d commits withheld: the next release checks them", len(r.withheld))
	}
	return nil
}

// hotfixDone tells where a hotfix that reached its base target goes next.
func (a *App) hotfixDone(r *deployRun) {
	if !r.hotfix || r.name != r.cfg.Deploy.Hotfix.Base {
		return
	}
	a.printf("hotfix %[1]s is on %[2]s; merge it into the trunk and into an open release branch before the next release, which refuses until then:\n  git switch <branch> && git pull --ff-only %[3]s <branch> && git merge --no-ff %[3]s/%[1]s\n  (a conflict in the version files: keep the branch's own, git checkout --ours -- %[4]s)",
		r.branch, r.name, r.cfg.Deploy.Remote, strings.Join(r.cfg.VersionFiles(), " "))
}
