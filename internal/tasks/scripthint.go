package tasks

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/envs"
	"github.com/aiseeq/graft/v2/internal/progress"
	"github.com/aiseeq/graft/v2/internal/stats"
	"mvdan.cc/sh/v3/syntax"
)

// argumentLimit is the longest argument Linux starts a command with: 32 pages
// with the byte that ends it.
const argumentLimit = 32*4096 - 1

// textShells run a script given as a text the way they run its file.
var textShells = []string{"sh", "bash", "dash"}

// hintScriptText prints the command that runs on the host when nothing but the
// place of its script, outside the work tree, keeps an exec here.
func (r *Runner) hintScriptText(t *config.Task, dir string) {
	if command := r.scriptTextCommand(t, dir); command != "" {
		fmt.Fprintf(r.Stderr, "graft: exec: given as text, the script goes to %s; keep its temporary files in mktemp -d and print its result, as the files it writes stay there: %s\n",
			r.remoteHeavy.Host, command)
	}
}

// hintBound prints the call of a task that stays here which goes to the host.
func (r *Runner) hintBound(name string, t *config.Task, dir string) {
	if name == ExecTask {
		if r.localForNothing() {
			return // adviseExecLocal has printed it
		}
		if ready := r.hintExec(t, dir); ready != "" {
			progress.Printf(r.Stderr, "graft: exec: with --env NAME for a variable of yours the command needs, %s\n", ready)
			return
		}
	}
	r.hintScriptText(t, dir)
}

// hintExec is the ready call for the host of a command that stays here, "" when
// the call would stay here too or the command would not run there as it does here.
func (r *Runner) hintExec(t *config.Task, dir string) string {
	by := os.Getenv(HeavyByEnv)
	if r.ExecAgain == "" || by != "" && by != os.Getenv(stats.EnvRun) || len(t.Run) != 1 || len(t.Run[0].Argv) == 0 || r.partOrInputHere(ExecTask) != "" {
		return ""
	}
	if MutGroup(t.Run[0].Argv) {
		return ""
	}
	if !r.localForNothing() && !r.keptHere(t, dir) {
		return ""
	}
	if command := r.logCommand(t, dir); command != "" {
		return "to run on " + r.remoteHeavy.Host + " and keep the log here: " + command
	}
	candidate := *t
	candidate.Dir = ""
	if r.keptHere(&candidate, dir) {
		return ""
	}
	return "to run on " + r.remoteHeavy.Host + ": " + pasteLine(r.ExecAgain+" -- "+envs.QuoteArgs(t.Run[0].Argv))
}

// MutGroup reports whether argv is mut --group: main places its parts itself.
func MutGroup(argv []string) bool {
	return len(argv) > 1 && filepath.Base(argv[0]) == "mut" && slices.ContainsFunc(argv[1:], func(word string) bool {
		return word == "--group" || strings.HasPrefix(word, "--group=")
	})
}

// localForNothing reports whether exec has --local and nothing else was found
// that keeps its command here.
func (r *Runner) localForNothing() bool {
	return ownExecLocal() && len(r.frames) > 0 && r.frames[len(r.frames)-1].localNeeds == ""
}

// pasteLine is a quoted command without line breaks: those of its words are
// written as $'\n'.
func pasteLine(command string) string {
	return strings.ReplaceAll(command, "\n", `'$'\n''`)
}

// scriptTextCommand is that command, "" when there is none.
func (r *Runner) scriptTextCommand(t *config.Task, dir string) string {
	if r.ExecAgain == "" {
		return ""
	}
	shell, script := shellScript(t.Run[0].Argv, dir)
	if script == "" {
		return ""
	}
	path := script
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	text, ok := argumentText(path)
	if !ok || needsOwnFile(text) || r.runsHomeProgram(text, dir) {
		return ""
	}
	argv := append(slices.Clone(shell), "-c", text)
	// A text that begins as an option is none to the shell, and what followed
	// the script stands in shell after it.
	if run := readShellArgs(filepath.Base(argv[0]), argv[1:]); run.from != shellRunsText || run.script != text {
		return ""
	}
	asText := *t
	asText.Run = []config.Step{{Argv: argv}}
	if r.keptHere(t, dir) && !r.keptHere(&asText, dir) {
		return r.ExecAgain + " -- " + envs.QuoteArgs(shell) + ` -c "$(cat ` + shellcmd.Quote(script) + `)"`
	}
	return ""
}

