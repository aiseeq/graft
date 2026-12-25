package testutil

import (
	"errors"
	"net"
	"syscall"
	"testing"
	"time"
)

func TestReservedTCPAddressCannotBeListenedTo(t *testing.T) {
	reservation, err := ReserveRefusedTCPAddr()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reservation.Close() })
	addr := reservation.Addr()
	if listener, err := net.Listen("tcp", addr); err == nil {
		_ = listener.Close()
		t.Fatalf("another listener occupied reserved address %s", addr)
	} else if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("listen error = %v, want address in use", err)
	}
	conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		t.Fatalf("connect to reserved address %s succeeded", addr)
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("connect error = %v, want connection refused", err)
	}
	listener, err := reservation.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	conn, err = net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("connect to %s once the reservation listens: %v", addr, err)
	}
	_ = conn.Close()
}
