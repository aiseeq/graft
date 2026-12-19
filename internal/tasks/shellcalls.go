package tasks

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/aiseeq/akit/shellcmd"
	"github.com/aiseeq/graft/v2/internal/envs"
)

// One reader finds the scripts a step starts, whatever starts them: the words
// of the step, its shell text, the text of sh -c or a line of a script all
// become shell text, which shellcmd parses and takes the wrappers off (env,
// timeout, nice, xargs, ...). What it cannot read keeps the step here: the
// host would lose what the script writes.

// scriptScan is the reading of one step: name is the step in the reasons, seen
// are the files read, with their arguments.
type scriptScan struct {
	r    *Runner
	name string
	seen map[string]bool
}

// workDirs are the directories a command may run in: the step's and the ones
// cd leads to. unknown: a cd leads where only the run knows.
type workDirs struct {
	dirs    []string
	unknown bool
}

// shellText is shell text to read: dirs and params are the directories it may
// run in and its arguments, file is the script that holds it, "" for the
// step's own words. guess: it may be no command at all (words of another
// language, the arguments of an unknown program), so what graft cannot read
// there is no reason to stay.
type shellText struct {
	text   string
	dirs   workDirs
	params []string
	file   string
	depth  int
	guess  bool
}

// shellCd is a cd in the text, in force until the offset end.
type shellCd struct {
	dir     string
	unknown bool
	end     int
}

// scriptKind is what reads a script file.
type scriptKind int

const (
	kindShell scriptKind = iota // a shell, named in the command
	kindPath                    // what its first line names
	kindOther                   // another language
	kindMake
)

// boundScript is why a script that argv starts, or one that it starts, needs
// this machine, "" when none does.
func (r *Runner) boundScript(name string, argv []string, dir string) string {
	return r.boundShell(name, envs.QuoteArgs(argv), dir)
}

// boundShell is the same for shell text.
func (r *Runner) boundShell(name, text, dir string) string {
	s := &scriptScan{r: r, name: name, seen: map[string]bool{}}
	return s.readText(shellText{text: s.knownPaths(text, ""), dirs: workDirs{dirs: []string{dir}}})
}

func (s *scriptScan) unread(t shellText, what, why string) string {
	if t.guess {
		return ""
	}
	reason := s.name + " starts a script left unread (" + strings.Join(strings.Fields(what), " ") + ": " + why + "), so what it writes on the host could be lost"
	if t.file != "" {
		reason += " (in " + s.r.boundFileLabel(t.file) + ")"
	}
	return reason
}

// readText reads every command of t.
func (s *scriptScan) readText(t shellText) string {
	if t.depth > scriptDepthLimit {
		return s.unread(t, shortText(t.text), "it is more than "+strconv.Itoa(scriptDepthLimit)+" scripts deep")
	}
	calls, err := shellcmd.Calls(t.text)
	var nested *shellcmd.NestedError
	if err != nil && !errors.As(err, &nested) {
		return s.unread(t, shortText(t.text), err.Error())
	}
	scopes, err := shellcmd.Scopes(t.text)
	if err != nil {
		return s.unread(t, shortText(t.text), err.Error())
	}
	assigns, err := shellcmd.Assigns(t.text)
	if err != nil {
		return s.unread(t, shortText(t.text), err.Error())
	}
	c := &callReader{scriptScan: s, shellText: t, scopes: scopes, assigns: assigns, nested: nested != nil}
	for i := 0; i < len(calls); i++ {
		if why := c.call(calls[i]); why != "" {
			return why
		}
		if c.inShell {
			// The commands a shell runs are read as a text of their own.
			c.inShell = false
			for via := len(calls[i].Via); i+1 < len(calls) && len(calls[i+1].Via) > via; {
				i++
			}
		}
	}
	return c.builds(calls)
}

// callReader reads the commands of one text in their order.
type callReader struct {
	*scriptScan
	shellText
	scopes  []shellcmd.Scope
	assigns []shellcmd.Assign
	nested  bool // a script within the text does not parse
	cds     []shellCd
	inShell bool // the last command is a shell
}

