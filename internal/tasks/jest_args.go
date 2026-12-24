package tasks

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/aiseeq/graft/v2/internal/config"
)

const jestPassWithNoTests = "--passWithNoTests"

// jestArgs makes the paths among a user's arguments for jest select test
// files by their path inside root. jest matches a path argument, a regular
// expression, against the absolute path of a file: a word of the work tree's
// own name would select every test. An argument also selects the files whose
// path has it literally, as the brackets of app/[id] need. A path that
// selects nothing fails the run, whatever the step says of runs without tests.
func jestArgs(s config.Step, args []string, root string) []string {
	words := s.Argv
	if s.Shell != "" {
		words = strings.Fields(s.Shell)
	}
	// Inside a word of the step {args} takes one argument in the step's own
	// form; the two flags take files and not expressions.
	if !slices.Contains(words, config.ArgsPlaceholder) || slices.Contains(args, "--runTestsByPath") || slices.Contains(args, "--findRelatedTests") {
		return args
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil { //nolint:silent-error-handling // Jest itself reports a tree it cannot resolve.
		return args // jest itself reports a tree it cannot read
	}
	out := slices.Clone(args)
	paths := false
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "-") {
			switch {
			case slices.Contains(jestValueFlags, args[i]):
				i++
			case slices.Contains(jestListFlags, args[i]):
				for i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
					i++
				}
			}
			continue
		}
		path := args[i]
		for _, dir := range []string{root, real} {
			path = strings.TrimPrefix(path, dir+"/")
		}
		path = strings.TrimPrefix(path, "./")
		if literal := regexp.QuoteMeta(path); literal != path {
			path += "|" + literal
		}
		out[i] = "^" + regexp.QuoteMeta(real) + "/.*(?:" + path + ")"
		paths = true
	}
	if paths && !slices.ContainsFunc(args, func(arg string) bool { return strings.HasPrefix(arg, jestPassWithNoTests) }) {
		end := slices.Index(out, "--") // jest reads only paths after it
		if end < 0 {
			end = len(out)
		}
		out = slices.Insert(out, end, jestPassWithNoTests+"=false")
	}
	return out
}

// The flags of jest --help that take the next word, and those that take every
// word up to the next flag.
var (
	jestValueFlags = []string{
		"-c", "--cacheDirectory", "--changedSince", "--collectCoverageFrom", "--config", "--coverageDirectory",
		"--coverageProvider", "--coverageThreshold", "--env", "--filter", "--globals", "--globalSetup",
		"--globalTeardown", "--haste", "--maxConcurrency", "--maxWorkers", "--moduleNameMapper", "--notifyMode",
		"--openHandlesTimeout", "--outputFile", "--preset", "--prettierPath", "--resolver", "--rootDir",
		"--runner", "--seed", "--shard", "-t", "--testEnvironment", "--testEnvironmentOptions",
		"--testFailureExitCode", "--testNamePattern", "--testResultsProcessor", "--testRunner", "--testSequencer",
		"--testTimeout", "--transform", "-w",
	}
	jestListFlags = []string{
		"--coveragePathIgnorePatterns", "--coverageReporters", "--ignoreProjects", "--moduleDirectories",
		"--moduleFileExtensions", "--modulePathIgnorePatterns", "--modulePaths", "--projects", "--reporters",
		"--roots", "--selectProjects",
		"--setupFiles", "--setupFilesAfterEnv", // graft:leak-ok flags of jest
		"--snapshotSerializers",
		"--testMatch", "--testPathIgnorePatterns", "--testPathPattern", "--testPathPatterns", "--testRegex",
		"--transformIgnorePatterns", "--unmockedModulePathPatterns", "--watchPathIgnorePatterns",
	}
)
