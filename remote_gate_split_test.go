package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSplitGateSendsTheGoTestOfAnyTaskButRemoteFalse: a split gate sends the
// go test of a task whatever it says of remote: and heavy:, and keeps only
// that of a task with remote: false here.
func TestSplitGateSendsTheGoTestOfAnyTaskButRemoteFalse(t *testing.T) {
	t.Parallel()
	kinds := map[string]string{
		"Heavy": "    heavy: true\n",
		"Plain": "",
		"Kept":  "    heavy: true\n    remote: false\n",
	}
	gate, tasks := "", ""
	for name, task := range kinds {
		gate += "  - task: local-" + strings.ToLower(name) + "\n"
		tasks += "  local-" + strings.ToLower(name) + ":\n" + task + "    run: [[go, test, -run, Local" + name + ", ./...]]\n"
	}
	f, state := userRemoteRepo(t, "")
	f.write(".graft.yaml", strings.Replace(splitGateConfig, "  - task: script\n", gate+"  - task: script\n", 1)+tasks)
	loaded(t, state)
	out := runUntilMachineWait(t, f, state, "gate")
	calls := callsOf(t, state)
	const keptHere = "the task has remote: false"
	foundHere := map[string]string{}
	for _, rec := range readStats(t, filepath.Join(state, "cache", "graft", "stats.jsonl")) {
		if rec.Kind == "step" && strings.HasPrefix(rec.Task, "local-") {
			foundHere[rec.Task] = rec.Host + "|" + rec.Here
		}
	}
	for name, want := range map[string]string{"Heavy": "pc|", "Plain": "pc|", "Kept": "|" + keptHere} {
		if sent := strings.Contains(calls, "go test -run Local"+name+" ./..."); sent != (want == "pc|") {
			t.Errorf("the go test of local-%s went to pc: %v, want %v: %q\n%s", strings.ToLower(name), sent, !sent, calls, out)
		}
		if got := foundHere["local-"+strings.ToLower(name)]; got != want {
			t.Errorf("local-%s ran at %q, want %q", strings.ToLower(name), got, want)
		}
	}
	if strings.Contains(out, keptHere) {
		t.Errorf("the reason of a step kept by remote: false leaked to output:\n%s", out)
	}
	if !strings.Contains(calls, "go test -count=1 ./...") {
		t.Errorf("the remote: true task's go test did not go to pc: %q\n%s", calls, out)
	}
}

// TestSplitGateRecordsWhyGofmtStays: a gate splits for its built-in vet, and
// its gofmt says in the stats why it ran here.
func TestSplitGateRecordsWhyGofmtStays(t *testing.T) {
	t.Parallel()
	f, state := userRemoteRepo(t, "")
	f.write(".graft.yaml", strings.Replace(splitGateConfig, "    remote: true\n", "", 1))
	loaded(t, state)
	out := runUntilMachineWait(t, f, state, "gate")
	calls := callsOf(t, state)
	if !strings.Contains(calls, "go vet ./...") || !strings.Contains(out, "the rest waits for this machine") {
		t.Errorf("the built-in go vet did not go to pc: %q\n%s", calls, out)
	}
	if !strings.Contains(out, "starting after") {
		t.Errorf("the gate did not wait for this machine:\n%s", out)
	}
	foundFmtHere := false
	for _, rec := range readStats(t, filepath.Join(state, "cache", "graft", "stats.jsonl")) {
		if rec.Kind == "step" && rec.Step == "gofmt -l" {
			foundFmtHere = strings.HasPrefix(rec.Here, "gofmt is a light local gate check: ")
		}
	}
	if !foundFmtHere {
		t.Errorf("gofmt step stats lack its local reason:\n%s", out)
	}
}

// TestSplitGateWithoutEligibleStepsWaitsWhole keeps a gate together when it
// has no built-in Go checks and no remote: true task checks.
func TestSplitGateWithoutEligibleStepsWaitsWhole(t *testing.T) {
	f, state := userRemoteRepo(t, "")
	f.write(".graft.yaml", "schema: 1\nversion: {mode: none}\ngo_vet: {enabled: false, reason: checks disabled in this test}\n"+
		"gate: [{task: script}]\ntasks:\n  script:\n    run: [[sh, -c, 'echo here >> out']]\n")
	loaded(t, state)
	out := runUntilMachineWait(t, f, state, "gate")
	if calls := callsOf(t, state); calls != "" {
		t.Errorf("a gate without eligible steps went to pc: %q\n%s", calls, out)
	}
	if strings.Contains(out, "the rest waits for this machine") || !strings.Contains(out, "starting after") {
		t.Errorf("the gate did not wait here as a whole:\n%s", out)
	}
}

