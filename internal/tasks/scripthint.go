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
	"mvdan.cc/sh/v3/syntax"
)

// argumentLimit is the longest argument Linux starts a command with: 32 pages
// with the byte that ends it.
const argumentLimit = 32*4096 - 1

// textShells run a script given as a text the way they run its file.
var textShells = []string{"sh", "bash", "dash"}

// hintExec runs at placement, before admission. Each proposed command
// must pass the same checks as an exec without --local.
func (r *Runner) hintExec(t *config.Task, dir string) {
	if len(t.Run) != 1 || len(t.Run[0].Argv) == 0 {
		return
	}
	// adviseExecLocal already checked this command. A ready call with
	// just the flag removed takes precedence over both rewrites.
	if n := len(r.frames); ownExecLocal() && n > 0 && r.frames[n-1].localNeeds == "" {
		return
	}
	if !r.keptHere(t, dir) {
		return
	}
	if command := r.logCommand(t, dir); command != "" {
		fmt.Fprintf(r.Stderr, "graft: exec: to run on %s and keep the log here: %s\n", r.remoteHeavy.Host, command)
	} else if command := r.scriptTextCommand(t, dir); command != "" {
		fmt.Fprintf(r.Stderr, "graft: exec: given as text, the script goes to %s; keep its temporary files in mktemp -d and print its result, as files outside the tree stay there: %s\n",
			r.remoteHeavy.Host, command)
	}
}

// QuoteArgs uses single quotes around words containing a newline.
// Spell that byte separately so even a multiline script takes one line.
func (r *Runner) execLine(argv []string) string {
	return strings.ReplaceAll(r.ExecAgain+" -- "+envs.QuoteArgs(argv), "\n", `'$'\n''`)
}

// singleLogCommand moves only the final stdout redirect of an unconditional
// simple command. Earlier commands could also print, change directories
// or skip the last command, leaving an existing log untouched.
func (r *Runner) singleLogCommand(t *config.Task, dir string) string {
	args := t.Run[0].Argv
	if len(args) != 3 || filepath.Base(args[0]) != "bash" || args[1] != "-c" {
		return ""
	}
	tree, err := parseShell(args[2])
	//nolint:error-masking,silent-error-handling // invalid shell text cannot produce a safe hint
	if err != nil {
		return ""
	}
	out, ok := singleLogShape(tree)
	if !ok {
		return ""
	}
	raw := tree.source(out.Word)
	if strings.ContainsAny(raw, "$\x60*?[]{}\\\r\n") {
		return ""
	}
	path := plainWord(raw)
	abs := path
	if !filepath.IsAbs(path) {
		abs = filepath.Join(dir, path)
	}
	if outsideTree(r.Root, abs) == "" || strings.HasPrefix(path, "~") {
		return ""
	}
	if info, err := os.Lstat(abs); err == nil && !info.Mode().IsRegular() || err != nil && !errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if !outputDirectory(filepath.Dir(abs)) {
		return ""
	}
	argv := slices.Clone(args)
	argv[2] = strings.TrimSpace(args[2][:offsetOf(out)] + args[2][out.End().Offset():])
	candidate := *t
	candidate.Run = []config.Step{{Argv: argv}}
	if r.keptHere(&candidate, dir) {
		return ""
	}
	return r.execLine(argv) + " > " + envs.Quote(path)
}

func singleLogShape(tree *shellTree) (*syntax.Redirect, bool) {
	if len(tree.file.Stmts) != 1 {
		return nil, false
	}
	stmt := tree.file.Stmts[0]
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || stmt.Background || stmt.Negated || stmt.Coprocess || len(call.Args) == 0 || len(stmt.Redirs) == 0 {
		return nil, false
	}
	out := stmt.Redirs[0]
	if out.Op != syntax.RdrOut || out.N != nil || offsetOf(out) < int(call.End().Offset()) {
		return nil, false
	}
	// 2>&1 following >file must stay inside bash. Moving it to graft
	// would mix graft's own diagnostics into the log.
	if len(stmt.Redirs) > 2 || len(stmt.Redirs) == 2 && tree.source(stmt.Redirs[1]) != "2>&1" {
		return nil, false
	}
	return out, true
}

func outputDirectory(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// scriptTextCommand gives the shell its script as text when the file
// itself cannot travel.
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
	resolved, err := filepath.EvalSymlinks(path)
	//nolint:error-masking,silent-error-handling // an unresolved script cannot produce a safe hint
	if err != nil {
		return ""
	}
	if outsideTree(r.Root, path) == "" || outsidePrivate(path) != "" || outsidePrivate(resolved) != "" {
		return ""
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
	if !r.keptHere(&asText, dir) {
		return strings.ReplaceAll(r.execLine(shell)+` -c "$(cat `+envs.Quote(script)+`)"`, "\n", `'$'\n''`)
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
		if run.from != shellRunsFile || len(run.params) != 0 {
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
		if newScriptScan(r).boundCommand(calls[i].Name, append([]string{calls[i].Name}, calls[i].Args...), dir) != "" {
			return true
		}
	}
	return false
}
