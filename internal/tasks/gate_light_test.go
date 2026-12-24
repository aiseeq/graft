package tasks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
)

func TestGoFmtLightReasonBound(t *testing.T) {
	if why := goFmtLightReason(lightGoFmtBytes, lightGoFmtFileBytes); !strings.HasPrefix(why, "gofmt is a light local gate check: 20.0 MiB of Go") {
		t.Errorf("gofmt over exactly the bound = %q, want light with its size", why)
	}
	if why := goFmtLightReason(lightGoFmtBytes+1, 1); why != "" {
		t.Errorf("gofmt over the bound and a byte = %q, want it to wait", why)
	}
	if why := goFmtLightReason(lightGoFmtFileBytes+1, lightGoFmtFileBytes+1); why != "" {
		t.Errorf("gofmt with a file over its bound = %q, want it to wait", why)
	}
}

func TestLexLightReasonBound(t *testing.T) {
	if why := lexLightReason(lightLexCodices); !strings.HasPrefix(why, "lex is a light local gate check: 2 codices") {
		t.Errorf("lex over exactly the bound = %q, want light", why)
	}
	if why := lexLightReason(lightLexCodices + 1); why != "" {
		t.Errorf("lex over a codex more than the bound = %q, want it to wait", why)
	}
}

// TestGoFmtLightSizesTheFilesGofmtReads: the size is that of the Go files
// gofmt checks, the excluded ones and other files left out, so a tree whose
// checked Go is over the bound waits.
func TestGoFmtLightSizesTheFilesGofmtReads(t *testing.T) {
	root := t.TempDir()
	write := func(name string, size int) {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		// Sparse: only the size counts.
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, int64(size)); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", 64)
	for i := range lightGoFmtBytes / lightGoFmtFileBytes {
		write(fmt.Sprintf("a%d.go", i), lightGoFmtFileBytes)
	}
	write("generated/big.go", 2*lightGoFmtBytes)
	write("notes.txt", 2*lightGoFmtBytes)
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	r := &Runner{Root: root, Config: &config.Config{GoVet: config.GoVet{Exclude: []string{"generated"}}}, Stdout: &bytes.Buffer{}}
	why, err := r.goFmtLight(context.Background(), []string{"."})
	if err != nil || !strings.HasPrefix(why, "gofmt is a light local gate check: 20.0 MiB") {
		t.Fatalf("gofmt over files that make up the bound = %q, %v; want light, the excluded and other files not counted", why, err)
	}
	write("c.go", 1)
	if why, err := r.goFmtLight(context.Background(), []string{"."}); err != nil || why != "" {
		t.Errorf("gofmt over the bound and a file more = %q, %v; want it to wait", why, err)
	}
	for i := range lightGoFmtBytes / lightGoFmtFileBytes {
		write(fmt.Sprintf("a%d.go", i), 1)
	}
	// The large file is neither the first nor the last of the list.
	write("a1.go", lightGoFmtFileBytes+1)
	if why, err := r.goFmtLight(context.Background(), []string{"."}); err != nil || why != "" {
		t.Errorf("gofmt with one file over its bound among small ones = %q, %v; want it to wait", why, err)
	}
}

// TestGoFmtLightFilesGoneFromTheTree: a tracked file deleted from the tree
// counts nothing, as gofmt skips it; one that cannot be sized is an error,
// not a light check.
func TestGoFmtLightFilesGoneFromTheTree(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "go.mod"), "module a\n")
	writeTestFile(t, filepath.Join(root, "gone.go"), "package a\n")
	writeTestFile(t, filepath.Join(root, "d/x.go"), "package d\n")
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.Remove(filepath.Join(root, "gone.go")); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Root: root, Config: &config.Config{}, Stdout: &bytes.Buffer{}}
	if why, err := r.goFmtLight(context.Background(), []string{"."}); err != nil || why == "" {
		t.Fatalf("gofmt with a deleted file = %q, %v; want light", why, err)
	}
	// d/x.go stays tracked under what is now a file.
	if err := os.RemoveAll(filepath.Join(root, "d")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, "d"), "")
	if why, err := r.goFmtLight(context.Background(), []string{"."}); err == nil || why != "" || !strings.Contains(err.Error(), "sizing Go file d/x.go") {
		t.Errorf("gofmt with a file that cannot be sized = %q, %v; want the error", why, err)
	}
}

