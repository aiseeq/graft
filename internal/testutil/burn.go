package testutil

import (
	"fmt"
	"time"
)

// BurnCPU is a shell loop that ends once the shell itself has used d of CPU,
// by the kernel's own count. A loop of a fixed number of rounds takes seconds
// on one machine and may stay under the limit it has to pass on another.
func BurnCPU(d time.Duration) string {
	// Fields 14 and 15 of /proc/PID/stat are user and system time in ticks of
	// 10ms, which is what Linux shows every program.
	return fmt.Sprintf(`while read -r stat < /proc/$$/stat; set -- $stat; [ $((${14} + ${15})) -lt %d ]; do :; done`, d/(10*time.Millisecond))
}
