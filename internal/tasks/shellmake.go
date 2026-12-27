package tasks

import (
	"errors"
	"io/fs"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/aiseeq/akit/v2/shellcmd"
)

// makeText is a Makefile as far as the shell commands in it go: every value a
// name is given anywhere in the text, conditionals not decided, and the
// recipes, whose commands make hands to the shell.
type makeText struct {
	vars     map[string][]string
	fixed    map[string]bool // set on make's command line
	defines  []string        // names of define
	recipes  []makeRecipe
	oneShell bool
	prefix   byte
	foreign  []string               // arguments of functions graft does not work out
	left     int                    // how many more references it works out
	fromEnv  func(name string) bool // the environment may give the name, which ?= then keeps
}

type makeRecipe struct {
	auto  map[string][]string // $@, $< and $^
	lines []string
}

// makeExpandLimit bounds the texts one recipe line may become and how deep
// variables lead to each other, makeReferences the references worked out in
// one Makefile; past them a variable stays unknown.
const (
	makeExpandLimit = 16
	makeReferences  = 1 << 14
)

const makeUnknown = "${MAKE_FUNCTION}"

var makeConditionals = []string{"ifeq", "ifneq", "ifdef", "ifndef", "else", "endif"}

var (
	makeContinued = regexp.MustCompile(`\\\r?\n\t?`)
	makeComment   = regexp.MustCompile(`(?m)^[ ]*#.*$`)
	makeAssign    = regexp.MustCompile(`^(?:(?:export|override|private)\s+)*([^\s:=+?!;#]+)\s*(\?|\+|!|:{1,3})?=\s*(.*)$`)
	makeInclude   = regexp.MustCompile(`(?m)^ *(?:-include|sinclude|include)[ \t]+([^\n#]+)$`)
	makeShell     = regexp.MustCompile(`\$[({]shell\s`)
	shellName     = regexp.MustCompile(`^[A-Za-z_]\w*$`)
)

// recipes reads the commands of a Makefile: its recipes, after a tab or after
// the ; of a rule, with the variables and the defines of the text put in, and
// what $(shell ...) runs. t.params are the variables of make's command line.
func (s *scriptScan) recipes(text string, t shellText) string {
	text, why := s.included(text, t, map[string]bool{t.file: true})
	if why != "" {
		return why
	}
	m := &makeText{prefix: '\t', left: makeReferences, fixed: map[string]bool{},
		vars: map[string][]string{"MAKE": {"make"}, "CURDIR": {"$${PWD}"}, "PWD": {"$${PWD}"}}}
	for _, param := range t.params {
		if a := makeAssign.FindStringSubmatch(param); a != nil {
			m.vars[a[1]], m.fixed[a[1]] = []string{strings.ReplaceAll(a[3], "$", "$$")}, true
		}
	}
	t.params = nil
	if len(s.r.Config.GoRun.Remote) > 0 {
		m.fromEnv = func(name string) bool {
			if _, set := s.env[name]; set {
				return true
			}
			assigned := regexp.MustCompile(`(?:^|[\s'"])` + regexp.QuoteMeta(name) + `=`)
			return slices.ContainsFunc(s.texts, func(t shellText) bool { return assigned.MatchString(t.text) })
		}
		// Any variable of the text may reach the program: a line of its own
		// may export it, or all of them.
		s.texts = append(s.texts, shellText{text: makeComment.ReplaceAllString(text, ""), dirs: t.dirs})
	}
	text = makeComment.ReplaceAllString(makeContinued.ReplaceAllString(text, " "), "")
	m.parse(text)
	for _, recipe := range m.recipes {
		lines := recipe.lines
		if m.oneShell {
			lines = []string{strings.Join(lines, "\n")}
		}
		for _, line := range lines {
			if why := s.recipe(m.expand(line, recipe.auto, 0), t, m.oneShell); why != "" {
				return why
			}
		}
	}
	for _, at := range makeShell.FindAllStringIndex(text, -1) {
		command := text[at[1]:]
		command = command[:scanMake(command, closerOf(text[at[0]+1]))]
		if why := s.recipe(m.expand(command, nil, 0), t, false); why != "" {
			return why
		}
	}
	return s.makeTemplates(m, t)
}

// makeTemplates reads what may be no command at all: a define, which a recipe
// may never name, and the arguments of functions.
func (s *scriptScan) makeTemplates(m *makeText, t shellText) string {
	t.guess = true
	for _, name := range m.defines {
		if why := s.recipe(m.expand("$("+name+")", nil, 0), t, false); why != "" {
			return why
		}
	}
	for _, text := range m.foreign {
		if why := s.words(text, t); why != "" {
			return why
		}
	}
	return ""
}

