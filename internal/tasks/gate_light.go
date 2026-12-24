package tasks

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/aiseeq/graft/v2/internal/stats"
)

// A split gate runs its built-in gofmt and lex here without waiting for this
// machine while what they read is bounded, since the wait is minutes and the
// check seconds: over two days of 12.2026, 61 of the 130 split gates that
// waited for the machine waited only for them, 341 s by median, while gofmt
// took 2.15 and lex 0.77 CPU seconds by mean. Over a bound the step waits
// for the machine as before.
const (
	// lightGoFmtBytes bounds the Go source a light gofmt reads: gofmt takes
	// some 0.25 CPU seconds a MB (7.3 MB in 1.7 s, 18.2 MB in 4.2 s by
	// median), so 20 MiB is about 5 s of one thread, and up to some 15 s
	// when it is all data literals.
	lightGoFmtBytes = 20 << 20
	// lightGoFmtFileBytes bounds one file of it: gofmt holds some 50 bytes a
	// byte of a file of data literals, 931 MiB for one of 20 MiB and 113 MiB
	// for the same in 20 files.
	lightGoFmtFileBytes = 1 << 20
	// lightLexCodices bounds the codices a light lex checks: one took 0.2 to
	// 2.2 CPU seconds over 505 runs, whatever the outputs under the tree.
	lightLexCodices = 2
)

// goFmtLight is why the gofmt of modules is light, "" over lightGoFmtBytes
// or with a file over lightGoFmtFileBytes.
func (r *Runner) goFmtLight(ctx context.Context, modules []string) (string, error) {
	files, err := r.goFmtSources(ctx, modules)
	if err != nil {
		return "", err
	}
	var size, largest int64
	for _, file := range files {
		info, err := os.Stat(filepath.Join(r.Root, filepath.FromSlash(file)))
		if errors.Is(err, os.ErrNotExist) {
			continue // gofmt skips it too
		}
		if err != nil {
			return "", fmt.Errorf("sizing Go file %s: %w", file, err)
		}
		size += info.Size()
		largest = max(largest, info.Size())
	}
	return goFmtLightReason(size, largest), nil
}

// goFmtLightReason is why gofmt over size bytes of Go, largest of them in
// one file, is light, "" when it is not.
func goFmtLightReason(size, largest int64) string {
	if size > lightGoFmtBytes || largest > lightGoFmtFileBytes {
		return ""
	}
	return fmt.Sprintf("gofmt is a light local gate check: %.1f MiB of Go, at most %d MiB without waiting for this machine",
		float64(size)/(1<<20), lightGoFmtBytes>>20)
}

// lexLightReason is why lex over codices is light, "" when it is not.
func lexLightReason(codices int) string {
	if codices > lightLexCodices {
		return ""
	}
	noun := "codices"
	if codices == 1 {
		noun = "codex"
	}
	return fmt.Sprintf("lex is a light local gate check: %d %s, at most %d without waiting for this machine", codices, noun, lightLexCodices)
}

// localGateCheckHere is why the built-in check of source that is not light
// stays here, "" for another step.
func localGateCheckHere(source string) string {
	switch source {
	case GoFmtSource:
		return "gofmt is a local gate check"
	case LexOutputsSource:
		return "lex is a local gate check"
	}
	return ""
}

// splitLight is why the built-in check gs of a split gate runs here without
// waiting for this machine, "" when it waits; the error of a check that
// cannot be sized, which waits.
func splitLight(ctx context.Context, gs *gateStep) (string, error) {
	if gs.light == nil {
		return "", nil
	}
	why, err := gs.light(ctx)
	if err != nil {
		return "", fmt.Errorf("%s not sized for a light check: %w", gs.step.Source, err)
	}
	return why, nil
}

// splitHere is why the built-in check gs of a split gate stays here: light,
// or the local check it is.
func splitHere(light string, gs *gateStep) string {
	return cmp.Or(light, localGateCheckHere(gs.step.Source))
}

// onlyLightChecks says whether the steps a split gate keeps here, named by
// localSteps, are all built-in checks of gate light as they stand now; each
// such check stands for one name. A check that cannot be sized is not light.
func (r *Runner) onlyLightChecks(ctx context.Context, gate []gateStep, localSteps []string) bool {
	if len(localSteps) == 0 {
		return false
	}
	left := slices.Clone(localSteps)
	for i := range gate {
		gs := &gate[i]
		if gs.light == nil {
			continue
		}
		if why, err := gs.light(ctx); err != nil || why == "" {
			continue
		}
		if at := slices.Index(left, stats.StepText(gs.step.Source)); at >= 0 {
			left = slices.Delete(left, at, at+1)
		}
	}
	return len(left) == 0
}
