// Package envx provides environment list helpers for child processes.
package envx

import "strings"

// Set replaces key in env using case-insensitive environment variable names.
func Set(env []string, key, value string) []string {
	result := make([]string, 0, len(env)+1)
	for _, item := range env {
		name, _, ok := strings.Cut(item, "=")
		if !ok || !strings.EqualFold(name, key) {
			result = append(result, item)
		}
	}
	return append(result, key+"="+value)
}
