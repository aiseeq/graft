package tasks

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// hostFileState is a file of the tree as the step left it on the host.
type hostFileState struct {
	mode uint32 // st_mode: the type and the permissions
	size int64
	sum  string // SHA-256, hex
	name string // in the tree
}

// parseHostFileState reads a line of the wrapper's file_states.
func parseHostFileState(line string) (hostFileState, bool) {
	f := strings.SplitN(line, " ", 4)
	if len(f) != 4 || len(f[2]) != hex.EncodedLen(sha256.Size) || !filepath.IsLocal(f[3]) {
		return hostFileState{}, false
	}
	mode, modeErr := strconv.ParseUint(f[0], 16, 32)
	size, sizeErr := strconv.ParseInt(f[1], 10, 64)
	return hostFileState{mode: uint32(mode), size: size, sum: f[2], name: f[3]}, modeErr == nil && sizeErr == nil
}

// errChangedHere marks a file that changed here after it was sent.
var errChangedHere = errors.New("the file changed here")

// sameHere reports whether the file under root is f. It is errChangedHere
// when the file here may not be the one sent: its status changed since sent,
// a time of this machine's clock, or it is gone.
func (f hostFileState) sameHere(root string, sent time.Time) (bool, error) {
	path := filepath.Join(root, f.name)
	stat := func() (*syscall.Stat_t, error) {
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, errChangedHere
		}
		if err != nil {
			return nil, err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return nil, fmt.Errorf("no file status of %s", path)
		}
		if !time.Unix(st.Ctim.Unix()).Before(sent) {
			return nil, errChangedHere
		}
		return st, nil
	}
	st, err := stat()
	if err != nil || st.Mode != f.mode || st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Size != f.size {
		return false, err
	}
	// Not to wait on a pipe, should one take the file's place.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false, fmt.Errorf("reading a file written on the host: %w", err)
	}
	defer file.Close()
	h := sha256.New()
	if _, err := io.Copy(h, file); err != nil {
		return false, fmt.Errorf("reading a file written on the host: %w", err)
	}
	// An edit during the reading changed the status.
	if _, err := stat(); err != nil {
		return false, err
	}
	return hex.EncodeToString(h.Sum(nil)) == f.sum, nil
}

// settle takes the files the step put back as they were out of w.files: the
// file under root, unchanged since it was sent, is what the host has now, so
// there is nothing to lose there. A file that changed here meanwhile goes to
// w.changedHere; one that cannot be read here stays written. States that are
// not as many as the wrapper counted leave what the others are unknown.
func (w *hostWrites) settle(root string) {
	var wrote []string
	states := 0
	for _, line := range w.files {
		state, ok := strings.CutPrefix(line, hostStateMark)
		if !ok {
			wrote = append(wrote, line)
			continue
		}
		states++
		f, ok := parseHostFileState(state)
		if !ok {
			wrote = append(wrote, state)
			continue
		}
		same, err := f.sameHere(root, w.sent)
		switch {
		case errors.Is(err, errChangedHere):
			w.changedHere = append(w.changedHere, f.name)
		case !same:
			wrote = append(wrote, filepath.Join(root, f.name))
		}
	}
	if states > 0 {
		wrote = shownFiles(wrote)
	}
	if len(wrote) == 0 && (w.cut || states != w.listed) {
		w.lost = fmt.Sprintf("%d of %d", states, w.listed)
	}
	w.files, w.listed, w.cut = wrote, 0, false
}

// repeats reports whether what the step did on the host makes it run again,
// after settle.
func (w *hostWrites) repeats() bool {
	return len(w.files)+len(w.changedHere)+len(w.git) > 0 || w.lost != ""
}

// shownFiles names as many files as the wrapper would and counts the rest.
func shownFiles(files []string) []string {
	if len(files) <= hostWroteShown {
		return files
	}
	return append(files[:hostWroteShown:hostWroteShown], fmt.Sprintf("and %d more", len(files)-hostWroteShown))
}
