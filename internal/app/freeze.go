package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/deploy"
	"github.com/aiseeq/graft/v2/internal/envs"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/jira"
)

type activeFreeze struct {
	target, name, version, branch, tag string
	versionIDs                         []string
	time                               time.Time
	config                             *config.DeployTarget
	// anchored: the frozen version anchors the outside_version entries naming
	// it (approvalGate.outsideAnchor) in this check.
	anchored bool
}

type remoteTag struct{ sha, remote string }

type freezeRefusalError struct{ error }

var freezeTagPart = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
var errNoActiveFreeze = errors.New("no active freeze")

type localFreezeLogError struct {
	tag string
	err error
}

func (e *localFreezeLogError) Error() string {
	return fmt.Sprintf("freeze journal tag %s is local: %v", e.tag, e.err)
}
func (e *localFreezeLogError) Unwrap() error { return e.err }

const freezeLogClockSkew = 2 * time.Minute

func freezeLogIsCurrent(tagTime, freezeTime time.Time) bool {
	return !tagTime.Before(freezeTime.Add(-freezeLogClockSkew))
}

func freezeSlug(s string) string { return strings.Trim(freezeTagPart.ReplaceAllString(s, "_"), "_.-") }

func parseRemoteTags(out, remote string) map[string]remoteTag {
	tags := map[string]remoteTag{}
	for line := range strings.SplitSeq(out, "\n") {
		sha, ref, ok := strings.Cut(line, "\t")
		if ok && !strings.HasSuffix(ref, "^{}") {
			tags[strings.TrimPrefix(ref, "refs/tags/")] = remoteTag{sha: sha, remote: remote}
		}
	}
	return tags
}

func activeTargetFreeze(repo *gitx.Repo, cfg *config.Config, name string, target *config.DeployTarget) (*activeFreeze, error) {
	if target.Freeze == nil {
		// This target has not opted into freezes.
		return nil, errNoActiveFreeze
	}
	remotes, err := pushRemotes(repo, cfg)
	if err != nil {
		return nil, err
	}
	found := map[string]remoteTag{}
	for _, remote := range remotes {
		tags, err := listRemoteTags(repo, remote, "refs/tags/freeze/"+name+"/*")
		if err != nil {
			return nil, err
		}
		for tag, ref := range tags {
			if previous, ok := found[tag]; ok && previous.sha != ref.sha {
				return nil, fmt.Errorf("freeze tag %s differs between remotes %s and %s", tag, previous.remote, ref.remote)
			}
			found[tag] = ref
		}
	}
	if len(found) > 1 {
		return nil, fmt.Errorf("multiple active freezes for %s: %s", name, strings.Join(slices.Sorted(maps.Keys(found)), ", "))
	}
	for tag, ref := range found {
		return readFreezeTag(repo, ref, name, tag, target)
	}
	// No remote carries an active freeze tag for this target.
	return nil, errNoActiveFreeze
}

func readRemoteTag(repo *gitx.Repo, ref remoteTag) (string, error) {
	contents, err := readRemoteTags(repo, map[string][]remoteTag{"": {ref}})
	return contents[""], err
}

func readRemoteTags(repo *gitx.Repo, tags map[string][]remoteTag) (map[string]string, error) {
	byRemote := map[string]map[string]bool{}
	selected := map[string]remoteTag{}
	for tag, refs := range tags {
		for _, ref := range refs {
			if previous, ok := selected[tag]; ok && previous.sha != ref.sha {
				return nil, fmt.Errorf("tag %s differs between remotes %s and %s", tag, previous.remote, ref.remote)
			}
			selected[tag] = ref
			if byRemote[ref.remote] == nil {
				byRemote[ref.remote] = map[string]bool{}
			}
			byRemote[ref.remote][ref.sha] = true
		}
	}
	for remote, shas := range byRemote {
		args := []string{"fetch", "--no-write-fetch-head", "--quiet", remote}
		args = append(args, slices.Sorted(maps.Keys(shas))...)
		if _, err := repo.Git(args...); err != nil {
			return nil, fmt.Errorf("fetching tags from %s: %w", remote, err)
		}
	}
	contents := make(map[string]string, len(selected))
	for tag, ref := range selected {
		body, err := repo.Git("cat-file", "tag", ref.sha)
		if err != nil {
			return nil, fmt.Errorf("reading tag %s: %w", tag, err)
		}
		contents[tag] = body
	}
	return contents, nil
}

func readFreezeTag(repo *gitx.Repo, ref remoteTag, name, tag string, target *config.DeployTarget) (*activeFreeze, error) {
	contents, err := readRemoteTag(repo, ref)
	if err != nil {
		return nil, err
	}
	f := &activeFreeze{target: name, tag: tag, config: target}
	for line := range strings.SplitSeq(contents, "\n") {
		key, value, ok := strings.Cut(line, ": ")
		if !ok {
			continue
		}
		if err := setFreezeField(f, key, value); err != nil {
			return nil, fmt.Errorf("invalid freeze tag %s: %w", tag, err)
		}
	}
	if f.name == "" || f.branch == "" || f.time.IsZero() {
		return nil, fmt.Errorf("invalid freeze tag %s: version, branch and time are required", tag)
	}
	if target.ApprovedRelease != nil {
		f.version = strings.TrimPrefix(f.name, target.ApprovedRelease.Prefix)
	}
	return f, nil
}

func setFreezeField(f *activeFreeze, key, value string) error {
	switch key {
	case "version":
		f.name = value
	case "version-id":
		for id := range strings.SplitSeq(value, ",") {
			if id = strings.TrimSpace(id); id != "" {
				f.versionIDs = append(f.versionIDs, id)
			}
		}
	case "branch":
		f.branch = value
	case "time":
		parsed, err := time.Parse(time.RFC3339, value)
		if err != nil {
			return fmt.Errorf("time: %w", err)
		}
		f.time = parsed
	}
	return nil
}

