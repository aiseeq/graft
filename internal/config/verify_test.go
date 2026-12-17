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

func TestDeployVerifyConfig(t *testing.T) {
	const base = `schema: 1
version: {mode: none}
envs: {local: {}}
tasks: {unit: {run: [[true]]}}
deploy:
  remote: origin
  targets:
    prod:
      env: local
      run: [true]
`
	for _, tc := range []struct{ options, want string }{
		{"verify: full", "verify.full"},
		{"verify: full\nverify: {full: []}", "verify.full"},
		{"verify: typo", "deploy.targets.prod.verify"},
		{"stack: [echo, label]", "deploy.targets.prod.stack"},
	} {
		if _, err := Parse([]byte(base + "      " + tc.options + "\n")); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want %s, got %v", tc.options, tc.want, err)
		}
	}
}
