package gomods

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/userconfig"
	"golang.org/x/mod/modfile"
)

func TestCheckLocalReplacesReadsGoModFromHead(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projectA")
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/projectA\n\ngo 1.22\n\nreplace example.com/m => ./sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "go.mod"), []byte("module example.com/m\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-q", "-m", "projectA")
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/projectA\n\ngo 1.22\n\nreplace example.com/m => ../m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckLocalReplacesOutsideRoot(repo); err != nil {
		t.Fatalf("working tree edit changed the HEAD check: %v", err)
	}
}

func TestCheckLocalReplacesUsesHeadSymlinkTarget(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projectA")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/projectA\n\ngo 1.22\n\nreplace example.com/m => ./link\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "inside"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../outside", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-q", "-m", "projectA")
	if err := os.Remove(filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("./inside", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckLocalReplacesOutsideRoot(repo); err == nil || !strings.Contains(err.Error(), "outside the repository") {
		t.Fatalf("HEAD's external symbolic link was accepted: %v", err)
	}
}

func TestCheckLocalReplacesUsesHeadDirectoryWhenWorktreeRemoved(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projectA")
	inside := filepath.Join(root, "sub")
	if err := os.MkdirAll(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/projectA\n\ngo 1.22\n\nreplace example.com/m => ./sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inside, "go.mod"), []byte("module example.com/m\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-q", "-m", "projectA")
	if err := os.RemoveAll(inside); err != nil {
		t.Fatal(err)
	}
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckLocalReplacesOutsideRoot(repo); err != nil {
		t.Fatalf("missing worktree directory changed the HEAD check: %v", err)
	}
}

func TestCheckLocalReplacesRejectsAbsolutePathInsideRepository(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projectA")
	if err := os.MkdirAll(filepath.Join(root, "m"), 0o755); err != nil {
		t.Fatal(err)
	}
	mod := fmt.Sprintf("module example.com/projectA\n\ngo 1.22\n\nreplace example.com/m => %s\n", filepath.ToSlash(filepath.Join(root, "m")))
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte(mod), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-q", "-m", "projectA")
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckLocalReplacesOutsideRoot(repo); err == nil || !strings.Contains(err.Error(), "outside the repository") {
		t.Fatalf("absolute replace inside the repository was accepted: %v", err)
	}
}

func TestCheckLocalReplacesRejectsAbsoluteHeadSymlinkInsideRepository(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projectA")
	if err := os.MkdirAll(filepath.Join(root, "inside"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/projectA\n\ngo 1.22\n\nreplace example.com/m => ./link\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "inside"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-q", "-m", "projectA")
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckLocalReplacesOutsideRoot(repo); err == nil || !strings.Contains(err.Error(), "outside the repository") {
		t.Fatalf("absolute HEAD symlink target inside the repository was accepted: %v", err)
	}
}

func TestForeignRaiseRetriesVersionConflictAndLogsResolvedVersions(t *testing.T) {
	root, modPath, env := makeForeignProxyFixture(t)
	proxy := filepath.Join(root, "proxy")
	addForeignProxyVersion(t, proxy, "example.com/mod/a", "v1.0.0", "module example.com/mod/a\n\ngo 1.21\n")
	addForeignProxyVersion(t, proxy, "example.com/mod/a", "v1.1.0", "module example.com/mod/a\n\ngo 1.21\n\nrequire example.com/mod/b v1.2.0\n")
	addForeignProxyVersion(t, proxy, "example.com/mod/b", "v1.0.0", "module example.com/mod/b\n\ngo 1.21\n")
	addForeignProxyVersion(t, proxy, "example.com/mod/b", "v1.1.0", "module example.com/mod/b\n\ngo 1.21\n")
	addForeignProxyVersion(t, proxy, "example.com/mod/b", "v1.2.0", "module example.com/mod/b\n\ngo 1.21\n\nrequire example.com/mod/c v1.2.0\n")
	removeForeignProxyVersionFromList(t, proxy, "example.com/mod/b", "v1.2.0")
	addForeignProxyVersion(t, proxy, "example.com/mod/c", "v1.0.0", "module example.com/mod/c\n\ngo 1.21\n")
	addForeignProxyVersion(t, proxy, "example.com/mod/c", "v1.1.0", "module example.com/mod/c\n\ngo 1.21\n")
	addForeignProxyVersion(t, proxy, "example.com/mod/c", "v1.2.0", "module example.com/mod/c\n\ngo 1.21\n")
	removeForeignProxyVersionFromList(t, proxy, "example.com/mod/c", "v1.2.0")
	writeProxyConsumer(t, modPath, `module example.com/consumer

go 1.21

require (
	example.com/mod/a v1.0.0
	example.com/mod/b v1.0.0
	example.com/mod/c v1.0.0
)
`, map[string]string{"a": "a", "b": "b", "c": "c"})
	var warnings []string
	var log strings.Builder
	warn := func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) }
	realGo := execLookPathGo(t)
	goPath := filepath.Join(root, "go-wrapper")
	callsPath := filepath.Join(root, "get-calls")
	wrapper := fmt.Sprintf(`#!/bin/sh
if [ "$1" = get ]; then printf '%%s\n' "$*" >> %q; fi
exec %q "$@"
`, callsPath, realGo)
	if err := os.WriteFile(goPath, []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	err := raiseForeignFile(context.Background(), modPath, "go.mod", goPath, env, func(string) bool { return false }, &log, warn)
	if err != nil {
		t.Fatal(err)
	}
	mod, err := os.ReadFile(modPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"example.com/mod/a v1.1.0", "example.com/mod/b v1.2.0", "example.com/mod/c v1.2.0"} {
		if !strings.Contains(string(mod), want) {
			t.Errorf("go.mod missing %q:\n%s", want, mod)
		}
	}
	if len(warnings) != 0 {
		t.Errorf("warnings = %#v", warnings)
	}
	calls, err := os.ReadFile(callsPath)
	if err != nil {
		t.Fatal(err)
	}
	getCalls := strings.Split(strings.TrimSpace(string(calls)), "\n")
	if len(getCalls) != 3 || !strings.Contains(getCalls[0], "example.com/mod/b@v1.1.0") || strings.Contains(getCalls[1], "example.com/mod/b@") || !strings.Contains(getCalls[1], "example.com/mod/c@v1.1.0") || strings.Contains(getCalls[2], "example.com/mod/c@") {
		t.Errorf("go get calls did not remove the direct then indirect conflicting pins: %q", calls)
	}
	for _, want := range []string{"example.com/mod/a v1.0.0 -> v1.1.0", "example.com/mod/b v1.0.0 -> v1.2.0", "example.com/mod/c v1.0.0 -> v1.2.0"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("log missing actual raise %q: %s", want, log.String())
		}
	}
}

func TestForeignRaiseOtherGoGetFailureRollsBack(t *testing.T) {
	root, modPath, env := makeForeignProxyFixture(t)
	proxy := filepath.Join(root, "proxy")
	addForeignProxyVersion(t, proxy, "example.com/mod/a", "v1.0.0", "module example.com/mod/a\n\ngo 1.21\n")
	addForeignProxyVersion(t, proxy, "example.com/mod/a", "v1.1.0", "module example.com/mod/a\n\ngo 1.21\n")
	if err := os.Remove(filepath.Join(proxy, "example.com", "mod", "a", "@v", "v1.1.0.zip")); err != nil {
		t.Fatal(err)
	}
	writeProxyConsumer(t, modPath, "module example.com/consumer\n\ngo 1.21\n\nrequire example.com/mod/a v1.0.0\n", map[string]string{"a": "a"})
	sumPath := filepath.Join(filepath.Dir(modPath), "go.sum")
	oldSum := []byte("user go.sum bytes\n")
	if err := os.WriteFile(sumPath, oldSum, 0o600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(modPath)
	var warnings []string
	warn := func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) }
	if err := raiseForeignFile(context.Background(), modPath, "go.mod", execLookPathGo(t), env, func(string) bool { return false }, &strings.Builder{}, warn); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(modPath); string(got) != string(before) {
		t.Errorf("failed get was not rolled back: %s", got)
	}
	if got, _ := os.ReadFile(sumPath); string(got) != string(oldSum) {
		t.Errorf("failed get did not restore go.sum byte for byte: %q", got)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "rolled back") {
		t.Fatalf("warnings = %#v", warnings)
	}
}

func TestForeignRaiseLeavesReplacedModuleAndRaisesOthers(t *testing.T) {
	root, modPath, env := makeForeignProxyFixture(t)
	proxy := filepath.Join(root, "proxy")
	for _, version := range []string{"v1.0.0", "v1.1.0"} {
		addForeignProxyVersion(t, proxy, "example.com/mod/a", version, "module example.com/mod/a\n\ngo 1.21\n")
	}
	addForeignProxyVersion(t, proxy, "example.com/mod/b", "v1.0.0", "module example.com/mod/b\n\ngo 1.21\n")
	addForeignProxyVersion(t, proxy, "example.com/mod/b", "v1.1.0", "module example.com/mod/b\n\ngo 1.21\n\nrequire example.com/mod/a v1.1.0\n")
	writeProxyConsumer(t, modPath, `module example.com/consumer

go 1.21

require (
	example.com/mod/a v1.0.0
	example.com/mod/b v1.0.0
)

replace example.com/mod/a => example.com/mod/a v1.0.0
`, map[string]string{"a": "a", "b": "b"})
	var warnings []string
	var log strings.Builder
	warn := func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) }
	if err := raiseForeignFile(context.Background(), modPath, "go.mod", execLookPathGo(t), env, func(string) bool { return false }, &log, warn); err != nil {
		t.Fatal(err)
	}
	mod, _ := os.ReadFile(modPath)
	parsed, err := modfile.Parse(modPath, mod, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !hasRequirement(parsed, "example.com/mod/a", "v1.1.0") || !hasRequirement(parsed, "example.com/mod/b", "v1.1.0") {
		t.Errorf("require versions were not raised transitively:\n%s", mod)
	}
	if len(parsed.Replace) != 1 || parsed.Replace[0].Old.Path != "example.com/mod/a" || parsed.Replace[0].Old.Version != "" || parsed.Replace[0].New.Path != "example.com/mod/a" || parsed.Replace[0].New.Version != "v1.0.0" {
		t.Errorf("replace directive changed: %#v", parsed.Replace)
	}
	cmd := exec.Command(execLookPathGo(t), "list", "-m", "-json", "example.com/mod/a")
	cmd.Dir = filepath.Dir(modPath)
	cmd.Env = mergeTestEnv(os.Environ(), env)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -m: %v", err)
	}
	var listed struct {
		Version string
		Replace *struct {
			Version string
		}
	}
	if err := json.Unmarshal(out, &listed); err != nil {
		t.Fatal(err)
	}
	if listed.Version != "v1.1.0" || listed.Replace == nil || listed.Replace.Version != "v1.0.0" {
		t.Errorf("go list -m did not resolve through replace: %+v", listed)
	}
	if strings.Contains(log.String(), "example.com/mod/a") || !strings.Contains(log.String(), "example.com/mod/b v1.0.0 -> v1.1.0") {
		t.Errorf("the log names the replaced module or not the raised one: %q", log.String())
	}
}

