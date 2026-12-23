package tasks

import (
	"bytes"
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
		{"declared input", "echo x >> .git/input", "passed, but its inputs changed"},
		{"outside its paths", "echo x > notes.md; echo x > run-output", "passed, but run-output changed"},
		{"nothing", "true", ""},
		{"ignored", "echo x > .git/other", ""},
	} {
		t.Run(tc.what, func(t *testing.T) {
			p := newCheckProject(t, "cache_exclude: [notes.md]\ntasks:\n  unit:\n    cache: {commands: [[cat, .git/input]]}\n    run: [{sh: '"+tc.step+"'}]\n")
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
	p := newCheckProject(t, "verify: {full: [unit, docs]}\ntasks:\n  docs:\n    cache: {paths: [run-output], skip: false}\n    run: [[true]]\n  unit:\n    cache: {paths: ['*.go'], commands: [[cat, .git/input]], skip: false}\n    run: [{sh: 'echo x > run-output; echo x >> .git/input'}]\n")
	p.write(".git/input", "1\n")
	var out bytes.Buffer
	r := NewRunner(p.root, p.cfg, &out, &out)
	defer r.Close()
	if err := r.Run(t.Context(), "unit", nil); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "run-output, its inputs changed while it ran; not recorded") {
		t.Error(got)
	}
}
