package stats

import (
	"bufio"
	"bytes"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func dockerCPU(t *testing.T, detached bool) {
	t.Helper()
	if os.Getenv("GRAFT_TEST_DOCKER") != "1" {
		t.Skip("set GRAFT_TEST_DOCKER=1 to run against docker")
	}
	name := fmt.Sprintf("graftprobe-%d-%d", os.Getpid(), time.Now().UnixNano())
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })
	work := `timeout 2.8 sh -c 'while :; do :; done'; cat /sys/fs/cgroup/cpu.stat; sleep 1`
	var cmd *exec.Cmd
	if detached {
		file := filepath.Join(t.TempDir(), "compose.yaml")
		config := fmt.Sprintf("services:\n  probe:\n    image: postgres:18-alpine\n    container_name: %s\n    network_mode: none\n    entrypoint: [sh, -c, %q]\n", name, work)
		if err := os.WriteFile(file, []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
		script := `sleep 15; docker compose -p "$1" -f "$2" up -d; docker wait "$1" >/dev/null; docker logs "$1"`
		cmd = exec.Command("sh", "-c", script, "sh", name, file)
	} else {
		script := `sleep 1; docker run --rm --name "$1" --network none postgres:18-alpine sh -c "$2"`
		cmd = exec.Command("sh", "-c", script, "sh", name, work)
	}
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	watch := WatchProcess(cmd.Process.Pid)
	err := cmd.Wait()
	seen := watch.Stop()
	if err != nil {
		t.Fatalf("command: %v: %s", err, output.String())
	}
	// The counters stand among other output, which the reader of cpu.stat refuses.
	var measured time.Duration
	for line := range strings.SplitSeq(output.String(), "\n") {
		if value, ok := strings.CutPrefix(line, "usage_usec "); ok {
			n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			if err == nil {
				measured = time.Duration(n) * time.Microsecond
			}
		}
	}
	t.Logf("inside CPU %v, observed %v", measured, seen.ContainerCPU)
	if measured < 2*time.Second || !seen.ContainerSeen || seen.ContainerUnknown || seen.ContainerCPU < measured*8/10 {
		t.Fatalf("container sample %+v, inside %v, output %s", seen, measured, output.String())
	}
	var use Usage
	if err := use.Watched(seen); err != nil {
		t.Fatal(err)
	}
	var record Record
	use.Fill(&record)
	if record.ContainerCPUS == nil || *record.ContainerCPUS < measured.Seconds()*.8 {
		t.Fatalf("record %+v", record)
	}
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	key := NewCostKey("test", []string{"run"})
	if err := AddCost(path, key, use.ContainerCPU.Seconds()); err != nil {
		t.Fatal(err)
	}
	forecast, err := ForecastCost(path, key)
	if err != nil || forecast.CoreS < measured.Seconds()*.8 {
		t.Fatalf("forecast %+v %v", forecast, err)
	}
}

func TestContainerCPUDockerRun(t *testing.T)             { dockerCPU(t, false) }
func TestContainerCPUComposeUpDetachedLate(t *testing.T) { dockerCPU(t, true) }

func TestContainerCPUTwoContainersAdd(t *testing.T) {
	dir1, dir2 := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(dir1, "cpu.stat"), []byte("usage_usec 1000000\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir2, "cpu.stat"), []byte("usage_usec 2000000\n"), 0600); err != nil {
		t.Fatal(err)
	}
	readings := map[string]*containerReading{
		"one":     {matched: true, dir: dir1},
		"two":     {matched: true, dir: dir2},
		"foreign": {read: true, cpu: 100 * time.Second},
	}
	readContainerCPU(readings)
	sample := sumContainerReadings(readings, 2, 2, true)
	if sample.ContainerCPU != 3*time.Second || sample.ContainerUnknown {
		t.Fatalf("sample %+v", sample)
	}
}

func TestContainerCPUUnreadableSample(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	key := NewCostKey("test", []string{"run"}).OfExec("repo", "class", "form")
	if err := AddCost(path, key, 1); err != nil {
		t.Fatal(err)
	}
	readings := map[string]*containerReading{"unread": {matched: true, dir: t.TempDir()}}
	readContainerCPU(readings)
	sample := sumContainerReadings(readings, 1, 1, true)
	if !sample.ContainerUnknown {
		t.Fatalf("sample %+v", sample)
	}
	got, err := ForecastCost(path, key)
	if err != nil || got.By != "step" || got.CoreS != 1 {
		t.Fatalf("forecast %+v %v", got, err)
	}
}