func (c *callReader) call(call shellcmd.Call) string {
	args := make([]string, len(call.Args))
	for i, arg := range call.Args {
		args[i] = c.value(arg, call.Offset)
	}
	program := c.program(call)
	base := filepath.Base(program)
	switch {
	case slices.Contains(shells, base):
		return c.shell(call, base, args)
	case base == "." || base == "source":
		return c.source(args, call.Offset)
	case base == "eval":
		return c.eval(call, args)
	case base == "cd" || base == "pushd":
		c.cd(args, c.scopeEnd(call.Offset))
	case base == "env":
		c.env(call, args)
	case scriptInterpreters[base] || strings.HasPrefix(base, "python3."):
		if script := interpreterScriptArg(base, args); script != "" {
			return c.start(call, script, kindOther, nil)
		}
	case base == "make" || base == "gmake":
		return c.makefile(call, args)
	case base == "go" && program == "go":
		if why := boundGo(c.name, append([]string{"go"}, args...)); why != "" {
			return c.in(why)
		}
	case unknownWord(program):
		return c.unknownProgram(call, program, args)
	default:
		return c.otherProgram(call, program, args)
	}
	return ""
}

// eval is why the text of an eval is unread; its commands are among the calls.
func (c *callReader) eval(call shellcmd.Call, args []string) string {
	if len(args) > 0 && unknownWord(args[0]) || c.nested {
		return c.unread(c.shellText, call.Raw, "its text is known only when it runs")
	}
	return ""
}

// otherProgram reads a command that is no shell's and no interpreter's: a
// script by its path, or a program whose arguments may be a command.
func (c *callReader) otherProgram(call shellcmd.Call, program string, args []string) string {
	if strings.ContainsRune(program, filepath.Separator) {
		if why := c.start(call, program, kindPath, args); why != "" {
			return why
		}
	}
	return c.possible(call, args, false)
}

// in names the file a reason comes from.
func (c *callReader) in(why string) string {
	if c.file == "" {
		return why
	}
	return why + " (in " + c.r.boundFileLabel(c.file) + ")"
}

// program is the word that names the program of call, with its directory.
func (c *callReader) program(call shellcmd.Call) string {
	if call.Offset < 0 || call.Offset >= len(c.text) {
		// The word holds an expansion.
		if at := strings.LastIndex(call.Raw, "/"+call.Name); at >= 0 && !strings.HasPrefix(call.Name, "$") {
			from := strings.LastIndexAny(call.Raw[:at], " \t\n\"'=;&|(") + 1
			return c.value(call.Raw[from:at]+"/"+call.Name, call.Offset)
		}
		return c.value(call.Name, call.Offset)
	}
	rest := c.text[call.Offset:]
	at := strings.Index(rest, call.Name)
	if at <= 0 || strings.ContainsAny(rest[:at], " \t\n;&|()") {
		return call.Name
	}
	return strings.NewReplacer(`"`, "", "'", "", `\`, "").Replace(rest[:at]) + call.Name
}

// unknownProgram reads a command whose program is in a variable or a
// substitution.
func (c *callReader) unknownProgram(call shellcmd.Call, program string, args []string) string {
	switch strings.Trim(program, "\"{}$") {
	case "@", "*":
		// The caller's words: of a function its calls have them.
		if c.inFunction(call.Offset) {
			return ""
		}
		return c.possible(call, c.params, true)
	case "SHELL", "BASH":
		return c.shell(call, "bash", args)
	}
	if slices.Contains([]string{".sh", ".bash", ".zsh", ".ksh"}, filepath.Ext(strings.Trim(program, `"`))) {
		return c.unread(c.shellText, program, "its name is known only when it runs")
	}
	if slices.Contains(call.Via, "eval") {
		return c.unread(c.shellText, call.Raw, "its text is known only when it runs")
	}
	return c.possible(call, args, false)
}

