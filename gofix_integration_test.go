package main

import (
	"path/filepath"
	"strings"
	"testing"
)

const fixGoMod = "module example.com/fixcase\n\ngo 1.26\n"

// fixDue has a loop go fix rewrites to a range over an int.
const fixDue = "package main\n\nfunc main() {\n\tfor i := 0; i < 3; i++ {\n\t\tprintln(i)\n\t}\n}\n"

// TestGoFixIsOffByDefault: a gate without go_fix leaves go fix's rewrites
// alone.
func TestGoFixIsOffByDefault(t *testing.T) {
	t.Parallel()
	f := vetRepo(t, "", map[string]string{"go.mod": fixGoMod, "main.go": fixDue})
	if out := f.mustGraft("gate"); strings.Contains(out, "go fix") {
		t.Errorf("go fix ran:\n%s", out)
	}
}

// TestGoFixPrintsItsDiffAndTheGatePasses: with go_fix, the gate prints the
// rewrites go fix would make, after vet, with what to do, on every run, and
// the commit is made; a gate that answers from its saved pass prints them
// too.
func TestGoFixPrintsItsDiffAndTheGatePasses(t *testing.T) {
	t.Parallel()
	f := vetRepo(t, "go_fix: {enabled: true}\n", map[string]string{"go.mod": fixGoMod, "main.go": fixDue + "\nfunc  unformatted() {}\n"})
	finding := func(when, out string) {
		t.Helper()
		for _, want := range []string{"+\tfor i := range 3 {", "run go fix ./... in the module, again until go fix -diff ./... is empty",
			"gofmt would change these files, the gate goes on:\nmain.go\n", "run gofmt -w <files>"} {
			if strings.Count(out, want) != 1 {
				t.Errorf("%s: want %q once in:\n%s", when, want, out)
			}
		}
	}
	finding("gate", f.mustGraft("gate"))
	f.mustGraft("commit", "-m", "feat: a loop")
	if n := f.commitCount(); n != 1 {
		t.Fatalf("%d commits, want the one with the findings", n)
	}
	finding("gate of the commit", f.mustGraft("gate"))
	out := f.mustGraft("gate")
	if !strings.Contains(out, "passed on this tree") {
		t.Fatalf("the gate did not answer from its pass:\n%s", out)
	}
	finding("saved pass", out)
}

// TestGoFixRewritesThatOverlapPassTheGate: go fix makes one of two rewrites of
// a place, says it skipped the other and exits 1, with or without a diff. That
// is a finding too, unless another package does not compile.
func TestGoFixRewritesThatOverlapPassTheGate(t *testing.T) {
	t.Parallel()
	overlap := func(name string) string {
		return "package " + name + "\n\nimport \"reflect\"\n\nvar T = reflect.TypeOf((*map[string]interface{})(nil)).Elem()\n"
	}
	const skipped = "fixes skipped"
	for _, c := range []struct {
		name  string
		files map[string]string
		fails bool
	}{
		{"alone", map[string]string{"p/p.go": overlap("p")}, false},
		{"beside a diff", map[string]string{"p/p.go": overlap("p"), "main.go": fixDue}, false},
		{"beside a broken package", map[string]string{"p/p.go": overlap("p"), "bad/bad.go": "package bad\n\nfunc F() int { return \"x\" }\n"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.files["go.mod"] = fixGoMod
			f := vetRepo(t, "go_vet: {enabled: false, reason: synthetic test project}\ngo_fix: {enabled: true}\n", c.files)
			out, code := f.graft("", "gate")
			if (code != 0) != c.fails || !strings.Contains(out, skipped) {
				t.Errorf("exit %d, want a failure: %t, and %q in:\n%s", code, c.fails, skipped, out)
			}
		})
	}
}