func TestForeignRaiseStopsWhenPinsAreExhausted(t *testing.T) {
	dir := t.TempDir()
	modPath := filepath.Join(dir, "go.mod")
	mod := "module example.com/consumer\n\ngo 1.21\n\nrequire (\n example.com/a v1.1.0\n example.com/b v1.1.0\n)\n"
	if err := os.WriteFile(modPath, []byte(mod), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
if [ "$1" = list ]; then
 printf '%s\n' '{"Path":"example.com/a","Version":"v1.2.0"}' '{"Path":"example.com/b","Version":"v1.2.0"}'
 exit 0
fi
	if [ "$1" = get ]; then
	 n=$(cat calls 2>/dev/null || echo 0)
	 n=$((n + 1))
	 echo "$n" > calls
		case "$n" in
		  1) echo 'go: example.com/a@v1.2.0 requires example.com/b@v1.3.0, not example.com/b@v1.2.0' >&2 ;;
		  2) echo 'go: example.com/b@v1.2.0 requires example.com/a@v1.3.0, not example.com/a@v1.2.0' >&2 ;;
		  *) echo 'unexpected extra go get invocation' >&2 ;;
		 esac
	 exit 1
fi
exit 0
`
	goPath := filepath.Join(dir, "go")
	if err := os.WriteFile(goPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	var warnings []string
	warn := func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) }
	if err := raiseForeignFile(context.Background(), modPath, "go.mod", goPath, nil, func(string) bool { return false }, &strings.Builder{}, warn); err != nil {
		t.Fatal(err)
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if strings.TrimSpace(string(calls)) != "2" {
		t.Errorf("get calls = %q, want initial attempt plus one retry then stop before invoking go without pins", calls)
	}
	if got, _ := os.ReadFile(modPath); string(got) != mod {
		t.Errorf("not rolled back: %s", got)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "rolled back") {
		t.Errorf("warnings = %#v", warnings)
	}
}

func TestForeignVersionConflictScansLinesAndMatchesExactPin(t *testing.T) {
	pins := []candidate{{path: "example.com/a", version: "v2.0.0"}, {path: "example.com/b/v2", version: "v2.3.0"}}
	output := "go: example.com/x@v1.0.0 requires example.com/a@v2.1.0, not example.com/a@v1.9.0\n" +
		"go: example.com/a@v2.0.0 indirectly requires example.com/b/v2@v2.4.0, not example.com/b/v2@v2.3.0\n"
	got, ok := foreignVersionConflict(output, pins)
	if !ok || got != pins[1] {
		t.Fatalf("foreignVersionConflict = (%+v, %v), want exact second pin %+v", got, ok, pins[1])
	}
	for _, noMatch := range []string{
		"go: example.com/a@v2.0.0 requires example.com/a@v2.1.0, not example.com/a@none",
		"go: example.com/a@v2.0.0 requires example.com/a@v2.1.0, not example.com/a@v1.9.0",
	} {
		if pin, ok := foreignVersionConflict(noMatch, pins[:1]); ok {
			t.Errorf("matched non-pin conflict %q as %+v", noMatch, pin)
		}
	}
}

func TestForeignRaiseDowngradeRollsBackExactFiles(t *testing.T) {
	dir := t.TempDir()
	modPath := filepath.Join(dir, "go.mod")
	sumPath := filepath.Join(dir, "go.sum")
	mod := []byte("module example.com/consumer\n\ngo 1.21\n\nrequire (\n\texample.com/foreign v1.2.0\n\texample.com/other v1.2.0\n)\n")
	sum := []byte("example.com/foreign v1.2.0 h1:original-bytes\n")
	if err := os.WriteFile(modPath, mod, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sumPath, sum, 0o600); err != nil {
		t.Fatal(err)
	}
	goPath := filepath.Join(dir, "go")
	script := `#!/bin/sh
