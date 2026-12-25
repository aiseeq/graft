package main

import (
	"strings"
	"testing"
)

// graft check --secrets scans only the staged text for secrets and works in a
// repository without .graft.yaml, as a pre-commit hook of any repository.
func TestCheckSecretsWithoutConfig(t *testing.T) {
	t.Parallel()
	token := "gh" + "p_" + strings.Repeat("aB3", 12)
	f := newRepo(t, map[string]string{"notes.md": "one\n"})
	f.git("add", "notes.md")
	if out, code := f.graft("", "check", "--secrets"); code != 0 || !strings.Contains(out, "no secrets") {
		t.Fatalf("clean staged files: exit %d\n%s", code, out)
	}
	f.write("notes.md", "one\ntoken: "+token+"\n")
	f.write("big.bin", "\x00"+strings.Repeat("x", 2<<20))
	f.git("add", "notes.md", "big.bin")
	out, code := f.graft("", "check", "--secrets")
	if code == 0 || !strings.Contains(out, "notes.md:2") || !strings.Contains(out, "GitHub token") {
		t.Fatalf("staged token: exit %d\n%s", code, out)
	}
	if strings.Contains(out, token) || strings.Contains(out, "big.bin") {
		t.Errorf("the output shows the value or checks more than secrets:\n%s", out)
	}
	// No .graft.yaml here: the hint does not send to an exception in it as a
	// step ready to take, but says one is needed.
	if strings.Contains(out, "exception with a reason to .graft.yaml") || !strings.Contains(out, "no .graft.yaml") {
		t.Errorf("the hint without a config points at .graft.yaml exceptions:\n%s", out)
	}
	// The secret is looked for in the staged text, not in the file on disk.
	f.write("notes.md", "one\n")
	if _, code := f.graft("", "check", "--secrets"); code == 0 {
		t.Error("a token staged but gone from disk passed")
	}
}

// With .graft.yaml, --secrets takes its exceptions and extra patterns.
func TestCheckSecretsTakesConfig(t *testing.T) {
	t.Parallel()
	f := newRepo(t, map[string]string{
		".graft.yaml":      "schema: 1\nversion: {mode: none, reason: 'no version'}\ngate: []\nchecks:\n  secrets:\n    extra_patterns: ['projectA_[0-9]{6}']\n    exceptions: [{path: 'testdata/**', reason: fixtures}]\n",
		"a.txt":            "id projectA_123456\n",
		"testdata/key.txt": "gh" + "p_" + strings.Repeat("aB3", 12) + "\n",
	})
	f.git("add", ".")
	out, code := f.graft("", "check", "--secrets")
	if code == 0 || !strings.Contains(out, "a.txt:1") || strings.Contains(out, "testdata/key.txt") || !strings.Contains(out, "exception with a reason to .graft.yaml") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	// An extra pattern may be the secret itself: the finding does not show it.
	if strings.Contains(out, "projectA_[0-9]{6}") || !strings.Contains(out, "extra pattern 1") {
		t.Errorf("the finding shows the pattern, not its number:\n%s", out)
	}
	// A broken config is an error, not a scan without its exceptions.
	f.write(".graft.yaml", "schema: 1\nchecks: [\n")
	if out, code := f.graft("", "check", "--secrets"); code == 0 || !strings.Contains(out, ".graft.yaml") || strings.Contains(out, "failed the checks") {
		t.Errorf("broken config: exit %d\n%s", code, out)
	}
}
