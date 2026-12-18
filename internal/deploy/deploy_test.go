package deploy

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// What pam_fprintd and sudo print without a terminal when no finger comes.
const (
	timedOut  = "Place your right index finger on the fingerprint reader\nVerification timed out\n"
	noMatch   = "Place your right index finger on the fingerprint reader\nFailed to match fingerprint\n"
	noReader  = ""
	confirmTo = "prod"
	// Taken from the real sudo 1.9.17, LC_ALL=C, stdin not a terminal: the same
	// with the reader held by another process and with no reader.
	notAsked = "sudo: a terminal is required to read the password; either use the -S option to read from standard input or configure an askpass helper\nsudo: a password is required\n"
	// Taken from the real fprintd-list 1.94.5.
	fingerListed = "found 1 devices\nDevice at /net/reactivated/Fprint/Device/0\nUsing device /net/reactivated/Fprint/Device/0\nFingerprints for user someone on Reader (press):\n - #0: right-middle-finger\n"
)

func fakeSudoForConfirmation(t *testing.T, script string) string {
	t.Helper()
	bin := t.TempDir()
	path := filepath.Join(bin, "sudo")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return filepath.Join(bin, "calls")
}

func TestConfirmTaskSudoNamesTask(t *testing.T) {
	calls := fakeSudoForConfirmation(t, `echo "$*" >> "$CALLS"
case "$*" in
  -k) exit 0 ;;
  "-n -v") exit 1 ;;
  -v\ -p\ *) exit 0 ;;
esac`)
	t.Setenv("CALLS", calls)
	var log bytes.Buffer
	if err := ConfirmTaskSudo(context.Background(), "projectA", &log); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "confirm task projectA") || !strings.Contains(log.String(), "confirm task projectA") {
		t.Fatalf("calls %q log %q", got, log.String())
	}
}

func TestConfirmTaskSudoFingerprintAttemptLimit(t *testing.T) {
	calls := fakeSudoForConfirmation(t, `echo "$*" >> "$CALLS"
case "$*" in
  -k) exit 0 ;;
  "-n -v") exit 1 ;;
  -v\ -p\ *) echo 'Failed to match fingerprint' >&2; exit 1 ;;
esac`)
	t.Setenv("CALLS", calls)
	err := ConfirmTaskSudo(context.Background(), "projectA", &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "10 requests") || !strings.Contains(err.Error(), "until the user responds") {
		t.Fatalf("confirmation error = %v", err)
	}
	got, readErr := os.ReadFile(calls)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if n := strings.Count(string(got), "-v -p "); n != 10 {
		t.Fatalf("reader requests = %d, want 10", n)
	}
}

func TestConfirmSudoInvalidatesCachedCredentialsBeforeChecking(t *testing.T) {
	calls := fakeSudoForConfirmation(t, `echo "$*" >> "$CALLS"
case "$*" in
  -k) : > "$RESET"; exit 0 ;;
  "-n -v") [ ! -e "$RESET" ] ;;
  -v\ -p\ *) exit 0 ;;
  *) exit 9 ;;
esac`)
	t.Setenv("CALLS", calls)
	t.Setenv("RESET", filepath.Join(filepath.Dir(calls), "reset"))
	if err := ConfirmSudo(context.Background(), "prod", &bytes.Buffer{}); err != nil {
		t.Fatalf("ConfirmSudo: %v", err)
	}
	got, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(got)), "\n")
	if len(lines) != 3 || lines[0] != "-k" || lines[1] != "-n -v" || !strings.HasPrefix(lines[2], "-v -p ") {
		t.Fatalf("sudo calls = %q, want -k, -n -v, then -v", lines)
	}
}

func TestConfirmSudoRefusesSilentNonInteractiveSuccess(t *testing.T) {
	calls := fakeSudoForConfirmation(t, `echo "$*" >> "$CALLS"
case "$*" in
  -k) exit 0 ;;
  "-n -v") exit 0 ;;
  *) exit 9 ;;
esac`)
	t.Setenv("CALLS", calls)
	err := ConfirmSudo(context.Background(), "prod", &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "NOPASSWD") {
		t.Fatalf("ConfirmSudo error = %v, want NOPASSWD refusal", err)
	}
	got, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != "-k\n-n -v" {
		t.Fatalf("sudo calls = %q, want only -k and -n -v", got)
	}
}