// recipe reads the shell texts a recipe line may become, whole as one script.
// A line the parser refuses is read by its words.
func (s *scriptScan) recipe(texts []string, t shellText, whole bool) string {
	for _, text := range texts {
		lines := []string{text}
		if !whole {
			lines = strings.Split(text, "\n")
		}
		for _, line := range lines {
			t.text = s.knownPaths(strings.TrimLeft(line, "@+- \t"), "")
			read := s.readText
			if _, err := shellcmd.Scopes(t.text); err != nil { //nolint:silent-error-handling // The words of a line the parser refuses are read instead.
				read = func(t shellText) string { return s.words(t.text, t) }
			}
			if why := read(t); why != "" {
				return why
			}
		}
	}
	return ""
}

// included puts the files a Makefile includes by a plain name in its text.
// One a variable or a function names is let go: mostly dependencies the build
// writes. A file is read once, by the first line that includes it.
func (s *scriptScan) included(text string, t shellText, read map[string]bool) (all, stay string) {
	all = makeInclude.ReplaceAllStringFunc(text, func(line string) string {
		var content strings.Builder
		for name := range strings.FieldsSeq(makeInclude.FindStringSubmatch(line)[1]) {
			if strings.Contains(name, "$") {
				continue
			}
			for _, path := range t.dirs.paths(name) {
				if path = filepath.Clean(path); stay != "" || read[path] {
					continue
				}
				read[path] = true
				var file string
				if file, stay = s.includedFile(path, t); stay == "" {
					file, stay = s.included(file, t, read)
				}
				content.WriteString(file + "\n")
			}
		}
		return content.String()
	})
	return all, stay
}

func (s *scriptScan) includedFile(path string, t shellText) (text, why string) {
	file, unread := scriptFile(path)
	if unread != "" {
		return "", s.unread(t, "include "+path, unread)
	}
	if !file {
		return "", ""
	}
	data, err := readHead(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", ""
	case err != nil:
		return "", s.reason(s.name+": reading "+path+" for what it needs: "+err.Error(), "")
	}
	return string(data), s.fileText(path, string(data), false)
}

// parse reads the lines of a Makefile, continued lines joined.
func (m *makeText) parse(text string) {
	name, body, inRule := "", []string(nil), false
	for line := range strings.Lines(text) {
		line = strings.TrimRight(line, "\r\n")
		words := strings.Fields(line)
		switch {
		case name != "" && len(words) > 0 && words[0] == "endef":
			m.set(name, "", strings.Join(body, "\n"))
			m.defines, name, body = append(m.defines, name), "", nil
		case name != "":
			body = append(body, line)
		case len(words) == 0:
		case inRule && line[0] == m.prefix:
			last := &m.recipes[len(m.recipes)-1]
			last.lines = append(last.lines, line[1:])
		case words[0] == "define" && len(words) > 1:
			name = words[1]
		case slices.Contains(makeConditionals, words[0]):
			// Both branches count.
		case words[0] == ".ONESHELL:":
			m.oneShell = true
		default:
			inRule = m.statement(strings.TrimSpace(line)) || inRule
		}
	}
}

// statement reads an assignment or a rule, and reports whether it is a rule.
func (m *makeText) statement(line string) bool {
	if at := scanMake(line, "#;"); at < len(line) && line[at] == '#' {
		line = line[:at]
	}
	if a := makeAssign.FindStringSubmatch(line); a != nil {
		m.set(a[1], a[2], a[3])
		return false
	}
	colon := scanMake(line, ":")
	if colon == len(line) {
		return false
	}
	rest := strings.TrimSpace(strings.TrimLeft(line[colon:], ":"))
	recipe := makeRecipe{auto: map[string][]string{"@": {strings.TrimSpace(line[:colon])}}}
	if a := makeAssign.FindStringSubmatch(rest); a != nil {
		m.set(a[1], a[2], a[3]) // for this target
	} else {
		end := scanMake(rest, ";")
		needs := strings.Fields(rest[:end])
		recipe.auto["^"] = []string{strings.Join(needs, " ")}
		if len(needs) > 0 {
			recipe.auto["<"] = needs[:1]
		}
		if end < len(rest) {
			recipe.lines = []string{rest[end+1:]}
		}
	}
	m.recipes = append(m.recipes, recipe)
	return true
}

func (m *makeText) set(name, op, value string) {
	if op == "?" && m.fromEnv != nil && m.fromEnv(name) {
		m.vars[name] = append(m.vars[name], "$"+makeUnknown)
	}
	switch {
	case m.fixed[name]:
		return
	case name == ".RECIPEPREFIX" && value != "":
		m.prefix = value[0]
	case op == "!":
		// Its commands are read, what they print is not known.
		m.recipes = append(m.recipes, makeRecipe{lines: []string{value}})
		value = "$" + makeUnknown
	case op == "+" && len(m.vars[name]) > 0:
		for i, old := range m.vars[name] {
			m.vars[name][i] = old + " " + value
		}
		return
	}
	if !slices.Contains(m.vars[name], value) {
		m.vars[name] = append(m.vars[name], value)
	}
}

