// Package progress writes explicitly identified progress messages.
package progress

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Printf preserves the diagnostic output and appends each complete progress line.
func Printf(out io.Writer, format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	fmt.Fprint(out, line)
	appendLines(line)
}

// FirstLine prints a message whose first line alone is progress.
func FirstLine(out io.Writer, message string) {
	fmt.Fprintln(out, message)
	line, _, _ := strings.Cut(message, "\n")
	appendLines(line + "\n")
}

func appendLines(message string) {
	path := os.Getenv("GRAFT_PROGRESS_FILE")
	if !filepath.IsAbs(path) {
		return
	}
	// Only a regular file is opened: no pipe or device, and no symlink.
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return
	} else if err != nil && !os.IsNotExist(err) {
		return
	}
	fd, err := syscall.Open(path, syscall.O_WRONLY|syscall.O_APPEND|syscall.O_CREAT|syscall.O_NONBLOCK|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	// silent-error-handling: safe — progress file failures must not affect stderr or the run.
	if err != nil {
		return
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	for len(message) > 0 {
		i := strings.IndexByte(message, '\n')
		if i < 0 {
			return
		}
		// ignored-error: safe — progress file failures must not affect stderr or the run.
		_, _ = f.Write([]byte(message[:i+1]))
		message = message[i+1:]
	}
}
