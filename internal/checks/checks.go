package checks

import (
	"bytes"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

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
	name string
	re   *regexp.Regexp
}

// builtinSecrets are credential formats with a recognisable shape. Quoted
// forms are required where the bare prefix is common in ordinary text.
var builtinSecrets = []secretPattern{
	{"PEM private key", regexp.MustCompile(`-----BEGIN (RSA |OPENSSH |EC |DSA )?PRIVATE KEY-----`)},
	{"API key (re_...)", regexp.MustCompile(`['"]re_[A-Za-z0-9_-]{20,}['"]`)},
	{"OAuth client secret (GOCSPX-...)", regexp.MustCompile(`['"]GOCSPX-[A-Za-z0-9_-]{20,}['"]`)},
	{"PGPASSWORD assignment", regexp.MustCompile(`PGPASSWORD=[A-Za-z0-9_./+=-]{20,}`)},
	{"AWS access key id", regexp.MustCompile(`AKIA[0-9A-Z]{16}`)},
	{"live secret key (sk_live_...)", regexp.MustCompile(`['"]sk_live_[A-Za-z0-9]{20,}['"]`)},
	{"JWT literal", regexp.MustCompile(`['"]eyJ[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]{20,}['"]`)},
	// Tokens with a provider prefix stand out unquoted: the body's length
	// keeps names like ghp_token or sk-ant-example out.
	{"GitHub token (ghp_...)", regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{36,}\b`)},
	{"GitHub token (github_pat_...)", regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{60,}`)},
	{"Anthropic API key (sk-ant-...)", regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{40,}`)},
	{"OpenAI project key (sk-proj-...)", regexp.MustCompile(`\bsk-proj-[A-Za-z0-9_-]{40,}`)},
	// Slack: bot, user, refresh (xoxe), app-level (xapp, rotated xoxe.xapp)
	// and workflow (xwfp) tokens start the body with digits and end in a
	// random part of 24 to 64 characters; names and build numbers after these
	// prefixes have no such part. A token whose secret part is short (an old
	// user token) is not seen.
	{"Slack token (xox?-, xapp-, xwfp-...)", regexp.MustCompile(`\b(xox[abcdeprs]|xapp|xwfp)-[0-9]+-([A-Za-z0-9]+-)*[A-Za-z0-9]{20,}`)},
	// The id of the bot, a colon and exactly 35 characters: no hash has that
	// length. A URL of the API has bot right before the id.
	{"Telegram bot token", regexp.MustCompile(`(^|[^A-Za-z0-9]|\bbot)[0-9]{8,10}:[A-Za-z0-9_-]{35}($|[^A-Za-z0-9_-])`)},
}

// Secrets scans staged text files for credentials. Findings name the file,
// line and kind of secret but never echo the secret itself: the output ends up
// in terminals, logs and chat transcripts.
func Secrets(files []StagedFile, cfg config.Secrets) []Finding {
	patterns := slices.Clone(builtinSecrets)
	// A pattern is named by its number: written as a literal it is the secret.
	for i, re := range cfg.Extra {
		patterns = append(patterns, secretPattern{fmt.Sprintf("extra pattern %d of checks.secrets.extra_patterns", i+1), re})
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
		for i, line := range bytes.Split(f.Content, []byte("\n")) {
			for _, p := range patterns {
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
	if strings.HasPrefix(name, ".env.") &&
		name != ".env.example" && name != ".env.sample" && name != ".env.template" {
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
