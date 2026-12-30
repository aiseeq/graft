package tasks

import (
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
)

// TestShellRulesOfAkit: the file a script sources, the directory env starts a
// command in and what a redirection writes are read as the shell reads them.
func TestShellRulesOfAkit(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "sub", "run.sh"), "docker ps\n")
	writeTestFile(t, filepath.Join(root, "other", "run.sh"), "echo ok\n")
	writeTestFile(t, filepath.Join(root, "-lib"), "docker ps\n")
	r := &Runner{Root: root, Config: &config.Config{}, Stderr: io.Discard, remoteHeavy: &config.RemoteHeavy{Host: "hostA"}}
	for shell, want := range map[string]string{
		". sub/run.sh":                       "runs docker",
		"source -- sub/run.sh":               "runs docker",
		"source -p /usr/lib sub/run.sh":      "runs docker", // -p names the search path
		"source -p sub/run.sh":               "",            // no file is left
		"zsh -c 'source -lib'":               "runs docker", // a file in zsh, an option in bash
		"zsh -c 'source -none'":              "",
		"env -C sub sh run.sh":               "runs docker",
		"env --chdir=sub sh run.sh":          "runs docker",
		"env -C sub -C other sh run.sh":      "", // the last one counts
		"env -C other -C sub sh run.sh":      "runs docker",
		"env -u DIR -C sub sh run.sh":        "runs docker",
		"echo x > out.txt":                   "writes out.txt",
		"echo x >| out.txt":                  "writes out.txt",
		"echo x &>> out.txt":                 "writes out.txt",
		"echo x >& out.txt":                  "writes out.txt",
		"exec 3<> out.txt":                   "writes out.txt",
		"echo x > /dev/null":                 "",
		"echo x >&2":                         "",
		"zsh -c 'echo x 2>&out.txt'":         "writes out.txt",
		"exec 4>&1-":                         "",
		"cat < /dev/null 2>&1 > /dev/stdout": "",
	} {
		got := r.boundStep(config.Step{Shell: shell}, root, nil)
		if want == "" && got != "" || !strings.Contains(got, want) {
			t.Errorf("%s: %q, want %q", shell, got, want)
		}
	}
}
