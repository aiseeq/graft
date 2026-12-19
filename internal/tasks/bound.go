package tasks

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/aiseeq/graft/v2/internal/config"
)

// A step on the user's remote_heavy host runs in a copy of the work tree at
// the same path, without network, with the home directory hidden, and
// nothing it writes comes back. The copy includes Git metadata when run
// carries it and remote_heavy.git is true.

// machineCommands are the commands a step needs this machine for, and why.
var machineCommands = map[string]string{
	"docker":         "containers run on this machine",
	"docker-compose": "containers run on this machine",
	"podman":         "containers run on this machine",
	"nerdctl":        "containers run on this machine",
	"systemctl":      "services run on this machine",
	"journalctl":     "services run on this machine",
	"sudo":           "it asks for this machine's sudo",
	"graft":          "it places its own heavy work",
	"worker":         "it places its own work",
	"ssh":            "the host runs it without network",
	"scp":            "the host runs it without network",
	"rsync":          "the host runs it without network",
	"curl":           "the host runs it without network",
	"wget":           "the host runs it without network",
	"psql":           "it reaches this machine's databases",
	"pg_dump":        "it reaches this machine's databases",
	"mysql":          "it reaches this machine's databases",
	"redis-cli":      "it reaches this machine's databases",
}

func (r *Runner) machineCommandReason(command string) string {
	if command == "git" && !r.hostHasGit() && (r.remoteHeavy == nil || len(r.remoteHeavy.RunGit) == 0) {
		return "the host's copy of the tree has no .git"
	}
	return machineCommands[command]
}

// hostGoCommands are the go subcommands that leave no file this machine
// needs: the others (build, run, install, generate, mod, get, work, clean,
// fix without -diff) write files where they run.
var hostGoCommands = []string{"test", "vet", "list", "version", "env", "doc"}

// systemPaths are absolute paths outside the tree that are the same on the
// host: the system's programs and devices.
var systemPaths = []string{"/dev/null", "/dev/stdin", "/dev/stdout", "/dev/stderr", "/dev/fd/",
	"/usr/", "/bin/", "/sbin/", "/lib/", "/lib64/", "/etc/", "/proc/", "/sys/"}

var shells = []string{"sh", "bash", "dash", "zsh", "ksh"}

var scriptInterpreters = map[string]bool{
	"python": true, "python2": true, "python3": true,
	"node": true, "perl": true, "ruby": true,
}

// scriptReadLimit bounds how much of a script a step runs is read for what
// binds it here.
const scriptReadLimit = 1 << 20

const scriptDepthLimit = 8

var (
	shellComment = regexp.MustCompile(`(?m)(^|\s)#.*$`)
	shellSource  = regexp.MustCompile(`(?m)^[ \t]*(?:\.|source)[ \t]+"?([^\s"';&|)]+)"?`)
	shellCommand = regexp.MustCompile(`(?:^|[;&|()\n]|\b(?:then|do|else|elif)\b)[ \t]*(?:exec[ \t]+)?([^\s;&|()]+)(?:[ \t]+([^\s;&|()]+))?`)
	shellPath    = regexp.MustCompile("(?:^|[\\s'\"=:(<>,`])(/[^\\s'\"`;&|()<>,]*)")
	shellHome    = regexp.MustCompile("(?:^|[\\s'\"=:(<>,`])~(?:/|$|[\\s'\"`])|\\$\\{?HOME\\b")
	// shellGit names the tree's .git, which the host's copy does not have:
	// a check of it passes or fails there for that alone.
	shellGit = regexp.MustCompile("(?:^|[\\s'\"=:(/])\\.git(?:/|$|[\\s'\"`;&|)\\]])")
	// shellWrite is a redirection to a file, its target in group 1.
	shellWrite = regexp.MustCompile(`>>?\|?\s*([^\s&|;<>()]+)`)
)

// boundTask is why the task's steps are bound to this machine, "" when every
// step may run on the user's host: the first bound step names it. A nested
// task step places its own task.
func (r *Runner) boundTask(t *config.Task, dir string, args []string) string {
	for _, s := range t.Run {
		if why := r.hostStepHere(s, dir, args); why != "" {
			return why
		}
	}
	return ""
}

