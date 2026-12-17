package tasks

import (
	"os"
	"path/filepath"
	"strings"
)

func isGlintCheck(argv []string) bool {
	return len(argv) > 1 && filepath.Base(argv[0]) == "glint" && argv[1] == "check"
}

// Global options can move the working directory before glint even
// selects a subcommand. Never pass them to the host as a generic program.
func glintGlobalFlags(argv []string) bool {
	return len(argv) > 1 && filepath.Base(argv[0]) == "glint" && strings.HasPrefix(argv[1], "-")
}

// glintOption counts the words of a known check option. Unknown options,
// including directory changes, keep the command here. Only report formats
// are allowed for -o, never a path.
func glintOption(args []string) int {
	flag, value, inline := strings.Cut(args[0], "=")
	if !inline && strings.HasPrefix(flag, "-o") && len(flag) > 2 {
		flag, value, inline = "-o", flag[2:], true
	}
	switch flag {
	case "--no-color", "--no-cache", "--debug", "--timing", "--tolerate-broken-packages", "-v", "--verbose":
		if !inline || value == "true" || value == "false" {
			return 1
		}
	case "-o", "--output", "-s", "--min-severity", "-r", "--rule", "-c", "--category", "-j", "--jobs":
		n := 1
		if !inline && len(args) > 1 {
			value, n = args[1], 2
		}
		if flag == "-o" || flag == "--output" {
			if value == "console" || value == "json" || value == "summary" {
				return n
			}
		} else if value != "" && !strings.Contains(value, "/") && !strings.HasPrefix(value, "-") {
			return n
		}
	}
	return 0
}

// Root.Stat follows relative links within the tree but refuses absolute
// links and escapes through intermediate directories.
func (r *Runner) glintInputsHere(dir string, args []string) string {
	root, err := os.OpenRoot(r.Root)
	if err != nil {
		return "opening glint work tree: " + err.Error()
	}
	defer root.Close()
	cwd, err := filepath.Rel(r.Root, dir)
	if err != nil {
		return "locating glint directory: " + err.Error()
	}
	if glintExcluded(cwd) {
		return "glint starts in a directory missing from the host copy"
	}
	if _, err := root.Stat(cwd); err != nil {
		return "checking glint directory: " + err.Error()
	}
	for len(args) > 0 {
		arg := args[0]
		if strings.HasPrefix(arg, "-") {
			n := glintOption(args)
			if n == 0 {
				return "unverified glint option " + arg
			}
			args = args[n:]
			continue
		}
		args = args[1:]
		if arg == "..." {
			arg = "."
		}
		path := strings.TrimSuffix(arg, "/...")
		if path == "" || strings.Contains("/"+path+"/", "/../") {
			return "unverified glint input " + arg
		}
		// A host can mount its copy elsewhere. Only the verified
		// executable has an absolute destination there.
		if filepath.IsAbs(path) {
			return "absolute glint input " + arg
		}
		path = filepath.Join(cwd, path)
		if !filepath.IsLocal(path) || glintExcluded(path) {
			return "glint input " + arg + " is outside the work tree"
		}
		if _, err := root.Stat(path); err != nil {
			return "checking glint input " + arg + ": " + err.Error()
		}
	}
	return ""
}
