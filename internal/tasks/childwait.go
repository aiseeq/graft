package tasks

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"

	"github.com/aiseeq/graft/v2/internal/stats"
)

// Each step owns a journal. A nested graft reports its outer task to that
// journal; its own steps get a different journal, so each wait travels once
// through each level of the process tree.
const childWaitEnv = "GRAFT_CHILD_WAITS"

type childWaits struct{ path string }

// childHost is a line of the journal beside those of the waits, which are bare
// lists: when the steps of the nested task ran on another machine.
type childHost struct {
	Host []stats.WaitSpan `json:"host"`
}

func prepareChildWaits(cmd *exec.Cmd, log io.Writer) *childWaits {
	f, err := os.CreateTemp("", "graft-child-waits-*")
	if err != nil {
		fmt.Fprintf(log, "graft: cannot track nested waits: %v\n", err)
		return nil
	}
	_ = f.Close()
	w := &childWaits{path: f.Name()}
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = append(cmd.Env, childWaitEnv+"="+w.path)
	return w
}

func (w *childWaits) close(log io.Writer) {
	if w == nil {
		return
	}
	if err := os.Remove(w.path); err != nil {
		fmt.Fprintf(log, "graft: cannot remove nested waits: %v\n", err)
	}
}

func reportChildWait(use stats.Usage, log io.Writer) {
	path := os.Getenv(childWaitEnv)
	if path == "" {
		return
	}
	var lines []any
	if use.Wait > 0 {
		lines = append(lines, use.WaitSpans)
	}
	if len(use.HostSpans) > 0 {
		lines = append(lines, childHost{Host: use.HostSpans})
	}
	if err := appendLines(path, lines); err != nil {
		fmt.Fprintf(log, "graft: cannot report nested wait: %v\n", err)
	}
}

// appendLines adds each value to the file at path as a line of JSON.
func appendLines(path string, values []any) error {
	if len(values) == 0 {
		return nil
	}
	var data []byte
	for _, v := range values {
		b, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("encoding child wait record: %w", err)
		}
		data = append(append(data, b...), '\n')
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return fmt.Errorf("opening child wait journal: %w", err)
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}

func (w *childWaits) addTo(use *stats.Usage, log io.Writer) {
	if w == nil {
		return
	}
	f, err := os.Open(w.path)
	if err != nil {
		fmt.Fprintf(log, "graft: cannot read nested waits: %v\n", err)
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 4096), 8<<20)
	for sc.Scan() {
		var spans []stats.WaitSpan
		var away childHost
		var line any = &spans
		if bytes.HasPrefix(sc.Bytes(), []byte("{")) {
			line = &away
		}
		if err := json.Unmarshal(sc.Bytes(), line); err != nil {
			fmt.Fprintf(log, "graft: cannot read nested wait: %v\n", err)
			continue
		}
		use.WaitSpans = append(use.WaitSpans, spans...)
		use.HostSpans = append(use.HostSpans, away.Host...)
	}
	use.UnionWaits()
	if err := sc.Err(); err != nil {
		fmt.Fprintf(log, "graft: cannot read nested waits: %v\n", err)
	}
}
