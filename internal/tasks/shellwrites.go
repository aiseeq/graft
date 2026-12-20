package tasks

import (
	"errors"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/aiseeq/akit/v2/shellcmd"
	"mvdan.cc/sh/v3/syntax"
)

// shellWriteOps are the redirections that open a file to write. >& does so
// before a word that is no descriptor.
var shellWriteOps = []syntax.RedirOperator{syntax.RdrOut, syntax.AppOut, syntax.RdrClob, syntax.RdrInOut, syntax.RdrAll, syntax.AppAll, syntax.DplOut}

var (
	// screenPrograms only show, compare or sort their words and their input:
	// a > there is text. What another program gets it may run, as parallel
	// does, or write by, as awk does.
	screenPrograms = []string{"echo", "printf", "cat", "grep", "egrep", "fgrep", "test", "[", ":", "true", "false",
		"head", "tail", "sort", "uniq", "wc", "cut", "tr", "column"}
	// plainWrappers start the command in their arguments without a shell.
	plainWrappers = []string{"env", "timeout", "nice", "ionice", "nohup", "setsid", "stdbuf", "command", "builtin", "exec", "xargs", "find"}

	descriptor = regexp.MustCompile(`^(?:[0-9]+-?|-)$`)
)

// shellWriteTarget is the first file shell text writes, "" when it writes
// none: the target of a redirection, or of a > in a word that does not stay on
// the screen. In text the parser refuses every > counts.
func shellWriteTarget(text string) string {
	tree, err := parseShell(text)
	if err != nil { //nolint:silent-error-handling // readText names the error of a text that is run.
		return textWriteTarget(shellComment.ReplaceAllString(text, "$1"))
	}
	calls, err := shellcmd.Calls(text)
	var nested *shellcmd.NestedError
	if err != nil && !errors.As(err, &nested) {
		return textWriteTarget(shellComment.ReplaceAllString(text, "$1"))
	}
	return tree.writeTarget(calls)
}

// textWriteTarget is the same for text of any language: what stands after a >.
func textWriteTarget(text string) string {
	for _, m := range shellWrite.FindAllStringSubmatch(text, -1) {
		if target := strings.Trim(m[1], `'"`); writesFile(target) {
			return target
		}
	}
	return ""
}

// writeTarget is shellWriteTarget for the text of t, whose commands are calls.
func (t *shellTree) writeTarget(calls []shellcmd.Call) string {
	if !strings.Contains(t.text, ">") {
		return ""
	}
	s := &writeScan{shellTree: t, programs: map[int]string{}, functions: map[string]bool{}, piped: map[string]bool{}}
	for i := range calls {
		s.programs[calls[i].Offset] = calls[i].Name
	}
	syntax.Walk(t.file, func(node syntax.Node) bool {
		if function, ok := node.(*syntax.FuncDecl); ok && function.Name != nil {
			s.functions[function.Name.Value] = true
		}
		return true
	})
	for {
		piped := len(s.piped)
		s.walk(t.file, true)
		if s.target != "" || len(s.piped) == piped {
			return s.target
		}
	}
}

// writeScan looks through a tree for what it writes. screen, in its methods,
// says that what a command prints goes to the screen or to another of
// screenPrograms, and not to a program, a variable or a file of the script.
type writeScan struct {
	*shellTree
	programs  map[int]string  // what starts at an offset, also after a wrapper
	functions map[string]bool // the functions of the text
	piped     map[string]bool // those whose output goes elsewhere
	target    string
	awk       bool // the words are those of awk
}

