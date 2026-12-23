package config

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Deploy configures graft deploy: the common steps around a project's own
// deploy script.
type Deploy struct {
	// Remote whose branch HEAD must match before a deploy.
	Remote string `yaml:"remote"`
	// Branch, when set, is the only branch deployed; otherwise the current
	// branch is compared with its counterpart on Remote.
	Branch string `yaml:"branch"`
	// Untracked limits the untracked-files check to these paths; by default
	// any untracked file (not ignored) blocks a deploy.
	Untracked []string                 `yaml:"untracked"`
	Targets   map[string]*DeployTarget `yaml:"targets"`
	Hotfix    *Hotfix                  `yaml:"hotfix"`
	// LoadWait measures how long the heavy tasks of a deploy, and of the
	// grafts its script starts, wait for a busy machine: one budget for
	// the whole deploy.
	LoadWait LoadWait `yaml:"load_wait"`
}

// LoadWait is a deploy's budget for waiting on a busy machine. It measures
// the wait and stops nothing: a task that spends it says so once and waits
// for its admission on.
type LoadWait struct {
	// Budget is the whole deploy's; DefaultLoadWait when unset.
	Budget time.Duration `yaml:"budget"`
	// Then is read no more: whatever it says, a task waits for its admission
	// past the budget, neither failing nor starting over the limit. The key
	// set, to any value, null, a list or a mapping too, is warned about: its
	// node is kept only to tell it is there.
	Then yaml.Node `yaml:"then"`
}

// warnings is where parsing warns of keys it reads no more.
var warnings io.Writer = os.Stderr

// nodeText names a YAML value for a warning: a scalar quoted, null, a list
// or a mapping by its kind.
func nodeText(n yaml.Node) string {
	switch {
	case n.Kind == yaml.ScalarNode && n.Tag == "!!null":
		return "null"
	case n.Kind == yaml.ScalarNode:
		return strconv.Quote(n.Value)
	case n.Kind == yaml.SequenceNode:
		return "a list"
	case n.Kind == yaml.MappingNode:
		return "a mapping"
	case n.Kind == yaml.AliasNode && n.Alias != nil:
		return nodeText(*n.Alias)
	}
	return "a value"
}

// DefaultLoadWait is a deploy's budget for waiting when it sets none.
const DefaultLoadWait = 10 * time.Minute

// DeployTarget is one place the project deploys to.
type DeployTarget struct {
	Env string `yaml:"env"`
	// Deps are tasks run after the requires check and before the sudo
	// prompt and the deploy script, the way a task's deps run.
	Deps []string `yaml:"deps"`
	// Run is the project's deploy script, run on this machine in the
	// foreground.
	Run Command `yaml:"run"`
	// Version prints the version currently deployed, run in Env.
	Version EnvCommand `yaml:"version"`
	// Requires names a target that must already run the version being
	// deployed (prod after test).
	Requires string `yaml:"requires"`
	// Freeze holds the required target to a Jira release branch during acceptance.
	Freeze *Freeze `yaml:"freeze"`
	// Confirm is "sudo": a sudo prompt in the foreground after the checks
	// and deps, before the deploy script runs.
	Confirm          string            `yaml:"confirm"`
	ReviewGuard      *ReviewGuard      `yaml:"review_guard"`
	ReviewerReminder *ReviewerReminder `yaml:"reviewer_reminder"`
	DeployedSHA      *DeployedSHA      `yaml:"deployed_sha"`
	ReleaseNotes     *TargetNotes      `yaml:"release_notes"`
	// ApprovedRelease lets out only commits that name an item in one of the
	// statuses, of a version every approver approved, or both.
	ApprovedRelease *ApprovedRelease `yaml:"approved_release"`
	// MergeIntoTrunk records a branch other than the trunk on the trunk once
	// the target runs it, by a merge keeping the trunk's tree, when the
	// trunk has all the branch's work by content.
	MergeIntoTrunk bool `yaml:"merge_into_trunk"`
	// Window is when the target takes releases; a hotfix goes any time.
	Window *Window `yaml:"window"`
	// ReleaseVersion keeps the Jira versions of the windows.
	ReleaseVersion *ReleaseVersion `yaml:"release_version"`
	// ReleasePage publishes the release notes page in Confluence.
	ReleasePage *ReleasePage `yaml:"release_page"`
	// Integrations refuses a release that the target from Requires runs with
	// an integration this target does not configure.
	Integrations *Integrations `yaml:"integrations"`
	// Status runs in Env; {args} receives what follows --.
	Status EnvCommand `yaml:"status"`
	// Logs runs in Env; {lines} is filled in, {args} receives what
	// follows --.
	Logs string `yaml:"logs"`
	// DotEnv and DotEnvSets are the .env keys the deploy script gets, as
	// for tasks.
	DotEnv     []DotEnvKey `yaml:"dotenv"`
	DotEnvSets []string    `yaml:"dotenv_sets"`
	// Keys is DotEnv with the sets merged in.
	Keys []DotEnvKey `yaml:"-"`
}

// ReviewGuard blocks deployment while another Jira account is reviewing
// an item in one of the configured acceptance statuses.
type ReviewGuard struct {
	Statuses    []string `yaml:"statuses"`
	JiraVersion string   `yaml:"jira_version"`
}

// ReviewerReminder reports issues still under review after deployment.
type ReviewerReminder struct {
	Statuses []string `yaml:"statuses"`
}

// Freeze configures a release freeze on a target that requires the acceptance target.
type Freeze struct {
	// Branch is the release branch template; {version} is the version name
	// without approved_release.prefix. It defaults to release/{version}.
	Branch string `yaml:"branch"`
	// Types may join the frozen version after the freeze was cut.
	Types []string `yaml:"types"`
	// Advisory names tasks that warn and are journaled when they fail on the
	// frozen branch during deploy and the commit gate.
	Advisory []string `yaml:"advisory"`
}

// Integrations compares the integrations two targets configure.
type Integrations struct {
	// Command prints one integration a line, the ones the environment's
	// configuration turns on; it runs in the environment of this target and
	// of the target from requires. With {staged} in it, it asks the build
	// the deploy script uploaded: the script calls graft deploy
	// check-integrations <path> once the build is there.
	Command EnvCommand `yaml:"command"`
	// Running is what {staged} is on the target from requires, which runs
	// the release already: the path of the build it runs.
	Running string `yaml:"running"`
	// Exceptions is a file of "integration|reason" lines: integrations the
	// target from requires runs and this one leaves off on purpose.
	Exceptions string `yaml:"exceptions"`
}

// StagedPlaceholder in Integrations.Command is the build the command asks.
const StagedPlaceholder = "{staged}"

// Staged tells whether the command asks the uploaded build.
func (i *Integrations) Staged() bool {
	return strings.Contains(i.Command.Shell, StagedPlaceholder) ||
		slices.ContainsFunc(i.Command.Argv, func(w string) bool { return strings.Contains(w, StagedPlaceholder) })
}