if [ "$1" = list ]; then
  printf '%s\n' '{"Path":"example.com/foreign","Version":"v1.3.0"}' '{"Path":"example.com/other","Version":"v1.2.0"}'
  exit 0
fi
if [ "$1" = get ]; then
  printf '%s\n' 'module example.com/consumer' '' 'go 1.21' '' 'require (' 'example.com/foreign v1.3.0' 'example.com/other v1.1.0' ')' > go.mod
  printf '%s\n' 'modified go.sum' > go.sum
  exit 0
fi
exit 0
`
	if err := os.WriteFile(goPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	var warnings []string
	warn := func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) }
	if err := raiseForeignFile(context.Background(), modPath, "go.mod", goPath, nil, func(string) bool { return false }, &strings.Builder{}, warn); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(modPath); !bytes.Equal(got, mod) {
		t.Errorf("downgrade did not restore go.mod byte for byte: %q", got)
	}
	if got, _ := os.ReadFile(sumPath); !bytes.Equal(got, sum) {
		t.Errorf("downgrade did not restore go.sum byte for byte: %q", got)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "module example.com/other was downgraded") {
		t.Errorf("warnings = %#v", warnings)
	}
}

func TestForeignRaiseInvalidGoModAfterTidyRestoresFiles(t *testing.T) {
	dir := t.TempDir()
	modPath := filepath.Join(dir, "go.mod")
	sumPath := filepath.Join(dir, "go.sum")
	mod := []byte("module example.com/consumer\n\ngo 1.21\n\nrequire example.com/foreign v1.0.0\n")
	sum := []byte("example.com/foreign v1.0.0 h1:original\n")
	if err := os.WriteFile(modPath, mod, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sumPath, sum, 0o600); err != nil {
		t.Fatal(err)
	}
	goPath := filepath.Join(dir, "go")
	script := `#!/bin/sh