func (s *writeScan) walk(node syntax.Node, screen bool) {
	syntax.Walk(node, func(node syntax.Node) bool {
		if s.target != "" {
			return false
		}
		switch node := node.(type) {
		case *syntax.Stmt:
			s.statement(node, screen)
		case *syntax.BinaryCmd:
			if node.Op != syntax.Pipe && node.Op != syntax.PipeAll {
				return true
			}
			s.walk(node.X, screen && s.onScreen(node.Y))
			s.walk(node.Y, screen)
		case *syntax.CallExpr:
			s.call(node, screen)
		case *syntax.Assign:
			if node.Index != nil {
				s.walk(node.Index, screen)
			}
			// The text may hand the value to a program.
			if node.Value != nil {
				s.word(node.Value, false)
			}
			if node.Array != nil {
				var words []*syntax.Word
				for _, elem := range node.Array.Elems {
					if elem.Value != nil {
						words = append(words, elem.Value)
					}
				}
				s.words(words, false, false)
			}
		case *syntax.WordIter:
			for _, word := range node.Items {
				s.word(word, false)
			}
		case *syntax.FuncDecl:
			s.walk(node.Body, node.Name == nil || !s.piped[node.Name.Value])
		case *syntax.ProcSubst:
			s.statements(node.Stmts, node.Op == syntax.CmdOut)
		default:
			return true
		}
		return false
	})
}

func (s *writeScan) statements(stmts []*syntax.Stmt, screen bool) {
	for _, stmt := range stmts {
		s.walk(stmt, screen)
	}
}

func (s *writeScan) statement(stmt *syntax.Stmt, screen bool) {
	for _, redir := range stmt.Redirs {
		if slices.Contains(shellWriteOps, redir.Op) {
			target := strings.Trim(strings.TrimPrefix(s.source(redir.Word), "$'"), `'"`)
			_, process := redir.Word.Parts[0].(*syntax.ProcSubst)
			switch {
			case process, redir.Op == syntax.DplOut && descriptor.MatchString(target):
			case writesFile(target):
				s.target = target
				return
			case strings.HasPrefix(target, "$") && redir.Op != syntax.DplOut:
				screen = false // the script may run the file
			}
		}
	}
	input := s.readsShell(stmt) || screen && s.onScreen(stmt)
	for _, redir := range stmt.Redirs {
		s.word(redir.Word, redir.Op != syntax.WordHdoc || input)
		if redir.Hdoc != nil {
			s.word(redir.Hdoc, input)
		}
	}
	if stmt.Cmd != nil {
		s.walk(stmt.Cmd, screen)
	}
}

// onScreen reports whether all commands of a statement are screenPrograms.
func (s *writeScan) onScreen(stmt *syntax.Stmt) bool {
	only := true
	syntax.Walk(stmt, func(node syntax.Node) bool {
		if call, ok := node.(*syntax.CallExpr); ok && len(call.Args) > 0 {
			only = slices.Contains(screenPrograms, s.program(call))
		}
		return only
	})
	return only
}

// readsShell reports whether a shell gets the input of a statement: callReader
// reads that text on its own. Under xargs the input is the words of the
// shell's commands, which nothing reads but this scan.
func (s *writeScan) readsShell(stmt *syntax.Stmt) bool {
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	return ok && len(call.Args) > 0 && slices.Contains(shells, s.program(call)) &&
		!slices.ContainsFunc(call.Args, func(word *syntax.Word) bool { return s.programs[offsetOf(word)] == "xargs" })
}

// ownText reports whether a program runs the text in its arguments, which is
// read on its own.
func ownText(program string) bool {
	return slices.Contains(shells, program) || program == "eval" || program == "trap"
}

// program is the program of a command after plainWrappers; one that another
// wrapper starts is told only if it runs a text.
func (s *writeScan) program(call *syntax.CallExpr) string {
	plain, name := true, ""
	for _, word := range call.Args {
		program, ok := s.programs[offsetOf(word)]
		if !ok {
			continue
		}
		if ownText(program) {
			return program
		}
		if name = program; !plain {
			name = ""
		}
		plain = plain && slices.Contains(plainWrappers, program)
	}
	return name
}

func (s *writeScan) call(call *syntax.CallExpr, screen bool) {
	for _, assign := range call.Assigns {
		s.walk(assign, false)
	}
	program := s.program(call)
	if len(call.Args) > 0 && !screen {
		s.piped[program] = true
	}
	screen = screen && slices.Contains(screenPrograms, program) && !s.functions[program]
	awk := s.awk
	s.awk = slices.Contains(awkNames, program) && !s.functions[program]
	s.words(call.Args, screen || ownText(program), screen)
	s.awk = awk
}

