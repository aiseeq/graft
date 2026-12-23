package tasks

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aiseeq/graft/v2/internal/config"
	"go.yaml.in/yaml/v3"
)

// pcTreesEnv names the file of absolute paths worker pc sends to the host
// beside the tree and mounts there at the same paths.
const pcTreesEnv = "WORKER_PC_TREES"

// pcTreesMax is the most entries worker pc takes from pcTreesEnv.
const pcTreesMax = 64

// glintTaskEnv looks a variable up as the step sees it: the task's env first.
func glintTaskEnv(t *config.Task) func(string) string {
	return func(name string) string {
		if t != nil {
			if v, ok := t.Env[name]; ok {
				return v
			}
		}
		return os.Getenv(name)
	}
}

// glintUserConfigDir is the directory glint takes its user configuration
// from (os.UserConfigDir), or why it cannot be named.
func glintUserConfigDir(env func(string) string) (string, string) {
	configDir := env("XDG_CONFIG_HOME")
	if configDir == "" {
		home := env("HOME")
		if home == "" {
			return "", "cannot locate glint user configuration"
		}
		configDir = filepath.Join(home, ".config")
	}
	if !filepath.IsAbs(configDir) || strings.Contains(configDir, "$") {
		return "", "cannot verify glint user configuration directory"
	}
	return filepath.Clean(configDir), ""
}

// glintUserInputs is what glint reads through its user configuration:
// config.yaml and the tickets_dir it names (rule exception-ticket-closed).
// The configuration's directory and an existing tickets_dir go to the host as
// WORKER_PC_TREES entries; the host wrapper checks it got the same before
// glint starts.
type glintUserInputs struct {
	dir     string // <config dir>/glint, "" when there is no config.yaml
	sum     string // SHA-256 of config.yaml
	tickets string // tickets_dir, "" when the configuration names none
	present bool   // tickets_dir is a directory here; else it does not exist
}

// glintUserInputs reads the glint user configuration the step's glint
// would read; why is not "" when graft cannot tell what glint reads through
// it, or cannot send that, so the step stays here.
func (r *Runner) glintUserInputs(t *config.Task) (glintUserInputs, string) {
	var in glintUserInputs
	configDir, why := glintUserConfigDir(glintTaskEnv(t))
	if why != "" {
		return in, why
	}
	dir := filepath.Join(configDir, "glint")
	path := filepath.Join(dir, "config.yaml")
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return in, ""
	}
	if err != nil {
		return in, "cannot inspect glint user configuration: " + err.Error() //nolint:fallback-return // An unknown configuration must keep the check here.
	}
	if !info.Mode().IsRegular() {
		return in, "glint user configuration is not a regular file"
	}
	if info, err := os.Lstat(dir); err != nil {
		return in, "cannot inspect glint user configuration directory: " + err.Error() //nolint:fallback-return // An unknown directory must keep the check here.
	} else if !info.IsDir() {
		return in, "glint user configuration directory is a link"
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return in, "cannot read glint user configuration: " + err.Error() //nolint:fallback-return // An unreadable configuration must keep the check here.
	}
	var cfg struct {
		TicketsDir string `yaml:"tickets_dir"`
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return in, "cannot parse glint user configuration: " + err.Error() //nolint:fallback-return // An unparseable configuration must keep the check here.
	}
	in.dir, in.sum = dir, fmt.Sprintf("%x", sha256.Sum256(data))
	if why := r.glintHostPath(dir); why != "" {
		return in, "glint user configuration directory " + why
	}
	if cfg.TicketsDir == "" {
		return in, ""
	}
	if !filepath.IsAbs(cfg.TicketsDir) {
		return in, "glint user configuration names a relative tickets_dir"
	}
	in.tickets = filepath.Clean(cfg.TicketsDir)
	info, err = os.Lstat(in.tickets)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return in, ""
	case err != nil:
		return in, "cannot inspect tickets_dir of glint user configuration: " + err.Error() //nolint:fallback-return // An unknown tickets_dir must keep the check here.
	case !info.IsDir():
		return in, "tickets_dir of glint user configuration is not a directory"
	}
	if why := r.glintHostPath(in.tickets); why != "" {
		return in, "tickets_dir of glint user configuration " + why
	}
	in.present = true
	return in, ""
}

