package tasks

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// shellTree is shell text as its parser reads it, for what shellcmd does not
// tell: the whole word a command begins with, every value a name gets, the
// assignments the text makes on its own level.
type shellTree struct {
	text   string
	file   *syntax.File
	words  map[int]string // the words of commands by their offsets
	values map[string][]shellValue
	sets   map[string]string // the assignment to a name that is a line of its own, outside branches and functions
}

// shellValue is what one assignment, or one item of a for, gives a name: the
// words of an array, or a text a shell splits into words. They are as the text
// has them.
type shellValue struct {
	words  []string
	array  bool
	append bool
}

func parseShell(text string) (*shellTree, error) {
	file, err := syntax.NewParser(syntax.KeepComments(true), syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(text), "")
	if err != nil {
		return nil, fmt.Errorf("parsing shell text: %w", err)
	}
	t := &shellTree{text: text, file: file, words: map[int]string{}, values: map[string][]shellValue{}, sets: map[string]string{}}
	syntax.Walk(file, func(node syntax.Node) bool {
		switch node := node.(type) {
		case *syntax.CallExpr:
			for _, word := range node.Args {
				t.words[offsetOf(word)] = t.source(word)
			}
		case *syntax.Assign:
			t.addValue(node)
		case *syntax.ParamExp:
			if word := assignedWord(node); word != nil && node.Param != nil {
				t.values[node.Param.Value] = append(t.values[node.Param.Value], shellValue{words: []string{t.source(word)}})
			}
		case *syntax.WordIter:
			for _, item := range node.Items {
				t.values[node.Name.Value] = append(t.values[node.Name.Value], shellValue{words: []string{t.source(item)}})
			}
		}
		return true
	})
	for i, stmt := range file.Stmts {
		if i+1 < len(file.Stmts) && file.Stmts[i+1].Pos().Line() == stmt.End().Line() {
			continue // what comes after it on the line may set the name too
		}
		for _, assign := range ownAssigns(stmt) {
			if assign.Name != nil && assign.Value != nil {
				t.sets[assign.Name.Value] = t.source(assign)
			}
		}
	}
	return t, nil
}

// addValue keeps what an assignment gives its name; an element of an array is
// taken to follow the words before it.
func (t *shellTree) addValue(assign *syntax.Assign) {
	value := shellValue{array: assign.Array != nil || assign.Index != nil, append: assign.Append || assign.Index != nil}
	switch {
	case assign.Name == nil:
		return
	case assign.Array != nil:
		for _, elem := range assign.Array.Elems {
			if elem.Value != nil {
				value.words = append(value.words, t.source(elem.Value))
			}
		}
	case assign.Value != nil:
		value.words = []string{t.source(assign.Value)}
	default:
		return
	}
	t.values[assign.Name.Value] = append(t.values[assign.Name.Value], value)
}

// ownAssigns are the assignments a statement makes for what comes after it.
// shellcmd knows of those for one command alone or for a command in the
// background.
func ownAssigns(stmt *syntax.Stmt) []*syntax.Assign {
	switch cmd := stmt.Cmd.(type) {
	case *syntax.CallExpr:
		return cmd.Assigns
	case *syntax.DeclClause:
		if cmd.Variant.Value == "export" || cmd.Variant.Value == "readonly" {
			return cmd.Args
		}
	}
	return nil
}

func offsetOf(node syntax.Node) int { return int(node.Pos().Offset()) }

// source is a node as the text has it.
func (t *shellTree) source(node syntax.Node) string {
	return t.text[offsetOf(node):max(offsetOf(node), int(node.End().Offset()))]
}

// commandWords are the words of the first command of raw, as raw has them.
func commandWords(raw string) []string {
	t, err := parseShell(raw)
	if err != nil { //nolint:silent-error-handling // It is a command shellcmd took out of a text; without its words its name is used.
		return nil
	}
	var words []string
	syntax.Walk(t.file, func(node syntax.Node) bool {
		if call, ok := node.(*syntax.CallExpr); ok && len(words) == 0 {
			for _, word := range call.Args {
				words = append(words, t.source(word))
			}
		}
		return len(words) == 0
	})
	return words
}

