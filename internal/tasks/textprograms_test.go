package tasks

import (
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
)

// TestSearchPattern: the pattern of grep is a text, whatever path it looks as;
// a file of patterns, the files searched and a pattern graft cannot read count.
func TestSearchPattern(t *testing.T) {
	r := shellFormRunner(t)
	checkShellCases(t, r, []shellCase{
		{`go list ./... | grep -v "/cmd/tool\$"`, ""},
		{`grep -q "/same$" <<<"$out"`, ""},
		{`grep -q '/same$' go.mod`, ""},
		{`grep /word go.mod`, ""},
		{`grep "(/a b|/c)" go.mod`, ""},
		{"grep \"/a\\\"b\\\\ /c\\`\" go.mod", ""},
		{`grep -ie '/a b' -e "/c" go.mod`, ""},
		{`grep -A 3 -m1 -- '/word' go.mod`, ""},
		{`grep -rn --include=*.go --exclude-dir="a b" '/word' . --color=never`, ""},
		{`grep '/word' -r . --include='*.go'`, ""},
		{`egrep -v '/a|/b' go.mod`, ""},
		{`fgrep -v '/a' go.mod`, ""},
		{`rg -n -g '*.go' '/word' .`, ""},
		{`timeout 5 grep '/word' go.mod`, ""},
		{`bash -c "go list ./... | grep -v \"/cmd/tool\\\$\""`, ""},
		{`x=$(grep "/word\$" go.mod)`, ""},
		{`grep x /etc/hosts`, ""},
		{`sed -n "/word\$/p" go.mod`, ""},

		{`grep x /tmp/in`, "names /tmp/in"},
		{`grep '/word' /tmp/in`, "names /tmp/in"},
		{`grep "/word\$" /tmp/in`, "names /tmp/in"},
		{`grep "/word\$" <<<"$(cat /tmp/in)"`, "names /tmp/in"},
		{`grep '/word' go.mod >/tmp/out`, "names /tmp/out"},
		{`grep -f /tmp/patterns x`, "names /tmp/patterns"},
		{`grep -f list /tmp/in`, "names /tmp/in"},
		{`grep -vf list /tmp/in`, "names /tmp/in"},
		{`grep --file=list /tmp/in`, "names /tmp/in"},
		{`grep --file list /tmp/in`, "names /tmp/in"},
		{`grep /tmp/in -e x`, "names /tmp/in"},
		{`grep /tmp/in --regexp=x`, "names /tmp/in"},
		{`grep -e x /tmp/in`, "names /tmp/in"},
		{`grep --include='*.go' x /tmp/in`, "names /tmp/in"},
		{`grep --include=$x /tmp/in`, "names /tmp/in"},
		{`grep --exclude-from=/tmp/list x go.mod`, "names /tmp/list"},
		{`grep "$x" /tmp/in`, "names /tmp/in"},
		{`grep "/$x /tmp/y" go.mod`, "outside the work tree"},
		{"x=`grep \"/\\$x /tmp/y\" go.mod`", "outside the work tree"},
		{`grep "$(cat /tmp/p)" x`, "names /tmp/p"},
		{`grep $options /tmp/in`, "names /tmp/in"},
		{`rg --files /tmp/in`, "names /tmp/in"},
		{`rg /tmp/in --files`, "names /tmp/in"},
		{`rg -r '/word' x /tmp/in`, "names /word"},
		{`grep() { cat "$1"; }; grep /tmp/p`, "names /tmp/p"},
		{`cat /tmp/data`, "names /tmp/data"},
		{`sed "/word\$/w /tmp/out" go.mod`, "names /tmp/out"},
		{`sed "/word/d; \$r /tmp/in" go.mod`, "names /tmp/in"},
	})
	for _, c := range []struct {
		argv []string
		want string
	}{
		{[]string{"grep", "-v", "/cmd/tool$", "go.mod"}, ""},
		{[]string{"bash", "-c", `go list ./... | grep -v "/cmd/tool\$"; echo A`}, ""},
		{[]string{"bash", "-c", `grep -q "/same$" <<<"$out"`}, ""},
		{[]string{"grep", "/word", "/tmp/in"}, "names /tmp/in"},
		{[]string{"bash", "-c", `grep -v "/cmd/tool\$" /tmp/in`}, "names /tmp/in"},
	} {
		t.Run("argv/"+strings.Join(c.argv, " "), func(t *testing.T) { checkShellStep(t, r, config.Step{Argv: c.argv}, c.want) })
	}
}

