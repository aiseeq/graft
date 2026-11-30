// Package testdbowner parses the owner key in a test database copy name.
package testdbowner

import (
	"regexp"
	"strconv"
)

var ownerRE = regexp.MustCompile(`_([0-9a-f]{12})p[0-9a-f]{11}$`)

// Key returns the advisory-lock key in a copy name. Older copies without a
// key return false.
func Key(name string) (int64, bool) {
	m := ownerRE.FindStringSubmatch(name)
	if m == nil {
		return 0, false
	}
	key, err := strconv.ParseInt(m[1], 16, 64)
	return key, err == nil
}
