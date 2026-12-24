package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/stats"
)

// TestLoadOrderKeepsWhatHeavyRunsCost: with load.order: cost the record of a
// heavy run has the forecast its place came from beside what it took: nothing
// is known of the first run of a command, and that run tells the next one. The
// arguments of a task are a part of its command: with others the profile tells.
// Without the key no cost is kept.
func TestLoadOrderKeepsWhatHeavyRunsCost(t *testing.T) {
	exec := []string{"exec", "--heavy", "--", helperBin, "ok"}
	one, other := []string{"run", "suite", "--", "TestOne"}, []string{"run", "suite", "--", "TestOther"}
	for _, tc := range []struct {
		name, load string
		runs       [][]string
		want       []string
	}{
		{"cost", "order: cost", [][]string{exec, exec, exec}, []string{"none", "step", "step"}},
		{"cost of a task", "order: cost", [][]string{one, one, other, one}, []string{"none", "step", "profile", "step"}},
		{"arrival", "", [][]string{exec, exec, exec}, []string{"", "", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, statsFile := statsRepo(t, "tasks:\n  suite:\n    heavy: true\n    run: ["+helperStep("ok", "{args}")+"]\n")
			if tc.load != "" {
				userConfig := filepath.Join(t.TempDir(), "user-config")
				writeFile(t, filepath.Join(userConfig, "graft", "config.yaml"), strings.Replace(testLoadConfig, "}", ", "+tc.load+"}", 1))
				writeTestPressure(t, userConfig)
				f.env = append(f.env, "XDG_CONFIG_HOME="+userConfig, "APPDATA="+userConfig)
			}
			for _, run := range tc.runs {
				if out, code := f.graft("", run...); code != 0 {
					t.Fatalf("graft %q: exit %d\n%s", run, code, out)
				}
			}
			var got []string
			records, _, err := stats.Load(statsFile, time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			for _, rec := range records {
				if rec.Kind != stats.KindTask {
					continue
				}
				got = append(got, rec.ForecastBy)
				if (rec.CoreS > 0) != (tc.load != "") || (rec.ForecastCoreS > 0) != (tc.load != "") {
					t.Errorf("record has cost %g, forecast %g", rec.CoreS, rec.ForecastCoreS)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("forecasts by %q; want %q", got, tc.want)
			}
			_, err = os.Stat(filepath.Join(filepath.Dir(statsFile), "heavy-history", "cost"))
			if (err == nil) != (tc.load != "") {
				t.Errorf("cost history: %v", err)
			}
		})
	}
	f, _ := statsRepo(t, "tasks:\n  suite:\n    heavy: true\n    run: ["+helperStep("ok", "{args}")+"]\n")
	userConfig := filepath.Join(t.TempDir(), "user-config")
	writeFile(t, filepath.Join(userConfig, "graft", "config.yaml"), "load: {order: cheap}\n")
	f.env = append(f.env, "XDG_CONFIG_HOME="+userConfig, "APPDATA="+userConfig)
	if out, code := f.graft("", "exec", "--heavy", "--", helperBin, "ok"); code == 0 || !strings.Contains(out, "load.order") {
		t.Errorf("an unknown order: exit %d\n%s", code, out)
	}
}
