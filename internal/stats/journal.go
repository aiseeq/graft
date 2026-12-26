package stats

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// AdmissionsPath is the journal of the heavy queue's admissions next to the
// stats file at path.
func AdmissionsPath(path string) string {
	return filepath.Join(filepath.Dir(path), "admissions.jsonl")
}

// JournalLines calls visit with each line of the journal at path and of its
// old copies, oldest first, whose time is in [since, until); a zero until sets
// no end. The line is as it was written, valid only during the call. A line
// without a readable time is in no window and is counted in untimed.
func JournalLines(path string, since, until time.Time, visit func([]byte) error) (untimed int, err error) {
	var visitErr error
	err = scanJournal(path, since, func(line []byte) {
		var record struct {
			Time time.Time `json:"time"`
		}
		if json.Unmarshal(line, &record) != nil || record.Time.IsZero() {
			untimed++
			return
		}
		if visitErr == nil && inAdmissionWindow(record.Time, since, until) {
			visitErr = visit(line)
		}
	})
	return untimed, errors.Join(err, visitErr)
}

// journalOpens bounds how often openJournal lists a journal that another
// graft rotates meanwhile: one rotation takes milliseconds and comes once in
// MaxSize bytes.
const journalOpens = 10

// afterJournalList runs between listing the files of a journal and opening
// them: a test rotates it there.
var afterJournalList = func() {}

// openJournal opens the journal at path and its old copies written since. A
// rotation between the listing and the opening would lose the copy that moved
// or read one twice, so it lists again until the names stay with their files.
func openJournal(path string, since time.Time) ([]gateFile, error) {
	for range journalOpens {
		names, err := Files(path, since)
		if err != nil {
			return nil, err
		}
		afterJournalList()
		files, err := openGateFiles(names)
		if err != nil {
			return nil, err
		}
		settled, err := journalSettled(path, since, names, files)
		if err == nil && settled {
			return files, nil
		}
		closeGateFiles(files)
		if err != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("reading %s: rotated each of the %d times it was opened", path, journalOpens)
}

// journalSettled tells whether files, opened by names, are what those names
// still stand for. Only the journal itself may be missing: nothing has been
// written since the last rotation.
func journalSettled(path string, since time.Time, names []string, files []gateFile) (bool, error) {
	again, err := Files(path, since)
	if err != nil {
		return false, err
	}
	if !slices.Equal(names, again) {
		return false, nil
	}
	if len(files) < len(names) {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) || len(files) < len(names)-1 {
			return false, nil
		}
	}
	for _, f := range files {
		opened, err := f.file.Stat()
		if err != nil {
			return false, fmt.Errorf("reading %s: %w", f.file.Name(), err)
		}
		named, err := os.Stat(f.file.Name())
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("reading %s: %w", f.file.Name(), err)
		}
		if !os.SameFile(opened, named) {
			return false, nil
		}
	}
	return true, nil
}
