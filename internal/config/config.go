// Package config loads and validates .graft.yaml, the per-project description
// of how graft commits, versions and checks a repository.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// FileName is the config file graft reads from the work tree root.
const FileName = ".graft.yaml"

// SchemaVersion is the only config schema this build understands.
const SchemaVersion = 1

// Version modes.
const (
	ModeFile   = "file"
	ModeGitTag = "git-tag"
	ModeNone   = "none"
)

// Formats of files that carry a copy of the version.
const (
	FormatPlain = "plain"
	FormatJSON  = "json"
	FormatRegex = "regex"
)

// Defaults applied to fields the config leaves out.
const (
	DefaultVersionFile    = "VERSION"
	DefaultTagPrefix      = "v"
	DefaultHooksDir       = ".githooks"
	DefaultLockTimeout    = 15 * time.Minute
	DefaultMaxBinaryBytes = 1 << 20
	DefaultMaxTextBytes   = 5 << 20
)

// DefaultBinaryExtensions are file types for which binary content is expected.
var DefaultBinaryExtensions = []string{
	"png", "jpg", "jpeg", "gif", "webp", "ico", "svgz",
	"woff", "woff2", "ttf", "otf", "eot", "pdf", "mp4", "webm", "wasm",
}

// Config is a validated .graft.yaml with defaults applied.
type Config struct {
	Schema int `yaml:"schema"`
	// Graft is the graft version the project needs, as ">=X.Y.Z".
	Graft string `yaml:"graft"`
	// MinGraft is the X.Y.Z from Graft, empty when the project sets none.
	MinGraft string `yaml:"-"`

	Gate        []Step         `yaml:"gate"`
	GoVet       GoVet          `yaml:"go_vet"`
	GoFix       GoFix          `yaml:"go_fix"`
	Staticcheck Staticcheck    `yaml:"staticcheck"`
	GoFmt       GoFmt          `yaml:"go_fmt"`
	Version     Version        `yaml:"version"`
	Modules     ProjectModules `yaml:"modules"`
	Ticket      *Ticket        `yaml:"ticket"`
	Push        Push           `yaml:"push"`
	Checks      Checks         `yaml:"checks"`
	Hooks       Hooks          `yaml:"hooks"`
	Lock        Lock           `yaml:"lock"`
	Limits      ProjectLimits  `yaml:"limits"`
	Commit      CommitPolicy   `yaml:"commit"`
	Merge       Merge          `yaml:"merge"`

	Envs   map[string]*Env `yaml:"envs"`
	DotEnv string          `yaml:"dotenv"`
	// DotEnvTemplate is copied to DotEnv by graft init when DotEnv does not
	// exist yet.
	DotEnvTemplate string `yaml:"dotenv_template"`
	// DotEnvSets are named lists of .env keys tasks and services share.
	DotEnvSets map[string][]DotEnvKey `yaml:"dotenv_sets"`
	Flags      *Flags                 `yaml:"flags"`

	Deploy       *Deploy       `yaml:"deploy"`
	ReleaseNotes *ReleaseNotes `yaml:"release_notes"`
	Release      *Release      `yaml:"release"`

	Tasks  map[string]*Task `yaml:"tasks"`
	Verify *Verify          `yaml:"verify" json:",omitempty"`
	// CacheExclude are globs left out of the tree a task cache keys on.
	CacheExclude []string `yaml:"cache_exclude"`
	cacheExclude []*regexp.Regexp
	Services     map[string]*Service `yaml:"services"`
	TestDB       *TestDB             `yaml:"test_db"`
	Tools        map[string]*Tool    `yaml:"tools"`
	Worktree     Worktree            `yaml:"worktree"`
	RemoteHeavy  *RemoteHeavy        `yaml:"remote_heavy"`
	// PastLoad is the user's standing authorization for every heavy run of
	// the project to pass CPU load limits, as --past-load does for one run:
	// the reason refers to the user's word.
	PastLoad string `yaml:"past_load"`
}

// Merge configures tasks that run around graft merge.
type Merge struct {
	Deps    []string      `yaml:"deps"`
	After   []string      `yaml:"after"`
	Timeout time.Duration `yaml:"-"`
	// Tree is where graft merge makes its tree: MergeTreeFixed or
	// MergeTreeTemporary; "" leaves it to the user config.
	Tree string `yaml:"tree"`
}

