package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/version"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

// gateToldMarker, the id of the group and the byte count of what a staticcheck
// told end its output in goCheckScript.
const gateToldMarker = "\x1egraft-gate-told:"

// staticcheckHostGoEnv is what goCheckScript tells of the host's Go: the
// fields of the pass key, and where paths outside the module lead.
const staticcheckHostGoEnv = "GOVERSION GOOS GOARCH CGO_ENABLED GOEXPERIMENT GOFLAGS GOROOT GOMODCACHE"

const whyStaticcheckMoved = "the changed lines are not those the gate began with"

func isBuiltinStaticcheck(s config.Step) bool {
	return len(s.Argv) == 0 && s.Shell == "" && s.Task == "" &&
		(s.Source == StaticcheckSource || strings.HasPrefix(s.Source, StaticcheckSource+" ("))
}

// staticcheckToSend reports whether gs is a staticcheck prepared for the host.
func (gs *gateStep) staticcheckToSend() bool { return gs.plan != nil && !gs.plan.skip }

// planStaticchecks prepares the staticcheck steps of a gate that sends its
// steps to the host first, before it waits for anything. Those for the host
// move next to the go checks, to go with them as one command. The built-in
// lex and gofmt checks, which run here, then move before them all: between
// two steps of the host they would use up the pause it lets a step continue
// after (load.continue.gap).
func (r *Runner) planStaticchecks(ctx context.Context, steps []gateStep) []gateStep {
	if !r.pcFirst() {
		return steps
	}
	var light, checks, send, rest []gateStep
	for i := range steps {
		gs := &steps[i]
		if isBuiltinStaticcheck(gs.step) {
			gs.plan, gs.here = r.planStaticcheckStep(ctx, gs)
		}
		switch {
		case gs.staticcheckToSend():
			send = append(send, *gs)
		case gs.builtin && builtinGateGoCheck(gs.step):
			checks = append(checks, *gs)
		default:
			rest = append(rest, *gs)
		}
	}
	if len(send) > 0 {
		// Only the lex and gofmt steps have a light form.
		kept := rest[:0]
		for i := range rest {
			if rest[i].light != nil {
				light = append(light, rest[i])
			} else {
				kept = append(kept, rest[i])
			}
		}
		rest = kept
	}
	return slices.Concat(light, checks, send, rest)
}

// planStaticcheckStep is the plan of gs, or why it runs here without one.
func (r *Runner) planStaticcheckStep(ctx context.Context, gs *gateStep) (*staticcheckPlan, string) {
	plan, err := r.planStaticcheck(ctx, gs.task.Dir, false)
	if err != nil {
		return nil, "staticcheck is not prepared: " + err.Error()
	}
	if plan.skip {
		return plan, ""
	}
	remote, why, err := r.gateStepPlacement(gs.step, gs.task, stats.GateTask, true)
	if err != nil {
		return nil, err.Error()
	}
	if !remote {
		return nil, why
	}
	return plan, ""
}

// splitStaticcheckHere sets why the staticcheck step gs of a split gate stays
// here, until done; free when it has nothing to check and needs no admission.
func (r *Runner) splitStaticcheckHere(ctx context.Context, gs *gateStep) (free bool, done func(), err error) {
	if !r.pcFirst() {
		return false, func() {}, nil
	}
	why := gs.here
	switch {
	case gs.plan != nil && gs.plan.skip:
		// A changed file since then is one to check.
		moved, err := r.staticcheckMoved(ctx, gs.plan)
		free = err == nil && !moved
		why = "no changed lines to check"
		if !free {
			why = whyStaticcheckMoved
		}
	case why == "":
		remote, stays, err := r.gateStepPlacement(gs.step, gs.task, stats.GateTask, true)
		if err != nil {
			return false, nil, err
		}
		why = stays
		if remote {
			why = r.remoteHeavy.Host + " path broken: " + r.remoteDown
		}
	}
	frame := r.frames[len(r.frames)-1]
	previous := frame.stepHere
	frame.stepHere = why
	return free, func() { frame.stepHere = previous }, nil
}

// staticcheckMoved reports whether the tree is no longer the one of the plan,
// so that its packages and lines, or the pass it would record, do not hold.
func (r *Runner) staticcheckMoved(ctx context.Context, plan *staticcheckPlan) (bool, error) {
	changed, err := r.changedLines(ctx)
	if err != nil {
		return false, err
	}
	if !reflect.DeepEqual(changed, plan.changed) {
		return true, nil
	}
	if !plan.record {
		return false, nil
	}
	version, _, _, err := r.staticcheckVersionState(ctx, plan.module)
	return version != plan.version, err
}

