package tasks

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// shellWriteOps are the redirections that open a file to write. >& does so
// before a word that is no descriptor.
var shellWriteOps = []syntax.RedirOperator{syntax.RdrOut, syntax.AppOut, syntax.RdrClob, syntax.RdrInOut, syntax.RdrAll, syntax.AppAll, syntax.DplOut}

var descriptor = regexp.MustCompile(`^(?:[0-9]+-?|-)$`)

// writes is why a redirection in the text writes a file here.
func (c *callReader) writes() string {
	why := ""
	syntax.Walk(c.tree.file, func(node syntax.Node) bool {
		stmt, ok := node.(*syntax.Stmt)
		if !ok {
			return why == ""
		}
		// A read-only mount can reject a write without changing anything.
		// If the shell also masks that failure, neither host check can tell.
		if b, ok := stmt.Cmd.(*syntax.BinaryCmd); ok && b.Op == syntax.OrStmt && c.inputs != nil &&
			slices.Contains([]string{"true", ":"}, strings.TrimSpace(c.tree.source(b.Y))) {
			left := c.value(c.tree.source(b.X), offsetOf(b.X))
			for path := range c.inputs.files {
				if !pathWithin(path, c.r.Root) && strings.Contains(left, path) {
					why = c.in(c.name + " ignores errors using read-only input " + path)
					return false
				}
			}
		}
		for _, redir := range stmt.Redirs {
			target := c.tree.source(redir.Word)
			_, process := redir.Word.Parts[0].(*syntax.ProcSubst)
			if !process && redir.Op == syntax.RdrIn && c.inputs != nil && !c.guess {
				offset := offsetOf(redir.Word)
				if why = c.readPath(c.value(plainWord(target), offset), c.dirsAt(offset)); why != "" {
					return false
				}
			}
			if process || !slices.Contains(shellWriteOps, redir.Op) || redir.Op == syntax.DplOut && descriptor.MatchString(target) {
				continue
			}
			if why = c.writesTo(target, offsetOf(redir.Word)); why != "" {
				return false
			}
		}
		return why == ""
	})
	return why
}

// writesTo is why a file the command at offset opens to write keeps the step
// here. One in a directory only the run knows may lie outside the tree, as a
// variable's file mostly does; in the tree, the host's writes show it.
func (c *callReader) writesTo(target string, offset int) string {
	if c.inputs != nil && !c.temporary(target) {
		// Preserve the existing handling of variable targets in the tree.
		filled := strings.Trim(c.value(target, offset), `'"`)
		if slices.ContainsFunc(c.dirsAt(offset).paths(filled), func(p string) bool {
			return outsideTree(c.r.Root, p) != ""
		}) {
			target = filled
		}
	}
	target = strings.Trim(target, `'"`)
	if c.guess || !writesFile(target) || !filepath.IsAbs(target) && c.dirsAt(offset).unknown {
		return ""
	}
	return c.in(c.name + " writes " + target + " where it runs, and the host's files are not brought back")
}

// tee is the same for the files tee is given.
func (c *callReader) tee(args []string, offset int) string {
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			continue
		}
		if why := c.writesTo(arg, offset); why != "" {
			return why
		}
	}
	return ""
}

// temporary reports whether a word is what mktemp made or a path in it. No
// file there is one of the tree.
func (c *callReader) temporary(word string) bool {
	made := func(word string) bool { return strings.HasPrefix(strings.TrimPrefix(word, `"`), "$(mktemp") }
	variable := firstVariable.FindStringSubmatch(word)
	if variable == nil {
		return made(word)
	}
	values := c.tree.values[variable[1]]
	return len(values) > 0 && !slices.ContainsFunc(values, func(v shellValue) bool { return v.append || len(v.words) != 1 || !made(v.words[0]) })
}

// firstVariable is a word that is a variable or a path in the directory it names.
var firstVariable = regexp.MustCompile(`^"?\$\{?(\w+)\}?"?(?:/|$)`)

// shellNamed reports whether path has the suffix of a shell script.
func shellNamed(path string) bool {
	return slices.Contains([]string{".sh", ".bash", ".zsh", ".ksh"}, filepath.Ext(path))
}
