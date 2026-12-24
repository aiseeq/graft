package hooks

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

// TestShimInstallsTheLatest: the install hint of a shim installs the latest
// from a checkout: graft versions are not pinned, a project's minimum
// included.
func TestShimInstallsTheLatest(t *testing.T) {
	for _, name := range Names {
		if shim := string(Shim(name)); !strings.Contains(shim, "git pull && go run . install") {
			t.Errorf("the %s shim:\n%s", name, shim)
		}
	}
}

func TestInstallGlobalIsIdempotentAndKeepsEvents(t *testing.T) {
	config := filepath.Join(t.TempDir(), "gitconfig")
	if err := gittest.WriteGlobalConfig(config, ""); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	first, err := InstallGlobal()
	if err != nil || len(first) != 4 {
		t.Fatalf("first install: changes=%v err=%v", first, err)
	}
	second, err := InstallGlobal()
	if err != nil || len(second) != 0 {
		t.Fatalf("second install: changes=%v err=%v", second, err)
	}
	if err := exec.Command("git", "config", "--global", "--add", "hook.graft-leaks.event", "pre-commit").Run(); err != nil {
		t.Fatal(err)
	}
	third, err := InstallGlobal()
	if err != nil || len(third) != 0 {
		t.Fatalf("install with another event: changes=%v err=%v", third, err)
	}
	if err := exec.Command("git", "config", "--global", "hook.graft-leaks.command", "other hook").Run(); err != nil {
		t.Fatal(err)
	}
	fourth, err := InstallGlobal()
	if err != nil || len(fourth) != 1 || !strings.Contains(fourth[0].What, `from "other hook" to "graft hook pre-push"`) {
		t.Fatalf("command replacement: changes=%v err=%v", fourth, err)
	}
	out, err := exec.Command("git", "config", "--global", "--get-all", "hook.graft-leaks.event").Output()
	if err != nil || string(out) != "pre-push\npre-commit\n" {
		t.Fatalf("events = %q, err=%v", out, err)
	}
	repo := t.TempDir()
	if err := exec.Command("git", "init", "-q", repo).Run(); err != nil {
		t.Fatal(err)
	}
	list := exec.Command("git", "hook", "list", "pre-push")
	list.Dir = repo
	out, err = list.Output()
	if err != nil || !strings.Contains(string(out), "graft-leaks") {
		t.Fatalf("git hook list pre-push = %q, err=%v", out, err)
	}
	list = exec.Command("git", "hook", "list", "pre-commit")
	list.Dir = repo
	out, err = list.Output()
	if err != nil || !strings.Contains(string(out), "graft-commit") {
		t.Fatalf("git hook list pre-commit = %q, err=%v", out, err)
	}
	if _, err := os.Stat(config); err != nil {
		t.Fatal(err)
	}
}

// TestRunsConfigHooks: git runs hooks from its config since 2.54, Git for
// Windows' version suffix included.
func TestRunsConfigHooks(t *testing.T) {
	for out, want := range map[string]bool{
		"git version 2.53.1\n":           false,
		"git version 2.54.0\n":           true,
		"git version 2.56.0.windows.1\n": true,
		"git version 3.0\n":              true,
		"git version 1.99.9\n":           false,
	} {
		if got, _, err := runsConfigHooks(out); err != nil || got != want {
			t.Errorf("%q: %v, %v; want %v", out, got, err, want)
		}
	}
	if _, _, err := runsConfigHooks("git versión dos\n"); err == nil {
		t.Error("unreadable version accepted")
	}
}

