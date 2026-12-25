package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/gittest"
)

func TestIgnoredSourcesAlternateIndex(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig})
	f.git("add", ".graft.yaml")
	f.git("commit", "-m", "initial")
	f.write("cmd/jwt-helper/main.go", "package main\n")
	f.write(".gitignore", "jwt-*\n")
	index, err := os.ReadFile(filepath.Join(f.work, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	alt := filepath.Join(f.base, "alternate-index")
	if err := os.WriteFile(alt, index, 0o600); err != nil {
		t.Fatal(err)
	}
	f.env = append(f.env, "GIT_INDEX_FILE="+alt)
	if out, code := f.tryGit("add", ".gitignore"); code != 0 {
		t.Fatalf("add to alternate index: %d: %s", code, out)
	}
	f.git("add", "-f", "cmd/jwt-helper/main.go")
	out, code := f.graft("", "check")
	if code == 0 || !strings.Contains(out, "cmd/jwt-helper/main.go") || !strings.Contains(out, ".gitignore:1: jwt-*") {
		t.Fatalf("alternate index: exit %d: %s", code, out)
	}
}

func TestIgnoredSourcesUntrackedIgnoreCancelsRule(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig})
	f.git("add", ".graft.yaml")
	f.git("commit", "-m", "initial")
	f.write("cmd/jwt-helper/main.go", "package main\n")
	f.write(".gitignore", "jwt-*\n")
	f.write("cmd/.gitignore", "!jwt-*\n")
	f.git("add", ".gitignore")
	out, code := f.graft("", "check")
	if code == 0 || !strings.Contains(out, "cmd/.gitignore") || !strings.Contains(out, ".gitignore staged differs from the work tree") {
		t.Fatalf("untracked ignore: exit %d: %s", code, out)
	}
}

func TestIgnoredSourcesOtherWorktreeIgnores(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, initial, rootRule, nested string
		stageNested                     bool
	}{
		{"ignored file", "", "cmd/.gitignore\njwt-*\n", "!jwt-*\n", false},
		{"tracked file modified", "original\n", "jwt-*\n", "!jwt-*\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig})
			if tc.stageNested {
				f.write("cmd/.gitignore", tc.initial)
			}
			f.git("add", ".")
			f.git("commit", "-m", "initial")
			f.write("cmd/.gitignore", tc.nested)
			f.write("cmd/jwt-helper/main.go", "source\n")
			f.write(".gitignore", tc.rootRule)
			f.git("add", ".gitignore")
			if out, code := f.graft("", "check"); code == 0 || !strings.Contains(out, "cmd/.gitignore: .gitignore staged differs from the work tree") {
				t.Fatalf("exit %d: %s", code, out)
			}
		})
	}
}

