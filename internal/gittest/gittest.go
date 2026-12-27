// Package gittest runs git for tests, away from the user's configuration.
package gittest

import (
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aiseeq/akit/v2/atomicfile"
	"github.com/aiseeq/akit/v2/gitroot"
)

// baseSettings are in every test config: no automatic maintenance and an author,
// so that a test need not run git config twice for it.
const baseSettings = "[maintenance]\n\tauto = false\n[user]\n\tname = Test\n\temail = test@example.invalid\n"

var isolatedConfigOnce sync.Once
var isolatedConfigPath string
var isolatedConfigErr error

// WriteGlobalConfig writes an isolated test gitconfig: baseSettings, then body
// with the settings of the test, which win over them.
func WriteGlobalConfig(path, body string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create git config directory: %w", err)
	}
	content := baseSettings + body
	if err := atomicfile.Write(path, []byte(content), 0o600); err != nil {
		return fmt.Errorf("write git config: %w", err)
	}
	return nil
}

func isolatedConfig() (string, error) {
	// One fixed file per temporary directory keeps test processes isolated.
	// The name follows the content because other worktrees may need another.
	isolatedConfigOnce.Do(func() {
		path := filepath.Join(os.TempDir(), fmt.Sprintf("graft-gittest-%08x.gitconfig", crc32.ChecksumIEEE([]byte(baseSettings))))
		if err := atomicfile.Write(path, []byte(baseSettings), 0o600); err != nil {
			isolatedConfigErr = fmt.Errorf("create isolated git config: %w", err)
			return
		}
		isolatedConfigPath = path
	})
	return isolatedConfigPath, isolatedConfigErr
}

// Run runs git in dir away from the user's and the system's git
// configuration, with a fixed author, and returns its trimmed output; a
// failure fails the test.
func Run(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	env, err := isolatedEnv()
	if err != nil {
		t.Fatalf("isolate git test environment: %v", err)
	}
	cmd.Env = append(env, "GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// IsolateTestProcess removes Git's repository-local and injected config from
// a test process before its raw git commands run.
func IsolateTestProcess() error {
	vars, err := gitroot.LocalEnvVars()
	// A test process without git on its PATH has nothing to keep away from git.
	if err != nil && !errors.Is(err, exec.ErrNotFound) {
		return fmt.Errorf("the environment of git in tests: %w", err)
	}
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if isGitTestConfig(name) || contains(vars, name) {
			if err := os.Unsetenv(name); err != nil {
				return fmt.Errorf("unset %s: %w", name, err)
			}
		}
	}
	config, err := isolatedConfig()
	if err != nil {
		return err
	}
	if err := os.Setenv("GIT_CONFIG_GLOBAL", config); err != nil {
		return fmt.Errorf("set GIT_CONFIG_GLOBAL: %w", err)
	}
	if err := os.Setenv("GIT_CONFIG_NOSYSTEM", "1"); err != nil {
		return fmt.Errorf("set GIT_CONFIG_NOSYSTEM: %w", err)
	}
	return nil
}

func isolatedEnv() ([]string, error) {
	vars, err := gitroot.LocalEnvVars()
	if err != nil {
		return nil, fmt.Errorf("the environment of git in tests: %w", err)
	}
	var env []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if !isGitTestConfig(name) && !contains(vars, name) {
			env = append(env, entry)
		}
	}
	config, err := isolatedConfig()
	if err != nil {
		return nil, err
	}
	return append(env, "GIT_CONFIG_GLOBAL="+config, "GIT_CONFIG_NOSYSTEM=1"), nil
}

func isGitTestConfig(name string) bool {
	return name == "GIT_CONFIG_GLOBAL" || name == "GIT_CONFIG_SYSTEM" || name == "GIT_CONFIG_NOSYSTEM" ||
		name == "GIT_CONFIG_PARAMETERS" || name == "GIT_CONFIG_COUNT" ||
		strings.HasPrefix(name, "GIT_CONFIG_KEY_") || strings.HasPrefix(name, "GIT_CONFIG_VALUE_")
}

func contains(values []string, value string) bool {
	return slices.Contains(values, value)
}
