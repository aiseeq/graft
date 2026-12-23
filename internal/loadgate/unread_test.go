package loadgate

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/unreadlog"
)

// unreadPipe is a full pipe: a write to it returns only once it is read.
type unreadPipe struct {
	read chan struct{}
	mu   sync.Mutex
	got  strings.Builder
}

func (w *unreadPipe) Write(p []byte) (int, error) {
	<-w.read
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.got.Write(p)
}

func (w *unreadPipe) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.got.String()
}

// TestUnreadMessagesDoNotHoldTheQueue: the head of the queue whose messages
// nobody reads lets the task behind it start, and is admitted at its own
// place, ahead of one that joined after it, once they are read.
func TestUnreadMessagesDoNotHoldTheQueue(t *testing.T) {
	for _, settles := range []bool{false, true} {
		t.Run(map[bool]string{false: "load", true: "settle"}[settles], func(t *testing.T) {
			setRunnable, _, _ := fakeMachine(t)
			setRunnable(1000)
			path, settlePath := filepath.Join(t.TempDir(), "load.lock"), ""
			if settles {
				settlePath = filepath.Join(t.TempDir(), "settle.lock")
			}
			dir := newProject(t, "projectA")
			pipe := &unreadPipe{read: make(chan struct{})}
			unread := startIn(t.Context(), dir, "unread", path, settlePath, "", pipe)
			awaitFiles(t, path+".queue.*.lticket", 1)
			notAdmitted(t, unread, 100*time.Millisecond, "a task on a busy machine")
			behind := startIn(t.Context(), dir, "behind", path, "", "", io.Discard)
			awaitFiles(t, path+".queue.*.lticket", 2)
			setRunnable(0)
			out := receiveOutcome(t, behind, 10*time.Second, "the task behind one with unread messages")
			if out.err != nil {
				t.Fatal(out.err)
			}
			releaseOutcome(t, out)
			notAdmitted(t, unread, 100*time.Millisecond, "a task with unread messages")
			if settles {
				assertQueueEmpty(t, settlePath)
			}

			holder := holdLock(t, path)
			later := startIn(t.Context(), dir, "later", path, "", "", io.Discard)
			awaitFiles(t, path+".queue.*.lticket", 1)
			close(pipe.read)
			awaitFiles(t, path+".queue.*.lticket", 2)
			if got := queueHolders(t, path); !slices.Equal(got, []string{"unread", "later"}) {
				t.Errorf("queue once the messages are read = %v", got)
			}
			if settles {
				if got := queueHolders(t, settlePath); !slices.Equal(got, []string{"unread"}) {
					t.Errorf("settle queue once the messages are read = %v", got)
				}
			}
			releaseLock(t, holder)
			for _, done := range []<-chan waitOutcome{unread, later} {
				out := receiveOutcome(t, done, 10*time.Second, "a task whose messages are read")
				if out.err != nil {
					t.Fatal(out.err)
				}
				if out.name == "unread" && out.adm.Waits[WhyOutput] < 100*time.Millisecond {
					t.Errorf("waits %v do not name the unread messages", out.adm.Waits)
				}
				releaseOutcome(t, out)
			}
			if !strings.Contains(pipe.String(), "waiting\n") {
				t.Errorf("messages read: %q", pipe.String())
			}
		})
	}
}

// TestUnreadTaskCanBeStopped: a task out of the queue for its unread messages
// ends with its context and leaves nothing behind.
func TestUnreadTaskCanBeStopped(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1000)
	path := filepath.Join(t.TempDir(), "load.lock")
	ctx, cancel := context.WithCancel(t.Context())
	pipe := &unreadPipe{read: make(chan struct{})}
	defer close(pipe.read)
	unread := startIn(ctx, newProject(t, "projectA"), "unread", path, "", "", pipe)
	awaitFiles(t, path+".queue.*.lticket", 1)
	notAdmitted(t, unread, 100*time.Millisecond, "a task on a busy machine")
	setRunnable(0)
	for deadline := time.Now().Add(10 * time.Second); len(queueHolders(t, path)) > 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the task with unread messages keeps its place in the queue")
		}
	}
	cancelWaiting(t, cancel, unread, "the task with unread messages")
	assertQueueEmpty(t, path)
	if held, err := lock.Queue(t.Context(), path); err != nil || len(held) != 0 {
		t.Errorf("queue %v, %v", held, err)
	}
}

