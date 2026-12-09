package main

import (
	"path/filepath"
	"regexp"
	"strings"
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
// segment of the script that does work.
func execForm(argv []string) (class, form string) {
	words := execWords(argv, 0)
	if len(words) == 0 {
		return "", ""
	}
	program := filepath.Base(words[0])
	words = dropGoChdir(program, words)
	classWords := []string{program}
	if len(words) > 1 && subcommandWord.MatchString(words[1]) {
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
	if program != "go" || len(words) < 2 {
		return words
	}
	switch {
	case words[1] == "-C" && len(words) > 2:
		return append([]string{words[0]}, words[3:]...)
	case strings.HasPrefix(words[1], "-C="):
		return append([]string{words[0]}, words[2:]...)
	}
	return words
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

// shellScriptDepth bounds sh -c nested in sh -c.
const shellScriptDepth = 4

// execWords is the command that does the work: prefixes such as env,
// timeout and nice taken off, launchers such as npx too, and for a shell
// script the first segment that is not shell setup. A script with nothing
// else is sh.
func execWords(argv []string, depth int) []string {
	if len(argv) >= 2 && filepath.Base(argv[0]) == "command" && argv[1] == "-v" {
		return []string{"command", "-v"}
	}
	words := stripCommandPrefixes(argv)
	if len(words) == 0 {
		return nil
	}
	script, ok := shellScript(words)
	if !ok || depth >= shellScriptDepth {
		return stripExecLaunchers(words)
	}
	args := shellPositionals(words)
	script = expandShellPositionals(script, args)
	var first []string
	preferRunner := false
	for _, segment := range shellSegments(script) {
		segment = stripCommandPrefixes(dropRedirections(segment))
		for len(segment) > 1 && shellSetup[segment[0]] && (segment[0] == "then" || segment[0] == "else" || segment[0] == "do") {
			segment = segment[1:]
		}
		if len(segment) == 0 || shellSetup[segment[0]] {
			continue
		}
		if command := execWords(segment, depth+1); len(command) > 0 {
			if first == nil {
				first = command
				preferRunner = filepath.Base(command[0]) == "printf"
			}
			if preferRunner && knownRunner(command) {
				return command
			}
		}
	}
	if first != nil {
		return first
	}
	return []string{"sh"}
}

func shellPositionals(words []string) []string {
	_, ok := shellScript(words)
	if !ok {
		return nil
	}
	i := 1
	for ; i < len(words); i++ {
		w := words[i]
		if w == "--" || w == "-" || !strings.HasPrefix(w, "-") && !strings.HasPrefix(w, "+") {
			break
		}
		if strings.ContainsRune(w[1:], 'c') {
			break
		}
	}
	i++ // script
	if i >= len(words) {
		return nil
	}
	i++ // shell's $0
	if i < len(words) {
		i++
	}
	return words[i:]
}

var shellPositionalRE = regexp.MustCompile(`\$([1-9][0-9]*)`)

func expandShellPositionals(script string, args []string) string {
	return shellPositionalRE.ReplaceAllStringFunc(script, func(ref string) string {
		n, ok := shellPositionalIndex(ref)
		if !ok {
			return ref
		}
		if n > 0 && n <= len(args) {
			return args[n-1]
		}
		return ref
	})
}

func shellPositionalIndex(ref string) (int, bool) {
	const maxInt = int(^uint(0) >> 1)
	n := 0
	for _, digit := range ref[1:] {
		d := int(digit - '0')
		if d < 0 || d > 9 || n > (maxInt-d)/10 {
			return 0, false
		}
		n = n*10 + d
	}
	return n, true
}

func knownRunner(words []string) bool {
	if len(words) == 0 {
		return false
	}
	program := filepath.Base(words[0])
	words = dropGoChdir(program, words)
	return program == "jest" || program == "go" && len(words) > 1 && strings.Contains(" test build vet ", " "+words[1]+" ") || program == "playwright" && len(words) > 1 && words[1] == "test"
}

// redirection is a shell redirection word: its operator, with the target
// attached (>out, 2>&1) or in the next word (> out).
var redirection = regexp.MustCompile(`^[0-9]*(&>>?|>>?&?|<<?&?|<>)`)

// dropRedirections takes the redirections out of a segment's words, so that
// 2>&1 or > log does not split one command into two forms.
func dropRedirections(words []string) []string {
	kept := make([]string, 0, len(words))
	for i := 0; i < len(words); i++ {
		operator := redirection.FindString(words[i])
		if operator == "" {
			kept = append(kept, words[i])
			continue
		}
		if operator == words[i] {
			i++
		}
	}
	return kept
}

// shellSetup are the commands of a script segment that prepare the shell and
// do no work of their own.
var shellSetup = map[string]bool{"cd": true, "set": true, "unset": true, "export": true, "true": true, ":": true, "if": true, "then": true, "elif": true, "else": true, "fi": true, "for": true, "while": true, "do": true, "done": true}

// shellScript returns the script of sh -c or bash -c, with the shell's own
// options before it (-e, -l, -o pipefail, --login) taken off.
func shellScript(words []string) (string, bool) {
	if shell := filepath.Base(words[0]); shell != "sh" && shell != "bash" {
		return "", false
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
		return "", false
	}
	return words[i], true
}

// shellSegments splits a script into the words of its simple commands, at
// ;, &&, ||, | and newlines, with quotes and backslashes resolved. A
// redirection such as 2>&1 stays a word; a comment is dropped.
func shellSegments(script string) [][]string {
	l := shellLexer{rs: []rune(script)}
	for ; l.i < len(l.rs); l.i++ {
		l.step()
	}
	l.endSegment()
	return l.segments
}

// shellLexer is the state of shellSegments: the script, the position, and
// the word and segment being built.
type shellLexer struct {
	rs       []rune
	i        int
	segments [][]string
	words    []string
	word     strings.Builder
	inWord   bool
}

// step reads the rune at l.i, and the runes of a quote or escape it starts.
func (l *shellLexer) step() {
	c := l.rs[l.i]
	switch {
	case c == '\\' && l.i+1 < len(l.rs):
		l.i++
		if l.rs[l.i] != '\n' {
			l.add(l.rs[l.i])
		}
	case c == '\'':
		l.inWord = true
		for l.i++; l.i < len(l.rs) && l.rs[l.i] != '\''; l.i++ {
			l.word.WriteRune(l.rs[l.i])
		}
	case c == '"':
		l.doubleQuoted()
	case c == ' ' || c == '\t':
		l.endWord()
	case c == '\n' || c == ';' || c == '|':
		l.endSegment()
	case c == '&':
		l.ampersand()
	case c == '#' && !l.inWord:
		for l.i+1 < len(l.rs) && l.rs[l.i+1] != '\n' {
			l.i++
		}
	default:
		l.add(c)
	}
}

func (l *shellLexer) add(c rune) {
	l.word.WriteRune(c)
	l.inWord = true
}

// doubleQuoted reads a "…" string, where a backslash escapes only ", \, $
// and a backquote.
func (l *shellLexer) doubleQuoted() {
	l.inWord = true
	for l.i++; l.i < len(l.rs) && l.rs[l.i] != '"'; l.i++ {
		if l.rs[l.i] == '\\' && l.i+1 < len(l.rs) && strings.ContainsRune("\"\\$`", l.rs[l.i+1]) {
			l.i++
		}
		l.word.WriteRune(l.rs[l.i])
	}
}

// ampersand ends the segment at && and &, but keeps the & of a redirection
// such as 2>&1 or &>file in its word.
func (l *shellLexer) ampersand() {
	current := l.word.String()
	if strings.HasSuffix(current, ">") || strings.HasSuffix(current, "<") || l.i+1 < len(l.rs) && l.rs[l.i+1] == '>' {
		l.add('&')
		return
	}
	l.endSegment()
}

func (l *shellLexer) endWord() {
	if l.inWord {
		l.words = append(l.words, l.word.String())
		l.word.Reset()
		l.inWord = false
	}
}

func (l *shellLexer) endSegment() {
	l.endWord()
	if len(l.words) > 0 {
		l.segments = append(l.segments, l.words)
	}
	l.words = nil
}

// stripCommandPrefixes takes off what only starts the command: variable
// assignments, env with its options and assignments, exec, timeout with its
// duration, nice and ionice with their options, time, command, stdbuf and
// nohup.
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
		case "nohup":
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
		if takesValue[option] && len(words) > 0 {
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
