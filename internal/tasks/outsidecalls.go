package tasks

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/graft/v2/internal/proc"
)

var scriptNeighbour = regexp.MustCompile(`\b(?:__file__|__dirname|__filename|import\s*\.\s*meta|require_relative)\b|\b(?:require|import|from)\s*\(?\s*["']\.\.?/|\bfrom\s+\.`)

// Only literal read operations and direct references to positional
// arguments are understood in languages we do not parse. In particular,
// open with a computed mode is not evidence of a read.
var otherRead = regexp.MustCompile(`\b(open|readFile(?:Sync)?|Path)\s*\(\s*(?:["']([^"'\n]+)["']|(sys|process)\.argv\[(\d+)\])\s*(\)\.read_|\)|,\s*["']r[bt]?["']\s*\)|,)`)
var otherWrite = regexp.MustCompile(`(?i)\b(?:write\w*|appendFile\w*|createWriteStream|rename\w*|unlink\w*|truncate\w*|remove|copyFile\w*)\s*\(|\bopen\s*\([^\n)]*,\s*['"][^'"]*[wax+]`)

func (s *scriptScan) otherInputs(text string, t shellText) string {
	if s.inputs == nil {
		return ""
	}
	code := otherComment.ReplaceAllString(text, "$1")
	paths := map[string]bool{}
	for _, m := range otherRead.FindAllStringSubmatch(code, -1) {
		method, word, source, index, end := m[1], m[2], m[3], m[4], m[5]
		if method == "Path" && end != ").read_" || method == "open" && end == "," {
			continue
		}
		if source != "" {
			i, err := strconv.Atoi(index)
			if err != nil {
				continue
			}
			if source == "process" {
				i--
			}
			if i < 1 || i > len(t.params) {
				continue
			}
			word = t.params[i-1]
		}
		for _, path := range t.dirs.paths(word) {
			if outsideTree(s.r.Root, path) != "" {
				paths[path] = true
			}
		}
	}
	for _, arg := range t.params {
		for _, path := range t.dirs.paths(arg) {
			if outsideTree(s.r.Root, path) != "" && !paths[path] {
				return s.name + " names " + path + ", outside the work tree, which the script may write"
			}
		}
	}
	if len(paths) > 0 && otherWrite.MatchString(code) {
		return s.name + " may write an outside file"
	}
	for path := range paths {
		if why := s.input(path); why != "" {
			return why
		}
	}
	return ""
}

// A script's arguments are accounted for by the commands that read them.
// A language whose arguments we cannot follow gets no such assumption.
func (c *callReader) leavesTree(program string, args []string, offset int) string {
	if c.inputs == nil || c.guess || c.r.Root == "" {
		return ""
	}
	dirs := c.dirsAt(offset)
	base := filepath.Base(program)
	argv := append([]string{program}, args...)
	if _, via := shellcmd.Unwrap(argv); len(via) != 0 {
		// shellcmd reports the wrapped command separately.
		return ""
	}
	if _, ok := textPrograms[base]; ok {
		args = argvWithoutAddresses(argv)[1:]
	}
	goAt, goDirs := -1, dirs
	if base == "go" {
		at, dir := proc.GoSubcommand(argv)
		if at > 0 && proc.GoLoadsPackages(argv[at]) {
			goAt = at
			if dir != "" {
				goDirs.dirs = dirs.paths(dir)
				goDirs.unknown = unknownWord(dir) || dirs.unknown && !filepath.IsAbs(dir)
			}
			if why := c.overlay(args[at:], goDirs); why != "" {
				return c.in(why)
			}
		}
	}
	textAt := -1
	if slices.Contains(shells, base) {
		if run := readShellArgs(base, args); run.from == shellRunsText {
			textAt = len(args) - len(run.params) - 1
		}
	}
	for i, word := range args {
		if i == goAt {
			dirs = goDirs
		}
		if i == textAt {
			continue // read as commands by shell
		}
		path := word
		if strings.HasPrefix(word, "-") {
			if _, value, ok := strings.Cut(word, "="); ok {
				path = value
			} else {
				path = pathInWord.ReplaceAllString(word, "")
			}
		}
		if !filepath.IsAbs(path) && !slices.Contains(strings.Split(path, "/"), "..") {
			continue
		}
		if unknownWord(path) && !filepath.IsAbs(path) {
			continue // boundInputs checks expansions around go run
		}
		if !filepath.IsAbs(path) && dirs.unknown {
			continue
		}
		paths := dirs.paths(path)
		inside := slices.ContainsFunc(paths, func(p string) bool { return outsideTree(c.r.Root, p) == "" })
		for _, abs := range paths {
			if outsideTree(c.r.Root, abs) == "" {
				continue
			}
			if inside {
				// dirsAt also keeps the directory before each cd.
				if _, err := os.Lstat(abs); base == "cd" || os.IsNotExist(err) {
					continue
				}
			}
			if scriptArgument(program, base) {
				c.reference(c.name, path, abs)
				continue
			}
			if !readsArgument(base, args, i) {
				if strings.HasPrefix(word, "-") && !strings.Contains(word, "=") {
					path = word
				}
				return c.in(c.name + " names " + path + ", outside the work tree, which " + base + " may write")
			}
			if _, why := c.readInput(abs, path, false); why != "" {
				return c.in(why)
			}
		}
	}
	return ""
}

