package tasks

import (
	"bytes"
	"context"
	"go/version"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

const (
	staticcheckStep    = StaticcheckSource
	staticcheckSubStep = StaticcheckSource + " (sub)"
)

// staticcheckGate is a goCheckGate with a staticcheck stand-in. It logs "host
// <args>" or "here <args>" and then runs the shell lines of the file of that
// name, if any. hostGo, when it exists, is run by go env on the host, and
// before by the host ahead of the command.
type staticcheckGate struct {
	*goCheckGate
	dir, analyses string
}

func newStaticcheckGate(t *testing.T) *staticcheckGate {
	t.Helper()
	g := &staticcheckGate{goCheckGate: newGoCheckGate(t), dir: t.TempDir()}
	g.analyses = filepath.Join(g.dir, "analyses")
	g.cfg.Staticcheck.Enabled = true
	writeTestFile(t, filepath.Join(g.root, "a.go"), "package a\n\nvar A = 1\n")
	writeTestFile(t, filepath.Join(g.root, "other", "o.go"), "package other\n\nvar O = 1\n")
	writeTestFile(t, filepath.Join(g.root, "sub", "b.go"), "package sub\n\nvar B = 1\n")
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-qm", "base"}} {
		cmd := exec.Command("git", append([]string{"-C", g.root, "-c", "user.name=t", "-c", "user.email=t@example.org"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(g.dir, "bin", "go"), `#!/bin/sh
if [ -n "$FAKE_HOST" ] && [ "$1" = env ] && [ -f '`+g.dir+`/hostGo' ]; then . '`+g.dir+`/hostGo'; fi
exec '`+realGo+`' "$@"
`)
	writeTestFile(t, filepath.Join(g.dir, "bin", "staticcheck"), `#!/bin/sh
where=${FAKE_HOST:-here}
if [ "$1" = -version ]; then
  [ ! -f '`+g.dir+`'/$where.version ] || { cat '`+g.dir+`'/$where.version; exit 1; }
  echo 'staticcheck test-version'; exit
fi
echo "$where $*" >> '`+g.analyses+`'
[ ! -f '`+g.dir+`'/$where ] || . '`+g.dir+`'/$where
`)
	t.Setenv("PATH", filepath.Join(g.dir, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	g.host(t, `"$@"`)
	for _, module := range []string{".", "sub"} {
		writeStaticcheckVersionForTest(t, g.root, module, "staticcheck test-version")
	}
	return g
}

// host makes the host run its command ("$@") by the shell lines.
func (g *staticcheckGate) host(t *testing.T, lines string) {
	t.Helper()
	script := filepath.Join(g.dir, "run.sh")
	writeTestFile(t, script, "shift 3\n{ printf '%s' \"$*\" | tr '\\n' ' '; echo; } >> '"+g.calls+"'\nexport FAKE_HOST=host\n"+lines+"\n")
	setPCFirstRemoteRun(t, []string{"sh", script, "--tree", config.RootPlaceholder, "--"})
}

func (g *staticcheckGate) put(t *testing.T, name, text string) {
	t.Helper()
	writeTestFile(t, filepath.Join(g.dir, name), text)
}

// goEnvOnHost makes go env on the host run the shell lines first; $GO there
// is the real one.
func (g *staticcheckGate) goEnvOnHost(t *testing.T, lines string) {
	t.Helper()
	stand := strings.TrimSpace(readTestFile(t, filepath.Join(g.dir, "bin", "go")))
	realGo := filepath.Join(g.dir, "real", "go")
	writeTestFile(t, realGo, "#!/bin/sh\n"+stand[strings.LastIndex(stand, "\n")+1:]+"\n")
	g.put(t, "hostGo", strings.ReplaceAll(lines, "$GO", realGo))
}

// goVersionOnHost is the lines of goEnvOnHost for a host with Go of version v.
func goVersionOnHost(v string) string {
	return `[ "$2" != GOVERSION ] || { echo '` + v + `'; exit; }
[ "$2" != -json ] || { '$GO' "$@" | sed 's/"GOVERSION": "[^"]*"/"GOVERSION": "` + v + `"/'; exit; }
`
}

// goLang is the language version of the Go that runs the tests.
func goLang(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("go", "env", "GOVERSION").Output()
	if err != nil {
		t.Fatal(err)
	}
	release, _, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
	lang := version.Lang(release)
	if lang == "" {
		t.Skipf("no release of Go: %s", out)
	}
	return lang
}

func (g *staticcheckGate) analyzed(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(g.analyses)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.FieldsFunc(string(data), func(r rune) bool { return r == '\n' })
}

func (g *staticcheckGate) changeSub(t *testing.T) {
	t.Helper()
	writeTestFile(t, filepath.Join(g.root, "sub", "b.go"), "package sub\n\nvar B = 2\n")
}

// finding is a staticcheck that reports file:line and exits 1.
func finding(file, line string) string {
	return `printf '%s\n' '{"code":"SA4006","location":{"file":"` + file + `","line":` + line + `},"message":"never used"}'; exit 1` + "\n"
}

func staticcheckRecords(t *testing.T) []stats.Record {
	t.Helper()
	return slices.DeleteFunc(stepRecords(t), func(rec stats.Record) bool { return !strings.HasPrefix(rec.Step, staticcheckStep) })
}

const analyzeArgs = " -checks SA* -f json "

// TestGateStaticcheckGoesWithGoChecks: the staticcheck of the changed module
// goes to the host in the one command of go vet and go fix; the other module
// has nothing to check and waits for nothing.
func TestGateStaticcheckGoesWithGoChecks(t *testing.T) {
	g := newStaticcheckGate(t)
	g.changeSub(t)
	// A finding on a line this change did not touch is no failure.
	g.put(t, "host", finding(filepath.Join(g.root, "sub", "b.go"), "1"))
	var out bytes.Buffer
	if err := g.runner(g.cfg, &out, &out).Gate(context.Background()); err != nil {
		t.Fatalf("gate: %v\n%s", err, out.String())
	}
	if got := g.analyzed(t); g.callCount(t) != 1 || g.admitted != 0 || !slices.Equal(got, []string{"host" + analyzeArgs + "."}) {
		t.Fatalf("host calls %d, admitted here %d, analyzed %q\n%s", g.callCount(t), g.admitted, got, out.String())
	}
	inOrder(t, out.String(), "built-in go vet, built-in go fix -diff, and built-in staticcheck on hostA",
		"graft: gate 4/6: go fix -diff ./... (sub)\n", "graft: gate 5/6: "+staticcheckSubStep+"\n",
		"graft: gate 6/6: "+staticcheckStep+"\n", "graft: staticcheck skipped (0 of 2 packages")
	if strings.Contains(out.String(), "SA4006") || strings.Contains(out.String(), "\x1e") || strings.Contains(out.String(), "GOVERSION") {
		t.Fatalf("what the host told is in the output: %q", out.String())
	}
	recs := staticcheckRecords(t)
	if len(recs) != 2 || recs[0].Host != "hostA" || recs[0].Step != staticcheckSubStep || recs[0].Exit != 0 || recs[0].Here != "" ||
		recs[1].Host != "" || recs[1].Step != staticcheckStep || recs[1].Here != "no changed lines to check" {
		t.Fatalf("records: %+v", recs)
	}
}

// TestGateStaticcheckNarrowsOnHost: only the changed package is sent, and the
// line that says so follows its gate line.
func TestGateStaticcheckNarrowsOnHost(t *testing.T) {
	g := newStaticcheckGate(t)
	writeTestFile(t, filepath.Join(g.root, "other", "o.go"), "package other\n\nvar O = 2\n")
	var out bytes.Buffer
	if err := g.runner(g.cfg, &out, &out).Gate(context.Background()); err != nil {
		t.Fatalf("gate: %v\n%s", err, out.String())
	}
	if got := g.analyzed(t); g.admitted != 0 || !slices.Equal(got, []string{"host" + analyzeArgs + "./other"}) {
		t.Fatalf("admitted here %d, analyzed %q\n%s", g.admitted, got, out.String())
	}
	inOrder(t, out.String(), ": "+staticcheckStep+"\n", "graft: staticcheck narrowed (1 of 2 packages)\n", ": "+staticcheckSubStep+"\n")
}

// TestGateStaticcheckFindingOnHost: a finding on a changed line fails the
// gate without a run here, named by the path in this tree even when the host
// keeps the tree elsewhere.
func TestGateStaticcheckFindingOnHost(t *testing.T) {
	for name, file := range map[string]string{"same path": "", "other path": "/elsewhere/sub/deep/c.go"} {
		t.Run(name, func(t *testing.T) {
			g := newStaticcheckGate(t)
			writeTestFile(t, filepath.Join(g.root, "sub", "deep", "c.go"), "package deep\n\nvar C = 1\n")
			if file == "" {
				file = filepath.Join(g.root, "sub", "deep", "c.go")
			}
			g.put(t, "host", finding(file, "3"))
			var out, log bytes.Buffer
			err := g.runner(g.cfg, &out, &log).Gate(context.Background())
			if err == nil || !strings.Contains(err.Error(), `gate failed at "`+staticcheckSubStep+`" (`) || !strings.Contains(err.Error(), staticcheckHint) {
				t.Fatalf("gate: %v\n%s", err, log.String())
			}
			if !strings.Contains(out.String(), "sub/deep/c.go:3: SA4006 never used\n") || strings.Contains(out.String(), "elsewhere") || g.admitted != 0 {
				t.Fatalf("admitted here %d, output:\n%s%s", g.admitted, out.String(), log.String())
			}
			recs := staticcheckRecords(t)
			if len(recs) != 1 || recs[0].Host != "hostA" || recs[0].Exit != 1 || recs[0].Reason != errStaticcheckFindings.Error() {
				t.Fatalf("records: %+v", recs)
			}
			if gate := readGateRecord(t); gate.Exit != 1 || gate.Reason != errStaticcheckFindings.Error() {
				t.Errorf("gate record: %+v", gate)
			}
		})
	}
}

// TestGateStaticcheckNothingChanged: with nothing to check, staticcheck makes
// the gate wait neither here nor for the host.
func TestGateStaticcheckNothingChanged(t *testing.T) {
	g := newStaticcheckGate(t)
	g.cfg.GoFix.Enabled = false
	seedPrices(t, g.root, []stats.Record{{Kind: stats.KindStep, Task: stats.GateTask, Step: "go vet ./...", Project: g.root, Here: WhyHostWrote + "a.txt", HostWroteRule: hostWroteRule}})
	var log bytes.Buffer
	if err := g.runner(g.cfg, io.Discard, &log).Gate(context.Background()); err != nil {
		t.Fatalf("gate: %v\n%s", err, log.String())
	}
	if strings.Contains(log.String(), "nothing on pc") {
		t.Fatalf("empty staticcheck was described as work on the host:\n%s", log.String())
	}
	// go vet of the root wrote a file there before: it alone is admitted here.
	if got := g.analyzed(t); g.admitted != 1 || g.callCount(t) != 1 || strings.Contains(g.sent(t), "./. staticcheck") || len(got) != 0 {
		t.Fatalf("admitted here %d, host calls %d, analyzed %q\n%s", g.admitted, g.callCount(t), got, log.String())
	}
	if strings.Count(log.String(), "graft: staticcheck skipped (0 of ") != 2 {
		t.Fatalf("skips not told:\n%s", log.String())
	}
}

func TestSplitGateDescriptionEmptyStaticcheck(t *testing.T) {
	g := newStaticcheckGate(t)
	description, err := g.runner(g.cfg, io.Discard, io.Discard).splitGateDescription([]gateStep{{plan: &staticcheckPlan{skip: true}}})
	if err != nil || description != "no checks" {
		t.Fatalf("empty staticcheck description = %q, %v; want no checks", description, err)
	}
}

// TestGateStaticcheckNotUsed: whatever keeps the host's answer from being
// this tree's, the step runs here and says why. Each host answer would pass
// the gate; the run here has the finding.
func TestGateStaticcheckNotUsed(t *testing.T) {
	const here = "staticcheck of hostA not used: "
	for name, c := range map[string]struct {
		host, version, env, run string
		why                     string
		there                   bool // the host analyzed
	}{
		"no staticcheck":   {version: "sh: staticcheck: not found", why: here + `its version is "sh: staticcheck: not found", here "staticcheck test-version"`},
		"other version":    {version: "staticcheck other", why: here + `its version is "staticcheck other"`},
		"other minor":      {env: goVersionOnHost("go1.20.3"), why: here + "its Go is go1.20.3 "},
		"longer minor":     {env: goVersionOnHost(goLang(t) + "0.1"), why: here + "its Go is " + goLang(t) + "0.1 "},
		"other cgo":        {env: `[ "$2" != -json ] || { '$GO' "$@" | sed 's/"CGO_ENABLED": .*/"CGO_ENABLED": "none",/'; exit; }`, why: "CGO_ENABLED=none", there: true},
		"no go env":        {env: `[ "$2" != -json ] || { echo broken; exit 1; }`, why: here + "its go env: ", there: true},
		"middle lost":      {host: finding("$ROOT/sub/b.go", "3"), run: `"$@" 2>&1 | grep -v SA4006 >&2`, why: here + "its output is cut short", there: true},
		"end lost":         {run: `"$@" 2>&1 | grep -v graft-gate-told >&2`, why: here + "its output is cut short", there: true},
		"no JSON":          {host: `echo '{"code":'`, why: "reading staticcheck JSON", there: true},
		"unknown path":     {host: finding("/elsewhere/gone/x.go", "3"), why: here + "a path in its output is not a file here", there: true},
		"does not compile": {host: `echo '{"code":"compile","message":"no such package"}'; exit 1`, why: here + "it failed: compile: no such package", there: true},
		"crashed":          {host: "exit 2", why: here + "it exited 2 with 0 findings", there: true},
		"failed silently":  {host: "exit 1", why: here + "it exited 1 with 0 findings", there: true},
		"command failed":   {run: `"$@"; exit 7`, why: here + "it ended with exit status 7", there: true},
		"lines moved":      {run: `echo '// more' >> '$ROOT/sub/b.go'; "$@"`, why: here + whyStaticcheckMoved, there: true},
	} {
		t.Run(name, func(t *testing.T) {
			g := newStaticcheckGate(t)
			g.changeSub(t)
			fill := strings.NewReplacer("$ROOT", g.root).Replace
			if c.env != "" {
				g.goEnvOnHost(t, c.env)
			}
			if c.host != "" {
				g.put(t, "host", fill(c.host))
			}
			if c.version != "" {
				g.put(t, "host.version", c.version+"\n")
			}
			if c.run != "" {
				g.host(t, fill(c.run))
			}
			g.put(t, "here", finding(filepath.Join(g.root, "sub", "b.go"), "3"))
			var out, log bytes.Buffer
			err := g.runner(g.cfg, &out, &log).Gate(context.Background())
			if err == nil || !strings.Contains(err.Error(), `gate failed at "`+staticcheckSubStep+`" (`) || !strings.Contains(out.String(), "sub/b.go:3: SA4006 never used\n") {
				t.Fatalf("gate: %v, want the finding of the run here\n%s%s", err, out.String(), log.String())
			}
			want := []string{"here" + analyzeArgs + "."}
			if c.there {
				want = append([]string{"host" + analyzeArgs + "."}, want...)
			}
			if got := g.analyzed(t); g.callCount(t) != 1 || g.admitted != 1 || !slices.Equal(got, want) {
				t.Fatalf("host calls %d, admitted here %d, analyzed %q, want %q\n%s", g.callCount(t), g.admitted, got, want, log.String())
			}
			recs := staticcheckRecords(t)
			if len(recs) != 2 || recs[0].Host != "hostA" || recs[0].Exit != 0 || recs[0].Reason != "" || recs[1].Host != "" || !strings.Contains(recs[1].Here, c.why) {
				t.Fatalf("records, want here %q: %+v", c.why, recs)
			}
			if !strings.Contains(log.String(), "graft: gate: "+staticcheckSubStep+": "+recs[1].Here+", running here\n") {
				t.Errorf("not told why:\n%s", log.String())
			}
		})
	}
}

// TestGateStaticcheckRepeatPasses: a repeat that passes leaves the gate
// green, and nothing of the host's answer in its record.
func TestGateStaticcheckRepeatPasses(t *testing.T) {
	g := newStaticcheckGate(t)
	g.changeSub(t)
	g.put(t, "host", "exit 2\n")
	var log bytes.Buffer
	if err := g.runner(g.cfg, io.Discard, &log).Gate(context.Background()); err != nil {
		t.Fatalf("gate: %v\n%s", err, log.String())
	}
	if gate := readGateRecord(t); gate.Exit != 0 || gate.Reason != "" || g.admitted != 1 {
		t.Fatalf("admitted here %d, gate record %+v", g.admitted, gate)
	}
	recs := slices.DeleteFunc(staticcheckRecords(t), func(rec stats.Record) bool { return rec.Step != staticcheckSubStep })
	if len(recs) != 2 || recs[0].Exit != 0 || recs[0].Reason != "" {
		t.Fatalf("unused host answer counted as failure: %+v", recs)
	}
}

// TestGateStaticcheckAloneNotRun: a command of staticcheck alone that failed
// or ended before it told of its start leaves the step here.
func TestGateStaticcheckAloneNotRun(t *testing.T) {
	for run, why := range map[string]string{
		"exit 7":                  "it ended with exit status 7",
		"exit 0":                  "it did not tell of its start",
		`"$@" 2>/dev/null`:        "it did not tell of its start",
		"echo busy >&2; exit 125": "hostA path broken: run exited 125: busy",
	} {
		t.Run(run, func(t *testing.T) {
			g := newStaticcheckGate(t)
			g.changeSub(t)
			g.cfg.GoFix.Enabled = false
			g.cfg.GoVet.Enabled = new(false)
			g.cfg.GoVet.Reason = "test"
			g.put(t, "here", "exit 2\n")
			g.host(t, run)
			var log bytes.Buffer
			err := g.runner(g.cfg, io.Discard, &log).Gate(context.Background())
			recs := staticcheckRecords(t)
			if err == nil || g.callCount(t) != 1 || g.admitted != 1 || !strings.Contains(recs[len(recs)-1].Here, why) {
				t.Fatalf("gate: %v, host calls %d, admitted here %d, want here %q: %+v\n%s", err, g.callCount(t), g.admitted, why, recs, log.String())
			}
		})
	}
}

// TestGateStaticcheckThatWritesStaysHere: a staticcheck that wrote a file of
// the tree on the host runs here, now and in the next gate.
func TestGateStaticcheckThatWritesStaysHere(t *testing.T) {
	g := newStaticcheckGate(t)
	g.changeSub(t)
	// A new file each time: the host here has this very tree, so one written
	// again there would count as changed here too.
	g.put(t, "host", "echo x > made.txt.$$\n")
	for i, calls := range []int{6, 7} {
		var log bytes.Buffer
		if err := g.runner(g.cfg, io.Discard, &log).Gate(context.Background()); err != nil {
			t.Fatalf("gate %d: %v\n%s", i+1, err, log.String())
		}
		recs := slices.DeleteFunc(staticcheckRecords(t), func(rec stats.Record) bool { return rec.Step != staticcheckSubStep })
		rec := recs[len(recs)-1]
		if n := g.callCount(t); n != calls || rec.Host != "" || !strings.HasPrefix(rec.Here, WhyHostWrote+"sub/made.txt") {
			t.Fatalf("gate %d: host calls %d, want %d; record %+v\n%s", i+1, n, calls, rec, log.String())
		}
	}
	// With nothing to check it waits for nothing, though it stays here.
	writeTestFile(t, filepath.Join(g.root, "sub", "b.go"), "package sub\n\nvar B = 1\n")
	admitted := g.admitted
	var log bytes.Buffer
	if err := g.runner(g.cfg, io.Discard, &log).Gate(context.Background()); err != nil {
		t.Fatalf("gate 3: %v\n%s", err, log.String())
	}
	if strings.Contains(log.String(), "nothing on pc") {
		t.Fatalf("empty staticcheck was described as work on the host:\n%s", log.String())
	}
	recs := slices.DeleteFunc(staticcheckRecords(t), func(rec stats.Record) bool { return rec.Step != staticcheckSubStep })
	if rec := recs[len(recs)-1]; g.admitted != admitted || rec.Here != "no changed lines to check" {
		t.Fatalf("gate 3: admitted here %d more; record %+v\n%s", g.admitted-admitted, rec, log.String())
	}
}

// TestGateStaticcheckRecordsHostPass: a full pass is recorded after the host
// made it with this tool, and not after one whose answer is not used.
func TestGateStaticcheckRecordsHostPass(t *testing.T) {
	for name, c := range map[string]struct {
		host     string
		red      bool
		recorded bool
	}{
		"clean":    {host: "exit 0\n", recorded: true},
		"finding":  {host: "FINDING", red: true, recorded: true},
		"not used": {host: "exit 2\n", red: true},
	} {
		t.Run(name, func(t *testing.T) {
			g := newStaticcheckGate(t)
			g.changeSub(t)
			record := staticcheckVersionRecordForTest(t, g.root, "sub")
			if err := os.Remove(record); err != nil {
				t.Fatal(err)
			}
			if c.host == "FINDING" {
				c.host = finding(filepath.Join(g.root, "sub", "b.go"), "3")
			}
			g.put(t, "host", c.host)
			g.put(t, "here", "exit 2\n")
			var log bytes.Buffer
			err := g.runner(g.cfg, io.Discard, &log).Gate(context.Background())
			if (err != nil) != c.red || g.analyzed(t)[0] != "host"+analyzeArgs+"./..." {
				t.Fatalf("gate: %v, analyzed %q\n%s", err, g.analyzed(t), log.String())
			}
			data, err := os.ReadFile(record)
			if want := staticcheckRecordedForTest(t, g.root, "sub", "staticcheck test-version") + "\n"; c.recorded && string(data) != want || !c.recorded && !os.IsNotExist(err) {
				t.Fatalf("recorded %q, %v; want %v", data, err, c.recorded)
			}
		})
	}
}

// TestGateStaticcheckOtherPatchOnHost: a host with another patch release of
// the same Go is used, and its full pass is recorded under this machine's key:
// the next gate is no full pass again.
func TestGateStaticcheckOtherPatchOnHost(t *testing.T) {
	g := newStaticcheckGate(t)
	g.goEnvOnHost(t, goVersionOnHost(goLang(t)+".99-X:other"))
	g.changeSub(t)
	record := staticcheckVersionRecordForTest(t, g.root, "sub")
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"./...", "."} {
		var log bytes.Buffer
		if err := g.runner(g.cfg, io.Discard, &log).Gate(context.Background()); err != nil {
			t.Fatalf("gate %d: %v\n%s", i+1, err, log.String())
		}
		if got := g.analyzed(t); g.admitted != 0 || len(got) != i+1 || got[i] != "host"+analyzeArgs+want {
			t.Fatalf("gate %d: admitted here %d, analyzed %q, want last on host %q\n%s", i+1, g.admitted, got, want, log.String())
		}
		if got, want := readTestFile(t, record), staticcheckRecordedForTest(t, g.root, "sub", "staticcheck test-version")+"\n"; got != want {
			t.Fatalf("gate %d recorded %q, want %q", i+1, got, want)
		}
	}
}

func TestGoLanguage(t *testing.T) {
	for in, want := range map[string]string{
		"go1.26": "go1.26", "go1.26.12-X:nodwarf5": "go1.26", "go1.26.1 X:other": "go1.26", "go1.27rc1": "go1.27",
		"devel go1.27-abc": "devel go1.27-abc", "": "",
	} {
		if got := goLanguage(in); got != want {
			t.Errorf("goLanguage(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestGateStaticcheckHereAsBefore: a gate under when: busy, and one whose
// host does not answer, keep staticcheck here in the order of the gate.
func TestGateStaticcheckHereAsBefore(t *testing.T) {
	for name, change := range map[string][2]string{"busy": {"when: always", "when: busy"}, "down": {"/bin/true", "/bin/false"}} {
		t.Run(name, func(t *testing.T) {
			g := newStaticcheckGate(t)
			g.changeSub(t)
			path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "graft", "config.yaml")
			writeTestFile(t, path, strings.Replace(readTestFile(t, path), change[0], change[1], 1))
			var out, log bytes.Buffer
			if err := g.runner(g.cfg, &out, &log).Gate(context.Background()); err != nil {
				t.Fatalf("gate: %v\n%s", err, log.String())
			}
			if got := g.analyzed(t); g.callCount(t) != 0 || g.admitted != 1 || !slices.Equal(got, []string{"here" + analyzeArgs + "."}) {
				t.Fatalf("host calls %d, admitted here %d, analyzed %q\n%s", g.callCount(t), g.admitted, got, log.String())
			}
			inOrder(t, out.String(), "gate 5/6: "+staticcheckStep+"\n", "gate 6/6: "+staticcheckSubStep+"\n")
		})
	}
}

// TestStaticcheckUnderBusyStaysHere: a split gate under when: busy does not
// count staticcheck among the steps for the host.
func TestStaticcheckUnderBusyStaysHere(t *testing.T) {
	g := newStaticcheckGate(t)
	r := g.runner(g.cfg, io.Discard, io.Discard)
	defer r.end(r.begin(context.Background(), stats.GateTask), nil)
	r.remoteHeavy = &config.RemoteHeavy{Host: "hostA", Run: []string{"x"}, When: "busy"}
	gs := gateStep{step: config.Step{Source: staticcheckStep}, task: &config.Task{Dir: "."}}
	if ok, err := r.gateHasEligible([]gateStep{gs}); ok || err != nil {
		t.Fatalf("eligible under busy: %v, %v", ok, err)
	}
	r.remoteHeavy.When = "always"
	if ok, err := r.gateHasEligible([]gateStep{gs}); !ok || err != nil {
		t.Fatalf("eligible under always: %v, %v", ok, err)
	}
}
