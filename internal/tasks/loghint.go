package tasks

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/envs"
	"mvdan.cc/sh/v3/interp"
	"mvdan.cc/sh/v3/syntax"
)

// logHint builds the call for a script of bash -c whose commands stay here only
// for a log outside the tree: exec goes into the script, before each of them,
// and the shell of this machine keeps the logs, cd and the exit code.
type logHint struct {
	runner *Runner
	task   *config.Task
	tree   *shellTree
	text   string
	dir    string // where the script is, cd followed
	set    bool   // the script has set a variable: the host does not get it
	moved  bool   // a cd ran only if the command before it did
	lost   bool   // such a cd was in a statement before this one
	line   strings.Builder
	copied int // of text into line
	logged int
}

// lightCommands may run beside a logged command: they look at a log or say how
// it went. What may work long, sort of a big file, has to wait in the queue.
var lightCommands = []string{
	"cat", "date", "grep", "head", "ls", "mkdir", "rg", "rm", "sed", "tail", "wc",
	"echo", "printf", "true", "false", "exit", "test", "[", ":",
}

// shellOption is a word of set that changes nothing for the commands it starts,
// unlike -a.
var shellOption = regexp.MustCompile(`^(?:-[eux]*o?|errexit|nounset|pipefail|xtrace)$`)

// logCommand is that call, "" when the script has a command to run elsewhere
// without a log, or one that would not run on the host as it does here.
func (r *Runner) logCommand(t *config.Task, dir string) string {
	args := t.Run[0].Argv
	if filepath.Base(args[0]) != "bash" {
		return ""
	}
	source, index, text := shellcmd.ShellScript("bash", args[1:])
	if source != shellcmd.ScriptText {
		return ""
	}
	tree, err := parseShell(text)
	//nolint:error-masking,silent-error-handling // no hint for a text that is not a script: bash itself says what is wrong when it runs
	if err != nil {
		return ""
	}
	h := &logHint{runner: r, task: t, tree: tree, text: text, dir: dir}
	for _, stmt := range tree.file.Stmts {
		if !h.statement(stmt, true, true) {
			return ""
		}
		h.lost = h.moved
	}
	if h.logged == 0 {
		return ""
	}
	h.line.WriteString(text[h.copied:])
	argv := slices.Clone(args)
	argv[index+1] = h.line.String()
	return pasteLine(envs.QuoteArgs(argv))
}

// statement takes one statement of the script; false means no hint. here is
// true where a command has the directory and the streams of the script itself,
// first where it runs whatever the ones before it in its chain did.
func (h *logHint) statement(stmt *syntax.Stmt, here, first bool) bool {
	if stmt.Background || stmt.Coprocess || !h.substitutions(stmt) {
		return false
	}
	switch cmd := stmt.Cmd.(type) {
	case *syntax.BinaryCmd:
		chain := here && (cmd.Op == syntax.AndStmt || cmd.Op == syntax.OrStmt)
		return len(stmt.Redirs) == 0 && h.statement(cmd.X, chain, first) && h.statement(cmd.Y, here && cmd.Op == syntax.AndStmt, false)
	case *syntax.IfClause:
		for part := cmd; part != nil; part = part.Else {
			for _, inner := range slices.Concat(part.Cond, part.Then) {
				if !h.statement(inner, false, false) {
					return false
				}
			}
		}
		return true
	case *syntax.TestClause, *syntax.ArithmCmd:
		return true
	case *syntax.CallExpr:
		return h.call(stmt, cmd, here, first)
	}
	return false
}

// substitutions allows only light commands in $(…) of the statement's words.
func (h *logHint) substitutions(stmt *syntax.Stmt) bool {
	switch stmt.Cmd.(type) {
	case *syntax.BinaryCmd, *syntax.IfClause:
		return true // each command in it is asked on its own
	}
	ok := true
	syntax.Walk(stmt, func(node syntax.Node) bool {
		switch node := node.(type) {
		case *syntax.ProcSubst:
			ok = false
		case *syntax.CmdSubst:
			for _, inner := range node.Stmts {
				ok = ok && h.statement(inner, false, false)
			}
			return false
		}
		return ok
	})
	return ok
}

