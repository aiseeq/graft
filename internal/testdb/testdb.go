// Package testdb manages the disposable PostgreSQL the tests run against: a
// docker container tuned for speed over durability, migrated, and the only
// database a test_db task may be pointed at.
package testdb

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/akit/v2/pause"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/proc"
	"github.com/aiseeq/graft/v2/internal/progress"
)

// DB is the configured test database.
type DB struct {
	Cfg *config.TestDB
	Log io.Writer
	// Source is the database the tests copy (SourceFor): the configured one,
	// or that of the work tree's migration set.
	Source string
	// Root is the work tree whose repository shares migration sets.
	Root string
	// LiveSources are the sources of the work trees when Root is a copy of one
	// on another machine, where git lists no others. Without Source among them,
	// git is asked.
	LiveSources []string
	// Outside says the server was brought up outside this process's
	// sandbox (remote_heavy.test_db): docker is not asked about it, the
	// server is asked on the DSN, as when docker may not start here.
	Outside bool
	// HoldInterval is the interval between messages of a wait for the
	// migration lock or for a free connection.
	HoldInterval time.Duration
	// Served says graft testdb server brings the server up for steps from
	// another machine: no work tree here holds its config.
	Served bool
}

// New is the test database for the work tree at root, whose tests copy
// source. A server started without a work tree gets an empty root.
func New(cfg *config.TestDB, log io.Writer, source, root string) *DB {
	return &DB{Cfg: cfg, Log: log, Source: source, Root: root}
}

// outsideRefusal is why docker is not asked about a server brought up
// outside the sandbox.
var outsideRefusal = &proc.RefusedError{Path: "docker", Message: "the server was brought up outside this sandbox (remote_heavy.test_db), docker is not asked here"}

// refused is why docker is not asked about the server, nil when it is.
func (d *DB) refused() *proc.RefusedError {
	if d.Outside {
		return outsideRefusal
	}
	return refused()
}

// DSN is the DSN of the source database.
func (d *DB) DSN() string { return d.Cfg.DSN(d.Source) }

// State is what docker reports about the container.
type State struct {
	Exists  bool
	Running bool
	// Cmd is the postgres command line the container was created with.
	Cmd []string
	// Tmpfs maps the tmpfs mount points of the container to their options.
	Tmpfs map[string]string
	// Pid is the container's main process as the host sees it; 0 when it
	// is not running.
	Pid int
	// Network is the container's network mode; Binds are its bind mounts.
	Network string
	Binds   []string
	// Port is where the server is reached at 127.0.0.1: the port the
	// running container publishes there, 0 when it publishes none.
	Port int
	// Refused is set when docker may not start in this process: the state
	// is then what the server answered on the DSN, and Settings the
	// values of the configured settings, by name. Unreachable is why the
	// server did not answer.
	Refused     *proc.RefusedError
	Settings    map[string]string
	Unreachable error
}

// Inspect asks docker about the container.
func (d *DB) Inspect(ctx context.Context) (State, error) {
	if r := d.refused(); r != nil {
		return d.serverState(ctx, r)
	}
	cmd, err := dockerCommand(ctx, "inspect", "--type", "container", d.Cfg.Container)
	if err != nil {
		return State{}, err
	}
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && strings.Contains(string(exitErr.Stderr), "No such") {
			return State{}, nil
		}
		if msg := lastLine(exitErr); msg != "" {
			return State{}, fmt.Errorf("docker inspect %s: %w: %s", d.Cfg.Container, err, msg)
		}
		return State{}, fmt.Errorf("docker inspect %s: %w (is the docker daemon running?)", d.Cfg.Container, err)
	}
	var info []struct {
		State struct {
			Running bool
			Pid     int
		}
		Config     struct{ Cmd []string }
		HostConfig struct {
			Tmpfs       map[string]string
			NetworkMode string
			Binds       []string
		}
		NetworkSettings struct {
			Ports map[string][]struct{ HostIP, HostPort string }
		}
	}
	if err := json.Unmarshal(out, &info); err != nil || len(info) != 1 {
		return State{}, fmt.Errorf("docker inspect %s: unexpected output", d.Cfg.Container)
	}
	host := info[0].HostConfig
	port := 0
	for _, b := range info[0].NetworkSettings.Ports["5432/tcp"] {
		if b.HostIP == "127.0.0.1" || b.HostIP == "0.0.0.0" {
			if port, err = strconv.Atoi(b.HostPort); err != nil {
				return State{}, fmt.Errorf("docker inspect %s: published port: %w", d.Cfg.Container, err)
			}
			break
		}
	}
	return State{Exists: true, Running: info[0].State.Running, Cmd: info[0].Config.Cmd, Tmpfs: host.Tmpfs, Pid: info[0].State.Pid,
		Network: host.NetworkMode, Binds: host.Binds, Port: port}, nil
}

