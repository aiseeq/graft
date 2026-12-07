package loadgate

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/akit/pressure"
	"github.com/aiseeq/graft/v2/internal/lock"
)

type queueStateMeter struct{}

func (queueStateMeter) Check(context.Context, pressure.Limits, string, bool) (pressure.Verdict, error) {
	return pressure.Verdict{Load: pressure.Load{Runnable: 1, Threads: 22}}, nil
}

func TestAdmissionWritesReserveReasonAndRemovesHeadTicket(t *testing.T) {
	fakeMachine(t)
	setRunnableLimit(t, 3)
	setLoadavg(t, 0)

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "load.lock")
	reserve, err := lock.Reserve(filepath.Dir(path), filepath.Base(path)+".*.reserve", mustJSON(t, reserveData{Cores: 1}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reserve() }()

	m := newMachine(testLoad, io.Discard, "candidate", "projectA:exec")
	m.meter = queueStateMeter{}
	m.candidate, m.candidateKnown = 1, true
	m.sleep = func(context.Context, time.Duration) error {
		items, err := lock.QueueDetails(ctx, path)
		if err != nil || len(items) != 1 || items[0].State == nil {
			t.Fatalf("head ticket state while waiting = %+v, %v", items, err)
		}
		state := items[0].State
		if !strings.HasPrefix(items[0].Holder, "graft candidate (starting a heavy task)") || state.Reason != WhyReserve || state.ReasonText != "runnable 1 plus 1.0 of the live reserves plus 1.0 of this task reaches 3" {
			t.Fatalf("head ticket while reserve blocks admission = %+v, state=%+v", items[0], state)
		}
		if err := reserve(); err != nil {
			t.Fatal(err)
		}
		return nil
	}

	_, release, err := waitWithMachine(ctx, "candidate", "projectA:exec", nil, testLoad, path, "", 0, 1, io.Discard, "", m)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	items, err := lock.QueueDetails(ctx, path)
	if err != nil || len(items) != 0 {
		t.Fatalf("head ticket after admission = %+v, %v; want it removed", items, err)
	}
}
