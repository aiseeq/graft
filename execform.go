package main

import (
	"path/filepath"
	"regexp"
	"strings"
)

// execForm names the command of graft exec for its history: the program and
// its first subcommand word, if the word after the program is one. A flag
// ends the form, so the values of flags (a test pattern, a tag, an output
// file) never split one command into many forms. For sh -c and bash -c the
// form comes from the first segment of the script that does work. The class
// and the form are the same name: the design's class is the program and its
// subcommand, and the form adds nothing beyond it.
func execForm(argv []string) (class, form string) {
	words := execWords(argv, 0)
	if len(words) == 0 {
		return "", ""
	}
	parts := []string{filepath.Base(words[0])}
	if len(words) > 1 && subcommandWord.MatchString(words[1]) {
		parts = append(parts, words[1])
	}
	form = strings.Join(parts, " ")
	return form, form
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
	words := stripCommandPrefixes(argv)
	if len(words) == 0 {
		return nil
	}
	script, ok := shellScript(words)
	if !ok || depth >= shellScriptDepth {
		return stripExecLaunchers(words)
	}
	for _, segment := range shellSegments(script) {
		segment = stripCommandPrefixes(segment)
		if len(segment) == 0 || shellSetup[segment[0]] {
			continue
		}
		if words := execWords(segment, depth+1); len(words) > 0 {
			return words
		}
	}
	return []string{"sh"}
}

// shellSetup are the commands of a script segment that prepare the shell and
// do no work of their own.
var shellSetup = map[string]bool{"cd": true, "set": true, "unset": true, "export": true, "true": true, ":": true}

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
// duration, nice and ionice with their options.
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
