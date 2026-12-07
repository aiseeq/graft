package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aiseeq/graft/v2/internal/atomicfile"
	"github.com/aiseeq/graft/v2/internal/execx"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

var runGitHubVisibility = func(ctx context.Context, owner, repo string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd, err := execx.CommandContext(ctx, execx.ShortGrace, "gh", "api", "repos/"+owner+"/"+repo, "--jq", ".visibility")
	if err != nil {
		return "", err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if stderr.Len() > 0 {
			return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

var visibilityCache = struct {
	sync.Mutex
	values  map[string]string
	expires map[string]time.Time
}{values: map[string]string{}, expires: map[string]time.Time{}}

const visibilityCacheTTL = 24 * time.Hour

const (
	visibilityCacheDirMode  = 0o700
	visibilityCacheFileMode = 0o600
)

type visibilityEntry struct {
	Visibility string    `json:"visibility"`
	CachedAt   time.Time `json:"cached_at"`
}

func visibilityCachePath() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locating user cache directory: %w", err)
	}
	return filepath.Join(dir, "graft", "visibility.json"), nil
}

func readVisibilityCache() (map[string]visibilityEntry, error) {
	path, err := visibilityCachePath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	var entries map[string]visibilityEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("decoding %s: %w", path, err)
	}
	now := time.Now()
	for key, entry := range entries {
		if now.Sub(entry.CachedAt) >= visibilityCacheTTL || (entry.Visibility != "public" && entry.Visibility != "private" && entry.Visibility != "internal") {
			delete(entries, key)
		}
	}
	return entries, nil
}

func writeVisibilityCache(entries map[string]visibilityEntry) error {
	path, err := visibilityCachePath()
	if err != nil {
		return err
	}
	data, err := json.Marshal(entries)
	if err != nil {
		return fmt.Errorf("encoding visibility cache: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), visibilityCacheDirMode); err != nil {
		return fmt.Errorf("creating visibility cache directory: %w", err)
	}
	if err := atomicfile.Write(path, data, visibilityCacheFileMode); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}

// githubRepo is the owner and name of a GitHub repository URL; ok is false
// for another host or a path that is not owner/name.
func githubRepo(urlText string) (owner, name string, ok bool) {
	rest, found := strings.CutPrefix(userconfig.NormalizeRemote(strings.TrimSpace(urlText)), "github.com/")
	if !found {
		return "", "", false
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) != 2 || parts[0] == "" {
		return "", "", false
	}
	name = strings.TrimSuffix(parts[1], ".git")
	if name == "" {
		return "", "", false
	}
	return parts[0], name, true
}

func remoteIsPublic(ctx context.Context, url string, l *userconfig.Leaks, log io.Writer) (bool, error) {
	if !l.RemoteIsPublic(url) {
		return false, nil
	}
	if !l.GitHubVisibility {
		return true, nil
	}
	owner, name, github := githubRepo(url)
	if !github {
		return true, nil
	}
	key := owner + "/" + name
	visibilityCache.Lock()
	visibility, ok := visibilityCache.values[key]
	if ok && (time.Since(visibilityCache.expires[key]) >= visibilityCacheTTL || !validVisibility(visibility)) {
		delete(visibilityCache.values, key)
		delete(visibilityCache.expires, key)
		ok = false
	}
	visibilityCache.Unlock()
	if !ok {
		entries, cacheErr := readVisibilityCache()
		if cacheErr != nil {
			fmt.Fprintf(log, "graft: visibility cache: %v\n", cacheErr)
		}
		if entries != nil {
			if entry, exists := entries[key]; exists {
				visibility, ok = entry.Visibility, true
				visibilityCache.Lock()
				visibilityCache.values[key] = visibility
				visibilityCache.expires[key] = entry.CachedAt
				visibilityCache.Unlock()
			}
		}
	}
	if !ok {
		var err error
		visibility, err = runGitHubVisibility(ctx, owner, name)
		if err != nil {
			fmt.Fprintf(log, "graft: cannot check GitHub visibility for %s: %v; treating it as public, add it to leaks.private_remotes if private or use git push --no-verify knowingly\n", key, err)
			visibility = "public"
		} else if !validVisibility(visibility) {
			fmt.Fprintf(log, "graft: gh returned unexpected GitHub visibility %q for %s; treating it as public, add it to leaks.private_remotes if private or use git push --no-verify knowingly\n", visibility, key)
			visibility = "public"
		} else {
			visibilityCache.Lock()
			cachedAt := time.Now().UTC()
			visibilityCache.values[key] = visibility
			visibilityCache.expires[key] = cachedAt
			visibilityCache.Unlock()
			entries, cacheErr := readVisibilityCache()
			if cacheErr != nil {
				fmt.Fprintf(log, "graft: visibility cache: %v\n", cacheErr)
			}
			if entries == nil {
				entries = map[string]visibilityEntry{}
			}
			entries[key] = visibilityEntry{Visibility: visibility, CachedAt: cachedAt}
			if err := writeVisibilityCache(entries); err != nil {
				fmt.Fprintf(log, "graft: visibility cache: %v\n", err)
			}
		}
	}
	return visibility == "public", nil
}

func validVisibility(value string) bool {
	return value == "public" || value == "private" || value == "internal"
}