// hostStepHere is boundStep, and for a step that is no go command, a path
// of worktree.link that links out of the tree: on the host it leads nowhere
// (node_modules linked from the main tree), while go finds its modules there.
func (r *Runner) hostStepHere(s config.Step, dir string, args []string) string {
	if why := r.boundStep(s, dir, args); why != "" {
		return why
	}
	if s.Task != "" || len(s.Argv) > 0 && filepath.Base(s.Argv[0]) == "go" {
		return ""
	}
	path, err := r.linkOut()
	switch {
	case err != nil:
		return stepName(s) + ": " + err.Error()
	case path != "":
		return stepName(s) + ": " + path + " links out of the work tree, and the host would not have it"
	}
	return ""
}

// boundStep is why step s, run in dir with args for {args}, needs this
// machine, "" when it may run on the user's host.
func (r *Runner) boundStep(s config.Step, dir string, args []string) string {
	switch {
	case s.Task != "":
		return ""
	case s.Install != nil:
		return "install steps run on this machine"
	case s.ServiceAction != "":
		return "service steps run on this machine"
	case s.Shell != "":
		return r.boundText(stepName(s), s.Shell)
	case len(s.Argv) == 0:
		return ""
	}
	argv := append([]string{s.Argv[0]}, expandArgs(s.Argv[1:], args)...)
	name := stepName(config.Step{Argv: argv, Source: s.Source})
	if why := r.boundCommand(name, argv, dir); why != "" {
		return why
	}
	// Arguments are scanned as shell words, as in the original conservative
	// bound check: wrappers, inline code and commands embedded in arguments
	// can still run machine-bound programs.
	if why := r.boundArgvText(name, argv); why != "" {
		return why
	}
	return r.boundScript(name, argv, dir)
}

// boundCommand is why argv's own program keeps the step here.
func (r *Runner) boundCommand(name string, argv []string, dir string) string {
	base := filepath.Base(argv[0])
	if why := r.machineCommandReason(base); why != "" {
		return name + " runs " + base + ": " + why
	}
	switch {
	case base == "go":
		return boundGo(name, argv)
	case base == "gofmt" || base == "goimports":
		if slices.Contains(argv[1:], "-w") {
			return name + " rewrites files where it runs"
		}
		return ""
	case len(argv) > 1 && base == "glint" && argv[1] == "check":
		if !glintCheckNoOutput(argv, nil) {
			return name + " writes a profile where it runs"
		}
		if !r.glintEligible(argv, nil) {
			return r.glintStayReason(argv[0])
		}
		return ""
	}
	path, err := lookStep(argv[0], dir)
	if err != nil {
		return name + ": where " + argv[0] + " is stays unknown: " + err.Error()
	}
	if strings.ContainsRune(argv[0], filepath.Separator) {
		if outside := outsideTree(r.Root, path); outside != "" {
			return name + " names " + outside + ", outside the work tree, which the host does not have"
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return name + ": the home directory the host hides stays unknown: " + err.Error()
	}
	if under := underHome(r.Root, home, path); under != "" {
		return name + " runs " + under + ", under the home directory the host hides"
	}
	return ""
}

// boundGo is why a go command writes files this machine needs.
func boundGo(name string, argv []string) string {
	subAt := goSubcommandIndex(argv)
	if subAt < 0 {
		return ""
	}
	sub := argv[subAt]
	args := argv[subAt+1:]
	switch {
	case (sub == "test" || sub == "vet") && !goCheckNoOutput(argv, nil):
		return name + " writes an output file where it runs"
	case slices.Contains(hostGoCommands, sub), sub == "fix" && printsFixDiff(args):
		return ""
	case sub == "build" && (buildsToNull(args) || !goLeavesTree(argv[1:subAt]) && discardsBuild(args)):
		return ""
	}
	return name + ": go " + sub + " writes files where it runs, and the host's are not brought back"
}

// goLeavesTree reports whether -C among go's global flags leads up or to an
// absolute directory, or to one only the shell knows: the host's copy of the
// tree may lack it.
func goLeavesTree(flags []string) bool {
	return slices.ContainsFunc(flags, func(w string) bool {
		dir := filepath.Clean(strings.TrimPrefix(w, "-C="))
		return filepath.IsAbs(dir) || dir == ".." || strings.HasPrefix(dir, "../") || strings.ContainsAny(dir, "$`")
	})
}

// goSubcommandIndex returns the first word after go's global flags.
func goSubcommandIndex(argv []string) int {
	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		if arg == "-C" {
			i++
			continue
		}
		if strings.HasPrefix(arg, "-C=") {
			continue
		}
		return i
	}
	return -1
}

