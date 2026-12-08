package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/deploystate"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/lock"
)

func TestShippedMainPackagesKeepsGoListErrorSingular(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	goShim := filepath.Join(bin, "go")
	if err := os.WriteFile(goShim, []byte("#!/bin/sh\necho simulated failure >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	_, err := shippedMainPackages(context.Background(), root, root, &config.ApprovedRelease{})
	if err == nil || err.Error() != "go list: simulated failure" {
		t.Fatalf("error = %v, want one go list prefix", err)
	}
}

// TestBeginMachineDeploymentChainsTheIdentity: for one release an older
// graft may run inside a deploy; a deploy started inside another names both
// in the environment its steps inherit, so an older install under the inner
// one skips the outer one's marker too; restore puts the outer chain back,
// or clears it when there was none.
func TestBeginMachineDeploymentChainsTheIdentity(t *testing.T) {
	for _, outer := range []string{deploystate.Identity("/src/projectA", "test"), ""} {
		t.Run("outer "+outer, func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			t.Setenv(deploystate.Env, outer)
			lk, err := lock.Acquire(context.Background(), filepath.Join(t.TempDir(), "deploy.lock"), time.Second, "test", os.Stderr)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = lk.Release() }()
			restore, err := beginMachineDeployment("/src/projectB", "test", lk)
			if err != nil {
				t.Fatal(err)
			}
			want := deploystate.ChildIdentity(outer, "/src/projectB", "test")
			if got := os.Getenv(deploystate.Env); got != want {
				t.Errorf("%s = %q, want %q", deploystate.Env, got, want)
			}
			if err := restore(); err != nil {
				t.Fatal(err)
			}
			got, set := os.LookupEnv(deploystate.Env)
			if got != outer || (outer == "" && set) {
				t.Errorf("after restore %s = %q (set %t), want %q", deploystate.Env, got, set, outer)
			}
		})
	}
}

