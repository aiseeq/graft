package app

import (
	"context"
	"errors"
	"fmt"
	"html"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/deploy"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/jira"
)

// publishReleasePage publishes what the release took out on the release
// page in Confluence. The release is live by now, so a failure is printed
// and returned for the exit status.
func (a *App) publishReleasePage(ctx context.Context, r *deployRun) error {
	if r.target.ReleasePage == nil {
		return nil
	}
	a.collectDeliveredDormant(ctx, r)
	if err := a.releasePage(ctx, r, r.target.ReleasePage); err != nil {
		fmt.Fprintf(a.Stderr, "graft: release page NOT PUBLISHED: %v\n", err)
		return fmt.Errorf("the release page is not published: %w", err)
	}
	return nil
}

// pageRelease names the release by the window's version, the hotfix's or
// the approved versions it took items from, with its day.
func pageRelease(r *deployRun) ([]string, string, error) {
	rv := r.target.ReleaseVersion
	switch {
	case r.hotfix && rv != nil && rv.HotfixTemplate != nil:
		day := hotfixDay(r)
		return []string{rv.HotfixTemplate.Format(day)}, day.Format(time.DateOnly), nil
	case r.hotfix && rv != nil:
		return nil, "", errors.New("a hotfix has no release name: set release_version.hotfix")
	case rv != nil:
		occ := deploy.Next(r.target.Window, r.now)
		return []string{rv.Template.Format(occ.Start)}, occ.Date, nil
	case len(r.approvedVersions) > 0:
		return r.approvedVersions, r.now.Format(time.DateOnly), nil
	default:
		message := "no approved version names the release (deployed with --unapproved, or a hotfix?); configure release_version to name the page"
		if frozen := r.freezeForOwnedTarget(); frozen != nil && frozen.branch == r.branch {
			message += "; freeze stays active because the release page is not published"
		}
		return nil, "", errors.New(message)
	}
}

func (a *App) releasePage(ctx context.Context, r *deployRun, p *config.ReleasePage) error {
	if r.approvalCollectionErr != nil {
		return fmt.Errorf("approval collection failed: %w", r.approvalCollectionErr)
	}
	names, date, err := pageRelease(r)
	if err != nil {
		return err
	}
	title := strings.ReplaceAll(p.Title, "{release}", strings.Join(names, ", "))
	client, err := jiraClient()
	if err != nil {
		return err
	}
	shipped, allShipped := pageShipped(r)
	moved, err := withheldItems(r, allShipped)
	if err != nil {
		return err
	}
	section, err := buildSection(ctx, client, p, r, shipped, moved, a.warn)
	if err != nil {
		return err
	}
	if frozen := r.freezeForOwnedTarget(); frozen != nil && frozen.branch == r.branch {
		journal, err := a.freezeJournal(r.repo, r.cfg, frozen, p)
		if err != nil {
			return err
		}
		section += journal
	}
	space, err := client.PageSpace(ctx, p.Parent)
	if err != nil {
		return err
	}
	page, found, err := client.FindPage(ctx, space, title)
	if err != nil {
		return err
	}
	if !found {
		header, err := pageHeader(ctx, client, p, r, names, date)
		if err != nil {
			return err
		}
		page, err = client.CreatePage(ctx, space, p.Parent, title, header+section)
		if err != nil {
			return err
		}
		a.printf("release page %q published: %s", title, page.URL)
		return nil
	}
	heading := buildHeading(p, r)
	if strings.Contains(page.Body, heading) {
		journalHeading := "<h3>" + html.EscapeString(p.Label("freeze_journal")) + "</h3>"
		if strings.Contains(section, journalHeading) {
			body := replaceFreezeJournal(page.Body, heading, journalHeading, section[strings.Index(section, journalHeading):])
			if body != page.Body {
				if _, err := client.UpdatePage(ctx, page, body, "freeze journal "+r.version); err != nil {
					return err
				}
			}
		}
		a.printf("release page %q already lists build %s: %s", title, r.version, page.URL)
		return nil
	}
	if page, err = client.UpdatePage(ctx, page, page.Body+section, "build "+r.version); err != nil {
		return err
	}
	a.printf("release page %q: build %s added: %s", title, r.version, page.URL)
	return nil
}

// pageShipped separates ordinary rows from exceptions while keeping every
// shipped item out of the list of work waiting for the next release.
func pageShipped(r *deployRun) ([]string, []string) {
	if r.hotfix {
		return r.hotfixItems, r.hotfixItems
	}
	shipped := slices.DeleteFunc(slices.Clone(r.passed), func(key string) bool {
		return len(r.approvalItemExceptions[key]) > 0
	})
	all := append(slices.Clone(shipped), slices.Collect(maps.Keys(r.approvalItemExceptions))...)
	for _, failure := range r.approvalExceptions {
		all = append(all, failure.keys...)
	}
	return shipped, all
}

