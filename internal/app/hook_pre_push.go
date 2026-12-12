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
)

// HookPrePush scans commits that the push target does not already contain.
// The hook is global, so it runs for any repository: one without leak
// settings or pushing elsewhere than a public target is let through before
// anything is opened, and a bare repository is read as one.
func (a *App) HookPrePush(ctx context.Context, _ string, targetURL string) error {
	settings, ok, err := leakSettings()
	if err != nil || !ok {
		return err
	}
	public, err := remoteIsPublic(ctx, targetURL, settings, a.Stderr)
	if err != nil || !public {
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
	if len(pushed.updates) == 0 && len(pushed.newBranches) == 0 {
		return nil
	}
	exclusions, err := pushExclusions(repo, targetURL, pushed)
	if err != nil {
		return err
	}
	tags, err := pushedTags(repo, slices.Concat(pushed.updates, pushed.newBranches), exclusions)
	if err != nil {
		return err
	}
	commits, err := commitsForPush(repo, pushed, exclusions)
	if err != nil {
		return err
	}
	checked, urls, proofOK, err := checkedLeakCommit(repo)
	if err != nil {
		return fmt.Errorf("reading pre-push leak proof: %w", err)
	}
	if proofOK && checked != "" && slices.Contains(urls, targetURL) {
		commits = withoutCheckedCommit(commits, checked)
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
	data, err := os.ReadFile(filepath.Join(repo.CommonDir, "graft-leak-check-"+token))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil, false, nil
		}
		return "", nil, false, err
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
	updates, newBranches, remote []string
	lookup                       bool
}

func readPushedRefs(input string) (pushRefs, error) {
	updates, newBranches, remote := map[string]bool{}, map[string]bool{}, map[string]bool{}
	var lookup bool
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
		if validPushSHA(fields[3]) && allZero(fields[3]) && strings.HasPrefix(fields[2], "refs/heads/") {
			newBranches[fields[1]] = true
			continue
		}
		updates[fields[1]] = true
		if !validPushSHA(fields[3]) || allZero(fields[3]) {
			lookup = true
			continue
		}
		remote[fields[3]] = true
	}
	return pushRefs{
		updates:     slices.Sorted(maps.Keys(updates)),
		newBranches: slices.Sorted(maps.Keys(newBranches)),
		remote:      slices.Sorted(maps.Keys(remote)),
		lookup:      lookup,
	}, nil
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

func pushExclusions(repo *gitx.Repo, targetURL string, pushed pushRefs) ([]string, error) {
	if !pushed.lookup {
		available, err := localTargetObjects(repo, pushed.remote)
		if err != nil {
			return nil, err
		}
		if len(available) == len(pushed.remote) {
			return available, nil
		}
	}
	return targetObjects(repo, targetURL, pushed.remote)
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

func commitsForPush(repo *gitx.Repo, pushed pushRefs, exclusions []string) ([]string, error) {
	full, err := pushedCommits(repo, pushed.newBranches, nil)
	if err != nil {
		return nil, err
	}
	updates, err := pushedCommits(repo, pushed.updates, exclusions)
	if err != nil {
		return nil, err
	}
	if len(full) == 0 {
		return updates, nil
	}
	// A new branch needs its entire history, even when another ref in the
	// same push supplies a remote base. Scan shared commits only once.
	seen := make(map[string]bool, len(full))
	for _, entry := range full {
		sha, _, _ := strings.Cut(entry, " ")
		seen[sha] = true
	}
	for _, entry := range updates {
		sha, _, _ := strings.Cut(entry, " ")
		if !seen[sha] {
			full = append(full, entry)
		}
	}
	return full, nil
}

func pushedCommits(repo *gitx.Repo, local, exclusions []string) ([]string, error) {
	if len(local) == 0 {
		return nil, nil
	}
	// The revisions go on stdin: a target with thousands of refs is past
	// the command line length Windows allows.
	input := strings.Join(local, "\n") + "\n"
	if len(exclusions) > 0 {
		input += "--not\n" + strings.Join(exclusions, "\n") + "\n"
	}
	out, err := repo.GitInput(strings.NewReader(input), nil, "rev-list", "--reverse", "--parents", "--stdin")
	if err != nil {
		return nil, err
	}
	out = strings.TrimSpace(out)
	if out == "" {
		return nil, nil
	}
	return strings.Split(out, "\n"), nil
}

func allZero(s string) bool {
	return s != "" && strings.Trim(s, "0") == ""
}
