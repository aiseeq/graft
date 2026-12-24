package testreport

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/testnotice"
)

// feed writes the stream in small pieces, as a pipe delivers it.
func feed(t *testing.T, g *GoTest, stream string) []stats.PackageRun {
	t.Helper()
	for len(stream) > 0 {
		n := min(len(stream), 7)
		if _, err := g.Write([]byte(stream[:n])); err != nil {
			t.Fatal(err)
		}
		stream = stream[n:]
	}
	runs, err := g.Close()
	if err != nil {
		t.Fatal(err)
	}
	return runs
}

func summary(runs []stats.PackageRun) string {
	var b strings.Builder
	for _, r := range runs {
		tests, _ := json.Marshal(r.Tests)
		fmt.Fprintf(&b, "%s %s %s\n", r.Package, r.Result, tests)
	}
	return b.String()
}

// TestGoTestPrintsWhatPlainGoTestPrints: a stream recorded from go test
// -json (a passing, a failing, a skipped test, a failing subtest, a panic and
// a package that does not build) prints what go test without -json printed
// for the same packages.
func TestGoTestPrintsWhatPlainGoTestPrints(t *testing.T) {
	stream, err := os.ReadFile("testdata/go-test.json")
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	runs := feed(t, NewGoTest(&out, false), string(stream))
	for _, want := range []string{
		"# toy/c [toy/c.test]\nc/c_test.go:3:28: undefined: undefined\nFAIL\ttoy/c [build failed]\n",
		"    a_test.go:4: before\n    a_test.go:4: boom\n--- FAIL: TestFail (0.00s)\n",
		"    a_test.go:8: sub boom\n--- FAIL: TestSub/bad (0.00s)\n--- FAIL: TestSub (0.00s)\nFAIL\nFAIL\ttoy/a\t0.004s\n",
		"--- FAIL: TestPanic (0.00s)\npanic: oops [recovered, repanicked]\n",
		"created by testing.(*T).Run in goroutine 1\n",
		"FAIL\ttoy/b\t0.005s\n",
		"FAIL\ttoy/a\t0.004s\nskipped 1 test in toy/a:\n    TestSkip: a_test.go:5: later\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	for _, absent := range []string{"=== RUN", "hello", "--- PASS", "--- SKIP"} {
		if strings.Contains(out.String(), absent) {
			t.Errorf("output shows %q:\n%s", absent, out.String())
		}
	}
	if !strings.HasSuffix(out.String(), "\nskipped 1 test in 1 package\n") {
		t.Errorf("output does not end in the count of skipped tests:\n%s", out.String())
	}
	want := `toy/c build-fail null
toy/a fail [["TestPass",0,"pass"],["TestFail",0,"fail","a_test.go:4: before\na_test.go:4: boom"],["TestSkip",0,"skip","a_test.go:5: later"],["TestSub/bad",0,"fail","a_test.go:8: sub boom"],["TestSub",0,"fail"]]
toy/b fail [["TestOK",0,"pass"],["TestPanic",0,"fail","panic: oops [recovered, repanicked]\ngoroutine 8 [running]:\ntesting.tRunner.func1.2({0x550fc0, 0x594560})\n/usr/local/go/src/testing/testing.go:1974 +0x232\ntesting.tRunner.func1()\n/usr/local/go/src/testing/testing.go:1977 +0x349\npanic({0x550fc0?, 0x594560?})\n/usr/local/go/src/runtime/panic.go:860 +0x13a\ntoy/b.TestPanic(0xbec77926488?)\n/src/toy/b/b_test.go:4 +0x25"]]
`
	if got := summary(runs); got != want {
		t.Errorf("runs:\n%s\nwant\n%s", got, want)
	}
}

// The skips of a cached package are of an earlier run, also when it ran no
// tests; the report itself stays complete.
func TestSkippedTestsRefusesACachedPackageWithoutTests(t *testing.T) {
	stream := `{"Action":"output","Package":"projectA/a","Output":"ok  \tprojectA/a\t(cached) [no tests to run]\n"}` + "\n" +
		`{"Action":"pass","Package":"projectA/a"}` + "\n"
	g := NewGoTest(&strings.Builder{}, false)
	feed(t, g, stream)
	if got := g.SkippedTests(); got != nil || !g.Complete() {
		t.Fatalf("skips of a cached package without tests = %v, complete %v; want none of a complete report", got, g.Complete())
	}
}

