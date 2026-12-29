package tasks

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/gitx"
	"github.com/aiseeq/graft/v2/internal/stats"
)

// WhyHostWrote marks repeatable reasons a step cannot return its files.
const WhyHostWrote = "wrote files on the host: "

const WhyHostGit = "used git on the host: "

// WhyHostChangedHere starts the here reason of a step that changed files on
// the host which changed here too since they were sent: whether it left them
// as they were is not known. Not remembered: the next run tries the host.
const WhyHostChangedHere = "changed files on the host that changed here meanwhile: "

// WhyHostListCut starts the here reason of a step whose list of files changed
// on the host lost lines on the way: what it did to the others is not known.
// Not remembered either.
const WhyHostListCut = "its list of changed files did not come whole: "

// Rule 2 retries steps whose files can now be returned.
const hostWroteRule = 2

// hostGitRule changes when previously recorded Git lookups should be tried again.
const hostGitRule = 3

func rememberedHostReason(why string) bool {
	return strings.HasPrefix(why, WhyHostWrote) || strings.HasPrefix(why, WhyHostGit)
}

// hostWroteMarker starts each line the host wrapper adds to the step's
// stderr, one per file the step wrote; graft takes them out of the output.
const hostWroteMarker = "\x1egraft-host-wrote:"

// hostStateMark introduces one manifest entry (hostChange).
const hostStateMark = "="

// hostCountMark follows hostWroteMarker on the first line of the list: how
// many files it has, so that lines lost on the way do not pass for none.
const hostCountMark = "#"

const hostGitMarker = "\x1egraft-host-git:"

const hostGlintInputMarker = "\x1egraft-glint-input:"

// The host's own configuration is not part of the transferred tree. Check it
// inside the host environment, before glint starts, so a refusal is safe to
// execute here even when the worker had already started its wrapper. The
// arguments (glintUserInputs.hostArgs) say which configuration glint reads
// here: none, so there must be none on the host, or the one sent with
// WORKER_PC_TREES, which the host must have with the same SHA-256, and its
// tickets_dir, there as a directory or missing as here.
const hostGlintInputScript = `deny() { printf '\036graft-glint-input:%s\n' "$1" >&2; exit 1; }
want=$1 tickets=$2 mode=$3
shift 3
c=${XDG_CONFIG_HOME:-${HOME:+$HOME/.config}}
case "$c" in /*) ;; *) deny 'cannot locate host user configuration';; esac
f=$c/glint/config.yaml
case "$want" in
  none)
    if [ -e "$f" ] || [ -L "$f" ]; then deny 'glint user configuration on the host'; fi;;
  '!'*) deny "${want#!}";;
  *)
    [ -f "$f" ] || deny 'glint user configuration of this machine is not on the host'
    s=$(sha256sum < "$f") || deny 'cannot read glint user configuration on the host'
    [ "${s%% *}" = "$want" ] || deny 'glint user configuration on the host differs from this machine'
    case "$mode" in
      dir) [ -d "$tickets" ] || deny 'tickets_dir of glint user configuration is not on the host';;
      absent) if [ -e "$tickets" ] || [ -L "$tickets" ]; then deny 'tickets_dir of glint user configuration is on the host, not here'; fi;;
    esac;;
esac
case "${GOWORK:-}" in ''|auto|off) ;; *) deny 'GOWORK on the host';; esac
if [ -z "${GOWORK:-}" ] && [ "${GOENV:-}" != off ]; then
  e=${GOENV:-$c/go/env}
  if [ -e "$e" ] || [ -L "$e" ]; then
    [ -r "$e" ] || deny 'unreadable GOENV on the host'
    while IFS= read -r line || [ -n "$line" ]; do
      case "$line" in GOWORK=*)
        v=${line#GOWORK=}
        case "$v" in ''|auto|off) ;; *) deny 'GOWORK in host GOENV';; esac;;
      esac
    done < "$e"
  fi
fi
exec "$@"
`

// hostWroteShown is how many written files the wrapper names; it counts the
// rest.
const hostWroteShown = 20

// hostMemoryTailBytes bounds the newest journal tail read for host memory.
const hostMemoryTailBytes = 8 << 20

// Limit both the compressed transfer (one default run stream) and the
// number and total size of files read on each machine.
const (
	hostArchiveBytes = 4 << 20
	hostStateFiles   = 1000
	hostStateBytes   = 256 << 20
)

// hostSentTick is taken off the time a step is sent: the kernel stamps files
// with a clock that may be a tick behind.
const hostSentTick = 50 * time.Millisecond

// hostLineBreakNote is a line of its own in the list with a name that has a
// line break, whose pieces could pass for names of other files.
const hostLineBreakNote = "(a line break in a name)"

const hostTempScript = `g=$(TMPDIR=/tmp mktemp -d 2>/dev/null) || {
  g=$(TMPDIR="${GRAFT_HOST_TMPDIR:-}" mktemp -d) || { echo "graft: host: mktemp failed" >&2; exit 125; }
}
unset GRAFT_HOST_TMPDIR
trap 'rm -rf "$g"' EXIT HUP INT TERM
if [ "${GRAFT_TMPDIR_PASSED:-}" = yes ] && [ -n "${TMPDIR:-}" ] && [ ! -d "$TMPDIR" ]; then
  if [ -e "$TMPDIR" ]; then
    reason='is not a directory'
  else
    reason='does not exist'
  fi
  printf 'graft: remote TMPDIR unavailable: TMPDIR %s passed with --env %s on %s\n' "${TMPDIR:-}" "$reason" "${GRAFT_REMOTE_HOST:-the host}" >&2
  if [ "$0" = graft-host-wrote ]; then printf '\036graft-host-wrote:#0 %s\n' "$id" >&2; fi
  exit 123
fi
unset GRAFT_TMPDIR_PASSED GRAFT_REMOTE_HOST
g=$(CDPATH= cd -P -- "$g" && pwd -P) || exit 125
`