// DeployedSHA is a file in the target environment recording the deployed
// commit; release notes cover the commits since the previous one.
type DeployedSHA struct {
	Path string `yaml:"path"`
	Sudo bool   `yaml:"sudo"`
}

// TargetNotes turns release notes on for a target.
type TargetNotes struct {
	// Transitions move the delivered items: an item in a status no
	// transition moves from, paused say, keeps its status.
	Transitions []NoteTransition `yaml:"transitions"`
	// OldTransition and OldFrom are the single transition Transitions
	// replaced; they are read only to say how to rewrite them.
	OldTransition string   `yaml:"transition"`
	OldFrom       []string `yaml:"from"`
	// Comment is this target's release note text instead of the top-level
	// release_notes.jira.comment; {release} names the release by its window
	// (release_version.name, release_version.hotfix for a hotfix).
	Comment string `yaml:"comment"`
	// FixVersion adds the project's next unreleased version to every item
	// that gets a note.
	FixVersion *FixVersion `yaml:"fix_version"`
	// Subtasks follow their parent: when a delivered item is in, or reaches,
	// the status a transition leads to, its subtasks in that transition's
	// from move there by it.
	Subtasks bool `yaml:"subtasks"`
	// Sweep reconciles the items with the commits the target runs, at each
	// deploy and once a day: what the release notes of single deploys left
	// behind.
	Sweep *Sweep `yaml:"sweep"`
	// Glint is the lowest severity of a glint finding in the deployed commit
	// that keeps the items from moving by Transitions: a work item is done
	// only with the project clean. Held items move at a later deploy or graft
	// deploy handover; graft deploy --glint-ticket names an item that takes
	// the findings instead, at a release acceptance.
	Glint string `yaml:"glint"`
}

// GlintSeverities are the values of release_notes.glint, as glint's
// --min-severity takes them.
var GlintSeverities = []string{"low", "medium", "high", "critical"}

// Sweep moves to Done the items whose work the target runs in full, and
// lists the items whose status git contradicts.
type Sweep struct {
	// Days is how far back the commits count: older history is left alone.
	Days int `yaml:"days"`
	// StaleDays is how long the newest commit of an item that is still in
	// progress is old before the item, all its work on the target, is
	// listed.
	StaleDays int `yaml:"stale_days"`
	// Done is the status a finished item moves to; a transition of the
	// target must lead there.
	Done string `yaml:"done"`
	// Dropped are statuses for subtasks closed without work; without commits
	// in the sweep window, they do not hold their parent.
	Dropped []string `yaml:"dropped"`
	// Apply moves the items; without it the sweep only lists what it would
	// move.
	Apply bool `yaml:"apply"`
}

// Sweep defaults.
const (
	DefaultSweepDays      = 30
	DefaultSweepStaleDays = 3
	DefaultSweepDone      = "Done"
)

// NoteTransition moves an item in one of From to To.
type NoteTransition struct {
	From []string `yaml:"from"`
	To   string   `yaml:"to"`
	// Types limits the transition to these issue types; empty means every type.
	Types []string `yaml:"types"`
	// Assign is the account id the item is handed over to on the move: the
	// reviewer of Testing, say.
	Assign string `yaml:"assign"`
	// KeepAssigneeLabels: an item with one of these labels, or whose parent
	// has one, moves but stays with its assignee, technical work nobody
	// checks on a screen, say.
	KeepAssigneeLabels []string `yaml:"keep_assignee_labels"`
	// RequireComment is text, "How to check" say, that a comment of the
	// owner of the Jira token must contain, written since the item came
	// into one of From, before the item is handed over to Assign: without
	// one the item stays where it is, with its assignee, until a later
	// deploy or graft deploy handover finds the comment.
	RequireComment string `yaml:"require_comment"`
}

// Leading returns the transition that leads to the status, nil for none.
func (n *TargetNotes) Leading(status string) *NoteTransition {
	for i := range n.Transitions {
		if n.Transitions[i].To == status {
			return &n.Transitions[i]
		}
	}
	return nil
}

// Moving returns the transition that moves an item in the status, nil for
// none.
func (n *TargetNotes) Moving(status string) *NoteTransition {
	for i := range n.Transitions {
		if slices.Contains(n.Transitions[i].From, status) {
			return &n.Transitions[i]
		}
	}
	return nil
}

// DeliveredStatus returns the status release notes leave an item in, and the
// transition selected for that status. It observes transitions in order and
// leaves an item alone when it is already at any configured destination.
func (n *TargetNotes) DeliveredStatus(status, issueType string) (string, *NoteTransition) {
	if n == nil || len(n.Transitions) == 0 || n.Leading(status) != nil {
		return status, nil
	}
	t := n.Moving(status)
	if t == nil || !t.AllowsType(issueType) {
		return status, t
	}
	return t.To, t
}

// FromStatuses lists every status a transition moves from.
func (n *TargetNotes) FromStatuses() []string {
	var all []string
	for _, t := range n.Transitions {
		all = append(all, t.From...)
	}
	return all
}

// FixVersion picks the version by the start of its name or by a name
// template with the window's day.
type FixVersion struct {
	// Prefix is how the names of the versions to pick from begin, such as
	// "Product v".
	Prefix string `yaml:"prefix"`
	// Name is a template such as "Product {dd}.{mm}.{yy}": the versions
	// follow it, and the day in the name orders them.
	Name string `yaml:"name"`
	// Template is Name compiled.
	Template *VersionName `yaml:"-"`
}

// Matches tells whether a version is one fix_version picks from.
func (f *FixVersion) Matches(name string) bool {
	if f.Template != nil {
		_, ok := f.Template.Date(name)
		return ok
	}
	return strings.HasPrefix(name, f.Prefix)
}

// ApprovedRelease lets out only the commits of checked items: items in one of
// Statuses, items of an approved version of Prefix, or both when both are set.
type ApprovedRelease struct {
	Dormant []DormantReleaseItem    `yaml:"dormant"`
	Version *ApprovedReleaseVersion `yaml:"version"`
	// Statuses are the item statuses that go out, such as Ready for release;
	// a subtask also goes out when its parent is in one of them.
	Statuses []string `yaml:"statuses"`
	// LabelStatuses adds statuses for items that carry the matching label.
	LabelStatuses map[string][]string `yaml:"label_statuses"`
	// Prefix is how the names of the versions begin, such as "Product v".
	Prefix string `yaml:"prefix"`
	// IgnorePaths are globs of files that ship nothing: a commit that
	// changes only these passes whatever it names.
	IgnorePaths []string `yaml:"ignore_paths"`
	// Ignore is IgnorePaths compiled.
	Ignore []*regexp.Regexp `yaml:"-"`
	// NonReleaseParents are task keys whose subtasks contain work that does
	// not ship in this release.
	NonReleaseParents []string `yaml:"non_release_parents"`
	// Attribute ties commits whose messages name no item to their items.
	Attribute []Attribution `yaml:"attribute"`
	// Attributed maps the full commit hashes of Attribute to their entries.
	Attributed map[string]Attribution `yaml:"-"`
}

