package tasks

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestEmptyAfterGOThenReady(t *testing.T) {
	forRefusalCases(t, func(t *testing.T, tc refusalCase) {
		p := newPCFirst(t)
		quietRefusalMachine(t)
		cfg, dir := refusalGate(t, p, tc, refusalAfterGOBody)
		var out, log bytes.Buffer
		r := p.runner(cfg, &out, &log)
		ctx, stop := context.WithTimeout(t.Context(), 8*time.Second)
		defer stop()
		r.admitTask = nil
		path, e := loadLock()
		if e != nil {
			t.Fatal(e)
		}
		err := r.Gate(ctx)
		starts, _ := os.ReadFile(filepath.Join(dir, "starts"))
		logRefusalRun(t, tc, dir, err, p.sent(t), starts, fmt.Sprintf("heavy=%d leave=%t", r.heavy, r.splitLeave != nil), log.String())
		if r.heavy != 0 || r.splitLeave != nil {
			t.Error("gate state leaked")
		}
		for _, ext := range []string{".queue.*.lticket", ".*.admitted", ".*.reserve"} {
			left, e := filepath.Glob(path + ext)
			if e != nil || len(left) > 0 {
				t.Errorf("left=%v err=%v", left, e)
			}
		}
		lk, e := lock.Acquire(ctx, path, time.Second, "test reacquire", io.Discard)
		if e != nil {
			t.Errorf("load.lock reacquire: %v", e)
		} else {
			t.Log("load.lock reacquired")
			if e := lk.Release(); e != nil {
				t.Error(e)
			}
		}
		st, _ := stats.Path()
		raw, _ := os.ReadFile(filepath.Join(filepath.Dir(st), "admissions.jsonl"))
		for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
			t.Logf("admissions.jsonl %s", line)
		}
		if strings.Count(string(raw), `"verdict":"admitted"`) != 2 {
			t.Error("expected one admitted per local queue winner")
		}
		wantTwoAndThreeHere(t, err, p.sent(t), starts, log.String())
	})
}
