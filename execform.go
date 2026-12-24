package main

import (
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/proc"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/userconfig"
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
	return execFormPick(execWordCandidates(argv, 0), nil)
}

// execFormWithHistory selects a command hidden in a shell wrapper when its
// class has already proved heavy on this machine. Known runners keep priority.
func execFormWithHistory(argv []string) (class, form string) {
	rowsByClass := map[string]bool{}
	limit := userconfig.DefaultLimits.Light.Seconds()
	if user, _, err := userconfig.Load(); err == nil {
		limit = user.Limits.Light.Seconds()
	}
	if path, err := stats.Path(); err == nil {
		for _, candidate := range execWordCandidates(argv, 0) {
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
	return execFormPick(execWordCandidates(argv, 0), rowsByClass)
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

// shellScriptDepth bounds sh -c nested in sh -c.
const shellScriptDepth = 4

// execWordCandidates returns executable commands in shell order, with
// prefixes and no-op setup commands removed. Class selection prefers a
// known runner or a class with heavy history from this list.
func execWordCandidates(argv []string, depth int) [][]string {
	if commandV(argv) {
		return nil
	}
	words := stripCommandPrefixes(argv)
	if len(words) == 0 {
		return nil
	}
	if commandV(words) || isExecNoop(words) {
		return nil
	}
	script, ok := shellScript(words)
	if !ok || depth >= shellScriptDepth {
		return [][]string{stripExecLaunchers(words)}
	}
	args := shellPositionals(words)
	script = expandShellPositionals(script, args)
	var candidates [][]string
	for _, segment := range shellSegments(script) {
		segment = dropRedirections(segment)
		if len(segment) > 0 && segment[0] == "for" {
			continue
		}
		for len(segment) > 0 && shellControl[segment[0]] {
			segment = segment[1:]
		}
		if len(segment) > 0 && segment[0] == "shift" {
			args = args[min(shiftCount(segment), len(args)):]
			continue
		}
		if len(segment) == 0 || shellSetup[segment[0]] || isExecNoop(segment) {
			continue
		}
		// A script that runs its arguments is a wrapper: the work is theirs.
		if command := stripCommandPrefixes(segment); len(args) > 0 && len(command) > 0 && command[0] == "$@" {
			return execWordCandidates(slices.Concat(args, command[1:]), depth+1)
		}
		for _, command := range execWordCandidates(segment, depth+1) {
			if len(command) > 0 {
				candidates = append(candidates, command)
			}
		}
	}
	if len(candidates) > 0 {
		return candidates
	}
	return [][]string{{"sh"}}
}

// shiftCount is how many arguments the words of a shift take off.
func shiftCount(words []string) int {
	if len(words) > 1 {
		if n, err := strconv.Atoi(words[1]); err == nil && n >= 0 {
			return n
		}
	}
	return 1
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

func noSubcommandClass(program string) bool {
	return program == "jest"
}

func commandV(words []string) bool {
	return len(words) >= 2 && filepath.Base(words[0]) == "command" && words[1] == "-v"
}

func isExecNoop(words []string) bool {
	if len(words) == 0 {
		return true
	}
	switch filepath.Base(words[0]) {
	case "echo", "printf", "date", "true", "false", ":", "exit", "command", "test", "[", "which", "type", "read":
		return true
	}
	return false
}

var shellControl = map[string]bool{"if": true, "then": true, "elif": true, "else": true, "fi": true, "while": true, "until": true, "for": true, "do": true, "done": true, "!": true}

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
var shellSetup = map[string]bool{"cd": true, "set": true, "unset": true, "export": true}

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