func (h *logHint) call(stmt *syntax.Stmt, call *syntax.CallExpr, here, first bool) bool {
	if len(call.Args) == 0 {
		// The code of the command before is kept in a variable of the script alone,
		// unless the caller has exported one of that name.
		name, code := strings.CutSuffix(h.tree.source(call), "=$?")
		_, exported := os.LookupEnv(name)
		h.set = h.set || !code || exported || len(call.Assigns) != 1
		return true
	}
	name := plainWord(h.tree.source(call.Args[0]))
	if log := h.outsideLog(stmt); log != nil && !slices.Contains(lightCommands, name) {
		return here && !h.set && !h.lost && h.insert(stmt, call, log)
	}
	switch name {
	case "cd":
		h.moved = h.moved || !first
		return here && h.cd(call)
	case "set":
		return !slices.ContainsFunc(call.Args[1:], func(word *syntax.Word) bool { return !shellOption.MatchString(h.tree.source(word)) })
	}
	return slices.Contains(lightCommands, name)
}

// insert puts exec before a logged command. With 2>&1 the two streams are joined
// in a shell of the host: the lines of graft must not get into the log.
func (h *logHint) insert(stmt *syntax.Stmt, call *syntax.CallExpr, log *syntax.Redirect) bool {
	merge := log.Op == syntax.RdrAll || log.Op == syntax.AppAll
	switch {
	case stmt.Redirs[0] != log || log.N != nil || len(call.Assigns) > 0 || interp.IsBuiltin(plainWord(h.tree.source(call.Args[0]))):
		return false
	case len(stmt.Redirs) == 2 && !merge && h.tree.source(stmt.Redirs[1]) == "2>&1":
		merge = true
	case len(stmt.Redirs) != 1:
		return false
	}
	start, end := offsetOf(call.Args[0]), int(call.Args[len(call.Args)-1].End().Offset())
	if offsetOf(log) < end {
		return false
	}
	argv := make([]string, len(call.Args))
	for i, word := range call.Args {
		raw := h.tree.source(word)
		if strings.ContainsAny(raw, "$`*?[]{}~\\") {
			return false
		}
		argv[i] = plainWord(raw)
	}
	command := h.text[start:end]
	if merge {
		argv = []string{"bash", "-c", command + " 2>&1"}
		command = envs.QuoteArgs(argv)
	}
	candidate := *h.task
	candidate.Dir = ""
	candidate.Run = []config.Step{{Argv: argv}}
	if MutGroup(argv) || h.runner.keptHere(&candidate, h.dir) {
		return false
	}
	op := " > "
	if log.Op == syntax.AppOut || log.Op == syntax.AppAll {
		op = " >> "
	}
	h.line.WriteString(h.text[h.copied:start] + h.runner.ExecAgain + " -- " + command + op + h.tree.source(log.Word))
	h.copied = int(stmt.Redirs[len(stmt.Redirs)-1].End().Offset())
	h.logged++
	return true
}

// cd follows a cd to a directory of the tree. Like bash it keeps the path as it
// is written: .. after a link leads back to where the link is.
func (h *logHint) cd(call *syntax.CallExpr) bool {
	if len(call.Args) != 2 {
		return false
	}
	path := plainWord(h.tree.source(call.Args[1]))
	if unknownWord(path) || path == "-" {
		return false
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(h.dir, path)
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || !pathWithin(real, h.runner.Root) {
		return false
	}
	h.dir = path
	return true
}

// outsideLog is the redirection of the statement to a regular file outside the
// tree, one that is there or will be.
func (h *logHint) outsideLog(stmt *syntax.Stmt) *syntax.Redirect {
	for _, redir := range stmt.Redirs {
		if !slices.Contains([]syntax.RedirOperator{syntax.RdrOut, syntax.AppOut, syntax.RdrAll, syntax.AppAll}, redir.Op) {
			continue
		}
		path := plainWord(h.tree.source(redir.Word))
		if unknownWord(path) {
			continue
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(h.dir, path)
		}
		if outsideTree(h.runner.Root, path) == "" {
			continue
		}
		if info, err := os.Lstat(path); os.IsNotExist(err) || err == nil && info.Mode().IsRegular() {
			return redir
		}
	}
	return nil
}
