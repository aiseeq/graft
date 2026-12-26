package main

import (
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/graft/v2/internal/envs"
	"github.com/aiseeq/graft/v2/internal/proc"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/userconfig"
	"mvdan.cc/sh/v3/syntax"
)

// execForm names the command of graft exec for its history. The class is
// the program and its first subcommand word, if the word after the program
// is one (go test, npm run, glint check). The form is the class plus the
// arguments that are not flags (packages, paths, spec files) and the names
// of test-selecting flags and of flags that change the kind of run (go test
// -bench, -fuzz, -c) without their values: go test -run Foo ./api and
// go test -run Bar ./api share the form go test -run ./api, while go test
// ./... is another form. Other flags never enter the form; the value after a
// flag known to take one is dropped too, and after an unknown flag the next
// word counts as an argument. For sh -c and bash -c both come from the first
// segment of the script that does work, or from the command in its arguments
// when the script runs "$@".
func execForm(argv []string) (class, form string) {
	return execFormPick(execCalls(argv), nil)
}

// execFormWithHistory selects a command hidden in a shell wrapper when its
// class has already proved heavy on this machine. Known runners keep priority.
func execFormWithHistory(argv []string) (class, form string) {
	candidates := execCalls(argv)
	rowsByClass := map[string]bool{}
	limit := userconfig.DefaultLimits.Light.Seconds()
	if user, _, err := userconfig.Load(); err == nil {
		limit = user.Limits.Light.Seconds()
	}
	if path, err := stats.Path(); err == nil {
		for _, candidate := range candidates {
			candidateClass, _ := formFromWords(candidate)
			if candidateClass == "" || rowsByClass[candidateClass] {
				continue
			}
			rows, loadErr := stats.LoadHeavyHistory(path, "exec", candidateClass, time.Now())
			if loadErr == nil {
				own, cpu, count := stats.HeavyHistoryP90(rows)
				rowsByClass[candidateClass] = count >= 5 && (own > limit || cpu > limit)
			}
		}
	}
	return execFormPick(candidates, rowsByClass)
}

// execCalls are the commands argv runs that do work, in order, with what
// only starts them (env, nice, flock, sh -c, npx) taken off. Those ssh runs
// are another machine's: the work is ssh itself. A script whose work is its
// arguments has them first. A script the parser refuses is the class sh, not
// a piece of its text.
func execCalls(argv []string) [][]string {
	text := envs.QuoteArgs(argv)
	var passed [][]string
	words := stripCommandPrefixes(argv)
	at, isScript := shellScriptAt(words)
	if isScript {
		var rest []string
		text, rest = expandPositionals(words[at], words[min(at+2, len(words)):])
		if len(rest) > 0 {
			passed = execCalls(rest)
		}
	}
	calls, err := shellcmd.Calls(text)
	var functions []shellcmd.Scope
	if err == nil {
		functions, err = shellcmd.Scopes(text)
	}
	if err != nil && !isScript { //nolint:silent-error-handling // the words name the program without the parser
		return [][]string{stripExecLaunchers(words)}
	}
	functions = slices.DeleteFunc(functions, func(s shellcmd.Scope) bool { return s.Kind != shellcmd.ScopeFunctionBody })
	work := workOf(calls, functions)
	if len(passed) > 0 && slices.ContainsFunc(work, func(w []string) bool { return slices.Equal(w, passed[0]) }) {
		return append(passed, work...)
	}
	switch {
	case len(work) > 0:
		return work
	case isScript:
		return [][]string{{"sh"}}
	case len(words) == 0 || execNoop[filepath.Base(words[0])] || argv[0] == "command":
		return nil
	}
	return [][]string{words}
}

