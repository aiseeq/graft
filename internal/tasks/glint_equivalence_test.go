package tasks

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
)

func TestGlintExternalInputs(t *testing.T) {
	for _, name := range []string{"user_config", "host_config", "host_goenv", "host_goenv_off", "workspace_link", "goenv", "git_link", "markdown", "markdown_encoded", "markdown_balanced", "markdown_git_link", "markdown_code_text", "markdown_linked_document", "markdown_code_block", "markdown_linked_root", "markdown_unlisted", "parent_config", "config_link", "gowork_off", "goenv_gowork_off", "worktree", "worktree_git_link", "clean"} {
		t.Run(name, func(t *testing.T) {
			p := newPCFirst(t)
			root := filepath.Join(t.TempDir(), "projectA")
			if err := os.Rename(p.root, root); err != nil {
				t.Fatal(err)
			}
			p.root = root
			file := func(path, data string) { writeTestFile(t, filepath.Join(root, path), data) }
			setPCFirstRemoteRun(t, []string{"bash", p.snapshotRun, "--tree", "{root}", "--"})
			file("ok.go", "package projectA\nconst OK = 1\n")
			t.Setenv("GOWORK", "off")
			t.Setenv("GOENV", "off")
			t.Setenv("GOPROXY", "off")
			tool, err := exec.LookPath("glint")
			if err != nil {
				t.Skip("glint unavailable")
			}
			data, err := os.ReadFile(tool)
			if err != nil {
				t.Fatal(err)
			}
			if err := recordHostCopy("hostA", tool, fmt.Sprintf("%x", sha256.Sum256(data))); err != nil {
				t.Fatal(err)
			}
			rule := "md-broken-link"
			switch name {
			case "user_config":
				dir := t.TempDir()
				writeTestFile(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "glint/config.yaml"), "tickets_dir: "+dir+"\n")
				writeTestFile(t, filepath.Join(dir, "20260101-0100-HIGH-sample.md"), "Статус: отклонён\n")
				file("action.yaml", "#nolint:never-assigned-func-var // glint#sample\n")
				rule = "exception-ticket-closed"
				writeTestFile(t, p.snapshotRun, "export XDG_CONFIG_HOME='"+t.TempDir()+"'\n"+readTestFile(t, p.snapshotRun))
			case "host_config":
				hostConfig := t.TempDir()
				tickets := t.TempDir()
				writeTestFile(t, filepath.Join(hostConfig, "glint/config.yaml"), "tickets_dir: "+tickets+"\n")
				writeTestFile(t, filepath.Join(tickets, "20260101-0100-HIGH-sample.md"), "Статус: отклонён\n")
				file("action.yaml", "#nolint:never-assigned-func-var // glint#sample\n")
				rule = "exception-ticket-closed"
				writeTestFile(t, p.snapshotRun, "export XDG_CONFIG_HOME='"+hostConfig+"'\n"+readTestFile(t, p.snapshotRun))
			case "host_goenv", "host_goenv_off":
				if name == "host_goenv" {
					t.Setenv("GOWORK", "")
				}
				hostGoenv := filepath.Join(t.TempDir(), "goenv")
				writeTestFile(t, hostGoenv, "GOWORK="+filepath.Join(t.TempDir(), "missing.work")+"\n")
				rule = "never-assigned-func-var"
				writeTestFile(t, p.snapshotRun, "export GOWORK= GOENV='"+hostGoenv+"'\n"+readTestFile(t, p.snapshotRun))
			case "workspace_link":
				rule = "never-assigned-func-var"
				t.Setenv("GOWORK", "auto")
				file("go.work", "go 1.26\nuse (\n .\n ./alias\n)\n")
				file("src/sub/go.mod", "module example.org/sub\n\ngo 1.26\nreplace example.org/lib => ../../projectA-lib\n")
				if err := os.Symlink("src/sub", filepath.Join(root, "alias")); err != nil {
					t.Fatal(err)
				}
				for _, d := range []string{"projectA-lib", "../projectA-lib"} {
					file(d+"/go.mod", "module example.org/lib\n\ngo 1.26\n")
				}
				file("../projectA-lib/lib.go", "package lib\nconst A=1\n")
				file("go.mod", "module projectA\n\ngo 1.26\nrequire example.org/lib v0.0.0\n")
				file("ok.go", "package projectA\nimport \"example.org/lib\"\nconst OK=lib.A\n")
			case "gowork_off", "goenv_gowork_off":
				// Go and glint ignore go.work under GOWORK=off, so a module
				// outside the copy is no input.
				rule = "never-assigned-func-var"
				file("go.work", "go 1.26\nuse (\n .\n ../projectA-lib\n)\n")
				file("../projectA-lib/go.mod", "module example.org/lib\n\ngo 1.26\n")
				file("go.mod", "module projectA\n\ngo 1.26\n")
				if name == "goenv_gowork_off" {
					// The last line of a name counts for Go.
					file("../goenv", "GOWORK=auto\nGOWORK=off\n")
					t.Setenv("GOENV", filepath.Join(root, "../goenv"))
					t.Setenv("GOWORK", "")
				}
			case "worktree", "worktree_git_link":
				// A linked worktree has a .git file, not a directory.
				rule = "never-assigned-func-var"
				git := func(args ...string) {
					if out, err := exec.Command("git", append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@example.org"}, args...)...).CombinedOutput(); err != nil {
						t.Fatalf("git %v: %s: %v", args, out, err)
					}
				}
				git("add", ".")
				git("commit", "-qm", "init")
				wt := filepath.Join(filepath.Dir(root), "projectA-wt")
				git("worktree", "add", "-q", wt)
				if name == "worktree_git_link" {
					// The common excludes are a link outside the copy.
					file("../projectA-exclude", "pkg/a.go\n")
					if err := os.Remove(filepath.Join(root, ".git/info/exclude")); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink("../../../projectA-exclude", filepath.Join(root, ".git/info/exclude")); err != nil {
						t.Fatal(err)
					}
				}
				root, p.root = wt, wt
			case "goenv":
				rule = "never-assigned-func-var"
				file("../external.work", "go 1.26\nuse ./missing\n")
				file("../goenv", "GOWORK="+filepath.Join(root, "../external.work")+"\n")
				t.Setenv("GOENV", filepath.Join(root, "../goenv"))
				t.Setenv("GOWORK", "")
				writeTestFile(t, p.snapshotRun, "export GOENV=off\n"+readTestFile(t, p.snapshotRun))
			case "git_link":
				setPCFirstRunGit(t, p)
				writeTestFile(t, filepath.Join(filepath.Dir(p.run), "run-git.sh"), "exec bash '"+p.snapshotRun+"' --with-git \"$@\"\n")
				file("../projectA-exclude", "pkg/a.go\n")
				if err := os.Remove(filepath.Join(root, ".git/info/exclude")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("../../../projectA-exclude", filepath.Join(root, ".git/info/exclude")); err != nil {
					t.Fatal(err)
				}
				file("pkg/a.go", "package projectA\n")
				file(".glint.yaml", "settings:\n  fail_on: low\n")
				rule = "empty-go-file"
			case "markdown_git_link":
				if err := os.Symlink(".git/info/exclude", filepath.Join(root, "ignore-link")); err != nil {
					t.Fatal(err)
				}
				file("README.md", "[ignore](ignore-link)\n")
				file(".glint.yaml", "settings:\n  fail_on: low\n")
			case "markdown", "markdown_encoded", "markdown_balanced":
				file("../projectA-notes.md", "Notes\n")
				link := "../projectA-notes.md"
				if name == "markdown_encoded" {
					link = "%2e%2e/projectA-notes.md"
				}
				if name == "markdown_balanced" {
					file("dir(x)/keep", "x\n")
					link = "dir(x)/../../projectA-notes.md"
				}
				file("README.md", "[notes]("+link+")\n")
				file(".glint.yaml", "settings:\n  fail_on: low\n")
			case "markdown_code_text":
				file("../projectA-notes.md", "Notes\n")
				file("README.md", "[`a[0]`](../projectA-notes.md)\n")
				file(".glint.yaml", "settings:\n  fail_on: low\n")
			case "markdown_linked_document":
				// The document itself is outside the copy; it has no links.
				file("../projectA-notes.md", "Notes\n")
				if err := os.Symlink("../projectA-notes.md", filepath.Join(root, "NOTES.md")); err != nil {
					t.Fatal(err)
				}
			case "markdown_code_block":
				file("README.md", "```\n[notes](../projectA-notes.md)\n```\n")
				file(".glint.yaml", "settings:\n  fail_on: low\n")
			case "markdown_linked_root":
				file("docs/notes.md", "Notes\n")
				file("README.md", "[notes](docs/notes.md) [root](/docs/notes.md)\n")
				link := filepath.Join(t.TempDir(), "projectA")
				if err := os.Symlink(root, link); err != nil {
					t.Fatal(err)
				}
				root, p.root = link, link
			case "parent_config":
				// glint takes the configuration above the tree, which the copy
				// does not have, and with it leaves README.md out.
				file("../.glint.yaml", "settings:\n  exclude: [\"**/*.md\"]\n")
				file("../projectA-notes.md", "Notes\n")
				file("README.md", "[notes](../projectA-notes.md)\n")
			case "config_link":
				file("../projectA-glint.yaml", "settings:\n  exclude: [\"**/*.md\"]\n")
				file("../projectA-notes.md", "Notes\n")
				file("README.md", "[notes](../projectA-notes.md)\n")
				if err := os.Symlink("../projectA-glint.yaml", filepath.Join(root, ".glint.yaml")); err != nil {
					t.Fatal(err)
				}
			case "markdown_unlisted":
				// A glint without md-links cannot say what the links name.
				file("README.md", "Notes\n")
				old := filepath.Join(t.TempDir(), "glint")
				body := "#!/bin/sh\n[ \"$1\" = md-links ] && { echo 'unknown command' >&2; exit 1; }\nexec '" + tool + "' \"$@\"\n"
				writeTestFile(t, old, body)
				t.Setenv("PATH", filepath.Dir(old)+string(os.PathListSeparator)+os.Getenv("PATH"))
				if err := recordHostCopy("hostA", old, fmt.Sprintf("%x", sha256.Sum256([]byte(body)))); err != nil {
					t.Fatal(err)
				}
			}
			run := func(local bool) (string, bool, string) {
				var out, log bytes.Buffer
				r := p.runner(&config.Config{}, &out, &log)
				r.LocalOnly = local
				r.retryingHostGit = name == "git_link"
				err := r.Exec(t.Context(), root, []string{"glint", "check", "--no-cache", "--no-color", "-r", rule, "."}, true, false)
				return out.String(), err != nil, log.String()
			}
			local, localErr, localLog := run(true)
			remote, remoteErr, remoteLog := run(false)
			wantCalls := 0
			// user_config: the configuration goes with the step, but this
			// host does not have it where its glint looks, so the wrapper hands
			// the step back.
			if name == "clean" || name == "markdown_code_block" || name == "markdown_linked_root" || name == "gowork_off" || name == "goenv_gowork_off" || name == "worktree" || name == "user_config" || name == "host_config" || name == "host_goenv" || name == "host_goenv_off" {
				wantCalls = 1
			}
			if p.callCount(t) != wantCalls || local != remote || localErr != remoteErr || (name == "user_config" || name == "host_config" || name == "host_goenv") && p.admitted != 2 {
				t.Errorf("host calls=%d local=(%q,%v) auto=(%q,%v)\nlocal log=%s\nauto log=%s", p.callCount(t), local, localErr, remote, remoteErr, localLog, remoteLog)
			}
			if name == "markdown_unlisted" && !strings.Contains(remoteLog, "unknown command") {
				t.Errorf("the log does not say why glint listed no links:\n%s", remoteLog)
			}
		})
	}
}

