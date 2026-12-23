package tasks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
)

func linkedWorktree(t *testing.T) (string, string) {
	t.Helper()
	base := t.TempDir()
	main, linked := filepath.Join(base, "projectA"), filepath.Join(base, "projectA-worktree")
	if err := os.MkdirAll(main, 0755); err != nil {
		t.Fatal(err)
	}
	gitTestCommand(t, main, "init", "-q")
	gitTestCommand(t, main, "config", "user.name", "projectA")
	gitTestCommand(t, main, "config", "user.email", "projectA@example.test")
	writeTestFile(t, filepath.Join(main, "README.md"), "sample\n")
	gitTestCommand(t, main, "add", "README.md")
	gitTestCommand(t, main, "commit", "-qm", "initial")
	gitTestCommand(t, main, "worktree", "add", "-q", "--detach", linked, "HEAD")
	return linked, main
}

func gitTestCommand(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %s: %v", strings.Join(args, " "), out, err)
	}
}

func worktreeLinkRunner(t *testing.T, linked, main string) *Runner {
	t.Helper()
	root := filepath.Join(linked, "node_modules")
	target := filepath.Join(main, "node_modules")
	if err := os.MkdirAll(target, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, root); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", filepath.Join(t.TempDir(), "home"))
	return &Runner{Root: linked, Config: &config.Config{Worktree: config.Worktree{Link: []config.WorktreeLink{{Paths: []string{"node_modules"}}}}}, remoteHeavy: &config.RemoteHeavy{Host: "hostA"}}
}

