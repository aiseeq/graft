package tasks

import (
	"bytes"
	"strconv"
	"strings"
	"testing"
)

// A pass that is not kept names what changed under it: without the name a
// step that writes into the tree makes every later run repeat it unnoticed.
func TestChangedInputsAreNamed(t *testing.T) {
	for _, tc := range []struct{ what, step, want string }{
		{"new file", "echo x > run-output", "unit: passed, but run-output changed while it ran: not kept in the cache"},
		{"edited file", "echo x >> kept.go", "passed, but kept.go changed"},
		{"removed file", "rm kept.go", "passed, but kept.go changed"},
		{"many files", "mkdir out; for i in 1 2 3 4 5 6 7; do echo x > out/$i; done", "passed, but out/1, out/2, out/3, out/4, out/5, 2 more changed"},
		{"declared input", "echo x >> .git/input", "passed, but the output of `cat .git/input` changed"},
		{"outside its paths", "echo x > notes.md; echo x > run-output", "passed, but run-output changed"},
		{"nothing", "true", ""},
		{"ignored", "echo x > .git/other", ""},
	} {
		t.Run(tc.what, func(t *testing.T) {
			p := newRecordProject(t, "cache_exclude: [notes.md]\ntasks:\n  unit:\n    cache: {commands: [[cat, .git/input]]}\n    run: [{sh: '"+tc.step+"'}]\n")
			p.write("kept.go", "package projectA\n")
			p.write(".git/input", "1\n")
			var out bytes.Buffer
			r := NewRunner(p.root, p.cfg, &out, &out)
			defer r.Close()
			if err := r.Run(t.Context(), "unit", nil); err != nil {
				t.Fatal(err)
			}
			if got := out.String(); !strings.Contains(got, tc.want) || tc.want == "" && strings.Contains(got, "changed while it ran") {
				t.Errorf("want %q in:\n%s", tc.want, got)
			}
		})
	}
}

// The record of a check covers the whole tree: a file only another check
// claims is named too.
func TestChangedInputsOfARecordAreNamed(t *testing.T) {
	p := newRecordProject(t, "verify: {full: [unit, docs]}\ntasks:\n  docs:\n    cache: {paths: [run-output], skip: false}\n    run: [[true]]\n  unit:\n    cache: {paths: ['*.go'], commands: [[cat, .git/input]], skip: false}\n    run: [{sh: 'echo x > run-output; echo x >> .git/input'}]\n")
	p.write(".git/input", "1\n")
	var out bytes.Buffer
	r := NewRunner(p.root, p.cfg, &out, &out)
	defer r.Close()
	if err := r.Run(t.Context(), "unit", nil); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "run-output, the output of `cat .git/input` changed while it ran; not recorded") {
		t.Error(got)
	}
}

// TestInputsChangedByADependencyAreNamed: a file, a variable and a command that
// a dependency changes are told apart; the value of the variable is not said.
func TestInputsChangedByADependencyAreNamed(t *testing.T) {
	long := strings.Repeat("x", 80)
	p := newRecordProject(t, `verify: {full: [unit]}
tasks:
  dep:
    cache: {paths: ['*.go'], skip: false}
    run: [{sh: 'echo dep >> .git/a; echo dep >> .git/b; echo dep > .git/new'}]
  unit:
    deps: [dep]
    cache:
      paths: ['*.go']
      env: [TOOL_TOKEN]
      files: [.git/a, .git/new, .git/same]
      commands: [[cat, .git/b], [cat, .git/same], [sh, -c, "cat .git/b # `+long+`"]]
    run: [[true]]
`)
	for _, name := range []string{".git/a", ".git/b", ".git/same"} {
		p.write(name, "1\n")
	}
	t.Setenv("TOOL_TOKEN", "hidden-value")
	var out bytes.Buffer
	r := NewRunner(p.root, p.cfg, &out, &out)
	defer r.Close()
	if err := r.Run(t.Context(), "unit", nil); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"graft: unit: .git/a, .git/new, the output of `cat .git/b`, the output of `sh -c cat .git/b # xxx", "…` changed before its steps began, not recorded"} {
		if !strings.Contains(got, want) {
			t.Errorf("want %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, ".git/same") || strings.Contains(got, "TOOL_TOKEN") {
		t.Errorf("names what did not change:\n%s", got)
	}
	before, after := taskKey{}, taskKey{}
	for i, key := range []*taskKey{&before, &after} {
		t.Setenv("TOOL_TOKEN", "hidden-value"+strconv.Itoa(i))
		var err error
		if *key, err = r.cacheKey(t.Context(), "unit", nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := r.changedInputs("unit", before, after); got != "$TOOL_TOKEN" {
		t.Errorf("a changed variable: %q", got)
	}
}
