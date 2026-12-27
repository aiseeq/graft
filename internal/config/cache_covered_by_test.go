package config

import (
	"strings"
	"testing"
)

func coveredByConfig(quickCache, fullCache, covered string) string {
	quickCache = strings.Trim(strings.TrimSpace(quickCache), "{} ")
	if quickCache != "" {
		quickCache += ", "
	}
	return "schema: 1\nversion: {mode: none}\ntasks:\n  quick:\n    cache: {" + quickCache + "covered_by: " + covered + "}\n    run: [[true]]\n  full:\n    cache: " + fullCache + "\n    run: [[true]]\n"
}

func TestCacheCoveredByParses(t *testing.T) {
	cfg, err := Parse([]byte(coveredByConfig("{}", "{}", "[full]")))
	if err != nil || len(cfg.Tasks["quick"].Cache.CoveredBy) != 1 || cfg.Tasks["quick"].Cache.CoveredBy[0] != "full" {
		t.Fatalf("covered_by parse: %#v, %v", cfg, err)
	}
}

func TestCacheCoveredByUnknownTask(t *testing.T) {
	_, err := Parse([]byte(coveredByConfig("{}", "{}", "[missing]")))
	if err == nil || !strings.Contains(err.Error(), `unknown task "missing"`) {
		t.Fatalf("error = %v", err)
	}
}

func TestCacheCoveredByRequiresCache(t *testing.T) {
	data := coveredByConfig("{}", "{}", "[full]")
	data = strings.Replace(data, "  full:\n    cache: {}\n", "  full:\n", 1)
	_, err := Parse([]byte(data))
	if err == nil || !strings.Contains(err.Error(), "must have cache") {
		t.Fatalf("error = %v", err)
	}
}

func TestCacheCoveredByRejectsChain(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{"chain", "  quick: {cache: {covered_by: [middle]}, run: [[true]]}\n  middle: {cache: {covered_by: [full]}, run: [[true]]}\n  full: {cache: {}, run: [[true]]}\n", "covered tasks cannot have coverage"},
		{"cycle", "  quick: {cache: {covered_by: [full]}, run: [[true]]}\n  full: {cache: {covered_by: [quick]}, run: [[true]]}\n", "covered tasks cannot have coverage"},
		{"self", "  quick: {cache: {covered_by: [quick]}, run: [[true]]}\n", "covered tasks cannot have coverage"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := "schema: 1\nversion: {mode: none}\ntasks:\n" + tc.body
			_, err := Parse([]byte(data))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

// TestCacheCoveredByRejectsVerifiedTask: verify judges the runs of the task
// itself, and a covered task would never have one.
func TestCacheCoveredByRejectsVerifiedTask(t *testing.T) {
	for verify, want := range map[string]string{
		"{full: [quick]}":                  "verify needs a run of quick itself",
		"{full: [full], subsets: [quick]}": "verify needs a run of quick itself",
		"{full: [full], stack: {id: [id], check: [true], tasks: [quick], build: [build]}}": "verify needs a run of quick itself",
		"{full: [full], stack: {id: [id], check: [true], tasks: [full], build: [quick]}}":  "verify needs a run of quick itself",
		"{full: [full]}": "",
	} {
		_, err := Parse([]byte(`schema: 1
version: {mode: none}
verify: ` + verify + `
tasks:
  quick: {tests: go, cache: {covered_by: [full]}, run: [[true]]}
  full: {tests: go, cache: {}, run: [[true]]}
  build: {run: [[true]]}
`))
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("verify %s: %v, want %q", verify, err, want)
		}
	}
}

// TestCacheCoveredByRejectsWhatNeverSkips: coverage that could never work is a
// mistake in the file.
func TestCacheCoveredByRejectsWhatNeverSkips(t *testing.T) {
	for _, tc := range []struct{ quick, full, run, want string }{
		{"{skip: false}", "{}", "[[true]]\n", "always runs"},
		{"{}", "{skip: false}", "[[true]]\n", "with skipping enabled"},
		{"{}", "{}", "[[true, '{args}']]\n    args: required\n", "needs arguments"},
	} {
		if _, err := Parse([]byte(strings.TrimSuffix(coveredByConfig(tc.quick, tc.full, "[full]"), "[[true]]\n") + tc.run)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("quick %s, full %s %s: %v, want %q", tc.quick, tc.full, tc.run, err, tc.want)
		}
	}
}

func TestCacheCoveredByRejectsLocalTask(t *testing.T) {
	data := strings.Replace(coveredByConfig("{}", "{}", "[full]"), "  quick:\n", "  quick:\n    remote: false\n", 1)
	if _, err := Parse([]byte(data)); err == nil || !strings.Contains(err.Error(), "must run on this machine") {
		t.Fatalf("error = %v", err)
	}
}
