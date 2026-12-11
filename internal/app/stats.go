package app

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/tasks"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

// StatsOptions select what graft stats reports.
type StatsOptions struct {
	Since time.Time
	Until time.Time
	By    string
	// Project is a project root; empty with All unset means the current
	// project.
	Project string
	All     bool
	// Task, when set, breaks that task down into its steps, or with Tests
	// takes only its tests.
	Task string
	In   string
	// Tests reports the tests instead of the tasks.
	Tests bool
	// MaxLoad, when set, takes only the runs whose load stayed below it.
	MaxLoad  float64
	Value    string
	MinRuns  int
	Failures bool
	// Refused reports the raw git commits the hook refused instead of the tasks.
	Refused bool
}

// overLimitsShown is how many tasks over their limits a report names, the
// farthest over first: every worktree of a project is a project of its own.
const overLimitsShown = 10

// testsLimit is how many tests and packages the tests report ranks.
const testsLimit = 20

// Stats prints the recorded resource use of tasks, the heaviest in memory
// first.
func (a *App) Stats(o StatsOptions) error {
	path, err := stats.Path()
	if err != nil {
		return err
	}
	since := o.Since
	f, where, err := a.statsFilter(o, since)
	if err != nil {
		return err
	}
	if o.Refused {
		return a.statsRefused(f.Project, where, since, o.Until)
	}
	if o.Tests {
		return a.statsTests(path, stats.TestFilter{Since: since, Until: o.Until, Project: f.Project, Task: o.Task, MaxLoad: o.MaxLoad}, where+calmNote(o.MaxLoad))
	}
	var recs []stats.Record
	var malformed int
	var journalStart time.Time
	recs, malformed, journalStart, err = loadStatsRecords(path, since, f.Project, o)
	if err != nil {
		return err
	}
	if malformed > 0 {
		fmt.Fprintf(a.Stderr, "graft: %s: %d malformed line(s) left out\n", path, malformed)
	}
	if !o.Until.IsZero() {
		recs = beforeUntil(recs, o.Until)
	}
	first, err := statsReportStart(path, since, recs, journalStart, o)
	if err != nil {
		return err
	}
	if o.Failures {
		return a.statsFailures(recs, f, where, since, first)
	}
	if o.Value != "" {
		return a.statsValue(recs, f, o)
	}
	if o.By == "repo" {
		if !o.All {
			return fmt.Errorf("--by repo requires --all")
		}
		return a.statsTasks(recs, path, f, o, where, since, first)
	}
	if o.By != "" {
		return a.statsBy(recs, f, o, where, since)
	}
	return a.statsTasks(recs, path, f, o, where, since, first)
}

func loadStatsRecords(path string, since time.Time, project string, o StatsOptions) ([]stats.Record, int, time.Time, error) {
	if o.Value != "" {
		recs, malformed, err := stats.Load(path, since)
		return recs, malformed, time.Time{}, err
	}
	if o.Failures && o.In != "" {
		project = ""
	}
	return stats.LoadProjectWithStart(path, since, project)
}

func statsReportStart(path string, since time.Time, recs []stats.Record, journalStart time.Time, o StatsOptions) (time.Time, error) {
	first := earliest(recs, func(r *stats.Record) time.Time { return r.Time })
	if !journalStart.IsZero() && (first.IsZero() || journalStart.Before(first)) {
		first = journalStart
	}
	if o.Failures || o.Value == "" && o.By == "" {
		start, err := stats.LogStart(path, since)
		if err != nil {
			return first, err
		}
		if !start.IsZero() && (first.IsZero() || start.Before(first)) {
			first = start
		}
	}
	return first, nil
}