// printsFixDiff reports whether go fix only prints its diff: -diff is its one
// flag. The words of a script go on past the packages, with a redirection
// say; go reads no flag there.
func printsFixDiff(args []string) bool {
	return len(args) > 0 && args[0] == "-diff" && (len(args) == 1 || !strings.HasPrefix(args[1], "-") && !strings.ContainsAny(args[1], "$`"))
}

// discardsBuild reports whether go build compiles a tree of packages and keeps
// no result: a pattern with "..." and no -o. Go writes a program there only
// when the pattern matches one package and it is main; the host's writes are
// then seen and the step is repeated here, unless a script moved the program
// out of the tree first: boundWord keeps such a script here.
func discardsBuild(args []string) bool {
	tree := false
	for _, w := range args {
		if w == "-o" || w == "--o" || strings.HasPrefix(w, "-o=") || strings.HasPrefix(w, "--o=") || strings.ContainsAny(w, "$`") {
			return false
		}
		tree = tree || !strings.HasPrefix(w, "-") && strings.Contains(w, "...")
	}
	return tree
}

// leavesBuildInTree reports whether shell text that builds a tree of packages
// runs nothing but go and the shell's own words beside it. Another command may
// carry the program of a single main package out of the tree, where the host's
// writes are not seen. Of a step's own words (step) the first is its program:
// a shell there has its -c text or its script read on its own.
func leavesBuildInTree(words []string, sections []int, step bool) bool {
	for i, w := range words {
		if i > 0 && sections[i] == sections[i-1] || i == 0 && step && slices.Contains(shells, filepath.Base(w)) {
			continue
		}
		if w == "cd" && goLeavesTree(sectionWords(words, sections, i)[1:]) {
			return false
		}
		if _, err := strconv.Atoi(w); err != nil && !slices.Contains(buildScriptWords, w) {
			return false
		}
	}
	return true
}

// buildsInFile reports whether a script file builds a tree of packages. Such a
// step stays here whatever else the file runs: the scripts it runs, and the
// ones that run it, may take the program out of the tree.
func buildsInFile(text string) bool {
	text = shellComment.ReplaceAllString(text, "$1")
	words := strings.FieldsFunc(text, shellDelimiter)
	sections := shellWordSections(text, words)
	for i, w := range words {
		if filepath.Base(w) != "go" {
			continue
		}
		argv := sectionWords(words, sections, i)
		if at := goSubcommandIndex(argv); at >= 0 && argv[at] == "build" && !buildsToNull(argv[at+1:]) {
			return true
		}
	}
	return false
}

// buildScriptWords begin the sections of shell text leavesBuildInTree lets go:
// "$" of a command substitution, commands that write no file. A number is what
// follows the & of a redirection.
var buildScriptWords = []string{"go", "gofmt", "$", "echo", "printf", "test", "[", "true", "false", "exit", "set", "cd", "tail", "head", "grep", "wc"}

func buildsToNull(words []string) bool {
	for i, w := range words {
		if w == "-o=/dev/null" || w == "-o" && i+1 < len(words) && words[i+1] == "/dev/null" {
			return true
		}
	}
	return false
}