if [ "$1" = list ]; then
  printf '%s\n' '{"Path":"example.com/foreign","Version":"v1.1.0"}'
  exit 0
fi
if [ "$1" = mod ] && [ "$2" = tidy ]; then
  printf '%s\n' 'not a go.mod' > go.mod
  printf '%s\n' 'changed sum' > go.sum
fi
exit 0
`
	if err := os.WriteFile(goPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	warn := func(string, ...any) {}
	err := raiseForeignFile(context.Background(), modPath, "go.mod", goPath, nil, func(string) bool { return false }, &strings.Builder{}, warn)
	if err == nil || !strings.Contains(err.Error(), "parsing go.mod after foreign raise") {
		t.Fatalf("error = %v, want post-tidy parse error", err)
	}
	if got, _ := os.ReadFile(modPath); !bytes.Equal(got, mod) {
		t.Errorf("parse failure did not restore go.mod byte for byte: %q", got)
	}
	if got, _ := os.ReadFile(sumPath); !bytes.Equal(got, sum) {
		t.Errorf("parse failure did not restore go.sum byte for byte: %q", got)
	}
}

func TestForeignRaiseUnreadableGoModAfterTidyRestoresBothFiles(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a write-only file")
	}
	dir := t.TempDir()
	modPath := filepath.Join(dir, "go.mod")
	sumPath := filepath.Join(dir, "go.sum")
	mod := []byte("module example.com/consumer\n\ngo 1.21\n\nrequire example.com/foreign v1.0.0\n")
	sum := []byte("example.com/foreign v1.0.0 h1:original\n")
	for path, data := range map[string][]byte{modPath: mod, sumPath: sum} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	goPath := filepath.Join(dir, "go")
	script := `#!/bin/sh
