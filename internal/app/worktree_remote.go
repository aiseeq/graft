package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/execx"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

// openPRsLimit is how many open pull requests gh is asked for: an answer that
// long may lack some.
const openPRsLimit = 1000

// openPRsTimeout bounds one question about the open pull requests of a remote.
const openPRsTimeout = 30 * time.Second

// openPRs are the branches the open pull requests of a remote come from and
// go to, or why they are not known.
type openPRs struct {
	branches map[string]bool
	err      error
}

// outsideCommit is a commit of a branch the trunk does not reach.
type outsideCommit struct {
	sha, author string
	merge       bool
}

// remoteByContent tells whether the branch at sha of a remote, which is no
// ancestor of the remote's live trunk at trunkSHA, may go from the remote: all
// of its work is in that trunk under other hashes, and it is the user's own.
// Whatever it cannot tell keeps the branch. The line to report is empty for a
// branch that may go.
func (c *cleaner) remoteByContent(remote, name, sha, trunkSHA string) (kind, why string, err error) {
	trunk := remote + "/" + c.trunkBranch()
	settings, err := c.cleanSettings()
	if err != nil {
		return "", "", err
	}
	if len(settings.Authors) == 0 {
		return "unmerged", "not an ancestor of " + trunk + "; kept on " + remote, nil
	}
	if protectedBranch(name) {
		return "kept", "release and hotfix branches go only as ancestors of " + trunk, nil
	}
	if c.deleting != name {
		// What graft left here has its copy there.
		if exists, err := c.repo.RefExists("refs/heads/" + name); err != nil || exists {
			return "kept", "the local branch " + name + " is still here", err
		}
	}
	commits, err := c.outsideCommits(trunkSHA, sha)
	if err != nil {
		return "", "", err
	}
	if foreign, ok := foreignCommit(commits, settings.Authors); ok {
		return "kept", "commit " + foreign.sha[:12] + " is not by an author of worktree_clean.authors", nil
	}
	shas := make([]string, 0, len(commits))
	for _, commit := range commits {
		if commit.merge {
			return "unmerged", "merge commit " + commit.sha[:12] + " is not in " + trunk + "; kept on " + remote, nil
		}
		shas = append(shas, commit.sha)
	}
	if err := c.readPatchIDs(shas); err != nil {
		return "", "", err
	}
	v, handled, err := c.remotePatchVerdict(remote, trunkSHA, trunk, sha, shas)
	if err != nil {
		return "", "", err
	}
	if handled {
		return v.kind, v.why, nil
	}
	prs := c.openPRsOf(remote)
	if prs.err != nil {
		return "kept", fmt.Sprintf("in %s by content, but the open pull requests of %s are not known: %v", trunk, remote, prs.err), nil
	}
	if prs.branches[name] {
		return "kept", "in " + trunk + " by content, but an open pull request comes from it or goes to it", nil
	}
	return "", "", nil
}

// foreignMergedBranch tells whether a merged branch of a remote is another
// person's to remove: its last commit is by none of the user's authors, and it
// is no copy of a local branch that goes. Without authors nobody is told apart.
func (c *cleaner) foreignMergedBranch(name, sha string) (bool, error) {
	settings, err := c.cleanSettings()
	if err != nil || len(settings.Authors) == 0 || c.deleting == name {
		return false, err
	}
	author, err := c.remoteGit("-c", "log.showSignature=false", "log", "-1", "--no-mailmap", "--format=%ae", sha)
	if err != nil {
		return false, err
	}
	_, foreign := foreignCommit([]outsideCommit{{sha: sha, author: strings.TrimSpace(author)}}, settings.Authors)
	return foreign, nil
}

