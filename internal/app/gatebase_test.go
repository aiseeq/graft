package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

func gateBaseRepo(t *testing.T) (*gitx.Repo, string) {
	t.Helper()
	root := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = root
		drop, err := gitx.LocalEnvVars()
		if err != nil {
			t.Fatal(err)
		}
		c.Env = gitx.Without(os.Environ(), drop)
		b, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	run("init", "-b", "main")
	run("config", "user.name", "Synthetic")
	run("config", "user.email", filepath.Base(root)+"@example.invalid")
	if err := os.WriteFile(filepath.Join(root, ".graft.yaml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "source.txt"), []byte("A\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "A")
	base := run("rev-parse", "HEAD")
	r, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	return r, base
}

func gatePassForHead(t *testing.T, repo *gitx.Repo, head, base string) {
	t.Helper()
	tree := gittest.Run(t, repo.Root, "rev-parse", head+"^{tree}")
	if err := os.MkdirAll(filepath.Join(gateBaseTestPassDir(t)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := storeGatePass(gateBaseTestPassDir(t), "test-"+head, gatePassEntry{
		Schema: 1, Kind: "full-gate", Head: head, Tree: tree, Base: base,
		Parts: map[string]string{"config": "an earlier one"}, Time: time.Now().Add(-48 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
}

func gateBaseTestPassDir(t *testing.T) string {
	t.Helper()
	dir, err := passDir()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func isolateGateBasePasses(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
}

func gateBaseCommit(t *testing.T, repo *gitx.Repo, message string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo.Root, "source.txt"), []byte(message+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("add", "source.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("commit", "-m", message); err != nil {
		t.Fatal(err)
	}
	head, err := repo.Git("rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(head)
}

func TestGateBaseUsesLastPassedTrunkCommit(t *testing.T) {
	isolateGateBasePasses(t)
	repo, first := gateBaseRepo(t)
	empty, err := repo.Git("hash-object", "-t", "tree", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	gatePassForHead(t, repo, first, strings.TrimSpace(empty))
	gateBaseCommit(t, repo, "B")
	last := gateBaseCommit(t, repo, "C")
	cfg := &config.Config{}
	if base, note := gateBaseOf(repo, cfg, last); base != first || !strings.Contains(note, "no version tag") || !strings.Contains(note, "last commit with a passed gate") {
		t.Fatalf("base = %q, note = %q; want %q and passed-gate note", base, note, first)
	}
}

func TestGateBasePassChainAndDeletedRoot(t *testing.T) {
	isolateGateBasePasses(t)
	repo, first := gateBaseRepo(t)
	empty, err := repo.Git("hash-object", "-t", "tree", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	gatePassForHead(t, repo, first, strings.TrimSpace(empty))
	second := gateBaseCommit(t, repo, "B")
	gatePassForHead(t, repo, second, first)
	third := gateBaseCommit(t, repo, "C")
	cfg := &config.Config{}
	if base, _ := gateBaseOf(repo, cfg, third); base != second {
		t.Fatalf("base = %q; want chained pass %q", base, second)
	}
	if err := os.Remove(filepath.Join(gateBaseTestPassDir(t), "test-"+first+".json")); err != nil {
		t.Fatal(err)
	}
	if base, note := gateBaseOf(repo, cfg, third); base == "" || !strings.Contains(note, "no base in history") {
		t.Fatalf("base after removing chain root = %q, note = %q; want empty tree fallback", base, note)
	}
}

func TestGateBaseRejectsIneligiblePassedRecords(t *testing.T) {
	tests := []struct {
		name string
		edit func(*gatePassEntry)
	}{
		{name: "wrong schema", edit: func(p *gatePassEntry) { p.Schema++ }},
		{name: "wrong kind", edit: func(p *gatePassEntry) { p.Kind = "partial-gate" }},
		{name: "base outside head history", edit: func(p *gatePassEntry) { p.Base = strings.Repeat("f", len(p.Head)) }},
		{name: "foreign tree", edit: func(p *gatePassEntry) { p.Tree = strings.Repeat("f", len(p.Tree)) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateGateBasePasses(t)
			repo, first := gateBaseRepo(t)
			empty, err := repo.Git("hash-object", "-t", "tree", "--stdin")
			if err != nil {
				t.Fatal(err)
			}
			entry := gatePassEntry{Schema: 1, Kind: "full-gate", Head: first, Tree: gittest.Run(t, repo.Root, "rev-parse", first+"^{tree}"), Base: strings.TrimSpace(empty), Parts: map[string]string{"config": "an earlier one"}, Time: time.Now()}
			tt.edit(&entry)
			if err := storeGatePass(gateBaseTestPassDir(t), "test-"+first, entry); err != nil {
				t.Fatal(err)
			}
			later := gateBaseCommit(t, repo, "B")
			if base, note := gateBaseOf(repo, &config.Config{}, later); base == first || !strings.Contains(note, "no base in history") {
				t.Fatalf("ineligible record selected: base=%q note=%q", base, note)
			}
		})
	}
}

// A record that cannot be read or is broken is named once and stops nothing.
// One gone since the listing and one of another graft's schema are not named.
func TestGateBaseNamesUnreadablePasses(t *testing.T) {
	isolateGateBasePasses(t)
	repo, first := gateBaseRepo(t)
	empty, err := repo.Git("hash-object", "-t", "tree", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	gatePassForHead(t, repo, first, strings.TrimSpace(empty))
	last := gateBaseCommit(t, repo, "B")
	dir := gateBaseTestPassDir(t)
	for name, data := range map[string]string{
		"broken.json":    `{"schema": 1, "kind"`,
		"headless.json":  `{"schema": 1, "kind": "full-gate"}`,
		"unmarked.json":  `{}`,
		"later.json":     `{"schema": 2, "kind": "full-gate"}`,
		"directory.json": "",
		"gone.json":      "",
	} {
		file := filepath.Join(dir, name)
		switch name {
		case "directory.json":
			err = os.Mkdir(file, 0o755)
		case "gone.json":
			err = os.Symlink(filepath.Join(dir, "nowhere"), file)
		default:
			err = os.WriteFile(file, []byte(data), 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	check := func(when, note string) {
		t.Helper()
		for name, want := range map[string]int{"broken": 1, "headless": 1, "unmarked": 1, "directory": 1, "later": 0, "gone": 0} {
			if got := strings.Count(note, "\ngraft: gate: the record of a passed gate "+filepath.Join(dir, name+".json")+" is not used: "); got != want {
				t.Errorf("%s: %s.json is named %d times, want %d:\n%s", when, name, got, want, note)
			}
		}
	}
	base, note := gateBaseOf(repo, &config.Config{}, last)
	if base != first {
		t.Errorf("base = %q, want %q", base, first)
	}
	check("beside a base", note)
	if err := os.Remove(filepath.Join(dir, "test-"+first+".json")); err != nil {
		t.Fatal(err)
	}
	if _, note = gateBaseOf(repo, &config.Config{}, last); !strings.Contains(note, "no base in history") {
		t.Errorf("note = %q, want no base", note)
	}
	check("without a base", note)
}

func TestGateBaseSaysWhyPassesAreNotRead(t *testing.T) {
	repo, _ := gateBaseRepo(t)
	head := gateBaseCommit(t, repo, "B")
	t.Setenv("XDG_CACHE_HOME", "relative")
	if _, note := gateBaseOf(repo, &config.Config{}, head); !strings.Contains(note, "no base in history") || !strings.Contains(note, "XDG_CACHE_HOME") {
		t.Fatalf("note = %q, want the reason the passes were not read", note)
	}
}

func TestGateBaseRejectsBaseOutsidePassedHeadHistory(t *testing.T) {
	isolateGateBasePasses(t)
	repo, first := gateBaseRepo(t)
	empty := gittest.Run(t, repo.Root, "hash-object", "-t", "tree", "--stdin")
	if _, err := repo.Git("checkout", "-b", "side", first); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo.Root, "side.txt"), []byte("covered side\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("add", "side.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("commit", "-m", "covered side"); err != nil {
		t.Fatal(err)
	}
	side := gittest.Run(t, repo.Root, "rev-parse", "HEAD")
	gatePassForHead(t, repo, side, empty)
	if _, err := repo.Git("checkout", "main"); err != nil {
		t.Fatal(err)
	}
	gateBaseCommit(t, repo, "uncovered main")
	if err := os.WriteFile(filepath.Join(repo.Root, "main-pass.txt"), []byte("unrelated pass head\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("add", "main-pass.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("commit", "-m", "unrelated pass head"); err != nil {
		t.Fatal(err)
	}
	unrelated := gittest.Run(t, repo.Root, "rev-parse", "HEAD")
	gatePassForHead(t, repo, unrelated, side)
	if _, err := repo.Git("merge", "--no-ff", "side", "-m", "merge covered side"); err != nil {
		t.Fatal(err)
	}
	head := gittest.Run(t, repo.Root, "rev-parse", "HEAD")
	if base, _ := gateBaseOf(repo, &config.Config{}, head); base != side {
		t.Fatalf("base = %q; want %q; record for unrelated head must not chain to a covered sibling", base, side)
	}
}

func TestGateBaseOnlyHeadCoveredKeepsEmptyBase(t *testing.T) {
	isolateGateBasePasses(t)
	repo, first := gateBaseRepo(t)
	empty := gittest.Run(t, repo.Root, "hash-object", "-t", "tree", "--stdin")
	gatePassForHead(t, repo, first, empty)
	for i := range 2 {
		if base, _ := gateBase(repo, &config.Config{}, ""); base != empty {
			t.Fatalf("base on gate attempt %d = %q; want stable empty tree %q", i+1, base, empty)
		}
	}
}

func TestGateBaseExcludesHeadByResolvedHash(t *testing.T) {
	isolateGateBasePasses(t)
	repo, first := gateBaseRepo(t)
	empty := gittest.Run(t, repo.Root, "hash-object", "-t", "tree", "--stdin")
	gatePassForHead(t, repo, first, empty)
	second := gateBaseCommit(t, repo, "B")
	gatePassForHead(t, repo, second, first)
	for name, base := range map[string]string{
		"HEAD":          func() string { v, _ := gateBase(repo, &config.Config{}, ""); return v }(),
		"resolved HEAD": func() string { v, _ := gateBaseOf(repo, &config.Config{}, second); return v }(),
	} {
		if base != first {
			t.Errorf("%s base = %q; want previous covered commit %q", name, base, first)
		}
	}
}

func TestGateBaseIgnoresPassedBranchCommitWhenTrunkParentWasUncovered(t *testing.T) {
	isolateGateBasePasses(t)
	repo, _ := gateBaseRepo(t)
	second := gateBaseCommit(t, repo, "uncovered trunk")
	if _, err := repo.Git("checkout", "-b", "feature", second); err != nil {
		t.Fatal(err)
	}
	feature := gateBaseCommit(t, repo, "passed feature")
	gatePassForHead(t, repo, feature, second)
	if _, err := repo.Git("checkout", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("merge", "--no-ff", "feature", "-m", "merge feature"); err != nil {
		t.Fatal(err)
	}
	merged, err := repo.Git("rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	base, note := gateBaseOf(repo, &config.Config{}, strings.TrimSpace(merged))
	empty := gittest.Run(t, repo.Root, "hash-object", "-t", "tree", "--stdin")
	if base != empty || !strings.Contains(note, "no base in history") {
		t.Fatalf("base = %q, note = %q; feature pass must not cover trunk merge after %q", base, note, second)
	}
}

func TestGateBaseAmendedPassFallsBackToPreviousCoveredCommit(t *testing.T) {
	isolateGateBasePasses(t)
	repo, first := gateBaseRepo(t)
	empty, err := repo.Git("hash-object", "-t", "tree", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	gatePassForHead(t, repo, first, strings.TrimSpace(empty))
	checked := gateBaseCommit(t, repo, "checked")
	gatePassForHead(t, repo, checked, first)
	if err := os.WriteFile(filepath.Join(repo.Root, "source.txt"), []byte("amended\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("add", "source.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("commit", "--amend", "--no-edit"); err != nil {
		t.Fatal(err)
	}
	amended := gittest.Run(t, repo.Root, "rev-parse", "HEAD")
	if base, _ := gateBaseOf(repo, &config.Config{}, amended); base != first {
		t.Fatalf("base after amend = %q; want previous covered %q", base, first)
	}
}

func TestGateBaseVersionTagAndExplicitTree(t *testing.T) {
	repo, commit := gateBaseRepo(t)
	cfg := &config.Config{}
	cfg.Version.TagPrefix = "v"
	if _, err := repo.Git("tag", "v1.0.0"); err != nil {
		t.Fatal(err)
	}
	// The only tag is the base even on HEAD.
	if base, note := gateBase(repo, cfg, ""); note != "" || base != commit {
		t.Fatalf("base with the only tag on HEAD = %q, note = %q; want %q", base, note, commit)
	}
	if err := os.WriteFile(filepath.Join(repo.Root, "bad.txt"), []byte("B\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("add", "bad.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("commit", "-m", "B"); err != nil {
		t.Fatal(err)
	}
	base, note := gateBase(repo, cfg, "")
	if note != "" || base != commit {
		t.Fatalf("base = %q, note = %q; want %q", base, note, commit)
	}
	// A tag of HEAD itself is no base.
	if _, err := repo.Git("tag", "v1.1.0"); err != nil {
		t.Fatal(err)
	}
	if base, note := gateBase(repo, cfg, ""); note != "" || base != commit {
		t.Fatalf("base with HEAD tagged = %q, note = %q; want %q", base, note, commit)
	}
	// Nor is a tag of the commit being gated once HEAD has left it.
	tagged := gittest.Run(t, repo.Root, "rev-parse", "HEAD")
	gittest.Run(t, repo.Root, "commit", "--allow-empty", "-m", "C")
	if base, note := gateBaseOf(repo, cfg, tagged); note != "" || base != commit {
		t.Fatalf("base of the tagged commit = %q, note = %q; want %q", base, note, commit)
	}
	tree, err := repo.Git("rev-parse", "HEAD^{tree}")
	if err != nil {
		t.Fatal(err)
	}
	got, note := gateBase(repo, cfg, strings.TrimSpace(tree))
	if note != "" || got != strings.TrimSpace(tree) {
		t.Fatalf("explicit tree base = %q, note = %q", got, note)
	}
}

func TestGateBaseFeatureUsesMergeBase(t *testing.T) {
	repo, base := gateBaseRepo(t)
	if _, err := repo.Git("checkout", "-b", "feature"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"one.txt", "bad.txt"} {
		if err := os.WriteFile(filepath.Join(repo.Root, name), []byte("change\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.Git("add", name); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.Git("commit", "-m", name); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{}
	got, note := gateBase(repo, cfg, "")
	if note != "" || got != base {
		t.Fatalf("base = %q, note = %q; want %q", got, note, base)
	}
}

func TestGateBaseWithoutHistoryUsesEmptyTree(t *testing.T) {
	repo, _ := gateBaseRepo(t)
	if _, err := repo.Git("checkout", "--orphan", "fresh"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("rm", "-rf", "."); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo.Root, "bad.txt"), []byte("bad\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("add", "bad.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Git("commit", "-m", "first"); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	got, note := gateBase(repo, cfg, "")
	if got == "" || !strings.Contains(note, "no base in history") || !strings.Contains(note, "every file counts as changed") {
		t.Fatalf("base = %q, note = %q", got, note)
	}
}