func TestIgnoredSourcesSelfIgnoringUntrackedIgnore(t *testing.T) {
	t.Parallel()
	t.Run("local rules remain in HEAD comparison", func(t *testing.T) {
		f := newRepo(t, map[string]string{
			".graft.yaml": ignoredConfig,
			".gitignore":  "old-rule\n",
		})
		f.git("add", ".")
		f.git("commit", "-m", "initial")
		f.write("tool/.gitignore", "node_modules\npackage.json\npackage-lock.json\nbun.lock\n.gitignore\n*.go\n")
		f.write("tool/x.go", "package tool\n")
		f.write(".gitignore", "old-rule\nnew-rule\n")
		f.git("add", ".gitignore")
		if out, code := f.graft("", "commit", "-m", "chore: update ignore rules"); code != 0 {
			t.Fatalf("self-ignoring local file: exit %d: %s", code, out)
		}
	})

	t.Run("negation refuses local file", func(t *testing.T) {
		f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig, ".gitignore": "old-rule\n"})
		f.git("add", ".")
		f.git("commit", "-m", "initial")
		f.write("tool/.gitignore", ".gitignore\n!jwt-*\n")
		f.write(".gitignore", "old-rule\nnew-rule\n")
		f.git("add", ".gitignore")
		if out, code := f.graft("", "check"); code == 0 || !strings.Contains(out, "tool/.gitignore: .gitignore staged differs from the work tree") {
			t.Fatalf("negated self-ignore: exit %d: %s", code, out)
		}
	})

	t.Run("negation after a byte order mark refuses local file", func(t *testing.T) {
		f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig, ".gitignore": "old-rule\n"})
		f.git("add", ".")
		f.git("commit", "-m", "initial")
		f.write("tool/.gitignore", "\xef\xbb\xbf!jwt-*\n.gitignore\n")
		f.write(".gitignore", "old-rule\nnew-rule\n")
		f.git("add", ".gitignore")
		if out, code := f.graft("", "check"); code == 0 || !strings.Contains(out, "tool/.gitignore: .gitignore staged differs from the work tree") {
			t.Fatalf("negated self-ignore after a byte order mark: exit %d: %s", code, out)
		}
	})

	t.Run("another ignore rule does not qualify", func(t *testing.T) {
		f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig, ".gitignore": "old-rule\n"})
		f.git("add", ".")
		f.git("commit", "-m", "initial")
		f.write("tool/.gitignore", "jwt-*\n")
		f.write(".gitignore", "old-rule\ntool/.gitignore\n")
		f.git("add", ".gitignore")
		if out, code := f.graft("", "check"); code == 0 || !strings.Contains(out, "tool/.gitignore: .gitignore staged differs from the work tree") {
			t.Fatalf("ignore from root rule: exit %d: %s", code, out)
		}
	})

	for name, local := range map[string]string{"a pattern": "*.go\n", "its name": "x.go\n"} {
		t.Run("a source the local file hides by "+name+" is found under a new rule", func(t *testing.T) {
			f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig, ".gitignore": "old-rule\n"})
			f.git("add", ".")
			f.git("commit", "-m", "initial")
			f.write("tool/.gitignore", ".gitignore\n"+local)
			f.write("tool/x.go", "package tool\n")
			f.write(".gitignore", "old-rule\ntool/*.go\n")
			f.git("add", ".gitignore")
			if out, code := f.graft("", "check"); code == 0 || !strings.Contains(out, "tool/x.go: ignored source (.gitignore:2: tool/*.go)") {
				t.Fatalf("new rule over a local one: exit %d: %s", code, out)
			}
		})
	}

	t.Run("rules of a file taken out of the index stay local", func(t *testing.T) {
		f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig, "tool/.gitignore": ".gitignore\n*.go\n"})
		f.git("add", "-f", ".")
		f.git("commit", "-m", "initial")
		f.write("tool/x.go", "package tool\n")
		f.git("rm", "--cached", "tool/.gitignore")
		if out, code := f.graft("", "check"); code != 0 {
			t.Fatalf("untracked ignore file: exit %d: %s", code, out)
		}
	})

	t.Run("new root rule still finds outside source", func(t *testing.T) {
		f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig, ".gitignore": "old-rule\n"})
		f.git("add", ".")
		f.git("commit", "-m", "initial")
		f.write("outside-jwt/main.go", "package main\n")
		f.write(".gitignore", "old-rule\noutside-jwt/\n")
		f.git("add", ".gitignore")
		if out, code := f.graft("", "check"); code == 0 || !strings.Contains(out, "outside-jwt/main.go") || !strings.Contains(out, ".gitignore:2: outside-jwt/") {
			t.Fatalf("outside ignored source: exit %d: %s", code, out)
		}
	})
}