// shell reads what a shell runs.
func (c *callReader) shell(call shellcmd.Call, shell string, args []string) string {
	c.inShell = true
	run := readShellArgs(shell, args)
	if run.unread != "" {
		return c.unread(c.shellText, call.Raw, run.unread)
	}
	if run.rcFile != "" {
		if why := c.start(call, run.rcFile, kindShell, nil); why != "" {
			return why
		}
	}
	switch run.from {
	case shellRunsNothing:
		return ""
	case shellRunsText:
		text, ok := unquoted(run.script)
		if !ok || onlyExpansion(text) {
			return c.unread(c.shellText, call.Raw, "its text is known only when it runs")
		}
		if why := c.r.boundText(c.name, text); why != "" && !c.guess {
			return c.in(why)
		}
		// The first word after the text is $0.
		return c.within(call, text, run.params[min(1, len(run.params)):])
	case shellRunsFile:
		return c.start(call, run.script, kindShell, run.params)
	}
	return c.shellInput(call, run.params)
}

// shellInput reads the script a shell takes from its standard input.
func (c *callReader) shellInput(call shellcmd.Call, params []string) string {
	for _, redir := range slices.Backward(call.Redirs) {
		if redir.N != "" && redir.N != "0" {
			continue
		}
		switch redir.Op {
		case "<":
			return c.start(call, c.value(redir.Target, call.Offset), kindShell, params)
		case "<<", "<<-":
			return c.within(call, redir.Body, params)
		case "<<<":
			if !unknownWord(redir.Target) {
				return c.within(call, redir.Target, params)
			}
		}
	}
	return c.unread(c.shellText, call.Raw, "it comes from the standard input")
}

// within reads the text a shell gets in a command.
func (c *callReader) within(call shellcmd.Call, text string, params []string) string {
	return c.readText(shellText{text: text, dirs: c.dirsAt(call.Offset), params: params, file: c.file, depth: c.depth + 1, guess: c.guess})
}

// onlyExpansion reports whether the text is nothing but what a variable or a
// substitution gives; "$@" is the caller's words.
func onlyExpansion(text string) bool {
	text = strings.Trim(text, "\" \t\n")
	return strings.HasPrefix(text, "`") || strings.HasPrefix(text, "$(") ||
		strings.HasPrefix(text, "$") && text != "$@" && !strings.ContainsAny(text, " \t\n")
}

