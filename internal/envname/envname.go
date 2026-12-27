// Package envname provides environment variable name comparisons.
package envname

import (
	"strings"
)

// Same reports whether a and b name the same environment variable on goos.
func Same(goos, a, b string) bool {
	if goos == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}
