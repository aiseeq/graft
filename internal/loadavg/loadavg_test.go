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

func TestParseProcLoadavg(t *testing.T) {
	for _, tc := range []struct {
		line string
		want float64
		bad  bool
	}{
		{"1.50 2.00 1.00 1/100 123", 1.5, false},
		{"-1.00 2.00 1.00 1/100 123", 0, true},
		{"NaN 2.00 1.00 1/100 123", 0, true},
		{"Inf 2.00 1.00 1/100 123", 0, true},
	} {
		got, err := Parse(tc.line)
		if (err != nil) != tc.bad || (!tc.bad && got != tc.want) {
			t.Errorf("Parse(%q) = %v, %v; want %v, bad=%v", tc.line, got, err, tc.want, tc.bad)
		}
	}
}

func TestReadRejectsInvalidLoadAverage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "loadavg")
	t.Setenv(FileEnv, path)
	for _, first := range []string{"-1.00", "NaN", "Inf"} {
		line := first + " 2.00 1.00 1/100 123\n"
		if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Read(); err == nil {
			t.Errorf("Read accepted %q", first)
		}
	}
}