// PublishedPort is the port the running server is reached on at 127.0.0.1,
// which is not the config's for a container created with another one.
func (d *DB) PublishedPort(ctx context.Context) (int, error) {
	s, err := d.Inspect(ctx)
	if err != nil {
		return 0, err
	}
	if s.Port == 0 && d.Cfg.FreePort {
		return 0, fmt.Errorf("%s publishes no port on 127.0.0.1; %s", d.Cfg.Container, d.applyConfig())
	}
	if s.Port == 0 {
		return 0, fmt.Errorf("%s publishes no port on 127.0.0.1, test_db.port asks for %d; %s", d.Cfg.Container, d.Cfg.Port, d.applyConfig())
	}
	return s.Port, nil
}

// applyConfig says how to make the container anew as the config asks: a
// container for steps from another machine is of no config here that graft
// testdb recreate would read.
func (d *DB) applyConfig() string {
	if d.Cfg.FreePort || d.Served {
		return "docker rm -f -v " + d.Cfg.Container + " on " + dockerMachine() + " removes it and fails the steps that use it now; the next run makes it anew"
	}
	return "graft testdb recreate applies the config"
}

func dockerMachine() string {
	host, err := os.Hostname()
	if err != nil {
		return fmt.Sprintf("the docker machine (reading its name: %v)", err)
	}
	return host
}

// socketMount is where the container sees the socket directory of a socket
// database. The image's own /var/run/postgresql stays where it is: its
// entrypoint takes that directory over for the server's user, and the
// server it initializes the cluster with answers there.
const socketMount = "/run/graft-testdb"

// wantArgs are the server arguments the config asks for. The image's
// entrypoint prepends postgres to arguments starting with -.
func (d *DB) wantArgs() []string {
	var args []string
	for _, s := range d.Cfg.Settings {
		args = append(args, "-c", s)
	}
	if d.Cfg.Socket {
		args = append(args, "-c", "unix_socket_directories=/var/run/postgresql,"+socketMount)
	}
	return args
}

// walReserve goes before the configured settings, which win, of a new
// container: by default the server keeps 80 MB of spent WAL files, on tmpfs in
// memory. It is no drift that an older container runs without it.
var walReserve = []string{"-c", "min_wal_size=32MB"}

// socketBind is the bind mount of the socket directory; z relabels it for
// SELinux, and docker ignores it without.
func (d *DB) socketBind() string {
	return d.Cfg.SocketDir + ":" + socketMount + ":z"
}

// networkMatches tells whether the container listens where the config
// asks: the published port, which docker names while it runs, or no network
// and the socket directory.
func (d *DB) networkMatches(s State) bool {
	if !d.Cfg.Socket {
		return s.Network != "none" && (!s.Running || s.Port != 0 && (d.Cfg.FreePort || s.Port == d.Cfg.Port))
	}
	return s.Network == "none" && slices.Contains(s.Binds, d.socketBind())
}

// tmpfsOptions are the mount options of each tmpfs the config asks for.
func (d *DB) tmpfsOptions() string {
	return "rw,size=" + d.Cfg.Tmpfs
}