func scriptArgument(program, base string) bool {
	return slices.Contains(shells, base) || base == "source" || base == "." ||
		base == "make" || base == "gmake" || scriptInterpreters[base] ||
		strings.HasPrefix(base, "python3.") || strings.ContainsRune(program, '/') && (!filepath.IsAbs(program) || outsideTree("", program) != "")
}

// Only commands with known input operands qualify. In particular a file
// already seen as an input may also be a destination later in the script.
func readsArgument(base string, args []string, i int) bool {
	arg := args[i]
	if i > 0 && slices.Contains([]string{"-o", "--output", "--out"}, args[i-1]) ||
		strings.HasPrefix(arg, "-o/") || strings.HasPrefix(arg, "-o=") ||
		strings.HasPrefix(arg, "--output=") || strings.HasPrefix(arg, "--out=") {
		return false
	}
	switch base {
	case "cat", "head", "tail", "wc", "less", "more", "stat", "file", "od", "strings",
		"sha1sum", "sha256sum", "sha512sum", "md5sum", "cksum", "cmp", "diff", "cut",
		"grep", "egrep", "fgrep", "rg", "jq", "paste", "tr", "sort", "gofmt", "goimports":
		return true
	case "sed":
		return !slices.ContainsFunc(args, func(arg string) bool {
			return strings.HasPrefix(arg, "-i") || strings.HasPrefix(arg, "--in-place") || strings.Contains(arg, "w ")
		})
	case "cp", "install":
		return len(args) == 2 && i == 0
	case "go":
		return strings.HasPrefix(arg, "-overlay=") || strings.HasPrefix(arg, "--overlay=") ||
			i > 0 && (args[i-1] == "-overlay" || args[i-1] == "--overlay") ||
			strings.HasSuffix(arg, ".go") && !slices.Contains(args[:i], "-args")
	}
	return false
}

func (c *callReader) readPath(word string, dirs workDirs) string {
	for _, path := range dirs.paths(word) {
		if outsideTree(c.r.Root, path) != "" {
			if _, why := c.readInput(path, word, false); why != "" {
				return c.in(why)
			}
		}
	}
	return ""
}

// Both the overlay and its non-empty replacement names are relative to
// go's working directory, including -C. Keys name virtual files.
func (c *callReader) overlay(args []string, dirs workDirs) string {
	if i := slices.Index(args, "-args"); i >= 0 {
		args = args[:i]
	}
	name, err := overlayName(args)
	if err != nil {
		return err.Error()
	}
	if name == "" {
		return ""
	}
	if unknownWord(name) || dirs.unknown || dirs.missing {
		return "cannot resolve -overlay " + name
	}
	for _, dir := range dirs.dirs {
		path := name
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		data, why := c.readInput(path, path, true)
		if why != "" {
			return "-overlay " + name + ": " + why
		}
		var doc struct{ Replace map[string]string }
		if err := json.Unmarshal(data, &doc); err != nil {
			return "parsing -overlay " + path + ": " + err.Error()
		}
		for _, key := range slices.Sorted(maps.Keys(doc.Replace)) {
			replacement := doc.Replace[key]
			if replacement == "" {
				continue
			}
			if !filepath.IsAbs(replacement) {
				replacement = filepath.Join(dir, replacement)
			}
			if _, why := c.readInput(replacement, replacement, false); why != "" {
				return "-overlay " + name + ": " + why
			}
		}
	}
	return ""
}