// workOf are the words of the calls that do work of their own, those of
// functions and traps last: they may never run, or only clean up.
func workOf(calls []shellcmd.Call, functions []shellcmd.Scope) [][]string {
	var work, later [][]string
	for i := 0; i < len(calls); i++ {
		call := &calls[i]
		words := []string{call.Name}
		for i, arg := range call.Args {
			if !call.ArgStatic(i) {
				arg = strings.ReplaceAll(arg, `"`, "") // kept as in the source
			}
			words = append(words, arg)
		}
		found := [][]string{stripExecLaunchers(words)}
		at, isShell := shellScriptAt(words)
		switch {
		case isShell && at+2 < len(words): // a script with arguments
			found = execCalls(words)
		case call.Name == "ssh":
		case execNoop[call.Name] || call.Name == "mktemp" || startsNext(calls[i:]) || slices.ContainsFunc(functions, func(f shellcmd.Scope) bool { return f.Name == call.Name }):
			continue
		}
		if slices.Contains(call.Via, "trap") || slices.ContainsFunc(functions, func(f shellcmd.Scope) bool { return f.Start <= call.Offset && call.Offset < f.End }) {
			later = append(later, found...)
		} else {
			work = append(work, found...)
		}
		// What it starts is already seen to.
		for i+1 < len(calls) && len(calls[i+1].Via) > len(call.Via) {
			i++
		}
	}
	return append(work, later...)
}

// startsNext tells whether the first call only starts the next one.
func startsNext(calls []shellcmd.Call) bool {
	if len(calls) < 2 || calls[1].Name == "" {
		return false
	}
	depth := len(calls[0].Via)
	return len(calls[1].Via) > depth && calls[1].Via[depth] == calls[0].Name
}

// execNoop are the commands that prepare the shell or do no work of their
// own; "" is a name the script computes.
var execNoop = flagSet("", "cd", "set", "unset", "export", "shift", "wait", "exec", "env", "command", "trap",
	"echo", "printf", "date", "true", "false", ":", "exit", "test", "[", "which", "type", "read")

// expandPositionals puts the arguments of a script in the place of $1 and
// "$@", as many shifts before them taken off, and returns those "$@" stood
// for last. A function has arguments of its own.
func expandPositionals(script string, args []string) (text string, all []string) {
	file, err := syntax.NewParser().Parse(strings.NewReader(script), "")
	if err != nil { //nolint:silent-error-handling // the caller's parser reads the script again
		return script, nil
	}
	var out strings.Builder
	last := uint(0)
	put := func(at syntax.Node, words []string) {
		out.WriteString(script[last:at.Pos().Offset()] + envs.QuoteArgs(words))
		last = at.End().Offset()
	}
	replace := func(at syntax.Node, param *syntax.ParamExp) {
		n, err := strconv.Atoi(param.Param.Value)
		switch {
		case param.Param.Value == "@":
			all = args
			put(at, args)
		case err == nil && 0 < n && n <= len(args):
			put(at, args[n-1:n])
		}
	}
	syntax.Walk(file, func(node syntax.Node) bool {
		switch node := node.(type) {
		case *syntax.FuncDecl:
			return false
		case *syntax.CallExpr:
			if len(node.Args) > 0 && node.Args[0].Lit() == "shift" {
				n := 1
				if len(node.Args) > 1 {
					if count, err := strconv.Atoi(node.Args[1].Lit()); err == nil {
						n = count
					}
				}
				args = args[min(max(n, 0), len(args)):]
			}
		case *syntax.DblQuoted:
			if len(node.Parts) == 1 {
				if param, ok := node.Parts[0].(*syntax.ParamExp); ok && plainParam(param) {
					replace(node, param)
					return false
				}
			}
		case *syntax.ParamExp:
			if plainParam(node) {
				replace(node, node)
			}
		}
		return true
	})
	return out.String() + script[last:], all
}

// plainParam tells $x and ${x} from an expansion that changes the value.
func plainParam(p *syntax.ParamExp) bool {
	return p.Param != nil && !p.Excl && !p.Length && !p.Width && p.Index == nil && p.Slice == nil && p.Repl == nil && p.Exp == nil && p.Names == 0
}

func execFormPick(candidates [][]string, heavyHistory map[string]bool) (class, form string) {
	if len(candidates) == 0 {
		return "", ""
	}
	chosen := candidates[0]
	for _, words := range candidates {
		candidateClass, candidateForm := formFromWords(words)
		if knownRunner(words) || heavyHistory[candidateClass] {
			return candidateClass, candidateForm
		}
	}
	return formFromWords(chosen)
}

