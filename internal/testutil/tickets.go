package testutil

import (
	"fmt"
	"os"
	"path/filepath"
)

// fakeTK keeps tickets as tk does: a file for each in docs/tasks of the
// directory it runs in, named by its slug, and a note at the file's end in
// tk's own form; ls leaves closed ones out without --all. It logs its
// commands to calls beside itself, and a file named fail or hang there makes
// each note do that.
const fakeTK = `#!/bin/sh
here=$(dirname "$0")
echo "$1" >> "$here/calls"
case $1 in
ls)
	sep=
	case " $* " in *' --all '*) closed=none ;; *) closed=готово ;; esac
	printf '['
	for f in docs/tasks/*.md; do
		[ -e "$f" ] || continue
		! grep -q "^Статус: $closed" "$f" || continue
		printf '%s{"slug":"%s","status":"%s","path":"%s"}' "$sep" "$(basename "$f" .md)" "$(sed -n 's/^Статус: //p' "$f")" "$f"
		sep=,
	done
	printf ']'
	;;
note)
	[ ! -e "$here/fail" ] || exit 1
	[ ! -e "$here/hang" ] || exec sleep 60
	echo "- $(date '+%Y-%m-%d %H:%M') note — graft: $3" >> "docs/tasks/$2.md"
	;;
*) exit 2 ;;
esac
`

// WriteFakeTK puts a stand-in for tk, which keeps tickets in docs/tasks, in
// dir.
func WriteFakeTK(dir string) error {
	if err := os.WriteFile(filepath.Join(dir, "tk"), []byte(fakeTK), 0o755); err != nil {
		return fmt.Errorf("writing the stand-in for tk: %w", err)
	}
	return nil
}
