package userconfig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/akit/v2/pressure"
	"github.com/aiseeq/graft/v2/internal/config"
)

func TestUserconfigRemoteIsPublic(t *testing.T) {
	l := &Leaks{PublicRemotes: []string{"github.com/someone/"}}
	for url, want := range map[string]bool{
		"git@github.com:someone/tool.git":           true,
		"https://github.com/someone/tool":           true,
		"ssh://git@github.com/someone/tool.git":     true,
		"https://token@github.com/someone/tool.git": true,
		"git@github.com:other/tool.git":             false,
		"git@bitbucket.org:someone/tool.git":        false,
		"/srv/git/someone/tool.git":                 false,
		"ssh://git@github.com:22/someone/tool.git":  true,
		"https://GitHub.com/someone/tool.git":       true,
		"git@github.com:/someone/tool.git":          true,
		"git@GITHUB.COM:someone/tool":               true,
		"https://github.com/SomeOne/tool.git":       true,
	} {
		if got := l.RemoteIsPublic(url); got != want {
			t.Errorf("%s: %v, want %v", url, got, want)
		}
	}
}

func TestPinnedOwnTool(t *testing.T) {
	modules := Modules{Latest: []string{"example.org/team/"}}
	for _, tc := range []struct {
		name, install, want string
	}{
		{"pinned own", "example.org/team/tool/cmd/x@v1.2.3", "example.org/team/tool/cmd/x"},
		{"latest", "example.org/team/tool@latest", ""},
		{"unpinned", "example.org/team/tool", ""},
		{"foreign", "example.org/other/tool@v1.2.3", ""},
		{"prefix is not a path segment", "example.org/teamX/tool@v1.2.3", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := modules.PinnedOwnTool(config.Tool{GoInstall: tc.install}); got != tc.want {
				t.Errorf("PinnedOwnTool(%q) = %q, want %q", tc.install, got, tc.want)
			}
		})
	}
}

func TestModulesIsLatest(t *testing.T) {
	m := Modules{Latest: []string{"example.com/own/", "example.org/team"}}
	for path, want := range map[string]bool{
		"example.com/own":       true,
		"example.com/own/lib":   true,
		"example.com/ownish":    false,
		"example.org/team/tool": true,
		"example.org/teams":     false,
	} {
		if got := m.IsLatest(path); got != want {
			t.Errorf("IsLatest(%q): %v, want %v", path, got, want)
		}
	}
}

// A narrower private prefix wins over the public prefix it lies under.
func TestUserconfigRemoteIsPublicPrivateOverrides(t *testing.T) {
	l := &Leaks{PublicRemotes: []string{"github.com/someone/"}, PrivateRemotes: []string{"github.com/someone/secret-tool"}}
	for url, want := range map[string]bool{
		"git@github.com:someone/secret-tool.git":       false,
		"https://github.com/someone/secret-tool":       false,
		"ssh://git@github.com/someone/secret-tool.git": false,
		"git@github.com:someone/tool.git":              true,
		"https://github.com/someone/tool":              true,
	} {
		if got := l.RemoteIsPublic(url); got != want {
			t.Errorf("%s: %v, want %v", url, got, want)
		}
	}
}