// unquoted is the text of a word that may be in its source form: in double
// quotes, with an expansion. ok is false for a word of several quoted parts.
func unquoted(word string) (string, bool) {
	if !unknownWord(word) || !strings.ContainsAny(word, `"'`) {
		return word, true
	}
	inner, ok := strings.CutPrefix(word, `"`)
	if !ok {
		// A literal text with $ in it has no quotes around it.
		return word, true
	}
	inner, ok = strings.CutSuffix(inner, `"`)
	if !ok || doubleQuoteEnds.MatchString(inner) {
		return "", false
	}
	return strings.NewReplacer(`\"`, `"`, `\$`, `$`, "\\`", "`", `\\`, `\`).Replace(inner), true
}

var doubleQuoteEnds = regexp.MustCompile(`(?:^|[^\\])"`)

// source reads a file sourced by a path graft can tell; one named by a
// variable, mostly a library of the machine, is let go.
func (c *callReader) source(args []string, offset int) string {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) == 0 || unknownWord(args[0]) {
		return ""
	}
	return c.files(args[0], kindShell, args[1:], c.dirsAt(offset))
}

// start reads the script file a command names.
func (c *callReader) start(call shellcmd.Call, script string, kind scriptKind, params []string) string {
	dirs := c.dirsAt(call.Offset)
	switch {
	case script == "":
		return ""
	case unknownWord(script):
		return c.unread(c.shellText, call.Raw, "its name is known only when it runs")
	case script == "{}" || script == "/dev/stdin" || strings.HasPrefix(script, "/dev/fd/"):
		return c.unread(c.shellText, call.Raw, "another command gives it")
	case dirs.unknown && !filepath.IsAbs(script):
		return c.unread(c.shellText, call.Raw, "a cd before it leads where only the run knows")
	}
	return c.files(script, kind, params, dirs)
}

func (c *callReader) files(script string, kind scriptKind, params []string, dirs workDirs) string {
	paths := []string{script}
	if !filepath.IsAbs(script) {
		paths = paths[:0]
		for _, dir := range dirs.dirs {
			paths = append(paths, filepath.Join(dir, script))
		}
	}
	for _, path := range paths {
		found := []string{path}
		if _, err := os.Lstat(path); err != nil && strings.ContainsAny(script, "*?[") {
			matches, err := filepath.Glob(path)
			if err != nil {
				return c.unread(c.shellText, script, err.Error())
			}
			found = matches
		}
		for _, file := range found {
			if why := c.read(file, kind, shellText{dirs: dirs, params: params, depth: c.depth + 1}); why != "" {
				return why
			}
		}
	}
	return ""
}

// makefile reads the files make takes its rules from.
func (c *callReader) makefile(call shellcmd.Call, args []string) string {
	names := []string{"GNUmakefile", "makefile", "Makefile"}
	dirs := c.dirsAt(call.Offset)
	for i := 0; i < len(args); i++ {
		value := ""
		if i+1 < len(args) {
			value = args[i+1]
		}
		switch arg := args[i]; {
		case arg == "-C" || arg == "--directory":
			dirs = dirs.cd(value)
			i++
		case strings.HasPrefix(arg, "-C") || strings.HasPrefix(arg, "--directory="):
			dirs = dirs.cd(strings.TrimPrefix(strings.TrimPrefix(arg, "-C"), "--directory="))
		case arg == "-f" || arg == "--file" || arg == "--makefile":
			names = []string{value}
			i++
		}
	}
	for _, file := range names {
		if why := c.files(file, kindMake, nil, dirs); why != "" {
			return why
		}
	}
	return ""
}

// possible reads the arguments of a program graft does not know as the
// commands they may be: a shell with its script, and for "$@" a script by its
// path. shellcmd gives the body of a function the arguments of its calls.
func (c *callReader) possible(call shellcmd.Call, args []string, paths bool) string {
	for i, arg := range args {
		base := filepath.Base(arg)
		isShell := slices.Contains(shells, base) && i+1 < len(args)
		isPath := paths && strings.ContainsRune(arg, filepath.Separator) && !unknownWord(arg)
		if !isShell && !isPath {
			continue
		}
		t := shellText{text: quoteWords(args[i:]), dirs: c.dirsAt(call.Offset), file: c.file, depth: c.depth + 1, guess: !paths || c.guess}
		if why := c.scriptScan.readText(t); why != "" {
			return why
		}
		if paths {
			return ""
		}
	}
	return ""
}

// builds is why the builds of a Go tree among calls may leave the tree: a
// script file with one stays here, in other text only go and the words of
// buildScriptWords may run beside it.
func (c *callReader) builds(calls []shellcmd.Call) string {
	tree, other := false, false
	for i := range calls {
		call, at := &calls[i], -1
		if call.Name == "go" {
			at = goSubcommandIndex(append([]string{"go"}, call.Args...))
		}
		switch {
		case at > 0 && call.Args[at-1] == "build":
			tree = tree || !buildsToNull(call.Args[at:])
		case call.Name == "cd":
			other = other || goLeavesTree(call.Args)
		default:
			other = other || !slices.Contains(buildScriptWords, call.Name) && !slices.Contains(shells, call.Name) && call.Name != ":"
		}
	}
	switch {
	case !tree || c.guess:
		return ""
	case c.file != "":
		return c.in(c.name + " runs go build in a script that may take its program out of the tree")
	case other:
		return c.name + " runs go build beside commands that may take its program out of the tree"
	}
	return ""
}

func (c *callReader) inFunction(offset int) bool {
	return slices.ContainsFunc(c.scopes, func(s shellcmd.Scope) bool {
		return s.Kind == shellcmd.ScopeFunctionBody && (offset < 0 || s.Start <= offset && offset < s.End)
	})
}

// scopeEnd is where a cd at offset stops: at the end of its subshell. One in
// a function holds for what comes after its calls.
func (c *callReader) scopeEnd(offset int) int {
	end := math.MaxInt
	for _, s := range c.scopes {
		if s.Kind != shellcmd.ScopeFunctionBody && s.Start <= offset && offset < s.End {
			end = min(end, s.End)
		}
	}
	return end
}

func (c *callReader) cd(args []string, end int) {
	for len(args) > 0 && slices.Contains([]string{"--", "-P", "-L", "-e", "-n"}, args[0]) {
		args = args[1:]
	}
	cd := shellCd{end: end}
	switch {
	case len(args) == 0 || unknownWord(args[0]) || strings.HasPrefix(args[0], "~"):
		cd.unknown = true
	case args[0] == "-":
		return // back to a directory it was in
	default:
		cd.dir = args[0]
	}
	c.cds = append(c.cds, cd)
}

// dirsAt are the directories the command at offset may run in. A cd may be in
// a branch, so the directory before it stays one of them.
func (c *callReader) dirsAt(offset int) workDirs {
	dirs := c.dirs
	for _, cd := range c.cds {
		switch {
		case offset >= cd.end:
		case cd.unknown:
			dirs.unknown = true
		default:
			dirs = dirs.cd(cd.dir)
		}
	}
	return dirs
}

func (w workDirs) cd(dir string) workDirs {
	if unknownWord(dir) {
		return workDirs{dirs: w.dirs, unknown: true}
	}
	moved := workDirs{dirs: slices.Clone(w.dirs), unknown: w.unknown && !filepath.IsAbs(dir)}
	for _, from := range w.dirs {
		to := dir
		if !filepath.IsAbs(to) {
			to = filepath.Join(from, dir)
		}
		info, err := os.Stat(to)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			moved.unknown = true
		case info.IsDir() && !slices.Contains(moved.dirs, to):
			moved.dirs = append(moved.dirs, to)
		}
	}
	return moved
}

