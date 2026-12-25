// Package testreport reads the machine-readable reports test runners print,
// prints what a person would have seen without them and returns the results
// of every test for the stats.
package testreport

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/testnotice"
)

// GoTest reads a go test -json stream written to it. It prints what plain
// go test prints: package lines, build errors, benchmark results and the
// output of failing tests, or, verbose, every line of output. Lines that are
// not events pass through as they are. Unlike plain go test it names the
// skipped tests with their reasons under their package, and counts them all
// at the end: a test skipped for want of a file or a service looks green
// otherwise.
type GoTest struct {
	out     io.Writer
	verbose bool
	// workerPCOutput marks are meaningful only for streams sent to remote pc.
	workerPCOutput bool
	partial        []byte
	pkgs           map[string]*goPackage
	order          []string
	runs           []stats.PackageRun
	checks         []stats.PackageRun
	events         int
	runAlts        []runAlternative
	// runSkip is the -skip of the command line the -run check read.
	runSkip string
	// skipped and skippedPkgs count the skipped tests and their packages.
	skipped, skippedPkgs int
	err                  error
	incomplete           bool
	// cached: a package came from the cache, its skips are of another run.
	cached         bool
	truncated      bool
	truncatedBytes string
}

// workerPCTruncationPrefix starts worker pc's capPCOutput stdout marker
// (llmark/tool/cmd/worker/pc.go): it keeps the head and tail around this line.
const workerPCTruncationPrefix = "[вывод обрезан: пропущено "

var workerPCTruncation = regexp.MustCompile(`^` + regexp.QuoteMeta(workerPCTruncationPrefix) + `([0-9]+) байт из [0-9]+, предел [0-9]+ байт\]$`)

type runAlternative struct {
	name  string
	re    *regexp.Regexp
	match bool
}

type goPackage struct {
	started bool
	tests   map[string]*goTest
	// seen are the tests in the order they first appeared.
	seen    []string
	results []stats.TestResult
	leaves  []stats.TestResult
	parents map[string]bool
	// failedUnder are the tests with a failed subtest: their own failure is
	// that one's.
	failedUnder map[string]bool
	// ranUnder are the tests with a subtest that was not skipped: it stands
	// for them.
	ranUnder map[string]bool
	// skipped are the skipped tests, subtests included, as they ended.
	skipped []stats.TestResult
	build   []string
	output  []string
	cached  bool
	noTests bool
}

type goTest struct {
	// lines are its output so far, the framing of -v left out: shown when
	// it fails, its reason when skipped, and kept when a wait notice is shown.
	lines []string
	done  bool
	// failed is set once the test failed: output that comes after its
	// result (a panic's stack) is still shown.
	failed            bool
	printedWaitNotice bool
}

// event is a line of go test -json (cmd/test2json).
type event struct {
	Action      string
	Package     string
	ImportPath  string
	Test        string
	Output      string
	Elapsed     float64
	FailedBuild string
}

// NewGoTest prints to out; verbose prints every line of output, as go test
// -v does.
func NewGoTest(out io.Writer, verbose bool) *GoTest {
	return &GoTest{out: out, verbose: verbose, pkgs: map[string]*goPackage{}}
}

// NewRemoteGoTest reads a go test stream returned by worker pc, whose stdout
// may carry capPCOutput's truncation marker.
func NewRemoteGoTest(out io.Writer, verbose bool) *GoTest {
	g := NewGoTest(out, verbose)
	g.workerPCOutput = true
	return g
}

// HasRun says whether a go test command line sets -run: only then is the
// GOFLAGS the check also reads worth asking go for.
func HasRun(words []string) bool {
	for _, word := range words {
		name, _, _ := strings.Cut(strings.TrimLeft(word, "-"), "=")
		if strings.HasPrefix(word, "-") && strings.TrimPrefix(name, "test.") == "run" {
			return true
		}
	}
	return false
}

// CheckRunWords checks each top-level -run alternative against tests that
// emitted a run event. Invalid expressions are left for go test to report.
func (g *GoTest) CheckRunWords(words []string) {
	value, skip, ok := goTestRun(words)
	if !ok || !simpleRunPattern(value) {
		return
	}
	g.runSkip = skip
	alternatives, valid := splitRunPatternAlternatives(value)
	if !valid || len(alternatives) == 0 {
		return
	}
	for _, alternative := range alternatives {
		parts, valid := splitRunPattern(alternative, '/')
		if !valid || len(parts) == 0 {
			return
		}
		part := parts[0]
		re, valid := compileRunRegexp(part)
		if !valid || re.MatchString("") {
			continue
		}
		g.runAlts = append(g.runAlts, runAlternative{name: part, re: re})
	}
}

