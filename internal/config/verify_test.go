package config

import (
	"strings"
	"testing"
)

func TestVerifyStackRequiresCheck(t *testing.T) {
	for _, field := range []string{"check", "id"} {
		cfg := "schema: 1\nversion: {mode: none}\ntasks: {e2e: {run: [[true]]}}\nverify:\n  full: [e2e]\n  stack:\n    tasks: [e2e]\n    id: [echo, Y]\n    check: [true]\n"
		if _, err := Parse([]byte(cfg)); err != nil {
			t.Fatal(err)
		}
		var bad []string
		for line := range strings.SplitSeq(cfg, "\n") {
			if !strings.HasPrefix(line, "    "+field+":") {
				bad = append(bad, line)
			}
		}
		if _, err := Parse([]byte(strings.Join(bad, "\n"))); err == nil || !strings.Contains(err.Error(), "verify.stack."+field) {
			t.Errorf("missing %s: %v", field, err)
		}
	}
}

func TestCacheIncludesOfCheckingTasks(t *testing.T) {
	cfg, err := Parse([]byte(`schema: 1
version: {mode: none}
tasks:
  whole: {cache: {}, run: [[true]]}
  part: {cache: {paths: ["api/**", "docs/api.md"]}, run: [[true]]}
verify:
  full: [whole, part]
  all: [go.mod]
  none: ["docs/**"]
`))
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string][2]bool{ // for whole, for part
		"api/a.go":    {true, true},
		"docs/api.md": {true, true}, // claimed: none does not apply
		"docs/b.md":   {false, false},
		"go.mod":      {true, true},
		"new/a.go":    {true, true}, // unclaimed
	} {
		if got := [2]bool{cfg.CacheIncludes("whole")(path), cfg.CacheIncludes("part")(path)}; got != want {
			t.Errorf("%s: whole, part = %v, want %v", path, got, want)
		}
	}
}

// The pass of a task that only starts a stack task does not tell on which stack
// that one ran, so verify --full would take it from another tree.
func TestVerifyFullNamesTheStackTasksItStarts(t *testing.T) {
	for _, c := range []struct {
		name, all, full string
		ok              bool
	}{
		{"run", "run: [{task: e2e}]", "all", false},
		{"deps", "deps: [e2e], run: [[true]]", "all", false},
		{"graft", "run: [[graft, e2e]]", "all", false},
		{"through another", "run: [{task: middle}]", "all", false},
		{"both", "run: [{task: middle}]", "all, e2e", true},
		{"no stack task", "run: [{task: unit}]", "all", true},
	} {
		_, err := Parse([]byte(`schema: 1
version: {mode: none}
verify:
  full: [` + c.full + `]
  stack: {id: [echo, Y], check: ['true'], tasks: [e2e]}
tasks:
  unit: {run: [['true']]}
  e2e: {run: [['true']]}
  middle: {deps: [e2e], run: [['true']]}
  all: {` + c.all + `}
`))
		switch {
		case c.ok && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case !c.ok && (err == nil || !strings.Contains(err.Error(), "all starts e2e") || !strings.Contains(err.Error(), "add e2e to verify.full")):
			t.Errorf("%s: want a refusal, got %v", c.name, err)
		}
	}
}