func TestIgnoredSourcesSkipsExcludedIgnoreFiles(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": ignoredConfig + "checks: {ignored_sources: {exceptions: [{path: 'generated/**', reason: generated}]}}\n",
	})
	f.git("add", ".graft.yaml")
	f.git("commit", "-m", "initial")
	f.write("node_modules/pkg/.gitignore", "*.go\n")
	f.write("generated/.gitignore", "*.go\n")
	f.write("nested/.gitignore", "*.go\n")
	f.run(filepath.Join(f.work, "nested"), "git", "init", "-q")
	f.write(".gitignore", "*.go\n")
	f.git("add", ".gitignore")
	if out, code := f.graft("", "check"); code != 0 {
		t.Fatalf("excluded directories: exit %d: %s", code, out)
	}
}

func TestIgnoredSourcesDeletedIgnoreTriggersComparison(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig, ".gitignore": "*.log\n"})
	f.git("add", ".")
	f.git("commit", "-m", "initial")
	f.git("rm", ".gitignore")
	f.write("nested/.gitignore", "*.go\n")
	if out, code := f.graft("", "check"); code == 0 || !strings.Contains(out, "nested/.gitignore: .gitignore staged differs from the work tree") {
		t.Fatalf("deleted ignore: exit %d: %s", code, out)
	}
}

func TestIgnoredSourcesMissingTrackedIgnore(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig, "cmd/.gitignore": "*.go\n"})
	f.git("add", ".")
	f.git("commit", "-m", "initial")
	if err := os.Remove(filepath.Join(f.work, "cmd", ".gitignore")); err != nil {
		t.Fatal(err)
	}
	f.write(".gitignore", "jwt-*\n")
	f.git("add", ".gitignore")
	if out, code := f.graft("", "check"); code == 0 || !strings.Contains(out, "cmd/.gitignore: .gitignore staged differs from the work tree") {
		t.Fatalf("missing tracked ignore: exit %d: %s", code, out)
	}
}

func TestIgnoredSourcesStagedIgnoreInExcludedDirectory(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml":          ignoredConfig + "checks: {ignored_sources: {exceptions: [{path: 'generated/**', reason: generated}]}}\n",
		"generated/.gitignore": "old\n",
	})
	f.git("add", ".")
	f.git("commit", "-m", "initial")
	f.write("generated/.gitignore", "new\n")
	f.git("add", "generated/.gitignore")
	f.write("generated/.gitignore", "local\n")
	if out, code := f.graft("", "check"); code != 0 {
		t.Fatalf("excluded staged ignore: exit %d: %s", code, out)
	}
}

const ignoredConfig = "schema: 1\nversion: {mode: none, reason: 'no version'}\ngate: []\n"

func TestIgnoredSourcesNewRules(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, rule, file string
		blocked          bool
	}{
		{"glob directory", "jwt-*", "cmd/jwt-helper/main.go", true},
		{"anchored directory", "/jwt-helper", "cmd/jwt-helper/main.go", false},
		{"exact file", "web/types/generated.ts", "web/types/generated.ts", false},
		{"anchored exact file", "/web/types/generated.ts", "web/types/generated.ts", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig, "README.md": "initial\n"})
			f.git("add", ".")
			f.git("commit", "-m", "initial")
			f.write(".gitignore", tc.rule+"\n")
			f.write(tc.file, "source\n")
			f.git("add", ".gitignore")
			out, code := f.graft("", "commit", "-m", "feat: ignore")
			if tc.blocked {
				if code == 0 || !strings.Contains(out, tc.file) || !strings.Contains(out, ".gitignore:1: "+tc.rule) {
					t.Fatalf("exit %d: %s", code, out)
				}
			} else if code != 0 {
				t.Fatalf("exit %d: %s", code, out)
			}
			if out, code := f.graft("", "check", "--ignored-sources"); (code != 0) != tc.blocked {
				t.Fatalf("audit exit %d: %s", code, out)
			}
		})
	}
}

