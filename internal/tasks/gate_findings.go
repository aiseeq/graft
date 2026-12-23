package tasks

import (
	"os/exec"
	"strings"
	"sync"
)

// The first and the last line of what the gate says of rewrites gofmt and go
// fix would make. Such a finding does not fail the gate; the tools' own
// failures do.
const (
	goFmtFound = "graft: gofmt would change these files, the gate goes on:"
	goFmtHint  = "graft: run gofmt -w <files> and commit them"
	goFixFound = "graft: go fix has rewrites to make, the gate goes on:"
	goFixHint  = "graft: run go fix ./... in the module, again until go fix -diff ./... is empty (one pass leaves rewrites that overlap), and commit them; a //go:fix inline function left without calls is dead, delete it (glint unused-symbol)"
)

// goFixFunc is the shell function that runs go fix -diff, here and on
// remote_heavy's host. go fix exits 1 both with a diff and on a package that
// does not compile, so a finding is an exit 1 whose output is nothing but a
// diff and the go command's own notes, or go fix's note of the rewrites it
// skipped for overlapping, which may come without a diff; it exits 0.
const goFixFunc = `fix() {
  said=$("$@" 2>&1)
  code=$?
  skipped='fix: [0-9]+ of [0-9]+ fix(es)? skipped '
  if [ "$code" = 1 ] && printf '%s\n' "$said" | LC_ALL=C grep -Eq '^(--- |'"$skipped"')' &&
    ! printf '%s\n' "$said" | LC_ALL=C grep -Eqv '^([-+ @\]|diff |go: |# |'"$skipped"')'; then
    printf '%s\n' '` + goFixFound + `' "$said" '` + goFixHint + `'
    return 0
  fi
  [ -z "$said" ] || printf '%s\n' "$said" >&2
  return "$code"
}
`

// goFixCommand puts cmd, the gate's go fix -diff, under goFixFunc. A local
// one keeps the go command found for cmd, which one that was not found keeps
// failing to start.
func goFixCommand(cmd *exec.Cmd, local bool) {
	if cmd.Err != nil {
		return
	}
	words := cmd.Args
	if local {
		words = append([]string{cmd.Path}, words[1:]...)
	}
	cmd.Args = append([]string{"sh", "-c", goFixFunc + `fix "$@"`, "graft-go-fix"}, words...)
	cmd.Path, cmd.Err = exec.LookPath("sh")
}

// GateFindings is what the last gate said of gofmt's and go fix's rewrites,
// "" for none: a gate answered from its saved pass says it again.
func (r *Runner) GateFindings() string { return r.gateFindings }

func (r *Runner) addGateFinding(found string) {
	// A step the host ran in vain runs here again and finds the same.
	if !strings.Contains(r.gateFindings, found) {
		r.gateFindings += found
	}
}

// addGoFixFindings keeps the findings goFixFunc printed among said.
func (r *Runner) addGoFixFindings(said string) {
	for {
		_, rest, found := strings.Cut(said, goFixFound+"\n")
		if !found {
			return
		}
		diff, after, whole := strings.Cut(rest, goFixHint+"\n")
		if !whole {
			return
		}
		r.addGateFinding(goFixFound + "\n" + diff + goFixHint + "\n")
		said = after
	}
}

// keptOutput is all a step wrote to one of its streams.
type keptOutput struct {
	mu   sync.Mutex
	text strings.Builder
}

func (k *keptOutput) Write(p []byte) (int, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.text.Write(p)
}

func (k *keptOutput) String() string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.text.String()
}
