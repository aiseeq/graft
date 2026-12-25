package tasks

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aiseeq/graft/v2/internal/envx"
)

// ExecChainEnv keeps a wrapper on PATH, such as a script named go that hands
// its command to graft exec, from calling graft without end. Its words are the
// digests of the graft exec commands a process runs under; askedGo, for what
// graft, or the program of remote_heavy, asks go itself; and passedMark with a
// digest for each time graft exec passed that command to the next program.
const ExecChainEnv = "GRAFT_EXEC_CHAIN"

const (
	askedGo    = "go"
	passedMark = "+"
)

func execLink(dir string, argv []string) string {
	sum := sha256.Sum256([]byte(dir + "\x00" + strings.Join(argv, "\x00")))
	return hex.EncodeToString(sum[:8])
}

func execChain(env []string) []string { return strings.Fields(lookupEnvValue(env, ExecChainEnv)) }

func withExecChain(env []string, words ...string) []string {
	return envx.Set(env, ExecChainEnv, strings.Join(append(execChain(env), words...), " "))
}

// asksGo is env for a go that graft asks for itself.
func asksGo(env []string) []string {
	if slices.Contains(execChain(env), askedGo) {
		return env
	}
	return withExecChain(env, askedGo)
}

// commandChain is the ExecChainEnv of the commands of tasks: graft does not
// ask through them.
func commandChain(env []string) []string {
	chain := execChain(env)
	kept := slices.DeleteFunc(slices.Clone(chain), func(word string) bool { return word == askedGo })
	if len(kept) == len(chain) {
		return env
	}
	return envx.Set(env, ExecChainEnv, strings.Join(kept, " "))
}

// AskGo marks what this process asks go for a graft exec, until undo.
func AskGo() (undo func(), err error) {
	old, set := os.LookupEnv(ExecChainEnv)
	if err := os.Setenv(ExecChainEnv, lookupEnvValue(asksGo(os.Environ()), ExecChainEnv)); err != nil {
		return nil, fmt.Errorf("%s: %w", ExecChainEnv, err)
	}
	return func() {
		err := os.Unsetenv(ExecChainEnv)
		if set {
			err = os.Setenv(ExecChainEnv, old)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "graft: exec: %s not restored: %v\n", ExecChainEnv, err)
		}
	}, nil
}

// PassedExec is the program that must run argv of a graft exec in dir at once,
// with its environment, or "" for an exec that goes on as any. A wrapper on
// PATH brought the command back: a graft exec above runs the same, or graft
// asked go and the wrapper turned that into a graft exec. The next program of
// that name on PATH is the one the wrapper stands for.
func PassedExec(dir string, argv []string) (path string, env []string, err error) {
	env = os.Environ()
	// On the host graft itself starts the command again, with --test-db.
	if os.Getenv(HeavyOriginEnv) == "host" {
		return "", nil, nil
	}
	chain, link := execChain(env), execLink(dir, argv)
	asked, again := slices.Contains(chain, askedGo), slices.Contains(chain, link)
	if !asked && !again {
		return "", nil, nil
	}
	skip := 0
	for _, word := range chain {
		if word == passedMark+link {
			skip++
		}
	}
	if again || argv[0] == askedGo {
		skip++
	}
	programs := programsOnPath(argv[0])
	if skip >= len(programs) {
		wrapper := argv[0]
		if len(programs) > 0 {
			wrapper = programs[len(programs)-1]
		}
		return "", nil, fmt.Errorf("%s hands the command back to graft exec, which is already running it, and PATH has no other %s: "+
			"this would go on without end; let %[1]s start the real program by its full path", wrapper, filepath.Base(argv[0]))
	}
	return programs[skip], withExecChain(env, passedMark+link), nil
}

// programsOnPath are the programs that name may start, in the order of PATH,
// each once; name with a slash is the one it names.
func programsOnPath(name string) []string {
	if strings.ContainsRune(name, filepath.Separator) {
		return []string{name}
	}
	var programs []string
	var seen []os.FileInfo
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if err != nil { //nolint:silent-error-handling // As a shell looks for it: what cannot be read is not the program.
			continue
		}
		if info.IsDir() || info.Mode()&0o111 == 0 || slices.ContainsFunc(seen, func(other os.FileInfo) bool { return os.SameFile(info, other) }) {
			continue
		}
		programs, seen = append(programs, path), append(seen, info)
	}
	return programs
}
