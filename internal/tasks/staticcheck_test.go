package tasks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
)

func staticcheckRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.org"}, args...)...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/test\n\ngo 1.22\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package test\nfunc f() {\n _ = 1\n}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git("init", "-q", "-b", "main")
	git("add", "-A")
	git("commit", "-qm", "base")
	writeStaticcheckVersionForTest(t, root, ".", "staticcheck test-version")
	return root
}

func fakeStaticcheck(t *testing.T, report string, exitCode int) string {
	return fakeStaticcheckOutput(t, report, "", exitCode)
}

func fakeStaticcheckOutput(t *testing.T, report, stderr string, exitCode int) string {
	t.Helper()
	bin := t.TempDir()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nif [ \"$1\" = -version ]; then echo 'staticcheck test-version'; exit 0; fi\nprintf '%s\\n' '" + report + "'\n"
	if stderr != "" {
		script += "printf '%s\\n' '" + stderr + "' >&2\n"
	}
	script += "exit " + strconv.Itoa(exitCode) + "\n"
	if err := os.WriteFile(filepath.Join(bin, "staticcheck"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexec '"+gitPath+"' \"$@\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return bin
}

func TestStaticcheckPureRenameDoesNotMarkLinesChanged(t *testing.T) {
	root := staticcheckRepo(t)
	cmd := exec.Command("git", "-C", root, "mv", "--", "a.go", "renamed.go")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git mv: %v\n%s", err, out)
	}
	fakeStaticcheck(t, `{"code":"SA4006","message":"old finding","location":{"file":"renamed.go","line":3}}`, 1)
	var out bytes.Buffer
	r := &Runner{Root: root, Config: &config.Config{}, Stdout: &out}
	if err := r.checkStaticcheck(context.Background(), "."); err != nil {
		t.Fatalf("pure rename must not make old finding new: %v; %q", err, out.String())
	}
}

func TestStaticcheckReportsChangedSAAndBuildFailureTogether(t *testing.T) {
	root := staticcheckRepo(t)
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package test\nfunc f() {\n _ = 2\n}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	report := `{"code":"SA4006","message":"changed finding","location":{"file":"a.go","line":3}}` + "\n" +
		`{"code":"compile","message":"undefined: missingName","location":{"file":"broken.go","line":1}}`
	fakeStaticcheckOutput(t, report, "compiler stderr detail", 1)
	var out bytes.Buffer
	r := &Runner{Root: root, Config: &config.Config{}, Stdout: &out}
	err := r.checkStaticcheck(context.Background(), ".")
	if err == nil {
		t.Fatal("mixed SA and compile diagnostics must fail")
	}
	for _, want := range []string{"a.go:3: SA4006", "broken.go:1: compile undefined: missingName", "compiler stderr detail"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output missing %q: %s", want, out.String())
		}
	}
}

func TestStaticcheckFailureOmitsUnchangedSA(t *testing.T) {
	root := staticcheckRepo(t)
	oldFile := filepath.Join(root, "old.go")
	if err := os.WriteFile(oldFile, []byte("package test\nfunc old() {\n _ = 1\n}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git := exec.Command("git", "-C", root, "-c", "user.name=t", "-c", "user.email=t@example.org", "add", "--", "old.go")
	if out, err := git.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	git = exec.Command("git", "-C", root, "-c", "user.name=t", "-c", "user.email=t@example.org", "commit", "-qm", "add old finding file")
	if out, err := git.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package test\nfunc f() {\n _ = 2\n}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	report := `{"code":"SA4006","message":"new finding","location":{"file":"a.go","line":3}}` + "\n" +
		`{"code":"SA4006","message":"old finding","location":{"file":"old.go","line":3}}`
	fakeStaticcheck(t, report, 1)
	var out bytes.Buffer
	r := &Runner{Root: root, Config: &config.Config{}, Stdout: &out}
	if err := r.checkStaticcheck(context.Background(), "."); err == nil {
		t.Fatal("changed SA finding must fail")
	}
	if !strings.Contains(out.String(), "a.go:3: SA4006 new finding") || strings.Contains(out.String(), "old.go:3: SA4006") {
		t.Fatalf("output must show only the changed SA finding: %q", out.String())
	}
}

func TestStaticcheckChangedLinesGate(t *testing.T) {
	for _, tc := range []struct {
		name, file, code string
		line             int
		changed          bool
		exitCode         int
		wantFail         bool
	}{
		{"changed SA", "a.go", "SA4006", 3, true, 1, true},
		{"unchanged line", "a.go", "SA4006", 1, true, 1, false},
		{"unchanged file", "other.go", "SA4006", 1, true, 1, false},
		{"non SA at exit zero", "a.go", "QF1001", 3, true, 0, false},
		{"compile error", "a.go", "compile", 3, true, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := staticcheckRepo(t)
			if tc.changed {
				if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package test\nfunc f() {\n _ = 2\n}\n"), 0644); err != nil {
					t.Fatal(err)
				}
			}
			loc := tc.file
			report := `{"code":"` + tc.code + `","message":"undefined name","location":{"file":"` + loc + `","line":` + strconv.Itoa(tc.line) + `}}`
			fakeStaticcheck(t, report, tc.exitCode)
			var out bytes.Buffer
			r := &Runner{Root: root, Config: &config.Config{}, Stdout: &out}
			err := r.checkStaticcheck(context.Background(), ".")
			if (err != nil) != tc.wantFail {
				t.Fatalf("error = %v, output %q", err, out.String())
			}
			if tc.wantFail && tc.code == "SA4006" && !strings.Contains(out.String(), "a.go:3: SA4006") {
				t.Fatalf("missing diagnostic: %v; %q", err, out.String())
			}
			if tc.code == "compile" && (err == nil || !strings.Contains(out.String(), "compile undefined name")) {
				t.Fatalf("compile failure was not reported: %v; %q", err, out.String())
			}
		})
	}
}

func TestStaticcheckChangedPathsWithSpacesAndUnicode(t *testing.T) {
	for _, file := range []string{"has space.go", "тест.go"} {
		t.Run(file, func(t *testing.T) {
			root := staticcheckRepo(t)
			name := filepath.Join(root, file)
			base := []byte("package test\nfunc f() {\n _ = 1\n}\n")
			if err := os.WriteFile(name, base, 0644); err != nil {
				t.Fatal(err)
			}
			git := exec.Command("git", "-C", root, "-c", "user.name=t", "-c", "user.email=t@example.org", "add", "--", file)
			if out, err := git.CombinedOutput(); err != nil {
				t.Fatalf("git add: %v\n%s", err, out)
			}
			git = exec.Command("git", "-C", root, "-c", "user.name=t", "-c", "user.email=t@example.org", "commit", "-qm", "add named file")
			if out, err := git.CombinedOutput(); err != nil {
				t.Fatalf("git commit: %v\n%s", err, out)
			}
			if err := os.WriteFile(name, []byte("package test\nfunc f() {\n _ = 2\n}\n"), 0644); err != nil {
				t.Fatal(err)
			}
			fakeStaticcheck(t, `{"code":"SA4006","message":"changed","location":{"file":"`+file+`","line":3}}`, 1)
			var out bytes.Buffer
			r := &Runner{Root: root, Config: &config.Config{}, Stdout: &out}
			if err := r.checkStaticcheck(context.Background(), "."); err == nil || !strings.Contains(out.String(), file+":3: SA4006") {
				t.Fatalf("diagnostic for %q not matched: %v; %q", file, err, out.String())
			}
		})
	}
}

func TestStaticcheckFromModuleDirectoryIncludesUntrackedFile(t *testing.T) {
	root := staticcheckRepo(t)
	mod := filepath.Join(root, "mod")
	if err := os.MkdirAll(mod, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mod, "go.mod"), []byte("module example.com/mod\n\ngo 1.22\n"), 0644); err != nil {
		t.Fatal(err)
	}
	newFile := filepath.Join(mod, "new_test.go")
	if err := os.WriteFile(newFile, []byte("package mod\nfunc f() {\n _ = 2\n}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	fakeStaticcheck(t, `{"code":"SA4006","message":"new file","location":{"file":"new_test.go","line":3}}`, 1)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(mod); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(cwd) })
	var out bytes.Buffer
	r := &Runner{Root: root, Config: &config.Config{}, Stdout: &out}
	if err := r.checkStaticcheck(context.Background(), "mod"); err == nil || !strings.Contains(out.String(), "mod/new_test.go:3: SA4006") {
		t.Fatalf("untracked module file was not included from subdirectory: %v; %q", err, out.String())
	}
}

func TestStaticcheckRealBinary(t *testing.T) {
	if _, err := exec.LookPath("staticcheck"); err != nil {
		t.Skip("staticcheck is not installed")
	}
	root := staticcheckRepo(t)
	writeStaticcheckVersionForTest(t, root, ".", installedStaticcheckVersion(t))
	r := &Runner{Root: root, Config: &config.Config{}}
	if err := r.checkStaticcheck(context.Background(), "."); err != nil {
		t.Fatal(err)
	}
}

func TestStaticcheckNarrowedRunMatchesFullRun(t *testing.T) {
	if _, err := exec.LookPath("staticcheck"); err != nil {
		t.Skipf("staticcheck is not in PATH: %v", err)
	}
	actualVersion := installedStaticcheckVersion(t)
	tests := []struct {
		name        string
		before      map[string]string
		after       map[string]string
		wantFinding string
	}{
		{
			name:        "changed package SA",
			before:      map[string]string{"p/p.go": "package p\nfunc f() { var n int; _ = n }\n"},
			after:       map[string]string{"p/p.go": "package p\nfunc f() { var n int; n = n }\n"},
			wantFinding: "SA4018",
		},
		{
			name: "unchanged importer SA",
			before: map[string]string{
				"dep/p.go":      "package dep\nfunc Value() int { return 1 }\n",
				"consumer/q.go": "package consumer\nimport \"example.com/projecta/dep\"\nfunc f() { var n int; n = n; _ = dep.Value() }\n",
			},
			after: map[string]string{"dep/p.go": "package dep\n// changed dependency\nfunc Value() int { return 1 }\n"},
		},
		{
			name: "cross-package deprecation fact",
			before: map[string]string{
				"dep/p.go":      "package dep\nfunc Old() {}\nfunc New() {}\n",
				"consumer/q.go": "package consumer\nimport \"example.com/projecta/dep\"\nfunc f() { dep.New() }\n",
			},
			after: map[string]string{
				"dep/p.go":      "package dep\n// Deprecated: use New instead.\nfunc Old() {}\nfunc New() {}\n",
				"consumer/q.go": "package consumer\nimport \"example.com/projecta/dep\"\nfunc f() { dep.Old() }\n",
			},
			wantFinding: "SA1019",
		},
		{
			name:        "changed external test",
			before:      map[string]string{"p/p.go": "package p\nfunc F() {}\n", "p/p_test.go": "package p_test\nimport \"testing\"\nfunc TestP(t *testing.T) { _ = 1 }\n"},
			after:       map[string]string{"p/p_test.go": "package p_test\nimport \"testing\"\nfunc TestP(t *testing.T) { var n int; n = n }\n"},
			wantFinding: "SA4018",
		},
		{
			name: "inactive build-tagged file",
			before: map[string]string{
				"p/p.go":        "package p\nfunc F() {}\n",
				"p/disabled.go": "//go:build disabled\n\npackage p\nfunc disabled() { var n int; _ = n }\n",
			},
			after: map[string]string{"p/disabled.go": "//go:build disabled\n\npackage p\nfunc disabled() { var n int; n = n }\n"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Keep one package outside the changed set, with a stable SA finding,
			// so every case proves the real staticcheck invocation is narrowed.
			tc.before["untouched/untouched.go"] = "package untouched\nfunc f() { var n int; n = n }\n"
			root := staticcheckEquivalenceRepo(t, tc.before, tc.after)
			writeStaticcheckVersionForTest(t, root, ".", actualVersion)
			var narrowedOut, fullOut, narrowedErrOut, fullErrOut bytes.Buffer
			r := &Runner{Root: root, Config: &config.Config{}, Stdout: &narrowedOut, Stderr: &narrowedErrOut}
			if tc.name == "unchanged importer SA" {
				raw, _, _ := r.runStaticcheck(context.Background(), ".", true, nil)
				if !staticcheckRawHasFinding(raw, "consumer/q.go", "SA4018") {
					t.Fatalf("full raw output did not contain importer SA: %s", raw)
				}
			}
			narrowedErr := r.checkStaticcheck(context.Background(), ".")
			assertStaticcheckNarrowedNotice(t, narrowedErrOut.String())
			r.Stdout, r.Stderr = &fullOut, &fullErrOut
			fullErr := r.checkStaticcheckMode(context.Background(), ".", true)
			if narrowedOut.String() != fullOut.String() || errorText(narrowedErr) != errorText(fullErr) {
				t.Fatalf("narrowed result (%q, %v) differs from full result (%q, %v); notices: narrow=%q full=%q", narrowedOut.String(), narrowedErr, fullOut.String(), fullErr, narrowedErrOut.String(), fullErrOut.String())
			}
			if tc.wantFinding != "" {
				if narrowedErr == nil || !strings.Contains(narrowedOut.String(), tc.wantFinding) {
					t.Fatalf("expected %s finding in both runs; narrowed output=%q err=%v", tc.wantFinding, narrowedOut.String(), narrowedErr)
				}
			} else if narrowedErr != nil || narrowedOut.Len() != 0 {
				t.Fatalf("unchanged or inactive finding must not fail: output=%q err=%v", narrowedOut.String(), narrowedErr)
			}
		})
	}
}

func staticcheckRawHasFinding(output []byte, suffix, code string) bool {
	for line := range bytes.SplitSeq(output, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		diagnostic, err := decodeStaticcheckDiagnostic(line)
		if err == nil && diagnostic.Code == code && strings.HasSuffix(filepath.ToSlash(diagnostic.Location.File), suffix) {
			return true
		}
	}
	return false
}

func TestStaticcheckConfigChangeUsesFullPass(t *testing.T) {
	if _, err := exec.LookPath("staticcheck"); err != nil {
		t.Skipf("staticcheck is not in PATH: %v", err)
	}
	before := map[string]string{
		"a/a.go":                 "package a\nfunc F() {}\n",
		"b/b.go":                 "package b\nfunc F() {}\n",
		"b/staticcheck.conf":     "checks = [\"SA*\"]\n",
		"untouched/untouched.go": "package untouched\nfunc f() { var n int; n = n }\n",
	}
	after := map[string]string{"b/staticcheck.conf": "checks = [\n"}
	root := staticcheckEquivalenceRepo(t, before, after)
	writeStaticcheckVersionForTest(t, root, ".", installedStaticcheckVersion(t))
	var narrowedOut, fullOut, narrowedErrOut, fullErrOut bytes.Buffer
	r := &Runner{Root: root, Config: &config.Config{}, Stdout: &narrowedOut, Stderr: &narrowedErrOut}
	narrowedErr := r.checkStaticcheck(context.Background(), ".")
	r.Stdout, r.Stderr = &fullOut, &fullErrOut
	fullErr := r.checkStaticcheckMode(context.Background(), ".", true)
	if narrowedOut.String() != fullOut.String() || errorText(narrowedErr) != errorText(fullErr) {
		t.Fatalf("narrowed result (%q, %v) differs from full result (%q, %v)", narrowedOut.String(), narrowedErr, fullOut.String(), fullErr)
	}
	if narrowedErr == nil || !strings.Contains(narrowedErrOut.String(), "full pass") || !strings.Contains(narrowedErrOut.String(), "staticcheck.conf changed") {
		t.Fatalf("changed config did not trigger a failing full pass: err=%v notice=%q", narrowedErr, narrowedErrOut.String())
	}
}

func assertStaticcheckNarrowedNotice(t *testing.T, notice string) {
	t.Helper()
	for _, prefix := range []string{"graft: staticcheck narrowed (", "graft: staticcheck skipped ("} {
		if _, after, ok := strings.Cut(notice, prefix); ok {
			var selected, total int
			if _, err := fmt.Sscanf(after, "%d of %d packages", &selected, &total); err != nil {
				t.Fatalf("could not parse package count from %q: %v", notice, err)
			}
			if selected >= total {
				t.Fatalf("run was not narrowed: %q", notice)
			}
			return
		}
	}
	t.Fatalf("missing narrowed or skipped package count: %q", notice)
}

func TestStaticcheckConfigChangeForcesFullPass(t *testing.T) {
	root := staticcheckRepo(t)
	for name, content := range map[string]string{
		"b/b.go":             "package b\nfunc F() {}\n",
		"b/staticcheck.conf": "checks = [\"SA*\"]\n",
	} {
		file := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@example.org"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("add", "--", "b")
	git("commit", "-qm", "PROJ-123 add package configuration")
	if err := os.WriteFile(filepath.Join(root, "b", "staticcheck.conf"), []byte("checks = [\n"), 0644); err != nil {
		t.Fatal(err)
	}

	argsFile := filepath.Join(t.TempDir(), "args")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "staticcheck"), []byte("#!/bin/sh\nif [ \"$1\" = -version ]; then echo 'staticcheck test-version'; exit 0; fi\nprintf '%s\\n' \"$@\" > '"+argsFile+"'\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexec '"+gitPath+"' \"$@\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var stderr bytes.Buffer
	if err := (&Runner{Root: root, Config: &config.Config{}, Stderr: &stderr}).checkStaticcheck(context.Background(), "."); err != nil {
		t.Fatal(err)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("staticcheck was skipped for a changed config: %v; notice=%q", err, stderr.String())
	}
	if !strings.Contains(string(args), "./...") || !strings.Contains(stderr.String(), "staticcheck.conf changed") {
		t.Fatalf("args=%q notice=%q; want full pass for changed staticcheck.conf", args, stderr.String())
	}
}

func TestStaticcheckConfigFingerprintIsSharedAcrossWorktrees(t *testing.T) {
	root := staticcheckRepo(t)
	worktree := filepath.Join(t.TempDir(), "other")
	cmd := exec.Command("git", "-C", root, "worktree", "add", "-q", "-b", "other", worktree)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("adding worktree: %v: %s", err, out)
	}
	configFile := filepath.Join(worktree, "staticcheck.conf")
	if err := os.WriteFile(configFile, []byte("checks = [\"SA1000\"]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command("git", "-C", worktree, "add", "staticcheck.conf")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("staging config: %v: %s", err, out)
	}
	cmd = exec.Command("git", "-C", worktree, "-c", "user.name=t", "-c", "user.email=t@example.org", "commit", "-qm", "PROJ-123 configure staticcheck")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("committing config: %v: %s", err, out)
	}
	first := staticcheckRecordedForTest(t, root, ".", "staticcheck test-version")
	second := staticcheckRecordedForTest(t, worktree, ".", "staticcheck test-version")
	if first == second {
		t.Fatal("different HEAD staticcheck.conf contents produced the same pass fingerprint")
	}
	path1 := staticcheckVersionRecordForTest(t, root, ".")
	path2, err := (&Runner{Root: worktree, Config: &config.Config{}}).staticcheckVersionRecordPath(context.Background(), ".")
	if err != nil {
		t.Fatal(err)
	}
	if path1 != path2 {
		t.Fatalf("worktrees do not share a version record path: %q != %q", path1, path2)
	}
}

func TestStaticcheckNestedModuleFingerprintIncludesParentConfig(t *testing.T) {
	root := t.TempDir()
	writeFilesForStaticcheckTest(t, root, map[string]string{
		"go.mod":           "module example.org/project\n\ngo 1.22\n",
		"staticcheck.conf": "checks = [\"SA1000\"]\n",
		"sub/go.mod":       "module example.org/project/sub\n\ngo 1.22\n",
		"sub/a.go":         "package sub\nfunc F() {}\n",
	})
	gitStaticcheckTest(t, root, "init", "-q", "-b", "main")
	gitStaticcheckTest(t, root, "add", "-A")
	gitStaticcheckTest(t, root, "commit", "-qm", "base")
	other := filepath.Join(t.TempDir(), "other")
	gitStaticcheckTest(t, root, "worktree", "add", "-q", "-b", "other", other)
	writeFilesForStaticcheckTest(t, other, map[string]string{"staticcheck.conf": "checks = [\"SA1019\"]\n"})
	gitStaticcheckTest(t, other, "add", "staticcheck.conf")
	gitStaticcheckTest(t, other, "commit", "-qm", "change parent config")
	first, err := (&Runner{Root: root, Config: &config.Config{}}).staticcheckPassFingerprint(context.Background(), "sub")
	if err != nil {
		t.Fatal(err)
	}
	second, err := (&Runner{Root: other, Config: &config.Config{}}).staticcheckPassFingerprint(context.Background(), "sub")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("a config above the nested module did not change its pass key")
	}
}

func TestStaticcheckPassKeyIgnoresSchedulingFlagsAndTracksTags(t *testing.T) {
	root := staticcheckRepo(t)
	r := &Runner{Root: root, Config: &config.Config{}}
	fingerprint := func(flags string) string {
		t.Helper()
		t.Setenv("GOFLAGS", flags)
		got, err := r.staticcheckPassFingerprint(context.Background(), ".")
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	base := fingerprint("")
	if got := fingerprint("-p=4 -modcacherw"); got != base {
		t.Fatal("scheduling and cache-write flags changed the staticcheck pass key")
	}
	if got := fingerprint("-tags=integration"); got == base {
		t.Fatal("changing build tags did not change the staticcheck pass key")
	}
	for _, same := range [][2]string{
		{"-tags=other -tags=integration", "-tags=integration"}, // go takes the last
		{"--tags=integration", "-tags=integration"},
		{"-race -race=false", ""},
		{"-race=1", "-race"},
	} {
		if one, two := fingerprint(same[0]), fingerprint(same[1]); one != two {
			t.Errorf("GOFLAGS=%q and %q select the same files, keys %s and %s", same[0], same[1], one, two)
		}
	}
	for _, flags := range []string{"-race", "-msan", "-asan"} {
		if got := fingerprint(flags); got == base {
			t.Errorf("GOFLAGS=%s sets a build tag, the pass key is the same", flags)
		}
	}
}

// A full pass with -race has not seen the files built without it: it does not
// stand for the plain full pass, which finds that a change broke one of them.
func TestStaticcheckPassWithRaceDoesNotStandForPlain(t *testing.T) {
	if _, err := exec.LookPath("staticcheck"); err != nil {
		t.Skip("staticcheck is not in PATH")
	}
	root := staticcheckRepo(t)
	writeFilesForStaticcheckTest(t, root, map[string]string{
		"a.go":     "package test\n\nfunc F() {}\n",
		"q/q.go":   "package q\n",
		"q/off.go": "//go:build !race\n\npackage q\n\nimport \"example.com/test\"\n\nfunc G() { test.F() }\n",
	})
	gitStaticcheckTest(t, root, "add", "-A")
	gitStaticcheckTest(t, root, "commit", "-qm", "files")
	writeFilesForStaticcheckTest(t, root, map[string]string{"a.go": "package test\n\nfunc H() {}\n"})
	check := func(flags string) (string, error) {
		t.Setenv("GOFLAGS", flags)
		var out bytes.Buffer
		err := (&Runner{Root: root, Config: &config.Config{}, Stdout: &out, Stderr: &out}).checkStaticcheck(t.Context(), ".")
		return out.String(), err
	}
	if out, err := check("-race"); err != nil {
		t.Fatalf("with -race the broken file is not built: %v\n%s", err, out)
	}
	if out, err := check(""); err == nil || !strings.Contains(out, "q/off.go") {
		t.Fatalf("the broken file is not found after a pass with -race: %v\n%s", err, out)
	}
}

// go_vet.env adds to the caller's GOFLAGS, as in the go vet step: replacing
// them would build the packages staticcheck reads a second time.
func TestStaticcheckKeepsTheCallersGoFlags(t *testing.T) {
	root := staticcheckRepo(t)
	t.Setenv("GOFLAGS", "-gcflags=all=-dwarf=false")
	r := &Runner{Root: root, Config: &config.Config{GoVet: config.GoVet{Env: map[string]string{"GOFLAGS": "-tags=integration"}}}}
	env, err := r.goVetEnv(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got := lookupEnvValue(env, "GOFLAGS"); got != "-gcflags=all=-dwarf=false -tags=integration" {
		t.Fatalf("GOFLAGS = %q, want the caller's before those of go_vet.env", got)
	}
}

func TestStaticcheckPassKeyTracksGoAnalysisEnvironment(t *testing.T) {
	root := staticcheckRepo(t)
	baseRunner := &Runner{Root: root, Config: &config.Config{}}
	base, err := baseRunner.staticcheckPassFingerprint(context.Background(), ".")
	if err != nil {
		t.Fatal(err)
	}
	var baseKey staticcheckPassKey
	if err := json.Unmarshal([]byte(base), &baseKey); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, key, value string
	}{
		{name: "GOOS", key: "GOOS", value: "darwin"},
		{name: "GOARCH", key: "GOARCH", value: "arm64"},
		{name: "CGO_ENABLED", key: "CGO_ENABLED", value: "0"},
		{name: "GOEXPERIMENT", key: "GOEXPERIMENT", value: "loopvar"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &Runner{Root: root, Config: &config.Config{GoVet: config.GoVet{Env: map[string]string{tc.key: tc.value}}}}
			got, err := r.staticcheckPassFingerprint(context.Background(), ".")
			if err != nil {
				t.Fatal(err)
			}
			if got == base {
				t.Fatalf("changing %s did not change the staticcheck pass key", tc.key)
			}
			var gotKey staticcheckPassKey
			if err := json.Unmarshal([]byte(got), &gotKey); err != nil {
				t.Fatal(err)
			}
			var baseValue, gotValue string
			switch tc.key {
			case "GOOS":
				baseValue, gotValue = baseKey.GOOS, gotKey.GOOS
			case "GOARCH":
				baseValue, gotValue = baseKey.GOARCH, gotKey.GOARCH
			case "CGO_ENABLED":
				baseValue, gotValue = baseKey.CGOEnabled, gotKey.CGOEnabled
			case "GOEXPERIMENT":
				baseValue, gotValue = baseKey.GoExperiment, gotKey.GoExperiment
			}
			if baseValue == gotValue || gotValue != tc.value {
				t.Fatalf("%s key value = %q, base %q; want %q", tc.key, gotValue, baseValue, tc.value)
			}
		})
	}
}

func TestStaticcheckPassKeyControlsSharedWorktreePasses(t *testing.T) {
	root := staticcheckRepo(t)
	writeFilesForStaticcheckTest(t, root, map[string]string{
		"b/b.go":           "package b\nfunc G() int { return 2 }\n",
		"staticcheck.conf": "checks = [\"SA*\"]\n",
	})
	gitStaticcheckTest(t, root, "add", "-A")
	gitStaticcheckTest(t, root, "commit", "-qm", "add config and second package")
	versionFile := staticcheckVersionRecordForTest(t, root, ".")
	if err := os.Remove(versionFile); err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(t.TempDir(), "other")
	gitStaticcheckTest(t, root, "worktree", "add", "-q", "-b", "other", worktree)
	argsLog := filepath.Join(t.TempDir(), "staticcheck-args")
	bin := installLoggingStaticcheck(t, argsLog, "")
	goPath, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	goEnvVersion := filepath.Join(t.TempDir(), "go-version")
	if err := os.WriteFile(goEnvVersion, []byte("first\n"), 0644); err != nil {
		t.Fatal(err)
	}
	installGoVersionWrapper(t, bin, goPath, goEnvVersion)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var notice bytes.Buffer
	r := &Runner{Root: root, Config: &config.Config{}, Stderr: &notice}
	writeFilesForStaticcheckTest(t, root, map[string]string{"a.go": "package test\nfunc f() { _ = 2 }\n"})
	if err := r.checkStaticcheck(context.Background(), "."); err != nil || !strings.Contains(notice.String(), "full pass") {
		t.Fatalf("initial full pass: notice=%q err=%v", notice.String(), err)
	}

	writeFilesForStaticcheckTest(t, worktree, map[string]string{"a.go": "package test\nfunc f() { _ = 3 }\n"})
	notice.Reset()
	if err := (&Runner{Root: worktree, Config: &config.Config{}, Stderr: &notice}).checkStaticcheck(context.Background(), "."); err != nil || !strings.Contains(notice.String(), "narrowed") {
		t.Fatalf("same config set in second worktree should narrow: notice=%q err=%v", notice.String(), err)
	}

	writeFilesForStaticcheckTest(t, worktree, map[string]string{"staticcheck.conf": "checks = [\"SA1000\"]\n"})
	gitStaticcheckTest(t, worktree, "add", "staticcheck.conf")
	gitStaticcheckTest(t, worktree, "commit", "-qm", "change existing config contents")
	notice.Reset()
	if err := (&Runner{Root: worktree, Config: &config.Config{}, Stderr: &notice}).checkStaticcheck(context.Background(), "."); err != nil || !strings.Contains(notice.String(), "full pass") || !strings.Contains(notice.String(), "staticcheck.conf changed") {
		t.Fatalf("changed contents at same config path should force full pass: notice=%q err=%v", notice.String(), err)
	}

	if err := os.WriteFile(goEnvVersion, []byte("second\n"), 0644); err != nil {
		t.Fatal(err)
	}
	notice.Reset()
	if err := (&Runner{Root: worktree, Config: &config.Config{}, Stderr: &notice}).checkStaticcheck(context.Background(), "."); err != nil || !strings.Contains(notice.String(), "full pass") || !strings.Contains(notice.String(), "Go toolchain") {
		t.Fatalf("changed Go version should force full pass: notice=%q err=%v", notice.String(), err)
	}
	args, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(args), "./...\n") < 3 {
		t.Fatalf("expected full analysis calls in the first tree, changed-config tree, and changed-Go tree; args=%q", args)
	}
}

