package tasks

import (
	"errors"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/graft/v2/internal/envs"
	"mvdan.cc/sh/v3/syntax"
)

// An address of sed, a pattern of awk, /word/, and one of grep, /word, look as
// an absolute path does, and name no file. They are taken out of the text the
// paths are looked for in; all else of such a program, the file of sed's w or
// the strings of awk, counts as before, and so does a program graft does not
// read to its place.

// commandWord is a word of a command: known when text is what the command gets.
// offsets are where its bytes and its end stand in the source, nil when the two
// are the same.
type commandWord struct {
	text    string
	known   bool
	offsets []int
}

// inSource is the offset in the source of the word for one in its text.
func (w commandWord) inSource(at int) int {
	if w.offsets == nil {
		return at
	}
	return w.offsets[at]
}

// wordSpan is a part of one of the words.
type wordSpan struct{ word, start, end int }

// textProgram is a program whose argument is a text with addresses: its
// one-letter options, those of them whose rest is a suffix, the long options
// that take no other word, and the reader of that text.
type textProgram struct {
	flags, takes, program, suffix string
	long                          *regexp.Regexp
	addresses                     func(string) [][2]int
}

var (
	sedProgram  = textProgram{flags: "nrEsuz", takes: "fl", program: "e", suffix: "i", addresses: sedAddresses}
	awkProgram  = textProgram{takes: "Fvf", addresses: awkPatterns}
	grepProgram = textProgram{flags: "EFGPivwxyzcLloqsbHhnTZarRIUu0123456789", takes: "fmABCdD", program: "e", long: searchOption, addresses: wholeText}
	rgProgram   = textProgram{flags: "abcFHhIiLlNnoPpqSsUuvwxz0.", takes: "fmABCdgGjMrtTE", program: "e", long: searchOption, addresses: wholeText}

	textPrograms = map[string]textProgram{
		"sed": sedProgram, "awk": awkProgram, "gawk": awkProgram, "mawk": awkProgram,
		"grep": grepProgram, "egrep": grepProgram, "fgrep": grepProgram, "rg": rgProgram,
	}

	namesTextProgram = regexp.MustCompile(`\b(?:sed|[gm]?awk|[ef]?grep|rg)\b`)

	// searchOption is a long option of grep or rg that leaves the next word
	// alone and gives no pattern.
	searchOption = regexp.MustCompile(`^--(?:(?:include|exclude|exclude-dir|glob|iglob|type|type-not|colou?r|max-count|max-depth|(?:after-|before-)?context|binary-files|directories|label)=` +
		`|(?:colou?r|quiet|silent|count|text|hidden|no-ignore|no-heading|no-messages|recursive|ignore-case|invert-match|only-matching|extended-regexp|fixed-strings|perl-regexp|word-regexp|line-regexp|line-number|line-buffered|(?:no|with)-filename|files-with(?:out)?-match(?:es)?|null|null-data)$)`)

	// continuedPath is a / right after a quote or an expansion, as in
	// "$d"/x: what follows goes on with that word, and is no path by itself.
	continuedPath = regexp.MustCompile("[\"'})`]/")
)

// commandAddresses are the addresses in the words after a command's program.
func commandAddresses(program string, words []commandWord) []wordSpan {
	if slices.Contains(shells, program) {
		return shellAddresses(program, words)
	}
	text, ok := textPrograms[program]
	if !ok {
		return nil
	}
	var spans []wordSpan
	for _, at := range text.programs(words) {
		for _, span := range text.addresses(words[at.word].text[at.start:]) {
			spans = append(spans, wordSpan{word: at.word, start: at.start + span[0], end: at.start + span[1]})
		}
	}
	return spans
}

// shellAddresses are those in the text of sh -c.
func shellAddresses(shell string, words []commandWord) []wordSpan {
	args := make([]string, len(words))
	for i, word := range words {
		args[i] = word.text
	}
	run := readShellArgs(shell, args)
	at := len(words) - len(run.params) - 1
	if run.from != shellRunsText || slices.ContainsFunc(words[:at+1], func(w commandWord) bool { return !w.known }) {
		return nil
	}
	var spans []wordSpan
	for _, span := range textAddresses(words[at].text) {
		spans = append(spans, wordSpan{word: at, start: span[0], end: span[1]})
	}
	return spans
}