func TestIgnoredSourcesOldRuleAndAudit(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig, ".gitignore": "jwt-*\n", "README.md": "initial\n"})
	f.git("add", ".")
	f.git("commit", "-m", "initial")
	f.write("cmd/jwt-helper/main.go", "package main\n")
	f.write("README.md", "changed\n")
	f.git("add", "README.md")
	if out, code := f.graft("", "commit", "-m", "docs: change"); code != 0 {
		t.Fatalf("old rule blocked commit: %d: %s", code, out)
	}
	if out, code := f.graft("", "check", "--ignored-sources"); code == 0 || !strings.Contains(out, "cmd/jwt-helper/main.go") || !strings.Contains(out, ".gitignore:1: jwt-*") {
		t.Fatalf("audit exit %d: %s", code, out)
	}
}

func TestIgnoredSourcesStagedDiffers(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig, ".gitignore": "jwt-*\n"})
	f.write("cmd/jwt-helper/main.go", "package main\n")
	f.git("add", ".graft.yaml", ".gitignore")
	f.write(".gitignore", "/jwt-helper\n")
	if out, code := f.graft("", "check"); code == 0 || !strings.Contains(out, ".gitignore staged differs from the work tree") {
		t.Fatalf("exit %d: %s", code, out)
	}
}

func TestIgnoredSourcesChangedNestedRule(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig, "web/.gitignore": "old-*\n"})
	f.git("add", ".")
	f.git("commit", "-m", "initial")
	f.write("web/cmd/old-helper/main.go", "source\n")
	f.write("web/cmd/jwt-helper/main.go", "source\n")
	f.write("web/.gitignore", "old-*\njwt-*\n")
	f.git("add", "web/.gitignore")
	out, code := f.graft("", "check")
	if code == 0 || !strings.Contains(out, "web/cmd/jwt-helper/main.go") || !strings.Contains(out, "web/.gitignore:2: jwt-*") || strings.Contains(out, "web/cmd/old-helper/main.go") {
		t.Fatalf("exit %d: %s", code, out)
	}
}

func TestIgnoredSourcesAuditWithoutConfig(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{".gitignore": "jwt-*\n"})
	f.write("cmd/jwt-helper/main.go", "package main\n")
	if out, code := f.graft("", "check", "--ignored-sources"); code == 0 || !strings.Contains(out, "cmd/jwt-helper/main.go") || strings.Contains(out, "add an exception") {
		t.Fatalf("exit %d: %s", code, out)
	}
}

func TestIgnoredSourcesAuditWhenDisabled(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml": ignoredConfig + "checks: {ignored_sources: {enabled: false}}\n",
		".gitignore":  "jwt-*\n",
	})
	f.write("cmd/jwt-helper/main.go", "source\n")
	f.git("add", ".graft.yaml", ".gitignore")
	if out, code := f.graft("", "check"); code != 0 {
		t.Fatalf("disabled check: %d: %s", code, out)
	}
	if out, code := f.graft("", "check", "--ignored-sources"); code == 0 || !strings.Contains(out, "cmd/jwt-helper/main.go") {
		t.Fatalf("audit: %d: %s", code, out)
	}
}

// diff.interHunkContext joins near hunks with context lines even under
// --unified=0: the new rule's line number counts them, or the finding is
// dropped as an old rule's.
func TestIgnoredSourcesInterHunkContext(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig, ".gitignore": "old-a\nold-b\nold-c\n"})
	f.git("config", "diff.interHunkContext", "10")
	f.git("add", ".")
	f.git("commit", "-m", "initial")
	f.write(".gitignore", "added-a\nold-a\nold-b\nold-c\njwt-*\n")
	f.write("cmd/jwt-helper/main.go", "package main\n")
	f.git("add", ".gitignore")
	out, code := f.graft("", "check")
	if code == 0 || !strings.Contains(out, "cmd/jwt-helper/main.go") || !strings.Contains(out, ".gitignore:5: jwt-*") {
		t.Fatalf("joined hunks: exit %d: %s", code, out)
	}
}

