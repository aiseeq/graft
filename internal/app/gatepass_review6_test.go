package app

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
)

func TestR6FalseHitIgnoredCheckInput(t *testing.T) {
	for _, name := range []string{"pkg/testdata/fixture.golden", ".env", "config.local.yaml", "lib/libfoo.a"} {
		t.Run(name, func(t *testing.T) {
			if name == "pkg/testdata/fixture.golden" {
				checkGateAfterEdit(t, true, `if grep -q BAD pkg/testdata/fixture.golden; then echo BAD; exit 1; fi`,
					func(t *testing.T, root string) {
						r5Exclude(t, root, "/"+name)
						Review1Write(t, filepath.Join(root, name), "ok\n")
					},
					func(t *testing.T, root string) {
						Review1Write(t, filepath.Join(root, name), "BAD\n")
					})
				return
			}
			// Other ignored inputs must be declared by the gate task.
			repo, cfg, runner, cb := newGatePassKeyFixture(t)
			r5Exclude(t, repo.Root, "/"+name)
			key := func(data string) string {
				t.Helper()
				Review1Write(t, filepath.Join(repo.Root, name), data)
				k, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", cb)
				if err != nil {
					t.Fatal(err)
				}
				return k
			}
			if key("ok") != key("BAD") {
				t.Fatal("undeclared ignored input changed the key")
			}
			declareGateFile(cfg, name)
			if key("ok") == key("BAD") {
				t.Fatal("cache.files input missing from gate key")
			}
		})
	}
}

func r6Eligible(t *testing.T, files map[string]string, exclude string, track ...string) error {
	t.Helper()
	repo, cfg, _, _ := newGatePassKeyFixture(t)
	r5Exclude(t, repo.Root, exclude)
	for name, data := range files {
		Review1Write(t, filepath.Join(repo.Root, name), data)
	}
	for _, name := range track {
		runGateTestGit(t, repo.Root, "add", name)
	}
	return gatePassEligible(t.Context(), repo, cfg)
}

func TestR6EmbedOverRefusal(t *testing.T) {
	cases := []struct {
		name    string
		files   map[string]string
		exclude string
		track   string
	}{
		{"literal-pattern-pycache", map[string]string{
			"postpass/embed.go":                            "package postpass\nimport _ \"embed\"\n//go:embed diarize.py\nvar s string\n",
			"postpass/diarize.py":                          "print(1)\n",
			"postpass/__pycache__/diarize.cpython-314.pyc": "x",
		}, "__pycache__/", "postpass"},
		{"root-package-bin", map[string]string{
			"guide.go":       "package main\nimport _ \"embed\"\n//go:embed docs/agents.md\nvar s string\n",
			"docs/agents.md": "guide\n",
			"bin/tool":       "binary",
		}, "/bin/", "."},
		{"docs-package-ignored-tasks", map[string]string{
			"docs/guide.go":   "package docs\nimport _ \"embed\"\n//go:embed agents.md\nvar s string\n",
			"docs/agents.md":  "guide\n",
			"docs/tasks/t.md": "ticket\n",
		}, "/docs/tasks", "docs"},
		{"sibling-dir-pattern", map[string]string{
			"pkg/p.go":           "package pkg\nimport _ \"embed\"\n//go:embed assets/a.txt\nvar s string\n",
			"pkg/assets/a.txt":   "a\n",
			"pkg/out/report.txt": "generated",
		}, "/pkg/out/", "pkg"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := r6Eligible(t, c.files, c.exclude, c.track); err != nil {
				t.Errorf("no embed pattern can match the ignored file, yet: %v", err)
			}
		})
	}
}

func TestR6EmbedMatchedRefused(t *testing.T) {
	cases := []struct {
		name, directive, ignored string
	}{
		{"all-hidden", "//go:embed all:assets", "pkg/assets/.hidden"},
		{"glob", "//go:embed assets/*.txt", "pkg/assets/gen.txt"},
		{"dir-recursive", "//go:embed assets", "pkg/assets/deep/x.bin"},
		{"subpackage-dir", "//go:embed sub/data", "pkg/sub/data/x"},
		{"test-file", "", "pkg/assets/x"},
		{"literal", "//go:embed assets/x", "pkg/assets/x"},
		{"quoted", "//go:embed a \"all:with space/file?\"", "pkg/with space/file2"},
		{"raw", "//go:embed `with space/[ab]`", "pkg/with space/b"},
		{"prefix-only", "//go:embed assets/a*.txt", "pkg/assets/also.bin"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src := "pkg/p.go"
			body := "package pkg\nimport _ \"embed\"\n" + c.directive + "\nvar s string\n"
			if c.name == "test-file" {
				src = "pkg/p_test.go"
				body = "package pkg\nimport _ \"embed\"\n//go:embed assets\nvar s string\n"
			}
			err := r6Eligible(t, map[string]string{src: body, "pkg/sub/s.go": "package sub\n", c.ignored: "gen"},
				"/"+c.ignored, "pkg")
			if !errors.Is(err, errGatePassIneligible) {
				t.Errorf("embedded ignored file kept eligibility: %v", err)
			}
		})
	}
}

