package tasks

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/loadgate"
)

func TestReleaseAfterGO(t *testing.T) {
	forRefusalCases(t, func(t *testing.T, tc refusalCase) {
		p := newPCFirst(t)
		quietRefusalMachine(t)
		cfg, dir := refusalGate(t, p, tc, refusalAfterGOBody)
		var out, log bytes.Buffer
		r := p.runner(cfg, &out, &log)
		ctx, stop := context.WithTimeout(t.Context(), 8*time.Second)
		defer stop()
		var events []string
		r.admitTask = func(ctx context.Context, name string) (loadgate.Admission, func() error, error) {
			events = append(events, "take:"+name)
			return loadgate.Admission{}, func() error { events = append(events, "release:"+name); return nil }, nil
		}
		err := r.Gate(ctx)
		starts, _ := os.ReadFile(filepath.Join(dir, "starts"))
		logRefusalRun(t, tc, dir, err, p.sent(t), starts, fmt.Sprintf("heavy=%d leave=%t", r.heavy, r.splitLeave != nil), log.String())
		if r.heavy != 0 || r.splitLeave != nil {
			t.Error("gate state leaked")
		}
		t.Logf("events=%v", events)
		if len(events) != 4 || !strings.HasPrefix(events[3], "release:two") {
			t.Error("expected balanced admissions")
		}
		wantTwoAndThreeHere(t, err, p.sent(t), starts, log.String())
	})
}