func (a *App) statsRefused(project, where string, since, until time.Time) error {
	refused, malformed, err := stats.LoadRefusedCommits(since, project)
	if err != nil {
		return err
	}
	if malformed > 0 {
		fmt.Fprintf(a.Stderr, "graft: the refused commits: %d malformed line(s) left out\n", malformed)
	}
	if !until.IsZero() {
		kept := refused[:0]
		for _, r := range refused {
			if r.Time.Before(until) {
				kept = append(kept, r)
			}
		}
		refused = kept
	}
	start := since.Local().Format("2006-01-02 15:04")
	if len(refused) == 0 {
		a.printf("no raw git commits refused in %s since %s%s", where, start, untilText(until))
		return nil
	}
	bypassed := 0
	for _, r := range refused {
		if r.Kind == stats.KindBypass {
			bypassed++
		}
	}
	summary := plural(len(refused)-bypassed, "raw git commit") + " refused"
	if bypassed > 0 {
		summary += ", " + plural(bypassed, "commit") + " past the hook (--no-verify)"
	}
	a.printf("%s in %s since %s%s", summary, where, start, untilText(until))
	tw := tabwriter.NewWriter(a.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "TIME\tPROJECT/TREE\tBRANCH\tSESSION\tKIND")
	for _, r := range refused {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.Time.Local().Format("2006-01-02 15:04:05"), r.Project, cmp.Or(r.Branch, "-"), cmp.Or(r.Session, "-"), cmp.Or(r.Kind, "refused"))
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("formatting the refused commits: %w", err)
	}
	return nil
}

func beforeUntil(recs []stats.Record, until time.Time) []stats.Record {
	kept := recs[:0]
	for i := range recs {
		if recs[i].Time.Before(until) {
			kept = append(kept, recs[i])
		}
	}
	return kept
}

type waitGroup struct {
	wait         float64
	waited, runs int
}

func (a *App) statsBy(recs []stats.Record, f stats.Filter, o StatsOptions, where string, since time.Time) error {
	groups := map[string]waitGroup{}
	type nestedTotal struct {
		wait         float64
		waited, runs int
	}
	var nested nestedTotal
	var selected []int
	for i := range recs {
		r := &recs[i]
		if r.Kind != stats.KindTask || r.Time.Before(f.Since) || (f.Project != "" && r.Project != f.Project) || !calmStats(r, f.MaxLoad) {
			continue
		}
		selected = append(selected, i)
	}
	nestedWaits := stats.NestedWaits(recs, selected)
	for _, i := range selected {
		r := &recs[i]
		if nestedWaits[i] {
			nested.runs++
			nested.wait += r.WaitS
			if r.WaitS > 0 {
				nested.waited++
			}
			continue
		}
		key := r.Here
		if o.By == "profile-task" {
			key = r.Profile + "/" + r.Task
		}
		if key == "" {
			key = "(none)"
		}
		g := groups[key]
		g.runs++
		g.wait += r.WaitS
		if r.WaitS > 0 {
			g.waited++
		}
		groups[key] = g
	}
	byWait := make([]string, 0, len(groups))
	for key := range groups {
		byWait = append(byWait, key)
	}
	sort.Slice(byWait, func(i, j int) bool {
		a, b := groups[byWait[i]], groups[byWait[j]]
		if a.wait != b.wait {
			return a.wait > b.wait
		}
		return byWait[i] < byWait[j]
	})
	label := "HERE"
	if o.By == "profile-task" {
		label = "PROFILE/TASK"
	}
	a.printf("wait by %s in %s since %s%s", o.By, where, since.Format(time.RFC3339), untilText(o.Until))
	tw := tabwriter.NewWriter(a.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "%s\tWAIT S\tWAITED\tRUNS\n", label)
	for _, key := range byWait {
		g := groups[key]
		fmt.Fprintf(tw, "%s\t%.3f\t%d\t%d\n", key, g.wait, g.waited, g.runs)
	}
	if nested.runs > 0 {
		fmt.Fprintf(tw, "nested (already in parents)\t%.3f\t%d\t%d\n", nested.wait, nested.waited, nested.runs)
	}
	return tw.Flush()
}

func calmStats(r *stats.Record, maxLoad float64) bool {
	return maxLoad == 0 || r.LoadMax != nil && *r.LoadMax < maxLoad
}

func untilText(until time.Time) string {
	if until.IsZero() {
		return ""
	}
	return " until " + until.Format(time.RFC3339) + " (exclusive)"
}

