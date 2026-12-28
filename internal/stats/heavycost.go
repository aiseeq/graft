package stats

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aiseeq/akit/v2/atomicfile"
)

// What a heavy run took, in core seconds, is kept to order the queue by
// load.order: cost, and to tell the tasks too cheap to show in the load. It
// never decides whether the machine takes a task: its load does.

const (
	costStepRuns    = 10
	costProfileRuns = 30
	// costClassMin runs of a class of commands, or of any graft exec, tell
	// what the next one costs; one is enough of the command and of its form.
	costClassMin = 2
	// costFloor counts for a run that took less, down to nothing.
	costFloor = 0.1
	// UnknownCoreS is the cost of a command without any runs behind it.
	UnknownCoreS = 60
	// ForecastUnknown is the By of such a forecast.
	ForecastUnknown = "none"
	// ForecastPlaced is the By of what the choice of the machine expected, by
	// the runs of the host too.
	ForecastPlaced = "placed"
	// idleCores is what a run that mostly waits counts as: it holds its
	// place on the machine all the same.
	idleCores = 0.3
	// costTextRunes at each end of a command tell it from the others of its
	// profile: a wrapper with its script in the arguments begins alike whatever
	// it runs, and names that at the end.
	costTextRunes = 120
)

// CostKey names a heavy command for its cost: its profile, and a digest of its
// text without hashes and numbers, "" for a task, which its profile names.
type CostKey struct {
	Profile, Step string
	// Form and Class are digests of the kinds of a graft exec: the form of its
	// command in the repository, and its program with the subcommand in any.
	// They are "" for a task and the steps of one.
	Form, Class string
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
	return CostKey{Profile: profile, Step: costDigest(costText(strings.Join(argv, " ")))}
}

// OfExec is the key of a graft exec in repo, whose command has this class and
// form.
func (k CostKey) OfExec(repo, class, form string) CostKey {
	k.Form = costDigest(repo + "\x00" + costText(form))
	k.Class = costDigest(costText(class))
	return k
}

func costText(s string) string {
	s = costNumber.ReplaceAllString(costHash.ReplaceAllString(s, "H"), "N")
	if runes := []rune(s); len(runes) > 2*costTextRunes {
		s = string(runes[:costTextRunes]) + "…" + string(runes[len(runes)-costTextRunes:])
	}
	return s
}

func costDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

// costKeyMax bounds a key another machine sends.
const costKeyMax = 200

// String is the key as ParseCostKey reads it. The kinds go with the step, as
// "step.form.class": a graft that knows none takes all three for the digest of
// the step, and reads the profile as ever.
func (k CostKey) String() string {
	step := k.Step
	if k.Form != "" {
		step += "." + k.Form + "." + k.Class
	}
	return step + ":" + k.Profile
}

// ParseCostKey reads the key another graft sent, one that knows no kinds too;
// a damaged one is not a key.
func ParseCostKey(s string) (CostKey, bool) {
	step, profile, ok := strings.Cut(s, ":")
	if !ok || profile == "" || len(s) > costKeyMax || !utf8.ValidString(s) || strings.ContainsFunc(s, func(r rune) bool { return r < ' ' }) {
		return CostKey{}, false
	}
	parts := strings.Split(step, ".")
	switch {
	case len(parts) == 1:
		return CostKey{Profile: profile, Step: step}, true
	case len(parts) != 3 || slices.Contains(parts, ""):
		return CostKey{}, false
	}
	return CostKey{Profile: profile, Step: parts[0], Form: parts[1], Class: parts[2]}, true
}

// CostForecast is what a run is expected to take, and by whose runs: "step"
// for those of the command, "form" and "class" for those of its kinds, "exec"
// for those of any graft exec, "profile" for those of its profile,
// "placed" for those the choice of its machine went by, "none" without any.
type CostForecast struct {
	CoreS float64 `json:"core_s"`
	By    string  `json:"by"`
}

func (k CostKey) path(statsPath, step string) string {
	kind := "cost"
	if k.Sent && step == "" {
		kind = "cost-sent"
	}
	return HeavyHistoryPath(statsPath, kind, k.Profile+"\x00"+step)
}