// DeployFreeze starts a release freeze, or prints the active freeze when no
// version name is supplied.
func (a *App) DeployFreeze(ctx context.Context, target, versionName string) error {
	r, err := a.deployTarget(target)
	if err != nil {
		return err
	}
	if r.target.Freeze == nil {
		return fmt.Errorf("deploy.targets.%s has no freeze configured", target)
	}
	current, err := activeTargetFreeze(r.repo, r.cfg, target, r.target)
	if errors.Is(err, errNoActiveFreeze) {
		err = nil
	}
	if err != nil {
		return err
	}
	if versionName == "" {
		if current == nil {
			return fmt.Errorf("no active freeze for %s", target)
		}
		a.printf("%s is frozen at %s on %s since %s", target, current.name, current.branch, current.time.Format(time.RFC3339))
		return nil
	}
	if current != nil {
		return fmt.Errorf("%s is already frozen at %s on %s", target, current.name, current.branch)
	}
	for otherName, other := range r.cfg.Deploy.Targets {
		if otherName == target || other.Freeze == nil || other.Requires != r.target.Requires {
			continue
		}
		_, err := activeTargetFreeze(r.repo, r.cfg, otherName, other)
		if errors.Is(err, errNoActiveFreeze) {
			continue
		}
		if err != nil {
			return err
		}
		return fmt.Errorf("cannot freeze %s while %s is frozen over %s", target, otherName, r.target.Requires)
	}
	if err := deployFreezeTrunk(r.repo, r.cfg); err != nil {
		return err
	}
	return a.cutFreeze(ctx, r, target, versionName)
}

func (a *App) cutFreeze(ctx context.Context, r *deployRun, target, versionName string) (retErr error) {
	versions, err := findFreezeVersions(ctx, r.cfg, versionName)
	if err != nil {
		return err
	}
	if len(versions) == 0 {
		return fmt.Errorf("Jira has no version %q", versionName)
	}
	versionIDs := make([]string, len(versions))
	for i, version := range versions {
		versionIDs[i] = version.ID
	}
	short := strings.TrimPrefix(versionName, r.target.ApprovedRelease.Prefix)
	branch := strings.ReplaceAll(r.target.Freeze.Branch, "{version}", short)
	remotes, err := pushRemotes(r.repo, r.cfg)
	if err != nil {
		return err
	}
	previous, branchErr := r.repo.Git("symbolic-ref", "--short", "-q", "HEAD")
	if branchErr != nil && gitx.ExitCode(branchErr) != 1 {
		return branchErr
	}
	previous = strings.TrimSpace(previous)
	created := false
	defer func() {
		if retErr != nil {
			if previous != "" {
				_, restoreErr := r.repo.Git("switch", previous)
				retErr = errors.Join(retErr, restoreErr)
			}
			if created {
				retErr = errors.Join(retErr, deleteCreatedFreezeBranch(ctx, a, r.repo, r.cfg, branch))
			}
		}
	}()
	created, err = checkoutFreezeBranch(r.repo, r.cfg.Deploy.Remote, branch)
	if err != nil {
		return err
	}
	if err := a.push(r.repo, remotes, []string{"refs/heads/" + branch}, false, true); err != nil {
		return fmt.Errorf("freeze is not set: pushing release branch %s failed: %w", branch, err)
	}
	now, err := deployNow()
	if err != nil {
		return err
	}
	who, err := r.repo.Git("config", "user.name")
	if err != nil {
		return err
	}
	tag := "freeze/" + target + "/" + freezeSlug(short)
	msg := fmt.Sprintf("version: %s\nversion-id: %s\nbranch: %s\ntime: %s\nwho: %s\n", versionName, strings.Join(versionIDs, ","), branch, now.Format(time.RFC3339Nano), strings.TrimSpace(who))
	if _, err := r.repo.Git("tag", "-d", tag); err != nil && gitx.ExitCode(err) != 1 {
		return err
	}
	if _, err := r.repo.Git("tag", "-a", tag, "-m", msg); err != nil {
		return err
	}
	if err := a.push(r.repo, remotes, []string{"refs/tags/" + tag}, false, true); err != nil {
		_, cleanupErr := cleanupRemoteFreezeTags(r.repo, remotes, tag)
		return errors.Join(fmt.Errorf("freeze is not set: pushing %s failed", tag), cleanupErr)
	}
	if _, err := r.repo.Git("tag", "-d", tag); err != nil {
		return err
	}
	a.printf("froze %s at %s on %s", target, versionName, branch)
	return nil
}

func deleteCreatedFreezeBranch(ctx context.Context, app *App, repo *gitx.Repo, cfg *config.Config, branch string) error {
	remotes, err := repo.Remotes()
	if err != nil {
		return err
	}
	trunk, err := trunkRef(repo, cfg, "", remotes)
	if err != nil {
		return err
	}
	deletion, err := branchDeletionCleaner(ctx, app, repo, cfg, trunk, false)
	if err != nil {
		return err
	}
	return deletion.deleteBranch(branch)
}

func findFreezeVersions(ctx context.Context, cfg *config.Config, name string) ([]jira.Version, error) {
	client, err := jiraClient()
	if err != nil {
		return nil, err
	}
	var versions []jira.Version
	for _, project := range cfg.ReleaseNotes.Jira.ProjectKeys {
		projectVersions, err := client.ProjectVersions(ctx, project)
		if err != nil {
			return nil, err
		}
		if i := slices.IndexFunc(projectVersions, func(v jira.Version) bool { return v.Name == name }); i >= 0 {
			versions = append(versions, projectVersions[i])
		}
	}
	return versions, nil
}