func (a *App) statsFilter(o StatsOptions, since time.Time) (stats.Filter, string, error) {
	f := stats.Filter{Since: since, Task: o.Task, In: o.In, MaxLoad: o.MaxLoad}
	where := "every project"
	if !o.All {
		project, err := a.statsProject(o.Project)
		if err != nil {
			return f, "", err
		}
		f.Project, where = project, project
	}
	return f, where, nil
}

func (a *App) statsTasks(recs []stats.Record, path string, f stats.Filter, o StatsOptions, where string, since, first time.Time) error {
	what := "tasks"
	label := "TASK"
	if o.Task != "" {
		what, label = "task "+o.Task, "STEP"
	}
	a.printf("%s in %s%s since %s%s", what, where, calmNote(o.MaxLoad), sinceText(since, first), untilText(o.Until))
	rows, saved, err := summarizeStatsRows(recs, f, o.By == "repo")
	if err != nil {
		return fmt.Errorf("grouping stats by repository: %w", err)
	}
	return a.renderStatsTaskRows(recs, path, f, o, label, rows, saved)
}

func (a *App) renderStatsTaskRows(recs []stats.Record, path string, f stats.Filter, o StatsOptions, label string, rows []stats.Row, saved stats.Saved) error {
	if len(rows) == 0 && saved.Hits == 0 {
		return a.renderEmptyStatsTaskRows(recs, path, f, o)
	}
	if err := stats.Render(a.Stdout, rows, label, o.All); err != nil {
		return err
	}
	a.statsHostNote(recs, f)
	if o.Task == "" {
		reserveRecords := make([]stats.Record, 0, len(recs))
		for i := range recs {
			rec := &recs[i]
			if f.Project != "" && rec.Project != f.Project || o.In != "" && rec.In != o.In {
				continue
			}
			if o.MaxLoad > 0 && (rec.LoadMax == nil || *rec.LoadMax >= o.MaxLoad) {
				continue
			}
			reserveRecords = append(reserveRecords, *rec)
		}
		if line := stats.ReserveSummary(reserveRecords); line != "" {
			a.printf("%s", line)
		}
	}
	if saved.Hits > 0 {
		a.printf("%s", stats.FormatSaved(saved))
	}
	if o.Task != "" {
		return nil
	}
	over, err := a.overLimits(rows, f, o)
	if err != nil {
		return err
	}
	for _, o := range over[:min(len(over), overLimitsShown)] {
		a.printf("%s", stats.FormatOverLimit(o))
	}
	if more := len(over) - overLimitsShown; more > 0 {
		a.printf("and %d more over their limits", more)
	}
	if err := a.heavyMismatchLines(recs, path, f); err != nil {
		return err
	}
	return nil
}

func (a *App) renderEmptyStatsTaskRows(recs []stats.Record, path string, f stats.Filter, o StatsOptions) error {
	if o.Task == "" {
		if err := a.heavyMismatchLines(recs, path, f); err != nil {
			return err
		}
	}
	a.printf("nothing recorded (%s)", path)
	return nil
}

