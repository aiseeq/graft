package tasks

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestEmptyOnNextStep(t *testing.T) {
	forRefusalCases(t, func(t *testing.T, tc refusalCase) {
		p := newPCFirst(t)
		cfg, dir := refusalGate(t, p, tc, ` [ "$why" != blank ] || why=""; finish "$why" false "$code"`)
		var out, log bytes.Buffer
		r := p.runner(cfg, &out, &log)
		ctx, stop := context.WithTimeout(t.Context(), 8*time.Second)
		defer stop()
		err := r.Gate(ctx)
		starts, _ := os.ReadFile(filepath.Join(dir, "starts"))
		logRefusalRun(t, tc, dir, err, p.sent(t), starts, fmt.Sprintf("admitted=%d heavy=%d leave=%t", p.admitted, r.heavy, r.splitLeave != nil), log.String())
		wantTwoAndThreeHere(t, err, p.sent(t), starts, log.String())
	})
}