if [ "$1" = list ]; then
  printf '%s\n' '{"Path":"example.com/foreign","Version":"v1.1.0"}'
  exit 0
fi
if [ "$1" = mod ] && [ "$2" = tidy ]; then
  printf '%s\n' 'raised' > go.mod
  printf '%s\n' 'changed sum' > go.sum
  chmod 0200 go.mod go.sum
fi
exit 0
`
	if err := os.WriteFile(goPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	err := raiseForeignFile(context.Background(), modPath, "go.mod", goPath, nil, func(string) bool { return false }, &strings.Builder{}, func(string, ...any) {})
	if err == nil || !strings.Contains(err.Error(), "reading raised go.mod") {
		t.Fatalf("error = %v, want the read error", err)
	}
	for path, want := range map[string][]byte{modPath: mod, sumPath: sum} {
		if err := os.Chmod(path, 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s not restored: %q, %v", filepath.Base(path), got, err)
		}
	}
}

func makeForeignProxyFixture(t *testing.T) (string, string, []string) {
	t.Helper()
	root := t.TempDir()
	proxy := filepath.Join(root, "proxy")
	modPath := filepath.Join(root, "consumer", "go.mod")
	if err := os.MkdirAll(filepath.Dir(modPath), 0o700); err != nil {
		t.Fatal(err)
	}
	gopath := filepath.Join(root, "gopath")
	t.Cleanup(func() {
		_ = filepath.Walk(gopath, func(path string, info os.FileInfo, err error) error {
			if err == nil {
				mode := os.FileMode(0o600)
				if info.IsDir() {
					mode = 0o700
				}
				_ = os.Chmod(path, mode)
			}
			return nil
		})
	})
	return root, modPath, []string{
		"GOPROXY=file://" + proxy,
		"GONOSUMDB=*",
		"GOSUMDB=off",
		"GOFLAGS=-mod=mod",
		"GOPATH=" + gopath,
		"GOMODCACHE=" + filepath.Join(gopath, "pkg", "mod"),
	}
}

func writeProxyConsumer(t *testing.T, modPath, mod string, imports map[string]string) {
	t.Helper()
	if err := os.WriteFile(modPath, []byte(mod), 0o600); err != nil {
		t.Fatal(err)
	}
	var source strings.Builder
	source.WriteString("package consumer\nimport (\n")
	for path := range imports {
		fmt.Fprintf(&source, "_ %q\n", "example.com/mod/"+path)
	}
	source.WriteString(")\n")
	if err := os.WriteFile(filepath.Join(filepath.Dir(modPath), "consumer.go"), []byte(source.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func addForeignProxyVersion(t *testing.T, proxy, modulePath, version, moduleFile string) {
	t.Helper()
	versionDir := filepath.Join(proxy, filepath.FromSlash(modulePath), "@v")
	if err := os.MkdirAll(versionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		version + ".mod":  []byte(moduleFile),
		version + ".info": mustJSON(t, map[string]string{"Version": version, "Time": "2026-01-01T00:00:00Z"}),
	} {
		if err := os.WriteFile(filepath.Join(versionDir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	listPath := filepath.Join(versionDir, "list")
	list, _ := os.ReadFile(listPath)
	if !strings.Contains(string(list), version) {
		list = append(list, []byte(version+"\n")...)
	}
	if err := os.WriteFile(listPath, list, 0o600); err != nil {
		t.Fatal(err)
	}
	zipPath, err := os.Create(filepath.Join(versionDir, version+".zip"))
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zipPath)
	for name, content := range map[string]string{"go.mod": moduleFile, "lib.go": "package lib\n"} {
		f, err := zw.Create(modulePath + "@" + version + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(f, content); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zipPath.Close(); err != nil {
		t.Fatal(err)
	}
}

func removeForeignProxyVersionFromList(t *testing.T, proxy, modulePath, version string) {
	t.Helper()
	listPath := filepath.Join(proxy, filepath.FromSlash(modulePath), "@v", "list")
	list, err := os.ReadFile(listPath)
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for listed := range strings.SplitSeq(strings.TrimSpace(string(list)), "\n") {
		if listed != version && listed != "" {
			kept = append(kept, listed)
		}
	}
	if err := os.WriteFile(listPath, []byte(strings.Join(kept, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func execLookPathGo(t *testing.T) string {
	t.Helper()
	goPath, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	return goPath
}

func hasRequirement(f *modfile.File, path, version string) bool {
	for _, req := range f.Require {
		if req.Mod.Path == path && req.Mod.Version == version {
			return true
		}
	}
	return false
}

func mergeTestEnv(base, overrides []string) []string {
	values := make(map[string]string, len(base)+len(overrides))
	order := make([]string, 0, len(base)+len(overrides))
	for _, entry := range append(append([]string(nil), base...), overrides...) {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, exists := values[key]; !exists {
			order = append(order, key)
		}
		values[key] = value
	}
	merged := make([]string, 0, len(values))
	for _, key := range order {
		merged = append(merged, key+"="+values[key])
	}
	return merged
}

func TestEnvWithNameCaseByOS(t *testing.T) {
	env := []string{"GOWORK=old", "gowork=lower", "PATH=/bin"}
	for _, tc := range []struct {
		goos string
		want []string
	}{
		{"linux", []string{"gowork=lower", "PATH=/bin", "GOWORK=off"}},
		{"windows", []string{"PATH=/bin", "GOWORK=off"}},
	} {
		if got := envWithForOS(env, "GOWORK", "off", tc.goos); !slices.Equal(got, tc.want) {
			t.Errorf("envWithForOS on %s = %#v, want %#v", tc.goos, got, tc.want)
		}
	}
}

func TestForeignGoGetFailureRestoresExactFiles(t *testing.T) {
	dir := t.TempDir()
	modPath := filepath.Join(dir, "go.mod")
	sumPath := filepath.Join(dir, "go.sum")
	mod := "module example.com/consumer\n\ngo 1.21\n\nrequire example.com/foreign v1.0.0\n"
	sum := "example.com/foreign v1.0.0 h1:old\n"
	if err := os.WriteFile(modPath, []byte(mod), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sumPath, []byte(sum), 0o600); err != nil {
		t.Fatal(err)
	}
	goPath := filepath.Join(dir, "go")
	script := `#!/bin/sh
