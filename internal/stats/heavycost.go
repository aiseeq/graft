package stats

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/aiseeq/graft/v2/internal/atomicfile"
)

// What a heavy run took, in core seconds, is kept to order the queue by
// load.order: cost. It never decides whether the machine takes a task.

const (
	costStepRuns    = 10
	costProfileRuns = 30
	// costStepMin runs of a command tell its cost; before them the runs of
	// its profile do.
	costStepMin = 2
	// UnknownCoreS is the cost of a command without any runs behind it.
	UnknownCoreS = 60
	// idleCores is what a run that mostly waits counts as: it holds its
	// place on the machine all the same.
	idleCores = 0.3
	// costTextRunes of a command tell it from the others of its profile.
	costTextRunes = 120
)

// CostKey names a heavy command for its cost: its profile, and a digest of its
// text without hashes and numbers, "" for a task, which its profile names.
type CostKey struct {
	Profile, Step string
	// Sent marks a step another machine sent: it is a part of the task its
	// profile names, and tells nothing of the cost of the whole.
	Sent bool
}

var (
	costHash   = regexp.MustCompile(`\b[0-9a-f]{7,}\b`)
	costNumber = regexp.MustCompile(`[0-9]+`)
)

// NewCostKey is the key of the command argv of profile.
func NewCostKey(profile string, argv []string) CostKey {
	if len(argv) == 0 {
		return CostKey{Profile: profile}
	}
	text := costNumber.ReplaceAllString(costHash.ReplaceAllString(strings.Join(argv, " "), "H"), "N")
	if runes := []rune(text); len(runes) > costTextRunes {
		text = string(runes[:costTextRunes])
	}
	sum := sha256.Sum256([]byte(text))
	return CostKey{Profile: profile, Step: hex.EncodeToString(sum[:8])}
}

// costKeyMax bounds a key another machine sends.
const costKeyMax = 200

// String is the key as ParseCostKey reads it.
func (k CostKey) String() string { return k.Step + ":" + k.Profile }

// ParseCostKey reads the key another graft sent; a damaged one is not a key.
func ParseCostKey(s string) (CostKey, bool) {
	step, profile, ok := strings.Cut(s, ":")
	if !ok || profile == "" || len(s) > costKeyMax || !utf8.ValidString(s) || strings.ContainsFunc(s, func(r rune) bool { return r < ' ' }) {
		return CostKey{}, false
	}
	return CostKey{Profile: profile, Step: step}, true
}

// CostForecast is what a run is expected to take, and by what: "step" for the
// runs of the command, "profile" for those of its profile, "none" without any.
type CostForecast struct {
	CoreS float64
	By    string
}

func (k CostKey) path(statsPath, step string) string {
	kind := "cost"
	if k.Sent && step == "" {
		kind = "cost-sent"
	}
	return HeavyHistoryPath(statsPath, kind, k.Profile+"\x00"+step)
}

// ForecastCost expects of the next run of k the mean of its last runs. The
// mean, not the median: one text covers short runs and long ones, and the long
// ones are what the queue pays for.
func ForecastCost(statsPath string, k CostKey) (CostForecast, error) {
	if k.Step != "" {
		runs, err := readCosts(k.path(statsPath, k.Step))
		if err != nil {
			return CostForecast{CoreS: UnknownCoreS, By: "none"}, err
		}
		if len(runs) >= costStepMin {
			return CostForecast{CoreS: mean(runs), By: "step"}, nil
		}
	}
	runs, err := readCosts(k.path(statsPath, ""))
	if err != nil || len(runs) == 0 {
		return CostForecast{CoreS: UnknownCoreS, By: "none"}, err
	}
	return CostForecast{CoreS: mean(runs), By: "profile"}, nil
}

// CoreS is the cost of a run that took ownS seconds after its admission and
// cpuS of CPU.
func CoreS(ownS, cpuS float64) float64 { return max(cpuS, ownS*idleCores) }

// AddCost keeps the cost of an ended run of k. Two runs that end at once may
// lose one of the two: a mean of the last runs does not need every one.
func AddCost(statsPath string, k CostKey, coreS float64) error {
	err := addCost(k.path(statsPath, ""), coreS, costProfileRuns)
	if k.Step != "" {
		err = errors.Join(err, addCost(k.path(statsPath, k.Step), coreS, costStepRuns))
	}
	return err
}

func addCost(path string, coreS float64, keep int) error {
	runs, err := readCosts(path)
	if err != nil {
		return err
	}
	runs = append(runs, coreS)
	runs = runs[max(0, len(runs)-keep):]
	data, err := json.Marshal(runs)
	if err != nil {
		return fmt.Errorf("encoding the cost of a heavy run: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("creating the cost history: %w", err)
	}
	if err := atomicfile.Write(path, data, 0o600); err != nil {
		return fmt.Errorf("writing the cost of a heavy run: %w", err)
	}
	return nil
}

// readCosts gives no runs for a file that is not there or is damaged: the next
// ended run writes it anew.
func readCosts(path string) ([]float64, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the cost history: %w", err)
	}
	var runs []float64
	if json.Unmarshal(data, &runs) != nil {
		return nil, nil
	}
	return runs, nil
}

// mean is zero for no values.
func mean(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	var sum float64
	for _, v := range values {
		sum += v
	}
	return sum / float64(len(values))
}
