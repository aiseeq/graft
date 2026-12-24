package leaks

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func testRules(t *testing.T) *Rules {
	t.Helper()
	src := filepath.Join(t.TempDir(), "projectA")
	write(t, filepath.Join(src, "go.mod"), "module example.com/projectA\n")
	write(t, filepath.Join(src, "repo.go"), `package repo

func (r *Repo) SettleInvoice(id string) error { return nil }
func short() {}
func lowercaseonly() {}
type (
	LedgerEntryKind int
	x int
)
type QuoteBook struct{}
var SettlementCursor = 1
const (
	MaxRebookTries = 3
)
`)
	write(t, filepath.Join(src, "repo_test.go"), "package repo\n\nfunc TestRepo_RebookTransfer_Keeps(t *testing.T) {}\n")
	write(t, filepath.Join(src, "vendor", "lib", "lib.go"), "package lib\n\nfunc VendoredHelper() {}\n")
	terms := filepath.Join(t.TempDir(), "terms")
	write(t, terms, "# comment\nwork item key: \\bPROJ-[0-9]+\\b\ncounterparty: (?i)\\bacmepay\\b\n")
	r, err := Load(Options{Sources: []string{src}, TermsFile: terms, MinNameLength: 9, Allow: map[string]string{"PROJ-1": "the example key of the docs"}})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestLoadCollectsDistinctiveDeclarations(t *testing.T) {
	r := testRules(t)
	var names []string
	for n := range r.names {
		names = append(names, n)
	}
	slices.Sort(names)
	// RebookTransfer survives only in a test name; the test's own name and
	// vendored code are not the project's. Variables and constants are not
	// private names: only a repository's own vocabulary takes them.
	want := []string{"LedgerEntryKind", "QuoteBook", "RebookTransfer", "SettleInvoice"}
	if !slices.Equal(names, want) {
		t.Errorf("names = %v, want %v", names, want)
	}
	if !slices.Equal(r.Modules(), []string{"example.com/projectA"}) {
		t.Errorf("modules = %v", r.Modules())
	}
}

func TestScanLine(t *testing.T) {
	r := testRules(t)
	cases := map[string][]string{
		"x := repo.SettleInvoice(id) // see PROJ-12":                   {"private name SettleInvoice (declared in projectA)", `private term (work item key) "PROJ-12"`},
		"func TestX_RebookTransfer(t *testing.T)":                      {"private name RebookTransfer (declared in projectA)"},
		"paid through AcmePay yesterday":                               {`private term (counterparty) "AcmePay"`},
		"settleInvoice and SettleInvoices differ, PROJ-1 ok":           nil,
		"repo.SettleInvoice(id) // graft:leak-ok: the public API name": nil,
	}
	for line, want := range cases {
		hits, err := r.ScanLine(line)
		if err != nil {
			t.Errorf("%q: %v", line, err)
			continue
		}
		var got []string
		for _, h := range hits {
			got = append(got, h.Reason)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%q: %v, want %v", line, got, want)
		}
	}
	if _, err := r.ScanLine("repo.SettleInvoice() // graft:leak-ok"); err == nil || !strings.Contains(err.Error(), "needs a reason") {
		t.Errorf("marker without a reason: %v", err)
	}
}

func TestDropCommon(t *testing.T) {
	r := testRules(t)
	r.DropCommon(&Corpus{foldedData: foldedWords([]string{"quoteBook", "settleinvoice"})})
	if _, ok := r.names["QuoteBook"]; ok || r.Names() != 2 {
		t.Errorf("names after dropping the common ones in any case: %v", r.names)
	}
}

func TestDropCommonUsesFoldedIndex(t *testing.T) {
	r := testRules(t)
	r.DropCommon(&Corpus{foldedData: []byte("quotebook\nsettleinvoice\n")})
	if _, ok := r.names["QuoteBook"]; ok || r.Names() != 2 {
		t.Errorf("names after dropping common names from folded index: %v", r.names)
	}
}

func TestContainsLine(t *testing.T) {
	index := []byte("alpha\nbeta\ndelta\nomega\n")
	for _, word := range []string{"alpha", "beta", "delta", "omega"} {
		if !containsLine(index, word) {
			t.Errorf("containsLine(%q) = false", word)
		}
	}
	for _, word := range []string{"", "aardvark", "bet", "epsilon", "zulu"} {
		if containsLine(index, word) {
			t.Errorf("containsLine(%q) = true", word)
		}
	}
}

func TestLoadFoldedWordsRebuildsLegacyIndex(t *testing.T) {
	dir := t.TempDir()
	wordsPath := filepath.Join(dir, corpusWordsFile)
	foldedPath := filepath.Join(dir, corpusFoldedFile)
	write(t, wordsPath, "CurrentPublicName\n")
	write(t, foldedPath, "legacy-index-header\nstaleprivateword\n")

	got, err := loadFoldedWords(dir)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "currentpublicname\n" {
		t.Fatalf("folded index = %q, want current dictionary", got)
	}
	data, err := os.ReadFile(foldedPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(data, []byte("sha256:")) {
		t.Errorf("rebuilt index header = %q, want sha256 format", data[:min(len(data), 32)])
	}
}

func TestLoadFoldedWordsRejectsStaleConcurrentWriter(t *testing.T) {
	dir := t.TempDir()
	wordsPath := filepath.Join(dir, corpusWordsFile)
	// Writer A read and folded its dictionary. Writer B replaced the source
	// before A's index reached disk. The index must remain bound to A's bytes.
	wordDataA := []byte("SettleInvoice\n")
	foldedA := foldedWords([]string{"SettleInvoice"})
	write(t, wordsPath, "CurrentPublicName\n")
	if err := writeFoldedWords(dir, wordDataA, foldedA); err != nil {
		t.Fatal(err)
	}

	got, err := loadFoldedWords(dir)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "currentpublicname\n" {
		t.Fatalf("folded index = %q, want B's current dictionary", got)
	}
	rules := testRules(t)
	rules.DropCommon(&Corpus{foldedData: got})
	if _, ok := rules.names["SettleInvoice"]; !ok {
		t.Fatal("stale writer's dictionary hid a private name")
	}
}

func TestLoadFoldedWordsRebuildsCorruptBody(t *testing.T) {
	for _, name := range []string{"truncated", "extra line", "wrong body"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			wordData := []byte("CurrentPublicName\n")
			write(t, filepath.Join(dir, corpusWordsFile), string(wordData))
			body := []byte("currentpublicname\n")
			if err := writeFoldedWords(dir, wordData, body); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, corpusFoldedFile)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			switch name {
			case "truncated":
				data = data[:len(data)-4]
			case "extra line":
				data = append(data, []byte("settleinvoice\n")...)
			case "wrong body":
				data[len(data)-len(body)] = 'x'
			}
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := loadFoldedWords(dir)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, body) {
				t.Fatalf("folded index = %q, want rebuilt %q", got, body)
			}
		})
	}
}

func TestReadTermsRejectsMalformedLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "terms")
	write(t, path, "no separator here\n")
	if _, err := readTermsFile(path); err == nil || !strings.Contains(err.Error(), ":1:") {
		t.Errorf("malformed line: %v", err)
	}
	write(t, path, "kind: (unclosed\n")
	if _, err := readTermsFile(path); err == nil {
		t.Error("a bad regexp passed")
	}
}

func TestParseDiff(t *testing.T) {
	diff := strings.Join([]string{
		"diff --git a/a.go b/a.go",
		"--- a/a.go",
		"+++ b/a.go",
		"@@ -3,0 +4,2 @@ func x()",
		"+first",
		"+++ looks like a header",
		"@@ -9 +11 @@",
		"-old",
		"+replaced",
		`\ No newline at end of file`,
		"diff --git a/gone.txt b/gone.txt",
		"--- a/gone.txt",
		"+++ /dev/null",
		"Binary files a/img.png and b/img.png differ",
		"",
	}, "\n")
	lines, err := ParseDiff(diff)
	if err != nil {
		t.Fatal(err)
	}
	want := []Line{{"a.go", 4, "first"}, {"a.go", 5, "++ looks like a header"}, {"a.go", 11, "replaced"}}
	if !slices.Equal(lines, want) {
		t.Errorf("lines = %v, want %v", lines, want)
	}
	if _, err := ParseDiff("+++ b/a.go\n@@ -1 +1,2 @@\n+only one\n"); err == nil {
		t.Error("a truncated hunk passed")
	}
}

