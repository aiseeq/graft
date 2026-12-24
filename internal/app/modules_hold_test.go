package app

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/message"
)

const modulesHoldPath = "example.com/own/lib"

func modulesHoldProject(t *testing.T) (string, *httptest.Server) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "projectA")
	modulesHoldRepo.Copy(t, root, func(dir string) { makeModulesHoldRepo(t, dir) })
	return root, modulesHoldProxy(t)
}

var modulesHoldRepo gittest.Template

func makeModulesHoldRepo(t *testing.T, root string) {
	t.Helper()
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "config", "user.name", "Test")
	gittest.Run(t, root, "config", "user.email", "test@example.invalid")
	commitFiles(t, root, "base", map[string]string{
		".graft.yaml":  "schema: 1\nversion: {mode: none}\ngate: []\ngo_vet: {enabled: false, reason: empty gate fixture}\ngo_fmt: {enabled: false, reason: empty gate fixture}\n",
		"go.mod":       "module example.com/projectA\n\ngo 1.24\n\nrequire example.com/own/lib v1.0.0\n",
		"go.sum":       "",
		"main.go":      "package main\n\nimport \"example.com/own/lib\"\n\nfunc main() { _ = lib.Value() }\n",
		"package.json": "{\n  \"dependencies\": {\n    \"own-npm\": \"git+https://github.com/example/own-npm.git#v1.0.0\"\n  }\n}\n",
	})
}

func commitFiles(t *testing.T, root, subject string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Run(t, root, "add", ".")
	gittest.Run(t, root, "commit", "-q", "-m", subject)
}