// hostGitSetupScript embeds host paths as shell literals so the stub keeps
// working when a command clears its environment or changes directory.
const hostGitSetupScript = `write_git_stub() {
  gitbin=$(command -v git 2>/dev/null)
  case "$gitbin" in
    /*|'') ;;
    *) gitbin="$(pwd -P)/$gitbin";;
  esac
  root=$(CDPATH= cd -P -- "$r" && pwd -P) || return 1
  gm=$g/git-markers
  : >"$gm" || return 1
  {
    printf '#!/bin/sh\n'
    shell_assignment gitbin "$gitbin"
    shell_assignment root "$root"
    shell_assignment markers "$gm"
    cat <<'GRAFT_GIT'
under_root() {
  case "$(realpath -m -- "$1")" in
    "$root"|"${root%/}"/*) return 0;;
  esac
  return 1
}

looks_in_tree() (
  git_dir=${GIT_DIR:-}
  work_tree=${GIT_WORK_TREE:-}
  CDPATH=
  # Git applies leading -C options in order. Repository paths are relative
  # to the resulting directory, and explicit options override the environment.
  while [ "$#" -gt 0 ]; do
    case "$1" in
      -C)
        [ "$#" -ge 2 ] || return 1
        case "$2" in
          '') ;;
          /*) cd -P -- "$2" || return 1;;
          *) cd -P -- "./$2" || return 1;;
        esac
        shift;;
      --git-dir=*) git_dir=${1#*=};;
      --work-tree=*) work_tree=${1#*=};;
      --git-dir|--work-tree|-c|--config-env|--namespace)
        [ "$#" -ge 2 ] || return 1
        case "$1" in
          --git-dir) git_dir=$2;;
          --work-tree) work_tree=$2;;
        esac
        shift;;
      --|[!-]*) break;;
    esac
    shift
  done
  if [ -n "$git_dir" ]; then
    { under_root "$git_dir"; } || { [ -n "$work_tree" ] && under_root "$work_tree"; }
  else
    under_root . || { [ -n "$work_tree" ] && under_root "$work_tree"; }
  fi
)

if [ -z "$gitbin" ]; then echo 'git: command not found' >&2; exit 127; fi
e=$markers.stderr.$$
"$gitbin" "$@" 2>"$e"
c=$?
if [ "$c" -eq 128 ] && grep -Fq 'not a git repository' "$e" &&
   ! { [ "$#" -eq 2 ] && [ "$1" = rev-parse ] && [ "$2" = --local-env-vars ]; } &&
   looks_in_tree "$@"; then
  printf '\036graft-host-git:%s\n' "$*" >>"$markers"
fi
cat "$e" >&2
rm -f "$e"
exit "$c"
GRAFT_GIT
  } >"$g/git" || return 1
  chmod +x "$g/git"
}

shell_assignment() {
  case "$2" in
    *"'"*) printf "%s='" "$1"; printf '%s' "$2" | sed "s/'/'\\\\''/g"; printf "'\n";;
    *) printf "%s='%s'\n" "$1" "$2";;
  esac
}

if [ "$detect_git" = yes ]; then
  write_git_stub || { echo "graft: host: git wrapper failed" >&2; exit 125; }
  export PATH=$g:$PATH
fi
`