// Drift describes how the container differs from the config: its server
// settings, whether or not its command spelled out postgres, and its tmpfs.
// It is empty when the container matches or does not exist.
func (d *DB) Drift(s State) string {
	if !s.Exists {
		return ""
	}
	if s.Refused != nil {
		return d.settingsDrift(s.Settings)
	}
	var drift []string
	got := s.Cmd
	if len(got) > 0 && got[0] == "postgres" {
		got = got[1:]
	}
	if want := d.wantArgs(); !slices.Equal(got, want) && !slices.Equal(got, slices.Concat(walReserve, want)) {
		drift = append(drift, "settings ("+strings.Join(s.Cmd, " ")+")")
	}
	if !d.tmpfsMatches(s.Tmpfs) {
		have := "none"
		if len(s.Tmpfs) > 0 {
			mounts := make([]string, 0, len(s.Tmpfs))
			for _, path := range slices.Sorted(maps.Keys(s.Tmpfs)) {
				mounts = append(mounts, path+":"+s.Tmpfs[path])
			}
			have = strings.Join(mounts, " ")
		}
		want := cmp.Or(d.Cfg.Tmpfs, "none")
		drift = append(drift, "tmpfs ("+have+", the config asks for "+want+")")
	}
	if !d.networkMatches(s) {
		have := "network " + cmp.Or(s.Network, "default")
		if s.Running && s.Port != 0 {
			have += ", port " + strconv.Itoa(s.Port)
		}
		if len(s.Binds) > 0 {
			have += ", binds " + strings.Join(s.Binds, " ")
		}
		drift = append(drift, "listening ("+have+", the config asks for "+d.Cfg.Where()+")")
	}
	return strings.Join(drift, " and ")
}

// tmpfsMatches compares the options only: the mount points are the image's
// volumes, which the config does not name.
func (d *DB) tmpfsMatches(got map[string]string) bool {
	if d.Cfg.Tmpfs == "" {
		return len(got) == 0
	}
	if len(got) == 0 {
		return false
	}
	for _, opts := range got {
		if opts != d.tmpfsOptions() {
			return false
		}
	}
	return true
}

// Migrate runs the project's migration of the source. The connection behind
// lock holds the migration lock: whatever keeps lock open, as the program's
// reaper does, keeps other grafts from migrating, this one's death included.
// The error is ErrNoConnection when the server refused the program one.
type Migrate func(ctx context.Context, lock *os.File) error

// Up makes sure the container runs, is ready and is migrated.
func (d *DB) Up(ctx context.Context, migrate Migrate) (err error) {
	if err := d.UpServer(ctx); err != nil {
		return err
	}
	interval := d.HoldInterval
	if interval <= 0 {
		interval = time.Minute
	}
	conn, err := d.Hold(ctx, interval)
	if err != nil {
		return err
	}
	// Closing the connection releases the migration lock.
	defer func() { err = errors.Join(err, conn.Close(context.WithoutCancel(ctx))) }()
	state, err := d.prepareSource(ctx, conn, d.Source)
	if err != nil {
		return err
	}
	// Always, not only after create: a container on tmpfs comes back from a
	// restart with an empty cluster.
	if migrate != nil {
		return d.migrateSource(ctx, conn, state, migrate)
	}
	return nil
}

// UpServer makes sure the container runs and is ready, without the source
// database and its migrations, which come from a work tree.
func (d *DB) UpServer(ctx context.Context) error {
	s, err := d.Inspect(ctx)
	if err != nil {
		return err
	}
	switch {
	case s.Running && s.Refused != nil:
		fmt.Fprintf(d.Log, "graft: %s answers on %s; %v\n", d.Cfg.Container, d.Cfg.Where(), s.Refused)
	case s.Running:
		fmt.Fprintf(d.Log, "graft: %s is running\n", d.Cfg.Container)
	case s.Refused != nil:
		return d.Unreachable(s)
	case s.Exists:
		fmt.Fprintf(d.Log, "graft: starting %s\n", d.Cfg.Container)
		// Docker would make a missing one for root alone.
		if err := d.makeSocketDir(); err != nil {
			return err
		}
		if err := docker(ctx, "start", d.Cfg.Container); err != nil {
			return err
		}
	default:
		fmt.Fprintf(d.Log, "graft: creating %s (%s on %s)\n", d.Cfg.Container, d.Cfg.Image, d.Cfg.Where())
		if err := d.create(ctx); err != nil {
			return err
		}
	}
	if drift := d.Drift(s); drift != "" {
		fmt.Fprintf(d.Log, "graft: warning: %s was created with other %s; %s\n", d.Cfg.Container, drift, d.applyConfig())
	}
	// A server that answered without docker is ready: serverState asked.
	if s.Refused == nil {
		return d.waitReady(ctx)
	}
	return nil
}