func checkoutFreezeBranch(repo *gitx.Repo, remote, branch string) (bool, error) {
	remoteRef := "refs/remotes/" + remote + "/" + branch
	remoteHeads, err := repo.Git("ls-remote", "--heads", remote, "refs/heads/"+branch)
	if err != nil {
		return false, err
	}
	remoteSHA := ""
	if line := strings.TrimSpace(remoteHeads); line != "" {
		remoteSHA, _, _ = strings.Cut(line, "\t")
	}
	if remoteSHA == "" {
		_, err := repo.Git("switch", "-c", branch, "HEAD")
		return err == nil, err
	}
	if _, err := repo.Git("fetch", "--quiet", remote, "refs/heads/"+branch+":"+remoteRef); err != nil {
		return false, err
	}
	localSHA, localErr := repo.Git("rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	if localErr == nil && strings.TrimSpace(localSHA) != remoteSHA {
		return false, fmt.Errorf("local branch %s differs from remote %s; resolve it before freezing", branch, remote)
	}
	created := false
	if localErr != nil {
		if _, err := repo.Git("branch", branch, remoteRef); err != nil {
			return false, err
		}
		created = true
	}
	_, err = repo.Git("switch", branch)
	return created, err
}

func deployFreezeTrunk(repo *gitx.Repo, cfg *config.Config) error {
	remotes, err := pushRemotes(repo, cfg)
	if err != nil {
		return err
	}
	for _, remote := range remotes {
		if _, err := repo.Git("fetch", "--quiet", remote); err != nil {
			return fmt.Errorf("fetch trunk from %s: %w", remote, err)
		}
	}
	branch, err := repo.Branch()
	if err != nil {
		return err
	}
	trunk, err := trunkRef(repo, cfg, "", remotes)
	if err != nil {
		return err
	}
	trunkBranch := strings.TrimPrefix(trunk, cfg.Deploy.Remote+"/")
	if branch != trunkBranch {
		return fmt.Errorf("freeze must be cut from the trunk branch %s", trunkBranch)
	}
	head, err := repo.Git("rev-parse", "HEAD")
	if err != nil {
		return err
	}
	remoteHead, err := repo.Git("rev-parse", trunk)
	if err != nil {
		return err
	}
	if strings.TrimSpace(head) != strings.TrimSpace(remoteHead) {
		return fmt.Errorf("HEAD differs from remote trunk %s; update the trunk before freezing", trunk)
	}
	if err := deploy.CheckTree(repo, cfg.Deploy); err != nil {
		return err
	}
	return nil
}

// DeployThaw ends the active freeze and removes its freeze and journal tags.
func (a *App) DeployThaw(target, reason string) error {
	r, err := a.deployTarget(target)
	if err != nil {
		return err
	}
	if reason == "" {
		return errors.New("--reason is required")
	}
	freeze, err := activeTargetFreeze(r.repo, r.cfg, target, r.target)
	if errors.Is(err, errNoActiveFreeze) {
		err = nil
	}
	if err != nil {
		return err
	}
	if freeze == nil {
		return fmt.Errorf("no active freeze for %s", target)
	}
	if _, err := writeFreezeThawRecord(r.repo, r.cfg, freeze, reason); err != nil {
		return err
	}
	if err := a.removeFreezeTags(r.repo, r.cfg, freeze); err != nil {
		return err
	}
	a.printf("thawed %s at %s: %s", target, freeze.name, reason)
	return nil
}

func writeFreezeThawRecord(repo *gitx.Repo, cfg *config.Config, f *activeFreeze, reason string) (string, error) {
	remotes, err := pushRemotes(repo, cfg)
	if err != nil {
		return "", err
	}
	now, err := deployNow()
	if err != nil {
		return "", err
	}
	reason = strings.NewReplacer("\r\n", "; ", "\n", "; ", "\r", "; ").Replace(reason)
	base := fmt.Sprintf("freeze-thaw/%s/%s/%s", f.target, freezeSlug(f.version), now.UTC().Format("20060102T150405"))
	for n := 0; ; n++ {
		tag := base
		if n > 0 {
			tag += fmt.Sprintf("-%d", n)
		}
		exists, err := remoteTagExists(repo, remotes, tag)
		if err != nil {
			return "", err
		}
		if exists {
			continue
		}
		msg := fmt.Sprintf("target: %s\nversion: %s\ntime: %s\nreason: %s\n", f.target, f.name, now.UTC().Format(time.RFC3339), reason)
		if _, err := repo.Git("tag", "-a", tag, "HEAD", "-m", msg); err != nil {
			return "", err
		}
		if err := publishFreezeThawTag(repo, remotes, tag); err != nil {
			return tag, err
		}
		if _, err := repo.Git("tag", "-d", tag); err != nil {
			return tag, err
		}
		return tag, nil
	}
}

func publishFreezeThawTag(repo *gitx.Repo, remotes []string, tag string) error {
	var pushed []string
	for _, remote := range remotes {
		if _, err := repo.Git("push", remote, "refs/tags/"+tag); err != nil {
			var cleanupErrs []error
			for _, published := range pushed {
				if _, cleanupErr := repo.Git("push", published, ":refs/tags/"+tag); cleanupErr != nil {
					cleanupErrs = append(cleanupErrs, cleanupErr)
				}
			}
			_, deleteErr := repo.Git("tag", "-d", tag)
			return errors.Join(fmt.Errorf("publishing thaw record %s to %s: %w", tag, remote, err), errors.Join(cleanupErrs...), deleteErr)
		}
		pushed = append(pushed, remote)
	}
	return nil
}