func replaceFreezeJournal(body, build, heading, journal string) string {
	buildStart := strings.Index(body, build)
	if buildStart < 0 {
		return body + journal
	}
	buildEnd := len(body)
	if next := strings.Index(body[buildStart+len(build):], "<h2>"); next >= 0 {
		buildEnd = buildStart + len(build) + next
	}
	section := body[buildStart:buildEnd]
	start := strings.Index(section, heading)
	if start < 0 {
		return body[:buildEnd] + journal + body[buildEnd:]
	}
	end := strings.Index(section[start:], "</ul>")
	if end < 0 {
		return body[:buildStart+start] + journal + body[buildEnd:]
	}
	end += start + len("</ul>")
	return body[:buildStart+start] + journal + body[buildStart+end:]
}

func (a *App) freezeJournal(repo *gitx.Repo, cfg *config.Config, f *activeFreeze, p *config.ReleasePage) (string, error) {
	tags, err := freezeLogTags(repo, cfg, f)
	if err != nil {
		return "", err
	}
	if len(tags) == 0 {
		return "", nil
	}
	names := slices.Sorted(maps.Keys(tags))
	contents, err := readRemoteTags(repo, tags)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("<h3>" + html.EscapeString(p.Label("freeze_journal")) + "</h3><ul>")
	for _, tag := range names {
		refs := tags[tag]
		if len(refs) == 0 {
			return "", fmt.Errorf("freeze journal tag %s has no remote ref", tag)
		}
		line, err := freezeJournalLine(tag, contents[tag])
		if err != nil {
			return "", err
		}
		b.WriteString("<li>" + html.EscapeString(line) + "</li>")
	}
	b.WriteString("</ul>")
	return b.String(), nil
}

func freezeJournalLine(tag, contents string) (string, error) {
	name := tag[strings.LastIndex(tag, "/")+1:]
	parts := strings.Split(name, "-")
	if len(parts) < 3 {
		return "", fmt.Errorf("invalid freeze journal tag %s", tag)
	}
	when, err := freezeLogTime(tag)
	if err != nil {
		return "", err
	}
	kind := parts[len(parts)-1]
	var target, commit, reason string
	if _, body, ok := strings.Cut(contents, "\n\n"); ok {
		for line := range strings.SplitSeq(body, "\n") {
			key, value, ok := strings.Cut(line, ": ")
			if !ok {
				continue
			}
			switch key {
			case "target":
				target = value
			case "commit":
				commit = gitx.Short(value)
			case "reason":
				reason = value
			}
		}
	}
	if target == "" || commit == "" {
		return "", fmt.Errorf("freeze journal tag %s lacks target or commit", tag)
	}
	return fmt.Sprintf("%s %s %s at %s: %s", kind, target, commit, when.Format("2006-01-02 15:04:05 UTC"), reason), nil
}

// withheldItems are the items of the commits this release withheld, the
// ones it takes out aside: they wait for the next release.
func withheldItems(r *deployRun, shipped []string) ([]string, error) {
	keyRe := projectKeyRe(r.cfg)
	var keys []string
	for _, sha := range append(slices.Clone(r.withheld), r.pageWithheld...) {
		c, err := oneCommit(r.repo, sha)
		if err != nil {
			return nil, fmt.Errorf("withheld commit %s: %w", gitx.Short(sha), err)
		}
		for _, k := range itemKeys(keyRe, r.target.ApprovedRelease, c) {
			if !slices.Contains(shipped, k) {
				keys = append(keys, k)
			}
		}
	}
	return uniqueSorted(keys), nil
}

// pageHeader is the table a new page starts with: the release, its day and
// the target.
func pageHeader(ctx context.Context, client *jira.Client, p *config.ReleasePage, r *deployRun, names []string, date string) (string, error) {
	var links []string
	for _, name := range names {
		link := html.EscapeString(name)
		project, v, found, err := findProjectVersion(ctx, client, r.cfg.ReleaseNotes.Jira.ProjectKeys, name)
		if err != nil {
			return "", err
		}
		if found {
			link = anchor(client.VersionURL(project, v.ID), name)
		}
		links = append(links, link)
	}
	var b strings.Builder
	b.WriteString("<table><tbody>")
	for _, row := range [][2]string{{"release", strings.Join(links, ", ")}, {"date", html.EscapeString(date)}, {"target", html.EscapeString(r.name)}} {
		b.WriteString("<tr><th>" + html.EscapeString(p.Label(row[0])) + "</th><td>" + row[1] + "</td></tr>")
	}
	b.WriteString("</tbody></table>")
	return b.String(), nil
}