if [ "$1" = list ]; then
  printf '%s\n' '{"Path":"example.com/foreign","Version":"v1.1.0"}'
  exit 0
fi
if [ "$1" = get ]; then
  printf '%s\n' 'module example.com/consumer' '' 'go 1.21' '' 'require example.com/foreign v1.1.0' > go.mod
  printf '%s\n' 'example.com/foreign v1.1.0 h1:new' > go.sum
  echo 'simulated API incompatibility' >&2
  exit 1
fi
exit 0
`
	if err := os.WriteFile(goPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	var warnings []string
	warn := func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) }
	if err := raiseForeignFile(context.Background(), modPath, "go.mod", goPath, []string{}, func(string) bool { return false }, &strings.Builder{}, warn); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(modPath); string(got) != mod {
		t.Errorf("go.mod not restored byte for byte: %q", got)
	}
	if got, _ := os.ReadFile(sumPath); string(got) != sum {
		t.Errorf("go.sum not restored byte for byte: %q", got)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "example.com/foreign") || !strings.Contains(warnings[0], "simulated API incompatibility") {
		t.Errorf("warning = %#v", warnings)
	}
}

func TestForeignGoTidyFailureRestoresPreListSnapshot(t *testing.T) {
	dir := t.TempDir()
	modPath := filepath.Join(dir, "go.mod")
	sumPath := filepath.Join(dir, "go.sum")
	mod := "module example.com/consumer\n\nrequire example.com/foreign v1.0.0\n\n// user's uncommitted edit\n"
	sum := "user's go.sum bytes\n"
	if err := os.WriteFile(modPath, []byte(mod), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sumPath, []byte(sum), 0o600); err != nil {
		t.Fatal(err)
	}
	goPath := filepath.Join(dir, "go")
	script := `#!/bin/sh
if [ "$1" = list ]; then
  printf '%s\n' 'module example.com/consumer' '' 'go 1.21' '' 'require example.com/foreign v1.0.0' > go.mod
  printf '%s\n' 'transient from list' > go.sum
  printf '%s\n' '{"Path":"example.com/foreign","Version":"v1.1.0"}'
  exit 0
fi
if [ "$1" = get ]; then
  printf '%s\n' 'module example.com/consumer' '' 'go 1.21' '' 'require example.com/foreign v1.1.0' > go.mod
  printf '%s\n' 'transient from get' > go.sum
  exit 0
fi
if [ "$1" = mod ] && [ "$2" = tidy ]; then
  printf '%s\n' 'partial tidy changed go.mod' > go.mod
  printf '%s\n' 'partial tidy changed go.sum' > go.sum
  echo 'tidy failed after partial edits' >&2
  exit 1