// moduleBumpRepo is a repository of example.com/projectA whose modules a and
// b come from local directories by replace: a v1.1.0 requires b v1.1.0.
func moduleBumpRepo(t *testing.T, mainFile, mainSrc, goVersion, require string) (string, func(string, string)) {
	t.Helper()
	root := t.TempDir()
	write := func(path, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	freezePolishGit(t, root, "init", "-q")
	freezePolishGit(t, root, "config", "user.name", "Test")
	freezePolishGit(t, root, "config", "user.email", "test@example.invalid")
	for dir, mod := range map[string]string{
		"mods/a1": "module example.com/a\n\ngo 1.21\n",
		"mods/a2": "module example.com/a\n\ngo 1.21\n\nrequire example.com/b v1.1.0\n",
		"mods/b1": "module example.com/b\n\ngo 1.21\n",
		"mods/b2": "module example.com/b\n\ngo 1.21\n",
	} {
		write(dir+"/go.mod", mod)
		write(dir+"/x.go", "package "+mod[len("module example.com/"):len("module example.com/")+1]+"\n\nconst Dir = "+strconv.Quote(dir)+"\n")
	}
	write("go.mod", moduleBumpGoMod(goVersion, require, ""))
	write("VERSION", "1.0.0\n")
	write(".gitattributes", "*.go filter=probe\n")
	write(mainFile, mainSrc)
	write("cmd/app/main_test.go", "package main\n\nimport (\n\t\"testing\"\n\n\t\"example.com/a\"\n)\n\nfunc TestA(t *testing.T) { _ = a.Dir }\n")
	freezePolishGit(t, root, "add", ".")
	freezePolishGit(t, root, "commit", "-q", "-m", "base")
	return root, write
}

func moduleBumpGoMod(goVersion, require, extra string) string {
	return "module example.com/projectA\n\ngo " + goVersion + "\n\nrequire (\n" + require + ")\n\nreplace (\n" +
		"\texample.com/a v1.0.0 => ./mods/a1\n\texample.com/a v1.1.0 => ./mods/a2\n" +
		"\texample.com/b v1.0.0 => ./mods/b1\n\texample.com/b v1.1.0 => ./mods/b2\n)\n" + extra
}

func TestShipsNothingModuleBumpAgainstShippedGraph(t *testing.T) {
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOFLAGS", "-mod=mod")
	const (
		aOld   = "\texample.com/a v1.0.0\n"
		aNew   = "\texample.com/a v1.1.0\n"
		bOld   = "\texample.com/b v1.0.0\n"
		noMain = "package main\n\nfunc main() {}\n"
	)
	imports := func(pkg string) string {
		return "package main\n\nimport _ " + strconv.Quote(pkg) + "\n\nfunc main() {}\n"
	}
	for _, tc := range []struct {
		name, mainFile, mainSrc string
		before, after           string // requirements
		goAfter, extraAfter     string
		noIgnore, wantErr       bool
		want                    bool
		reason                  string
	}{
		{name: "a module only tests import", mainSrc: noMain, before: aOld, after: aNew, want: true, reason: "stay as they were (example.com/a)"},
		{name: "no ignore_paths", mainSrc: noMain, before: aOld, after: aNew, noIgnore: true, want: true, reason: "stay as they were"},
		{name: "a module the shipped main imports", mainSrc: imports("example.com/a"), before: aOld, after: aNew, reason: "changes modules of a shipped binary: example.com/a"},
		{name: "a module the shipped main gets through another", mainSrc: imports("example.com/b"), before: aOld + bOld, after: aNew + bOld, reason: "changes modules of a shipped binary: example.com/b"},
		{name: "a main under ignore_paths", mainFile: "docs/tool/main.go", mainSrc: imports("example.com/a"), before: aOld, after: aNew, want: true, reason: "stay as they were"},
		{name: "go list failure", mainSrc: imports("example.com/missing/pkg"), before: aOld, after: aNew, wantErr: true, reason: "go list failed"},
		{name: "go directive", mainSrc: noMain, before: aOld, after: aOld, goAfter: "1.22", reason: "changes directives other than require"},
		{name: "replace directive", mainSrc: noMain, before: aOld, after: aOld, extraAfter: "replace example.com/c => ./mods/b1\n", reason: "changes directives other than require"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mainFile := tc.mainFile
			if mainFile == "" {
				mainFile = "cmd/app/main.go"
			}
			if mainFile != "cmd/app/main.go" {
				tc.mainSrc, mainFile = noMain, "cmd/app/main.go"
			}
			root, write := moduleBumpRepo(t, mainFile, tc.mainSrc, "1.21", tc.before)
			if tc.mainFile != "" {
				write(tc.mainFile, imports("example.com/a"))
				freezePolishGit(t, root, "add", ".")
				freezePolishGit(t, root, "commit", "-q", "-m", "ignored tool")
			}
			goAfter := tc.goAfter
			if goAfter == "" {
				goAfter = "1.21"
			}
			write("go.mod", moduleBumpGoMod(goAfter, tc.after, tc.extraAfter))
			write("VERSION", "1.0.1\n")
			conf := &config.ApprovedRelease{}
			if !tc.noIgnore {
				write("docs/ignored.md", "service change\n")
				conf.Ignore = []*regexp.Regexp{regexp.MustCompile(`^docs/`)}
			}
			freezePolishGit(t, root, "add", ".")
			freezePolishGit(t, root, "commit", "-q", "-m", "module bump")
			hooks, hooked := t.TempDir(), filepath.Join(t.TempDir(), "hooked")
			if err := os.WriteFile(filepath.Join(hooks, "post-checkout"), []byte("#!/bin/sh\ntouch "+strconv.Quote(hooked)+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			freezePolishGit(t, root, "config", "core.hooksPath", hooks)
			filtered := filepath.Join(t.TempDir(), "filtered")
			freezePolishGit(t, root, "config", "filter.probe.smudge", "touch "+strconv.Quote(filtered)+"; cat")
			repo, err := gitx.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{Version: config.Version{Mode: config.ModeFile, File: "VERSION"}}
			ok, why, err := shipsNothing(context.Background(), repo, cfg, conf, freezePolishGit(t, root, "rev-parse", "HEAD"))
			if tc.wantErr {
				if err == nil || ok || !strings.Contains(err.Error(), tc.reason) {
					t.Errorf("shipsNothing = (%t, %q, %v), want an error containing %q", ok, why, err, tc.reason)
				}
			} else if err != nil || ok != tc.want || !strings.Contains(why, tc.reason) {
				t.Errorf("shipsNothing = (%t, %q, %v), want (%t, reason containing %q)", ok, why, err, tc.want, tc.reason)
			}
			if _, err := os.Stat(hooked); err == nil {
				t.Error("the check ran the repository's post-checkout hook")
			}
			if _, err := os.Stat(filtered); err == nil {
				t.Error("the check ran the repository's smudge filter")
			}
			if list := freezePolishGit(t, root, "worktree", "list", "--porcelain"); strings.Count(list, "worktree ") != 1 {
				t.Errorf("worktrees left after the check:\n%s", list)
			}
			if status := freezePolishGit(t, root, "status", "--porcelain"); status != "" {
				t.Errorf("the check changed the repository's tree:\n%s", status)
			}
		})
	}
}

func TestShipsNothingVersionFilesOnly(t *testing.T) {
	root, write := moduleBumpRepo(t, "cmd/app/main.go", "package main\n\nfunc main() {}\n", "1.21", "")
	cfg := &config.Config{Version: config.Version{
		Mode: config.ModeFile, File: "VERSION",
		Sync: []config.SyncFile{
			{Path: "frontend/package.json", Format: config.FormatJSON, Key: []string{"version"}},
			{Path: "frontend/package-lock.json", Format: config.FormatJSON, Key: []string{"version"}},
		},
	}}
	write("frontend/package.json", "{\"version\":\"1.0.0\",\"dependencies\":{}}\n")
	write("frontend/package-lock.json", "{\"version\":\"1.0.0\"}\n")
	freezePolishGit(t, root, "add", ".")
	freezePolishGit(t, root, "commit", "-q", "-m", "sync files base")
	commit := func(message string) string {
		t.Helper()
		freezePolishGit(t, root, "add", ".")
		freezePolishGit(t, root, "commit", "-q", "--allow-empty", "-m", message)
		return freezePolishGit(t, root, "rev-parse", "HEAD")
	}
	write("VERSION", "1.0.1\n")
	write("frontend/package.json", "{\"version\":\"1.0.1\",\"dependencies\":{}}\n")
	write("frontend/package-lock.json", "{\"version\":\"1.0.1\"}\n")
	versionCommit := commit("chore: bump version after merge")
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	conf := &config.ApprovedRelease{Statuses: []string{"Ready for release"}, Ignore: []*regexp.Regexp{regexp.MustCompile(`^docs/`)}}
	ignored, why, err := shipsNothing(context.Background(), repo, cfg, conf, versionCommit)
	if err != nil || !ignored || why != "changes only the version files, passes" {
		t.Errorf("version-only shipsNothing = (%t, %q, %v), want pass with version-files reason", ignored, why, err)
	}
	dotPathCfg := &config.Config{Version: cfg.Version}
	dotPathCfg.Version.File = "./VERSION"
	if ignored, _, err := shipsNothing(context.Background(), repo, dotPathCfg, conf, versionCommit); err != nil || !ignored {
		t.Errorf("version.file ./VERSION shipsNothing = (%t, %v), want pass", ignored, err)
	}
	freeze := &activeFreeze{config: &config.DeployTarget{ApprovedRelease: conf}, name: "Product 1.0.1"}
	if err := checkFreezeCommit(t.Context(), nil, &deployRun{repo: repo, cfg: cfg}, freeze, nil, regexp.MustCompile(`PROJ-[0-9]+`), deliveredCommit{sha: versionCommit}, ""); err != nil {
		t.Errorf("freeze refused version-only commit: %v", err)
	}

	write("VERSION", "1.0.2\n")
	write("frontend/package.json", "{\"version\":\"1.0.2\",\"dependencies\":{\"demo\":\"1.0.0\"}}\n")
	write("frontend/package-lock.json", "{\"version\":\"1.0.2\"}\n")
	write("src/change.go", "package change\n")
	mixedCommit := commit("chore: bump version and change code")
	ignored, _, err = shipsNothing(context.Background(), repo, cfg, conf, mixedCommit)
	if err != nil || ignored {
		t.Errorf("mixed version and code shipsNothing = (%t, %v), want false", ignored, err)
	}
	run := &gateRun{repo: repo, cfg: cfg, conf: conf, keyRe: regexp.MustCompile(`PROJ-[0-9]+`)}
	failure, err := run.check(t.Context(), deliveredCommit{sha: mixedCommit, subject: "chore: bump version and change code"}, "mixed version commit", &gateOutcome{}, "")
	if err != nil || failure == nil || failure.why != "names no item" {
		t.Errorf("mixed version commit gate = (%+v, %v), want names no item", failure, err)
	}

	write("VERSION", "1.0.3\n")
	write("frontend/package.json", "{\"version\":\"1.0.3\",\"dependencies\":{}}\n")
	write("frontend/package-lock.json", "{\"version\":\"1.0.3\"}\n")
	write(" VERSION", "unexpected file\n")
	spaceCommit := commit("chore: add a file with leading space")
	ignored, _, err = shipsNothing(context.Background(), repo, cfg, conf, spaceCommit)
	if err != nil || ignored {
		t.Errorf("commit changing VERSION and ' VERSION' shipsNothing = (%t, %v), want false", ignored, err)
	}

	emptyCommit := commit("empty commit")
	ignored, why, err = shipsNothing(context.Background(), repo, cfg, conf, emptyCommit)
	if err != nil || ignored || why != "" {
		t.Errorf("empty shipsNothing = (%t, %q, %v), want false with no reason", ignored, why, err)
	}
}

func TestShipsNothingVersionOnlyBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name      string
		noStage   bool
		wantError bool
		edit      func(*testing.T, string)
	}{
		{name: "second line", wantError: true, edit: func(t *testing.T, root string) {
			writeVersionBoundaryFile(t, root, "VERSION", "1.0.1\nextra data\n")
		}},
		{name: "extra blank line after bump", wantError: true, edit: func(t *testing.T, root string) {
			writeVersionBoundaryFile(t, root, "VERSION", "1.0.2\n\n")
		}},
		{name: "downgrade", edit: func(t *testing.T, root string) {
			writeVersionBoundaryFile(t, root, "VERSION", "0.9.9\n")
		}},
		{name: "equal version", edit: func(t *testing.T, root string) {
			if err := os.Chmod(filepath.Join(root, "VERSION"), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "invalid version", wantError: true, edit: func(t *testing.T, root string) {
			writeVersionBoundaryFile(t, root, "VERSION", "release-candidate\n")
		}},
		{name: "executable mode", edit: func(t *testing.T, root string) {
			writeVersionBoundaryFile(t, root, "VERSION", "1.0.2\n")
			if err := os.Chmod(filepath.Join(root, "VERSION"), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "symlink with version text", edit: func(t *testing.T, root string) {
			if err := os.Remove(filepath.Join(root, "VERSION")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("1.0.2\n", filepath.Join(root, "VERSION")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "gitlink", noStage: true, edit: func(t *testing.T, root string) {
			sub := t.TempDir()
			freezePolishGit(t, sub, "init", "-q")
			freezePolishGit(t, sub, "config", "user.name", "Test")
			freezePolishGit(t, sub, "config", "user.email", "test@example.invalid")
			writeVersionBoundaryFile(t, sub, "README", "submodule\n")
			freezePolishGit(t, sub, "add", ".")
			freezePolishGit(t, sub, "commit", "-q", "-m", "submodule commit")
			oid := freezePolishGit(t, sub, "rev-parse", "HEAD")
			freezePolishGit(t, root, "update-index", "--add", "--cacheinfo", "160000,"+oid+",VERSION")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, _ := moduleBumpRepo(t, "cmd/app/main.go", "package main\n\nfunc main() {}\n", "1.21", "")
			writeVersionBoundaryFile(t, root, "VERSION", "1.0.1\n")
			freezePolishGit(t, root, "add", ".")
			freezePolishGit(t, root, "commit", "-q", "-m", "version base")
			tc.edit(t, root)
			if !tc.noStage {
				freezePolishGit(t, root, "add", "-A")
			}
			freezePolishGit(t, root, "commit", "-q", "-m", "version boundary")
			repo, err := gitx.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{Version: config.Version{Mode: config.ModeFile, File: "VERSION"}}
			ships, _, err := shipsNothing(context.Background(), repo, cfg, &config.ApprovedRelease{}, freezePolishGit(t, root, "rev-parse", "HEAD"))
			if ships || (err != nil) != tc.wantError {
				t.Errorf("boundary shipsNothing = (%t, %v), want false with error=%t", ships, err, tc.wantError)
			}
		})
	}
}

func writeVersionBoundaryFile(t *testing.T, root, name, contents string) {
	t.Helper()
	full := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestShipsNothingNestedModuleBumpReachesTheRootBinary(t *testing.T) {
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOFLAGS", "-mod=mod")
	main := "package main\n\nimport _ \"example.com/nested\"\n\nfunc main() {}\n"
	root, write := moduleBumpRepo(t, "cmd/app/main.go", main, "1.21", "\texample.com/nested v0.0.0\n")
	nested := func(b string) string {
		return "module example.com/nested\n\ngo 1.21\n\nrequire example.com/b " + b + "\n"
	}
	write("go.mod", moduleBumpGoMod("1.21", "\texample.com/nested v0.0.0\n", "replace example.com/nested => ./nested\n"))
	write("nested/go.mod", nested("v1.0.0"))
	write("nested/x.go", "package nested\n\nimport _ \"example.com/b\"\n")
	freezePolishGit(t, root, "add", ".")
	freezePolishGit(t, root, "commit", "-q", "-m", "nested")
	write("nested/go.mod", nested("v1.1.0"))
	freezePolishGit(t, root, "add", ".")
	freezePolishGit(t, root, "commit", "-q", "-m", "nested bump")
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Version: config.Version{Mode: config.ModeFile, File: "VERSION"}}
	conf := &config.ApprovedRelease{Ignore: []*regexp.Regexp{regexp.MustCompile(`^go\.mod$`)}}
	ok, why, err := shipsNothing(context.Background(), repo, cfg, conf, freezePolishGit(t, root, "rev-parse", "HEAD"))
	if err != nil || ok || !strings.Contains(why, "example.com/b") {
		t.Errorf("shipsNothing = (%t, %q, %v), want the root binary's example.com/b named", ok, why, err)
	}
}

func TestShipsNothingVendoredModuleBump(t *testing.T) {
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOFLAGS", "")
	main := "package main\n\nimport _ \"example.com/b\"\n\nfunc main() {}\n"
	root, write := moduleBumpRepo(t, "cmd/app/main.go", main, "1.21", "\texample.com/a v1.0.0\n\texample.com/b v1.0.0\n")
	vendor := exec.Command("go", "mod", "vendor")
	vendor.Dir = root
	if out, err := vendor.CombinedOutput(); err != nil {
		t.Fatalf("go mod vendor: %v\n%s", err, out)
	}
	freezePolishGit(t, root, "add", ".")
	freezePolishGit(t, root, "commit", "-q", "-m", "vendor")
	write("go.sum", "example.com/z v1.0.0/go.mod h1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\n")
	freezePolishGit(t, root, "add", ".")
	freezePolishGit(t, root, "commit", "-q", "-m", "go.sum only")
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Version: config.Version{Mode: config.ModeFile, File: "VERSION"}}
	ok, why, err := shipsNothing(context.Background(), repo, cfg, &config.ApprovedRelease{}, freezePolishGit(t, root, "rev-parse", "HEAD"))
	if err != nil || !ok {
		t.Errorf("vendored go.sum change, shipsNothing = (%t, %q, %v), want it to pass", ok, why, err)
	}
}

func TestShipsNothingMainPackageByItsFiles(t *testing.T) {
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOFLAGS", "-mod=mod")
	main := "package main\n\nimport _ \"example.com/a\"\n\nfunc main() {}\n"
	root, write := moduleBumpRepo(t, "cmd/app/app.go", main, "1.21", "\texample.com/a v1.0.0\n")
	if err := os.Symlink("mods/a1", filepath.Join(root, "linked-a")); err != nil {
		t.Fatal(err)
	}
	link := "replace example.com/a v1.2.0 => ./linked-a\n"
	write("go.mod", moduleBumpGoMod("1.21", "\texample.com/a v1.0.0\n", link))
	freezePolishGit(t, root, "add", ".")
	freezePolishGit(t, root, "commit", "-q", "-m", "linked module")
	write("go.mod", moduleBumpGoMod("1.21", "\texample.com/a v1.2.0\n", link))
	freezePolishGit(t, root, "add", ".")
	freezePolishGit(t, root, "commit", "-q", "-m", "module bump")
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Version: config.Version{Mode: config.ModeFile, File: "VERSION"}}
	conf := &config.ApprovedRelease{Ignore: []*regexp.Regexp{regexp.MustCompile(`^cmd/app/main\.go$`)}}
	ok, why, err := shipsNothing(context.Background(), repo, cfg, conf, freezePolishGit(t, root, "rev-parse", "HEAD"))
	if err != nil || ok || !strings.Contains(why, "example.com/a") {
		t.Errorf("a main package in app.go, its module behind a symlink, shipsNothing = (%t, %q, %v), want example.com/a named", ok, why, err)
	}
}

func TestShipsNothingMainPackageWithOneFileIgnored(t *testing.T) {
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOFLAGS", "-mod=mod")
	root, write := moduleBumpRepo(t, "cmd/app/main.go", "package main\n\nfunc main() {}\n", "1.21", "\texample.com/a v1.0.0\n")
	write("cmd/app/helper.go", "package main\n\nimport _ \"example.com/a\"\n")
	freezePolishGit(t, root, "add", ".")
	freezePolishGit(t, root, "commit", "-q", "-m", "helper")
	write("go.mod", moduleBumpGoMod("1.21", "\texample.com/a v1.1.0\n", ""))
	freezePolishGit(t, root, "add", ".")
	freezePolishGit(t, root, "commit", "-q", "-m", "module bump")
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Version: config.Version{Mode: config.ModeFile, File: "VERSION"}}
	conf := &config.ApprovedRelease{Ignore: []*regexp.Regexp{regexp.MustCompile(`^cmd/app/helper\.go$`)}}
	ok, why, err := shipsNothing(context.Background(), repo, cfg, conf, freezePolishGit(t, root, "rev-parse", "HEAD"))
	if err != nil || ok || !strings.Contains(why, "example.com/a") {
		t.Errorf("a main package with one file ignored, shipsNothing = (%t, %q, %v), want example.com/a named", ok, why, err)
	}
}
