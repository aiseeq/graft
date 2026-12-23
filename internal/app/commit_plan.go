package app

import (
	"fmt"
	"slices"
	"strings"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/message"
	"github.com/aiseeq/graft/v2/internal/version"
)

// This file is what graft commit decides, apart from what it reads: a function
// here takes facts and gives the plan, the refusal or the note, and starts no
// process. Its callers in commit.go read the facts and act on the answer.

// commitRequest is a commit as its user asked for it.
type commitRequest struct {
	message    string
	level      version.Level
	allowEmpty bool
}

// commitFacts is what the plan of a commit needs to know of the repository.
// A reader runs only when the plan comes to it, so a commit refused earlier,
// or one that needs no such fact, does not pay for it or fail on it.
type commitFacts struct {
	branch  string
	remotes []string
	// merge is a merge in progress with no conflict left.
	merge bool
	clean bool
	bump  bumpFacts
	// takesWork says whether a commit with this message only takes work out.
	takesWork func(msg string) (bool, error)
}

// bumpFacts are the readers a version bump needs.
type bumpFacts struct {
	current func() (version.Semver, error)
	tagged  func(tag string) (bool, error)
}

// checkCommitRequest refuses a message or a level the settings do not allow;
// userConventional is commit.conventional of the user config.
func checkCommitRequest(cfg *config.Config, userConventional bool, req commitRequest) error {
	conventional, source := userConventional, "user config commit.conventional"
	if cfg.Commit.Conventional != nil {
		conventional, source = *cfg.Commit.Conventional, "project .graft.yaml commit.conventional"
	}
	if conventional {
		if err := message.CheckConventionalSource(req.message, source); err != nil {
			return err
		}
	}
	if req.level != version.Patch && cfg.Version.Mode != config.ModeFile {
		return fmt.Errorf("--%s needs version.mode %s; with %s, versions come from graft release", req.level, config.ModeFile, cfg.Version.Mode)
	}
	return nil
}

// decideCommit is the plan of a commit: whether there is one to make, its
// version, its message with the work item key and the Smart Commit token in it.
func decideCommit(cfg *config.Config, facts commitFacts, req commitRequest) (commitPlan, error) {
	// --allow-empty only changes the clean-tree case. If there is work to
	// commit, prepare the ordinary version bump and gate plan.
	emptyOK := req.allowEmpty && facts.clean
	if facts.clean && !facts.merge && !emptyOK {
		return commitPlan{}, errNothingToCommit
	}
	bump := bumpPlan{cfg: cfg.Version}
	if !emptyOK {
		var err error
		if bump, err = decideBump(cfg.Version, facts.branch, req.level, facts.bump); err != nil {
			return commitPlan{}, err
		}
	}
	msg := req.message
	if cfg.Ticket != nil && !config.BranchMatches(cfg.Ticket.Skip, facts.branch) {
		msg = message.WithKey(msg, message.BranchKey(facts.branch, cfg.Ticket.Regexp))
	}
	var smartCommit string
	if cfg.Ticket != nil {
		takesWork, err := facts.takesWork(msg)
		if err != nil {
			return commitPlan{}, err
		}
		if !takesWork && cfg.Ticket.Regexp != nil && len(message.WordKeys(msg, cfg.Ticket.Regexp)) > 0 {
			smartCommit = smartCommitToken(msg)
		}
	}
	return commitPlan{branch: facts.branch, remotes: facts.remotes, message: msg, bump: bump, allowEmpty: emptyOK, smartCommit: smartCommit}, nil
}

// decideBump is the version change a commit on branch makes.
func decideBump(cfg config.Version, branch string, level version.Level, facts bumpFacts) (bumpPlan, error) {
	plan := bumpPlan{cfg: cfg}
	if cfg.Mode != config.ModeFile {
		return plan, nil
	}
	if config.BranchMatches(cfg.Skip, branch) {
		if level != version.Patch {
			return plan, fmt.Errorf("--%s on %s: version.skip_branches leaves the version alone there; use graft release --%s on the branch the work is merged into", level, branch, level)
		}
		plan.skipped = branch
		return plan, nil
	}
	current, err := facts.current()
	if err != nil {
		return plan, fmt.Errorf("reading the version: %w", err)
	}
	var next version.Semver
	switch {
	case config.BranchMatches(cfg.Build, branch):
		if level != version.Patch {
			return plan, fmt.Errorf("--%s on %s: version.build_branches count builds in the fourth part there; bump on the trunk", level, branch)
		}
		next = current.BumpBuild()
	case current.Build > 0:
		return plan, fmt.Errorf("%s is %s, a build_branches version, on %s: a merge took it from a hotfix or release branch; put back the version %s had before the merge", cfg.File, current, branch, branch)
	default:
		next = current.Bump(level)
	}
	plan.next, plan.current = &next, current
	if cfg.TagOnCommit {
		plan.tag = cfg.TagPrefix + next.String()
		exists, err := facts.tagged(plan.tag)
		if err != nil {
			return plan, err
		}
		if exists {
			return plan, fmt.Errorf("tag %s already exists: the version file is behind the tags", plan.tag)
		}
	}
	return plan, nil
}

