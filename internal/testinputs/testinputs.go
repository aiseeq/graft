// Package testinputs puts the environment inputs that change git, go, and
// graft child processes into go test's cache key. It reads only those
// variables and omits per-run values. Graft relies on GOMAXPROCS, rather than
// GOFLAGS -p, for admitted Go command concurrency, so GOFLAGS is read as-is.
// Without these reads a cached "ok" can outlive a change the children see.
package testinputs

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/aiseeq/graft/v2/internal/envname"
)

// newlySet are the variables that change git and go when set later: go test
// replays the reads of the run it cached, so Env's walk over the environment
// misses a variable that was not there then.
var newlySet = []string{
	"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_AUTHOR_DATE",
	"GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "GIT_COMMITTER_DATE",
	"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS",
	"GIT_EDITOR", "GIT_SEQUENCE_EDITOR", "GIT_TEMPLATE_DIR", "GIT_EXEC_PATH", "GIT_SSH_COMMAND",
	"HOME", "PATH", "TMPDIR", "SHELL", "LANG", "LC_ALL",
	"GOFLAGS", "GOOS", "GOARCH", "GOEXPERIMENT", "GOTOOLCHAIN", "GOWORK", "GOPROXY", "CGO_ENABLED",
}

// perRun are the variables graft sets anew for every run of a task, the
// threads from the machine's load and the version described anew by every
// commit among them (a graft run by the tests drops the inherited one):
// read, they would miss the cache every time, and a test whose result hangs
// on them is the bug.
var perRun = []string{
	"GRAFT_RUN_ID", "GRAFT_ROOT", "GRAFT_HEAVY_BY", "GRAFT_HEAVY_ORIGIN", "GRAFT_TEST_REPORT", "GRAFT_COMMIT_MESSAGE_FILE", "GRAFT_ADMITTED", "GRAFT_NOW", "GRAFT_VERSION",
	"GRAFT_LOAD_PRIORITY", "GRAFT_LOAD_BUDGET", "GRAFT_LOAD_THEN", "GRAFT_LOADAVG",
	"GRAFT_THREADS", "GOMAXPROCS", "GRAFT_CHILD_WAITS", "GRAFT_GATE_BASE", "GRAFT_HEAVY_SCOPE", "WORKER_JOB",
}

// Env reads only inherited variables that change git, go, or graft behavior,
// except perRun values. It also reads newlySet variables that may be absent
// now and set later. Call it from a test: go test logs reads only once tests
// start, not in TestMain or init.
func Env() {
	readEnv(os.Environ(), os.Getenv)
}

func readEnv(environ []string, getenv func(string) string) {
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if shouldReadEnv(name, runtime.GOOS) {
			getenv(name)
		}
	}
	for _, name := range newlySet {
		getenv(name)
	}
}

func shouldReadEnv(name, goos string) bool {
	if slices.ContainsFunc(perRun, func(s string) bool { return envname.Same(goos, s, name) }) {
		return false
	}
	if goos == "windows" {
		name = strings.ToUpper(name)
	}
	for _, prefix := range []string{"GIT_", "GO", "CGO_", "GRAFT_", "LC_", "PG"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	for _, exact := range []string{"HOME", "PATH", "TMPDIR", "SHELL", "LANG", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"} {
		if envname.Same(goos, exact, name) {
			return true
		}
	}
	return false
}

// Files opens the files under dir, the sources of a helper the tests build,
// so their change misses the cache too.
func Files(dir string) error {
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		return f.Close()
	})
}
