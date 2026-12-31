package tasks

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
)

// TestAlongsideStopped: only a step the end of its group cut short counts as
// stopped; one that had failed by itself keeps its failure.
func TestAlongsideStopped(t *testing.T) {
	t.Parallel()
	live := t.Context()
	over, cancel := context.WithCancel(live)
	cancel()
	failure := errors.New("exit status 3")
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		err    error
		reason string
		want   bool
	}{
		{"passed", over, nil, "", false},
		{"failed first", live, failure, "broke", false},
		{"failed just before the group ended", over, failure, "broke", false},
		{"its process was stopped", over, failure, cancelledReason, true},
		{"stopped while it waited", over, errors.Join(errors.New("queue"), context.Canceled), "", true},
	} {
		if got := stoppedStep(tc.ctx, tc.err, tc.reason); got != tc.want {
			t.Errorf("%s: stopped %t, want %t", tc.name, got, tc.want)
		}
	}
}

// TestAlongsideAdmission: a step in a graft of its own runs under the
// admission the gate itself runs under, but not under the slot of a gate whose
// remainder here is light, which is for that remainder alone.
func TestAlongsideAdmission(t *testing.T) {
	for _, tc := range []struct {
		name  string
		heavy int
		light bool
		want  bool
	}{{"no admission", 0, false, false}, {"admitted", 1, false, true}, {"light remainder", 1, true, false}} {
		r := busyGateRunner(t)
		r.heavy, r.lightRemainder = tc.heavy, tc.light
		if tc.heavy > 0 {
			r.heavyPlace.Scope = "run-7.scope"
		}
		r.frames = []*frame{{task: "gate"}}
		it := &alongsideItem{source: "task two", number: 2, total: 2, dir: filepath.Join(t.TempDir(), "2")}
		if err := r.writeGateItem(it, "two"); err != nil {
			t.Fatal(err)
		}
		var item gateItem
		if err := readJSON(filepath.Join(it.dir, gateItemFile), &item); err != nil {
			t.Fatal(err)
		}
		if item.Admitted != tc.want || item.Task != "two" || item.Top != "gate" {
			t.Errorf("%s: %+v, want admitted %t", tc.name, item, tc.want)
		}
		if got := slices.Contains(it.env, HeldScopeEnv+"=run-7.scope"); got != (tc.heavy > 0) {
			t.Errorf("%s: its process knows the held scope: %t", tc.name, got)
		}
	}
}
