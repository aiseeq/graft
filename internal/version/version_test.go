package version

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
)

func TestParse(t *testing.T) {
	for _, ok := range []string{"0.0.0", "1.2.3", "10.20.30"} {
		if v, err := Parse(ok); err != nil || v.String() != ok {
			t.Errorf("Parse(%q) = %v, %v", ok, v, err)
		}
	}
	for _, bad := range []string{"", "1.2", "v1.2.3", "1.2.3-rc1", "01.2.3", "1.2.3\n", "1.2.x", "99999999999999999999.0.0"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("Parse(%q) should fail", bad)
		}
	}
}

func TestTargetsOmitEmptyPaths(t *testing.T) {
	for name, cfg := range map[string]config.Version{
		"git-tag": {Mode: config.ModeGitTag},
		"none":    {Mode: config.ModeNone},
		"empty file and sync paths": {
			Mode: config.ModeFile,
			Sync: []config.SyncFile{{Path: "", Format: config.FormatJSON, Key: []string{"version"}}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, target := range Targets(cfg) {
				if target.Path == "" {
					t.Fatal("Targets returned a target with an empty path")
				}
			}
		})
	}
}

func TestBump(t *testing.T) {
	v := Semver{Major: 1, Minor: 2, Patch: 3}
	for level, want := range map[Level]string{Patch: "1.2.4", Minor: "1.3.0", Major: "2.0.0"} {
		if got := v.Bump(level).String(); got != want {
			t.Errorf("%s bump = %s, want %s", level, got, want)
		}
		if got := v.BumpBuild().Bump(level).String(); got != want {
			t.Errorf("%s bump of a build = %s, want %s", level, got, want)
		}
	}
	if got := v.BumpBuild().BumpBuild().String(); got != "1.2.3.2" {
		t.Errorf("two builds = %s", got)
	}
	if !(Semver{Major: 1, Minor: 9, Patch: 9}).Less(Semver{Major: 2}) || (Semver{Major: 1, Minor: 2, Patch: 3}).Less(Semver{Major: 1, Minor: 2, Patch: 3}) || !v.Less(v.BumpBuild()) {
		t.Error("Less ordering")
	}
}

func TestParseFile(t *testing.T) {
	for _, ok := range []string{"1.2.3", "1.2.3.1", "0.0.0.12"} {
		if v, err := ParseFile(ok); err != nil || v.String() != ok {
			t.Errorf("ParseFile(%q) = %v, %v", ok, v, err)
		}
	}
	for _, bad := range []string{"1.2.3.0", "1.2.3.01", "1.2.3.4.5", "1.2", "v1.2.3.1", "1.2.3.99999999999999999999"} {
		if _, err := ParseFile(bad); err == nil {
			t.Errorf("ParseFile(%q) should fail", bad)
		}
	}
	if _, err := Parse("1.2.3.1"); err == nil {
		t.Error("Parse takes no build part")
	}
}

// syncTarget builds the target for one version.sync entry written as YAML.
func syncTarget(t *testing.T, entry string) Target {
	t.Helper()
	cfg, err := config.Parse([]byte("schema: 1\nversion:\n  mode: file\n  sync: [" + entry + "]\n"))
	if err != nil {
		t.Fatal(err)
	}
	return Targets(cfg.Version)[1]
}

func TestReplacePlain(t *testing.T) {
	tg := Targets(config.Version{File: "VERSION"})[0]
	got, err := tg.Replace([]byte("1.2.3\n"), "1.2.4")
	if err != nil || string(got) != "1.2.4\n" {
		t.Errorf("got %q, %v", got, err)
	}
	if _, err := tg.Extract([]byte("  \n")); err == nil {
		t.Error("empty file must fail")
	}
}

func TestCurrentKeepsTrimmingPlainVersionFiles(t *testing.T) {
	for _, content := range []string{"1.2.3 \n", "1.2.3\n\n"} {
		t.Run(strings.ReplaceAll(content, "\n", "_"), func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "VERSION"), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := Current(root, config.Version{Mode: config.ModeFile, File: "VERSION"})
			if err != nil || got.String() != "1.2.3" {
				t.Fatalf("Current(%q) = %v, %v; want 1.2.3", content, got, err)
			}
		})
	}
}

