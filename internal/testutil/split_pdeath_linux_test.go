//go:build linux

package testutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	akitproc "github.com/aiseeq/akit/v2/proc"
)

func kill(pid int) error {
	_, err := akitproc.StopChild(pid, 0, func() error { return syscall.Kill(pid, syscall.SIGKILL) })
	return err
}

func TestSplitTestsPartsDieWithParent(t *testing.T) {
	dir := t.TempDir()
	root := repositoryRoot(t)
	writeProbe(t, dir, root, `package probe
import ("fmt"; "os"; "path/filepath"; "testing")
func waitPart(t *testing.T, name string) {
 t.Helper()
 path := filepath.Join(os.Getenv("GRAFT_TEST_SPLIT_PID_DIR"), name)
 if err := os.WriteFile(path, []byte(fmt.Sprint(os.Getpid())), 0600); err != nil { t.Fatal(err) }
 select {}
}
func TestAlpha(t *testing.T) { waitPart(t, "alpha") }
func TestBeta(t *testing.T) { waitPart(t, "beta") }
`)
	binary := filepath.Join(dir, "probe.test")
	build := exec.Command("go", "test", "-c", "-o", binary)
	build.Dir = dir
	build.Env = append(os.Environ(), "GOWORK=off")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build probe binary: %v\n%s", err, output)
	}
	cmd := exec.Command(binary)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "GRAFT_TEST_SPLIT_PID_DIR="+dir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pids := make([]int, 0, 2)
	for _, name := range []string{"alpha", "beta"} {
		path := filepath.Join(dir, name)
		deadline := time.Now().Add(10 * time.Second)
		for {
			data, err := os.ReadFile(path)
			if err == nil {
				pid, parseErr := strconv.Atoi(strings.TrimSpace(string(data)))
				if parseErr != nil {
					t.Fatal(parseErr)
				}
				pids = append(pids, pid)
				break
			}
			if time.Now().After(deadline) {
				_ = kill(cmd.Process.Pid)
				_, _ = cmd.Process.Wait()
				t.Fatalf("part %s did not start", name)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	// The parent alone: a stop of its tree would kill the parts itself.
	if err := cmd.Process.Kill(); err != nil { //nolint:raw-process-kill // the test is what the parts do when nobody stops them
		t.Fatal(err)
	}
	_, _ = cmd.Process.Wait()
	for _, pid := range pids {
		deadline := time.Now().Add(5 * time.Second)
		for syscall.Kill(pid, 0) == nil && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if err := syscall.Kill(pid, 0); err == nil {
			_ = kill(pid)
			t.Fatalf("split child %d survived its parent", pid)
		}
	}
}
