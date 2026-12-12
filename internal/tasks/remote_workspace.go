package tasks

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// npmWorkspaceLinkTargets checks only npm's package entry points; deeper links
// are left to the package manager and are not part of graft's transfer plan.
func npmWorkspaceLinkTargets(nodeModules, root string) ([]string, error) {
	info, err := os.Stat(nodeModules)
	if err != nil {
		return nil, fmt.Errorf("examining node_modules target %s: %w", nodeModules, err)
	}
	if !info.IsDir() {
		return nil, nil
	}
	entries, err := os.ReadDir(nodeModules)
	if err != nil {
		return nil, err
	}
	var targets []string
	for _, entry := range entries {
		paths := []string{filepath.Join(nodeModules, entry.Name())}
		if strings.HasPrefix(entry.Name(), "@") {
			scopeEntries, err := os.ReadDir(paths[0])
			if err != nil {
				if errors.Is(err, syscall.ENOTDIR) {
					continue
				}
				return nil, fmt.Errorf("reading workspace scope %s: %w", paths[0], err)
			}
			paths = paths[:0]
			for _, scoped := range scopeEntries {
				paths = append(paths, filepath.Join(nodeModules, entry.Name(), scoped.Name()))
			}
		}
		for _, path := range paths {
			info, err := os.Lstat(path)
			if err != nil {
				return nil, fmt.Errorf("examining workspace package entry %s: %w", path, err)
			}
			if info.Mode()&os.ModeSymlink == 0 {
				continue
			}
			target, err := filepath.EvalSymlinks(path)
			if err != nil {
				return nil, err
			}
			target, err = filepath.Abs(target)
			if err != nil {
				return nil, err
			}
			targetInfo, err := os.Stat(target)
			if err != nil {
				return nil, err
			}
			if !targetInfo.IsDir() {
				continue
			}
			rel, err := filepath.Rel(root, target)
			if err != nil {
				return nil, err
			}
			if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
				targets = append(targets, target)
			}
		}
	}
	return targets, nil
}