func TestReplaceJSONKeepsFormatting(t *testing.T) {
	in := `{
  "name": "app",
  "version": "1.2.3",
  "nested": {"version": "7.7.7"},
  "list": [{"version": "8.8.8"}],
  "packages": {
    "": {
      "name": "app",
      "version": "1.2.3"
    },
    "node_modules/x": {"version": "9.9.9"}
  }
}
`
	top := syncTarget(t, `{path: package.json, format: json, key: [version]}`)
	got, err := top.Replace([]byte(in), "2.0.0")
	if err != nil {
		t.Fatal(err)
	}
	want := `{
  "name": "app",
  "version": "2.0.0",
  "nested": {"version": "7.7.7"},
  "list": [{"version": "8.8.8"}],
  "packages": {
    "": {
      "name": "app",
      "version": "1.2.3"
    },
    "node_modules/x": {"version": "9.9.9"}
  }
}
`
	if string(got) != want {
		t.Errorf("top-level replace:\n%s", got)
	}

	lock := syncTarget(t, `{path: package-lock.json, format: json, key: [packages, "", version]}`)
	v, err := lock.Extract([]byte(in))
	if err != nil || v != "1.2.3" {
		t.Errorf("nested extract = %q, %v", v, err)
	}
}

// Escaped strings before the target must not shift the replacement: the
// standard decoder's InputOffset drifts after them.
func TestReplaceJSONAfterEscapedStrings(t *testing.T) {
	tg := syncTarget(t, `{path: package.json, format: json, key: [version]}`)
	in := `{"description": "say \"hi\" \u00e9té", "version": "1.2.3", "tail": "x"}`
	got, err := tg.Replace([]byte(in), "1.2.4")
	if err != nil {
		t.Fatal(err)
	}
	want := `{"description": "say \"hi\" \u00e9té", "version": "1.2.4", "tail": "x"}`
	if string(got) != want {
		t.Errorf("got %s", got)
	}
}