// TestGoFixOfABrokenPackageFailsTheGate: a package that does not compile is
// no finding, though go fix prints another package's diff with its error.
func TestGoFixOfABrokenPackageFailsTheGate(t *testing.T) {
	t.Parallel()
	f := vetRepo(t, "go_vet: {enabled: false, reason: synthetic test project}\ngo_fix: {enabled: true}\n", map[string]string{
		"go.mod": fixGoMod, "main.go": fixDue, "bad/bad.go": "package bad\n\nfunc F() int { return \"x\" }\n",
	})
	out, code := f.graft("", "gate")
	if code == 0 || !strings.Contains(out, `gate failed at "go fix -diff ./..."`) || !strings.Contains(out, "cannot use \"x\"") {
		t.Errorf("exit %d:\n%s", code, out)
	}
}

// TestGoFixRunsInEveryModuleWithoutVet: go_fix takes the modules go vet
// would, and runs with vet turned off.
func TestGoFixRunsInEveryModuleWithoutVet(t *testing.T) {
	t.Parallel()
	f := vetRepo(t, "go_vet: {enabled: false, reason: synthetic test project}\ngo_fix: {enabled: true}\n", map[string]string{
		"go.mod": fixGoMod, "main.go": vetBad,
		"tools/a/go.mod": fixGoMod, "tools/a/main.go": fixDue,
	})
	out := f.mustGraft("gate")
	if strings.Contains(out, "go vet") || !strings.Contains(out, "gate 1/4: go fix -diff ./...\n") ||
		!strings.Contains(out, "gate 2/4: go fix -diff ./... (tools/a)\n") || strings.Count(out, "+\tfor i := range 3 {") != 1 {
		t.Errorf("not every module checked:\n%s", out)
	}
}

// TestBuiltinGoFixTrimpathShowsThisTreesPaths checks the same cached analyzer
// result across two copies of one module: the gate retries a reported diff
// without -trimpath so the displayed patch names this tree.
func TestBuiltinGoFixTrimpathShowsThisTreesPaths(t *testing.T) {
	t.Parallel()
	skipGoToolchainInShort(t)
	f := vetRepo(t, "go_vet: {enabled: false, reason: synthetic test project}\ngo_fix: {enabled: true}\n", map[string]string{
		"go.mod":   fixGoMod,
		"pkg/p.go": "package pkg\n\nfunc F() { for i := 0; i < 3; i++ { println(i) } }\n",
	})
	second := vetCopy(t, f)
	f.env = append(f.env, "GOCACHE="+t.TempDir(), "GOFLAGS=")
	if out, code := f.graft("", "gate"); code != 0 || !strings.Contains(out, "pkg/p.go") {
		t.Fatalf("first copy's go fix did not report pkg/p.go (exit %d):\n%s", code, out)
	}
	firstPath := filepath.ToSlash(filepath.Join(f.work, "pkg/p.go"))
	firstRelative, err := filepath.Rel(second, filepath.Join(f.work, "pkg/p.go"))
	if err != nil {
		t.Fatal(err)
	}
	firstRelative = filepath.ToSlash(firstRelative)
	// Ask Go directly to expose the trimmed analyzer result before the gate
	// suppresses it. This also verifies that the second tree actually reuses
	// the first tree's cached result.
	trimmedOut, _ := f.exec(second, "", "go", "fix", "-trimpath", "-diff", "./...")
	if !strings.Contains(trimmedOut, firstPath) && !strings.Contains(trimmedOut, firstRelative) {
		t.Fatalf("trimmed go fix in second tree did not expose the first tree's cached path %q or %q:\n%s", firstPath, firstRelative, trimmedOut)
	}
	secondPath := filepath.ToSlash(filepath.Join(second, "pkg/p.go"))
	out, code := f.exec(second, "", graftBin, "gate")
	if code != 0 || !strings.Contains(out, secondPath) || strings.Contains(out, firstPath) || strings.Contains(out, firstRelative) {
		t.Fatalf("second copy's gate must show %q and neither %q nor %q (exit %d):\n%s", secondPath, firstPath, firstRelative, code, out)
	}
	if n := strings.Count(out, "graft: go fix -diff reported; rerun without -trimpath for this tree's paths"); n != 1 {
		t.Fatalf("rerun notice said %d times, want once:\n%s", n, out)
	}
}