// TestGoTestVerbose: with -v every line of output shows, the passing tests'
// too.
func TestGoTestFailureReasonsAndPackageFailure(t *testing.T) {
	stream := strings.Join([]string{
		`{"Action":"start","Package":"m/testmain"}`,
		`{"Action":"output","Package":"m/testmain","Output":"panic: setup failed\nstack line\n"}`,
		`{"Action":"fail","Package":"m/testmain","Elapsed":0.01}`,
		`{"Action":"start","Package":"m/tests"}`,
		`{"Action":"run","Package":"m/tests","Test":"TestBad"}`,
		`{"Action":"output","Package":"m/tests","Test":"TestBad","Output":"=== RUN   TestBad\n"}`,
		`{"Action":"output","Package":"m/tests","Test":"TestBad","Output":"bad assertion\n"}`,
		`{"Action":"output","Package":"m/tests","Test":"TestBad","Output":"--- FAIL: TestBad (0.00s)\n"}`,
		`{"Action":"fail","Package":"m/tests","Test":"TestBad"}`,
		`{"Action":"fail","Package":"m/tests","Elapsed":0.01}`,
	}, "\n") + "\n"
	runs := feed(t, NewGoTest(&strings.Builder{}, false), stream)
	if len(runs) != 2 || runs[0].Reason != "panic: setup failed\nstack line" {
		t.Fatalf("package reason not kept: %+v", runs)
	}
	if len(runs[1].Tests) != 1 || runs[1].Tests[0].Reason != "bad assertion" || runs[1].Reason != "" {
		t.Fatalf("test output not kept separately: %+v", runs[1])
	}
}