func TestStaticcheckDoesNotRecordWorktreeConfigAsCommittedConfig(t *testing.T) {
	root := staticcheckRepo(t)
	writeFilesForStaticcheckTest(t, root, map[string]string{"staticcheck.conf": "checks = [\n"})
	gitStaticcheckTest(t, root, "add", "staticcheck.conf")
	gitStaticcheckTest(t, root, "commit", "-qm", "add invalid config")
	writeFilesForStaticcheckTest(t, root, map[string]string{
		"staticcheck.conf": "checks = [\"SA*\"]\n",
		"a.go":             "package test\nfunc f() { _ = 2 }\n",
	})
	argsLog := filepath.Join(t.TempDir(), "staticcheck-args")
	bin := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = -version ]; then echo 'staticcheck test-version'; exit 0; fi\nprintf '%s\\n' \"$*\" >> '" + argsLog + "'\nif grep -Fx 'checks = [' '" + filepath.Join(root, "staticcheck.conf") + "' >/dev/null; then echo 'invalid config' >&2; exit 2; fi\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "staticcheck"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	versionFile := staticcheckVersionRecordForTest(t, root, ".")
	if err := os.Remove(versionFile); err != nil {
		t.Fatal(err)
	}
	var notice bytes.Buffer
	if err := (&Runner{Root: root, Config: &config.Config{}, Stdout: &bytes.Buffer{}, Stderr: &notice}).checkStaticcheck(context.Background(), "."); err != nil || !strings.Contains(notice.String(), "full pass") {
		t.Fatalf("valid worktree config should get a full pass: notice=%q err=%v", notice.String(), err)
	}
	if _, err := os.Stat(versionFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("full pass with configChanged recorded an uncommitted configuration: err=%v", err)
	}
	writeFilesForStaticcheckTest(t, root, map[string]string{
		"staticcheck.conf": "checks = [\n",
		"a.go":             "package test\nfunc f() { _ = 3 }\n",
	})
	notice.Reset()
	err := (&Runner{Root: root, Config: &config.Config{}, Stdout: &bytes.Buffer{}, Stderr: &notice}).checkStaticcheck(context.Background(), ".")
	if err == nil || !strings.Contains(notice.String(), "full pass") {
		t.Fatalf("reverting the config edit must not narrow using an unvalidated record: notice=%q err=%v", notice.String(), err)
	}
	args, readErr := os.ReadFile(argsLog)
	if readErr != nil || !strings.Contains(string(args), "./...\n") {
		t.Fatalf("expected full pass after reverting config edit, args=%q err=%v", args, readErr)
	}
}

