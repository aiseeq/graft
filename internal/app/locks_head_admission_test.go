package app

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/userconfig"
)

func TestLocksShowsReserveReasonWrittenByAdmission(t *testing.T) {
	cache, state, configHome, proc := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv(loadgate.ProcEnv, proc)
	writeHeadAdmissionProc(t, proc)
	pressureConfig := filepath.Join(configHome, "akit", "pressure.yaml")
	if err := os.MkdirAll(filepath.Dir(pressureConfig), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pressureConfig, []byte("runnable: 3\nmax_io_full: 10\nmax_swap_kbs: 1024\nswap_window: 20ms\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	if out, err := exec.Command("git", "init", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	reserve, err := lock.Reserve(filepath.Join(cache, "graft"), "load.lock.*.reserve", []byte(`{"cores":1}`))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reserve() }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, release, err := loadgate.WaitWithSettle(ctx, "synthetic", "projectA:exec", nil,
			userconfig.MachineLoad{Threads: 3, Poll: time.Millisecond}, filepath.Join(cache, "graft", "load.lock"), "", 0, 1, &bytes.Buffer{}, "")
		if release != nil {
			_ = release()
		}
		done <- err
	}()

	loadLockPath := filepath.Join(cache, "graft", "load.lock")
	waitTimeout := admissionEventTimeout(t)
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	var observed bool
	for !observed {
		items, err := lock.QueueDetails(context.Background(), loadLockPath)
		if err != nil {
			t.Fatal(err)
		}
		if len(items) == 1 && items[0].State != nil && items[0].State.Reason == loadgate.WhyReserve {
			holder, err := lock.TryAcquire(loadLockPath, "synthetic observer")
			if err != nil {
				t.Fatal(err)
			}
			if holder == nil {
				select {
				case err := <-done:
					cancel()
					t.Fatalf("admission returned before publishing reserve wait state: %v", err)
				case <-ticker.C:
				case <-waitTimeout:
					cancel()
					t.Fatal("admission did not publish reserve wait state on its head ticket")
				}
				continue
			}
			var output bytes.Buffer
			a := &App{Dir: root, Stdout: &output}
			if err := a.Locks(context.Background()); err != nil {
				_ = holder.Release()
				t.Fatal(err)
			}
			if err := holder.Release(); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{
				"lock load held by synthetic observer",
				"the load queue head graft synthetic (starting a heavy task)",
				"candidate 1.00 cores",
				"waits for reserve",
				"runnable 1 plus 1.0 of the live reserves plus 1.0 of this task reaches 3",
			} {
				if !strings.Contains(output.String(), want) {
					t.Fatalf("graft locks output = %q; want %q", output.String(), want)
				}
			}
			observed = true
			break
		}
		select {
		case err := <-done:
			cancel()
			t.Fatalf("admission returned before publishing reserve wait state: %v", err)
		case <-ticker.C:
		case <-waitTimeout:
			cancel()
			t.Fatal("admission did not publish reserve wait state on its head ticket")
		}
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("canceled admission unexpectedly succeeded")
		}
	case <-admissionEventTimeout(t):
		t.Fatal("canceled admission did not return")
	}
}

func admissionEventTimeout(t *testing.T) <-chan time.Time {
	t.Helper()
	const maxWait = 5 * time.Minute
	if deadline, ok := t.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining < maxWait {
			return time.After(remaining)
		}
	}
	return time.After(maxWait)
}

func writeHeadAdmissionProc(t *testing.T, root string) {
	t.Helper()
	var stat strings.Builder
	stat.WriteString("cpu  1 1 1 1\n")
	for i := range 22 {
		fmt.Fprintf(&stat, "cpu%d 1 1 1 1\n", i)
	}
	stat.WriteString("procs_running 2\n")
	files := map[string]string{
		"stat":                          stat.String(),
		"loadavg":                       "0.00 0.00 0.00 1/100 1\n",
		"meminfo":                       "Dirty: 1024 kB\nWriteback: 0 kB\n",
		"pressure/memory":               "some avg10=0.00 avg60=0.00 avg300=0.00 total=1\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=1\n",
		"pressure/io":                   "some avg10=0.00 avg60=0.00 avg300=0.00 total=1\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=1\n",
		"sys/vm/dirty_background_bytes": "67108864\n",
		"vmstat":                        "nr_free_pages 1\npswpin 0\npswpout 0\n",
	}
	for name, content := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