func TestContainerCPUEngineFromClientEnv(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "engine.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/containers/example/json" {
			t.Errorf("path %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"Name":"/probe","Config":{}}`))
	})}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	cmd := exec.Command("bash", "-c", `exec -a podman /bin/bash -c 'sleep 2; :' run --name probe image`)
	cmd.Env = append(os.Environ(), "DOCKER_HOST=unix://"+socket)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Wait() }()
	var client containerClient
	var ok bool
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
waitClient:
	for {
		client, ok = clientAt(cmd.Process.Pid)
		if ok {
			break
		}
		select {
		case <-deadline.C:
			break waitClient
		case <-tick.C:
		}
	}
	if !ok || client.engine != "podman" || client.host != "unix://"+socket {
		t.Fatalf("client %+v, found %v", client, ok)
	}
	matched, err := inspectContainer(client, "example")
	if err != nil || !matched {
		t.Fatalf("inspect: matched %v, %v", matched, err)
	}
}

func TestContainerCPUNoClientsInstalled(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if w := watchContainers(os.Getpid()); w != nil {
		w.finish()
		t.Fatal("started container polling without an engine client")
	}
}

func TestContainerCPUQueryTimeout(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "engine.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	server := &http.Server{Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release })}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	defer close(release)
	start := time.Now()
	_, err = inspectContainer(containerClient{host: "unix://" + socket}, "example")
	if err == nil || time.Since(start) > time.Second {
		t.Fatalf("query took %v, error %v", time.Since(start), err)
	}
}

