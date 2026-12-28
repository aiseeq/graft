package tasks

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestLocalStepGetsGoCaches(t *testing.T) {
	dir := t.TempDir()
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "GOENV=off"}
	cmd := exec.Command("go", "env", "GOCACHE", "GOMODCACHE")
	cmd.Dir, cmd.Env = dir, env
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Split(strings.TrimSpace(string(out)), "\n")
	got := (&Runner{base: slices.Clone(env)}).withGoCaches(context.Background(), dir, env, nil)
	if lookupEnvValue(got, "GOCACHE") != want[0] || lookupEnvValue(got, "GOMODCACHE") != want[1] {
		t.Fatalf("cache env = %q, want go env values %q", got, want)
	}
	for _, pair := range []string{"GOCACHE=off", "GOMODCACHE=/custom/modules"} {
		name, value, _ := strings.Cut(pair, "=")
		preserved := (&Runner{base: slices.Clone(env)}).withGoCaches(context.Background(), dir, append(slices.Clone(env), pair), []string{pair})
		if got := lookupEnvValue(preserved, name); got != value {
			t.Errorf("%s = %q, want preserved %q", name, got, value)
		}
	}
}

func TestLocalStepGoCachesUnderForeignHome(t *testing.T) {
	root := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			mode := os.FileMode(0o600)
			if entry.IsDir() {
				mode = 0o700
			}
			_ = os.Chmod(path, mode)
			return nil
		})
	})
	foreignHome := filepath.Join(root, "foreign-home")
	if err := os.MkdirAll(foreignHome, 0o755); err != nil {
		t.Fatal(err)
	}
	gopath := filepath.Join(root, "gopath")
	buildCache := filepath.Join(root, "build-cache")
	r := &Runner{base: []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "GOENV=off", "GOPATH=" + gopath, "GOCACHE=" + buildCache}}
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "GOENV=off", "GOPATH=" + gopath, "GOCACHE=" + buildCache}
	got := r.withGoCaches(context.Background(), root, env, nil)
	if lookupEnvValue(got, "GOCACHE") == "" || lookupEnvValue(got, "GOMODCACHE") == "" {
		t.Fatalf("Go caches not passed: %q", got)
	}
	if strings.HasPrefix(lookupEnvValue(got, "GOCACHE"), foreignHome) || strings.HasPrefix(lookupEnvValue(got, "GOMODCACHE"), foreignHome) {
		t.Fatalf("Go cache unexpectedly under task HOME: %q", got)
	}

	module := fmt.Sprintf("example.com/graftcache%d", os.Getpid())
	const version = "v1.0.0"
	var requests atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		switch req.URL.Path {
		case "/" + module + "/@v/" + version + ".info":
			_, _ = io.WriteString(w, `{"Version":"`+version+`","Time":"2025-01-01T00:00:00Z"}`)
		case "/" + module + "/@v/" + version + ".mod":
			_, _ = io.WriteString(w, "module "+module+"\n\ngo 1.23\n")
		case "/" + module + "/@v/" + version + ".zip":
			var data bytes.Buffer
			zw := zip.NewWriter(&data)
			f, err := zw.Create(module + "@" + version + "/dep.go")
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = io.WriteString(f, "package dep\nfunc Value() int { return 42 }\n")
			if err := zw.Close(); err != nil {
				t.Error(err)
				return
			}
			_, _ = w.Write(data.Bytes())
		default:
			http.NotFound(w, req)
		}
	}))
	defer proxy.Close()
	project := filepath.Join(root, "project")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(project, "go.mod"), "module example.com/main\n\ngo 1.23\n\nrequire "+module+" "+version+"\n")
	// Not a program: into the empty build cache its runtime would be compiled.
	writeTestFile(t, filepath.Join(project, "lib.go"), "package lib\nimport \""+module+"\"\nvar Value = dep.Value()\n")
	buildEnv := append(slices.Clone(got), "HOME="+foreignHome, "GOPROXY="+proxy.URL, "GOSUMDB=off", "GOFLAGS=-mod=mod")
	runBuild := func() string {
		cmd := exec.Command("go", "build", "-x", ".")
		cmd.Dir, cmd.Env = project, buildEnv
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go build: %v\n%s", err, out)
		}
		return string(out)
	}
	if first := runBuild(); !strings.Contains(first, "/compile ") {
		t.Fatalf("first build compiled nothing, so the second proves nothing:\n%s", first)
	}
	firstRequests := requests.Load()
	if firstRequests == 0 {
		t.Fatal("first build did not fetch the external module from the local GOPROXY")
	}
	second := runBuild()
	if requests.Load() != firstRequests {
		t.Fatalf("second build fetched module again: requests %d -> %d", firstRequests, requests.Load())
	}
	if strings.Contains(second, "/compile ") {
		t.Fatalf("second build did not use the build cache:\n%s", second)
	}
}

