package tasks

import (
	"context"
	"fmt"
	"os/exec"
	"testing"
)

type r2FailWriter struct{}

func (r2FailWriter) Write([]byte) (int, error) { return 0, fmt.Errorf("synthetic destination failure") }
func TestR2DestinationFailure(t *testing.T) {
	cmd := exec.Command("sh", "-c", "printf sentinel")
	cmd.Stdout = r2FailWriter{}
	_, err := (&Runner{}).measureWithCapture(context.Background(), cmd, "probe", true, nil)
	t.Logf("destination failure returned: %v", err)
	if err == nil {
		t.Error("destination error was silently discarded")
	}
}
