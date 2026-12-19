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
	"strconv"
	"strings"
)

// outsideGoLinkInside is nil when the symlink at path is relative and leads to
// a file of the tree under root: the host gets the link and what it names.
func outsideGoLinkInside(root, path string) error {
	target, err := os.Readlink(path)
	if err != nil {
		return err
	}
	if filepath.IsAbs(target) {
		return fmt.Errorf("outside Go tree links to the absolute path %s", target)
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	if !outsideGoContains(root, real) {
		return fmt.Errorf("outside Go tree links out of it to %s", real)
	}
	return nil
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
	look := func(name string) {
		name = filepath.Join(filepath.Dir(path), name)
		if found != "" || outsideGoContains(root, name) {
			return
		}
		if _, err := os.Lstat(name); err == nil || !errors.Is(err, fs.ErrNotExist) {
			found = name
		}
	}
	joined := map[ast.Node]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ImportSpec:
			return false
		case *ast.CallExpr:
			sel, ok := n.Fun.(*ast.SelectorExpr)
			if !ok {
				break
			}
			if sel.Sel.Name == "Join" {
				look(outsideGoJoined(n.Args, joined))
				break
			}
			// filepath.Abs(".."), os.Chdir("../.."): the parent itself is read.
			if pkg, ok := sel.X.(*ast.Ident); ok && (pkg.Name == "os" || pkg.Name == "filepath") {
				for _, arg := range n.Args {
					if word, ok := outsideGoString(arg); ok {
						look(word)
					}
				}
			}
		case *ast.BasicLit:
			// A bare ".." or "../" elsewhere is compared, not read.
			if word, ok := outsideGoString(n); ok && !joined[n] && strings.Trim(word, "./") != "" {
				look(word)
			}
		}
		return found == ""
	})
	return found
}

// outsideGoJoined is the path of the literal words a Join begins with. Literals
// after another argument count from what it names, not from the source.
func outsideGoJoined(args []ast.Expr, joined map[ast.Node]bool) string {
	path, literal := "", true
	for _, arg := range args {
		word, ok := outsideGoString(arg)
		if !ok {
			literal = false
			continue
		}
		joined[arg] = true
		if literal {
			path = filepath.Join(path, word)
		}
	}
	return path
}

func outsideGoString(e ast.Node) (string, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	return s, err == nil
}
