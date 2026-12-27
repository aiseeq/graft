package fsx

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRemove(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pid")
	if err := os.WriteFile(path, []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("%s is still there: %v", path, err)
	}
	if err := Remove(path); err != nil {
		t.Fatalf("a path already gone: %v", err)
	}
	dir := filepath.Join(t.TempDir(), "full")
	if err := os.MkdirAll(filepath.Join(dir, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Remove(dir); err == nil {
		t.Fatal("removing a non-empty directory reported no error")
	}
}

func TestDaily(t *testing.T) {
	mark := filepath.Join(t.TempDir(), ".mark")
	now := time.Now().Add(-72 * time.Hour)
	failed := errors.New("failed")
	for _, tc := range []struct {
		name string
		at   time.Time
		err  error
		want int
	}{
		{"first", now, failed, 1},
		{"after a failure", now, nil, 1},
		{"within the day", now.Add(Day - time.Minute), nil, 0},
		{"a day later", now.Add(Day), nil, 1},
		{"mark in the future", now, nil, 1},
	} {
		ran := 0
		if err := Daily(mark, tc.at, func() error { ran++; return tc.err }); !errors.Is(err, tc.err) || ran != tc.want {
			t.Fatalf("%s: ran %d times, %v; want %d, %v", tc.name, ran, err, tc.want, tc.err)
		}
	}
}