func formFromWords(words []string) (class, form string) {
	if len(words) == 0 {
		return "", ""
	}
	program := filepath.Base(words[0])
	words = dropGoChdir(program, words)
	classWords := []string{program}
	if len(words) > 1 && !noSubcommandClass(program) && subcommandWord.MatchString(words[1]) {
		classWords = append(classWords, words[1])
	}
	class = strings.Join(classWords, " ")
	parts := append([]string(nil), classWords...)
	takesValue := execValueFlags[program]
	for i := len(classWords); i < len(words); i++ {
		w := words[i]
		if !strings.HasPrefix(w, "-") || w == "-" {
			parts = append(parts, w)
			continue
		}
		name, _, hasValue := strings.Cut(w, "=")
		selects := testSelectFlags[name]
		if selects || execNamedFlags[program][name] {
			parts = append(parts, name)
		}
		if !hasValue && (selects || takesValue[name]) && i+1 < len(words) {
			i++
		}
	}
	return class, strings.Join(parts, " ")
}

// testSelectFlags choose the tests of a runner; their names enter the form,
// their values do not.
var testSelectFlags = map[string]bool{"-run": true, "--grep": true, "-t": true, "--testNamePattern": true, "-k": true, "-g": true}

// execNamedFlags are, per program, the flags that change what kind of run
// it is (a benchmark, fuzzing, a test binary built and not run, a listing,
// tests skipped like -run selects them); their names enter the form, their
// values do not. Whether one takes a value is up to execValueFlags: -c
// takes none.
var execNamedFlags = map[string]map[string]bool{
	"go": flagSet("-bench", "-fuzz", "-c", "-list", "-skip"),
}

// execValueFlags are, per program, the flags that take the next word as
// their value. The go set is every flag of go help testflag and go help
// build that takes a value, so -f v and -f=v give one form.
var execValueFlags = map[string]map[string]bool{
	"go": flagSet(
		// go help testflag
		"-bench", "-benchtime", "-count", "-covermode", "-coverpkg", "-cpu", "-fuzz", "-fuzztime", "-fuzzminimizetime",
		"-list", "-outputdir", "-parallel", "-run", "-shuffle", "-skip", "-timeout", "-vet",
		"-blockprofile", "-blockprofilerate", "-coverprofile", "-cpuprofile", "-memprofile", "-memprofilerate",
		"-mutexprofile", "-mutexprofilefraction", "-trace",
		// go help test
		"-exec", "-o",
		// go help build
		"-C", "-p", "-asmflags", "-buildmode", "-compiler", "-gccgoflags", "-gcflags", "-installsuffix", "-ldflags",
		"-mod", "-modfile", "-overlay", "-pgo", "-pkgdir", "-tags", "-toolexec"),
	"jest":       flagSet("-t", "--testNamePattern", "-c", "--config"),
	"pytest":     flagSet("-k", "-m", "-n", "-c", "-p"),
	"playwright": flagSet("-g", "--grep", "--project", "-j", "--workers", "--config"),
	"npm":        flagSet("--prefix"),
	"pnpm":       flagSet("--prefix"),
	"yarn":       flagSet("--prefix"),
}

// dropGoChdir takes off go's -C dir, which go allows only right after go:
// go -C backend test ./... is the class go test.
func dropGoChdir(program string, words []string) []string {
	if program != "go" {
		return words
	}
	at, _ := proc.GoSubcommand(words)
	if at < 0 {
		return words[:1]
	}
	return append([]string{words[0]}, words[at:]...)
}

func flagSet(names ...string) map[string]bool {
	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	return set
}