// create runs the container. The variables are passed by name, docker takes
// their values from its own environment: they stay out of the process list.
func (d *DB) create(ctx context.Context) error {
	var volumes []string
	if d.Cfg.Tmpfs != "" {
		var err error
		if volumes, err = d.imageVolumes(ctx); err != nil {
			return err
		}
	}
	if err := d.makeSocketDir(); err != nil {
		return err
	}
	cmd, err := dockerCommand(ctx, d.runArgs(volumes)...)
	if err != nil {
		return err
	}
	// initdb --no-sync: a cluster nothing needs to survive a crash of, as
	// fsync=off already says, is ready in about a second and a half instead
	// of eight on a busy disk.
	cmd.Env = append(os.Environ(), "POSTGRES_USER="+d.Cfg.User, "POSTGRES_PASSWORD="+d.Cfg.Password, "POSTGRES_DB="+d.Cfg.Database,
		"POSTGRES_INITDB_ARGS=--no-sync")
	return runDocker(cmd)
}

// makeSocketDir makes the socket directory of a socket database. The server
// runs as a user of the image, not the host's: it needs the directory
// writable by all. Its parents keep other host users out.
func (d *DB) makeSocketDir() error {
	if !d.Cfg.Socket {
		return nil
	}
	if err := os.MkdirAll(d.Cfg.SocketDir, 0o700); err != nil {
		return fmt.Errorf("the socket directory: %w", err)
	}
	if err := os.Chmod(d.Cfg.SocketDir, 0o777); err != nil {
		return fmt.Errorf("the socket directory: %w", err)
	}
	return nil
}

// runArgs is the docker run command line; each of tmpfsVolumes becomes a
// tmpfs, which takes the place of the image volume at that path. A socket
// database runs without a network: a published port gives the container a
// network device on the host, a veth, created and removed with it.
func (d *DB) runArgs(tmpfsVolumes []string) []string {
	args := []string{"run", "-d", "--name", d.Cfg.Container, "--restart", "unless-stopped",
		"-e", "POSTGRES_USER", "-e", "POSTGRES_PASSWORD", "-e", "POSTGRES_DB", "-e", "POSTGRES_INITDB_ARGS"}
	if d.Cfg.Socket {
		args = append(args, "--network", "none", "-v", d.socketBind())
	} else {
		port := ""
		if !d.Cfg.FreePort {
			port = strconv.Itoa(d.Cfg.Port)
		}
		args = append(args, "-p", "127.0.0.1:"+port+":5432")
	}
	for _, v := range tmpfsVolumes {
		args = append(args, "--tmpfs", v+":"+d.tmpfsOptions())
	}
	args = append(args, d.Cfg.Image)
	return slices.Concat(args, walReserve, d.wantArgs())
}

// imageVolumes are the volumes the image declares: where it keeps its data
// (/var/lib/postgresql since postgres 18, /var/lib/postgresql/data before).
// A tmpfs at any other path would leave the data in a volume on disk.
func (d *DB) imageVolumes(ctx context.Context) ([]string, error) {
	inspect := func() ([]byte, error) {
		cmd, err := dockerCommand(ctx, "image", "inspect", "--format", "{{json .Config.Volumes}}", d.Cfg.Image)
		if err != nil {
			return nil, err
		}
		return cmd.Output()
	}
	out, err := inspect()
	if err != nil {
		fmt.Fprintf(d.Log, "graft: pulling %s\n", d.Cfg.Image)
		if err := docker(ctx, "pull", d.Cfg.Image); err != nil {
			return nil, err
		}
		if out, err = inspect(); err != nil {
			return nil, fmt.Errorf("docker image inspect %s: %w", d.Cfg.Image, err)
		}
	}
	var volumes map[string]struct{}
	if err := json.Unmarshal(out, &volumes); err != nil {
		return nil, fmt.Errorf("docker image inspect %s: unexpected output %q", d.Cfg.Image, out)
	}
	if len(volumes) == 0 {
		return nil, fmt.Errorf("test_db.tmpfs: image %s declares no volume, graft does not know where its data lives", d.Cfg.Image)
	}
	return slices.Sorted(maps.Keys(volumes)), nil
}

// readyArgs ask the server over TCP: while the image's entrypoint
// initializes a cluster (every start on tmpfs), a temporary server answers
// on the socket only and then stops. Without a network the container still
// has its loopback. The database is postgres, which initdb creates: cleaning
// may drop the configured one, and pg_isready then leaves a FATAL line in the
// server's log.
func (d *DB) readyArgs() []string {
	return []string{"exec", d.Cfg.Container, "pg_isready", "-h", "127.0.0.1", "-U", d.Cfg.User, "-d", "postgres"}
}