// TestSplitGateStepsGetTheirThreads: a gate that splits places each step
// first, so a step here gets this machine's threads as GOMAXPROCS over the
// environment's, and one on the host the host's. Neither keeps inherited -p.
func TestSplitGateStepsGetTheirThreads(t *testing.T) {
	t.Parallel()
	f, state := userRemoteRepo(t, "")
	payload := observeRemotePayload(t, state, "go")
	f.write(".graft.yaml", strings.Replace(splitGateConfig, "gate:\n",
		"go_fmt: {enabled: false, reason: the test has no go files to format}\ngate:\n  - [sh, -c, 'echo first procs=$GOMAXPROCS flags=$GOFLAGS threads=$GRAFT_THREADS >> out']\n", 1))
	f.env = append(f.env, "GOMAXPROCS=1", "GOFLAGS=-p=1")
	loaded(t, state)
	out := runUntilMachineWait(t, f, state, "gate")
	calls := readFile(t, payload)
	for _, want := range []string{
		"GOFLAGS=-modcacherw=false GRAFT_THREADS=8 GOMAXPROCS=8 go vet ./...",
		"GOFLAGS=-modcacherw=false GRAFT_THREADS=8 GOMAXPROCS=8 go test -count=1 ./...",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("run got %q, want %q\n%s", calls, want, out)
		}
	}
	if got := f.read("out"); !strings.Contains(got, "first procs=6 flags=-modcacherw=false threads=6\n") {
		t.Errorf("the step here saw %q\n%s", got, out)
	}
}

func TestSplitGateSendsRemoteVouchedShellStep(t *testing.T) {
	t.Parallel()
	f, state := userRemoteRepo(t, "")
	hostDir := filepath.Join(state, "pc-work")
	writeFile(t, filepath.Join(hostDir, "placeholder"), "")
	writeFile(t, filepath.Join(state, "run.sh"), `echo "$*" >> "`+filepath.Join(state, "calls")+`"
cd "`+hostDir+`" || exit 1
exec "$@"
`)
	f.write("cmd/tool/main.go", "package main\nfunc main() {}\n")
	installDir := filepath.Join(state, "installed")
	f.write(".graft.yaml", "schema: 1\nversion: {mode: none}\n"+
		"go_vet: {enabled: false, reason: disabled in this test}\ngo_fix: {enabled: false}\ngo_fmt: {enabled: false, reason: disabled in this test}\n"+
		"gate: [{sh: 'echo direct > direct-output'}, {task: single}, {task: unit}, {task: light}, {task: plain}, {task: installer}]\ntasks:\n"+
		"  build-tool:\n    run: [[go, build, -o, bin/tool, ./cmd/tool]]\n"+
		"  single:\n    heavy: true\n    remote: true\n    run: [{sh: 'echo host > single-output'}]\n"+
		"  unit:\n    heavy: true\n    remote: true\n    run:\n"+"      - {sh: 'printf local > generated'}\n"+"      - {sh: 'test \"$(cat generated)\" = local && echo consumed > consumed'}\n"+
		"  light:\n    remote: true\n    run:\n"+"      - {sh: 'echo light > light-file'}\n"+"      - {sh: 'test \"$(cat light-file)\" = light'}\n"+
		"  plain:\n    heavy: true\n    run: [{sh: 'test -e generated && echo local > local-output'}]\n"+
		"  installer:\n    heavy: true\n    remote: true\n    run: [{install: bin/tool, to: "+yamlQuote(installDir)+"}]\n")
	f.mustPlainCommit("split gate placement fixture")
	f.mustGraft("build-tool")
	loaded(t, state)
	out := runUntilMachineWait(t, f, state, "gate")
	calls := callsOf(t, state)
	if !strings.Contains(calls, "echo host > single-output") {
		t.Errorf("one-step remote shell did not run on pc: calls=%q\n%s", calls, out)
	}
	if got := readFile(t, filepath.Join(hostDir, "single-output")); got != "host\n" {
		t.Errorf("the host did not create the single-step output: %q\n%s", got, out)
	}
	if got := f.read("consumed"); got != "consumed\n" {
		t.Errorf("two-step shell task did not keep its file local: %q\n%s", got, out)
	}
	if got := f.read("local-output"); got != "local\n" {
		t.Errorf("task without remote: true did not run locally: %q\n%s", got, out)
	}
	if _, err := os.Stat(filepath.Join(installDir, "tool")); err != nil {
		t.Errorf("remote: true install step was not performed locally: %v\n%s", err, out)
	}
	const localReason = "remote_heavy.run names no {root}, so graft cannot see what the step writes on the host"
	const directReason = "only built-in go vet and go fix -diff steps can use user remote_heavy"
	const installReason = "install steps run on this machine"
	const mixedReason = "a split gate sends a step of a remote: true task only when it is the whole task"
	for _, line := range []string{"graft: gate: " + directReason, "graft: plain: " + localReason, "graft: unit: " + mixedReason, "graft: light: " + mixedReason, "graft: installer: " + installReason} {
		if strings.Count(out, line) != 1 {
			t.Errorf("expected one reason line %q:\n%s", line, out)
		}
	}
	unitSteps, singleHost, localStep, directStep, installTask, lightHere := 0, false, false, false, false, false
	for _, rec := range readStats(t, filepath.Join(state, "cache", "graft", "stats.jsonl")) {
		switch {
		case rec.Kind == "step" && rec.Task == "unit":
			unitSteps++
			if rec.Host != "" || rec.Here != mixedReason {
				t.Errorf("multi-step task step placement = host %q here %q, want local with reason: %+v", rec.Host, rec.Here, rec)
			}
		case rec.Kind == "step" && rec.Task == "single":
			singleHost = rec.Host == "pc"
		case rec.Kind == "step" && rec.Task == "light":
			lightHere = rec.Host == "" && rec.Here == mixedReason
		case rec.Kind == "step" && rec.Task == "plain" && strings.Contains(rec.Step, "local-output"):
			localStep = rec.Host == "" && rec.Here == localReason
		case rec.Kind == "step" && rec.Task == "gate" && strings.Contains(rec.Step, "direct-output"):
			directStep = rec.Host == "" && rec.Here == directReason
		case rec.Kind == "task" && rec.Task == "installer":
			installTask = rec.Host == "" && rec.Here == installReason
		}
	}
	if unitSteps != 2 {
		t.Errorf("multi-step task has %d steps, want 2\n%s", unitSteps, out)
	}
	if !singleHost {
		t.Errorf("single-step remote task has no host record:\n%s", out)
	}
	if !localStep {
		t.Errorf("task without remote: true has no exact local here reason:\n%s", out)
	}
	if !directStep {
		t.Errorf("direct gate step has no exact local here reason:\n%s", out)
	}
	if !installTask {
		t.Errorf("install task was not recorded here with its reason:\n%s", out)
	}
	if !lightHere {
		t.Errorf("non-heavy remote task step has no exact here reason:\n%s", out)
	}
}