// DormantReleaseItem names checked-in work that ships disabled.
type DormantReleaseItem struct {
	Key            string `yaml:"key"`
	Reason         string `yaml:"reason"`
	DisabledBy     string `yaml:"disabled_by"`
	OutsideVersion string `yaml:"outside_version"`
	// outsideSet tells an outside_version given empty from one left out.
	outsideSet bool
}

// UnmarshalYAML decodes an entry and remembers whether outside_version was
// given, so that an empty one is refused rather than read as the old form.
func (d *DormantReleaseItem) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.AliasNode && node.Alias != nil {
		node = node.Alias
	}
	type plain DormantReleaseItem
	var p plain
	if node.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(node.Content); i += 2 {
			switch key := node.Content[i]; key.Value {
			case "key", "reason", "disabled_by", "<<":
			case "outside_version":
				p.outsideSet = true
			default:
				return fmt.Errorf("line %d: field %s not found in type config.DormantReleaseItem", key.Line, key.Value)
			}
		}
	}
	set := p.outsideSet
	if err := node.Decode(&p); err != nil {
		return err
	}
	p.outsideSet = set
	*d = DormantReleaseItem(p)
	return nil
}

// HasOutside tells whether any dormant entry has outside_version.
func (r *ApprovedRelease) HasOutside() bool {
	return r != nil && slices.ContainsFunc(r.Dormant, func(item DormantReleaseItem) bool { return item.OutsideVersion != "" })
}

// OutsideFor returns the entry with outside_version naming key itself: such an
// entry never covers a parent's subtasks or a subtask's parent.
func (r *ApprovedRelease) OutsideFor(key string) (DormantReleaseItem, bool) {
	if item, ok := r.dormant(key); ok && item.OutsideVersion != "" {
		return item, true
	}
	return DormantReleaseItem{}, false
}

// Plain is the entry as the old dormant form: an outside entry not linked to
// the release it is in ships dormant like any other and is printed so.
func (d DormantReleaseItem) Plain() DormantReleaseItem {
	d.OutsideVersion = ""
	return d
}

// Line is the shared summary for work that ships with its feature disabled.
func (d DormantReleaseItem) Line() string {
	line := "ships dormant"
	if d.OutsideVersion != "" {
		line += " outside " + d.OutsideVersion
	}
	line += ": " + d.Key + " — " + d.Reason
	if d.DisabledBy != "" {
		line += "; disabled by " + d.DisabledBy
	}
	return line
}

// DormantExact returns only an entry for key, without inheriting from a parent.
func (r *ApprovedRelease) DormantExact(key string) (DormantReleaseItem, bool) { return r.dormant(key) }

// UniqueDormant combines dormant entries while keeping the first entry for a
// key, except that an entry linked outside a version (outside_version set)
// takes the place of the old form of the same key: the item ships outside.
func UniqueDormant(groups ...[]DormantReleaseItem) []DormantReleaseItem {
	seen := make(map[string]int)
	var unique []DormantReleaseItem
	for _, group := range groups {
		for _, item := range group {
			if i, ok := seen[item.Key]; ok {
				if unique[i].OutsideVersion == "" && item.OutsideVersion != "" {
					unique[i] = item
				}
				continue
			}
			seen[item.Key] = len(unique)
			unique = append(unique, item)
		}
	}
	return unique
}

// DormantFor returns the dormant entry for an item or its parent. A subtask
// ships disabled with its parent.
func (r *ApprovedRelease) DormantFor(key, parent string) (DormantReleaseItem, bool) {
	if item, ok := r.dormant(key); ok {
		return item, true
	}
	item, ok := r.dormant(parent)
	if ok && item.OutsideVersion == "" {
		return item, true
	}
	return DormantReleaseItem{}, false
}

func (r *ApprovedRelease) dormant(key string) (DormantReleaseItem, bool) {
	if r != nil {
		for _, item := range r.Dormant {
			if item.Key == key {
				return item, true
			}
		}
	}
	return DormantReleaseItem{}, false
}

// StatusesFor returns the approved statuses for an item's labels.
func (r *ApprovedRelease) StatusesFor(labels []string) []string {
	if r == nil {
		return nil
	}
	statuses := append([]string(nil), r.Statuses...)
	for _, label := range labels {
		statuses = append(statuses, r.LabelStatuses[label]...)
	}
	return statuses
}

// AllowsType tells whether this transition applies to the issue type.
func (t *NoteTransition) AllowsType(issueType string) bool {
	if len(t.Types) == 0 {
		return true
	}
	for _, allowed := range t.Types {
		if strings.EqualFold(allowed, issueType) {
			return true
		}
	}
	return false
}

// TypeNames formats the transition's issue types for a stay message.
func (t *NoteTransition) TypeNames() string {
	return strings.Join(t.Types, ", ")
}

// ApprovedReleaseVersion checks the complete Jira release version.
type ApprovedReleaseVersion struct {
	Match      string                     `yaml:"match"`
	Manual     []string                   `yaml:"manual"`
	Refs       map[string]string          `yaml:"refs"`
	HumanCheck *ApprovedReleaseHumanCheck `yaml:"human_check"`
}

// ApprovedReleaseHumanCheck requires a task to carry a label or to have
// entered an approved version status from one of From by a non-token user.
type ApprovedReleaseHumanCheck struct {
	From   []string `yaml:"from"`
	Labels []string `yaml:"labels"`
}

// Attribution ties a commit that names no item to the item it belongs to:
// the commit is checked, noted and listed as a commit naming the item.
type Attribution struct {
	// Commit is the full hash of the commit.
	Commit string `yaml:"commit"`
	// Item is the key of the item, such as PROJ-123.
	Item string `yaml:"item"`
	// Reason says why the commit belongs to the item; required.
	Reason string `yaml:"reason"`
}

// Ignored tells whether every one of the files matches IgnorePaths; no files
// is not ignored.
func (r *ApprovedRelease) Ignored(files []string) bool {
	if len(files) == 0 || len(r.Ignore) == 0 {
		return false
	}
	for _, f := range files {
		if !slices.ContainsFunc(r.Ignore, func(re *regexp.Regexp) bool { return re.MatchString(f) }) {
			return false
		}
	}
	return true
}

// ShipsNothing tells whether every target with an approved_release ignores
// every file, and there is one; no files is not. A target without it takes
// every commit, with no work item to tie it to.
func (c *Config) ShipsNothing(files []string) bool {
	if c.Deploy == nil {
		return false
	}
	if len(files) == 0 || len(c.Deploy.Targets) == 0 {
		return false
	}
	gated := false
	for _, n := range slices.Sorted(maps.Keys(c.Deploy.Targets)) {
		r := c.Deploy.Targets[n].ApprovedRelease
		if r == nil {
			continue
		}
		if !r.Ignored(files) {
			return false
		}
		gated = true
	}
	return gated
}

