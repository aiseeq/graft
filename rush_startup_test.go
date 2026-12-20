package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/akit/v2/pressure"
	"github.com/aiseeq/graft/v2/internal/app"
	"github.com/aiseeq/graft/v2/internal/loadgate"
)

func TestInformationalCommandsDoNotWarnAboutRushState(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv(loadgate.RootEnv, "")
	path, err := pressure.RushPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{{"--version"}, {"help"}} {
		t.Run(strings.Join(args, "-"), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			a := &app.App{Dir: t.TempDir(), Stdout: &stdout, Stderr: &stderr}
			if code := run(context.Background(), a, args); code != 0 {
				t.Fatalf("graft %v exited %d; stderr: %s", args, code, stderr.String())
			}
			if strings.Contains(stderr.String(), "rush mode") {
				t.Fatalf("graft %v warned about rush: %s", args, stderr.String())
			}
		})
	}
}

func TestRushEntryWarnsAfterQuietStartupCheck(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv(loadgate.RootEnv, "")
	path, err := pressure.RushPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	var stderr bytes.Buffer
	run := loadgate.NewProcessRushRun(dir, false, true, &stderr)
	if strings.Contains(stderr.String(), "rush mode") {
		t.Fatalf("startup root check warned before an entry: %s", stderr.String())
	}
	if _, err := run.Wait(context.Background(), dir, "heavy", &stderr, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr.String(), "graft: warning: rush mode:") {
		t.Fatalf("heavy entry did not warn about the broken state: %s", stderr.String())
	}
}
