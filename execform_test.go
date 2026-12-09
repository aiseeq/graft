package main

import (
	"bytes"
	"os"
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
		{[]string{"go", "test", "-count", "1", "-timeout", "20s", "-run", "Foo", "./x"}, "go test", "go test -run ./x"},
		{[]string{"sh", "-c", "cd /tmp && env FOO=bar exec npx --yes go test -run Foo ./x"}, "go test", "go test -run ./x"},
		{[]string{"bash", "-c", "FOO=bar cd /tmp && go test ./x"}, "go test", "go test ./x"},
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

func TestWriteCommandRecordStoresOwnTimeAndCPU(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	wd := t.TempDir()
	started := time.Now().Add(-2 * time.Second)
	writeCommandRecord(&app.App{}, wd, []string{"exec", "--", "go", "test", "./x"}, started, -123, -456, nil, false, 1)
	path, err := stats.Path()
	if err != nil {
		t.Fatal(err)
	}
	rows, malformed, err := stats.Load(path, time.Time{})
	if err != nil || malformed != 0 || len(rows) != 1 {
		t.Fatalf("command records = %+v, malformed %d, err %v", rows, malformed, err)
	}
	row := rows[0]
	if row.Kind != stats.KindCommand || row.Task != "" || row.WallS < 1 || row.UserS <= 123 || row.SysS <= 456 || row.Exit != 1 {
		t.Fatalf("command record did not retain own time and CPU: %+v", row)
	}
}

func TestLightOverLimitLineNamesFutureBehaviorAndLimit(t *testing.T) {
	line := lightOverLimitLine("build", 1.25, 500*time.Millisecond)
	for _, want := range []string{"light over the limit", "1.2s without waits", "user config limits.light", "will need --heavy after the next update of graft"} {
		if !strings.Contains(line, want) {
			t.Errorf("line %q missing %q", line, want)
		}
	}
}

func TestLightOverLimitWarningOnlyNamesMarkableExecFormEvenOnFailure(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, ".config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	configDir := filepath.Join(base, ".config", "graft")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte("limits:\n  light: 1ms\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wd := t.TempDir()
	var stderr bytes.Buffer
	writeCommandRecord(&app.App{Stderr: &stderr}, wd, []string{"exec", "--", "go", "test", "-run", "PrivatePattern", "./x"}, time.Now().Add(-time.Second), 0, 0, nil, false, 1)
	line := stderr.String()
	if !strings.Contains(line, "light over the limit: exec go test") || !strings.Contains(line, "took 1.0s without waits") || strings.Contains(line, "PrivatePattern") {
		t.Fatalf("exec warning = %q", line)
	}
	stderr.Reset()
	writeCommandRecord(&app.App{Stderr: &stderr}, wd, []string{"leaks"}, time.Now().Add(-time.Second), 0, 0, nil, false, 1)
	if stderr.Len() != 0 {
		t.Fatalf("builtin command got a mark recommendation: %q", stderr.String())
	}
}