func (s *writeScan) word(word *syntax.Word, screen bool) {
	s.words([]*syntax.Word{word}, screen, screen)
}

// words looks for a > in the text of words, unless it is known to be harmless,
// and in the commands within them. A program may put its words together, as
// parallel echo {} '>' out does.
func (s *writeScan) words(words []*syntax.Word, harmless, screen bool) {
	texts := make([]string, len(words))
	for i, word := range words {
		texts[i] = s.literal(word.Parts)
	}
	if s.target == "" && !harmless {
		text := strings.Join(texts, " ")
		if s.awk {
			text = awkOutputs(text)
		}
		s.target = textWriteTarget(text)
	}
	for _, word := range words {
		syntax.Walk(word, func(node syntax.Node) bool {
			switch node := node.(type) {
			case *syntax.CmdSubst:
				s.statements(node.Stmts, screen)
				return false
			case *syntax.ProcSubst:
				s.walk(node, false)
				return false
			case *syntax.ParamExp:
				if value := assignedWord(node); value != nil {
					s.word(value, false)
				}
			}
			return true
		})
	}
}

// literal is the text of a word with $x for what an expansion gives.
func (s *writeScan) literal(parts []syntax.WordPart) string {
	var text strings.Builder
	for _, part := range parts {
		switch part := part.(type) {
		case *syntax.Lit:
			text.WriteString(part.Value)
		case *syntax.SglQuoted:
			text.WriteString(part.Value)
		case *syntax.DblQuoted:
			text.WriteString(s.literal(part.Parts))
		case *syntax.ParamExp:
			text.WriteString("$x")
			if part.Exp != nil && part.Exp.Word != nil {
				text.WriteString(" " + s.literal(part.Exp.Word.Parts))
			}
		default:
			text.WriteString("$x")
		}
	}
	return text.String()
}

// writes is why shell text writes a file here.
func (c *callReader) writes(target string) string {
	if target == "" {
		return ""
	}
	return c.in(c.name + " writes " + target + " where it runs, and the host's files are not brought back")
}

// tee is the same for the files tee is given; one in a variable is the
// script's own, as after a >.
func (c *callReader) tee(args []string) string {
	for _, arg := range args {
		if target := strings.Trim(arg, `"`); !strings.HasPrefix(target, "-") && writesFile(target) {
			return c.in(c.name + " writes " + target + " by tee where it runs, and the host's files are not brought back")
		}
	}
	return ""
}

// shellNamed reports whether path has the suffix of a shell script.
func shellNamed(path string) bool {
	return slices.Contains([]string{".sh", ".bash", ".zsh", ".ksh"}, filepath.Ext(path))
}

// awkNames are the programs that read the text of awk.
var awkNames = []string{"awk", "gawk", "mawk"}

// awkPrint begins a statement of awk whose > sends its output to a file.
var awkPrint = regexp.MustCompile(`^printf?\b`)

// awkOutputs is the text of awk with a space for each > that compares, as in
// NR > 1: one sends output to a file only after print or printf in the same
// statement. A > in a string stays, and so does one after a string graft took
// for one, a regex with a " say, which keeps the step here at worst.
func awkOutputs(text string) string {
	out := []byte(text)
	inPrint, inString := false, false
	for i := 0; i < len(out); i++ {
		switch c := out[i]; {
		case inString && c == '\\':
			i++
		case c == '"':
			inString = !inString
		case inString:
		case c == ';' || c == '{' || c == '}' || c == '\n':
			inPrint = false
		case c == '>' && !inPrint:
			out[i] = ' '
		case (i == 0 || !wordByte(out[i-1])) && awkPrint.MatchString(text[i:]):
			inPrint = true
		}
	}
	return string(out)
}

// wordByte is a letter, digit or _ of a name.
func wordByte(c byte) bool {
	return c == '_' || '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}