func (c *cleaner) remotePatchVerdict(remote, trunkSHA, trunk, sha string, shas []string) (verdict, bool, error) {
	for _, s := range shas {
		if c.patchIDs[s] == "" {
			return verdict{kind: "check", why: "commit " + s[:12] + " changes nothing but version files, go.mod and go.sum; kept on " + remote}, true, nil
		}
	}
	v, err := c.verdictIn(trunkSHA, trunk, sha, true)
	if err != nil || v.merged {
		return v, false, err
	}
	if v.versionCompareError {
		return v, true, nil
	}
	missing, err := c.patchesMissing(trunkSHA, sha, shas)
	if err != nil {
		return verdict{}, false, err
	}
	if len(missing) > 0 {
		v.why = fmt.Sprintf("%s; %s not there as a patch; kept on %s", v.why, plural(len(missing), "commit"), remote)
		return v, true, nil
	}
	if len(v.versionChanges) > 0 {
		v.why += "; non-version content remains in " + v.versionChanges[0] + "; kept on " + remote
		return v, true, nil
	}
	why, missingRequire, err := c.missingGoModChanges(trunkSHA, sha)
	if err != nil { //nolint:error-masking // A go.mod parse failure is a conservative kept check for this branch.
		v.kind, v.why = "check", "cannot compare go.mod: "+err.Error()+"; kept on "+remote
		return v, true, nil
	}
	if missingRequire {
		v.kind, v.why = "check", why+"; kept on "+remote
		return v, true, nil
	}
	return v, false, nil
}

// movedSince reports, with its line, whether the branch or the trunk of the
// remote has moved from the revisions its content was checked at: that check
// is a long one.
func (c *cleaner) movedSince(remote, name, sha, trunkSHA string) (bool, error) {
	nowSHA, nowTrunk, ok, err := c.remoteBranchCandidate(remote, name, c.trunkBranch())
	if err != nil || ok && nowSHA == sha && nowTrunk == trunkSHA {
		return false, err
	}
	c.line("kept", remote+"/"+name, "it or "+remote+"/"+c.trunkBranch()+" moved during the check")
	return true, nil
}

// protectedBranch: a release or a hotfix branch goes by no content rule.
func protectedBranch(name string) bool {
	return strings.HasPrefix(name, "release/") || strings.HasPrefix(name, "hotfix/")
}

func (c *cleaner) cleanSettings() (userconfig.WorktreeClean, error) {
	if c.settings != nil {
		return *c.settings, nil
	}
	settings, err := loadCleanSettings()
	if err != nil {
		return userconfig.WorktreeClean{}, err
	}
	c.settings = &settings
	return settings, nil
}

// loadCleanSettings reads the user's cleaning settings, none without a config.
func loadCleanSettings() (userconfig.WorktreeClean, error) {
	cfg, _, err := userconfig.Load()
	if errors.Is(err, userconfig.ErrNotFound) {
		return userconfig.WorktreeClean{}, nil
	}
	if err != nil {
		return userconfig.WorktreeClean{}, err
	}
	return cfg.WorktreeClean, nil
}

// outsideCommits are the commits of rev that trunk does not reach, by the
// author they were written by: neither the committer nor a mailmap counts.
func (c *cleaner) outsideCommits(trunk, rev string) ([]outsideCommit, error) {
	out, err := c.remoteGit("-c", "log.showSignature=false", "log", "--no-mailmap", "--format=%H%x00%ae%x00%P", trunk+".."+rev)
	if err != nil {
		return nil, err
	}
	var commits []outsideCommit
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, "\x00")
		if len(f) != 3 || len(f[0]) < 12 {
			return nil, fmt.Errorf("git log: unexpected line %q", line)
		}
		commits = append(commits, outsideCommit{sha: f[0], author: f[1], merge: strings.Contains(f[2], " ")})
	}
	return commits, nil
}

// foreignCommit is the first of commits whose author is none of authors.
func foreignCommit(commits []outsideCommit, authors []string) (outsideCommit, bool) {
	own := make(map[string]bool, len(authors))
	for _, a := range authors {
		own[strings.ToLower(a)] = true
	}
	for _, commit := range commits {
		if !own[strings.ToLower(commit.author)] {
			return commit, true
		}
	}
	return outsideCommit{}, false
}

// patchesMissing are those of the commits shas of rev whose patch no commit
// of trunk after their merge base has.
func (c *cleaner) patchesMissing(trunk, rev string, shas []string) ([]string, error) {
	out, err := c.remoteGit("merge-base", trunk, rev)
	if gitx.ExitCode(err) == 1 {
		return shas, nil // no common history
	}
	if err != nil {
		return nil, err
	}
	if err := c.readPatchIDs(shas); err != nil {
		return nil, err
	}
	out, err = c.remoteGit("rev-list", "--no-merges", strings.TrimSpace(out)+".."+trunk)
	if err != nil {
		return nil, err
	}
	inTrunk := strings.Fields(out)
	if err := c.readPatchIDs(inTrunk); err != nil {
		return nil, err
	}
	ids := make(map[string]bool, len(inTrunk))
	for _, s := range inTrunk {
		if id := c.patchIDs[s]; id != "" {
			ids[id] = true
		}
	}
	var missing []string
	for _, s := range shas {
		id := c.patchIDs[s]
		if id == "" || !ids[id] {
			missing = append(missing, s)
		}
	}
	return missing, nil
}

