// Package userconfig reads the per-user graft settings in
// <user config dir>/graft/config.yaml: things that belong to the person, not
// to a project, such as where their tracker credentials live.
package userconfig

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/akit/v2/pressure"
	"go.yaml.in/yaml/v3"

	"github.com/aiseeq/graft/v2/internal/config"
)

// Config is the user's graft settings.
type Config struct {
	Jira  Jira   `yaml:"jira"`
	Tools Tools  `yaml:"tools"`
	Leaks *Leaks `yaml:"leaks"`
	// Load is how this machine takes heavy tasks.
	Load MachineLoad `yaml:"load"`
	// Limits are how long the gate and a task may take.
	Limits Limits `yaml:"limits"`
	// Commit is what graft commit asks of the user's messages.
	Commit Commit `yaml:"commit"`
	// Modules names module path prefixes graft keeps at their latest release.
	Modules Modules `yaml:"modules"`
	// RemoteHeavy is the host heavy work of every project overflows to, when
	// the project names none of its own; it defaults to when: busy.
	RemoteHeavy *config.RemoteHeavy `yaml:"remote_heavy"`
	// Install is where the install step copies what it installs here.
	Install Install `yaml:"install"`
	// WorktreeClean is for graft worktree clean on the remotes.
	WorktreeClean WorktreeClean `yaml:"worktree_clean"`
	// Merge is for graft merge in projects that do not say it themselves.
	Merge Merge `yaml:"merge"`
}

// Merge is where graft merge makes its tree, as merge.tree of a project.
type Merge struct {
	Tree string `yaml:"tree"`
}

// WorktreeClean is what graft worktree clean needs to remove from the remotes
// branches whose work is in the trunk under other hashes.
type WorktreeClean struct {
	// Authors are the user's own author emails: a branch with a commit of
	// anyone else stays. With none, branches go only as ancestors.
	Authors []string `yaml:"authors"`
	// OpenPRs are the commands that name the branches of open pull requests
	// on hosts other than GitHub.
	OpenPRs []OpenPRs `yaml:"open_prs"`
}

// OpenPRs is the command for one host: it prints the head and base branches
// of the open pull requests of {owner} and {repo}, one per line.
type OpenPRs struct {
	Host string   `yaml:"host"`
	Run  []string `yaml:"run"`
}

func (w *WorktreeClean) normalize(path string) error {
	for i, a := range w.Authors {
		w.Authors[i] = strings.TrimSpace(a)
		if !strings.Contains(a, "@") {
			return fmt.Errorf("%s: worktree_clean.authors: %q is no email", path, a)
		}
	}
	for _, o := range w.OpenPRs {
		if o.Host == "" || len(o.Run) == 0 || o.Run[0] == "" {
			return fmt.Errorf("%s: worktree_clean.open_prs: an entry needs host and run", path)
		}
	}
	return nil
}

// Install names hosts that receive binaries installed by an install step.
type Install struct {
	Hosts []string `yaml:"hosts"`
}

// RemoteHeavySettings returns the user's remote host when configured.
func RemoteHeavySettings() (*config.RemoteHeavy, error) {
	cfg, _, err := Load()
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return cfg.RemoteHeavy, nil
}

// Modules lists Go module path prefixes whose requirements graft raises to
// their latest published versions before a commit or a manual gate.
type Modules struct {
	Latest    []string `yaml:"latest"`
	ForeignGo bool     `yaml:"foreign_go"`
}

// IsLatest reports whether path is equal to a configured prefix or below it.
func (m Modules) IsLatest(path string) bool {
	for _, prefix := range m.Latest {
		prefix = strings.TrimSuffix(prefix, "/")
		if prefix != "" && (path == prefix || strings.HasPrefix(path, prefix+"/")) {
			return true
		}
	}
	return false
}

// PinnedOwnTool reports the module path when tool pins a module in modules.latest.
func (m Modules) PinnedOwnTool(tool config.Tool) string {
	pkg, version := tool.Pin()
	if version != "" && m.IsLatest(pkg) {
		return pkg
	}
	return ""
}

// ModulesSettings is the user's module settings; without a user config none
// are enabled.
func ModulesSettings() (Modules, error) {
	cfg, _, err := Load()
	if errors.Is(err, ErrNotFound) {
		return Modules{}, nil
	}
	if err != nil {
		return Modules{}, err
	}
	return cfg.Modules, nil
}

// Commit is what graft commit asks of the messages in every project of the
// user.
type Commit struct {
	// Conventional asks for a Conventional Commits subject.
	Conventional bool `yaml:"conventional"`
	// LocalBranches are branch globs whose commits stay on this machine
	// until someone merges them: a plain git commit there passes the hook
	// after the checks, with no gate, no version bump and no push.
	LocalBranches []string `yaml:"local_branches"`
}