func TestConfirmSudoDoesNotTreatUnrelatedOutputAsConfirmation(t *testing.T) {
	calls := fakeSudoForConfirmation(t, `echo "$*" >> "$CALLS"
case "$*" in
  -k) exit 0 ;;
  "-n -v") echo 'policy status' >&2; exit 0 ;;
  *) exit 9 ;;
esac`)
	t.Setenv("CALLS", calls)
	err := ConfirmSudo(context.Background(), "prod", &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "NOPASSWD") {
		t.Fatalf("ConfirmSudo error = %v, want refusal", err)
	}
	got, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != "-k\n-n -v" {
		t.Fatalf("sudo calls = %q, want only -k and -n -v", got)
	}
}

// A prompt for a finger does not tell that one was read: a PAM stack may let
// sudo -n through after it without any, so that success refuses too.
func TestConfirmSudoRefusesSuccessAfterAFingerPrompt(t *testing.T) {
	calls := fakeSudoForConfirmation(t, `echo "$*" >> "$CALLS"
case "$*" in
  -k) exit 0 ;;
  "-n -v") echo 'Place your right index finger on the fingerprint reader' >&2; echo 'Verification timed out' >&2; exit 0 ;;
  *) exit 9 ;;
esac`)
	t.Setenv("CALLS", calls)
	err := ConfirmSudo(context.Background(), "prod", &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "NOPASSWD") {
		t.Fatalf("ConfirmSudo error = %v, want refusal", err)
	}
	got, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != "-k\n-n -v" {
		t.Fatalf("sudo calls = %q, want only -k and -n -v", got)
	}
}

func TestConfirmSudoAcceptsOrdinaryInteractiveConfirmation(t *testing.T) {
	calls := fakeSudoForConfirmation(t, `echo "$*" >> "$CALLS"
case "$*" in
  -k) exit 0 ;;
  "-n -v") exit 1 ;;
  -v\ -p\ *) exit 0 ;;
  *) exit 9 ;;
esac`)
	t.Setenv("CALLS", calls)
	if err := ConfirmSudo(context.Background(), "prod", &bytes.Buffer{}); err != nil {
		t.Fatalf("ConfirmSudo: %v", err)
	}
	got, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(got)), "\n")
	if len(lines) != 3 || lines[0] != "-k" || lines[1] != "-n -v" || !strings.HasPrefix(lines[2], "-v -p ") {
		t.Fatalf("sudo calls = %q, want -k, -n -v, then -v", lines)
	}
}

func limitsOf(wait time.Duration) fingerprintLimits {
	return fingerprintLimits{reportEvery: wait, now: time.Now}
}

func enrolledOK(context.Context) error { return nil }

// neverAsked fails a test where nothing should ask fprintd.
func neverAsked(t *testing.T) func(context.Context) error {
	return func(context.Context) error {
		t.Error("asked fprintd for enrolled fingers")
		return nil
	}
}

type step struct {
	ok  bool
	out string
	err error
}

func scripted(steps ...step) (func(context.Context) (bool, []byte, error), *int) {
	calls := 0
	return func(context.Context) (bool, []byte, error) {
		s := steps[calls]
		calls++
		return s.ok, []byte(s.out), s.err
	}, &calls
}

func TestConfirmByFingerprintAsksAgainWhileTheReaderRefuses(t *testing.T) {
	attempt, calls := scripted(step{out: timedOut}, step{out: noMatch}, step{ok: true})
	var log bytes.Buffer
	if err := confirmByFingerprint(context.Background(), confirmTo, limitsOf(time.Minute), &log, enrolledOK, attempt); err != nil {
		t.Fatalf("confirmByFingerprint: %v", err)
	}
	if *calls != 3 {
		t.Fatalf("attempts = %d, want 3", *calls)
	}
	for _, want := range []string{"fingerprint attempt 1 refused", "fingerprint attempt 2 refused", "Ctrl-C to stop"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("log %q lacks %q", log.String(), want)
		}
	}
}

