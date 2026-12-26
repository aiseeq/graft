package stats

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// TestJournalOutputRotatedMeanwhile: a journal rotated between the listing of
// its files and their opening is read whole and once.
func TestJournalOutputRotatedMeanwhile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	now := time.Now().UTC()
	line := func(name string) string {
		return `{"time":"` + now.Format(time.RFC3339Nano) + `","name":"` + name + `"}`
	}
	write := func(path, name string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(line(name)+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rename := func(from, to string) {
		t.Helper()
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
	}
	write(path+".1", "one")
	write(path, "two")
	rotations := 0
	afterJournalList = func() {
		rotations++
		switch rotations {
		case 1: // as Append leaves it before it writes the new journal
			rename(path+".1", path+".2")
			rename(path, path+".1")
		case 2:
			write(path, "three")
		}
	}
	t.Cleanup(func() { afterJournalList = func() {} })
	read := func() (got []string, err error) {
		_, err = JournalLines(path, now.Add(-time.Hour), time.Time{}, func(line []byte) error {
			got = append(got, string(line))
			return nil
		})
		return got, err
	}
	want := []string{line("one"), line("two"), line("three")}
	if got, err := read(); err != nil || !slices.Equal(got, want) {
		t.Errorf("got %q, %v; want %q", got, err, want)
	}

	copies := 2
	afterJournalList = func() {
		for n := copies; n > 0; n-- {
			rename(fmt.Sprintf("%s.%d", path, n), fmt.Sprintf("%s.%d", path, n+1))
		}
		rename(path, path+".1")
		write(path, "more")
		copies++
	}
	if got, err := read(); err == nil {
		t.Errorf("a journal rotated at each opening was read as settled: %q", got)
	}
}