// TestParseDiffOddPaths: git ends a header path with a space by a tab and
// writes a path with a quote or a control character as a C string.
func TestParseDiffOddPaths(t *testing.T) {
	diff := strings.Join([]string{
		"+++ b/a b.txt\t",
		"@@ -0,0 +1 @@",
		"+x",
		`+++ "b/q\"t.txt"`,
		"@@ -0,0 +1 @@",
		"+y",
		`+++ "b/tab\tname.txt"`,
		"@@ -0,0 +1 @@",
		"+z",
		"",
	}, "\n")
	lines, err := ParseDiff(diff)
	if err != nil {
		t.Fatal(err)
	}
	want := []Line{{"a b.txt", 1, "x"}, {`q"t.txt`, 1, "y"}, {"tab\tname.txt", 1, "z"}}
	if !slices.Equal(lines, want) {
		t.Errorf("lines = %+v, want %+v", lines, want)
	}
	if _, err := ParseDiff("+++ \"b/broken\n"); err == nil {
		t.Error("a malformed quoted path passed")
	}
}

func TestCorpusExcludesOwnModules(t *testing.T) {
	root := t.TempDir()
	goroot, mod, cache := filepath.Join(root, "go"), filepath.Join(root, "mod"), filepath.Join(root, "cache")
	write(t, filepath.Join(goroot, "VERSION"), "go1.99\ntime x\n")
	write(t, filepath.Join(goroot, "src", "fmt", "print.go"), "package fmt\n\nfunc StdlibPrinter() {}\n")
	write(t, filepath.Join(mod, "example.com", "lib@v1.0.0", "lib.go"), "package lib\n\nfunc CommonHelper() { snake_CaseWord() }\n")
	write(t, filepath.Join(mod, "example.com", "!someone", "own@v1.0.0", "own.go"), "package own\n\nfunc LeakedName() {}\n")
	write(t, filepath.Join(mod, "cache", "download", "x.go"), "package x\n\nfunc CachedOnly() {}\n")
	t.Setenv("GOROOT", goroot)
	t.Setenv("GOMODCACHE", mod)
	var log strings.Builder
	c, err := LoadCorpus(cache, []string{"example.com/Someone/"}, &log)
	if err != nil {
		t.Fatal(err)
	}
	for word, want := range map[string]bool{"StdlibPrinter": true, "CommonHelper": true, "CaseWord": true, "LeakedName": false, "CachedOnly": false} {
		if has(c, word) != want {
			t.Errorf("Has(%s) = %v, want %v", word, !want, want)
		}
	}
	// No index yet is no index that cannot be read.
	if !strings.Contains(log.String(), "2 public Go modules") || strings.Contains(log.String(), "cannot be read") {
		t.Errorf("log: %q", log.String())
	}
	// A second load reads only what is new.
	write(t, filepath.Join(mod, "example.com", "next@v1.0.0", "next.go"), "package next\n\nfunc NewcomerName() {}\n")
	log.Reset()
	if c, err = LoadCorpus(cache, []string{"example.com/Someone/"}, &log); err != nil {
		t.Fatal(err)
	}
	if !has(c, "NewcomerName") || !has(c, "CommonHelper") || !strings.Contains(log.String(), "1 public Go modules") {
		t.Errorf("incremental load: %q", log.String())
	}
}

