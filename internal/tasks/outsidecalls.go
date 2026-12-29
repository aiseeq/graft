package tasks

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/aiseeq/akit/v2/shellcmd"
	"github.com/aiseeq/graft/v2/internal/proc"
)

// In other languages collect named inputs only. A failed read or a
// write beside one of them is handled by the host wrapper.
var literalRead = regexp.MustCompile(`\b(?:open|readFile(?:Sync)?|Path)\s*\(\s*["']([^"'\n]+)["']`)

func (s *scriptScan) otherInputs(text string, t shellText) string {
	if s.inputs == nil {
		return ""
	}
	words := slices.Clone(t.params)
	for _, m := range literalRead.FindAllStringSubmatch(otherComment.ReplaceAllString(text, "$1"), -1) {
		words = append(words, m[1])
	}
	for _, word := range words {
		for _, path := range t.dirs.paths(word) {
			if outsideTree(s.r.Root, path) != "" {
				if why := s.input(path); why != "" {
					return why
				}
			}
		}
	}
	return ""
}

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
		if why := c.leafArgument(program, base, args, i, word, dirs); why != "" {
			return why
		}
	}
	return ""
}

func (c *callReader) leafArgument(program, base string, args []string, i int, word string, dirs workDirs) string {
	path := word
	if strings.HasPrefix(word, "-") {
		if _, value, ok := strings.Cut(word, "="); ok {
			path = value
		} else {
			path = pathInWord.ReplaceAllString(word, "")
		}
	}
	if !filepath.IsAbs(path) && !slices.Contains(strings.Split(path, "/"), "..") {
		return ""
	}
	if unknownWord(path) && !filepath.IsAbs(path) {
		return "" // boundInputs checks expansions around go run
	}
	if !filepath.IsAbs(path) && dirs.unknown {
		return ""
	}
	paths := dirs.paths(path)
	return c.leafPaths(program, base, args, i, word, path, paths)
}

func (c *callReader) leafPaths(program, base string, args []string, i int, word, path string, paths []string) string {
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
		if scriptArgument(program, base) && !outputArgument(args, i) {
			c.reference(c.name, path, abs)
			continue
		}
		if !readsArgument(base, args, i) {
			if strings.HasPrefix(word, "-") && !strings.Contains(word, "=") {
				path = word
			}
			return c.in(c.name + " names " + path + ", outside the work tree, which " + base + " may write")
		}
		read := c.readOther
		if base == "go" && !strings.HasSuffix(word, ".go") {
			read = c.readInput // -overlay
		}
		if _, why := read(abs, path, false); why != "" {
			return c.in(why)
		}
	}
	return ""
}

func scriptArgument(program, base string) bool {
	return slices.Contains(shells, base) || base == "source" || base == "." ||
		base == "make" || base == "gmake" || scriptInterpreters[base] ||
		strings.HasPrefix(base, "python3.") || strings.ContainsRune(program, '/') && (!filepath.IsAbs(program) || outsideTree("", program) != "")
}

func outputArgument(args []string, i int) bool {
	arg := args[i]
	return i > 0 && slices.Contains([]string{"-o", "--output", "--out"}, args[i-1]) ||
		strings.HasPrefix(arg, "-o/") || strings.HasPrefix(arg, "-o=") ||
		strings.HasPrefix(arg, "--output=") || strings.HasPrefix(arg, "--out=")
}

// Only commands with known input operands qualify. In particular a file
// already seen as an input may also be a destination later in the script.
func readsArgument(base string, args []string, i int) bool {
	arg := args[i]
	if outputArgument(args, i) {
		return false
	}
	switch base {
	case "cat", "head", "tail", "wc", "less", "more", "stat", "file", "od", "strings",
		"sha1sum", "sha256sum", "sha512sum", "md5sum", "cksum", "cmp", "diff", "cut",
		"grep", "egrep", "fgrep", "rg", "jq", "paste", "tr", "sort", "gofmt", "goimports":
		return true
	case "[", "test":
		return i > 0 && args[i-1] == "-f"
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
			if _, why := c.readOther(path, word, false); why != "" {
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
	if name == "" || unknownWord(name) || dirs.unknown || dirs.missing {
		return "" // generated at run time, for example in a mktemp directory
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