// boundScript reads the script file the step runs, by a shell, as make's
// Makefile or as its program, for what binds it here; a shell's -c text is
// read with the step's words.
func (r *Runner) boundScript(name string, argv []string, dir string) string {
	base := filepath.Base(argv[0])
	if slices.Contains(shells, base) {
		for i := 1; i < len(argv); i++ {
			w := argv[i]
			flags := (strings.HasPrefix(w, "-") || strings.HasPrefix(w, "+")) && !strings.HasPrefix(w, "--")
			if flags && strings.Contains(w, "o") {
				i++ // the option's name: -o pipefail, -euo pipefail
			}
			if strings.HasPrefix(w, "-") && flags && strings.Contains(w, "c") {
				if i+1 < len(argv) {
					return r.boundText(name, argv[i+1])
				}
				return ""
			}
			if !flags && !strings.HasPrefix(w, "--") {
				return r.boundFile(name, w, dir)
			}
		}
		return ""
	}
	if scriptInterpreters[base] || strings.HasPrefix(base, "python3.") {
		file := interpreterScriptArg(base, argv[1:])
		if file != "" {
			return r.boundFile(name, file, dir)
		}
		return ""
	}
	if base == "make" {
		for _, file := range []string{"GNUmakefile", "makefile", "Makefile"} {
			if why := r.boundFile(name, file, dir); why != "" {
				return why
			}
		}
		return ""
	}
	if strings.ContainsRune(argv[0], filepath.Separator) {
		return r.boundFile(name, argv[0], dir)
	}
	return ""
}

// interpreterScriptArg returns the script file passed to a common language
// interpreter. Inline code and module execution do not name a file to inspect.
func interpreterScriptArg(interpreter string, args []string) string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			if i+1 < len(args) {
				return args[i+1]
			}
			return ""
		}
		if arg == "-" {
			return ""
		}
		if !strings.HasPrefix(arg, "-") {
			return arg
		}
		inline, takesValue := interpreterOption(interpreter, arg)
		if inline {
			return ""
		}
		if takesValue {
			i++
		}
	}
	return ""
}

func interpreterOption(interpreter, arg string) (inline, takesValue bool) {
	switch {
	case interpreter == "python" || strings.HasPrefix(interpreter, "python"):
		return pythonOption(arg)
	case interpreter == "node":
		return nodeOption(arg)
	case interpreter == "perl":
		return perlOption(arg)
	case interpreter == "ruby":
		return rubyOption(arg)
	default:
		return arg == "--eval" || arg == "--print", false
	}
}

func pythonOption(arg string) (inline, takesValue bool) {
	return arg == "-c" || strings.HasPrefix(arg, "-c") || arg == "-m", arg == "-W" || arg == "-X"
}

func nodeOption(arg string) (inline, takesValue bool) {
	inline = arg == "-e" || arg == "--eval" || arg == "-p" || arg == "--print"
	takesValue = arg == "-r" || arg == "--require" || arg == "--import" || arg == "--loader" || arg == "--conditions"
	return inline, takesValue
}

func perlOption(arg string) (inline, takesValue bool) {
	inline = arg == "-e" || arg == "-E" || strings.HasPrefix(arg, "-e") || strings.HasPrefix(arg, "-E")
	takesValue = arg == "-I" || arg == "-M" || arg == "-m" || arg == "-C" || arg == "-0" || arg == "-F"
	return inline, takesValue
}

func rubyOption(arg string) (inline, takesValue bool) {
	inline = arg == "-e" || strings.HasPrefix(arg, "-e")
	takesValue = arg == "-I" || arg == "-r" || arg == "-C" || arg == "-E" || arg == "-F" || arg == "-W"
	return inline, takesValue
}

// scriptDirs are the ways a script names its own directory.
var scriptDirs = []string{`"$(dirname "$0")"`, `$(dirname "$0")`, `$(dirname $0)`, `${0%/*}`,
	`"$(dirname "${BASH_SOURCE[0]}")"`, `$(dirname "${BASH_SOURCE[0]}")`}

// boundFile is boundText over the text file path names and the files it
// sources by a path graft can tell, "" when there is no such file (the step
// fails there as here) or it is a program, not text. A file graft cannot
// read keeps the step here.
func (r *Runner) boundFile(name, path, dir string) string {
	return r.boundFileDepth(name, path, dir, 0, map[string]bool{})
}