func TestOnlyLightChecks(t *testing.T) {
	light := func(context.Context) (string, error) { return "light", nil }
	heavy := func(context.Context) (string, error) { return "", nil }
	broken := func(context.Context) (string, error) { return "light", errors.New("unsized") }
	fmtStep := func(f func(context.Context) (string, error)) gateStep {
		return gateStep{step: config.Step{Source: GoFmtSource}, light: f}
	}
	lexStep := gateStep{step: config.Step{Source: LexOutputsSource}, light: light}
	r := &Runner{}
	for _, tc := range []struct {
		name  string
		gate  []gateStep
		local []string
		want  bool
	}{
		{"both light", []gateStep{lexStep, fmtStep(light)}, []string{LexOutputsSource, GoFmtSource}, true},
		{"gofmt over its bound", []gateStep{lexStep, fmtStep(heavy)}, []string{LexOutputsSource, GoFmtSource}, false},
		{"gofmt not sized", []gateStep{fmtStep(broken)}, []string{GoFmtSource}, false},
		{"a config step here", []gateStep{fmtStep(light), {step: config.Step{Task: "unit"}}}, []string{GoFmtSource, "go test ./..."}, false},
		{"a config step named as gofmt", []gateStep{fmtStep(light)}, []string{GoFmtSource, GoFmtSource}, false},
		{"nothing here", []gateStep{{step: config.Step{Source: GoVetSource}}}, nil, false},
	} {
		if got := r.onlyLightChecks(context.Background(), tc.gate, tc.local); got != tc.want {
			t.Errorf("%s: onlyLightChecks = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSplitHereNamesTheLocalCheck(t *testing.T) {
	for _, tc := range []struct{ light, source, want string }{
		{"light", GoFmtSource, "light"},
		{"", GoFmtSource, "gofmt is a local gate check"},
		{"", LexOutputsSource, "lex is a local gate check"},
		{"", StaticcheckSource, ""},
	} {
		if got := splitHere(tc.light, &gateStep{step: config.Step{Source: tc.source}}); got != tc.want {
			t.Errorf("splitHere(%q, %s) = %q, want %q", tc.light, tc.source, got, tc.want)
		}
	}
}

// TestSplitLightWaitsUnsized: a check that cannot be sized waits and says
// why; one with no bound always waits.
func TestSplitLightWaitsUnsized(t *testing.T) {
	broken := &gateStep{step: config.Step{Source: GoFmtSource}, light: func(context.Context) (string, error) { return "light", errors.New("no tree") }}
	if why, err := splitLight(context.Background(), broken); why != "" || err == nil || err.Error() != "gofmt -l not sized for a light check: no tree" {
		t.Errorf("an unsized gofmt = %q, %v; want it to wait and say why", why, err)
	}
	if why, err := splitLight(context.Background(), &gateStep{step: config.Step{Source: StaticcheckSource}}); why != "" || err != nil {
		t.Errorf("a step without a bound = %q, %v; want it to wait", why, err)
	}
	light := &gateStep{step: config.Step{Source: GoFmtSource}, light: func(context.Context) (string, error) { return "light", nil }}
	if why, err := splitLight(context.Background(), light); why != "light" || err != nil {
		t.Errorf("a light gofmt = %q, %v; want light", why, err)
	}
}

func TestLexLightReasonNamesOneCodex(t *testing.T) {
	if why := lexLightReason(1); !strings.HasPrefix(why, "lex is a light local gate check: 1 codex, ") {
		t.Errorf("lex over one codex = %q", why)
	}
}
