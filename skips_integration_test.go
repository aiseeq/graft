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
	if got, code := f.graft("", "suite", "--rerun"); code == 0 || !strings.Contains(got, "--rerun is not supported for task aliases") {
		t.Fatalf("alias rerun: exit %d\n%s", code, got)
	}
	f.write("report", strings.TrimSuffix(events, "{\"Action\":\"pass\",\"Package\":\"example/pkg\"}\n"))
	if got, code := f.graft("", "suite"); code == 0 || !strings.Contains(got, "no complete go test report") {
		t.Fatalf("incomplete report: exit %d\n%s", code, got)
	}
}

// A child that doesn't run still separates the producer from the reader.
// Neither a cached task nor a second reference can leave the old report live.
func TestGoSkipsCannotCrossChildTask(t *testing.T) {
	const events = `{"Action":"start","Package":"example/pkg"}
{"Action":"run","Package":"example/pkg","Test":"TestOld"}
{"Action":"skip","Package":"example/pkg","Test":"TestOld"}
{"Action":"pass","Package":"example/pkg"}
`
	for _, tc := range []struct {
		name, deps, cache string
	}{
		{"already done", "deps: [child]", ""},
		{"cached", "", "cache: tree"},
		{"executed", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tasksRepo(t, `tasks:
  suite:
    tests: go
    `+tc.deps+`
    run: [[cat, report], {task: child}, {task: retry}]
  child:
    tests: go
    `+tc.cache+`
    run: [[cat, report]]
  retry:
    run: [[cat, '{go_skips}']]
`, map[string]string{"report": events})
			if tc.cache != "" {
				f.mustGraft("child")
			}
			got, code := f.graft("", "suite")
			if tc.cache != "" && !strings.Contains(got, "child: passed on this tree") {
				t.Fatalf("expected a cache hit:\n%s", got)
			}
			if code == 0 || !strings.Contains(got, "no complete go test report") {
				t.Fatalf("accepted stale report: exit %d\n%s", code, got)
			}
		})
	}
}
