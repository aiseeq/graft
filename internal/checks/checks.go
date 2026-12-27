package checks

import (
	"bytes"
	"cmp"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/aiseeq/akit/v2/secretmask"

	"github.com/aiseeq/graft/v2/internal/config"
)

// Finding is one problem in the staged changes.
type Finding struct {
	Path   string
	Line   int // 0 when the finding concerns the whole file
	Reason string
	// Leak marks a private name or term headed for a public repository.
	Leak bool
	// IgnoredSource identifies a finding in the worktree, outside the index.
	IgnoredSource bool
	// Size marks a file over a size limit: it is printed and refuses nothing.
	Size bool
}

// SplitSizes parts the findings that refuse from the files over a size limit,
// which are only told.
func SplitSizes(findings []Finding) (refused, sizes []Finding) {
	for _, f := range findings {
		if f.Size {
			sizes = append(sizes, f)
		} else {
			refused = append(refused, f)
		}
	}
	return refused, sizes
}

func (f Finding) String() string {
	if f.Line > 0 {
		return fmt.Sprintf("%s:%d: %s", f.Path, f.Line, f.Reason)
	}
	return fmt.Sprintf("%s: %s", f.Path, f.Reason)
}

type secretPattern struct {
	name    string
	needles []string // one of them is in every match; empty: any text may match
	re      *regexp.Regexp
}

// inText tells whether content may hold a match.
func (p secretPattern) inText(content []byte) bool {
	return len(p.needles) == 0 || slices.ContainsFunc(p.needles, func(needle string) bool {
		return bytes.Contains(content, []byte(needle))
	})
}

// secretKindNames says what a finding calls the kinds of akit; one that is not
// here goes by its own name.
var secretKindNames = map[string]string{
	"private-key":  "PEM private key",
	"resend":       "API key (re_...)",
	"google":       "Google API key (AIza...)",
	"google-oauth": "OAuth client secret (GOCSPX-...)",
	"aws":          "AWS access key id",
	"stripe":       "Stripe key (sk_live_, rk_live_, sk_test_, rk_test_...)",
	"jwt":          "JWT literal",
	"github":       "GitHub token (ghp_, github_pat_...)",
	"gitlab":       "GitLab token (glpat-...)",
	"anthropic":    "Anthropic API key (sk-ant-...)",
	"openai":       "OpenAI project key (sk-proj-...)",
	"slack":        "Slack token (xox?-, xapp-, xwfp-...)",
	"telegram":     "Telegram bot token",
}

// builtinSecrets are credential formats with a recognisable shape, in the
// forms strict enough to refuse a commit.
var builtinSecrets = sync.OnceValue(func() []secretPattern {
	// An assignment is no kind of key, so akit does not have it.
	patterns := []secretPattern{{"PGPASSWORD assignment", nil, regexp.MustCompile(`PGPASSWORD=[A-Za-z0-9_./+=-]{20,}`)}}
	for _, kind := range secretmask.Kinds() {
		patterns = append(patterns, secretPattern{cmp.Or(secretKindNames[kind.Name], kind.Name), kind.Needles, kind.Exact})
	}
	return patterns
})

// Secrets scans staged text files for credentials. Findings name the file,
// line and kind of secret but never echo the secret itself: the output ends up
// in terminals, logs and chat transcripts.
func Secrets(files []StagedFile, cfg config.Secrets) []Finding {
	patterns := slices.Clone(builtinSecrets())
	// A pattern is named by its number: written as a literal it is the secret.
	for i, re := range cfg.Extra {
		patterns = append(patterns, secretPattern{fmt.Sprintf("extra pattern %d of checks.secrets.extra_patterns", i+1), nil, re})
	}
	var findings []Finding
	for _, f := range files {
		if config.Matches(cfg.Exceptions, f.Path) {
			continue
		}
		if SecretFilename(path.Base(f.Path)) {
			findings = append(findings, Finding{Path: f.Path, Reason: "secret filename"})
			continue
		}
		if f.Content == nil {
			findings = append(findings, Finding{Path: f.Path, Reason: fmt.Sprintf("too large to scan for secrets (%d bytes)", f.Size)})
			continue
		}
		if f.IsBinary() {
			continue
		}
		possible := slices.DeleteFunc(slices.Clone(patterns), func(p secretPattern) bool { return !p.inText(f.Content) })
		if len(possible) == 0 {
			continue
		}
		for i, line := range bytes.Split(f.Content, []byte("\n")) {
			for _, p := range possible {
				if p.re.Match(line) {
					findings = append(findings, Finding{Path: f.Path, Line: i + 1, Reason: "possible " + p.name})
				}
			}
		}
	}
	return findings
}

// SecretFilename recognizes common private-key and environment-file names.
// Keep this independent of file contents so binary and oversized files are
// covered without ever including their values in a finding.
func SecretFilename(name string) bool {
	name = strings.ToLower(name)
	if name == ".env" {
		return true
	}
	if strings.HasPrefix(name, ".env.") && !secretmask.IsEnvTemplate(name) {
		return true
	}
	if strings.HasPrefix(name, "id_rsa") || strings.HasPrefix(name, "id_ed25519") {
		return !strings.HasSuffix(name, ".pub")
	}
	for _, ext := range []string{".pem", ".key", ".p12", ".pfx"} {
		if strings.HasSuffix(name, ext) {
			return true
		}
	}
	return false
}

// LargeFiles finds binaries that are not an expected asset type, symlinks to
// absolute paths and, marked Size, files over the size limits. Binary content
// does not diff and stays in the history forever, so its limit is stricter. An
// absolute symlink leads into this machine, nowhere in another clone: one
// made by mistake inside the tree is staged by a commit that stages all.
func LargeFiles(files []StagedFile, cfg config.LargeFiles) []Finding {
	var findings []Finding
	for _, f := range files {
		if config.Matches(cfg.Exceptions, f.Path) {
			continue
		}
		if f.Symlink {
			if target := string(f.Content); isAbs(target) {
				findings = append(findings, Finding{Path: f.Path, Reason: fmt.Sprintf("symlink to the absolute path %s, which leads nowhere in another clone", target)})
			}
			continue
		}
		binary := f.IsBinary()
		ext := strings.TrimPrefix(strings.ToLower(path.Ext(f.Path)), ".")
		if binary && !slices.Contains(cfg.BinaryExtensions, ext) {
			findings = append(findings, Finding{Path: f.Path, Reason: fmt.Sprintf("binary file (%s); build outputs belong in .gitignore", FormatSize(f.Size))})
			continue
		}
		limit := cfg.MaxTextBytes
		if binary {
			limit = cfg.MaxBinaryBytes
		}
		if f.Size > limit {
			findings = append(findings, Finding{Path: f.Path, Reason: fmt.Sprintf("%s exceeds the limit of %s", FormatSize(f.Size), FormatSize(limit)), Size: true})
		}
	}
	return findings
}

// isAbs tells whether a symlink target is absolute on any system, /x, \x
// or C:x, whichever system made the link.
func isAbs(target string) bool {
	drive := len(target) >= 2 && target[1] == ':' &&
		('a' <= target[0] && target[0] <= 'z' || 'A' <= target[0] && target[0] <= 'Z')
	return drive || strings.HasPrefix(target, "/") || strings.HasPrefix(target, `\`)
}

// FormatSize writes a byte count in the largest binary unit it reaches.
func FormatSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