func simpleRunPattern(pattern string) bool {
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			strings.ContainsRune("_-.^$*+?()|/{}", rune(c)) {
			continue
		}
		return false
	}
	return true
}

func compileRunRegexp(pattern string) (*regexp.Regexp, bool) {
	re, err := regexp.Compile(pattern)
	return re, err == nil
}

// goTestFlags are the go test flags whose meaning the -run check knows: true
// takes a value, false is a switch. A word that is neither one of them nor a
// package path leaves the run unchecked: -args, --, -v=false (no run events),
// -n, -list, -bench, -fuzz and any flag that changes what runs or what the
// stream shows. -skip is known: a test it removes emits no run event, so a name
// it took is reported like a mistyped one, with the -skip in the message.
var goTestFlags = map[string]bool{
	"run": true, "skip": true, "count": true, "p": true, "timeout": true, "tags": true,
	"parallel": true, "cpu": true, "shuffle": true, "coverprofile": true,
	"covermode": true, "coverpkg": true, "vet": true, "mod": true,
	"ldflags": true, "gcflags": true,
	"json": false, "short": false, "race": false, "v": false, "failfast": false,
	"trimpath": false, "cover": false, "modcacherw": false,
}

// goTestRun is the -run and -skip values a go test command line applies, false
// when it has no -run or holds a word the check does not know (see
// goTestFlags). words may start with go test.
func goTestRun(words []string) (value, skip string, found bool) {
	if len(words) >= 2 && words[0] == "go" && words[1] == "test" {
		words = words[2:]
	}
	// The packages are one run of words: a path after flags that follow
	// them is an argument of the test binary, and so is every word after it.
	packages, afterPackages := false, false
	for i := 0; i < len(words); i++ {
		word := words[i]
		if !strings.HasPrefix(word, "-") {
			if !goPackagePath(word) || afterPackages {
				return "", "", false
			}
			packages = true
			continue
		}
		afterPackages = packages
		name := strings.TrimPrefix(strings.TrimPrefix(word, "-"), "-")
		name = strings.TrimPrefix(name, "test.")
		name, inline, hasValue := strings.Cut(name, "=")
		takesValue, known := goTestFlags[name]
		switch {
		case !known:
			return "", "", false
		case !takesValue:
			if hasValue && !keepsRunEvents(name, inline) {
				return "", "", false
			}
			continue
		case !hasValue:
			if i+1 >= len(words) {
				return "", "", false
			}
			i++
			inline = words[i]
		}
		switch name {
		case "run":
			value, found = inline, true
		case "skip":
			skip = inline
		case "count":
			// -count=0 runs nothing; a count that is not a number fails
			// go test itself, which then names it.
			if !atLeastOne(inline) {
				return "", "", false
			}
		}
	}
	return value, skip, found
}

// keepsRunEvents says whether a go test with the switch at value still shows
// its run events. Off is go's default for every switch of goTestFlags. Only
// -json and -v change the stream with it: no run events, nothing to check.
// go test itself fails on another value.
func keepsRunEvents(name, value string) bool {
	on, valid := switchValues[value]
	return valid && (on || name != "json" && name != "v")
}

// switchValues are the booleans go's flag package reads.
var switchValues = map[string]bool{
	"1": true, "t": true, "T": true, "true": true, "TRUE": true, "True": true,
	"0": false, "f": false, "F": false, "false": false, "FALSE": false, "False": false,
}

// atLeastOne says whether value is decimal digits of a number of at least 1;
// the other forms flag takes (0x10, +1, 1_000) leave the step unchecked.
func atLeastOne(value string) bool {
	digits := strings.TrimLeft(value, "0")
	return digits != "" && strings.Trim(digits, "0123456789") == ""
}

// goPackagePath says whether word names packages the way a go test command
// line does: a relative path or pattern, or an import path with a slash.
func goPackagePath(word string) bool {
	return word == "." || strings.HasPrefix(word, "./") || strings.HasPrefix(word, "../") || strings.Contains(word, "/")
}