func TestConfirmByFingerprintBusyDoesNotCountTowardLimit(t *testing.T) {
	var steps []step
	for range 12 {
		steps = append(steps, step{out: notAsked})
	}
	for range 9 {
		steps = append(steps, step{out: noMatch})
	}
	steps = append(steps, step{ok: true})
	attempt, calls := scripted(steps...)
	if err := confirmByFingerprint(context.Background(), confirmTo, limitsOf(time.Minute), &bytes.Buffer{}, enrolledOK, attempt); err != nil {
		t.Fatalf("confirmation: %v", err)
	}
	if *calls != 22 {
		t.Fatalf("sudo calls = %d, want 22", *calls)
	}
}

func TestConfirmByFingerprintStopsWhenTheReaderWasNotAsked(t *testing.T) {
	attempt, calls := scripted(step{out: noReader})
	err := confirmByFingerprint(context.Background(), confirmTo, limitsOf(time.Minute), &bytes.Buffer{}, neverAsked(t), attempt)
	if err == nil || !strings.Contains(err.Error(), "the fingerprint reader did not answer") {
		t.Fatalf("err = %v, want the reader-did-not-answer refusal", err)
	}
	if *calls != 1 {
		t.Fatalf("attempts = %d, want 1", *calls)
	}
}

// A reader another sudo holds: sudo does not get to ask it, the deploy waits.
func TestConfirmByFingerprintWaitsWhileTheReaderIsBusy(t *testing.T) {
	attempt, calls := scripted(step{out: notAsked}, step{out: notAsked}, step{ok: true})
	var log bytes.Buffer
	if err := confirmByFingerprint(context.Background(), confirmTo, limitsOf(time.Minute), &log, enrolledOK, attempt); err != nil {
		t.Fatalf("confirmByFingerprint: %v", err)
	}
	if *calls != 3 {
		t.Fatalf("attempts = %d, want 3", *calls)
	}
	if got := strings.Count(log.String(), "looks busy"); got != 1 || !strings.Contains(log.String(), "looks busy (attempt 1)") {
		t.Errorf("log %q; want the busy reader said once", log.String())
	}
}

// No reader prints what a busy one does: only fprintd tells them apart.
func TestConfirmByFingerprintStopsWithNoFingerEnrolled(t *testing.T) {
	attempt, calls := scripted(step{out: notAsked})
	enrolled := func(context.Context) error { return errors.New("no devices available") }
	err := confirmByFingerprint(context.Background(), confirmTo, limitsOf(time.Minute), &bytes.Buffer{}, enrolled, attempt)
	if err == nil || !strings.Contains(err.Error(), "the fingerprint reader did not answer (no devices available)") {
		t.Fatalf("err = %v, want the refusal with its reason", err)
	}
	if *calls != 1 {
		t.Fatalf("attempts = %d, want 1", *calls)
	}
}

// Another sudo error is no sign of a busy reader, even with a finger enrolled.
func TestConfirmByFingerprintStopsOnAnotherSudoError(t *testing.T) {
	attempt, calls := scripted(step{out: "someone is not in the sudoers file.\n"})
	err := confirmByFingerprint(context.Background(), confirmTo, limitsOf(time.Minute), &bytes.Buffer{}, neverAsked(t), attempt)
	if err == nil || !strings.Contains(err.Error(), "the fingerprint reader did not answer") {
		t.Fatalf("err = %v, want the reader-did-not-answer refusal", err)
	}
	if *calls != 1 {
		t.Fatalf("attempts = %d, want 1", *calls)
	}
}

type clockedStep struct {
	took time.Duration
	out  string
	ok   bool
}

// clocked scripts attempts that each move a clock on by what the step took.
func clocked(steps ...clockedStep) (func(context.Context) (bool, []byte, error), func() time.Time, *int) {
	now := time.Unix(1000, 0)
	calls := 0
	return func(context.Context) (bool, []byte, error) {
		s := steps[calls]
		calls++
		now = now.Add(s.took)
		return s.ok, []byte(s.out), nil
	}, func() time.Time { return now }, &calls
}

