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
	if err != nil {
		return ""
	}
	var at []int
	ok := true
	syntax.Walk(tree.file, func(n syntax.Node) bool {
		if !ok {
			return false
		}
		switch node := n.(type) {
		case *syntax.CmdSubst, *syntax.ProcSubst:
			ok = false
		case *syntax.Stmt:
			if node.Background || node.Coprocess {
				ok = false
				break
			}
			switch call := node.Cmd.(type) {
			case *syntax.BinaryCmd, *syntax.DeclClause, *syntax.TestClause:
			case *syntax.CallExpr:
				if len(call.Args) == 0 {
					break
				}
				name := plainWord(tree.source(call.Args[0]))
				if tree.outsideLog(node, dir, r.Root) {
					argv := make([]string, len(call.Args))
					for i, word := range call.Args {
						raw := tree.source(word)
						if strings.ContainsAny(raw, "$\x60*?[]{}~") {
							ok = false
							return false
						}
						argv[i] = plainWord(raw)
					}
					candidate := *t
					candidate.Dir = ""
					candidate.Run = []config.Step{{Argv: argv}}
					ok = len(call.Assigns) == 0 && !interp.IsBuiltin(name) && !r.keptHere(&candidate, dir)
					at = append(at, offsetOf(call.Args[0]))
				} else if name == "cd" {
					if len(call.Args) != 2 {
						ok = false
						break
					}
					path := plainWord(tree.source(call.Args[1]))
					if !filepath.IsAbs(path) {
						path = filepath.Join(dir, path)
					}
					next, err := filepath.EvalSymlinks(path)
					ok = err == nil && pathWithin(next, r.Root)
					dir = next
				} else {
					ok = logHelper(name, call.Args[1:], tree)
				}
			default:
				ok = false
			}
		}
		return ok
	})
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