// heavyMismatchLines prints under the stats table the tasks whose heavy mark
// disagrees with their history by the admission rule of tasks, and one line
// counting the tasks that could not be told.
func (a *App) heavyMismatchLines(recs []stats.Record, path string, filter stats.Filter) error {
	limit := userconfig.DefaultLimits.Light
	if user, _, err := userconfig.Load(); err == nil {
		limit = user.Limits.Light
	}
	// Admission always measures a rolling fourteen days, independent of the
	// report's selected window. Load that window separately so an empty seven
	// day report can still explain a refusal based on older runs.
	cutoff := time.Now().Add(-stats.HeavyHistoryWindow)
	// Heavy admission is keyed by the repository's common Git directory, so
	// collect journal rows from every worktree before selecting candidates.
	historyRecs, err := heavyHistoryCandidates(path, cutoff, filter)
	if err != nil {
		return fmt.Errorf("loading heavy history candidates: %w", err)
	}
	candidates := make([]stats.Record, 0, len(recs)+len(historyRecs))
	candidates = append(candidates, recs...)
	candidates = append(candidates, historyRecs...)
	order, projects := heavyMismatchKeys(candidates, stats.Filter{Project: filter.Project})
	configs := heavyProjectConfigs{}
	noConfig, noHistory := 0, 0
	var historyErr error
	for _, key := range order {
		rows, err := stats.LoadHeavyHistory(path, "task", key.repo+"\x00"+key.task, time.Now())
		if err != nil {
			noHistory++
			historyErr = cmp.Or(historyErr, err)
			continue
		}
		// The rule a run of the task is admitted by, so that a line says
		// what the next run does.
		h := tasks.MeasureTaskHistory(rows, limit)
		if h.Count < 5 {
			continue
		}
		cfg, err := configs.newest(projects[key])
		// silent-error-handling: safe — the task is counted on the one skipped line under the table, which names the reason
		if err != nil {
			noConfig++
			continue
		}
		// Only declared project tasks can be marked.
		taskConfig := cfg.Tasks[key.task]
		if taskConfig == nil {
			continue
		}
		if !taskConfig.Heavy && h.Heavy(limit) {
			a.printf("unmarked over %s: %s in %s takes %.1fs by p90 own time (%.1fs CPU, %d runs); refused without --heavy; mark it heavy: true (user config limits.light)", limit, key.task, heavyRepoName(key.repo), h.Own, h.CPU, h.Count)
		} else if taskConfig.Heavy && h.Light(limit) {
			a.printf("marked under %s: %s in %s takes %.1fs by p90 own time (%.1fs CPU, %d runs); runs without the queue; heavy: true can go", time.Duration(float64(limit)*.8), key.task, heavyRepoName(key.repo), h.LocalOwn, h.LocalCPU, h.LocalCount)
		}
	}
	if line := heavySkippedLine(noConfig, noHistory, historyErr); line != "" {
		a.printf("%s", line)
	}
	return nil
}

func heavyHistoryCandidates(path string, cutoff time.Time, filter stats.Filter) ([]stats.Record, error) {
	historyRecs, _, _, err := stats.LoadProjectWithStart(path, cutoff, "")
	if err != nil {
		return nil, err
	}
	kept := historyRecs[:0]
	for i := range historyRecs {
		if !historyRecs[i].Time.Before(cutoff) {
			kept = append(kept, historyRecs[i])
		}
	}
	historyRecs = kept
	if filter.Project == "" {
		return historyRecs, nil
	}

	currentCommon, commonErr := gitCommonDir(filter.Project, map[string]string{})
	currentConfig, configErr := config.Load(filter.Project)
	declared := map[string]bool{}
	if configErr == nil {
		for name := range currentConfig.Tasks {
			declared[name] = true
		}
	}
	// When a project path is not a Git worktree (as in stats fixtures),
	// accept a task's unique recorded repository identity as the fallback.
	reposByTask := map[string]map[string]bool{}
	for i := range historyRecs {
		rec := &historyRecs[i]
		if reposByTask[rec.Task] == nil {
			reposByTask[rec.Task] = map[string]bool{}
		}
		reposByTask[rec.Task][cmp.Or(rec.Repo, rec.Project)] = true
	}
	selected := historyRecs[:0]
	for i := range historyRecs {
		rec := historyRecs[i]
		match := false
		if rec.Repo == "" || commonErr == nil {
			match, err = heavyHistoryRecordMatchesProject(rec, filter.Project, currentCommon)
			if err != nil {
				return nil, err
			}
		}
		if !match && commonErr != nil && declared[rec.Task] && len(reposByTask[rec.Task]) == 1 {
			match = true
		}
		if match {
			// Keep repository history identity, but use the current worktree to
			// load the task's config and pass the stats project filter.
			rec.Project = filter.Project
			selected = append(selected, rec)
		}
	}
	return selected, nil
}