// decideTicketNote is what ticket.required says of a commit that names no work
// item, "" when it names one or needs none: a revert and a commit that changes
// only files that ship nothing. changed lists the commit's files; the readers
// run only for a message without a key.
func decideTicketNote(cfg *config.Config, msg string, releaseVersion bool, takesWork func(msg string) (bool, error), changed func() ([]string, error)) (string, error) {
	if !cfg.Ticket.Required || hasTicketKey(cfg, msg) {
		return "", nil
	}
	reverts, err := takesWork(msg)
	if err != nil || reverts {
		return "", err
	}
	files, err := changed()
	if err != nil {
		return "", err
	}
	content, versionOnly := contentFiles(cfg, files, releaseVersion)
	if cfg.ShipsNothing(content) || versionOnly {
		return "", nil
	}
	note := fmt.Sprintf("the commit names no work item (ticket.required): put a key matching %s in the message or commit from a branch named for the item; only a revert and changes ignored by every approved_release target need none", cfg.Ticket.Pattern)
	if hint := strings.TrimSpace(cfg.Ticket.Hint); hint != "" {
		note += "\n" + hint
	}
	return note, nil
}

// contentFiles leaves the version files out of a commit's files; versionOnly
// says that the release's own version commit changes nothing else.
func contentFiles(cfg *config.Config, files []string, releaseVersion bool) (content []string, versionOnly bool) {
	versionFiles := make(map[string]bool)
	for _, target := range version.Targets(cfg.Version) {
		versionFiles[target.Path] = true
	}
	content = slices.DeleteFunc(slices.Clone(files), func(path string) bool { return versionFiles[path] })
	return content, releaseVersion && len(files) > 0 && len(content) == 0
}

// versionNote is the warning of a project with no version, "" for one that has
// it: mode none without a reason for it, or git-tag mode before its first
// version tag; tagged says whether HEAD has one.
func versionNote(cfg config.Version, tagged func() (bool, error)) string {
	switch cfg.Mode {
	case config.ModeNone:
		if strings.TrimSpace(cfg.Reason) == "" {
			return fmt.Sprintf("the project has no version (version.mode %s): pick %s or %s, or say why in version.reason", config.ModeNone, config.ModeGitTag, config.ModeFile)
		}
	case config.ModeGitTag:
		found, err := tagged()
		switch {
		case err != nil:
			// A warning only: the tags it cannot read are graft release's
			// to refuse, not the commit's.
			return fmt.Sprintf("cannot tell the project's version from its %s* tags: %v", cfg.TagPrefix, err)
		case !found:
			return fmt.Sprintf("the project has no version yet: no %s* version tag reachable from HEAD; graft release tags the first, %s%s", cfg.TagPrefix, cfg.TagPrefix, InitialRelease)
		}
	}
	return ""
}

// firstCommitNote names the author a first commit without a remote gets. set
// says whether git has a user.email at all, err that it could not be read.
func firstCommitNote(email string, set bool, err error) string {
	identity := "user.email is not set"
	switch {
	case err != nil:
		identity = fmt.Sprintf("user.email could not be read (%v)", err)
	case set && strings.TrimSpace(email) == "":
		identity = "user.email is set but empty"
	case set:
		identity = "user.email is " + strings.TrimSpace(email)
	}
	return "no remote is configured; Git can choose the author email based on a remote URL. For this commit, " + identity + ". If that is wrong, add a remote and run graft amend --reset-author."
}

// newFilesNote names the files a commit adds, the first five of many, "" for
// none.
func newFilesNote(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	const limit = 5
	shown := make([]string, 0, limit)
	for _, path := range paths[:min(len(paths), limit)] {
		shown = append(shown, oneLinePath(path))
	}
	if len(paths) > limit {
		return fmt.Sprintf("commit adds %d new files (first %d): %s", len(paths), limit, strings.Join(shown, ", "))
	}
	return "commit adds new files: " + strings.Join(shown, ", ")
}
