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

func TestCacheCoveredByChecksInputs(t *testing.T) {
	for _, tc := range []struct{ field, quick, full string }{
		{"env", "{env: [A]}", "{}"},
		{"commands", "{commands: [[go, version]]}", "{}"},
		{"files", "{files: [tool.conf]}", "{}"},
		{"paths", "{paths: [api/**]}", "{paths: [web/**]}"},
		{"cache.paths of task full do not cover", "{}", "{paths: [web/**]}"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			_, err := Parse([]byte(coveredByConfig(tc.quick, tc.full, "[full]")))
			if err == nil || !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

// TestCacheCoveredByRejectsVerifiedTask: verify judges the runs of the task
// itself, and a covered task would never have one.
func TestCacheCoveredByRejectsVerifiedTask(t *testing.T) {
	data := `schema: 1
version: {mode: none}
verify: {full: [quick]}
tasks:
  quick: {tests: go, cache: {covered_by: [full]}, run: [[true]]}
  full: {tests: go, cache: {}, run: [[true]]}
`
	if _, err := Parse([]byte(data)); err == nil || !strings.Contains(err.Error(), "verify needs a run of quick itself") {
		t.Fatalf("error = %v", err)
	}
	if _, err := Parse([]byte(strings.Replace(data, "[quick]", "[full]", 1))); err != nil {
		t.Fatalf("the covering task in verify.full: %v", err)
	}
}

func TestCacheCoveredByAllowsCoveredInputs(t *testing.T) {
	_, err := Parse([]byte(coveredByConfig("{env: [A], commands: [[go, version]], files: [tool.conf], paths: [api/**]}", "{env: [A], commands: [[go, version]], files: [tool.conf], paths: [api/**, web/**]}", "[full]")))
	if err != nil {
		t.Fatal(err)
	}
}

func TestCacheCoveredByWholeTreeCoversPaths(t *testing.T) {
	_, err := Parse([]byte(coveredByConfig("{paths: [api/**]}", "{}", "[full]")))
	if err != nil {
		t.Fatal(err)
	}
}
