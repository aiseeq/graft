package config

import (
	"strings"
	"testing"
)

func TestGoRunRemote(t *testing.T) {
	base := "schema: 1\nversion: {mode: none}\ngo_run: {remote: "
	if cfg, err := Parse([]byte(base + "[./cmd/check, ./cmd/lint, .]}\n")); err != nil || len(cfg.GoRun.Remote) != 3 {
		t.Fatalf("go_run.remote = %+v, %v", cfg, err)
	}
	for _, list := range []string{"[cmd/check]", "[/cmd/check]", "[./../check]", "[./cmd/...]", "[./cmd/]", "['./cmd/a b']", "['']", "[./cmd/a, ./cmd/a]", "[./.]", "[./cmd/check.go]", "[./cmd/check@v1]", "['./cmd/a;b']", "['./cmd/{a}']", "['./cmd/a|b']", "['./cmd/a>b']", "['./cmd/a#b']", `["./cmd/a\u00a0b"]`} {
		if _, err := Parse([]byte(base + list + "}\n")); err == nil || !strings.Contains(err.Error(), "go_run.remote") {
			t.Errorf("%s: %v, want an error of go_run.remote", list, err)
		}
	}
}