func (d *DB) waitReady(ctx context.Context) error {
	return waitReadyWith(ctx, d.Cfg.ReadyTimeout, 500*time.Millisecond,
		func() (bool, error) {
			cmd, err := dockerCommand(ctx, d.readyArgs()...)
			if err != nil {
				return false, err
			}
			if err := cmd.Run(); err != nil {
				return false, fmt.Errorf("pg_isready: %w", err)
			}
			return true, nil
		},
		func() (bool, error) {
			state, err := d.Inspect(ctx)
			if err != nil {
				return true, err
			}
			if !state.Exists || !state.Running {
				return false, fmt.Errorf("container %s has stopped or disappeared", d.Cfg.Container)
			}
			return true, nil
		}, d.Log, d.Cfg.Container)
}

// waitReadyWith treats interval as a reporting interval. A live container
// keeps the wait open until ready or the caller cancels the context.
func waitReadyWith(ctx context.Context, interval, poll time.Duration, ready func() (bool, error), alive func() (bool, error), log io.Writer, name string) error {
	if poll <= 0 {
		poll = 100 * time.Millisecond
	}
	startedAt := time.Now()
	nextReport := startedAt.Add(interval)
	lastErr := fmt.Errorf("readiness check has not succeeded")
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		isAlive, err := alive()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !isAlive {
			if err != nil {
				return err
			}
			return fmt.Errorf("container %s is not running", name)
		}
		if err != nil {
			lastErr = err
		} else {
			ok, checkErr := ready()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if ok {
				return nil
			}
			if checkErr != nil {
				lastErr = checkErr
			}
		}
		if !time.Now().Before(nextReport) {
			progress.Printf(log, "graft: waiting for test database readiness (%s): waited %s; last check: %v\n", name, time.Since(startedAt).Round(100*time.Millisecond), lastErr)
			nextReport = time.Now().Add(interval)
		}
		if pause.For(ctx, min(poll, time.Until(nextReport))) != nil {
			return ctx.Err()
		}
	}
}

// Down removes the container and its data.
func (d *DB) Down(ctx context.Context) error {
	s, err := d.Inspect(ctx)
	if err != nil {
		return err
	}
	if s.Refused != nil {
		return fmt.Errorf("removing %s: %w; run graft testdb down outside the sandbox", d.Cfg.Container, s.Refused)
	}
	if s.Exists {
		if err := docker(ctx, "rm", "-f", "-v", d.Cfg.Container); err != nil {
			return err
		}
	}
	if d.Cfg.Socket {
		if err := os.RemoveAll(d.Cfg.SocketDir); err != nil {
			return fmt.Errorf("removing the socket directory: %w", err)
		}
	}
	if s.Exists {
		fmt.Fprintf(d.Log, "graft: removed %s\n", d.Cfg.Container)
	} else {
		fmt.Fprintf(d.Log, "graft: %s does not exist\n", d.Cfg.Container)
	}
	return nil
}

func docker(ctx context.Context, args ...string) error {
	cmd, err := dockerCommand(ctx, args...)
	if err != nil {
		return err
	}
	return runDocker(cmd)
}

func runDocker(cmd *exec.Cmd) error {
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker %s: %w: %s", cmd.Args[1], err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// CheckDSN refuses a DSN that does not point at the test database, the
// configured one or source, that of the work tree's migration set: tests drop
// and create databases, and a DSN left over from real work must never reach
// them.
func CheckDSN(dsn string, cfg *config.TestDB, source string) error {
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return fmt.Errorf("%s is not a postgres:// URL; %s", cfg.DSNVar, unsetHint(cfg.DSNVar))
	}
	if db := strings.TrimPrefix(u.Path, "/"); db != cfg.Database && db != source {
		return fmt.Errorf("%s points at database %q, not the test database %q; %s", cfg.DSNVar, db, cfg.Database, unsetHint(cfg.DSNVar))
	}
	return nil
}

// unsetHint says what to do with a DSN variable inherited from the
// environment that CheckDSN refused, an empty one included.
func unsetHint(name string) string {
	return "unset " + name + " to let graft bring up its own test database, or set it to the test database's postgres:// URL"
}

// lastLine is the last line docker wrote to stderr before it failed, such as
// a refused socket, or "" when it wrote nothing or did not run.
func lastLine(exitErr *exec.ExitError) string {
	if exitErr == nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(exitErr.Stderr)), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
