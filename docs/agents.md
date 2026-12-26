# Working with graft

This guide describes the graft version that printed it. Project configuration
and task descriptions decide which operations are available.

## Tasks

Use `graft help` to see commands and the project's tasks and descriptions.
Use `graft tasks` to list building blocks too. Read `.graft.yaml` for details.
For projects with `verify.full`, use `graft verify` to see missing checks or
`graft verify --full` to check full runs on the exact tree.
Run `graft <task> -- args` to pass arguments to a task.
Use `graft -C <directory> <task>` to select a directory before the command.
If the project lacks a repeatable task, add one to `.graft.yaml` with a desc.
For a one-off command use `graft exec --heavy -- <cmd>` when it is heavy.
`graft cancel` lists what your session has waiting and running; `graft cancel
<pid>` stops one of them, also when the process that started it is gone.

## Approved release

`approved_release.dormant` lists `{key, reason}` for work included in an
approved version while its feature remains disabled. Optional `disabled_by`
names its flag or setting. Add `outside_version: <version name>` only with a
nonblank `disabled_by`; the name must match the target's `prefix` or
`version.match`. An outside entry applies only to its exact key and stands in
only for the item being in the version: open subtasks, umbrellas and the
freeze history are checked as without it. With `version`, a parent outside it
whose commits in the release are all of subtasks with linked entries is not
asked for a status. An entry is linked only while live work
(items with no dormant entry) of that same version goes out in the release
and the version is unreleased, unarchived and approved; the freeze uses the
same rule. An entry not linked follows the existing dormant rules: the item or
its parent must be in the selected or an approved version. Graft tells to
drop `outside_version` for every entry whose item has such a version among
its fix versions, with or without commits in the release. Its status need not be approved. Deploy,
release notes and sweep move dormant work through configured status
transitions just like other work; the dormant entry remains in the deploy
summary and release notes to explain why the shipped feature is disabled. The
`release_version` content check is not covered by this exception and may still
reject version items with no code in the range. Use `release_notes.jira.skip_keys`
for umbrella items that collect work from subtasks. Remove `outside_version`
when the task enters its version; remove the entry once the feature is on and
checked.

## Commit

`graft commit` stages changes, runs the gate and checks the staged content.
It can add a ticket key from the branch, commit and push to every remote.
Read a refusal and its hint, then fix the cause before trying again.
graft commit has no flag to skip a check. Flags that relax a safeguard elsewhere (deploy --unapproved, --past-freeze) are for the user's explicit word only.
When Git's pre-commit hook detects a commit finishing a merge, rebase,
cherry-pick or revert, it runs checks and the gate. For a conflict-free merge
commit, pre-commit does not run; post-merge runs the gate after the commit is
made, and skips it when the resulting HEAD has no second parent. With graft's hook active, a plain
`git commit` is refused unless the branch matches a glob in the user config's
`commit.local_branches`; there the hook runs checks only, without the gate,
version bump or push. Graft adds `Worker:` trailers for detected worker models;
write other trailers yourself. Graft normally pushes the refs it creates. Push
branches and tags made outside graft by hand; if a push fails, follow graft's
retry instructions.

## Merge

Run `graft merge <branch>` on the trunk to build a checked candidate in a
temporary worktree, push it to the primary remote and mirrors, then install
it with a fast-forward. Rebase is the default; `--mode merge` preserves the
source commits. For a public repository merge several branches into one with a
`git merge` for each: the leak check of the push refuses a merge commit with
more than two parents, and graft says so before the gate. Conflicts outside the
configured version file stop the operation. `merge.deps` runs after the gate
and content checks; `--no-deps` skips it and prints that, with the `--reason
<text>` when given. The repository lock stays held through the checks, so
`graft commit` waits. The source branch is not changed.

## Heavy

Heavy work shares a machine queue. The queue supplies the thread count through
`{threads}` and `GRAFT_THREADS`; use the count in parallel build and test tools.
On supported Linux systems heavy scopes have a memory ceiling; the default is
34% of RAM. Configure a task's `memory_max` or exec's `--memory-max` as needed.
A project can send heavy work to `remote_heavy`; `graft exec --heavy --local -- <cmd>`
keeps that command on this machine; use it only when the command needs
something this machine has and the host does not.
The remote receives selected environment variables, not the caller's entire
environment; use `--env` to pass another.

