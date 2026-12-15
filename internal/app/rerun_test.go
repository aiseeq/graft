package app

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/gittest"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestRerunLocks(t *testing.T) {
	root := t.TempDir()
	gittest.Run(t, root, "init", "-q")
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	data := fmt.Sprintf(`{"task":"e2e","rerun":true,"admitted":%q,"cores":1}`, time.Now().Add(-11*time.Minute).Format(time.RFC3339Nano))
	release, err := lock.Reserve(filepath.Join(cache, "graft"), "load.lock.*.admitted", []byte(data))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	var out bytes.Buffer
	a := &App{Dir: root, Stdout: &out}
	if err := a.Locks(t.Context()); err != nil || !strings.Contains(out.String(), "rerun e2e admitted ") || !strings.Contains(out.String(), " ago") || strings.Contains(out.String(), "no locks held") {
		t.Fatalf("locks: %v\n%s", err, out.String())
	}
}

func TestRerunStats(t *testing.T) {
	root := t.TempDir()
	gittest.Run(t, root, "init", "-q")
	var out bytes.Buffer
	recorder := stats.NewRecorder(&out)
	for _, priority := range []bool{true, false} {
		recorder.Write(stats.Record{Kind: stats.KindTask, Time: time.Now(), Task: "e2e", Project: root, Rerun: true, RerunPriority: priority, WallS: 20, WaitS: 17})
	}
	recorder.Write(stats.Record{Kind: stats.KindTask, Time: time.Now(), Task: "e2e", Project: root, WallS: 120})
	a := &App{Dir: root, Stdout: &out, Stderr: &out}
	if err := a.Stats(StatsOptions{Project: root, Task: "e2e"}); err != nil || !strings.Contains(out.String(), "reruns of e2e: 2 (1 priority), own time median 3.000s, p90 3.000s") {
		t.Fatalf("stats: %v\n%s", err, out.String())
	}
}