func TestWorktreeLinkHostEligibility(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *Runner, string, string)
		want  bool
	}{
		{name: "same relative target", setup: func(t *testing.T, r *Runner, _, main string) {
			writeTestFile(t, filepath.Join(main, "app", "index.js"), "ok\n")
			if err := os.Symlink("../app", filepath.Join(main, "node_modules", "packageA")); err != nil {
				t.Fatal(err)
			}
		}, want: true},
		{name: "wrong relative target", setup: func(t *testing.T, r *Runner, linked, _ string) {
			if err := os.Remove(filepath.Join(linked, "node_modules")); err != nil {
				t.Fatal(err)
			}
			outside := filepath.Join(t.TempDir(), "node_modules")
			if err := os.MkdirAll(outside, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(linked, "node_modules")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "target is not a directory", setup: func(t *testing.T, r *Runner, _, main string) {
			if err := os.Remove(filepath.Join(main, "node_modules")); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(main, "node_modules"), "file\n")
		}},
		{name: "parent is a link", setup: func(t *testing.T, r *Runner, _, main string) {
			if err := os.Remove(filepath.Join(main, "node_modules")); err != nil {
				t.Fatal(err)
			}
			actual := filepath.Join(main, "actual")
			if err := os.MkdirAll(filepath.Join(actual, "node_modules"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(actual, filepath.Join(main, "packages")); err != nil {
				t.Fatal(err)
			}
			linkedPackages := filepath.Join(r.Root, "packages")
			if err := os.MkdirAll(linkedPackages, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(main, "packages", "node_modules"), filepath.Join(linkedPackages, "node_modules")); err != nil {
				t.Fatal(err)
			}
			r.Config.Worktree.Link[0].Paths = []string{"packages/node_modules"}
		}},
		{name: "contains home", setup: func(t *testing.T, r *Runner, _, main string) {
			t.Setenv("HOME", filepath.Join(main, "node_modules"))
		}},
		{name: "overlaps step tree", setup: func(t *testing.T, r *Runner, _, main string) {
			r.Root = main
			if err := os.Remove(filepath.Join(main, "node_modules")); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(main, "packages", "node_modules"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(main, "packages", "node_modules"), filepath.Join(main, "node_modules")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "absolute package link", setup: func(t *testing.T, r *Runner, _, main string) {
			outside := filepath.Join(t.TempDir(), "packageA")
			if err := os.MkdirAll(outside, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(main, "node_modules", "packageA")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "escaping scoped package link", setup: func(t *testing.T, r *Runner, _, main string) {
			if err := os.MkdirAll(filepath.Join(main, "node_modules", "@scope"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("../../../../outside", filepath.Join(main, "node_modules", "@scope", "packageA")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "escaping differently named scope link", setup: func(t *testing.T, r *Runner, _, main string) {
			if err := os.MkdirAll(filepath.Join(main, "node_modules", "@widgets"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("../../../../outside", filepath.Join(main, "node_modules", "@widgets", "packageA")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "relative workspace link", setup: func(t *testing.T, r *Runner, _, main string) {
			writeTestFile(t, filepath.Join(main, "app", "index.js"), "ok\n")
			if err := os.Symlink("../app", filepath.Join(main, "node_modules", "packageA")); err != nil {
				t.Fatal(err)
			}
		}, want: true},
		{name: "bin links are ignored", setup: func(t *testing.T, r *Runner, _, main string) {
			if err := os.MkdirAll(filepath.Join(main, "node_modules", ".bin"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("/outside/tool", filepath.Join(main, "node_modules", ".bin", "tool")); err != nil {
				t.Fatal(err)
			}
		}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			linked, main := linkedWorktree(t)
			r := worktreeLinkRunner(t, linked, main)
			if tc.setup != nil {
				tc.setup(t, r, linked, main)
			}
			_, refusal, err := r.hostWorktreeLink(filepath.Join(r.Root, filepath.FromSlash(r.Config.Worktree.Link[0].Paths[0])))
			eligible := refusal == ""
			if err != nil && refusal == "" || eligible != tc.want {
				t.Fatalf("eligible=%v, refusal=%q, error=%v; want %v", eligible, refusal, err, tc.want)
			}
			if tc.name == "escaping differently named scope link" && !strings.Contains(refusal, "first-level node_modules link") {
				t.Fatalf("refusal=%q, want the escaped scoped link reason", refusal)
			}
			if tc.name == "escaping differently named scope link" {
				_, why, err := r.hostWorktreeLinks()
				if err != nil || !strings.Contains(why, "first-level node_modules link") {
					t.Fatalf("hostWorktreeLinks reason=%q, error=%v", why, err)
				}
			}
		})
	}
}

func TestWorktreeLinkHostWritesAreChecked(t *testing.T) {
	for _, tc := range []struct {
		name, command string
		write         bool
	}{
		{name: "target write", command: "printf x >> ", write: true},
		{name: "target cache write", command: "printf x >> ", write: false},
		{name: "target read", command: "cat ", write: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPCFirst(t)
			linked, main := linkedWorktree(t)
			if err := os.MkdirAll(filepath.Join(main, "node_modules"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(main, "node_modules"), filepath.Join(linked, "node_modules")); err != nil {
				t.Fatal(err)
			}
			relative := filepath.Join("node_modules", "packageA", "result.txt")
			targetFile := filepath.Join(main, relative)
			if tc.name == "target cache write" {
				relative = filepath.Join("node_modules", ".cache", "result.txt")
				targetFile = filepath.Join(main, relative)
			}
			if err := os.MkdirAll(filepath.Dir(targetFile), 0755); err != nil {
				t.Fatal(err)
			}
			if tc.name == "target read" {
				writeTestFile(t, targetFile, "readable\n")
			}
			cfg := &config.Config{Worktree: config.Worktree{Link: []config.WorktreeLink{{Paths: []string{"node_modules"}}}}}
			r := p.runner(cfg, io.Discard, io.Discard)
			r.Root = linked
			arg := strconv.Quote(relative)
			command := "out=" + arg + "; " + tc.command + `"$out"`
			if tc.name == "target read" {
				command += " >/dev/null"
			}
			var stderr bytes.Buffer
			r.Stderr = &stderr
			err := r.Exec(context.Background(), linked, []string{"sh", "-c", command}, true, false)
			if err != nil {
				t.Fatalf("Exec: %v\n%s", err, stderr.String())
			}
			if tc.write {
				if p.admitted != 1 || !strings.Contains(stderr.String(), "wrote files there:") || !strings.Contains(stderr.String(), targetFile) {
					t.Fatalf("write was not retried here with its target path; admitted=%d stderr=%q", p.admitted, stderr.String())
				}
				if got := readTestFile(t, targetFile); got != "xx" {
					t.Fatalf("target file=%q, want host and local writes", got)
				}
			} else if p.admitted != 0 || strings.Contains(stderr.String(), "wrote files there:") {
				t.Fatalf("non-writing/excluded step was retried here; admitted=%d stderr=%q", p.admitted, stderr.String())
			}
		})
	}
}

func TestWorktreeLinkEnvListKeepsStepHere(t *testing.T) {
	for _, scope := range []string{"task", "process"} {
		t.Run(scope, func(t *testing.T) {
			linked, main := linkedWorktree(t)
			r := worktreeLinkRunner(t, linked, main)
			task := &config.Task{Run: []config.Step{{Argv: []string{"npm", "test"}}}}
			badList := filepath.Join(t.TempDir(), "private-list")
			if scope == "task" {
				task.Env = map[string]string{pcTreesEnv: badList}
			} else {
				t.Setenv(pcTreesEnv, badList)
			}
			if why := r.hostStepHere(task.Run[0], linked, nil, task); !strings.Contains(why, pcTreesEnv) {
				t.Fatalf("reason=%q, want %s", why, pcTreesEnv)
			}
			if _, err := os.Stat(badList); !os.IsNotExist(err) {
				t.Fatalf("the caller's list was accessed: %v", err)
			}
		})
	}
}

func TestGlintWorktreeLinkEnvListKeepsStepHere(t *testing.T) {
	linked, main := linkedWorktree(t)
	r := worktreeLinkRunner(t, linked, main)
	task := &config.Task{Run: []config.Step{{Argv: []string{"glint", "check", "."}}}, Env: map[string]string{pcTreesEnv: "synthetic-list"}}
	why, err := r.glintPackagesHere(task)
	if err != nil || !strings.Contains(why, pcTreesEnv) {
		t.Fatalf("glintPackagesHere=%q, error=%v; want the caller's list preserved", why, err)
	}
}

func TestHostWorktreeLinkGuardAndCacheFiles(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing-target")
	var stderr strings.Builder
	cmd := exec.Command("sh", "-c", hostWorktreeLinksScript, "graft-worktree-links", "1", missing, "true")
	cmd.Stderr = &stderr
	if err := cmd.Run(); err == nil || !strings.Contains(stderr.String(), "\x1egraft-glint-input:") {
		t.Fatalf("guard error=%v, stderr=%q", err, stderr.String())
	}

	linked, main := linkedWorktree(t)
	r := worktreeLinkRunner(t, linked, main)
	cachePath := filepath.Join(main, "node_modules", "packageA", "index.js")
	writeTestFile(t, cachePath, "cached-content\n")
	task := &config.Task{Cache: &config.TaskCache{Files: []string{"node_modules/packageA/index.js"}}}
	if why := r.cacheFilesHere(task); why != "" {
		t.Fatalf("cacheFilesHere=%q", why)
	}
	words := r.hostFileWords(task, exec.Command("true"))
	want := sha256.Sum256([]byte("cached-content\n"))
	if !strings.Contains(strings.Join(words, " "), hex.EncodeToString(want[:])) {
		t.Fatalf("host file words do not include target SHA: %q", words)
	}
}

func TestLinksInTree(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	for _, dir := range []string{"web", "packages"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(root, "away")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, target string
		want         bool
	}{
		{"inside", "../packages", true},
		{"nowhere inside", "packages", true},
		{"absolute", filepath.Join(root, "packages"), false},
		{"outside", "../../elsewhere", false},
		{"through a link that leaves", "../away", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link := filepath.Join(root, "web", tc.name)
			if err := os.Symlink(tc.target, link); err != nil {
				t.Fatal(err)
			}
			if got, err := linksInTree(root, link); err != nil || got != tc.want {
				t.Fatalf("linksInTree = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}
