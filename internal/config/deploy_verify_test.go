package config

import (
	"strings"
	"testing"
)

func TestDeployVerifyFullConfiguration(t *testing.T) {
	base := `schema: 1
version: {mode: none}
envs: {local: {}}
deploy: {remote: origin, targets: {prod: {env: local, run: [true]}}}
`
	cfg, err := Parse([]byte(strings.Replace(base, "prod: {env: local, run: [true]}", "prod: {env: local, run: [true], verify: full}", 1)))
	if err == nil || !strings.Contains(err.Error(), "verify.full") {
		t.Fatalf("verify: full without verify.full: %v", err)
	}
	cfg, err = Parse([]byte(strings.Replace(base, "deploy:", "verify: {full: [unit]}\ntasks: {unit: {run: [true]}}\ndeploy:", 1)))
	if err != nil || cfg.Deploy.Targets["prod"].Verify != "" {
		t.Fatalf("default target: cfg=%+v err=%v", cfg, err)
	}
	cfg, err = Parse([]byte(strings.Replace(strings.Replace(base, "deploy:", "verify: {full: [unit]}\ntasks: {unit: {run: [true]}}\ndeploy:", 1), "prod: {env: local, run: [true]}", "prod: {env: local, run: [true], verify: full}", 1)))
	if err != nil || cfg.Deploy.Targets["prod"].Verify != "full" {
		t.Fatalf("verify full: cfg=%+v err=%v", cfg, err)
	}
	if _, err := Parse([]byte(strings.Replace(base, "prod: {env: local, run: [true]}", "prod: {env: local, run: [true], verify: smth}", 1))); err == nil || !strings.Contains(err.Error(), "only full is supported") {
		t.Fatalf("bad verify value: %v", err)
	}
}
