package stats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	akitproc "github.com/aiseeq/akit/v2/proc"
	"github.com/aiseeq/graft/v2/internal/proc"
	"golang.org/x/sys/unix"
)

// inspectTimeout bounds one question to a local engine, and so what a step
// that ended waits for the last of them.
const inspectTimeout = 750 * time.Millisecond

type containerClient struct {
	pid                         int
	engine, host, name, project string
	envErr                      error
	first, ended                *time.Time
	compose                     bool
}

type containerResult struct {
	id      string
	pid     int
	matched bool
	err     error
}

type containerReading struct {
	dir                         string
	cpu                         time.Duration
	started                     time.Time
	read, matched, failed, gone bool
	pending                     int
}

type containerWatch struct {
	stop    chan struct{}
	done    chan Sample
	clients chan []int
}

func watchContainers(pid int) *containerWatch {
	// Without either local socket or an installed client there is no local
	// engine to observe. A client may set DOCKER_HOST later in the step.
	if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err != nil { //nolint:silent-error-handling // Without cgroup v2 this observer has no counters to read.
		return nil
	}
	if _, err := exec.LookPath("docker"); err != nil { //nolint:silent-error-handling // Podman may still be available.
		if _, err := exec.LookPath("podman"); err != nil { //nolint:silent-error-handling // Neither client can be launched by name.
			return nil
		}
	}
	w := &containerWatch{stop: make(chan struct{}), done: make(chan Sample, 1), clients: make(chan []int, 1)}
	go w.run(pid, scopeDirs(), nil)
	return w
}

func (w *containerWatch) observe(now treeNow) {
	if w == nil {
		return
	}
	var pids []int
	for pid, p := range now.procs {
		if p.command == "docker" || p.command == "podman" {
			pids = append(pids, pid)
		}
	}
	if len(pids) == 0 {
		return
	}
	select {
	case w.clients <- pids:
	default:
	}
}

func (w *containerWatch) finish() Sample {
	if w == nil {
		return Sample{}
	}
	close(w.stop)
	return <-w.done
}

func scopeDirs() []string {
	dirs := []string{"/sys/fs/cgroup/system.slice"}
	user := filepath.Join("/sys/fs/cgroup/user.slice", fmt.Sprintf("user-%d.slice", os.Getuid()), fmt.Sprintf("user@%d.service", os.Getuid()), "user.slice")
	dirs = append(dirs, user)
	return dirs
}

func containerScopes(dirs []string) map[string]string {
	found := map[string]string{}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil { //nolint:silent-error-handling // Rootless and system scopes need not both exist.
			continue
		}
		for _, e := range entries {
			name := e.Name()
			id, ok := strings.CutPrefix(name, "docker-")
			if !ok {
				id, ok = strings.CutPrefix(name, "libpod-")
			}
			if !ok {
				continue
			}
			id, ok = strings.CutSuffix(id, ".scope")
			if !ok || len(id) != 64 {
				continue
			}
			found[id] = filepath.Join(dir, name)
		}
	}
	return found
}

// parseContainerClient reads only engine options, not the container command.
func parseContainerClient(args []string) (containerClient, bool) {
	if len(args) < 2 {
		return containerClient{}, false
	}
	c := containerClient{engine: filepath.Base(args[0])}
	if c.engine != "docker" && c.engine != "podman" {
		return containerClient{}, false
	}
	i := 1
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		if valueFollows(args[i], engineSwitches, "Dv") {
			i++
		}
		i++
	}
	if i >= len(args) {
		return containerClient{}, false
	}
	switch args[i] {
	case "compose":
		return parseComposeClient(c, args[i+1:])
	case "run":
		return parseRunClient(c, args[i+1:])
	default:
		return containerClient{}, false
	}
}

func parseComposeClient(c containerClient, args []string) (containerClient, bool) {
	c.compose = true
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		a := args[i]
		i++
		if v, ok := strings.CutPrefix(a, "--project-name="); ok {
			c.project = v
			continue
		}
		if valueFollows(a, composeSwitches, "") && i < len(args) {
			if a == "-p" || a == "--project-name" {
				c.project = args[i]
			}
			i++
		}
	}
	return c, i < len(args) && (args[i] == "up" || args[i] == "run")
}

func parseRunClient(c containerClient, args []string) (containerClient, bool) {
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		a := args[i]
		i++
		if a == "--" {
			break
		}
		if v, ok := strings.CutPrefix(a, "--name="); ok {
			c.name = v
			continue
		}
		if valueFollows(a, runSwitches, "ditPq") && i < len(args) {
			if a == "--name" {
				c.name = args[i]
			}
			i++
		}
	}
	return c, i < len(args)
}

// The options without a value: every other one of the engine takes the next
// word, so an option graft does not know cannot hide the --name after it.
var (
	engineSwitches  = []string{"debug", "help", "remote", "tls", "tlsverify", "version"}
	composeSwitches = []string{"all-resources", "compatibility", "dry-run", "help", "verbose"}
	runSwitches     = []string{
		"detach", "disable-content-trust", "help", "init", "interactive", "no-healthcheck", "no-hosts", "oom-kill-disable",
		"privileged", "publish-all", "quiet", "read-only", "replace", "rm", "rmi", "sig-proxy", "tls-verify", "tty", "use-api-socket",
	}
)