fi
exit 0
`
	if err := os.WriteFile(goPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	var warnings []string
	warn := func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) }
	if err := raiseForeignFile(context.Background(), modPath, "go.mod", goPath, []string{}, func(string) bool { return false }, &strings.Builder{}, warn); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(modPath); string(got) != mod {
		t.Errorf("go.mod did not restore pre-list bytes: %q", got)
	}
	if got, _ := os.ReadFile(sumPath); string(got) != sum {
		t.Errorf("go.sum did not restore pre-list bytes: %q", got)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "tidy failed after partial edits") {
		t.Errorf("warning = %#v", warnings)
	}
}

func TestForeignGoDoesNotRewriteUnchangedReadOnlyFiles(t *testing.T) {
	for _, offline := range []bool{false, true} {
		name := "no update"
		if offline {
			name = "offline"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			modPath := filepath.Join(dir, "go.mod")
			sumPath := filepath.Join(dir, "go.sum")
			mod := "module example.com/consumer\n\ngo 1.21\n\nrequire example.com/foreign v1.0.0\n"
			sum := "example.com/foreign v1.0.0 h1:old\n"
			if err := os.WriteFile(modPath, []byte(mod), 0o444); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(sumPath, []byte(sum), 0o444); err != nil {
				t.Fatal(err)
			}
			stamp := time.Unix(946684800, 0)
			for _, path := range []string{modPath, sumPath} {
				if err := os.Chtimes(path, stamp, stamp); err != nil {
					t.Fatal(err)
				}
			}
			goPath := filepath.Join(dir, "go")
			script := `#!/bin/sh
if [ "$1" = list ]; then
  if [ "$GO_FAKE_OFFLINE" = 1 ]; then
    echo 'proxy unavailable' >&2
    exit 1
  fi
  printf '%s\n' '{"Path":"example.com/foreign","Version":"v1.0.0"}'
fi
exit 0
`
			if err := os.WriteFile(goPath, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			env := []string{}
			if offline {
				env = append(env, "GO_FAKE_OFFLINE=1")
			}
			var warnings []string
			warn := func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) }
			err := raiseForeignFile(context.Background(), modPath, "go.mod", goPath, env, func(string) bool { return false }, &strings.Builder{}, warn)
			if offline {
				if err != nil {
					t.Fatalf("offline foreign step: %v", err)
				}
				if len(warnings) != 1 || !strings.Contains(warnings[0], "proxy unavailable") {
					t.Fatalf("offline warning = %#v", warnings)
				}
			} else if err != nil {
				t.Fatalf("no-update foreign step: %v", err)
			}
			for _, path := range []string{modPath, sumPath} {
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if !info.ModTime().Equal(stamp) {
					t.Errorf("%s was rewritten: mtime %v, want %v", filepath.Base(path), info.ModTime(), stamp)
				}
				if info.Mode().Perm() != 0o444 {
					t.Errorf("%s mode = %o, want read-only 444", filepath.Base(path), info.Mode().Perm())
				}
			}
		})
	}
}

func TestForeignGoWithoutGoDirectiveCanRaise(t *testing.T) {
	dir := t.TempDir()
	modPath := filepath.Join(dir, "go.mod")
	mod := "module example.com/consumer\n\nrequire example.com/foreign v1.0.0\n"
	if err := os.WriteFile(modPath, []byte(mod), 0o600); err != nil {
		t.Fatal(err)
	}
	goPath := filepath.Join(dir, "go")
	script := `#!/bin/sh
if [ "$1" = list ]; then
  printf '%s\n' '{"Path":"example.com/foreign","Version":"v1.1.0"}'
elif [ "$1" = get ]; then
  printf '%s\n' 'module example.com/consumer' '' 'require example.com/foreign v1.1.0' > go.mod
fi
exit 0
`
	if err := os.WriteFile(goPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	warn := func(string, ...any) {}
	if err := raiseForeignFile(context.Background(), modPath, "go.mod", goPath, []string{}, func(string) bool { return false }, &strings.Builder{}, warn); err != nil {
		t.Fatalf("raise without go directive: %v", err)
	}
	if got, _ := os.ReadFile(modPath); !strings.Contains(string(got), "v1.1.0") {
		t.Errorf("raise did not happen: %q", got)
	}
}

func TestForeignGoQueriesOnlyNonOwnModules(t *testing.T) {
	dir := t.TempDir()
	modPath := filepath.Join(dir, "go.mod")
	mod := "module example.com/consumer\n\ngo 1.21\n\nrequire (\n\texample.com/own/lib v1.0.0\n\texample.com/foreign/lib v1.0.0\n)\n"
	if err := os.WriteFile(modPath, []byte(mod), 0o600); err != nil {
		t.Fatal(err)
	}
	goPath := filepath.Join(dir, "go")
	logPath := filepath.Join(dir, "calls")
	script := `#!/bin/sh