// ReleaseNotes configures the Jira release notes.
type ReleaseNotes struct {
	Jira *JiraNotes `yaml:"jira"`
}

// JiraNotes says which keys are this project's and what the comment says.
type JiraNotes struct {
	ProjectKeys      []string `yaml:"project_keys"`
	DescriptionWords []string `yaml:"description_words"`
	Comment          string   `yaml:"comment"`
	// Project is the product's name, for {project} in a comment.
	Project string `yaml:"project"`
	// RemovedWorkKeys is the key work_keys, an error now: graft always
	// counts a commit for the items it is the work of.
	RemovedWorkKeys *bool `yaml:"work_keys"`
	// SkipStatuses leaves items in these statuses alone: no note, no move.
	SkipStatuses []string `yaml:"skip_statuses"`
	// SkipKeys leaves these items alone, a standing item that collects small
	// work and that commits name, say: no subtask follows them, and a subtask
	// a commit names by its own key goes as any item.
	SkipKeys []string    `yaml:"skip_keys"`
	Quiet    *QuietNotes `yaml:"quiet"`
	// RequireTime refuses a test deploy of work without an estimate, and any
	// transition of an item without a worklog for its work.
	RequireTime bool `yaml:"require_time"`
}

// QuietNotes suppresses release note comments for subtasks and selected labels.
type QuietNotes struct {
	Subtasks bool     `yaml:"subtasks"`
	Labels   []string `yaml:"labels"`
}

// DefaultNoteComment is the release note text; {target}, {version}, {short}
// and {sha} are filled in, {project} from release_notes.jira.project.
const DefaultNoteComment = "Deployed to {target}, version {version}, commit {short}"

var projectKeyRe = regexp.MustCompile(`^[A-Z][A-Z0-9]+$`)

func (c *Config) validateDeploy() error {
	d := c.Deploy
	if d == nil {
		return nil
	}
	if d.Remote == "" {
		return errors.New("deploy.remote: required")
	}
	for i, p := range d.Untracked {
		if err := checkRelPath(fmt.Sprintf("deploy.untracked[%d]", i), p); err != nil {
			return err
		}
	}
	if len(d.Targets) == 0 {
		return errors.New("deploy.targets: at least one target is required")
	}
	if d.LoadWait.Budget < 0 {
		return errors.New("deploy.load_wait.budget: must not be negative")
	}
	if d.LoadWait.Budget == 0 {
		d.LoadWait.Budget = DefaultLoadWait
	}
	if then := d.LoadWait.Then; then.Kind != 0 {
		fmt.Fprintf(warnings, "graft: warning: deploy.load_wait.then: %s is ignored: a deploy's task waits for its admission past the budget, neither failing nor starting over the limit; remove the key\n", nodeText(then))
	}
	// The project keys first: approved_release.attribute names their items.
	if err := c.validateReleaseNotes(); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(d.Targets)) {
		if err := c.validateTarget(name, d.Targets[name]); err != nil {
			return err
		}
	}
	return c.validateHotfix()
}

// DeploySubcommands are the words after graft deploy that are not targets.
var DeploySubcommands = []string{"status", "logs", "check", "versions", "check-head", "check-integrations", "cutoff", "sweep", "handover", "freeze", "thaw"}

func (c *Config) validateTarget(name string, t *DeployTarget) error {
	where := "deploy.targets." + name
	if !envNameRe.MatchString(name) {
		return fmt.Errorf("%s: invalid target name", where)
	}
	if slices.Contains(DeploySubcommands, name) {
		return fmt.Errorf("%s: %q is a graft deploy subcommand, pick another name", where, name)
	}
	if t == nil || len(t.Run.Argv) == 0 {
		return fmt.Errorf("%s.run: required", where)
	}
	if err := c.RequireEnv(where+".env", t.Env); err != nil {
		return err
	}
	if err := c.validateRequires(where, name, t); err != nil {
		return err
	}
	if f := t.Freeze; f != nil {
		if err := c.validateFreeze(where, name, t, f); err != nil {
			return err
		}
	}
	if err := c.validateTargetOptions(where, t); err != nil {
		return err
	}
	keys, err := c.resolveKeys(where, t.DotEnv, t.DotEnvSets)
	if err != nil {
		return err
	}
	t.Keys = keys
	return c.validateTargetRelease(where, t)
}

func (c *Config) validateTargetOptions(where string, t *DeployTarget) error {
	if g := t.ReviewGuard; g != nil {
		if len(g.Statuses) == 0 {
			return fmt.Errorf("%s.review_guard.statuses: required", where)
		}
		if !strings.Contains(g.JiraVersion, "{version}") {
			return fmt.Errorf("%s.review_guard.jira_version: required and must contain {version}", where)
		}
		if c.ReleaseNotes == nil || c.ReleaseNotes.Jira == nil || len(c.ReleaseNotes.Jira.ProjectKeys) == 0 {
			return fmt.Errorf("%s.review_guard: needs release_notes.jira.project_keys", where)
		}
	}
	if err := c.validateReviewerReminder(where, t); err != nil {
		return err
	}
	for _, d := range t.Deps {
		if _, ok := c.Tasks[d]; !ok {
			return fmt.Errorf("%s.deps: unknown task %q", where, d)
		}
	}
	if t.Confirm != "" && t.Confirm != "sudo" {
		return fmt.Errorf("%s.confirm: only sudo is supported, got %q", where, t.Confirm)
	}
	if t.MergeIntoTrunk && t.DeployedSHA == nil {
		return fmt.Errorf("%s.merge_into_trunk: needs deployed_sha: the next deploy reads what the target runs from it", where)
	}
	if t.DeployedSHA != nil && (t.DeployedSHA.Path == "" || strings.ContainsAny(t.DeployedSHA.Path, "\n\r")) {
		return fmt.Errorf("%s.deployed_sha.path: required, one line", where)
	}
	if err := checkArgsPlaceholder(Step{Argv: t.Status.Argv}); err != nil {
		return fmt.Errorf("%s.status: %w", where, err)
	}
	for field, cmd := range map[string]EnvCommand{"version": t.Version, "status": t.Status} {
		if err := c.checkRemoteArgv(where+"."+field, t.Env, cmd); err != nil {
			return err
		}
	}
	return nil
}

func (c *Config) validateReviewerReminder(where string, t *DeployTarget) error {
	reminder := t.ReviewerReminder
	if reminder == nil {
		return nil
	}
	if len(reminder.Statuses) == 0 {
		return fmt.Errorf("%s.reviewer_reminder.statuses: required", where)
	}
	if c.ReleaseNotes == nil || c.ReleaseNotes.Jira == nil || len(c.ReleaseNotes.Jira.ProjectKeys) == 0 {
		return fmt.Errorf("%s.reviewer_reminder: needs release_notes.jira.project_keys", where)
	}
	return nil
}

