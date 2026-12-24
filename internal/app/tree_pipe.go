package app

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"github.com/aiseeq/graft/v2/internal/execx"
	"github.com/aiseeq/graft/v2/internal/gitx"
)

// treePipe merges and compares trees with two git processes, however many it
// is asked about, and keeps the answers.
type treePipe struct {
	merges, diffs *gitPipe
	merged        map[string]mergedTree
	diffed        map[[2]string][]string
	// err is the first failure; the answers since are empty.
	err error
}

// mergedTree is what git made of a merge; conflicts are the files it could not
// merge, which the tree has with conflict marks.
type mergedTree struct {
	tree      string
	conflicts []string
}

// gitPipe is a git process that answers each line it reads at once.
type gitPipe struct {
	cmd    *exec.Cmd
	in     io.WriteCloser
	out    *bufio.Reader
	stderr bytes.Buffer
}

func openTreePipe(ctx context.Context, repo *gitx.Repo) (*treePipe, error) {
	merges, err := openGitPipe(ctx, repo, "merge-tree", "--stdin", "-z", "--name-only", "--no-messages")
	if err != nil {
		return nil, err
	}
	diffs, err := openGitPipe(ctx, repo, "diff-tree", "--stdin", "-r", "-z", "--name-only", "--no-renames")
	if err != nil {
		return nil, errors.Join(err, merges.close())
	}
	return &treePipe{merges: merges, diffs: diffs, merged: map[string]mergedTree{}, diffed: map[[2]string][]string{}}, nil
}

func openGitPipe(ctx context.Context, repo *gitx.Repo, args ...string) (*gitPipe, error) {
	cmd, err := execx.CommandContext(ctx, execx.ShortGrace, "git", args...)
	if err != nil {
		return nil, err
	}
	p := &gitPipe{cmd: cmd}
	cmd.Dir, cmd.Stderr = repo.Root, &p.stderr
	if p.in, err = cmd.StdinPipe(); err != nil {
		return nil, fmt.Errorf("opening git input pipe: %w", err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("opening git output pipe: %w", err)
	}
	p.out = bufio.NewReader(out)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("git %s: %w", args[0], err)
	}
	return p, nil
}

// close ends the process; what it said on stderr is the reason of a failure.
func (p *gitPipe) close() error {
	inErr := p.in.Close()
	if err := errors.Join(inErr, p.cmd.Wait()); err != nil {
		return fmt.Errorf("git %s: %w: %s", p.cmd.Args[1], err, strings.TrimSpace(p.stderr.String()))
	}
	return nil
}

func (t *treePipe) close() error {
	return errors.Join(t.err, t.merges.close(), t.diffs.close())
}

func (t *treePipe) failed(p *gitPipe, err error) bool {
	if t.err == nil && err != nil {
		t.err = fmt.Errorf("git %s stopped answering: %w", p.cmd.Args[1], err)
	}
	return t.err != nil
}

// ask writes a question and tells whether to read the answer. After a failure
// nothing is asked: a process whose answers nobody reads stops reading too.
func (t *treePipe) ask(p *gitPipe, question string) bool {
	if t.err == nil {
		_, err := io.WriteString(p.in, question)
		t.failed(p, err)
	}
	return t.err == nil
}

// field reads up to the next NUL.
func (t *treePipe) field(p *gitPipe) string {
	s, err := p.out.ReadString(0)
	if t.failed(p, err) {
		return ""
	}
	return s[:len(s)-1]
}

// mergeTrees merges two trees over their base.
func (t *treePipe) mergeTrees(base, ours, theirs string) mergedTree {
	return t.merge(base + " -- " + ours + " " + theirs)
}

// merge merges two commits, "ours theirs", as git merge does, or as
// mergeTrees asks.
func (t *treePipe) merge(what string) mergedTree {
	if m, ok := t.merged[what]; ok {
		return m
	}
	if !t.ask(t.merges, what+"\n") {
		return mergedTree{}
	}
	t.field(t.merges) // Whether it is clean: the conflicts tell.
	m := mergedTree{tree: t.field(t.merges)}
	for file := t.field(t.merges); file != ""; file = t.field(t.merges) {
		m.conflicts = append(m.conflicts, file)
	}
	t.merged[what] = m
	return m
}

// diffEnd is no tree: git diff-tree --stdin repeats such a line, which tells
// where the answer to the line before it ends.
const diffEnd = "end-of-answer\n"

// diff lists the files that differ between two trees.
func (t *treePipe) diff(a, b string) []string {
	pair := [2]string{a, b}
	files, ok := t.diffed[pair]
	if ok || a == b || !t.ask(t.diffs, a+" "+b+"\n"+diffEnd) {
		return files
	}
	// The line asked comes back first, but for a tree the repository lacks: of
	// that git says nothing.
	line, err := t.diffs.out.ReadString('\n')
	if line == diffEnd {
		err = fmt.Errorf("the repository lacks tree %s or %s", a, b)
	}
	for !t.failed(t.diffs, err) {
		var next []byte
		if next, err = t.diffs.out.Peek(len(diffEnd)); string(next) == diffEnd {
			_, err = t.diffs.out.Discard(len(next))
			break
		}
		if err == nil {
			files = append(files, t.field(t.diffs))
		}
	}
	t.failed(t.diffs, err)
	t.diffed[pair] = files
	return files
}
