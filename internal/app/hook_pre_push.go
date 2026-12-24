package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/leaks"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

// HookPrePush scans commits that the push target does not already contain.
// The hook is global, so it runs for any repository: one without leak
// settings or pushing elsewhere than a public target is let through before
// anything is opened, and a bare repository is read as one.
func (a *App) HookPrePush(ctx context.Context, _ string, targetURL string) error {
	settings, ok, err := a.pushLeakSettings(ctx, targetURL)
	if err != nil || !ok {
		return err
	}
	repo, err := gitx.OpenObjects(a.Dir)
	if err != nil {
		return err
	}
	refs, err := io.ReadAll(a.Stdin)
	if err != nil {
		return fmt.Errorf("reading pre-push refs: %w", err)
	}
	pushed, err := readPushedRefs(string(refs))
	if err != nil {
		return err
	}
	commits, tags, err := unpublishedObjects(repo, targetURL, pushed)
	if err != nil {
		return err
	}
	if len(commits) == 0 && len(tags) == 0 {
		return nil
	}
	rules, err := loadLeakRules(settings, a.Stderr)
	if err != nil {
		return err
	}
	found, err := a.scanTagMessages(repo, rules, tags)
	if err != nil {
		return err
	}
	if err := a.scanLeakCommits(repo, rules, commits); err != nil || found > 0 {
		return fmt.Errorf("%w; knowingly bypass with git push --no-verify", errors.Join(err, tagFindings(found)))
	}
	return nil
}

// pushLeakSettings returns the leak settings a push to targetURL is checked
// with; ok is false when it is not checked: the user has no such settings, or
// the target is not public.
func (a *App) pushLeakSettings(ctx context.Context, targetURL string) (*userconfig.Leaks, bool, error) {
	settings, ok, err := leakSettings()
	if err != nil || !ok {
		return nil, false, err
	}
	public, err := remoteIsPublic(ctx, targetURL, settings, a.Stderr)
	return settings, public && err == nil, err
}

// unpublishedObjects returns what the leak check of a push reads: the commits,
// each with its parents, and the annotated tags that targetURL does not
// contain, without the commit graft commit has just checked for it.
func unpublishedObjects(repo *gitx.Repo, targetURL string, pushed pushRefs) ([]string, []pushedTag, error) {
	if len(pushed.local) == 0 {
		return nil, nil, nil
	}
	checked, urls, proofOK, err := checkedLeakCommit(repo)
	if err != nil {
		return nil, nil, fmt.Errorf("reading pre-push leak proof: %w", err)
	}
	if !proofOK || !slices.Contains(urls, targetURL) {
		checked = ""
	}
	revisions := strings.Join(pushed.local, "\n") + "\n"
	done, previewErr := pushAlreadyChecked(repo, pushed, revisions, checked)
	if previewErr == nil && done {
		return nil, nil, nil
	}

	exclusions, err := targetObjects(repo, targetURL, pushed.remote)
	if err != nil {
		return nil, nil, errors.Join(previewErr, err)
	}
	tags, err := pushedTags(repo, pushed.local, exclusions)
	if err != nil {
		return nil, nil, err
	}
	commits, err := pushedCommits(repo, revisions, exclusions, checked, nil)
	return commits, tags, err
}

func checkedLeakCommit(repo *gitx.Repo) (string, []string, bool, error) {
	token := os.Getenv("GRAFT_LEAKS_CHECKED_COMMIT")
	if len(token) != 32 {
		return "", nil, false, nil
	}
	for i := range len(token) {
		if !isHexByte(token[i]) {
			return "", nil, false, nil
		}
	}
	markerPath := filepath.Join(repo.CommonDir, "graft-leak-check-"+token)
	data, err := os.ReadFile(markerPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil, false, nil
		}
		return "", nil, false, fmt.Errorf("reading leak marker %s: %w", markerPath, err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) < 2 || (len(lines[0]) != 40 && len(lines[0]) != 64) {
		return "", nil, false, nil
	}
	for i := range len(lines[0]) {
		if !isHexByte(lines[0][i]) {
			return "", nil, false, nil
		}
	}
	return lines[0], lines[1:], true, nil
}