// TestParseDiffMoves: a line the change removes elsewhere is moved, not
// added, once for each removal.
func TestParseDiffMoves(t *testing.T) {
	diff := strings.Join([]string{
		"diff --git a/old/x.go b/old/x.go",
		"--- a/old/x.go",
		"+++ /dev/null",
		"@@ -1,4 +0,0 @@",
		"-moved a",
		"--- moved b",
		"-twice",
		"-moved c",
		"diff --git a/new/x.go b/new/x.go",
		"--- /dev/null",
		"+++ b/new/x.go",
		"@@ -0,0 +1,5 @@",
		"+moved a",
		"+-- moved b",
		"+twice",
		"+twice",
		"+fresh",
		"diff --git a/y.go b/y.go",
		"--- a/y.go",
		"+++ b/y.go",
		"@@ -2 +2 @@",
		"-moved c",
		"+moved c, changed",
		"",
	}, "\n")
	lines, err := ParseDiff(diff)
	if err != nil {
		t.Fatal(err)
	}
	want := []Line{{"new/x.go", 4, "twice"}, {"new/x.go", 5, "fresh"}, {"y.go", 2, "moved c, changed"}}
	if !slices.Equal(lines, want) {
		t.Errorf("lines = %v, want %v", lines, want)
	}
}

// has reports whether the corpus holds word in any case.
func has(c *Corpus, word string) bool {
	if c.foldedData != nil {
		return c.containsFolded(word)
	}
	return c.containsFolded(word)
}

// A repository's own variables and constants are its vocabulary, alone or in
// groups, several to a line too; a private project's names stay its
// functions, methods and types.
func TestOwnDeclarationsTakeVariablesAndConstants(t *testing.T) {
	src := "package p\n\n" +
		"var LedgerCursor = 1\n" +
		"const MaxSettleTries, MinSettleTries = 3, 1\n" +
		"var (\n" +
		"\tconnectProbe = func() error {\n" +
		"\t\treturn nil\n" +
		"\t}\n" +
		"\t// a comment\n" +
		"\tretryEvery, retryLimit int\n" +
		")\n" +
		"const (\n" +
		"\tKindAlpha Kind = iota\n" +
		"\tKindBeta\n" +
		")\n" +
		"func SettleAll() {}\n" +
		"type Ledger struct {\n\tOpenCursor int\n}\n" +
		"func local() {\n\tvar insideFunc = 1\n\t_ = insideFunc\n}\n"
	got := map[string]bool{}
	for _, n := range ownDeclarations(src) {
		got[n] = true
	}
	for _, want := range []string{"LedgerCursor", "MaxSettleTries", "MinSettleTries", "connectProbe",
		"retryEvery", "retryLimit", "KindAlpha", "KindBeta", "SettleAll", "Ledger", "local"} {
		if !got[want] {
			t.Errorf("own declarations miss %s: %v", want, got)
		}
	}
	for _, not := range []string{"OpenCursor", "insideFunc", "return", "a"} {
		if got[not] {
			t.Errorf("own declarations take %s, which is not a top-level name: %v", not, got)
		}
	}
	for _, n := range declarations(src) {
		if n == "LedgerCursor" || n == "connectProbe" || n == "KindAlpha" {
			t.Errorf("private names take the variable or constant %s", n)
		}
	}
}

// A group a hunk opens and an unchanged line closes ends with the hunk: a
// local name in a later hunk of the same file is not the repository's own.
func TestOwnNamesReadEachHunkAlone(t *testing.T) {
	lines := []Line{
		{Path: "a.go", No: 5, Text: ")"},
		{Path: "a.go", No: 6, Text: ""},
		{Path: "a.go", No: 7, Text: "var ("},
		{Path: "a.go", No: 14, Text: "\tSettleInvoice := 2"},
		{Path: "b.go", No: 1, Text: "var ("},
		{Path: "c.go", No: 2, Text: "\tRebookTransfer = 1"},
		{Path: "d.go", No: 3, Text: "var ("},
		{Path: "d.go", No: 4, Text: "\tconnectLedger = 1"},
		{Path: "d.go", No: 5, Text: ")"},
	}
	own, err := ownNames(nil, "", lines)
	if err != nil {
		t.Fatal(err)
	}
	for _, not := range []string{"SettleInvoice", "RebookTransfer"} {
		if own[not] {
			t.Errorf("%s from a later hunk or another file is taken as own: %v", not, own)
		}
	}
	if !own["connectLedger"] {
		t.Errorf("a group within one hunk is not read: %v", own)
	}
}