// passKey splits the plan's version into the tool's and its pass key.
func (p *staticcheckPlan) passKey() (string, staticcheckPassKey, error) {
	version, fingerprint, _ := strings.Cut(p.version, "\npass:")
	var key staticcheckPassKey
	if err := json.Unmarshal([]byte(fingerprint), &key); err != nil {
		return "", key, fmt.Errorf("decoding the staticcheck pass key: %w", err)
	}
	return version, key, nil
}

// hostWords are the tool's version and the words of goCheckScript's pair.
func (p *staticcheckPlan) hostWords() (string, []string, error) {
	tool, key, err := p.passKey()
	lang := strings.ReplaceAll(goLanguage(key.GoVersion), " ", "_")
	return tool, append([]string{"staticcheck", lang}, staticcheckPackageArgs(p.selected)...), err
}

// goLanguage is the language version of a GOVERSION (go1.26 of go1.26.3),
// the whole of one that names none (devel). The host's Go need be the same
// only so far: the machines get their patch releases on different days.
func goLanguage(goVersion string) string {
	release, _, _ := strings.Cut(goVersion, " ")
	if lang := version.Lang(release); lang != "" {
		return lang
	}
	return goVersion
}

// hostTold is what the host told of one staticcheck.
type hostTold struct {
	data []byte
	// whole: the end came with the byte count of data.
	whole bool
}

// end takes the rest of the end marker's line; step is the group's marker.
func (t *hostTold) end(line, step string) {
	id := strings.TrimSuffix(strings.TrimPrefix(step, gateStepMarker), "\n")
	t.data = bytes.TrimSuffix(t.data, []byte("\n"))
	t.whole = line == id+" "+strconv.Itoa(len(t.data))
}

// staticcheckVerdict is the result of a staticcheck sent to the host: err
// fails the gate, why says what keeps the host's answer from being used.
type staticcheckVerdict struct {
	why string
	err error
}

// judgeStaticchecks gives each staticcheck of g, whose command ended with
// err, its verdict. It returns err when that is no staticcheck's.
func (r *Runner) judgeStaticchecks(ctx context.Context, g *goCheckGroup, err error) error {
	if ctx.Err() != nil || err != nil && (len(g.starts) == 0 || g.steps[g.last()].plan == nil) {
		return err
	}
	g.verdicts = make([]staticcheckVerdict, len(g.steps))
	for i := range g.steps {
		plan := g.steps[i].plan
		if plan == nil {
			continue
		}
		v := &g.verdicts[i]
		switch {
		case err != nil && i >= g.last():
			v.why = "it ended with " + err.Error()
		case i >= len(g.starts):
			v.why = "it did not tell of its start"
		case !g.told[i].whole:
			v.why = "its output is cut short"
		default:
			v.why, v.err = r.staticcheckFromHost(ctx, plan, g.told[i].data)
		}
		if v.why != "" {
			v.why = "staticcheck of " + r.remoteHeavy.Host + " not used: " + v.why
		}
	}
	return nil
}

// staticcheckNotRun gives every step of a group of staticchecks the verdict
// to run here when its command failed with err before it told of any, and no
// other fallback takes it.
func (r *Runner) staticcheckNotRun(ctx context.Context, g *goCheckGroup, err error) bool {
	if ctx.Err() != nil || len(g.starts) > 0 || g.steps[0].plan == nil ||
		r.remoteBrokenReason != "" || r.remoteBusyReason != "" || r.hostWrote.why != "" {
		return false
	}
	g.verdicts = make([]staticcheckVerdict, len(g.steps))
	for i := range g.verdicts {
		g.verdicts[i].why = "staticcheck of " + r.remoteHeavy.Host + " not used: it ended with " + err.Error()
	}
	return true
}

