package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestExecCoresUsesMeasuredLoad(t *testing.T) {
	for _, args := range [][]string{nil, {"--cores", "0.5"}, {"--cores", "1"}} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: none}\n"})
			cache, cfg, proc := t.TempDir(), t.TempDir(), t.TempDir()
			writeUserConfig(t, cfg, "")
			f.env = append(f.env, "XDG_CONFIG_HOME="+cfg, "APPDATA="+cfg, fakeMachine(t, proc, 21), "XDG_CACHE_HOME="+cache, "LOCALAPPDATA="+cache)
			cmd := append([]string{"exec", "--heavy"}, args...)
			f.mustGraft(append(cmd, "--", helperBin, "ok")...)
			dir := filepath.Join(cache, "graft")
			data, err := os.ReadFile(filepath.Join(dir, "admissions.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			var decision map[string]any
			if err := json.Unmarshal(data, &decision); err != nil || decision["verdict"] != "admitted" || decision["runnable"] != 21.0 || decision["limit"] != 22.0 || decision["candidate"] != nil || decision["live_reserve"] != nil {
				t.Fatalf("admission with %v: %s (%v)", args, data, err)
			}
			history, err := filepath.Glob(filepath.Join(dir, "load.cores*.json"))
			if err != nil || len(history) > 0 {
				t.Fatalf("CPU histories %v, %v", history, err)
			}
		})
	}
}

func TestExecCoresUsage(t *testing.T) {
	f := newRepo(t, map[string]string{".graft.yaml": "schema: 1\nversion: {mode: none}\n"})
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"exec", "--heavy", "--cores", "0", "--", "true"}, "--cores"},
		{[]string{"exec", "--heavy", "--cores", "-1", "--", "true"}, "--cores"},
		{[]string{"exec", "--heavy", "--cores", "x", "--", "true"}, "--cores"},
		{[]string{"exec", "--heavy", "--cores", strconv.Itoa(runtime.NumCPU() + 1), "--", "true"}, "--cores"},
		{[]string{"exec", "--cores", "1", "--", "true"}, "--cores"},
		{[]string{"exec", "--memory-max", "1G", "--", "true"}, "graft exec"},
		{[]string{"exec", "--heavy", "--memory-max", "0", "--", "true"}, "--memory-max"},
	} {
		out, code := f.graft("", tc.args...)
		if code != 125 || !strings.Contains(out, tc.want) {
			t.Errorf("graft %q: exit %d, want usage error mentioning %s\n%s", tc.args, code, tc.want, out)
		}
	}
	if out, code := f.graft("", "exec", "--heavy", "--cores"); code != 125 || !strings.Contains(out, "graft exec") {
		t.Errorf("missing --cores value: exit %d\n%s", code, out)
	}
	if out, code := f.graft("", "exec", "--heavy", "--memory-max"); code != 125 || !strings.Contains(out, "graft exec") {
		t.Errorf("missing --memory-max value: exit %d\n%s", code, out)
	}
}