// The values of merge.tree in the project and the user config.
const (
	MergeTreeFixed     = "fixed"
	MergeTreeTemporary = "temporary"
)

// CheckMergeTree refuses a merge.tree that is neither value nor unset.
func CheckMergeTree(value string) error {
	switch value {
	case "", MergeTreeFixed, MergeTreeTemporary:
		return nil
	}
	return fmt.Errorf("merge.tree: %q is neither %s nor %s", value, MergeTreeFixed, MergeTreeTemporary)
}

func decodeMergeTree(node *yaml.Node, tree *string) error {
	if err := node.Decode(tree); err != nil {
		return fmt.Errorf("merge.tree: %w", err)
	}
	return CheckMergeTree(*tree)
}

func (m *Merge) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return errors.New("merge: must be a mapping")
	}
	seen := map[string]bool{}
	for i := 0; i < len(node.Content); i += 2 {
		key, value := node.Content[i].Value, node.Content[i+1]
		if key != "deps" && key != "after" && key != "after_timeout" && key != "tree" {
			return fmt.Errorf("merge.%s: unknown key", key)
		}
		if seen[key] {
			return fmt.Errorf("merge.%s: given twice", key)
		}
		seen[key] = true
		switch key {
		case "deps":
			if err := value.Decode(&m.Deps); err != nil {
				return fmt.Errorf("merge.deps: %w", err)
			}
		case "after":
			if err := value.Decode(&m.After); err != nil {
				return fmt.Errorf("merge.after: %w", err)
			}
		case "after_timeout":
			if value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
				return errors.New("merge.after_timeout: must be a duration string")
			}
			d, err := time.ParseDuration(value.Value)
			if err != nil {
				return fmt.Errorf("merge.after_timeout: %w", err)
			}
			m.Timeout = d
		case "tree":
			if err := decodeMergeTree(value, &m.Tree); err != nil {
				return err
			}
		}
	}
	if !seen["after_timeout"] {
		m.Timeout = 10 * time.Minute
	} else if m.Timeout <= 0 {
		return errors.New("merge.after_timeout: must be positive")
	}
	return nil
}

// ProjectLimits override the user's run limits, one key at a time.
type ProjectLimits struct {
	Gate   *time.Duration `yaml:"gate"`
	Task   *time.Duration `yaml:"task"`
	Commit *time.Duration `yaml:"commit"`
}

func (l *ProjectLimits) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("limits: must be a mapping")
	}
	seen := map[string]bool{}
	for i := 0; i < len(node.Content); i += 2 {
		key, value := node.Content[i].Value, node.Content[i+1]
		if key == "light" {
			return errors.New("limits.light is machine-wide and must be set in the user config, not .graft.yaml")
		}
		if key != "gate" && key != "task" && key != "commit" {
			return fmt.Errorf("limits.%s: unknown key", key)
		}
		if seen[key] {
			return fmt.Errorf("limits.%s: given twice", key)
		}
		seen[key] = true
		if value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
			return fmt.Errorf("limits.%s: must be a duration string", key)
		}
		d, err := time.ParseDuration(value.Value)
		if err != nil {
			return fmt.Errorf("limits.%s: invalid duration %q: %w", key, value.Value, err)
		}
		if key == "gate" {
			l.Gate = &d
		} else if key == "task" {
			l.Task = &d
		} else {
			l.Commit = &d
		}
	}
	return nil
}

// CommitPolicy contains commit behavior configured for a project.
type CommitPolicy struct {
	Conventional *bool `yaml:"conventional"`
}

// Version describes where the project version lives.
type Version struct {
	Mode        string     `yaml:"mode"`
	File        string     `yaml:"file"`
	TagPrefix   string     `yaml:"tag_prefix"`
	TagOnCommit bool       `yaml:"tag_on_commit"`
	Sync        []SyncFile `yaml:"sync"`
	// Reason says why a project in mode none has no version; graft commit
	// warns without it.
	Reason string `yaml:"reason"`
	// SkipBranches are branch globs whose commits leave the version alone:
	// work branches rebased onto the trunk, where the bump happens on merge.
	SkipBranches []string `yaml:"skip_branches"`
	// BuildBranches are branch globs, hotfix and release branches, whose
	// commits bump a fourth part: 1.2.3 -> 1.2.3.1, a number the trunk never
	// takes.
	BuildBranches []string `yaml:"build_branches"`

	// Skip is SkipBranches compiled.
	Skip []*regexp.Regexp `yaml:"-"`
	// Build is BuildBranches compiled.
	Build []*regexp.Regexp `yaml:"-"`
}