func TestJSONErrors(t *testing.T) {
	tg := syncTarget(t, `{path: p.json, format: json, key: [version]}`)
	for name, in := range map[string]string{
		"missing":   `{"name": "x"}`,
		"duplicate": `{"version": "1.0.0", "version": "1.0.1"}`,
		"number":    `{"version": 1}`,
		"escaped":   `{"version": "1.0\u002e0"}`,
		"invalid":   `{"version": "1.0.0"`,
		"trailing":  `{"version": "1.0.0"} {}`,
	} {
		if _, err := tg.Extract([]byte(in)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestReplaceRegex(t *testing.T) {
	tg := syncTarget(t, `{path: config.yaml, format: regex, pattern: 'version:\s*"([^"]*)"'}`)
	in := "app:\n  version: \"1.2.3\"\nother:\n  version:   \"1.2.3\"\n"
	got, err := tg.Replace([]byte(in), "1.3.0")
	if err != nil {
		t.Fatal(err)
	}
	if want := "app:\n  version: \"1.3.0\"\nother:\n  version:   \"1.3.0\"\n"; string(got) != want {
		t.Errorf("got %q", got)
	}
	if _, err := tg.Extract([]byte("app:\n  version: \"1.2.3\"\nx:\n  version: \"1.2.4\"\n")); err == nil {
		t.Error("disagreeing occurrences must fail")
	}
	if _, err := tg.Extract([]byte("nothing here")); err == nil {
		t.Error("no match must fail")
	}
}

func TestWriteAndRestore(t *testing.T) {
	root := t.TempDir()
	write := func(name, content string, mode os.FileMode) {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("VERSION", "1.2.3\n", 0o644)
	write("gen.yaml", "version: \"1.2.3\"\n", 0o444)
	cfg, err := config.Parse([]byte("schema: 1\nversion:\n  mode: file\n  sync: [{path: gen.yaml, format: regex, pattern: 'version: \"([^\"]*)\"'}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	cur, err := Current(root, cfg.Version)
	if err != nil || cur.String() != "1.2.3" {
		t.Fatalf("Current = %v, %v", cur, err)
	}
	backup, err := Write(root, cfg.Version, cur.Bump(Minor))
	if err != nil {
		t.Fatal(err)
	}
	gen, _ := os.ReadFile(filepath.Join(root, "gen.yaml"))
	if string(gen) != "version: \"1.3.0\"\n" {
		t.Errorf("gen.yaml = %q", gen)
	}

	info, _ := os.Stat(filepath.Join(root, "gen.yaml"))
	if info.Mode().Perm() != 0o444 {
		t.Errorf("read-only mode lost: %v", info.Mode())
	}

	if err := backup.Restore(); err != nil {
		t.Fatal(err)
	}
	v, _ := os.ReadFile(filepath.Join(root, "VERSION"))
	gen, _ = os.ReadFile(filepath.Join(root, "gen.yaml"))
	if string(v) != "1.2.3\n" || string(gen) != "version: \"1.2.3\"\n" {
		t.Errorf("restore: %q %q", v, gen)
	}
}

func TestWriteTouchesNothingWhenATargetIsBroken(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "VERSION"), []byte("1.2.3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]byte("schema: 1\nversion:\n  mode: file\n  sync: [{path: missing.json, format: json, key: [version]}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Write(root, cfg.Version, Semver{Major: 1, Minor: 2, Patch: 4}); err == nil {
		t.Fatal("missing sync file must fail")
	}
	if v, _ := os.ReadFile(filepath.Join(root, "VERSION")); string(v) != "1.2.3\n" {
		t.Errorf("VERSION changed to %q", v)
	}
}

func TestWriteSeveralTargetsInOneFile(t *testing.T) {
	root := t.TempDir()
	lock := "{\n  \"name\": \"web\",\n  \"version\": \"1.2.3\",\n  \"packages\": {\n    \"\": {\n      \"name\": \"web\",\n      \"version\": \"1.2.3\"\n    }\n  }\n}\n"
	for name, content := range map[string]string{"VERSION": "1.2.3\n", "package-lock.json": lock} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Parse([]byte(`schema: 1
version:
  mode: file
  sync:
    - {path: package-lock.json, format: json, key: [version]}
    - {path: package-lock.json, format: json, key: [packages, "", version]}
`))
	if err != nil {
		t.Fatal(err)
	}
	backup, err := Write(root, cfg.Version, Semver{Major: 1, Minor: 2, Patch: 4})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(root, "package-lock.json"))
	if want := strings.ReplaceAll(lock, "1.2.3", "1.2.4"); string(got) != want {
		t.Errorf("package-lock.json:\n%s\nwant:\n%s", got, want)
	}
	if err := backup.Restore(); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "package-lock.json")); string(got) != lock {
		t.Errorf("restore:\n%s", got)
	}
}

// TestWriteRefusesADisagreeingSyncFile: a sync file with another version
// than the version file fails the bump, naming both, and nothing is written.
func TestWriteRefusesADisagreeingSyncFile(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{"VERSION": "3.0.0\n", "app.go": "const Version = \"3.0.7\"\n"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Parse([]byte("schema: 1\nversion:\n  mode: file\n  sync: [{path: app.go, format: regex, pattern: 'Version = \"([^\"]*)\"'}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = Write(root, cfg.Version, Semver{Major: 3, Minor: 0, Patch: 1})
	if err == nil || !strings.Contains(err.Error(), "app.go has version 3.0.7, VERSION has 3.0.0") {
		t.Fatalf("got %v", err)
	}
	for name, want := range map[string]string{"VERSION": "3.0.0\n", "app.go": "const Version = \"3.0.7\"\n"} {
		if got, _ := os.ReadFile(filepath.Join(root, name)); string(got) != want {
			t.Errorf("%s changed to %q", name, got)
		}
	}
}
