package tasks

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
)

// Give the tree its own parent, so discovery above it is under test control.
// The synthetic worker excludes the same root entries as a normal transfer.
func glintSnapshot(t *testing.T) *pcFirst {
	t.Helper()
	p := newPCFirst(t)
	root := filepath.Join(t.TempDir(), "projectA")
	if err := os.Rename(p.root, root); err != nil {
		t.Fatal(err)
	}
	p.root = root
	script := strings.Replace(readTestFile(t, p.snapshotRun), `cd "$snapshot"`, `cd "$snapshot"
rm -rf out pc-out`, 1)
	writeTestFile(t, p.snapshotRun, script)
	setPCFirstRemoteRun(t, []string{"bash", p.snapshotRun, "--tree", "{root}", "--"})
	writeTestFile(t, filepath.Join(root, "pkg/a.go"), "package projectA\n")
	return p
}

func glintLink(t *testing.T, root, name, target string) {
	t.Helper()
	if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
		t.Fatal(err)
	}
}

func checkGlintPlacement(t *testing.T, p *pcFirst, argv []string, remote bool) {
	t.Helper()
	run := func(local bool) string {
		var out, log bytes.Buffer
		r := p.runner(&config.Config{}, &out, &log)
		r.LocalOnly = local
		if err := r.Exec(t.Context(), p.root, argv, true, false); err != nil {
			t.Fatalf("local=%v: %v, %s", local, err, log.String())
		}
		return out.String()
	}
	want := run(true)
	got := run(false)
	if want == "" || got != want || (p.callCount(t) == 1) != remote || p.admitted+p.callCount(t) != 2 {
		t.Fatalf("host calls=%d, admissions=%d, auto=%q local=%q, want remote=%v", p.callCount(t), p.admitted, got, want, remote)
	}
}

func TestGlintCopyExcluded(t *testing.T) {
	for _, name := range []string{".git", "out", "pc-out"} {
		t.Run(name, func(t *testing.T) {
			p := glintSnapshot(t)
			writeTestFile(t, filepath.Join(p.root, name, "inputs/a.go"), "package projectA\n")
			dir := "./" + name + "/inputs"
			if name == ".git" {
				glintLink(t, p.root, "alias", ".git/inputs")
				dir = "./alias"
			}
			tool := recordedGlint(t, "#!/bin/sh\ncat \"${2%/...}/a.go\"\n")
			checkGlintPlacement(t, p, []string{tool, "check", dir + "/..."}, false)
		})
	}
}

func TestGlintCopyDependencies(t *testing.T) {
	for _, name := range []string{"source", "other directory", "replace", "workspace", "workspace replace", "parent workspace"} {
		t.Run(name, func(t *testing.T) {
			p := glintSnapshot(t)
			writeTestFile(t, filepath.Join(p.root, "../lib/go.mod"), "module example.org/lib\n\ngo 1.26\n")
			writeTestFile(t, filepath.Join(p.root, "../lib/lib.go"), "package lib\n")
			input := "../lib/lib.go"
			switch name {
			case "source":
				glintLink(t, p.root, "pkg/lib.go", "../../lib/lib.go")
				input = "pkg/lib.go"
			case "other directory":
				glintLink(t, p.root, "dependency", "../lib")
				input = "dependency/lib.go"
			case "replace":
				writeTestFile(t, filepath.Join(p.root, "go.mod"), "module projectA\n\ngo 1.26\nrequire example.org/lib v0.0.0\nreplace example.org/lib => ../lib\n")
				writeTestFile(t, filepath.Join(p.root, "pkg/a.go"), "package projectA\nimport _ \"example.org/lib\"\n")
			case "workspace":
				writeTestFile(t, filepath.Join(p.root, "go.work"), "go 1.26\nuse (\n .\n ../lib\n)\n")
			case "workspace replace":
				writeTestFile(t, filepath.Join(p.root, "go.work"), "go 1.26\nuse .\nreplace example.org/lib => ../lib\n")
			case "parent workspace":
				writeTestFile(t, filepath.Join(p.root, "../go.work"), "go 1.26\nuse ./projectA\n")
			}
			tool := recordedGlint(t, "#!/bin/sh\ncat "+input+"\n")
			checkGlintPlacement(t, p, []string{tool, "check", "./pkg/..."}, false)
		})
	}
}

func TestGlintCopyConfig(t *testing.T) {
	for _, name := range []string{"link", "parent", "parent without dot", "extends", "excluded base"} {
		t.Run(name, func(t *testing.T) {
			p := glintSnapshot(t)
			path := "../base.yaml"
			switch name {
			case "link":
				glintLink(t, p.root, ".glint.yaml", path)
				path = ".glint.yaml"
			case "parent":
				path = "../.glint.yaml"
			case "parent without dot":
				path = "../glint.yaml"
			case "extends", "excluded base":
				if name == "excluded base" {
					path = ".git/base.yaml"
				}
				writeTestFile(t, filepath.Join(p.root, ".glint.yaml"), "extends: configs/common.yaml\n")
				writeTestFile(t, filepath.Join(p.root, "configs/common.yaml"), "extends: ../"+path+"\n")
			}
			writeTestFile(t, filepath.Join(p.root, path), "settings: {output: json}\n")
			tool := recordedGlint(t, "#!/bin/sh\ncat "+path+" 2>/dev/null || echo console\n")
			checkGlintPlacement(t, p, []string{tool, "check", "./pkg/..."}, false)
		})
	}
}

