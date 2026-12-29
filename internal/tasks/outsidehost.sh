#!/bin/sh
# Runs a step with read-only inputs from outside the tree and tells whether
# its result stands. $1 is the home of the caller, $2 and $3 its temporary
# directories, $4 "yes" when a failure proves nothing here, $5 the count of the
# inputs that follow, before the command.
home=$1 tmp=$2 extra=$3 retry_failure=$4 n=$5
shift 5
nl='
'
work=$(mktemp -d) || exit 125
trap 'rm -rf "$work"' EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
dirs=$work/dirs roots=$work/roots parents=$work/parents list=$work/list

verdict() { # code, result
  printf '\036graft-host-outside:%s\n' "$2" >&2
  exit "$1"
}
unchecked() {
  verdict 1 "could not check paths near outside inputs: $(printf %s "$1" | tr '\n' ' ')"
}
is_line() { # file, line
  grep -Fxq -e "$2" "$1"
}

: >"$dirs"; : >"$roots"; : >"$parents"
while [ "$n" -gt 0 ]; do
  dirname -- "$1" >>"$dirs"
  shift; n=$((n - 1))
done
sort -u -o "$dirs" "$dirs" || unchecked 'listing the input directories'

while IFS= read -r dir; do
  # The recursive scan of an input's directory covers those below it.
  up=$(dirname -- "$dir")
  covered=
  above=
  while [ "$up" != / ]; do
    if is_line "$dirs" "$up"; then covered=yes; break; fi
    case "$up" in
      /home|/tmp|/var/tmp|"$HOME"|"$home"|"$tmp"|"$extra"|"${TMPDIR:-}"|"${CLAUDE_CODE_TMPDIR:-}") ;;
      *) case "${up##*/}" in .*) ;; *) above=$above$up$nl;; esac;;
    esac
    up=$(dirname -- "$up")
  done
  [ -z "$covered" ] || continue
  printf '%s\n' "$dir" >>"$roots"
  printf %s "$above" >>"$parents"
done <"$dirs"
sort -u -o "$parents" "$parents" || unchecked 'listing the parent directories'

# scan runs find with $@ over the directories, without the files of the wrappers.
scan() {
  while IFS= read -r dir; do
    find "$dir" \( -path "$work" -o -path "${scratch:-$work}" \) -prune -o "$@" || return 1
  done <"$roots"
  while IFS= read -r dir; do
    find "$dir" -maxdepth 1 \( -path "$work" -o -path "${scratch:-$work}" -o -path "$dir/.*" \) -prune -o "$@" || return 1
  done <"$parents"
}
# snapshot writes the state of every path to $1, the path at the end of a
# line. Times and directory sizes are left out: they change even when a step
# puts everything back.
snapshot() {
  scan -printf x >"$list" || return 1
  [ "$(wc -c <"$list")" -le 4096 ] || { echo 'more than 4096 entries' >&2; return 1; }
  scan -type f -printf '%s\n' >"$list" || return 1
  [ "$(awk '{ n += $1 } END { printf "%.0f", n }' "$list")" -le 268435456 ] || { echo 'more than 256 MiB' >&2; return 1; }
  scan -printf '%y %m %U %G %l %p\n' >"$1" || return 1
  scan -type f -exec sha256sum -- {} + >>"$1"
}

scratch=${GRAFT_OUTSIDE_SCRATCH:-}
unset GRAFT_OUTSIDE_SCRATCH
snapshot "$work/before" 2>"$work/err" || unchecked "$(cat "$work/err")"

# Keep output off the wire until this attempt stands. Both files are gone
# before the step starts, so it cannot meet them.
exec 3>"$work/out" 4<"$work/out" 5>"$work/errors" 6<"$work/errors" || unchecked 'keeping the output'
rm -f "$work/out" "$work/errors"
"$@" >&3 2>&5 3>&- 4<&- 5>&- 6<&-
code=$?

result=ok
if [ "$code" -gt 128 ] && [ "$code" -le 192 ]; then
  result=signal
else
  snapshot "$work/after" 2>"$work/err" || unchecked "$(cat "$work/err")"
  if ! cmp -s "$work/before" "$work/after"; then
    changed=$(diff "$work/before" "$work/after" | sed -n 's/^[<>] //p' | head -n 1)
    verdict "$code" "changed a path near an outside input: /${changed#*/}"
  fi
  if [ "$code" -ne 0 ]; then
    [ "$retry_failure" != yes ] || verdict "$code" 'failed with read-only inputs from outside the tree'
    result=failed
  fi
fi
cat <&4
cat <&6 >&2
verdict "$code" "$result"
