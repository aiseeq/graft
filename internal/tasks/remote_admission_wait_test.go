package tasks

import (
	"testing"
	"time"
)

func TestRemoteAdmissionWaitReadsZeroNotice(t *testing.T) {
	stderr := "graft: exec: heavy, admitted after 0.000s\n"
	if got := remoteAdmissionWait(stderr); got != 0 {
		t.Fatalf("remoteAdmissionWait(%q) = %s; want 0", stderr, got)
	}
}

func TestRemoteAdmissionWaitUsesFirstHostNotice(t *testing.T) {
	stderr := "graft: exec: heavy, admitted after 0.000s\n" +
		"graft: exec: heavy, admitted after 2.500s\n"
	if got := remoteAdmissionWait(stderr); got != 0*time.Second {
		t.Fatalf("remoteAdmissionWait(%q) = %s; want first notice 0s", stderr, got)
	}
}