// env holds its -C for the command it starts.
func (c *callReader) env(call shellcmd.Call, args []string) {
	if dir, ok := envDir(args); ok {
		c.cd([]string{dir}, call.Offset+len(call.Raw))
	}
}

// envDir is the directory env -C names.
func envDir(args []string) (string, bool) {
	for i, arg := range args {
		switch {
		case (arg == "-C" || arg == "--chdir") && i+1 < len(args):
			return args[i+1], true
		case strings.HasPrefix(arg, "--chdir="):
			return strings.TrimPrefix(arg, "--chdir="), true
		case strings.HasPrefix(arg, "-C"):
			return arg[2:], true
		case !strings.HasPrefix(arg, "-") && !strings.Contains(arg, "="):
			if i == 0 || !slices.Contains([]string{"-u", "--unset", "-a", "--argv0"}, args[i-1]) {
				return "", false
			}
		}
	}
	return "", false
}

var shellVariable = regexp.MustCompile(`\$(?:([A-Za-z_]\w*|[0-9])|\{([A-Za-z_]\w*|[0-9]+)\})`)

// value is a word with the variables the text gives one literal value and the
// arguments of the script put in. A word that still holds $ or a backquote is
// known only when it runs.
func (c *callReader) value(word string, offset int) string {
	if !strings.Contains(word, "$") {
		return word
	}
	filled := shellVariable.ReplaceAllStringFunc(word, func(ref string) string {
		name := strings.Trim(ref, "${}")
		if at, err := strconv.Atoi(name); err == nil {
			if at > 0 && at <= len(c.params) && !c.inFunction(offset) && !changesParams(c.text) {
				return strings.Trim(c.params[at-1], `"`)
			}
			return ref
		}
		if value, ok := c.variable(name, offset); ok {
			return value
		}
		return ref
	})
	if filled == word || strings.ContainsAny(filled, "$`") {
		return filled
	}
	return strings.ReplaceAll(filled, `"`, "")
}