func TestStaticcheckExitOneRecordsOnlyCleanFindings(t *testing.T) {
	for _, tc := range []struct {
		name, report, stderr string
		wantRecord           bool
	}{
		{name: "SA finding", report: `{"code":"SA4006","message":"finding","location":{"file":"a.go","line":2}}`, wantRecord: true},
		{name: "stderr", report: `{"code":"SA4006","message":"finding","location":{"file":"a.go","line":2}}`, stderr: "runner failed"},
		{name: "non-SA diagnostic", report: `{"code":"compile","message":"compile failed","location":{"file":"a.go","line":2}}`},
		{name: "no diagnostic", wantRecord: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := staticcheckRepo(t)
			writeFilesForStaticcheckTest(t, root, map[string]string{"a.go": "package test\nfunc f() { _ = 2 }\n"})
			bin := installLoggingStaticcheck(t, filepath.Join(t.TempDir(), "args"), tc.report, tc.stderr, "1")
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			record := staticcheckVersionRecordForTest(t, root, ".")
			if err := os.Remove(record); err != nil {
				t.Fatal(err)
			}
			err := (&Runner{Root: root, Config: &config.Config{}, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}).checkStaticcheck(context.Background(), ".")
			if tc.wantRecord && !errors.Is(err, errStaticcheckFindings) {
				t.Fatalf("findings exit 1 error = %v; want findings sentinel", err)
			}
			if !tc.wantRecord && err == nil {
				t.Fatal("exit 1 with a runner or compile error unexpectedly passed")
			}
			_, readErr := os.Stat(record)
			if tc.wantRecord && readErr != nil || !tc.wantRecord && !errors.Is(readErr, os.ErrNotExist) {
				t.Fatalf("record existence does not match complete findings pass: want=%v err=%v", tc.wantRecord, readErr)
			}
		})
	}
}

