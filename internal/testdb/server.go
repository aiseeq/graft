package testdb

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/aiseeq/akit/v2/pause"

	"github.com/aiseeq/graft/v2/internal/proc"
	"github.com/aiseeq/graft/v2/internal/progress"
)

// connect opens a connection to postgres, the database initdb creates:
// cleaning may drop the configured one (prepareSource), and what is asked
// here, settings and locks, is the server's, the same in every database.
func (d *DB) connect(ctx context.Context) (*pgx.Conn, error) {
	conn, err := d.open(ctx)
	if err != nil {
		return nil, fmt.Errorf("connecting to %s on %s: %w", d.Cfg.Container, d.Cfg.Where(), err)
	}
	return conn, nil
}

// connectLimit is how long a server may take to answer a connection: one that
// says nothing is not worth a wait.
var connectLimit = time.Minute

// busyRetry is the interval between connections to a server that is busy.
const busyRetry = 200 * time.Millisecond

// open connects to postgres, see openDatabase.
func (d *DB) open(ctx context.Context) (*pgx.Conn, error) { return d.openDatabase(ctx, "postgres") }

// openDatabase connects to database. A server that answers but has no connection free,
// or that is starting, takes one later: openDatabase waits for it until ctx ends and
// says so every HoldInterval.
func (d *DB) openDatabase(ctx context.Context, database string) (*pgx.Conn, error) {
	interval := cmp.Or(d.HoldInterval, time.Minute)
	start := time.Now()
	next := start
	for {
		conn, err := d.openOnce(ctx, database)
		var refusal *pgconn.PgError
		if !errors.As(err, &refusal) || refusal.Code != tooManyConnections && refusal.Code != cannotConnectNow {
			return conn, err
		}
		if now := time.Now(); !now.Before(next) {
			progress.Printf(d.Log, "graft: %s takes no connection now (%s), waiting, waited %s\n", d.Cfg.Container, refusal.Message, now.Sub(start).Round(time.Millisecond))
			next = now.Add(interval)
		}
		if pauseErr := pause.For(ctx, busyRetry); pauseErr != nil {
			return nil, errors.Join(pauseErr, err)
		}
	}
}

// The SQLSTATE of a server without a free connection, and of one that starts
// or stops.
const (
	tooManyConnections = "53300"
	cannotConnectNow   = "57P03"
)

// ErrNoConnection is of a migration that failed for want of a free connection.
var ErrNoConnection = errors.New("the server had no connection free")

// noConnection is what the server says with tooManyConnections, or the code
// itself in the words of a client library, whatever the language.
var noConnection = regexp.MustCompile(`sorry, too many clients already|remaining connection slots are reserved|too many connections for (role|database)|SQLSTATE[^0-9A-Z]{1,3}` + tooManyConnections)

// RefusedConnection says whether a program that wrote output was refused a
// connection. Asking the server after the program ended would not tell: the
// connections it lacked may be free again.
func RefusedConnection(output io.RuneReader) bool { return noConnection.MatchReader(output) }

func (d *DB) openOnce(ctx context.Context, database string) (*pgx.Conn, error) {
	attempt, cancel := context.WithTimeout(ctx, connectLimit)
	defer cancel()
	conn, err := pgx.Connect(attempt, d.Cfg.DSN(database))
	if err != nil && attempt.Err() != nil && ctx.Err() == nil {
		err = fmt.Errorf("no answer in %s: %w", connectLimit, err)
	}
	return conn, err
}

// Serves says whether the container runs as the config asks and answers on
// its socket: nothing is left to bring up then.
func (d *DB) Serves(ctx context.Context) bool {
	s, err := d.Inspect(ctx)
	if err != nil || !s.Running || d.Drift(s) != "" {
		return false
	}
	// The temporary server of the image's entrypoint answers there too.
	got, err := d.serverStateCheck(ctx, nil)
	return err == nil && got.Running
}

// CheckSocket is an error unless the server answers on its socket here:
// readiness is asked inside the container, which another directory, or none,
// may be mounted in.
func (d *DB) CheckSocket(ctx context.Context) error {
	conn, err := d.open(ctx)
	if err != nil {
		return fmt.Errorf("%s runs but does not answer on %s: %w; %s", d.Cfg.Container, d.Cfg.Where(), err, d.applyConfig())
	}
	return conn.Close(context.WithoutCancel(ctx))
}

// query runs one statement and returns the rows as text.
func query(ctx context.Context, conn *pgx.Conn, sql string) ([][]string, error) {
	rows, err := conn.Query(ctx, sql, pgx.QueryExecModeSimpleProtocol)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", sql, err)
	}
	defer rows.Close()
	var got [][]string
	for rows.Next() {
		raw := rows.RawValues()
		row := make([]string, len(raw))
		for i, v := range raw {
			row[i] = string(v)
		}
		got = append(got, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", sql, err)
	}
	return got, nil
}

// serverState is the state of a server docker may not be asked about, as it
// answers on the DSN: running once it listens where the config asks. While
// the image's entrypoint initializes a cluster, a temporary server answers
// on the socket with listen_addresses empty and then stops.
func (d *DB) serverState(ctx context.Context, r *proc.RefusedError) (State, error) {
	// Docker cannot report this server's lifecycle, so this path only
	// recognizes an already reachable external server. Readiness waits for
	// containers we manage happen in waitReady, alongside docker inspect.
	return d.serverStateCheck(ctx, r)
}

func (d *DB) serverStateCheck(ctx context.Context, r *proc.RefusedError) (State, error) {
	s := State{Refused: r}
	conn, err := d.connect(ctx)
	if err != nil {
		s.Unreachable = err
		return s, nil
	}
	defer conn.Close(context.WithoutCancel(ctx))
	var listen string
	if err := conn.QueryRow(ctx, "SELECT current_setting('listen_addresses')").Scan(&listen); err != nil {
		return State{}, fmt.Errorf("asking %s where it listens: %w", d.Cfg.Container, err)
	}
	s.Exists, s.Running, s.Port = true, listen != "", d.Cfg.Port
	s.Settings = map[string]string{}
	for _, setting := range d.Cfg.Settings {
		name, _, _ := strings.Cut(setting, "=")
		var v string
		if err := conn.QueryRow(ctx, "SELECT current_setting($1)", name).Scan(&v); err != nil {
			return State{}, fmt.Errorf("asking %s for %s: %w", d.Cfg.Container, name, err)
		}
		s.Settings[name] = v
	}
	return s, nil
}

// settingsDrift lists the configured settings the server runs with other
// values of, as it reports them; a value spelled another way (1GB for
// 1024MB) counts as drift.
func (d *DB) settingsDrift(got map[string]string) string {
	var other []string
	for _, setting := range d.Cfg.Settings {
		name, want, _ := strings.Cut(setting, "=")
		if v := got[name]; !strings.EqualFold(v, strings.Trim(want, `'"`)) {
			other = append(other, name+"="+v)
		}
	}
	if len(other) == 0 {
		return ""
	}
	return "settings (" + strings.Join(other, " ") + ")"
}

// Unreachable is the error of a server that does not run where docker may
// not start it.
func (d *DB) Unreachable(s State) error {
	why := "is still initializing"
	if s.Unreachable != nil {
		why = "does not answer (" + s.Unreachable.Error() + ")"
	}
	return fmt.Errorf("%s %s, and %w; bring the database up outside the sandbox: graft testdb up", d.Cfg.Container, why, s.Refused)
}