printf '%s %s\n' "$1" "$*" >> calls
if [ "$1" = list ]; then
  printf '%s\n' '{"Path":"example.com/foreign/lib","Version":"v1.1.0"}'
fi
exit 0
`
	if err := os.WriteFile(goPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	var warnings []string
	warn := func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) }
	own := func(path string) bool { return strings.HasPrefix(path, "example.com/own/") }
	if err := raiseForeignFile(context.Background(), modPath, "go.mod", goPath, []string{}, own, &strings.Builder{}, warn); err != nil {
		t.Fatal(err)
	}
	calls, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(calls), "example.com/own/lib@latest") || !strings.Contains(string(calls), "example.com/foreign/lib@latest") {
		t.Errorf("foreign pass queried wrong modules: %s", calls)
	}
	if !strings.Contains(string(calls), "get get example.com/foreign/lib@v1.1.0") || strings.Contains(string(calls), "own/lib@") {
		t.Errorf("foreign pass sent wrong upgrade request: %s", calls)
	}
}

func TestForeignGoToolchainOnlyChangeRollsBack(t *testing.T) {
	dir := t.TempDir()
	modPath := filepath.Join(dir, "go.mod")
	mod := "module example.com/consumer\n\ngo 1.21\n\nrequire example.com/foreign v1.0.0\n"
	if err := os.WriteFile(modPath, []byte(mod), 0o600); err != nil {
		t.Fatal(err)
	}
	goPath := filepath.Join(dir, "go")
	script := `#!/bin/sh
if [ "$1" = list ]; then
  printf '%s\n' '{"Path":"example.com/foreign","Version":"v1.1.0"}'
elif [ "$1" = get ]; then
  printf '%s\n' 'module example.com/consumer' '' 'go 1.21' 'toolchain go1.99.0' '' 'require example.com/foreign v1.1.0' > go.mod
fi
exit 0
`
	if err := os.WriteFile(goPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	var warnings []string
	warn := func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) }
	if err := raiseForeignFile(context.Background(), modPath, "go.mod", goPath, []string{}, func(string) bool { return false }, &strings.Builder{}, warn); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(modPath); string(got) != mod {
		t.Errorf("toolchain-only change was not rolled back: %q", got)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "go/toolchain directive changed") {
		t.Errorf("warning = %#v", warnings)
	}
}

func TestSelectCandidates(t *testing.T) {
	const gomod = `module example.com/own/app

go 1.21

require (
	example.com/own/app v1.0.0
	example.com/own/lib v1.2.0
	example.com/own/local v1.0.0
	example.com/own/replaced v1.0.0
	example.com/ownish/lib v1.0.0
	example.com/other/lib v1.0.0
)

replace example.com/own/local v1.0.0 => ../local
replace example.com/own/replaced => ../replaced
`
	got, err := selectCandidates([]byte(gomod), userconfig.Modules{Latest: []string{"example.com/own"}}.IsLatest)
	if err != nil {
		t.Fatal(err)
	}
	want := []candidate{{"example.com/own/lib", "v1.2.0"}}
	if len(got) != len(want) || (len(got) > 0 && got[0] != want[0]) {
		t.Fatalf("candidates: %#v, want %#v", got, want)
	}
}

func TestFormatRaisedModules(t *testing.T) {
	got := formatRaisedModules(
		[]candidate{{path: "example.com/akit", version: "v1.0.0"}, {path: "example.com/graft/v2", version: "v2.0.0"}},
		map[string]LatestModule{"example.com/akit": {Version: "v1.1.0"}, "example.com/graft/v2": {Version: "v2.1.0"}},
	)
	const want = "example.com/akit v1.0.0 -> v1.1.0, example.com/graft/v2 v2.0.0 -> v2.1.0"
	if got != want || strings.Contains(got, "\n") {
		t.Fatalf("formatRaisedModules = %q, want one line %q", got, want)
	}
}

func TestForeignUpgradeKeepsMajorAndVersionShape(t *testing.T) {
	for _, tc := range []struct {
		current, latest string
		want            bool
	}{
		{"v1.2.0", "v1.3.0", true},
		{"v1.2.0", "v2.0.0", false},
		{"v1.2.0", "v2.0.0+incompatible", false},
		{"v1.2.0", "v1.3.1-0.20260102000000-222222222222", false},
		{"v0.0.0-20260101000000-111111111111", "v0.0.0-20260102000000-222222222222", true},
	} {
		if got := foreignUpgrade(tc.current, tc.latest); got != tc.want {
			t.Errorf("foreignUpgrade(%q, %q) = %t, want %t", tc.current, tc.latest, got, tc.want)
		}
	}
}