var paramsChange = regexp.MustCompile(`(?m)(?:^|[;&|({\s])(?:shift|set\s+--)(?:[\s;&|)}]|$)`)

func changesParams(text string) bool { return paramsChange.MatchString(text) }

// variable is the value of name when the text assigns it once, before offset.
func (c *callReader) variable(name string, offset int) (string, bool) {
	value, count := "", 0
	for _, a := range c.assigns {
		if a.Name != name {
			continue
		}
		count++
		if a.Unknown {
			only, ok := onlyValue(c.text, name)
			if !ok {
				return "", false
			}
			a.Value = only
		}
		if a.Append || strings.ContainsAny(a.Value, "$`") || a.Tilde != 0 || offset >= 0 && !a.VisibleAt(offset) {
			return "", false
		}
		value = a.Value
	}
	return value, count == 1
}

// onlyValue is the value of a name the text sets at the start of one line and
// names nowhere else but to expand it. shellcmd takes every variable of a text
// that sources a file or starts a shell for unknown, the script's own
// directory among them; the line by itself has the value.
func onlyValue(text, name string) (string, bool) {
	line := regexp.MustCompile(`(?m)^(?:export |readonly )?` + name + `=.*$`).FindString(text)
	named := 0
	for _, at := range regexp.MustCompile(`\b`+name+`\b`).FindAllStringIndex(text, -1) {
		if before := text[:at[0]]; !strings.HasSuffix(before, "$") && !strings.HasSuffix(before, "${") {
			named++
		}
	}
	assigns, err := shellcmd.Assigns(line)
	if err == nil && named == 1 && len(assigns) == 1 && !assigns[0].Unknown {
		return assigns[0].Value, true
	}
	return "", false
}

// unknownWord reports whether only the run knows the word.
func unknownWord(word string) bool {
	return strings.ContainsAny(word, "$`") || strings.HasPrefix(word, "<(")
}

// quoteWords is a command line of words: a word with an expansion is its own
// source text already.
func quoteWords(words []string) string {
	quoted := make([]string, len(words))
	for i, word := range words {
		quoted[i] = word
		if !unknownWord(word) {
			quoted[i] = envs.Quote(word)
		}
	}
	return strings.Join(quoted, " ")
}

func shortText(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if runes := []rune(text); len(runes) > 60 {
		return string(runes[:57]) + "..."
	}
	return text
}

const (
	shellRunsNothing = iota
	shellRunsFile
	shellRunsText
	shellRunsInput
)

// shellRun is what a shell runs by its arguments.
type shellRun struct {
	from   int
	script string // the file or the text
	params []string
	rcFile string // what an interactive bash reads first
	unread string // why graft cannot tell
}

// shellOptions are the options that change what a shell runs.
type shellOptions struct{ text, input, interactive, checks bool }

// set reads the letters of one argument, -euo or +x. words is how many of the
// next arguments are their values, ok false when graft does not know a letter.
func (o *shellOptions) set(shell, arg string) (words int, ok bool) {
	on := arg[0] == '-'
	for _, letter := range arg[1:] {
		switch {
		case letter == 'o' || letter == 'O' && (shell == "bash" || shell == "sh"):
			words++ // the option's name
		case !strings.ContainsRune(shellOptionLetters, letter):
			return 0, false
		case letter == 'c':
			o.text = on
		case letter == 's':
			o.input = on
		case letter == 'i':
			o.interactive = on
		case letter == 'n':
			o.checks = on
		}
	}
	return words, true
}