// heavyHistoryRecordMatchesProject shares records by their recorded common Git
// directory. Old records without Repo retain their historical path matching.
func heavyHistoryRecordMatchesProject(record stats.Record, project, commonDir string) (bool, error) {
	if record.Repo == "" {
		return filepath.Clean(record.Project) == filepath.Clean(project), nil
	}
	recordedCommon, err := resolveStatsCommonDir(record.Repo, nil)
	if err != nil {
		return false, err
	}
	currentCommon, err := resolveStatsCommonDir(commonDir, nil)
	if err != nil {
		return false, err
	}
	return recordedCommon == currentCommon, nil
}

// heavyKey is a task of a repository: its history is shared by every
// worktree of the repository.
type heavyKey struct{ repo, task string }

// heavyRepoName names a repository by its shared Git directory: the
// directory that holds .git, or a bare repository without its .git suffix.
func heavyRepoName(repo string) string {
	dir := filepath.Clean(repo)
	if filepath.Base(dir) == ".git" {
		dir = filepath.Dir(dir)
	}
	return strings.TrimSuffix(filepath.Base(dir), ".git")
}

// heavyMismatchKeys lists the tasks in the order of their first row and, for
// each, its projects newest first: agents' worktrees go away, and the newest
// one most likely still holds a .graft.yaml.
func heavyMismatchKeys(recs []stats.Record, filter stats.Filter) ([]heavyKey, map[heavyKey][]string) {
	var order []heavyKey
	projects := map[heavyKey][]string{}
	for i := len(recs) - 1; i >= 0; i-- {
		rec := &recs[i]
		if !heavyMismatchCandidate(string(rec.Kind), rec.Task, rec.Project, filter.Project) {
			continue
		}
		key := heavyKey{cmp.Or(rec.Repo, rec.Project), rec.Task}
		list, seen := projects[key]
		if !seen {
			order = append(order, key)
		}
		if !slices.Contains(list, rec.Project) {
			projects[key] = append(list, rec.Project)
		}
	}
	slices.Reverse(order)
	return order, projects
}

// heavyProjectConfig is a project's .graft.yaml as it loaded, or why not.
type heavyProjectConfig struct {
	cfg *config.Config
	err error
}

// heavyProjectConfigs caches the .graft.yaml of each project.
type heavyProjectConfigs map[string]heavyProjectConfig

// newest returns the config of the first project whose .graft.yaml reads,
// or the error of the first that does not.
func (c heavyProjectConfigs) newest(projects []string) (*config.Config, error) {
	firstErr := errors.New("no project")
	for i, project := range projects {
		loaded, ok := c[project]
		if !ok {
			loaded.cfg, loaded.err = config.Load(project)
			c[project] = loaded
		}
		if loaded.err == nil {
			return loaded.cfg, nil
		}
		if i == 0 {
			firstErr = loaded.err
		}
	}
	return nil, firstErr
}

// heavySkippedLine is the one line under the table for the tasks with enough
// runs whose mismatch could not be told; an unreadable history names its
// first error.
func heavySkippedLine(noConfig, noHistory int, historyErr error) string {
	switch {
	case noConfig > 0 && noHistory > 0:
		return fmt.Sprintf("%d task(s) skipped: no readable .graft.yaml (%d) or heavy history (%d: %v)", noConfig+noHistory, noConfig, noHistory, historyErr)
	case noConfig > 0:
		return fmt.Sprintf("%d task(s) skipped: no readable .graft.yaml", noConfig)
	case noHistory > 0:
		return fmt.Sprintf("%d task(s) skipped: no readable heavy history (%v)", noHistory, historyErr)
	}
	return ""
}

// heavyMismatchCandidate tells whether a journal row names a task a project
// could mark; exec and gate are graft's own pseudo-tasks.
func heavyMismatchCandidate(kind, task, project, selectedProject string) bool {
	return kind == string(stats.KindTask) && task != "" && task != tasks.ExecTask && task != stats.GateTask && (selectedProject == "" || project == selectedProject)
}

func (a *App) statsHostNote(recs []stats.Record, f stats.Filter) {
	if stats.HasHost(recs, f) {
		a.printf("CPU, memory and IO for records with a host are from the sending command, not work on the host.")
	}
}