func (a *App) removeFreezeTags(repo *gitx.Repo, cfg *config.Config, f *activeFreeze) error {
	remotes, err := pushRemotes(repo, cfg)
	if err != nil {
		return err
	}
	journal, err := freezeLogTags(repo, cfg, f)
	if err != nil {
		return err
	}
	for _, remote := range remotes {
		var journalRefs []string
		var freezeRefs []string
		remoteTags, err := listRemoteTags(repo, remote, "refs/tags/"+f.tag)
		if err != nil {
			return err
		}
		for tag := range remoteTags {
			freezeRefs = append(freezeRefs, ":refs/tags/"+tag)
		}
		for tag, remoteRefs := range journal {
			for _, ref := range remoteRefs {
				if ref.remote == remote {
					journalRefs = append(journalRefs, ":refs/tags/"+tag)
					break
				}
			}
		}
		if len(journalRefs) > 0 {
			args := append([]string{"push", remote}, journalRefs...)
			if _, err := repo.Git(args...); err != nil {
				return fmt.Errorf("could not remove freeze journal tags from %s; freeze %s remains active: %w", remote, f.tag, err)
			}
		}
		if len(freezeRefs) > 0 {
			args := append([]string{"push", remote}, freezeRefs...)
			if _, err := repo.Git(args...); err != nil {
				return fmt.Errorf("could not remove freeze tag %s from %s: %w", f.tag, remote, err)
			}
		}
	}
	local, err := repo.Git("tag", "--list", "freeze-log/"+f.target+"/"+freezeSlug(f.version)+"/*", f.tag)
	if err != nil {
		return err
	}
	for tag := range strings.SplitSeq(strings.TrimSpace(local), "\n") {
		if tag != "" {
			if _, err := repo.Git("tag", "-d", tag); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *App) freezeLog(repo *gitx.Repo, cfg *config.Config, f *activeFreeze, commit, where, kind, reason string) (string, error) {
	return a.writeFreezeLog(repo, cfg, f, commit, where, kind, reason, false)
}

func (a *App) pushPendingFreezeLogs(repo *gitx.Repo, cfg *config.Config, f *activeFreeze) error {
	pattern := "freeze-log/" + f.target + "/" + freezeSlug(f.version) + "/*"
	listed, err := repo.Git("tag", "--list", pattern)
	if err != nil {
		return err
	}
	remotes, err := pushRemotes(repo, cfg)
	if err != nil {
		return err
	}
	remoteTags, err := freezeLogTags(repo, cfg, f)
	if err != nil {
		return err
	}
	var errs []error
	for tag := range strings.SplitSeq(strings.TrimSpace(listed), "\n") {
		if tag == "" {
			continue
		}
		tagTime, err := freezeLogTime(tag)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !freezeLogIsCurrent(tagTime, f.time) {
			a.printf("skipping freeze journal tag %s: recorded at %s, before freeze start %s beyond the %s clock-skew allowance", tag, tagTime.UTC().Format(time.RFC3339), f.time.UTC().Format(time.RFC3339), freezeLogClockSkew)
			continue
		}
		local, err := repo.Git("rev-parse", "refs/tags/"+tag)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		local = strings.TrimSpace(local)
		for _, remote := range remotes {
			var ref remoteTag
			found := false
			for _, remoteRef := range remoteTags[tag] {
				if remoteRef.remote == remote {
					ref, found = remoteRef, true
					break
				}
			}
			if found {
				if ref.sha != local {
					errs = append(errs, fmt.Errorf("freeze journal tag %s differs on %s", tag, remote))
				}
				continue
			}
			if err := a.push(repo, []string{remote}, []string{"refs/tags/" + tag}, false, true); err != nil {
				errs = append(errs, fmt.Errorf("publishing pending freeze journal tag %s to %s: %w", tag, remote, err))
			}
		}
	}
	return errors.Join(errs...)
}

// freezeLogTime reads the UTC time a freeze-log tag's name starts with.
func freezeLogTime(tag string) (time.Time, error) {
	name := tag[strings.LastIndex(tag, "/")+1:]
	stamp, _, ok := strings.Cut(name, "-")
	if !ok {
		return time.Time{}, fmt.Errorf("freeze journal tag %s has no timestamp", tag)
	}
	parsed, err := time.Parse("20060102T150405", stamp)
	if err != nil {
		return time.Time{}, fmt.Errorf("parsing freeze journal tag %s time: %w", tag, err)
	}
	return parsed, nil
}

func (a *App) commitAdvisoryLog(repo *gitx.Repo, cfg *config.Config, f *activeFreeze, commit, task string) (string, error) {
	return a.writeFreezeLog(repo, cfg, f, commit, "commit", "advisory", task, false)
}

func (a *App) commitAdvisoryLogLocal(repo *gitx.Repo, cfg *config.Config, f *activeFreeze, commit, task string) (string, error) {
	return a.writeFreezeLog(repo, cfg, f, commit, "commit", "advisory", task, true)
}

func (a *App) writeFreezeLog(repo *gitx.Repo, cfg *config.Config, f *activeFreeze, commit, where, kind, reason string, localOnly bool) (string, error) {
	now, err := deployNow()
	if err != nil {
		return "", err
	}
	base := fmt.Sprintf("freeze-log/%s/%s/%s-%s", f.target, freezeSlug(f.version), now.UTC().Format("20060102T150405"), gitx.Short(commit))
	remotes, err := pushRemotes(repo, cfg)
	if err != nil {
		return "", err
	}
	reason = strings.ReplaceAll(reason, "\r\n", "; ")
	reason = strings.ReplaceAll(reason, "\n", "; ")
	reason = strings.ReplaceAll(reason, "\r", "; ")
	msg := fmt.Sprintf("target: %s\ncommit: %s\nreason: %s\n", where, commit, reason)
	for n := 0; ; n++ {
		suffix := ""
		if n > 0 {
			suffix = fmt.Sprintf("-%d", n)
		}
		tag := base + suffix + "-" + kind
		exists, err := remoteTagExists(repo, remotes, tag)
		if err != nil {
			local, localErr := repo.RefExists("refs/tags/" + tag)
			if localErr != nil {
				return tag, errors.Join(err, localErr)
			}
			if local {
				continue
			}
			if _, createErr := repo.Git("tag", "-a", tag, commit, "-m", msg); createErr != nil {
				return tag, errors.Join(err, createErr)
			}
			if localOnly {
				return tag, &localFreezeLogError{tag: tag, err: err}
			}
			return tag, fmt.Errorf("freeze-log tag %s is local; checking its remotes failed: %w", tag, err)
		}
		if exists {
			continue
		}
		if _, err := repo.Git("tag", "-a", tag, commit, "-m", msg); err != nil {
			return tag, err
		}
		if localOnly {
			return tag, nil
		}
		if err := a.push(repo, remotes, []string{"refs/tags/" + tag}, false, true); err != nil {
			collision, _, collisionErr := remoteFreezeTagState(repo, remotes, tag)
			if collisionErr != nil {
				return tag, errors.Join(err, collisionErr)
			}
			if !collision {
				return tag, err
			}
			if _, deleteErr := repo.Git("tag", "-d", tag); deleteErr != nil {
				return tag, errors.Join(err, deleteErr)
			}
			continue
		}
		_, err = repo.Git("tag", "-d", tag)
		return tag, err
	}
}

func cleanupRemoteFreezeTags(repo *gitx.Repo, remotes []string, tag string) (bool, error) {
	collision, pushed, err := remoteFreezeTagState(repo, remotes, tag)
	if err != nil {
		return false, err
	}
	var cleanupErrs []error
	for _, remote := range pushed {
		if _, err := repo.Git("push", remote, ":refs/tags/"+tag); err != nil {
			cleanupErrs = append(cleanupErrs, fmt.Errorf("remove partial freeze-log tag from %s: %w", remote, err))
		}
	}
	if _, err := repo.Git("tag", "-d", tag); err != nil {
		cleanupErrs = append(cleanupErrs, err)
	}
	return collision, errors.Join(cleanupErrs...)
}

func remoteFreezeTagState(repo *gitx.Repo, remotes []string, tag string) (bool, []string, error) {
	localSHA, err := repo.Git("rev-parse", "refs/tags/"+tag)
	if err != nil {
		return false, nil, err
	}
	localSHA = strings.TrimSpace(localSHA)
	var collision bool
	var pushed []string
	for _, remote := range remotes {
		remoteTags, err := listRemoteTags(repo, remote, "refs/tags/"+tag)
		if err != nil {
			return false, nil, err
		}
		for _, ref := range remoteTags {
			if ref.sha == localSHA {
				pushed = append(pushed, remote)
			} else {
				collision = true
			}
		}
	}
	slices.Sort(pushed)
	return collision, pushed, nil
}

func remoteTagExists(repo *gitx.Repo, remotes []string, tag string) (bool, error) {
	for _, remote := range remotes {
		remoteTags, err := listRemoteTags(repo, remote, "refs/tags/"+tag)
		if err != nil {
			return false, err
		}
		if len(remoteTags) > 0 {
			return true, nil
		}
	}
	return false, nil
}

func listRemoteTags(repo *gitx.Repo, remote, pattern string) (map[string]remoteTag, error) {
	out, err := repo.Git("ls-remote", "--tags", remote, pattern)
	if err != nil {
		return nil, err
	}
	return parseRemoteTags(out, remote), nil
}

func activeFreezeForRun(r *deployRun) (*activeFreeze, error) {
	var active *activeFreeze
	for _, name := range slices.Sorted(maps.Keys(r.cfg.Deploy.Targets)) {
		target := r.cfg.Deploy.Targets[name]
		if target.Freeze == nil || (name != r.name && target.Requires != r.name) {
			continue
		}
		freeze, err := activeTargetFreeze(r.repo, r.cfg, name, target)
		if errors.Is(err, errNoActiveFreeze) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if active != nil {
			return nil, fmt.Errorf("multiple active freezes apply to %s: %s and %s", r.name, active.target, freeze.target)
		}
		active = freeze
	}
	if active == nil {
		return nil, errNoActiveFreeze
	}
	return active, nil
}

func (r *deployRun) freezeForRequiredTarget() *activeFreeze {
	if r.freeze != nil && r.freeze.target != r.name && r.freeze.config.Requires == r.name {
		return r.freeze
	}
	return nil
}

func (r *deployRun) freezeForOwnedTarget() *activeFreeze {
	if r.freeze != nil && r.freeze.target == r.name {
		return r.freeze
	}
	return nil
}

func (r *deployRun) freezeForBranch() *activeFreeze {
	if r.freeze != nil && r.freeze.branch == r.branch {
		return r.freeze
	}
	return nil
}

func freezeAdvisory(f *activeFreeze, task string) bool {
	return f != nil && slices.Contains(f.config.Freeze.Advisory, task)
}

func configuredFreezeAdvisory(cfg *config.Config) bool {
	if cfg == nil || cfg.Deploy == nil {
		return false
	}
	for _, target := range cfg.Deploy.Targets {
		if target.Freeze != nil && len(target.Freeze.Advisory) > 0 {
			return true
		}
	}
	return false
}

func (a *App) frozenForBranch(repo *gitx.Repo, cfg *config.Config, branch string) (*activeFreeze, error) {
	if cfg == nil || cfg.Deploy == nil {
		// A commit gate without deploy configuration cannot have a freeze.
		return nil, errNoActiveFreeze
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Deploy.Targets)) {
		target := cfg.Deploy.Targets[name]
		if target.Freeze == nil || target.Freeze.Advisory == nil {
			continue
		}
		pattern := strings.ReplaceAll(regexp.QuoteMeta(target.Freeze.Branch), regexp.QuoteMeta("{version}"), ".+")
		matches, err := regexp.MatchString("^"+pattern+"$", branch)
		if err != nil {
			return nil, fmt.Errorf("matching freeze branch pattern for %s: %w", name, err)
		}
		if !matches {
			continue
		}
		freeze, err := activeTargetFreeze(repo, cfg, name, target)
		if errors.Is(err, errNoActiveFreeze) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if freeze != nil && freeze.branch == branch {
			return freeze, nil
		}
	}
	// No active freeze uses this branch.
	return nil, errNoActiveFreeze
}

func (a *App) warnFreezeAdvisory(f *activeFreeze, task string, err error) {
	fmt.Fprintf(a.Stderr, "graft: %s failed, advisory while %s is frozen: %v\n", task, f.name, err)
}

func (a *App) recordCommitAdvisory(repo *gitx.Repo, cfg *config.Config, f *activeFreeze, failed []string) error {
	head, err := repo.Git("rev-parse", "HEAD")
	if err != nil {
		return err
	}
	var errs []error
	for _, task := range failed {
		if tag, err := a.commitAdvisoryLog(repo, cfg, f, strings.TrimSpace(head), task); err != nil {
			var pushErr *PushError
			if errors.As(err, &pushErr) {
				var commands []string
				for _, remote := range pushErr.Failed {
					commands = append(commands, "git push "+remote+" refs/tags/"+tag)
				}
				errs = append(errs, fmt.Errorf("commit %s task %s: freeze journal lacks the advisory record; tag %s remains locally; recover with %s: %w", gitx.Short(strings.TrimSpace(head)), task, tag, strings.Join(commands, "; "), err))
			} else {
				errs = append(errs, fmt.Errorf("commit %s task %s: freeze journal lacks the advisory record in tag %s: %w", gitx.Short(strings.TrimSpace(head)), task, tag, err))
			}
		} else {
			a.printf("recorded freeze advisory in %s", tag)
		}
	}
	return errors.Join(errs...)
}

func (a *App) freezeIssueCheck(ctx context.Context, r *deployRun, f *activeFreeze) error {
	if len(f.versionIDs) == 0 {
		return fmt.Errorf("freeze tag %s has no version id; thaw it with `graft deploy thaw %s --reason ...` and freeze again", f.tag, f.target)
	}
	client, err := jiraClient()
	if err != nil {
		return err
	}
	versionName, found, err := findProjectVersionIDs(ctx, client, r.cfg.ReleaseNotes.Jira.ProjectKeys, f.versionIDs)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("frozen Jira version ids %s (%s) no longer exist", strings.Join(f.versionIDs, ","), f.name)
	}
	f.name = versionName
	if f.config.ApprovedRelease == nil {
		return errors.New("freeze requires approved_release.prefix to identify Jira versions")
	}
	if f.config.DeployedSHA == nil {
		return fmt.Errorf("freeze target %s has no deployed_sha", f.target)
	}
	acceptance := r.cfg.Deploy.Targets[f.config.Requires]
	if acceptance == nil || acceptance.DeployedSHA == nil {
		return fmt.Errorf("freeze target %s requires deployed_sha on both targets", f.target)
	}
	env, err := envs.Get(r.cfg, r.repo.Root, f.config.Env)
	if err != nil {
		return err
	}
	prev, err := r.readSHA(ctx, env, f.config.DeployedSHA)
	if err != nil {
		return err
	}
	if prev == "" {
		return fmt.Errorf("no deployed commit recorded on %s, what goes out is unknown", f.target)
	}
	commits, err := freezeCommits(r, f, prev)
	if err != nil {
		return err
	}
	g, err := newGateRun(a, r.repo, r.cfg, f.config)
	if err != nil {
		return err
	}
	keyRe := projectKeyRe(r.cfg)
	reverted, err := g.reverted(commits)
	if err != nil {
		return err
	}
	if f.anchored, err = freezeAnchored(ctx, client, r, f, g.gate, keyRe, commits, reverted); err != nil {
		return err
	}
	var refusals error
	for _, c := range commits {
		if err := checkFreezeCommit(ctx, a, r, f, g.gate, keyRe, c, reverted[c.sha]); err != nil {
			var refusal freezeRefusalError
			if !errors.As(err, &refusal) {
				return err
			}
			refusals = errors.Join(refusals, freezeRefusalError{fmt.Errorf("%s: %w", gitx.Short(c.sha), refusal)})
		}
	}
	if refusals != nil {
		return freezeRefusalError{refusals}
	}
	return nil
}