func (c *Config) validateFreeze(where, name string, t *DeployTarget, f *Freeze) error {
	if t.Requires == "" {
		return fmt.Errorf("%s.freeze: needs requires, the target it holds during acceptance", where)
	}
	if t.ApprovedRelease == nil || t.ApprovedRelease.Prefix == "" {
		return fmt.Errorf("%s.freeze: needs approved_release.prefix to identify Jira versions", where)
	}
	acceptance := c.Deploy.Targets[t.Requires]
	if t.DeployedSHA == nil || acceptance == nil || acceptance.DeployedSHA == nil {
		return fmt.Errorf("%s.freeze: needs deployed_sha on both %s and %s", where, t.Requires, name)
	}
	if c.ReleaseNotes == nil || c.ReleaseNotes.Jira == nil || len(c.ReleaseNotes.Jira.ProjectKeys) == 0 {
		return fmt.Errorf("%s.freeze: needs release_notes.jira.project_keys to find Jira versions", where)
	}
	if strings.TrimSpace(f.Branch) == "" {
		f.Branch = "release/{version}"
	}
	if strings.Count(f.Branch, "{version}") != 1 {
		return fmt.Errorf("%s.freeze.branch: must contain {version} exactly once", where)
	}
	for i, typ := range f.Types {
		if strings.TrimSpace(typ) == "" {
			return fmt.Errorf("%s.freeze.types[%d]: blank", where, i)
		}
	}
	return c.validateFreezeAdvisory(where, name, t, acceptance, f)
}

func (c *Config) validateFreezeAdvisory(where, name string, t, acceptance *DeployTarget, f *Freeze) error {
	for i, task := range f.Advisory {
		if _, ok := c.Tasks[task]; !ok {
			return fmt.Errorf("%s.freeze.advisory[%d]: unknown task %q", where, i, task)
		}
		direct := slices.Contains(t.Deps, task) || slices.Contains(acceptance.Deps, task)
		for _, step := range c.Gate {
			direct = direct || step.Task == task
		}
		if !direct {
			return fmt.Errorf("%s.freeze.advisory[%d]: task %q must be a direct dependency of %s or %s, or a gate step", where, i, task, name, t.Requires)
		}
		var roots []string
		roots = append(roots, t.Deps...)
		roots = append(roots, acceptance.Deps...)
		for _, step := range c.Gate {
			if step.Task != "" {
				roots = append(roots, step.Task)
			}
		}
		for _, root := range roots {
			if root != task && c.taskDependsOn(root, task, map[string]bool{}) {
				return fmt.Errorf("%s.freeze.advisory[%d]: task %q cannot be a dependency of %q: take it out of %q and the tasks it depends on, then list it as a gate step or a direct dep of the target", where, i, task, root, root)
			}
		}
	}
	return nil
}

func (c *Config) taskDependsOn(root, wanted string, seen map[string]bool) bool {
	if seen[root] {
		return false
	}
	seen[root] = true
	task := c.Tasks[root]
	if task == nil {
		return false
	}
	for _, dep := range task.Deps {
		if dep == wanted || c.taskDependsOn(dep, wanted, seen) {
			return true
		}
	}
	for _, step := range task.Run {
		if step.Task == wanted || c.taskDependsOn(step.Task, wanted, seen) {
			return true
		}
	}
	return false
}

// validateTargetRelease checks the release window and what a target asks of
// Jira: the approved release before a deploy and the notes after it.
func (c *Config) validateTargetRelease(where string, t *DeployTarget) error {
	if err := c.validateWindow(where, t); err != nil {
		return err
	}
	if err := c.validateIntegrations(where, t); err != nil {
		return err
	}
	if err := c.validateReleaseVersion(where, t); err != nil {
		return err
	}
	if err := c.validateReleasePage(where, t); err != nil {
		return err
	}
	if err := c.validateApprovedRelease(where, t); err != nil {
		return err
	}
	return c.validateTargetNotes(where, t)
}

func (c *Config) validateIntegrations(where string, t *DeployTarget) error {
	in := t.Integrations
	if in == nil {
		return nil
	}
	where += ".integrations"
	switch {
	case !in.Command.IsSet():
		return fmt.Errorf("%s.command: required, prints one integration a line", where)
	case t.Requires == "":
		return fmt.Errorf("%s: needs requires, the target whose integrations this one must have", where)
	case in.Staged() && strings.TrimSpace(in.Running) == "":
		return fmt.Errorf("%s.running: required with %s in the command: the build the target from requires runs", where, StagedPlaceholder)
	case !in.Staged() && in.Running != "":
		return fmt.Errorf("%s.running: only with %s in the command", where, StagedPlaceholder)
	}
	for _, env := range []string{t.Env, c.Deploy.Targets[t.Requires].Env} {
		if err := c.checkRemoteArgv(where+".command", env, in.Command); err != nil {
			return err
		}
	}
	return nil
}

func (c *Config) validateApprovedRelease(where string, t *DeployTarget) error {
	switch {
	case t.ApprovedRelease == nil:
		return nil
	case t.DeployedSHA == nil:
		return fmt.Errorf("%s.approved_release: needs deployed_sha to know which commits go out", where)
	case c.ReleaseNotes == nil || c.ReleaseNotes.Jira == nil:
		return fmt.Errorf("%s.approved_release: needs a top-level release_notes.jira section for the project keys", where)
	case len(t.ApprovedRelease.Statuses) == 0 && strings.TrimSpace(t.ApprovedRelease.Prefix) == "":
		return fmt.Errorf("%s.approved_release: needs statuses (the item statuses that go out, such as [Ready for release]), prefix (how the names of the approved versions begin, such as \"Product v\"), or both", where)
	case t.ApprovedRelease.Prefix != "" && strings.TrimSpace(t.ApprovedRelease.Prefix) == "":
		return fmt.Errorf("%s.approved_release.prefix: blank", where)
	case len(t.ApprovedRelease.LabelStatuses) > 0 && len(t.ApprovedRelease.Statuses) == 0:
		return fmt.Errorf("%s.approved_release.label_statuses: needs statuses, those of items without the labels; without them an unlabelled item would pass in any status", where)
	}
	if err := c.validateApprovedDormant(where, t.ApprovedRelease); err != nil {
		return err
	}
	if err := validateApprovedVersion(where, t.ApprovedRelease.Statuses, t.ApprovedRelease.Version); err != nil {
		return err
	}
	for i, st := range t.ApprovedRelease.Statuses {
		if strings.TrimSpace(st) == "" {
			return fmt.Errorf("%s.approved_release.statuses[%d]: blank", where, i)
		}
	}
	if err := validateLabelStatuses(where+".approved_release.label_statuses", t.ApprovedRelease.LabelStatuses); err != nil {
		return err
	}
	if err := c.validateNonReleaseParents(where, t.ApprovedRelease); err != nil {
		return err
	}
	if err := compileApprovedIgnorePaths(where, t.ApprovedRelease); err != nil {
		return err
	}
	return c.validateAttribute(where+".approved_release.attribute", t.ApprovedRelease)
}