// subcommandWord is a word that can be a subcommand: a plain name such as
// test, run or test:unit, not a flag, a path, a redirection or a value.
var subcommandWord = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._:-]*$`)

func knownRunner(words []string) bool {
	if len(words) == 0 {
		return false
	}
	program := filepath.Base(words[0])
	words = dropGoChdir(program, words)
	return program == "jest" || program == "go" && len(words) > 1 && strings.Contains(" test build vet ", " "+words[1]+" ") || program == "playwright" && len(words) > 1 && words[1] == "test"
}

func noSubcommandClass(program string) bool {
	return program == "jest"
}

// shellScript returns the script of sh -c or bash -c, with the shell's own
// options before it (-e, -l, -o pipefail, --login) taken off.
func shellScript(words []string) (string, bool) {
	i, ok := shellScriptAt(words)
	if !ok {
		return "", false
	}
	return words[i], true
}

// shellScriptAt is where shellScript's script is in words; the shell's $0
// and the script's arguments follow it.
func shellScriptAt(words []string) (int, bool) {
	if len(words) == 0 {
		return 0, false
	}
	if shell := filepath.Base(words[0]); shell != "sh" && shell != "bash" {
		return 0, false
	}
	hasC := false
	i := 1
	for ; i < len(words); i++ {
		w := words[i]
		if w == "--" || w == "-" || !strings.HasPrefix(w, "-") && !strings.HasPrefix(w, "+") {
			break
		}
		if strings.HasPrefix(w, "--") {
			if (w == "--rcfile" || w == "--init-file") && i+1 < len(words) {
				i++
			}
			continue
		}
		letters := w[1:]
		if strings.ContainsRune(letters, 'c') {
			hasC = true
		}
		if strings.ContainsAny(letters, "oO") && i+1 < len(words) {
			i++
		}
	}
	if !hasC || i >= len(words) || words[i] == "--" {
		return 0, false
	}
	return i, true
}

// stripCommandPrefixes takes off what only starts the command: variable
// assignments, env with its options and assignments, exec, timeout with its
// duration, nice and ionice with their options, time, command, stdbuf, nohup
// and setsid.
func stripCommandPrefixes(words []string) []string {
	for len(words) > 0 {
		if shellAssignment(words[0]) {
			words = words[1:]
			continue
		}
		switch filepath.Base(words[0]) {
		case "env":
			words = skipOptions(words[1:], map[string]bool{"-u": true, "--unset": true, "-C": true, "--chdir": true, "-S": true, "--split-string": true})
		case "exec":
			words = skipOptions(words[1:], map[string]bool{"-a": true})
		case "timeout":
			words = skipOptions(words[1:], map[string]bool{"-s": true, "--signal": true, "-k": true, "--kill-after": true})
			if len(words) > 0 {
				words = words[1:]
			}
		case "nice":
			words = skipOptions(words[1:], map[string]bool{"-n": true, "--adjustment": true})
		case "ionice":
			words = skipOptions(words[1:], map[string]bool{"-c": true, "--class": true, "-n": true, "--classdata": true})
		case "time":
			words = skipOptions(words[1:], map[string]bool{"-f": true, "--format": true, "-o": true, "--output": true})
		case "command":
			words = skipOptions(words[1:], nil)
		case "stdbuf":
			words = skipOptions(words[1:], map[string]bool{"-i": true, "-o": true, "-e": true, "--input": true, "--output": true, "--error": true})
		case "nohup", "setsid":
			words = skipOptions(words[1:], nil)
		default:
			return words
		}
	}
	return words
}

// skipOptions takes off leading options, the values of those that take one,
// and a closing --.
func skipOptions(words []string, takesValue map[string]bool) []string {
	for len(words) > 0 && strings.HasPrefix(words[0], "-") {
		option := words[0]
		words = words[1:]
		if option == "--" {
			break
		}
		name, _, hasValue := strings.Cut(option, "=")
		if takesValue[name] && !hasValue && len(words) > 0 {
			words = words[1:]
		}
	}
	return words
}

var shellAssignmentRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

func shellAssignment(word string) bool { return shellAssignmentRE.MatchString(word) }

// stripExecLaunchers takes off launchers such as npx, whose package is the
// program that runs.
func stripExecLaunchers(words []string) []string {
	for len(words) > 0 {
		switch {
		case filepath.Base(words[0]) == "npx":
			words = skipOptions(words[1:], map[string]bool{"-p": true, "--package": true, "--cache": true, "--call": true, "-c": true})
		case filepath.Base(words[0]) == "pnpm" && len(words) > 1 && words[1] == "dlx":
			words = skipOptions(words[2:], map[string]bool{"--package": true})
		default:
			return words
		}
	}
	return words
}

// commandTop names a graft invocation in its command row: the command and
// its subcommand, without arguments, flags or a commit message.
func commandTop(args []string) string {
	if len(args) == 0 {
		return ""
	}
	top := args[0]
	if len(args) > 1 && topSubcommandWord.MatchString(args[1]) {
		top += " " + args[1]
	}
	return top
}

// topSubcommandWord is a subcommand of graft: a lowercase word such as check,
// clean or ack.
var topSubcommandWord = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