func freezeCommits(r *deployRun, f *activeFreeze, prev string) ([]deliveredCommit, error) {
	commits, err := deliveredCommits(r.repo, prev, r.head)
	if err != nil {
		return nil, err
	}
	bypassed, err := bypassedCommits(r.repo, r.cfg, f)
	if err != nil || len(bypassed) == 0 {
		return commits, err
	}
	args := []string{"log", "--format=%H", prev + ".." + r.head, "--not"}
	for sha := range bypassed {
		args = append(args, sha)
	}
	listed, err := r.repo.Git(args...)
	if err != nil {
		return nil, fmt.Errorf("listing commits not already bypassed: %w", err)
	}
	allowed := map[string]bool{}
	for line := range strings.SplitSeq(listed, "\n") {
		if sha := strings.TrimSpace(line); sha != "" {
			allowed[sha] = true
		}
	}
	return slices.DeleteFunc(commits, func(c deliveredCommit) bool { return !allowed[c.sha] }), nil
}

func bypassedCommits(repo *gitx.Repo, cfg *config.Config, f *activeFreeze) (map[string]bool, error) {
	tags, err := freezeLogTags(repo, cfg, f)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	bypassTags := map[string][]remoteTag{}
	for tag, refs := range tags {
		if !strings.HasSuffix(tag, "-bypass") {
			continue
		}
		bypassTags[tag] = refs
	}
	contents, err := readRemoteTags(repo, bypassTags)
	if err != nil {
		return nil, err
	}
	for _, body := range contents {
		for line := range strings.SplitSeq(body, "\n") {
			if after, ok := strings.CutPrefix(line, "commit: "); ok {
				out[after] = true
			}
		}
	}
	return out, nil
}

