package tasks

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
)

// The paths of jest select test files inside the tree: a word of the tree's
// own name is in the absolute path of every file.
func TestJestPathArguments(t *testing.T) {
	root := filepath.Join(t.TempDir(), "PROJ-123-gift(1)")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	const plain, gift, route = "web/src/cart.test.js", "web/src/gift/item.test.js", "web/src/app/[id]/(main)/page.test.js"
	step := config.Step{Argv: []string{"npm", "test", "--", "--passWithNoTests", "{args}"}}
	if got, want := jestArgs(step, []string{filepath.Join(link, gift)}, link), jestArgs(step, []string{gift}, root); !slices.Equal(got, want) {
		t.Errorf("a path through the link of the tree = %q, want %q", got, want)
	}
	for _, tc := range []struct {
		arg  string
		want []string
	}{
		{"gift", []string{gift}},
		{"cart|item", []string{plain, gift}},
		{`src/.*/item\.test`, []string{gift}},
		{route, []string{route}},
		{"src/app/[id]/(main)", []string{route}},
		{"./" + plain, []string{plain}},
		{filepath.Join(root, plain), []string{plain}},
		{"PROJ-123", nil},
		{"missing", nil},
	} {
		for _, dir := range []string{root, link} {
			got := jestArgs(step, []string{tc.arg}, dir)
			if len(got) != 2 || got[1] != "--passWithNoTests=false" {
				t.Fatalf("jest arguments for %s = %q", tc.arg, got)
			}
			re, err := regexp.Compile(got[0])
			if err != nil {
				t.Fatal(err)
			}
			var selected []string
			for _, file := range []string{plain, gift, route} {
				if re.MatchString(filepath.Join(root, file)) {
					selected = append(selected, file)
				}
			}
			if !slices.Equal(selected, tc.want) {
				t.Errorf("%s in %s selects %q, want %q (%s)", tc.arg, dir, selected, tc.want, got[0])
			}
		}
	}
}

func TestJestArgumentsLeftAlone(t *testing.T) {
	step := config.Step{Argv: []string{"npx", "jest", "{args}"}}
	for _, tc := range []struct {
		step config.Step
		args string
	}{
		{step, ""},
		{step, "-h"},
		{step, "-t gift --no-cache"},
		{step, "--testNamePattern=gift -b"},
		{step, "--maxWorkers 2 --config jest.config.js"},
		{step, "--selectProjects web admin --no-cache"},
		{step, "--runTestsByPath web/a.test.js"},
		{step, "--findRelatedTests web/a.js web/b.js"},
		{config.Step{Shell: "npx jest --testPathPattern='{args}'"}, "gift"},
	} {
		args := strings.Fields(tc.args)
		if got := jestArgs(tc.step, args, t.TempDir()); !slices.Equal(got, args) {
			t.Errorf("jest arguments %q became %q", args, got)
		}
	}
	if got := jestArgs(step, []string{"gift", "--passWithNoTests"}, t.TempDir()); len(got) != 2 || got[1] != "--passWithNoTests" {
		t.Errorf("the caller's own --passWithNoTests is overridden: %q", got)
	}
	if got := jestArgs(step, []string{"-b", "--", "gift"}, t.TempDir()); len(got) != 4 || got[1] != "--passWithNoTests=false" || got[2] != "--" {
		t.Errorf("a flag for jest is among the paths: %q", got)
	}
}

// The step gets the arguments of jest, in its argv and in its shell line.
func TestJestStepSelectsInsideTheTree(t *testing.T) {
	for _, run := range []string{"[sh, run.sh, '{args}']", "'sh run.sh {args}'"} {
		p := newRecordProject(t, "tasks:\n  unit: {tests: jest, run: ["+run+"]}\n")
		p.write("run.sh", `printf '%s\n' "$@" > args
printf '{"testResults":[{"name":"%s","status":"passed","assertionResults":[{"fullName":"x","status":"passed"}]}]}' "$PWD/a.test.js" > "$GRAFT_TEST_REPORT"
`)
		r := NewRunner(p.root, p.cfg, io.Discard, io.Discard)
		err := r.Run(t.Context(), "unit", []string{"--no-cache", "gift"})
		if err := errors.Join(err, r.Close()); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(p.root, "args"))
		if want := "--no-cache\n^" + regexp.QuoteMeta(p.root) + "/.*(?:gift)\n--passWithNoTests=false\n"; err != nil || string(got) != want {
			t.Errorf("%s: arguments %q, %v; want %q", run, got, err, want)
		}
	}
}