// CommitSettings is the user's commit settings; without a user config none
// is asked for.
func CommitSettings() (Commit, error) {
	cfg, _, err := Load()
	if errors.Is(err, ErrNotFound) {
		return Commit{}, nil
	}
	if err != nil {
		return Commit{}, err
	}
	return cfg.Commit, nil
}

// Limits are the durations reported by stats and the machine-wide boundary
// for heavy work. Commit and amend include waits and pushes in their duration.
type Limits struct {
	Gate   time.Duration `yaml:"gate"`
	Task   time.Duration `yaml:"task"`
	Commit time.Duration `yaml:"commit"`
	Light  time.Duration `yaml:"light"`
	// These flags identify limits explicitly set in the user config.
	gateSet, taskSet, commitSet bool
}

// DefaultLimits set the reporting limits and the machine-wide heavy boundary.
var DefaultLimits = Limits{Gate: time.Minute, Task: 8 * time.Minute, Commit: 10 * time.Second, Light: 10 * time.Second}

func (l *Limits) normalize(path string) error {
	if l.Gate < 0 || l.Task < 0 || l.Commit < 0 {
		return fmt.Errorf("%s: limits: gate, task and commit must be positive", path)
	}
	if l.Light < 0 {
		return fmt.Errorf("%s: limits: light must be positive", path)
	}
	l.gateSet, l.taskSet = l.Gate != 0, l.Task != 0
	l.commitSet = l.Commit != 0
	if l.Gate == 0 {
		l.Gate = DefaultLimits.Gate
	}
	if l.Task == 0 {
		l.Task = DefaultLimits.Task
	}
	if l.Commit == 0 {
		l.Commit = DefaultLimits.Commit
	}
	if l.Light == 0 {
		l.Light = DefaultLimits.Light
	}
	return nil
}

// LimitSelection includes the effective values and the config source of each.
type LimitSelection struct {
	Values       Limits
	GateSource   string
	TaskSource   string
	CommitSource string
}

// LimitSettingsFor applies project settings over user settings and built-ins.
func LimitSettingsFor(project config.ProjectLimits) (LimitSelection, error) {
	cfg, _, err := Load()
	selection := LimitSelection{Values: DefaultLimits, GateSource: "built-in limits.gate", TaskSource: "built-in limits.task", CommitSource: "built-in limits.commit"}
	switch {
	case errors.Is(err, ErrNotFound):
	case err != nil:
		return LimitSelection{}, err
	default:
		selection.Values = cfg.Limits
		if cfg.Limits.gateSet {
			selection.GateSource = "user config limits.gate"
		}
		if cfg.Limits.taskSet {
			selection.TaskSource = "user config limits.task"
		}
		if cfg.Limits.commitSet {
			selection.CommitSource = "user config limits.commit"
		}
	}
	// config.Parse has refused a project limit that is not positive.
	if project.Gate != nil {
		selection.Values.Gate, selection.GateSource = *project.Gate, "project .graft.yaml limits.gate"
	}
	if project.Task != nil {
		selection.Values.Task, selection.TaskSource = *project.Task, "project .graft.yaml limits.task"
	}
	if project.Commit != nil {
		selection.Values.Commit, selection.CommitSource = *project.Commit, "project .graft.yaml limits.commit"
	}
	return selection, nil
}

// MachineLoad tunes how heavy tasks run on this machine. Pressure limits
// come from akit's pressure settings; graft keeps its task queue controls
// here. Settle sets the sliding window for runnable tasks. Interval sets
// the minimum time between admissions, even if the previous task finished.
type MachineLoad struct {
	Threads  int           `yaml:"threads"`
	Settle   time.Duration `yaml:"settle"`
	Interval time.Duration `yaml:"interval"`
	Poll     time.Duration `yaml:"poll"`
	Continue *ContinueLoad `yaml:"continue"`
	// Order is the order of the ordinary tickets: OrderCost, or by arrival.
	Order string `yaml:"order"`
	// Strict YAML decoding still accepts these retired keys in config.yaml.
	LegacyMeanCandidate  bool `yaml:"mean_candidate"`   //nolint:unused-config-field // Keep accepting this retired setting so old configs still load.
	LegacyNoFirstMeasure bool `yaml:"no_first_measure"` //nolint:unused-config-field // Keep accepting this retired setting so old configs still load.
	LegacyLA1Impact      bool `yaml:"la1_impact"`       //nolint:unused-config-field // Keep accepting this retired setting so old configs still load.
}