// hostWrapScript compares names, types and modes and uses ctime for file
// writes, including copies preserving mtime. Sleep across a clock tick.
var hostWrapScript = `r=$1; detect_git=$2; ignore_git_index=$3; id=$4; link_n=$5; shift 5
` + hostTempScript + hostGitSetupScript + hostPayloadScript + `
escape_find_pattern() {
  case "$1" in
    *[][\\*?]*) printf '%s' "$1" | sed 's/[][\\*?]/\\&/g';;
    *) printf '%s' "$1";;
  esac
}
nl='
'
m=$g/stamp
l=$m.l; b=$m.b; a=$m.a; o=$m.o; x=$m.x; y=$m.y; e=$m.e
pg=$(escape_find_pattern "$g")
: >"$l"; : >"$b"; : >"$a"; : >"$o"; : >"$x"; : >"$y"; : >"$e"
root=$(CDPATH= cd -P -- "$r" && pwd -P) || exit 125
r=$root
git_indexes=$g/git-indexes
link_roots=$g/link-roots
: >"$link_roots" || exit 125
while [ "$link_n" -gt 0 ]; do
  printf '%s\n' "$1" >>"$link_roots" || exit 125
  shift; link_n=$((link_n - 1))
done
: >"$git_indexes" || exit 125
ge=$m.ge
: >"$ge" || exit 125
git_failed=
if [ "$ignore_git_index" = yes ]; then
  if find "$root" -name .git -print >"$x" 2>"$ge"; then
    while IFS= read -r dotgit; do
      git_dir=
      if [ -d "$dotgit" ]; then
        git_dir=$(realpath -m -- "$dotgit" 2>>"$ge") || { git_failed="find git"; break; }
      elif [ -f "$dotgit" ]; then
        IFS= read -r git_file <"$dotgit" || git_file=
        case "$git_file" in
          'gitdir: '*)
            git_dir=${git_file#gitdir: }
            case "$git_dir" in
              /*) ;;
              *) git_dir=$(dirname -- "$dotgit")/$git_dir;;
            esac
            git_dir=$(realpath -m -- "$git_dir" 2>>"$ge") || { git_failed="find git"; break; };;
        esac
      fi
      case "$git_dir" in
        "$root"|"${root%/}"/*)
          printf '%s\n' "$(escape_find_pattern "$git_dir/index")" "$(escape_find_pattern "$git_dir/index.lock")" >>"$git_indexes";;
      esac
    done <"$x"
  else
    git_failed="find git"
  fi
fi
# A separate NUL list keeps line breaks out of the line-based diff.
find_tree() {
  set -- \( -path "$pg" -o -name __pycache__ -o -name .pytest_cache -o -name .mypy_cache -o -name .ruff_cache -o -path '*/node_modules/.cache'
  while IFS= read -r git_index; do
    [ -n "$git_index" ] || continue
    set -- "$@" -o -path "$git_index"
  done <"$git_indexes"
  set -- "$@" \) -prune -o ! -name .eslintcache
  while IFS= read -r link_root; do
    [ -n "$link_root" ] || continue
    target=$(CDPATH= cd -P -- "$link_root" && pwd -P) || return 1
    set -- "$target" "$@"
  done <"$link_roots"
  LC_ALL=C find "$r" "$@" \( -path "*$nl*" -fprintf "$list.nl" '%y %m %p\0' ! -type d -cnewer "$m" -fprintf "$list.bad" 'x' -o \
    ! -path "*$nl*" -printf '%y %m %p\n' ! -type d -cnewer "$m" -fprintf "$list.changed" '%y %m %p\n' \)
}

# Lines in both differences changed mode or type. A new child may have
# been computed without the other files of a directory missing on the host.
changes() {
  : >"$x" || return 1
  if ! cmp -s "$b" "$a"; then
    sort -o "$b" "$b" && sort -o "$a" "$a" &&
      comm -13 "$b" "$a" >"$x" && comm -23 "$b" "$a" >"$y" || return 1
  fi
  [ -s "$x" ] || [ -s "$y" ] || [ -s "$a.changed" ] || return 0
  awk '
    { path=$0; sub(/^[^ ]+ [^ ]+ /,"",path); parent=path; sub(/\/[^/]+$/,"",parent) }
    FILENAME==ARGV[1] { full[parent]=1; next }
    FILENAME==ARGV[2] { removed[path]=$0; next }
    FILENAME==ARGV[3] {
      op="+"
      if (path in removed) {
        if (substr(removed[path],1,1)!=$1) op="!"
        else { op="~"; if ($1=="d") { split(removed[path],f); before[path]=f[2] } }
        delete removed[path]
      }
      print op $1, $2, (path in before ? before[path] : parent in full), path
      added[path]=1; next
    }
    !(path in added) { print "~" $1, $2, 1, path }
    END { for (p in removed) { split(removed[p],f); print "-" f[1], f[2], 1, p } }
  ' "$b" "$y" "$x" "$a.changed" >"$o" && sort -u -k4 "$o" >"$l"
}

refuse() {
  printf '\036graft-host-wrote:%s%s\n' "$1" "$2" >&2
  exit "$c"
}

# Build the manifest and the archive in the same order.
file_states() {
  : >"$m.names" && : >"$m.other" || return 1
  while IFS= read -r record; do
    op=${record%% *}; rest=${record#* }
    mode=${rest%% *}; rest=${rest#* }
    full=${rest%% *}; f=${rest#* }
    case "$f" in "${r%/}"/*) name=${f#"${r%/}"/};; *) refuse '!' "$f (linked directory)";; esac
    case "/$name/" in */.git/*) refuse '!' "$name (under .git)";; esac
    case "$op" in
      ?l) refuse '!' "$name (symbolic link)";;
      !*) refuse '!' "$name (changed type)";;
      +f|'~f') printf '%s %s %s\n' "$op" "$mode" "$full" >>"$m.meta" &&
               printf '%s\n' "$name" >>"$m.names" || return 1;;
      -f|?d) printf '%s %s %s 0 - %s\n' "$op" "$mode" "$full" "$name" >>"$m.other" || return 1;;
      *) refuse '!' "$name (special file)";;
    esac
  done <"$l"
  cat "$m.other" >"$m.states" || return 1
  : >"$m.archive" || return 1
  [ -s "$m.names" ] || return 0
  tr '\n' '\0' <"$m.names" >"$m.paths" || return 1
  # stat and sha256sum read stdin for the name "-".
  sed 's|^|./|' "$m.names" >"$m.relative" && tr '\n' '\0' <"$m.relative" >"$m.inputs" &&
    xargs -0 stat -c '%s %h' -- <"$m.inputs" >"$m.sizes" || return 1
  bytes=$(awk '{ s += $1 } END { printf "%.0f",s }' "$m.sizes") || return 1
  [ "$bytes" -le ` + fmt.Sprint(hostStateBytes) + ` ] || refuse '!' "over 256 MiB: $first"
  link=$(awk '$2 != 1 {print NR; exit}' "$m.sizes") || return 1
  if [ -n "$link" ]; then refuse '!' "$(sed -n "${link}p" "$m.names") (hard link)"; fi
  xargs -0 sha256sum -- <"$m.inputs" >"$m.sums" || return 1
  sed 's/^\\//; s/ .*//' "$m.sums" >"$m.hashes" && cut -d ' ' -f1 "$m.sizes" >"$m.bytes" &&
    paste -d ' ' "$m.meta" "$m.bytes" "$m.hashes" "$m.names" >>"$m.states" || return 1
  [ "$(wc -l <"$m.states")" -eq "$n" ] || return 1
  tar -czf "$m.archive" --no-recursion --null -T "$m.paths" || return 1
}

sleep 0.05
touch "$m" || { echo "graft: host: timestamp failed" >&2; exit 125; }
failed=
list=$b
find_tree >"$b" 2>"$e" || failed="find before"
sleep 0.05
"$@"
c=$?
[ "$detect_git" != yes ] || [ ! -s "$gm" ] || cat "$gm" >&2
export LC_ALL=C
list=$a
find_tree >"$a" 2>>"$e" || failed="${failed:-find after}"
[ -z "$git_failed$failed" ] || refuse '?' "listing failed:$git_failed $failed $(head -q -n 1 "$ge" "$e" | head -1)"
if [ -s "$a.bad" ] || ! cmp -s "$b.nl" "$a.nl"; then refuse '!' '` + hostLineBreakNote + `'; fi
changes 2>>"$e" || refuse '?' "listing failed: $(head -1 "$e")"
n=$(wc -l <"$l") || refuse '?' 'listing failed: count'
printf '\036graft-host-wrote:#%s %s\n' "$n" "$id" >&2
[ "$n" -gt 0 ] || exit "$c"
first=$(head -1 "$l" | cut -d ' ' -f4-)
if [ "$n" -gt ` + fmt.Sprint(hostStateFiles) + ` ]; then
  names=$(head -n ` + fmt.Sprint(hostWroteShown) + ` "$l" | cut -d ' ' -f4- | paste -sd ',')
  refuse '!' "over ` + fmt.Sprint(hostStateFiles) + ` paths: $names, and $((n - ` + fmt.Sprint(hostWroteShown) + `)) more"
fi
cd "$r" && file_states || refuse '?' "listing failed: $first"
digest=$(sha256sum <"$m.states") || refuse '?' "listing failed: $first"
while IFS= read -r f; do printf '\036graft-host-wrote:=%s\n' "$f" >&2; done <"$m.states"
size=$(wc -c <"$m.archive") || refuse '?' 'archive size unknown'
if [ "$size" -gt ` + fmt.Sprint(hostArchiveBytes) + ` ]; then
  # The manifest can still prove that nothing changed.
  : >"$m.archive" || refuse '?' 'cannot discard archive'
  digest="large-${digest%% *}"
fi
send_payload archive "$m.archive" "${digest%% *}"
exit "$c"`