func (r *Runner) boundFileDepth(name, path, dir string, depth int, seen map[string]bool) string {
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return name + ": resolving " + path + " for what it needs: " + err.Error()
	}
	path = absolute
	path = filepath.Clean(path)
	if seen[path] {
		return ""
	}
	seen[path] = true
	data, err := readHead(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return ""
	case err != nil:
		return name + ": reading " + path + " for what it needs: " + err.Error()
	case bytes.IndexByte(data, 0) >= 0:
		return ""
	}
	text := string(data)
	if strings.EqualFold(filepath.Ext(path), ".py") {
		if why := r.boundPythonText(name, text); why != "" {
			return why + " (in " + r.boundFileLabel(path) + ")"
		}
	}
	if why := r.boundText(name, text); why != "" {
		return why + " (in " + r.boundFileLabel(path) + ")"
	}
	if buildsInFile(text) {
		return name + " runs go build in a script that may take its program out of the tree (in " + r.boundFileLabel(path) + ")"
	}
	if depth >= scriptDepthLimit {
		return ""
	}
	return r.boundFileChildren(name, path, text, dir, depth, seen)
}

func (r *Runner) boundFileLabel(path string) string {
	rel, err := filepath.Rel(r.Root, path)
	if err != nil || strings.HasPrefix(rel, "..") {
		rel = path
	}
	return filepath.ToSlash(rel)
}

func (r *Runner) boundFileChildren(name, path, text, dir string, depth int, seen map[string]bool) string {
	// Follow plainly sourced files and scripts the shell starts. Source
	// paths are relative to the script; launched paths are relative to dir.
	for _, d := range scriptDirs {
		text = strings.ReplaceAll(text, d, filepath.Dir(path))
	}
	plain := shellComment.ReplaceAllString(text, "$1")
	for _, m := range shellSource.FindAllStringSubmatch(plain, -1) {
		if why := r.boundFileDepth(name, m[1], dir, depth+1, seen); why != "" {
			return why
		}
	}
	for _, m := range shellCommand.FindAllStringSubmatch(plain, -1) {
		program, arg := strings.Trim(m[1], `"'`), strings.Trim(m[2], `"'`)
		base := filepath.Base(program)
		if slices.Contains(shells, base) {
			if arg == "" || strings.HasPrefix(arg, "-") {
				continue
			}
			if why := r.boundFileDepth(name, arg, dir, depth+1, seen); why != "" {
				return why
			}
			continue
		}
		if scriptInterpreters[base] || strings.HasPrefix(base, "python3.") {
			if script := interpreterScriptArg(base, []string{arg}); script != "" {
				if why := r.boundFileDepth(name, script, dir, depth+1, seen); why != "" {
					return why
				}
			}
			continue
		}
		if strings.ContainsRune(program, filepath.Separator) {
			if why := r.boundFileDepth(name, program, dir, depth+1, seen); why != "" {
				return why
			}
		}
	}
	return ""
}

// readHead reads up to scriptReadLimit bytes of the file at path.
func readHead(path string) (data []byte, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening the script: %w", err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	return io.ReadAll(io.LimitReader(f, scriptReadLimit))
}

// boundText is why shell text names what binds it here: a machine command,
// a command that writes files, a path outside the tree or the home
// directory. Comments do not count.
func (r *Runner) boundText(name, text string) string {
	text = shellComment.ReplaceAllString(text, "$1")
	words := strings.FieldsFunc(text, shellDelimiter)
	sections := shellWordSections(text, words)
	if why := r.boundWords(name, words, sections, nil, nil); why != "" {
		return why
	}
	return r.boundTextReferences(name, text)
}

func (r *Runner) boundArgvText(name string, argv []string) string {
	text := strings.Join(argv, " ")
	words := strings.FieldsFunc(text, shellDelimiter)
	sections := shellWordSections(text, words)
	wordArgv := make([]int, 0, len(words))
	for i, arg := range argv {
		for range strings.FieldsFunc(arg, shellDelimiter) {
			wordArgv = append(wordArgv, i)
		}
	}
	if why := r.boundWords(name, words, sections, argv, wordArgv); why != "" {
		return why
	}
	return r.boundTextReferences(name, text)
}

