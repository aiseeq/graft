package app

import (
	"fmt"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"

	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/version"
)

// requireModuleMajor refuses release v under tag prefix prefix when Go would
// not take the tag as a version of the module it names: v2 and later need a
// module path ending in /vN (gopkg.in: .vN), v0 and v1 one without it. The
// module is the go.mod at HEAD where Go looks for the tag (moduleGoMod); none
// there, or no module line, is no Go module and passes.
func requireModuleMajor(repo *gitx.Repo, prefix string, v version.Semver) error {
	gomod, ok := moduleGoMod(prefix, v)
	if !ok {
		return nil
	}
	// No go.mod there reads as one without a module line.
	data, _, err := fileAt(repo, "HEAD", gomod)
	if err != nil {
		return fmt.Errorf("reading %s at HEAD: %w", gomod, err)
	}
	return moduleMajorRefusal(gomod, prefix+v.String(), modfile.ModulePath(data), v)
}

// moduleGoMod is the go.mod whose module Go reads tag prefix+v as a version
// of: the root go.mod for prefix "v", dir/go.mod for "dir/v". Another
// prefix, or a version with a fourth part, makes no Go module version.
func moduleGoMod(prefix string, v version.Semver) (string, bool) {
	dir, ok := strings.CutSuffix(prefix, "v")
	if !ok || v.Build > 0 || (dir != "" && !strings.HasSuffix(dir, "/")) {
		return "", false
	}
	return dir + "go.mod", true
}

// moduleMajorRefusal is the refusal of tag, version v, for module path
// declared in gomod, or nil when Go takes the tag as a version of path. An
// empty path (no module line) or one Go rejects by itself, such as
// example.com/proj/v1, names no module to match.
func moduleMajorRefusal(gomod, tag, path string, v version.Semver) error {
	if path == "" {
		return nil
	}
	base, pathMajor, ok := module.SplitPathVersion(path)
	if !ok || module.CheckPathMajor(fmt.Sprintf("v%d.%d.%d", v.Major, v.Minor, v.Patch), pathMajor) == nil {
		return nil
	}
	if strings.HasPrefix(path, "gopkg.in/") {
		want := fmt.Sprintf(".v%d", v.Major)
		return fmt.Errorf("release %s: %s declares module %s, and Go takes a v%d version of a gopkg.in module only from a path ending in %s: change the module line to module %s and the imports of its packages to that path, commit, then release again", tag, gomod, path, v.Major, want, base+want)
	}
	if v.Major < 2 {
		return fmt.Errorf("release %s: %s declares module %s, and Go takes a v0 or v1 version only from a module path without a major version suffix: release v%s.0.0 or later, or change the module line to module %s and the imports of its packages to that path, commit, then release again", tag, gomod, path, strings.TrimPrefix(pathMajor, "/v"), base)
	}
	want := fmt.Sprintf("/v%d", v.Major)
	return fmt.Errorf("release %s: %s declares module %s, and Go takes a v%d version only from a module path ending in %s: change the module line to module %s and the imports of its packages to %s/..., commit, then release again", tag, gomod, path, v.Major, want, base+want, base+want)
}