func TestLeaksNormalize(t *testing.T) {
	t.Setenv("HOME", "/srv/projectA")
	l := &Leaks{PublicRemotes: []string{"github.com/someone/"}, PrivateSources: []string{"~/work/a"}, Allow: []LeakAllow{{Term: "X", Reason: "why"}, {Term: "Y"}}}
	if err := l.normalize("cfg"); err != nil {
		t.Fatal(err)
	}
	if l.PrivateSources[0] != "/srv/projectA/work/a" || l.MinNameLength != DefaultMinNameLength {
		t.Errorf("%+v", l)
	}
	for _, bad := range []*Leaks{
		{PrivateSources: []string{"/a"}},
		{PublicRemotes: []string{"https://github.com/x/"}, PrivateSources: []string{"/a"}},
		{PublicRemotes: []string{"github.com/x/"}},
		{PublicRemotes: []string{"github.com/x/"}, PrivateSources: []string{"rel/dir"}},
		{PublicRemotes: []string{"github.com/x/"}, PrivateSources: []string{"/a"}, Allow: []LeakAllow{{Reason: "why"}}},
		{PublicRemotes: []string{"github.com/x/"}, PrivateRemotes: []string{"git@github.com:x/y"}, PrivateSources: []string{"/a"}},
		{PublicRemotes: []string{"github.com/x/"}, PrivateRemotes: []string{"https://github.com/x/y"}, PrivateSources: []string{"/a"}},
	} {
		if err := bad.normalize("cfg"); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestLoadNormalize(t *testing.T) {
	l := MachineLoad{Threads: 8}
	if err := l.normalize("cfg"); err != nil || l.Threads != 8 || l.Settle != DefaultLoad.Settle || l.Interval != 5*time.Second {
		t.Errorf("defaults: %+v, %v", l, err)
	}
	for _, bad := range []MachineLoad{{Threads: -1}, {Poll: -1}, {Settle: -1}, {Interval: -1}, {Order: "cheap"}} {
		if err := bad.normalize("cfg"); err == nil {
			t.Errorf("%+v: want an error", bad)
		}
	}
}

// forgetLoaded makes the next Load read the file, as in a process of its own.
func forgetLoaded() {
	loaded.Lock()
	defer loaded.Unlock()
	loaded.files = nil
}

// A process goes on with what it read first, while a newer graft adds a key
// this one does not know, also where there was no file; one that starts later
// refuses the key.
func TestLoadReadsTheFileOnce(t *testing.T) {
	for _, first := range []string{"", "load: {threads: 6}\n"} {
		dir := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", dir)
		t.Setenv("APPDATA", dir)
		path := filepath.Join(dir, "graft", "config.yaml")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if first != "" {
			if err := os.WriteFile(path, []byte(first), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		before, err := LoadSettings()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("load: {threads: 7, key_of_a_newer_graft: 1}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if after, err := LoadSettings(); err != nil || after != before {
			t.Errorf("after %q: %+v, %v; want %+v", first, after, err, before)
		}
		forgetLoaded()
		if _, err := LoadSettings(); err == nil || !strings.Contains(err.Error(), "key_of_a_newer_graft") {
			t.Errorf("a later start: %v; want a refusal that names the key", err)
		}
	}
}

func TestLoadInterval(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	if l, err := LoadSettings(); err != nil || l.Interval != 5*time.Second || l.Settle != 10*time.Second {
		t.Fatalf("without config: %+v, %v", l, err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "graft"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		config           string
		interval, window time.Duration
	}{
		{"settle: 8s", 5 * time.Second, 8 * time.Second},
		{"interval: 2500ms", 2500 * time.Millisecond, 10 * time.Second},
		{"interval: 0s, settle: 0s", 5 * time.Second, 10 * time.Second},
	} {
		if err := os.WriteFile(filepath.Join(dir, "graft", "config.yaml"), []byte("load: {"+tc.config+"}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		forgetLoaded()
		if l, err := LoadSettings(); err != nil || l.Interval != tc.interval || l.Settle != tc.window {
			t.Errorf("%s: %+v, %v", tc.config, l, err)
		}
	}
}

func TestLightLimitDefaultsAndLoadsFromUserConfig(t *testing.T) {
	if DefaultLimits.Light != 10*time.Second {
		t.Fatalf("default light limit = %s, want 10s", DefaultLimits.Light)
	}
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	path := filepath.Join(cfgDir, "graft", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("limits:\n  light: 250ms\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := Load()
	if err != nil || cfg.Limits.Light != 250*time.Millisecond {
		t.Fatalf("loaded light limit = %v, %v", cfg, err)
	}
}

func TestLoadRemoteHeavyWhen(t *testing.T) {
	for _, tc := range []struct{ when, want string }{
		{"", ""},
		{", when: always", ""},
		{", when: busy", `remote_heavy.when: want always, got "busy"`},
	} {
		dir := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", dir)
		if err := os.MkdirAll(filepath.Join(dir, "graft"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "graft", "config.yaml"), []byte("remote_heavy: {host: pc, up: [a], run: [b]"+tc.when+"}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		forgetLoaded()
		cfg, _, err := Load()
		if tc.want != "" {
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Load with %q: %v, want %q", tc.when, err, tc.want)
			}
			continue
		}
		if err != nil || cfg.RemoteHeavy.When != "always" {
			t.Errorf("Load with %q: %v, want when: always", tc.when, err)
		}
	}
}

func TestLoadPressureLimitsMustMoveToAkit(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	for _, key := range []string{"max_io_full", "wait_above"} {
		path := filepath.Join(cfgDir, "graft", "config.yaml")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("load: {"+key+": 10}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		forgetLoaded()
		_, _, err := Load()
		pressurePath, pathErr := pressure.LimitsPath()
		if pathErr != nil {
			t.Fatal(pathErr)
		}
		if err == nil || !strings.Contains(err.Error(), path+": load: "+key+" moved to "+pressurePath) || !strings.Contains(err.Error(), strings.Join(pressure.LimitKeys, ", ")) {
			t.Errorf("load key %s: got %v, want moved-key error naming %s and keys %v", key, err, pressurePath, pressure.LimitKeys)
		}
	}
}

func TestLoadWorktreeCleanSettings(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	path := filepath.Join(cfgDir, "graft", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	data := "worktree_clean:\n  authors: [user@example.com, second@example.com]\n  open_prs:\n    - host: example.org\n      run: [pr-list, '{owner}', '{repo}']\n"
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.WorktreeClean.Authors) != 2 || cfg.WorktreeClean.Authors[0] != "user@example.com" {
		t.Fatalf("authors = %#v", cfg.WorktreeClean.Authors)
	}
	if len(cfg.WorktreeClean.OpenPRs) != 1 || cfg.WorktreeClean.OpenPRs[0].Host != "example.org" || len(cfg.WorktreeClean.OpenPRs[0].Run) != 3 {
		t.Fatalf("open PR command = %#v", cfg.WorktreeClean.OpenPRs)
	}
}

func TestLoadRefusesWorktreeCleanWithoutMeaning(t *testing.T) {
	for _, body := range []string{"authors: [name]", "authors: ['']", "open_prs: [{host: example.org}]", "open_prs: [{run: [list]}]", "open_prs: [{host: example.org, run: ['']}]"} {
		cfgDir := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", cfgDir)
		path := filepath.Join(cfgDir, "graft", "config.yaml")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("worktree_clean:\n  "+body+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Load(); err == nil || !strings.Contains(err.Error(), "worktree_clean.") {
			t.Errorf("%s: error = %v, want a refusal", body, err)
		}
	}
}

func TestLimitSettingsForPrecedence(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	got, err := LimitSettingsFor(config.ProjectLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Values != DefaultLimits || got.GateSource != "built-in limits.gate" || got.TaskSource != "built-in limits.task" {
		t.Fatalf("built-in: %+v", got)
	}
	path := filepath.Join(cfgDir, "graft", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("limits: {gate: 2m, task: 4m}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	forgetLoaded()
	got, err = LimitSettingsFor(config.ProjectLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Values.Gate != 2*time.Minute || got.Values.Task != 4*time.Minute || got.GateSource != "user config limits.gate" {
		t.Fatalf("user config: %+v", got)
	}
	gate, task := 30*time.Second, 6*time.Minute
	got, err = LimitSettingsFor(config.ProjectLimits{Gate: &gate})
	if err != nil {
		t.Fatal(err)
	}
	if got.Values.Gate != gate || got.Values.Task != 4*time.Minute || got.GateSource != "project .graft.yaml limits.gate" || got.TaskSource != "user config limits.task" {
		t.Fatalf("project gate: %+v", got)
	}
	got, err = LimitSettingsFor(config.ProjectLimits{Task: &task})
	if err != nil {
		t.Fatal(err)
	}
	if got.Values.Gate != 2*time.Minute || got.Values.Task != task || got.TaskSource != "project .graft.yaml limits.task" {
		t.Fatalf("project task: %+v", got)
	}
	// A key the user config leaves out is the built-in one, and says so.
	if err := os.WriteFile(path, []byte("limits: {gate: 2m}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	forgetLoaded()
	got, err = LimitSettingsFor(config.ProjectLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Values.Task != DefaultLimits.Task || got.TaskSource != "built-in limits.task" || got.GateSource != "user config limits.gate" {
		t.Fatalf("user config without task: %+v", got)
	}
}

func TestLimitsNormalize(t *testing.T) {
	l := Limits{Task: time.Hour}
	if err := l.normalize("cfg"); err != nil || l.Gate != time.Minute || l.Task != time.Hour {
		t.Errorf("defaults: %+v, %v", l, err)
	}
	for _, bad := range []Limits{{Gate: -1}, {Task: -1}} {
		if err := bad.normalize("cfg"); err == nil {
			t.Errorf("%+v: want an error", bad)
		}
	}
}

// What an earlier graft took under a key that is gone does not stop this one;
// another unknown key still does.
func TestLoadAcceptsRetiredSettings(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	path := filepath.Join(dir, "graft", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	read := func(text string) (MachineLoad, error) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		forgetLoaded()
		return LoadSettings()
	}
	for _, text := range []string{
		"load: {poll: 7s, continue: {passes: 1, load: 7.5, free: 512MiB, work: 1m, gap: 10s}}",
		"load: {poll: 7s, continue: {}}",
		"load: {poll: 7s, continue: }",
		"merge: {tree: fixed}\nload: {poll: 7s}",
		"merge: {tree: temporary}\nload: {poll: 7s}",
		"merge: {tree: }\nload: {poll: 7s}",
		"merge: {}\nload: {poll: 7s}",
	} {
		if l, err := read(text); err != nil || l.Poll != 7*time.Second {
			t.Errorf("%s: %+v, %v", text, l, err)
		}
	}
	for _, text := range []string{"load: {continued: {}}", "merge: {trees: fixed}", "merged: {tree: fixed}"} {
		if _, err := read(text); err == nil {
			t.Errorf("%s: accepted", text)
		}
	}
}

func TestLoadAcceptsRetiredForecastSettings(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	path := filepath.Join(dir, "graft", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("load: {mean_candidate: true, no_first_measure: false, la1_impact: true}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	l, err := LoadSettings()
	if err != nil || l.Settle != 10*time.Second || l.Poll != DefaultLoad.Poll || l.Threads != DefaultLoad.Threads {
		t.Fatalf("load settings %+v, %v", l, err)
	}
}