// hostGitWrapScript puts the same git stub in PATH when run cannot name the
// tree root and file changes therefore cannot be listed. These steps start
// in the copy's root.
const hostGitWrapScript = `r=$(pwd -P); detect_git=yes
` + hostTempScript + hostGitSetupScript + `
"$@"
c=$?
[ ! -s "$gm" ] || cat "$gm" >&2
exit $c`

// errHostWrote requests fallback when the host result cannot be used.
var errHostWrote = errors.New("the step's run on the host does not stand")

// hostWrote is a step whose run on the host does not stand, as it wrote files
// there or its test report did not come back whole: why it runs here, and the
// host's exit.
type hostWrote struct {
	why   string
	code  int
	group bool // a goCheckGroup of several steps: which of them did it is not known
}

// wrapsHostWrites reports whether a step of t on the host is wrapped to list
// what it writes: under the user's remote_heavy, for a
// task without remote: (remote: true vouches for its steps), when run names
// the tree's root the host copies the tree to.
func (r *Runner) wrapsHostWrites(t *config.Task) bool {
	return r.wrapsHostWritesCommand(t, r.remoteHeavy.Run)
}

func (r *Runner) wrapsHostWritesCommand(t *config.Task, command []string) bool {
	return r.userRemote && (t == nil || t.Remote == nil) && r.commandNamesRoot(command)
}

// wrapsHostGit reports whether git calls from this user's PC step must be
// detected, including eligible go checks whose run does not name {root}.
func (r *Runner) wrapsHostGit(t *config.Task) bool {
	return !r.hostHasGit() && r.userRemote && (t == nil || t.Remote == nil)
}

// hostCommand is words, run's and its env's, with cmd's command line for the
// host appended, under hostWrapScript when wrapsHostWrites.
func (r *Runner) hostCommand(ctx context.Context, words []string, cmd *exec.Cmd, t *config.Task, gitMetadata, wrapWrites bool, glintArgs, worktreeLinkArgs []string) *exec.Cmd {
	detectGit := r.wrapsHostGit(t) && !gitMetadata
	guardGlint := glintCheckNoOutput(cmd.Args, nil)
	var archive *hostPayload
	if wrapWrites {
		archive = &hostPayload{id: rand.Text()}
		words = append(words, "sh", "-c", hostWrapScript, "graft-host-wrote", r.Root, yesNo(detectGit), yesNo(gitMetadata), archive.id)
		if len(worktreeLinkArgs) == 0 {
			words = append(words, "0") // the count of links
		}
		words = append(words, worktreeLinkArgs...)
	} else if detectGit {
		words = append(words, "sh", "-c", hostGitWrapScript, "graft-host-git")
	}
	if guardGlint {
		words = append(words, "sh", "-c", hostGlintInputScript, "graft-glint-input")
		words = append(words, glintArgs...)
	}
	if len(worktreeLinkArgs) > 0 {
		words = append(words, "sh", "-c", hostWorktreeLinksScript, "graft-worktree-links")
		words = append(words, worktreeLinkArgs...)
	}
	files := r.hostFileWords(t, cmd)
	reportWords, report := hostReportWords(t, cmd)
	words = append(append(words, files...), reportWords...)
	if t != nil && t.TestDB {
		// The graft there prepares the test database on the host's server,
		// from the tree's .graft.yaml, and runs the step with its DSN. Not
		// --heavy: the run command has admitted the step already, as it
		// admits any other, and a second admission would hold its place
		// while measuring the load again.
		words = append(words, "graft", "exec", "--test-db", "--")
	}
	words = append(words, r.hostArgs(cmd)...)
	remote := exec.CommandContext(ctx, words[0], words[1:]...)
	checksInput := guardGlint || len(worktreeLinkArgs) > 0 || files != nil
	if wrapWrites || detectGit || checksInput || report != nil || r.goChecks != nil {
		if r.hostLists == nil {
			r.hostLists = map[*exec.Cmd]*hostWrites{}
		}
		r.hostLists[remote] = &hostWrites{archive: archive, sent: time.Now().Add(-hostSentTick), detectGit: detectGit, detectGlint: checksInput, report: report, checks: r.goChecks}
	}
	return remote
}