// variableOf takes the variables a word begins with off it: $Q$V, "${cmd[@]}".
// name is the last of them when nothing follows, fallback what stands for it
// when it is empty or set, as bash in ${X:-bash}, rest the word after the variables.
// ok is false for a word that begins with something else.
func variableOf(word string) (name, fallback, rest string, ok bool) {
	t, err := parseShell(word)
	if err != nil || len(t.file.Stmts) != 1 { //nolint:masked-error-in-or-condition // Such a word begins with no variable graft can tell.
		return "", "", "", false
	}
	call, isCall := t.file.Stmts[0].Cmd.(*syntax.CallExpr)
	if !isCall || len(call.Args) != 1 {
		return "", "", "", false
	}
	var parts []syntax.WordPart
	for _, part := range call.Args[0].Parts {
		if quoted, inQuotes := part.(*syntax.DblQuoted); inQuotes {
			parts = append(parts, quoted.Parts...)
		} else {
			parts = append(parts, part)
		}
	}
	count := 0
	for len(parts) > count {
		param, isParam := parts[count].(*syntax.ParamExp)
		if !isParam {
			break
		}
		if param.Param != nil {
			name = param.Param.Value
			if param.Exp != nil && param.Exp.Word != nil && slices.Contains(valueOps, param.Exp.Op) {
				fallback = t.source(param.Exp.Word)
			}
		}
		count++
	}
	switch {
	case count == 0:
		return "", "", "", false
	case count < len(parts):
		var after strings.Builder
		for _, part := range parts[count:] {
			after.WriteString(t.source(part))
		}
		return "", "", after.String(), true
	}
	return name, fallback, "", true
}

// assignedWord is what ${X:=word} gives X, nil for another expansion.
func assignedWord(param *syntax.ParamExp) *syntax.Word {
	if param.Exp != nil && (param.Exp.Op == syntax.AssignUnset || param.Exp.Op == syntax.AssignUnsetOrNull) {
		return param.Exp.Word
	}
	return nil
}

// valueOps give the word after them in place of the variable.
var valueOps = []syntax.ParExpOperator{syntax.DefaultUnset, syntax.DefaultUnsetOrNull, syntax.AssignUnset, syntax.AssignUnsetOrNull,
	syntax.AlternateUnset, syntax.AlternateUnsetOrNull}

// quotedComment is a line of quoted text that is a comment when a shell or
// another program runs the text.
var quotedComment = regexp.MustCompile(`\n[ \t]*#[^\n]*`)

// shellCode is shell text without its comments and without =~, whose ~ is no
// home directory. A # within a word begins no comment, and what comes after the
// word counts.
func shellCode(text string) string {
	if !strings.Contains(text, "#") && !strings.Contains(text, "=~") {
		return text
	}
	t, err := parseShell(text)
	if err != nil { //nolint:silent-error-handling // readText names the error; the words of the text count all the same.
		return shellComment.ReplaceAllString(text, "$1")
	}
	var cuts [][2]int
	syntax.Walk(t.file, func(node syntax.Node) bool {
		switch node := node.(type) {
		case *syntax.Comment:
			cuts = append(cuts, [2]int{offsetOf(node), int(node.End().Offset())})
		case *syntax.BinaryTest:
			if node.Op == syntax.TsReMatch {
				cuts = append(cuts, [2]int{int(node.OpPos.Offset()), int(node.OpPos.Offset()) + len("=~")})
			}
		case *syntax.Lit, *syntax.SglQuoted:
			start := max(offsetOf(node)-1, 0)
			for _, at := range quotedComment.FindAllStringIndex(text[start:max(start, int(node.End().Offset()))], -1) {
				cuts = append(cuts, [2]int{start + at[0] + 1, start + at[1]})
			}
		}
		return true
	})
	return replaceSpans(text, cuts, "")
}

// replaceSpans puts with in place of the spans of text.
func replaceSpans(text string, spans [][2]int, with string) string {
	if len(spans) == 0 {
		return text
	}
	slices.SortFunc(spans, func(a, b [2]int) int { return cmp.Compare(a[0], b[0]) })
	var out strings.Builder
	end := 0
	for _, span := range spans {
		out.WriteString(text[end:max(end, span[0])] + with)
		end = max(end, span[1])
	}
	return out.String() + text[end:]
}