func findProjectVersion(ctx context.Context, client *jira.Client, projects []string, name string) (string, jira.Version, bool, error) {
	for _, project := range projects {
		versions, err := client.ProjectVersions(ctx, project)
		if err != nil {
			return "", jira.Version{}, false, err
		}
		if i := slices.IndexFunc(versions, func(v jira.Version) bool { return v.Name == name }); i >= 0 {
			return project, versions[i], true, nil
		}
	}
	return "", jira.Version{}, false, nil
}

func findProjectVersionIDs(ctx context.Context, client *jira.Client, projects, ids []string) (string, bool, error) {
	for _, project := range projects {
		versions, err := client.ProjectVersions(ctx, project)
		if err != nil {
			return "", false, err
		}
		if i := slices.IndexFunc(versions, func(v jira.Version) bool { return slices.Contains(ids, v.ID) }); i >= 0 {
			return versions[i].Name, true, nil
		}
	}
	return "", false, nil
}

// buildHeading names the build a section is about.
func buildHeading(p *config.ReleasePage, r *deployRun) string {
	text := strings.NewReplacer("{version}", r.version, "{short}", gitx.Short(r.head)).Replace(p.Label("build"))
	return "<h2>" + html.EscapeString(text) + "</h2>"
}

// buildSection lists the items of one build: changes, fixes and the items
// that wait for the next release.
func buildSection(ctx context.Context, client *jira.Client, p *config.ReleasePage, r *deployRun, shipped, moved []string, warn func(string, ...any)) (string, error) {
	read := func(keys []string) ([]jira.Issue, error) {
		var out []jira.Issue
		for _, k := range keys {
			issue, err := client.Issue(ctx, k)
			if err != nil {
				return nil, err
			}
			out = append(out, issue)
		}
		return out, nil
	}
	items, err := read(shipped)
	if err != nil {
		return "", err
	}
	// Work let out by a linked outside_version entry is not in the version:
	// it is listed only as shipping dormant.
	linked := linkedOutside(r.dormantItems)
	kept := items[:0]
	for i := range items {
		if _, ok := linked[items[i].Key]; !ok {
			kept = append(kept, items[i])
		}
	}
	items = kept
	waiting, err := read(moved)
	if err != nil {
		return "", err
	}
	// Subtasks are grouped before fixes are told from changes: a subtask of a
	// fix type folds into its parent too. A technical parent's row is a
	// change; any other parent goes by its own type.
	rows := items
	var technical []jira.Issue
	if p.Subtasks == "parent" {
		rows, technical = groupSubtasks(ctx, client, p, items, warn)
		var technicalMoved []jira.Issue
		waiting, technicalMoved = groupSubtasks(ctx, client, p, waiting, warn)
		waiting = append(waiting, technicalMoved...)
	}
	var changes, fixes []jira.Issue
	for k := range rows {
		if slices.Contains(p.FixTypes, rows[k].Type) {
			fixes = append(fixes, rows[k])
		} else {
			changes = append(changes, rows[k])
		}
	}
	changes = append(changes, technical...)
	var b strings.Builder
	b.WriteString(buildHeading(p, r))
	for _, part := range []struct {
		label  string
		issues []jira.Issue
	}{{"changes", changes}, {"fixes", fixes}, {"moved", waiting}} {
		if len(part.issues) == 0 {
			continue
		}
		b.WriteString("<h3>" + html.EscapeString(p.Label(part.label)) + "</h3>")
		b.WriteString(issueTable(client, p, part.issues))
	}
	var dormant []config.DormantReleaseItem
	if ar := r.target.ApprovedRelease; ar != nil {
		dormant = config.UniqueDormant(dormant, r.dormantItems)
		for i := range items {
			issue := &items[i]
			if item, ok := ar.DormantFor(issue.Key, issue.Parent); ok {
				dormant = config.UniqueDormant(dormant, []config.DormantReleaseItem{shownDormant(item, linked)})
			}
		}
	}
	if len(dormant) > 0 {
		b.WriteString("<h3>ships dormant</h3><ul>")
		for _, item := range dormant {
			b.WriteString("<li>" + html.EscapeString(item.Line()) + "</li>")
		}
		b.WriteString("</ul>")
	}
	exceptions := exceptionSection(p, r)
	b.WriteString(exceptions)
	if len(items) == 0 && len(waiting) == 0 && exceptions == "" {
		b.WriteString("<p>" + html.EscapeString(p.Label("none")) + "</p>")
	}
	return b.String(), nil
}