// ProjectModules configures project-specific module behavior.
type ProjectModules struct {
	HoldBranches []string         `yaml:"hold_branches"`
	Hold         []*regexp.Regexp `yaml:"-"`
}

// SyncFile is a file that repeats the version and is rewritten on every bump.
type SyncFile struct {
	Path    string   `yaml:"path"`
	Format  string   `yaml:"format"`
	Key     []string `yaml:"key"`
	Pattern string   `yaml:"pattern"`

	// Regexp is Pattern compiled; set for the regex format.
	Regexp *regexp.Regexp `yaml:"-"`
}

// Ticket describes how a work item key is recognised in a branch name.
type Ticket struct {
	Pattern string `yaml:"pattern"`
	// Hint is printed when a required ticket key is missing.
	Hint string `yaml:"hint"`
	// Required makes graft commit warn of a commit that names no work item, in
	// its message or by its branch; a revert and a commit that changes only
	// approved_release ignore_paths need none.
	Required bool `yaml:"required"`
	// SkipBranches are branch globs, sessions of agents without the tracker,
	// whose commits need no work item and take no key from the branch.
	SkipBranches []string `yaml:"skip_branches"`

	Regexp *regexp.Regexp `yaml:"-"`
	// Skip is SkipBranches compiled.
	Skip []*regexp.Regexp `yaml:"-"`
}

// Push selects the remotes a commit is published to.
type Push struct {
	// ForceWithLease are branch globs pushed with --force-with-lease: work
	// branches rebased onto the trunk after they were pushed.
	ForceWithLease []string `yaml:"force_with_lease"`
	// Lease is ForceWithLease compiled.
	Lease []*regexp.Regexp `yaml:"-"`
	// Remotes to push to; empty means every configured remote.
	Remotes []string `yaml:"remotes"`
}

// GoVet configures the steps graft puts first in the gate of a Go project:
// go vet ./... in the root when it has go.mod and in every directory below it
// with its own go.mod. It is on by default, because some analyzers
// (composites, copylocks, printf) catch what linters do not.
type GoVet struct {
	Enabled *bool `yaml:"enabled"`
	// Exclude are module directories, relative to the root, left unvetted:
	// the directory itself and everything below it.
	Exclude []string `yaml:"exclude"`
	// Reason says why, when the steps are turned off or exclude is set; graft
	// names a missing one (ReasonNotes).
	Reason string `yaml:"reason"`
	// Env sets variables for the vet steps as a task's env does: the
	// project's GOFLAGS (build tags), so vet sees the files the build does.
	Env map[string]string `yaml:"env"`
}

// IsEnabled reports whether the gate runs go vet; it is on by default.
func (g GoVet) IsEnabled() bool { return g.Enabled == nil || *g.Enabled }

// GoFix turns on the gate steps go fix -diff ./... after the vet steps, in
// the modules go vet checks: the gate prints the rewrites go fix
// would make and goes on. It is off by default: a new Go release brings new
// rewrites to every project.
type GoFix struct {
	Enabled bool `yaml:"enabled"`
}

// Staticcheck enables the changed-line SA checks in the gate. It is off by default.
type Staticcheck struct {
	Enabled bool `yaml:"enabled"`
}

// GoFmt configures the gofmt check in the gate; it is on by default.
type GoFmt struct {
	Enabled *bool  `yaml:"enabled"`
	Reason  string `yaml:"reason"`
}

// IsEnabled reports whether the gate checks Go formatting; it is on by default.
func (g GoFmt) IsEnabled() bool { return g.Enabled == nil || *g.Enabled }

