package app

import (
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/aiseeq/graft/v2/internal/gitx"
)

// objectMemo keeps the last size answers of git about objects, the most
// recently used last. The checks of a release ask about the deployed commit,
// a port and its version files once per commit, and what a hash names never
// changes. Failures are not kept.
type objectMemo[V any] struct {
	size int

	mu     sync.Mutex
	keys   []string
	values map[string]V
}

func (m *objectMemo[V]) get(key string, read func() (V, error)) (V, error) {
	m.mu.Lock()
	value, ok := m.values[key]
	if ok {
		m.used(key)
	}
	m.mu.Unlock()
	if ok {
		return value, nil
	}
	value, err := read()
	if err != nil {
		return value, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.values == nil {
		m.values = map[string]V{}
	}
	m.values[key] = value
	m.used(key)
	if len(m.keys) > m.size {
		delete(m.values, m.keys[0])
		m.keys = m.keys[1:]
	}
	return value, nil
}

func (m *objectMemo[V]) used(key string) {
	m.keys = append(slices.DeleteFunc(m.keys, func(k string) bool { return k == key }), key)
}

// A tree of a large repository takes about a megabyte; a pass over the commits
// comes back to the last few.
var (
	treeMemo = objectMemo[map[string]versionTreeEntry]{size: 8}
	blobMemo = objectMemo[string]{size: 64}
)

// hashRevRe is a revision that names the same tree whatever refs move: a full
// hash or the first parent of one.
var hashRevRe = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})(\^1)?$`)

// throughRepo asks the repository itself before the object directory env adds:
// what the repository has is the same for every replay, and each replay has a
// directory of its own.
func throughRepo[V any](env []string, ask func(env []string) (V, error)) (V, error) {
	value, err := ask(nil)
	if err != nil && len(env) > 0 { //nolint:silent-error-handling // A failed repository lookup is retried with the replay environment, and that result is returned.
		return ask(env)
	}
	return value, err
}

func objectKey(repo *gitx.Repo, env []string, object string) string {
	return strings.Join(append([]string{repo.CommonDir, object}, env...), "\x00")
}

func gitIn(repo *gitx.Repo, env []string, args ...string) (string, error) {
	if len(env) == 0 {
		return repo.Git(args...)
	}
	return repo.GitEnv(env, args...)
}

// readBlob reads a blob of the repository or of the object directory env adds.
func readBlob(repo *gitx.Repo, env []string, oid string) (string, error) {
	return throughRepo(env, func(env []string) (string, error) {
		return blobMemo.get(objectKey(repo, env, oid), func() (string, error) {
			return gitIn(repo, env, "cat-file", "blob", oid)
		})
	})
}
