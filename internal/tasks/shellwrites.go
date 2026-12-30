package tasks

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/aiseeq/akit/v2/shellcmd"
	"mvdan.cc/sh/v3/syntax"
)

// redirWrites reports whether a redirection opens target, the source of its
// word, to write. akit answers for a file written for sure, graft asks for one
// that may be: <> opens it for both, and zsh writes the file of 2>&file, an
// error in bash, so the descriptor is left out.
func redirWrites(redir *syntax.Redirect, target string) bool {
	return redir.Op == syntax.RdrInOut || shellcmd.RedirWrites(redir.Op.String(), "", target, !strings.ContainsAny(target, "$`"))
}

// writes is why a redirection in the text writes a file here.
func (c *callReader) writes() string {
	why := ""
	syntax.Walk(c.tree.file, func(node syntax.Node) bool {
		stmt, ok := node.(*syntax.Stmt)
		if !ok {
			return why == ""
		}
		for _, redir := range stmt.Redirs {
			target := c.tree.source(redir.Word)
			_, process := redir.Word.Parts[0].(*syntax.ProcSubst)
			if process || !redirWrites(redir, target) {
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