// The host copy has no out and pc-out directories, so glint there reads no
// document in them: a link of such a document keeps nothing here.
func TestGlintLinksOfAnOmittedDocumentDoNotCount(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	tool := filepath.Join(bin, "glint")
	t.Setenv("GOENV", "off")
	t.Setenv("GOWORK", "off")
	writeTestFile(t, filepath.Join(root, ".git/info/exclude"), "")
	writeTestFile(t, filepath.Join(root, "README.md"), "Notes\n")
	task := &config.Task{Env: map[string]string{"XDG_CONFIG_HOME": t.TempDir()}, Run: []config.Step{{Argv: []string{tool, "check", "."}}}}
	for document, local := range map[string]bool{"README.md": true, "out/report.md": false, "pc-out/report.md": false} {
		writeTestFile(t, tool, fmt.Sprintf("#!/bin/sh\necho '[{\"document\":%q,\"line\":1,\"target\":%q}]'\n",
			filepath.Join(root, document), filepath.Join(filepath.Dir(root), "projectA-notes.md")))
		if why := (&Runner{Root: root}).glintExternalInputs(task); (why != "") != local {
			t.Errorf("%s: %q, want the step to stay here: %v", document, why, local)
		}
	}
}

// The host copy has no .git, out and pc-out directories: a file that is a link
// into one of them is not there.
func TestGlintInputLinkedToAnOmittedDirectoryStaysHere(t *testing.T) {
	tool := filepath.Join(t.TempDir(), "glint")
	writeTestFile(t, tool, "#!/bin/sh\necho '[]'\n")
	t.Setenv("GOENV", "off")
	t.Setenv("GOWORK", "off")
	task := &config.Task{Env: map[string]string{"XDG_CONFIG_HOME": t.TempDir()}, Run: []config.Step{{Argv: []string{tool, "check", "."}}}}
	for _, link := range []string{".glint.yaml", "glint.yaml", "NOTES.md"} {
		for dir, local := range map[string]bool{"out": true, "pc-out": true, ".git": true, "shared": false} {
			root := t.TempDir()
			writeTestFile(t, filepath.Join(root, ".git/info/exclude"), "")
			writeTestFile(t, filepath.Join(root, dir, "target"), "")
			if err := os.Symlink(filepath.Join(dir, "target"), filepath.Join(root, link)); err != nil {
				t.Fatal(err)
			}
			if why := (&Runner{Root: root}).glintExternalInputs(task); (why != "") != local {
				t.Errorf("%s linked into %s: %q, want the step to stay here: %v", link, dir, why, local)
			}
		}
	}
}