func (r *Runner) boundTextReferences(name, text string) string {
	text = shellComment.ReplaceAllString(text, "$1")
	if !r.hostHasGit() && (r.remoteHeavy == nil || len(r.remoteHeavy.RunGit) == 0) && shellGit.MatchString(text) {
		return name + " names .git, which the host's copy of the tree does not have"
	}
	for _, m := range shellWrite.FindAllStringSubmatch(text, -1) {
		if target := strings.Trim(m[1], `'"`); writesFile(target) {
			return name + " writes " + target + " where it runs, and the host's files are not brought back"
		}
	}
	if shellHome.MatchString(text) {
		return name + " names the home directory, which the host hides"
	}
	for _, m := range shellPath.FindAllStringSubmatch(text, -1) {
		if outside := outsideTree(r.Root, m[1]); outside != "" {
			return name + " names " + outside + ", outside the work tree, which the host does not have"
		}
	}
	return ""
}

func (r *Runner) boundPythonText(name, text string) string {
	for _, word := range strings.FieldsFunc(text, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(";&|()`'\"{}[],:", r)
	}) {
		if command := filepath.Base(word); r.machineCommandReason(command) != "" {
			return name + " runs " + command + ": " + r.machineCommandReason(command)
		}
	}
	return ""
}

// boundWords retains the original conservative scan of every shell word,
// except package patterns passed to go or glint.
func (r *Runner) boundWords(name string, words []string, sections []int, stepArgv []string, wordArgv []int) string {
	for i := range words {
		word := words[i]
		if (stepArgv != nil && i < len(wordArgv) && argvPackageWord(stepArgv, wordArgv[i], word)) ||
			(stepArgv == nil && packageWord(words, sections, i)) {
			continue
		}
		if why := r.boundWord(name, words, sections, stepArgv, i); why != "" {
			return why
		}
	}
	return ""
}

func (r *Runner) boundWord(name string, words []string, sections []int, stepArgv []string, i int) string {
	word := words[i]
	command := filepath.Base(word)
	if why := r.machineCommandReason(command); why != "" {
		return name + " runs " + command + ": " + why
	}
	switch command {
	case "go":
		commandArgv := sectionWords(words, sections, i)
		if stepArgv != nil && i == 0 {
			commandArgv = stepArgv
		}
		if why := boundGo(name, commandArgv); why != "" {
			if subAt := goSubcommandIndex(commandArgv); subAt >= 0 && commandArgv[subAt] != "test" && commandArgv[subAt] != "vet" {
				return name + " runs go " + commandArgv[subAt] + ", which writes files"
			}
			return why
		}
		if subAt := goSubcommandIndex(commandArgv); (stepArgv == nil || i > 0) && subAt >= 0 && commandArgv[subAt] == "build" &&
			!buildsToNull(commandArgv[subAt+1:]) && !leavesBuildInTree(words, sections, stepArgv != nil) {
			return name + " runs go build beside commands that may take its program out of the tree"
		}
	case "tee":
		if target := teeTarget(words[i+1:]); writesFile(target) {
			return name + " writes " + target + " by tee where it runs, and the host's files are not brought back"
		}
	case "glint":
		commandArgv := sectionWords(words, sections, i)
		if stepArgv != nil && i == 0 {
			commandArgv = stepArgv
		}
		if len(commandArgv) > 1 && commandArgv[1] == "check" {
			if !glintCheckNoOutput(commandArgv, nil) {
				return name + " writes a profile where it runs"
			}
			if !r.glintEligible(commandArgv, nil) {
				return r.glintStayReason(word)
			}
		}
	}
	return ""
}

func packagePattern(word string) bool {
	return strings.HasPrefix(word, "./") || strings.HasPrefix(word, "../") || strings.Contains(word, "...")
}

// shellWordSections marks the first word after each non-space shell delimiter.
// The word list itself always comes from FieldsFunc, matching main's lexer.
func shellWordSections(text string, words []string) []int {
	sections := make([]int, len(words))
	wordAt, section := 0, 0
	inWord := false
	for _, r := range text {
		if shellDelimiter(r) {
			if inWord {
				wordAt++
				inWord = false
			}
			if r == '\n' || !unicode.IsSpace(r) {
				section++
			}
			continue
		}
		if !inWord {
			if wordAt < len(sections) {
				sections[wordAt] = section
			}
			inWord = true
		}
	}
	if inWord {
		wordAt++
	}
	if wordAt != len(words) {
		for i := range sections {
			sections[i] = i
		}
	}
	return sections
}

