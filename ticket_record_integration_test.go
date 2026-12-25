package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/testutil"
)

// Commits made on branches named after their tickets, with messages that
// name none, are gathered into a batch: the merge and the install find both
// tickets by the hashes graft noted, as a rebase rewrites them too.
func TestTicketRecordOfABatchMergedAndInstalled(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"merge", "rebase"} {
		t.Run(mode, func(t *testing.T) {
			dest := t.TempDir()
			f := newRepo(t, map[string]string{
				".graft.yaml": fmt.Sprintf("schema: 1\nversion: {mode: git-tag}\ngate: []\ntasks:\n  install: {run: [{install: tool.txt, to: %s}]}\n", yamlQuote(dest)),
				".gitignore":  "/docs/tasks/\n",
				"tool.txt":    "tool\n",
			}, "origin")
			f.git("checkout", "-q", "-b", "main")
			f.mustPlainCommit("feat: base")
			f.git("tag", "v1.0.0")
			f.git("push", "-q", "-u", "origin", "main")
			f.git("remote", "set-head", "origin", "main")
			tk := t.TempDir()
			if err := testutil.WriteFakeTK(tk); err != nil {
				t.Fatal(err)
			}
			f.env = append(f.env, "PATH="+tk+string(os.PathListSeparator)+os.Getenv("PATH"))
			tickets := []string{"proj-123-fix", "proj-123-docs"}
			for _, slug := range tickets {
				f.write("docs/tasks/"+slug+".md", "Статус: в работе\n\n## Журнал\n")
				if mode == "merge" {
					f.git("checkout", "-q", "main")
				}
				f.git("checkout", "-q", "-b", slug)
				f.write(slug+".txt", "work\n")
				f.mustGraft("commit", "-m", "feat: work")
			}
			f.git("checkout", "-q", "main")
			if mode == "merge" {
				f.git("checkout", "-q", "-b", "batch")
				for _, slug := range tickets {
					f.git("merge", "-q", "--no-ff", "-m", "chore: gather", slug)
				}
				f.git("checkout", "-q", "main")
			} else {
				// Each branch started from the one before; the trunk moved.
				f.git("branch", "-q", "batch", tickets[1])
				f.write("trunk.txt", "trunk\n")
				f.mustGraft("commit", "-m", "feat: trunk")
			}
			f.mustGraft("merge", "--mode", mode, "batch")
			head := f.git("rev-parse", "--short=12", "HEAD")
			f.git("tag", "v1.1.0")
			f.mustGraft("install")
			want := regexp.MustCompile(`(?s)graft commit [0-9a-f]{12} on [^\n]*\n[^\n]*graft merge ` + head + ` of batch into main: gate passed\n[^\n]*graft install v1\.1\.0 to ` +
				regexp.QuoteMeta(filepath.Join(dest, "tool.txt")) + `: ok \(commit ` + head + `\)\n$`)
			journals := map[string]string{}
			for _, slug := range tickets {
				journals[slug] = f.read("docs/tasks/" + slug + ".md")
				if !want.MatchString(journals[slug]) || strings.Count(journals[slug], "graft merge") != 1 || strings.Count(journals[slug], "graft install") != 1 {
					t.Errorf("journal of %s:\n%s", slug, journals[slug])
				}
			}
			f.mustGraft("merge", "--mode", mode, "batch")
			f.mustGraft("install")
			for _, slug := range tickets {
				if got := f.read("docs/tasks/" + slug + ".md"); got != journals[slug] {
					t.Errorf("the same commands again changed the journal of %s:\n%s", slug, got)
				}
			}
		})
	}
}
