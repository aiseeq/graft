package loadgate

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/lock"
)

func TestAdmissionWritesLoadReasonAndRemovesHeadTicket(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(3)
	setRunnableLimit(t, 3)
	setLoadavg(t, 0)

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "load.lock")
	m := newMachine(testLoad, io.Discard, "candidate", "projectA:exec")
	m.sleep = func(context.Context, time.Duration) error {
		items, err := lock.QueueDetails(ctx, path)
		if err != nil || len(items) != 1 || items[0].State == nil {
			t.Fatalf("head ticket state while waiting = %+v, %v", items, err)
		}
		state := items[0].State
		if !strings.HasPrefix(items[0].Holder, "graft candidate (starting a heavy task)") || state.Reason != WhyLoad || state.ReasonText != "runnable 3 is at or above 3 (pressure.yaml runnable)" {
			t.Fatalf("head ticket while load blocks admission = %+v, state=%+v", items[0], state)
		}
		setRunnable(1)
		return nil
	}

	_, release, err := waitWithMachine(ctx, nil, path, "", 0, io.Discard, "", m)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	items, err := lock.QueueDetails(ctx, path)
	if err != nil || len(items) != 0 {
		t.Fatalf("head ticket after admission = %+v, %v; want it removed", items, err)
	}
}