func validateApprovedVersion(where string, statuses []string, v *ApprovedReleaseVersion) error {
	if v == nil {
		return nil
	}
	if len(statuses) == 0 {
		return fmt.Errorf("%s.approved_release.version: needs statuses", where)
	}
	if _, err := regexp.Compile(v.Match); err != nil {
		return fmt.Errorf("%s.approved_release.version.match: %w", where, err)
	}
	return validateApprovedHumanCheck(where, v.HumanCheck)
}

func validateApprovedHumanCheck(where string, h *ApprovedReleaseHumanCheck) error {
	if h == nil {
		return nil
	}
	base := where + ".approved_release.version.human_check"
	if len(h.From) == 0 || len(h.Labels) == 0 {
		return fmt.Errorf("%s: needs non-empty from and labels", base)
	}
	for i, status := range h.From {
		if strings.TrimSpace(status) == "" {
			return fmt.Errorf("%s.from[%d]: blank", base, i)
		}
	}
	for i, label := range h.Labels {
		if strings.TrimSpace(label) == "" {
			return fmt.Errorf("%s.labels[%d]: blank", base, i)
		}
	}
	return nil
}

func compileApprovedIgnorePaths(where string, approved *ApprovedRelease) error {
	approved.Ignore = nil
	for i, g := range approved.IgnorePaths {
		re, err := CompileGlob(g)
		if err != nil {
			return fmt.Errorf("%s.approved_release.ignore_paths[%d]: %w", where, i, err)
		}
		approved.Ignore = append(approved.Ignore, re)
	}
	return nil
}

func (c *Config) validateNonReleaseParents(where string, approved *ApprovedRelease) error {
	for i, key := range approved.NonReleaseParents {
		if key == "" {
			return fmt.Errorf("%s.approved_release.non_release_parents[%d]: blank", where, i)
		}
		if c.Ticket == nil || c.Ticket.Regexp == nil {
			continue
		}
		match := c.Ticket.Regexp.FindStringIndex(key)
		if match == nil || match[0] != 0 || match[1] != len(key) {
			return fmt.Errorf("%s.approved_release.non_release_parents[%d]: %q does not match ticket.pattern", where, i, key)
		}
	}
	return nil
}

func (c *Config) validateApprovedDormant(where string, approved *ApprovedRelease) error {
	if len(approved.Dormant) > 0 && approved.Prefix == "" && approved.Version == nil {
		return fmt.Errorf("%s.approved_release.dormant: needs prefix or version to identify approved versions", where)
	}
	return c.validateDormant(where, approved)
}

func (c *Config) validateDormant(where string, approved *ApprovedRelease) error {
	seenDormant := map[string]bool{}
	for i, item := range approved.Dormant {
		field := fmt.Sprintf("%s.approved_release.dormant[%d]", where, i)
		if !c.isProjectKey(item.Key) {
			return fmt.Errorf("%s.key: %q is not an item of release_notes.jira.project_keys, such as PROJ-123", field, item.Key)
		}
		if strings.TrimSpace(item.Reason) == "" {
			return fmt.Errorf("%s.reason: blank", field)
		}
		if item.OutsideVersion != "" || item.outsideSet {
			if strings.TrimSpace(item.OutsideVersion) == "" {
				return fmt.Errorf("%s.outside_version: blank", field)
			}
			if strings.TrimSpace(item.DisabledBy) == "" {
				return fmt.Errorf("%s.disabled_by: required with outside_version", field)
			}
			if approved.Prefix != "" && !strings.HasPrefix(item.OutsideVersion, approved.Prefix) {
				return fmt.Errorf("%s.outside_version: %q must begin with approved_release.prefix %q", field, item.OutsideVersion, approved.Prefix)
			}
			if approved.Version != nil {
				match, err := regexp.Compile(approved.Version.Match)
				if err != nil {
					return fmt.Errorf("%s.outside_version: cannot check version.match: %w", field, err)
				}
				if !match.MatchString(item.OutsideVersion) {
					return fmt.Errorf("%s.outside_version: %q does not match approved_release.version.match %q", field, item.OutsideVersion, approved.Version.Match)
				}
			}
		}
		if seenDormant[item.Key] {
			return fmt.Errorf("%s.key: duplicate %q", field, item.Key)
		}
		seenDormant[item.Key] = true
	}
	return nil
}

func validateLabelStatuses(where string, labelStatuses map[string][]string) error {
	for label, statuses := range labelStatuses {
		if strings.TrimSpace(label) == "" {
			return fmt.Errorf("%s: blank label; name the Jira label whose statuses go out", where)
		}
		if len(statuses) == 0 {
			return fmt.Errorf("%s[%q]: needs statuses, such as [Done]", where, label)
		}
		for i, st := range statuses {
			if strings.TrimSpace(st) == "" {
				return fmt.Errorf("%s[%q][%d]: blank status", where, label, i)
			}
		}
	}
	return nil
}

var fullHashRe = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// validateAttribute checks the attributions as written; whether the commits
// exist and name no item is for the repository to tell (graft check, deploy).
func (c *Config) validateAttribute(where string, r *ApprovedRelease) error {
	r.Attributed = map[string]Attribution{}
	seen := map[string]int{}
	for i, at := range r.Attribute {
		w := fmt.Sprintf("%s[%d]", where, i)
		switch {
		case !fullHashRe.MatchString(at.Commit):
			return fmt.Errorf("%s.commit: %q is not a full commit hash (40 lowercase hex digits, 64 in a SHA-256 repository)", w, at.Commit)
		case !c.isProjectKey(at.Item):
			return fmt.Errorf("%s.item: %q is not an item of release_notes.jira.project_keys, such as PROJ-123", w, at.Item)
		case strings.TrimSpace(at.Reason) == "":
			return fmt.Errorf("%s.reason: required, why the commit belongs to %s", w, at.Item)
		}
		if j, ok := seen[at.Commit]; ok {
			return fmt.Errorf("%s.commit: %s is attributed twice, in %s[%d] too", w, at.Commit, where, j)
		}
		seen[at.Commit] = i
		r.Attributed[at.Commit] = at
	}
	return nil
}

var itemNumberRe = regexp.MustCompile(`^[1-9][0-9]*$`)

// isProjectKey tells whether key is an item key of one of the project keys.
func (c *Config) isProjectKey(key string) bool {
	project, number, ok := strings.Cut(key, "-")
	return ok && slices.Contains(c.ReleaseNotes.Jira.ProjectKeys, project) && itemNumberRe.MatchString(number)
}

