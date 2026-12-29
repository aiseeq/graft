package unreadlog

import (
	"strings"
	"testing"
	"time"
)

// slowPipe says when a write to it begins and lets it end once told to.
type slowPipe struct {
	begun, end chan struct{}
	got        strings.Builder
}

func (w *slowPipe) Write(p []byte) (int, error) {
	w.begun <- struct{}{}
	<-w.end
	return w.got.Write(p)
}

// TestDroppedAloneIsCounted: a message past the bound is counted though no
// other is said.
func TestDroppedAloneIsCounted(t *testing.T) {
	var got strings.Builder
	l := New(&got)
	if _, err := l.Write(make([]byte, MaxPending+1)); err != nil {
		t.Fatal(err)
	}
	if !l.ReadWithin(t.Context(), 10*time.Second) {
		t.Fatal("the count was not written")
	}
	if want := "graft: 1 messages of this wait were dropped: nobody read them\n"; got.String() != want {
		t.Errorf("got %q, want %q", got.String(), want)
	}
}

// TestDroppedAreCountedWithNothingPending: the count of the dropped messages
// is said though a full log was taken whole before they came.
func TestDroppedAreCountedWithNothingPending(t *testing.T) {
	pipe := &slowPipe{begun: make(chan struct{}, 2), end: make(chan struct{})}
	l := New(pipe)
	write := func(s string) {
		if n, err := l.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatal(n, err)
		}
	}
	write(strings.Repeat("x", MaxPending))
	select {
	case <-pipe.begun:
	case <-time.After(10 * time.Second):
		t.Fatal("the log is not passed on")
	}
	write("one\n")
	write("two\n")
	close(pipe.end)
	if !l.ReadWithin(t.Context(), 10*time.Second) {
		t.Fatal("the messages were not written")
	}
	const want = "graft: 2 messages of this wait were dropped: nobody read them\n"
	if got := strings.TrimLeft(pipe.got.String(), "x"); got != want {
		t.Errorf("after the full log: %q, want %q", got, want)
	}
}
