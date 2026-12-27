package checks

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/akit/v2/secretmask"
	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

// Credential-shaped strings are assembled at run time so this file does not
// trip the very scan it tests.
func fakeSecrets() map[string]string {
	return map[string]string{
		"pem":       "-----BEGIN " + "RSA PRIVATE KEY-----",
		"re":        `key := "re_` + strings.Repeat("a", 24) + `"`,
		"gocspx":    `secret: 'GOCSPX-` + strings.Repeat("b", 24) + `'`,
		"pgpass":    "PGPASSWORD=" + strings.Repeat("c", 24),
		"aws":       "id = AKIA" + strings.Repeat("D", 16),
		"sk_live":   `"sk_live_` + strings.Repeat("e", 24) + `"`,
		"jwt":       `"eyJ` + strings.Repeat("f", 20) + ".ey" + "J" + strings.Repeat("g", 20) + "." + strings.Repeat("h", 20) + `"`,
		"jwtspace":  `"eyJ` + strings.Repeat("f", 20) + ".ew" + "og" + strings.Repeat("g", 20) + "." + strings.Repeat("h", 20) + `"`,
		"sk_test":   `"sk_test_` + strings.Repeat("e", 24) + `"`,
		"rk_live":   `"rk_live_` + strings.Repeat("e", 24) + `"`,
		"google":    "key=AI" + "za" + strings.Repeat("Ab3-_", 7),
		"gitlab":    "token: gl" + "pat-" + strings.Repeat("Ab3", 8),
		"extra":     "token_abcdefghij",
		"github":    "token: gh" + "p_" + strings.Repeat("aB3", 12),
		"ghpat":     "github_" + "pat_11" + strings.Repeat("Ab3", 25),
		"anthropic": "ANTHROPIC_API_KEY=sk-" + "ant-api03-" + strings.Repeat("xY7", 30),
		"openai":    "key sk-" + "proj-" + strings.Repeat("Qw9", 20),
		"slack":     "xox" + "b-1234567890-1234567890-" + strings.Repeat("zZ1", 8),
		"slackapp":  "xoxe.xa" + "pp-1-A12345678-1234567890-" + strings.Repeat("a1", 32),
		"slackwf":   "xw" + "fp-1234567890-" + strings.Repeat("b2", 20),
		"slack2":    "xox" + "b-1234567890-" + strings.Repeat("zZ1", 8),
		"telegram":  `token := "1234567890` + ":" + strings.Repeat("Aa-_3", 7) + `"`,
		"tgurl":     "https://api.example.com/bot12345678" + ":" + strings.Repeat("Zz9", 11) + "_x/getMe",
		"harmless":  "re_used := compute() // AKIA",
		"names":     "ghp_token sk-ant-example sk-proj-name xoxo-hugs-and-kisses-2026 xapp-config github_pat_ prefix" + " xa" + "pp-1-config xo" + "xo-2026-hugs-and-kisses xa" + "pp-1-20261114 xo" + "xb-1-build xa" + "pp-1-build-20261114 xo" + "xb-1-build-linux xw" + "fp-1-2026-11-14 xo" + "xp-1-release-candidate-build-2026",
		"nottg": "2026-11-14 10:20:30 host:5432 12345678:80 " +
			"1234567890" + ":" + strings.Repeat("a", 34) + " " + // a character short
			"1234567890" + ":" + strings.Repeat("a1", 20) + " " + // a SHA-1
			"x1234567890" + ":" + strings.Repeat("a", 35) + " " +
			"12345678901" + ":" + strings.Repeat("a", 35),
	}
}

func parse(t *testing.T, yaml string) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte("schema: 1\nversion:\n  mode: none\n" + yaml))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func text(p, content string) StagedFile {
	return StagedFile{Path: p, Blob: gitx.Blob{Size: int64(len(content)), Head: []byte(content), Content: []byte(content)}}
}

func TestSecrets(t *testing.T) {
	cfg := parse(t, "checks:\n  secrets:\n    extra_patterns: ['token_[a-z]{10}']\n    exceptions: [{path: 'testdata/**', reason: fixtures}]\n")
	var files []StagedFile
	for name, content := range fakeSecrets() {
		files = append(files, text(name+".txt", "line one\n"+content+"\n"))
	}
	files = append(files,
		text("testdata/key.pem", fakeSecrets()["pem"]),
		StagedFile{Path: "img.png", Blob: gitx.Blob{Size: 5, Head: []byte("\x00" + fakeSecrets()["aws"]), Content: []byte("\x00" + fakeSecrets()["aws"])}},
	)
	found := map[string]Finding{}
	for _, f := range Secrets(files, cfg.Checks.Secrets) {
		found[f.Path] = f
	}
	for name := range fakeSecrets() {
		f, ok := found[name+".txt"]
		harmless := name == "harmless" || name == "names" || name == "nottg"
		switch {
		case harmless && ok:
			t.Errorf("false positive: %v", f)
		case !harmless && !ok:
			t.Errorf("%s not detected", name)
		case ok && f.Line != 2:
			t.Errorf("%s: line %d, want 2", name, f.Line)
		}
	}
	if _, ok := found["testdata/key.pem"]; ok {
		t.Error("exception ignored")
	}
	if _, ok := found["img.png"]; ok {
		t.Error("binary files are not scanned")
	}
	for _, f := range found {
		if strings.Contains(f.String(), strings.Repeat("a", 24)) {
			t.Errorf("finding echoes the secret: %s", f)
		}
	}
}

func TestSecretsUnloadedBlob(t *testing.T) {
	cfg := parse(t, "")
	got := Secrets([]StagedFile{{Path: "huge.txt", Blob: gitx.Blob{Size: maxScanBytes + 1, Head: []byte("x")}}}, cfg.Checks.Secrets)
	if len(got) != 1 || !strings.Contains(got[0].Reason, "too large") {
		t.Errorf("unscanned blob must be reported: %v", got)
	}
}