func (a *App) overLimits(rows []stats.Row, filter stats.Filter, o StatsOptions) ([]stats.OverLimit, error) {
	base, err := userconfig.LimitSettingsFor(config.ProjectLimits{})
	if err != nil {
		return nil, err
	}
	selections := map[string]userconfig.LimitSelection{}
	selectionOf := func(root string) userconfig.LimitSelection {
		if s, ok := selections[root]; ok {
			return s
		}
		s := base
		cfg, err := config.Load(root)
		switch {
		case errors.Is(err, config.ErrNotFound):
		case err != nil:
			// One project's broken config must not hide the whole report.
			fmt.Fprintf(a.Stderr, "graft: %s: %v; its limits are the user's\n", root, err)
		default:
			if s, err = userconfig.LimitSettingsFor(cfg.Limits); err != nil {
				fmt.Fprintf(a.Stderr, "graft: %s: %v; its limits are the user's\n", root, err)
				s = base
			}
		}
		selections[root] = s
		return s
	}
	return stats.OverLimitsUsing(rows, func(row *stats.Row) (time.Duration, string) {
		selection := base
		switch {
		case filter.Project != "":
			selection = selectionOf(filter.Project)
		case o.All && row.Project != "":
			root := row.Project
			if row.LimitProject != "" {
				root = row.LimitProject
			}
			selection = selectionOf(root)
		}
		if row.Label == stats.GateTask {
			return selection.Values.Gate, selection.GateSource
		}
		if row.Label == "commit" || row.Label == "amend" {
			return selection.Values.Commit, selection.CommitSource
		}
		return selection.Values.Task, selection.TaskSource
	}), nil
}

func (a *App) statsFailures(records []stats.Record, filter stats.Filter, where string, since, first time.Time) error {
	failures := stats.FailureRuns(records, filter)
	start := sinceText(since, first)
	if len(failures) == 0 {
		a.printf("no failures since %s", start)
		return nil
	}
	a.printf("failures in %s since %s", where, start)
	var headers bytes.Buffer
	tw := tabwriter.NewWriter(&headers, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "TIME\tPROJECT/TREE\tTASK\tSTEP\tEXIT")
	for _, r := range failures {
		step := r.Step
		if step == "" {
			step = "(before step)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\n", r.Time.Local().Format("2006-01-02 15:04:05"), r.Project, r.Task, step, r.Exit)
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("formatting failure report: %w", err)
	}
	rows := strings.Split(strings.TrimSuffix(headers.String(), "\n"), "\n")
	a.printf("%s", rows[0])
	for i, r := range failures {
		reason := r.Reason
		if reason == "" {
			reason = "-"
		}
		lines := strings.Split(reason, "\n")
		var block strings.Builder
		block.WriteString(rows[i+1])
		block.WriteByte('\n')
		for _, line := range lines {
			fmt.Fprintf(&block, "    %s\n", line)
		}
		a.printf("%s", strings.TrimSuffix(block.String(), "\n"))
	}
	return nil
}

func (a *App) statsValue(recs []stats.Record, f stats.Filter, o StatsOptions) error {
	var roots map[string]bool
	profile := ""
	if !o.All {
		var err error
		roots, profile, err = a.statsProjectTrees(f.Project)
		if err != nil {
			return err
		}
	}
	value, runs, err := stats.Value(recs, stats.ValueFilter{Stat: stats.ValueStat(o.Value), Task: o.Task,
		In: o.In, Since: f.Since, ProjectRoots: roots, Profile: profile, MaxLoad: o.MaxLoad})
	if err != nil {
		return err
	}
	if runs < o.MinRuns {
		return &ExitCodeError{Code: 3, Err: fmt.Errorf("--value %s: %d runs, need %d", o.Value, runs, o.MinRuns)}
	}
	formatted := fmt.Sprintf("%.3f", value)
	formatted = strings.TrimRight(strings.TrimRight(formatted, "0"), ".")
	if formatted == "" || formatted == "-0" {
		formatted = "0"
	}
	fmt.Fprintln(a.Stdout, formatted)
	return nil
}

