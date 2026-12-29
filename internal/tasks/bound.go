package tasks

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/dotenv"
	"github.com/aiseeq/graft/v2/internal/envs"
	"github.com/aiseeq/graft/v2/internal/proc"
)

// A step on the user's remote_heavy host runs in a copy of the work tree at
// the same path, with the home directory hidden, and nothing it writes comes
// back: a step that wrote a file of the tree there is repeated here (see
// hostwrites.go), so only a write its text names exactly keeps it here
// beforehand. The copy includes Git metadata when run carries it and
// remote_heavy.git is true.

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
	"ssh":            "it may need this machine's services or keys",
	"scp":            "it may need this machine's services or keys",
	"rsync":          "it may need this machine's services or keys",
	"curl":           "it may need this machine's services or keys",
	"wget":           "it may need this machine's services or keys",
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

// ownPrograms are the machineCommands that place their work themselves.
var ownPrograms = []string{"graft", "worker"}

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
	shellPath    = regexp.MustCompile("(?:^|[\\s'\"=:(<>,`])(/[^\\s'\"`;&|()<>,]*)")
	shellHome    = regexp.MustCompile("(?:^|[\\s'\"=:(<>,`])~(?:/|$|[\\s'\"`;&|)])|\\$\\{?HOME\\b")
	// shellGit names the tree's .git, which the host's copy does not have:
	// a check of it passes or fails there for that alone.
	shellGit = regexp.MustCompile("(?:^|[\\s'\"=:(/])\\.git(?:/|$|[\\s'\"`;&|)\\]])")
)

// boundTask is why the task's steps are bound to this machine, "" when every
// step may run on the user's host: the first bound step names it. A nested
// task step places its own task.
func (r *Runner) boundTask(t *config.Task, dir string, args []string) string {
	for _, s := range t.Run {
		if why := r.hostStepHere(s, dir, args, t); why != "" {
			return why
		}
	}
	return ""
}

// hostStepHere is boundStep, and for a step that is no go command or a go run,
// whose program reads the tree and the environment, boundEnv and a path
// of worktree.link that links out of the tree: on the host it leads nowhere
// (node_modules linked from the main tree), while go finds its modules there.
func (r *Runner) hostStepHere(s config.Step, dir string, args []string, t *config.Task) string {
	scan := newScriptScan(r)
	if why := scan.boundStep(s, dir, args); why != "" {
		return why
	}
	if s.Task != "" {
		return ""
	}
	if len(s.Argv) > 0 && filepath.Base(s.Argv[0]) == "go" && !goRuns(s.Argv) {
		return scan.planInputs(s, t)
	}
	why, err := scan.boundEnv(s, dir, args, t)
	if err != nil {
		return stepName(s) + ": " + err.Error()
	}
	if why != "" {
		return why
	}
	targets, why, err := r.hostWorktreeLinks()
	switch {
	case err != nil:
		return stepName(s) + ": " + err.Error()
	case why != "":
		return stepName(s) + ": " + why
	case len(targets) > 0 && worktreeLinkEnvSet(t):
		return stepName(s) + ": " + pcTreesEnv + " is already set"
	}
	return scan.planInputs(s, t)
}

// boundStep is why step s, run in dir with args for {args}, needs this
// machine, "" when it may run on the user's host.
func (r *Runner) boundStep(s config.Step, dir string, args []string) string {
	scan := newScriptScan(r)
	if why := scan.boundStep(s, dir, args); why != "" {
		return why
	}
	return scan.planInputs(s, nil)
}

func (scan *scriptScan) boundStep(s config.Step, dir string, args []string) string {
	scan.name = stepName(s)
	switch {
	case s.Task != "":
		return ""
	case s.Install != nil:
		return "install steps run on this machine"
	case s.ServiceAction != "":
		return "service steps run on this machine"
	case s.Shell != "":
		if why := scan.boundShellText(stepName(s), s.Shell); why != "" {
			return why
		}
		text, err := envs.ShellArgs(s.Shell, args, nil)
		if err != nil {
			return stepName(s) + " refuses its arguments: " + err.Error()
		}
		return scan.step(text, dir)
	case len(s.Argv) == 0:
		return ""
	}
	argv := append([]string{s.Argv[0]}, expandArgs(s.Argv[1:], args)...)
	name := stepName(config.Step{Argv: argv, Source: s.Source})
	scan.name = name
	if why := scan.boundCommand(name, argv, dir); why != "" {
		return why
	}
	// Arguments are scanned as shell words, as in the original conservative
	// bound check: wrappers, inline code and commands embedded in arguments
	// can still run machine-bound programs.
	if why := scan.boundWordsOf(name, argvCode(argv), argvCode(argvWithoutAddresses(argv))); why != "" {
		return why
	}
	return scan.step(envs.QuoteArgs(argv), dir)
}