// ForecastCost expects of the next run of k the geometric mean of the last runs
// of its command, or else of the nearest kind that has runs. Not the mean: one
// long run among short ones would send the next short ones to the end of the
// queue. Not the median: of two runs far apart it has to take one.
func ForecastCost(statsPath string, k CostKey) (CostForecast, error) {
	unknown := CostForecast{CoreS: UnknownCoreS, By: ForecastUnknown}
	if k.Step != "" {
		runs, err := readCosts(k.path(statsPath, k.Step))
		if err != nil {
			return unknown, err
		}
		if len(runs) > 0 {
			return CostForecast{CoreS: geometricMean(runs), By: "step"}, nil
		}
	}
	for _, kind := range k.kinds() {
		kinds, err := readCostKinds(costKindPath(statsPath, kind.key))
		if err != nil {
			return unknown, err
		}
		if runs := kinds[kind.key].Runs; len(runs) >= kind.least {
			return CostForecast{CoreS: geometricMean(runs), By: kind.by}, nil
		}
	}
	runs, err := readCosts(k.path(statsPath, ""))
	if err != nil || len(runs) == 0 {
		return unknown, err
	}
	return CostForecast{CoreS: geometricMean(runs), By: "profile"}, nil
}

// CoreS is the cost of a run that took ownS seconds after its admission and
// cpuS of CPU.
func CoreS(ownS, cpuS float64) float64 { return max(cpuS, ownS*idleCores) }

// AddCost keeps the cost of an ended run of k. Two runs that end at once may
// lose one of the two: the forecast does not need every one.
func AddCost(statsPath string, k CostKey, coreS float64) error {
	err := addCost(k.path(statsPath, ""), coreS, costProfileRuns)
	if k.Step != "" {
		err = errors.Join(err, addCost(k.path(statsPath, k.Step), coreS, costStepRuns))
	}
	for _, kind := range k.kinds() {
		err = errors.Join(err, addCostKind(costKindPath(statsPath, kind.key), kind.key, coreS, time.Now()))
	}
	return err
}

// costKind is a kind of commands: its key in the history, its name in a
// forecast, and the least runs that make one.
type costKind struct {
	key, by string
	least   int
}

// kinds are those of k, the nearest first; none for a task.
func (k CostKey) kinds() []costKind {
	if k.Form == "" {
		return nil
	}
	return []costKind{{costDigest("form\x00" + k.Form), "form", 1}, {costDigest("class\x00" + k.Class), "class", costClassMin}, {costDigest("exec"), "exec", costClassMin}}
}

// costKindRuns are the last runs of a kind and the time of the last one.
type costKindRuns struct {
	Last time.Time `json:"last"`
	Runs []float64 `json:"runs"`
}

// costKindPath is the file of a kind. Up to 256 files share the kinds among
// them: a file for each would be thousands, most of them of a form that ran
// once.
func costKindPath(statsPath, key string) string {
	return filepath.Join(filepath.Dir(statsPath), "heavy-history", "cost-kinds", key[:min(2, len(key))]+".jsonl")
}

// addCostKind drops the kinds of the file that ran last before the window: the
// sweep of old files never comes to a file in use.
func addCostKind(path, key string, coreS float64, now time.Time) error {
	kinds, err := readCostKinds(path)
	if err != nil {
		return err
	}
	maps.DeleteFunc(kinds, func(_ string, kind costKindRuns) bool { return kind.Last.Before(now.Add(-HeavyHistoryWindow)) })
	kinds[key] = costKindRuns{Last: now.UTC().Truncate(time.Second), Runs: lastCosts(kinds[key].Runs, coreS, costProfileRuns)}
	return writeCosts(path, kinds)
}

func readCostKinds(path string) (map[string]costKindRuns, error) {
	var kinds map[string]costKindRuns
	if err := readCostFile(path, &kinds); err != nil {
		return nil, err
	}
	if kinds == nil {
		kinds = map[string]costKindRuns{}
	}
	return kinds, nil
}

func addCost(path string, coreS float64, keep int) error {
	runs, err := readCosts(path)
	if err != nil {
		return err
	}
	return writeCosts(path, lastCosts(runs, coreS, keep))
}

func lastCosts(runs []float64, coreS float64, keep int) []float64 {
	runs = append(runs, coreS)
	return runs[max(0, len(runs)-keep):]
}

func writeCosts(path string, history any) error {
	data, err := json.Marshal(history)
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

func readCosts(path string) ([]float64, error) {
	var runs []float64
	err := readCostFile(path, &runs)
	return runs, err
}

// readCostFile leaves history empty for a file that is not there or is
// damaged: the next ended run writes it anew.
func readCostFile[T any](path string, history *T) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading the cost history: %w", err)
	}
	var read T
	if json.Unmarshal(data, &read) == nil {
		*history = read
	}
	return nil
}

// geometricMean of costs, to a thousandth: a history of equal runs gives their
// cost, not a neighbor of it. Without any the cost is unknown.
func geometricMean(costs []float64) float64 {
	if len(costs) == 0 {
		return UnknownCoreS
	}
	sum := 0.0
	for _, c := range costs {
		sum += math.Log(max(c, costFloor))
	}
	return math.Round(1000*math.Exp(sum/float64(len(costs)))) / 1000
}