// Checks configures the content checks run on the staged changes.
type Checks struct {
	Secrets        Secrets        `yaml:"secrets"`
	LargeFiles     LargeFiles     `yaml:"large_files"`
	IgnoredSources IgnoredSources `yaml:"ignored_sources"`
	Reverts        Reverts        `yaml:"reverts"`
}

// IgnoredSources configures the scan of ignored source files in the worktree.
type IgnoredSources struct {
	Enabled    *bool       `yaml:"enabled"`
	Extensions []string    `yaml:"extensions"`
	Exceptions []Exception `yaml:"exceptions"`
}

// DefaultSourceExtensions are source types checked when no list is configured.
var DefaultSourceExtensions = []string{"go", "ts", "tsx", "js", "jsx", "mjs", "cjs", "sql", "sh", "py"}

// IsEnabled reports whether ignored sources are checked.
func (i IgnoredSources) IsEnabled() bool { return i.Enabled == nil || *i.Enabled }

// Reverts configures the check that a commit does not take back a recent
// commit's change to a file without saying so.
type Reverts struct {
	Enabled *bool `yaml:"enabled"`
	// Depth is how many recent commits of HEAD's first-parent line count.
	Depth int `yaml:"depth"`
	// Exceptions are files rebuilt rather than edited, which go back and forth.
	Exceptions []Exception `yaml:"exceptions"`
}

// DefaultRevertDepth is how many recent commits the revert check looks at.
const DefaultRevertDepth = 60

// IsEnabled reports whether the revert check runs; it is on by default.
func (r Reverts) IsEnabled() bool { return r.Enabled == nil || *r.Enabled }

// Secrets configures the credential scan.
type Secrets struct {
	Enabled       *bool       `yaml:"enabled"`
	ExtraPatterns []string    `yaml:"extra_patterns"`
	Exceptions    []Exception `yaml:"exceptions"`

	Extra []*regexp.Regexp `yaml:"-"`
}

// LargeFiles configures the binary and file size check.
type LargeFiles struct {
	Enabled          *bool       `yaml:"enabled"`
	MaxBinaryBytes   int64       `yaml:"max_binary_bytes"`
	MaxTextBytes     int64       `yaml:"max_text_bytes"`
	BinaryExtensions []string    `yaml:"binary_extensions"`
	Exceptions       []Exception `yaml:"exceptions"`
}

// Exception exempts paths from a check. graft names one without a reason
// (ReasonNotes): an exemption nobody can explain looks like a leak.
type Exception struct {
	Path   string `yaml:"path"`
	Reason string `yaml:"reason"`

	Glob *regexp.Regexp `yaml:"-"`
}

// Hooks configures where graft installs its git hooks.
type Hooks struct {
	Dir string `yaml:"dir"`
}

// Lock configures the per-repository commit lock.
type Lock struct {
	// Timeout is the interval between progress messages while waiting for a lock.
	Timeout time.Duration `yaml:"timeout"`
	// Scope of the commit lock: LockRepository (default) or LockWorktree.
	Scope string `yaml:"scope"`
}

// Commit lock scopes: one commit at a time in the whole repository, or one
// per worktree, so agents working in separate worktrees commit in parallel.
const (
	LockRepository = "repository"
	LockWorktree   = "worktree"
)

// IsEnabled reports whether the secrets check runs; it is on by default.
func (s Secrets) IsEnabled() bool { return s.Enabled == nil || *s.Enabled }

// IsEnabled reports whether the large file check runs; it is on by default.
func (l LargeFiles) IsEnabled() bool { return l.Enabled == nil || *l.Enabled }

// ErrNotFound is returned when the work tree has no config file.
var ErrNotFound = errors.New(FileName + " not found")