// diff.suppressBlankEmpty prints a blank context line without its space:
// added rules are found by comparing contents, not diff text, so no diff
// setting moves a new rule's line number.
func TestIgnoredSourcesDiffSettings(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig, ".gitignore": "old-a\n\nold-b\n"})
	f.git("config", "diff.interHunkContext", "10")
	f.git("config", "diff.suppressBlankEmpty", "true")
	f.git("add", ".")
	f.git("commit", "-m", "initial")
	f.write(".gitignore", "added-a\nold-a\n\nold-b\njwt-*\n")
	f.write("cmd/jwt-helper/main.go", "package main\n")
	f.git("add", ".gitignore")
	out, code := f.graft("", "check")
	if code == 0 || !strings.Contains(out, ".gitignore:5: jwt-*") {
		t.Fatalf("blank context: exit %d: %s", code, out)
	}
	// A rule only moved is not new: it hid the file before this commit.
	f.git("commit", "-q", "--no-verify", "-m", "rules")
	f.write(".gitignore", "jwt-*\nadded-a\nold-a\n\nold-b\n")
	f.git("add", ".gitignore")
	if out, code := f.graft("", "check"); code != 0 {
		t.Fatalf("moved rule: exit %d: %s", code, out)
	}
}

// The commit's rules count by what git does with them, not by which lines
// are new: a rule repeated after its negation, or a negation moved above
// the rule, starts hiding a source; a rule moved without effect does not.
func TestIgnoredSourcesRepeatedAndReorderedRules(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ before, after string }{
		{"jwt-*\n!jwt-*\n", "jwt-*\n!jwt-*\njwt-*\n"},
		{"jwt-*\n!jwt-*\n", "!jwt-*\njwt-*\n"},
	} {
		f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig, ".gitignore": tc.before})
		f.git("add", ".")
		f.git("commit", "-m", "initial")
		f.write("cmd/jwt-helper/main.go", "package main\n")
		f.write(".gitignore", tc.after)
		f.git("add", ".gitignore")
		if out, code := f.graft("", "check"); code == 0 || !strings.Contains(out, "cmd/jwt-helper/main.go") {
			t.Errorf("%q -> %q: exit %d: %s", tc.before, tc.after, code, out)
		}
	}
	f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig, ".gitignore": "jwt-*\nold\n"})
	f.git("add", ".")
	f.git("commit", "-m", "initial")
	f.write("cmd/jwt-helper/main.go", "package main\n")
	f.write(".gitignore", "old\njwt-*\n")
	f.git("add", ".gitignore")
	if out, code := f.graft("", "check"); code != 0 {
		t.Errorf("rule moved, the file hidden before too: exit %d: %s", code, out)
	}
}

// A source info/exclude hid before the commit is not the commit's finding.
func TestIgnoredSourcesInfoExcludeBefore(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig, ".gitignore": "old\n"})
	f.git("add", ".")
	f.git("commit", "-m", "initial")
	f.write(".git/info/exclude", "jwt-*\n")
	f.write("cmd/jwt-helper/main.go", "package main\n")
	f.write(".gitignore", "old\nnew\n")
	f.git("add", ".gitignore")
	if out, code := f.graft("", "check"); code != 0 {
		t.Fatalf("hidden by info/exclude before: exit %d: %s", code, out)
	}
}