// keptHere reports whether an exec stays here for what it needs, --local or not.
func (r *Runner) keptHere(t *config.Task, dir string) bool {
	if why, err := r.noTreeHere(t, dir); why != "" || err != nil {
		return true
	}
	if why, err := r.needsHere(t, dir); why != "" || err != nil {
		return true
	}
	return r.userHostStays(t, dir, nil) != "" || r.hostWroteBefore(t.Run[0], t) != ""
}

// shellScript is the script file that argv runs and the words before its last
// one, the shell with its options; script is "" for another command.
func shellScript(argv []string, dir string) (shell []string, script string) {
	if len(argv) == 1 && strings.ContainsRune(argv[0], filepath.Separator) {
		shell = shebangShell(argv[0], dir)
		script = argv[0]
	} else {
		run := readShellArgs(filepath.Base(argv[0]), argv[1:])
		if run.from != shellRunsFile {
			return nil, ""
		}
		shell, script = argv[:len(argv)-1], run.script
		if last := shell[len(shell)-1]; last == "--" || last == "-" {
			shell = shell[:len(shell)-1]
		}
	}
	if len(shell) == 0 || !slices.Contains(textShells, filepath.Base(shell[0])) {
		return nil, ""
	}
	return shell, script
}

// shebang is a first line with one option at most: the system gives all that
// follows the program as one word.
var shebang = regexp.MustCompile(`\A#![ \t]*[^ \t\r\n]+(?:[ \t]+[^ \t\r\n]+)?[ \t]*(?:\n|\z)`)

// shebangShell is what the first line of a program names, with its option; env
// before it finds it here as graft does there.
func shebangShell(path, dir string) []string {
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 { //nolint:masked-error-in-or-condition // Such a command fails by itself, and no text helps it.
		return nil
	}
	head, err := readHead(path)
	if err != nil { //nolint:silent-error-handling // As above.
		return nil
	}
	words := strings.Fields(shebang.FindString(string(head)))
	if len(words) == 0 {
		return nil
	}
	if words[0] = strings.TrimPrefix(words[0], "#!"); words[0] == "" {
		words = words[1:]
	}
	if len(words) == 2 && filepath.Base(words[0]) == "env" {
		words = words[1:]
	}
	return words
}

// argumentText is the script at path as "$(cat path)" gives it, ok false when
// it is no text or too long for an argument.
func argumentText(path string) (text string, ok bool) {
	if file, unread := scriptFile(path); !file || unread != "" {
		return "", false
	}
	data, err := readHead(path)
	if err != nil || bytes.IndexByte(data, 0) >= 0 { //nolint:masked-error-in-or-condition // Without its text there is no command to advise.
		return "", false
	}
	text = strings.TrimRight(string(data), "\n")
	// graft fills {threads} in the words of a command, not in a file.
	return text, len(text) <= argumentLimit && !strings.Contains(text, config.ThreadsPlaceholder)
}

// scriptFileWord is what a text given to eval or trap names its script file by.
var scriptFileWord = regexp.MustCompile(`\$\{?0\b|BASH_SOURCE|BASH_ARGV0`)

// needsOwnFile reports whether a script asks for its own name or place, which
// its text does not have.
func needsOwnFile(text string) bool {
	tree, err := parseShell(text)
	if err != nil { //nolint:error-masking // A text graft cannot read stays here anyway.
		return true
	}
	needs := false
	syntax.Walk(tree.file, func(node syntax.Node) bool {
		switch node := node.(type) {
		case *syntax.ParamExp:
			needs = needs || node.Param != nil && slices.Contains([]string{"0", "BASH_SOURCE", "BASH_ARGV0"}, node.Param.Value)
		case *syntax.CallExpr:
			if len(node.Args) > 1 && slices.Contains([]string{"eval", "trap"}, tree.source(node.Args[0])) {
				needs = needs || scriptFileWord.MatchString(tree.source(node))
			}
		}
		return !needs
	})
	return needs
}

// runsHomeProgram reports whether a command of shell text is a program the host
// does not have, as boundCommand tells of the program of a step.
func (r *Runner) runsHomeProgram(text, dir string) bool {
	calls, err := shellcmd.Calls(text)
	var nested *shellcmd.NestedError
	if err != nil && !errors.As(err, &nested) { // as above
		return true
	}
	for i := range calls {
		if r.boundCommand(calls[i].Name, append([]string{calls[i].Name}, calls[i].Args...), dir) != "" {
			return true
		}
	}
	return false
}