// yesNo is a flag as hostWrapScript reads it.
func yesNo(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

// hostWrites takes the wrapper's lines out of a step's stderr and keeps the
// files they name. A line may come in pieces: the bytes that may start one
// wait for the next write.
type hostWrites struct {
	dst         io.Writer
	held        []byte
	sent        time.Time // no later than the tree's copying to the host
	files       []string
	archive     *hostPayload
	counted     bool
	refusal     string
	settled     bool
	returnErr   error
	listed      int    // how many files the wrapper said it lists
	cut         bool   // the stream ended within a line of the list
	lost        string // how much of the list came, when settle cannot trust it
	reason      string
	git         []string
	detectGit   bool
	detectGlint bool // the command may refuse to start over what glint or the step reads there
	glintInput  string
	report      *hostPayload  // nil for a step that sends no test report back
	checks      *goCheckGroup // told of each of its steps that starts
	told        *hostTold     // takes the stream while a staticcheck of checks tells its result
	tail        *tailCapture
}

func (w *hostWrites) Write(p []byte) (int, error) {
	w.held = append(w.held, p...)
	for len(w.held) > 0 {
		i := bytes.IndexByte(w.held, hostWroteMarker[0])
		if i != 0 {
			if i < 0 {
				i = len(w.held)
			}
			if err := w.pass(i); err != nil {
				return len(p), err
			}
			continue
		}
		markers := w.expected()
		if slices.ContainsFunc(markers, func(m hostMarker) bool {
			return len(w.held) < len(m.text) && strings.HasPrefix(m.text, string(w.held))
		}) {
			return len(p), nil // the rest of a marker may come
		}
		found := slices.IndexFunc(markers, func(m hostMarker) bool { return bytes.HasPrefix(w.held, []byte(m.text)) })
		if found < 0 {
			if err := w.pass(1); err != nil {
				return len(p), err
			}
			continue
		}
		end := bytes.IndexByte(w.held, '\n')
		if end < 0 {
			return len(p), nil
		}
		// The marker of a step of checks holds its line's end itself.
		line := string(w.held[min(len(markers[found].text), end):end])
		if err := markers[found].take(line); err != nil {
			return len(p), err
		}
		w.held = w.held[end+1:]
	}
	return len(p), nil
}

// hostMarker starts a line of the wrapper's; take gets the rest of the line.
type hostMarker struct {
	text string
	take func(line string) error
}

// expected lists the markers a line may start with now.
func (w *hostWrites) expected() []hostMarker {
	markers := []hostMarker{{hostWroteMarker, func(line string) error { w.list(line); return nil }}}
	if w.archive != nil {
		end := hostMarker{"\x1egraft-archive-end:", func(line string) error { w.archive.end(line); return nil }}
		if w.archive.open {
			return []hostMarker{end}
		}
		markers = append(markers, hostMarker{"\x1egraft-archive:", func(line string) error { w.archive.begin(line); return nil }}, end)
	}
	if w.detectGit {
		markers = append(markers, hostMarker{hostGitMarker, func(line string) error { w.git = append(w.git, line); return nil }})
	}
	if w.detectGlint {
		markers = append(markers, hostMarker{hostGlintInputMarker, func(line string) error { w.glintInput = line; return nil }})
	}
	if w.report != nil {
		markers = append(markers,
			hostMarker{hostReportMarker, func(line string) error { w.report.begin(line); return nil }},
			hostMarker{hostReportEndMarker, func(line string) error { w.report.end(line); return nil }})
	}
	step := ""
	if w.checks != nil && w.checks.marker != "" {
		step = w.checks.marker
		markers = append(markers, hostMarker{step, func(string) error { return w.checks.started(w) }})
	}
	if w.told != nil {
		markers = append(markers, hostMarker{gateToldMarker, func(line string) error { w.told.end(line, step); w.told = nil; return nil }})
	}
	return markers
}

// pass writes the first n held bytes on.
func (w *hostWrites) pass(n int) error {
	if w.archive != nil && w.archive.open {
		if len(w.archive.data)+n <= hostArchiveBytes+1 {
			w.archive.data = append(w.archive.data, w.held[:n]...)
		} else {
			w.cut = true
		}
		w.held = w.held[n:]
		return nil
	}
	if w.told != nil {
		w.told.data = append(w.told.data, w.held[:n]...)
		w.held = w.held[n:]
		return nil
	}
	if w.report != nil && w.report.open {
		w.report.data = append(w.report.data, w.held[:n]...)
		w.held = w.held[n:]
		return nil
	}
	_, err := w.dst.Write(w.held[:n])
	w.held = w.held[n:]
	if err != nil {
		return fmt.Errorf("writing the step's stderr: %w", err)
	}
	return nil
}

// list takes a line of the wrapper's list, the first of which is their count.
func (w *hostWrites) list(line string) {
	if count, ok := strings.CutPrefix(line, hostCountMark); ok && !w.counted && len(w.files) == 0 {
		count, id, _ := strings.Cut(count, " ")
		w.counted = true
		if w.archive != nil && w.archive.id != id {
			w.lost = "another run"
		}
		if n, err := strconv.Atoi(count); err == nil {
			w.listed = n
			return
		}
	}
	if w.archive != nil && (strings.HasPrefix(line, "!") || strings.HasPrefix(line, "?")) {
		w.refusal = line
		return
	}
	w.files = append(w.files, line)
}

// flush ends the stream: a marker line cut short still names its file, but
// for a state or the count, which may be cut to another one; other held
// bytes go on.
func (w *hostWrites) flush() error {
	if w.archive != nil && w.archive.open {
		return w.pass(len(w.held))
	}
	if bytes.HasPrefix(w.held, []byte(hostWroteMarker)) {
		line := string(w.held[len(hostWroteMarker):])
		if w.archive != nil || line == "" || strings.HasPrefix(line, hostStateMark) || strings.HasPrefix(line, hostCountMark) {
			w.cut = true
		} else {
			w.files = append(w.files, line)
		}
		w.held = nil
		return nil
	}
	if w.detectGit && bytes.HasPrefix(w.held, []byte(hostGitMarker)) {
		w.git = append(w.git, string(w.held[len(hostGitMarker):]))
		w.held = nil
		return nil
	}
	if len(w.held) == 0 {
		return nil
	}
	return w.pass(len(w.held))
}

// A group needs the decision before it splits its stats by step.
func (r *Runner) settleHost(ctx context.Context, cmd *exec.Cmd, w *hostWrites) {
	if w.settled || cmd.ProcessState == nil {
		return
	}
	w.settled = true
	exit := cmd.ProcessState.ExitCode()
	status, told := r.remoteStatuses[cmd]
	if ctx.Err() != nil || exit < 0 || r.remoteStatusBlocksFallback || r.remoteBrokenReason != "" || r.remoteBusyReason != "" ||
		told && (!status.valid || !status.status.Started || status.status.Reason != "ok") ||
		!told && r.remoteHeavy != nil && exit == r.remoteHeavy.BrokenExit && exit != 0 {
		return
	}
	switch {
	case w.glintInput != "":
		w.reason = w.glintInput
	case strings.HasPrefix(w.refusal, "!"):
		w.reason = WhyHostWrote + w.refusal[1:]
	case w.refusal != "":
		w.reason = "could not return files: " + w.refusal[1:]
	case len(w.git) > 0:
		w.reason = WhyHostGit + w.git[0]
	case w.archive == nil || w.checks != nil && len(w.checks.starts) == 0:
		// Without a start marker the gate already rejects the group.
		return
	case w.lost != "":
		w.reason = WhyHostListCut + w.lost
	case !w.counted && len(w.files) == 0:
		w.reason = WhyHostListCut + "no count"
	case w.cut || !w.counted || len(w.files) != w.listed || w.listed > hostStateFiles:
		w.reason = WhyHostListCut + fmt.Sprintf("%d of %d", len(w.files), w.listed)
	case w.listed == 0 && (w.archive.open || w.archive.ended):
		w.reason = WhyHostListCut + "unexpected archive"
	case w.listed > 0:
		changes, err := w.bringBack(ctx, r.Root, exit)
		var conflict hostConflict
		switch {
		case errors.Is(err, errChangedHere):
			w.reason = WhyHostChangedHere + strings.TrimSuffix(err.Error(), ": "+errChangedHere.Error())
		case errors.As(err, &conflict):
			w.reason = WhyHostWrote + err.Error()
		case err != nil:
			w.reason = "could not return files: " + err.Error()
		case len(changes) > 0 && w.returnErr == nil:
			unit := "paths"
			if len(changes) == 1 {
				unit = "path"
			}
			fmt.Fprintf(r.Stderr, "graft: %s: %s exited %d, returned %d %s: %s\n", currentTask(r), r.remoteHeavy.Host, exit, len(changes), unit, strings.Join(shownFiles(hostNames(changes)), ", "))
		}
	}
}

// noteHostWrites applies a complete result or selects the existing fallback.
func (r *Runner) noteHostWrites(ctx context.Context, cmd *exec.Cmd, source string, task *config.Task, err error) error {
	w := r.hostLists[cmd]
	delete(r.hostLists, cmd)
	if w == nil || cmd.ProcessState == nil {
		return err
	}
	// A missing report already requires a retry. Keep an input refusal
	// or a durable write reason, but never apply files from this attempt.
	if errors.Is(err, errHostWrote) && w.glintInput == "" && !strings.HasPrefix(w.refusal, "!") {
		return err
	}
	r.settleHost(ctx, cmd, w)
	why := w.reason
	if w.returnErr != nil || ctx.Err() != nil {
		return errors.Join(err, w.returnErr, ctx.Err())
	}
	if why == "" {
		return err
	}
	r.hostWrote = hostWrote{why: why, code: cmd.ProcessState.ExitCode()}
	// A refusal of the wrapper before the step started is not remembered as a
	// host write: what it reads there may change by the next run.
	if w.glintInput != "" || !rememberedHostReason(why) {
		return errors.Join(err, errHostWrote)
	}
	r.hostWrote.group = w.checks != nil && len(w.checks.steps) > 1
	if strings.HasPrefix(why, WhyHostWrote) {
		if r.hostWroteNoted == nil {
			r.hostWroteNoted = map[string]bool{}
		}
		r.hostWroteNoted[why] = true
	}
	r.rememberHostWrote(r.runningHostWroteKey(source, task), why)
	return errors.Join(err, errHostWrote)
}

// runningHostWroteKey is the memory key of the running step, of source when its
// frame has none.
func (r *Runner) runningHostWroteKey(source string, task *config.Task) string {
	if len(r.frames) > 0 && r.frames[len(r.frames)-1].hostWroteKey != "" {
		return r.frames[len(r.frames)-1].hostWroteKey
	}
	return r.hostWroteMemoryKey(config.Step{Source: source}, r.hostWroteTaskName(task))
}

// takeHostWrote is the step that wrote files on the host, cleared (no why
// when none did), and what says it runs here; for a task, also how to keep the
// part that writes nothing on the host.
func (r *Runner) takeHostWrote(name string) (hostWrote, string) {
	hw := r.hostWrote
	r.hostWrote = hostWrote{}
	next := "running here"
	if hw.group {
		next = "running its go checks again one by one"
	}
	line := fmt.Sprintf("graft: %s: %s exited %d and %s, %s", name, r.remoteHeavy.Host, hw.code, strings.Replace(hw.why, "wrote files on the host: ", "wrote files there: ", 1), next)
	if strings.HasPrefix(hw.why, WhyHostWrote) && !hw.group && name != ExecTask && name != stats.GateTask {
		line += fmt.Sprintf("\ngraft: %s: if only part of it writes files that cannot come back, a task of its own with remote: false for that part keeps the rest on %s", name, r.remoteHeavy.Host)
	}
	return hw, line
}

// hostWroteKey includes the unfilled step source, where the caller still has
// the template, so a later run matches across different thread counts.
func (r *Runner) hostWroteKey(s config.Step, t *config.Task) string {
	if t != nil && t.Remote != nil {
		return ""
	}
	taskName := r.hostWroteTaskName(t)
	return r.hostWroteMemoryKey(s, taskName)
}

func (r *Runner) hostWroteMemoryKey(step config.Step, task string) string {
	return r.hostWroteMemoryKeyForProject(step, task, r.hostWroteMemoryProject())
}

func (r *Runner) hostWroteMemoryKeyForProject(step config.Step, task, project string) string {
	var identity []byte
	switch {
	case step.Shell != "":
		identity = append([]byte("shell\x00"), step.Shell...)
	case len(step.Argv) != 0:
		encoded, err := json.Marshal(struct {
			Kind string   `json:"kind"`
			Argv []string `json:"argv"`
		}{Kind: "argv", Argv: step.Argv})
		if err != nil {
			identity = append([]byte("argv-encoding-error\x00"), err.Error()...)
		} else {
			identity = encoded
		}
	default:
		identity = append([]byte("source\x00"), step.Source...)
	}
	sum := sha256.Sum256(identity)
	return project + "\x00" + task + "\x00sha256:" + hex.EncodeToString(sum[:])
}

func (r *Runner) stepTextHostWroteMemoryKey(step config.Step, task string) string {
	source := step.Source
	if source == "" {
		source = strings.Join(step.Argv, " ")
	}
	key := r.hostWroteMemoryProject() + "\x00" + stats.StepText(source)
	if task != "" {
		key = r.hostWroteMemoryProject() + "\x00" + task + "\x00" + stats.StepText(source)
	}
	return key
}

// hostWroteMemoryProject names the repository shared by its worktrees. A
// clean-clone snapshot records the source repository separately from the
// temporary clone's Repo. Outside a Git repository, retain the project path.
func (r *Runner) hostWroteMemoryProject() string {
	if r.snapshot != nil {
		return r.snapshot.main.CommonDir
	}
	if r.Repo != nil && r.Repo.CommonDir != "" {
		return r.Repo.CommonDir
	}
	if r.NoTree {
		return r.project() // asking Git on remote_heavy's host counts as the step using it
	}
	if r.memoryProject == "" || r.memoryRoot != r.Root {
		r.memoryRoot, r.memoryProject = r.Root, r.project()
		if repo, err := gitx.Open(r.Root); err == nil && repo.CommonDir != "" {
			r.memoryProject = repo.CommonDir
		}
	}
	return r.memoryProject
}

// pathStepTextHostWroteMemoryKey builds the path-based key used by existing
// stats records from before host-write memory was shared across worktrees.
func (r *Runner) pathStepTextHostWroteMemoryKey(step config.Step, task string) string {
	source := step.Source
	if source == "" {
		source = strings.Join(step.Argv, " ")
	}
	key := r.project() + "\x00" + stats.StepText(source)
	if task != "" {
		key = r.project() + "\x00" + task + "\x00" + stats.StepText(source)
	}
	return key
}

func (r *Runner) pathHostWroteMemoryKey(step config.Step, task string) string {
	return r.hostWroteMemoryKeyForProject(step, task, r.project())
}

func (r *Runner) hostWroteTaskName(task *config.Task) string {
	if task != nil && r.Config != nil {
		for _, name := range slices.Sorted(maps.Keys(r.Config.Tasks)) {
			configured := r.Config.Tasks[name]
			if configured == task {
				return name
			}
		}
	}
	if len(r.frames) > 0 && r.frames[len(r.frames)-1].task != ExecTask {
		return r.frames[len(r.frames)-1].task
	}
	return ""
}

// hostWroteBefore is why step s of t runs here after a run of it wrote
// files or could not use the tree's Git repository on the host.
func (r *Runner) hostWroteBefore(s config.Step, t *config.Task) string {
	if r.hostWroteMemory == nil {
		r.loadHostWroteMemory()
	}
	key := r.hostWroteKey(s, t)
	if key == "" {
		return ""
	}
	if why := r.hostWroteMemory[key]; why != "" {
		return why
	}
	task := r.hostWroteTaskName(t)
	pathHash := r.pathHostWroteMemoryKey(s, task)
	if why := r.hostWroteMemory[pathHash]; why != "" {
		return why
	}
	pathText := r.pathStepTextHostWroteMemoryKey(s, task)
	if why := r.hostWroteMemory[pathText]; why != "" {
		return why
	}
	why := r.hostGitMemory[key]
	if why == "" {
		why = r.hostGitMemory[pathHash]
	}
	if why == "" {
		why = r.hostGitMemory[pathText]
	}
	if why == "" {
		return ""
	}
	if r.NoTree {
		return WhyNoTreeGit
	}
	if rh := r.remoteHeavy; rh != nil && len(rh.RunGit) != 0 && !rh.Git {
		return ""
	}
	rh := r.remoteHeavy
	if rh == nil {
		// An exec checks memory before placing its step, and a gate that
		// runs here whole can still renew a step's memory.
		var err error
		rh, _, err = RemoteHeavySettings(r.Config)
		if err != nil {
			fmt.Fprintf(r.Stderr, "graft: reading remote_heavy for Git memory: %v\n", err)
			why = ""
		}
	}
	if rh != nil && rh.Git {
		return ""
	}
	if rh != nil && len(rh.RunGit) != 0 {
		return ""
	}
	if r.hostGitMemoryUsed == nil {
		r.hostGitMemoryUsed = map[string]bool{}
	}
	r.hostGitMemoryUsed[key] = true
	return why
}

// loadHostWroteMemory reads the steps that ran here for having written files
// on the host from the newest stats.
func (r *Runner) loadHostWroteMemory() {
	r.hostWroteMemory = map[string]string{}
	r.hostGitMemory = map[string]string{}
	r.hostGitGoTest = false
	records, err := newestHostMemory()
	for i := range records {
		r.recallHostStep(&records[i])
	}
	if err != nil && r.Stats != nil {
		r.Stats.Warn(fmt.Errorf("reading the steps that wrote files on the host: %w", err))
	}
}

// newestHostMemory is the index of host memory with the journal's tail after
// it, what could be read of them also with an error.
func newestHostMemory() ([]stats.Record, error) {
	path, err := stats.Path()
	if err != nil {
		return nil, err
	}
	records, err := stats.LoadHostMemory(path)
	// Preserve the bounded journal fallback even if the index is damaged or
	// unavailable, and still report the index error to the caller.
	tail, tailErr := stats.LoadHostMemoryTail(path, hostMemoryTailBytes)
	if err == nil && tailErr == nil {
		// Lines of a graft that kept no index reach it from the tail.
		err = stats.MergeHostMemory(path, records, tail)
	}
	if err == nil {
		err = tailErr
	}
	return append(records, tail...), err
}

// recallHostStep remembers what rec says of its step. Only a run here has a
// here reason; new records carry the key of the unfilled source, and older
// records fall back to their recorded text.
func (r *Runner) recallHostStep(rec *stats.Record) {
	wrote := strings.HasPrefix(rec.Here, WhyHostWrote)
	// An older rule may have refused a file we can now return.
	if rec.Kind != stats.KindStep || wrote && rec.HostWroteRule != hostWroteRule || !wrote && rec.HostGitRule != hostGitRule {
		return
	}
	key := rec.HostWroteKey
	if key == "" {
		key = rec.Project + "\x00" + stats.StepText(rec.Step)
		if rec.Task != "" && rec.Task != ExecTask {
			key = rec.Project + "\x00" + rec.Task + "\x00" + stats.StepText(rec.Step)
		}
	}
	memory, why := r.hostWroteMemory, rec.Here
	if !wrote {
		memory = r.hostGitMemory
		if !strings.HasPrefix(why, WhyHostGit) {
			why = WhyHostGit + "retry used Git metadata"
		}
		project, _, _ := strings.Cut(key, "\x00")
		// A repeat that did not start on the host says nothing of the
		// other go tests: they may still go without the metadata.
		if rec.Host != "" && rec.Task == ExecTask && isDirectGoTestText(rec.Step) &&
			(project == r.hostWroteMemoryProject() || project == r.project()) {
			r.hostGitGoTest = true
		}
	}
	memory[key] = why
	if rec.Project == r.project() && strings.HasPrefix(key, rec.Project+"\x00") {
		memory[r.hostWroteMemoryProject()+strings.TrimPrefix(key, rec.Project)] = why
	}
}

// rememberHostWrote keeps why the step under key runs here for the rest of
// this run; of a goCheckGroup the step is not known yet.
func (r *Runner) rememberHostWrote(key, why string) {
	if r.goChecks != nil && len(r.goChecks.steps) > 1 {
		return
	}
	if r.hostWroteMemory == nil {
		r.loadHostWroteMemory()
	}
	if strings.HasPrefix(why, WhyHostGit) {
		r.hostGitMemory[key] = why
		return
	}
	r.hostWroteMemory[key] = why
}

func (r *Runner) rememberHostGitRetry(source string) {
	if len(r.frames) == 0 || r.remoteHeavy == nil {
		return
	}
	key := r.runningHostWroteKey(source, nil)
	if r.hostGitMemory == nil {
		r.hostGitMemory = map[string]string{}
	}
	r.hostGitMemory[key] = WhyHostGit + "retry used Git metadata"
}