// valueFollows reports whether the value of option arg is the next word:
// switches are the long options without one, letters the short ones, which may
// stand together (-dit) before one that has its value attached (-itp80:80).
func valueFollows(arg string, switches []string, letters string) bool {
	if long, ok := strings.CutPrefix(arg, "--"); ok {
		return !strings.Contains(long, "=") && !slices.Contains(switches, long)
	}
	last := strings.TrimLeft(arg[1:], letters)
	return len(last) == 1
}

func clientAt(pid int) (containerClient, bool) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil { //nolint:error-masked-as-false-bool // A vanished process cannot be identified.
		return containerClient{}, false
	}
	args := strings.Split(strings.TrimRight(string(data), "\x00"), "\x00")
	c, ok := parseContainerClient(args)
	if !ok {
		return c, false
	}
	c.pid = pid
	env, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	c.envErr = err
	if err == nil {
		for item := range strings.SplitSeq(string(env), "\x00") {
			if v, ok := strings.CutPrefix(item, "DOCKER_HOST="); ok {
				c.host = v
			}
			if v, ok := strings.CutPrefix(item, "COMPOSE_PROJECT_NAME="); ok && c.compose && c.project == "" {
				c.project = v
			}
		}
	}
	return c, true
}

type engineContainer struct {
	Name   string `json:"Name"`
	Config struct {
		Image  string            `json:"Image"`
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
}

func inspectContainer(c containerClient, id string) (bool, error) {
	if c.envErr != nil {
		return false, c.envErr
	}
	host := c.host
	if host == "" {
		if c.engine == "podman" {
			host = "unix:///run/user/" + strconv.Itoa(os.Getuid()) + "/podman/podman.sock"
		} else {
			host = "unix:///var/run/docker.sock"
		}
	}
	transport := &http.Transport{}
	base := host
	if path, ok := strings.CutPrefix(host, "unix://"); ok {
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		}
		base = "http://engine"
	} else if addr, ok := strings.CutPrefix(host, "tcp://"); ok {
		base = "http://" + addr
	}
	client := &http.Client{Transport: transport, Timeout: inspectTimeout}
	defer transport.CloseIdleConnections()
	resp, err := client.Get(strings.TrimRight(base, "/") + "/containers/" + id + "/json")
	if err != nil {
		return false, fmt.Errorf("inspecting container: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("container inspect: %s", resp.Status)
	}
	var info engineContainer
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return false, fmt.Errorf("decoding container inspection: %w", err)
	}
	if c.project != "" {
		return info.Config.Labels["com.docker.compose.project"] == c.project, nil
	}
	if c.name != "" {
		return strings.TrimPrefix(info.Name, "/") == c.name, nil
	}
	// An image alone cannot distinguish two users' unnamed containers.
	return false, nil
}

func descendantsForContainers(pid int) ([]int, error) {
	queue := []int{pid}
	var all []int
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		all = append(all, p)
		kids, err := proc.Children(p)
		if err != nil && !akitproc.Gone(err) {
			return all, err
		}
		queue = append(queue, kids...)
	}
	return all, nil
}