func (c *Config) validateRequires(where, name string, t *DeployTarget) error {
	if t.Requires == "" {
		return nil
	}
	req, ok := c.Deploy.Targets[t.Requires]
	switch {
	case !ok:
		return fmt.Errorf("%s.requires: unknown target %q", where, t.Requires)
	case t.Requires == name:
		return fmt.Errorf("%s.requires: a target cannot require itself", where)
	case !req.Version.IsSet():
		return fmt.Errorf("%s.requires: target %q has no version command to check", where, t.Requires)
	case c.Version.Mode == ModeNone:
		return fmt.Errorf("%s.requires: needs a project version (version.mode is none)", where)
	}
	return nil
}

// ReadyStatusesFor returns statuses of finished work for an item carrying labels.
func (t *DeployTarget) ReadyStatusesFor(labels []string, issueType string) []string {
	var ready []string
	if t.ApprovedRelease != nil {
		ready = append(ready, t.ApprovedRelease.StatusesFor(labels)...)
	}
	if n := t.ReleaseNotes; n != nil && n.Sweep != nil {
		for _, tr := range n.Transitions {
			if tr.To == n.Sweep.Done && tr.AllowsType(issueType) {
				ready = append(ready, tr.From...)
			}
		}
	}
	return ready
}

// RequiresTime reports release_notes.jira.require_time.
func (c *Config) RequiresTime() bool {
	return c != nil && c.ReleaseNotes != nil && c.ReleaseNotes.Jira != nil && c.ReleaseNotes.Jira.RequireTime
}

// WorkStatuses collects the sources of transitions into review across all
// targets. A transition to a sweep's final status closes finished work,
// unless that status hands the item to a reviewer: a sweep may end there.
func (c *Config) WorkStatuses() []string {
	if c == nil || c.Deploy == nil {
		return nil
	}
	done := map[string]bool{}
	for _, target := range c.Deploy.Targets {
		if n := target.ReleaseNotes; n != nil && n.Sweep != nil {
			done[n.Sweep.Done] = true
		}
	}
	if len(done) == 0 {
		done[DefaultSweepDone] = true
	}
	for _, review := range c.ReviewStatuses() {
		delete(done, review)
	}
	working := map[string]bool{}
	for _, target := range c.Deploy.Targets {
		if target.ReleaseNotes == nil {
			continue
		}
		for _, tr := range target.ReleaseNotes.Transitions {
			if !done[tr.To] {
				for _, from := range tr.From {
					working[from] = true
				}
			}
		}
	}
	return slices.Sorted(maps.Keys(working))
}

// ReviewStatuses are the statuses work waits in for a reviewer: the to of the
// transitions that hand an item over.
func (c *Config) ReviewStatuses() []string {
	var review []string
	for _, name := range slices.Sorted(maps.Keys(c.Deploy.Targets)) {
		notes := c.Deploy.Targets[name].ReleaseNotes
		if notes == nil {
			continue
		}
		for _, tr := range notes.Transitions {
			if tr.Assign != "" {
				review = append(review, tr.To)
			}
		}
	}
	return review
}

// NoteComment is the release note text of the target.
func (c *Config) NoteComment(t *DeployTarget) string {
	if t.ReleaseNotes != nil && t.ReleaseNotes.Comment != "" {
		return t.ReleaseNotes.Comment
	}
	return c.ReleaseNotes.Jira.Comment
}

// validateReleaseName lets {release} into a target's note only where every
// deploy has a release name: the window's or the hotfix's version name.
func (c *Config) validateReleaseName(where string, t *DeployTarget) error {
	if !strings.Contains(c.NoteComment(t), "{release}") {
		return nil
	}
	switch rv := t.ReleaseVersion; {
	case rv == nil:
		return fmt.Errorf("%s.release_notes.comment: {release} needs release_version, whose name names the release (enabled: false keeps the Jira versions alone)", where)
	case c.Deploy.Hotfix != nil && rv.Hotfix == "":
		return fmt.Errorf("%s.release_notes.comment: {release} needs release_version.hotfix to name a hotfix", where)
	}
	return nil
}

func (c *Config) validateTargetNotes(where string, t *DeployTarget) error {
	if t.ReleaseNotes == nil {
		return nil
	}
	if t.DeployedSHA == nil {
		return fmt.Errorf("%s.release_notes: needs deployed_sha to know which commits were delivered", where)
	}
	if c.ReleaseNotes == nil || c.ReleaseNotes.Jira == nil {
		return fmt.Errorf("%s.release_notes: needs a top-level release_notes.jira section", where)
	}
	n := t.ReleaseNotes
	if n.OldTransition != "" || len(n.OldFrom) > 0 {
		return fmt.Errorf("%s.release_notes.transition and from are replaced by transitions: [{from: [%s], to: %s}]", where, strings.Join(n.OldFrom, ", "), n.OldTransition)
	}
	if err := validateTransitions(where+".release_notes.transitions", n.Transitions); err != nil {
		return err
	}
	if err := c.validateReleaseName(where, t); err != nil {
		return err
	}
	if err := c.validateProjectName(where+".release_notes", n.Comment); err != nil {
		return err
	}
	if err := c.validateRequireComments(where, t); err != nil {
		return err
	}
	if err := validateSweep(where+".release_notes.sweep", n); err != nil {
		return err
	}
	if j := c.ReleaseNotes.Jira; n.Sweep != nil && slices.Contains(j.SkipStatuses, n.Sweep.Done) {
		return fmt.Errorf("release_notes.jira.skip_statuses names %s, the done status of %s: a done item whose work ships gets the note, take %s out", n.Sweep.Done, where, n.Sweep.Done)
	}
	if err := validateGlint(where+".release_notes.glint", n); err != nil {
		return err
	}
	if n.Subtasks && len(n.Transitions) == 0 {
		return fmt.Errorf("%s.release_notes.subtasks: needs transitions to move them by", where)
	}
	return validateNoteFixVersion(where, n)
}

// validateRequireComments refuses a require_comment the note itself
// satisfies, with {project} and {target} filled in as the deploy fills them:
// the note is not the comment the gate waits for, and an item whose note is
// quiet would wait where one with its note moves.
func (c *Config) validateRequireComments(where string, t *DeployTarget) error {
	note := strings.NewReplacer("{project}", c.ReleaseNotes.Jira.Project, "{target}", strings.TrimPrefix(where, "deploy.targets.")).Replace(c.NoteComment(t))
	for i, tr := range t.ReleaseNotes.Transitions {
		if tr.RequireComment != "" && tr.Instructs(note) {
			return fmt.Errorf("%s.release_notes.transitions[%d].require_comment: the release note itself contains %q, so it would pass for the comment", where, i, tr.RequireComment)
		}
	}
	return nil
}