## Tests

Use the project's test task and pass runner arguments after `--`.
Tasks marked `tests: go` read Go's JSON events and report skipped tests.
For supported direct Go test commands, graft checks that each `-run` alternative
matched a test; complex expressions and some command forms are not checked.
Tasks marked `tests: jest` or `tests: playwright` read the JSON report at
`GRAFT_TEST_REPORT`. Configure the runner to write that file.
A task with `cache: tree` can reuse a pass on the same inputs. Use
`graft test --no-cache` to run it again when test is the task name.

## Stats and limits

`graft stats` shows recorded task resource use and timings.
`graft stats --tests` reports slow, skipped and flaky tests.
`graft stats --failures` shows recent failures and their captured reasons.
Filter reports with options shown by `graft stats -h`.
A program reads `graft queue --json`, `graft stats --journal <stats|admissions>` and
`run_variables` of `graft help --json`, not graft's own files.
Heavy memory ceilings depend on platform and available system support;
read the task output when graft reports that it cannot set one.

## Deploy

Read the target's configuration and `graft deploy -h` before deploying.
Run `graft deploy <target>` once in the foreground, without an external
`timeout` wrapper: the deploy script can invoke sudo and need someone available
to answer. For `confirm: sudo` without a terminal, graft retries fingerprint
confirmation until it succeeds, is canceled, the reader refuses 10 requests or
PAM refuses for a reason that cannot be retried. A reader held by another sudo, or an `fprintd-list` that does
not answer, is asked again and never ends the deploy; a wait that says `looks
busy` again and again may be a host whose sudo does not use the reader, so
check what holds it. It reports the elapsed wait every 10 minutes. On success it
runs the script; the wait itself has no time limit.
Use `graft deploy versions` to inspect each configured target's version and
commit when available. Create an environment-fix branch from its reported commit
only if that commit is known and available locally; otherwise determine its SHA
and fetch it before creating the branch.
`graft deploy check <target>` reports refusals without deploying.
Build the user-facing summary from its output; add what was done and why, and
risks the configuration cannot know.
Deploy checks required environment, a clean and published tree, required
versions, deployed state and configured release, window and integration rules.
It then runs dependencies, obtains configured confirmation, runs the script,
checks the tree and HEAD again, and records the deploy and release notes.
`graft deploy freeze <target>` shows an active freeze; supplying a version
can create one. `graft deploy thaw <target> [--reason <text>]` ends it.
`--redeploy`, `--unapproved` and `--past-freeze` change safeguards or allow
exceptions: use them only on the user's word.

## Worktrees

`graft worktree archive [--trunk <ref>] [--reason <text>] <branch>` tags a rejected branch before removing its local worktree; `--list [<RE>]` shows archived reasons and a repeated command resumes a partial push.
`graft worktree add <branch>` creates a worktree with configured setup.
`graft worktree sync` rebases its work onto the fresh trunk and preserves
uncommitted changes; conflicts can require manual resolution.
`graft worktree check <path>` reports whether removing a worktree loses data;
`--json --merged` adds whether its commits are in the trunk.
`graft worktree clean` reports candidates; `--apply` removes eligible trees
and branches, including eligible remote branches. Review before applying.
`graft worktree stale [--uncommitted 3h] [--unmerged 24h] [--trunk <ref>]` reports old
uncommitted files and work not merged into the local trunk across the project,
its worktrees and graft's worktree cache.
The stale report does not change refs, the index or worktrees, though its
content comparison may create unreachable Git objects like the clean report.
Inspection and the clean report are safe to run without asking;
coordinate changes to branches and removal with the user's instructions.

## Leaks

Keep private names and terms in the user config, not in a public repository.
The global pre-push hook checks outgoing commits when leaks are configured.
`graft leaks <revision>` scans existing commits using those rules.
Fix findings at their source and check both changes and commit messages.