// OrderArrival and OrderCost are the values of load.order: first come, first
// served, or cheap tasks ahead of dear ones that joined up to an hour earlier.
const (
	OrderArrival = "arrival"
	OrderCost    = "cost"
)

// ContinueLoad lets the next step of a check that another machine sends here
// start without the queue, soon after the previous one ended. Load.Continue
// is nil without the key: every step queues.
type ContinueLoad struct {
	// Passes is how many tasks admitted this way may run at once.
	Passes int `yaml:"passes"`
	// Load is the stop for the runnable count and for LA1, above the
	// queue's own: a step that finds either at Load queues.
	Load float64 `yaml:"load"`
	// Free is the available memory a step needs to find.
	Free ByteSize `yaml:"free"`
	// Work bounds how long the steps since the last ordinary admission ran.
	Work time.Duration `yaml:"work"`
	// Gap is the longest pause between two steps.
	Gap time.Duration `yaml:"gap"`
}

// DefaultContinue fills what load.continue leaves out.
var DefaultContinue = ContinueLoad{Passes: 2, Load: 20, Free: 10e9, Work: 2 * time.Minute, Gap: 30 * time.Second}

func (c *ContinueLoad) normalize(path string) error {
	if c.Passes < 0 || c.Load < 0 || math.IsNaN(c.Load) || c.Work < 0 || c.Gap < 0 {
		return fmt.Errorf("%s: load.continue: passes, load, work and gap must be positive", path)
	}
	d := DefaultContinue
	c.Passes = cmp.Or(c.Passes, d.Passes)
	c.Load = cmp.Or(c.Load, d.Load)
	c.Free = cmp.Or(c.Free, d.Free)
	c.Work = cmp.Or(c.Work, d.Work)
	c.Gap = cmp.Or(c.Gap, d.Gap)
	return nil
}

// ByteSize is a number of bytes written with its unit: 10GB, 512MiB.
type ByteSize int64

// UnmarshalYAML reads a whole number followed by MB, GB, MiB or GiB.
func (b *ByteSize) UnmarshalYAML(node *yaml.Node) error {
	for unit, size := range map[string]int64{"MB": 1e6, "GB": 1e9, "MiB": 1 << 20, "GiB": 1 << 30} {
		digits, ok := strings.CutSuffix(node.Value, unit)
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSpace(digits), 10, 64)
		if err != nil || n <= 0 || n > math.MaxInt64/size {
			break
		}
		*b = ByteSize(n * size)
		return nil
	}
	return fmt.Errorf("line %d: %q is not a size such as 10GB or 512MiB", node.Line, node.Value)
}

// DefaultLoad is a shared machine's: heavy tasks start while fewer tasks are
// ready to run than it has threads, with the disk and the swap calm. The
// count is averaged over several readings.
var DefaultLoad = MachineLoad{Threads: 4, Settle: 10 * time.Second, Interval: 5 * time.Second, Poll: 5 * time.Second, Order: OrderArrival}

// LoadSettings is the user's load settings over the defaults; without a user
// config it is the defaults.
func LoadSettings() (MachineLoad, error) {
	cfg, _, err := Load()
	if errors.Is(err, ErrNotFound) {
		return DefaultLoad, nil
	}
	if err != nil {
		return MachineLoad{}, err
	}
	return cfg.Load, nil
}

func (l *MachineLoad) normalize(path string) error {
	d := DefaultLoad
	if l.Threads == 0 {
		l.Threads = d.Threads
	}
	if l.Settle == 0 {
		l.Settle = d.Settle
	}
	if l.Interval == 0 {
		l.Interval = d.Interval
	}
	if l.Poll == 0 {
		l.Poll = d.Poll
	}
	if l.Continue != nil {
		if err := l.Continue.normalize(path); err != nil {
			return err
		}
	}
	if l.Order == "" {
		l.Order = d.Order
	}
	switch {
	case l.Order != OrderArrival && l.Order != OrderCost:
		return fmt.Errorf("%s: load.order: %q is neither %s nor %s", path, l.Order, OrderArrival, OrderCost)
	case l.Threads < 0:
		return fmt.Errorf("%s: load.threads: %d is negative", path, l.Threads)
	case l.Interval < 0:
		return fmt.Errorf("%s: load.interval: %s is negative", path, l.Interval)
	case l.Settle < 0 || l.Poll < 0:
		return fmt.Errorf("%s: load: settle and poll must be positive", path)
	}
	return nil
}