func TestSplitGateReportsNestedRemoteTaskReason(t *testing.T) {
	t.Parallel()
	f, state := userRemoteRepo(t, "")
	f.write(".graft.yaml", strings.Replace(splitGateConfig,
		"gate:\n  - task: unit\n", "gate:\n  - task: parent\n  - task: unit\n", 1)+
		"  parent:\n    heavy: true\n    remote: true\n    run: [{task: child}]\n"+
		"  child:\n    run: [{sh: 'echo child > child-output'}]\n")
	loaded(t, state)
	out := runUntilMachineWait(t, f, state, "gate")
	const want = "graft: parent: a split gate sends a step of a remote: true task only when it is the whole task"
	var parentLines []string
	for line := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(line, "graft: parent: ") && line != "graft: parent: task child" {
			parentLines = append(parentLines, line)
		}
	}
	if len(parentLines) != 1 || parentLines[0] != want {
		t.Errorf("parent reason lines = %q, want exactly [%q]:\n%s", parentLines, want, out)
	}
	if got := f.read("child-output"); got != "child\n" {
		t.Errorf("nested child did not run locally: %q\n%s", got, out)
	}
}

func TestSplitGateRemoteGoCheckWithInstallStillGoesToHost(t *testing.T) {
	t.Parallel()
	f, state := userRemoteRepo(t, "")
	f.write("cmd/tool/main.go", "package main\nfunc main() {}\n")
	installDir := filepath.Join(state, "installed")
	f.write(".graft.yaml", "schema: 1\nversion: {mode: none}\n"+
		"go_vet: {enabled: false, reason: disabled in this test}\ngo_fix: {enabled: false}\ngo_fmt: {enabled: false, reason: disabled in this test}\n"+
		"gate: [{task: unit}]\ntasks:\n"+
		"  build-tool:\n    run: [[go, build, -o, bin/tool, ./cmd/tool]]\n"+
		"  unit:\n    heavy: true\n    remote: true\n    run:\n"+"      - [go, test, -count=1, ./...]\n"+"      - install: bin/tool\n        to: "+yamlQuote(installDir)+"\n")
	f.mustPlainCommit("remote go check with install fixture")
	f.mustGraft("build-tool")
	loaded(t, state)
	out := runUntilMachineWait(t, f, state, "gate")
	if !strings.Contains(callsOf(t, state), "go test -count=1 ./...") {
		t.Fatalf("go test did not go to pc with a later install step:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(installDir, "tool")); err != nil {
		t.Fatalf("install step did not remain local: %v\n%s", err, out)
	}
	goOnHost, installHere := false, false
	for _, rec := range readStats(t, filepath.Join(state, "cache", "graft", "stats.jsonl")) {
		if rec.Kind == "step" && rec.Task == "unit" && strings.HasPrefix(rec.Step, "go test") {
			goOnHost = rec.Host == "pc"
		}
		if rec.Kind == "task" && rec.Task == "unit" {
			installHere = rec.Host == "" && rec.Here == "install steps run on this machine"
		}
	}
	if !goOnHost || !installHere {
		t.Errorf("go/install placement: go on host=%v, install here=%v\n%s", goOnHost, installHere, out)
	}
}