// staticcheckFromHost reads what the host told of the plan's staticcheck. It
// is used only whole: of this machine's tool, Go language and lines, with
// every path known here. why says what is amiss, and the step runs here; err is the
// finding.
func (r *Runner) staticcheckFromHost(ctx context.Context, plan *staticcheckPlan, told []byte) (why string, err error) {
	tool, key, err := plan.passKey()
	if err != nil {
		return err.Error(), nil
	}
	hostVersion, rest, _ := strings.Cut(string(told), "\n")
	if hostVersion != tool {
		return fmt.Sprintf("its version is %q, here %q", hostVersion, tool), nil
	}
	var env struct {
		staticcheckGoEnv
		GOROOT, GOMODCACHE string
	}
	dec := json.NewDecoder(strings.NewReader(rest))
	if err := dec.Decode(&env); err != nil {
		return fmt.Sprintf("its go env: %v", err), nil
	}
	hostKey, err := env.passKey()
	if err != nil {
		return err.Error(), nil
	}
	// The record of a pass keeps this machine's key, so the host's patch
	// release is no reason for another full pass.
	same := hostKey
	same.ConfigHash = key.ConfigHash
	if goLanguage(hostKey.GoVersion) == goLanguage(key.GoVersion) {
		same.GoVersion = key.GoVersion
	}
	if same != key {
		return fmt.Sprintf("its Go is %s, here %s", hostKey.goText(), key.goText()), nil
	}
	parsed, why := r.hostStaticcheckOutput(ctx, plan, rest[dec.InputOffset():], []string{env.GOROOT, env.GOMODCACHE})
	if why != "" {
		return why, nil
	}
	moved, err := r.staticcheckMoved(ctx, plan)
	if err != nil {
		return err.Error(), nil
	}
	if moved {
		return whyStaticcheckMoved, nil
	}
	if len(parsed.findings) > 0 {
		r.printStaticcheckFailure(parsed, false, "")
		return "", plan.recordPass(errStaticcheckFindings)
	}
	return "", plan.recordPass(nil)
}

// hostStaticcheckOutput parses the output of the host's staticcheck with its
// exit in the last line; external are the host's paths outside any module.
func (r *Runner) hostStaticcheckOutput(ctx context.Context, plan *staticcheckPlan, text string, external []string) (parsedStaticcheck, string) {
	at := strings.LastIndex(text, "\nexit ")
	if at < 0 {
		return parsedStaticcheck{}, "it did not tell its exit"
	}
	exit := text[at+len("\nexit "):]
	output := []byte(strings.TrimPrefix(text[:at], "\n"))
	parsed, untranslated, err := parseStaticcheckOutput(output, plan.module, r.Root, nil, plan.changed, external)
	if err == nil && untranslated {
		var files map[string]bool
		if files, err = r.staticcheckModuleFiles(ctx, plan.module); err == nil {
			parsed, untranslated, err = parseStaticcheckOutput(output, plan.module, r.Root, files, plan.changed, external)
		}
	}
	found := len(parsed.diagnosticLines) > 0
	switch {
	case err != nil:
		return parsed, fmt.Sprintf("it exited %s, %v", exit, err)
	case len(parsed.nonSA) > 0:
		return parsed, "it failed: " + parsed.nonSA[0]
	case exit != "0" && exit != "1" || (exit == "1") != found:
		return parsed, fmt.Sprintf("it exited %s with %d findings", exit, len(parsed.diagnosticLines))
	case untranslated:
		return parsed, "a path in its output is not a file here"
	}
	return parsed, ""
}

func (k *staticcheckPassKey) goText() string {
	text := fmt.Sprintf("%s %s/%s CGO_ENABLED=%s", k.GoVersion, k.GOOS, k.GOARCH, k.CGOEnabled)
	if k.GoExperiment != "" {
		text += " GOEXPERIMENT=" + k.GoExperiment
	}
	if k.BuildTags != "" {
		text += " -tags=" + strings.ReplaceAll(k.BuildTags, "\x00", ",")
	}
	return text
}

// finishStaticchecks fails the gate for the first finding of the host's
// staticchecks, and otherwise runs here those whose answer is not used.
func (r *Runner) finishStaticchecks(ctx context.Context, frame *frame, g *goCheckGroup) error {
	for i := range g.verdicts {
		if err := g.verdicts[i].err; err != nil {
			return gateStepFailure(&g.steps[i], g.steps[i].step.Source, err)
		}
	}
	for i := range g.verdicts {
		why, gs := g.verdicts[i].why, &g.steps[i]
		if why == "" {
			continue
		}
		fmt.Fprintf(r.Stderr, "graft: gate: %s: %s, running here\n", gs.step.Source, why)
		frame.placement = stepPlacement{}
		err := r.rerunStaticcheckHere(ctx, frame, why, gs, false)
		frame.stepHere = ""
		if err != nil {
			return gateStepFailure(gs, gs.step.Source, err)
		}
	}
	return nil
}

// rerunStaticcheckHere runs the staticcheck gs here from its start, admitted:
// the tree may have changed while the gate waited for the host.
func (r *Runner) rerunStaticcheckHere(ctx context.Context, frame *frame, why string, gs *gateStep, busy bool) error {
	here, key := frame.here, frame.hostWroteKey
	defer func() { frame.here, frame.hostWroteKey = here, key }()
	frame.hostWroteKey = r.hostWroteKey(gs.step, gs.task)
	return r.rerunHere(ctx, frame, why, gs.task, busy, func() error {
		return r.measureFunc(gs.step.Source, func() error { return gs.run(ctx) }, gs.builtinCost)
	})
}
