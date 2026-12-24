package testdb

import (
	"context"
	"encoding/json"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
)

// TestReadServer: the server part of test_db, as ServerOf gives it, comes
// back from JSON as the same section, the migrations left out; input with
// a field graft does not know or that .graft.yaml's checks refuse is
// refused, and unset defaults are filled as there.
func TestReadServer(t *testing.T) {
	password := "syn" + "thetic-pw"
	cfg := &config.TestDB{Image: "postgres:16-alpine", Container: "projecta-test", Port: 5433, Database: "projecta_test", User: "projecta",
		Password: password, Settings: []string{"fsync=off"}, Tmpfs: "512m", ReadyTimeout: 30 * time.Second,
		Migrations: "db/migrations", DSNVar: "TEST_DB_DSN"}
	data, err := json.Marshal(ServerOf(cfg, false))
	if err != nil {
		t.Fatal(err)
	}
	// A graft on the host older than free_port refuses the field: a database
	// on a port must not name it.
	if strings.Contains(string(data), "free_port") {
		t.Errorf("a database on a port names free_port: %s", data)
	}
	if strings.Contains(string(data), "migrations") || strings.Contains(string(data), "TEST_DB_DSN") {
		t.Errorf("the server part carries the tree's part: %s", data)
	}
	got, err := ReadServer(strings.NewReader(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	if got.Image != cfg.Image || got.Container != cfg.Container || got.Port != cfg.Port || got.Database != cfg.Database || got.User != cfg.User ||
		got.Password != password || !slices.Equal(got.Settings, cfg.Settings) || got.Tmpfs != cfg.Tmpfs || got.ReadyTimeout != cfg.ReadyTimeout ||
		got.Migrations != "" || got.Socket {
		t.Errorf("ReadServer = %+v, want the server part of %+v", got, cfg)
	}
	bare, err := ReadServer(strings.NewReader(`{"image":"postgres:16-alpine","container":"projecta-test","port":5433,"database":"projecta_test","user":"projecta","password":"` + password + `"}`))
	if err != nil || !slices.Equal(bare.Settings, config.DefaultTestDBSettings) || bare.ReadyTimeout != 60*time.Second {
		t.Errorf("defaults: %+v, %v", bare, err)
	}
	socket := *cfg
	socket.Port, socket.Socket, socket.SocketDir = 0, true, "/c/s"
	if data, err = json.Marshal(ServerOf(&socket, false)); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadServer(strings.NewReader(string(data))); err != nil || !got.FreePort || got.Port != 0 || got.Socket || got.Container != "projecta-test-port" {
		t.Errorf("a socket database: %+v, %v, want a free port of the host and a container beside the socket's", got, err)
	}
	if data, err = json.Marshal(ServerOf(&socket, true)); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadServer(strings.NewReader(string(data))); err != nil || !got.Socket || got.FreePort || got.Port != 0 || got.Container != socket.Container {
		t.Errorf("a socket database with a socket directory: %+v, %v", got, err)
	}
	for name, input := range map[string]string{
		"free and named port": `{"image":"postgres:16-alpine","container":"projecta-test","port":5433,"free_port":true,"database":"projecta_test","user":"projecta","password":"` + password + `"}`,
		"unknown field":       `{"image":"postgres:16-alpine","container":"projecta-test","port":5433,"database":"projecta_test","user":"projecta","password":"` + password + `","extra":true}`,
		"bad container":       `{"image":"postgres:16-alpine","container":"../x","port":5433,"database":"projecta_test","user":"projecta","password":"` + password + `"}`,
		"no port":             `{"image":"postgres:16-alpine","container":"projecta-test","database":"projecta_test","user":"projecta","password":"` + password + `"}`,
		"not json":            `image: postgres`,
	} {
		if got, err := ReadServer(strings.NewReader(input)); err == nil {
			t.Errorf("%s: %+v, want an error", name, got)
		}
	}
}

// TestHoldGivesUpOnASilentPort: a port that takes connections and says
// nothing is a server that does not answer once ready_timeout is over.
func TestHoldGivesUpOnASilentPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	limit := connectLimit
	t.Cleanup(func() { connectLimit = limit })
	connectLimit = 200 * time.Millisecond
	cfg := &config.TestDB{Container: "projecta-test", Port: ln.Addr().(*net.TCPAddr).Port, Database: "projecta_test", User: "projecta"}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = (&DB{Cfg: cfg, Outside: true}).Hold(ctx, time.Minute)
	if err == nil || !strings.Contains(err.Error(), "projecta-test does not answer on "+cfg.Where()) || !strings.Contains(err.Error(), "no answer in 200ms") {
		t.Errorf("Hold on a silent port: %v, want the server, where it is and how long it was asked", err)
	}
}