// A reader busy for long does not end the run: the deploy's deps have passed,
// and the wait says itself at the report interval only.
func TestConfirmByFingerprintWaitsOutAReaderBusyForLong(t *testing.T) {
	attempt, now, calls := clocked(
		clockedStep{out: notAsked},
		clockedStep{took: 9 * time.Minute, out: notAsked},
		clockedStep{took: 9 * time.Minute, out: notAsked},
		clockedStep{took: 24 * time.Hour, out: notAsked},
		clockedStep{took: time.Minute, ok: true},
	)
	var log bytes.Buffer
	limits := fingerprintLimits{reportEvery: 10 * time.Minute, now: now}
	if err := confirmByFingerprint(context.Background(), confirmTo, limits, &log, enrolledOK, attempt); err != nil {
		t.Fatalf("confirmByFingerprint: %v; want the busy reader waited out", err)
	}
	if *calls != 5 {
		t.Fatalf("attempts = %d, want 5", *calls)
	}
	for said, want := range map[string]int{"looks busy": 3, "looks busy (attempt 1)": 1, "looks busy (attempt 3)": 1, "looks busy (attempt 4)": 1} {
		if got := strings.Count(log.String(), said); got != want {
			t.Errorf("%q said %d times, want %d:\n%s", said, got, want, log.String())
		}
	}
}

// A fprintd that does not answer in time says nothing about the finger: the
// deploy asks again instead of ending.
func TestConfirmByFingerprintWaitsOutASilentFprintd(t *testing.T) {
	fakeFprintdList(t, "exec sleep 30")
	attempt, calls := scripted(step{out: notAsked}, step{out: notAsked}, step{ok: true})
	enrolled := func(ctx context.Context) error { return fingerprintEnrolledWithin(ctx, 50*time.Millisecond) }
	var log bytes.Buffer
	if err := confirmByFingerprint(context.Background(), confirmTo, limitsOf(time.Minute), &log, enrolled, attempt); err != nil {
		t.Fatalf("confirmByFingerprint: %v; want the silent fprintd asked again", err)
	}
	if !strings.Contains(log.String(), "(attempt 1) (fprintd-list did not answer in 50ms)") {
		t.Errorf("log %q does not say fprintd is silent", log.String())
	}
	if *calls != 3 {
		t.Fatalf("attempts = %d, want 3", *calls)
	}
}

// The reader answering ends a run of busy attempts: the next one is said anew.
func TestConfirmByFingerprintReaderAnswerEndsTheBusyRun(t *testing.T) {
	attempt, now, calls := clocked(
		clockedStep{out: notAsked},
		clockedStep{took: 90 * time.Second, out: notAsked},
		clockedStep{took: 40 * time.Second, out: noMatch},
		clockedStep{took: time.Second, out: notAsked},
		clockedStep{took: 90 * time.Second, out: notAsked},
		clockedStep{took: time.Second, ok: true},
	)
	var log bytes.Buffer
	limits := fingerprintLimits{reportEvery: 10 * time.Minute, now: now}
	if err := confirmByFingerprint(context.Background(), confirmTo, limits, &log, enrolledOK, attempt); err != nil {
		t.Fatalf("confirmByFingerprint: %v", err)
	}
	if *calls != 6 {
		t.Fatalf("attempts = %d, want 6", *calls)
	}
	if got := strings.Count(log.String(), "looks busy"); got != 2 {
		t.Errorf("busy said %d times, want once per run:\n%s", got, log.String())
	}
}

// A fprintd that does not answer does not outlive Ctrl-C.
func TestConfirmByFingerprintStopsOnCancelWhileAskingFprintd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	attempt, calls := scripted(step{out: notAsked})
	enrolled := func(ctx context.Context) error {
		cancel()
		<-ctx.Done()
		return ctx.Err()
	}
	if err := confirmByFingerprint(ctx, confirmTo, limitsOf(time.Minute), &bytes.Buffer{}, enrolled, attempt); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if *calls != 1 {
		t.Fatalf("attempts = %d, want 1", *calls)
	}
}

// fakeFprintdList puts a fprintd-list running script first on PATH and a USER
// that is not the current user in the environment: tests never reach a real
// reader, and a name taken from the environment is seen.
func fakeFprintdList(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "fprintd-list")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("USER", "not-the-current-user")
	return dir
}

func TestFingerprintEnrolledAsksForTheCurrentUser(t *testing.T) {
	dir := fakeFprintdList(t, `echo "$1" > "$(dirname "$0")/arg"; echo ' - #0: right-middle-finger'`)
	if err := fingerprintEnrolled(context.Background()); err != nil {
		t.Fatalf("fingerprintEnrolled: %v", err)
	}
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "arg"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != u.Username {
		t.Errorf("fprintd-list asked about %q, want %q", got, u.Username)
	}
}

