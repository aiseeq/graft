package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/app"
)

// runVariables asks the graft under test for its list.
func runVariables(t *testing.T, f *fixture) app.RunVariables {
	t.Helper()
	stdout, stderr, code := graftSeparate(f, "help", "--json")
	var doc struct {
		RunVariables app.RunVariables `json:"run_variables"`
	}
	if err := json.Unmarshal([]byte(stdout), &doc); code != 0 || err != nil {
		t.Fatalf("help --json: exit %d, %v\n%s", code, err, stderr)
	}
	return doc.RunVariables
}

// shellVariables are set by the sh a dump runs in, whoever started it.
var shellVariables = []string{"PWD", "OLDPWD", "SHLVL", "_"}

// dumpEnv is a shell command that writes the environment it got to file.
func dumpEnv(file string) string { return "env -0 > '" + file + "'" }

// setAround names the variables in the dump at file that the caller of graft
// did not have or had with another value.
func setAround(t *testing.T, f *fixture, file string) []string {
	t.Helper()
	caller := map[string]string{}
	for _, kv := range slices.Concat(testEnv, f.env) {
		name, value, _ := strings.Cut(kv, "=")
		caller[name] = value
	}
	var names []string
	for kv := range strings.SplitSeq(strings.TrimSuffix(readFile(t, file), "\x00"), "\x00") {
		name, value, _ := strings.Cut(kv, "=")
		if had, ok := caller[name]; (!ok || had != value) && !slices.Contains(shellVariables, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// TestRunVariablesAreListed: whatever graft adds to the environment of a step
// or changes in it is in one of the two lists of help --json. The steps say what
// they got; the places in the source that no step here reaches are found there.
func TestRunVariablesAreListed(t *testing.T) {
	t.Parallel()
	seen := map[string]string{} // the variable by where it was found
	step := func(t *testing.T, f *fixture, where, file string, want ...string) {
		t.Helper()
		if !fileExists(file) {
			t.Errorf("%s: its step did not run", where)
			return
		}
		names := setAround(t, f, file)
		t.Logf("%s: %s", where, strings.Join(names, " "))
		for _, name := range names {
			seen[name] = where
		}
		for _, name := range want {
			if !slices.Contains(names, name) {
				t.Errorf("%s: %s is not in its step's environment, so nothing would tell it is not listed", where, name)
			}
		}
	}

	dir := t.TempDir()
	at := func(name string) string { return filepath.Join(dir, name) }
	dump := func(name string) string { return "[[sh, -c, " + yamlQuote(dumpEnv(at(name))) + "]]" }
	f, state := remoteRepo(t, 8, `  light:
    run: `+dump("light")+`
  reports:
    tests: jest
    run: [[sh, -c, `+yamlQuote(dumpEnv(at("reports"))+`; printf '{"success":true,"testResults":[]}' > "$GRAFT_TEST_REPORT"`)+`]]
  heavy:
    heavy: true
    remote: false
    run: `+dump("heavy")+`
  host:
    heavy: true
    run: `+dump("host")+`
gate:
  - [sh, -c, `+yamlQuote(dumpEnv(at("gate")))+`]
`)
	calm(t, state)
	// What a heavy step gets then differs whatever these tests run under.
	f.env = append(f.env, "GOFLAGS=-p=3")
	f.mustGraft("light")
	step(t, f, "light task", at("light"), "GRAFT_LIGHT_PARENT", "GRAFT_REFUSAL_MARKER", "GRAFT_RUN_ID", "GOLANGCI_LINT_CACHE")
	if out, code := f.graft("", "reports"); !fileExists(at("reports")) {
		t.Errorf("reports: exit %d\n%s", code, out)
	}
	step(t, f, "task with a report", at("reports"), "GRAFT_TEST_REPORT")
	f.mustGraft("heavy")
	step(t, f, "heavy task", at("heavy"), "GRAFT_ADMITTED", "GRAFT_THREADS", "GOMAXPROCS", "GOFLAGS")
	f.mustGraft("host")
	step(t, f, "task on the host", at("host"), "GRAFT_HEAVY", "GRAFT_HEAVY_BY", "GRAFT_HEAVY_ORIGIN")
	f.mustGraft("exec", "--", "sh", "-c", dumpEnv(at("exec")))
	step(t, f, "exec", at("exec"), "GRAFT_LIGHT_PARENT", "GRAFT_REFUSAL_MARKER")
	f.mustGraft("exec", "--heavy", "--local", "--memory-max", "20%", "--", "sh", "-c", dumpEnv(at("exec-heavy")))
	step(t, f, "exec --heavy --local", at("exec-heavy"), "GRAFT_HEAVY", "GRAFT_HEAVY_BY", "GRAFT_HEAVY_ORIGIN", "GRAFT_ADMITTED")
	f.mustGraft("exec", "--heavy", "--env", "HOME", "--", "sh", "-c", dumpEnv(at("exec-host")))
	step(t, f, "exec on the host", at("exec-host"), "GRAFT_HEAVY")
	f.mustGraft("exec", "--heavy", "--", "graft", "exec", "--", "sh", "-c", dumpEnv(at("exec-graft")))
	step(t, f, "exec of a graft", at("exec-graft"))
	f.mustGraft("gate")
	step(t, f, "gate", at("gate"))
	stubs := t.TempDir()
	stub := "#!/bin/sh\nif [ \"$1\" = env ]; then echo '{\"GOROOT\":\"/fake/goroot\",\"GOFLAGS\":\"\"}'; else " + dumpEnv(at("go")) + "; fi\n"
	if err := os.WriteFile(filepath.Join(stubs, "go"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	f.env = append(f.env, "GOROOT=", "PATH="+stubs+string(os.PathListSeparator)+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.mustGraft("exec", "--", "go", "run", "./x")
	step(t, f, "exec of go run", at("go"), "GOROOT")

	d := newDeployFixture(t, func(string, func(string) string) string {
		return `schema: 1
version: {mode: file}
envs:
  local: {}
deploy:
  remote: origin
  targets:
    test:
      env: local
      run: ` + strings.TrimSuffix(strings.TrimPrefix(dump("deploy"), "["), "]") + `
`
	})
	d.mustGraft("deploy", "test")
	step(t, d.fixture, "deploy script", at("deploy"), "GRAFT_DEPLOY_TARGET", "GRAFT_DEPLOY_ACTIVE", "GRAFT_LOAD_PRIORITY", "GRAFT_LOAD_BUDGET")

	m := newRepo(t, map[string]string{
		".graft.yaml": "schema: 1\nversion: {mode: none}\ngate:\n  - [sh, -c, " + yamlQuote(dumpEnv(at("merge"))) + "]\n",
	}, "origin")
	m.git("checkout", "-q", "-b", "main")
	m.mustPlainCommit("feat: base")
	m.git("push", "-q", "-u", "origin", "main")
	m.git("remote", "set-head", "origin", "main")
	m.git("checkout", "-q", "-b", "w/side")
	m.write("side.txt", "x\n")
	m.mustPlainCommit("feat: side")
	m.git("push", "-q", "-u", "origin", "w/side")
	m.git("checkout", "-q", "main")
	if err := os.Remove(at("merge")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	m.mustGraft("merge", "w/side")
	step(t, m, "gate of a merge", at("merge"), "GRAFT_WORK_BRANCH", "GRAFT_COMMIT_MESSAGE_FILE", "GRAFT_GATE_BASE", "GRAFT_VERSION")

	places := setInSource(t)
	for _, name := range []string{"GRAFT_LIGHT_PARENT", "GRAFT_REFUSAL_MARKER", "GRAFT_RUN_ID", "GRAFT_LOAD_PRIORITY", "GRAFT_COMMIT", "GRAFT_HOST_TMPDIR", "GRAFT_VERSION"} {
		if places[name] == "" {
			t.Errorf("no place that sets %s was found in the source, so a new one like it would not be either", name)
		}
	}
	maps.Copy(places, seen)
	// Those the machine's own environment names are not seen as graft's.
	places["GOCACHE"], places["GOMODCACHE"] = "a local step", "a local step"

	list := runVariables(t, f)
	var shared []string
	for _, v := range list.Shared {
		shared = append(shared, v.Name)
		if v.Note == "" {
			t.Errorf("%s is shared without a note", v.Name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(places)) {
		if !slices.Contains(list.Unset, name) && !slices.Contains(shared, name) {
			t.Errorf("%s, set at %s, is in neither list of run_variables", name, places[name])
		}
	}
	for _, name := range slices.Concat(list.Unset, shared) {
		if places[name] == "" {
			t.Errorf("run_variables lists %s, which nothing sets", name)
		}
	}
	for _, name := range []string{"GOMAXPROCS", "GOFLAGS", "GOLANGCI_LINT_CACHE"} {
		if !slices.Contains(shared, name) || slices.Contains(list.Unset, name) {
			t.Errorf("%s may be set without graft and is not marked so", name)
		}
	}
	for _, name := range list.Unset {
		if !strings.HasPrefix(name, "GRAFT_") {
			t.Errorf("%s is to be unset and is not graft's own", name)
		}
	}
}

// graftAssignment is a GRAFT_ variable given a value in a text: K=V of an
// environment or a line of a shell script.
var graftAssignment = regexp.MustCompile(`^(?:.*\bexport )?(GRAFT_[A-Z_]+)=`)

// setInSource finds the GRAFT_ variables graft's source gives a value, by the
// place: K=V put together or whole, a call of a function whose name begins with
// Set, an element of a map. Left out are the tests' own packages and what
// internal/proc tells its reaper, which drops it before the step starts.
func setInSource(t *testing.T) map[string]string {
	t.Helper()
	fset := token.NewFileSet()
	files := map[string][]*ast.File{} // by the package's directory name
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "testdata", "testutil", "gittest", "proctest", "proc", "scripts", "bin", "node_modules":
				return filepath.SkipDir
			}
			if path != "." && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return fmt.Errorf("parsing %s: %w", path, err)
		}
		files[filepath.Base(filepath.Dir(path))] = append(files[filepath.Base(filepath.Dir(path))], file)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	constants := map[string]string{} // package.Name to the variable
	for pkg, parsed := range files {
		for _, file := range parsed {
			ast.Inspect(file, func(n ast.Node) bool {
				spec, ok := n.(*ast.ValueSpec)
				if !ok {
					return true
				}
				for i, value := range spec.Values {
					if text, ok := stringLiteral(value); ok && i < len(spec.Names) && strings.HasPrefix(text, "GRAFT_") {
						constants[pkg+"."+spec.Names[i].Name] = text
					}
				}
				return true
			})
		}
	}

	places := map[string]string{}
	for pkg, parsed := range files {
		for _, file := range parsed {
			found := func(n ast.Node, name string) {
				places[name] = fset.Position(n.Pos()).String()
			}
			// text is an expression's string with what is not constant left out.
			var text func(ast.Expr) string
			text = func(e ast.Expr) string {
				switch e := e.(type) {
				case *ast.BasicLit:
					s, _ := stringLiteral(e)
					return s
				case *ast.Ident:
					return constants[pkg+"."+e.Name]
				case *ast.SelectorExpr:
					if x, ok := e.X.(*ast.Ident); ok {
						return constants[x.Name+"."+e.Sel.Name]
					}
				case *ast.BinaryExpr:
					if e.Op == token.ADD {
						return text(e.X) + text(e.Y)
					}
				}
				return ""
			}
			variable := func(n ast.Node, e ast.Expr) {
				if name := text(e); strings.HasPrefix(name, "GRAFT_") && !strings.ContainsAny(name, "= ") {
					found(n, name)
				}
			}
			ast.Inspect(file, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					called := ""
					switch fun := n.Fun.(type) {
					case *ast.Ident:
						called = fun.Name
					case *ast.SelectorExpr:
						called = fun.Sel.Name
					}
					if strings.HasPrefix(called, "Set") {
						for _, arg := range n.Args {
							variable(n, arg)
						}
					}
					// HasPrefix(kv, X+"=") only looks for it.
					return called != "HasPrefix" && called != "CutPrefix" && called != "Contains"
				case *ast.AssignStmt:
					for _, left := range n.Lhs {
						if index, ok := left.(*ast.IndexExpr); ok {
							variable(n, index.Index)
						}
					}
				case *ast.KeyValueExpr:
					variable(n, n.Key)
				case *ast.BinaryExpr, *ast.BasicLit:
					if match := graftAssignment.FindStringSubmatch(text(n.(ast.Expr))); match != nil {
						found(n, match[1])
					}
				}
				return true
			})
		}
	}
	return places
}

func stringLiteral(e ast.Expr) (string, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	text, err := strconv.Unquote(lit.Value)
	return text, err == nil
}

// TestRunVariablesClearedRunIsOutermost: a step of a light task that unsets
// the list starts a graft as if from outside: it is not refused as a heavy one
// nested in a light one, takes an admission of its own, has no parent, and its
// step gets what the step of a run started outside gets.
func TestRunVariablesClearedRunIsOutermost(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	script, dump := filepath.Join(dir, "step.sh"), filepath.Join(dir, "dump")
	f := newRepo(t, map[string]string{".graft.yaml": `schema: 1
version: {mode: none}
tasks:
  outer:
    run: [[sh, ` + yamlQuote(script) + `]]
  inner:
    heavy: true
    run: [[sh, -c, ` + yamlQuote(dumpEnv(dump)) + `]]
`})
	cfgDir, cache := t.TempDir(), t.TempDir()
	writeUserConfig(t, cfgDir, "")
	f.env = append(f.env, "XDG_CONFIG_HOME="+cfgDir, "XDG_CACHE_HOME="+cache, fakeMachine(t, filepath.Join(dir, "proc"), 0))
	records := func() (inner []statsLine) {
		for _, l := range readStats(t, filepath.Join(cache, "graft", "stats.jsonl")) {
			if l.Kind == "task" && l.Task == "inner" {
				inner = append(inner, l)
			}
		}
		return inner
	}
	admissions := func() int {
		stdout, stderr, code := graftSeparate(f, "stats", "--journal", "admissions")
		if code != 0 {
			t.Fatalf("exit %d\n%s", code, stderr)
		}
		return strings.Count(stdout, `"verdict":"admitted"`)
	}

	f.mustGraft("inner")
	outside, admitted := setAround(t, f, dump), admissions()
	if admitted == 0 || len(records()) != 1 {
		t.Fatalf("the run started outside: %d admissions, records %+v", admitted, records())
	}

	writeFile(t, script, "graft inner\n")
	if out, code := f.graft("", "outer"); code != 75 || !strings.Contains(out, "nested task inner is heavy under light task outer") {
		t.Fatalf("a nested run is not refused, so this test tells nothing: exit %d\n%s", code, out)
	}
	if err := os.Remove(dump); err != nil {
		t.Fatal(err)
	}
	before, admitted := len(records()), admissions()
	writeFile(t, script, "unset "+strings.Join(runVariables(t, f).Unset, " ")+"\ngraft inner\n")
	if out, code := f.graft("", "outer"); code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	runs := records()
	if len(runs) != before+1 || runs[len(runs)-1].Parent != "" {
		t.Errorf("the records of inner: %+v", runs)
	}
	if got := admissions(); got != admitted+1 {
		t.Errorf("%d admissions after %d, want one more", got, admitted)
	}
	if got := setAround(t, f, dump); !slices.Equal(got, outside) {
		t.Errorf("its step got\n%q\noutside it gets\n%q", got, outside)
	}
}