func removeCommitAdvisoryLogs(repo *gitx.Repo, cfg *config.Config, f *activeFreeze, commit string) error {
	// The remotes not answering, the entries here go all the same.
	remoteTags, remoteErr := freezeLogTags(repo, cfg, f)
	contents := map[string]string{}
	if remoteErr == nil {
		read, err := readRemoteTags(repo, remoteTags)
		if err != nil {
			// Unread, the remotes' tags are left as they are; the entries
			// here go all the same, as when the remotes do not answer.
			remoteErr, remoteTags = err, nil
		} else {
			contents = read
		}
	}
	var remove []string
	for tag, body := range contents {
		if strings.HasSuffix(tag, "-advisory") && strings.Contains(body, "commit: "+commit) {
			remove = append(remove, tag)
		}
	}
	local, err := repo.Git("tag", "--list", "freeze-log/"+f.target+"/"+freezeSlug(f.version)+"/*")
	if err != nil {
		return err
	}
	for tag := range strings.SplitSeq(strings.TrimSpace(local), "\n") {
		if tag == "" || !strings.HasSuffix(tag, "-advisory") {
			continue
		}
		body, err := repo.Git("cat-file", "tag", tag)
		if err != nil {
			return err
		}
		if strings.Contains(body, "commit: "+commit) && !slices.Contains(remove, tag) {
			remove = append(remove, tag)
		}
	}
	var errs []error
	if remoteErr != nil {
		errs = append(errs, fmt.Errorf("the remotes' records: %w", remoteErr))
	}
	for _, tag := range remove {
		refsByRemote := map[string]bool{}
		for _, ref := range remoteTags[tag] {
			refsByRemote[ref.remote] = true
		}
		for _, remote := range slices.Sorted(maps.Keys(refsByRemote)) {
			if _, err := repo.Git("push", remote, ":refs/tags/"+tag); err != nil {
				errs = append(errs, fmt.Errorf("removing replaced freeze advisory tag %s from %s: %w", tag, remote, err))
			}
		}
		if _, err := repo.Git("tag", "-d", tag); err != nil && gitx.ExitCode(err) != 1 {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func freezeLogTags(repo *gitx.Repo, cfg *config.Config, f *activeFreeze) (map[string][]remoteTag, error) {
	remotes, err := pushRemotes(repo, cfg)
	if err != nil {
		return nil, err
	}
	tags := map[string][]remoteTag{}
	pattern := "refs/tags/freeze-log/" + f.target + "/" + freezeSlug(f.version) + "/*"
	for _, remote := range remotes {
		remoteTags, err := listRemoteTags(repo, remote, pattern)
		if err != nil {
			return nil, err
		}
		for name, ref := range remoteTags {
			tags[name] = append(tags[name], ref)
		}
	}
	return tags, nil
}

func checkFreezeCommit(ctx context.Context, app *App, r *deployRun, f *activeFreeze, gate *approvalGate, keyRe *regexp.Regexp, commit deliveredCommit, reverted string) error {
	takesWork, err := isWorkRemovingRevert(r.repo, commit, nil, unknownRevertTargetUsesSubject)
	if err != nil {
		return err
	}
	if takesWork || reverted != "" {
		return nil
	}
	keys := itemKeys(keyRe, f.config.ApprovedRelease, commit)
	if len(keys) == 0 {
		ignored, _, err := shipsNothing(ctx, r.repo, r.cfg, f.config.ApprovedRelease, commit.sha)
		if err != nil || ignored {
			return err
		}
		return freezeRefusalError{fmt.Errorf("names no item in %s", f.name)}
	}
	var matched []string
	var refusal error
	for _, key := range keys {
		if err := checkFreezeIssue(ctx, gate, f, key, &matched); err != nil {
			var rejected freezeRefusalError
			if !errors.As(err, &rejected) {
				return err
			}
			refusal = errors.Join(refusal, err)
		}
	}
	if refusal == nil {
		if err := recordFreezeOutside(ctx, app, r, f, gate, matched); err != nil {
			return err
		}
	}
	// Every item of the commit's work must be in the release.
	outside := len(matched) < len(keys)
	if refusal == nil && !outside {
		return nil
	}
	ignored, _, err := shipsNothing(ctx, r.repo, r.cfg, f.config.ApprovedRelease, commit.sha)
	if err != nil {
		return err
	}
	if ignored {
		return nil
	}
	if refusal != nil {
		return freezeRefusalError{refusal}
	}
	var missing []string
	for _, key := range keys {
		if !slices.Contains(matched, key) {
			missing = append(missing, freezeOutsideHint(ctx, gate, f, key))
		}
	}
	return freezeRefusalError{fmt.Errorf("%s", strings.Join(missing, "; "))}
}

// freezeAnchored tells whether the frozen version anchors the outside entries
// naming it, by the one rule of the gates (approvalGate.outsideAnchor): live
// work of it, items without any dormant entry in the version themselves or by
// their parent, goes out in the commits, and it is unreleased, unarchived and
// approved. Without such an entry nothing is read.
func freezeAnchored(ctx context.Context, client *jira.Client, r *deployRun, f *activeFreeze, gate *approvalGate, keyRe *regexp.Regexp, commits []deliveredCommit, reverted map[string]string) (bool, error) {
	conf := f.config.ApprovedRelease
	if !slices.ContainsFunc(conf.Dormant, func(item config.DormantReleaseItem) bool { return item.OutsideVersion == f.name }) {
		return false, nil
	}
	live := false
	for _, c := range commits {
		takesWork, err := isWorkRemovingRevert(r.repo, c, commits, unknownRevertTargetUsesSubject)
		if err != nil {
			return false, err
		}
		if live || takesWork || reverted[c.sha] != "" {
			continue
		}
		if ships, err := shipsLiveWork(ctx, r.repo, r.cfg, conf, c.sha); err != nil || !ships {
			if err != nil {
				return false, err
			}
			continue
		}
		for _, key := range itemKeys(keyRe, conf, c) {
			in, err := freezeLiveKey(ctx, gate, conf, f, key)
			if err != nil {
				return false, err
			}
			live = live || in
		}
	}
	var versions []jira.Version
	for _, project := range r.cfg.ReleaseNotes.Jira.ProjectKeys {
		all, err := client.ProjectVersions(ctx, project)
		if err != nil {
			return false, err
		}
		versions = append(versions, slices.DeleteFunc(all, func(v jira.Version) bool { return !slices.Contains(f.versionIDs, v.ID) })...)
	}
	return gate.outsideAnchor(ctx, versions, live)
}

// freezeLiveKey tells whether key is live work of the frozen version: no
// dormant entry, and in the version by itself or its parent.
func freezeLiveKey(ctx context.Context, gate *approvalGate, conf *config.ApprovedRelease, f *activeFreeze, key string) (bool, error) {
	issue, err := gate.issue(ctx, key)
	if err != nil {
		return false, err
	}
	if _, dormant := conf.DormantFor(key, issue.Parent); dormant {
		return false, nil
	}
	top := issue
	if issue.Parent != "" {
		if top, err = gate.issue(ctx, issue.Parent); err != nil {
			return false, err
		}
	}
	return len(top.FixVersionIDs(f.versionIDs)) > 0, nil
}

// freezeNamedEntry is key's outside_version entry when it names the frozen
// version, linked or not.
func freezeNamedEntry(f *activeFreeze, key string) (config.DormantReleaseItem, bool) {
	if f.config == nil {
		return config.DormantReleaseItem{}, false
	}
	item, ok := f.config.ApprovedRelease.OutsideFor(key)
	return item, ok && item.OutsideVersion == f.name
}

// freezeOutsideEntry is key's outside_version entry when it names the frozen
// version and the version anchors it: linked to this freeze.
func freezeOutsideEntry(f *activeFreeze, key string) (config.DormantReleaseItem, bool) {
	item, ok := freezeNamedEntry(f, key)
	return item, ok && f.anchored
}

// recordFreezeOutside lists the matched items with an entry naming the frozen
// version that are not in it by their parent: a subtask in it by its own fix
// versions ships as the old dormant form; an item let in by its linked entry
// alone ships outside.
func recordFreezeOutside(ctx context.Context, app *App, r *deployRun, f *activeFreeze, gate *approvalGate, matched []string) error {
	for _, key := range matched {
		item, named := freezeNamedEntry(f, key)
		if !named {
			continue
		}
		own, err := gate.issue(ctx, key)
		if err != nil {
			return err
		}
		top := own
		if own.Parent != "" {
			if top, err = gate.issue(ctx, own.Parent); err != nil {
				return err
			}
		}
		switch {
		case len(top.FixVersionIDs(f.versionIDs)) > 0:
			continue
		case len(own.FixVersionIDs(f.versionIDs)) > 0:
			item = item.Plain()
		}
		r.dormantItems = config.UniqueDormant(r.dormantItems, []config.DormantReleaseItem{item})
		app.printf("%s", item.Line())
	}
	return nil
}

// freezeOutsideHint is the refusal of an item outside the frozen version.
func freezeOutsideHint(ctx context.Context, gate *approvalGate, f *activeFreeze, key string) string {
	top := jira.Issue{Key: key}
	if issue, ok := gate.issues[key]; ok {
		top = issue
		if parent, ok := gate.issues[issue.Parent]; ok && issue.Parent != "" {
			top = parent
		}
	}
	message := key + " not in " + f.name
	if top.Key != key {
		message += " (goes out with its parent " + top.Key + ")"
	}
	message += removalTail(ctx, gate.client, top.Key, "it", func(id, _ string) bool { return slices.Contains(f.versionIDs, id) })
	if f.config != nil {
		if item, ok := f.config.ApprovedRelease.OutsideFor(key); ok && item.OutsideVersion != f.name {
			message += " (its dormant entry is for " + item.OutsideVersion + ", this freeze is " + f.name + ")"
		} else if ok && !f.anchored {
			message += " (its dormant entry is for " + f.name + ", and no live work of " + f.name + ", unreleased and approved, goes out in this release)"
		}
	}
	return message + "; " + declareHint(gate.declareKeys(top, []string{key}, f.name))
}

// checkFreezeIssue matches key against the frozen version: by its own
// membership, a subtask by its parent's, and checks the history for a late
// addition. With an outside_version entry naming the frozen version, a
// subtask in it by its own fix versions is a member too, and in it with its
// parent has both histories checked: the entry never excuses a late addition.
// The entry lets in an item neither it nor its parent is in only while the
// version anchors it (freezeAnchored).
func checkFreezeIssue(ctx context.Context, gate *approvalGate, f *activeFreeze, key string, matched *[]string) error {
	named := key
	own, err := gate.issue(ctx, key)
	if err != nil {
		return err
	}
	top := own
	if own.Parent != "" {
		if top, err = gate.issue(ctx, own.Parent); err != nil {
			return err
		}
	}
	_, entry := freezeNamedEntry(f, named)
	ownIDs := own.FixVersionIDs(f.versionIDs)
	checkOwn := entry && own.Key != top.Key && len(ownIDs) > 0
	if topIDs := top.FixVersionIDs(f.versionIDs); len(topIDs) > 0 {
		*matched = append(*matched, named)
		if err := checkFreezeJoined(ctx, gate, f, top, topIDs, named); err != nil || !checkOwn {
			return err
		}
		return checkFreezeJoined(ctx, gate, f, own, ownIDs, named)
	}
	if checkOwn {
		// In the version by its own fix versions: a member, not outside.
		if err := checkFreezeJoined(ctx, gate, f, own, ownIDs, named); err != nil {
			return err
		}
		*matched = append(*matched, named)
		return nil
	}
	if _, linked := freezeOutsideEntry(f, named); linked {
		*matched = append(*matched, named)
	}
	return nil
}

// checkFreezeJoined refuses issue when it joined the frozen version after the
// freeze, by its history or, without one, by when it was created.
func checkFreezeJoined(ctx context.Context, gate *approvalGate, f *activeFreeze, issue jira.Issue, versionIDs []string, named string) error {
	addedAny := false
	missingCreated := false
	for _, versionID := range versionIDs {
		added, hasAddition, err := gate.fixVersionHistoryAfter(ctx, issue.Key, versionID, f.time)
		if err != nil {
			return err
		}
		if !hasAddition && issue.Created.After(f.time) {
			added = true
		}
		if !hasAddition && issue.Created.IsZero() {
			missingCreated = true
		}
		if added && !slices.Contains(f.config.Freeze.Types, issue.Type) {
			addedAny = true
		}
	}
	if missingCreated {
		return fmt.Errorf("%s: created time is missing; cannot check when it joined %s", issue.Key, f.name)
	}
	if addedAny {
		message := fmt.Sprintf("%s joined %s after the freeze", issue.Key, f.name)
		if item, ok := freezeNamedEntry(f, named); ok {
			message += "; " + named + "'s dormant entry ships it outside " + item.OutsideVersion + ": take it back out of " + f.name
		}
		return freezeRefusalError{fmt.Errorf("%s", message)}
	}
	return nil
}