func exceptionSection(p *config.ReleasePage, r *deployRun) string {
	if len(r.approvalExceptions) == 0 && len(r.approvalReasons) == 0 && len(r.approvalItemExceptions) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("<h3>" + html.EscapeString(p.Label("exceptions")) + "</h3><ul>")
	for _, failure := range r.approvalExceptions {
		line := failure.line()
		if len(failure.keys) > 0 {
			line += " (" + strings.Join(failure.keys, ", ") + ")"
		}
		b.WriteString("<li>" + html.EscapeString(line) + "</li>")
	}
	for _, key := range slices.Sorted(maps.Keys(r.approvalItemExceptions)) {
		for _, reason := range r.approvalItemExceptions[key] {
			b.WriteString("<li>" + html.EscapeString(key+": "+reason) + "</li>")
		}
	}
	for _, reason := range r.approvalReasons {
		b.WriteString("<li>" + html.EscapeString(reason) + "</li>")
	}
	b.WriteString("</ul>")
	return b.String()
}

// groupSubtasks hides subtasks and inserts their parent once when it is not
// already listed in this section. Parents with a configured technical label
// use the technical summary; other parents keep their Jira fields. A parent
// Jira does not give keeps a technical row without a type and emits a warning.
func groupSubtasks(ctx context.Context, client *jira.Client, p *config.ReleasePage, issues []jira.Issue, warn func(string, ...any)) ([]jira.Issue, []jira.Issue) {
	listed := make(map[string]bool, len(issues))
	for i := range issues {
		listed[issues[i].Key] = true
	}
	parents := make(map[string]jira.Issue)
	var grouped []jira.Issue
	var technical []jira.Issue
	for i := range issues {
		issue := &issues[i]
		if !issue.Subtask || issue.Parent == "" {
			grouped = append(grouped, *issue)
			continue
		}
		if listed[issue.Parent] {
			continue
		}
		if _, seen := parents[issue.Parent]; seen {
			continue
		}
		parent, err := client.Issue(ctx, issue.Parent)
		if err != nil {
			warn("release page: %s, the parent of %s, is listed without its type: %v", issue.Parent, issue.Key, err)
			parent = jira.Issue{Key: issue.Parent, Summary: p.Label("technical")}
			parents[issue.Parent] = parent
			technical = append(technical, parent)
			continue
		}
		parents[issue.Parent] = parent
		if slices.ContainsFunc(parent.Labels, func(label string) bool { return slices.Contains(p.TechnicalLabels, label) }) {
			parent.Summary = p.Label("technical")
			technical = append(technical, parent)
		} else {
			grouped = append(grouped, parent)
		}
	}
	return grouped, technical
}

func issueTable(client *jira.Client, p *config.ReleasePage, issues []jira.Issue) string {
	var b strings.Builder
	b.WriteString("<table><tbody><tr>")
	for _, h := range []string{"issue", "summary", "type"} {
		b.WriteString("<th>" + html.EscapeString(p.Label(h)) + "</th>")
	}
	b.WriteString("</tr>")
	for k := range issues {
		i := &issues[k]
		b.WriteString("<tr><td>" + anchor(client.IssueURL(i.Key), i.Key) + "</td><td>" + html.EscapeString(i.Summary) + "</td><td>" + html.EscapeString(i.Type) + "</td></tr>")
	}
	b.WriteString("</tbody></table>")
	return b.String()
}

func anchor(href, text string) string {
	return `<a href="` + html.EscapeString(href) + `">` + html.EscapeString(text) + "</a>"
}

// linkedOutside are the outside_version entries the gate linked to this
// release, by key.
func linkedOutside(items []config.DormantReleaseItem) map[string]config.DormantReleaseItem {
	linked := map[string]config.DormantReleaseItem{}
	for _, item := range items {
		if item.OutsideVersion != "" {
			linked[item.Key] = item
		}
	}
	return linked
}

// shownDormant is how an entry is shown: an outside_version entry the gate
// did not link to this release ships dormant as the old form.
func shownDormant(item config.DormantReleaseItem, linked map[string]config.DormantReleaseItem) config.DormantReleaseItem {
	if _, ok := linked[item.Key]; item.OutsideVersion != "" && !ok {
		return item.Plain()
	}
	return item
}