// programs are where the texts of the program begin, as far as the words and
// the options before them leave no doubt which word is one.
func (p textProgram) programs(words []commandWord) []wordSpan {
	var programs []wordSpan
	given := false // by -e or -f: the words that are no options are files then
	for i := 0; i < len(words); i++ {
		word := words[i]
		if p.leavesNext(word.text) && (word.known || !strings.ContainsAny(word.text, "$`")) {
			continue // a pattern of files in it gives only words that begin so too
		}
		if !word.known {
			return programs
		}
		if len(word.text) < 2 || word.text[0] != '-' || word.text == "--" {
			if word.text == "--" {
				i++
			}
			// sed takes an option after its files too, and -e or -f there makes
			// a file of this word.
			if given || i >= len(words) || slices.ContainsFunc(words[i+1:], p.namesProgram) {
				return programs
			}
			return append(programs, wordSpan{word: i})
		}
		letter, at := p.option(word.text)
		if letter == 0 {
			continue
		}
		isProgram := strings.IndexByte(p.program, letter) >= 0
		if !isProgram && strings.IndexByte(p.takes, letter) < 0 {
			return programs // an option graft does not know
		}
		given = given || isProgram || letter == 'f'
		if at == len(word.text) {
			i, at = i+1, 0
		}
		if isProgram && i < len(words) && words[i].known {
			programs = append(programs, wordSpan{word: i, start: at})
		}
	}
	return programs
}

// leavesNext reports whether a word is a long option known to take no other.
func (p textProgram) leavesNext(word string) bool {
	return p.long != nil && p.long.MatchString(word)
}

// namesProgram reports whether a word may be -e or -f, also among other letters.
func (p textProgram) namesProgram(word commandWord) bool {
	return strings.HasPrefix(word.text, "-") && strings.ContainsAny(word.text, "ef") && !p.leavesNext(word.text)
}

// option is the first letter of an option that is no plain flag, and where its
// value begins: the rest of the word, or the next one. It is 0 when there is
// none.
func (p textProgram) option(word string) (letter byte, value int) {
	for i := 1; i < len(word); i++ {
		if strings.IndexByte(p.suffix, word[i]) >= 0 {
			return 0, 0 // the rest is the suffix sed -i gives a copy
		}
		if strings.IndexByte(p.flags, word[i]) < 0 {
			return word[i], i + 1
		}
	}
	return 0, 0
}

// wholeText is the pattern of grep: all of it is a regex.
func wholeText(pattern string) [][2]int { return [][2]int{{0, len(pattern)}} }

// sedAddresses are the regexes before the commands of a sed program, up to a
// command whose rest is a text or a file's name.
func sedAddresses(program string) [][2]int {
	var found [][2]int
	for i := 0; i < len(program); {
		c := program[i]
		switch {
		case c == '/', c == '\\' && i+1 < len(program):
			start := i
			if c == '\\' {
				i++
			}
			end := regexEnd(program, i+1, program[i], true)
			if end < 0 {
				return nil
			}
			found = append(found, [2]int{start, end})
			for i = end; i < len(program) && strings.IndexByte("IM", program[i]) >= 0; {
				i++
			}
		case strings.IndexByte(" \t\n;{}!,$+~0123456789=dDgGhHnNpPxzFqQlL", c) >= 0:
			i++
		case strings.IndexByte(":btT", c) >= 0:
			for i < len(program) && strings.IndexByte("\n;", program[i]) < 0 {
				i++
			}
		case c == 's' || c == 'y':
			if i = substitutionEnd(program, i); i < 0 {
				return nil
			}
			if i < len(program) && strings.IndexByte("we", program[i]) >= 0 {
				return beforeText(program, i, found)
			}
		default:
			return beforeText(program, i, found)
		}
	}
	return found
}