// TestApartLogKeepsWhatIsRead: messages come in order and whole while
// somebody reads them; those past the bound are counted, not kept.
func TestApartLogKeepsWhatIsRead(t *testing.T) {
	pipe := &unreadPipe{read: make(chan struct{})}
	l := unreadlog.New(pipe)
	line := strings.Repeat("x", 1023) + "\n"
	for range 2 * unreadlog.MaxPending / len(line) {
		if n, err := l.Write([]byte(line)); n != len(line) || err != nil {
			t.Fatal(n, err)
		}
	}
	if l.ReadWithin(t.Context(), 10*time.Millisecond) {
		t.Fatal("unread messages count as read")
	}
	close(pipe.read)
	if !l.ReadWithin(t.Context(), 10*time.Second) {
		t.Fatal("the messages were not written")
	}
	got := pipe.String()
	if len(got) < unreadlog.MaxPending-len(line) || len(got) > unreadlog.MaxPending+2*len(line) || !strings.Contains(got, "messages of this wait were dropped") {
		t.Errorf("%d bytes, ending with %q", len(got), got[max(0, len(got)-120):])
	}
}

// TestUnreadWarningsDoNotHoldTheQueue: what goes wrong beside an admission is
// said with its messages, so an unread one does not hold the queue either.
func TestUnreadWarningsDoNotHoldTheQueue(t *testing.T) {
	setRunnable, _, _ := fakeMachine(t)
	setRunnable(1000)
	journal := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "graft", "admissions.jsonl")
	if err := os.MkdirAll(journal, 0o755); err != nil {
		t.Fatal(err)
	}
	admissionWriteWarning.Store(false)
	t.Cleanup(func() { admissionWriteWarning.Store(false) })
	pipe := &unreadPipe{read: make(chan struct{})}
	path, dir := filepath.Join(t.TempDir(), "load.lock"), newProject(t, "projectA")
	unread := startIn(t.Context(), dir, "unread", path, "", "", pipe)
	awaitFiles(t, path+".queue.*.lticket", 1)
	notAdmitted(t, unread, 100*time.Millisecond, "a task on a busy machine")
	setRunnable(0)
	out := receiveOutcome(t, startIn(t.Context(), dir, "behind", path, "", "", io.Discard), 10*time.Second, "the task behind")
	if out.err != nil {
		t.Fatal(out.err)
	}
	releaseOutcome(t, out)
	close(pipe.read)
	if out = receiveOutcome(t, unread, 10*time.Second, "the task whose messages are read"); out.err != nil {
		t.Fatal(out.err)
	}
	releaseOutcome(t, out)
	if !strings.Contains(pipe.String(), "admissions not recorded") {
		t.Errorf("the messages say nothing of the journal:\n%s", pipe)
	}
}

// failingOnce fails its first write.
type failingOnce struct {
	failed bool
	got    strings.Builder
}

func (w *failingOnce) Write(p []byte) (int, error) {
	if !w.failed {
		w.failed = true
		return 0, errors.New("no space left")
	}
	return w.got.Write(p)
}

// TestApartLogOutlivesAFailedWrite: a message that cannot be written is lost
// alone.
func TestApartLogOutlivesAFailedWrite(t *testing.T) {
	w := &failingOnce{}
	l := unreadlog.New(w)
	for _, line := range []string{"first\n", "second\n"} {
		if _, err := l.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
		if !l.ReadWithin(t.Context(), 10*time.Second) {
			t.Fatal("the message is not passed on")
		}
	}
	if w.got.String() != "second\n" {
		t.Errorf("written %q; want the second message", w.got.String())
	}
}
