// Package testinputs puts what a test's child processes read into go test's
// cache key. The key holds only the files inside the module and the
// variables the test process itself reads, so without it a cached "ok"
// outlives a change the children see: git committing under a new
// GIT_AUTHOR_DATE, ssh reaching another agent, a helper built from changed
// sources. A false hit is worse than a miss, so Env reads every inherited
// variable but the few named here that change from run to run and that no
// child's result hangs on.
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

// newlySet are the variables that change git, ssh, gpg and go when set
// later: go test replays the reads of the run it cached, so Env's walk over
// the environment misses a variable that was not there then. The git ones
// are those of git help git, ENVIRONMENT, that change what a command does
// or prints.
var newlySet = []string{
	"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_AUTHOR_DATE",
	"GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "GIT_COMMITTER_DATE", "EMAIL",
	"GIT_CONFIG", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS",
	"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_INDEX_VERSION", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
	"GIT_COMMON_DIR", "GIT_NAMESPACE", "GIT_CEILING_DIRECTORIES", "GIT_DISCOVERY_ACROSS_FILESYSTEM",
	"GIT_DEFAULT_HASH", "GIT_DEFAULT_REF_FORMAT", "GIT_REFERENCE_BACKEND", "GIT_ATTR_SOURCE",
	"GIT_EDITOR", "GIT_SEQUENCE_EDITOR", "GIT_PAGER", "GIT_TEMPLATE_DIR", "GIT_EXEC_PATH",
	"GIT_SSH", "GIT_SSH_COMMAND", "GIT_SSH_VARIANT", "GIT_ASKPASS", "GIT_TERMINAL_PROMPT",
	"GIT_ALLOW_PROTOCOL", "GIT_PROTOCOL_FROM_USER", "GIT_SSL_NO_VERIFY", "GIT_NO_LAZY_FETCH",
	"GIT_EXTERNAL_DIFF", "GIT_DIFF_OPTS", "GIT_NO_REPLACE_OBJECTS", "GIT_REPLACE_REF_BASE", "GIT_OPTIONAL_LOCKS",
	"GIT_LITERAL_PATHSPECS", "GIT_GLOB_PATHSPECS", "GIT_NOGLOB_PATHSPECS", "GIT_ICASE_PATHSPECS",
	"GIT_REFLOG_ACTION", "GIT_MERGE_VERBOSITY", "GIT_ADVICE", "GIT_FLUSH",
	"GIT_TRACE", "GIT_TRACE2", "GIT_TRACE2_EVENT", "GIT_TRACE2_PERF",
	"SSH_AUTH_SOCK", "SSH_ASKPASS", "SSH_ASKPASS_REQUIRE", "GNUPGHOME",
	"HOME", "PATH", "TMPDIR", "SHELL", "LANG", "LANGUAGE", "LC_ALL", "LC_MESSAGES", "LC_CTYPE", "TZ",
	"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME",
	"GOFLAGS", "GOENV", "GOOS", "GOARCH", "GOEXPERIMENT", "GOTOOLCHAIN", "GOWORK", "GOPATH", "GOROOT",
	"GOPROXY", "GOPRIVATE", "GONOPROXY", "GONOSUMDB", "GOSUMDB", "GOINSECURE", "GOVCS", "GOMODCACHE",
	"CGO_ENABLED", "CC", "CXX",
}

// perRun are the variables graft sets anew for every run of a task, the
// threads from the machine's load and the version described anew by every
// commit among them (a graft run by the tests drops the inherited one):
// read, they would miss the cache every time, and a test whose result hangs
// on them is the bug.
var perRun = []string{
	"GRAFT_RUN_ID", "GRAFT_ROOT", "GRAFT_HEAVY_BY", "GRAFT_HEAVY_ORIGIN", "GRAFT_TEST_REPORT", "GRAFT_COMMIT_MESSAGE_FILE", "GRAFT_ADMITTED", "GRAFT_RERUN_ADMITTED", "GRAFT_ADMISSION", "GRAFT_NOW", "GRAFT_VERSION",
	"GRAFT_LOAD_PRIORITY", "GRAFT_LOAD_BUDGET", "GRAFT_LOAD_THEN", "GRAFT_LOADAVG",
	"GRAFT_PROGRESS_FILE", "GRAFT_THREADS", "GOMAXPROCS", "GRAFT_CHILD_WAITS", "GRAFT_GATE_BASE", "GRAFT_HEAVY_SCOPE", "GRAFT_EXEC_CHAIN", "GRAFT_TESTDB_DSN",
}

// session are the variables that tell apart the session or the worker a
// test runs from, measured as the ones that differ between gates of one tree
// run from different sessions and workers, not what they run. Graft and its
// tests take nothing from them but a record: read, every new session would
// miss the cache.
var session = []string{
	// The systemd unit of the session or worker, and the shell inside it.
	"INVOCATION_ID", "SYSTEMD_EXEC_PID", "JOURNAL_STREAM", "SHLVL", "OLDPWD", "_",
	// The terminal the session was opened in; GPG_TTY only points
	// pinentry at it, and no test signs.
	"GPG_TTY", "SHELL_SESSION_ID", "KONSOLE_DBUS_SESSION", "KONSOLE_DBUS_ACTIVATION_COOKIE",
	// The agent session and its client version. Graft writes CLAUDE_PID and
	// CLAUDE_CODE_SESSION_ID only into its records, and the tests of those
	// records set their own.
	"CLAUDE_PID", "CLAUDE_CODE_SESSION_ID", "CLAUDE_CODE_MESSAGING_SOCKET", "CLAUDE_CODE_MESSAGING_TOKEN",
	"CLAUDE_CODE_EXECPATH", "AI_AGENT",
	// The worker job and its agent's session; graft writes WORKER_JOB only
	// into its record of a broken remote run.
	"WORKER_JOB", "CODEX_SESSION_ID", "CODEX_THREAD_ID", "CODEX_TOOL_CALL_ID",
}

// Env reads every variable the test's processes inherit but the perRun and
// session ones, and the newlySet ones. Call it from a test: go test logs the
// reads only once the tests start, not in TestMain or init.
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
	same := func(s string) bool { return envname.Same(goos, s, name) }
	return !slices.ContainsFunc(perRun, same) && !slices.ContainsFunc(session, same)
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