// substitutionEnd is the offset after the texts and the flags of the s or y at
// offset i, up to the flags e and w; -1 when a text has no end.
func substitutionEnd(program string, i int) int {
	if i+1 == len(program) {
		return -1
	}
	end := regexEnd(program, i+2, program[i+1], program[i] == 's')
	if end >= 0 {
		end = regexEnd(program, end, program[i+1], false)
	}
	for end >= 0 && end < len(program) && strings.IndexByte("gpiImM0123456789", program[end]) >= 0 {
		end++
	}
	return end
}

// gluedFile is a command of sed right before a path: no path graft sees, but for
// an address before it, as in /x/w/tmp/y.
var gluedFile = regexp.MustCompile(`[rRwWe]/`)

// beforeText is found when the command at offset i is one graft knows, and no
// file it or one after it names would go unseen without the addresses.
func beforeText(program string, i int, found [][2]int) [][2]int {
	if strings.IndexByte("aicrRwWe", program[i]) < 0 || gluedFile.MatchString(program[i:]) {
		return nil
	}
	return found
}

// awkOperand is awk text up to a / that begins a regex: one at the beginning or
// after a sign that wants a value. After a value / divides. Strings are passed
// over whole.
var awkOperand = regexp.MustCompile(`^(?:(?:[^/"#\\]|"(?:\\.|[^"\\])*")*[~!&|,(;{}=\n])?\s*/`)

// awkPatterns are the regexes of an awk program, up to the first place graft
// cannot tell.
func awkPatterns(program string) [][2]int {
	var found [][2]int
	for i := 0; ; {
		before := awkOperand.FindString(program[i:])
		if before == "" || i > 0 && strings.TrimSpace(before) == "/" {
			return found
		}
		start := i + len(before) - 1
		if i = regexEnd(program, start+1, '/', true); i < 0 {
			return found
		}
		found = append(found, [2]int{start, i})
	}
}

// bracket is a set of a regex: [^]/[:space:]].
var bracket = regexp.MustCompile(`^\[\^?\]?(?:\[:\w+:\]|[^\]])*\]`)

// regexEnd is the offset after the delimiter that ends the text begun at from,
// -1 when there is none or, in a regex with brackets, one stands in them: what
// it means there differs.
func regexEnd(text string, from int, delimiter byte, brackets bool) int {
	for i := from; i < len(text); i++ {
		switch c := text[i]; {
		case c == '\\':
			i++
		case c == delimiter:
			return i + 1
		case c == '\n' && brackets:
			return -1
		case c == '[' && brackets:
			set := bracket.FindString(text[i:])
			if set == "" || strings.IndexByte(set, delimiter) >= 0 {
				return -1
			}
			i += len(set) - 1
		}
	}
	return -1
}

// withoutAddresses is shell text with a space for each address.
func withoutAddresses(text string) string {
	return replaceSpans(text, textAddresses(text), " ")
}

// textAddresses are the addresses in the commands of shell text, and the
// words that go on after a quote or an expansion with a /.
func textAddresses(text string) [][2]int {
	named, continued := namesTextProgram.MatchString(text), continuedPath.MatchString(text)
	if !named && !continued {
		return nil
	}
	tree, err := parseShell(text)
	if err != nil { //nolint:silent-error-handling // readText names the error; every path of the text counts then.
		return nil
	}
	var spans [][2]int
	if continued {
		spans = continuedPaths(tree)
	}
	if !named {
		return spans
	}
	programs := programOffsets(text)
	var calls []*syntax.CallExpr
	syntax.Walk(tree.file, func(node syntax.Node) bool {
		switch node := node.(type) {
		case *syntax.FuncDecl:
			// The text may give the name of a program a meaning of its own.
			if node.Name != nil {
				maps.DeleteFunc(programs, func(_ int, program string) bool { return program == node.Name.Value })
			}
		case *syntax.CallExpr:
			calls = append(calls, node)
		}
		return true
	})
	for _, call := range calls {
		words, starts := make([]commandWord, len(call.Args)), make([]int, len(call.Args))
		for i, arg := range call.Args {
			words[i], starts[i] = tree.commandWord(arg)
		}
		for i, arg := range call.Args {
			if program := programs[offsetOf(arg)]; program == filepath.Base(words[i].text) {
				for _, span := range commandAddresses(program, words[i+1:]) {
					at, word := starts[i+1+span.word], words[i+1+span.word]
					spans = append(spans, [2]int{at + word.inSource(span.start), at + word.inSource(span.end)})
				}
			}
		}
	}
	return spans
}