// A fprintd-list that hangs ends with the context, well before it would finish.
func TestFingerprintEnrolledStopsAHungFprintd(t *testing.T) {
	fakeFprintdList(t, "exec sleep 30")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := fingerprintEnrolled(ctx); err == nil {
		t.Fatal("a killed fprintd-list counted as a listed finger")
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("fingerprintEnrolled took %s, want it stopped with the context", took)
	}
}

func TestEnrolledFingers(t *testing.T) {
	if err := enrolledFingers([]byte(fingerListed), nil); err != nil {
		t.Errorf("a listed finger: %v", err)
	}
	if err := enrolledFingers([]byte("No devices available\n"), errors.New("exit status 1")); err == nil || !strings.Contains(err.Error(), "No devices available") {
		t.Errorf("no devices: err = %v", err)
	}
	if err := enrolledFingers([]byte("found 1 devices\nUser someone has no fingers enrolled\n"), nil); err == nil {
		t.Error("no enrolled finger: err = nil")
	}
}

func TestConfirmByFingerprintReturnsAFailedRun(t *testing.T) {
	runErr := errors.New("sudo: executable file not found")
	attempt, _ := scripted(step{out: timedOut, err: runErr})
	if err := confirmByFingerprint(context.Background(), confirmTo, limitsOf(time.Minute), &bytes.Buffer{}, neverAsked(t), attempt); !errors.Is(err, runErr) {
		t.Fatalf("err = %v, want %v", err, runErr)
	}
}

func TestConfirmByFingerprintPassesAfterFormerWaitLimit(t *testing.T) {
	now := time.Unix(1000, 0)
	calls := 0
	attempt := func(ctx context.Context) (bool, []byte, error) {
		if _, ok := ctx.Deadline(); ok {
			t.Error("attempt context has a deadline")
		}
		if err := ctx.Err(); err != nil {
			t.Errorf("attempt context is canceled: %v", err)
		}
		calls++
		now = now.Add(10 * time.Minute)
		if calls <= 3 {
			return false, []byte(timedOut), nil
		}
		return true, nil, nil
	}
	var log bytes.Buffer
	limits := fingerprintLimits{reportEvery: 10 * time.Minute, now: func() time.Time { return now }}
	if err := confirmByFingerprint(context.Background(), confirmTo, limits, &log, enrolledOK, attempt); err != nil {
		t.Fatalf("confirmation after former wait limit: %v", err)
	}
	if calls != 4 {
		t.Fatalf("attempts = %d, want 4", calls)
	}
	var reports []string
	for line := range strings.SplitSeq(strings.TrimSpace(log.String()), "\n") {
		if strings.HasPrefix(line, "graft: waiting for confirmation") {
			reports = append(reports, line)
		}
	}
	want := []string{
		"graft: waiting for confirmation of deploying to prod for 10 min",
		"graft: waiting for confirmation of deploying to prod for 20 min",
		"graft: waiting for confirmation of deploying to prod for 30 min",
	}
	if strings.Join(reports, "\n") != strings.Join(want, "\n") {
		t.Fatalf("status reports = %q, want %q", reports, want)
	}
}

func TestConfirmByFingerprintStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	attempt := func(context.Context) (bool, []byte, error) {
		cancel()
		return false, []byte(timedOut), nil
	}
	if err := confirmByFingerprint(ctx, confirmTo, limitsOf(time.Minute), &bytes.Buffer{}, neverAsked(t), attempt); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestConfirmByFingerprintStopsWhenCanceledDuringAttempt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	finished := false
	attempt := func(ctx context.Context) (bool, []byte, error) {
		close(started)
		<-ctx.Done()
		finished = true
		return false, nil, ctx.Err()
	}
	done := make(chan error, 1)
	go func() {
		done <- confirmByFingerprint(ctx, confirmTo, limitsOf(time.Minute), &bytes.Buffer{}, enrolledOK, attempt)
	}()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if !finished {
		t.Fatal("confirmByFingerprint returned before the attempt finished")
	}
}