// readPatchIDs reads into c.patchIDs the patch ids of those of commits not
// read yet, in one run of git whatever their number; "" is a commit that
// changes nothing but the files left aside: the version files graft bumps,
// go.mod and go.sum. Whitespace counts, and binary files count by their blobs.
func (c *cleaner) readPatchIDs(commits []string) error {
	if c.patchIDs == nil {
		c.patchIDs = map[string]string{}
	}
	var unread []string
	for _, s := range commits {
		if _, ok := c.patchIDs[s]; !ok {
			unread = append(unread, s)
		}
	}
	if len(unread) == 0 {
		return nil
	}
	exclude := slices.Clone(c.exclude)
	for file := range c.versionTargets {
		exclude = append(exclude, ":(top,exclude,literal)"+file)
	}
	ids, err := patchIDsOf(c.ctx, c.repo, unread, 3, exclude)
	if err != nil {
		return err
	}
	maps.Copy(c.patchIDs, ids)
	return nil
}

// patchIDsOf reads the patch ids of commits, "" for one that changes nothing
// but go.mod, go.sum and the pathspecs exclude; around is how many lines
// around a change count.
func patchIDsOf(ctx context.Context, repo *gitx.Repo, commits []string, around int, exclude []string) (map[string]string, error) {
	args := []string{"diff-tree", "--stdin", "-r", "-p", "--root", fmt.Sprintf("-U%d", around), "--full-index", "--no-ext-diff", "--no-textconv",
		"--no-color", "--no-renames", "--ignore-submodules=none", "--src-prefix=a/", "--dst-prefix=b/", "--",
		".", ":(top,glob,exclude)**/go.mod", ":(top,glob,exclude)**/go.sum"}
	args = append(args, exclude...)
	diff, err := execx.CommandContext(ctx, execx.ShortGrace, "git", args...)
	if err != nil {
		return nil, err
	}
	patchID, err := execx.CommandContext(ctx, execx.ShortGrace, "git", "patch-id", "--verbatim")
	if err != nil {
		return nil, err
	}
	var diffErr, idErr, out bytes.Buffer
	diff.Dir, patchID.Dir = repo.Root, repo.Root
	diff.Env = append(diff.Environ(), "GIT_NO_REPLACE_OBJECTS=1")
	diff.Stdin = strings.NewReader(strings.Join(commits, "\n") + "\n")
	diff.Stderr, patchID.Stderr, patchID.Stdout = &diffErr, &idErr, &out
	if err := pipeCommands(diff, patchID); err != nil {
		return nil, fmt.Errorf("patch ids: %w: %s", err, strings.TrimSpace(diffErr.String()+idErr.String()))
	}
	ids := map[string]string{}
	for _, s := range commits {
		ids[s] = ""
	}
	for line := range strings.SplitSeq(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		id, commit, ok := strings.Cut(line, " ")
		if _, asked := ids[commit]; !ok || !asked {
			return nil, fmt.Errorf("git patch-id: unexpected line %q", line)
		}
		ids[commit] = id
	}
	return ids, nil
}

// pipeCommands runs from and to with the output of from as the input of to.
func pipeCommands(from, to *exec.Cmd) error {
	pipe, err := from.StdoutPipe()
	if err != nil {
		return fmt.Errorf("reading its output: %w", err)
	}
	to.Stdin = pipe
	if err := from.Start(); err != nil {
		return fmt.Errorf("starting it: %w", err)
	}
	toErr := to.Run()
	// With to gone nothing reads the pipe: from ends on its next write.
	closeErr := pipe.Close()
	return errors.Join(from.Wait(), toErr, closeErr)
}

// openPRsOf asks once a run which branches open pull requests of the remote
// use.
func (c *cleaner) openPRsOf(remote string) openPRs {
	if prs, ok := c.remotePRs[remote]; ok {
		return prs
	}
	if c.remotePRs == nil {
		c.remotePRs = map[string]openPRs{}
	}
	branches, err := c.askOpenPRs(remote)
	prs := openPRs{branches: branches, err: err}
	c.remotePRs[remote] = prs
	return prs
}

