package tasks

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"strings"
	"testing"
)

func TestR2HostMarkersInReason(t *testing.T) {
	var dest bytes.Buffer
	cmd := exec.Command("sh", "-c", "printf 'actual failure\\n\\036graft-host-wrote:/remote/generated-file\\n' >&2; exit 1")
	cmd.Stderr = &dest
	var records []heldRecord
	r := &Runner{Stderr: io.Discard, frames: []*frame{{}}, heldRecords: &records, hostLists: map[*exec.Cmd]*hostWrites{cmd: {}}}
	_, err := r.measureWithCapture(context.Background(), cmd, "probe", true, nil)
	if err == nil || len(records) != 1 {
		t.Fatalf("err=%v records=%d", err, len(records))
	}
	t.Logf("visible stderr=%q recorded reason=%q", dest.String(), records[0].reason)
	if strings.Contains(records[0].reason, "graft-host-wrote") {
		t.Error("internal host marker in recorded reason")
	}
}
