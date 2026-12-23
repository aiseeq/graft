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
// is known of the first run, the profile tells the second and the command the
// third. Without the key no cost is kept.
func TestLoadOrderKeepsWhatHeavyRunsCost(t *testing.T) {
	for _, tc := range []struct {
		name, load string
		want       []string
	}{
		{"cost", "load: {settle: 10ms, interval: 10ms, poll: 20ms, order: cost}\n", []string{"none", "profile", "step"}},
		{"arrival", "", []string{"", "", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, statsFile := statsRepo(t, "")
			if tc.load != "" {
				userConfig := filepath.Join(t.TempDir(), "user-config")
				writeFile(t, filepath.Join(userConfig, "graft", "config.yaml"), tc.load)
				writeTestPressure(t, userConfig)
				f.env = append(f.env, "XDG_CONFIG_HOME="+userConfig, "APPDATA="+userConfig)
			}
			for range 3 {
				if out, code := f.graft("", "exec", "--heavy", "--", helperBin, "ok"); code != 0 {
					t.Fatalf("graft exec --heavy: exit %d\n%s", code, out)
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
	f, _ := statsRepo(t, "")
	userConfig := filepath.Join(t.TempDir(), "user-config")
	writeFile(t, filepath.Join(userConfig, "graft", "config.yaml"), "load: {order: cheap}\n")
	f.env = append(f.env, "XDG_CONFIG_HOME="+userConfig, "APPDATA="+userConfig)
	if out, code := f.graft("", "exec", "--heavy", "--", helperBin, "ok"); code == 0 || !strings.Contains(out, "load.order") {
		t.Errorf("an unknown order: exit %d\n%s", code, out)
	}
}
