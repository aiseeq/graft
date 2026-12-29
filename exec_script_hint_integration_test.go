package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/tasks"
)

// TestExecScriptTextHint: graft exec names the command that sends a script from
// outside the work tree to the host, with its own flags but --local, runs the
// script here all the same, and says nothing where the caller keeps heavy work
// here.
func TestExecScriptTextHint(t *testing.T) {
	t.Parallel()
	f, state := userRemoteRepo(t, "  none:\n    run: ['true']\n")
	cfgDir := t.TempDir()
	writeUserConfig(t, cfgDir, "remote_heavy: {host: pc, up: ['true'], run: [sh, "+
		yamlQuote(filepath.Join(state, "tree-run.sh"))+", --tree, '{root}', --], threads: 8, when: always}\n")
	writeFile(t, filepath.Join(state, "tree-run.sh"), `echo "$*" >> "`+filepath.Join(state, "calls")+`"`+"\nshift 3\nexec \"$@\"\n")
	f.env = append(f.env, "XDG_CONFIG_HOME="+cfgDir)
	linked := filepath.Join(t.TempDir(), "scripts")
	if err := os.Symlink(t.TempDir(), linked); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(linked, "a check.sh")
	writeFile(t, script, "echo \"ran heavy=$GRAFT_HEAVY\"\n")

	const hint = "graft: exec: given as text, the script goes to pc;"
	printed := ""
	for _, c := range []struct{ flags, want []string }{
		{[]string{"--heavy"}, []string{"graft exec --heavy -- bash -e -c"}},
		{[]string{"--heavy", "--local", "--env", "FLAG", "--past-load", "asked for"}, []string{"GRAFT_HEAVY=local (--local)", "graft exec --heavy --env FLAG --past-load 'asked for' -- bash -e -c"}},
	} {
		out, code := f.graft("", append(append([]string{"exec"}, c.flags...), "--", "bash", "-e", script)...)
		if code != 0 || !strings.Contains(out, "\nran heavy=") || strings.Count(out, hint) != 1 {
			t.Fatalf("%q: exit %d, want the script's run and one hint\n%s", c.flags, code, out)
		}
		for _, want := range c.want {
			if !strings.Contains(out, want) {
				t.Errorf("%q: no %q in\n%s", c.flags, want, out)
			}
		}
		_, printed, _ = strings.Cut(out, "stay there: ")
		printed, _, _ = strings.Cut(printed, "\n")
	}

	command := strings.Replace(printed, "graft exec", "'"+graftBin+"' exec", 1)
	if out, code := f.exec(f.work, "", "bash", "-c", command); code != 0 || !strings.Contains(out, "heavy, on pc") || !strings.Contains(out, "ran heavy=local") || strings.Contains(out, hint) {
		t.Errorf("%s: exit %d\n%s", command, code, out)
	}

	f.env = append(f.env, tasks.HeavyEnv+"=local")
	for _, flags := range [][]string{{"--heavy"}, {"--heavy", "--local"}} {
		if out, code := f.graft("", append(append([]string{"exec"}, flags...), "--", "bash", script)...); code != 0 || strings.Contains(out, hint) {
			t.Errorf("%s=local %q: exit %d\n%s", tasks.HeavyEnv, flags, code, out)
		}
	}
}
