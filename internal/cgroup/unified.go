// Package cgroup contains helpers for the unified cgroup v2 hierarchy.
package cgroup

import "strings"

// UnifiedPath returns the cgroup v2 path from /proc/<pid>/cgroup, or an empty
// string when the file has no unified hierarchy entry.
func UnifiedPath(data string) string {
	for line := range strings.SplitSeq(data, "\n") {
		fields := strings.SplitN(line, ":", 3)
		if len(fields) == 3 && fields[0] == "0" && fields[1] == "" {
			return fields[2]
		}
	}
	return ""
}