// Load reads and validates the config at the work tree root.
func Load(root string) (*Config, error) {
	data, err := os.ReadFile(filepath.Join(root, FileName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w in %s: create it (see README)", ErrNotFound, root)
	}
	if err != nil {
		return nil, fmt.Errorf("reading the config: %w", err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", FileName, err)
	}
	return cfg, nil
}

// Parse decodes and validates config data. Unknown keys are errors: a typo in
// a key would otherwise silently switch a check off.
func Parse(data []byte) (*Config, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var cfg Config
	if err := dec.Decode(&cfg); err != nil {
		err = hideYAMLValues(err)
		if flowOptionalKey.Match(data) {
			return nil, fmt.Errorf("%w (an optional KEY? inside [...] must be quoted, 'KEY?', or written as a block list)", err)
		}
		if unquotedArgsInFlow(data) {
			return nil, fmt.Errorf("%w ({args} inside [...] must be quoted: '--x={args}', '{args}')", err)
		}
		return nil, fmt.Errorf("parsing %s: %w", FileName, err)
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

var (
	yamlFieldError   = regexp.MustCompile(`field ((?s:.+)) not found in type`)
	yamlDuplicateKey = regexp.MustCompile(`mapping key (["'` + "`" + `].*?["'` + "`" + `]) already defined at line`)
	yamlScalarType   = regexp.MustCompile("cannot unmarshal (!!\\w+) `(?s:.*)` into (\\S+)")
	yamlAnchor       = regexp.MustCompile(`unknown anchor .* referenced`)
	yamlKeyName      = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

// hideYAMLValues removes scalar contents from decoder errors while retaining
// line numbers, expected types, and safe field names.
func hideYAMLValues(err error) error {
	if typeErr, ok := errors.AsType[*yaml.TypeError](err); ok {
		for i, message := range typeErr.Errors {
			message = yamlFieldError.ReplaceAllStringFunc(message, func(match string) string {
				parts := yamlFieldError.FindStringSubmatch(match)
				if yamlKeyName.MatchString(parts[1]) {
					return match
				}
				return strings.Replace(match, parts[1], "<key>", 1)
			})
			message = yamlDuplicateKey.ReplaceAllStringFunc(message, func(match string) string {
				start := strings.IndexByte(match, ' ')
				end := strings.Index(match, " already defined")
				key := strings.Trim(match[start+1:end], "\"'` ")
				if yamlKeyName.MatchString(key) {
					return match
				}
				return "mapping key <key>" + match[end:]
			})
			message = yamlScalarType.ReplaceAllString(message, "cannot unmarshal $1 into $2")
			typeErr.Errors[i] = message
		}
		return typeErr
	}
	message := yamlAnchor.ReplaceAllString(err.Error(), "unknown anchor referenced")
	if message != err.Error() { //nolint:error-string-compare // yaml.v3 reports unknown anchors only as decoder text, without a typed error.
		return errors.New(message)
	}
	return err
}

func (c *Config) validate() error {
	if c.Schema != SchemaVersion {
		return fmt.Errorf("schema: must be %d, got %d", SchemaVersion, c.Schema)
	}
	validators := []func() error{
		c.validateGraft,
		c.validateLimits,
		c.validateVersion,
		c.validateModules,
		c.validateTicket,
		c.validatePush,
		c.validateSecrets,
		c.validateLargeFiles,
		c.validateIgnoredSources,
		c.validateGoVet,
		c.validateReverts,
		c.validateHooks,
		c.validateLock,
		c.validateEnvs,
		c.validateDotEnvSets,
		c.validateFlags,
		c.validateRemovedKeys,
		c.validateDeploy,
		c.validateReleaseAuthors,
		c.validateTestDB,
		c.validateTasks,
		c.validateCache,
		c.validateVerify,
		c.validateServices,
		c.validateTools,
		c.validateWorktree,
		c.validateRemoteHeavy,
	}
	for _, validate := range validators {
		if err := validate(); err != nil {
			return err
		}
	}
	return nil
}

func (c *Config) validateModules() error {
	match, err := compileBranchGlobs("modules.hold_branches", c.Modules.HoldBranches)
	if err != nil {
		return err
	}
	c.Modules.Hold = match
	return nil
}

// NoReason stands where graft records a reason and none was given.
const NoReason = "no reason given"

// ReasonNotes names the turned-off checks, exemptions and permissions that
// give no reason, and a reason nothing reads. None of them stops a command.
func (c *Config) ReasonNotes() []string {
	var notes []string
	missing := func(reason, where, why string) {
		if strings.TrimSpace(reason) == "" {
			notes = append(notes, FileName+": "+where+": "+NoReason+"; "+why)
		}
	}
	if !c.GoVet.IsEnabled() || len(c.GoVet.Exclude) > 0 {
		missing(c.GoVet.Reason, "go_vet.reason", "say why vet is skipped")
	}
	if !c.GoFmt.IsEnabled() {
		missing(c.GoFmt.Reason, "go_fmt.reason", "say why formatting is skipped")
	}
	if c.PastLoad != "" {
		missing(c.PastLoad, "past_load", "refer to the user's word")
	}
	if c.Version.Reason != "" && c.Version.Mode != ModeNone {
		notes = append(notes, fmt.Sprintf("%s: version.reason has no effect in mode %q: it says why a project has no version", FileName, c.Version.Mode))
	}
	for _, check := range []struct {
		name       string
		exceptions []Exception
	}{
		{"secrets", c.Checks.Secrets.Exceptions},
		{"large_files", c.Checks.LargeFiles.Exceptions},
		{"ignored_sources", c.Checks.IgnoredSources.Exceptions},
		{"reverts", c.Checks.Reverts.Exceptions},
	} {
		for i, e := range check.exceptions {
			missing(e.Reason, fmt.Sprintf("checks.%s.exceptions[%d] (%s)", check.name, i, e.Path), "say why the path is exempt")
		}
	}
	if c.Deploy == nil {
		return notes
	}
	for _, name := range slices.Sorted(maps.Keys(c.Deploy.Targets)) {
		approved := c.Deploy.Targets[name].ApprovedRelease
		if approved == nil {
			continue
		}
		for i, at := range approved.Attribute {
			missing(at.Reason, fmt.Sprintf("deploy.targets.%s.approved_release.attribute[%d]", name, i), "say why the commit belongs to "+at.Item)
		}
	}
	return notes
}

// flowOptionalKey finds KEY? in a flow list, which YAML cannot parse unquoted.
var flowOptionalKey = regexp.MustCompile(`[A-Za-z0-9_]\?\s*[,\]]`)

var minGraftRe = regexp.MustCompile(`^>=\s*v?([0-9]+\.[0-9]+\.[0-9]+)$`)

func (c *Config) validateLimits() error {
	if c.Limits.Gate != nil && *c.Limits.Gate <= 0 {
		return errors.New("limits.gate: must be positive")
	}
	if c.Limits.Task != nil && *c.Limits.Task <= 0 {
		return errors.New("limits.task: must be positive")
	}
	return nil
}

func (c *Config) validateGraft() error {
	if c.Graft == "" {
		return nil
	}
	m := minGraftRe.FindStringSubmatch(strings.TrimSpace(c.Graft))
	if m == nil {
		return fmt.Errorf("graft: %q is not a minimum version like \">=0.5.0\"", c.Graft)
	}
	c.MinGraft = m[1]
	return nil
}

func (c *Config) validateVersion() error {
	v := &c.Version
	if v.TagPrefix == "" {
		v.TagPrefix = DefaultTagPrefix
	}
	switch v.Mode {
	case ModeFile:
		if v.File == "" {
			v.File = DefaultVersionFile
		}
		skip, err := compileBranchGlobs("version.skip_branches", v.SkipBranches)
		if err != nil {
			return err
		}
		v.Skip = skip
		if v.Build, err = compileBranchGlobs("version.build_branches", v.BuildBranches); err != nil {
			return err
		}
		if err := checkRelPath("version.file", v.File); err != nil {
			return err
		}
		for i := range v.Sync {
			if err := v.Sync[i].validate(fmt.Sprintf("version.sync[%d]", i)); err != nil {
				return err
			}
		}
		return nil
	case ModeGitTag, ModeNone:
		if v.File != "" || len(v.Sync) > 0 || v.TagOnCommit || len(v.SkipBranches) > 0 || len(v.BuildBranches) > 0 {
			return fmt.Errorf("version: file, sync, tag_on_commit, skip_branches and build_branches apply only to mode %q", ModeFile)
		}
		return nil
	case "":
		return fmt.Errorf("version.mode: required, one of %s, %s, %s", ModeFile, ModeGitTag, ModeNone)
	default:
		return fmt.Errorf("version.mode: unknown mode %q, want %s, %s or %s", v.Mode, ModeFile, ModeGitTag, ModeNone)
	}
}

func (s *SyncFile) validate(where string) error {
	if err := checkRelPath(where+".path", s.Path); err != nil {
		return err
	}
	switch s.Format {
	case FormatPlain:
		if len(s.Key) > 0 || s.Pattern != "" {
			return fmt.Errorf("%s: format plain takes neither key nor pattern", where)
		}
	case FormatJSON:
		if len(s.Key) == 0 || s.Pattern != "" {
			return fmt.Errorf("%s: format json needs key (list of object keys) and no pattern", where)
		}
	case FormatRegex:
		if s.Pattern == "" || len(s.Key) > 0 {
			return fmt.Errorf("%s: format regex needs pattern and no key", where)
		}
		re, err := regexp.Compile(s.Pattern)
		if err != nil {
			return fmt.Errorf("%s.pattern: %w", where, err)
		}
		if re.NumSubexp() != 1 {
			return fmt.Errorf("%s.pattern: needs exactly one capture group around the version, has %d", where, re.NumSubexp())
		}
		s.Regexp = re
	default:
		return fmt.Errorf("%s.format: want %s, %s or %s, got %q", where, FormatPlain, FormatJSON, FormatRegex, s.Format)
	}
	return nil
}

func (c *Config) validateTicket() error {
	if c.Ticket == nil {
		return nil
	}
	if c.Ticket.Pattern == "" {
		return errors.New("ticket.pattern: required when ticket is set")
	}
	re, err := regexp.Compile(c.Ticket.Pattern)
	if err != nil {
		return fmt.Errorf("ticket.pattern: %w", err)
	}
	c.Ticket.Regexp = re
	c.Ticket.Skip, err = compileBranchGlobs("ticket.skip_branches", c.Ticket.SkipBranches)
	return err
}

func (c *Config) validatePush() error {
	lease, err := compileBranchGlobs("push.force_with_lease", c.Push.ForceWithLease)
	if err != nil {
		return err
	}
	c.Push.Lease = lease
	seen := map[string]bool{}
	for _, remote := range c.Push.Remotes {
		if remote == "" || seen[remote] {
			return fmt.Errorf("push.remotes: empty or duplicate remote %q", remote)
		}
		seen[remote] = true
	}
	return nil
}

func (c *Config) validateSecrets() error {
	s := &c.Checks.Secrets
	for i, pattern := range s.ExtraPatterns {
		re, err := regexp.Compile(pattern)
		if err != nil {
			// Go's error quotes the expression, and a literal one is the
			// secret itself: name only what is wrong with it.
			reason := "invalid regexp"
			if syntaxErr, ok := errors.AsType[*syntax.Error](err); ok {
				reason += ": " + string(syntaxErr.Code)
			}
			return fmt.Errorf("checks.secrets.extra_patterns[%d]: %s (the expression is not shown: it may hold a secret)", i, reason)
		}
		s.Extra = append(s.Extra, re)
	}
	return validateExceptions("checks.secrets.exceptions", s.Exceptions)
}

func (c *Config) validateReverts() error {
	r := &c.Checks.Reverts
	switch {
	case r.Depth == 0:
		r.Depth = DefaultRevertDepth
	case r.Depth < 0:
		return fmt.Errorf("checks.reverts.depth: %d is negative", r.Depth)
	}
	return validateExceptions("checks.reverts.exceptions", r.Exceptions)
}

func (c *Config) validateLargeFiles() error {
	l := &c.Checks.LargeFiles
	if l.MaxBinaryBytes == 0 {
		l.MaxBinaryBytes = DefaultMaxBinaryBytes
	}
	if l.MaxTextBytes == 0 {
		l.MaxTextBytes = DefaultMaxTextBytes
	}
	if l.MaxBinaryBytes < 0 || l.MaxTextBytes < 0 {
		return errors.New("checks.large_files: size limits must be positive")
	}
	if l.BinaryExtensions == nil {
		l.BinaryExtensions = slices.Clone(DefaultBinaryExtensions)
	}
	for i, ext := range l.BinaryExtensions {
		if ext == "" || strings.ContainsAny(ext, "./\\") {
			return fmt.Errorf("checks.large_files.binary_extensions[%d]: %q must be a bare extension like png", i, ext)
		}
		l.BinaryExtensions[i] = strings.ToLower(ext)
	}
	return validateExceptions("checks.large_files.exceptions", l.Exceptions)
}

func (c *Config) validateIgnoredSources() error {
	i := &c.Checks.IgnoredSources
	if i.Extensions == nil {
		i.Extensions = slices.Clone(DefaultSourceExtensions)
	}
	for n, ext := range i.Extensions {
		if ext == "" || strings.ContainsAny(ext, "./\\") {
			return fmt.Errorf("checks.ignored_sources.extensions[%d]: %q must be a bare extension like go", n, ext)
		}
		i.Extensions[n] = strings.ToLower(ext)
	}
	return validateExceptions("checks.ignored_sources.exceptions", i.Exceptions)
}

func (c *Config) validateGoVet() error {
	for i, e := range c.GoVet.Exclude {
		if strings.TrimSpace(e) == "" || filepath.IsAbs(e) || strings.HasPrefix(path.Clean(e), "..") {
			return fmt.Errorf("go_vet.exclude[%d]: %q must be a directory inside the tree", i, e)
		}
	}
	return nil
}

func validateExceptions(where string, exceptions []Exception) error {
	for i := range exceptions {
		e := &exceptions[i]
		if e.Path == "" {
			return fmt.Errorf("%s[%d].path: required", where, i)
		}
		glob, err := CompileGlob(e.Path)
		if err != nil {
			return fmt.Errorf("%s[%d].path: %w", where, i, err)
		}
		e.Glob = glob
	}
	return nil
}

func (c *Config) validateHooks() error {
	if c.Hooks.Dir == "" {
		c.Hooks.Dir = DefaultHooksDir
	}
	return checkRelPath("hooks.dir", c.Hooks.Dir)
}

func (c *Config) validateLock() error {
	if c.Lock.Timeout == 0 {
		c.Lock.Timeout = DefaultLockTimeout
	}
	if c.Lock.Timeout < 0 {
		return errors.New("lock.timeout: must be positive")
	}
	switch c.Lock.Scope {
	case "":
		c.Lock.Scope = LockRepository
	case LockRepository, LockWorktree:
	default:
		return fmt.Errorf("lock.scope: %q, want %s or %s", c.Lock.Scope, LockRepository, LockWorktree)
	}
	return nil
}

func compileBranchGlobs(where string, globs []string) ([]*regexp.Regexp, error) {
	var res []*regexp.Regexp
	for i, g := range globs {
		re, err := CompileGlob(g)
		if err != nil {
			return nil, fmt.Errorf("%s[%d]: %w", where, i, err)
		}
		res = append(res, re)
	}
	return res, nil
}

// BranchMatches reports whether branch matches one of the compiled globs.
func BranchMatches(globs []*regexp.Regexp, branch string) bool {
	for _, re := range globs {
		if re.MatchString(branch) {
			return true
		}
	}
	return false
}

// checkRelPath accepts slash-separated paths inside the work tree.
func checkRelPath(where, p string) error {
	if p == "" {
		return fmt.Errorf("%s: required", where)
	}
	if strings.Contains(p, "\\") {
		return fmt.Errorf("%s: %q must use forward slashes", where, p)
	}
	clean := path.Clean(p)
	if path.IsAbs(p) || filepath.IsAbs(p) || clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("%s: %q must be a relative path inside the work tree", where, p)
	}
	return nil
}

// Matches reports whether a slash-separated repository path is exempted.
func Matches(exceptions []Exception, p string) bool {
	for _, e := range exceptions {
		if e.Glob.MatchString(p) {
			return true
		}
	}
	return false
}

// CompileGlob turns a gitignore-style glob into an anchored regexp: `*` and
// `?` stay within one path segment, `**` spans segments, and `dir/**/x`
// matches `dir/x` as well.
func CompileGlob(glob string) (*regexp.Regexp, error) {
	if err := checkRelPath("glob", glob); err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(glob); i++ {
		ch := glob[i]
		switch {
		case strings.HasPrefix(glob[i:], "**/"):
			b.WriteString("(?:.*/)?")
			i += 2
		case strings.HasPrefix(glob[i:], "**"):
			b.WriteString(".*")
			i++
		case ch == '*':
			b.WriteString("[^/]*")
		case ch == '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(string(ch)))
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}
