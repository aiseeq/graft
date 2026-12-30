package app

import (
	"bufio"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestProcessPathsBelowTheLongestPath: the kernel does not name a working
// directory deeper than a path may be long, and one such process must not
// stop graft worktree clean; an ancestor inside the same tree stands for it.
func TestProcessPathsBelowTheLongestPath(t *testing.T) {
	root := t.TempDir()
	name := strings.Repeat("d", 250)
	cmd := exec.Command("sh", "-c", `i=0; while [ $i -lt 20 ]; do mkdir "$1" && cd -P "$1" 2>/dev/null || exit 1; i=$((i+1)); done; echo ready; read -r _`, "sh", name)
	cmd.Dir = root
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, readErr := bufio.NewReader(out).ReadString('\n')
	paths, pathsErr := processPaths()
	if err := in.Close(); err != nil {
		t.Error(err)
	}
	_ = cmd.Wait() // read fails at the end of the input
	if readErr != nil || line != "ready\n" {
		t.Fatalf("the shell did not get to its directory: %q, %v", line, readErr)
	}
	if pathsErr != nil {
		t.Fatal(pathsErr)
	}
	for dir, who := range paths {
		if strings.HasPrefix(dir, root+"/"+name) && slices.ContainsFunc(who, func(w string) bool { return strings.HasSuffix(w, "pid "+strconv.Itoa(cmd.Process.Pid)) }) {
			return
		}
	}
	t.Errorf("no directory under %s for pid %d", root, cmd.Process.Pid)
}
