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

// Receiver can defer progress until it delivers its output.
type Receiver interface {
	WriteProgress(p []byte, progressBytes int) (int, error)
}

// OutputOnly keeps diagnostics sent to stdout out of the stderr progress file.
func OutputOnly(out io.Writer) io.Writer { return outputOnly{out} }

type outputOnly struct{ io.Writer }

func (out outputOnly) WriteProgress(p []byte, _ int) (int, error) {
	return out.Write(p)
}

// Write sends the complete output to out and marks its initial progressBytes.
func Write(out io.Writer, p []byte, progressBytes int) (int, error) {
	if receiver, ok := out.(Receiver); ok {
		return receiver.WriteProgress(p, progressBytes)
	}
	n, err := out.Write(p)
	if progressBytes > 0 {
		Append(string(p[:min(n, progressBytes)]))
	}
	return n, err
}

// Printf preserves the diagnostic output and appends each complete progress line.
func Printf(out io.Writer, format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	// ignored-error: safe — diagnostic writes have always been best effort.
	_, _ = Write(out, []byte(line), len(line))
}

// FirstLine prints a message whose first line alone is progress.
func FirstLine(out io.Writer, message string) {
	line, _, _ := strings.Cut(message, "\n")
	// ignored-error: safe — diagnostic writes have always been best effort.
	_, _ = Write(out, []byte(message+"\n"), len(line)+1)
}

// Append records complete progress lines already delivered to stderr.
func Append(message string) {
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
