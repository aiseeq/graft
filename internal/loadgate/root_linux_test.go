package loadgate

import (
	"fmt"
	"os/exec"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/proc"
)

func TestRushZombieRootIsDead(t *testing.T) {
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	}()
	pid := cmd.Process.Pid
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		stat, err := proc.ReadProcessStat(pid)
		if err != nil {
			t.Fatal(err)
		}
		if stat.State != "Z" {
			continue
		}
		t.Setenv(RootEnv, fmt.Sprintf("%d:%d", pid, stat.StartTime))
		if live, err := nestedRoot(); live || err != nil {
			t.Fatalf("zombie root: live %t, error %v", live, err)
		}
		return
	}
	t.Fatal("child did not become a zombie before being reaped")
}