// argvPackageWord applies the package-path exception by argv position, so
// punctuation inside a flag value cannot start a shell section.
func argvPackageWord(argv []string, at int, word string) bool {
	if at <= 0 || at >= len(argv) || !packagePattern(word) {
		return false
	}
	base := filepath.Base(argv[0])
	if base != "go" && base != "glint" {
		return false
	}
	if argv[at-1] == "-exec" || argv[at-1] == "-toolexec" || argv[at-1] == "-vettool" {
		return false
	}
	for i := 1; i < at; i++ {
		if argv[i] == "-args" {
			return false
		}
	}
	return true
}

func sectionWords(words []string, sections []int, at int) []string {
	if at >= len(words) || at >= len(sections) {
		return nil
	}
	section := sections[at]
	end := at + 1
	for end < len(words) && sections[end] == section {
		end++
	}
	return words[at:end]
}

func packageWord(words []string, sections []int, at int) bool {
	if at <= 0 || at >= len(words) || at >= len(sections) || !packagePattern(words[at]) {
		return false
	}
	section := sections[at]
	start := at - 1
	for start >= 0 && sections[start] == section {
		start--
	}
	if start+1 >= at {
		return false
	}
	base := filepath.Base(words[start+1])
	if base != "go" && base != "glint" {
		return false
	}
	if words[at-1] == "-exec" || words[at-1] == "-toolexec" || words[at-1] == "-vettool" {
		return false
	}
	for i := start + 1; i < at; i++ {
		if words[i] == "-args" {
			return false
		}
	}
	return true
}

func shellDelimiter(r rune) bool {
	return unicode.IsSpace(r) || strings.ContainsRune(";&|()`'\"{}", r)
}

// teeTarget is the first file tee's words name, "" when they name none.
func teeTarget(words []string) string {
	for _, w := range words {
		if !strings.HasPrefix(w, "-") {
			return w
		}
	}
	return ""
}

// writesFile reports whether a redirection to target leaves a file this
// machine may need: a device does not, nor a variable's file, which is the
// script's own (a temporary file, mostly). A descriptor (>&2) is no target.
func writesFile(target string) bool {
	return target != "" && !strings.HasPrefix(target, "/dev/") && !strings.HasPrefix(target, "$")
}

// outsideTree is path when it is outside root and no system path the host
// has too, "" otherwise.
func outsideTree(root, path string) string {
	if strings.HasPrefix(path, "//") {
		return ""
	}
	clean := filepath.Clean(path)
	root = filepath.Clean(root)
	if clean == root || strings.HasPrefix(clean, root+string(filepath.Separator)) || clean == "/" {
		return ""
	}
	for _, p := range systemPaths {
		if clean == strings.TrimSuffix(p, "/") || strings.HasPrefix(clean, p) {
			return ""
		}
	}
	return path
}

// lookStep finds argv0 as the step would: a path from dir, a name by PATH;
// "" when PATH has no such program, which fails there as here.
func lookStep(argv0, dir string) (string, error) {
	if strings.ContainsRune(argv0, filepath.Separator) {
		if !filepath.IsAbs(argv0) {
			argv0 = filepath.Join(dir, argv0)
		}
		return argv0, nil
	}
	path, err := exec.LookPath(argv0)
	if errors.Is(err, exec.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("looking %s up in PATH: %w", argv0, err)
	}
	return filepath.Abs(path)
}

// underHome is path when it lies under home and outside root, "" otherwise.
func underHome(root, home, path string) string {
	if path == "" || home == "" {
		return ""
	}
	home, path, root = filepath.Clean(home), filepath.Clean(path), filepath.Clean(root)
	if path == root || strings.HasPrefix(path, root+string(filepath.Separator)) {
		return ""
	}
	if strings.HasPrefix(path, home+string(filepath.Separator)) {
		return path
	}
	return ""
}

// stepName is the step as graft prints it, cut to a readable length.
func stepName(s config.Step) string {
	name := s.Source
	if name == "" {
		name = strings.Join(s.Argv, " ")
	}
	if name == "" {
		name = s.Shell
	}
	if runes := []rune(name); len(runes) > 80 {
		name = string(runes[:77]) + "..."
	}
	return fmt.Sprintf("%q", name)
}