func TestGoTestRunAlternatives(t *testing.T) {
	cases := []struct {
		name  string
		words []string
		runs  []string
		want  []string
	}{
		{"missing alternative", []string{"-run", "TestReal|TestGone$"}, []string{"TestReal"}, []string{"TestGone$"}},
		{"exact", []string{"-run=^TestReal$"}, []string{"TestReal"}, nil},
		{"prefix", []string{"-test.run", "^TestPositionKey"}, []string{"TestPositionKeyA", "TestPositionKeyB"}, nil},
		{"substring", []string{"-run", "MigrationVersion"}, []string{"TestMigrationVersionsUnique"}, nil},
		{"regexp", []string{"-run", "TestRe.*"}, []string{"TestReal"}, nil},
		{"regexp missing", []string{"-run", "TestNo.*"}, nil, []string{"TestNo.*"}},
		{"empty match", []string{"-run", "^$"}, nil, nil},
		{"benchmark only", []string{"-run", "TestNone", "-bench", "."}, nil, nil},
		{"fuzz only", []string{"-run=TestNone", "-test.fuzz=FuzzInput"}, nil, nil},
		{"subtest suffix", []string{"-run", "TestReal/sub"}, []string{"TestReal"}, nil},
		{"skipped", []string{"-run", "TestReal"}, []string{"TestReal"}, nil},
		{"multiple packages", []string{"-run", "TestA|TestB"}, []string{"TestA", "TestB"}, nil},
		{"nested alternatives", []string{"-run", "Test(A|B)"}, []string{"TestA"}, nil},
		{"class syntax is not checked", []string{"-run", "Test[[:alpha:]]|TestB"}, []string{"TestB"}, nil},
		{"space is not checked", []string{"-run", "Test A"}, []string{"Test A"}, nil},
		{"alternatives before subtests", []string{"-run", "TestA/sub|TestGone"}, []string{"TestA"}, []string{"TestGone"}},
		{"latest flag", []string{"-run", "TestGone", "-test.run=TestReal"}, []string{"TestReal"}, nil},
		{"two dashes", []string{"--run", "TestReal|TestGone"}, []string{"TestReal"}, []string{"TestGone"}},
		{"list", []string{"-list", "Test", "-run", "TestGone"}, nil, nil},
		{"list with two dashes", []string{"--list=Test", "-run", "TestGone"}, nil, nil},
		{"skip takes the name", []string{"-run", "TestGone", "-test.skip", "TestGone"}, nil, []string{"TestGone"}},
		{"skip with the name mistyped", []string{"-skip", "^TestLocal", "-run", "TestGone|TestReal"}, []string{"TestReal"}, []string{"TestGone"}},
		{"skip of other tests", []string{"-skip=^TestLocal", "-run", "TestReal"}, []string{"TestReal"}, nil},
		{"skip without a value", []string{"-run", "TestGone", "-skip"}, nil, nil},
		{"run after -args", []string{"-run", "TestReal", "./...", "-args", "-run", "TestGone"}, []string{"TestReal"}, nil},
		{"binary flags after -args", []string{"go", "test", "-json", "./pkg", "-run", "TestGone", "-args", "-test.run=TestReal"}, []string{"TestReal"}, nil},
		{"positional word", []string{"go", "test", "-json", "./pkg", "-v", "positional", "-run=TestGone"}, nil, nil},
		{"verbose off", []string{"go", "test", "-json", "./pkg", "-v=false", "-run", "TestGone"}, nil, nil},
		{"packages split by flags", []string{"go", "test", "-json", ".", "-run", "TestA", "./foo", "-run", "TestB"}, []string{"TestA"}, nil},
		{"count zero", []string{"go", "test", "-json", "-count=0", "-run", "TestA", "./..."}, nil, nil},
		{"packages before and after flags", []string{"go", "test", "-json", "-count", "1", "./a", "./b", "-run", "TestReal|TestGone"}, []string{"TestReal"}, []string{"TestGone"}},
		{"GOFLAGS skip", []string{"go", "test", "-skip=TestA", "-json", "-run", "TestA", "./..."}, nil, []string{"TestA"}},
		{"GOFLAGS run overridden", []string{"go", "test", "-run=TestGone", "-mod=mod", "-json", "-run", "TestReal", "./..."}, []string{"TestReal"}, nil},
		{"GOFLAGS switch", []string{"go", "test", "-p=1", "-modcacherw=true", "-json", "-run", "TestGone", "./..."}, nil, []string{"TestGone"}},
		{"switches off as go sets them", []string{"go", "test", "-modcacherw=false", "-trimpath=false", "-race=0", "-cover=False", "-short=f", "-failfast=false", "-json", "-run", "TestReal|TestGone", "./..."}, []string{"TestReal"}, []string{"TestGone"}},
		{"json off", []string{"go", "test", "-json", "-json=false", "-run", "TestGone", "./..."}, nil, nil},
		{"verbose off by number", []string{"go", "test", "-json", "-v=0", "-run", "TestGone", "./..."}, nil, nil},
		{"switch with no boolean", []string{"go", "test", "-json", "-short=no", "-run", "TestGone", "./..."}, nil, nil},
		{"unknown switch off", []string{"go", "test", "-json", "-c=false", "-run", "TestGone", "./..."}, nil, nil},
		{"unknown flag", []string{"go", "test", "-json", "-n", "-run", "TestGone", "./..."}, nil, nil},
		{"known flags", []string{"go", "test", "-json", "-count=1", "-p", "4", "-short", "-race", "-v=true", "-run", "TestReal|TestGone", "./...", "example.com/m/pkg"}, []string{"TestReal"}, []string{"TestGone"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGoTest(&strings.Builder{}, false)
			g.CheckRunWords(tc.words)
			var events []string
			for i, name := range tc.runs {
				pkg := "m/one"
				if i > 0 && tc.name == "multiple packages" {
					pkg = "m/two"
				}
				action := "pass"
				if tc.name == "skipped" {
					action = "skip"
				}
				events = append(events, fmt.Sprintf(`{"Action":"run","Package":%q,"Test":%q}`, pkg, name))
				events = append(events, fmt.Sprintf(`{"Action":%q,"Package":%q,"Test":%q}`, action, pkg, name))
				events = append(events, fmt.Sprintf(`{"Action":"pass","Package":%q}`, pkg))
			}
			if len(tc.runs) == 0 {
				events = append(events, `{"Action":"pass","Package":"m/one"}`)
			}
			if _, err := g.Write([]byte(strings.Join(events, "\n") + "\n")); err != nil {
				t.Fatal(err)
			}
			if _, err := g.Close(); err != nil {
				t.Fatal(err)
			}
			if got := g.MissingRunNames(); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("missing names = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestGoTestRunAlternativesIgnoredWithoutEvents(t *testing.T) {
	g := NewGoTest(&strings.Builder{}, false)
	g.CheckRunWords([]string{"-run", "TestGone"})
	if got := g.MissingRunNames(); len(got) != 0 {
		t.Fatalf("missing names without events = %v, want none", got)
	}
}

func TestGoTestRunAlternativesIgnoredWhenPackageFails(t *testing.T) {
	g := NewGoTest(&strings.Builder{}, false)
	g.CheckRunWords([]string{"-run", "TestA"})
	stream := "{\"Action\":\"fail\",\"Package\":\"m/one\",\"FailedBuild\":\"m/one [build failed]\"}\n"
	if _, err := g.Write([]byte(stream)); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if got := g.MissingRunNames(); len(got) != 0 {
		t.Fatalf("missing names after package build failure = %v, want none", got)
	}
}

func TestGoTestVerbose(t *testing.T) {
	stream, err := os.ReadFile("testdata/go-test.json")
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	feed(t, NewGoTest(&out, true), string(stream))
	for _, want := range []string{"=== RUN   TestPass\n    a_test.go:3: hello\n--- PASS: TestPass (0.00s)\n", "--- SKIP: TestSkip", "=== RUN   TestSub/ok\n--- PASS: TestSub/ok",
		"skipped 1 test in toy/a:\n    TestSkip: a_test.go:5: later\n"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("verbose output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestGoTestShowsWaitNoticeWhileTestRuns(t *testing.T) {
	var out strings.Builder
	g := NewGoTest(&out, false)
	for _, event := range []string{
		`{"Action":"start","Package":"m/projectA"}`,
		`{"Action":"run","Package":"m/projectA","Test":"TestWait"}`,
		`{"Action":"output","Package":"m/projectA","Test":"TestWait","Output":"` + testnotice.Marker + ` database still waiting\n"}`,
	} {
		if _, err := g.Write([]byte(event + "\n")); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(out.String(), testnotice.Marker+" database still waiting\n") {
		t.Fatalf("wait notice was not printed while test was running: %q", out.String())
	}
	if _, err := g.Write([]byte(`{"Action":"pass","Package":"m/projectA","Test":"TestWait"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); strings.Count(got, testnotice.Marker) != 1 {
		t.Fatalf("passing test output = %q, want one wait notice", got)
	}
}

func TestGoTestWaitNoticeAndOrdinaryPassingOutput(t *testing.T) {
	stream := strings.Join([]string{
		`{"Action":"start","Package":"m/projectA"}`,
		`{"Action":"run","Package":"m/projectA","Test":"TestWait"}`,
		`{"Action":"output","Package":"m/projectA","Test":"TestWait","Output":"ordinary log\n"}`,
		`{"Action":"output","Package":"m/projectA","Test":"TestWait","Output":"` + testnotice.Marker + ` waiting\n"}`,
		`{"Action":"pass","Package":"m/projectA","Test":"TestWait"}`,
		`{"Action":"output","Package":"m/projectA","Output":"ok  m/projectA 0.1s\n"}`,
		`{"Action":"pass","Package":"m/projectA"}`,
	}, "\n") + "\n"
	var out strings.Builder
	feed(t, NewGoTest(&out, false), stream)
	if got := out.String(); strings.Contains(got, "ordinary log") || strings.Count(got, testnotice.Marker) != 1 {
		t.Fatalf("passing output = %q, want only the wait notice", got)
	}
}

func TestGoTestFailureDoesNotRepeatPrintedWaitNotice(t *testing.T) {
	stream := strings.Join([]string{
		`{"Action":"start","Package":"m/projectA"}`,
		`{"Action":"run","Package":"m/projectA","Test":"TestWait"}`,
		`{"Action":"output","Package":"m/projectA","Test":"TestWait","Output":"` + testnotice.Marker + ` waiting\n"}`,
		`{"Action":"output","Package":"m/projectA","Test":"TestWait","Output":"failure detail\n"}`,
		`{"Action":"fail","Package":"m/projectA","Test":"TestWait"}`,
		`{"Action":"fail","Package":"m/projectA"}`,
	}, "\n") + "\n"
	var out strings.Builder
	runs := feed(t, NewGoTest(&out, false), stream)
	if got := out.String(); strings.Count(got, testnotice.Marker) != 1 || !strings.Contains(got, "failure detail\n") {
		t.Fatalf("failure output = %q, want one notice and full failure output", got)
	}
	if len(runs) != 1 || len(runs[0].Tests) != 1 || !strings.Contains(runs[0].Tests[0].Reason, testnotice.Marker) || !strings.Contains(runs[0].Tests[0].Reason, "failure detail") {
		t.Fatalf("failure reason lost output: %+v", runs)
	}
}

func TestGoTestRepeatedRunResetsOutputState(t *testing.T) {
	stream := strings.Join([]string{
		`{"Action":"start","Package":"m/projectA"}`,
		`{"Action":"run","Package":"m/projectA","Test":"TestWait"}`,
		`{"Action":"output","Package":"m/projectA","Test":"TestWait","Output":"` + testnotice.Marker + ` first notice\n"}`,
		`{"Action":"output","Package":"m/projectA","Test":"TestWait","Output":"first run only\n"}`,
		`{"Action":"pass","Package":"m/projectA","Test":"TestWait"}`,
		`{"Action":"run","Package":"m/projectA","Test":"TestWait"}`,
		`{"Action":"output","Package":"m/projectA","Test":"TestWait","Output":"` + testnotice.Marker + ` second notice\n"}`,
		`{"Action":"output","Package":"m/projectA","Test":"TestWait","Output":"second failure detail\n"}`,
		`{"Action":"fail","Package":"m/projectA","Test":"TestWait"}`,
		`{"Action":"fail","Package":"m/projectA"}`,
	}, "\n") + "\n"
	var out strings.Builder
	runs := feed(t, NewGoTest(&out, false), stream)
	got := out.String()
	if strings.Count(got, testnotice.Marker) != 2 || !strings.Contains(got, testnotice.Marker+" first notice\n") || !strings.Contains(got, testnotice.Marker+" second notice\n") {
		t.Fatalf("repeated run output = %q, want both notices printed once", got)
	}
	if !strings.Contains(got, "second failure detail\n") || strings.Contains(got, "first run only") {
		t.Fatalf("repeated run failure output = %q, want only second-run details", got)
	}
	if len(runs) != 1 || len(runs[0].Tests) != 2 || runs[0].Tests[0].Result != "pass" || runs[0].Tests[1].Result != "fail" || strings.Contains(runs[0].Tests[1].Reason, "first run only") || !strings.Contains(runs[0].Tests[1].Reason, "second failure detail") {
		t.Fatalf("repeated run results lost or mixed output: %+v", runs)
	}
}

func TestGoTestVerboseWaitNoticePrintedOnce(t *testing.T) {
	stream := strings.Join([]string{
		`{"Action":"start","Package":"m/projectA"}`,
		`{"Action":"run","Package":"m/projectA","Test":"TestWait"}`,
		`{"Action":"output","Package":"m/projectA","Test":"TestWait","Output":"` + testnotice.Marker + ` waiting\n"}`,
		`{"Action":"pass","Package":"m/projectA","Test":"TestWait"}`,
		`{"Action":"pass","Package":"m/projectA"}`,
	}, "\n") + "\n"
	var out strings.Builder
	feed(t, NewGoTest(&out, true), stream)
	if got := out.String(); strings.Count(got, testnotice.Marker) != 1 {
		t.Fatalf("verbose output = %q, want one wait notice", got)
	}
}

func TestGoTestComplete(t *testing.T) {
	const start = `{"Action":"start","Package":"p"}` + "\n"
	const run = `{"Action":"run","Package":"p","Test":"TestX"}` + "\n"
	const pass = `{"Action":"pass","Package":"p"}` + "\n"
	const fail = `{"Action":"fail","Package":"p"}` + "\n"
	const failed = `{"Action":"fail","Package":"p","Test":"TestX"}` + "\n"
	for _, tc := range []struct {
		name, stream string
		complete     bool
	}{
		{"no events", "ok\n", false},
		{"unfinished package", start, false},
		{"unfinished parallel package", start + `{"Action":"pass","Package":"q"}`, false},
		{"unfinished test", start + run + pass, false},
		{"inferred failure", start + run + fail, false},
		{"restarted package", start + start + pass, false},
		{"restarted test", start + run + run + failed + fail, false},
		{"broken event", start + `{"Action":` + "\n" + pass, false},
		{"real failure", start + run + failed + fail, true},
		{"empty package", start + pass, true},
		{"skipped package", start + `{"Action":"skip","Package":"p"}`, true},
		{"skipped test", start + run + `{"Action":"skip","Package":"p","Test":"TestX"}` + "\n" + pass, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := NewGoTest(&strings.Builder{}, false)
			runs := feed(t, report, tc.stream)
			if report.Complete() != tc.complete {
				t.Fatalf("complete = %t, runs: %s", report.Complete(), summary(runs))
			}
		})
	}
}

// TestGoTestBenchmarksAndCutStreams: a benchmark's results show though it
// has no result event, and a stream cut mid-test (the process killed) fails
// the package and the test that was running.
func TestGoTestBenchmarksAndCutStreams(t *testing.T) {
	stream := strings.Join([]string{
		`{"Action":"start","Package":"m/a"}`,
		`{"Action":"output","Package":"m/a","Output":"goos: linux\n"}`,
		`{"Action":"run","Package":"m/a","Test":"BenchmarkX"}`,
		`{"Action":"output","Package":"m/a","Test":"BenchmarkX","Output":"=== RUN   BenchmarkX\n"}`,
		`{"Action":"output","Package":"m/a","Test":"BenchmarkX","Output":"BenchmarkX\n"}`,
		`{"Action":"output","Package":"m/a","Test":"BenchmarkX","Output":"BenchmarkX-8 \t 100\t 4.7 ns/op\n"}`,
		`{"Action":"output","Package":"m/a","Output":"PASS\n"}`,
		`{"Action":"output","Package":"m/a","Output":"ok  \tm/a\t0.004s\n"}`,
		`{"Action":"pass","Package":"m/a","Elapsed":0.004}`,
		`{"Action":"start","Package":"m/b"}`,
		`{"Action":"run","Package":"m/b","Test":"TestHangs"}`,
		`{"Action":"output","Package":"m/b","Test":"TestHangs","Output":"    b_test.go:5: waiting\n"}`,
	}, "\n") // no newline after the last line either
	var out strings.Builder
	runs := feed(t, NewGoTest(&out, false), stream)
	if want := "goos: linux\nBenchmarkX-8 \t 100\t 4.7 ns/op\nok  \tm/a\t0.004s\n    b_test.go:5: waiting\n"; out.String() != want {
		t.Errorf("output:\n%q\nwant\n%q", out.String(), want)
	}
	if got := summary(runs); got != "m/b fail [[\"TestHangs\",0,\"fail\",\"b_test.go:5: waiting\"]]\n" {
		t.Errorf("runs:\n%s", got)
	}
}

// TestGoTestNamesSkippedTests: the skipped tests of a package, a subtest of
// a table and one that gave no reason among them, are listed under the
// package line, a cached package's too, and counted at the end; the
// subtest is recorded with the top-level tests.
func TestGoTestNamesSkippedTests(t *testing.T) {
	stream := strings.Join([]string{
		`{"Action":"start","Package":"m/a"}`,
		`{"Action":"run","Package":"m/a","Test":"TestCorpus"}`,
		`{"Action":"output","Package":"m/a","Test":"TestCorpus","Output":"=== RUN   TestCorpus\n"}`,
		`{"Action":"output","Package":"m/a","Test":"TestCorpus","Output":"    a_test.go:7: reading testdata/corpus\n"}`,
		`{"Action":"output","Package":"m/a","Test":"TestCorpus","Output":"    a_test.go:9: no corpus: run make corpus\n"}`,
		`{"Action":"output","Package":"m/a","Test":"TestCorpus","Output":"--- SKIP: TestCorpus (0.00s)\n"}`,
		`{"Action":"skip","Package":"m/a","Test":"TestCorpus","Elapsed":0}`,
		`{"Action":"run","Package":"m/a","Test":"TestTable"}`,
		`{"Action":"run","Package":"m/a","Test":"TestTable/ok"}`,
		`{"Action":"pass","Package":"m/a","Test":"TestTable/ok","Elapsed":0}`,
		`{"Action":"run","Package":"m/a","Test":"TestTable/traces"}`,
		`{"Action":"output","Package":"m/a","Test":"TestTable/traces","Output":"    --- SKIP: TestTable/traces (0.00s)\n"}`,
		`{"Action":"skip","Package":"m/a","Test":"TestTable/traces","Elapsed":0}`,
		`{"Action":"pass","Package":"m/a","Test":"TestTable","Elapsed":0.1}`,
		`{"Action":"output","Package":"m/a","Output":"ok  \tm/a\t0.104s\n"}`,
		`{"Action":"pass","Package":"m/a","Elapsed":0.104}`,
		`{"Action":"start","Package":"m/b"}`,
		`{"Action":"run","Package":"m/b","Test":"TestLive"}`,
		`{"Action":"output","Package":"m/b","Test":"TestLive","Output":"    b_test.go:3: set B_LIVE to run\n"}`,
		`{"Action":"output","Package":"m/b","Test":"TestLive","Output":"--- SKIP: TestLive (0.00s)\n"}`,
		`{"Action":"skip","Package":"m/b","Test":"TestLive","Elapsed":0}`,
		`{"Action":"output","Package":"m/b","Output":"ok  \tm/b\t(cached)\n"}`,
		`{"Action":"pass","Package":"m/b","Elapsed":0}`,
	}, "\n") + "\n"
	var out strings.Builder
	runs := feed(t, NewGoTest(&out, false), stream)
	want := "ok  \tm/a\t0.104s\n" +
		"skipped 2 tests in m/a:\n" +
		"    TestCorpus: a_test.go:9: no corpus: run make corpus\n" +
		"    TestTable/traces: no reason given\n" +
		"ok  \tm/b\t(cached)\n" +
		"skipped 1 test in m/b:\n" +
		"    TestLive: b_test.go:3: set B_LIVE to run\n" +
		"skipped 3 tests in 2 packages\n"
	if out.String() != want {
		t.Errorf("output:\n%s\nwant\n%s", out.String(), want)
	}
	if got := summary(runs); got != `m/a pass [["TestCorpus",0,"skip","a_test.go:9: no corpus: run make corpus"],["TestTable/traces",0,"skip"],["TestTable",0.1,"pass"]]`+"\n" {
		t.Errorf("runs:\n%s", got)
	}
}

// TestGoTestSkipReasonAmongParallelOutput: a stream recorded from go test
// -json, where a parallel test writes to stderr before and after the
// skipped one's --- SKIP line and go test gives those lines to the skipped
// test. Its reason is its t.Skipf message, the continuation line included,
// not its earlier t.Log nor the neighbour's stderr.
func TestGoTestSkipReasonAmongParallelOutput(t *testing.T) {
	stream, err := os.ReadFile("testdata/go-test-skip-parallel.json")
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	runs := feed(t, NewGoTest(&out, false), string(stream))
	if want := "    TestDebt: a_test.go:22: debt (candidate groundPick):; second line\n"; !strings.Contains(out.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, out.String())
	}
	if got := summary(runs); !strings.Contains(got, `["TestDebt",0.01,"skip","a_test.go:22: debt (candidate groundPick):; second line"]`) {
		t.Errorf("runs:\n%s", got)
	}
}

// A stream through a terminal (ssh -tt) ends its lines with \r\n and carries
// the remote graft's own stderr lines between the events: the runs are the
// same as from the plain stream.
func TestGoTestThroughATerminal(t *testing.T) {
	stream, err := os.ReadFile("testdata/go-test.json")
	if err != nil {
		t.Fatal(err)
	}
	plain := feed(t, NewGoTest(&strings.Builder{}, false), string(stream))
	tty := "graft: waiting for the write lock\r\n" + strings.ReplaceAll(string(stream), "\n", "\r\n") + "graft: done\r\n"
	var out strings.Builder
	got := feed(t, NewGoTest(&out, false), tty)
	for i := range got {
		got[i].Time = time.Time{}
	}
	for i := range plain {
		plain[i].Time = time.Time{}
	}
	if !reflect.DeepEqual(got, plain) {
		t.Fatalf("runs through a terminal differ:\n got %+v\nwant %+v", got, plain)
	}
	if !strings.Contains(out.String(), "graft: waiting for the write lock") {
		t.Fatalf("graft's own line not printed:\n%s", out.String())
	}
}

func TestRemoteTruncationDoesNotFinishPackagesFromTheTail(t *testing.T) {
	prefix := `{"Action":"build-output","Package":"example.com/projectA/p","Output":"synthetic early failure\n"}` + "\n" +
		`{"Action":"fail","Package":"example.com/projectA/p","FailedBuild":"compile"}` + "\n"
	probe := NewRemoteGoTest(&strings.Builder{}, false)
	feed(t, probe, prefix)
	if got := probe.Reason(); !strings.Contains(got, "synthetic early failure") {
		t.Fatalf("complete prefix reason = %q", got)
	}
	stream := prefix +
		`{"Action":"run","Package":"example.com/projectA/p","Test":"TestMaybePass"}` + "\n" +
		`{"Action":"output","Package":"example.com/projectA/p","Test":"TestMaybePass","Output":"    synthetic_test.go:1: incomplete\n"}` + "\n" +
		`{"Action":"run","Package":"example.com/projectA/p","Test":"TestSkip"}` + "\n" +
		"[вывод обрезан: пропущено 50 байт из 100, предел 80 байт]\n" +
		`{"Action":"pass","Package":"example.com/projectA/p","Test":"TestMaybePass"}` + "\n" +
		`{"Action":"output","Package":"example.com/projectA/p","Test":"TestSkip","Output":"    synthetic_test.go:2: skipped\n"}` + "\n" +
		`{"Action":"skip","Package":"example.com/projectA/p","Test":"TestSkip"}` + "\n" +
		`{"Action":"fail","Package":"example.com/projectA/p"}` + "\n"
	var out strings.Builder
	g := NewRemoteGoTest(&out, false)
	if runs := feed(t, g, stream); len(runs) != 0 {
		t.Fatalf("truncated stream runs = %+v, want none", runs)
	}
	if g.Complete() {
		t.Fatal("complete report after worker truncation")
	}
	if strings.Contains(out.String(), "TestMaybePass: fail") || strings.Contains(out.String(), "skipped 1 test in") {
		t.Fatalf("truncated tail printed synthesized conclusions: %s", out.String())
	}
	if !strings.Contains(out.String(), "synthetic_test.go:2: skipped") {
		t.Fatalf("tail test output was lost: %s", out.String())
	}
}

func TestGoCheckRunsCountOnlyLeaves(t *testing.T) {
	g := NewGoTest(&strings.Builder{}, false)
	runs := feed(t, g, `{"Action":"pass","Package":"projectA","Test":"TestTree/branch/a"}
{"Action":"fail","Package":"projectA","Test":"TestTree/branch/b"}
{"Action":"fail","Package":"projectA","Test":"TestTree/branch"}
{"Action":"skip","Package":"projectA","Test":"TestTree/other"}
{"Action":"fail","Package":"projectA","Test":"TestTree"}
{"Action":"pass","Package":"projectA","Test":"TestTreeExtra"}
{"Action":"fail","Package":"projectA"}
`)
	if got := summary(g.CheckRuns()); got != `projectA fail [["TestTree/branch/a",0,"pass"],["TestTree/branch/b",0,"fail"],["TestTree/other",0,"skip"],["TestTreeExtra",0,"pass"]]`+"\n" {
		t.Errorf("leaf tests: %s", got)
	}
	if got := summary(runs); got != `projectA fail [["TestTree/branch/b",0,"fail"],["TestTree/branch",0,"fail"],["TestTree/other",0,"skip"],["TestTree",0,"fail"],["TestTreeExtra",0,"pass"]]`+"\n" {
		t.Errorf("journal: %s", got)
	}
}

// A test that failed though none of its subtests did is a failed test of the
// record; one with a failed subtest is not, however the stream ended.
func TestGoCheckRunsNameTheParentThatFailedItself(t *testing.T) {
	const run = `{"Action":"run","Package":"projectA","Test":"TestX"}
{"Action":"run","Package":"projectA","Test":"TestX/a"}
{"Action":"run","Package":"projectA","Test":"TestX/b/c"}
`
	event := func(action, test string) string {
		return `{"Action":"` + action + `","Package":"projectA","Test":"` + test + `"}` + "\n"
	}
	const end = `{"Action":"fail","Package":"projectA"}` + "\n"
	for _, tc := range []struct{ name, stream, want string }{
		{"subtests passed", run + event("pass", "TestX/a") + event("pass", "TestX/b/c") + event("fail", "TestX") + end,
			`["TestX/a",0,"pass"],["TestX/b/c",0,"pass"],["TestX",0,"fail"]`},
		{"one skipped", run + event("skip", "TestX/a") + event("pass", "TestX/b/c") + event("fail", "TestX") + end,
			`["TestX/a",0,"skip"],["TestX/b/c",0,"pass"],["TestX",0,"fail"]`},
		{"one failed", run + event("pass", "TestX/a") + event("fail", "TestX/b/c") + event("fail", "TestX") + end,
			`["TestX/a",0,"pass"],["TestX/b/c",0,"fail"]`},
		{"middle failed itself", run + event("pass", "TestX/a") + event("pass", "TestX/b/c") + event("fail", "TestX/b") + event("fail", "TestX") + end,
			`["TestX/a",0,"pass"],["TestX/b/c",0,"pass"],["TestX/b",0,"fail"]`},
		{"unfinished subtest", run + event("pass", "TestX/a") + end,
			`["TestX/a",0,"pass"],["TestX/b/c",0,"fail"]`},
		{"killed", run + event("pass", "TestX/a"),
			`["TestX/a",0,"pass"],["TestX/b/c",0,"fail"]`},
		{"unfinished after its subtests", run + event("pass", "TestX/a") + event("pass", "TestX/b/c") + end,
			`["TestX/a",0,"pass"],["TestX/b/c",0,"pass"],["TestX",0,"fail"]`},
		{"failed itself, then in a subtest", run + event("pass", "TestX/a") + event("pass", "TestX/b/c") + event("fail", "TestX") +
			run + event("pass", "TestX/a") + event("fail", "TestX/b/c") + event("fail", "TestX") + end,
			`["TestX/a",0,"pass"],["TestX/b/c",0,"pass"],["TestX",0,"fail"],["TestX/a",0,"pass"],["TestX/b/c",0,"fail"]`},
		{"failed in a subtest, then itself", run + event("pass", "TestX/a") + event("fail", "TestX/b/c") + event("fail", "TestX") +
			run + event("pass", "TestX/a") + event("pass", "TestX/b/c") + event("fail", "TestX") + end,
			`["TestX/a",0,"pass"],["TestX/b/c",0,"fail"],["TestX/a",0,"pass"],["TestX/b/c",0,"pass"],["TestX",0,"fail"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGoTest(&strings.Builder{}, false)
			feed(t, g, tc.stream)
			if got, want := summary(g.CheckRuns()), "projectA fail ["+tc.want+"]\n"; got != want {
				t.Errorf("got  %swant %s", got, want)
			}
		})
	}
}

// A test that passed though all its subtests were skipped ran itself: in a
// stream recorded from go test -json -count=2 the record names it, each time.
// Not so one that a passed subtest stands for, nor one that skipped itself.
func TestGoCheckRunsNameTheParentWhoseSubtestsWereSkipped(t *testing.T) {
	stream, err := os.ReadFile("testdata/go-test-skipped-subtests.json")
	if err != nil {
		t.Fatal(err)
	}
	g := NewGoTest(&strings.Builder{}, false)
	feed(t, g, string(stream))
	const same = `["TestAllSkipped/a",0,"skip"],["TestAllSkipped/b",0,"skip"],["TestAllSkipped",0,"pass"],` +
		`["TestMiddle/m/a",0,"skip"],["TestMiddle/m",0,"pass"],` +
		`["TestMixed/a",0,"pass"],["TestMixed/b",0,"skip"],` +
		`["TestSkippedItself/a",0,"skip"],`
	want := "projectA pass [" + same + `["TestSecondSkipped/a",0,"pass"],` +
		same + `["TestSecondSkipped/a",0,"skip"],["TestSecondSkipped",0,"pass"]]` + "\n"
	runs := g.CheckRuns()
	if got := summary(runs); got != want {
		t.Errorf("got  %swant %s", got, want)
	}
	for _, test := range runs[0].Tests {
		parent := test.Result == stats.ResultPass && test.Name != "TestMixed/a" && test.Name != "TestSecondSkipped/a"
		if test.SubtestsSkipped != parent {
			t.Errorf("%s: subtests skipped = %t", test.Name, test.SubtestsSkipped)
		}
	}
}

func TestGoTestSkippedTests(t *testing.T) {
	const test = `{"Action":"start","Package":"example/p"}
{"Action":"run","Package":"example/p","Test":"TestParent"}
{"Action":"run","Package":"example/p","Test":"TestParent/child"}
{"Action":"skip","Package":"example/p","Test":"TestParent/child"}
{"Action":"pass","Package":"example/p","Test":"TestParent"}
`
	const pass = `{"Action":"pass","Package":"example/p"}` + "\n"
	for _, tc := range []struct {
		name, stream string
		want         map[string][]string
	}{
		{"subtest", test + pass, map[string][]string{"example/p": {"TestParent/child"}}},
		{"no skips", strings.Replace(test, "skip", "pass", 1) + pass, map[string][]string{"example/p": {}}},
		{"empty package", pass, map[string][]string{"example/p": nil}},
		{"skipped package alongside tests", test + pass + `{"Action":"skip","Package":"example/q"}`,
			map[string][]string{"example/p": {"TestParent/child"}, "example/q": nil}},
		{"incomplete", test, nil},
		{"truncated", test + "[вывод обрезан: пропущено 10 байт из 20, предел 10 байт]\n" + pass, nil},
		{"cached", test + `{"Action":"output","Package":"example/p","Output":"ok  example/p (cached)\n"}` + "\n" + pass, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := NewRemoteGoTest(&strings.Builder{}, false)
			feed(t, report, tc.stream)
			if got := report.SkippedTests(); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("skips = %#v, want %#v", got, tc.want)
			}
		})
	}
}