// modulesHoldProxy serves example.com/own/lib v1.0.0 and v1.1.0 and sets the
// environment that raises modules from it.
func modulesHoldProxy(t *testing.T) *httptest.Server {
	t.Helper()
	t.Setenv("GRAFT_MODULES_HOLD", "false")
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		version := strings.TrimPrefix(r.URL.Path, "/"+modulesHoldPath+"/@v/")
		switch version {
		case "list":
			_, _ = io.WriteString(w, "v1.0.0\nv1.1.0\n")
		case "@latest":
			_, _ = io.WriteString(w, "{\"Version\":\"v1.1.0\",\"Time\":\"2026-01-01T00:00:00Z\"}")
		case "v1.0.0.mod", "v1.1.0.mod":
			_, _ = io.WriteString(w, "module "+modulesHoldPath+"\n\ngo 1.24\n")
		case "v1.0.0.info":
			_, _ = io.WriteString(w, "{\"Version\":\"v1.0.0\",\"Time\":\"2025-01-01T00:00:00Z\"}")
		case "v1.1.0.info":
			_, _ = io.WriteString(w, "{\"Version\":\"v1.1.0\",\"Time\":\"2026-01-01T00:00:00Z\"}")
		case "v1.0.0.zip", "v1.1.0.zip":
			v := strings.TrimSuffix(version, ".zip")
			value := 1
			if v == "v1.1.0" {
				value = 2
			}
			var data bytes.Buffer
			zw := zip.NewWriter(&data)
			file, err := zw.Create(fmt.Sprintf("%s@%s/lib.go", modulesHoldPath, v))
			if err != nil {
				t.Errorf("create proxy archive: %v", err)
				return
			}
			_, _ = fmt.Fprintf(file, "package lib\n\nfunc Value() int { return %d }\n", value)
			if err := zw.Close(); err != nil {
				t.Errorf("close proxy archive: %v", err)
				return
			}
			w.Header().Set("Content-Type", "application/zip")
			_, _ = w.Write(data.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(proxy.Close)
	configHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(configHome, "graft"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configHome, "graft", "config.yaml"), []byte(testLoadConfig+"modules:\n  latest: [example.com/own, github.com/example/own-npm]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(t.TempDir(), "cache"))
	t.Setenv("GOPROXY", proxy.URL)
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOMODCACHE", filepath.Join(t.TempDir(), "gomodcache"))
	t.Setenv("GOFLAGS", "-modcacherw") // a read-only cache outlives TempDir
	return proxy
}

// useNewerModuleTags gives the npm package of modulesHoldProject, whose URL
// git takes to a local repository, the tags v1.0.0 and v1.1.0, and a fake npm.
func useNewerModuleTags(t *testing.T, npmScript ...string) {
	t.Helper()
	tags := filepath.Join(t.TempDir(), "own-npm.git")
	npmTags.Copy(t, tags, func(dir string) {
		gittest.Run(t, dir, "init", "-q", "--bare")
		tree := gittest.Run(t, dir, "hash-object", "-t", "tree", "-w", os.DevNull)
		commit := gittest.Run(t, dir, "commit-tree", "-m", "release", tree)
		gittest.Run(t, dir, "tag", "v1.0.0", commit)
		gittest.Run(t, dir, "tag", "v1.1.0", commit)
	})
	config := filepath.Join(t.TempDir(), "gitconfig")
	if err := gittest.WriteGlobalConfig(config, fmt.Sprintf("[url %q]\n\tinsteadOf = https://github.com/example/own-npm.git\n", tags)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	npmBody := "exit 0\n"
	if len(npmScript) > 0 {
		npmBody = npmScript[0]
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "npm"), []byte("#!/bin/sh\n"+npmBody), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

var npmTags gittest.Template

func TestAllowEmptyCommitDoesNotRaiseModules(t *testing.T) {
	root, _ := modulesHoldProject(t)
	useNewerModuleTags(t)
	before, _ := moduleFiles(t, root)
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}
	err := app.Commit(context.Background(), CommitOptions{
		Message:    message.Source{Parts: []string{"chore: link PROJ-123 source"}},
		AllowEmpty: true,
	})
	if err != nil {
		t.Fatalf("Commit --allow-empty: %v", err)
	}
	after, _ := moduleFiles(t, root)
	if !bytes.Equal(after, before) {
		t.Fatalf("allow-empty changed go.mod:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	git := func(args ...string) string { return gittest.Run(t, root, args...) }
	if tree := git("rev-parse", "HEAD^{tree}"); tree != git("rev-parse", "HEAD^1^{tree}") {
		t.Fatalf("allow-empty module link changed tree: current %s, parent %s", tree, git("rev-parse", "HEAD^1^{tree}"))
	}
}

func moduleFiles(t *testing.T, root string) (goMod, goSum []byte) {
	t.Helper()
	var err error
	goMod, err = os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	goSum, err = os.ReadFile(filepath.Join(root, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	return goMod, goSum
}

func TestGateDoesNotRaiseModulesAndHoldHasNoEffect(t *testing.T) {
	root, _ := modulesHoldProject(t)
	useNewerModuleTags(t)
	beforeMod, beforeSum := moduleFiles(t, root)
	beforePackage, err := os.ReadFile(filepath.Join(root, "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAFT_MODULES_HOLD", "1")
	var out, stderr bytes.Buffer
	if err := (&App{Dir: root, Stdout: &out, Stderr: &stderr}).Gate(context.Background()); err != nil {
		t.Fatal(err)
	}
	afterMod, afterSum := moduleFiles(t, root)
	if !bytes.Equal(afterMod, beforeMod) || !bytes.Equal(afterSum, beforeSum) {
		t.Fatalf("gate changed module files: go.mod %q -> %q; go.sum %q -> %q", beforeMod, afterMod, beforeSum, afterSum)
	}
	if afterPackage, err := os.ReadFile(filepath.Join(root, "package.json")); err != nil || !bytes.Equal(afterPackage, beforePackage) {
		t.Fatalf("gate changed package.json: %q -> %q, err %v", beforePackage, afterPackage, err)
	}
}

func TestGateDoesNotRaiseModulesWithoutHold(t *testing.T) {
	root, _ := modulesHoldProject(t)
	useNewerModuleTags(t)
	t.Setenv("GRAFT_MODULES_HOLD", "false")
	var out, stderr bytes.Buffer
	if err := (&App{Dir: root, Stdout: &out, Stderr: &stderr}).Gate(context.Background()); err != nil {
		t.Fatal(err)
	}
	goMod, _ := moduleFiles(t, root)
	if bytes.Contains(goMod, []byte("example.com/own/lib v1.1.0")) {
		t.Fatalf("gate raised go.mod: %q", goMod)
	}
	packageJSON, err := os.ReadFile(filepath.Join(root, "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(packageJSON, []byte("#v1.1.0")) {
		t.Fatalf("gate raised package.json: %q", packageJSON)
	}
}

func TestGateIgnoresInvalidModulesHold(t *testing.T) {
	root, _ := modulesHoldProject(t)
	t.Setenv("GRAFT_MODULES_HOLD", "not-a-bool")
	var out, stderr bytes.Buffer
	if err := (&App{Dir: root, Stdout: &out, Stderr: &stderr}).Gate(context.Background()); err != nil {
		t.Fatalf("gate: %v", err)
	}
	goMod, goSum := moduleFiles(t, root)
	if !bytes.Equal(goMod, []byte("module example.com/projectA\n\ngo 1.24\n\nrequire example.com/own/lib v1.0.0\n")) || len(goSum) != 0 {
		t.Fatalf("invalid setting changed modules: go.mod %q, go.sum %q", goMod, goSum)
	}
}

func TestCommitIgnoresInvalidModulesHold(t *testing.T) {
	root, _ := modulesHoldProject(t)
	useNewerModuleTags(t)
	beforeMod, beforeSum := moduleFiles(t, root)
	t.Setenv("GRAFT_MODULES_HOLD", "not-a-bool")
	if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte("new work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	a := &App{Dir: root, Stdout: &out, Stderr: &stderr}
	opts := CommitOptions{Message: message.Source{Parts: []string{"chore: add notes"}}}
	if err := a.Commit(context.Background(), opts); err != nil {
		t.Fatalf("commit: %v\nstdout: %s\nstderr: %s", err, out.String(), stderr.String())
	}
	goMod, goSum := moduleFiles(t, root)
	if !bytes.Equal(goMod, beforeMod) || !bytes.Equal(goSum, beforeSum) {
		t.Fatalf("commit changed modules: go.mod %q, go.sum %q", goMod, goSum)
	}
	if got := gittest.Run(t, root, "show", "HEAD:notes.txt"); strings.TrimSpace(got) != "new work" {
		t.Fatalf("committed notes: %q", got)
	}
	if !strings.Contains(stderr.String(), "graft: warning: GRAFT_MODULES_HOLD is ignored by commit\n") {
		t.Fatalf("commit warning = %q", stderr.String())
	}
}

func TestRaiseModulesCreatesAndGatesDependencyCommit(t *testing.T) {
	root, _ := modulesHoldProject(t)
	useNewerModuleTags(t)
	t.Setenv("GRAFT_MODULES_HOLD", "false")
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}
	repo, cfg, err := app.open()
	if err != nil {
		t.Fatal(err)
	}
	h, err := repo.Git("rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := app.raiseModules(context.Background(), repo, cfg, raiseOptions{}); err != nil {
		t.Fatalf("raise modules: %v", err)
	}
	if got, err := repo.Git("log", "-1", "--format=%s"); err != nil || strings.TrimSpace(got) != "build(deps): raise modules" {
		t.Fatalf("raise commit = %q, err %v", got, err)
	}
	if got, err := repo.Git("log", "-1", "--format=%b"); err != nil || !strings.Contains(got, "go.mod") || !strings.Contains(got, "go.sum") {
		t.Fatalf("raise commit body = %q, err %v; want changed file list", got, err)
	}
	if got, err := repo.Git("rev-parse", "HEAD^"); err != nil || strings.TrimSpace(got) != strings.TrimSpace(h) {
		t.Fatalf("raise parent = %q, err %v; want %s", got, err, strings.TrimSpace(h))
	}
	goMod, _ := moduleFiles(t, root)
	if !bytes.Contains(goMod, []byte("example.com/own/lib v1.1.0")) {
		t.Fatalf("raised go.mod = %q", goMod)
	}
}

func TestRaiseModulesAllowsNestedModuleFiles(t *testing.T) {
	root, _ := modulesHoldProject(t)
	useNewerModuleTags(t)
	writeTestFile(t, filepath.Join(root, "sub/go.mod"), "module example.com/projectA/sub\n\ngo 1.24\n\nrequire example.com/own/lib v1.0.0\n")
	writeTestFile(t, filepath.Join(root, "sub/main.go"), "package sub\nimport _ \"example.com/own/lib\"\n")
	gittest.Run(t, root, "add", "sub")
	gittest.Run(t, root, "commit", "-q", "-m", "nested module")
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}
	repo, cfg, err := app.open()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := app.raiseModules(context.Background(), repo, cfg, raiseOptions{}); err != nil {
		t.Fatalf("raise nested module: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(root, "sub/go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte("example.com/own/lib v1.1.0")) {
		t.Fatalf("nested go.mod not raised: %s", data)
	}
}

func TestRaiseModulesRejectsUnexpectedChangedFiles(t *testing.T) {
	root, _ := modulesHoldProject(t)
	useNewerModuleTags(t, "printf unexpected > README.md\n")
	writeTestFile(t, filepath.Join(root, "package-lock.json"), "{\"name\":\"projectA\",\"lockfileVersion\":3,\"packages\":{\"\":{\"dependencies\":{\"own-npm\":\"git+https://github.com/example/own-npm.git#v1.0.0\"}}}}\n")
	gittest.Run(t, root, "add", "package-lock.json")
	gittest.Run(t, root, "commit", "-q", "-m", "lock fixture")
	h := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}
	repo, cfg, err := app.open()
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = app.raiseModules(context.Background(), repo, cfg, raiseOptions{})
	if err == nil || !strings.Contains(err.Error(), "raise changed unexpected files: README.md") {
		t.Fatalf("raise result = %v", err)
	}
	if got := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD")); got != h {
		t.Fatalf("unexpected file advanced HEAD: %s -> %s", h, got)
	}
}

func TestRaiseModulesRefreshesVendorTree(t *testing.T) {
	root, _ := modulesHoldProject(t)
	useNewerModuleTags(t)
	trimProc(t, 0, 0)
	serveTrimDisk(t, 0)
	writeTestFile(t, filepath.Join(root, "vendor/modules.txt"), "# example.com/own/lib v1.0.0\n## explicit; go 1.24\nexample.com/own/lib\n")
	writeTestFile(t, filepath.Join(root, "vendor/example.com/own/lib/lib.go"), "package lib\nfunc Value() int { return 1 }\n")
	gittest.Run(t, root, "add", "vendor")
	gittest.Run(t, root, "commit", "-q", "-m", "vendor fixture")
	var output bytes.Buffer
	app := &App{Dir: root, Stdout: io.Discard, Stderr: &output}
	repo, cfg, err := app.open()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := app.raiseModules(context.Background(), repo, cfg, raiseOptions{}); err != nil {
		t.Fatalf("raise with vendor: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(root, "vendor/modules.txt"))
	if err != nil {
		t.Fatal(err)
	}
	goMod, _ := os.ReadFile(filepath.Join(root, "go.mod"))
	if !bytes.Contains(data, []byte("v1.1.0")) {
		t.Fatalf("vendor metadata not refreshed: %s; go.mod: %s; raise log: %s", data, goMod, &output)
	}
}

func TestRaiseModulesRejectsAbsoluteAndSymlinkLocalReplaces(t *testing.T) {
	for _, tc := range []struct{ name, replace string }{
		{"absolute", "ABSOLUTE"},
		{"symlink", "./outside-link"},
		{"relative parent", "../m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, _ := modulesHoldProject(t)
			useNewerModuleTags(t)
			outside := filepath.Join(t.TempDir(), "external-module")
			if tc.name == "relative parent" {
				outside = filepath.Join(filepath.Dir(root), "m")
			}
			if err := os.MkdirAll(outside, 0o755); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(outside, "go.mod"), "module example.com/m\n\ngo 1.24\n")
			newPath := tc.replace
			if tc.name == "absolute" {
				newPath = outside
			} else if tc.name == "symlink" {
				if err := os.Symlink(outside, filepath.Join(root, "outside-link")); err != nil {
					t.Fatal(err)
				}
				gittest.Run(t, root, "add", "outside-link")
			}
			goMod := fmt.Sprintf("module example.com/projectA\n\ngo 1.24\n\nrequire example.com/own/lib v1.0.0\n\nreplace example.com/m => %s\n", newPath)
			writeTestFile(t, filepath.Join(root, "go.mod"), goMod)
			gittest.Run(t, root, "add", "go.mod")
			gittest.Run(t, root, "commit", "-q", "-m", "local replace")
			app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}
			repo, cfg, err := app.open()
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = app.raiseModules(context.Background(), repo, cfg, raiseOptions{})
			if err == nil || !strings.Contains(err.Error(), "outside the repository") {
				t.Fatalf("raise result = %v", err)
			}
		})
	}
}

func TestRaiseModulesRedGateLeavesOriginalHeadClean(t *testing.T) {
	root, _ := modulesHoldProject(t)
	useNewerModuleTags(t)
	trimProc(t, 0, 0)
	serveTrimDisk(t, 0)
	writeTestFile(t, filepath.Join(root, ".graft.yaml"), "schema: 1\nversion: {mode: none}\ngate: [{sh: \"grep -q v1.1.0 go.mod && exit 1 || exit 0\"}]\ngo_vet: {enabled: false, reason: fixture}\ngo_fmt: {enabled: false, reason: fixture}\n")
	gittest.Run(t, root, "add", ".graft.yaml")
	gittest.Run(t, root, "commit", "-q", "-m", "red raise gate")
	h := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	var stderr bytes.Buffer
	app := &App{Dir: root, Stdout: io.Discard, Stderr: &stderr}
	repo, cfg, err := app.open()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := app.raiseModulesBeforeGate(context.Background(), repo, cfg, raiseOptions{}); !errors.Is(err, errModulesNotRaised) {
		t.Fatalf("raise wrapper: %v", err)
	}
	if strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD")) != h || gittest.Run(t, root, "status", "--porcelain") != "" {
		t.Fatal("red candidate changed the main tree")
	}
	if !strings.Contains(stderr.String(), "modules not raised: build(deps)") {
		t.Fatalf("raise output = %q", stderr.String())
	}
}

func TestRaiseModulesRejectsMainTreeChangeDuringGate(t *testing.T) {
	root, _ := modulesHoldProject(t)
	useNewerModuleTags(t)
	trimProc(t, 0, 0)
	serveTrimDisk(t, 0)
	gate := fmt.Sprintf("printf 'edited\\n' >> %q", filepath.Join(root, "go.mod"))
	writeTestFile(t, filepath.Join(root, ".graft.yaml"), fmt.Sprintf("schema: 1\nversion: {mode: none}\ngate: [{sh: %q}]\ngo_vet: {enabled: false, reason: fixture}\ngo_fmt: {enabled: false, reason: fixture}\n", gate))
	gittest.Run(t, root, "add", ".graft.yaml")
	gittest.Run(t, root, "commit", "-q", "-m", "tree change gate")
	app := &App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}
	repo, cfg, err := app.open()
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = app.raiseModules(context.Background(), repo, cfg, raiseOptions{})
	if err == nil || !strings.Contains(err.Error(), "go.mod") || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("raise result = %v", err)
	}
	data, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte("edited")) {
		t.Fatalf("gate edit was lost: %s", data)
	}
}

func writeTestFile(t *testing.T, name, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}