// statsProjectTrees returns every worktree root and the profile prefix shared
// by the repository's records.
func (a *App) statsProjectTrees(root string) (map[string]bool, string, error) {
	roots := map[string]bool{root: true}
	repo, err := gitx.Open(root)
	if err != nil {
		if errors.Is(err, gitx.ErrNotRepo) {
			return roots, "", nil
		}
		return nil, "", err
	}
	out, err := repo.Git("worktree", "list", "--porcelain")
	if err != nil {
		return nil, "", fmt.Errorf("listing project worktrees: %w", err)
	}
	for line := range strings.SplitSeq(out, "\n") {
		if path, ok := strings.CutPrefix(line, "worktree "); ok {
			roots[filepath.Clean(path)] = true
		}
	}
	name := filepath.Base(filepath.Dir(repo.CommonDir))
	return roots, name, nil
}

// calmNote tells, in a report's heading, which runs --max-load kept.
func calmNote(maxLoad float64) string {
	if maxLoad == 0 {
		return ""
	}
	return fmt.Sprintf(", runs with the load below %v", maxLoad)
}

// statsTests prints the slowest tests and packages, the flaky tests and the
// tasks a graft reran to a pass; statsPath is the stats file, the tests
// file beside it.
func (a *App) statsTests(statsPath string, f stats.TestFilter, where string) error {
	oldGC := debug.SetGCPercent(30) // runtime-gc-tuning: safe — tests journal acceptance measured below 200 MB RSS at this setting
	defer debug.SetGCPercent(oldGC)
	path := stats.TestsPath(statsPath)
	rep, firstTest, malformed, err := stats.SummarizeTestFile(path, f, testsLimit)
	if err != nil {
		return err
	}
	if malformed > 0 {
		fmt.Fprintf(a.Stderr, "graft: %s: %d malformed line(s) left out\n", path, malformed)
	}
	recs, malformed, err := stats.LoadProject(statsPath, f.Since, f.Project)
	if err != nil {
		return err
	}
	if malformed > 0 {
		fmt.Fprintf(a.Stderr, "graft: %s: %d malformed line(s) left out\n", statsPath, malformed)
	}
	if !f.Until.IsZero() {
		recs = beforeUntil(recs, f.Until)
	}
	what := "tests"
	if f.Task != "" {
		what = "tests of task " + f.Task
	}
	a.printf("%s in %s since %s%s, the %d slowest by median", what, where, sinceText(f.Since, firstTest), untilText(f.Until), testsLimit)
	rep.Reruns = stats.Reruns(recs, f)
	if len(rep.Packages) == 0 && len(rep.Reruns) == 0 {
		a.printf("nothing recorded (%s); a task records its tests with tests: go", path)
		return nil
	}
	return stats.RenderTests(a.Stdout, rep, f.Project == "")
}

// statsProject is the root the records of a project carry: the given path
// made absolute, or the current repository's root.
func (a *App) statsProject(path string) (string, error) {
	if path == "" {
		repo, err := gitx.Open(a.Dir)
		if err != nil {
			return "", fmt.Errorf("%w; pass --project <path> or --all", err)
		}
		return repo.Root, nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("--project %s: %w", path, err)
	}
	// Git reports roots with symlinks resolved; a project that no longer
	// exists keeps the path as given.
	real, err := filepath.EvalSymlinks(abs)
	if errors.Is(err, os.ErrNotExist) {
		return abs, nil
	}
	if err != nil {
		return "", fmt.Errorf("--project %s: %w", path, err)
	}
	return real, nil
}

// sinceText names where a report starts: the cut asked for, or the first
// line of the log when the log starts after it.
func sinceText(since, first time.Time) string {
	const layout = "2006-01-02 15:04"
	if !first.IsZero() && first.After(since) {
		return fmt.Sprintf("%s (the log starts there, after the %s asked)", first.Local().Format(layout), since.Format(layout))
	}
	return since.Format(layout)
}

// earliest is the time of the oldest of the lines; zero for none.
func earliest[T any](lines []T, at func(*T) time.Time) time.Time {
	var first time.Time
	for i := range lines {
		if t := at(&lines[i]); first.IsZero() || t.Before(first) {
			first = t
		}
	}
	return first
}