// askOpenPRs asks the host of every push URL of the remote: that is where the
// branch is deleted. A local path has no pull requests.
func (c *cleaner) askOpenPRs(remote string) (map[string]bool, error) {
	urls, err := c.repo.Git("remote", "get-url", "--push", "--all", remote)
	if err != nil {
		return nil, err
	}
	branches := map[string]bool{}
	for url := range strings.SplitSeq(strings.TrimSpace(urls), "\n") {
		if localURL(url) {
			continue
		}
		host, path, _ := strings.Cut(userconfig.NormalizeRemote(url), "/")
		path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
		var names []string
		if host == "github.com" {
			names, err = c.askGitHubPRs(path)
		} else {
			names, err = c.askConfiguredPRs(host, path)
		}
		if err != nil {
			return nil, err
		}
		for _, n := range names {
			branches[n] = true
		}
	}
	return branches, nil
}

// localURL reports whether a remote URL is a path of this machine: git takes
// for a host what stands before a colon with no slash before it.
func localURL(url string) bool {
	if scheme, _, ok := strings.Cut(url, "://"); ok {
		return strings.EqualFold(scheme, "file")
	}
	host, _, ok := strings.Cut(url, ":")
	return !ok || strings.Contains(host, "/")
}

// askGitHubPRs are the head and base branches of the open pull requests of a
// GitHub repository. A pull request of a fork is open in its parent, where
// this does not look: the branches of a fork are not known.
func (c *cleaner) askGitHubPRs(path string) ([]string, error) {
	repo := "github.com/" + path
	out, err := c.ask("gh", "repo", "view", repo, "--json", "isFork")
	if err != nil {
		return nil, err
	}
	var view struct {
		IsFork *bool `json:"isFork"`
	}
	if err := json.Unmarshal([]byte(out), &view); err != nil {
		return nil, fmt.Errorf("gh repo view: %w", err)
	}
	if view.IsFork == nil || *view.IsFork {
		return nil, fmt.Errorf("%s is a fork, its pull requests may be open in its parent", repo)
	}
	out, err = c.ask("gh", "pr", "list", "--repo", repo, "--state", "open", "--limit", fmt.Sprint(openPRsLimit), "--json", "headRefName,baseRefName")
	if err != nil {
		return nil, err
	}
	var list []struct {
		Head string `json:"headRefName"`
		Base string `json:"baseRefName"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, fmt.Errorf("gh pr list: %w", err)
	}
	if len(list) >= openPRsLimit {
		return nil, fmt.Errorf("gh pr list: %d open pull requests, the list may be cut", len(list))
	}
	var names []string
	for _, pr := range list {
		if pr.Head == "" || pr.Base == "" {
			return nil, errors.New("gh pr list: a pull request without its branches")
		}
		names = append(names, pr.Head, pr.Base)
	}
	return names, nil
}

// askConfiguredPRs runs the command of worktree_clean.open_prs for host.
func (c *cleaner) askConfiguredPRs(host, path string) ([]string, error) {
	settings, err := c.cleanSettings()
	if err != nil {
		return nil, err
	}
	for _, o := range settings.OpenPRs {
		if !strings.EqualFold(o.Host, host) {
			continue
		}
		i := strings.LastIndex(path, "/")
		if i <= 0 || i == len(path)-1 {
			return nil, fmt.Errorf("%s: %q is no owner and repository", host, path)
		}
		fill := strings.NewReplacer("{owner}", path[:i], "{repo}", path[i+1:])
		args := make([]string, len(o.Run))
		for i, a := range o.Run {
			args[i] = fill.Replace(a)
		}
		out, err := c.ask(args[0], args[1:]...)
		if err != nil {
			return nil, err
		}
		var names []string
		for n := range strings.SplitSeq(out, "\n") {
			if n = strings.TrimSpace(n); n != "" {
				names = append(names, n)
			}
		}
		return names, nil
	}
	return nil, fmt.Errorf("no worktree_clean.open_prs command for %s in the user config", host)
}

func (c *cleaner) ask(executable string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(c.ctx, openPRsTimeout)
	defer cancel()
	stdout, stderr, err := execx.Run(ctx, c.repo.Root, executable, nil, args...)
	if err != nil {
		line, _, _ := strings.Cut(strings.TrimSpace(stderr), "\n")
		return "", fmt.Errorf("%s: %w: %s", executable, err, line)
	}
	return stdout, nil
}