func TestLocalStepGoCachesKeepStepChoice(t *testing.T) {
	dir := t.TempDir()
	base := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "GOENV=off"}
	cmd := exec.Command("go", "env", "GOCACHE", "GOMODCACHE")
	cmd.Dir, cmd.Env = dir, base
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	machine := strings.Split(strings.TrimSpace(string(out)), "\n")
	for _, tc := range []struct {
		name string
		own  string
		want string
	}{
		{"HOME", "HOME=/tmp/step-home", ""},
		{"GOPATH", "GOPATH=/tmp/step-go", ""},
		{"XDG_CACHE_HOME", "XDG_CACHE_HOME=/tmp/step-cache", ""},
		{"GOENV", "GOENV=off", ""},
		{"GOCACHE", "GOCACHE=off", "off"},
		{"GOMODCACHE", "GOMODCACHE=/tmp/step-mod", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := (&Runner{base: slices.Clone(base)}).withGoCaches(context.Background(), dir, append(slices.Clone(base), tc.own), []string{tc.own})
			wantCache := machine[0]
			if tc.name == "GOCACHE" {
				wantCache = tc.want
			}
			if tc.name == "HOME" || tc.name == "XDG_CACHE_HOME" || tc.name == "GOENV" {
				if value := lookupEnvValue(got, "GOCACHE"); value != "" {
					t.Errorf("GOCACHE = %q, want unset", value)
				}
			} else if value := lookupEnvValue(got, "GOCACHE"); value != wantCache {
				t.Errorf("GOCACHE = %q, want %q", value, wantCache)
			}
			if tc.name == "HOME" || tc.name == "GOPATH" || tc.name == "GOENV" {
				if value := lookupEnvValue(got, "GOMODCACHE"); value != "" {
					t.Errorf("GOMODCACHE = %q, want unset", value)
				}
			} else if tc.name == "GOMODCACHE" {
				if value := lookupEnvValue(got, "GOMODCACHE"); value != "/tmp/step-mod" {
					t.Errorf("GOMODCACHE = %q, want the task value", value)
				}
			} else if value := lookupEnvValue(got, "GOMODCACHE"); value != machine[1] {
				t.Errorf("GOMODCACHE = %q, want machine value %q", value, machine[1])
			}
		})
	}
}

func TestLocalStepGoCachesNotFromFirstStep(t *testing.T) {
	dir := t.TempDir()
	base := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "GOENV=off"}
	cmd := exec.Command("go", "env", "GOCACHE", "GOMODCACHE")
	cmd.Dir, cmd.Env = dir, base
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Split(strings.TrimSpace(string(out)), "\n")
	r := &Runner{base: slices.Clone(base)}
	first := append(slices.Clone(base), "GOPATH="+filepath.Join(dir, "first-gopath"), "XDG_CACHE_HOME="+filepath.Join(dir, "first-cache"))
	_ = r.withGoCaches(context.Background(), dir, first, []string{first[len(base)], first[len(base)+1]})
	second := r.withGoCaches(context.Background(), dir, base, nil)
	if got := []string{lookupEnvValue(second, "GOCACHE"), lookupEnvValue(second, "GOMODCACHE")}; !slices.Equal(got, want) {
		t.Fatalf("second step caches = %q, want runner go env %q", got, want)
	}
}

func TestLocalStepWithoutGo(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	env := []string{"PATH=" + bin}
	var said bytes.Buffer
	got := (&Runner{base: slices.Clone(env), Stderr: &said}).withGoCaches(context.Background(), t.TempDir(), env, nil)
	if len(got) != len(env) {
		t.Fatalf("without go, env changed: %q", got)
	}
	if said.Len() != 0 {
		t.Errorf("a machine without go is told: %s", &said)
	}
}

// TestLocalStepGoStarterLeft: a go that is a script may leave its child with
// the pipe open; the step does not wait for that child.
func TestLocalStepGoStarterLeft(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\nsleep 20 &\nsleep 20\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	env := os.Environ()
	started := time.Now()
	var said bytes.Buffer
	got := (&Runner{base: slices.Clone(env), Stderr: &said}).withGoCaches(context.Background(), t.TempDir(), []string{"PATH=" + bin}, nil)
	if took := time.Since(started); took > 10*time.Second {
		t.Errorf("asking go took %s", took)
	}
	if len(got) != 1 {
		t.Errorf("without an answer of go, env changed: %q", got)
	}
	if !strings.Contains(said.String(), "do not get Go's cache locations") {
		t.Errorf("no word of the failed question: %q", said.String())
	}
}

// TestLocalRunHandsGoCaches: a step of a task and graft exec both get the
// cache locations, and a task's own env stays.
func TestLocalRunHandsGoCaches(t *testing.T) {
	for _, name := range []string{"GOCACHE", "GOMODCACHE"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	const show = `echo "caches=${GOCACHE-none}:${GOMODCACHE-none}"`
	r, _, said := awaitsRunner(t, "  show:\n    run: [{sh: '"+show+"'}]\n  own:\n    env: {GOCACHE: 'off', GOMODCACHE: /custom/modules}\n    run: [{sh: '"+show+"'}]\n")
	out, err := exec.Command("go", "env", "GOCACHE", "GOMODCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	want := "caches=" + strings.Join(strings.Fields(string(out)), ":")
	check := func(what, want string, err error) {
		t.Helper()
		if err != nil || !strings.Contains(said.String(), want+"\n") {
			t.Errorf("%s: %v, want %s in:\n%s", what, err, want, said)
		}
		said.Reset()
	}
	check("task", want, r.Run(t.Context(), "show", nil))
	check("task with its own", "caches=off:/custom/modules", r.Run(t.Context(), "own", nil))
	check("exec", want, r.Exec(t.Context(), r.Root, []string{"sh", "-c", show}, false, false))
}