func TestContainerCPUNestedGraftSeenOnce(t *testing.T) {
	if os.Getenv("GRAFT_CONTAINER_NESTED_HELPER") == "1" {
		child := exec.Command("bash", "-c", `exec -a docker /bin/bash -c 'sleep 2; :' run --name probe image`)
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		fmt.Println(child.Process.Pid)
		if err := child.Wait(); err != nil {
			t.Fatal(err)
		}
		return
	}
	dir := t.TempDir()
	listener, err := net.Listen("unix", filepath.Join(t.TempDir(), "engine.sock"))
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"Name":"/probe","Config":{}}`))
	})}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	startWatch := func(pid int) *containerWatch {
		w := &containerWatch{stop: make(chan struct{}), done: make(chan Sample, 1), clients: make(chan []int, 1)}
		ready := make(chan struct{})
		go w.run(pid, []string{dir}, ready)
		<-ready
		return w
	}
	outer := startWatch(os.Getpid())
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestContainerCPUNestedGraftSeenOnce$")
	cmd.Env = append(os.Environ(), "GRAFT_CONTAINER_NESTED_HELPER=1", "DOCKER_HOST=unix://"+listener.Addr().String())
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(output)
	if !scanner.Scan() {
		t.Fatal("nested process did not report its child")
	}
	pid, err := strconv.Atoi(scanner.Text())
	if err != nil {
		t.Fatal(err)
	}
	descendants, err := descendantsForContainers(os.Getpid())
	if err != nil || !slices.Contains(descendants, pid) {
		t.Fatalf("missing nested child %d: %v", pid, err)
	}
	inner := startWatch(cmd.Process.Pid)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	for {
		if _, ok := clientAt(pid); ok {
			break
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			t.Fatal("nested client did not start")
		}
	}
	tmp, err := os.MkdirTemp(dir, "stage-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "cpu.stat"), []byte("usage_usec 2000000\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, "docker-"+strings.Repeat("a", 64)+".scope")); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	for _, s := range []Sample{outer.finish(), inner.finish()} {
		if s.ContainerUnknown || !s.ContainerSeen || s.ContainerCPU != 2*time.Second {
			t.Fatalf("nested sample %+v", s)
		}
	}
}

func TestContainerCPUScopeChanges(t *testing.T) {
	dir := t.TempDir()
	changes, closeChanges := scopeChanges([]string{dir})
	defer closeChanges()
	if changes == nil {
		t.Fatal("inotify unavailable")
	}
	if err := os.Mkdir(filepath.Join(dir, "docker-test.scope"), 0700); err != nil {
		t.Fatal(err)
	}
	select {
	case _, ok := <-changes:
		if !ok {
			t.Fatal("scope observer stopped")
		}
	case <-time.After(time.Second):
		t.Fatal("scope creation was not observed")
	}
}

func TestContainerCPUShortHelperKeepsCostKnown(t *testing.T) {
	dir := t.TempDir()
	socket := filepath.Join(t.TempDir(), "engine.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	requests := make(chan string, 8)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL.Path
		name := "random-helper"
		if strings.Contains(r.URL.Path, strings.Repeat("a", 64)) {
			name = "probe"
		}
		_, _ = fmt.Fprintf(w, `{"Name":%q,"Config":{}}`, "/"+name)
	})}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	w := &containerWatch{stop: make(chan struct{}), done: make(chan Sample, 1), clients: make(chan []int, 1)}
	ready := make(chan struct{})
	go w.run(os.Getpid(), []string{dir}, ready)
	<-ready
	stopped := false
	defer func() {
		if !stopped {
			w.finish()
		}
	}()
	startClient := func(script string) *exec.Cmd {
		t.Helper()
		cmd := exec.Command("bash", "-c", script)
		cmd.Env = append(os.Environ(), "DOCKER_HOST=unix://"+socket)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				_ = cmd.Wait()
			}
		})
		deadline := time.NewTimer(time.Second)
		defer deadline.Stop()
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			if _, ok := clientAt(cmd.Process.Pid); ok {
				return cmd
			}
			select {
			case <-deadline.C:
				t.Fatal("client did not start")
			case <-tick.C:
			}
		}
	}
	createScope := func(id string, cpu string) {
		t.Helper()
		tmp, err := os.MkdirTemp(dir, "stage-")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tmp, "cpu.stat"), []byte("usage_usec "+cpu+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, filepath.Join(dir, "docker-"+id+".scope")); err != nil {
			t.Fatal(err)
		}
	}
	main := startClient(`exec -a docker /bin/bash -c 'sleep 2; :' run --name probe image`)
	createScope(strings.Repeat("a", 64), "2000000")
	select {
	case <-requests:
	case <-time.After(time.Second):
		t.Fatal("main container was not inspected")
	}
	helper := startClient(`exec -a docker /bin/bash -c 'sleep .9; :' run --rm image true`)
	createScope(strings.Repeat("b", 64), "50000")
	if err := helper.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := main.Wait(); err != nil {
		t.Fatal(err)
	}
	s := w.finish()
	stopped = true
	if s.ContainerCPU != 2*time.Second || !s.ContainerSeen || s.ContainerUnknown {
		t.Fatalf("sample %+v", s)
	}
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	key := NewCostKey("test", []string{"command"})
	if err := AddCost(path, key, s.ContainerCPU.Seconds()); err != nil {
		t.Fatal(err)
	}
	forecast, err := ForecastCost(path, key)
	if err != nil || forecast.By != "step" || forecast.CoreS != 2 {
		t.Fatalf("forecast %+v, %v", forecast, err)
	}
}

func TestContainerCPUForeignQueryError(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	if _, err := inspectContainer(containerClient{host: server.URL}, "foreign"); err == nil {
		t.Fatal("expected 404")
	}
	readings := map[string]*containerReading{
		"own":     {matched: true, read: true, cpu: 2 * time.Second},
		"foreign": {failed: true, pending: 1},
	}
	s := sumContainerReadings(readings, 1, 1, false)
	if s.ContainerUnknown || s.ContainerCPU != 2*time.Second {
		t.Fatalf("sample %+v", s)
	}
}

func TestContainerCPUClientArguments(t *testing.T) {
	for _, tc := range []struct {
		args          []string
		ok, compose   bool
		name, project string
	}{
		{[]string{"docker", "run", "image"}, true, false, "", ""},
		{[]string{"docker", "run", "--name", "one", "image", "--name", "wrong"}, true, false, "one", ""},
		{[]string{"docker", "run", "--name=one", "image"}, true, false, "one", ""},
		{[]string{"docker", "run", "-dit", "image"}, true, false, "", ""},
		{[]string{"docker", "run", "-itp80:80", "image"}, true, false, "", ""},
		{[]string{"docker", "run", "--", "image"}, true, false, "", ""},
		{[]string{"docker", "run"}, false, false, "", ""},
		{[]string{"docker", "-H", "hostA", "run", "image"}, true, false, "", ""},
		{[]string{"podman", "run", "image"}, true, false, "", ""},
		{[]string{"docker", "container", "run", "--name", "one", "image"}, true, false, "one", ""},
		{[]string{"docker", "run", "image", "--name", "wrong"}, true, false, "", ""},
		{[]string{"docker", "exec", "container", "run", "--name", "wrong"}, false, false, "", ""},
		{[]string{"podman", "run", "--network", "none", "image", "run"}, true, false, "", ""},
		{[]string{"docker", "compose", "-p", "project", "run", "service"}, true, true, "", "project"},
		{[]string{"docker", "compose", "up", "-d"}, true, true, "", ""},
		{[]string{"docker", "compose", "exec", "service", "run"}, false, true, "", ""},
		{[]string{"docker", "run", "--rm", "--log-driver", "none", "-v", "/a:/b:z", "--name", "one", "image"}, true, false, "one", ""},
		{[]string{"docker", "run", "-dit", "--rm", "-p80:80", "-itm", "1g", "--name=one", "image"}, true, false, "one", ""},
		{[]string{"docker", "--log-level", "error", "-D", "run", "--new-option", "value", "--name", "one", "image"}, true, false, "one", ""},
		{[]string{"podman", "--syslog", "run", "compose", "echo"}, true, false, "", ""},
		{[]string{"docker", "compose", "--profile", "all", "--project-name", "project", "up"}, true, true, "", "project"},
	} {
		c, ok := parseContainerClient(tc.args)
		if ok != tc.ok || (ok && (c.compose != tc.compose || c.name != tc.name || c.project != tc.project)) {
			t.Errorf("%q: %+v, %v", tc.args, c, ok)
		}
	}
}