func TestStaticcheckExitOneDoesNotRecordMixedFindingAndDiagnostic(t *testing.T) {
	for _, tc := range []struct {
		name, diagnostic string
	}{
		{name: "compile", diagnostic: `{"code":"compile","message":"compile failed","location":{"file":"a.go","line":1}}`},
		{name: "config", diagnostic: `{"code":"config","message":"invalid configuration","location":{"file":"staticcheck.conf","line":1}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := staticcheckRepo(t)
			writeFilesForStaticcheckTest(t, root, map[string]string{"a.go": "package test\nfunc f() {\n _ = 2\n}\n"})
			report := `{"code":"SA4006","message":"finding","location":{"file":"a.go","line":3}}` + "\n" + tc.diagnostic
			bin := installLoggingStaticcheck(t, filepath.Join(t.TempDir(), "args"), report, "", "1")
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			record := staticcheckVersionRecordForTest(t, root, ".")
			if err := os.Remove(record); err != nil {
				t.Fatal(err)
			}
			err := (&Runner{Root: root, Config: &config.Config{}, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}).checkStaticcheck(context.Background(), ".")
			if err == nil {
				t.Fatal("exit 1 with a finding and a non-SA diagnostic unexpectedly passed")
			}
			if errors.Is(err, errStaticcheckFindings) {
				t.Fatalf("mixed findings and diagnostic were classified as findings only: %v", err)
			}
			if _, statErr := os.Stat(record); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("mixed findings and diagnostic recorded a complete pass: stat err=%v", statErr)
			}
		})
	}
}

func TestStaticcheckFullPassReasonNamesChangedKeyPart(t *testing.T) {
	base := staticcheckPassKey{GoVersion: "go1", GOOS: "linux", GOARCH: "amd64", CGOEnabled: "1", ConfigHash: "same"}
	encode := func(version string, key staticcheckPassKey) string {
		t.Helper()
		data, err := json.Marshal(key)
		if err != nil {
			t.Fatal(err)
		}
		return version + "\npass:" + string(data)
	}
	cases := []struct {
		name, want string
		old, new   string
	}{
		{name: "staticcheck version", want: "staticcheck version changed", old: encode("v1", base), new: encode("v2", base)},
		{name: "config", want: "staticcheck.conf changed", old: encode("v1", base), new: encode("v1", staticcheckPassKey{GoVersion: "go1", GOOS: "linux", GOARCH: "amd64", CGOEnabled: "1", ConfigHash: "other"})},
		{name: "Go toolchain", want: "Go toolchain or target changed", old: encode("v1", base), new: encode("v1", staticcheckPassKey{GoVersion: "go2", GOOS: "linux", GOARCH: "amd64", CGOEnabled: "1", ConfigHash: "same"})},
		{name: "build tags", want: "Go build tags changed", old: encode("v1", base), new: encode("v1", staticcheckPassKey{GoVersion: "go1", GOOS: "linux", GOARCH: "amd64", CGOEnabled: "1", BuildTags: "integration", ConfigHash: "same"})},
		{name: "record format", want: "staticcheck record format changed", old: "v1", new: encode("v1", base)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := staticcheckPassChangeReason(tc.old, tc.new); got != tc.want {
				t.Fatalf("change reason = %q, want %q", got, tc.want)
			}
		})
	}
}

func writeFilesForStaticcheckTest(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		file := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func gitStaticcheckTest(t *testing.T, root string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@example.org"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func installLoggingStaticcheck(t *testing.T, argsLog, report string, rest ...string) string {
	t.Helper()
	stderr, exitCode := "", "0"
	if len(rest) > 0 {
		stderr = rest[0]
	}
	if len(rest) > 1 {
		exitCode = rest[1]
	}
	bin := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = -version ]; then echo 'staticcheck test-version'; exit 0; fi\nprintf '%s\\n' \"$*\" >> '" + argsLog + "'\n"
	if report != "" {
		script += "printf '%s\\n' '" + report + "'\n"
	}
	if stderr != "" {
		script += "printf '%s\\n' '" + stderr + "' >&2\n"
	}
	script += "exit " + exitCode + "\n"
	if err := os.WriteFile(filepath.Join(bin, "staticcheck"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func installGoVersionWrapper(t *testing.T, bin, goPath, versionFile string) {
	t.Helper()
	script := "#!/bin/sh\nif [ \"$1\" = env ] && [ \"$2\" = -json ]; then\n  output=$( '" + goPath + "' \"$@\" ) || exit $?\n  version=$(cat '" + versionFile + "')\n  printf '%s\\n' \"$output\" | sed 's/\"GOVERSION\": \"[^\"]*\"/\"GOVERSION\": \"'\"$version\"'\"/'\n  exit 0\nfi\nexec '" + goPath + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
}

func TestStaticcheckInvalidConfigPathDoesNotRetryTrimpath(t *testing.T) {
	if _, err := exec.LookPath("staticcheck"); err != nil {
		t.Skipf("staticcheck is not in PATH: %v", err)
	}
	root := staticcheckEquivalenceRepo(t, map[string]string{
		"a/a.go":             "package a\nfunc F() {}\n",
		"b/b.go":             "package b\nfunc F() {}\n",
		"b/staticcheck.conf": "checks = [\n",
	}, map[string]string{"a/a.go": "package a\nfunc F() { _ = 1 }\n"})
	writeStaticcheckVersionForTest(t, root, ".", "staticcheck old")
	var out, notice bytes.Buffer
	err := (&Runner{Root: root, Config: &config.Config{}, Stdout: &out, Stderr: &notice}).checkStaticcheck(context.Background(), ".")
	if err == nil {
		t.Fatal("invalid config unexpectedly passed")
	}
	combined := out.String() + notice.String()
	if !strings.Contains(combined, "staticcheck.conf:1") && !strings.Contains(combined, "b/staticcheck.conf:1") {
		t.Fatalf("config error did not show file and line: stdout=%q stderr=%q err=%v", out.String(), notice.String(), err)
	}
	if strings.Contains(notice.String(), staticcheckRerunNotice) || strings.Contains(notice.String(), staticcheckRerunUntranslatedError) {
		t.Fatalf("config path incorrectly triggered trimpath retry: %q", notice.String())
	}
}

func TestStaticcheckVersionProbeRunsWithNoChangedPackages(t *testing.T) {
	for _, tc := range []struct{ name, probe string }{
		{name: "command failure", probe: "echo probe-failed >&2; exit 1"},
		{name: "empty output", probe: "exit 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := staticcheckRepo(t)
			bin := t.TempDir()
			script := "#!/bin/sh\nif [ \"$1\" = -version ]; then " + tc.probe + "; fi\nexit 0\n"
			if err := os.WriteFile(filepath.Join(bin, "staticcheck"), []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			err := (&Runner{Root: root, Config: &config.Config{}}).checkStaticcheck(context.Background(), ".")
			if err == nil || !strings.Contains(err.Error(), "staticcheck -version") {
				t.Fatalf("version probe failure = %v; want a clear -version error", err)
			}
		})
	}
}

func TestStaticcheckVersionChangeForcesFullPassAndRecordsVersion(t *testing.T) {
	for _, tc := range []struct {
		name, recorded string
		wantFull       bool
	}{
		{name: "no record", wantFull: true},
		{name: "different version", recorded: "staticcheck old-version", wantFull: true},
		{name: "same version", recorded: "staticcheck test-version", wantFull: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := staticcheckRepo(t)
			if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package test\nfunc f() {\n _ = 2\n}\n"), 0644); err != nil {
				t.Fatal(err)
			}
			version := "staticcheck test-version"
			versionFile := staticcheckVersionRecordForTest(t, root, ".")
			if tc.recorded != "" {
				recorded := tc.recorded
				if recorded == "staticcheck test-version" {
					recorded = staticcheckRecordedForTest(t, root, ".", recorded)
				}
				if err := os.WriteFile(versionFile, []byte(recorded+"\n"), 0644); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Remove(versionFile); err != nil {
				t.Fatal(err)
			}
			argsFile := filepath.Join(t.TempDir(), "args")
			bin := t.TempDir()
			script := "#!/bin/sh\nif [ \"$1\" = -version ]; then echo '" + version + "'; exit 0; fi\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\n"
			if tc.wantFull {
				script += "case \" $* \" in *' ./... '*) echo 'staticcheck.conf: invalid config' >&2; exit 2;; esac\n"
			}
			script += "exit 0\n"
			if err := os.WriteFile(filepath.Join(bin, "staticcheck"), []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			var stderr bytes.Buffer
			var stdout bytes.Buffer
			err := (&Runner{Root: root, Config: &config.Config{}, Stdout: &stdout, Stderr: &stderr}).checkStaticcheck(context.Background(), ".")
			args, readErr := os.ReadFile(argsFile)
			if readErr != nil {
				t.Fatalf("staticcheck analysis did not run: %v", readErr)
			}
			if tc.wantFull {
				if err == nil || !strings.Contains(string(args), "./...") || !strings.Contains(stdout.String(), "invalid config") {
					t.Fatalf("version change should run full pass and report config error: args=%q err=%v stdout=%q notice=%q", args, err, stdout.String(), stderr.String())
				}
				wantReason := "no full pass recorded for this staticcheck pass key"
				if tc.recorded != "" {
					wantReason = "staticcheck record format changed"
				}
				if !strings.Contains(stderr.String(), wantReason) {
					t.Fatalf("full pass reason missing %q: %q", wantReason, stderr.String())
				}
				gotVersion, readErr := os.ReadFile(versionFile)
				if tc.recorded == "" && !errors.Is(readErr, os.ErrNotExist) || tc.recorded != "" && (readErr != nil || strings.TrimSpace(string(gotVersion)) != tc.recorded) {
					t.Fatalf("failed full pass changed version record to %q, err=%v", gotVersion, readErr)
				}
			} else if err != nil || strings.Contains(string(args), "./...") {
				t.Fatalf("same version should narrow: args=%q err=%v notice=%q", args, err, stderr.String())
			}
		})
	}
}

func TestStaticcheckSuccessfulFullPassRecordsVersionThenNarrows(t *testing.T) {
	root := staticcheckRepo(t)
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package test\nfunc f() {\n _ = 2\n}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	versionFile := staticcheckVersionRecordForTest(t, root, ".")
	if err := os.Remove(versionFile); err != nil {
		t.Fatal(err)
	}
	argsFile := filepath.Join(t.TempDir(), "args")
	bin := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = -version ]; then echo 'staticcheck test-version'; exit 0; fi\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "staticcheck"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	r := &Runner{Root: root, Config: &config.Config{}}
	if err := r.checkStaticcheck(context.Background(), "."); err != nil {
		t.Fatalf("first full pass: %v", err)
	}
	if got, err := os.ReadFile(versionFile); err != nil || recordedStaticcheckVersion(strings.TrimSpace(string(got))) != "staticcheck test-version" {
		t.Fatalf("recorded version = %q, err = %v", got, err)
	}
	if err := r.checkStaticcheck(context.Background(), "."); err != nil {
		t.Fatalf("second narrowed pass: %v", err)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(args), "./...") {
		t.Fatalf("second run did not narrow: args=%q", args)
	}
}

func TestStaticcheckFullPassRecordsVersionWithUnchangedFindings(t *testing.T) {
	root := staticcheckRepo(t)
	versionFile := staticcheckVersionRecordForTest(t, root, ".")
	if err := os.Remove(versionFile); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package test\nfunc f() {\n _ = 2\n}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	diagnostic := `{"code":"SA4006","message":"unchanged finding","location":{"file":"a.go","line":1}}`
	script := "#!/bin/sh\nif [ \"$1\" = -version ]; then echo 'staticcheck test-version'; exit 0; fi\nprintf '%s\\n' '" + diagnostic + "'\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "staticcheck"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := (&Runner{Root: root, Config: &config.Config{}}).checkStaticcheck(context.Background(), "."); err != nil {
		t.Fatalf("unchanged finding should not block the full pass: %v", err)
	}
	if got, err := os.ReadFile(versionFile); err != nil || recordedStaticcheckVersion(strings.TrimSpace(string(got))) != "staticcheck test-version" {
		t.Fatalf("full pass did not record version: %q, err=%v", got, err)
	}
}

func staticcheckVersionRecordForTest(t *testing.T, root, module string) string {
	t.Helper()
	cmd := exec.Command("git", "-C", root, "rev-parse", "--git-common-dir")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	commonDir := strings.TrimSpace(string(out))
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(root, commonDir)
	}
	key := sha256.Sum256([]byte(filepath.ToSlash(filepath.Clean(module))))
	return filepath.Join(commonDir, "staticcheck-version-"+fmt.Sprintf("%x", key)+".txt")
}

func installedStaticcheckVersion(t *testing.T) string {
	t.Helper()
	output, err := exec.Command("staticcheck", "-version").CombinedOutput()
	if err != nil {
		t.Fatalf("staticcheck -version: %v: %s", err, output)
	}
	return strings.TrimSpace(string(output))
}

func writeStaticcheckVersionForTest(t *testing.T, root, module, version string) {
	t.Helper()
	if version != "staticcheck old" {
		version = staticcheckRecordedForTest(t, root, module, version)
	}
	if err := os.WriteFile(staticcheckVersionRecordForTest(t, root, module), []byte(version+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
}

func staticcheckRecordedForTest(t *testing.T, root, module, version string) string {
	t.Helper()
	r := &Runner{Root: root, Config: &config.Config{}}
	fingerprint, err := r.staticcheckPassFingerprint(context.Background(), module)
	if err != nil {
		t.Fatal(err)
	}
	return version + "\npass:" + fingerprint
}

func staticcheckEquivalenceRepo(t *testing.T, before, after map[string]string) string {
	t.Helper()
	root := t.TempDir()
	write := func(files map[string]string) {
		t.Helper()
		for name, content := range files {
			file := filepath.Join(root, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(content), 0644); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(map[string]string{"go.mod": "module example.com/projecta\n\ngo 1.22\n"})
	write(before)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.org"}, args...)...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", "-b", "main")
	git("add", "-A")
	git("commit", "-qm", "PROJ-123 base")
	write(after)
	writeStaticcheckVersionForTest(t, root, ".", "staticcheck test-version")
	return root
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestStaticcheckForeignPathTranslation(t *testing.T) {
	files := map[string]bool{"x/f.go": true, "a/x/f.go": true, "svc/p.go": true}
	root := t.TempDir()
	if got, own := diagnosticLineForTest(t, "/old/tree/a/x/f.go", "mod", root, files, nil); !own || got != "mod/a/x/f.go:3: SA4006 changed" {
		t.Fatalf("longest suffix translation = %q own=%v", got, own)
	}
	if got, own := diagnosticLineForTest(t, "/old/tree/.claude/worktrees/x/svc/p.go", "mod", root, files, nil); !own || got != "mod/svc/p.go:3: SA4006 changed" {
		t.Fatalf("nested worktree translation = %q own=%v", got, own)
	}
	if got, own := diagnosticLineForTest(t, "/elsewhere/q/f.go", "mod", root, files, nil); own || got != "/elsewhere/q/f.go:3: SA4006 changed" {
		t.Fatalf("basename-only path translated: %q own=%v", got, own)
	}
	goRootOutput, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatal(err)
	}
	goRoot := strings.TrimSpace(string(goRootOutput))
	if isExternalGoPath(filepath.Join(goRoot, "src", "fmt", "print.go"), []string{goRoot}) != true {
		t.Fatal("GOROOT source path must be external")
	}
	moduleCache := t.TempDir()
	if isExternalGoPath(filepath.Join(moduleCache, "example.com", "x", "f.go"), []string{moduleCache}) != true {
		t.Fatal("module cache source path must be external")
	}
	for _, external := range []string{
		filepath.Join(goRoot, "src", "fmt", "print.go"),
		filepath.Join(moduleCache, "example.com", "x", "f.go"),
	} {
		input, err := json.Marshal(staticcheckDiagnosticAt(external))
		if err != nil {
			t.Fatal(err)
		}
		parsed, retry, err := parseStaticcheckOutput(input, "mod", root, files, nil, []string{goRoot, moduleCache})
		if err != nil || retry || len(parsed.findings) != 0 || !strings.Contains(parsed.diagnosticLines[0], external) {
			t.Fatalf("external related path %q was translated: %+v retry=%v err=%v", external, parsed, retry, err)
		}
	}
	if got := staticcheckPathCandidates("/old/tree/x/f.go", "mod", files, nil); len(got) != 2 || got[0] != "a/x/f.go" || got[1] != "x/f.go" {
		t.Fatalf("ambiguous suffix candidates = %v; want both colliding files", got)
	}
	if got := staticcheckPathCandidates("/elsewhere/q/f.go", "mod", files, nil); len(got) != 0 {
		t.Fatalf("single-name suffix was translated: %v", got)
	}
	rootFiles := map[string]bool{"p.go": true, "sub/p.go": true}
	rootDiagnostic := []byte(`{"code":"SA4006","message":"root file","location":{"file":"/old/copy/svc/p.go","line":3}}`)
	parsed, retry, err := parseStaticcheckOutput(rootDiagnostic, "svc", root, rootFiles, map[string]map[int]bool{"svc/p.go": {3: true}}, nil)
	if err != nil || retry || len(parsed.findings) != 1 || !strings.Contains(parsed.findings[0], "svc/p.go:3: SA4006") {
		t.Fatalf("module-root file translation = %+v retry=%v err=%v", parsed, retry, err)
	}
	if got := staticcheckPathCandidates("/old/copy/svc/sub/p.go", "svc", rootFiles, nil); len(got) != 1 || got[0] != "sub/p.go" {
		t.Fatalf("root file translation lost nested-path precedence: %v", got)
	}
	rootModuleDiagnostic := []byte(`{"code":"SA4006","message":"root module file","location":{"file":"/old/copy/p.go","line":3}}`)
	parsed, retry, err = parseStaticcheckOutput(rootModuleDiagnostic, ".", root, rootFiles, map[string]map[int]bool{"p.go": {3: true}}, nil)
	if err != nil || retry || len(parsed.findings) != 1 || !strings.Contains(parsed.findings[0], "p.go:3: SA4006") {
		t.Fatalf("root module file translation = %+v retry=%v err=%v", parsed, retry, err)
	}
	diagnostic := []byte(`{"code":"SA4006","message":"ambiguous","location":{"file":"/old/tree/x/f.go","line":3}}`)
	for _, candidate := range []string{"mod/x/f.go", "mod/a/x/f.go"} {
		parsed, retry, err := parseStaticcheckOutput(diagnostic, "mod", root, files, map[string]map[int]bool{candidate: {3: true}}, nil)
		if err != nil || retry || len(parsed.findings) != 1 {
			t.Fatalf("ambiguous candidate %s: findings=%v retry=%v err=%v", candidate, parsed.findings, retry, err)
		}
	}
	moduleRoot := filepath.Join(root, "svc")
	if err := os.MkdirAll(moduleRoot, 0755); err != nil {
		t.Fatal(err)
	}
	localPath := filepath.Join(moduleRoot, "x", "f.go")
	got, _, own, _, err := staticcheckDiagnosticLine(staticcheckDiagnosticAt(localPath), "svc", root, files, nil)
	if err != nil || !own || !strings.HasPrefix(got, "svc/x/f.go:3:") {
		t.Fatalf("own collision path = %q own=%v err=%v", got, own, err)
	}
}

func TestStaticcheckLineDirectiveScanReturnsReadError(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink("unreadable.go", filepath.Join(dir, "_unreadable.go")); err != nil {
		t.Fatal(err)
	}
	if _, err := hasStaticcheckLineDirective(dir); err == nil {
		t.Fatal("expected read error while scanning Go files")
	}
}

func TestStaticcheckLocalModulePathSkipsGoIgnoredDirectories(t *testing.T) {
	moduleDir := t.TempDir()
	for _, tc := range []struct {
		name string
		own  bool
	}{
		{"visible/pkg.go", true},
		{".claude/worktrees/x/pkg.go", false},
		{"_generated/pkg.go", false},
		{"testdata/pkg.go", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.MkdirAll(filepath.Join(moduleDir, filepath.Dir(tc.name)), 0755); err != nil {
				t.Fatal(err)
			}
			got, own, err := staticcheckLocalModuleFile(filepath.Join(moduleDir, tc.name), moduleDir)
			if err != nil {
				t.Fatal(err)
			}
			if own != tc.own || (own && filepath.ToSlash(got) != tc.name) {
				t.Fatalf("staticcheckLocalModuleFile() = %q, %v; want path %q, own %v", got, own, tc.name, tc.own)
			}
		})
	}
	nested := filepath.Join(moduleDir, "nested")
	if err := os.MkdirAll(nested, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "go.mod"), []byte("module example.com/nested\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if got, own, err := staticcheckLocalModuleFile(filepath.Join(nested, "pkg.go"), moduleDir); err != nil || own {
		t.Fatalf("nested module path %q classified as own, err=%v", got, err)
	}
}

func TestStaticcheckModuleFilesFiltersNestedModuleInSubdirectory(t *testing.T) {
	root := t.TempDir()
	moduleDir := filepath.Join(root, "svc")
	nestedDir := filepath.Join(moduleDir, "nested")
	if err := os.MkdirAll(nestedDir, 0755); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	var packageJSON strings.Builder
	for _, pkg := range []map[string]any{
		{"Dir": moduleDir, "GoFiles": []string{"p.go"}, "Module": map[string]bool{"Main": true}},
		{"Dir": nestedDir, "GoFiles": []string{"n.go"}, "Module": map[string]bool{"Main": false}},
	} {
		encoded, err := json.Marshal(pkg)
		if err != nil {
			t.Fatal(err)
		}
		packageJSON.Write(encoded)
		packageJSON.WriteByte('\n')
	}
	script := "#!/bin/sh\nprintf '%s\\n' \"$STATICCHECK_TEST_JSON\"\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STATICCHECK_TEST_JSON", packageJSON.String())
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	files, err := (&Runner{Root: root, Config: &config.Config{}}).staticcheckModuleFiles(context.Background(), "svc")
	if err != nil {
		t.Fatal(err)
	}
	if !files["p.go"] || files["nested/n.go"] {
		t.Fatalf("module file set = %v; want only main module files", files)
	}
}

func TestStaticcheckModuleFilesReportsGoListStderr(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "svc"), 0755); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte("#!/bin/sh\ntest \"$1 $2\" = 'list -e' || exit 3\necho broken-import >&2\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	_, err := (&Runner{Root: root, Config: &config.Config{}}).staticcheckModuleFiles(context.Background(), "svc")
	if err == nil || !strings.Contains(err.Error(), "broken-import") {
		t.Fatalf("go list error = %v; want captured stderr", err)
	}
	combined := staticcheckWithListingError(err, errors.New("staticcheck exit 1"), "staticcheck stderr")
	if !strings.Contains(combined.Error(), "staticcheck exit 1") || !strings.Contains(combined.Error(), "staticcheck stderr") {
		t.Fatalf("listing error masked staticcheck failure: %v", combined)
	}
}

func diagnosticLineForTest(t *testing.T, file, module, root string, files map[string]bool, external []string) (string, bool) {
	t.Helper()
	line, _, own, _, err := staticcheckDiagnosticLine(staticcheckDiagnosticAt(file), module, root, files, external)
	if err != nil {
		t.Fatal(err)
	}
	return line, own
}

func staticcheckDiagnosticAt(file string) staticcheckDiagnostic {
	d := staticcheckDiagnostic{Code: "SA4006", Message: "changed"}
	d.Location.File, d.Location.Line = file, 3
	return d
}

func TestStaticcheckUntranslatedPathRequestsRetry(t *testing.T) {
	diagnostic := staticcheckDiagnostic{}
	diagnostic.Code = "SA4006"
	diagnostic.Message = "finding"
	diagnostic.Location.File = "/old/tree/other/missing.go"
	diagnostic.Location.Line = 3
	data, err := json.Marshal(diagnostic)
	if err != nil {
		t.Fatal(err)
	}
	_, retry, err := parseStaticcheckOutput(data, "mod", t.TempDir(), map[string]bool{"svc/p.go": true}, map[string]map[int]bool{}, nil)
	if err != nil || !retry {
		t.Fatalf("parseStaticcheckOutput retry = %v, err = %v", retry, err)
	}
}

func TestStaticcheckRerunsForUntranslatedPath(t *testing.T) {
	root := staticcheckRepo(t)
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package test\nfunc f() {\n _ = 2\n}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	countFile := filepath.Join(bin, "count")
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nif [ \"$1\" = -version ]; then echo 'staticcheck test-version'; exit 0; fi\nn=0\n[ ! -f '" + countFile + "' ] || read n < '" + countFile + "'\nn=$((n + 1))\nprintf '%s\\n' \"$n\" > '" + countFile + "'\n"
	script += "if [ \"$n\" -eq 1 ]; then printf '%s\\n' '{\"code\":\"SA4006\",\"message\":\"foreign\",\"location\":{\"file\":\"/old/copy/missing.go\",\"line\":3}}'; else printf '%s\\n' '{\"code\":\"SA4006\",\"message\":\"local\",\"location\":{\"file\":\"a.go\",\"line\":3}}'; fi\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "staticcheck"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexec '"+gitPath+"' \"$@\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	goPath, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(goPath, filepath.Join(bin, "go")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	var out, stderr bytes.Buffer
	r := &Runner{Root: root, Config: &config.Config{}, Stdout: &out, Stderr: &stderr}
	if err := r.checkStaticcheck(context.Background(), "."); err == nil || !strings.Contains(out.String(), "a.go:3: SA4006 local") {
		t.Fatalf("rerun result was not gated: %v; %q", err, out.String())
	}
	count, err := os.ReadFile(countFile)
	if err != nil || strings.TrimSpace(string(count)) != "2" {
		t.Fatalf("staticcheck run count = %q, err = %v; want 2 runs", count, err)
	}
	if !strings.Contains(stderr.String(), staticcheckRerunNotice) {
		t.Fatalf("missing rerun notice: %q", stderr.String())
	}
}

func TestStaticcheckRootFileTranslationDoesNotRetry(t *testing.T) {
	root := staticcheckRepo(t)
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package test\nfunc f() {\n _ = 2\n}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	goPath, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"git": gitPath, "go": goPath} {
		if err := os.Symlink(target, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	diagnostic, err := json.Marshal(staticcheckDiagnosticAt("/old/copy/a.go"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "staticcheck"), []byte("#!/bin/sh\nif [ \"$1\" = -version ]; then echo 'staticcheck test-version'; exit 0; fi\nprintf '%s\\n' '"+string(diagnostic)+"'\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	var out, stderr bytes.Buffer
	r := &Runner{Root: root, Config: &config.Config{}, Stdout: &out, Stderr: &stderr}
	if err := r.checkStaticcheck(context.Background(), "."); err == nil || !strings.Contains(out.String(), "a.go:3: SA4006") {
		t.Fatalf("root finding was not translated and gated: %v; %q", err, out.String())
	}
	if strings.Contains(stderr.String(), staticcheckRerunNotice) {
		t.Fatalf("translated root finding unexpectedly reran: %q", stderr.String())
	}
}

func TestStaticcheckRetryForcesTrimpathFalseAndRejectsForeignPaths(t *testing.T) {
	for _, tc := range []struct {
		name, secondFile string
		wantErr          string
	}{
		{"local path retains finding", "a.go", "staticcheck found SA issues"},
		{"foreign path fails clearly", "/still/foreign/no-match.go", staticcheckRerunUntranslatedError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := staticcheckRepo(t)
			if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package test\nfunc f() {\n _ = 2\n}\n"), 0644); err != nil {
				t.Fatal(err)
			}
			goPath, err := exec.LookPath("go")
			if err != nil {
				t.Fatal(err)
			}
			gitPath, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			bin := t.TempDir()
			countFile := filepath.Join(bin, "count")
			flagsFile := filepath.Join(bin, "retry-flags")
			script := "#!/bin/sh\nif [ \"$1\" = -version ]; then echo 'staticcheck test-version'; exit 0; fi\nn=0\n[ ! -f '" + countFile + "' ] || read n < '" + countFile + "'\nn=$((n + 1))\nprintf '%s\\n' \"$n\" > '" + countFile + "'\n"
			script += "if [ \"$n\" -eq 1 ]; then file='/old/copy/no-match.go'; else file='" + tc.secondFile + "'; go env GOFLAGS > '" + flagsFile + "'; fi\n"
			script += "printf '{\"code\":\"SA4006\",\"message\":\"cached\",\"location\":{\"file\":\"%s\",\"line\":3}}\\n' \"$file\"\nexit 1\n"
			if err := os.WriteFile(filepath.Join(bin, "staticcheck"), []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexec '"+gitPath+"' \"$@\"\n"), 0755); err != nil {
				t.Fatal(err)
			}
			goenv := filepath.Join(t.TempDir(), "goenv")
			oldFlags, hadFlags := os.LookupEnv("GOFLAGS")
			if err := os.Unsetenv("GOFLAGS"); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if hadFlags {
					_ = os.Setenv("GOFLAGS", oldFlags)
				} else {
					_ = os.Unsetenv("GOFLAGS")
				}
			})
			t.Setenv("GOENV", goenv)
			writeEnv := exec.Command(goPath, "env", "-w", "GOFLAGS=-trimpath")
			writeEnv.Dir = root
			if out, err := writeEnv.CombinedOutput(); err != nil {
				t.Fatalf("write isolated GOENV: %v\n%s", err, out)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			var out, stderr bytes.Buffer
			r := &Runner{Root: root, Config: &config.Config{}, Stdout: &out, Stderr: &stderr}
			err = r.checkStaticcheck(context.Background(), ".")
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("retry error = %v, want substring %q; stdout=%q stderr=%q", err, tc.wantErr, out.String(), stderr.String())
			}
			flags, err := os.ReadFile(flagsFile)
			if err != nil || strings.TrimSpace(string(flags)) != "-trimpath -trimpath=false" {
				t.Fatalf("retry GOFLAGS = %q, err=%v; want GOENV value overridden by -trimpath=false", flags, err)
			}
			if tc.secondFile == "a.go" && !strings.Contains(out.String(), "a.go:3: SA4006 cached") {
				t.Fatalf("retry finding missing from gate output: %q", out.String())
			}
			if tc.secondFile != "a.go" && !strings.Contains(stderr.String(), staticcheckRerunUntranslatedError) {
				t.Fatalf("missing untranslated retry reason: %q", stderr.String())
			}
		})
	}
}

func TestStaticcheckSkipsStaticcheckWithoutChangedLines(t *testing.T) {
	root := staticcheckRepo(t)
	bin := t.TempDir()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	goPath, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	listMarker := filepath.Join(bin, "listed")
	goScript := "#!/bin/sh\nif [ \"$1\" = env ] && [ \"$2\" = GOFLAGS ]; then printf '\\n'; exit 0; fi\nif [ \"$1\" = list ]; then touch '" + listMarker + "'; fi\nexec '" + goPath + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(goScript), 0755); err != nil {
		t.Fatal(err)
	}
	staticMarker := filepath.Join(bin, "staticchecked")
	staticScript := "#!/bin/sh\nif [ \"$1\" = -version ]; then echo 'staticcheck test-version'; exit 0; fi\ntouch '" + staticMarker + "'\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "staticcheck"), []byte(staticScript), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexec '"+gitPath+"' \"$@\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := (&Runner{Root: root, Config: &config.Config{}}).checkStaticcheck(context.Background(), "."); err != nil {
		t.Fatalf("unchanged cached finding should pass: %v", err)
	}
	if _, err := os.Stat(listMarker); err != nil {
		t.Fatalf("go list did not determine the package set: %v", err)
	}
	if _, err := os.Stat(staticMarker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staticcheck ran with no changed lines: stat err=%v", err)
	}
}

func TestStaticcheckAddsTrimPathToGoFlags(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"append to existing flags", "-mod=readonly", "-mod=readonly -trimpath"},
		{"preserve explicit false", "-trimpath=false", "-trimpath=false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := staticcheckRepo(t)
			if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package test\nfunc f() {\n _ = 2\n}\n"), 0644); err != nil {
				t.Fatal(err)
			}
			bin := t.TempDir()
			flagsFile := filepath.Join(bin, "flags")
			gitPath, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bin, "staticcheck"), []byte("#!/bin/sh\nif [ \"$1\" = -version ]; then echo 'staticcheck test-version'; exit 0; fi\nprintf '%s' \"$GOFLAGS\" > '"+flagsFile+"'\nexit 0\n"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexec '"+gitPath+"' \"$@\"\n"), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("GOFLAGS", tc.input)
			if err := (&Runner{Root: root, Config: &config.Config{}}).checkStaticcheck(context.Background(), "."); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(flagsFile)
			if err != nil || strings.TrimSpace(string(got)) != tc.want {
				t.Fatalf("staticcheck GOFLAGS = %q, err = %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestStaticcheckAddsTrimPathToGoEnvFlags(t *testing.T) {
	root := staticcheckRepo(t)
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package test\nfunc f() {\n _ = 2\n}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	goPath, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	flagsFile := filepath.Join(bin, "flags")
	if err := os.WriteFile(filepath.Join(bin, "staticcheck"), []byte("#!/bin/sh\nif [ \"$1\" = -version ]; then echo 'staticcheck test-version'; exit 0; fi\nprintf '%s' \"$GOFLAGS\" > '"+flagsFile+"'\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexec '"+gitPath+"' \"$@\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	goenv := filepath.Join(t.TempDir(), "goenv")
	oldFlags, hadFlags := os.LookupEnv("GOFLAGS")
	if err := os.Unsetenv("GOFLAGS"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if hadFlags {
			_ = os.Setenv("GOFLAGS", oldFlags)
		} else {
			_ = os.Unsetenv("GOFLAGS")
		}
	})
	t.Setenv("GOENV", goenv)
	writeEnv := exec.Command(goPath, "env", "-w", "GOFLAGS=-tags=x")
	writeEnv.Dir = root
	if out, err := writeEnv.CombinedOutput(); err != nil {
		t.Fatalf("write isolated GOENV: %v\n%s", err, out)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := (&Runner{Root: root, Config: &config.Config{}}).checkStaticcheck(context.Background(), "."); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(flagsFile)
	if err != nil || strings.TrimSpace(string(got)) != "-tags=x -trimpath" {
		t.Fatalf("staticcheck GOFLAGS = %q, err = %v; want GOENV flags and -trimpath", got, err)
	}
}

func TestStaticcheckSharedCacheAcrossCopies(t *testing.T) {
	if _, err := exec.LookPath("staticcheck"); err != nil {
		t.Skip("staticcheck is not installed")
	}
	base := t.TempDir()
	gitRoot := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(gitRoot, "svc"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitRoot, "svc", "go.mod"), []byte("module example.com/projA\n\ngo 1.22\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitRoot, "svc", "p.go"), []byte("package projectA\nfunc f() {\n _ = 1\n}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cachedDir := filepath.Join(gitRoot, "svc", "cached")
	if err := os.MkdirAll(cachedDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cachedDir, "c.go"), []byte("package cached\nfunc gen() int { println(); return 0 }\nfunc old() {\n y := gen()\n y = gen()\n println(y)\n}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git := func(root string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.org"}, args...)...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git(gitRoot, "init", "-q", "-b", "main")
	git(gitRoot, "add", "-A")
	git(gitRoot, "commit", "-qm", "base")
	b := filepath.Join(base, "B")
	if out, err := exec.Command("git", "clone", "-q", gitRoot, b).CombinedOutput(); err != nil {
		t.Fatalf("clone B: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(b, ".git", "info", "exclude"), []byte("svc/.claude/\n"), 0644); err != nil {
		t.Fatal(err)
	}
	a := filepath.Join(b, "svc", ".claude", "worktrees", "x")
	if err := os.MkdirAll(filepath.Dir(a), 0755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "clone", "-q", gitRoot, a).CombinedOutput(); err != nil {
		t.Fatalf("clone hidden worktree A: %v\n%s", err, out)
	}
	withFinding := []byte("package projectA\nfunc gen() int { println(); return 0 }\nfunc f() {\n x := gen()\n x = gen()\n println(x)\n}\n")
	if err := os.WriteFile(filepath.Join(a, "svc", "p.go"), withFinding, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b, "svc", "p.go"), withFinding, 0644); err != nil {
		t.Fatal(err)
	}
	staticCache, goCache := filepath.Join(base, "staticcheck-cache"), filepath.Join(base, "go-cache")
	if err := os.MkdirAll(staticCache, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(goCache, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STATICCHECK_CACHE", staticCache)
	t.Setenv("GOCACHE", goCache)
	var warmOut bytes.Buffer
	if err := (&Runner{Root: a, Config: &config.Config{}, Stdout: &warmOut}).checkStaticcheck(context.Background(), "svc"); err == nil || !strings.Contains(warmOut.String(), "SA4006") {
		t.Fatalf("warm copy A did not cache the changed SA finding: %v; %q", err, warmOut.String())
	}
	baseEnv := append(os.Environ(), "GOFLAGS=-trimpath")
	baseRaw := exec.Command("staticcheck", "-checks", "SA*", "-f", "json", "./...")
	baseRaw.Dir, baseRaw.Env = filepath.Join(a, "svc"), baseEnv
	baseOutput, baseErr := baseRaw.Output()
	if baseErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(baseErr, &exitErr) || exitErr.ExitCode() != 1 {
			t.Fatalf("raw staticcheck A: %v", baseErr)
		}
	}
	if !bytes.Contains(baseOutput, []byte("SA4006")) {
		var stderr []byte
		if exitErr, ok := baseErr.(*exec.ExitError); ok {
			stderr = exitErr.Stderr
		}
		t.Fatalf("warm copy A did not produce the cache marker: output=%s err=%v stderr=%s", baseOutput, baseErr, stderr)
	}
	env := baseEnv
	raw := exec.Command("staticcheck", "-checks", "SA*", "-f", "json", "./...")
	raw.Dir, raw.Env = filepath.Join(b, "svc"), env
	output, err := raw.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			t.Fatalf("raw staticcheck B: %v", err)
		}
	}
	if !bytes.Contains(output, []byte(filepath.Join(a, "svc", "cached", "c.go"))) {
		t.Fatalf("cache did not replay A path in B output: %s", output)
	}
	if !bytes.Contains(output, []byte(filepath.Join(a, "svc", "p.go"))) {
		t.Fatalf("cached finding on B's changed line did not replay A path: %s", output)
	}
	foreign, err := staticcheckHasForeignAbsolutePath(output, "svc", b)
	if err != nil || !foreign {
		t.Fatalf("hidden worktree cache path was classified as local: %s err=%v", output, err)
	}
	var out, stderr bytes.Buffer
	r := &Runner{Root: b, Config: &config.Config{}, Stdout: &out, Stderr: &stderr}
	if err := r.checkStaticcheck(context.Background(), "svc"); err == nil || !strings.Contains(out.String(), "svc/p.go:4: SA4006") {
		t.Fatalf("changed SA finding not retained: %v; %q", err, out.String())
	}
	if strings.Contains(stderr.String(), staticcheckRerunNotice) {
		t.Fatalf("translated cached finding unexpectedly reran: %q", stderr.String())
	}
	if err := exec.Command("git", "-C", b, "-c", "user.name=t", "-c", "user.email=t@example.org", "add", "svc/p.go").Run(); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("git", "-C", b, "-c", "user.name=t", "-c", "user.email=t@example.org", "commit", "-qm", "add finding baseline").Run(); err != nil {
		t.Fatal(err)
	}
	// The SA4006 at line 4 is now unchanged relative to HEAD.
	if err := (&Runner{Root: b, Config: &config.Config{}}).checkStaticcheck(context.Background(), "svc"); err != nil {
		t.Fatalf("unchanged SA finding should pass: %v", err)
	}
}

func TestStaticcheckMissingBinary(t *testing.T) {
	root := staticcheckRepo(t)
	bin := t.TempDir()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(gitPath, filepath.Join(bin, "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	r := &Runner{Root: root, Config: &config.Config{}}
	err = r.checkStaticcheck(context.Background(), ".")
	if err == nil || !strings.Contains(err.Error(), "go install honnef.co/go/tools/cmd/staticcheck@latest") {
		t.Fatalf("error = %v", err)
	}
}

func TestStaticcheckNarrowsToChangedPackage(t *testing.T) {
	root := staticcheckRepo(t)
	pkg := filepath.Join(root, "pkg")
	if err := os.MkdirAll(pkg, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkg, "p.go"), []byte("package pkg\nfunc f() {}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	argsFile := filepath.Join(t.TempDir(), "args")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "staticcheck"), []byte("#!/bin/sh\nif [ \"$1\" = -version ]; then echo 'staticcheck test-version'; exit 0; fi\nprintf '%s\\n' \"$@\" > '"+argsFile+"'\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if gitPath, err := exec.LookPath("git"); err != nil {
		t.Fatal(err)
	} else if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexec '"+gitPath+"' \"$@\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var stderr bytes.Buffer
	r := &Runner{Root: root, Config: &config.Config{}, Stderr: &stderr}
	if err := r.checkStaticcheck(context.Background(), "."); err != nil {
		t.Fatal(err)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(args), "./...") || !strings.Contains(string(args), "./pkg") || strings.Contains(string(args), "\n.\n") {
		t.Fatalf("staticcheck args = %q; want only ./pkg", args)
	}
	if !strings.Contains(stderr.String(), "1 of 2 packages") {
		t.Fatalf("missing narrowed package count: %q", stderr.String())
	}
}

func TestStaticcheckSelectsPackageForChangedExternalTest(t *testing.T) {
	root := staticcheckRepo(t)
	pkg := filepath.Join(root, "pkg")
	if err := os.MkdirAll(pkg, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkg, "p.go"), []byte("package pkg\nfunc F() {}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	testFile := filepath.Join(pkg, "p_test.go")
	if err := os.WriteFile(testFile, []byte("package pkg_test\nimport \"testing\"\nfunc TestP(t *testing.T) { _ = 1 }\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@example.org"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("add", "--", "pkg")
	git("commit", "-qm", "add external test")
	if err := os.WriteFile(testFile, []byte("package pkg_test\nimport \"testing\"\nfunc TestP(t *testing.T) { _ = 2 }\n"), 0644); err != nil {
		t.Fatal(err)
	}
	argsFile := filepath.Join(t.TempDir(), "args")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "staticcheck"), []byte("#!/bin/sh\nif [ \"$1\" = -version ]; then echo 'staticcheck test-version'; exit 0; fi\nprintf '%s\\n' \"$@\" > '"+argsFile+"'\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if gitPath, err := exec.LookPath("git"); err != nil {
		t.Fatal(err)
	} else if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexec '"+gitPath+"' \"$@\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var stderr bytes.Buffer
	if err := (&Runner{Root: root, Config: &config.Config{}, Stderr: &stderr}).checkStaticcheck(context.Background(), "."); err != nil {
		t.Fatal(err)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("staticcheck was not run for changed XTestGoFiles: %v", err)
	}
	if strings.Contains(string(args), "./...") || !strings.Contains(string(args), "./pkg") {
		t.Fatalf("staticcheck args = %q; want only ./pkg", args)
	}
}

func TestStaticcheckSkipsChangesOutsideGoPackages(t *testing.T) {
	root := staticcheckRepo(t)
	if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte("changed\n"), 0644); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	marker := filepath.Join(t.TempDir(), "ran")
	if err := os.WriteFile(filepath.Join(bin, "staticcheck"), []byte("#!/bin/sh\nif [ \"$1\" = -version ]; then echo 'staticcheck test-version'; exit 0; fi\ntouch '"+marker+"'\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if gitPath, err := exec.LookPath("git"); err != nil {
		t.Fatal(err)
	} else if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexec '"+gitPath+"' \"$@\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var stderr bytes.Buffer
	if err := (&Runner{Root: root, Config: &config.Config{}, Stderr: &stderr}).checkStaticcheck(context.Background(), "."); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("staticcheck ran for a non-Go change: %v", err)
	}
	if !strings.Contains(stderr.String(), "skipped (0 of 1 packages") {
		t.Fatalf("missing skip notice: %q", stderr.String())
	}
}

func TestStaticcheckFullPassFallbacks(t *testing.T) {
	for _, tc := range []struct {
		name        string
		config      *config.Config
		line        bool
		listFailure bool
		readFailure bool
	}{
		{name: "vet disabled", config: &config.Config{GoVet: config.GoVet{Enabled: new(false)}}},
		{name: "vet excluded", config: &config.Config{GoVet: config.GoVet{Exclude: []string{"."}}}},
		{name: "line directive", config: &config.Config{}, line: true},
		{name: "package set unavailable", config: &config.Config{}, listFailure: true},
		{name: "line scan read failure", config: &config.Config{}, readFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := staticcheckRepo(t)
			if tc.line {
				if err := os.WriteFile(filepath.Join(root, "line.go"), []byte("//line elsewhere.go:1\npackage test\n"), 0644); err != nil {
					t.Fatal(err)
				}
			} else if tc.readFailure {
				if err := os.Symlink("unreadable.go", filepath.Join(root, "_unreadable.go")); err != nil {
					t.Fatal(err)
				}
				git := func(args ...string) {
					t.Helper()
					cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@example.org"}, args...)...)
					if out, err := cmd.CombinedOutput(); err != nil {
						t.Fatalf("git %v: %v\n%s", args, err, out)
					}
				}
				git("add", "--", "_unreadable.go")
				git("commit", "-qm", "PROJ-123 track unreadable source")
				if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package test\nfunc f() {\n _ = 2\n}\n"), 0644); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package test\nfunc f() {\n _ = 2\n}\n"), 0644); err != nil {
				t.Fatal(err)
			}
			argsFile := filepath.Join(t.TempDir(), "args")
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "staticcheck"), []byte("#!/bin/sh\nif [ \"$1\" = -version ]; then echo 'staticcheck test-version'; exit 0; fi\nprintf '%s\\n' \"$@\" > '"+argsFile+"'\nexit 0\n"), 0755); err != nil {
				t.Fatal(err)
			}
			if gitPath, err := exec.LookPath("git"); err != nil {
				t.Fatal(err)
			} else if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexec '"+gitPath+"' \"$@\"\n"), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			if tc.listFailure {
				goPath, err := exec.LookPath("go")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(bin, "go"), []byte("#!/bin/sh\nif [ \"$1\" = list ] && [ \"$2\" = -json ]; then exit 1; fi\nexec '"+goPath+"' \"$@\"\n"), 0755); err != nil {
					t.Fatal(err)
				}
			}
			var stderr bytes.Buffer
			if err := (&Runner{Root: root, Config: tc.config, Stderr: &stderr}).checkStaticcheck(context.Background(), "."); err != nil {
				t.Fatal(err)
			}
			args, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(args), "./...") || !strings.Contains(stderr.String(), "full pass") {
				t.Fatalf("args=%q notice=%q; want full pass", args, stderr.String())
			}
		})
	}
}

func TestStaticcheckDisabledHasNoGateStep(t *testing.T) {
	root := staticcheckRepo(t)
	r := &Runner{Root: root, Config: &config.Config{GoVet: config.GoVet{Enabled: new(false)}, GoFmt: config.GoFmt{Enabled: new(false)}}}
	steps, err := r.gateSteps(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range steps {
		if step.step.Source == StaticcheckSource {
			t.Fatal("staticcheck step present while disabled")
		}
	}
}

// TestHasLineDirective: only a comment that is a line directive counts, not
// its text in a string or in another comment, and source that does not scan
// counts as having one.
func TestHasLineDirective(t *testing.T) {
	for name, tc := range map[string]struct {
		source string
		want   bool
	}{
		"none":                   {"package p\n", false},
		"line comment":           {"package p\n//line a.go:1\n", true},
		"line comment, indented": {"package p\nfunc f() {\n\t//line a.go:1\n}\n", true},
		"block comment":          {"package p\nvar x = /*line a.go:1:2*/ 1\n", true},
		"CRLF":                   {"package p\r\n//line a.go:1\r\n", true},
		"string":                 {"package p\nvar x = \"//line a.go:1\"\n", false},
		"raw string":             {"package p\nvar x = `\n//line a.go:1\n`\n", false},
		"block text in a string": {"package p\nvar x = \"/*line a.go:1*/\"\n", false},
		"within a comment":       {"package p\n// see //line a.go:1\n", false},
		"after a string":         {"package p\nvar x = \"//line \"\n//line a.go:1\n", true},
		"does not scan":          {"package p\nvar x = `//line a.go:1\n", true},
	} {
		if got := hasLineDirective([]byte(tc.source)); got != tc.want {
			t.Errorf("%s: %t, want %t", name, got, tc.want)
		}
	}
}
