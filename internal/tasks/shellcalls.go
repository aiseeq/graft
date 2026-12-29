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

	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/graft/v2/internal/envs"
)

// One reader finds the scripts a step starts, whatever starts them: the words
// of the step, its shell text, the text of sh -c or a line of a script all
// become shell text, which shellcmd parses and takes the wrappers off (env,
// timeout, nice, xargs, ...). What it cannot read keeps the step here: the
// script may act on this machine.

// scriptScan is the reading of one step: name is the step in the reasons, seen
// are the files read, with their arguments, currentDirs the directories the
// pwd of a variable was taken in: pwdMark and the number stand for them.
// containers: only a container started on this machine is a reason, and the
// reading goes on past the others.
type scriptScan struct {
	r           *Runner
	inputs      *stepInputs
	name        string
	seen        map[string]bool
	currentDirs []workDirs
	containers  bool
	namedGo     bool              // it runs a program of go_run.remote
	env         map[string]string // of the task, when known
	texts       []shellText       // what was read, for what the program of go_run.remote may need
}

// workDirs are the directories a command may run in: the step's and the ones
// cd leads to. unknown: a cd leads where only the run knows. missing: a cd leads
// where nothing is yet.
type workDirs struct {
	dirs    []string
	unknown bool
	missing bool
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

// shellCd is a cd in the text, in force from its offset to the offset end.
type shellCd struct {
	dir     string
	unknown bool
	start   int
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

func newScriptScan(r *Runner) *scriptScan {
	return &scriptScan{r: r, seen: map[string]bool{}, inputs: &stepInputs{}}
}

// step reads the shell text of a step that runs in dir.
func (s *scriptScan) step(text, dir string) string {
	if why := s.readText(shellText{text: s.knownPaths(text, ""), dirs: workDirs{dirs: []string{dir}}}); why != "" || !s.namedGo || s.containers {
		return why
	}
	// Any of the texts may give the program its arguments or its environment.
	for _, t := range s.texts {
		if why := s.boundInputs(s.name, commentLine.ReplaceAllString(t.text, ""), t.dirs); why != "" {
			return why
		}
	}
	return ""
}

func (s *scriptScan) unread(t shellText, what, why string) string {
	if t.guess || s.containers {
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
		return s.refused(t, err)
	}
	scopes, err := shellcmd.Scopes(t.text)
	if err != nil {
		return s.refused(t, err)
	}
	assigns, err := shellcmd.Assigns(t.text)
	if err != nil {
		return s.refused(t, err)
	}
	tree, err := parseShell(t.text)
	if err != nil {
		return s.refused(t, err)
	}
	s.texts = append(s.texts, t)
	c := &callReader{scriptScan: s, shellText: t, scopes: scopes, tree: tree, assigns: newShellAssigns(tree, assigns), nested: nested != nil}
	for i := range calls {
		c.shifts = c.shifts || changesParams(&calls[i])
	}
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
	return c.writes()
}

// refused is why text the parser refuses stays here.
func (s *scriptScan) refused(t shellText, err error) string {
	if s.containers {
		return s.otherContainer(t.text, t.file)
	}
	return s.unread(t, shortText(t.text), err.Error())
}

// callReader reads the commands of one text in their order.
type callReader struct {
	*scriptScan
	shellText
	tree    *shellTree
	scopes  []shellcmd.Scope
	assigns shellAssigns
	nested  bool // a script within the text does not parse
	cds     []shellCd
	inShell bool // the last command is a shell
	shifts  bool // the text changes its own arguments
}

func (c *callReader) call(call shellcmd.Call) string {
	if c.containers && slices.Contains(call.Via, "ssh") {
		return "" // another machine runs it
	}
	args := make([]string, len(call.Args))
	for i, arg := range call.Args {
		args[i] = c.value(arg, call.Offset)
	}
	program := c.program(call)
	for _, filled := range c.filled(call, args) {
		if why := c.run(call, program, filled); why != "" {
			return why
		}
	}
	return c.run(call, program, args)
}

// filled are the arguments with the values of a variable or an array put in
// where they are split into words, as in "${cmd[@]}": one list for each value.
// The variable may have others, which only the run knows.
func (c *callReader) filled(call shellcmd.Call, args []string) [][]string {
	var lists [][]string
	for i, arg := range call.Args {
		if !splitVariable.MatchString(arg) {
			continue
		}
		name, _, _, _ := variableOf(arg)
		for _, line := range c.lines(name, call.Offset) {
			words := commandWords(": " + quoteWords(args[:i]) + " " + line + " " + quoteWords(args[i+1:]))
			if len(words) == 0 {
				continue // the value is no words
			}
			for at := range words {
				words[at] = plainWord(words[at])
			}
			lists = append(lists, words[1:])
		}
	}
	return lists
}

// splitVariable is a word that becomes several: $X, ${X}, "${X[@]}".
var splitVariable = regexp.MustCompile(`^(?:\$\w+|\$\{\w+\}|"?\$\{\w+\[[@*]\]\}"?)$`)

// run reads a command with its program and arguments.
func (c *callReader) run(call shellcmd.Call, program string, args []string) string {
	base := filepath.Base(program)
	if why := c.direct(call, program, args); why != "" {
		return why
	}
	if why := c.leavesTree(program, args, call.Offset); why != "" {
		return why
	}
	switch {
	case slices.Contains(shells, base):
		return c.shell(call, base, args)
	case base == "." || base == "source":
		return c.source(call, args)
	case base == "eval":
		return c.eval(call, args)
	case base == "cd" || base == "pushd":
		c.cd(args, call.Offset, c.scopeEnd(call.Offset))
	case base == "env":
		c.env(call, args)
	case scriptInterpreters[base] || strings.HasPrefix(base, "python3."):
		if script := interpreterScriptArg(base, args); script != "" {
			return c.start(call, script, kindOther, args[slices.Index(args, script)+1:])
		}
		if c.containers {
			return c.otherContainer(strings.Join(args, " "), c.file)
		}
		return c.inlineCode(call, args)
	case base == "make" || base == "gmake":
		return c.makefile(call, args)
	case unknownWord(program):
		return c.unknownProgram(call, program, args)
	default:
		return c.otherProgram(call, program, args)
	}
	return ""
}

// direct is why the command itself, without what it starts, stays here.
func (c *callReader) direct(call shellcmd.Call, program string, args []string) string {
	base := filepath.Base(program)
	if why := c.r.machineCommandReason(base); why != "" {
		return c.in(c.name + " runs " + base + ": " + why)
	}
	if base == "tee" {
		return c.tee(call.Args, call.Offset)
	}
	if c.guess || c.containers {
		return ""
	}
	argv := []string{program}
	for _, arg := range args {
		if c.temporary(arg) {
			arg = os.DevNull
		}
		argv = append(argv, arg)
	}
	dirs := c.dirsAt(call.Offset)
	if why, _ := c.r.boundTool(c.name, argv, dirs); why != "" {
		return c.in(why)
	}
	if base == "go" && c.r.namedGoRun(argv, dirs) {
		c.namedGo = true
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
// script by its path, or a program of its own, whose arguments are its.
func (c *callReader) otherProgram(call shellcmd.Call, program string, args []string) string {
	if onlyVariable.MatchString(call.Name) && strings.ContainsAny(program, " \t\n") {
		// The variable holds a command with its arguments.
		return c.within(call, program+" "+quoteWords(args), c.params)
	}
	switch {
	case !strings.ContainsRune(program, filepath.Separator):
		return ""
	case c.guess:
		return c.launch(call, append([]string{program}, args...)) // it may be a file the text names
	}
	return c.start(call, program, kindPath, args)
}

var onlyVariable = regexp.MustCompile(`^\$(?:\w+|\{\w+\})$`)

// in names the file a reason comes from.
func (c *callReader) in(why string) string { return c.reason(why, c.file) }

func (s *scriptScan) reason(why, file string) string {
	switch {
	case s.containers && !strings.HasSuffix(why, machineCommands["docker"]):
		return ""
	case file == "":
		return why
	}
	return why + " (in " + s.r.boundFileLabel(file) + ")"
}

// brokenStatement is a line end inside a statement: after a comma or a
// backslash.
var brokenStatement = regexp.MustCompile(`([,\\])[ \t\r]*\n`)

// otherContainer is why text graft reads by its words only, that of another
// language say, starts a container here. A command after ssh in the same
// statement is the other machine's.
func (s *scriptScan) otherContainer(text, file string) string {
	text = brokenStatement.ReplaceAllString(shellComment.ReplaceAllString(text, "$1"), "$1 ")
	for part := range strings.FieldsFuncSeq(text, func(r rune) bool { return strings.ContainsRune(";()[]&|\n", r) }) {
		for word := range strings.FieldsFuncSeq(part, func(r rune) bool { return strings.ContainsRune(" \t\r\n\"'`,", r) }) {
			command := filepath.Base(word)
			if command == "ssh" {
				break
			}
			if why := machineCommands[command]; why == machineCommands["docker"] {
				return s.reason(s.name+" runs "+command+": "+why, file)
			}
		}
	}
	return ""
}

// program is the word that names the program of call, with its directory: the
// first word of the command, the whole of it.
func (c *callReader) program(call shellcmd.Call) string {
	if word := plainWord(c.tree.words[call.Offset]); word != "" && filepath.Base(word) == call.Name {
		return word
	}
	// The command stands in a quoted text, as that of eval, or its program is
	// an expansion. Wrappers may stand before it.
	name := unquote.Replace(call.Name)
	for _, word := range commandWords(call.Raw) {
		if wordAssign.MatchString(word) {
			continue // env X=a/name ./name
		}
		plain := plainWord(word)
		expands := name == "" && (strings.Contains(word, "$(") || strings.Contains(word, "`"))
		if expands || name != "" && unquote.Replace(filepath.Base(plain)) == name {
			return c.value(plain, call.Offset)
		}
		// shellcmd has put in the last value of the variable, or found no
		// name in it, as in T=$(command -v timeout); "$T" 5 ./x.sh: then the
		// values are read as the program.
		if variable, _, rest, ok := variableOf(word); ok && rest == "" && (name == "" || c.holds(variable, name)) {
			return word
		}
	}
	return c.value(call.Name, call.Offset)
}

// holds reports whether a value of a variable names program.
func (c *callReader) holds(variable, program string) bool {
	return slices.ContainsFunc(c.lines(variable, -1), func(line string) bool {
		return slices.ContainsFunc(strings.Fields(line), func(word string) bool { return filepath.Base(plainWord(word)) == program })
	})
}

var (
	wordAssign = regexp.MustCompile(`^[A-Za-z_]\w*(?:\[[^\]]*\])?\+?=`)
	unquote    = strings.NewReplacer(`"`, "", "'", "", `\`, "")
)

// plainWord is a word of shell text without its quotes.
func plainWord(word string) string {
	if !strings.ContainsAny(word, `"'\`) {
		return word
	}
	calls, err := shellcmd.Calls(": " + word)
	if err != nil || len(calls) != 1 || len(calls[0].Args) != 1 { //nolint:masked-error-in-or-condition // The word is then kept as it is written.
		return word
	}
	return calls[0].Args[0]
}

// unknownProgram reads a command whose program is in a variable or a
// substitution.
func (c *callReader) unknownProgram(call shellcmd.Call, program string, args []string) string {
	switch strings.Trim(program, "\"{}$") {
	case "@", "*":
		// The caller's words: of a function its calls have them.
		if !c.inFunction(call.Offset) {
			if why := c.command(call); why != "" {
				return why
			}
		}
		return c.launched(call, args)
	case "SHELL", "BASH":
		return c.shell(call, "bash", args)
	}
	if shellNamed(strings.Trim(program, `"`)) && !leadsToTree(program) {
		return c.unread(c.shellText, program, "its name is known only when it runs")
	}
	if slices.Contains(call.Via, "eval") {
		return c.unread(c.shellText, call.Raw, "its text is known only when it runs")
	}
	name, fallback, rest, ok := variableOf(program)
	if !ok {
		return c.launched(call, args) // a substitution
	}
	if rest != "" {
		return c.prefixed(call, rest, args)
	}
	for _, line := range append(c.lines(name, call.Offset), fallback) {
		if line == "" {
			continue
		}
		if why := c.within(call, line+" "+quoteWords(args), c.params); why != "" {
			return why
		}
	}
	return c.launched(call, args)
}

// leadsToTree reports whether a path follows the variables a word begins with,
// as in $(Q)./x.sh: they are no directory then.
func leadsToTree(word string) bool {
	_, _, rest, ok := variableOf(word)
	return ok && (strings.HasPrefix(rest, "./") || strings.HasPrefix(rest, "../"))
}

// prefixed reads a command whose first word begins with variables: make puts
// @ or nothing there.
func (c *callReader) prefixed(call shellcmd.Call, rest string, args []string) string {
	return c.launched(call, append([]string{plainWord(rest)}, args...))
}

// lines are the commands a variable or an array holds, one for each value the
// text gives it, with what the text appends. A value may be a part of the
// command only: each appended part begins a line of its own.
func (c *callReader) lines(name string, offset int) []string {
	values := c.tree.values[name]
	lines := make([]string, len(values))
	for i, value := range values {
		words := make([]string, len(value.words))
		for at, word := range value.words {
			words[at] = c.value(plainWord(word), offset)
		}
		if lines[i] = strings.Join(words, " "); value.array {
			lines[i] = quoteWords(words)
		}
	}
	whole := make([]string, len(lines))
	for i := range lines {
		var line strings.Builder
		line.WriteString(lines[i])
		for next := i + 1; next < len(lines) && values[next].append && line.Len() < lineLimit; next++ {
			if values[next].array {
				line.WriteByte(' ')
			}
			line.WriteString(lines[next])
		}
		whole[i] = line.String()
	}
	return whole
}

// lineLimit is how long a line grows by what is appended: the program and its
// script stand at the beginning.
const lineLimit = 1 << 9

var (
	// wrapperArg is an option or the number of a wrapper, as in -k 5 1m.
	wrapperArg = regexp.MustCompile(`^(?:-.*|[0-9.]+[smhd]?)$`)
	// shellTextOption is the option of a shell before its text, as in -ec.
	shellTextOption = regexp.MustCompile(`^-[a-z]*c$`)
)

// launched reads the arguments of a program only the run knows. It may be a
// wrapper, or nothing, so the first word after its options, after other such
// words and after assignments is read as the program it starts. A word after an
// option may be its value, so the next one is tried too.
func (c *callReader) launched(call shellcmd.Call, args []string) string {
	for i, arg := range args {
		optionValue := i > 0 && strings.HasPrefix(args[i-1], "-")
		switch {
		case wrapperArg.MatchString(arg), wordAssign.MatchString(arg):
		case i > 0 && shellTextOption.MatchString(args[i-1]):
			// The program may be a shell, or an interpreter of another language.
			t := *c
			t.guess = true
			return t.within(call, arg, nil)
		case !unknownWord(arg):
			if why := c.launch(call, args[i:]); why != "" || !optionValue {
				return why
			}
		case !optionValue && shellNamed(strings.Trim(arg, `"`)):
			return c.unread(c.shellText, call.Raw, "its name is known only when it runs")
		}
	}
	return ""
}

// launch reads words as a command: a script by any name of its own, or a
// program.
func (c *callReader) launch(call shellcmd.Call, words []string) string {
	kind := kindPath
	if otherScripts[filepath.Ext(words[0])] {
		kind = kindOther
	}
	switch {
	case shellNamed(words[0]), kind == kindOther, c.namesScript(call, words[0]):
		return c.start(call, words[0], kind, words[1:])
	case strings.ContainsRune(words[0], filepath.Separator):
		return "" // a file the program reads
	}
	return c.asCommand(call, words, c.guess)
}

var otherScripts = map[string]bool{".py": true, ".js": true, ".mjs": true, ".cjs": true, ".pl": true, ".rb": true}

// namesScript reports whether word names a file that may be run: one that says
// what runs it, or that is marked as a program.
func (c *callReader) namesScript(call shellcmd.Call, word string) bool {
	script, dirs := c.place(word, c.dirsAt(call.Offset))
	return slices.ContainsFunc(dirs.paths(script), func(path string) bool {
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
		if info.Mode()&0o111 != 0 {
			return true
		}
		head, err := readHead(path)
		return err == nil && bytes.HasPrefix(head, []byte("#!"))
	})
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
		if !ok || onlyExpansion(text) || text == "{}" {
			return c.unread(c.shellText, call.Raw, "its text is known only when it runs")
		}
		if why := c.boundShellText(c.name, text); why != "" && !c.containers {
			return c.in(why)
		}
		// The first word after the text is $0.
		return c.within(call, text, run.params[min(1, len(run.params)):])
	case shellRunsFile:
		return c.start(call, run.script, kindShell, run.params)
	}
	return c.shellInput(call, run.params)
}

// shellInput reads the script a shell or source takes from its standard input.
func (c *callReader) shellInput(call shellcmd.Call, params []string) string {
	for _, redir := range slices.Backward(call.Redirs) {
		if redir.N != "" && redir.N != "0" {
			continue
		}
		switch redir.Op {
		case "<":
			if standardInput(redir.Target) {
				continue
			}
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
func (c *callReader) source(call shellcmd.Call, args []string) string {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	switch {
	case len(args) == 0 || unknownWord(args[0]):
		return ""
	case standardInput(args[0]):
		c.inShell = true
		return c.shellInput(call, args[1:])
	}
	script, dirs := c.place(args[0], c.dirsAt(call.Offset))
	return c.files(script, kindShell, args[1:], dirs)
}

// standardInput reports whether path is the standard input of the command that
// opens it: graft's own is another one.
func standardInput(path string) bool {
	return slices.Contains([]string{"/dev/stdin", "/dev/fd/0", "/proc/self/fd/0"}, path)
}

// start reads the script file a command names.
func (c *callReader) start(call shellcmd.Call, script string, kind scriptKind, params []string) string {
	switch {
	case script == "":
		return ""
	case unknownWord(script):
		if filepath.IsAbs(script) && outsideTree(c.r.Root, script) != "" {
			return c.in(c.name + " names " + script + ", outside the work tree, with an unknown expansion")
		}
		return c.unread(c.shellText, call.Raw, "its name is known only when it runs")
	case script == "{}":
		return c.unread(c.shellText, call.Raw, "another command gives it")
	case standardInput(script):
		return c.shellInput(call, params)
	}
	script, dirs := c.place(script, c.dirsAt(call.Offset))
	if dirs.unknown && !filepath.IsAbs(script) {
		return c.unread(c.shellText, call.Raw, "a cd before it leads where only the run knows")
	}
	return c.files(script, kind, params, dirs)
}

func (c *callReader) files(script string, kind scriptKind, params []string, dirs workDirs) string {
	for _, path := range dirs.paths(script) {
		found := []string{path}
		if _, err := os.Lstat(path); err != nil && strings.ContainsAny(script, "*?[") {
			matches, err := filepath.Glob(path)
			if err != nil {
				return c.unread(c.shellText, script, err.Error())
			}
			found = matches
		}
		for _, path := range found {
			file, unread := scriptFile(path)
			if unread != "" {
				return c.unread(c.shellText, script, unread)
			}
			if !file {
				continue
			}
			if outsideTree(c.r.Root, path) != "" && c.r.Root != "" {
				if _, err := os.Lstat(path); os.IsNotExist(err) && len(dirs.dirs) > 1 && !filepath.IsAbs(script) {
					continue
				}
				if c.inputs == nil && !c.containers {
					return c.in(c.name + " runs " + path + ", outside the work tree")
				}
				if strings.ContainsAny(script, "*?[") {
					return c.in(c.name + " runs " + script + ", an outside pattern")
				}
			}
			if why := c.read(path, kind, shellText{dirs: dirs, params: params, depth: c.depth + 1}); why != "" {
				if outsideTree(c.r.Root, path) != "" {
					return c.in(why)
				}
				return why
			}
		}
	}
	return ""
}

// scriptFile reports whether graft may open path to read it: a regular file.
// A pipe, a device and what /dev and /proc lead to have their data for the
// command that opens them, and may keep graft waiting for it. A directory and
// /dev/null hold no script.
func scriptFile(path string) (file bool, unread string) {
	path = filepath.Clean(path)
	if path == os.DevNull {
		return false, ""
	}
	if strings.HasPrefix(path, "/dev/") || strings.HasPrefix(path, "/proc/") {
		return false, "another command gives it"
	}
	info, err := os.Stat(path)
	switch {
	case err != nil:
		return true, "" // opening it says what is wrong
	case info.IsDir():
		return false, ""
	case !info.Mode().IsRegular():
		return false, "it is no regular file"
	}
	return true, ""
}

// makefile reads the files make takes its rules from.
func (c *callReader) makefile(call shellcmd.Call, args []string) string {
	names := []string{"GNUmakefile", "makefile", "Makefile"}
	dirs := c.dirsAt(call.Offset)
	var set, given []string
	for i := 0; i < len(args); i++ {
		value := ""
		if i+1 < len(args) {
			value = args[i+1]
		}
		switch arg := args[i]; {
		case arg == "-C" || arg == "--directory":
			dirs = c.enter(dirs, value)
			i++
		case strings.HasPrefix(arg, "-C") || strings.HasPrefix(arg, "--directory="):
			dirs = c.enter(dirs, strings.TrimPrefix(strings.TrimPrefix(arg, "-C"), "--directory="))
		case arg == "-f" || arg == "--file" || arg == "--makefile":
			given = append(given, value)
			i++
		case strings.HasPrefix(arg, "--file=") || strings.HasPrefix(arg, "--makefile="):
			_, file, _ := strings.Cut(arg, "=")
			given = append(given, file)
		case strings.HasPrefix(arg, "-f"):
			given = append(given, arg[2:])
		case makeAssign.MatchString(arg):
			set = append(set, arg)
		}
	}
	if len(given) > 0 {
		names = given // make reads each file given
	}
	for _, file := range names {
		if standardInput(file) || file == "-" {
			return c.unread(c.shellText, call.Raw, "it comes from the standard input")
		}
		if why := c.files(file, kindMake, set, dirs); why != "" {
			return why
		}
	}
	return ""
}

// command reads "$@", the words of the caller, as the command they are. After
// a shift or set -- it may begin at any of them: at a shell with its script or
// at a script's path.
func (c *callReader) command(call shellcmd.Call) string {
	if !c.shifts {
		return c.asCommand(call, c.params, c.guess)
	}
	for i, arg := range c.params {
		isShell := slices.Contains(shells, filepath.Base(arg)) && i+1 < len(c.params)
		if isShell || strings.ContainsRune(arg, filepath.Separator) && !unknownWord(arg) {
			return c.asCommand(call, c.params[i:], c.guess)
		}
	}
	return ""
}

// asCommand reads words as the command they are.
func (c *callReader) asCommand(call shellcmd.Call, words []string, guess bool) string {
	t := c.shellText
	t.text, t.dirs, t.params, t.guess = quoteWords(words), c.dirsAt(call.Offset), nil, guess
	t.depth++
	return c.readText(t)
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

func (c *callReader) cd(args []string, start, end int) {
	for len(args) > 0 && slices.Contains([]string{"--", "-P", "-L", "-e", "-n"}, args[0]) {
		args = args[1:]
	}
	cd := shellCd{start: start, end: end}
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
// a branch, so the directory before it stays one of them. A command shellcmd
// gives no offset (-1) comes after every cd read so far.
func (c *callReader) dirsAt(offset int) workDirs {
	dirs := c.dirs
	for _, cd := range c.cds {
		switch {
		case offset >= 0 && offset < cd.start, offset >= cd.end:
		case cd.unknown:
			dirs.unknown = true
		default:
			dirs = c.enter(dirs, cd.dir)
		}
	}
	return dirs
}

// enter is dirs after a cd to dir.
func (c *callReader) enter(dirs workDirs, dir string) workDirs {
	if unknownWord(dir) {
		return workDirs{dirs: dirs.dirs, unknown: true}
	}
	to, from := c.place(dir, dirs)
	moved := from.cd(to)
	for _, old := range dirs.dirs {
		if !slices.Contains(moved.dirs, old) {
			moved.dirs = append(moved.dirs, old)
		}
	}
	return moved
}

// pwdMark begins a path under the directories the script was in when it put
// pwd in a variable; a later cd does not change them.
const pwdMark = "@graft-pwd-"

// markPwd is the name of the directories at offset.
func (c *callReader) markPwd(offset int) string {
	dirs := c.dirsAt(offset)
	same := func(d workDirs) bool { return d.unknown == dirs.unknown && slices.Equal(d.dirs, dirs.dirs) }
	at := slices.IndexFunc(c.currentDirs, same)
	if at < 0 {
		at = len(c.currentDirs)
		c.currentDirs = append(c.currentDirs, dirs)
	}
	return pwdMark + strconv.Itoa(at) + "@"
}

// place is path and the directories it begins at: the ones pwdMark names, or
// those of the command.
func (c *callReader) place(path string, dirs workDirs) (string, workDirs) {
	mark, ok := strings.CutPrefix(path, pwdMark)
	if !ok {
		return path, dirs
	}
	number, rest, _ := strings.Cut(mark, "@")
	at, err := strconv.Atoi(number)
	if err != nil || at >= len(c.currentDirs) { //nolint:masked-error-in-or-condition // A name that only looks like the mark is an ordinary path.
		return path, dirs
	}
	return "." + rest, c.currentDirs[at]
}

func (w workDirs) cd(dir string) workDirs {
	moved := workDirs{dirs: slices.Clone(w.dirs), unknown: w.unknown && !filepath.IsAbs(dir), missing: w.missing && !filepath.IsAbs(dir)}
	for _, from := range w.dirs {
		to := dir
		if !filepath.IsAbs(to) {
			to = filepath.Join(from, dir)
		}
		info, err := os.Stat(to)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			moved.missing = true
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
		c.cd([]string{dir}, call.Offset, call.Offset+len(call.Raw))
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
			if at > 0 && at <= len(c.params) && !c.inFunction(offset) && !c.shifts {
				return strings.Trim(c.params[at-1], `"`)
			}
			return ref
		}
		if name == "PWD" {
			return "."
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

// changesParams reports whether a command gives the script other arguments.
func changesParams(call *shellcmd.Call) bool {
	return call.Name == "shift" || call.Name == "set" && slices.ContainsFunc(call.Args, func(arg string) bool {
		return arg == "--" || !strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "+")
	})
}

// variable is the value of name when the text assigns it once, before offset.
func (c *callReader) variable(name string, offset int) (string, bool) {
	all := c.assigns.byName[name]
	if len(all) != 1 {
		return "", false
	}
	a := all[0]
	if a.Unknown {
		only, ok := c.assigns.onlyValue(name)
		if !ok {
			return "", false
		}
		a.Value = only
	}
	if a.Append || a.Tilde != 0 || offset >= 0 && !a.VisibleAt(offset) {
		return "", false
	}
	value, ok := c.assigns.values[name]
	if !ok {
		c.assigns.values[name] = a.Value // a value made of itself ends here
		value = c.assigned(a)
		c.assigns.values[name] = value
	}
	return value, !strings.ContainsAny(value, "$`")
}

// assigned is the value of a with the variables set before it put in. One too
// long for a name or a command is left as it is.
func (c *callReader) assigned(a shellcmd.Assign) string {
	value := a.Value
	if rest, ok := strings.CutPrefix(strings.TrimPrefix(value, `"`), "${PWD}"); ok {
		value = c.markPwd(a.Offset) + strings.TrimSuffix(rest, `"`)
	}
	if strings.Contains(value, "${PWD}") {
		return value
	}
	if filled := c.value(value, a.Offset); len(filled) <= assignedLimit {
		return filled
	}
	return value
}

const assignedLimit = 1 << 12

// shellAssigns are the assignments of a text by name, with what onlyValue
// needs: how often a name stands other than to be expanded, and the assignment
// the text makes on its own level. One pass over the text serves every name.
type shellAssigns struct {
	byName map[string][]shellcmd.Assign
	values map[string]string // worked out so far
	named  map[string]int
	sets   map[string]string
}

var shellWord = regexp.MustCompile(`\w+`)

func newShellAssigns(tree *shellTree, assigns []shellcmd.Assign) shellAssigns {
	text := tree.text
	all := shellAssigns{byName: map[string][]shellcmd.Assign{}, values: map[string]string{}, sets: tree.sets}
	unknown := false
	for _, a := range assigns {
		all.byName[a.Name] = append(all.byName[a.Name], a)
		unknown = unknown || a.Unknown
	}
	if !unknown {
		return all
	}
	all.named = map[string]int{}
	for _, at := range shellWord.FindAllStringIndex(text, -1) {
		word := text[at[0]:at[1]]
		if before := text[:at[0]]; all.byName[word] != nil && !strings.HasSuffix(before, "$") && !strings.HasSuffix(before, "${") {
			all.named[word]++
		}
	}
	return all
}

// onlyValue is the value of a name the text sets once, outside branches and
// functions, and names nowhere else but to expand it. shellcmd takes every
// variable of a text that sources a file or starts a shell for unknown, the
// script's own directory among them; the assignment by itself has the value.
func (s shellAssigns) onlyValue(name string) (string, bool) {
	line := s.sets[name]
	if line == "" || s.named[name] != 1 {
		return "", false
	}
	assigns, err := shellcmd.Assigns(line)
	if err == nil && len(assigns) == 1 && !assigns[0].Unknown {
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
	original := args
	var run shellRun
	var options shellOptions
	for len(args) > 0 && len(args[0]) > 1 && (args[0][0] == '-' || args[0][0] == '+') && args[0] != "--" {
		arg := args[0]
		args = args[1:]
		words, ok := shellArgumentOption(shell, arg, args, &options, &run)
		if arg == "--version" || arg == "--help" {
			return shellRun{}
		}
		if !ok {
			return shellRun{unread: shell + "'s option " + arg + " is not a known one"}
		}
		args = args[min(words, len(args)):]
	}
	if !options.interactive {
		run.rcFile = ""
	}
	if shell == "ksh" || shell == "fish" {
		// The shared option reader misreads ksh's pipefail and fish's script options.
		if len(args) > 0 && (args[0] == "--" || args[0] == "-") {
			args = args[1:]
		}
		options.operands(&run, args)
		return run
	}
	source, index, script := shellcmd.ShellScript(shell, original)
	switch source {
	case shellcmd.ScriptText:
		run.from, run.script, run.params = shellRunsText, script, original[index+1:]
	case shellcmd.ScriptFile:
		run.from, run.script, run.params = shellRunsFile, script, original[index+1:]
	case shellcmd.ScriptStdin:
		run.from, run.params = shellRunsInput, original[index:]
	}
	return run
}

func shellArgumentOption(shell, arg string, args []string, options *shellOptions, run *shellRun) (int, bool) {
	if arg == "--rcfile" || arg == "--init-file" {
		if len(args) > 0 {
			run.rcFile = args[0]
		}
		return 1, true
	}
	if strings.HasPrefix(arg, "--") {
		return 0, slices.Contains(shellLongOptions, arg)
	}
	return options.set(shell, arg)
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
	outside := s.inputs != nil && s.r.Root != "" && outsideTree(s.r.Root, path) != ""
	var data []byte
	var err error
	if outside {
		var why string
		data, why = s.readOther(path, path, true)
		if why != "" {
			return why
		}
		if len(data) > scriptReadLimit || bytes.IndexByte(data, 0) >= 0 {
			return s.name + " cannot inspect the entire outside script " + path
		}
	} else {
		data, err = readHead(path)
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return ""
	case err != nil:
		return s.reason(s.name+": reading "+path+" for what it needs: "+err.Error(), "")
	case bytes.IndexByte(data, 0) >= 0:
		return ""
	}
	text := string(data)
	if kind == kindPath {
		kind = shebangKind(text)
	}
	if why := s.fileText(path, text, kind == kindShell); why != "" {
		return why
	}
	t.file = path
	switch kind {
	case kindOther:
		if why := s.otherInputs(text, t); why != "" {
			return s.reason(why, path)
		}
		return s.words(text, t)
	case kindMake:
		return s.recipes(text, t)
	}
	t.text = s.knownPaths(text, path)
	return s.readText(t)
}

// fileText is why the words of a file alone keep the step here.
func (s *scriptScan) fileText(path, text string, shell bool) string {
	if s.containers {
		return "" // its commands tell which machine runs them
	}
	code := otherComment.ReplaceAllString(text, "$1")
	var why string
	if shell {
		why = s.boundShellText(s.name, text)
	} else {
		why = s.boundWordsOf(s.name, code, code)
	}
	if why == "" {
		return ""
	}
	return s.reason(why, path)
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

var relativeRequire = regexp.MustCompile(`\brequire\s*\(\s*["'](\.\.?/[^"'\n]+)["']\s*\)`)

// words reads the shell commands in the text of another language: the words
// between its brackets, without quotes and commas, as in
// subprocess.run(["bash", "x.sh"]) and system("bash x.sh").
func (s *scriptScan) words(text string, t shellText) string {
	if s.containers {
		return s.otherContainer(text, t.file)
	}
	t.guess = true
	text = otherComment.ReplaceAllString(text, "$1")
	if why := s.ownCommands(text, t); why != "" {
		return why
	}
	// A relative require is resolved by the module, not by the shell
	// working directory used for guessed commands below.
	if t.file != "" {
		for _, m := range relativeRequire.FindAllStringSubmatch(text, -1) {
			path := filepath.Join(filepath.Dir(t.file), m[1])
			if !pathWithin(t.file, s.r.Root) || t.depth >= scriptDepthLimit {
				continue // missing neighbours of outside scripts trigger a local retry
			}
			if file, unread := scriptFile(path); unread != "" {
				return s.unread(t, path, unread)
			} else if !file {
				continue
			}
			if why := s.read(path, kindOther, shellText{dirs: t.dirs, depth: t.depth + 1}); why != "" {
				return why
			}
		}
		text = relativeRequire.ReplaceAllString(text, "")
	}
	for part := range strings.FieldsFuncSeq(text, func(r rune) bool { return strings.ContainsRune(";&|()\n", r) }) {
		for i, command := range otherCommands(part) {
			words := strings.FieldsFunc(command, func(r rune) bool { return strings.ContainsRune(" \t\r\"'`,[]", r) })
			if len(words) > 0 && slices.Contains(ownPrograms, filepath.Base(words[0])) || !slices.ContainsFunc(words, func(word string) bool {
				return slices.Contains(shells, filepath.Base(word)) || i == 0 && strings.ContainsRune(word, filepath.Separator)
			}) {
				continue
			}
			t.text = quoteWords(words)
			if why := s.readText(t); why != "" {
				return why
			}
		}
	}
	return ""
}

// ownCommands is why one of ownPrograms keeps the step here when a text of
// another language starts it: a string that is a shell command with it, or one
// that begins a list or the arguments of a call. Elsewhere its name is a word,
// a key or a directory.
func (s *scriptScan) ownCommands(text string, t shellText) string {
	t.guess = true
	for _, at := range otherLiteral.FindAllStringIndex(text, -1) {
		command := text[at[0]+1 : at[1]-1]
		if !ownWord.MatchString(command) {
			continue
		}
		if !strings.ContainsAny(command, " \t\n") && (!listBegins.MatchString(text[:at[0]]) || !listGoesOn.MatchString(text[at[1]:]) || s.isDir(command, t.dirs)) {
			continue
		}
		t.text = command
		if why := s.readText(t); why != "" {
			return why
		}
	}
	return ""
}

func (s *scriptScan) isDir(name string, dirs workDirs) bool {
	return slices.ContainsFunc(dirs.paths(name), func(path string) bool {
		info, err := os.Stat(path)
		return err == nil && info.IsDir()
	})
}

// inlineCode is the same for the code in an interpreter's arguments and in
// the heredoc it reads.
func (c *callReader) inlineCode(call shellcmd.Call, args []string) string {
	t := c.shellText
	t.dirs = c.dirsAt(call.Offset)
	t.depth++
	for _, redir := range call.Redirs {
		args = append(args, redir.Body)
	}
	for _, code := range args {
		if plain, ok := unquoted(code); ok {
			code = plain
		}
		if why := c.ownCommands(otherComment.ReplaceAllString(code, "$1"), t); why != "" {
			return why
		}
	}
	return ""
}

var (
	// otherComment is a comment of a language that is no shell's: # as there, or
	// a line that begins with //.
	otherComment = regexp.MustCompile(`(?m)(^|\s)#.*$|^\s*//.*$`)
	// otherLiteral is a string of one line, or one in triple quotes or in `.
	otherLiteral = regexp.MustCompile(`(?s)""".*?"""|'''.*?'''|"(?:[^"\\\n]|\\.)*"|'(?:[^'\\\n]|\\.)*'|` + "`[^`]*`")
	ownWord      = regexp.MustCompile(`\b(?:` + strings.Join(ownPrograms, "|") + `)\b`)
	listBegins   = regexp.MustCompile(`(?:^|[^\w\])"'])\[\s*$|\(\s*$`)
	listGoesOn   = regexp.MustCompile(`^\s*[,\]]`)

	// otherString is a string literal of several words.
	otherString = regexp.MustCompile(`"[^"\s]+\s[^"]*"|'[^'\s]+\s[^']*'`)
	// otherList is where a list or the arguments of a call without brackets
	// begin with a shell: cmd = ["bash", system "bash",
	otherList = regexp.MustCompile(`(?:[\[=:>{]\s*|^[\w.$@\s]*\s)(["'](?:[^"'\s]*/)?(?:bash|dash|zsh|ksh|sh)["'])`)
)

// otherCommands are the parts of a text of another language that may be one
// command: the text itself, its string literals and its lists.
func otherCommands(text string) []string {
	commands := append([]string{text}, otherString.FindAllString(text, -1)...)
	for _, at := range otherList.FindAllStringSubmatchIndex(text, -1) {
		commands = append(commands, text[at[2]:])
	}
	return commands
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
		// readlink -f and realpath follow a link to the script; dirname "$0"
		// stays beside it.
		real := path
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			real = resolved
		}
		text = selfPath.ReplaceAllLiteralString(text, real)
		text = selfDir.ReplaceAllLiteralString(text, filepath.Dir(path))
	}
	text = treeRoot.ReplaceAllLiteralString(text, s.r.Root)
	text = currentDir.ReplaceAllLiteralString(text, "${PWD}")
	text = dirOfPath.ReplaceAllStringFunc(text, func(m string) string { return filepath.Dir(dirOfPath.FindStringSubmatch(m)[1]) })
	return cdAndPwd.ReplaceAllStringFunc(text, func(m string) string {
		dir := cdAndPwd.FindStringSubmatch(m)[1]
		if !filepath.IsAbs(dir) {
			return m
		}
		return filepath.Clean(dir)
	})
}
