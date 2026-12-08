package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/app"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestExecForm(t *testing.T) {
	for _, tc := range []struct {
		argv        []string
		class, form string
	}{
		{[]string{"go", "test", "./x"}, "go test", "go test ./x"},
		{[]string{"go", "test", "-run", "Foo", "./x"}, "go test", "go test -run ./x"},
		{[]string{"go", "test", "-run", "Bar", "./x"}, "go test", "go test -run ./x"},
		{[]string{"go", "test", "-run=Foo", "./x"}, "go test", "go test -run ./x"},
		{[]string{"npx", "jest", "--grep", "Foo", "test"}, "jest", "jest --grep test"},
		{[]string{"npx", "--yes", "jest", "test"}, "jest", "jest test"},
		{[]string{"sh", "-c", "go test -run Foo ./x"}, "go test", "go test -run ./x"},
		{[]string{"bash", "-c", "go test ./x"}, "go test", "go test ./x"},
	} {
		class, form := execForm(tc.argv)
		if class != tc.class || form != tc.form {
			t.Errorf("execForm(%q) = %q, %q; want %q, %q", tc.argv, class, form, tc.class, tc.form)
		}
	}
}

func TestWriteCommandRecordIncludesFailureAndInterruptedCommand(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	wd := t.TempDir()
	started := time.Now().Add(-time.Second)
	writeCommandRecord(&app.App{}, wd, []string{"leaks"}, started, 0, 0, nil, true, 1)
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	rows, malformed, err := stats.Load(filepath.Clean(path), time.Time{})
	if err != nil || malformed != 0 || len(rows) != 1 {
		t.Fatalf("command records = %+v, malformed %d, error %v", rows, malformed, err)
	}
	if rows[0].Kind != stats.KindCommand || rows[0].Command != "leaks" || rows[0].Exit != 1 || !rows[0].Interrupted || rows[0].WallS <= 0 {
		t.Errorf("command record = %+v", rows[0])
	}
}

func TestLightOverLimitLineNamesFutureBehaviorAndLimit(t *testing.T) {
	line := lightOverLimitLine("graft stats", 1.25, 500*time.Millisecond)
	for _, want := range []string{"light over the limit", "1.2s without waits", "user config limits.light", "will need --heavy after the next update of graft"} {
		if !strings.Contains(line, want) {
			t.Errorf("line %q missing %q", line, want)
		}
	}
}