// glintHostPath is why worker pc could not send path as an entry of its own:
// it overlaps the tree, or holds the home directory.
func (r *Runner) glintHostPath(path string) string {
	if pathWithin(path, r.Root) || pathWithin(r.Root, path) {
		return "overlaps the work tree"
	}
	if home, err := os.UserHomeDir(); err == nil && pathWithin(home, path) {
		return "holds the home directory"
	}
	return ""
}

// pathWithin reports whether path is dir or below it.
func pathWithin(path, dir string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// hostArgs are the arguments of hostGlintInputScript: the SHA-256 the host's
// config.yaml must have ("none" when there must be none, "!reason" to hand
// the step back), tickets_dir and whether it must be a directory there
// ("dir") or missing ("absent").
func (in glintUserInputs) hostArgs(why string) []string {
	switch {
	case why != "":
		return []string{"!" + why, "", ""}
	case in.dir == "":
		return []string{"none", "", ""}
	case in.tickets == "":
		return []string{in.sum, "", ""}
	case in.present:
		return []string{in.sum, in.tickets, "dir"}
	default:
		return []string{in.sum, in.tickets, "absent"}
	}
}

// trees are the paths the host needs at the same place: the configuration's
// directory and an existing tickets_dir.
func (in glintUserInputs) trees() []string {
	if in.dir == "" {
		return nil
	}
	if in.present {
		return []string{in.dir, in.tickets}
	}
	return []string{in.dir}
}

// addPCTrees makes worker pc, started as remote, send paths needed by the step:
// the file
// its WORKER_PC_TREES names already (relative to remote.Dir, as worker pc
// reads it) is merged with paths into a file of graft's, an entry inside
// another one folded, as worker pc refuses nested entries. The file is named
// by its content, so the same list is written once and never changes.
func addPCTrees(remote []string, dir string, paths []string) ([]string, error) {
	var entries []string
	if list, _ := lookupEnv(remote, pcTreesEnv); list != "" {
		if !filepath.IsAbs(list) {
			list = filepath.Join(dir, list)
		}
		data, err := os.ReadFile(list)
		if err != nil {
			return remote, fmt.Errorf("reading %s: %w", pcTreesEnv, err)
		}
		for line := range strings.Lines(string(data)) {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if !filepath.IsAbs(line) {
				return remote, fmt.Errorf("%s %s: %q is not an absolute path", pcTreesEnv, list, line)
			}
			entries = append(entries, filepath.Clean(line))
		}
	}
	for _, path := range paths {
		if slices.ContainsFunc(entries, func(e string) bool { return pathWithin(path, e) }) {
			continue
		}
		entries = slices.DeleteFunc(entries, func(e string) bool { return pathWithin(e, path) })
		entries = append(entries, path)
	}
	if len(entries) > pcTreesMax {
		return remote, fmt.Errorf("%s would have %d entries, worker pc takes at most %d", pcTreesEnv, len(entries), pcTreesMax)
	}
	body := "# paths needed by the step, for worker pc (WORKER_PC_TREES); written by graft\n" + strings.Join(entries, "\n") + "\n"
	cache, err := os.UserCacheDir()
	if err != nil {
		return remote, fmt.Errorf("locating the user cache directory: %w", err)
	}
	listDir := filepath.Join(cache, "graft", "pc-trees")
	file := filepath.Join(listDir, fmt.Sprintf("%x.paths", sha256.Sum256([]byte(body))))
	if old, err := os.ReadFile(file); err != nil || string(old) != body {
		if err := os.MkdirAll(listDir, 0o700); err != nil {
			return remote, fmt.Errorf("writing %s list: %w", pcTreesEnv, err)
		}
		tmp, err := os.CreateTemp(listDir, ".paths-*")
		if err != nil {
			return remote, fmt.Errorf("writing %s list: %w", pcTreesEnv, err)
		}
		_, werr := tmp.WriteString(body)
		cerr := tmp.Close()
		if err := errors.Join(werr, cerr); err != nil {
			_ = os.Remove(tmp.Name())
			return remote, fmt.Errorf("writing %s list: %w", pcTreesEnv, err)
		}
		if err := os.Rename(tmp.Name(), file); err != nil {
			_ = os.Remove(tmp.Name())
			return remote, fmt.Errorf("writing %s list: %w", pcTreesEnv, err)
		}
	}
	return append(remote, pcTreesEnv+"="+file), nil
}
