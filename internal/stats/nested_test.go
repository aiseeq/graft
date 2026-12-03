package stats

import "testing"

func TestNested(t *testing.T) {
	oldRun, oldParent := run, parent
	t.Cleanup(func() { run, parent = oldRun, oldParent })
	for env, want := range map[string]bool{"": false, "outer-run": true} {
		t.Setenv(EnvRun, env)
		if err := StartRun(); err != nil {
			t.Fatal(err)
		}
		if Nested() != want {
			t.Errorf("%s=%q: nested %v, want %v", EnvRun, env, !want, want)
		}
	}
}
