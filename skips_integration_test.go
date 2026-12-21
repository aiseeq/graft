package main

import (
	"strings"
	"testing"
)

// A busy machine sends the unfiltered task straight to the host. The
// following local task receives this attempt's skips, including subtests
// of passing parents. A caller's selection has its own local placement.
func TestRemoteGoSkipsAndSelectedTask(t *testing.T) {
	f, state := userRemoteRepo(t, `  suite:
    run: [['{task}', full, selected, '{args}']]
  full:
    heavy: true
    remote: true
    tests: go
    run: [[cat, report], {task: retry}]
  retry:
    heavy: true
    remote: false
    run: [[cat, '{go_skips}']]
  selected:
    heavy: true
    remote: false
    run: [[printf, '<%s>', '{args}']]
`)
	const events = `{"Action":"start","Package":"example/pkg"}
{"Action":"run","Package":"example/pkg","Test":"TestCases"}
{"Action":"run","Package":"example/pkg","Test":"TestCases/db"}
{"Action":"skip","Package":"example/pkg","Test":"TestCases/db"}
{"Action":"pass","Package":"example/pkg","Test":"TestCases"}
{"Action":"pass","Package":"example/pkg"}
`
	f.write("report", events)
	loaded(t, state)
	cmd, out := f.start(f.work, "suite")
	waitFor(t, func() bool { return strings.Contains(out.String(), "heavy, on pc") })
	calm(t, state)
	if err := cmd.Wait(); err != nil || !strings.Contains(out.String(), `{"example/pkg":["TestCases/db"]}`) {
		t.Fatalf("skip report: %v\n%s", err, out.String())
	}
	calls := callsOf(t, state)
	if !strings.Contains(calls, "cat report") || strings.Contains(calls, "skips.json") {
		t.Fatalf("host commands: %s", calls)
	}
	got := f.mustGraft("suite", "--", "a b", "", "c")
	if !strings.Contains(got, "<a b><><c>") || callsOf(t, state) != calls || strings.Contains(got, "cat report") {
		t.Fatalf("selected task: %s", got)
	}
	f.write("report", strings.TrimSuffix(events, "{\"Action\":\"pass\",\"Package\":\"example/pkg\"}\n"))
	if got, code := f.graft("", "suite"); code == 0 || !strings.Contains(got, "no complete go test report") {
		t.Fatalf("incomplete report: exit %d\n%s", code, got)
	}
}
