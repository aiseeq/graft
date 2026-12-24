package config

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestReleaseAuthorsConfig(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
		want string
	}{
		{"missing", minimal, ""},
		{"nonempty", minimal + "release:\n  authors: [dev@example.org]\n", ""},
		{"empty", minimal + "release:\n  authors: []\n", "release.authors: must contain at least one e-mail address"},
		{"null", minimal + "release:\n  authors:\n", "release.authors: must contain at least one e-mail address"},
		{"unknown key", minimal + "release:\n  other: true\n", `field "other" not found in type config.Release`},
		{"blank entry", minimal + "release:\n  authors: ['']\n", "release.authors[0]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.data))
			if tc.want == "" && err != nil {
				t.Fatal(err)
			}
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("Parse error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestReleaseDescriptionWordsConfig(t *testing.T) {
	base := `schema: 1
version: {mode: none}
envs: {local: {}}
deploy: {remote: origin, targets: {test: {env: local, run: [sh, deploy.sh]}}}
release_notes:
  jira: {project_keys: [PROJ], description_words: [internal, Gate]}
`
	if _, err := Parse([]byte(base)); err != nil {
		t.Fatal(err)
	}
	bad := strings.Replace(base, "[internal, Gate]", "[internal, '']", 1)
	if _, err := Parse([]byte(bad)); err == nil || !strings.Contains(err.Error(), "release_notes.jira.description_words[1]: must not be empty") {
		t.Fatalf("blank description word error = %v", err)
	}
}

func TestSplitCommand(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"make smoke", []string{"make", "smoke"}},
		{"  go   test  -short ./... ", []string{"go", "test", "-short", "./..."}},
		{`bash scripts/smoke.sh`, []string{"bash", "scripts/smoke.sh"}},
		{`go test -run 'Test[A-Z]*'`, []string{"go", "test", "-run", "Test[A-Z]*"}},
		{`echo "a b" c`, []string{"echo", "a b", "c"}},
		{`echo "say \"hi\" \$x"`, []string{"echo", `say "hi" $x`}},
		{`echo "back\slash"`, []string{"echo", `back\slash`}},
		{`echo a\ b`, []string{"echo", "a b"}},
		{`echo ''`, []string{"echo", ""}},
		{`echo x~y`, []string{"echo", "x~y"}},
	}
	for _, c := range cases {
		got, err := SplitCommand(c.in)
		if err != nil {
			t.Errorf("SplitCommand(%q): %v", c.in, err)
			continue
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("SplitCommand(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSplitCommandRejectsShellSyntax(t *testing.T) {
	for _, in := range []string{
		"make smoke && make lint",
		"go test | tee log",
		"go test > log",
		"echo $HOME",
		`echo "$HOME"`,
		"echo `date`",
		"echo $(date)",
		"rm *.tmp",
		"ls ~/bin",
		"CGO_ENABLED=0 go build",
		"a; b",
		`echo "open`,
		`echo 'open`,
		"",
		"   ",
	} {
		if got, err := SplitCommand(in); err == nil {
			t.Errorf("SplitCommand(%q) = %q, want an error", in, got)
		}
	}
}

const minimal = "schema: 1\nversion:\n  mode: none\n"

func TestParseDefaults(t *testing.T) {
	cfg, err := Parse([]byte("schema: 1\nversion:\n  mode: file\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Version.File != "VERSION" || cfg.Version.TagPrefix != "v" {
		t.Errorf("version defaults: %+v", cfg.Version)
	}
	if cfg.Hooks.Dir != ".githooks" || cfg.Lock.Timeout != 15*time.Minute {
		t.Errorf("hooks/lock defaults: %+v %+v", cfg.Hooks, cfg.Lock)
	}
	if !cfg.Checks.Secrets.IsEnabled() || !cfg.Checks.LargeFiles.IsEnabled() {
		t.Error("checks must be on by default")
	}
	if cfg.Checks.LargeFiles.MaxBinaryBytes != 1<<20 || cfg.Checks.LargeFiles.MaxTextBytes != 5<<20 {
		t.Errorf("size defaults: %+v", cfg.Checks.LargeFiles)
	}
	if cfg.Ticket != nil {
		t.Error("ticket must stay unset without a ticket section")
	}
}

func TestParseErrorsHideYAMLValues(t *testing.T) {
	secret := "yaml" + "decoy"
	base := "schema: 1\n"
	for _, tc := range []struct {
		name, data, want string
	}{
		{"unknown field", base + "version:\n  mode: none\n  'postgres://projecta:" + secret + "@db/x': x\n", "field"},
		{"duplicate key", base + "version:\n  mode: none\n  'postgres://projecta:" + secret + "@db/x': x\n  'postgres://projecta:" + secret + "@db/x': y\n", "already defined"},
		{"wrong type", "schema: '" + secret + "'\n", "into int"},
		{"wrong type, two lines", "schema: \"y\\n" + secret + "\"\n", "!!str into int"},
		{"number for a list", base + "gate: 90210\n", "!!int into"},
		{"unknown anchor", base + "version: *" + secret + "\n", "unknown anchor"},
		{"unsafe unknown key", base + "version:\n  'postgres://projecta:" + secret + "@db/x': x\n", "field"},
		{"unknown key with spaces", base + "version:\n  'a key " + secret + " b': x\n", "field <key> not found"},
		{"unknown key, two lines", base + "version:\n  \"a\\n" + secret + "\": x\n", "field <key> not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.data))
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), secret) || strings.ContainsAny(err.Error(), "`") || strings.Contains(err.Error(), "90210") {
				t.Fatalf("Parse error = %v, want %q without value", err, tc.want)
			}
		})
	}
	_, err := Parse([]byte(base + "version:\n  mode: none\n  gaet: true\n"))
	if err == nil || !strings.Contains(err.Error(), "gaet") {
		t.Fatalf("unknown key error = %v, want safe key name", err)
	}
}

func TestProjectModulesHoldBranches(t *testing.T) {
	cfg, err := Parse([]byte(minimal + "modules:\n  hold_branches: ['fix/*-hotfix']\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !BranchMatches(cfg.Modules.Hold, "fix/PROJ-123-hotfix") || BranchMatches(cfg.Modules.Hold, "fix/PROJ-123") {
		t.Fatal("modules.hold_branches was not compiled as a branch glob")
	}
	if _, err := Parse([]byte(minimal + "modules:\n  hold_branhes: ['fix/*']\n")); err == nil || !strings.Contains(err.Error(), "hold_branhes") {
		t.Fatalf("unknown modules key error = %v", err)
	}
	if _, err := Parse([]byte(minimal + "modules:\n  hold_branches: ['../fix/*']\n")); err == nil || !strings.Contains(err.Error(), "modules.hold_branches[0]") {
		t.Fatalf("invalid module branch glob error = %v", err)
	}
}

func TestProjectCannotSetMachineLightLimit(t *testing.T) {
	_, err := Parse([]byte(minimal + "limits:\n  light: 2s\n"))
	if err == nil || !strings.Contains(err.Error(), "limits.light is machine-wide and must be set in the user config") {
		t.Fatalf("Parse project limits error = %v", err)
	}
}

func TestReviewerReminderConfigValidation(t *testing.T) {
	base := minimal + `envs:
  local: {}
deploy:
  remote: origin
  targets:
    test:
      env: local
      run: [sh, deploy.sh]
      reviewer_reminder: {statuses: [Testing]}
release_notes:
  jira:
    project_keys: [PROJ]
`
	if _, err := Parse([]byte(base)); err != nil {
		t.Fatalf("valid reviewer_reminder config: %v", err)
	}
	noStatuses := strings.Replace(base, "reviewer_reminder: {statuses: [Testing]}", "reviewer_reminder: {}", 1)
	if _, err := Parse([]byte(noStatuses)); err == nil || !strings.Contains(err.Error(), "deploy.targets.test.reviewer_reminder.statuses: required") {
		t.Fatalf("missing statuses error = %v", err)
	}
	noProjectKeys := strings.Replace(base, "release_notes:\n  jira:\n    project_keys: [PROJ]\n", "", 1)
	if _, err := Parse([]byte(noProjectKeys)); err == nil || !strings.Contains(err.Error(), "deploy.targets.test.reviewer_reminder: needs release_notes.jira.project_keys") {
		t.Fatalf("missing project keys error = %v", err)
	}
}

func TestStaticcheckConfig(t *testing.T) {
	cfg, err := Parse([]byte(minimal + "staticcheck:\n  enabled: true\n"))
	if err != nil || !cfg.Staticcheck.Enabled {
		t.Fatalf("Staticcheck = %+v, err = %v", cfg.Staticcheck, err)
	}
	cfg, err = Parse([]byte(minimal))
	if err != nil || cfg.Staticcheck.Enabled {
		t.Fatalf("default Staticcheck = %+v, err = %v", cfg.Staticcheck, err)
	}
}

func TestIgnoredSourcesConfig(t *testing.T) {
	for _, tc := range []struct {
		name, yaml, want string
	}{
		{"extension", "extensions: [.go]", "bare extension"},
		{"path", "exceptions: [{reason: generated}]", "path: required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(minimal + "checks:\n  ignored_sources:\n    " + tc.yaml + "\n"))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
	cfg, err := Parse([]byte(minimal + "checks:\n  ignored_sources:\n    enabled: false\n    extensions: [GO]\n"))
	if err != nil || cfg.Checks.IgnoredSources.IsEnabled() || !slices.Equal(cfg.Checks.IgnoredSources.Extensions, []string{"go"}) {
		t.Fatalf("config = %+v, error = %v", cfg, err)
	}
}

func TestParseFull(t *testing.T) {
	cfg, err := Parse([]byte(`
schema: 1
gate:
  - make smoke
  - [sh, -c, 'go vet ./... && go test ./...']
version:
  mode: file
  file: meta/VERSION
  tag_on_commit: true # ignored, so it does not conflict with the lock below
  sync:
    - path: web/package.json
      format: json
      key: [version]
    - path: config.yaml
      format: regex
      pattern: 'version:\s*"([^"]*)"'
    - path: web/VERSION
      format: plain
ticket:
  pattern: '[A-Z][A-Z]+-[0-9]+'
push:
  remotes: [origin]
checks:
  secrets:
    enabled: false
    extra_patterns: ['token_[a-z]{10}']
    exceptions:
      - path: 'testdata/**'
        reason: synthetic keys
  large_files:
    max_binary_bytes: 10
    binary_extensions: [PNG]
hooks:
  dir: tools/hooks
lock:
  timeout: 90s
  scope: worktree
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Gate[1].Argv; !slices.Equal(got, []string{"sh", "-c", "go vet ./... && go test ./..."}) {
		t.Errorf("list command: %q", got)
	}
	if cfg.Version.Sync[1].Regexp == nil || cfg.Ticket.Regexp == nil {
		t.Error("patterns must be compiled")
	}
	if cfg.Checks.Secrets.IsEnabled() {
		t.Error("secrets: enabled false ignored")
	}
	if !slices.Equal(cfg.Checks.LargeFiles.BinaryExtensions, []string{"png"}) {
		t.Errorf("extensions: %q", cfg.Checks.LargeFiles.BinaryExtensions)
	}
	if cfg.Lock.Timeout != 90*time.Second {
		t.Errorf("timeout: %v", cfg.Lock.Timeout)
	}
}

func TestTicketHintRequiresPattern(t *testing.T) {
	if _, err := Parse([]byte("schema: 1\nversion: {mode: none}\nticket: {hint: 'Find a key'}\n")); err == nil || !strings.Contains(err.Error(), "ticket.pattern: required when ticket is set") {
		t.Fatalf("ticket.hint without ticket.pattern: %v", err)
	}
}

func TestParseErrors(t *testing.T) {
	cases := map[string]string{
		"missing schema":         "version:\n  mode: none\n",
		"unknown key":            minimal + "gates: []\n",
		"missing mode":           "schema: 1\nversion: {}\n",
		"bad mode":               "schema: 1\nversion:\n  mode: semver\n",
		"sync outside file mode": "schema: 1\nversion:\n  mode: git-tag\n  sync: [{path: a, format: plain}]\n",
		"regex without group":    "schema: 1\nversion:\n  mode: file\n  sync: [{path: a, format: regex, pattern: 'v.*'}]\n",
		"regex two groups":       "schema: 1\nversion:\n  mode: file\n  sync: [{path: a, format: regex, pattern: '(a)(b)'}]\n",
		"json without key":       "schema: 1\nversion:\n  mode: file\n  sync: [{path: a, format: json}]\n",
		"unknown format":         "schema: 1\nversion:\n  mode: file\n  sync: [{path: a, format: toml}]\n",
		"path escapes tree":      "schema: 1\nversion:\n  mode: file\n  file: ../VERSION\n",
		"absolute path":          "schema: 1\nversion:\n  mode: file\n  file: /etc/VERSION\n",
		"shell in gate":          minimal + "gate: ['make a && make b']\n",
		"go_vet exclude escapes": minimal + "go_vet:\n  exclude: [../x]\n  reason: r\n",
		"empty ticket":           minimal + "ticket: {}\n",
		"duplicate remote":       minimal + "push:\n  remotes: [a, a]\n",
		"dotted extension":       minimal + "checks:\n  large_files:\n    binary_extensions: [.png]\n",
		"negative timeout":       minimal + "lock:\n  timeout: -1s\n",
		"invalid gate limit":     minimal + "limits: {gate: not-a-duration}\n",
		"unknown limit key":      minimal + "limits: {other: 1m}\n",
		"limit key given twice":  minimal + "limits: {gate: 1m, gate: 2m}\n",
		"template is dotenv":     minimal + "dotenv_template: .env\n",
		"template escapes tree":  minimal + "dotenv_template: ../.env.example\n",
	}
	for name, data := range cases {
		if _, err := Parse([]byte(data)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

// TestReasonNotes: a turned-off check, an exemption and a permission without a
// reason load, and so does a reason nothing reads; each is named once.
func TestReasonNotes(t *testing.T) {
	for _, tc := range []struct{ name, yaml, want string }{
		{"exception", minimal + "checks: {secrets: {exceptions: [{path: a}, {path: b, reason: r}]}}\n", "checks.secrets.exceptions[0] (a)"},
		{"ignored source", minimal + "checks: {ignored_sources: {exceptions: [{path: 'generated/**'}]}}\n", "checks.ignored_sources.exceptions[0] (generated/**)"},
		{"large file", minimal + "checks: {large_files: {exceptions: [{path: a, reason: ' '}]}}\n", "checks.large_files.exceptions[0] (a)"},
		{"revert", minimal + "checks: {reverts: {exceptions: [{path: a}]}}\n", "checks.reverts.exceptions[0] (a)"},
		{"go_vet off", minimal + "go_vet: {enabled: false}\n", "go_vet.reason"},
		{"go_vet exclude", minimal + "go_vet: {exclude: [backend]}\n", "go_vet.reason"},
		{"go_fmt off", minimal + "go_fmt: {enabled: false}\n", "go_fmt.reason"},
		{"past_load", minimal + "past_load: ' '\n", "past_load"},
		{"version reason", "schema: 1\nversion: {mode: git-tag, reason: r}\n", "version.reason has no effect"},
		{"all given", minimal + "go_vet: {enabled: false, reason: r}\npast_load: r\n", ""},
	} {
		cfg, err := Parse([]byte(tc.yaml))
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		notes := cfg.ReasonNotes()
		if tc.want == "" && len(notes) > 0 || tc.want != "" && (len(notes) != 1 || !strings.Contains(notes[0], tc.want)) {
			t.Errorf("%s: notes %q, want %q", tc.name, notes, tc.want)
		}
	}
}

func TestProjectLimitErrorNamesKey(t *testing.T) {
	_, err := Parse([]byte(minimal + "limits: {gate: not-a-duration}\n"))
	if err == nil || !strings.Contains(err.Error(), "limits.gate") {
		t.Fatalf("got %v, want error naming limits.gate", err)
	}
}
func TestCompileGlob(t *testing.T) {
	cases := []struct {
		glob  string
		match []string
		miss  []string
	}{
		{"docs/big.js", []string{"docs/big.js"}, []string{"docs/big.jsx", "x/docs/big.js"}},
		{"testdata/**", []string{"testdata/a", "testdata/a/b.go"}, []string{"testdata", "x/testdata/a"}},
		{"**/fixtures/*.pem", []string{"fixtures/a.pem", "a/b/fixtures/c.pem"}, []string{"fixtures/a/b.pem"}},
		{"*.min.js", []string{"app.min.js"}, []string{"web/app.min.js"}},
		{"file?.txt", []string{"file1.txt"}, []string{"file10.txt"}},
	}
	for _, c := range cases {
		re, err := CompileGlob(c.glob)
		if err != nil {
			t.Fatalf("%s: %v", c.glob, err)
		}
		for _, p := range c.match {
			if !re.MatchString(p) {
				t.Errorf("%s should match %s", c.glob, p)
			}
		}
		for _, p := range c.miss {
			if re.MatchString(p) {
				t.Errorf("%s should not match %s", c.glob, p)
			}
		}
	}
	if _, err := CompileGlob("../x"); err == nil || !strings.Contains(err.Error(), "relative") {
		t.Errorf("escaping glob: %v", err)
	}
}

const flagsBase = `schema: 1
version:
  mode: none
envs:
  local: {}
  prod: {ssh: {host: 10.0.0.2, user: deploy}}
`

func TestParseFlags(t *testing.T) {
	cfg, err := Parse([]byte(flagsBase + `
flags:
  default_env: prod
  exceptions: tools/flags-exceptions.conf
  sql:
    table: public.app_events
    columns: {id: id, class: kind, subject: subject, status: status, last_seen: last_seen_at, note: note}
    open_statuses: [open]
    resolved_status: resolved
    psql:
      local: [psql, '${DB_DSN}', -X, -q, -t, -A, -v, ON_ERROR_STOP=1]
      prod: "exec psql -X -q -t -A -v ON_ERROR_STOP=1"
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Flags.SQL.Actor != "graft" || cfg.Flags.SQL.Psql["prod"].Shell == "" || len(cfg.Flags.SQL.Psql["local"].Argv) != 8 {
		t.Errorf("flags: %+v", cfg.Flags.SQL)
	}
	if cfg.DotEnv != ".env" || cfg.Envs["prod"].SSH.User != "deploy" {
		t.Errorf("envs: %+v", cfg.Envs)
	}
}

func TestParseFlagsErrors(t *testing.T) {
	sql := func(extra string) string {
		return flagsBase + `
flags:
  default_env: prod
  exceptions: x.conf
  sql:
    table: events
    columns: {id: id, class: kind, subject: subject, status: status, last_seen: seen, note: note}
    open_statuses: [open]
    resolved_status: resolved
    psql: {prod: "psql"}
` + extra
	}
	if _, err := Parse([]byte(sql(""))); err != nil {
		t.Fatalf("base must parse: %v", err)
	}
	cases := map[string]string{
		"unknown default env": strings.Replace(sql(""), "default_env: prod", "default_env: staging", 1),
		"unknown psql env":    strings.Replace(sql(""), "psql: {prod:", "psql: {uat:", 1),
		"injection in column": strings.Replace(sql(""), "class: kind", "class: 'kind; drop'", 1),
		"bad table":           strings.Replace(sql(""), "table: events", "table: 'ev ents'", 1),
		"missing note":        strings.Replace(sql(""), ", note: note", "", 1),
		"no adapter":          flagsBase + "flags: {default_env: prod, exceptions: x.conf}\n",
		"bad env name":        "schema: 1\nversion: {mode: none}\nenvs: {Prod: {}}\n",
		"ssh without host":    "schema: 1\nversion: {mode: none}\nenvs: {prod: {ssh: {user: x}}}\n",
		"http both transports": flagsBase + `
flags:
  default_env: local
  exceptions: x.conf
  http:
    list: {path: /l, items: data, page_size: 10}
    get: {path: '/l/{id}'}
    ack: {method: PUT, path: '/l/{id}'}
    fields: {id: id, class: c, subject: s, status: st, last_seen: ls}
    open_statuses: [new]
    transport: {local: {base_url: 'http://x', command: 'y'}}
`,
	}
	for name, data := range cases {
		if _, err := Parse([]byte(data)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestParseDeployErrors(t *testing.T) {
	base := `schema: 1
version: {mode: file}
envs: {local: {}, prod: {ssh: {host: 10.0.0.2}}}
release_notes: {jira: {project_keys: [PROJ]}}
deploy:
  remote: origin
  targets:
    test: {env: local, run: [sh, deploy.sh], version: 'cat /opt/app/VERSION', deployed_sha: {path: /opt/app/DEPLOYED_SHA}, release_notes: {}}
    prod: {env: prod, run: [sh, deploy.sh], requires: test, confirm: sudo}
`
	cfg, err := Parse([]byte(base))
	if err != nil {
		t.Fatalf("base must parse: %v", err)
	}
	if cfg.ReleaseNotes.Jira.Comment != DefaultNoteComment {
		t.Errorf("default comment: %q", cfg.ReleaseNotes.Jira.Comment)
	}
	cfg, err = Parse([]byte(strings.Replace(base, "{project_keys: [PROJ]}", "{project_keys: [PROJ], quiet: {subtasks: true, labels: [internal]}}", 1)))
	if err != nil {
		t.Fatalf("quiet config: %v", err)
	}
	if q := cfg.ReleaseNotes.Jira.Quiet; q == nil || !q.Subtasks || !slices.Equal(q.Labels, []string{"internal"}) {
		t.Fatalf("quiet config = %+v", q)
	}
	if _, err := Parse([]byte(strings.Replace(base, "{project_keys: [PROJ]}", "{project_keys: [PROJ], quiet: {labels: [' ']}}", 1))); err == nil || !strings.Contains(err.Error(), "release_notes.jira.quiet.labels[0]") {
		t.Errorf("blank quiet label: %v", err)
	}
	notes := func(n string) string { return strings.Replace(base, "release_notes: {}}", "release_notes: "+n+"}", 1) }
	cfg, err = Parse([]byte(notes("{transitions: [{from: [In Progress, To Do], to: Testing, types: [Story, Task, Bug], assign: qa-account}, {from: [Ready for release], to: Done}]}")))
	if err != nil {
		t.Errorf("transitions: %v", err)
	} else if tr := cfg.Deploy.Targets["test"].ReleaseNotes.Transitions; len(tr) != 2 || tr[0].To != "Testing" || tr[0].Assign != "qa-account" || !slices.Equal(tr[0].Types, []string{"Story", "Task", "Bug"}) || !slices.Equal(tr[1].From, []string{"Ready for release"}) {
		t.Errorf("transitions = %+v", tr)
	}
	if _, err := Parse([]byte(notes("{transition: Testing, from: [In Progress]}"))); err == nil || !strings.Contains(err.Error(), "release_notes.transition and from are replaced by transitions: [{from: [In Progress], to: Testing}]") {
		t.Errorf("the old transition: %v", err)
	}
	cfg, err = Parse([]byte(notes("{transitions: [{from: [Ready for release], to: Done}], sweep: {apply: true}}")))
	if err != nil {
		t.Errorf("sweep: %v", err)
	} else if s := cfg.Deploy.Targets["test"].ReleaseNotes.Sweep; s == nil || s.Days != 30 || s.StaleDays != 3 || s.Done != "Done" || !s.Apply || len(s.Dropped) != 0 {
		t.Errorf("sweep = %+v", s)
	}
	cfg, err = Parse([]byte(notes("{transitions: [{from: [Ready for release], to: Done}], sweep: {dropped: [Won't do]}}")))
	if err != nil {
		t.Errorf("sweep dropped: %v", err)
	} else if s := cfg.Deploy.Targets["test"].ReleaseNotes.Sweep; s == nil || !slices.Equal(s.Dropped, []string{"Won't do"}) {
		t.Errorf("sweep dropped = %+v", s)
	}
	cfg, err = Parse([]byte(notes(`{transitions: [{from: [In Progress], to: Testing}], fix_version: {prefix: "Product v"}}`)))
	if err != nil {
		t.Errorf("fix_version: %v", err)
	} else if fv := cfg.Deploy.Targets["test"].ReleaseNotes.FixVersion; fv == nil || fv.Prefix != "Product v" {
		t.Errorf("fix_version = %+v", fv)
	}
	cfg, err = Parse([]byte(strings.Replace(base, "release_notes: {}}", "release_notes: {}, approved_release: {prefix: Product v}}", 1)))
	if err != nil {
		t.Errorf("approved_release: %v", err)
	} else if ar := cfg.Deploy.Targets["test"].ApprovedRelease; ar == nil || ar.Prefix != "Product v" {
		t.Errorf("approved_release = %+v", ar)
	}
	cfg, err = Parse([]byte(strings.Replace(base, "release_notes: {}}", "release_notes: {}, approved_release: {statuses: [Ready for release], label_statuses: {internal: [Done]}}}", 1)))
	if err != nil {
		t.Errorf("approved_release.label_statuses: %v", err)
	} else if got := cfg.Deploy.Targets["test"].ApprovedRelease.StatusesFor([]string{"internal"}); !slices.Equal(got, []string{"Ready for release", "Done"}) {
		t.Errorf("StatusesFor(internal) = %v", got)
	} else if got := cfg.Deploy.Targets["test"].ApprovedRelease.StatusesFor(nil); !slices.Equal(got, []string{"Ready for release"}) {
		t.Errorf("StatusesFor(no labels) = %v", got)
	}
	sha := strings.Repeat("0123456789abcdef", 3)[:40]
	attr := func(entries string) string {
		return strings.Replace(base, "release_notes: {}}", "release_notes: {}, approved_release: {prefix: Product v, attribute: ["+entries+"]}}", 1)
	}
	cfg, err = Parse([]byte(attr("{commit: " + sha + ", item: PROJ-12, reason: key left out}")))
	if err != nil {
		t.Errorf("attribute: %v", err)
	} else if at := cfg.Deploy.Targets["test"].ApprovedRelease.Attributed[sha]; at.Item != "PROJ-12" || at.Reason != "key left out" {
		t.Errorf("attributed = %+v", cfg.Deploy.Targets["test"].ApprovedRelease.Attributed)
	}
	if cfg, err := Parse([]byte(attr("{commit: " + sha + ", item: PROJ-1, reason: ' '}"))); err != nil {
		t.Errorf("attribute without a reason: %v", err)
	} else if notes := cfg.ReasonNotes(); !slices.ContainsFunc(notes, func(n string) bool {
		return strings.Contains(n, "deploy.targets.test.approved_release.attribute[0]: no reason given; say why the commit belongs to PROJ-1")
	}) {
		t.Errorf("notes = %q", notes)
	}
	for entries, want := range map[string]string{
		"{commit: 0123456789ab, item: PROJ-1, reason: x}":                                                `attribute[0].commit: "0123456789ab" is not a full commit hash`,
		"{commit: " + strings.ToUpper(sha) + ", item: PROJ-1, reason: x}":                                "is not a full commit hash (40 lowercase hex digits",
		"{commit: " + sha + ", item: OTHER-1, reason: x}":                                                `attribute[0].item: "OTHER-1" is not an item of release_notes.jira.project_keys`,
		"{commit: " + sha + ", item: PROJ-0, reason: x}":                                                 `"PROJ-0" is not an item`,
		"{commit: " + sha + ", item: PROJ-1, reason: x}, {commit: " + sha + ", item: PROJ-2, reason: y}": "attribute[1].commit: " + sha + " is attributed twice, in deploy.targets.test.approved_release.attribute[0] too",
	} {
		if _, err := Parse([]byte(attr(entries))); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("attribute %s: %v, want %q", entries, err, want)
		}
	}
	dormant := func(items string) string {
		return strings.Replace(base, "release_notes: {}}", "release_notes: {}, approved_release: {prefix: Product v, dormant: ["+items+"]}}", 1)
	}
	if cfg, err := Parse([]byte(dormant("{key: PROJ-12, reason: test fixture}"))); err != nil || func() bool {
		item, ok := cfg.Deploy.Targets["test"].ApprovedRelease.DormantFor("PROJ-12", "")
		return !ok || item.Reason != "test fixture"
	}() {
		t.Errorf("dormant parse: cfg=%v err=%v", cfg, err)
	}
	if cfg, err := Parse([]byte(dormant(`{key: PROJ-13, reason: disabled checkout, disabled_by: checkout.v2, outside_version: "Product v16"}`))); err != nil {
		t.Errorf("outside dormant parse: %v", err)
	} else if item, ok := cfg.Deploy.Targets["test"].ApprovedRelease.DormantExact("PROJ-13"); !ok || item.Line() != "ships dormant outside Product v16: PROJ-13 — disabled checkout; disabled by checkout.v2" {
		t.Errorf("outside dormant item/line: %+v %v", item, ok)
	}
	outside := &ApprovedRelease{Dormant: []DormantReleaseItem{{Key: "PROJ-10", Reason: "parent", OutsideVersion: "Product v16", DisabledBy: "flag"}}}
	if _, ok := outside.DormantFor("PROJ-11", "PROJ-10"); ok {
		t.Error("outside entry on parent covered subtask")
	}
	if _, ok := outside.DormantFor("PROJ-10", ""); !ok {
		t.Error("outside entry did not cover its own key")
	}
	for _, tc := range []struct{ yaml, want string }{{"{key: OTHER-1, reason: x}", ".key:"}, {"{key: PROJ-1, reason: ' '}", ".reason: blank"}, {"{key: PROJ-1, reason: x}, {key: PROJ-1, reason: y}", ".key: duplicate"}} {
		if _, err := Parse([]byte(dormant(tc.yaml))); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("dormant %s: err=%v want %q", tc.yaml, err, tc.want)
		}
	}
	for _, tc := range []struct{ yaml, want string }{
		{`{key: PROJ-1, reason: x, outside_version: "Product v16"}`, ".disabled_by: required"},
		{`{key: PROJ-1, reason: x, disabled_by: flag, outside_version: "Other 16"}`, ".outside_version:"},
		{`{key: PROJ-1, reason: x, disabled_by: flag, outside_version: ''}`, ".outside_version: blank"},
		{`{key: PROJ-1, reason: x, outside_version: ''}`, ".outside_version: blank"},
		{`{key: PROJ-1, reason: x, outside_version: ' '}`, ".outside_version: blank"},
		{`{key: PROJ-1, reason: x, unknown_field: y}`, "unknown_field"},
	} {
		if _, err := Parse([]byte(dormant(tc.yaml))); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("outside dormant %s: err=%v want %q", tc.yaml, err, tc.want)
		}
	}
	cases := map[string]string{
		"transition w/o from":           notes("{transitions: [{to: Testing}]}"),
		"transition w/o to":             notes("{transitions: [{from: [In Progress]}]}"),
		"from has transition":           notes("{transitions: [{from: [Testing], to: Testing}]}"),
		"from twice":                    notes("{transitions: [{from: [In Progress], to: Testing}, {from: [In Progress], to: Done}]}"),
		"blank assign":                  notes("{transitions: [{from: [In Progress], to: Testing, assign: ' '}]}"),
		"keep without assign":           notes("{transitions: [{from: [In Progress], to: Testing, keep_assignee_labels: [internal]}]}"),
		"sweep without done":            notes("{transitions: [{from: [In Progress], to: Testing}], sweep: {}}"),
		"sweep negative days":           notes("{transitions: [{from: [Ready for release], to: Done}], sweep: {days: -1}}"),
		"sweep blank done":              notes("{transitions: [{from: [Ready for release], to: Done}], sweep: {done: ' '}}"),
		"sweep blank dropped":           notes("{transitions: [{from: [Ready for release], to: Done}], sweep: {dropped: [' ']}}"),
		"sweep padded dropped":          notes("{transitions: [{from: [Ready for release], to: Done}], sweep: {dropped: [' Done ']}}"),
		"sweep dropped done":            notes("{transitions: [{from: [Ready for release], to: Done}], sweep: {dropped: [Done]}}"),
		"blank keep label":              notes("{transitions: [{from: [In Progress], to: Testing, assign: qa, keep_assignee_labels: [' ']}]}"),
		"comment w/o assign":            notes("{transitions: [{from: [In Progress], to: Testing, require_comment: How to check}]}"),
		"blank comment":                 notes("{transitions: [{from: [In Progress], to: Testing, assign: qa, require_comment: ' '}]}"),
		"unknown glint":                 notes("{transitions: [{from: [In Progress], to: Testing}], glint: info}"),
		"glint w/o transitions":         notes("{glint: low}"),
		"comment in the note":           notes("{comment: 'Deployed to {target}, how to check: see above', transitions: [{from: [In Progress], to: Testing, assign: qa, require_comment: How to CHECK}]}"),
		"comment in the filled note":    strings.Replace(notes("{comment: '{project} on {target}', transitions: [{from: [In Progress], to: Testing, assign: qa, require_comment: Widget}]}"), "{project_keys: [PROJ]}", "{project_keys: [PROJ], project: Widget}", 1),
		"old from":                      notes("{from: [In Progress]}"),
		"fix_version w/o pfx":           notes("{fix_version: {}}"),
		"subtasks w/o move":             notes("{subtasks: true}"),
		"fix_version blank":             notes("{fix_version: {prefix: '  '}}"),
		"fix_version name":              notes("{fix_version: {name: Product v1}}"),
		"approved w/o sha":              strings.Replace(base, "confirm: sudo}", "confirm: sudo, approved_release: {prefix: Product v}}", 1),
		"approved w/o prefix":           strings.Replace(base, "release_notes: {}}", "release_notes: {}, approved_release: {}}", 1),
		"approved blank label":          strings.Replace(base, "release_notes: {}}", "release_notes: {}, approved_release: {statuses: [Ready for release], label_statuses: {' ': [Done]}}}", 1),
		"approved labels w/o statuses":  strings.Replace(base, "release_notes: {}}", "release_notes: {}, approved_release: {prefix: Product v, label_statuses: {internal: [Done]}}}", 1),
		"approved empty label statuses": strings.Replace(base, "release_notes: {}}", "release_notes: {}, approved_release: {statuses: [Ready for release], label_statuses: {internal: []}}}", 1),
		"transition blank type":         notes("{transitions: [{from: [In Progress], to: Testing, types: [' '] }]}"),
		"approved bad glob":             strings.Replace(base, "release_notes: {}}", "release_notes: {}, approved_release: {prefix: Product v, ignore_paths: [/etc/x]}}", 1),
		"approved w/o jira":             strings.Replace(strings.Replace(base, "release_notes: {jira: {project_keys: [PROJ]}}\n", "", 1), "release_notes: {}}", "approved_release: {prefix: Product v}}", 1),
		"no remote":                     strings.Replace(base, "remote: origin", "remote: ''", 1),
		"unknown env":                   strings.Replace(base, "env: prod,", "env: staging,", 1),
		"unknown requires":              strings.Replace(base, "requires: test", "requires: uat", 1),
		"requires self":                 strings.Replace(base, "requires: test", "requires: prod", 1),
		"requires w/o version":          strings.Replace(base, "version: 'cat /opt/app/VERSION', ", "", 1),
		"bad confirm":                   strings.Replace(base, "confirm: sudo", "confirm: yes", 1),
		"notes w/o sha":                 strings.Replace(base, "deployed_sha: {path: /opt/app/DEPLOYED_SHA}, ", "", 1),
		"merge w/o sha":                 strings.Replace(base, "deployed_sha: {path: /opt/app/DEPLOYED_SHA}, release_notes: {}", "merge_into_trunk: true", 1),
		"notes w/o jira":                strings.Replace(base, "release_notes: {jira: {project_keys: [PROJ]}}\n", "", 1),
		"bad project key":               strings.Replace(base, "[PROJ]", "[proj]", 1),
		"no project keys":               strings.Replace(base, "{project_keys: [PROJ]}", "{comment: x}", 1),
		"skip key elsewhere":            strings.Replace(base, "{project_keys: [PROJ]}", "{project_keys: [PROJ], skip_keys: [OTHER-1]}", 1),
		"skip key no number":            strings.Replace(base, "{project_keys: [PROJ]}", "{project_keys: [PROJ], skip_keys: [PROJ]}", 1),
		"worktree copy outside":         base + "worktree: {copy: [../x]}\n",
		"worktree copy git":             base + "worktree: {copy: [.git/config]}\n",
		"worktree setup task":           base + "worktree: {setup: [nothing]}\n",
		"disposable parent":             base + "worktree: {disposable: ['../x']}\n",
		"disposable only root":          base + "worktree: {disposable: ['/']}\n",
		"disposable two roots":          base + "worktree: {disposable: ['//x']}\n",
		"disposable git":                base + "worktree: {disposable: [.git/x]}\n",
		"disposable empty":              base + "worktree: {disposable: ['']}\n",
		"disposable bad glob":           base + "worktree: {disposable: ['bad[']}\n",
		"reserved target name":          strings.Replace(base, "    prod:", "    status:", 1),
		"no run":                        strings.Replace(base, "run: [sh, deploy.sh], requires", "requires", 1),
		"requires without ver":          strings.Replace(base, "mode: file", "mode: none", 1),
		"unknown dotenv set":            strings.Replace(base, "confirm: sudo}", "confirm: sudo, dotenv_sets: [nope]}", 1),
		"placeholder twice":             strings.Replace(base, "requires: test, confirm", "status: [x, '{args}{args}'], requires: test, confirm", 1),
		"unknown dep":                   strings.Replace(base, "confirm: sudo}", "confirm: sudo, deps: [nope]}", 1),
		"negative load wait":            strings.Replace(base, "  remote: origin\n", "  remote: origin\n  load_wait: {budget: -1m}\n", 1),
	}
	for name, data := range cases {
		if _, err := Parse([]byte(data)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	for _, tc := range []struct{ yaml, want string }{
		{"{dropped: [' ']}", "name a Jira status without surrounding whitespace"},
		{"{dropped: [' Done ']}", "has surrounding whitespace; remove it"},
	} {
		data := notes("{transitions: [{from: [Ready for release], to: Done}], sweep: " + tc.yaml + "}")
		if _, err := Parse([]byte(data)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("sweep %s error = %v, want %q", tc.yaml, err, tc.want)
		}
	}
	if _, err := Parse([]byte(base + "worktree: {copy: [oracle/]}\n")); err != nil {
		t.Errorf("worktree.copy folder: %v", err)
	}
}

func TestApprovedReleaseNonReleaseParentsMatchTicketPattern(t *testing.T) {
	base := `schema: 1
version: {mode: file}
ticket: {pattern: 'PROJ-[0-9]+'}
envs: {local: {}}
release_notes: {jira: {project_keys: [PROJ]}}
deploy:
  remote: origin
  targets:
    test: {env: local, run: [sh, deploy.sh], deployed_sha: {path: /tmp/deployed}, approved_release: {prefix: Product, non_release_parents: [PROJ-1]}}
`
	if _, err := Parse([]byte(base)); err != nil {
		t.Fatalf("valid non_release_parents: %v", err)
	}
	for _, key := range []string{"OTHER-1", "PROJ-1-extra"} {
		bad := strings.Replace(base, "[PROJ-1]", "["+key+"]", 1)
		if _, err := Parse([]byte(bad)); err == nil || !strings.Contains(err.Error(), "approved_release.non_release_parents[0]") {
			t.Errorf("invalid non_release_parent %s error = %v", key, err)
		}
	}
	blankWithoutTicket := strings.Replace(base, "ticket: {pattern: 'PROJ-[0-9]+'}\n", "", 1)
	blankWithoutTicket = strings.Replace(blankWithoutTicket, "[PROJ-1]", `[""]`, 1)
	if _, err := Parse([]byte(blankWithoutTicket)); err == nil || !strings.Contains(err.Error(), "approved_release.non_release_parents[0]") {
		t.Fatalf("blank non_release_parent without ticket pattern error = %v", err)
	}
}

func TestConfigWorktreeDisposablePath(t *testing.T) {
	w := Worktree{Disposable: []string{"*.stamp", "logs", "frontend/dist/", "/config.yaml", "/root-only/", "any/"}}
	for _, name := range []string{"build.stamp", "frontend/build.stamp", "logs/a.txt", "frontend/dist/app.js", "config.yaml", "root-only/a", "any/a", "sub/any/a"} {
		got, err := w.DisposablePath(name, false)
		if err != nil || !got {
			t.Errorf("DisposablePath(%q) = false", name)
		}
	}
	for _, name := range []string{"frontend/dist", "root-only", "any", "sub/any"} {
		got, err := w.DisposablePath(name, true)
		if err != nil || !got {
			t.Errorf("DisposablePath(%q, directory) = false", name)
		}
		if got, err := w.DisposablePath(name, false); err != nil || got {
			t.Errorf("DisposablePath(%q, file) = true: the pattern names a folder", name)
		}
	}
	for _, name := range []string{"frontend/src/app.js", "dist/app.js", "frontendX/dist/app.js", "deeper/config.yaml", "sub/root-only/a"} {
		got, err := w.DisposablePath(name, false)
		if err != nil || got {
			t.Errorf("DisposablePath(%q) = true", name)
		}
	}
}

func TestParseDeployDeps(t *testing.T) {
	base := `schema: 1
version: {mode: none}
envs: {local: {}}
tasks:
  smoke: {run: [go vet ./...]}
deploy:
  remote: origin
  targets:
    staging: {env: local, run: [sh, deploy.sh], deps: [smoke]}
`
	cfg, err := Parse([]byte(base))
	if err != nil {
		t.Fatalf("base must parse: %v", err)
	}
	if got := cfg.Deploy.Targets["staging"].Deps; !slices.Equal(got, []string{"smoke"}) {
		t.Errorf("deps = %v", got)
	}
	if lw := cfg.Deploy.LoadWait; lw.Budget != DefaultLoadWait || lw.Then.Kind != 0 {
		t.Errorf("load_wait defaults: %+v", lw)
	}
	cfg, err = Parse([]byte(strings.Replace(base, "  remote: origin\n", "  remote: origin\n  load_wait: {budget: 3m}\n", 1)))
	if err != nil || cfg.Deploy.LoadWait.Budget != 3*time.Minute || cfg.Deploy.LoadWait.Then.Kind != 0 {
		t.Errorf("load_wait 3m: %+v, %v", cfg.Deploy.LoadWait, err)
	}
	_, err = Parse([]byte(strings.Replace(base, "deps: [smoke]", "deps: [smoke, nope]", 1)))
	if err == nil || !strings.Contains(err.Error(), `deploy.targets.staging.deps: unknown task "nope"`) {
		t.Errorf("unknown dep: %v", err)
	}
}

func TestConfigRemoteArgvRefusesKeys(t *testing.T) {
	base := `schema: 1
version: {mode: file}
envs:
  local: {}
  prod: {ssh: {host: 10.0.0.2}}
flags:
  default_env: prod
  exceptions: tools/flags-exceptions.conf
  sql:
    table: notices
    columns: {id: id, class: kind, subject: subject, status: status, last_seen: last_seen_at, note: note}
    open_statuses: [open]
    resolved_status: resolved
    psql:
      prod: PSQL
      local: [psql, '${DB_URL}']
deploy:
  remote: origin
  targets:
    prod: {env: prod, run: [sh, deploy.sh], status: STATUS, version: 'cat /opt/app/VERSION'}
`
	ok := strings.NewReplacer("PSQL", `"psql \"$DB_URL\""`, "STATUS", `"systemctl status app-$APP"`).Replace(base)
	if _, err := Parse([]byte(ok)); err != nil {
		t.Fatalf("strings over ssh and ${KEY} in local argv must parse: %v", err)
	}
	for name, data := range map[string]string{
		"psql argv over ssh":   strings.NewReplacer("PSQL", `[psql, '${DB_URL}']`, "STATUS", "x").Replace(base),
		"status argv over ssh": strings.NewReplacer("PSQL", "psql", "STATUS", `[systemctl, status, 'app-${APP}']`).Replace(base),
	} {
		_, err := Parse([]byte(data))
		if err == nil || !strings.Contains(err.Error(), "in an argv command is not supported in the ssh environment prod: write the command as a string") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestParseWindowAndHotfix(t *testing.T) {
	base := `schema: 1
version: {mode: file}
envs: {local: {}}
release_notes: {jira: {project_keys: [PROJ]}}
deploy:
  remote: origin
  hotfix: {branches: ['hotfix/*'], label: hotfix, base: prod}
  targets:
    test: {env: local, run: [sh, d.sh], version: 'cat V', deployed_sha: {path: /x/test}}
    prod: {env: local, run: [sh, d.sh], requires: test, deployed_sha: {path: /x/prod}, window: {days: [mon, thu], at: "15:00", until: "19:00", tz: Europe/Berlin}}
`
	cfg, err := Parse([]byte(base))
	if err != nil {
		t.Fatalf("base must parse: %v", err)
	}
	w := cfg.Deploy.Targets["prod"].Window
	if w.Start != 15*time.Hour || w.End != 19*time.Hour || len(w.Weekdays) != 2 || w.Location.String() != "Europe/Berlin" {
		t.Errorf("window = %+v", w)
	}
	named := strings.Replace(base, `tz: Europe/Berlin}}`, `tz: Europe/Berlin}, release_version: {enabled: false, name: "P {dd}.{mm}.{yy}", hotfix: "P {dd}.{mm}.{yy} hotfix"}, release_notes: {comment: "{release}"}}`, 1)
	if _, err := Parse([]byte(named)); err != nil {
		t.Errorf("{release} with release_version: %v", err)
	}
	if !cfg.Deploy.IsHotfix("hotfix/PROJ-1") || cfg.Deploy.IsHotfix("main") {
		t.Error("hotfix branches")
	}
	for name, yaml := range map[string]string{
		"bad day":           strings.Replace(base, "[mon, thu]", "[monday]", 1),
		"day twice":         strings.Replace(base, "[mon, thu]", "[mon, mon]", 1),
		"no days":           strings.Replace(base, "days: [mon, thu], ", "", 1),
		"bad at":            strings.Replace(base, `at: "15:00"`, `at: "3pm"`, 1),
		"until before at":   strings.Replace(base, `until: "19:00"`, `until: "14:00"`, 1),
		"no tz":             strings.Replace(base, ", tz: Europe/Berlin", "", 1),
		"unknown tz":        strings.Replace(base, "Europe/Berlin", "Mars/Olympus", 1),
		"window w/o sha":    strings.Replace(base, "deployed_sha: {path: /x/prod}, ", "", 1),
		"hotfix no label":   strings.Replace(base, "label: hotfix, ", "", 1),
		"hotfix no base":    strings.Replace(base, ", base: prod", "", 1),
		"hotfix bad base":   strings.Replace(base, "base: prod", "base: uat", 1),
		"hotfix no branch":  strings.Replace(base, "branches: ['hotfix/*'], ", "", 1),
		"hotfix one branch": strings.Replace(base, "remote: origin", "remote: origin\n  branch: main", 1),
		"release unnamed":   strings.Replace(base, `tz: Europe/Berlin}}`, `tz: Europe/Berlin}, release_notes: {comment: "{release}"}}`, 1),
		"hotfix unnamed":    strings.Replace(base, `tz: Europe/Berlin}}`, `tz: Europe/Berlin}, release_version: {enabled: false, name: "P {dd}.{mm}.{yy}"}, release_notes: {comment: "{release}"}}`, 1),
	} {
		if _, err := Parse([]byte(yaml)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestParseReleasePage(t *testing.T) {
	base := `schema: 1
version: {mode: file}
envs: {local: {}}
release_notes: {jira: {project_keys: [PROJ]}}
deploy:
  remote: origin
  targets:
    prod: {env: local, run: [sh, d.sh], deployed_sha: {path: /x/prod}, approved_release: {prefix: "Product v"}, release_page: {parent: "500", technical_labels: [release-technical], labels: {fixes: Fixed}}}
`
	cfg, err := Parse([]byte(base))
	if err != nil {
		t.Fatalf("base must parse: %v", err)
	}
	p := cfg.Deploy.Targets["prod"].ReleasePage
	if p.Title != "{release}: release notes" || p.Subtasks != "list" || !slices.Equal(p.FixTypes, []string{"Bug"}) || !slices.Equal(p.TechnicalLabels, []string{"release-technical"}) || p.Label("fixes") != "Fixed" || p.Label("changes") != "Changes" || p.Label("technical") != "Technical changes" {
		t.Errorf("release page = %+v", p)
	}
	for name, yaml := range map[string]string{
		"no parent":     strings.Replace(base, `parent: "500", `, "", 1),
		"bad parent":    strings.Replace(base, `parent: "500"`, `parent: "Changelog"`, 1),
		"no release":    strings.Replace(base, `approved_release: {prefix: "Product v"}`, `approved_release: {statuses: [Done]}`, 1),
		"fixed title":   strings.Replace(base, `parent: "500"`, `parent: "500", title: "Release notes"`, 1),
		"unknown label": strings.Replace(base, "fixes: Fixed", "bugs: Fixed", 1),
		"bad subtasks":  strings.Replace(base, `parent: "500", `, `parent: "500", subtasks: bogus, `, 1),
	} {
		if _, err := Parse([]byte(yaml)); err == nil {
			t.Errorf("%s: want an error", name)
		} else if name == "bad subtasks" && (!strings.Contains(err.Error(), "list, parent") || !strings.Contains(err.Error(), "subtasks")) {
			t.Errorf("bad subtasks error = %v", err)
		}
	}
}

func TestVersionName(t *testing.T) {
	n, err := ParseVersionName("Product {dd}.{mm}.{yy}")
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC)
	if got := n.Format(day); got != "Product 19.10.26" {
		t.Errorf("Format = %q", got)
	}
	if got, ok := n.Date("Product 22.10.26"); !ok || !got.Equal(time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("Date = %v, %v", got, ok)
	}
	for name, looks := range map[string]bool{
		"Product.19.10.26":        true,
		"product 19-10-26":        true,
		"Product 19.10.26":        false,
		"Product 19.10.26 hotfix": false,
		"Product v2.14.20":        false,
		"Other 19.10.26":          false,
	} {
		if _, ok := n.Date(name); ok && looks {
			t.Errorf("%q follows the template", name)
		}
		if got := n.LooksLike(name); got != looks {
			t.Errorf("LooksLike(%q) = %v", name, got)
		}
	}
	if _, ok := n.Date("Product 31.02.26"); ok {
		t.Error("31 February read as a day")
	}
	ymd, err := ParseVersionName("R {yy}-{mm}-{dd}")
	if err != nil {
		t.Fatal(err)
	}
	if got := ymd.Format(day); got != "R 26-10-19" || !ymd.LooksLike("R 26.10.19") {
		t.Errorf("year first: %q", got)
	}
	for _, bad := range []string{"", "Product {dd}.{mm}", "Product {dd}.{dd}.{yy}", "Product"} {
		if _, err := ParseVersionName(bad); err == nil {
			t.Errorf("ParseVersionName(%q) should fail", bad)
		}
	}
}

func TestParseGoVet(t *testing.T) {
	cfg, err := Parse([]byte(minimal))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.GoVet.IsEnabled() {
		t.Error("go vet must be on by default")
	}
	cfg, err = Parse([]byte(minimal + "go_vet:\n  enabled: false\n  reason: generated code only\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GoVet.IsEnabled() {
		t.Error("go_vet.enabled: false must turn the step off")
	}
}

func TestApprovedReleaseVersionConfig(t *testing.T) {
	base := `schema: 1
version: {mode: none}
envs: {local: {}}
deploy:
  remote: origin
  targets:
    prod:
      env: local
      run: [sh, deploy.sh]
      deployed_sha: {path: /tmp/deployed}
      approved_release: REPLACE
release_notes: {jira: {project_keys: [PROJ]}}
`
	for _, tc := range []struct{ config, want string }{
		{`{statuses: [Done], version: {match: '['}}`, "approved_release.version.match"},
		{`{prefix: Product, version: {}}`, "approved_release.version: needs statuses"},
		{`{statuses: [Done], version: {match: '^Product'}}`, ""},
		{`{statuses: [Done], version: {human_check: {from: [], labels: [noqa]}}}`, "human_check: needs non-empty from and labels"},
		{`{statuses: [Done], version: {human_check: {from: [Testing], labels: []}}}`, "human_check: needs non-empty from and labels"},
		{`{statuses: [Done], version: {human_check: {from: [Testing], labels: [noqa]}}}`, ""},
		{`{statuses: [Done], version: {match: '^Product'}, dormant: [{key: PROJ-1, reason: x, disabled_by: flag, outside_version: Other}]}`, "outside_version"},
	} {
		_, err := Parse([]byte(strings.Replace(base, "REPLACE", tc.config, 1)))
		if tc.want == "" && err != nil {
			t.Errorf("%s: %v", tc.config, err)
		}
		if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %s", tc.config, err, tc.want)
		}
	}
}

// A broken extra pattern may be a literal secret: the error does not show it.
func TestBrokenSecretPatternIsNotShown(t *testing.T) {
	secret := "literal" + "SecretABC123"
	_, err := Parse([]byte(minimal + "checks:\n  secrets:\n    extra_patterns: ['(" + secret + "']\n"))
	if err == nil || strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "extra_patterns[0]") || !strings.Contains(err.Error(), "missing closing )") {
		t.Errorf("error: %v", err)
	}
}

// An outside entry linked to the release takes the place of the old form of
// the same key, wherever it comes; the first entry stays otherwise.
func TestUniqueDormantPrefersLinkedOutsideEntry(t *testing.T) {
	plain := DormantReleaseItem{Key: "PROJ-60", Reason: "r"}
	linked := DormantReleaseItem{Key: "PROJ-60", Reason: "r", OutsideVersion: "Product X"}
	other := DormantReleaseItem{Key: "PROJ-61", Reason: "r"}
	got := UniqueDormant([]DormantReleaseItem{plain, other}, []DormantReleaseItem{linked})
	if len(got) != 2 || got[0] != linked || got[1] != other {
		t.Fatalf("UniqueDormant = %+v; want the linked entry in place of the old form", got)
	}
	if got := UniqueDormant([]DormantReleaseItem{linked}, []DormantReleaseItem{plain}); len(got) != 1 || got[0] != linked {
		t.Fatalf("UniqueDormant = %+v; want the linked entry kept", got)
	}
}

// TestParseDeployLoadWaitThenWarns: deploy.load_wait.then of any value, an
// empty one too, parses with a warning that it is read no more; YAML merge
// keys still bring load_wait's fields in.
func TestParseDeployLoadWaitThenWarns(t *testing.T) {
	base := "schema: 1\nversion: {mode: none}\nenvs: {local: {}}\ndeploy:\n  remote: origin\n  targets: {staging: {env: local, run: [sh, deploy.sh]}}\n"
	var out strings.Builder
	old := warnings
	warnings = &out
	defer func() { warnings = old }()
	for value, named := range map[string]string{"fail": `"fail"`, "start": `"start"`, "maybe": `"maybe"`, "''": `""`,
		"null": "null", "~": "null", "[fail, start]": "a list", "{on: fail}": "a mapping"} {
		out.Reset()
		cfg, err := Parse([]byte(strings.Replace(base, "  remote: origin\n", "  remote: origin\n  load_wait: {budget: 3m, then: "+value+"}\n", 1)))
		if err != nil || cfg.Deploy.LoadWait.Budget != 3*time.Minute {
			t.Errorf("then %s: %+v, %v; want it parsed", value, cfg, err)
			continue
		}
		if got := out.String(); strings.Count(got, "deploy.load_wait.then") != 1 || !strings.Contains(got, "then: "+named+" is ignored") || !strings.Contains(got, "neither failing nor starting over the limit") {
			t.Errorf("then %s: warning %q", value, got)
		}
	}
	out.Reset()
	if _, err := Parse([]byte(base)); err != nil || out.Len() != 0 {
		t.Errorf("without then: %v, warning %q; want none", err, out.String())
	}
	merged := strings.Replace(base, "  remote: origin\n", "  remote: origin\n  load_wait:\n    <<: {budget: 4m, then: fail}\n    budget: 5m\n", 1)
	out.Reset()
	cfg, err := Parse([]byte(merged))
	if err != nil || cfg.Deploy.LoadWait.Budget != 5*time.Minute || cfg.Deploy.LoadWait.Then.Value != "fail" || !strings.Contains(out.String(), `"fail" is ignored`) {
		t.Errorf("load_wait with a merge key: %+v, %v, warning %q", cfg.Deploy.LoadWait, err, out.String())
	}
}

func TestWorkStatusesAcrossTargets(t *testing.T) {
	cfg := &Config{Deploy: &Deploy{Targets: map[string]*DeployTarget{
		"test": {ReleaseNotes: &TargetNotes{Transitions: []NoteTransition{
			{From: []string{"Coding", "Fixing"}, To: "Review"},
			{From: []string{"Approved"}, To: "Shipped"},
		}}},
		"stage": {ReleaseNotes: &TargetNotes{Transitions: []NoteTransition{
			{From: []string{"Fixing", "Building"}, To: "Review"},
		}}},
		"prod": {ReleaseNotes: &TargetNotes{Sweep: &Sweep{Done: "Shipped"}, Transitions: []NoteTransition{
			{From: []string{"Ready"}, To: "Shipped"},
		}}},
	}}}
	if got := cfg.WorkStatuses(); !slices.Equal(got, []string{"Building", "Coding", "Fixing"}) {
		t.Fatalf("working statuses = %v", got)
	}
	// A sweep may end where a reviewer takes over: work still precedes it.
	cfg = &Config{Deploy: &Deploy{Targets: map[string]*DeployTarget{
		"uat": {ReleaseNotes: &TargetNotes{Sweep: &Sweep{Done: "Review"}, Transitions: []NoteTransition{
			{From: []string{"Coding"}, To: "Review", Assign: "qa"},
		}}},
		"prod": {ReleaseNotes: &TargetNotes{Sweep: &Sweep{Done: "Shipped"}, Transitions: []NoteTransition{
			{From: []string{"Ready"}, To: "Shipped"},
		}}},
	}}}
	if got := cfg.WorkStatuses(); !slices.Equal(got, []string{"Coding"}) {
		t.Fatalf("working statuses with a sweep into review = %v", got)
	}
}

// merge.tree is gone, but a branch that still has it works; another unknown key
// is refused, and so is the key given twice.
func TestMergeAcceptsRetiredTree(t *testing.T) {
	for _, value := range []string{"fixed", "temporary", `""`, ""} {
		cfg, err := Parse([]byte(minimal + "merge: {tree: " + value + ", after_timeout: 3m}\n"))
		if err != nil || cfg.Merge.Timeout != 3*time.Minute {
			t.Errorf("merge.tree: %s: %v, %v", value, cfg, err)
		}
	}
	for _, merge := range []string{"{trees: fixed}", "{tree: fixed, tree: fixed}"} {
		if cfg, err := Parse([]byte(minimal + "merge: " + merge + "\n")); err == nil {
			t.Errorf("merge: %s accepted: %+v", merge, cfg.Merge)
		}
	}
}
