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