// readShellArgs reads the arguments of a shell as the shell does: the options
// with their values, then the script or, after -c, its text.
func readShellArgs(shell string, args []string) shellRun {
	var run shellRun
	var options shellOptions
	for len(args) > 0 && len(args[0]) > 1 && (args[0][0] == '-' || args[0][0] == '+') && args[0] != "--" {
		arg := args[0]
		args = args[1:]
		words, ok := 0, true
		switch {
		case arg == "--rcfile" || arg == "--init-file":
			words = 1
			if len(args) > 0 {
				run.rcFile = args[0]
			}
		case arg == "--version" || arg == "--help":
			return shellRun{}
		case strings.HasPrefix(arg, "--"):
			ok = slices.Contains(shellLongOptions, arg)
		default:
			words, ok = options.set(shell, arg)
		}
		if !ok {
			return shellRun{unread: shell + "'s option " + arg + " is not a known one"}
		}
		args = args[min(words, len(args)):]
	}
	if len(args) > 0 && (args[0] == "--" || args[0] == "-") {
		args = args[1:]
	}
	if !options.interactive {
		run.rcFile = ""
	}
	options.operands(&run, args)
	return run
}

// operands puts what the shell runs, of the arguments after its options, in run.
func (o shellOptions) operands(run *shellRun, args []string) {
	switch {
	case o.checks, o.text && len(args) == 0:
		// -n only checks the script.
	case o.text:
		run.from, run.script, run.params = shellRunsText, args[0], args[1:]
	case o.input || len(args) == 0:
		run.from, run.params = shellRunsInput, args
	default:
		run.from, run.script, run.params = shellRunsFile, args[0], args[1:]
	}
}

// shellOptionLetters are the one-letter options of the shells but o and O,
// which take a word; another letter may take one too.
const shellOptionLetters = "abcefhiklmnpqrstuvxBCDEHIPTV"

var shellLongOptions = []string{"--debug", "--debugger", "--dump-po-strings", "--dump-strings", "--login",
	"--noediting", "--noprofile", "--norc", "--posix", "--pretty-print", "--restricted", "--verbose"}

// read is why the script file at path needs this machine, "" when there is no
// such file (the step fails there as here) or it is a program, not text. A
// file graft cannot read keeps the step here.
func (s *scriptScan) read(path string, kind scriptKind, t shellText) string {
	path = filepath.Clean(path)
	key := strings.Join(append([]string{path, fmt.Sprint(t.dirs)}, t.params...), "\x00")
	if s.seen[key] {
		return ""
	}
	s.seen[key] = true
	data, err := readHead(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return ""
	case err != nil:
		return s.name + ": reading " + path + " for what it needs: " + err.Error()
	case bytes.IndexByte(data, 0) >= 0:
		return ""
	}
	text := string(data)
	in := " (in " + s.r.boundFileLabel(path) + ")"
	if strings.EqualFold(filepath.Ext(path), ".py") {
		if why := s.r.boundPythonText(s.name, text); why != "" {
			return why + in
		}
	}
	if why := s.r.boundText(s.name, text); why != "" {
		return why + in
	}
	if buildsInFile(text) {
		return s.name + " runs go build in a script that may take its program out of the tree" + in
	}
	t.file = path
	if kind == kindPath {
		kind = shebangKind(text)
	}
	switch kind {
	case kindOther:
		return s.words(text, t)
	case kindMake:
		return s.recipes(text, t)
	}
	t.text = s.knownPaths(text, path)
	return s.readText(t)
}

// shebangKind is what runs a script started by its path: a shell when it
// names none.
func shebangKind(text string) scriptKind {
	line, _, _ := strings.Cut(text, "\n")
	line, ok := strings.CutPrefix(line, "#!")
	if !ok || slices.ContainsFunc(strings.Fields(line), func(word string) bool { return slices.Contains(shells, filepath.Base(word)) }) {
		return kindShell
	}
	return kindOther
}

// words reads the shell commands in the text of another language: the words
// between its brackets, without quotes and commas, as in
// subprocess.run(["bash", "x.sh"]) and system("bash x.sh").
func (s *scriptScan) words(text string, t shellText) string {
	t.guess = true
	for part := range strings.FieldsFuncSeq(shellComment.ReplaceAllString(text, "$1"), func(r rune) bool { return strings.ContainsRune(";&|()\n", r) }) {
		words := strings.FieldsFunc(part, func(r rune) bool { return strings.ContainsRune(" \t\r\"'`,[]", r) })
		if !slices.ContainsFunc(words, func(word string) bool {
			return slices.Contains(shells, filepath.Base(word)) || strings.ContainsRune(word, filepath.Separator)
		}) {
			continue
		}
		t.text = quoteWords(words)
		if why := s.readText(t); why != "" {
			return why
		}
	}
	return ""
}