func TestGlintHostInputMarkerChunks(t *testing.T) {
	var output bytes.Buffer
	w := &hostWrites{dst: &output, detectGlint: true}
	for _, b := range []byte("before\n" + hostGlintInputMarker + "host config\nafter\n") {
		if _, err := w.Write([]byte{b}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.flush(); err != nil {
		t.Fatal(err)
	}
	if w.glintInput != "host config" || output.String() != "before\nafter\n" {
		t.Fatalf("input=%q output=%q", w.glintInput, output.String())
	}
}

func TestGlintTaskConfigOverride(t *testing.T) {
	cfg := t.TempDir()
	writeTestFile(t, filepath.Join(cfg, "glint", "config.yaml"), "tickets_dir: /missing\n")
	r := &Runner{Root: t.TempDir()}
	task := &config.Task{Env: map[string]string{"XDG_CONFIG_HOME": cfg}, Run: []config.Step{{Argv: []string{"glint", "check", "."}}}}
	if in, why := r.glintUserInputs(task); why != "" || in.dir != filepath.Join(cfg, "glint") || in.tickets != "/missing" || in.present {
		t.Fatalf("task's glint user config: %+v, %q", in, why)
	}
	writeTestFile(t, filepath.Join(cfg, "glint", "config.yaml"), "tickets_dir: missing\n")
	if got := r.glintExternalInputs(task); got == "" {
		t.Fatal("task's glint user config with a relative tickets_dir did not keep the check here")
	}
}

func TestGlintHostConfigReturnsOnlyCurrentTaskStep(t *testing.T) {
	p := newPCFirst(t)
	setPCFirstRemoteRun(t, []string{"bash", p.snapshotRun, "--tree", "{root}", "--"})
	hostConfig := t.TempDir()
	writeTestFile(t, filepath.Join(hostConfig, "glint/config.yaml"), "tickets_dir: /missing\n")
	writeTestFile(t, p.snapshotRun, "export XDG_CONFIG_HOME='"+hostConfig+"'\n"+readTestFile(t, p.snapshotRun))
	bin := t.TempDir()
	tool := filepath.Join(bin, "glint")
	body := []byte("#!/bin/sh\nprintf 'GLINT\\n'\n")
	writeTestFile(t, tool, string(body))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GOENV", "off")
	t.Setenv("GOWORK", "off")
	if err := recordHostCopy("hostA", tool, fmt.Sprintf("%x", sha256.Sum256(body))); err != nil {
		t.Fatal(err)
	}
	remote := true
	cfg := &config.Config{Tasks: map[string]*config.Task{"lint": {Heavy: true, Remote: &remote, Run: []config.Step{
		{Argv: []string{"printf", "FIRST\\n"}},
		{Argv: []string{"glint", "check", "."}},
	}}}}
	var out, log bytes.Buffer
	r := p.runner(cfg, &out, &log)
	if err := r.Run(t.Context(), "lint", nil); err != nil {
		t.Fatalf("run: %v\n%s", err, log.String())
	}
	if out.String() != "FIRST\nGLINT\n" || p.callCount(t) != 2 || p.admitted != 1 {
		t.Fatalf("output=%q host calls=%d local admissions=%d\n%s", out.String(), p.callCount(t), p.admitted, log.String())
	}
}

func TestGlintWorkOffTakesTheLastGOENVLine(t *testing.T) {
	goenv := filepath.Join(t.TempDir(), "env")
	env := func(name string) string { return map[string]string{"GOENV": goenv}[name] }
	for text, want := range map[string]bool{"GOWORK=off\nGOWORK=auto\n": false, "GOWORK=auto\nGOWORK=off\n": true} {
		writeTestFile(t, goenv, text)
		if off, why := glintWorkOff(env, ""); off != want || why != "" {
			t.Errorf("%q: off %v, %q", text, off, why)
		}
	}
}