// splitRunPattern follows testing's split at separators outside regexp groups.
func splitRunPattern(pattern string, separator byte) ([]string, bool) {
	var parts []string
	start, depth := 0, 0
	inClass, escaped := false, false
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		if inClass {
			if c == ']' {
				inClass = false
			}
			continue
		}
		switch c {
		case '[':
			inClass = true
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				return nil, false
			}
		default:
			if c == separator && depth == 0 {
				parts = append(parts, pattern[start:i])
				start = i + 1
			}
		}
	}
	if escaped || inClass || depth != 0 {
		return nil, false
	}
	return append(parts, pattern[start:]), true
}

func splitRunPatternAlternatives(pattern string) ([]string, bool) {
	return splitRunPattern(pattern, '|')
}

// Write takes the stream in pieces of any size.
func (g *GoTest) Write(p []byte) (int, error) {
	g.partial = append(g.partial, p...)
	for {
		i := bytes.IndexByte(g.partial, '\n')
		if i < 0 {
			break
		}
		g.line(g.partial[:i+1])
		g.partial = g.partial[i+1:]
	}
	if g.err != nil {
		return 0, g.err
	}
	return len(p), nil
}

// Events is how many events the stream held.
func (g *GoTest) Events() int { return g.events }

// Complete reports after Close whether the stream accounts for every test.
// A real failure ends a run. A failure inferred at EOF does not.
func (g *GoTest) Complete() bool {
	return len(g.order) > 0 && !g.incomplete && !g.truncated && g.err == nil
}

// SkippedTests returns the skipped tests and subtests after Close.
// A nil map means the report is unusable. Within a valid map, nil marks a
// package with no test results (including a package skip), an empty slice
// means tests ran without skips. The timing journal omits empty packages.
func (g *GoTest) SkippedTests() map[string][]string {
	if !g.Complete() || g.cached || len(g.runs) != len(g.checks) {
		return nil
	}
	skips := make(map[string][]string, len(g.order))
	for _, name := range g.order {
		skips[name] = nil
	}
	for i := range g.runs {
		pkg := &g.runs[i]
		if pkg.Result != stats.ResultPass {
			return nil
		}
		if skips[pkg.Package] == nil {
			skips[pkg.Package] = []string{}
		}
		for _, test := range pkg.Tests {
			if test.Result == stats.ResultSkip {
				skips[pkg.Package] = append(skips[pkg.Package], test.Name)
			}
		}
	}
	return skips
}

// TruncatedBytes reports whether worker pc marked this stream as truncated
// and, when present, the number of omitted bytes as printed in its marker.
func (g *GoTest) TruncatedBytes() (string, bool) { return g.truncatedBytes, g.truncated }

// Close reads what is left of the stream and returns the package runs, the
// cached ones left out: they did not run. A package the stream left
// unfinished, its process killed, counts as failed.
func (g *GoTest) Close() ([]stats.PackageRun, error) {
	if len(g.partial) > 0 {
		g.line(append(g.partial, '\n'))
		g.partial = nil
	}
	if g.truncated {
		return nil, g.err
	}
	for _, name := range g.order {
		if g.pkgs[name] != nil {
			g.incomplete = true
			g.finish(name, event{Action: stats.ResultFail})
		}
	}
	if g.skipped > 0 {
		g.print(fmt.Sprintf("skipped %s in %s\n", plural(g.skipped, "test"), plural(g.skippedPkgs, "package")))
	}
	return g.runs, g.err
}

// CheckRuns returns the tests for run records after Close: the leaves, and a
// test that failed though none of its subtests did. Unlike the
// timing journal, these include cached packages. An empty passing package
// denotes a cache hit without replayed test events.
func (g *GoTest) CheckRuns() []stats.PackageRun {
	if g.truncated {
		return nil
	}
	return g.checks
}

// Reason returns the failed packages and tests in the order their events ended.
func (g *GoTest) Reason() string { return FailureReason(g.runs) }

// FailureReason is the reason of a step from its runs: each failed test, or
// the run's own reason when none of its tests has one, in the runs' order.
func FailureReason(runs []stats.PackageRun) string {
	var reasons []string
	for i := range runs {
		run := &runs[i]
		failedTest := false
		for _, test := range run.Tests {
			if test.Result == stats.ResultFail && test.Reason != "" {
				reasons = append(reasons, run.Package+" "+test.Name+": "+test.Reason)
				failedTest = true
			}
		}
		if !failedTest && run.Reason != "" {
			reasons = append(reasons, run.Package+": "+run.Reason)
		}
	}
	return stats.LimitReason(strings.Join(reasons, "\n"))
}

