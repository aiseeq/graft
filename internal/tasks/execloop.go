package tasks

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aiseeq/graft/v2/internal/envx"
)

// ExecChainEnv keeps a wrapper on PATH, such as a script named go that hands
// its command to graft exec, from calling graft without end. Each word is a
// program graft started: askedMark for the go that graft or the program of
// remote_heavy asks itself, heavyMark or lightMark with the digest of the
// command for one of graft exec.
const ExecChainEnv = "GRAFT_EXEC_CHAIN"

const (
	askedMark = "a"
	heavyMark = "h"
	lightMark = "l"
	// maxExecChain ends what the words do not tell: a wrapper that adds a flag
	// makes a new command of the old one each time.
	maxExecChain = 10
)

func execMark(heavy bool) string {
	if heavy {
		return heavyMark
	}
	return lightMark
}

// execLink is a command in dir as ExecChainEnv names it.
func execLink(dir string, argv []string) string {
	return pathDigest(dir, argv...)
}

// pathDigest is of the file that path leads to, whatever links it goes by.
func pathDigest(path string, more ...string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	sum := sha256.Sum256([]byte(path + "\x00" + strings.Join(more, "\x00")))
	return hex.EncodeToString(sum[:8])
}

func execChain(env []string) []string { return strings.Fields(lookupEnvValue(env, ExecChainEnv)) }

// withStarted adds to env's chain that name is started under mark: the first
// program of that name on PATH.
func withStarted(env []string, mark, name string) []string {
	word := mark + ":"
	if programs := programsOnPath(name); len(programs) > 0 {
		word += pathDigest(programs[0])
	}
	return envx.Set(env, ExecChainEnv, strings.Join(append(execChain(env), word), " "))
}

func isAsked(word string) bool { return strings.HasPrefix(word, askedMark+":") }

// asksGo is env for a go that graft asks for itself.
func asksGo(env []string) []string {
	if slices.ContainsFunc(execChain(env), isAsked) {
		return env
	}
	return withStarted(env, askedMark, "go")
}

// commandChain is the ExecChainEnv of the commands of tasks: graft does not
// ask through them.
func commandChain(env []string) []string {
	chain := execChain(env)
	kept := slices.DeleteFunc(slices.Clone(chain), isAsked)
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
// asked go and the wrapper turned that into a graft exec. The program is the
// first of that name on PATH but the scripts already started so. A light exec
// above does not count for a heavy one, which still needs its admission.
func PassedExec(dir string, argv []string, heavy bool) (path string, env []string, err error) {
	if !heavy {
		if heavy, err = execHeavyAsked(); err != nil {
			return "", nil, err
		}
	}
	env = os.Environ()
	chain := execChain(env)
	mark := execMark(heavy) + execLink(dir, argv)
	asked, again := false, false
	started := map[string]bool{}
	for _, word := range chain {
		of, program, _ := strings.Cut(word, ":")
		ask, same := of == askedMark, of == mark
		if ask || same {
			started[program] = true
		}
		asked, again = asked || ask, again || same
	}
	if asked {
		mark = askedMark
	}
	if len(chain) >= maxExecChain {
		return "", nil, fmt.Errorf("%d graft exec commands already run one under another: %s hands commands back to graft exec, "+
			"and this would go on without end; let it start the real program by its full path", len(chain), wrapperIn(argv))
	}
	// A script given by its path stands for no other program.
	if !asked && (!again || strings.ContainsRune(argv[0], filepath.Separator)) {
		return "", nil, nil
	}
	programs := programsOnPath(argv[0])
	for _, program := range programs {
		if !started[pathDigest(program)] || !isScript(program) {
			return program, envx.Set(env, ExecChainEnv, strings.Join(append(chain, mark+":"+pathDigest(program)), " ")), nil
		}
	}
	if len(programs) == 0 {
		return "", nil, nil // the exec says so itself
	}
	return "", nil, fmt.Errorf("%s hands the command back to graft exec, which is already running it, and PATH has no other %s: "+
		"this would go on without end; let it start the real program by its full path", programs[len(programs)-1], filepath.Base(argv[0]))
}

// wrapperIn is the script that argv starts by a name on PATH, for a message:
// nice go test may come back through go. Without one it is argv's program.
func wrapperIn(argv []string) string {
	for _, word := range argv {
		if programs := programsOnPath(word); len(programs) > 0 && isScript(programs[0]) {
			return programs[0]
		}
	}
	return argv[0]
}

// isScript tells a program that may be a wrapper from a binary, which a graft
// exec above may have started for the command that now asks for it again.
func isScript(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 2)
	n, err := f.Read(head)
	return err == nil && string(head[:n]) == "#!"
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
		if !filepath.IsAbs(dir) {
			continue // LookPath refuses what it finds there
		}
		path, err := exec.LookPath(filepath.Join(dir, name))
		if err != nil { //nolint:silent-error-handling // most of PATH has no such program
			continue
		}
		info, err := os.Stat(path)
		if err != nil { //nolint:silent-error-handling // gone since LookPath
			continue
		}
		if slices.ContainsFunc(seen, func(other os.FileInfo) bool { return os.SameFile(info, other) }) {
			continue
		}
		programs, seen = append(programs, path), append(seen, info)
	}
	return programs
}
