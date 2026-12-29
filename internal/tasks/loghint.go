package tasks

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/envs"
	"mvdan.cc/sh/v3/interp"
	"mvdan.cc/sh/v3/syntax"
)

// Leave control flow, redirections and status handling to the original
// shell. Insert a separate exec only at the start of each logged command.
func (r *Runner) logCommand(t *config.Task, dir string) string {
	args := t.Run[0].Argv
	if r.ExecAgain == "" || filepath.Base(args[0]) != "bash" {
		return ""
	}
	if line := r.singleLogCommand(t, dir); line != "" {
		return line
	}
	source, index, text := shellcmd.ShellScript("bash", args[1:])
	if source != shellcmd.ScriptText {
		return ""
	}
	tree, err := parseShell(text)
	//nolint:error-masking,silent-error-handling // invalid shell text cannot produce a safe hint
	if err != nil {
		return ""
	}
	at, ok := r.loggedCommands(tree, t, dir)
	if !ok || len(at) == 0 {
		return ""
	}
	var line strings.Builder
	start := 0
	for _, pos := range at {
		line.WriteString(text[start:pos])
		line.WriteString(r.ExecAgain + " -- ")
		start = pos
	}
	line.WriteString(text[start:])
	argv := slices.Clone(args)
	argv[index+1] = line.String()
	return strings.ReplaceAll(envs.QuoteArgs(argv), "\n", `'$'\n''`)
}

func (r *Runner) loggedCommands(tree *shellTree, t *config.Task, dir string) ([]int, bool) {
	var at []int
	ok := true
	syntax.Walk(tree.file, func(n syntax.Node) bool {
		if !ok {
			return false
		}
		if _, subst := n.(*syntax.CmdSubst); subst {
			ok = false
			return false
		}
		if _, subst := n.(*syntax.ProcSubst); subst {
			ok = false
			return false
		}
		stmt, isStmt := n.(*syntax.Stmt)
		if !isStmt {
			return true
		}
		pos, logged, valid := r.logStatement(tree, stmt, t, &dir)
		ok = valid
		if logged {
			at = append(at, pos)
		}
		return ok
	})
	return at, ok
}

func (r *Runner) logStatement(tree *shellTree, stmt *syntax.Stmt, t *config.Task, dir *string) (int, bool, bool) {
	if stmt.Background || stmt.Coprocess {
		return 0, false, false
	}
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok {
		switch stmt.Cmd.(type) {
		case *syntax.BinaryCmd, *syntax.DeclClause, *syntax.TestClause:
			return 0, false, true
		default:
			return 0, false, false
		}
	}
	if len(call.Args) == 0 {
		return 0, false, true
	}
	name := plainWord(tree.source(call.Args[0]))
	if tree.outsideLog(stmt, *dir, r.Root) {
		return offsetOf(call.Args[0]), true, r.loggableCall(tree, call, t, *dir, name)
	}
	if name == "cd" {
		return 0, false, r.logCD(tree, call, dir)
	}
	return 0, false, logHelper(name, call.Args[1:], tree)
}

func (r *Runner) loggableCall(tree *shellTree, call *syntax.CallExpr, t *config.Task, dir, name string) bool {
	if len(call.Assigns) != 0 || interp.IsBuiltin(name) {
		return false
	}
	argv := make([]string, len(call.Args))
	for i, word := range call.Args {
		raw := tree.source(word)
		if strings.ContainsAny(raw, "$\x60*?[]{}~") {
			return false
		}
		argv[i] = plainWord(raw)
	}
	candidate := *t
	candidate.Dir = ""
	candidate.Run = []config.Step{{Argv: argv}}
	return !r.keptHere(&candidate, dir)
}

func (r *Runner) logCD(tree *shellTree, call *syntax.CallExpr, dir *string) bool {
	if len(call.Args) != 2 {
		return false
	}
	path := plainWord(tree.source(call.Args[1]))
	if !filepath.IsAbs(path) {
		path = filepath.Join(*dir, path)
	}
	next, err := filepath.EvalSymlinks(path)
	if err != nil || !pathWithin(next, r.Root) {
		return false
	}
	*dir = next
	return true
}

func (tree *shellTree) outsideLog(stmt *syntax.Stmt, dir, root string) bool {
	for _, redir := range stmt.Redirs {
		if !slices.Contains(shellWriteOps, redir.Op) {
			continue
		}
		path := plainWord(tree.source(redir.Word))
		if unknownWord(path) || redir.Op == syntax.DplOut && descriptor.MatchString(path) {
			continue
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		if outsideTree(root, path) != "" {
			info, err := os.Lstat(path)
			return os.IsNotExist(err) || err == nil && info.Mode().IsRegular()
		}
	}
	return false
}

func logHelper(name string, args []*syntax.Word, tree *shellTree) bool {
	switch filepath.Base(name) {
	case "tail", "head", "grep", "cat", "date", "mkdir", "wc":
		return true
	case "sed":
		for _, word := range args {
			arg := plainWord(tree.source(word))
			if strings.HasPrefix(arg, "--in-place") || strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && strings.Contains(arg, "i") {
				return false
			}
		}
		return true
	}
	return interp.IsBuiltin(name)
}
