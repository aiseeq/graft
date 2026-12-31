package config

import (
	"encoding/json"
	"maps"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The cache key of a task holds its test_db as JSON: a field no config sets
// stays out of it, or the pass of every task with a database is lost.
func TestFreePortStaysOutOfTheCacheKey(t *testing.T) {
	data, err := json.Marshal(TestDB{Container: "projecta-test-pg"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "FreePort") {
		t.Errorf("the key holds FreePort: %s", data)
	}
}

const tasksBase = `schema: 1
version: {mode: git-tag}
gate:
  - task: lint
tasks:
  lint:
    desc: lint
    run:
      - go vet ./...
      - [glint, --strict]
      - sh: echo {args} | tee out.txt
    lock: read
  test:
    deps: [lint]
    run: [{task: lint}]
    lock: {name: db, mode: write}
    test_db: true
services:
  web:
    systemd_unit: web.service
    build: lint
test_db:
  image: postgres:18-alpine
  container: app-test-pg
  port: 55432
  database: app_test
  user: app
  password: app
  tmpfs: 2G
tools:
  linter:
    go_install: example.com/linter/cmd/linter@v1.2.0
    check: [linter, --version]
    expect: v1.2.0
`

func TestParseTasks(t *testing.T) {
	cfg, err := Parse([]byte(tasksBase))
	if err != nil {
		t.Fatal(err)
	}
	lint := cfg.Tasks["lint"]
	if !slices.Equal(lint.Run[0].Argv, []string{"go", "vet", "./..."}) || !slices.Equal(lint.Run[1].Argv, []string{"glint", "--strict"}) ||
		lint.Run[2].Shell != "echo {args} | tee out.txt" {
		t.Errorf("steps = %+v", lint.Run)
	}
	if *lint.Lock != (TaskLock{Name: DefaultLockName, Mode: "read"}) || *cfg.Tasks["test"].Lock != (TaskLock{Name: "db", Mode: "write"}) {
		t.Errorf("locks = %+v, %+v", lint.Lock, cfg.Tasks["test"].Lock)
	}
	if cfg.Gate[0].Task != "lint" || cfg.Tasks["test"].Run[0].Task != "lint" {
		t.Errorf("task steps = %+v %+v", cfg.Gate, cfg.Tasks["test"].Run)
	}
	if web := *cfg.Services["web"]; web != (Service{SystemdUnit: "web.service", Build: "lint"}) {
		t.Errorf("service = %+v", web)
	}
	db := cfg.TestDB
	if db.DSNVar != "TEST_DB_DSN" || !slices.Equal(db.Settings, DefaultTestDBSettings) || db.ReadyTimeout != time.Minute || db.Tmpfs != "2g" {
		t.Errorf("test_db defaults = %+v", db)
	}
	// JIT compiles the short queries of tests for longer than they run.
	if !slices.Contains(DefaultTestDBSettings, "jit=off") {
		t.Errorf("default settings %v leave jit on", DefaultTestDBSettings)
	}
	if got := db.DSN(db.Database); got != "postgres://app:app@127.0.0.1:55432/app_test?sslmode=disable" {
		t.Errorf("DSN = %s", got)
	}
}

func TestNullServiceReturnsConfigError(t *testing.T) {
	data := `schema: 1
version: {mode: none}
services:
  web: null
`
	_, err := Parse([]byte(data))
	if err == nil || !strings.Contains(err.Error(), "services.web: empty") {
		t.Fatalf("Parse error = %v, want services.web: empty", err)
	}
}

func TestTaskConfirm(t *testing.T) {
	for _, tc := range []struct {
		value string
		valid bool
	}{{"sudo", true}, {"other", false}} {
		data := strings.Replace(tasksBase, "    desc: lint\n", "    desc: lint\n    confirm: "+tc.value+"\n", 1)
		cfg, err := Parse([]byte(data))
		if tc.valid {
			if err != nil || cfg.Tasks["lint"].Confirm != tc.value {
				t.Fatalf("confirm %s: %v", tc.value, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), "tasks.lint.confirm") {
			t.Fatalf("confirm %s: %v", tc.value, err)
		}
	}
}

func TestTaskConfirmRejectsCache(t *testing.T) {
	data := strings.Replace(tasksBase, "    desc: lint\n", "    desc: lint\n    confirm: sudo\n    cache: tree\n", 1)
	_, err := Parse([]byte(data))
	if err == nil || !strings.Contains(err.Error(), "confirm cannot be combined with cache") || !strings.Contains(err.Error(), "before confirmation") {
		t.Fatalf("confirm with cache: %v", err)
	}
}

func TestTaskMemoryMax(t *testing.T) {
	data := strings.Replace(tasksBase, "    desc: lint\n", "    desc: lint\n    heavy: true\n    memory_max: 12G\n", 1)
	cfg, err := Parse([]byte(data))
	if err != nil || cfg.Tasks["lint"].MemoryMax.Value != "12G" {
		t.Fatalf("parse memory_max: task=%+v err=%v", cfg.Tasks["lint"], err)
	}
	for _, value := range []string{"0", "101%", "12GB", "-1G", "''", ""} {
		bad := strings.Replace(data, "memory_max: 12G", "memory_max: "+value, 1)
		if _, err := Parse([]byte(bad)); err == nil || !strings.Contains(err.Error(), "tasks.lint.memory_max") {
			t.Errorf("memory_max %s error = %v", value, err)
		}
	}
	if _, err := Parse([]byte(strings.Replace(data, "    heavy: true\n", "", 1))); err == nil || !strings.Contains(err.Error(), "tasks.lint.memory_max") {
		t.Errorf("memory_max without heavy error = %v", err)
	}
	empty := strings.Replace(data, "memory_max: 12G", "memory_max: ''", 1)
	if _, err := Parse([]byte(empty)); err == nil {
		t.Error("empty memory_max accepted")
	}
}

// TestParseTestDBNames: dsn_var is a name of an environment variable.
func TestParseTestDBNames(t *testing.T) {
	const db = "schema: 1\nversion: {mode: none}\ntest_db: {image: postgres:16-alpine, container: projecta-test, port: 5432, database: projecta_test, user: projecta, password: projecta, "
	for _, name := range []string{"X Y", "X;Y", "9X", "X=Y", "X-Y", "$X"} {
		_, err := Parse([]byte(db + "dsn_var: '" + name + "'}\n"))
		if err == nil || !strings.Contains(err.Error(), "test_db.dsn_var: not a name of an environment variable") {
			t.Errorf("dsn_var %q: %v", name, err)
		}
	}
	if _, err := Parse([]byte(db + "dsn_var: _Projecta_DSN2}\n")); err != nil {
		t.Errorf("a good dsn_var: %v", err)
	}
}

// TestParseTestDBErrorsHideValues: an address with its password put into a
// field of test_db by mistake does not reach the error, which names the field.
func TestParseTestDBErrorsHideValues(t *testing.T) {
	secret := "hid" + "den"
	address := "postgres://projecta:" + secret + "@db/x"
	for _, tc := range []struct {
		name, field string
		db          TestDB
	}{
		{"image", "test_db.image", TestDB{Image: "-" + address}},
		{"database", "test_db.database", TestDB{Database: address}},
		{"a long database", "test_db.database", TestDB{Database: secret + strings.Repeat("a", 50), Migrations: "migrations"}},
		{"user", "test_db.user", TestDB{User: address}},
		{"dsn_var", "test_db.dsn_var", TestDB{DSNVar: address}},
		{"tmpfs", "test_db.tmpfs", TestDB{Tmpfs: address}},
		{"absolute migrations", "test_db.migrations", TestDB{Migrations: "/" + address}},
		{"migrations outside", "test_db.migrations", TestDB{Migrations: "../" + address}},
		{"migrations with a backslash", "test_db.migrations", TestDB{Migrations: `a\` + address}},
		{"settings", "test_db.settings", TestDB{Socket: true, Settings: []string{"unix_socket_directories=" + address}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := tc.db
			db.Container, db.Password = "projecta-test", "projecta"
			if !db.Socket {
				db.Port = 5432
			}
			for _, d := range []struct {
				field *string
				value string
			}{{&db.Image, "postgres:16-alpine"}, {&db.Database, "projecta_test"}, {&db.User, "projecta"}} {
				if *d.field == "" {
					*d.field = d.value
				}
			}
			err := ValidateTestDB(&db)
			if err == nil || !strings.HasPrefix(err.Error(), tc.field+":") || strings.Contains(err.Error(), secret) {
				t.Errorf("error = %v, want one of %s without the value", err, tc.field)
			}
		})
	}
	err := ValidateTestDB(&TestDB{Image: "postgres:16-alpine", Container: "projecta-test", Port: 5432, Database: "projecta_test", User: "projecta", Password: "projecta", Tmpfs: "12345k"})
	if err == nil || !strings.HasPrefix(err.Error(), "test_db.tmpfs:") || strings.Contains(err.Error(), "12345") {
		t.Errorf("a tmpfs too small: %v", err)
	}
}

func TestParseTestDBMigrateHidesCommand(t *testing.T) {
	secret := "migr" + "ate-decoy"
	base := `schema: 1
version: {mode: none}
test_db: {image: postgres:16-alpine, container: projecta-test, port: 5432, database: projecta_test, user: projecta, password: projecta, migrate: `
	for _, tc := range []struct{ name, command, want string }{
		{"glob", `goose postgres ` + secret + `? up`, `glob "?"`},
		{"shell", `goose postgres $` + secret + ` up`, `shell syntax "$"`},
		{"assignment", `DB_PASSWORD=` + secret + ` goose up`, "variable assignment"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(base + `"` + tc.command + `"}` + "\n"))
			if err == nil || !strings.Contains(err.Error(), "test_db.migrate") || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), secret) {
				t.Fatalf("Parse error = %v, want migrate reason without command", err)
			}
		})
	}
	_, err := Parse([]byte("schema: 1\nversion: {mode: none}\ntasks:\n  lint:\n    run: ['go $" + secret + "']\n"))
	if err == nil || !strings.Contains(err.Error(), secret) {
		t.Fatalf("ordinary task command error = %v, want command for locating step", err)
	}
}

func TestValidateTestDBInvalidContainer(t *testing.T) {
	for _, tc := range []struct {
		name string
		db   TestDB
	}{
		{"invalid", TestDB{Image: "postgres:16-alpine", Container: "bad/cont" + "ainer-decoy"}},
		{"socket path too long", TestDB{Image: "postgres:16-alpine", Container: "projecta-test", Socket: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := tc.db
			if tc.name == "socket path too long" {
				db.Container = strings.Repeat("a", 50) + "cont" + "ainer-decoy"
			}
			err := ValidateTestDB(&db)
			if err == nil || strings.Contains(err.Error(), "image and container are required") || strings.Contains(err.Error(), db.Container) {
				t.Fatalf("ValidateTestDB error = %v", err)
			}
		})
	}
}

// TestParseTestDBSocket: a socket database has no port, its socket lives
// under the user's cache and the DSN names that directory.
func TestParseTestDBSocket(t *testing.T) {
	cache := filepath.Join(string(filepath.Separator), "cache")
	t.Setenv("XDG_CACHE_HOME", cache)
	data := strings.Replace(tasksBase, "  port: 55432\n", "  socket: true\n", 1)
	cfg, err := Parse([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	db := cfg.TestDB
	dir := filepath.Join(cache, "graft", "testdb", "app-test-pg")
	if db.SocketDir != dir {
		t.Errorf("socket dir = %s, want %s", db.SocketDir, dir)
	}
	want := "postgres://app:app@/app_test?host=" + url.QueryEscape(dir) + "&sslmode=disable"
	if got := db.DSN(db.Database); got != want {
		t.Errorf("DSN = %s, want %s", got, want)
	}
	if u, err := url.Parse(db.DSN("x")); err != nil || u.Query().Get("host") != dir || u.Path != "/x" {
		t.Errorf("the DSN does not read back: %v %v", u, err)
	}
	// The kernel takes a socket path of 107 bytes at most.
	t.Setenv("XDG_CACHE_HOME", "/"+strings.Repeat("c", 70))
	if _, err := Parse([]byte(data)); err == nil || !strings.Contains(err.Error(), "over the 107 a unix socket allows") {
		t.Errorf("a socket path too long: %v", err)
	}
}

func TestParseTasksErrors(t *testing.T) {
	cases := map[string]string{
		"reserved name":     strings.Replace(tasksBase, "  lint:\n    desc", "  commit:\n    desc", 1),
		"reserved exec":     strings.Replace(tasksBase, "  lint:\n    desc", "  exec:\n    desc", 1),
		"reserved worktree": strings.Replace(tasksBase, "  lint:\n    desc", "  worktree:\n    desc", 1),
		"reserved leaks":    strings.Replace(tasksBase, "  lint:\n    desc", "  leaks:\n    desc", 1),
		"bad name":          strings.Replace(tasksBase, "  lint:\n    desc", "  Lint:\n    desc", 1),
		"unknown dep":       strings.Replace(tasksBase, "deps: [lint]", "deps: [nosuch]", 1),
		"unknown step task": strings.Replace(tasksBase, "run: [{task: lint}]", "run: [{task: nosuch}]", 1),
		"unknown gate task": strings.Replace(tasksBase, "  - task: lint", "  - task: nosuch", 1),
		"cycle":             strings.Replace(tasksBase, "      - go vet ./...", "      - task: test", 1),
		"empty task":        strings.Replace(tasksBase, "    deps: [lint]\n    run: [{task: lint}]\n", "", 1),
		"step map two keys": strings.Replace(tasksBase, "run: [{task: lint}]", "run: [{task: lint, sh: x}]", 1),
		"bad lock mode":     strings.Replace(tasksBase, "lock: read", "lock: exclusive", 1),
		"dir escapes":       strings.Replace(tasksBase, "    lock: read", "    lock: read\n    dir: ../x", 1),
		"unknown tests":     strings.Replace(tasksBase, "    lock: read", "    lock: read\n    tests: mocha", 1),
		"test_db w/o db":    tasksBase[:strings.Index(tasksBase, "test_db:\n  image")] + tasksBase[strings.Index(tasksBase, "tools:"):],
		"service bad build": strings.Replace(tasksBase, "build: lint", "build: nosuch", 1),
		"db name":           strings.Replace(tasksBase, "database: app_test", "database: app-test", 1),
		"image is a flag":   strings.Replace(tasksBase, "image: postgres:18-alpine", "image: --privileged", 1),
		"no password":       strings.Replace(tasksBase, "  password: app\n", "", 1),
		"no port":           strings.Replace(tasksBase, "  port: 55432\n", "", 1),
		"socket and port":   strings.Replace(tasksBase, "  port: 55432\n", "  port: 55432\n  socket: true\n", 1),
		"socket dirs set":   strings.Replace(tasksBase, "  port: 55432\n", "  socket: true\n  settings: [unix_socket_directories=/tmp]\n", 1),
		"tmpfs unit":        strings.Replace(tasksBase, "tmpfs: 2G", "tmpfs: 2gb", 1),
		"tmpfs no unit":     strings.Replace(tasksBase, "tmpfs: 2G", "tmpfs: 2048", 1),
		"tmpfs zero":        strings.Replace(tasksBase, "tmpfs: 2G", "tmpfs: 0g", 1),
		"tmpfs too small":   strings.Replace(tasksBase, "tmpfs: 2G", "tmpfs: 32m", 1),
		"tmpfs options":     strings.Replace(tasksBase, "tmpfs: 2G", "tmpfs: '2g,mode=777'", 1),
		"tool other query":  strings.Replace(tasksBase, "@v1.2.0", "@master", 1),
		"tool w/o expect":   strings.Replace(tasksBase, "    expect: v1.2.0\n", "", 1),
		"tool w/o install":  strings.Replace(tasksBase, "    go_install: example.com/linter/cmd/linter@v1.2.0\n", "", 1),
		"tool two installs": strings.Replace(tasksBase, "    go_install: example.com/linter/cmd/linter@v1.2.0\n", "    go_install: example.com/linter/cmd/linter@v1.2.0\n    manual: sudo dnf install linter\n", 1),
		"tool w/o check":    strings.Replace(tasksBase, "    check: [linter, --version]\n", "", 1),
		"manual w/o check":  strings.Replace(tasksBase, "    go_install: example.com/linter/cmd/linter@v1.2.0\n    check: [linter, --version]\n    expect: v1.2.0\n", "    manual: sudo dnf install linter\n", 1),
		"binary with check": strings.Replace(tasksBase, "    expect: v1.2.0\n", "    expect: v1.2.0\n    binary: lint\n", 1),
		"binary a path":     strings.Replace(tasksBase, "    check: [linter, --version]\n    expect: v1.2.0\n", "    binary: bin/linter\n", 1),
		"binary manual":     strings.Replace(tasksBase, "    go_install: example.com/linter/cmd/linter@v1.2.0\n", "    manual: sudo dnf install linter\n    binary: linter\n", 1),
	}
	for name, data := range cases {
		if data == tasksBase {
			t.Fatalf("%s: replacement did not apply", name)
		}
		if _, err := Parse([]byte(data)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

// A go_install tool without check and expect is verified by its Go build
// info; the program is named as go install names it.
func TestToolBuildInfoMode(t *testing.T) {
	data := strings.Replace(tasksBase, "    check: [linter, --version]\n    expect: v1.2.0\n", "", 1) + `  pg:
    go_install: example.com/pg/v3/cmd/pg-tool@v3.1.0
    tags: [postgres]
    binary: pgtool
  versioned:
    go_install: example.com/versioned/v2@v2.0.1
  first:
    go_install: example.com/first/v1@v1.0.0
  unpinned:
    go_install: example.com/unpinned/cmd/unpinned
  latest:
    go_install: example.com/latest/cmd/latest@latest
`
	cfg, err := Parse([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string][3]string{
		"linter":    {"linter", "example.com/linter/cmd/linter", "v1.2.0"},
		"pg":        {"pgtool", "example.com/pg/v3/cmd/pg-tool", "v3.1.0"},
		"versioned": {"versioned", "example.com/versioned/v2", "v2.0.1"},
		"first":     {"v1", "example.com/first/v1", "v1.0.0"},
		"unpinned":  {"unpinned", "example.com/unpinned/cmd/unpinned", ""},
		"latest":    {"latest", "example.com/latest/cmd/latest", ""},
	} {
		tool := cfg.Tools[name]
		pkg, version := tool.Pin()
		if got := [3]string{tool.Program(), pkg, version}; got != want || tool.UsesBuildInfo() == false {
			t.Errorf("%s: program, package, version = %q, build info %v; want %q", name, got, tool.UsesBuildInfo(), want)
		}
	}
	base, err := Parse([]byte(tasksBase))
	if err != nil {
		t.Fatal(err)
	}
	if l := base.Tools["linter"]; l.UsesBuildInfo() || l.Program() != "linter" {
		t.Errorf("check mode: build info %v, program %q", l.UsesBuildInfo(), l.Program())
	}
}

func TestShellLabel(t *testing.T) {
	for in, want := range map[string]string{
		"echo hi": "echo hi",
		"set -eu\n# make room\n\nmkdir x\nmv a b\n": "mkdir x ...",
		"  go build  ": "go build",
	} {
		if got := shellLabel(in); got != want {
			t.Errorf("shellLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseKeysArgsAndUnits(t *testing.T) {
	base := `schema: 1
version: {mode: git-tag}
dotenv_sets:
  db: [DB_URL, 'DB_POOL?']
tasks:
  t:
    dotenv_sets: [db]
    dotenv:
      - DB_POOL
      - EXTRA?
    args: required
    usage: <file>
    run: [[cp, '{args}', '--to={args}']]
services:
  web:
    systemd_unit: web.service
    addr: ':8080'
`
	cfg, err := Parse([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	want := []DotEnvKey{{Name: "DB_URL"}, {Name: "DB_POOL"}, {Name: "EXTRA", Optional: true}}
	if !slices.Equal(cfg.Tasks["t"].Keys, want) {
		t.Errorf("keys = %+v", cfg.Tasks["t"].Keys)
	}
	cases := map[string]string{
		"unknown set":          strings.Replace(base, "dotenv_sets: [db]", "dotenv_sets: [cache]", 1),
		"bad key":              strings.Replace(base, "EXTRA?", "EXTRA??", 1),
		"unquoted flow KEY?":   strings.Replace(base, "'DB_POOL?'", "DB_POOL?", 1),
		"args w/o {args}":      strings.Replace(base, "[[cp, '{args}', '--to={args}']]", "[[cp, a, b]]", 1),
		"bad args value":       strings.Replace(base, "args: required", "args: many", 1),
		"placeholder twice":    strings.Replace(base, "'--to={args}'", "'{args}{args}'", 1),
		"bad unit":             strings.Replace(base, "web.service", "web", 1),
		"service without unit": strings.Replace(base, "    systemd_unit: web.service\n", "", 1),
	}
	for name, data := range cases {
		if data == base {
			t.Fatalf("%s: replacement did not apply", name)
		}
		if _, err := Parse([]byte(data)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestUnquotedOptionalKeyHint(t *testing.T) {
	_, err := Parse([]byte("schema: 1\nversion: {mode: none}\ndotenv_sets: {db: [A, B?]}\n"))
	if err == nil || !strings.Contains(err.Error(), "must be quoted") {
		t.Errorf("err = %v", err)
	}
}

func TestStepMaps(t *testing.T) {
	base := "schema: 1\nversion: {mode: none}\nservices:\n  web: {systemd_unit: web.service}\ntasks:\n  t:\n    run:\n      - STEP\n"
	for step, want := range map[string]string{
		"echo a: b":             "was read as a map",
		"{service: start nope}": `unknown service "nope"`,
		"{service: fly web}":    "is not start|stop|restart",
		"{sh: ''}":              "empty",
	} {
		_, err := Parse([]byte(strings.Replace(base, "STEP", step, 1)))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", step, err, want)
		}
	}
	cfg, err := Parse([]byte(strings.Replace(base, "STEP", "{service: restart web}", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if s := cfg.Tasks["t"].Run[0]; s.ServiceAction != "restart" || s.ServiceName != "web" {
		t.Errorf("step = %+v", s)
	}
	_, err = Parse([]byte("schema: 1\nversion: {mode: none}\ndotenv_sets: {db: [A!, B]}\n"))
	if err != nil {
		t.Errorf("KEY! in a flow list: %v", err)
	}
}

func TestUnquotedArgsHints(t *testing.T) {
	base := "schema: 1\nversion: {mode: none}\ntasks:\n  t:\n    run: [STEP]\n"
	for step, want := range map[string]string{
		"[go, test, {args}]":           "quote {args} in a [...] list",
		"[go, --run={args}]":           "{args} inside [...] must be quoted",
		"[go, '--run={args}', {args}]": "quote {args} in a [...] list",
	} {
		_, err := Parse([]byte(strings.Replace(base, "STEP", step, 1)))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", step, err, want)
		}
	}
	if _, err := Parse([]byte(strings.Replace(base, "STEP", "[go, '--run={args}', '{args}']", 1))); err != nil {
		t.Errorf("quoted: %v", err)
	}
}

// A task with cache whose deps or task steps reach a task with confirm, at
// any depth, is refused: a cache hit returns before them, so the confirmed
// run would silently not happen. A cached task without confirm below it is
// fine.
func TestTaskCacheWrappingConfirmRefused(t *testing.T) {
	const base = "schema: 1\nversion: {mode: git-tag}\ngate: []\ntasks:\n" +
		"  push:\n    run: [./push.sh]\n    confirm: sudo\n" +
		"  mid:\n    run: [{task: mid2}]\n" +
		"  mid2:\n    deps: [push]\n    run: [./mid.sh]\n" +
		"  plain:\n    run: [./build.sh]\n"
	for _, wrapper := range []string{
		"  ship:\n    deps: [push]\n    run: [./notes.sh]\n    cache: tree\n",
		"  ship:\n    run: [{task: mid}]\n    cache: tree\n",
	} {
		_, err := Parse([]byte(base + wrapper))
		if err == nil || !strings.Contains(err.Error(), "tasks.ship.cache: task push has confirm") {
			t.Errorf("%s: %v", wrapper, err)
		}
	}
	for _, step := range []string{"[graft push]", "[graft run push]", "[[graft, exec, --heavy, --, graft, push]]", "[{sh: \"graft push --dry-run\"}]"} {
		_, err := Parse([]byte(base + "  ship:\n    run: " + step + "\n    cache: tree\n"))
		if err == nil || !strings.Contains(err.Error(), "runs graft push: task push has confirm") {
			t.Errorf("%s: %v", step, err)
		}
	}
	// graft <task> whose task reaches confirm through its own deps.
	if _, err := Parse([]byte(base + "  ship:\n    run: [graft mid]\n    cache: tree\n")); err == nil || !strings.Contains(err.Error(), "runs graft mid: task push has confirm") {
		t.Errorf("graft mid: %v", err)
	}
	if _, err := Parse([]byte(base + "  ship:\n    deps: [plain]\n    run: [./notes.sh, graft plain]\n    cache: tree\n")); err != nil {
		t.Errorf("cache over a chain without confirm: %v", err)
	}
}

func TestTaskAliasTargets(t *testing.T) {
	const base = `schema: 1
version: {mode: none}
tasks:
  full: {heavy: true, remote: true, run: [true]}
  selected: {heavy: true, remote: false, run: [[echo, '{args}']]}
  suite:
    run: [['{task}', full, selected, '{args}']]
`
	cfg, err := Parse([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	task := cfg.Tasks["suite"]
	if !task.Heavy || task.Remote == nil || !*task.Remote || task.WithArgs != "selected" || !task.TakesArgs() {
		t.Fatalf("wrong alias settings: %+v", task)
	}
	own := strings.Replace(base, "full: {heavy: true, remote: true, run: [true]}", "full: {tests: go, rerun: {task: full, args: [-run, '{test_re}']}, run: [[go, test, '{args}']]}", 1)
	if _, err := Parse([]byte(own)); err != nil {
		t.Errorf("an alias is refused for the rerun its task has: %v", err)
	}
	for _, data := range []string{
		strings.Replace(base, "full, selected", "missing, selected", 1),
		strings.Replace(base, "full, selected", "full, full", 1),
		strings.Replace(base, "full, selected", "suite, selected", 1),
		base + "    confirm: sudo\n",
		strings.Replace(base, "['{task}'", "[echo, '{task}'", 1),
		strings.Replace(base, "'{task}'", "'prefix{task}'", 1),
		base + "gate: [[echo, '{task}']]\n",
		strings.Replace(base, "[['{task}'", "[true, ['{task}'", 1),
		strings.Replace(base, "selected, '{args}']]", "selected, '{args}'], true]", 1),
		base + "  other: {tests: go, run: [true], rerun: {task: suite, args: [-run, '{test_re}']}}\n",
	} {
		if _, err := Parse([]byte(data)); err == nil {
			t.Errorf("accepted invalid alias: %s", data)
		}
	}
}

// The key of a recorded pass is made of the task's JSON: a field that appears
// in it or leaves it loses the passes of every project at once, and with them
// the full runs a deploy asks for. A new field takes json:",omitempty".
func TestTaskJSONKeepsItsFields(t *testing.T) {
	data, err := json.Marshal(Task{})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"Args", "Cache", "Confirm", "Deps", "Desc", "Dir", "DotEnv", "DotEnvSets", "Env", "Heavy", "KeepGoing",
		"Keys", "Lock", "MemoryHigh", "MemoryMax", "Remote", "Run", "TestDB", "Tests", "Usage",
	}
	if got := slices.Sorted(maps.Keys(fields)); !slices.Equal(got, want) {
		t.Fatalf("fields of an empty task: %q, want %q", got, want)
	}
}

func TestAlongsideConfig(t *testing.T) {
	base := `schema: 1
version: {mode: none}
gate:
  - task: alpha
  - task: beta
    alongside: true
tasks:
  alpha: {heavy: true, remote: true, run: [true]}
  beta: {heavy: true, remote: true, run: [true]}
`
	cfg, err := Parse([]byte(base))
	if err != nil {
		t.Fatalf("accepted config: %v", err)
	}
	if !cfg.Gate[1].Alongside {
		t.Fatal("alongside was lost")
	}
	definition, err := json.Marshal(cfg.Gate[1])
	if err != nil || !strings.Contains(string(definition), `"Alongside":true`) {
		t.Fatalf("gate cache definition %s: %v", definition, err)
	}
	if _, err := Parse([]byte(strings.Replace(base, "  alpha: {heavy: true", "  alpha: {lock: read, heavy: true", 1))); err != nil {
		t.Errorf("a read lock: %v", err)
	}
	three := strings.Replace(base, "tasks:\n", "  - {task: gamma, alongside: true}\ntasks:\n  gamma: {deps: [DEP], run: [true]}\n  other: {run: [true]}\n", 1)
	if _, err := Parse([]byte(strings.Replace(three, "DEP", "other", 1))); err != nil {
		t.Errorf("three steps at once: %v", err)
	}
	bad := []struct{ name, text, contains string }{
		{"shared with the first of three", strings.Replace(three, "DEP", "alpha", 1), "both run alpha"},
		{"first", strings.Replace(base, "  - task: alpha\n", "  - task: alpha\n    alongside: true\n", 1), "needs a task step before it"},
		{"false", strings.Replace(base, "alongside: true", "alongside: false", 1), "alongside: true"},
		{"non-task", strings.Replace(base, "  - task: alpha", "  - [true]", 1), "needs a task step before it"},
		{"shared dependency", strings.Replace(strings.Replace(base, "  alpha: {heavy", "  common: {run: [true]}\n  alpha: {deps: [common], heavy", 1), "  beta: {heavy", "  beta: {deps: [common], heavy", 1), "both run common"},
		{"service", "services: {web: {systemd_unit: web.service}}\n" + strings.Replace(base, "  alpha: {heavy: true, remote: true, run: [true]}", "  alpha: {heavy: true, remote: true, run: [{service: start web}]}", 1), "manage services"},
		{"install", strings.Replace(base, "  alpha: {heavy: true, remote: true, run: [true]}", "  alpha: {heavy: true, remote: true, run: [{install: app, to: bin}]}", 1), "install"},
		{"lock", strings.Replace(base, "  alpha: {heavy: true, remote: true, run: [true]}", "  alpha: {heavy: true, remote: true, lock: write, run: [true]}", 1), "write lock"},
		{"confirm", strings.Replace(base, "  alpha: {heavy: true, remote: true, run: [true]}", "  alpha: {heavy: true, remote: true, confirm: sudo, run: [true]}", 1), "confirm"},
		{"test db", strings.Replace(base, "  alpha: {heavy: true, remote: true, run: [true]}", "  alpha: {heavy: true, remote: true, test_db: true, run: [true]}", 1), "test_db"},
		{"task run", strings.Replace(base, "  alpha: {heavy: true, remote: true, run: [true]}", "  alpha: {run: [{task: beta, alongside: true}]}", 1), "only for the steps of gate"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.text)); err == nil || !strings.Contains(err.Error(), tc.contains) {
				t.Fatalf("error = %v, want %q", err, tc.contains)
			}
		})
	}
}

func TestRerunTemplateOfAGoTestInAnotherDirectory(t *testing.T) {
	for _, tc := range []struct {
		argv []string
		want bool
	}{
		{[]string{"go", "test", ArgsPlaceholder}, true},
		{[]string{"go", "-C", "sub", "test", ArgsPlaceholder}, true},
		{[]string{"go", "-C", "test", "vet", ArgsPlaceholder}, false},
		{[]string{"go", "-C", "sub", "test", "./..."}, false},
		{[]string{ArgsPlaceholder}, false},
	} {
		task := &Task{Tests: TestsGo, Run: []Step{{Argv: tc.argv}}}
		if got := task.RerunTemplate("unit") != nil; got != tc.want {
			t.Errorf("%q has a template: %v, want %v", tc.argv, got, tc.want)
		}
	}
}
