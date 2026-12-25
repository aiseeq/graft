package tasks

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// outsideGoVerb is a verb of a format, "%s" or "%02d".
var outsideGoVerb = regexp.MustCompile(`%[-+# 0-9.]*[a-zA-Z]`)

// outsideGoLinkOut is "" when the symlink at path is relative, never leaves the
// tree under root on its way and leads to a file there, and otherwise says
// where it leads: the host gets the link and what it names. A link it passes is
// an entry of the tree too and is checked on its own.
func outsideGoLinkOut(root, path string) string {
	target, err := os.Readlink(path)
	if err != nil {
		return fmt.Sprintf("cannot be read (%v)", err)
	}
	if filepath.IsAbs(target) {
		return "names the absolute path " + outsideGoName(target)
	}
	at := filepath.Dir(path)
	for word := range strings.SplitSeq(target, string(filepath.Separator)) {
		// A link on the way counts from where it leads.
		if at, err = filepath.EvalSymlinks(filepath.Join(at, word)); err != nil { //nolint:silent-error-handling // The returned text says that the link leads nowhere.
			return "does not lead to a file: " + outsideGoName(target)
		}
		if !outsideGoContains(root, at) {
			return "leads out of the module to " + outsideGoName(at)
		}
	}
	return ""
}

// outsideGoNamesFile is a file or directory above root that the Go source at
// path names from its own directory and this machine has, "" for none. The host
// lacks it, so a test that reads it fails there, or skips and passes. A name
// that is absent here gives the same result on both machines.
func outsideGoNamesFile(root, path string, src []byte) string {
	if !bytes.Contains(src, []byte("..")) {
		return ""
	}
	// A tree that does not parse still names its files; go tells its errors.
	file, err := parser.ParseFile(token.NewFileSet(), path, src, parser.SkipObjectResolution)
	if file == nil {
		return fmt.Sprintf("files its source does not tell (%v)", err)
	}
	found := ""
	joined := map[ast.Node]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		if _, ok := n.(*ast.ImportSpec); ok {
			return false
		}
		for _, name := range outsideGoNames(n, joined) {
			if found == "" {
				found = outsideGoFile(root, filepath.Join(filepath.Dir(path), outsideGoVerb.ReplaceAllString(name, "*")))
			}
		}
		return found == ""
	})
	return found
}

// outsideGoFile is what name, a path or a pattern of filepath.Glob or a format,
// is on this machine outside root, "" for none.
func outsideGoFile(root, name string) string {
	if outsideGoContains(root, name) {
		return ""
	}
	if strings.ContainsAny(name, "*?[") {
		files, err := filepath.Glob(name)
		if err != nil { //nolint:silent-error-handling // A malformed glob is conservatively treated as naming a file.
			return name
		}
		if len(files) > 0 {
			return files[0]
		}
		return ""
	}
	if _, err := os.Lstat(name); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return name
	}
	return ""
}

// outsideGoNames are the paths node n itself names. joined has the literals a
// Join above n took.
func outsideGoNames(n ast.Node, joined map[ast.Node]bool) (names []string) {
	switch n := n.(type) {
	case *ast.CallExpr:
		sel, ok := n.Fun.(*ast.SelectorExpr)
		if !ok {
			break
		}
		if sel.Sel.Name == "Join" {
			name, fromSource := outsideGoJoined(n.Args, joined)
			if fromSource || strings.Trim(name, "./") != "" {
				names = append(names, name)
			}
			break
		}
		// filepath.Abs(".."), os.Chdir("../.."): the parent itself is read.
		if pkg, ok := sel.X.(*ast.Ident); ok && (pkg.Name == "os" || pkg.Name == "filepath") {
			for _, arg := range n.Args {
				if word, ok := outsideGoString(arg); ok {
					names = append(names, word)
				}
			}
		}
	case *ast.BasicLit:
		// A bare ".." or "../" elsewhere is compared, not read.
		if word, ok := outsideGoString(n); ok && !joined[n] && strings.Trim(word, "./") != "" {
			names = append(names, word)
		}
	}
	return names
}

// outsideGoJoined is the path of the first literal words of a Join and whether
// the Join begins with them. After another argument, the directory of the
// source as runtime.Caller or os.Getwd gives it mostly, they are read from the
// source's directory too; literals after a later argument are not.
func outsideGoJoined(args []ast.Expr, joined map[ast.Node]bool) (string, bool) {
	path, first, last := "", -1, -1
	for i, arg := range args {
		word, ok := outsideGoString(arg)
		if !ok {
			continue
		}
		joined[arg] = true
		if first < 0 {
			first = i
		} else if last != i-1 {
			continue
		}
		path, last = filepath.Join(path, word), i
	}
	return path, first == 0
}

func outsideGoString(e ast.Node) (string, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	return s, err == nil
}