func TestR6IgnoredSourcesDependencyDirs(t *testing.T) {
	for _, name := range []string{"web/node_modules/pkg/index.js", ".venv/lib/python3.14/site-packages/x.py", "web/node_modules/nan/nan.h", ".venv/include/python3.14/Python.h"} {
		t.Run(name, func(t *testing.T) {
			if err := r6Eligible(t, map[string]string{name: "x"}, "node_modules/\n.venv/"); err != nil {
				t.Errorf("dependency directory the ignored_sources check skips: %v", err)
			}
		})
	}
}

func declareGateFile(cfg *config.Config, name string) {
	cfg.Gate = []config.Step{{Task: "inspect"}}
	cfg.Tasks = map[string]*config.Task{"inspect": {Cache: &config.TaskCache{Files: []string{name}}}}
}

func TestR6DeclaredLinkToIgnoredFile(t *testing.T) {
	for _, kind := range []string{"tracked", "ignored"} {
		t.Run(kind, func(t *testing.T) {
			repo, cfg, runner, cb := newGatePassKeyFixture(t)
			r5Exclude(t, repo.Root, "/local/")
			target := filepath.Join(repo.Root, "local/fixture.json")
			Review1Write(t, target, "ok!\n")
			if err := os.Symlink("local/fixture.json", filepath.Join(repo.Root, "fixture.json")); err != nil {
				t.Fatal(err)
			}
			if kind == "ignored" {
				r5Exclude(t, repo.Root, "/fixture.json")
			} else {
				runGateTestGit(t, repo.Root, "add", "fixture.json")
			}
			declareGateFile(cfg, "fixture.json")
			key := func(data string) string {
				t.Helper()
				Review1Write(t, target, data)
				stamp := time.Unix(10, 0)
				if err := os.Chtimes(target, stamp, stamp); err != nil {
					t.Fatal(err)
				}
				k, _, err := gatePassKey(t.Context(), repo, cfg, runner, "base", cb)
				if err != nil {
					t.Fatal(err)
				}
				return k
			}
			if key("ok!\n") == key("BAD\n") {
				t.Fatal("same size and timestamp hid a declared edit")
			}
		})
	}
}

func TestR6IgnoredSourceRules(t *testing.T) {
	for _, tc := range []struct{ name, file string }{
		{"exception", "generated/script.js"}, {"disabled", "generated/x.sql"}, {"nested", "generated/repo/code.js"},
		{"python", "generated/__pycache__/script.py"}, {"hidden", "generated/.dir/x.c"}, {"underscore", "generated/_foo/x.s"},
		{"non-Go", "generated/native.h"}, {"fixture", "generated/testdata/input.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, cfg, _, _ := newGatePassKeyFixture(t)
			r5Exclude(t, repo.Root, "/generated/")
			Review1Write(t, filepath.Join(repo.Root, tc.file), "one")
			switch tc.name {
			case "exception":
				glob, err := config.CompileGlob("generated/**")
				if err != nil {
					t.Fatal(err)
				}
				cfg.Checks.IgnoredSources.Exceptions = []config.Exception{{Glob: glob}}
			case "disabled":
				cfg.Checks.IgnoredSources.Enabled = new(false)
			case "nested":
				runGateTestGit(t, filepath.Join(repo.Root, "generated/repo"), "init", "-q")
			case "non-Go":
				if err := os.Remove(filepath.Join(repo.Root, "go.mod")); err != nil {
					t.Fatal(err)
				}
			}
			before, _, err := gatePassInputs(t.Context(), repo, cfg)
			if err != nil {
				t.Fatal(err)
			}
			Review1Write(t, filepath.Join(repo.Root, tc.file), "two")
			after, _, err := gatePassInputs(t.Context(), repo, cfg)
			if err != nil || (before != after) != (tc.name == "fixture") {
				t.Fatalf("changed=%v err=%v", before != after, err)
			}
		})
	}
}

func TestR6EmbedPrefix(t *testing.T) {
	repo, cfg, _, _ := newGatePassKeyFixture(t)
	r5Exclude(t, repo.Root, "/docs/tasks\n/docs/agents.md.bak\n/assets/b.txt")
	Review1Write(t, filepath.Join(repo.Root, "docs/agents.md.bak"), "backup")
	Review1Write(t, filepath.Join(repo.Root, "assets/b.txt"), "sibling")
	if err := os.Symlink(t.TempDir(), filepath.Join(repo.Root, "docs/tasks")); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(repo.Root, "guide.go")
	Review1Write(t, source, "package p\n//go:embed docs/agents.md assets/a*.txt\nvar s string\n")
	if err := gatePassEligible(t.Context(), repo, cfg); err != nil {
		t.Fatal(err)
	}
	Review1Write(t, source, "package p\n//go:embed docs/tasks\nvar s string\n")
	if err := gatePassEligible(t.Context(), repo, cfg); !errors.Is(err, errGatePassIneligible) {
		t.Fatalf("ignored embed link: %v", err)
	}
}