var (
	makeContinued = regexp.MustCompile(`\\\r?\n\t?`)
	makeVariable  = regexp.MustCompile(`\$[({]([A-Za-z_]\w*)[)}]`)
	makeFunction  = regexp.MustCompile(`\$\([^()]*\)`)
)

// recipes reads the recipe lines of a Makefile. A line whose make functions
// leave no shell text is read by its words.
func (s *scriptScan) recipes(text string, t shellText) string {
	for line := range strings.Lines(makeContinued.ReplaceAllString(text, " ")) {
		recipe, ok := strings.CutPrefix(line, "\t")
		if !ok {
			continue
		}
		recipe = strings.TrimLeft(strings.TrimSpace(recipe), "@+-")
		// $$ is the shell's $, $(X) make's own variable.
		recipe = strings.ReplaceAll(recipe, "$$", "\x00")
		recipe = makeVariable.ReplaceAllString(recipe, "$${$1}")
		for makeFunction.MatchString(recipe) {
			recipe = makeFunction.ReplaceAllString(recipe, "$${MAKE_FUNCTION}")
		}
		t.text = s.knownPaths(strings.ReplaceAll(recipe, "\x00", "$"), "")
		if _, err := shellcmd.Scopes(t.text); err != nil { //nolint:silent-error-handling // The words of a line the parser refuses are read instead.
			if why := s.words(t.text, t); why != "" {
				return why
			}
			continue
		}
		if why := s.readText(t); why != "" {
			return why
		}
	}
	return ""
}

const (
	scriptSelf = `"?\$(?:0|\{0\}|BASH_SOURCE|\{BASH_SOURCE(?:\[0\])?\})"?`
	plainPath  = `"?([^\s"'$` + "`" + `()]+)"?`
)

var (
	selfPath   = regexp.MustCompile(`\$\((?:readlink -f|realpath) (?:-- )?` + scriptSelf + `\)`)
	selfDir    = regexp.MustCompile(`\$\(dirname (?:-- )?` + scriptSelf + `\)|\$\{(?:0|BASH_SOURCE(?:\[0\])?)%/\*\}`)
	dirOfPath  = regexp.MustCompile(`\$\(dirname (?:-- )?` + plainPath + `\)`)
	cdAndPwd   = regexp.MustCompile(`\$\(\s*(?:CDPATH= ?)?cd (?:-P )?(?:-- )?` + plainPath + `(?: *>/dev/null)?(?: 2>&1)? *&& *pwd(?: -P)? *\)`)
	currentDir = regexp.MustCompile(`\$\(pwd\)|\$PWD\b|\$\{PWD\}`)
	treeRoot   = regexp.MustCompile(`\$\(git rev-parse --show-toplevel(?: 2>/dev/null)?\)`)
)

// knownPaths puts in the directories a script computes for itself: its own,
// path being the script, the top of the tree and the current one.
func (s *scriptScan) knownPaths(text, path string) string {
	if path != "" {
		text = selfPath.ReplaceAllLiteralString(text, path)
		text = selfDir.ReplaceAllLiteralString(text, filepath.Dir(path))
	}
	text = treeRoot.ReplaceAllLiteralString(text, s.r.Root)
	text = dirOfPath.ReplaceAllStringFunc(text, func(m string) string { return filepath.Dir(dirOfPath.FindStringSubmatch(m)[1]) })
	text = cdAndPwd.ReplaceAllStringFunc(text, func(m string) string {
		dir := cdAndPwd.FindStringSubmatch(m)[1]
		if !filepath.IsAbs(dir) {
			return m
		}
		return filepath.Clean(dir)
	})
	return currentDir.ReplaceAllLiteralString(text, ".")
}