// HEAD's rules are matched under the repository's own settings: its
// core.excludesFile replaces the global one, which the empty repository of
// HEAD's rules would otherwise read.
func TestIgnoredSourcesRepositoryExcludesFile(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig})
	f.git("add", ".graft.yaml")
	f.git("commit", "-m", "initial")
	global := filepath.Join(f.base, "global-excludes")
	if err := os.WriteFile(global, []byte("*.go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(f.base, "global.gitconfig")
	if err := gittest.WriteGlobalConfig(config, "[core]\n\texcludesFile = "+global+"\n"); err != nil {
		t.Fatal(err)
	}
	setFixtureEnv(f, "GIT_CONFIG_GLOBAL="+config)
	f.git("config", "core.excludesFile", os.DevNull)
	f.write("cmd/jwt-helper/main.go", "package main\n")
	f.write(".gitignore", "jwt-*\n")
	f.git("add", ".gitignore")
	if out, code := f.graft("", "check"); code == 0 || !strings.Contains(out, "cmd/jwt-helper/main.go") {
		t.Fatalf("global excludes overridden by the repository: exit %d: %s", code, out)
	}
	// A relative core.excludesFile is the repository's file, hiding the
	// source before the commit.
	f.write("local-excludes", "jwt-*\n")
	f.git("config", "core.excludesFile", "local-excludes")
	if out, code := f.graft("", "check"); code != 0 {
		t.Fatalf("hidden by the repository's excludes before: exit %d: %s", code, out)
	}
}

// git reads no rules through a symlinked .gitignore, so neither do HEAD's
// rules: the link's target is not a rule. The commit makes it a regular file.
func TestIgnoredSourcesSymlinkedIgnoreInHead(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig})
	if err := os.MkdirAll(filepath.Join(f.work, "cmd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("jwt-helper", filepath.Join(f.work, "cmd", ".gitignore")); err != nil {
		t.Fatal(err)
	}
	f.git("add", ".")
	f.git("commit", "-m", "initial")
	f.write("cmd/jwt-helper/main.go", "package main\n")
	if err := os.Remove(filepath.Join(f.work, "cmd", ".gitignore")); err != nil {
		t.Fatal(err)
	}
	f.write("cmd/.gitignore", "# none\n")
	f.write(".gitignore", "jwt-*\n")
	f.git("add", ".gitignore", "cmd/.gitignore")
	if out, code := f.graft("", "check"); code == 0 || !strings.Contains(out, "cmd/jwt-helper/main.go") {
		t.Fatalf("symlinked .gitignore in HEAD: exit %d: %s", code, out)
	}
}

// A core.excludesFile whose name ends in a space is that file, not the one
// without the space.
func TestIgnoredSourcesExcludesFileNameWithSpace(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig, "exclude ": "", "exclude": "*.go\n"})
	f.git("config", "core.excludesFile", "exclude ")
	f.git("add", ".graft.yaml")
	f.git("commit", "-m", "initial")
	f.write("cmd/main.go", "package main\n")
	f.write(".gitignore", "*.go\n")
	f.git("add", ".gitignore")
	if out, code := f.graft("", "check"); code == 0 || !strings.Contains(out, "cmd/main.go") {
		t.Fatalf("excludes file named with a space: exit %d: %s", code, out)
	}
}

// An indexed .gitignore missing with its whole directory differs from the
// index all the same.
func TestIgnoredSourcesMissingIgnoreDirectory(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig, "cmd/.gitignore": "jwt-*\n"})
	f.git("add", ".")
	f.git("commit", "-m", "initial")
	if err := os.RemoveAll(filepath.Join(f.work, "cmd")); err != nil {
		t.Fatal(err)
	}
	f.write(".gitignore", "# change\n")
	f.git("add", ".gitignore")
	if out, code := f.graft("", "check"); code == 0 || !strings.Contains(out, "cmd/.gitignore") {
		t.Fatalf("missing directory of an indexed .gitignore: exit %d: %s", code, out)
	}
}

// A symlinked .gitignore is refused for what it is: git reads no rules through
// it and warns, so the check cannot tell what it hides.
func TestIgnoredSourcesSymlinkedIgnoreRefused(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{".graft.yaml": ignoredConfig, "rules": "# rules\n"})
	if err := os.Symlink("rules", filepath.Join(f.work, ".gitignore")); err != nil {
		t.Fatal(err)
	}
	f.git("add", ".")
	f.git("commit", "-m", "initial")
	f.write("nested/.gitignore", "# changed\n")
	f.git("add", "nested/.gitignore")
	if out, code := f.graft("", "check"); code == 0 || !strings.Contains(out, ".gitignore: symlinked .gitignore: git reads no rules through it") {
		t.Fatalf("symlinked .gitignore: exit %d: %s", code, out)
	}
}