func TestSecretsStagedFilenames(t *testing.T) {
	root := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(name, contents string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	runGit("init", "-q")
	write(".env", "baseline")
	runGit("add", ".env")
	runGit("commit", "-qm", "baseline")
	if err := os.Remove(filepath.Join(root, ".env")); err != nil {
		t.Fatal(err)
	}
	marker := "synthetic" + "_sensitive_marker_" + "never_print"
	for _, name := range []string{
		"added/.env", "service/.env.production", "x.pem", "x.key", "cert.p12", "cert.pfx",
		"id_rsa", "id_rsa_backup", "id_ed25519", "secrets/.env.excluded", ".env.local", ".env.example.local",
		".env.dist", ".env.production.example", ".env.example", ".env.sample", ".env.template", "id_ed25519.pub",
		"upper/.ENV", "X.PEM", "ID_RSA", "ID_ED25519", ".ENV.EXAMPLE", "ID_RSA.PUB", "ID_ED25519.PUB",
	} {
		write(name, marker)
	}
	runGit("add", "-A")
	repo, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	files, err := Staged(repo)
	if err != nil {
		t.Fatal(err)
	}
	cfg := parse(t, "checks:\n  secrets:\n    exceptions: [{path: 'secrets/.env.excluded', reason: intentionally synthetic}]\n")
	got := Secrets(files, cfg.Checks.Secrets)
	findings := map[string]Finding{}
	for _, finding := range got {
		findings[finding.Path] = finding
		if strings.Contains(finding.String(), marker) {
			t.Errorf("finding echoed file contents: %s", finding)
		}
	}
	want := []string{
		"added/.env", "service/.env.production", "x.pem", "x.key", "cert.p12", "cert.pfx",
		"id_rsa", "id_rsa_backup", "id_ed25519", "upper/.ENV", "X.PEM", "ID_RSA", "ID_ED25519",
		".env.local", ".env.example.local",
	}
	for _, name := range want {
		f, ok := findings[name]
		if !ok || f.Reason != "secret filename" {
			t.Errorf("%s: finding = %v, want secret filename", name, f)
		}
	}
	for _, name := range []string{
		".env.example", ".env.sample", ".env.template", "id_ed25519.pub", "secrets/.env.excluded",
		".env.dist", ".env.production.example", ".ENV.EXAMPLE", "ID_RSA.PUB", "ID_ED25519.PUB",
	} {
		if f, ok := findings[name]; ok {
			t.Errorf("unexpected finding for %s: %v", name, f)
		}
	}
	if _, ok := findings[".env"]; ok {
		t.Fatal("staged deletion of .env should not be a finding")
	}
}

func TestLargeFiles(t *testing.T) {
	cfg := parse(t, "checks:\n  large_files:\n    max_binary_bytes: 100\n    max_text_bytes: 1000\n    exceptions: [{path: vendor/big.js, reason: vendored}]\n")
	bin := func(p string, size int64) StagedFile {
		return StagedFile{Path: p, Blob: gitx.Blob{Size: size, Head: []byte{0x7f, 'E', 'L', 'F', 0}}}
	}
	link := func(p, target string) StagedFile {
		return StagedFile{Path: p, Symlink: true, Blob: gitx.Blob{Size: int64(len(target)), Head: []byte(target), Content: []byte(target)}}
	}
	files := []StagedFile{
		bin("app", 50),        // binary, not an asset type
		bin("logo.PNG", 50),   // asset under the limit
		bin("photo.jpg", 500), // asset over the binary limit
		{Path: "data.json", Blob: gitx.Blob{Size: 2000, Head: []byte("{")}}, // text over the limit
		{Path: "ok.go", Blob: gitx.Blob{Size: 900, Head: []byte("package x")}},
		{Path: "vendor/big.js", Blob: gitx.Blob{Size: 5000, Head: []byte("x")}},
		link("root", "/opt/lib"),
		link("drive", `C:\lib`),
		link("unc", `\\server\lib`),
		link("lib", "../lib"),
		link("ratio", "ab:c"),
	}
	// The value is Size: a size is printed, a type and a symlink refuse.
	got := map[string]bool{}
	for _, f := range LargeFiles(files, cfg.Checks.LargeFiles) {
		got[f.Path] = f.Size
	}
	want := map[string]bool{"app": false, "photo.jpg": true, "data.json": true, "root": false, "drive": false, "unc": false}
	if !maps.Equal(got, want) {
		t.Errorf("findings %v, want %v", got, want)
	}
}

func TestNames(t *testing.T) {
	sha := "917521cb6012aa83f2c4d5e6f708192a3b4c5d6e"
	for msg, want := range map[string]bool{
		"revert: undo 917521c":                             true,
		"revert: undo 917521cb6012":                        true,
		"Revert \"x\"\n\nThis reverts commit " + sha + ".": true,
		"revert: undo 917521":                              false, // 6 characters name nothing
		"revert: undo 917521d":                             false,
		"revert: undo x917521c":                            false,
	} {
		if got := gitx.NamesCommit(msg, sha); got != want {
			t.Errorf("gitx.NamesCommit(%q) = %v, want %v", msg, got, want)
		}
	}
}

// A description here is of a kind akit has.
func TestSecretKindNames(t *testing.T) {
	kinds := map[string]bool{}
	for _, kind := range secretmask.Kinds() {
		kinds[kind.Name] = true
	}
	for name := range secretKindNames {
		if !kinds[name] {
			t.Errorf("a description of %q, which is no kind", name)
		}
	}
}
