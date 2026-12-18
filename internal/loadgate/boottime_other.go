//go:build !linux

package loadgate

import "time"

// Platforms without the Linux boot clock retain the wall-clock interval.
func bootNow() (bootStamp, error) {
	return bootStamp{BootID: "wall", At: time.Duration(time.Now().UnixNano())}, nil
}