// expand is text as make hands it to the shell. A name with several values
// gives several texts.
func (m *makeText) expand(text string, auto map[string][]string, depth int) []string {
	texts := []string{""}
	for {
		at := strings.IndexByte(text, '$')
		if at < 0 || at+1 == len(text) {
			break
		}
		values, end := []string{"$"}, at+2
		switch next := text[at+1]; next {
		case '$':
		case '(', '{':
			end += scanMake(text[end:], closerOf(next))
			values = m.reference(text[at+2:end], auto, depth)
			end = min(end+1, len(text))
		default:
			values = m.reference(text[at+1:at+2], auto, depth)
		}
		if len(texts)*len(values) > makeExpandLimit {
			values = []string{makeUnknown}
		}
		longer := make([]string, 0, len(texts)*len(values))
		for _, head := range texts {
			for _, value := range values {
				longer = append(longer, head+text[:at]+value)
			}
		}
		texts, text = longer, text[end:]
	}
	for i := range texts {
		texts[i] += text
	}
	return texts
}

// reference gives the values of what stands between the brackets of $(...).
func (m *makeText) reference(ref string, auto map[string][]string, depth int) []string {
	if values, ok := auto[ref]; ok && !strings.Contains(strings.Join(values, " "), "%") {
		if strings.Contains(strings.Join(values, " "), "$") {
			return m.expandAll(values, auto, depth) // an argument of $(call ...)
		}
		return values
	}
	if m.left--; depth > makeExpandLimit || m.left < 0 {
		return []string{makeUnknown}
	}
	if values, ok := m.vars[ref]; ok {
		return m.expandAll(values, auto, depth)
	}
	if shellName.MatchString(ref) {
		return []string{"${" + ref + "}"}
	}
	name, rest, ok := strings.Cut(ref, " ")
	if !ok {
		return []string{makeUnknown}
	}
	return m.function(name, makeArgs(strings.TrimSpace(rest)), auto, depth)
}

func (m *makeText) expandAll(values []string, auto map[string][]string, depth int) []string {
	var all []string
	for _, value := range values {
		all = append(all, m.expand(strings.TrimSpace(value), auto, depth+1)...)
	}
	return all
}

// function gives what a function of make does, as far as a command may hang
// on it.
func (m *makeText) function(name string, args []string, auto map[string][]string, depth int) []string {
	switch {
	case name == "if" && len(args) > 1:
		return m.expandAll(append(args[1:], "")[:2], auto, depth)
	case name == "strip":
		return m.expandAll(args[:1], auto, depth)
	case name == "shell" && strings.TrimSpace(args[0]) == "pwd":
		return []string{"${PWD}"}
	case name == "shell":
		return []string{makeUnknown} // recipes reads its command
	case name == "call" && m.vars[args[0]] != nil:
		given := map[string][]string{"0": args[:1]}
		maps.Copy(given, auto)
		for i, arg := range args[1:] {
			// Expanded once here, the argument keeps the $ make gave the
			// shell when its value is put in.
			values := m.expand(arg, auto, depth+1)
			for at, value := range values {
				values[at] = strings.ReplaceAll(value, "$", "$$")
			}
			given[string(rune('1'+i))] = values
		}
		return m.reference(args[0], given, depth+1)
	}
	m.foreign = append(m.foreign, m.expandAll(args, auto, depth)...)
	return []string{makeUnknown}
}

// makeArgs splits the arguments of a function at the commas between them.
func makeArgs(text string) []string {
	var args []string
	for {
		end := scanMake(text, ",")
		args = append(args, text[:end])
		if end == len(text) {
			return args
		}
		text = text[end+1:]
	}
}

// scanMake is where the first of stops stands in text, outside brackets,
// len(text) without one. Quotes mean nothing to make.
func scanMake(text, stops string) int {
	for i := 0; i < len(text); i++ {
		ch := text[i]
		switch {
		case strings.IndexByte(stops, ch) >= 0:
			return i
		case (ch == '(' || ch == '{') && (i > 0 && text[i-1] == '$' || stops == closerOf(ch)):
			i += 1 + scanMake(text[i+1:], closerOf(ch))
		}
	}
	return len(text)
}

func closerOf(opener byte) string {
	if opener == '{' {
		return "}"
	}
	return ")"
}

// paths are the files name may be.
func (w workDirs) paths(name string) []string {
	if filepath.IsAbs(name) {
		return []string{name}
	}
	paths := make([]string, len(w.dirs))
	for i, dir := range w.dirs {
		paths[i] = filepath.Join(dir, name)
	}
	return paths
}