// validateNoteFixVersion checks the fix version of a target's release notes
// and parses its name.
func validateNoteFixVersion(where string, n *TargetNotes) error {
	switch {
	case n.FixVersion == nil:
		return nil
	case (strings.TrimSpace(n.FixVersion.Prefix) == "") == (n.FixVersion.Name == ""):
		return fmt.Errorf("%s.release_notes.fix_version: one of prefix (how the version names begin, such as \"Product v\") or name (a template such as \"Product {dd}.{mm}.{yy}\")", where)
	case n.FixVersion.Name != "":
		var err error
		if n.FixVersion.Template, err = ParseVersionName(n.FixVersion.Name); err != nil {
			return fmt.Errorf("%s.release_notes.fix_version.name: %w", where, err)
		}
	}
	return nil
}

// validateGlint checks the severity of release_notes.glint and that there
// are moves for it to hold.
func validateGlint(where string, n *TargetNotes) error {
	switch {
	case n.Glint == "":
	case !slices.Contains(GlintSeverities, n.Glint):
		return fmt.Errorf("%s: %q, want one of %s", where, n.Glint, strings.Join(GlintSeverities, ", "))
	case len(n.Transitions) == 0:
		return fmt.Errorf("%s: needs transitions, the moves it holds", where)
	}
	return nil
}

// validateSweep fills in the defaults of a sweep and checks that a
// transition leads to its done status.
func validateSweep(where string, n *TargetNotes) error {
	s := n.Sweep
	if s == nil {
		return nil
	}
	switch {
	case s.Days < 0 || s.StaleDays < 0:
		return fmt.Errorf("%s: days and stale_days count days, not %d and %d", where, s.Days, s.StaleDays)
	case s.Done != "" && strings.TrimSpace(s.Done) == "":
		return fmt.Errorf("%s.done: blank", where)
	}
	if s.Days == 0 {
		s.Days = DefaultSweepDays
	}
	if s.StaleDays == 0 {
		s.StaleDays = DefaultSweepStaleDays
	}
	if s.Done == "" {
		s.Done = DefaultSweepDone
	}
	for i, status := range s.Dropped {
		switch {
		case strings.TrimSpace(status) == "":
			return fmt.Errorf("%s.dropped[%d]: blank status; name a Jira status without surrounding whitespace", where, i)
		case status != strings.TrimSpace(status):
			return fmt.Errorf("%s.dropped[%d]: %q has surrounding whitespace; remove it", where, i, status)
		case status == s.Done:
			return fmt.Errorf("%s.dropped[%d]: %q is also done; take it out of dropped or change done", where, i, status)
		}
	}
	if n.Leading(s.Done) == nil {
		return fmt.Errorf("%s: no transition leads to %s, the status a finished item moves to: add {from: [Ready for release], to: %s} to transitions, or name it in done", where, s.Done, s.Done)
	}
	return nil
}

func validateTransitions(where string, ts []NoteTransition) error {
	from := map[string]int{}
	for i, t := range ts {
		at := fmt.Sprintf("%s[%d]", where, i)
		switch {
		case strings.TrimSpace(t.To) == "":
			return fmt.Errorf("%s.to: required, the status the item moves to", at)
		case len(t.From) == 0:
			return fmt.Errorf("%s.from: required, the statuses an item moves from, such as [In Progress] (an item elsewhere, paused or not started, keeps its status)", at)
		case slices.Contains(t.From, t.To):
			return fmt.Errorf("%s.from: lists %q, the transition's own status", at, t.To)
		case t.Assign != "" && strings.TrimSpace(t.Assign) == "":
			return fmt.Errorf("%s.assign: blank", at)
		case len(t.KeepAssigneeLabels) > 0 && t.Assign == "":
			return fmt.Errorf("%s.keep_assignee_labels: needs assign, the account the other items go to", at)
		case slices.ContainsFunc(t.KeepAssigneeLabels, func(l string) bool { return strings.TrimSpace(l) == "" }):
			return fmt.Errorf("%s.keep_assignee_labels: a blank label", at)
		case t.RequireComment != "" && t.Assign == "":
			return fmt.Errorf("%s.require_comment: needs assign, the account the comment is for", at)
		case t.RequireComment != "" && strings.TrimSpace(t.RequireComment) == "":
			return fmt.Errorf("%s.require_comment: blank", at)
		case slices.ContainsFunc(t.Types, func(issueType string) bool { return strings.TrimSpace(issueType) == "" }):
			return fmt.Errorf("%s.types: a blank issue type", at)
		}
		for _, f := range t.From {
			if j, ok := from[f]; ok {
				return fmt.Errorf("%s.from: %q is in %s[%d].from too: an item moves one way", at, f, where, j)
			}
			from[f] = i
		}
	}
	return nil
}

// validateRemovedKeys refuses a key graft no longer takes, with the way out.
func (c *Config) validateRemovedKeys() error {
	if n := c.ReleaseNotes; n != nil && n.Jira != nil && n.Jira.RemovedWorkKeys != nil {
		return errors.New("release_notes.jira.work_keys: removed, graft always counts a commit for the items it is the work of: delete the key")
	}
	return nil
}

func (c *Config) validateReleaseNotes() error {
	n := c.ReleaseNotes
	if n == nil || n.Jira == nil {
		return nil
	}
	if len(n.Jira.ProjectKeys) == 0 {
		return errors.New("release_notes.jira.project_keys: required (without them any AB-12-shaped text, such as SHA-256, counts as a key)")
	}
	for _, k := range n.Jira.ProjectKeys {
		if !projectKeyRe.MatchString(k) {
			return fmt.Errorf("release_notes.jira.project_keys: %q is not a project key like PROJ", k)
		}
	}
	for _, k := range n.Jira.SkipKeys {
		if !c.isProjectKey(k) {
			return fmt.Errorf("release_notes.jira.skip_keys: %q is not an item of release_notes.jira.project_keys, such as PROJ-123", k)
		}
	}
	for i, word := range n.Jira.DescriptionWords {
		if strings.TrimSpace(word) == "" {
			return fmt.Errorf("release_notes.jira.description_words[%d]: must not be empty", i)
		}
	}
	if n.Jira.Quiet != nil {
		for i, label := range n.Jira.Quiet.Labels {
			if strings.TrimSpace(label) == "" {
				return fmt.Errorf("release_notes.jira.quiet.labels[%d]: must not be empty", i)
			}
		}
	}
	if n.Jira.Comment == "" {
		n.Jira.Comment = DefaultNoteComment
	}
	return c.validateProjectName("release_notes.jira", n.Jira.Comment)
}

// validateProjectName lets {project} into a note only with the name to fill.
func (c *Config) validateProjectName(where, comment string) error {
	if strings.Contains(comment, "{project}") && c.ReleaseNotes.Jira.Project == "" {
		return fmt.Errorf("%s.comment: {project} needs release_notes.jira.project, the name of the product", where)
	}
	return nil
}

// Instructs tells whether the text of a comment has RequireComment in it,
// in any case.
func (t *NoteTransition) Instructs(text string) bool {
	return strings.Contains(strings.ToLower(text), strings.ToLower(t.RequireComment))
}
