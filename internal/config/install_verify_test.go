package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTaskVerifyFullConfiguration(t *testing.T) {
	parse := func(section, tasks string) (*Config, error) {
		return Parse([]byte("schema: 1\nversion: {mode: none}\n" + section + "tasks:\n  unit: {run: [true]}\n" + tasks))
	}
	const full = "verify: {full: [unit]}\n"
	cfg, err := parse(full, "  install: {verify: full, run: [{install: bin/tool}]}\n")
	if err != nil || cfg.Tasks["install"].Verify != "full" {
		t.Fatalf("verify: full of an install task: err=%v", err)
	}
	for _, tc := range []struct{ name, section, tasks, want string }{
		{"no verify.full", "", "  install: {verify: full, run: [{install: bin/tool}]}\n",
			"tasks.install.verify: full requires verify.full in .graft.yaml"},
		{"another value", full, "  install: {verify: smth, run: [{install: bin/tool}]}\n",
			`tasks.install.verify: only full is supported, got "smth"`},
		{"no install step", full, "  build: {verify: full, run: [true]}\n",
			"tasks.build.verify: needs an {install: ...} step in the task's own run"},
		{"install in a dep", full, "  install: {run: [{install: bin/tool}]}\n  all: {verify: full, deps: [install]}\n",
			"tasks.all.verify: needs an {install: ...} step in the task's own run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parse(tc.section, tc.tasks); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestTaskVerifyLeavesTheKeyOfOtherTasks(t *testing.T) {
	for verify, want := range map[string]bool{"": false, VerifyFull: true} {
		data, err := json.Marshal(&Task{Verify: verify})
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(data), "Verify"); got != want {
			t.Errorf("verify %q: named in the JSON: %v, want %v", verify, got, want)
		}
	}
}