// Leaks keeps the user's private names out of their public repositories. The
// lists stay here, outside any repository.
type Leaks struct {
	GitHubVisibility bool `yaml:"github_visibility"`
	// PublicRemotes are remote URL prefixes, host/path form
	// (github.com/someone/): a repository pushing to one is public.
	PublicRemotes []string `yaml:"public_remotes"`
	// PrivateRemotes are remote URL prefixes in the same form that make a
	// repository private under any public prefix, a narrower one too:
	// github.com/someone/secret-tool under github.com/someone/.
	PrivateRemotes []string `yaml:"private_remotes"`
	// PrivateSources are private project directories; the Go identifiers
	// they declare are private names.
	PrivateSources []string `yaml:"private_sources"`
	// TermsFile lists private terms, "kind: regexp" per line.
	TermsFile string `yaml:"terms_file"`
	// MinNameLength drops shorter identifiers; DefaultMinNameLength if 0.
	MinNameLength int `yaml:"min_name_length"`
	// Allow exempts a name or a term match everywhere.
	Allow []LeakAllow `yaml:"allow"`
}

// LeakAllow exempts one name or term match. The leak check names one without
// a reason.
type LeakAllow struct {
	Term   string `yaml:"term"`
	Reason string `yaml:"reason"`
}

// DefaultMinNameLength keeps camel-case names of two short words and longer.
const DefaultMinNameLength = 10

// Tools says where graft installs pinned tools. Empty BinDir leaves it to go
// install (GOBIN, else GOPATH/bin).
type Tools struct {
	BinDir string `yaml:"bin_dir"`
}

// Jira says where the Jira credentials are: an env file with JIRA_BASE_URL,
// JIRA_EMAIL and JIRA_API_TOKEN.
type Jira struct {
	EnvFile string `yaml:"env_file"`
}

// Path returns the user config file location.
func Path() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("locating the user config: %w", err)
	}
	return filepath.Join(dir, "graft", "config.yaml"), nil
}

// loaded keeps what each path held when this process first read it.
var loaded struct {
	sync.Mutex
	files map[string]loadedFile
}

type loadedFile struct {
	cfg *Config
	err error
}

// Load reads the user config. A missing file is ErrNotFound: callers decide
// whether they need it. A process reads the file once and goes on with that: a
// task may wait for the machine for an hour while a newer graft is installed
// and its keys, which this one would refuse, are added to the file.
func Load() (*Config, string, error) {
	path, err := Path()
	if err != nil {
		return nil, "", err
	}
	loaded.Lock()
	defer loaded.Unlock()
	file, ok := loaded.files[path]
	if !ok {
		file.cfg, file.err = read(path)
		if loaded.files == nil {
			loaded.files = map[string]loadedFile{}
		}
		loaded.files[path] = file
	}
	if file.err != nil {
		return nil, path, file.err
	}
	cfg := *file.cfg
	return &cfg, path, nil
}

func read(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, path)
	}
	if err != nil {
		return nil, fmt.Errorf("reading the user config: %w", err)
	}
	if err := rejectMovedLoadLimits(data, path); err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var cfg Config
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if cfg.Tools.BinDir != "" {
		if cfg.Tools.BinDir, err = ExpandHome(cfg.Tools.BinDir); err != nil {
			return nil, err
		}
		if !filepath.IsAbs(cfg.Tools.BinDir) {
			return nil, fmt.Errorf("%s: tools.bin_dir must be absolute or start with ~/", path)
		}
	}
	if cfg.Jira.EnvFile != "" {
		if cfg.Jira.EnvFile, err = ExpandHome(cfg.Jira.EnvFile); err != nil {
			return nil, err
		}
	}
	if cfg.Leaks != nil {
		if err := cfg.Leaks.normalize(path); err != nil {
			return nil, err
		}
	}
	if err := cfg.WorktreeClean.normalize(path); err != nil {
		return nil, err
	}
	if err := config.CheckMergeTree(cfg.Merge.Tree); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := cfg.Limits.normalize(path); err != nil {
		return nil, err
	}
	if err := cfg.Load.normalize(path); err != nil {
		return nil, err
	}
	if cfg.RemoteHeavy != nil {
		if err := cfg.RemoteHeavy.Normalize("busy", config.DefaultBrokenExit); err != nil {
			return nil, err
		}
	}
	return &cfg, nil
}

func rejectMovedLoadLimits(data []byte, path string) error {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil
	}
	root := doc.Content[0]
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value != "load" || root.Content[i+1].Kind != yaml.MappingNode {
			continue
		}
		for j := 0; j+1 < len(root.Content[i+1].Content); j += 2 {
			key := root.Content[i+1].Content[j].Value
			switch key {
			case "wait_above", "max_io_full", "max_mem_some", "max_swap_kbs", "swap_window":
				pressurePath, err := pressure.LimitsPath()
				if err != nil {
					return fmt.Errorf("%s: load: %s moved to pressure.yaml (%s): %w", path, key, strings.Join(pressure.LimitKeys, ", "), err)
				}
				return fmt.Errorf("%s: load: %s moved to %s (keys: %s)", path, key, pressurePath, strings.Join(pressure.LimitKeys, ", "))
			}
		}
	}
	return nil
}

