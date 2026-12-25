//go:build linux

package iosched

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/atomicfile"
)

func scopeKindDir(runtimeDir string) string { return filepath.Join(runtimeDir, "graft", "heavy") }

// scopeKind is what recordScopeKind kept of a scope, or the scope's name.
func scopeKind(scope string) string {
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		if kind, err := os.ReadFile(filepath.Join(scopeKindDir(runtimeDir), scope)); err == nil {
			return strings.TrimSpace(string(kind))
		}
	}
	return scope
}

func recordScopeKind(scope, kind string) {
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		fmt.Fprintf(os.Stderr, "graft: heavy scope kind not recorded: XDG_RUNTIME_DIR is not set\n")
		return
	}
	dir := scopeKindDir(runtimeDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "graft: heavy scope kind not recorded: %v\n", err)
		return
	}
	now := time.Now()
	entries, err := os.ReadDir(dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "graft: heavy scope kind cleanup failed: %v\n", err)
	} else {
		for _, entry := range entries {
			info, err := entry.Info()
			if err != nil {
				fmt.Fprintf(os.Stderr, "graft: heavy scope kind cleanup failed: %v\n", err)
				continue
			}
			if now.Sub(info.ModTime()) > 24*time.Hour {
				if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
					fmt.Fprintf(os.Stderr, "graft: heavy scope kind cleanup failed: %v\n", err)
				}
			}
		}
	}
	if err := atomicfile.Write(filepath.Join(dir, scope), []byte(kind+"\n"), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "graft: heavy scope kind not recorded: %v\n", err)
	}
}
