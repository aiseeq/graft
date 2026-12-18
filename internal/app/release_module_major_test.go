package app

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/tasks"
	"github.com/aiseeq/graft/v2/internal/version"
)

// moduleMajorProject is a published repository in version mode mode whose
// first commit is tagged v1.2.3 (and VERSION holds 1.2.3 in mode file), with
// a second commit pushed and untagged. modulePath, when set, is the module
// line of a root go.mod in both commits; tags are put on the first commit
// before the second is made.
func moduleMajorProject(t *testing.T, mode, modulePath string, tags ...string) (root, remote string) {
	t.Helper()
	trimProc(t, 0, 0)
	serveTrimDisk(t, 0)
	quietConfigHome(t)
	t.Setenv(loadgate.RootEnv, "")
	t.Setenv(loadgate.EnvPriority, "")
	t.Setenv(tasks.AdmittedEnv, "")
	t.Setenv("GRAFT_MODULES_HOLD", "true")
	root = filepath.Join(t.TempDir(), "projectA")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	remote = filepath.Join(t.TempDir(), "remote.git")
	git := func(dir string, args ...string) string { return gittest.Run(t, dir, args...) }
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(root, "init", "-q", "-b", "main")
	git(root, "config", "user.name", "Test")
	git(root, "config", "user.email", "test@example.invalid")
	write(".graft.yaml", fmt.Sprintf("schema: 1\nversion: {mode: %s}\ngate:\n  - {sh: \"true\"}\ngo_vet: {enabled: false, reason: fixture}\ngo_fmt: {enabled: false, reason: fixture}\n", mode))
	if mode == "file" {
		write("VERSION", "1.2.3\n")
	}
	if modulePath != "" {
		write("go.mod", "module "+modulePath+"\n\ngo 1.22\n")
	}
	write("source.txt", "one\n")
	git(root, "add", ".")
	git(root, "commit", "-q", "-m", "fixture")
	for _, tag := range append([]string{"v1.2.3"}, tags...) {
		git(root, "tag", "-a", tag, "-m", tag)
	}
	write("source.txt", "two\n")
	git(root, "commit", "-q", "-am", "next")
	git(root, "init", "--bare", "-q", "-b", "main", remote)
	git(root, "remote", "add", "origin", remote)
	git(root, "push", "-q", "--follow-tags", "-u", "origin", "main")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	return root, remote
}

func refs(t *testing.T, dir, pattern string) string {
	t.Helper()
	return strings.TrimSpace(gittest.Run(t, dir, "for-each-ref", "--format=%(refname)", pattern))
}

// TestReleaseRefusesMajorTheModulePathLacks: Go takes v2.0.0 of
// example.com/proj only from a go.mod declaring example.com/proj/v2. Release
// refuses before any release commit or tag, here and on the remote, and names
// the path and the suffix it needs.
func TestReleaseRefusesMajorTheModulePathLacks(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		opts       ReleaseOptions
		tags       []string
		want       string
	}{
		{name: "git-tag major", mode: "git-tag", opts: ReleaseOptions{Level: version.Major}, want: "v2.0.0"},
		{name: "git-tag version", mode: "git-tag", opts: ReleaseOptions{Version: "2.0.0"}, want: "v2.0.0"},
		{name: "file major", mode: "file", opts: ReleaseOptions{Level: version.Major}, want: "v2.0.0"},
		{name: "after a v2 tag", mode: "git-tag", tags: []string{"v2.0.0"}, want: "v2.0.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, remote := moduleMajorProject(t, tc.mode, "example.com/proj", tc.tags...)
			head := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
			localTags, remoteTags := refs(t, root, "refs/tags/"), refs(t, remote, "refs/tags/")
			err := (&App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}).Release(context.Background(), tc.opts)
			if err == nil {
				t.Fatal("release passed a major version the module path lacks")
			}
			for _, part := range []string{tc.want, "module example.com/proj", "/v2", "example.com/proj/v2", "imports"} {
				if !strings.Contains(err.Error(), part) {
					t.Fatalf("refusal %q does not name %q", err, part)
				}
			}
			if got := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD")); got != head {
				t.Fatalf("HEAD moved from %s to %s: a commit was made before the refusal", head, got)
			}
			if got := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/heads/main")); got != head {
				t.Fatalf("remote main = %s, want %s", got, head)
			}
			if got := refs(t, root, "refs/tags/"); got != localTags {
				t.Fatalf("local tags = %q, want %q", got, localTags)
			}
			if got := refs(t, remote, "refs/tags/"); got != remoteTags {
				t.Fatalf("remote tags = %q, want %q", got, remoteTags)
			}
		})
	}
}