//nolint:cyclomatic-complexity,long-function // The event loop owns its clients, readings and asynchronous results until it stops.
func (w *containerWatch) run(pid int, dirs []string, ready chan<- struct{}) {
	defer func() {
		if recover() != nil {
			w.done <- Sample{ContainerUnknown: true}
		}
	}()
	changes, closeChanges := scopeChanges(dirs)
	defer closeChanges()
	baseline := containerScopes(dirs)
	if ready != nil {
		close(ready)
	}
	readings := map[string]*containerReading{}
	clients := map[int]containerClient{}
	results := make(chan containerResult, 256)
	var treeErr error
	observe := func(pids []int) {
		var candidates []containerClient
		for _, p := range pids {
			if c, ok := clientAt(p); ok {
				candidates = append(candidates, c)
			}
		}
		if len(candidates) == 0 {
			return
		}
		for _, c := range candidates {
			if previous, ok := clients[c.pid]; ok {
				c.first, c.ended = previous.first, previous.ended
			} else {
				now := time.Now()
				c.first = &now
			}
			clients[c.pid] = c
		}
	}
	matchedClients := map[int]bool{}
	started := time.Now()
	var measuredAt time.Time
	accept := func(result containerResult) {
		r := readings[result.id]
		if r == nil {
			return
		}
		r.pending--
		if result.err != nil {
			return
		}
		if !result.matched {
			return
		}
		matchedClients[result.pid] = true
		r.matched = true
		if measuredAt.IsZero() || r.started.Before(measuredAt) {
			measuredAt = r.started
		}
	}
	scan := func() {
		current := containerScopes(dirs)
		var added []string
		for id, dir := range current {
			if _, old := baseline[id]; old {
				continue
			}
			if _, seen := readings[id]; !seen {
				readings[id] = &containerReading{dir: dir, started: time.Now()}
				added = append(added, id)
			}
		}
		if len(added) > 0 {
			pids, err := descendantsForContainers(pid)
			if err != nil {
				treeErr = err
			}
			observe(pids)
			live := map[int]bool{}
			for _, p := range pids {
				live[p] = true
			}
			for _, id := range added {
				r := readings[id]
				for _, c := range clients {
					// Associate only with a client that is still in this step.
					if !live[c.pid] {
						continue
					}
					if _, ok := clientAt(c.pid); !ok {
						continue
					}
					r.pending++
					go func(c containerClient, id string) {
						matched, err := inspectContainer(c, id)
						select {
						case results <- containerResult{id, c.pid, matched, err}:
						default:
						}
					}(c, id)
				}
			}
		}
		readContainerCPU(readings)
	}
	ticker := time.NewTicker(watchInterval)
	defer ticker.Stop()
	for {
		select {
		case pids := <-w.clients:
			observe(pids)
		case result := <-results:
			accept(result)
		case _, ok := <-changes:
			if !ok {
				changes = nil
			} else {
				scan()
			}
		case <-ticker.C:
			active := changes == nil
			for _, r := range readings {
				active = active || (r.matched && !r.gone) || r.pending > 0
			}
			for pid, c := range clients {
				if matchedClients[pid] || c.ended != nil {
					continue
				}
				if _, ok := clientAt(pid); !ok {
					now := time.Now()
					c.ended = &now
					clients[pid] = c
				} else {
					active = true
				}
			}
			if active {
				scan()
			}
		case <-w.stop:
			scan()
			deadline := time.NewTimer(inspectTimeout)
			pending := func() bool {
				for _, r := range readings {
					if r.pending > 0 {
						return true
					}
				}
				return false
			}
		wait:
			for pending() {
				select {
				case result := <-results:
					accept(result)
				case <-deadline.C:
					break wait
				}
			}
			deadline.Stop()
			for pid, c := range clients {
				if matchedClients[pid] || c.ended != nil {
					continue
				}
				if _, ok := clientAt(pid); ok {
					continue
				}
				now := time.Now()
				c.ended = &now
				clients[pid] = c
			}
			onlyShort := true
			for pid, c := range clients {
				if matchedClients[pid] {
					continue
				}
				if c.compose || c.name != "" || c.ended == nil || measuredAt.IsZero() || c.ended.Before(measuredAt) || c.ended.Sub(*c.first) > max(time.Since(started)/10, 2*time.Second) {
					onlyShort = false
				}
			}
			s := sumContainerReadings(readings, len(clients), len(matchedClients), onlyShort)
			if treeErr != nil && len(clients) > 0 { //nolint:silent-error-handling // The incomplete tree makes the recorded measurement unknown.
				s.ContainerUnknown = true
			}
			w.done <- s
			return
		}
	}
}

func sumContainerReadings(readings map[string]*containerReading, clients, matchedClients int, onlyShort bool) Sample {
	var s Sample
	for _, r := range readings {
		if r.matched && r.read {
			s.ContainerSeen = true
			s.ContainerCPU += r.cpu
		}
		if r.matched && (!r.read || r.failed) {
			s.ContainerUnknown = true
		}
	}
	if clients > matchedClients {
		if !s.ContainerSeen || !onlyShort {
			s.ContainerUnknown = true
		}
	}
	return s
}

func readContainerCPU(readings map[string]*containerReading) {
	for _, r := range readings {
		if r.gone || (!r.matched && r.pending == 0) {
			continue
		}
		cpu, err := cgroupCPU(r.dir)
		if err == nil {
			r.cpu, r.read = cpu, true
		} else if errors.Is(err, os.ErrNotExist) {
			r.gone = r.read
		} else if r.matched || r.pending > 0 {
			r.failed = true
		}
	}
}

// scopeChanges wakes the observer when a cgroup directory changes. On systems
// without inotify it returns a nil channel and the caller polls instead.
func scopeChanges(dirs []string) (<-chan struct{}, func()) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil { //nolint:silent-error-handling // The observer falls back to polling.
		return nil, func() {}
	}
	file := os.NewFile(uintptr(fd), "container-scopes")
	watched := 0
	for _, dir := range dirs {
		if _, err := unix.InotifyAddWatch(fd, dir, unix.IN_CREATE|unix.IN_MOVED_TO); err == nil {
			watched++
		}
	}
	if watched != len(dirs) {
		_ = file.Close()
		return nil, func() {}
	}
	changes := make(chan struct{}, 1)
	go func() {
		defer func() { _ = recover(); close(changes) }() // A closed channel switches the observer to polling.
		buf := make([]byte, 8192)
		for {
			if _, err := file.Read(buf); err != nil { //nolint:silent-error-handling // Closing the channel switches to polling.
				return
			}
			select {
			case changes <- struct{}{}:
			default:
			}
		}
	}()
	return changes, func() { _ = file.Close() }
}