// containerHere is why step s, run in dir with args for {args}, starts a
// container on this machine, "" when graft finds none. Unlike boundStep, which
// ends at the first reason to stay, it reads the whole step, and leaves out
// what ssh starts on another machine.
func (r *Runner) containerHere(s config.Step, dir string, args []string) (string, error) {
	scan := &scriptScan{r: r, name: stepName(s), seen: map[string]bool{}, containers: true}
	if s.Shell == "" {
		return scan.step(envs.QuoteArgs(expandArgs(s.Argv, args)), dir), nil
	}
	text, err := envs.ShellArgs(s.Shell, args, nil)
	if err != nil {
		return "", fmt.Errorf("step %s: %w", scan.name, err)
	}
	return scan.step(text, dir), nil
}

// listedProgram reports whether remote_heavy.programs names argv0.
func (r *Runner) listedProgram(argv0 string) bool {
	return r.remoteHeavy != nil && slices.Contains(r.remoteHeavy.Programs, filepath.Base(argv0))
}

// boundCommand is why argv's own program keeps the step here.
func (scan *scriptScan) boundCommand(name string, argv []string, dir string) string {
	r := scan.r
	base := filepath.Base(argv[0])
	if why := r.machineCommandReason(base); why != "" {
		return name + " runs " + base + ": " + why
	}
	if why, known := r.boundTool(name, argv, workDirs{dirs: []string{dir}}); known {
		return why
	}
	path, err := lookStep(argv[0], dir)
	if err != nil {
		return name + ": where " + argv[0] + " is stays unknown: " + err.Error()
	}
	if strings.ContainsRune(argv[0], filepath.Separator) {
		if outside := outsideTree(r.Root, path); outside != "" {
			return scan.input(outside)
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return name + ": the home directory the host hides stays unknown: " + err.Error()
	}
	if under := underHome(r.Root, home, path); under != "" {
		if r.listedProgram(argv[0]) {
			if r.hostCopy(argv[0]).ok {
				return ""
			}
			return name + ": " + r.copyStayReason(argv[0])
		}
		return name + " runs " + under + ", under the home directory the host hides"
	}
	return ""
}

// boundTool is why a go command, a formatter or a glint check keeps the step
// here; known is false for any other command. It runs in one of dirs.
func (r *Runner) boundTool(name string, argv []string, dirs workDirs) (why string, known bool) {
	base := filepath.Base(argv[0])
	switch {
	case base == "go":
		return r.boundGo(name, argv, dirs), true
	case base == "gofmt" || base == "goimports":
		if slices.Contains(argv[1:], "-w") {
			return name + " rewrites files where it runs", true
		}
		return "", true
	case len(argv) > 1 && base == "glint" && argv[1] == "check":
		if !glintCheckNoOutput(argv, nil) {
			return name + " writes a profile where it runs", true
		}
		if !r.glintEligible(argv, nil) {
			return r.copyStayReason(argv[0]), true
		}
		return "", true
	}
	return "", false
}

// boundGo is why a go command writes files this machine needs.
func (r *Runner) boundGo(name string, argv []string, dirs workDirs) string {
	subAt, _ := proc.GoSubcommand(argv)
	if subAt < 0 {
		return ""
	}
	sub, args := argv[subAt], argv[subAt+1:]
	toNull := buildsToNull(args)
	switch {
	case sub == "run" && r.namedGoRun(argv, dirs):
		if why := r.machineCommandReason("git"); why != "" {
			return name + " runs go run: " + why
		}
		return ""
	case sub == "run":
		return name + " runs go run, whose program may need this machine; go_run.remote names those that do not, by the path from the root, with no flag before it"
	case sub == "test" && toNull && slices.Contains(args, "-c"), sub == "build" && (toNull || discardsBuild(argv[1:])), sub == "fix" && printsFixDiff(args):
		return ""
	case (sub == "test" || sub == "vet") && !goCheckNoOutput(append([]string{"go"}, argv[1:]...), nil):
		return name + " writes an output file where it runs"
	case slices.Contains(hostGoCommands, sub):
		return ""
	}
	return name + ": go " + sub + " writes files where it runs, and the host's are not brought back"
}

// goRuns reports whether argv is a go run.
func goRuns(argv []string) bool {
	at, _ := proc.GoSubcommand(argv)
	return at > 0 && filepath.Base(argv[0]) == "go" && argv[at] == "run"
}

// namedGoRun reports whether argv is a go run of a package of go_run.remote in
// every directory it may run in: another module may have the same path.
func (r *Runner) namedGoRun(argv []string, dirs workDirs) bool {
	if r.Config == nil || len(r.Config.GoRun.Remote) == 0 || dirs.unknown || dirs.missing || len(dirs.dirs) == 0 || !goRuns(argv) {
		return false
	}
	at, chdir := proc.GoSubcommand(argv)
	if at+1 >= len(argv) || !strings.HasPrefix(argv[at+1], ".") || unknownWord(argv[at+1]) || unknownWord(chdir) || strings.HasPrefix(chdir, pwdMark) {
		return false
	}
	for _, dir := range dirs.dirs {
		if filepath.IsAbs(chdir) {
			dir = chdir
		} else {
			dir = filepath.Join(dir, chdir)
		}
		pkg, err := filepath.Rel(r.Root, filepath.Join(dir, argv[at+1]))
		if err != nil || !slices.ContainsFunc(r.Config.GoRun.Remote, func(named string) bool { return filepath.Clean(filepath.FromSlash(named)) == pkg }) {
			return false
		}
	}
	return true
}

// runsNamedGo reports whether argv, run in dir, has a program of go_run.remote
// in it, or in a script it starts. Such a program reads the tree
// as it likes, so it gets Git from its first run on: without it a check could
// pass for want of a repository. A step that goes there by remote: true, though
// graft has a reason to keep it, is not read to its end, and gets Git as well.
func (r *Runner) runsNamedGo(argv []string, dir string) bool {
	if r.Config == nil || len(r.Config.GoRun.Remote) == 0 {
		return false
	}
	s := &scriptScan{r: r, seen: map[string]bool{}}
	return s.step(envs.QuoteArgs(argv), dir) != "" || s.namedGo
}

// thisMachine is an address of the machine that reads it.
var thisMachine = regexp.MustCompile(`(?i)\blocalhost\b|\b127\.\d+\.\d+\.\d+\b|\b0\.0\.0\.0\b|\[::1\]|(?:^|[\s=])::1\b`)

// commentLine is a line of a script that is a comment as a whole; after other
// words a # may be part of an argument.
var commentLine = regexp.MustCompile(`(?m)^\s*#.*$`)

// pathInWord is what a program may take before a path in one word: -I../inc,
// @../args.
var pathInWord = regexp.MustCompile(`^(?:-[A-Za-z]|@)`)

// boundEnv is why the environment of task t keeps step s here when the step runs
// a program of go_run.remote.
func (sctx *scriptScan) boundEnv(s config.Step, dir string, args []string, t *config.Task) (string, error) {
	r := sctx.r
	if len(r.Config.GoRun.Remote) == 0 || t == nil || len(t.Env) == 0 {
		return "", nil
	}
	text := envs.QuoteArgs(expandArgs(s.Argv, args))
	if s.Shell != "" {
		var err error
		if text, err = envs.ShellArgs(s.Shell, args, nil); err != nil {
			return "", err
		}
	}
	// boundStep has read the step without the environment.
	scan := &scriptScan{r: r, name: stepName(s), seen: map[string]bool{}, env: t.Env, inputs: sctx.inputs}
	if why := scan.step(text, dir); why != "" || !scan.namedGo {
		return why, nil
	}
	for _, name := range slices.Sorted(maps.Keys(t.Env)) {
		value, err := dotenv.Expand(t.Env[name], r.lookup)
		if err != nil {
			return "", err
		}
		if why := scan.boundInputs("env "+name, value, workDirs{dirs: []string{dir}}); why != "" {
			return why, nil
		}
	}
	return "", nil
}

// boundInputs is why the text around a program of go_run.remote keeps it here:
// an address of this machine, or a path up from the tree in a flag, a variable
// or a redirection. Of any other command graft knows what it may need.
func (scan *scriptScan) boundInputs(name, text string, dirs workDirs) string {
	if address := thisMachine.FindString(text); address != "" {
		return name + " names " + address + ", a service of this machine"
	}
	for word := range strings.FieldsFuncSeq(text, func(c rune) bool { return shellDelimiter(c) || strings.ContainsRune("=<>,:", c) }) {
		path := pathInWord.ReplaceAllString(word, "")
		if !slices.Contains(strings.Split(path, "/"), "..") {
			continue
		}
		if strings.Contains(path, "$") {
			return name + " names " + word + ", which may be outside the work tree"
		}
		for _, abs := range dirs.paths(path) {
			if outsideTree(scan.r.Root, abs) != "" {
				scan.reference(name, word, abs)
			}
		}
	}
	return ""
}

// printsFixDiff reports whether go fix only prints its diff: -diff is its one
// flag. The words of a script go on past the packages, with a redirection
// say; go reads no flag there.
func printsFixDiff(args []string) bool {
	return len(args) > 0 && args[0] == "-diff" && (len(args) == 1 || !strings.HasPrefix(args[1], "-") && !strings.ContainsAny(args[1], "$`"))
}

// discardsBuild reports whether the go build command of args, go's global flags
// among them, compiles a tree of packages and keeps no result: a pattern with
// "..." and no -o. Go writes a program there only when the pattern matches one
// package and it is main; the host's writes are then seen and the step is
// repeated here.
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

func buildsToNull(words []string) bool {
	for i, w := range words {
		if w == "-o=/dev/null" || w == "-o" && i+1 < len(words) && words[i+1] == "/dev/null" {
			return true
		}
	}
	return false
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

// interpreterOptions are the options of an interpreter that say where its
// program is. One-letter options may stand together, as in perl -lane.
type interpreterOptions struct {
	code  string // the rest of the argument, or the next one, is the program
	takes string // the rest of the argument, or the next one, is a value
	rest  string // the rest of the argument is a value
	// longCode and longTakes are the same for --options.
	longCode, longTakes []string
}

var (
	pythonOptions = interpreterOptions{code: "cm", takes: "WX", longTakes: []string{"check-hash-based-pycs"}}
	perlOptions   = interpreterOptions{code: "eE", takes: "I", rest: "CDFMVdimx"}
	rubyOptions   = interpreterOptions{code: "e", takes: "CEIr", rest: "FKix",
		longTakes: []string{"encoding", "external-encoding", "internal-encoding", "enable", "disable"}}
	nodeOptions = interpreterOptions{code: "ep", takes: "Cr", longCode: []string{"eval", "print"},
		longTakes: []string{"require", "import", "loader", "experimental-loader", "conditions", "input-type", "env-file", "title"}}
)

func interpreterOption(interpreter, arg string) (inline, takesValue bool) {
	switch interpreter {
	case "node":
		return nodeOptions.read(arg)
	case "perl":
		return perlOptions.read(arg)
	case "ruby":
		return rubyOptions.read(arg)
	}
	return pythonOptions.read(arg)
}

// read reports whether the program is in the arguments themselves, and whether
// the next argument is the value of arg.
func (o interpreterOptions) read(arg string) (inline, takesValue bool) {
	if long, ok := strings.CutPrefix(arg, "--"); ok {
		name, _, given := strings.Cut(long, "=")
		return slices.Contains(o.longCode, name), !given && slices.Contains(o.longTakes, name)
	}
	for i, letter := range arg[1:] {
		switch {
		case strings.ContainsRune(o.code, letter):
			return true, false
		case strings.ContainsRune(o.takes, letter):
			return false, i+2 == len(arg)
		case strings.ContainsRune(o.rest, letter):
			return false, false
		}
	}
	return false, false
}

func (r *Runner) boundFileLabel(path string) string {
	rel, err := filepath.Rel(r.Root, path)
	if err != nil || strings.HasPrefix(rel, "..") {
		rel = path
	}
	return filepath.ToSlash(rel)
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

// boundShellText is why the words of shell text keep it here.
func (scan *scriptScan) boundShellText(name, text string) string {
	code := shellCode(text)
	return scan.boundWordsOf(name, code, withoutAddresses(code))
}

// boundWordsOf is why the words of a text of any language, its comments taken
// out, keep it here: a machine command by its bare name or an absolute path, a
// path outside the tree or the home directory. paths is the text to look for
// paths in. The names of ownPrograms are words of a language or of a path too:
// only a command graft reads counts for them.
func (scan *scriptScan) boundWordsOf(name, text, paths string) string {
	for word := range strings.FieldsFuncSeq(text, shellDelimiter) {
		command := filepath.Base(word)
		if slices.Contains(ownPrograms, command) || word != command && !filepath.IsAbs(word) {
			continue
		}
		if why := scan.r.machineCommandReason(command); why != "" {
			return name + " runs " + command + ": " + why
		}
	}
	return scan.boundTextReferences(name, text, paths)
}

// argvCode is the words of a step without the comments in them.
func argvCode(argv []string) string {
	code := make([]string, len(argv))
	for i, arg := range argv {
		code[i] = shellComment.ReplaceAllString(arg, "$1")
	}
	return strings.Join(code, " ")
}

// boundTextReferences is why a name of .git or the home directory in text, or of
// a path in paths, which is text without what only looks as one, keeps it here.
func (scan *scriptScan) boundTextReferences(name, text, paths string) string {
	r := scan.r
	if !r.hostHasGit() && (r.remoteHeavy == nil || len(r.remoteHeavy.RunGit) == 0) && shellGit.MatchString(text) {
		return name + " names .git, which the host's copy of the tree does not have"
	}
	if shellHome.MatchString(text) {
		return name + " names the home directory, which the host hides"
	}
	for _, m := range shellPath.FindAllStringSubmatch(paths, -1) {
		if outside := outsideTree(r.Root, m[1]); outside != "" {
			scan.reference(name, outside, outside)
		}
	}
	return ""
}

func shellDelimiter(r rune) bool {
	return unicode.IsSpace(r) || strings.ContainsRune(";&|()`'\"{}", r)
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