// MissingRunNames returns the original spellings of alternatives without a
// matching top-level run event.
func (g *GoTest) MissingRunNames() []string {
	if g.events == 0 {
		return nil
	}
	for i := range g.runs {
		run := &g.runs[i]
		if run.Result == stats.ResultFail || run.Result == stats.ResultBuildFail {
			return nil
		}
	}
	var missing []string
	for _, alt := range g.runAlts {
		if !alt.match {
			missing = append(missing, alt.name)
		}
	}
	return missing
}

// MissingRunMessage says which -run alternatives no package ran, naming the
// step's -skip, which may be what took them; empty when none is missing.
func (g *GoTest) MissingRunMessage() string {
	missing := g.MissingRunNames()
	if len(missing) == 0 {
		return ""
	}
	message := "-run names " + strings.Join(missing, ", ") + ", which no package ran"
	if g.runSkip != "" {
		message += " (the step has -skip " + g.runSkip + ")"
	}
	return message
}

func (g *GoTest) print(s string) {
	if g.err == nil && s != "" {
		_, g.err = io.WriteString(g.out, s)
	}
}

func (g *GoTest) line(raw []byte) {
	line := strings.TrimSuffix(string(raw), "\n")
	line = strings.TrimSuffix(line, "\r")
	if g.workerPCOutput {
		if match := workerPCTruncation.FindStringSubmatch(line); match != nil {
			g.truncated = true
			g.truncatedBytes = match[1]
			g.print(string(raw))
			return
		}
	}
	if g.truncated {
		g.lineTruncated(raw)
		return
	}
	var e event
	if raw[0] != '{' {
		g.print(string(raw))
		return
	}
	if json.Unmarshal(raw, &e) != nil || e.Action == "" {
		g.incomplete = true
		g.print(string(raw))
		return
	}
	g.events++
	g.lineEvent(e)
}

func (g *GoTest) lineTruncated(raw []byte) {
	// Keep useful test output after the cut, but don't derive package or
	// test results from the incomplete tail.
	var e event
	if raw[0] == '{' && json.Unmarshal(raw, &e) == nil && e.Action != "" {
		if e.Action == "output" || e.Action == "build-output" {
			g.print(e.Output)
		}
		return
	}
	g.print(string(raw))
}

func (g *GoTest) lineEvent(e event) {
	if e.Action == "build-output" {
		pkgName := e.Package
		if pkgName == "" {
			pkgName, _, _ = strings.Cut(e.ImportPath, " [")
		}
		if pkgName != "" {
			g.pkg(pkgName).build = append(g.pkg(pkgName).build, e.Output)
		}
		g.print(e.Output)
		return
	}
	if e.Package == "" {
		if e.Action != "build-fail" {
			g.incomplete = true
		}
		return // build-fail: the package's own fail event follows
	}
	pkg := g.pkg(e.Package)
	if e.Test == "" {
		g.packageEvent(pkg, e)
		return
	}
	if e.Action == "run" && !strings.Contains(e.Test, "/") {
		for i := range g.runAlts {
			if g.runAlts[i].re.MatchString(e.Test) {
				g.runAlts[i].match = true
			}
		}
	}
	if prior := pkg.tests[e.Test]; e.Action == "run" && prior != nil && !prior.done {
		g.incomplete = true
	}
	t := pkg.test(e.Test)
	switch e.Action {
	case "run":
		*t = goTest{}
		delete(pkg.parents, e.Test)
		delete(pkg.failedUnder, e.Test)
		delete(pkg.ranUnder, e.Test)
	case "output":
		g.testOutput(e.Test, t, e.Output)
	case stats.ResultPass, stats.ResultFail, stats.ResultSkip:
		g.result(pkg, e.Test, e.Elapsed, e.Action)
	}
}

// packageEvent takes an event of a package itself, not of a test of it.
func (g *GoTest) packageEvent(pkg *goPackage, e event) {
	switch e.Action {
	case "start":
		if pkg.started {
			g.incomplete = true
		}
		pkg.started = true
	case "output":
		g.packageOutput(pkg, e.Output)
	case stats.ResultPass, stats.ResultFail, stats.ResultSkip:
		g.finish(e.Package, e)
	}
}

