package config

import "testing"

func TestInstallThroughGraftCommandIsSeenByCacheCheck(t *testing.T) {
	for _, run := range []string{"run: [{task: put}]", "run: [[graft, put]]"} {
		data := "schema: 1\nversion: {mode: none}\ntasks:\n  put: {run: [{install: bin/tool}]}\n  ship: {cache: tree, " + run + "}\n"
		if _, err := Parse([]byte(data)); err != nil {
			t.Errorf("%s: %v", run, err)
		}
	}
}