func TestGlintCopyGlobalFlags(t *testing.T) {
	p := glintSnapshot(t)
	recordedGlint(t, "#!/bin/sh\necho installed\n")
	bin := t.TempDir()
	writeTestFile(t, filepath.Join(bin, "glint"), "#!/bin/sh\necho shadow\n")
	writeTestFile(t, p.snapshotRun, "export PATH='"+bin+"':$PATH\n"+readTestFile(t, p.snapshotRun))
	checkGlintPlacement(t, p, []string{"glint", "-C", "..", "check", "."}, false)
}

func TestGlintCopyPortable(t *testing.T) {
	for _, args := range [][]string{{"..."}, {"-ojson", "."}} {
		t.Run(args[0], func(t *testing.T) {
			p := glintSnapshot(t)
			recordedGlint(t, "#!/bin/sh\nprintf '%s\\n' \"$@\"\ncat pkg/alias.go\n")
			glintLink(t, p.root, "pkg/alias.go", "a.go")
			writeTestFile(t, filepath.Join(p.root, ".glint.yaml"), "extends: configs/base.yaml\n")
			writeTestFile(t, filepath.Join(p.root, "configs/base.yaml"), "settings: {output: json}\n")
			writeTestFile(t, filepath.Join(p.root, "go.work"), "go 1.26\nuse .\n")
			checkGlintPlacement(t, p, append([]string{"glint", "check"}, args...), true)
		})
	}
}

func TestGlintCopyGitExcludes(t *testing.T) {
	for _, withGit := range []bool{false, true} {
		p := glintSnapshot(t)
		if withGit {
			setPCFirstRunGit(t, p)
		}
		writeTestFile(t, filepath.Join(p.root, ".git/info/exclude"), "pkg/a.go\n")
		tool := recordedGlint(t, "#!/bin/sh\ncat .git/info/exclude 2>/dev/null || echo missing\n")
		checkGlintPlacement(t, p, []string{tool, "check", "."}, withGit)
	}
}

func TestGlintCopyGitIndex(t *testing.T) {
	for _, withGit := range []bool{false, true} {
		p := glintSnapshot(t)
		if withGit {
			setPCFirstRunGit(t, p)
		}
		writeTestFile(t, filepath.Join(p.root, "bin/main.go"), "package main\n")
		writeTestFile(t, filepath.Join(p.root, ".git/index"), "bin/main.go\n")
		tool := recordedGlint(t, "#!/bin/sh\ncat .git/index 2>/dev/null || echo skipped\n")
		checkGlintPlacement(t, p, []string{tool, "check", "..."}, withGit)
	}
}

func TestGlintCopyWorkspaceOff(t *testing.T) {
	p := glintSnapshot(t)
	t.Setenv("GOWORK", "off")
	writeTestFile(t, p.snapshotRun, "unset GOWORK\n"+readTestFile(t, p.snapshotRun))
	writeTestFile(t, filepath.Join(p.root, "go.work"), "go 1.26\nuse .\n")
	tool := recordedGlint(t, "#!/bin/sh\necho \"${GOWORK:-auto}\"\n")
	checkGlintPlacement(t, p, []string{tool, "check", "./..."}, true)
}

func TestGlintCopyAbsolutePackage(t *testing.T) {
	p := glintSnapshot(t)
	tool := recordedGlint(t, "#!/bin/sh\necho \"$2\"\n")
	checkGlintPlacement(t, p, []string{tool, "check", filepath.Join(p.root, "pkg")}, false)
}

func TestGlintCopyExtraInputs(t *testing.T) {
	for _, tc := range []struct{ name, file, data string }{
		{"rule file", ".glint.yaml", "categories: {patterns: {rules: {model-not-approved: {settings: {approved_file: ../approved}}}}}\n"},
		{"skip list", "glint.yaml", "settings: {skip_dirs: [vendor]}\n"},
		{"typecheck", "tsconfig.json", `{"extends":"../tsconfig.json"}`},
		{"script", "package.json", `{"scripts":{"check":"tsc -p ../base.json"}}`},
		{"nested replace", "lib/go.mod", "module example.org/lib\nreplace example.org/project => ../../project\n"},
		{"cycle", ".glint.yaml", "extends: .glint.yaml\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := glintSnapshot(t)
			writeTestFile(t, filepath.Join(p.root, tc.file), tc.data)
			tool := recordedGlint(t, "#!/bin/sh\necho projectA\n")
			checkGlintPlacement(t, p, []string{tool, "check", "./pkg/..."}, false)
		})
	}
}
