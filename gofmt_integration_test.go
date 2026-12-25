package main

import (
	"strings"
	"testing"
)

// fmtBad is a file gofmt would change.
const fmtBad = "package main\n\nfunc main()  {}\n"

// TestLightGofmtPrintsTheFilesAndTheGatePasses: the files gofmt would change
// are printed whole and the gate passes.
func TestLightGofmtPrintsTheFilesAndTheGatePasses(t *testing.T) {
	t.Parallel()
	f := vetRepo(t, "checks: {ignored_sources: {exceptions: [{path: 'gen/**', reason: generated fixture}]}}\n", map[string]string{
		"go.mod": vetGoMod, "main.go": fmtBad,
		"crlf.go": "package main\r\n\r\nfunc f() {}\r\n", "testdata/bad.go": fmtBad,
		".gitignore": "gen/\n", "gen/x.go": fmtBad,
		"tools/a/go.mod": vetGoMod, "tools/a/x.go": fmtBad, "tools/a/formed.go": "package main\n\nfunc g() {}\n",
		"notes/plain.go.txt": fmtBad,
	})
	out := f.mustGraft("gate")
	for _, want := range []string{"main.go", "tools/a/x.go", "gofmt -w"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q from gate output:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"testdata/bad.go", "gen/x.go", "crlf.go", "formed.go", "plain.go.txt"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("%s listed by gofmt gate:\n%s", unwanted, out)
		}
	}
}

// TestGofmtRunsWithoutVetAndSkipsExcludedModules: the check takes the
// modules go vet would, go_vet.exclude included, and runs with vet off.
func TestGofmtRunsWithoutVetAndSkipsExcludedModules(t *testing.T) {
	t.Parallel()
	f := vetRepo(t, "go_vet: {enabled: false, reason: synthetic test project}\n", map[string]string{
		"go.mod": vetGoMod, "main.go": fmtBad,
	})
	if out := f.mustGraft("gate"); strings.Contains(out, "go vet") || !strings.Contains(out, "gate 1/2: gofmt -l\n") || !strings.Contains(out, "main.go") {
		t.Errorf("gofmt without vet:\n%s", out)
	}

	f = vetRepo(t, "go_vet: {exclude: [tools/a], reason: generated code}\n", map[string]string{
		"go.mod": vetGoMod, "main.go": vetGood,
		"tools/a/go.mod": vetGoMod, "tools/a/x.go": fmtBad,
	})
	if out := f.mustGraft("gate"); !strings.Contains(out, "gofmt -l") || strings.Contains(out, "x.go") {
		t.Errorf("an excluded module checked, or no check:\n%s", out)
	}
}

// TestGofmtCanBeTurnedOff: go_fmt.enabled: false skips the check, and says so
// when it has no reason; a project without go.mod has no check.
func TestGofmtCanBeTurnedOff(t *testing.T) {
	t.Parallel()
	f := vetRepo(t, "go_fmt: {enabled: false, reason: synthetic test project}\n", map[string]string{"go.mod": vetGoMod, "main.go": fmtBad})
	if out := f.mustGraft("gate"); strings.Contains(out, "gofmt") {
		t.Errorf("go_fmt.enabled: false must skip the check:\n%s", out)
	}
	f = vetRepo(t, "go_fmt: {enabled: false}\n", map[string]string{"go.mod": vetGoMod, "main.go": fmtBad})
	if out := f.mustGraft("gate"); strings.Contains(out, "gofmt -l") || !strings.Contains(out, "go_fmt.reason") {
		t.Errorf("want the check skipped and the missing reason named:\n%s", out)
	}
	f = vetRepo(t, "", map[string]string{"main.go": fmtBad})
	if out := f.mustGraft("gate"); strings.Contains(out, "gofmt") {
		t.Errorf("a project without go.mod must not be checked:\n%s", out)
	}
}