func TestPrePushActive(t *testing.T) {
	const graftFile = "#!/bin/sh\nexec graft hook pre-push \"$@\"\n"
	for _, tc := range []struct {
		name   string
		config [][]string
		file   string
		script string
		mode   os.FileMode
		want   bool
	}{
		{name: "none"},
		{name: "global config", config: [][]string{{"hook.graft-leaks.command", prePushCommand}, {"hook.graft-leaks.event", "pre-push"}}, want: true},
		{name: "beside another hook", config: [][]string{{"hook.a.command", "true"}, {"hook.a.event", "pre-push"}, {"hook.b.command", "/opt/bin/graft hook pre-push"}, {"hook.b.event", "pre-push"}}, want: true},
		{name: "disabled", config: [][]string{{"hook.graft-leaks.command", prePushCommand}, {"hook.graft-leaks.event", "pre-push"}, {"hook.graft-leaks.enabled", "false"}}},
		{name: "another event", config: [][]string{{"hook.graft-leaks.command", prePushCommand}, {"hook.graft-leaks.event", "pre-commit"}}},
		{name: "another command", config: [][]string{{"hook.a.command", "true"}, {"hook.a.event", "pre-push"}}},
		{name: "file", file: graftFile, mode: 0o755, want: true},
		{name: "file beside another config hook", config: [][]string{{"hook.a.command", "true"}, {"hook.a.event", "pre-push"}}, file: graftFile, mode: 0o755, want: true},
		{name: "file without the executable bit", file: graftFile, mode: 0o644},
		{name: "file of another tool", file: "#!/bin/sh\nexit 0\n", mode: 0o755},
		{name: "config command with exec", config: [][]string{{"hook.a.command", "exec " + prePushCommand}, {"hook.a.event", "pre-push"}}, want: true},
		{name: "config command under a condition", config: [][]string{{"hook.a.command", "test -f .checked || " + prePushCommand}, {"hook.a.event", "pre-push"}}},
		{name: "in a comment", file: "#!/bin/sh\n# graft hook pre-push \"$@\"\nexit 0\n", mode: 0o755},
		{name: "after a condition", file: "#!/bin/sh\n[ \"$1\" = upstream ] || exit 0\nexec graft hook pre-push \"$@\"\n", mode: 0o755},
		{name: "after a reader of git's input", file: "#!/bin/sh\ncat >/dev/null\nexec graft hook pre-push \"$@\"\n", mode: 0o755},
		{name: "with other arguments", file: "#!/bin/sh\nexec graft hook pre-push upstream example.com/public/a\n", mode: 0o755},
		{name: "with its refusal dropped", file: "#!/bin/sh\ngraft hook pre-push \"$@\" || true\n", mode: 0o755},
		{name: "with its exit code lost", file: "#!/bin/sh\ngraft hook pre-push \"$@\"\necho pushed\n", mode: 0o755},
		{name: "after shell options and comments", file: "#!/usr/bin/env bash\nset -euo pipefail\n\n# leaks\n\t$HOME/bin/graft hook pre-push \"$@\"\n", mode: 0o755, want: true},
		{name: "before another check", file: "#!/bin/sh\ngraft hook pre-push \"$@\" || exit 1\nmake lint\n", mode: 0o755, want: true},
		{name: "in another script", file: "#!/bin/sh\nexec sh .git/checks.sh \"$@\"\n", script: graftFile, mode: 0o755, want: true},
		{name: "in another script it runs by name", file: "#!/bin/sh\n.git/checks.sh \"$@\"\n", script: graftFile, mode: 0o755, want: true},
		{name: "in another script, after a condition", file: "#!/bin/sh\nexec sh .git/checks.sh \"$@\"\n", script: "[ \"$1\" = upstream ] || exit 0\n" + graftFile, mode: 0o755},
		{name: "in another script that is absent", file: "#!/bin/sh\nexec sh .git/checks.sh \"$@\"\n", mode: 0o755},
		{name: "a script that runs itself", file: "#!/bin/sh\nexec sh .git/checks.sh \"$@\"\n", script: "exec sh .git/checks.sh \"$@\"\n", mode: 0o755},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := filepath.Join(t.TempDir(), "gitconfig")
			if err := gittest.WriteGlobalConfig(config, ""); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GIT_CONFIG_GLOBAL", config)
			dir := t.TempDir()
			gittest.Run(t, dir, "init", "-q")
			for _, kv := range tc.config {
				if out, err := exec.Command("git", "config", "--global", "--add", kv[0], kv[1]).CombinedOutput(); err != nil {
					t.Fatalf("git config %v: %v\n%s", kv, err, out)
				}
			}
			if tc.script != "" {
				if err := os.WriteFile(filepath.Join(dir, ".git", "checks.sh"), []byte(tc.script), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if tc.file != "" {
				path := filepath.Join(dir, ".git", "hooks", "pre-push")
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(tc.file), tc.mode); err != nil {
					t.Fatal(err)
				}
			}
			repo, err := gitx.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			got, err := PrePushActive(repo)
			if err != nil || got != tc.want {
				t.Errorf("PrePushActive = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}