func (l *Leaks) normalize(path string) error {
	if len(l.PublicRemotes) == 0 {
		return fmt.Errorf("%s: leaks.public_remotes: required", path)
	}
	if err := checkRemotePrefixes(path, "public_remotes", l.PublicRemotes); err != nil {
		return err
	}
	if err := checkRemotePrefixes(path, "private_remotes", l.PrivateRemotes); err != nil {
		return err
	}
	if len(l.PrivateSources) == 0 && l.TermsFile == "" {
		return fmt.Errorf("%s: leaks: set private_sources, terms_file or both", path)
	}
	for i, src := range l.PrivateSources {
		abs, err := ExpandHome(src)
		if err != nil {
			return err
		}
		if !filepath.IsAbs(abs) {
			return fmt.Errorf("%s: leaks.private_sources[%d] must be absolute or start with ~/", path, i)
		}
		l.PrivateSources[i] = abs
	}
	if l.TermsFile != "" {
		abs, err := ExpandHome(l.TermsFile)
		if err != nil {
			return err
		}
		if !filepath.IsAbs(abs) {
			return fmt.Errorf("%s: leaks.terms_file must be absolute or start with ~/", path)
		}
		l.TermsFile = abs
	}
	if l.MinNameLength == 0 {
		l.MinNameLength = DefaultMinNameLength
	}
	if l.MinNameLength < 0 {
		return fmt.Errorf("%s: leaks.min_name_length must be positive", path)
	}
	for i, a := range l.Allow {
		if a.Term == "" {
			return fmt.Errorf("%s: leaks.allow[%d].term: required", path, i)
		}
	}
	return nil
}

func checkRemotePrefixes(path, key string, prefixes []string) error {
	for i, p := range prefixes {
		if strings.Contains(p, "://") || strings.Contains(p, "@") {
			return fmt.Errorf("%s: leaks.%s[%d]: %q must be host/path like github.com/someone/", path, key, i, p)
		}
	}
	return nil
}

// RemoteIsPublic reports whether a remote URL falls under one of the public
// prefixes and under none of the private ones, compared as NormalizeRemote
// puts them.
func (l *Leaks) RemoteIsPublic(url string) bool {
	// Case is ignored: hosts such as GitHub take the owner in any case, and
	// a public match too many only scans more.
	norm := strings.ToLower(NormalizeRemote(url))
	under := func(prefixes []string) bool {
		return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(norm, strings.ToLower(p)) })
	}
	return under(l.PublicRemotes) && !under(l.PrivateRemotes)
}

// NormalizeRemote puts a remote URL as host/path: the scp-like form
// (git@host:path) and URL forms (ssh://git@host:22/path, https://token@Host/path)
// lose the user, the port and leading slashes of the path, and the host is
// lower case, as host names are. A local path, or a file:// URL's path, stays
// as it is.
func NormalizeRemote(url string) string {
	if scheme, rest, ok := strings.Cut(url, "://"); ok {
		if strings.EqualFold(scheme, "file") {
			return rest
		}
		hostPart, p, _ := strings.Cut(rest, "/")
		if at := strings.LastIndex(hostPart, "@"); at >= 0 {
			hostPart = hostPart[at+1:]
		}
		if h, _, ok := strings.Cut(hostPart, ":"); ok {
			hostPart = h
		}
		return strings.ToLower(hostPart) + "/" + strings.TrimLeft(p, "/")
	}
	if hostPart, p, ok := strings.Cut(url, ":"); ok && !strings.Contains(hostPart, "/") {
		if at := strings.LastIndex(hostPart, "@"); at >= 0 {
			hostPart = hostPart[at+1:]
		}
		return strings.ToLower(hostPart) + "/" + strings.TrimLeft(p, "/")
	}
	return url
}

// ErrNotFound means the user has no graft config file.
var ErrNotFound = errors.New("user config not found")

// ExpandHome makes ~ and a path starting with ~/ the home directory and a
// path under it; any other path is returned as it is.
func ExpandHome(p string) (string, error) {
	if p != "~" && !strings.HasPrefix(p, "~/") {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("expanding %s: %w", p, err)
	}
	return filepath.Join(home, strings.TrimPrefix(p, "~")), nil
}