func isHexByte(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func withoutCheckedCommit(commits []string, checked string) []string {
	return slices.DeleteFunc(commits, func(entry string) bool {
		fields := strings.Fields(entry)
		return len(fields) > 0 && fields[0] == checked
	})
}

// pushedTag is an annotated tag a push brings, with its message.
type pushedTag struct {
	sha, name, message string
}

// pushedTags reads the annotated tags among the pushed objects not at the
// target, tags of tags included, and refuses a push of a tree or a blob:
// graft scans commits and tag messages only, and says so rather than letting
// one through unread.
func pushedTags(repo *gitx.Repo, local, exclusions []string) ([]pushedTag, error) {
	at := map[string]bool{}
	for _, sha := range exclusions {
		at[sha] = true
	}
	var tags []pushedTag
	for _, sha := range local {
		for sha != "" && !at[sha] {
			kind, err := repo.Git("cat-file", "-t", sha)
			if err != nil {
				return nil, err
			}
			switch kind = strings.TrimSpace(kind); kind {
			case "commit":
				sha = ""
			case "tag":
				t, object, err := readTag(repo, sha)
				if err != nil {
					return nil, err
				}
				tags = append(tags, t)
				at[sha] = true
				sha = object
			default:
				return nil, fmt.Errorf("the push sends %s, a %s: graft scans commits and tag messages only; knowingly bypass with git push --no-verify", gitx.Short(sha), kind)
			}
		}
	}
	return tags, nil
}

// readTag reads an annotated tag: its name and message, and the object it
// tags.
func readTag(repo *gitx.Repo, sha string) (pushedTag, string, error) {
	body, err := repo.Git("cat-file", "tag", sha)
	if err != nil {
		return pushedTag{}, "", err
	}
	header, message, _ := strings.Cut(body, "\n\n")
	t := pushedTag{sha: sha, message: strings.TrimRight(message, "\n")}
	var object string
	for line := range strings.SplitSeq(header, "\n") {
		if v, ok := strings.CutPrefix(line, "object "); ok {
			object = v
		} else if v, ok := strings.CutPrefix(line, "tag "); ok {
			t.name = v
		}
	}
	return t, object, nil
}

// scanTagMessages scans the messages of the pushed annotated tags and prints
// their findings; it returns how many there were.
func (a *App) scanTagMessages(repo *gitx.Repo, rules *leaks.Rules, tags []pushedTag) (int, error) {
	total := 0
	for _, t := range tags {
		found, err := rules.Scan(repo, "", nil, t.message)
		if err != nil {
			return 0, err
		}
		if len(found) == 0 {
			continue
		}
		a.printf("tag %s (%s)", t.name, gitx.Short(t.sha))
		for _, f := range found {
			path := f.Path
			if path == leaks.MessagePath {
				path = "tag message"
			}
			fmt.Fprintf(a.Stdout, "  %s:%d: %s\n", path, f.Line, f.Reason)
		}
		total += len(found)
	}
	return total, nil
}

func tagFindings(n int) error {
	if n == 0 {
		return nil
	}
	return fmt.Errorf("%d private names or terms found in tag messages", n)
}

type pushRefs struct {
	local, remote []string
}

func readPushedRefs(input string) (pushRefs, error) {
	local, remote := map[string]bool{}, map[string]bool{}
	for line := range strings.SplitSeq(input, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 4 || !validPushSHA(fields[1]) {
			return pushRefs{}, errors.New("invalid pre-push ref update")
		}
		if allZero(fields[1]) {
			continue
		}
		local[fields[1]] = true
		if validPushSHA(fields[3]) && !allZero(fields[3]) {
			remote[fields[3]] = true
		}
	}
	return pushRefs{local: slices.Sorted(maps.Keys(local)), remote: slices.Sorted(maps.Keys(remote))}, nil
}

func validPushSHA(sha string) bool {
	if len(sha) != 40 && len(sha) != 64 {
		return false
	}
	for i := range len(sha) {
		if !isHexByte(sha[i]) {
			return false
		}
	}
	return true
}

// The remote tips Git supplied can only exclude commits already published.
// An empty result is conclusive. With work left, other refs at the target
// may exclude more of the history, including the base of a new branch. A
// failed local check also leaves the decision to the scan with all refs.
func pushAlreadyChecked(repo *gitx.Repo, pushed pushRefs, revisions, checked string) (bool, error) {
	available, err := localTargetObjects(repo, pushed.remote)
	if err != nil {
		return false, err
	}
	// One proof can remove at most one commit. Two commits are enough to
	// tell that this preview cannot cover the entire push.
	commits, err := pushedCommits(repo, revisions, available, checked, []string{"GIT_NO_LAZY_FETCH=1"}, "--max-count=2")
	if err != nil {
		return false, err
	}
	if len(commits) != 0 {
		return false, nil
	}
	tags, err := pushedTags(repo, pushed.local, available)
	if err != nil {
		return false, err
	}
	return len(tags) == 0, nil
}

func targetObjects(repo *gitx.Repo, targetURL string, fromInput []string) ([]string, error) {
	out, err := gitx.InOther(repo.Root, nil, "ls-remote", targetURL)
	if err != nil {
		return nil, fmt.Errorf("git ls-remote %q failed: %w", targetURL, err)
	}
	objects := map[string]bool{}
	for _, sha := range fromInput {
		objects[sha] = true
	}
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 {
			objects[fields[0]] = true
		}
	}
	return localTargetObjects(repo, slices.Sorted(maps.Keys(objects)))
}

func localTargetObjects(repo *gitx.Repo, shas []string) ([]string, error) {
	if len(shas) == 0 {
		return nil, nil
	}
	input := strings.Join(shas, "\n") + "\n"
	checked, err := repo.GitInput(strings.NewReader(input), []string{"GIT_NO_LAZY_FETCH=1"}, "cat-file", "--batch-check")
	if err != nil {
		return nil, fmt.Errorf("checking target objects locally: %w", err)
	}
	var localObjects []string
	for line := range strings.SplitSeq(strings.TrimSpace(checked), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 {
			localObjects = append(localObjects, fields[0])
		}
	}
	return localObjects, nil
}

func pushedCommits(repo *gitx.Repo, revisions string, exclusions []string, checked string, env []string, options ...string) ([]string, error) {
	// The revisions go on stdin: a target with thousands of refs is past
	// the command line length Windows allows.
	if len(exclusions) > 0 {
		revisions += "--not\n" + strings.Join(exclusions, "\n") + "\n"
	}
	args := append([]string{"rev-list", "--reverse", "--parents", "--stdin"}, options...)
	out, err := repo.GitInput(strings.NewReader(revisions), env, args...)
	if err != nil {
		return nil, err
	}
	out = strings.TrimSpace(out)
	if out == "" {
		return nil, nil
	}
	commits := strings.Split(out, "\n")
	if checked != "" {
		commits = withoutCheckedCommit(commits, checked)
	}
	return commits, nil
}

func allZero(s string) bool {
	return s != "" && strings.Trim(s, "0") == ""
}