// continuedPaths are the parts of words that begin with a / after a quoted
// part or an expansion, as /* in "${TMPDIR:-/tmp}"/*. A quoted path before it
// still counts.
func continuedPaths(tree *shellTree) [][2]int {
	var spans [][2]int
	syntax.Walk(tree.file, func(node syntax.Node) bool {
		word, ok := node.(*syntax.Word)
		if !ok {
			return true
		}
		for i, part := range word.Parts {
			// The parser gives one part for what follows a part of another kind.
			if lit, ok := part.(*syntax.Lit); ok && i > 0 && strings.HasPrefix(lit.Value, "/") {
				spans = append(spans, [2]int{offsetOf(lit), int(lit.End().Offset())})
			}
		}
		return true
	})
	return spans
}

// commandWord is a word of the text and where its value begins there. Known is
// a word of one part with no expansion.
func (t *shellTree) commandWord(word *syntax.Word) (commandWord, int) {
	at, source := offsetOf(word), t.source(word)
	if len(word.Parts) == 1 {
		switch part := word.Parts[0].(type) {
		case *syntax.Lit:
			return commandWord{text: source, known: !strings.ContainsAny(source, `\*?[{~`)}, at
		case *syntax.SglQuoted:
			if !part.Dollar {
				return commandWord{text: part.Value, known: true}, at + 1
			}
		case *syntax.DblQuoted:
			if !part.Dollar && !slices.ContainsFunc(part.Parts, func(p syntax.WordPart) bool { _, text := p.(*syntax.Lit); return !text }) {
				return doubleQuoted(source[1 : len(source)-1]), at + 1
			}
		}
	}
	return commandWord{text: source}, at
}

// doubleQuoted is the word of the source between double quotes, which has no
// expansion: a $ in it is a plain one.
func doubleQuoted(source string) commandWord {
	if !strings.Contains(source, `\`) {
		return commandWord{text: source, known: true}
	}
	var text []byte
	var offsets []int
	for i := 0; i < len(source); i++ {
		at := i
		if source[i] == '\\' && i+1 < len(source) && strings.IndexByte("$`\"\\\n", source[i+1]) >= 0 {
			i++
			if source[i] == '\n' {
				continue // the line goes on
			}
		}
		text, offsets = append(text, source[i]), append(offsets, at)
	}
	return commandWord{text: string(text), known: true, offsets: append(offsets, len(source))}
}

// programOffsets are the programs of the commands of shell text by where their
// names begin, also after a wrapper.
func programOffsets(text string) map[int]string {
	calls, err := shellcmd.Calls(text)
	var nested *shellcmd.NestedError
	if err != nil && !errors.As(err, &nested) {
		return nil
	}
	programs := map[int]string{}
	for i := range calls {
		programs[calls[i].Offset] = calls[i].Name
	}
	return programs
}

// argvWithoutAddresses are the words of a step with a space for each address.
func argvWithoutAddresses(argv []string) []string {
	if !slices.ContainsFunc(argv, func(arg string) bool { return namesTextProgram.MatchString(arg) || continuedPath.MatchString(arg) }) {
		return argv
	}
	programs := programOffsets(envs.QuoteArgs(argv))
	words := make([]commandWord, len(argv))
	for i, arg := range argv {
		words[i] = commandWord{text: arg, known: true}
	}
	spans := make([][][2]int, len(argv))
	offset := 0
	for i, arg := range argv {
		if program := programs[offset]; program == filepath.Base(arg) {
			for _, span := range commandAddresses(program, words[i+1:]) {
				spans[i+1+span.word] = append(spans[i+1+span.word], [2]int{span.start, span.end})
			}
		}
		offset += len(shellcmd.Quote(arg)) + 1
	}
	code := make([]string, len(argv))
	for i, arg := range argv {
		code[i] = replaceSpans(arg, spans[i], " ")
	}
	return code
}