func (g *GoTest) pkg(name string) *goPackage {
	pkg := g.pkgs[name]
	if pkg == nil {
		pkg = &goPackage{tests: map[string]*goTest{}, parents: map[string]bool{}, failedUnder: map[string]bool{}, ranUnder: map[string]bool{}}
		g.pkgs[name] = pkg
		g.order = append(g.order, name)
	}
	return pkg
}

func (pkg *goPackage) test(name string) *goTest {
	t := pkg.tests[name]
	if t == nil {
		t = &goTest{}
		pkg.tests[name] = t
		pkg.seen = append(pkg.seen, name)
	}
	markParents(pkg.parents, name)
	return t
}

// markParents marks every test name can be a subtest of: a subtest name can
// itself contain slashes.
func markParents(marks map[string]bool, name string) {
	for i, c := range name {
		if c == '/' {
			marks[name[:i]] = true
		}
	}
}

func (g *GoTest) packageOutput(pkg *goPackage, out string) {
	pkg.output = append(pkg.output, out)
	if strings.HasPrefix(out, "ok") && strings.Contains(out, "(cached)") {
		pkg.cached, g.cached = true, true
		pkg.noTests = pkg.noTests || strings.Contains(out, "[no tests to run]")
	}
	if out == "testing: warning: no tests to run\n" {
		pkg.noTests = true
	}
	if !g.verbose && (out == "PASS\n" || out == "testing: warning: no tests to run\n") {
		return // plain go test does not print them
	}
	g.print(out)
}

func (g *GoTest) testOutput(name string, t *goTest, out string) {
	bench := strings.HasPrefix(name, "Benchmark")
	if g.verbose {
		g.print(out)
	}
	switch {
	case t.done:
		if t.failed && !g.verbose {
			g.print(out)
		}
	case strings.HasPrefix(out, "=== "), bench && out == name+"\n":
		// The framing of -v, which plain go test does not print.
	case bench:
		// A benchmark has no result event: its lines are its results.
		if !g.verbose {
			g.print(out)
		}
	default:
		t.lines = append(t.lines, out)
		if !g.verbose && strings.Contains(out, testnotice.Marker) {
			g.print(out)
			t.printedWaitNotice = true
		}
	}
}

// result ends a test: a failed one shows its output, a skipped one keeps its
// reason. Every top-level test is kept, and the subtests that failed or were
// skipped, whose names tell which case of a table broke or did not run.
func (g *GoTest) result(pkg *goPackage, name string, elapsed float64, result string) {
	t := pkg.test(name)
	t.done, t.failed = true, result == stats.ResultFail
	if t.failed && !g.verbose {
		if t.printedWaitNotice {
			var remaining []string
			for _, line := range t.lines {
				if !strings.Contains(line, testnotice.Marker) {
					remaining = append(remaining, line)
				}
			}
			g.print(strings.Join(remaining, ""))
		} else {
			g.print(strings.Join(t.lines, ""))
		}
	}
	res := stats.TestResult{Name: name, WallS: round(elapsed), Result: result}
	if t.failed {
		res.Reason = testReason(t.lines)
	}
	if result == stats.ResultSkip {
		res.Reason = skipReason(t.lines)
		pkg.skipped = append(pkg.skipped, res)
	}
	t.lines = nil
	if t.failed {
		markParents(pkg.failedUnder, name)
	}
	if result != stats.ResultSkip {
		markParents(pkg.ranUnder, name)
	}
	if !pkg.parents[name] || t.failed && !pkg.failedUnder[name] {
		pkg.leaves = append(pkg.leaves, res)
	} else if result == stats.ResultPass && !pkg.ranUnder[name] {
		leaf := res
		leaf.SubtestsSkipped = true
		pkg.leaves = append(pkg.leaves, leaf)
	}
	if !strings.Contains(name, "/") || t.failed || result == stats.ResultSkip {
		pkg.results = append(pkg.results, res)
	}
}

// testReason returns the output produced by a failed test, without go test
// framing lines.
func testReason(output []string) string {
	var lines []string
	for _, line := range output {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "=== RUN") || strings.HasPrefix(trimmed, "--- FAIL") ||
			strings.HasPrefix(trimmed, "=== PAUSE") || strings.HasPrefix(trimmed, "=== CONT") {
			continue
		}
		lines = append(lines, line)
	}
	return stats.LimitReason(strings.Join(lines, ""))
}

