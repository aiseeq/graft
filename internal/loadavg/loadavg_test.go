package loadavg

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestReadTakesTheFirstFieldOfTheNamedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "any-name")
	t.Setenv(FileEnv, path)
	if _, err := Read(); !errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrNone) {
		t.Errorf("a missing %s file: %v; want its read error, not that the system has none", FileEnv, err)
	}
	for text, want := range map[string]float64{"7.25 3.10 2.00 5/900 4242\n": 7.25, "7.25 3.10\n": 0, "": 0, "x 3.10 2.00 5/900 4242\n": 0} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := Read()
		if got != want || (err == nil) != (want != 0) {
			t.Errorf("Read of %q = %v, %v; want %v and an error only without a whole line", text, got, err, want)
		}
	}
}