// TestReleaseMajorWithMatchingModulePath: a go.mod declaring the /v2 path, or
// no go.mod at all, releases v2.0.0.
func TestReleaseMajorWithMatchingModulePath(t *testing.T) {
	for _, tc := range []struct{ name, mode, module string }{
		{name: "git-tag /v2", mode: "git-tag", module: "example.com/proj/v2"},
		{name: "file /v2", mode: "file", module: "example.com/proj/v2"},
		{name: "git-tag without go.mod", mode: "git-tag"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, remote := moduleMajorProject(t, tc.mode, tc.module)
			err := (&App{Dir: root, Stdout: io.Discard, Stderr: io.Discard}).Release(context.Background(), ReleaseOptions{Level: version.Major})
			if err != nil {
				t.Fatalf("release: %v", err)
			}
			head := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
			if tagged := strings.TrimSpace(gittest.Run(t, remote, "rev-parse", "refs/tags/v2.0.0^{commit}")); tagged != head {
				t.Fatalf("remote v2.0.0 points to %s, want HEAD %s", tagged, head)
			}
		})
	}
}
func TestModuleMajorRefusal(t *testing.T) {
	for _, tc := range []struct {
		path string
		v    version.Semver
		want []string // empty: no refusal
	}{
		{path: "example.com/proj", v: version.Semver{Major: 1, Minor: 9}},
		{path: "example.com/proj", v: version.Semver{Major: 0, Minor: 1}},
		{path: "example.com/proj/v2", v: version.Semver{Major: 2, Patch: 1}},
		{path: "example.com/proj/v3", v: version.Semver{Major: 3}},
		{path: "gopkg.in/yaml.v3", v: version.Semver{Major: 3, Minor: 1}},
		{path: "", v: version.Semver{Major: 2}},
		{path: "example.com/proj/v1", v: version.Semver{Major: 2}},
		{path: "example.com/proj", v: version.Semver{Major: 3}, want: []string{"v3.0.0", "module example.com/proj", "/v3", "example.com/proj/v3"}},
		{path: "example.com/proj/v2", v: version.Semver{Major: 3}, want: []string{"v3.0.0", "module example.com/proj/v2", "/v3", "example.com/proj/v3"}},
		{path: "example.com/proj/v2", v: version.Semver{Major: 1, Minor: 4}, want: []string{"v1.4.0", "module example.com/proj/v2", "without a major version suffix", "v2.0.0 or later", "module example.com/proj and"}},
		{path: "gopkg.in/yaml.v2", v: version.Semver{Major: 3}, want: []string{"v3.0.0", "module gopkg.in/yaml.v2", ".v3", "gopkg.in/yaml.v3"}},
	} {
		err := moduleMajorRefusal("go.mod", "v"+tc.v.String(), tc.path, tc.v)
		if len(tc.want) == 0 {
			if err != nil {
				t.Errorf("%s at %s refused: %v", tc.path, tc.v, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s at %s passed", tc.path, tc.v)
			continue
		}
		for _, part := range tc.want {
			if !strings.Contains(err.Error(), part) {
				t.Errorf("%s at %s: refusal %q does not name %q", tc.path, tc.v, err, part)
			}
		}
	}
}

// TestModuleMajorGoModFollowsTagPrefix: Go reads tag dir/vX.Y.Z as a version
// of the module in dir, tag vX.Y.Z as one of the root module; any other
// prefix, or a version with a fourth part, is no Go module version.
func TestModuleMajorGoModFollowsTagPrefix(t *testing.T) {
	for prefix, want := range map[string]string{
		"v":         "go.mod",
		"tools/v":   "tools/go.mod",
		"a/b/v":     "a/b/go.mod",
		"release-":  "",
		"toolsv":    "",
		"tools/v2.": "",
	} {
		if got, _ := moduleGoMod(prefix, version.Semver{Major: 2}); got != want {
			t.Errorf("moduleGoMod(%q) = %q, want %q", prefix, got, want)
		}
	}
	if got, ok := moduleGoMod("v", version.Semver{Major: 2, Build: 1}); ok || got != "" {
		t.Errorf("a four-part version reads %q", got)
	}
}
