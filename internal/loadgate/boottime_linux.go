package loadgate

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// A boot ID is constant for the lifetime of this process. Use the kernel
// clock's own boot ID even if pressure readings come from a different root.
var bootID = sync.OnceValues(func() (string, error) {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", fmt.Errorf("reading boot ID: %w", err)
	}
	id := strings.TrimSpace(string(data))
	if id == "" {
		return "", errors.New("empty kernel boot ID")
	}
	return id, nil
})

func bootNow() (bootStamp, error) {
	id, err := bootID()
	if err != nil {
		return bootStamp{}, err
	}
	var awake, ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &awake); err != nil {
		return bootStamp{}, fmt.Errorf("reading CLOCK_MONOTONIC: %w", err)
	}
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		return bootStamp{}, fmt.Errorf("reading CLOCK_BOOTTIME: %w", err)
	}
	return bootStamp{BootID: id, At: time.Duration(ts.Nano()), asleep: time.Duration(ts.Nano() - awake.Nano())}, nil
}
