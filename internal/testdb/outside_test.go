package testdb

import (
	"encoding/json"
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
	data, err := json.Marshal(ServerOf(cfg))
	if err != nil {
		t.Fatal(err)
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
	for name, input := range map[string]string{
		"unknown field": `{"image":"postgres:16-alpine","container":"projecta-test","port":5433,"database":"projecta_test","user":"projecta","password":"` + password + `","socket":true}`,
		"bad container": `{"image":"postgres:16-alpine","container":"../x","port":5433,"database":"projecta_test","user":"projecta","password":"` + password + `"}`,
		"no port":       `{"image":"postgres:16-alpine","container":"projecta-test","database":"projecta_test","user":"projecta","password":"` + password + `"}`,
		"not json":      `image: postgres`,
	} {
		if got, err := ReadServer(strings.NewReader(input)); err == nil {
			t.Errorf("%s: %+v, want an error", name, got)
		}
	}
}
