// Command service-tests prints the go test arguments for the local part
// of the suite. Run from the module root with the suite's build flags so
// go list sees the same test files as go test.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// These tests skip in the remote_heavy sandbox even without a database
// dependency. Keep the reasons here and discover their packages below.
var sandboxSkips = []string{
	// No SELinux.
	"TestCacheCommandRefusedInASandbox",
	"TestDockerRefusedUnderNoNewPrivs",
	"TestRefusedCommandInASandbox",
	// No user systemd manager.
	"TestReadUnit",
	// Both temporary and cache directories are on tmpfs.
	"TestStepDiskIO",
}

type testPackage struct {
	Dir, ImportPath           string
	TestGoFiles, XTestGoFiles []string
}

func fatal(reason any) {
	fmt.Fprintln(os.Stderr, "service-tests:", reason)
	os.Exit(1)
}

func main() {
	args := append([]string{"list", "-json=Dir,ImportPath,TestGoFiles,XTestGoFiles"}, os.Args[1:]...)
	cmd := exec.Command("go", append(args, "./...")...)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	var names, packages []string
	for {
		var pkg testPackage
		if err := dec.Decode(&pkg); err == io.EOF {
			break
		} else if err != nil {
			fatal(err)
		}
		tests := serviceTests(pkg.Dir, pkg.TestGoFiles)
		tests = append(tests, serviceTests(pkg.Dir, pkg.XTestGoFiles)...)
		if len(tests) > 0 {
			packages = append(packages, pkg.ImportPath)
			names = append(names, tests...)
		}
	}
	for _, test := range sandboxSkips {
		if !slices.Contains(names, test) {
			fatal("unknown sandbox exception " + test)
		}
	}
	if len(names) == len(sandboxSkips) {
		fatal("found no PostgreSQL or Docker tests")
	}
	slices.Sort(names)
	fmt.Printf("-run=^(%s)$ %s\n", strings.Join(names, "|"), strings.Join(packages, " "))
}

// Follow calls backwards within the test package, including helpers that
// wrap other helpers (e.g. richSource calls source). TestMain's cleanup
// reads the DSN too, but does not select the rest of its package.
func serviceTests(dir string, files []string) []string {
	callers := make(map[string][]string)
	var queue []string
	for _, name := range files {
		file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Body == nil {
				continue
			}
			if slices.Contains(sandboxSkips, fn.Name.Name) {
				queue = append(queue, fn.Name.Name)
			}
			for node := range ast.Preorder(fn.Body) {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					continue
				}
				if id, ok := call.Fun.(*ast.Ident); ok {
					callers[id.Name] = append(callers[id.Name], fn.Name.Name)
				}
				if readsServiceEnv(call) {
					queue = append(queue, fn.Name.Name)
				}
			}
		}
	}
	seen := make(map[string]bool)
	var tests []string
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		if seen[name] {
			continue
		}
		seen[name] = true
		if strings.HasPrefix(name, "Test") && name != "TestMain" {
			tests = append(tests, name)
		}
		queue = append(queue, callers[name]...)
	}
	return tests
}

func readsServiceEnv(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || len(call.Args) != 1 || (sel.Sel.Name != "Getenv" && sel.Sel.Name != "LookupEnv") {
		return false
	}
	arg, ok := call.Args[0].(*ast.BasicLit)
	return ok && (arg.Value == `"GRAFT_TEST_PG_DSN"` || arg.Value == `"GRAFT_TEST_DOCKER"`)
}