// TestTextProgramAddresses: the address of a sed program and the pattern of an
// awk one are no paths; the files such a program names, and all graft cannot
// tell from them, count as before.
func TestTextProgramAddresses(t *testing.T) {
	r := shellFormRunner(t)
	checkShellCases(t, r, []shellCase{
		{`sed -n '/limits, err := x/,/^\t}/ s/a/b/p' go.mod`, ""},
		{`sed '/^#/d' go.mod`, ""},
		{`sed -n /word/p go.mod`, ""},
		{`sed -n "/word/p" go.mod`, ""},
		{`sed -ne '/a b/p' -e '/c d/Ip' go.mod`, ""},
		{`sed -n -e '/a b/p' "$f"`, ""},
		{`sed -E -i.bak '/word/d' go.mod`, ""},
		{`sed -l 5 '/word/d' go.mod`, ""},
		{`sed -n -- '/word/p' go.mod`, ""},
		{`timeout 5 sed '/word/d' go.mod`, ""},
		{`sh -c "sed '/word/d' go.mod"`, ""},
		{`x=$(sed '/word/!d' go.mod)`, ""},
		{`sed ':a;N;$!ba;s/a/b/g; /word/d' go.mod`, ""},
		{`sed '1,/word/{p;q}; /b/d' go.mod`, ""},
		{`sed 's/[/x/; /word/d' go.mod`, "outside the work tree"},
		{`sed 's/x/[/; /word/d' go.mod`, ""},
		{`sed 'y/ab/ba/; /word/d' go.mod`, ""},
		{`sed '/[^ ]* [[:space:]] /d' go.mod`, ""},
		{`sed '\, /word/,d' go.mod`, ""},
		{`awk '/word/ {print $2}' go.mod`, ""},
		{`gawk -F: -v x=1 '/a/,/b/ {print}' go.mod`, ""},
		{`awk 'NR == 1 && $1~/word/ {s = "a/b"; n++} !/c d/ {print n}' go.mod`, ""},
		{`awk '{s = "a/b"; n++} /c d/ {print n}' go.mod`, ""},
		{`sed 's/a/b/gI; /word/d' go.mod`, ""},
		{`sed '/\/ /d' go.mod`, ""},

		{`sed '/word/d' /tmp/in`, "names /tmp/in"},
		{`sed -i '/word/d' /tmp/in`, "names /tmp/in"},
		{`sed -n '/word/w /tmp/out' go.mod`, "names /tmp/out"},
		{`sed -n '/word/{p;w /tmp/out
}' go.mod`, "names /tmp/out"},
		{`sed -n '/word/w/tmp/out' go.mod`, "outside the work tree"},
		{`sed -n '/word/s/a/b/w/tmp/out' go.mod`, "outside the work tree"},
		{"sed '/word/a text\nr/tmp/in' go.mod", "outside the work tree"},
		{`sed '/word/k' go.mod`, "outside the work tree"},
		{`sed 's/a/b/w /tmp/out' go.mod`, "names /tmp/out"},
		{`sed '/word/r /tmp/in' go.mod`, "names /tmp/in"},
		{`sed '/word/e cat /tmp/in' go.mod`, "names /tmp/in"},
		{`sed '1a see /tmp/in' go.mod`, "names /tmp/in"},
		{`sed -f /tmp/x/y go.mod`, "names /tmp/x/y"},
		{`sed -f /tmp/p go.mod`, "names /tmp/p"},
		{`sed -f a.sed /tmp/p`, "names /tmp/p"},
		{`sed -e p /tmp/p`, "names /tmp/p"},
		{`sed /tmp/p -e p`, "names /tmp/p"},
		{`sed {p,/tmp/p} go.mod`, "outside the work tree"},
		{`sed -e {p,/tmp/p} go.mod`, "outside the work tree"},
		{`sed '/word/d; /x' go.mod`, "names /word/d"},
		{`sed '/word/d; s/x' go.mod`, "outside the work tree"},
		{`sed '/word/d; s' go.mod`, "outside the work tree"},
		{"sed '/word\n/d' go.mod", "outside the work tree"},
		{`sed 's/[[:space:]/]/x/; /word/d' go.mod`, "outside the work tree"},
		{`bash -o $x -c "sed '/word/d' go.mod"`, "outside the work tree"},
		{`sed p go.mod | bash`, "left unread"},
		{`sed() { cat "$1"; }; sed /tmp/p`, "names /tmp/p"},
		{`grep sed /tmp/p`, "names /tmp/p"},
		{`awk '{x = /a/ / 2; getline < "/tmp/in"}' go.mod`, "names /tmp/in"},
		{`awk '{f = "x=/tmp/p"; print f}' go.mod`, "names /tmp/p"},
		{`sed -e p /tmp/x/y`, "names /tmp/x/y"},
		{`sed /tmp/x/y -e p`, "names /tmp/x/y"},
		{`sed $OPTIONS /tmp/x/y`, "names /tmp/x/y"},
		{`sed --unknown /tmp/x/y`, "names /tmp/x/y"},
		{`sed '/[/]tmp/d' go.mod`, "outside the work tree"},
		{`sed '/word' go.mod`, "outside the work tree"},
		{`sed "/$x /tmp/y/d" go.mod`, "outside the work tree"},
		{`sed() { cat "$1"; }; sed /tmp/x/y`, "names /tmp/x/y"},
		{`grep sed /tmp/x/y`, "names /tmp/x/y"},
		{`cat /word/`, "names /word/"},
		{`awk '/word/' /tmp/in`, "names /tmp/in"},
		{`awk '$1 ~ /word/' go.mod`, "names the home directory"},
		{`awk '/word/ {print > "/tmp/out"}' go.mod`, "names /tmp/out"},
		{`awk '/word/ {while ((getline line < "/tmp/in") > 0) n++}' go.mod`, "names /tmp/in"},
		{`awk -f /tmp/x/y go.mod`, "names /tmp/x/y"},
		{`awk '{print 4 /2; x = "/tmp/in" /1}' go.mod`, "outside the work tree"},
		{`awk -i /tmp/x/y 1 go.mod`, "names /tmp/x/y"},
	})
	for _, c := range []struct {
		argv []string
		want string
	}{
		{[]string{"sed", "-n", "/a b/,/^}/p", "go.mod"}, ""},
		{[]string{"awk", "/a b/", "go.mod"}, ""},
		{[]string{"bash", "-euo", "pipefail", "-c", "sed '/word/d' go.mod"}, ""},
		{[]string{"env", "X=1", "timeout", "5", "bash", "-c", "sed '/word/d' go.mod"}, ""},
		{[]string{"nice", "sed", "/it's/d", "go.mod"}, ""},
		{[]string{"sed", "/word/d", "/tmp/in"}, "names /tmp/in"},
		{[]string{"grep", "sed", "/tmp/p"}, "names /tmp/p"},
		{[]string{"sed", "/word/w /tmp/out", "go.mod"}, "names /tmp/out"},
		{[]string{"bash", "-c", "sed '/word/d' /tmp/in"}, "names /tmp/in"},
		{[]string{"bash", "-c", "cat go.mod", "sed", "/tmp/x/y"}, "names /tmp/x/y"},
	} {
		t.Run("argv/"+strings.Join(c.argv, " "), func(t *testing.T) { checkShellStep(t, r, config.Step{Argv: c.argv}, c.want) })
	}
}