// skipReason is the message of t.Skip, one line: the last log entry the
// test printed before its --- SKIP line ("    file.go:86: text" and its
// continuation lines), else its last line. go test -json gives a test the
// stderr of tests running beside it, before and after that line, and its
// own earlier t.Log too: those are not the reason. Empty when it printed
// nothing (t.SkipNow).
func skipReason(output []string) string {
	var lines []string
	for l := range strings.SplitSeq(strings.Join(output, ""), "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "--- SKIP: ") {
			break
		}
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	end := len(lines)
	for i := end - 1; i >= 0; i-- {
		if logEntry.MatchString(lines[i]) {
			var reason []string
			for j := i; j < end && (j == i || strings.HasPrefix(lines[j], "        ")); j++ {
				reason = append(reason, strings.TrimSpace(lines[j]))
			}
			return strings.Join(reason, "; ")
		}
	}
	if end == 0 {
		return ""
	}
	return strings.TrimSpace(lines[end-1])
}

// logEntry is the first line of a t.Log, t.Skip or t.Error message as go
// test prints it: four spaces, then the file and line.
var logEntry = regexp.MustCompile(`^    [^ \t]+\.go:\d+: `)

// printSkipped names the skipped tests of a package under its line.
func (g *GoTest) printSkipped(name string, skipped []stats.TestResult) {
	if len(skipped) == 0 {
		return
	}
	g.skipped += len(skipped)
	g.skippedPkgs++
	var b strings.Builder
	fmt.Fprintf(&b, "skipped %s in %s:\n", plural(len(skipped), "test"), name)
	for _, s := range skipped {
		reason := s.Reason
		if reason == "" {
			reason = "no reason given"
		}
		fmt.Fprintf(&b, "    %s: %s\n", s.Name, reason)
	}
	g.print(b.String())
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}

// failUnfinished infers the failures of the tests a panic or a timeout left
// without a result.
func (g *GoTest) failUnfinished(pkg *goPackage, result string) {
	var unfinished []string
	for _, test := range pkg.seen {
		if pkg.tests[test].done {
			continue
		}
		g.incomplete = true
		if result != stats.ResultPass && !strings.HasPrefix(test, "Benchmark") {
			unfinished = append(unfinished, test)
			markParents(pkg.failedUnder, test)
		}
	}
	for _, test := range unfinished {
		g.result(pkg, test, 0, stats.ResultFail)
	}
}

// finish closes a package on its result event.
func (g *GoTest) finish(name string, e event) {
	pkg := g.pkgs[name]
	delete(g.pkgs, name)
	run := newRun(name, e.Action, e.Elapsed)
	if e.FailedBuild != "" {
		run.Result = stats.ResultBuildFail
	}
	g.failUnfinished(pkg, run.Result)
	run.Tests = pkg.results
	if run.Result == stats.ResultBuildFail {
		build := pkg.build
		if len(build) == 0 {
			build = pkg.output
		}
		run.Reason = stats.LimitReason(strings.Join(build, ""))
	} else if run.Result == stats.ResultFail {
		hasFailedTest := false
		for _, test := range pkg.results {
			if test.Result == stats.ResultFail {
				hasFailedTest = true
				break
			}
		}
		if !hasFailedTest {
			run.Reason = packageReason(pkg.output)
		}
	}
	g.printSkipped(name, pkg.skipped)
	if run.Result == stats.ResultSkip {
		return
	}
	if run.Result == stats.ResultPass && len(pkg.leaves) == 0 && (!pkg.cached || pkg.noTests) {
		return
	}
	if !pkg.cached && (run.Result != stats.ResultPass || len(run.Tests) > 0) {
		g.runs = append(g.runs, run)
	}
	run.Tests = pkg.leaves
	run.Cached = pkg.cached
	g.checks = append(g.checks, run)
}

func packageReason(output []string) string {
	var lines []string
	for _, line := range output {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "FAIL") || strings.HasPrefix(trimmed, "ok\t") || strings.HasPrefix(trimmed, "ok  ") {
			continue
		}
		lines = append(lines, line)
	}
	return stats.LimitReason(strings.Join(lines, ""))
}

func round(s float64) float64 { return math.Round(s*1000) / 1000 }

// newRun is a package run finished now; the runner fills where it ran.
func newRun(pkg, result string, wallS float64) stats.PackageRun {
	return stats.PackageRun{Time: time.Now(), Package: pkg, Result: result, WallS: round(wallS)}
}
