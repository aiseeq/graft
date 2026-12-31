# graft

One command line for the development workflow of every repository you work in,
in place of a Makefile and shell glue. graft is a single Go binary, and its core
needs no shell. What differs between projects lives in
[`.graft.yaml`](#graftyaml) at the repository root.

- `graft commit` checks the content, commits with the work item key taken from
  the branch name and pushes to every remote. `graft amend` does not push.
- `graft gate` runs the project's checks; commit and amend do not run it.
- `graft init` installs hooks that keep a plain `git commit` out and let git's
  own merges, rebases and cherry-picks through the content checks.
- `graft <task>` runs project tasks with dependencies and locks, background
  services, a disposable test database and pinned tools.

[Commands](#commands) lists the rest: merge, release, deploy, the event journal
and more. Heavy work of all projects waits in one queue of the machine (see
[Heavy tasks](#heavy-tasks)) or goes to another machine (see
[remote_heavy](#remote_heavy)).

## Install

```sh
git clone https://github.com/aiseeq/graft && cd graft
echo GRAFT_PILOT=$HOME/src/some-project > .env   # a project of yours that uses graft
go run . install    # builds, checks, runs the pilot's gate, atomically replaces ~/bin/graft
```

`install` runs graft's own gate and race tests, so it needs docker, a C
compiler and, on `PATH`, `glint` (`go run . tools install`), `staticcheck`
(`go install honnef.co/go/tools/cmd/staticcheck@latest`) and `tk`, a ticket
tool that is not public. A missing one fails the install. Without them use
`go install`, below.

Update with `git pull && go run . install` in the same checkout. Put `~/bin`
on `PATH`.

Every project's hooks run `~/bin/graft`, so `install` first runs the gate of
one project, the pilot, with the new binary. `GRAFT_PILOT` in `.env` (ignored
by git) names it. A failing gate refuses the installation; the installed graft
then runs the same gate only to show whether the failure is new. Without a
pilot `install` refuses. On a first install, or on a machine with no project
yet, skip it with `go run . install -- --no-pilot`.

`go install github.com/aiseeq/graft/v2@latest` works too, but puts a second
graft in GOBIN (`~/go/bin`). Hooks run whichever comes first on `PATH`, so keep
one.

graft needs git 2.31 or newer; `graft merge`, `graft worktree` and
`graft stats --value` need 2.36. A project can require a version with
`graft: ">=X.Y.Z"` in `.graft.yaml`, and an older graft refuses to work on it.
Keep the same graft version on every machine that shares a queue or runs
`remote_heavy` steps, and in the scripts a deploy runs: older versions do not
know newer commands and queue formats.

### User config

Settings of the person rather than of a project live in
`<user config dir>/graft/config.yaml` (`~/.config/graft/config.yaml` on Linux).
Every key is optional. An unknown key is an error. A command reads the file
once, so a change applies to the commands started after it.

```yaml
jira:
  env_file: ~/secrets/jira.env   # JIRA_BASE_URL, JIRA_EMAIL, JIRA_API_TOKEN for release notes
tools:
  bin_dir: ~/bin                 # where graft tools install puts binaries; absolute or ~/; default: GOBIN
leaks:                           # keep private names out of public repositories (see Checks)
  public_remotes: [github.com/someone/]       # required: a repository with a remote under one of these is public
  private_remotes: [github.com/someone/secret-tool]  # private even under a public prefix
  github_visibility: false       # true: ask gh whether a repository is public (see Checks)
  private_sources: [~/work/projectA]          # private projects: their Go declarations are private names
  terms_file: ~/.config/graft/private-terms   # "kind: regexp" per line: keys, domains, addresses, names
  min_name_length: 10            # default 10
  allow:
    - {term: SomeName, reason: why this name is fine everywhere}
worktree_clean:                  # what goes from the remotes by content (see Worktrees)
  authors: [you@example.com]     # your own author emails; none: only ancestors of the trunk go, whoever made them
  open_prs:                      # hosts other than GitHub: prints the branches open PRs come from and go to, one per line
    - {host: example.org, run: [list-open-prs, "{owner}", "{repo}"]}
load:                            # the queue of heavy tasks (see The load queue); 0 means the default
  threads: 4                     # default 4: {threads}, GRAFT_THREADS and GOMAXPROCS in heavy tasks
  settle: 10s                    # default 10s: window for the mean runnable count
  interval: 5s                   # default 5s: pause after an admission; 0.4 of it on a calm machine
  poll: 5s                       # default 5s; without a disk state source a shorter poll waits 5s too
  order: arrival                 # default arrival; cost: cheap tasks first
limits:                          # graft stats marks tasks over them, by median without the waits; a run over one says so as it ends
  gate: 1m                       # default 1m: the full gate
  task: 8m                       # default 8m: any other task
  commit: 10s                    # default 10s: commit or amend, waits and push included
  light: 10s                     # default 10s: boundary of a heavy command; a project cannot override this one
commit:
  local_branches: ['nightly/*']  # branches where plain git commit is allowed
modules:
  latest: [github.com/someone/, example.org/team/] # raise these modules before release and install
  foreign_go: false              # true: raise every other Go requirement too
remote_heavy:                    # another machine for heavy work (see remote_heavy)
  host: pc
  up: [pc-heavy, up]             # a program on PATH or an absolute path; ~ is not expanded
  run: [pc-heavy, run, --tree, "{root}", --]
install:
  hosts: [pc]                    # copy installed binaries to the same absolute path there
```

`leaks` needs `private_sources` or `terms_file`. Its remotes are written as
`host/path`, without a scheme or a user. A remote that matches a private prefix
is private whatever public prefix also matches.

A project's `limits` and `remote_heavy` override these, and its `remote_heavy`
replaces the user's as a whole.

`commit.local_branches` are branches whose commits stay on this machine until
the project merges them, such as edits a scheduled tool leaves for review. A
plain `git commit` there passes the hook after the secret and large-file checks:
no gate, no version bump, no push. The gate runs when the branch is merged (see
Hooks).

### Raising modules

`modules.latest` lists path prefixes of Go modules and npm git repositories.
Before `graft release`, and before an install task builds a binary, graft raises
matching dependencies to their latest versions. `graft gate` never raises them.

- **Go.** Requirements in tracked `go.mod` files go to the latest version the
  Go proxy settings show, then graft tidies the module and refreshes an
  existing vendor tree. A public proxy may answer `@latest` up to half an hour
  late, so list your prefixes in `GONOPROXY`:
  `go env -w GONOPROXY=example.com/you/*`.
- **npm.** Dependencies in `package.json` whose git URL is under a prefix and
  ends in a `#vX.Y.Z` tag. Ranges, shorthand specs, branches and commit hashes
  stay. An existing `package-lock.json` is refreshed too. npm must be installed.
- **`modules.foreign_go: true`** raises every other Go requirement within its
  major version. A version that conflicts with another module's requirement is
  left to Go. A failed raise, a downgrade, or a change of the `go` or
  `toolchain` directive is rolled back with a warning, and the raises of
  `modules.latest` stay. A tree with `vendor/modules.txt` skips this step.

A module with a `replace` is not raised. To hold a foreign module, add a
`replace` with no version on its left side: one for a single version stops
applying when Go raises the `require` transitively. An unknown latest version
(offline, say) is a warning and leaves the dependency alone.

graft makes the raise in a temporary worktree, commits it, gates that commit and
then fast-forwards the branch. The raise is dropped, with `graft: modules not
raised` and the reason, when its gate fails or when a changed local file
overlaps it; other local changes do not matter. Release and install then go on
with the original commit, and a release runs its full gate on it.

An install pushes the raised branch only when every push URL has that branch
exactly at the parent of the raise. Otherwise it warns and keeps the raise
local: reconcile the remote and run `git push <URL> <branch>`.

Nothing is raised:

- with `GRAFT_MODULES_HOLD=1`;
- on `deploy.hotfix.branches` and `version.build_branches`, which carry an
  approved candidate;
- on a branch that matches the project's `modules.hold_branches` globs, which
  hold modules and change nothing else;
- in an install at a commit with a version tag, which installs that release as
  it is;
- in an install task with [`verify: full`](#checking-tasks-and-run-records);
- a second time, in a `graft release` inside an install task.

## Heavy tasks

A task with `heavy: true`, a gate and `graft exec --heavy` share the machine
with every other project: they wait in one queue, run in their own memory
scope, and may go to another machine.

### The load queue

The queue lives in the user cache (`graft/load.lock`). Its head starts when all
of this holds:

- the mean number of runnable tasks over `load.settle`, and the 1-minute load
  average, are below `runnable`. The load average is also never allowed to reach
  the machine's thread count. Both limits are halved in akit's half mode
  (`busy --half`). A value equal to the limit blocks;
- the disk is not frozen, IO pressure is below `max_io_full`, and dirty plus
  writeback memory is below `max_dirty_mb`;
- memory pressure is not above `max_mem_some` while the machine swaps more than
  `max_swap_kbs` over `swap_window`. Swap in use alone does not block;
- the memory that the task will share with the running ones, that of their slice,
  is not short. It is when 95% of it is in use and cannot be evicted, or when it
  is 95% full, half of that cannot be evicted, and the tasks read back 64 MiB/s
  or more of what was. The wait names the largest tasks, also when the disk is
  busy with such reads of a slice the task does not go to;
- quiet mode is off. `busy --quiet-until TIME` or `busy --quiet DURATION` turns
  it on, `busy --quiet-off` ends it;
- the pause since the last admission is over. It lets the load of the admitted
  task show: `load.interval`, or 0.4 of it while the mean number of runnable
  tasks, over `load.settle` and over the last 3 seconds alike, is below 0.6 of
  the limit. Once the task admitted last has ended, the pause counts from the
  youngest one that still runs. What a task is expected to cost does not matter.

These limits are shared with akit's `busy` and belong in
`<user config dir>/akit/pressure.yaml`, not in `load:`; see the [keys and
defaults](https://github.com/aiseeq/akit/blob/main/pressure/limits.go).
`runnable` defaults to the thread count. A waiting task takes a change of the
file at its next measurement. graft refuses these keys under `load:`.

The count covers the whole machine, containers included. When the last minute
was clearly calm, one second of samples is enough instead of the whole
`load.settle`. A pause between two queue heads is filled from the
kernel's own counters (`/proc/schedstat`), so the next head does not start its
window anew. With the defaults, a steady queue starts up to 30 tasks a minute on
a calm machine and 12 near the limits. A task that starts using CPU late can
still push the machine over a limit; the queue then delays the next ones. A
longer `load.interval` spaces them wider.

A measure the system does not have is reported and skipped, but with a
`runnable` limit in force an unknown runnable count or load average blocks. The
disk state comes from `$XDG_RUNTIME_DIR/io-state.sock`; without it graft uses
`/proc/pressure/io` and says so.

A waiting task waits as long as it takes. The head of the queue says what it
waits for once a minute. A task behind others says once that it has not started,
how many are ahead and which is the first, and does not repeat it as the queue
moves or as it waits anew. If at least five tasks of a like forecast cost were
admitted in the last six hours, the line also gives their median and 90th
percentile wait. Every 30 minutes a `still waiting` line tells how many are ahead
by then. `graft queue` shows who holds the lock and what the head of the queue
waits for; [Heavy admission waits](#heavy-admission-waits) describes the journal.

A task whose output nobody reads (its pipe is full) leaves the queue at its turn
and comes back to its place when the output is read. The queues for the commit
and stack locks do the same, and say who is ahead in the same way; their `still
waiting` line comes every `lock.timeout` and every minute.

Heavy work inside an admitted task runs under the same admission.

**A task that starts others.** Under `remote_heavy` a heavy task that stays
here need not wait before its first steps. If it begins with
`deps`, a `task:` step or graft itself (`[bin/graft, gate]`, or a shell line that
is this one command), it takes its place in the queue and starts at once. The
steps sent to the host run meanwhile, and so do nested tasks that are neither
marked heavy nor heavy by their history. The task waits before the first thing
that needs this machine: a nested heavy task that stays here, `graft exec`, or any
other command, which graft cannot see into. If it ends earlier, its ticket is
withdrawn. `wait_s` counts only the time the task stood.

A graft in such a step takes no ticket. `GRAFT_ADMISSION` names a file that holds
`admitted` once the outer task is admitted; the nested graft waits for that word,
says what the outer task waits for, and queues for itself if that task is gone.
A task with `lock`, `test_db` or `confirm`, one of `verify.stack`, a rerun and
`--local` wait first, as any heavy task does. So does a task that reaches its
heavy work through a light task with one of the first four.

**Light gates.** A gate does not wait when each of its last 5 green, uncached
runs of the last 30 days used at most 2 CPU seconds and 300 MB, and no failed or
partly cached run between them used more. Changing the parts of `.graft.yaml`
the gate depends on resets that history. `version`, `ticket`, `push`, `checks`,
`commit`, `merge`, `deploy`, `release_notes`, `release`, `flags`, `limits` and
`worktree` do not. In a gate split between two machines the same
rule applies to the steps left here. The gate of `graft merge` runs in a new
work tree without such a history, so it is never light.

**`load.order: cost`** puts cheap tasks first. A ticket stands 60 seconds behind
its arrival for each CPU second the task is expected to use, an hour at most: a
task of 5 CPU seconds goes ahead of one of 2500 that came up to 55 minutes
earlier, and nothing waits behind tasks that came more than an hour later. The
order says only who is next; the load still decides when. Priority tasks go
first as before, and `order: arrival` returns the order of arrival for the
tasks that join from then on.

The steps of `graft merge` stand at their arrival whatever they cost: they hold
up work that is done. A project that merges with a script of its own gets the
same for `graft exec --heavy` with `GRAFT_QUEUE_FIRST="graft merge"` in its
environment. It is no priority and skips no limit.

The expected cost is the geometric mean of recent runs, from the first of these
that has enough of them:

1. the last 10 runs of the same command in the project, or of the same task with
   the same arguments, numbers and hashes in them aside: at least 1. Of a long
   command its first and last 120 characters count;
2. for `graft exec`, the last 30 runs of the same form in the repository
   (`go test -run ./api` whatever the test): at least 1; then of the same
   program and subcommand in any repository (`go test`), then of any
   `graft exec`: at least 2 each;
3. the last 30 runs of the task's profile: at least 1;
4. 60 CPU seconds.

A run costs its CPU time, or 0.3 of its own time without waits if that is more.
A failed run counts, an interrupted one and time on another machine do not. The
history lives 14 days.

### Priority

Priority tasks
from graft deploy use the same FIFO queue and move ahead of ordinary queued
tasks. The queue head that waits for the machine does not hold `load.lock`
while it waits, so a priority task is not stuck behind it. Priority tasks are
FIFO among themselves, and a steady stream of them can hold ordinary tasks back.
An ordinary task may start between two steps of a deploy.

| Source | Goes first | Skips the CPU limits |
|---|---|---|
| `graft deploy` and grafts its script starts | yes | no |
| `--past-load REASON` | yes | yes |
| `graft <task> --rerun [TEST]` | yes | yes, up to 10 minutes |
| akit's rush mode (`busy --rush`), its project only | yes | yes |

The admission interval, quiet mode, disk, writeback and memory checks apply to
all of them.

**Deploy.** `deploy.load_wait` is a budget that measures how long the deploy's
heavy tasks wait; parallel waits count once. When it is spent, graft says who
used it, records `budget_spent` and keeps waiting: the budget never fails or
starts a task. `deploy.load_wait.then` is ignored with a warning.

**`--past-load REASON`** works on `graft commit`, `merge`, `<task>`,
`run <task>`, `exec --heavy` and `deploy <target>`. On a `remote_heavy` host the
step takes the ordinary queue. Use it only on the user's explicit instruction,
only for the runs that instruction names, and make `REASON` point to it.

**`--rerun`** repeats the tests of the latest failure on this line of work (see
[Checking tasks and run records](#checking-tasks-and-run-records)). One rerun at
a time on the machine has the priority, and it runs here even under
`remote_heavy`. Another one uses ordinary placement. A rerun that
still waits after 10 minutes goes on in the ordinary queue; a running one
continues. Arguments after `--` make it an ordinary run. Dependencies and nested
tasks do not get the priority: a graft in a step queues for itself. The step has
`GRAFT_RERUN_ADMITTED=1` instead of `GRAFT_ADMITTED=1`, so a wrapper that sends
work elsewhere can tell that it was admitted to run here now.

**Rush** puts one project first until its ticket closes. It covers every work
tree of that project and does not hold other projects back beyond the queue
order. `busy --rush PROJECT --branch 'hotfix/*'` limits it to the trees on a
matching branch; the project's other trees count as other projects. A detached
HEAD is on no branch, but the runs that `graft merge` and a module raise start
carry their branch in `GRAFT_WORK_BRANCH`.

Quiet mode wins over rush and holds new heavy work of the rush project before
it takes locks or starts: `merge`, `deploy`, file-mode
`release --patch|--minor|--major`, a release that runs its own gate, a heavy
gate, tasks with heavy work in their graph, and `exec --heavy`. A handover and a
sweep wait too when the target has `release_notes.glint`. A command that had
already started or been admitted goes on, as do its children and git hooks. A
held command says so once a minute and goes on when quiet mode ends, or when rush
moves to another project.

### Threads

Heavy tasks (marked `heavy: true` or run with `--heavy`), gate steps and
`graft exec --heavy` get `load.threads` as `GOMAXPROCS`, which Go also takes as
the default `-p`. `{threads}` in their arguments and `GRAFT_THREADS` carry the
same number. It replaces the caller's `GOMAXPROCS`.

For such a step graft drops `-p` from the `GOFLAGS` it inherits, from the
environment or the go env file. The task's own `GOMAXPROCS` and `GOFLAGS` win. A
light step without `{threads}` keeps the environment's defaults.

In half mode a new heavy scope here also gets a CPU quota: half the `runnable`
limit (half the threads without one), and never more than the machine's threads.
`GOMAXPROCS` is then at most that quota, rounded up. Running tasks and the
`remote_heavy` host are not affected. This is Linux only.

### Memory

On Linux with a user systemd manager, heavy work runs in its own scope with a
memory ceiling and no swap, so a runaway build dies alone.

| Limit | Default | Change it with |
|---|---|---|
| `MemoryMax` of one scope | 34% of RAM | `memory_max: 12G` or `45%` in the task; `graft exec --heavy --memory-max` |
| `MemoryMax` of all heavy work of one slice | 50% of RAM | fixed; it also caps a larger scope |
| `TasksMax` of a new scope | 4096 | fixed |
| `IOWeight` of the slice | 10 | fixed |

Sizes take K, M, G (binary) or a percentage. A scope's ceiling only grows: a
nested heavy task with a larger one raises it.

When the kernel kills a process of the scope, the step fails even if it exited 0
(`graft exec` exits 125), and the error names the limit that was hit and the key
to raise:

    heavy scope graft-heavy-123.scope hit its memory ceiling 10.5 GiB (34% of RAM, the default): the kernel killed 1 process(es) during this step; to give it more, set memory_max of task test in .graft.yaml above 10.5 GiB

graft also reports process creations refused during the step; the limit may be
one inside the scope.

Work is not moved, and graft says `not moved`, `no memory ceiling` or `not
applied` with the reason, when it runs:

- in a service, or in a scope with its own memory or CPU limit;
- without a user systemd manager (no lingering and no login);
- in a sandbox without cgroups;
- on another system: `memory_max` and `--memory-max` are accepted and do
  nothing.

A scope that holds only graft (`systemd-run --scope graft …`) gets the ceiling
in place. Start it with `-p OOMPolicy=continue`, or the first kill stops graft
too. An agent session scope `agent-<name>-<pid>.scope` in `agents.slice` is left
even with its own memory ceiling, but not with a CPU limit.

Stopping the source scope stops the heavy work. A login session is different:
its heavy work goes on after the session ends, even with
`KillUserProcesses=yes`.

On a busy machine systemd may take long to start the scope. graft waits without
a limit and says so every 60 seconds. If systemd refuses, the task runs where it
is, with the reason and no ceiling.

`$XDG_RUNTIME_DIR/graft/heavy/<scope-name>` holds the task kind of each scope,
for monitors; files older than a day are pruned.

### Stopping a step

Ctrl-C, SIGTERM, an unignored SIGHUP, the loss of both output pipes and `graft
cancel` all end a step in the same order, within its session: SIGINT, 45 seconds
for the cleanup, SIGTERM, 10 seconds, SIGKILL. Shells, and processes that handle
only SIGTERM, get SIGTERM first. A second Ctrl-C ends the current wait. The
step's record says `cancelled`. A command that still waits for the machine stops
on the same signals. A deploy and the grafts it starts react to Ctrl-C only.

In `ssh host graft …` the loss of stdout alone is enough: of a client gone from a
shared connection (`ControlMaster`) sshd closes nothing else. So `ssh host graft
… | head -1` stops graft at the next output after `head` ends; `ssh host 'graft …
| head -1'` does not. A client gone before graft started stops it too. With its
output in a pipe of the remote shell, as in `ssh host 'graft … | tee log'`, graft
does not learn that the client is gone.

A stopped graft, a deploy too, drops the rest of its output once nobody has read
any for 3 seconds.

`go` does not remove its build directory when a signal stops it. graft removes
the directory if it finds a compiler, linker or vet of that `go` still running;
otherwise the directory stays.

A run whose caller died while its output stayed open goes on, because it looks
like one left in the background on purpose. `graft cancel` lists your waiting
and running commands, such runs too, and `graft cancel <pid>...` stops them.
Yours are those of the same agent session or, outside one, of the same terminal
or parent process. It refuses somebody else's run, a deploy, what runs inside
one, and a run that has started one.

### Processes left behind

On Linux every local command of a task and of `graft exec`, and
`test_db.migrate`, runs under a reaper (`graft-reap` in `ps`). When the command
ends, processes it left in its session get SIGTERM after 0.5 seconds and SIGKILL
2 seconds later. A server that must outlive its step has to leave the session
(`setsid`) or run under systemd. A process that is already ending as the command
ends, such as the pid 1 of a `bwrap` sandbox, is waited for, up to 2 seconds, so
that its CPU time is counted. The CPU time of a sandbox stopped by a signal or a
time limit is not, nor that of processes still running in one when its command
ends.
`graft reap -- <command> [args]` does the same for any command, but passes
SIGTERM to that command alone and, once it ends, kills what is left at once.

### One-off commands

`graft exec --heavy -- <command> [args]` runs a command that is no task through
the same queue, in the current directory. Without `--heavy` a light command
starts at once and is only recorded; graft refuses one it takes for heavy.
A Go command, or a group of `mut`, in a copy of the project without a directory
its `go.work` uses is refused at once: `graft worktree add <branch>` makes a worktree with its
neighbours.
`graft stats --task exec` lists both.

Taken for heavy are `go test`, `go build`, `go vet`, `playwright test` and
`jest` from the first run, and any other program whose history shows it. A form
of the command (`go test -run ./api`) counts as light after 5 runs here in this
repository, if nine in ten took under 80% of `limits.light` in time and in CPU.
The rules for tasks are in [Light and heavy commands](#light-and-heavy-commands).

| Exit status | Meaning |
|---|---|
| the command's own | it ran; 128 plus the signal when a signal ended it |
| 75 | graft refused a command it takes for heavy: add `--heavy`. A command's own 75 becomes 1 without `--heavy` |
| 125 | graft failed: usage, config, the queue, `remote_heavy`, an interrupt, the memory ceiling |
| 126, 127 | the command could not start, or was not found, with a line `graft: exec: start <command>: …` |

On a `remote_heavy` host the status is the one `run` gives, so a failing `ssh`
says 255. `--cores <n>` is accepted for compatibility and changes nothing.

`graft exec --heavy -- graft <task>` queues the inner task once, as heavy, even
if `.graft.yaml` does not mark it so. Other graft commands started this way run
without an admission; `gate` takes its own.

A wrapper on `PATH`, such as a script named `go` that runs `graft exec --heavy --
go "$@"`, gets each command queued once. A command it hands back while graft is
already running it, and what graft or the program of `remote_heavy` asks `go`
itself, go at once to the next `go` on `PATH`. If there is none, `graft exec`
exits 125 and names the wrapper. It also exits so when ten `graft exec` commands
run one under another: a wrapper that adds a flag makes a new command each time.
Such a wrapper must start the real program by its full path.

## remote_heavy

`remote_heavy` names another machine for heavy work. Put it in `.graft.yaml` for
one project or in the user config for all; the project's section replaces the
user's.

```yaml
remote_heavy:
  host: pc                             # required: the machine's name in messages and stats
  up: [pc-heavy, up]                   # required: exits 0 within 30s when the host takes commands
  run: [pc-heavy, run, --tree, "{root}", --] # required: carries the tree and runs the appended command
  run_git: [pc-heavy, run, --with-git, --tree, "{root}", --] # optional: the same with Git metadata
  git: false                           # true: run itself carries Git metadata; not together with run_git
  test_db: [ssh, -o, BatchMode=yes, pc, graft, testdb, server] # optional: brings the test database up there
  queue: [ssh, -o, BatchMode=yes, pc, graft, queue, --json] # optional: a task stays here while the host has much more work queued
  programs: [mutator]                  # optional: programs of the home directory that may go
  threads: 16                          # {threads}, GRAFT_THREADS and GOMAXPROCS there; 0: unset, and {threads} is refused
  when: always                         # the default and the only value
  broken_exit: 125                     # run's status for a broken path; default: 125 in the user config, none in a project
```

graft decides where a step runs; `run`, a program of yours (`pc-heavy` here),
carries the tree and runs the command. It has to:

- copy the work tree, with uncommitted changes and without deleted files, to the
  same absolute path on the host: the check of written files, `test_db`,
  `worktree.link` and glint name it by that path;
- run the words graft appends, in the directory `run` was started in. They begin
  with `env NAME=value …` or `sh -c …`, not with the step's own command. Keep
  each word whole: `ssh` joins its arguments into one shell line, so quote them;
- pass stdout and stderr through unchanged and apart, since graft reads its own
  marks from stderr, and exit with the command's status.

Name the program by a word on `PATH` or an absolute path. graft does not expand
`~`, and looks a relative path up from the directory it starts the program in:
the work tree root for `up` and for a `run` without `{root}`, the step's own
directory for a `run` with it.

`worker pc` below is one such client, a separate program that is not part of
graft.

A step stopped here gives `run` the signals of
[Stopping a step](#stopping-a-step), so `run` has 45 seconds to take its work
off the host. `up` runs once per graft, for the first task that could go there.
An unmarked task inside a task on the host usually follows it there (see
[Tasks](#tasks)).

### When a step goes to the host

| `remote_heavy` | What goes |
|---|---|
| the project's | every heavy task and `exec --heavy` that needs no local files or data |
| the user's | the same, but only steps in which graft finds nothing that needs this machine |

graft chooses at the start and does not move running work. A heavy task says
where it runs: `graft: build: heavy, on pc`, or
`graft: build: heavy, on this machine: <why>`.

With `queue`, a heavy task or `exec --heavy` that may go to the host stays here
while the host has 3 minutes of work or more in its queue and this machine less
than half of that: `pc has 11m0s of work queued, this machine 40s`. The work is
the expected cost of the queued tasks (`load.order: cost` on both machines; 60
core seconds for a task of unknown cost) divided by the physical cores, plus the
tasks placed in the last 15 seconds. graft adds `--cost <key>` to `queue` for
each command of the task, and the host answers what it cost there. The queue
here counts double, as other programs take a part of this machine, and lasts no
less than its oldest task has waited. The task then
waits for this machine's admission and does not move again, and all it starts
stays with it. A part left here takes the admission its bound outer task waits for,
and the rest of that task stays too. A task inside an admitted one that stays
here waits for an admission of its own. A gate is compared once,
before it is split: left here, it runs here whole. The steps of a deploy or a rush, and a task
without `heavy: true` still go to the host. When
`queue` fails or takes 10 seconds, the task goes to the host and says why. Set
`queue` once both machines have a graft that knows it: an older one refuses the
key.

A task or command stays here when:

- the task has `remote: false`, or the caller uses `graft exec --heavy --local`
  or sets `GRAFT_HEAVY=local` (any other value is an error). `--local` holds the
  command itself: nested project tasks still follow their own rule.
  When nothing else keeps the command here, graft says that it would go to the
  host without `--local`, with `--env NAME` for a caller's variable, and gives
  the call ready to paste;
- it is in `stack.tasks` or `stack.build`: the shared stack is on this machine;
- it reads `.env` keys, or a `${KEY}` that is neither its own variable nor
  `GRAFT_VERSION` (nor `GRAFT_TEST_REPORT` in a task with a report file);
- it reads the commit message file in a gate, or a Playwright report;
- it uses the test database and the host cannot provide one (see
  [Test database on the host](#test-database-on-the-host));
- `cache.files` names a file outside the tree, unless it is in a `worktree.link`
  directory that goes along. Such a file, and an ignored one in the tree, must
  have the same SHA-256 on the host, or the step comes back here;
- it runs in a subdirectory and `run` has no `{root}`;
- its work tree is the home directory, or there is no git work tree;
- it is `graft exec --heavy` under the user's `remote_heavy` and its standard
  input is a pipe or a file that is not empty: the host does not get it. Add
  `< /dev/null` to a command that does not read it, as in a `while read` loop;
- `up` failed: the reason has its first line of output.

Outside git one case still goes: a plain `go test` or `go vet` in the root of
your own self-contained Go module. The module must have no `go.work` in or above
it, no local `replace`, no symlink that leads out, no top-level `out` or
`pc-out`, nothing named like a key, password or token (`.env`, private keys,
`.netrc`, `credentials/`, a nested `.git` and the like), and at most 20000
entries and 256 MiB. `-C`, `-modfile` (in `GOFLAGS` too), a `GOWORK` other than
`off`, a package above the directory, or a test that names an existing file
above the module keeps it here; graft does not see a path that the code
computes. The line that says the run stays here names the first of these it
finds, such as `testdata/x.env` or `-modfile`. **A secret under an ordinary file
name is sent.**

### What keeps a step here

Under the user's `remote_heavy` graft reads each step, with its arguments, shell
text and the scripts it starts, and keeps it here when it:

- is an install or service step;
- runs `docker`, `docker-compose`, `podman`, `nerdctl`, `systemctl`,
  `journalctl`, `sudo`, `ssh`, `scp`, `rsync`, `curl`, `wget`, `psql`,
  `pg_dump`, `mysql` or `redis-cli`: they may need the services, keys or
  databases of this machine;
- runs `graft` or `worker` as a command, which place their own heavy work. In a
  comment, a message or a path these are only words;
- runs a program from the home directory, which the host hides. Exceptions:
  `go`, `gofmt`, and, while the host has the copy `install.hosts` recorded for
  it, `glint` and what `programs` names. List there a program that reads the
  work tree and its arguments and nothing else of this machine;
- names `~`, `$HOME` or an absolute path outside the tree, except system paths
  (`/usr/`, `/bin/`, `/etc/`, `/dev/null` and the like), names a path up out of
  the tree (`mv x ../`), or starts a script outside the tree;
- redirects output to a file, or uses `tee` with one. A target in a variable
  (`> "$log"`), or in a directory only the run knows, does not count;
- runs a program with `go run`, which may need this machine. Exception: a
  package of `go_run.remote` in `.graft.yaml`, unless the step, a script or a
  Makefile it reads or the task's `env` also names `localhost` or a path up out
  of the tree in a flag, a variable or a redirection;
- writes files: `go build`, `go install`, `go generate`, `go mod`,
  `go get`, `go fix` without `-diff`, `gofmt -w`, `goimports -w`, or `go test`
  and `go vet` with an output flag (`-o`, `-c`, `-coverprofile` and other
  profiles, `-trace`, `-outputdir`, `-fuzz`, `-mod=mod`). `go build` and
  `go test -c` go when `-o` names `/dev/null` or what `mktemp` made, and
  `go build` also with a `...` pattern and no `-o`;
- is not a go command, and a `worktree.link` path is a link out of the tree to
  anything but the same directory of the main work tree (see
  [below](#files-git-and-glint-on-the-host));
- starts a script graft cannot read: its name or text is in an unset variable,
  it comes from a pipe, it does not parse, or it is more than 8 scripts deep.

graft follows shells and their wrappers (`env`, `timeout`, `nice`, `xargs`),
`source`, `eval`, here-documents and Makefiles. In Python, Node, Perl and Ruby
it only looks for the same words, in script files and in the code of `-c` and
`-e`.

**These go to the host unread:** a file sourced by a computed name, a program in
a variable (`"$GO" test`), what an unknown launcher starts (`xvfb-run`,
`parallel`, `hyperfine`), a command built with `set --`, `read` or `printf -v`,
an alias, a Makefile included through a variable, the scripts that the code of
`-c` and `-e` of other languages starts, and a script that does not exist yet.
Nor does graft count as a write a `>` or a `go` command inside `eval`, `trap`, a
string, a data here-document, an `awk` program or a script of another language.
If such a step needs this machine, give the task `remote: false`.

When a command of `graft exec --heavy` stays here only because of how it is
written, a line before the queue gives the call that goes to the host, with the
same `--env NAME`; the run itself is not changed. For a script of `bash -c`
with a log outside the tree exec goes into the script, before the logged
command: `bash -c 'COMMAND > LOG 2>&1; rc=$?'` becomes
`bash -c 'graft exec --heavy -- bash -c "COMMAND 2>&1" > LOG; rc=$?'`. So the
log is written here and has no lines of graft, and `cd` and the exit code are
the script's as before. There is no such line when exec is given an input, and
for a script when it sets a variable before the logged command, feeds that
command through a pipe or `<`, or runs beside it anything but `cd`, `set` and
small commands such as `echo`, `mkdir`, `grep` and `tail`: a build or a `sort`
would run here outside the queue.

A script outside the tree can go as text:
`graft exec --heavy -- bash -c "$(cat /var/tmp/x.sh)"`. It must keep its
temporary files in `mktemp -d` and print its result. graft prints this command
when it would work.

### Files, Git and glint on the host

**Files stay on the host.** Under the user's `remote_heavy`, with `{root}` in
`run`, graft notices files a step created, changed or deleted in the tree there.
It then runs that step again here and the later steps of the task after it, but
not the earlier ones:
`pc exited 0 and wrote files there: a.txt, running here`. For 3 days after that
the step starts here at once, in every work tree of the repository, then the
host is tried again. So the first time an effect outside the tree happens twice:
give such a task, and one whose files are needed here, `remote: false`. If only a
part of the task writes, make that part a task of its own.

- A file that the step changed and put back as it was is no write: up to 1000
  regular files and 256 MiB are compared by type, permissions, size and SHA-256.
  If such a file has changed here meanwhile, the step runs here this once.
- Tool caches do not count: `__pycache__`, `.pytest_cache`, `.mypy_cache`,
  `.ruff_cache`, `node_modules/.cache`, `.eslintcache` and the `*.tsbuildinfo`
  of an incremental `tsc`.
- Writes outside the tree, and permission changes of a directory, are not
  noticed. A task with `remote: true`, and any task of a project's own
  `remote_heavy`, is not checked.
- Without `{root}` graft cannot check this, and only `go test` and `go vet`
  without output flags go.

**`worktree.link`.** A linked directory, `node_modules` say, goes along when the
link leads to the same directory of the repository's main work tree. That must
be a real directory with no link above it, and the links in its first two levels
must stay inside the main tree. graft names it in the file of `WORKER_PC_TREES`,
which `run` must read, as `worker pc` does; a step that does not find it on the
host runs here. A task or caller that sets `WORKER_PC_TREES` itself keeps the
step here.

**Git.** By default the host's copy has no `.git`. Under the user's
`remote_heavy` graft looks for steps that need it:

- `run_git` is a second command that carries Git metadata. Steps that mention
  `git` or `.git`, and those that run what `programs` or `go_run.remote` name,
  use it; a step that turns out to need Git is repeated once with it and
  remembered for the repository for 15 days. After one `go test` under
  `graft exec` needed Git, all of them in that repository use `run_git`. In a
  tree without a Git repository the step runs here.
- Without `run_git`, such steps stay here. If git on the host fails because
  there is no repository, the step runs here and stays here for 15 days.
- With `git: true`, `run` always carries the metadata and none of this applies.
  Changes to Git metadata, except the index, count as writes.

A step that reads `.git` directly or calls git by an absolute path is not
noticed and may give a different result there.

**glint check** goes only when the glint found here has the same SHA-256 as the
copy `install.hosts` recorded for that host. A glint replaced by hand on the
host is not noticed. graft sends glint's user configuration and its
`tickets_dir` along, also through `WORKER_PC_TREES`: without it the host must
have the same configuration, or the step runs here. It also stays here with
`--cpuprofile`, a relative path to glint, a `GOWORK` or `go.work` module outside
the tree, a glint configuration above it or linked from outside it, a Markdown
file or link that leads out of it, or a `worktree.link` directory that cannot go
along, even in a task with `remote: true`. A configuration that `extends` a file
outside the tree is not noticed: glint on the host fails if it has no such file,
and may give another result if it has a different one. graft takes the links
from `glint md-links`; if that command fails, as in a glint before 1.87.0, a
tree with Markdown files keeps the step here. A glint started from a shell or a
nested graft is not checked: with `remote: true` that is yours to keep here.

**A jest report** (`tests: jest`) comes back with the step. If it is missing or
damaged, the step runs here again.

### Environment on the host

The step gets the task's `env`, the threads, and the caller's `GOOS`, `GOARCH`,
`GOFLAGS`, `CGO_ENABLED` and `GOEXPERIMENT`. **Other variables of the caller
stay here**, `TMPDIR` too: `FLAG=1 graft exec --heavy -- go test ./...` does not
see `FLAG`. Pass one with `--env FLAG` (repeatable), or keep the run here with
`--local`. With `threads` set, graft's `GOFLAGS` replaces the host's own.

A step on this machine gets the caller's whole environment, with `GOCACHE` and
`GOMODCACHE` from `go env`: a test that sets another `HOME` and builds a program
uses the same Go caches. A task whose `env` moves a cache keeps its choice.

Passed values are visible in `ps` on the host. A word with `{env}` in `run`,
such as `--env={env}` for `worker pc`, passes them by name instead.

graft sets `GRAFT_HEAVY=local` and `GRAFT_HEAVY_BY` there, so nested heavy work
stays on the host. Clear both if you clear one.

### Test database on the host

With `remote_heavy.test_db`, a task with `test_db: true` and
`graft exec --heavy --test-db` go to the host too. graft runs the command once,
outside `run`'s sandbox, with the server part of `test_db` as JSON on stdin; it
must print the port, or for a socket its directory. `graft testdb server` does
this. The graft on the host then migrates that server from the tree and gives
the step its DSN; a DSN already in the host's environment is used as is.

A database on a socket (`test_db.socket: true`) goes one of two ways:

- Name `{test_db}` in `run` and in `run_git`, in the word that opens a directory
  to the sandbox: `--testdb-socket={test_db}` for `worker pc`. The JSON has
  `socket: true`, the command prints the absolute directory of the socket, and
  the step uses the container the config names, as tasks started on the host do.
  The word disappears from the steps of other tasks. Install a graft that knows
  it on both machines first: an older one runs every heavy step here.
- Without `{test_db}` the JSON has `free_port: true`, and the server listens on
  a TCP port in a container of its own, `<container>-port`. A task that checks
  the socket itself needs `remote: false`.

After changing `settings` or `tmpfs`, or moving from the port to the socket,
remove the old container on the host: `docker rm -f -v <container>`, with
`-port` for the one on a port. It fails the steps that use it at the moment; the
next step makes it anew. `graft testdb recreate` here recreates the one of this
machine only.

- `run` must name `{root}`, and the host's graft must be no older than this one:
  use `install.hosts`.
- The task stays here with `test_db.remote: false`, or when the command fails,
  prints no address or takes longer than `ready_timeout` plus 5 minutes.
- Once the step has started, a server that cannot be reached or migrated fails
  the task.
- The container stays up. `db_cpu_s` and `db_mem_mb` are absent for such a task.

### The gate on two machines

A project's own `remote_heavy` places the gate's checks as it places heavy
tasks. With the user's `remote_heavy`, graft splits the gate by step: `go vet`,
`go fix -diff`, `staticcheck` and task steps that need nothing here go to the
host, unless the task has `remote: false`. The `go test`, `go vet` and `glint
check` steps of a task go one by one. Another process or shell step goes only
when it is the task's single step and the task has no deps.

`gofmt`, `lex`, steps written in `gate:`, installs and services run here. Local
steps wait for the machine, and the gate does not hold it while a step runs on
the host. Small checks do not wait: `gofmt` over at most 20 MiB of Go with no
file over 1 MiB, `lex` over at most 2 codices, and a task light by at least
five of its own runs here, unless it has deps or runs other tasks or graft.

`staticcheck` from the host is used only when its version, Go, target and
changed lines match those here. Otherwise it runs here and says why.

When the host's queue does not admit a step in time (`queue_timeout` in the
status file), only that step runs here. After a broken path the later steps of
the gate run here too. Without a status file a queue timeout counts as a broken
path.

**Steps at the same time.** `alongside: true` on a `{task: …}` step of `gate:`
runs it at the same time as the task step before it; several in a row run all
together. Each keeps its own place in the host's queue, so a long queue can
still bring them in one after the other. They run at once only in a gate split
by step and only when all of their steps go to the host; otherwise they run in
turn and a line says why. The output of the first is live, and that of each
other one follows it as a whole. The first failure stops the rest. The gate
counts as waiting only while none of them works.

The tasks must not depend on each other, which graft cannot check: neither may
read what the other writes. The config is refused when they share a task in
their deps or steps, or when one of them has `confirm`, `test_db`, a write
`lock`, an install or a service step.

### When the host fails

A failed command on the host is the task's failure and is not repeated, except
for the steps that wrote files there, needed Git or lost their jest report. A
broken path is different: the task runs here, through the queue. graft knows a
broken path in one of two ways.

**By `broken_exit`.** `run` exits with that status when it could not carry the
command or the host did not admit it in time. A command that itself exits with
it (125 from `graft exec`, `docker run`, `timeout`) looks the same, and **the
whole task runs again here**. If a project's steps must not run twice, leave
`broken_exit` out, or use a status its commands never return.

**By a status file.** `run` and `run_git` name `{status}`, a path where the
program writes a JSON object before it exits; for `worker pc` that is
`--status-file "{status}"`. All five fields are required:

```json
{"started": true, "reason": "ok", "stage": "run", "queue_wait_ms": 0, "exit": 1}
```

`started` says that the command may have started, `reason` is `ok` when it ran to
its end with any status, and `exit` is 0 to 255. `error` may add a text. graft
then goes by it:

- not started: the step takes the local queue, unless an earlier step of the
  task has already started on the host: then the task fails;
- started, reason `ok`: the exit status is the command's, 125 included;
- started, another reason: the step fails with `исход на PC: <reason>`;
- no readable file: the step fails with `исход на PC неизвестен`.

A step that started, or may have started, is not repeated because of the path.
With reason `ok` it still runs again here if it wrote files there, needed Git or
lost its jest report.

Broken paths are logged in `<user cache dir>/graft/remote-broken.jsonl`.

To wait on both machines at once, add `--control-fd "{control}"`:

```yaml
run: [worker, pc, --queue-timeout, 3m, --status-file, "{status}", --control-fd, "{control}", --tree, "{root}", --]
run_git: [worker, pc, --queue-timeout, 3m, --status-file, "{status}", --control-fd, "{control}", --tree, "{root}", --git, --]
```

After the host's queue refuses a step, it keeps its place in the local queue
while graft tries the host again every 60–75 seconds. The first machine to admit
it wins. The command starts once the host has admitted it, so a graft inside it
does not wait there again.

`--queue-first={first}` puts the steps of a rush project and of a deploy ahead of
the ordinary ones in the host's queue; among themselves they go by arrival. A
rush step also passes the host's CPU load limit, as it does here; disk, memory,
writeback, quiet mode, freezes and `load.interval` still hold it. A deploy step
waits for the CPU load too. The host learns of the rush when the step joins its
queue, so a step already there keeps it if the rush ends. A step of `graft merge`
is no priority: under `load.order: cost` its ticket stands at its arrival, with
no delay for its cost. For other steps the whole word is dropped.

Placeholder rules: `{control}` needs `{status}`; `{env}`, `{first}` and
`{test_db}` go before `--`; `run` and `run_git` must name the same placeholders.

## Commands

`graft help` lists the commands and tasks of the current project, and `graft
help <command>` or `graft <command> -h` prints the flags, details and exit
codes of one command. `-C <directory>` goes before the command and runs it, or
a task, as if graft had been started there. With several `-C`, each relative
path starts from the directory the previous one selected.

Unless its section or its help says otherwise, a command exits with 0 when done,
1 when it refused or a step failed, 2 for wrong arguments and 75 when heavy work
needs `--heavy`.

| Command | What it does |
|---|---|
| `graft commit -m "fix: ..."` | check the content, bump the patch version (version mode `file`), commit and push to every remote; it runs neither the gate nor `merge.deps` ([steps](#graft-commit-step-by-step)) |
| `graft commit --minor` / `--major` | the same with a minor or major bump (version mode `file` only) |
| `graft commit -F msg.txt` / `-F -` | take the message from a file or from stdin; CRLF becomes LF and blank space around the text is cut |
| `graft commit --allow-empty -m "chore: link PROJ-123 …"` | push an empty commit that only links a work item, without a version bump |
| `graft amend [--reset-author]` | fold the work into the last commit after the same content checks, without a push. It refuses a published commit, unless only branches of `push.force_with_lease` have it, and a clean tree. `--reset-author` sets the author to your current Git identity and works on a clean tree too |
| `graft gate` | run the full gate ([The gate](#the-gate)) |
| `graft merge [--mode rebase\|merge] [--no-deps [--reason TEXT]] [-m MESSAGE] [--past-load REASON] <branch>` | check a branch merged into the trunk, push the result and move the local trunk ([graft merge](#graft-merge)) |
| `graft release` | raise modules (only `go.mod`, `go.sum`, `go.work.sum`, `vendor/` and `package.json` or `package-lock.json` change), run the gate, push the branch and the version tag ([graft release](#graft-release)) |
| `graft release --patch` / `--minor` / `--major` | the same for a new version: version mode `file` commits it first, in `git-tag` mode `--patch` is the default |
| `graft release --version X.Y.Z` | choose the exact next tag (version mode `git-tag` only) |
| `graft version` | print the project version |
| `graft version --describe` | print the build identity for stamping binaries: `v1.4.0-3-gabc1234[-dirty]`, `1.4.0[-dirty]` in mode `file`, `v0.0.0-<commits>-g<hash>` without a tag |
| `graft version bump [--minor\|--major]` | raise the version in the version file and its synced files without a commit, for a script that puts the bump into its own commit; the next `graft commit` raises it again |
| `graft init` | install the hooks, create `.env` from `dotenv_template` when it is missing, install the pinned tools that fail their check; safe to repeat |
| `graft verify [--full]` | show which checks passed on this tree and which runs are missing; starts nothing ([Checking tasks](#checking-tasks-and-run-records)) |
| `graft verify <task>…` | fail unless each of these tasks has passed on its inputs as they are now, and print what to run; starts no task ([Named tasks](#checking-tasks-and-run-records)) |
| `graft check [--secrets \| --ignored-sources]` | check the staged content and new ignore rules; `--secrets` scans for secrets alone, `--ignored-sources` audits all ignored sources. Works without `.graft.yaml` |
| `graft leaks <revision>…` | scan commits and their messages for the private names and terms of the user config; merge commits need Git 2.36 or newer |
| `graft hook pre-commit` / `prepare-commit-msg` / `post-merge` | what the [installed hooks](#hooks) call |
| `graft <task> [-- args]` / `graft run <task> [-- args]` | run a task with its deps; `--rerun [TEST]` repeats its failed tests one by one |
| `graft tasks` | list every task, building blocks included |
| `graft start` / `stop` / `restart [service]` | background services, all of them without a name |
| `graft logs <service> [--lines N] [-f]` | the end of a service's journal; `-f` follows it |
| `graft status` | services, the test database, held locks |
| `graft locks` / `graft queue` | who holds graft's locks, and what the head of the heavy queue waits for |
| `graft queue --json` | who waits for this machine, for programs, see below |
| `graft cancel [<pid>...]` | list the graft commands you started that wait or run, or stop the named ones ([Stopping a step](#stopping-a-step)). A release past its gate still finishes its tag and push, so the answer `ended` does not say whether the work was done |
| `graft exec [--heavy [--past-load REASON] [--local] [--test-db] [--env <name>]... [--cores <n>] [--memory-max <value>]] -- <command> [args]` | run a command that is no task ([One-off commands](#one-off-commands)) |
| `graft reap -- <command> [args]` | run a command and stop the processes it leaves behind ([Processes left behind](#processes-left-behind)) |
| `graft stats [--failures\|--refused] [--since 7d] [--until <time>] [--project <root>\|--all] [--task <name>]` | recorded resource use and recent failures ([Resource stats](#resource-stats)) |
| `graft stats --admissions [--pc-admissions <file>] [--since 7d] [--until <time>]` | [heavy admission waits](#heavy-admission-waits) of all projects on this machine |
| `graft stats --journal <stats\|admissions> [--since 7d] [--until <time>]` | the journal's lines of the period as written, oldest first, rotated copies included |
| `graft deploy [--redeploy] [--take-back --reason TEXT] [--unapproved] [--past-freeze REASON] [--glint-ticket KEY] <target> [-- args]` | run the project's deploy script between graft's checks |
| `graft deploy check <target>` | say what `graft deploy <target>` would refuse now, with exit code 1 when it would; changes nothing |
| `graft deploy versions` | the version, commit and remote branches of each target |
| `graft deploy status <target>` / `logs <target> [--lines N] [--grep RE]` | run the target's own status or logs command |
| `graft deploy freeze <target> [Jira version]` | cut and push the freeze branch and tag; without a version, show the active freeze |
| `graft deploy thaw <target> [--reason REASON]` | end the active freeze and remove its tags from every remote |
| `graft deploy check-head` | for deploy scripts: check that HEAD is still the commit being deployed |
| `graft flags [status]` | say whether open journal events exist that no exception mutes |
| `graft flags show <id>` | print one event; a prefix is enough while one open event has it, a closed event needs its full UUID |
| `graft flags ack <id> [--reason R]` | close an open event |
| `graft flags mute <id> [--reason R] [--match S] [--in subject\|body\|key] [--all-envs]` | add an exception for the event and close it |
| `graft testdb up` / `down` / `status` / `recreate` | manage the disposable test PostgreSQL |
| `graft testdb server` | bring up the server described by a `test_db` JSON on stdin and print its port or the directory of its socket: what `remote_heavy.test_db` runs on the host |
| `graft worktree add [--trunk <ref>] <branch> [<base>]` | make a worktree under the user's cache |
| `graft worktree sync [--trunk <ref>] [--push]` | move this worktree's work onto the fresh trunk; `--push` updates its upstream |
| `graft worktree clean [--apply] [--trunk <ref>] [--min-age 1h] [--in <directory>]...` | list the worktrees and branches, or with `--apply` remove those whose work is in the trunk |
| `graft worktree check [--trunk <ref>] [--json [--merged]] <path>` | say what data would be lost with this worktree; removes nothing |
| `graft worktree stale [--here] [--uncommitted 3h] [--unmerged 24h] [--trunk <ref>] [--in <directory>]...` | report old uncommitted and unmerged work; changes nothing |
| `graft worktree archive [--trunk <ref>] [--name <slug>] [--reason <text>] <branch>` / `graft worktree archive --list [<RE>]` | tag a rejected branch with the reason and remove it, or list the archived ones |
| `graft tools [install]` | check the pinned tools, or install those that fail |
| `graft gocache trim [--older 25h] [--apply] [--max-wait 4h] [--free-below SIZE]` | remove old entries of the [Go build cache](#go-build-cache) |
| `graft help --json` | the same list for programs, see below |
| `graft --version` | print graft's own version |

`graft help --json` prints one object: `tool`, `version`, `global_flags`,
`global_value_flags`, `commands` (each with `path`, `flags`, `value_flags`,
`desc`, `rest`), `tasks`, `heavy_tasks`, `test_db_tasks` (task to the variable
that gets its database address), `test_db_var`, `run_variables` and
`tasks_error`. When `tasks_error` is set, the lists of tasks are empty.

`run_variables` is for a program that starts a graft of its own from a step.
`unset` names the variables of the run around it: remove them for a graft that
is nobody's child. `shared` (`name`, `note`) are those graft sets that may also
be set without it, so do not remove them unconditionally.

`graft queue --json` prints `cores`, the physical cores of the machine, and
`waits`, the tickets of the heavy queue head first, then the processes quiet
mode holds during a rush: `kind` (`ticket` or `rush`), `pid` (0 when the ticket
names none), `alive` (false for what a dead process left), `holder` of a ticket,
`queued`, since when it waits (absent when the ticket does not say), and its
`core_s`, the expected core seconds under `load.order: cost`,
`project` and `ticket` of a rush. It removes nothing. With `--cost <key>`, as
often as there are commands, it also prints `costs`, what this machine expects of
each: `core_s` and `by`, whose runs tell it (`none` without any). The keys are
those another graft names its commands by.

`heavy_tasks` holds the tasks marked `heavy: true`, also those that graft lets
past the queue as light by their history. A light task whose deps or inner
tasks are heavy is not there: `graft <name>` refuses it unless they hit the
cache, so run it as `graft <name> --heavy`. The gate is no task and is not
listed; it takes its own admission.

### graft merge

Run `graft merge <branch>` on the local trunk. The trunk is the HEAD branch of
`deploy.remote` or of the only remote; if graft says that it is not set, run
`git remote set-head origin --auto`. The merge

1. fetches the push remotes;
2. builds the result in a temporary worktree, with the `go.work` neighbours
   linked as for `graft worktree add`;
3. runs the gate and the content checks with the result's `.graft.yaml`;
4. runs the tasks of `merge.deps`; `--no-deps [--reason TEXT]` skips them and
   prints that;
5. fetches again and pushes to the trunk's primary remote, then to the mirrors;
6. fast-forwards the local trunk and runs `merge.after`.

Without remotes it does the same with the local commits and pushes nothing.
A Jira hint about the merged commits is only a warning. After the merge graft
warns about [installed binaries](#install-steps) that are behind the trunk.

It refuses when a file that the merge changes has uncommitted changes here or is
ignored by Git; other uncommitted work stays as it is. It also refuses an
unfinished Git operation, local trunk commits that the remote does not have, a
primary remote missing from `push.remotes`, and a repository with replace refs
or a grafts file, because checks would read other objects than the push sends.
When the pre-push [leak check](#leaks) would stop the push at a merge of three
or more branches made with one `git merge`, graft says so before the gate:
rebuild the branch with a `git merge` for each. When only a mirror's push would
stop there, that is a warning.
When a check, a task or the primary push fails, the mirrors and the local trunk
stay as they were. A mirror's refusal is reported after the local trunk has
moved. `graft commit` in the same repository waits until the merge's checks end.

**Modes.** `rebase`, the default, fast-forwards when the branch already contains
the trunk. Otherwise it replays the commits onto the trunk, skips empty ones and
refuses a branch with merge commits: use `--mode merge` there. That mode keeps
the commits and adds a merge commit. In version mode `file`, when the result's
version is not above the trunk's, graft adds a patch bump, unless
`version.skip_branches` names the trunk.

**Conflicts.** Two kinds resolve themselves; any other conflict stops the merge
with nothing published.

- `version.file`, with its `version.sync` files: the larger version wins. A
  conflict in a `version.sync` file alone stops the merge.
- `require` lines in `go.mod` and `go.sum` of one module, when both sides
  raised the same requirement of `modules.latest`: the higher version wins, and
  `go mod download` and `go mod tidy` fix `go.sum`. With `modules.foreign_go:
  true` in the user config this covers raises of other existing requirements
  within one major version, except on branches of `modules.hold_branches`,
  `deploy.hotfix.branches` and `version.build_branches`. A higher trunk version
  then also wins over a lower one you pinned by hand; to keep the pin, put the
  branch in `modules.hold_branches`. `graft worktree sync` has the same rule.

**`merge.after`** runs its tasks in your tree once the trunk has moved, on this
machine and without the task cache. They must write only their own generated
files. A task that runs longer than `merge.after_timeout` is reported, not
stopped, and a failed one leaves the merge in place and prints the command to
repeat it. If another merge moves HEAD meanwhile, the tasks run again for the
new HEAD, up to five passes; then graft prints the commands to run by hand.
`git pull`, `graft worktree sync` and `graft commit` do not run `merge.after`.

### graft commit, step by step

1. **Message.** `-m` can be repeated, one paragraph each. An empty message is
   refused. graft warns when the hooks are not what `graft init` would install
   now.
2. **Lock.** Commits, merges and releases of a repository take turns in the
   order they came. A commit waits without a limit and reports the wait every
   `lock.timeout`. With `lock.scope: worktree` each worktree has a lock of its
   own, so commits in separate worktrees run side by side; `graft release`
   shares the lock of the main worktree.
3. **Refusals.** graft refuses during a rebase, cherry-pick or revert, on a
   detached HEAD and when there is nothing to commit. It finishes a merge, one
   made with `git merge --no-commit` too, once `git add` has marked its
   conflicts resolved. With `ticket.required` it only warns about a commit that
   names no work item. It does not warn about a revert, about files that every
   target with `approved_release.ignore_paths` ignores, or on a branch of
   `ticket.skip_branches`.
4. **Snapshot.** The work tree is captured once, as `git add -A` would stage
   it, and new files are named, the first five of many. Until HEAD moves, graft
   writes neither the index nor the work tree.
5. **Version** (mode `file`). The version file and its `sync` files are bumped
   in the snapshot. On `version.skip_branches` they stay as they are: release
   the merged work with `graft release --minor`. On `version.build_branches`
   the bump counts builds in a fourth part, 1.2.3 → 1.2.3.1 → 1.2.3.2. Both
   kinds of branches refuse `--minor` and `--major`. A fourth part that a merge
   brought to any other branch is refused: put back the version it had.
6. **Checks.** Secrets, binaries, sizes, version drift, `lex check` and, in a
   public repository, private names in the changes and the message (see
   [Checks](#checks)). After a failure there is nothing to undo.
7. **Commit.** HEAD advances only if nobody moved it. Changes that others made
   in the tree or staged meanwhile are kept, and a line names a file or an index
   that graft left alone for that reason. `$`, quotes, backticks and lines
   starting with `#` survive in the message. If the branch name contains a work
   item key and the message does not, the key becomes a paragraph before the
   closing trailers. graft names a Jira Smart Commit command, since Jira acts on
   it.
8. **Push.** All remotes are pushed at once, with `--force-with-lease` on the
   branches of `push.force_with_lease`. A slow push is reported after 60 seconds
   and goes on. If a remote fails, the others still get the commit, the exit
   status is not zero, and graft prints the command to retry or, for a rewritten
   upstream, what to do about it.

A first commit without remotes prints the author address it used. If that is
wrong, add the remote and run `graft amend --reset-author`. `--no-deps` and
`--reason` are accepted for compatibility and change nothing.

#### Ticket notes

With tickets in `docs/tasks`, graft asks `tk` to add lines to their journals. A
commit belongs to a ticket when the message or the branch names the ticket's
slug or file name. A slug of one word, such as `install`, does not count: write
the file name.

| Ticket file | When `graft commit` notes the commit |
|---|---|
| in the repository, commit in the main checkout | in the same commit: `graft commit after <parent12> on <branch>: <subject>` |
| in the repository, commit in a linked worktree | not noted, and a line says so |
| outside the checkout or ignored by Git | with the commit's hash, after a successful push, or at once without remotes |

A repository whose Git directory is not `<main checkout>/.git` gets no commit
notes.

Merges, installs and deploys note the tickets whose commits they brought in,
closed tickets included:

- `graft merge <commit> of <branch> into <trunk>: gate passed`;
- `graft install <version> to <path>: ok (commit <hash>)`, or `ok, the task
  failed after it`;
- `graft deploy <target> <version>: ok (commit <hash>)`. A failed deploy is
  noted `failed`, only in the ticket of the deployed commit.

For these a commit also belongs to a ticket when graft noted its hash there
earlier, so a rebase or a batch still finds it. What came in is counted from the
commit that was there before: the revision of the installed binary, or
`deployed_sha`. Without one, graft takes the whole history less what the notes
already say, and leaves closed tickets alone. A ticket with a commit that the
release withholds gets its line from the release that lets the commit out.

Repeating a command adds no line, and the status of a ticket never changes. A
journal that cannot be written gives one warning and does not change the
command's result. For tickets tracked in the repository these three commands
only print `not noted`.

### graft release

1. With `release.authors`, check the author and committer of every commit that
   no reachable version tag includes.
2. Refuse a HEAD that some push remote does not have on any branch. Push your
   work first.
3. Raise the project's modules when that is configured, in a commit of its own,
   `build(deps): raise modules`.
4. Run the full gate. If HEAD, its tree, `.graft.yaml` or `go env` changed
   meanwhile, run it again, three times at most.
5. Push the branch to the remotes whose branch lacks HEAD, then tag HEAD and
   push the tag to every remote.

So release publishes only a commit that passed the gate as it is published and
that the remotes had already or that release itself made: the raise or the
version commit. A raise that fails, by its own gate for example, is dropped with
`graft: modules not raised`, and the release goes on with the old versions. A
raise that passed stays local when a later step stops the release, and the next
release checks and publishes it.

In version mode `file`, `--patch`, `--minor` and `--major` also commit the new
version, only its files, after the raise. They need a clean, published HEAD that
no version tag names. A gate that changes files stops the release before that
commit. `graft release` without them tags the version that is committed
already, so it raises nothing.

A remote branch that moved past HEAD rejects the push, and no tag is made:
fetch, bring the branch up to date and release again. A HEAD that already has a
version tag is refused, unless `--version` names a new one, and graft prints the
command that pushes the existing tag again.

For a Go module, the version must fit the module path: v2 or later needs `/vN`
at its end (`.vN` for `gopkg.in`), v0 and v1 need a path without it. graft reads
the `go.mod` that Go takes the tag from: the root one for the tag prefix `v`,
`dir/go.mod` for `dir/v`. It refuses before it changes anything and names the
path to use: change the module line and the imports, commit and release again.
Other tag prefixes and four-part versions are not checked.

### Hooks

`graft init` writes small `sh` shims into `hooks.dir` (`.githooks` by default)
and points `core.hooksPath` at it. Commit the shims; every clone runs `graft
init` once. Without `graft` on `PATH` a shim fails with an install hint, so
nothing is committed unchecked.

- **pre-commit** refuses a hand-written `git commit` and names the graft
  commands to use. On a branch of the user config's `commit.local_branches` it
  runs the content checks instead. It also runs them for the commits of a merge,
  rebase, cherry-pick or revert.
- **prepare-commit-msg** adds the [`Worker` trailers](#worker-trailers) to the
  messages of commits that Git makes itself.
- **post-merge** reminds you to run `graft gate` before a push or a `graft
  merge`, after a fast-forward too.

`graft init` updates the shims of an older graft and turns an absolute
`core.hooksPath` to the same directory into a relative one. It refuses to
overwrite hooks it did not write and to change a `core.hooksPath` that leads
elsewhere.

### Worker trailers

A tool that runs a coding agent on a job leaves a marker while the job lives:
the file `<git common dir>/worker/<id>`, a JSON object

```json
{"id": "job1", "models": ["vendor/model-a"], "client": "cli-a",
 "dir": "/abs/path/of/the/worktree", "pid": 12345, "finished": false,
 "started": "2026-01-02T03:04:05Z"}
```

The tool writes it under a name starting with a dot, renames it, and removes it
once the job's work is taken. `models` lists the exact model ids. `pid` is a
process that lives as long as the job's round and has the `id` in its command
line. When the round ends, the tool writes the marker again with `finished:
true`, after the job's files, because the time of the marker is the end of the
round.

`graft commit`, `graft amend` and the `prepare-commit-msg` hook add `Worker:
<model>` for each model whose work the commit carries, unless the message names
it already. The models come from

- a marker of this worktree whose round is finished or whose process lives;
- a finished marker of another worktree, when a staged file is byte for byte
  what the job left there, differs from the fork point and from the trunk, and
  was not changed after the round ended. With `fighter_files` in the marker (a
  path to the blob the job left, `""` for a deleted file) graft compares with
  that list, and the worktree may be gone;
- the `Worker` trailers of the commits that a merge or `git merge --squash`
  brings in.

Version files and `go.mod`, `go.sum`, `go.work` and `go.work.sum` do not count
as carried work. A marker never stops a commit: graft reports one that is
broken, or whose process or worktree is gone, and goes on. It ignores a running
job of another worktree.

## .graft.yaml

An unknown key is an error, so a typo cannot silently switch a check off. Paths
start at the repository root and use forward slashes. In exception paths `*` and
`?` stay within one directory and `**` spans directories.

```yaml
schema: 1                       # required
graft: '>=0.5.0'                # optional: the oldest graft this config works with
limits: {gate: 30s, task: 8m}   # overrides the user config, then built-in defaults
merge:                          # see graft merge
  deps: [test]                  # tasks after the merge's gate and content checks
  after: [generate-types]       # tasks in your tree after the trunk moves
  after_timeout: 10m            # default 10m; a longer task is reported, not stopped

# The steps of the gate after its built-in checks, in order, up to the first
# failure. The forms of a step are the same as in Tasks.
gate:
  - task: smoke                 # a task from the tasks section
  - task: lint
    alongside: true             # at the same time as the step before it, see below
  - [go, test, -short, ./...]
  - sh: go vet ./... && go test ./...   # run by sh -c

go_vet:                         # go vet ./... in every Go module
  enabled: true                 # default true
  # env: {GOFLAGS: -tags=foo}   # the project's build flags, for go fix and staticcheck too
  # exclude: [tools/gen]        # module directories to skip, with everything below
  # reason: ...                 # why, with enabled: false or exclude
go_fmt:                         # gofmt -l
  enabled: true                 # default true
  # reason: ...                 # why, with enabled: false
go_fix:                         # go fix -diff ./...; a new Go release brings new rewrites
  enabled: false                # default false
go_run:
  remote: [./cmd/check]         # default none; `go run ./cmd/check` may go to the remote_heavy host: the
                                # program reads only its arguments, the work tree and Git, and starts nothing
                                # of this machine. The path is from the root, `.` for the package there: for
                                # ./tools/cmd/x run `go -C tools run ./cmd/x`. The step carries Git metadata.
                                # After a cd, or with a go flag before the package, the step stays here
staticcheck:                    # SA* checks on changed lines; needs staticcheck in PATH
  enabled: false                # default false

version:                        # see Version modes
  mode: file                    # required: file | git-tag | none
  file: VERSION                 # file mode; default VERSION, holds MAJOR.MINOR.PATCH
  tag_prefix: v                 # default v
  # reason: ...                 # mode none: why there is no version; without it every commit warns.
                                # git-tag mode warns until graft release makes the first tag
  tag_on_commit: false          # graft commit ignores this; graft release makes the tags
  skip_branches: ['w/*']        # file mode: commits on these branches keep the version
  build_branches: ['hotfix/*', 'release/*']  # file mode: commits here bump a fourth part, 1.2.3.1
  sync:                         # file mode: files that repeat the version
    - path: web/package.json
      format: json              # value at the key path; formatting is preserved
      key: [version]
    - path: web/package-lock.json   # npm keeps the version twice in the lock:
      format: json                  # several targets of one file are written together
      key: [version]
    - path: web/package-lock.json
      format: json
      key: [packages, "", version]
    - path: config.yaml
      format: regex             # exactly one capture group: the version
      pattern: 'version:\s*"([^"]*)"'
    - path: docs/VERSION
      format: plain             # the whole file is the version

modules:
  hold_branches: ['fix/*-hotfix'] # keep modules.latest versions on these branches

ticket:                         # omit to never add a key
  pattern: '[A-Z][A-Z]+-[0-9]+' # first match in the branch name
  required: false               # true: warn about a commit that names no work item
  hint: 'Find a key in the issue tracker, such as PROJ-123.' # added to that warning
  skip_branches: ['agent/*']    # commits here need no work item and take no key from the branch

release:
  authors: [dev@example.org]    # optional: e-mail addresses allowed as author and committer
                                # of unreleased commits; an empty list or null is invalid

push:
  remotes: []                   # empty: every configured remote
  force_with_lease: ['w/*']     # branches rebased after a push: pushed with --force-with-lease

checks:                         # see Checks
  secrets:
    enabled: true               # default true
    extra_patterns: []          # more regexes, matched line by line
    exceptions:
      - path: 'testdata/**'
        reason: synthetic keys for tests   # graft names an exception without a reason
  large_files:
    enabled: true               # default true
    max_binary_bytes: 1048576   # default 1 MiB
    max_text_bytes: 5242880     # default 5 MiB
    binary_extensions: [png, jpg, jpeg, gif, webp, ico, svgz, woff, woff2, ttf, otf, eot, pdf, mp4, webm, wasm]
    exceptions:
      - path: docs/vendor/diagram.min.js
        reason: vendored library, updated on purpose
  ignored_sources:
    enabled: true               # default true
    extensions: [go, ts, tsx, js, jsx, mjs, cjs, sql, sh, py] # replaces defaults
    exceptions:
      - path: 'generated/**'
        reason: generated sources
  reverts:
    enabled: true               # default true
    depth: 60                   # default: recent commits of HEAD's first-parent line
    exceptions:
      - path: 'testdata/golden/**'
        reason: regenerated, goes back and forth

hooks:
  dir: .githooks                # default .githooks

lock:
  timeout: 15m                  # default 15m: how often a waiting graft says so, not a limit
  scope: repository             # default; worktree: a commit lock of its own per worktree
```

The sections `tasks`, `verify`, `dotenv_sets` and `cache_exclude` follow below.
Services, the test database, tools, environments, flags, deploys and worktrees
describe theirs in the sections named after them.

### The gate

`graft gate` runs its own checks first and then the steps of `gate:`, up to the
first failure:

1. **`go vet ./...`** in every Go module: the root and each directory with a
   `go.mod` that Git tracks or does not ignore, except under `testdata`,
   `vendor` and `node_modules`. With a `go.work` in the root, only the modules
   it uses are checked. A project that builds with flags of its own gives them
   in `go_vet.env`, because vet with other flags sees other files. Turning vet
   off without a `reason` prints a line.
2. **`go fix -diff ./...`** (`go_fix`) in the same modules. It prints the
   rewrites that `go fix` would make and does not fail the gate for them; a
   package that does not compile fails it. Run `go fix ./...` until the diff is
   empty, as one pass can skip overlapping rewrites.
3. **`lex check`** when a Markdown file starts with a `<!-- lex:` header after
   its front matter, whatever the other settings say. If lex reports an output
   that was edited by hand, run the `lex absorb` it suggests and commit.
4. **`staticcheck`** (`staticcheck`), only its `SA*` checks and only for lines
   changed since the change base, uncommitted ones included. It analyzes the
   changed packages, or the whole module after a new version of staticcheck or
   Go, with another target, build tags or `staticcheck.conf`, and when vet is
   off. Install it with
   `go install honnef.co/go/tools/cmd/staticcheck@latest`.
5. **`gofmt -l`** (`go_fmt`). It prints the files with other formatting and does
   not fail the gate for them; a file that does not parse fails it.

`go_vet.exclude` removes a module from all the Go checks. Which of these steps
may run on another machine is described in
[The gate on two machines](#the-gate-on-two-machines).

**The change base.** Checks of changed code compare with one commit, which every
step gets as `GRAFT_GATE_BASE`: on a work branch the merge base with the local
trunk; otherwise the highest version tag before HEAD, or the one on HEAD when
there is no other. On trunk with no version tag it is the nearest earlier commit
whose content passed gates have checked in full: the first of them against
everything, each next against a commit checked before it. Without such a commit
or other history to compare with, and in a shallow clone, everything counts as
changed. A merge uses the trunk's tip from before the merge. Code older than the
base is not checked again, under a later `.graft.yaml` or tool either.

**A repeated gate.** On a clean tree graft takes a pass of up to 12 hours ago
instead of running, when the tree, the base, the config, the Go environment, the
declared inputs of the tasks and the versions of graft, lex, staticcheck and
the C compiler of cgo are the same. This serves `graft gate`, a `graft release`
that makes no version commit, and installs; merges and version commits always
run the gate. It is off with an active `go.work`, a local `replace` or a
symlink that leads outside, and `GOFLAGS` with an overlay or a modfile. What
`gofmt` and `go fix` found is printed again.

`graft release` and an install from a clean clone ask about the commit, not about
the checkout. They take its pass from any checkout: the gate of `graft merge`, of
the module raise or of another worktree. Its base may be a later one when gates
within the last 30 days saw all that changed before it, back to the base asked
for, as when every commit since the version tag came by `graft merge`. A commit
that changes only plain Markdown files in `docs/tasks` or `docs/tasks-archive`
needs no gate of its own there, unless `.graft.yaml` names `GRAFT_GATE_BASE`: a
step may look at the tickets changed since the base. The gate runs when the tree
of the pass had an ignored source, when a step names
`GRAFT_COMMIT_MESSAGE_FILE`, and for an install also when that tree had any
ignored file after its gate: the clone would lack it.

The pass does not see the project version (`GRAFT_VERSION`), tags and other
refs, ignored files, undeclared `.env` keys, the network and other tools. So a
check of the tag or the version belongs in a release or install task, not in the
gate. After changing something of this kind run `graft gate --no-cache`, which
forgets the old pass. `GRAFT_NO_CACHE=1` does the same for every command.

### Checking tasks and run records

List in `verify.full` the tasks that together test the project. `graft verify`
then shows which of them passed on the current inputs and prints the commands
that are missing. It starts nothing. The gate does not depend on it; a deploy
target with `verify: full` refuses a tree without these passes (see
[Deploy](#deploy)), and so does an install task with it. If records identify
failed tests, the refusal lists their single-test reruns first, then the
commands for the full tasks.

```yaml
verify:
  full: [unit, e2e]
  subsets: [smoke]              # tasks that run a part of a larger suite
  all: [go.mod, go.sum, 'common/**']   # files that every check depends on
  none: ['docs/**', '**/*.md']  # files that no check depends on, unless its paths name them
  stack:
    id: [sh, scripts/stack-label.sh]
    check: [sh, scripts/stack-check.sh]
    build: [stack-up]
    tasks: [e2e]

tasks:
  unit:
    cache: {paths: ['api/**']}
    tests: go
    run: [[go, test, -json, ./api/...]]
  smoke:
    tests: go
    run: [[go, test, -json, -short, ./api/...]]
  stack-up:
    run: [[sh, scripts/stack-up.sh]]
  e2e:
    cache: {paths: ['api/**', 'web/**', 'e2e/**'], skip: false}
    tests: playwright
    rerun: {task: e2e, args: ['{package}', --grep, '{test_re}']}
    run: [[env, 'PLAYWRIGHT_JSON_OUTPUT_FILE=${GRAFT_TEST_REPORT}', npx, playwright, test, '--reporter=dot,json', '{args}']]
```

`graft check` names the tasks with a `tests` report that are in neither `full`
nor `subsets`. A project that has a task called `verify` and no `verify:`
section keeps `graft verify` for the task; with the section use `graft run
verify`.

**Which files count.** A check depends on its `cache.paths`, those of its deps
and inner tasks, and `verify.all`. A file outside all declared paths belongs to
every check unless `verify.none` matches it, so a new directory is not missed. A
task without paths depends on the whole tree less `verify.none`. For these tasks
`verify.none` replaces `cache_exclude`.

**Records.** Each real run is kept for 30 days for all worktrees, with
`--no-cache` too, unless its inputs or the stack changed meanwhile. A newer
failure replaces a pass on the same inputs. With `cache.skip: false`, or without
`cache`, a task of `full` keeps records and always runs. Cached tasks with
`tests` keep records too. The complete `verify` configuration is part of each
checking task's key, so changing it invalidates that task's earlier records.

**Full runs.** `graft verify --full` accepts only a pass on exactly this tree,
uncommitted files and `verify.none` included, the version aside. The run must
have no arguments, run at least one test and cover at least 80% of the median
package and test counts of the last nine full passes, removed tests aside. A
filter makes a run partial: `-run`, `-skip` or `-short` of Go, also in
`GOFLAGS`, `-t` of Jest, `--grep` of Playwright. graft does not see a filter
inside a wrapper script or a runner's config. A test that failed and passed on
a retry inside the run counts against it. Packages that `go test` answered from
its cache count, and the report says how many there were.
When a task has no such run, but passed on the same content with other inputs,
another definition or another graft, the report names what differs.

**Named tasks.** `graft verify unit e2e` exits 0 only if each named task has
passed, run without arguments, on the inputs and the stack it has now, and no
recorded run of its deps and inner tasks has failed since. Otherwise it prints
what to run. A task needs `cache` or a place in `verify.full`; its pass counts
with `cache.skip: false`, with a filter in its own step and with a test that
passed on a retry too. Name a stack task itself, not a task that starts it. A
filter from outside is seen only if the task names it: `cache.env: [GOFLAGS]`.
A deploy script that chooses the tasks by what changed checks them with it
instead of running them, so a repeated deploy does not repeat the tests. Without
names the command is a report and exits 0, so refuse an empty choice first.

**`verify: full` of an install task.** The task refuses before its gate, deps
and steps while a task of `verify.full` has no passing full run on HEAD, the
commit it installs, and never starts these tasks. A run made before the release
of the same tree counts. A pass does not when the tree had an [ignored
source](#install-steps) as the run started or ended or, for an install from the
main tree, has one now; the refusal names the file. A file named in
`cache.files` of the task or its deps is part of the run's key and may be there.
Such a task does not [raise modules](#raising-modules): a raise is a tree no run
has seen. The key needs an `{install: ...}` step in the task's own `run`;
without the key an install does not look at the runs.

```yaml
verify: {full: [test-all]}
tasks:
  install:
    verify: full
    deps: [build]
    run: [{install: bin/tool}]
```

#### Repeating failed tests

After a failure `graft verify` lists the failed tests first, up to five commands
per task, then the whole tasks:

```text
  1. graft e2e --rerun 'wrong code keeps status'
  2. graft e2e
  3. graft web-unit
```

`graft e2e --rerun` runs the first five one by one; with a name, as `verify`
prints it, only that test. For equal names in several packages use the printed
`package::name`. Once the test passes, the report says `passed alone` and asks
for the whole task, because only the task proves its check. A failed test that
is now skipped still counts, as `was failing, now skipped`.

No full run is asked of a task of `verify.subsets`, so `graft verify` lists a
failed test of it until that test passes, in a rerun or in any other run of the
task, also in a dirty worktree. A pass on a commit older than the failure does
not count, nor does a flaky one. `--rerun` of such a task runs the listed tests.
`verify --full` and `verify: full` do not look at them.

`--rerun` knows only the failed tests of recorded runs. When the last failed run
of the task in this worktree left no record, for instance because
`verify.stack.check` refused the stack, it says so and why. Rebuild the stack
with a task of `verify.stack.build` if that was the reason, then run the whole
task, with `--no-cache` if its passes are cached.

`rerun.args` holds the arguments that the runner gets at `{args}`: `{package}`
is the Go package or the Jest or Playwright file, `{test_re}` the escaped name
of the test. Write the selector flag before `{test_re}`: `-run` or `-test.run`
for Go, `--grep` or `-g` for Playwright, `-t` or `--testNamePattern` for Jest.
They take regular expressions, so a raw `{test}` could select neighbours. Go
runs a top-level test whole, with all its subtests. With `tests: go` and
`{args}` in a `go test` step the default is `-run {test_re} {package}`. Without
a template `verify` offers the whole task when it is one of `verify.full`. For a
task of `verify.subsets` it lists the failed tests and says that `rerun` is not
declared, with no command: no full run is asked of such a task.

`rerun.task` may name a dedicated runner. It needs the same reporter and must
keep records: be in `verify.full`, or have `cache` with `tests`.

A rerun has [priority](#priority) in the heavy queue while it runs exactly the
test it was asked for. After a rerun that ran other tests, or none, left no
complete report from each step, or left no record, as on a stack that
`verify.stack.check` refuses, its task's reruns wait like any task in all
worktrees. The priority comes back when you change the template or the task's
`run`, `deps`, `dir`, `env`, `tests` or `cache`; a rebuilt stack or a later good
run does not bring it back. Tests in deps count too.

#### Checks against a running stack

`stack.tasks` test a running stack. `stack.id` prints a label of the inputs the
stack was built from, and `stack.check` exits with zero only when they match
this tree; both are required and run before and after the tests. A mismatch does
not stop the run, but it is not recorded. The tests and the tasks of
`stack.build` take turns across worktrees. To rebuild first, put `stack-up` in
`deps`; `graft stack-up` inside a test step is refused, since it would wait for
its own parent.

A task of `verify.full` that starts a stack task, in `run` or `deps`, needs that
task in `verify.full` too, or the config is refused: only the pass of the stack
task tells on which stack it ran.

## Tasks

Tasks replace Makefile targets. `graft smoke` runs the task `smoke`; a task
cannot take the name of a graft command. `graft help` lists the tasks that have
a `desc` or ask for confirmation, `graft tasks` lists all.

```yaml
tasks:
  build:
    desc: build the binary
    run:
      - go build -o bin/app ./cmd/app          # argv, no shell
  test:
    desc: all tests
    deps: [build]              # run first, each task at most once per invocation
    test_db: true              # pass the test database DSN, see Test database
    heavy: true                # wait in the queue of the machine, see Heavy tasks
    memory_max: 12G            # heavy only: scope memory ceiling; K/M/G or 1..100% of RAM
    remote: false              # heavy: stay here with remote_heavy; true: send it though graft cannot vouch for its steps
    tests: go                  # read go test -json: print plain go test output, record every test
    dotenv: [API_KEY!, 'LOG_DIR?']  # only these .env keys reach the steps; KEY? optional, KEY! must not be empty
    dotenv_sets: [db]          # plus the keys of named sets
    env: {LOG_LEVEL: debug, API_URL: 'http://${HOST}:8080'}   # ${KEY}: environment, then .env
    run:
      - go test -json -p {threads} -count=1 {args} ./...   # graft test -- -run TestX; {threads}: user config load.threads
  publish:
    desc: publish projectA
    confirm: sudo              # after deps, ask a person before running this task
    run: [sh, publish.sh]
  lint:
    keep_going: true           # run every step, fail at the end listing what failed
    lock: read                 # shared lock "work-tree": lints run side by side
    run:
      - go vet ./...
      - sh: gofmt -l . | tee fmt.txt       # a shell step, when a pipe is the point
      - task: build                        # another task, inline
      - service: restart api               # start|stop|restart [service], all services without a name
  restore:
    desc: load a dump
    args: required             # refuse to run without arguments
    usage: <dump.sql.gz>       # shown in help and in that refusal
    run:
      - [sh, scripts/restore.sh, '--from={args}']   # inside a word: exactly one argument
  release-build:
    run:
      - [go, build, -ldflags, '-X main.version=${GRAFT_VERSION}', -o, bin/app, ./cmd/app]
  migrate:
    lock: {name: db, mode: write}          # exclusive: waits for readers, blocks them
    dir: migrations                        # steps run here; default the repository root
    run: [[sh, apply.sh]]

cache_exclude: [docs/**]       # paths the task cache does not key on

dotenv_sets:                   # key lists several tasks share
  db: [DB_HOST, DB_NAME, 'DB_POOL?']
```

- **Steps.** A step is a string split into words without a shell (pipes, `&&`,
  redirects, `$VAR`, globs and `VAR=value` prefixes are errors), a list (argv as
  is), `{sh: "..."}`, `{task: name}`, `{service: action [name]}` or
  [`{install: paths}`](#install-steps). Quote a string that contains `: `, or
  YAML reads it as a map.
- **`{args}`** receives the arguments after `--` as they are: separate words
  when it is a whole word, one argument inside a word, shell-quoted in `sh`
  steps. `${KEY}` is expanded only in the configured words. A task without
  `{args}` refuses arguments. Inside `[...]` quote it, `'{args}'` or
  `'--run={args}'`.
- **Keys.** Before the first step graft checks every key and `${KEY}` that the
  task and its deps need, and lists all that are missing. An optional `KEY?`
  that is set nowhere is left out. Quote `'KEY?'` inside `[...]`.
- **Locks** are shared by all worktrees of the repository. A task inside a task
  with the same lock reuses it; asking for write inside read is an error.
- **`confirm: sudo`** asks a person after the deps and before the steps, by the
  rules of a deploy's confirmation (see [Deploy](#deploy)); a task chain and its
  deploy ask once. A heavy task asks here before it goes to another host. Such a
  task cannot use `cache` that skips it, nor be reached from one that does.
- **A choice by arguments.** A task with only `run: [['{task}', full, selected,
  '{args}']]`, and maybe `desc` and `usage`, runs `full` without arguments and
  `selected` with them. Its `--rerun` uses the `rerun` template of `full`. It
  cannot be a `rerun.task` itself.
- **`{go_skips}`** in an inner task that runs here names a JSON file with the
  skipped Go tests of the step right before it: package paths to lists of names,
  an empty list when nothing was skipped, null for a package without results.
  The step fails when the report is missing, incomplete or from the test cache,
  so run the tests with `-count=1`.
- **An inner task without `heavy`** inside a task that runs on the
  `remote_heavy` host follows it there. It stays here when it cannot run on the
  host, or once at least five runs here have shown it light: nine in ten took
  under 80% of the `limits.light` in time and in CPU.

### The environment of steps

`GRAFT_PROGRESS_FILE` may name an absolute path of a regular file, not a symlink:
graft appends its progress lines there as well as printing them on stderr. A
file it cannot write changes nothing in the run. Nested grafts inherit it. A
remote host does not receive this path. Of the host graft’s messages, only its
first admission line is also copied to the file; all remain in stderr. When a
command leaves its last line without a newline, the next progress line follows
it on the same stderr line; the file has the progress line alone.

Steps get graft's environment without Git's hook variables, without `PWD` and
without the `.env` file. graft adds the keys of `dotenv` and `dotenv_sets`, the
values of `env`, the test database DSN, `GRAFT_VERSION` (`graft version
--describe`, absent before the first commit), `GOLANGCI_LINT_CACHE` and, where
they apply, `GRAFT_THREADS`, `GRAFT_TEST_REPORT`, `GRAFT_GATE_BASE` and
`GRAFT_COMMIT_MESSAGE_FILE`. The last one names a file with the final message
while the gate of a merge or a release commit runs. Argv words see all of them
as `${KEY}`.

**golangci-lint.** Each worktree gets its own cache, since a shared one brings
findings of other worktrees into it
([golangci-lint#6695](https://github.com/golangci/golangci-lint/issues/6695)).
So the first lint of a worktree is slow. Set `GOLANGCI_LINT_CACHE` in the
environment or in the task's `env` to choose the directory. `graft worktree
clean --apply` removes the caches of removed worktrees.

**`-trimpath`.** graft adds it to `go build`, `go install`, `go run` and `go
test` that stand as a step's argv or a `graft exec` command, so that worktrees
share the build cache. It does not touch commands inside scripts, or a command
whose flags or `GOFLAGS` (as `go env` gives them) already name it.

- A test that finds files through `runtime.Caller` gets a path that is not on
  disk. Use the working directory, which is the package's own, or turn the flag
  off with `env: {GOFLAGS: -trimpath=false}`.
- `go run` and `go test` also get `GOROOT`, for programs that look for the
  standard library. A binary that `go build` or `go install` made knows no
  `GOROOT` where it runs, unless the environment sets it.
- On the `remote_heavy` host `go run` and `go test` go without `-trimpath`.
- The gate's own `go vet` and `go fix -diff` use it here too and may show paths
  of another worktree. If they report anything, graft repeats them without it
  and shows only the second output. Your own `go vet` and `go fix` steps stay
  as written: `go fix` with `-trimpath` can rewrite files of another worktree.

### Test reports

**`tests: go`** reads the steps' stdout as a `go test -json` stream; write
`-json` in the step yourself. The terminal shows what plain `go test` would, and
also names the skipped tests with their reasons and counts them, because a test
that is skipped for want of a file or a service looks green otherwise. Each
package run is recorded for `graft stats --tests`, unless the output that came
from another host was cut.

Packages after `--` replace those that a `go test … {args} ./...` step names:
`graft test -- -run TestX ./cmd/x` tests `./cmd/x` alone.

A name in `-run` that matches no test fails the step, though `go test` calls it
a success. Each alternative of the expression must match a test that ran; one
that only `-skip` matches fails too. graft checks this when the step is a direct
`go test` command, its packages passed, `-run` is made of letters, digits, `_`,
`-` and simple operators, and all other flags are common ones. It does not check
shell steps, wrappers, alternatives that match an empty string (`^$`) and
commands with `-args`, `--`, `-list`, `-bench`, `-fuzz`, `-n`, `-v=false` or
`-count=0`, also when they come from `GOFLAGS`.

**`tests: jest`** and **`tests: playwright`** read the JSON report that the
runner writes to the file named in `GRAFT_TEST_REPORT`; each step has its own. A
step that writes none gets a warning. A test file counts as a package; a
Playwright test is called `[project] describe › title`, and one that passed on a
retry is `flaky`. A Playwright error without a file, such as a broken config,
fails the package `.`.

```yaml
jest-unit:
  tests: jest
  run: [[npx, jest, --json, '--outputFile=${GRAFT_TEST_REPORT}', '{args}']]
e2e:
  tests: playwright
  run: [[env, 'PLAYWRIGHT_JSON_OUTPUT_FILE=${GRAFT_TEST_REPORT}', npx, playwright, test, '--reporter=dot,json']]
```

A path among the arguments of a `tests: jest` step selects files by their path
inside the repository, as a regular expression or literally (`app/[id]`). Jest
alone compares it with the absolute path, where the name of the worktree can
match everything. A path that selects no file fails the run, also with
`--passWithNoTests`.

### Caching a task

`cache: tree` skips a task, with its deps and inner tasks, that already passed
on the same inputs: `graft: lint: passed on this tree 2026-10-16 10:12,
skipped`. The inputs are

- the content of the work tree, uncommitted files included, less
  `cache_exclude` and the project's version;
- the definitions of the task, its deps and inner tasks, also of a `graft
  <task>` in a step;
- the values of their `env` and `.env` keys, what their own `cache` names in
  `env`, `files` and `commands`, the arguments and the platform;
- in the gate, the commit message and the change base, for tasks that name
  `GRAFT_COMMIT_MESSAGE_FILE` or `GRAFT_GATE_BASE`. If only a script reads the
  base, list `GRAFT_GATE_BASE` in `cache.env`, or a pass against another base
  skips the task.

`GRAFT_VERSION` is not one of them. Anything else the result depends on goes
into a map. A quick test task can set `covered_by: [full]` in that map to skip
when `full` passed whole, without arguments, on the same tree and with the same
inputs of the quick task. graft cannot compare the tests, so `full` has to run
all of the quick one, and what `full` itself skips is not checked: a
`-short`-only test or a file with `//go:build !race` is not covered by
`go test -race ./...`. A quick task that failed runs until it passes itself. A
change of an input only `full` has leaves its pass to the quick task, a failure
of `full` takes it away. Neither task may name `GRAFT_COMMIT_MESSAGE_FILE` or `GRAFT_GATE_BASE`, or
the quick one always runs. Where `full` runs through a choice by arguments, name
the choice: the pass is kept under its name. A task of `verify` or one with
`remote: false` cannot have `covered_by`.

```yaml
lint:
  cache:
    paths: ['**/*.go', .golangci.yml]    # work tree files this task reads
    env: [GOFLAGS]                       # values of these variables; GOFLAGS less its -p
    files: ['~/.config/linter.yaml']     # content of files outside the tree or ignored
    commands: [[go, version], [docker, image, inspect, -f, '{{.Id}}', 'postgres:18']]   # their stdout
    covered_by: [full]                   # a passing full task can cover this quick task
    skip: true                           # default; false: keep records, always run
  run: [golangci-lint run]
```

With `paths` only those files of the tree count. Every dep and inner task must
have `cache.paths` then, and theirs are added. List every file the check reads,
the linter's config too, or a change to it will not run the task again. Tasks in
`verify.full` have [rules of their own](#checking-tasks-and-run-records).

Passes are kept for 30 days in `<user cache dir>/graft/passed` for all worktrees
and clones of the machine. A pass is not kept when the inputs changed during the
run. When a command of `commands` fails, or cannot start in a sandbox, the task
runs. `--no-cache` on `graft <task>`, `graft gate` and `graft deploy`, or
`GRAFT_NO_CACHE=1`, runs everything, in a graft started by a step too.

graft does not store or check outputs: a skipped task leaves none, also in
another worktree. Do not cache a task whose files later steps need.

Cache only checks that change nothing outside the work tree. graft refuses
`cache` on a task that, itself or through deps, inner tasks and `graft <task>`
commands, deploys, releases, commits, runs `git push` or `docker push`, acts on
services or has `confirm`; a command that only names such an action as an
argument counts as well. It cannot see what a script does. If the result depends
on a database or a remote service, name that state in `env`, `files` or
`commands`, or do not cache.

### Tasks that wait for another machine

`awaits: host-b` marks a task whose work another machine does, over `ssh` for
example, while its steps here only wait. The value is a name for messages. The
task takes no place in this machine's queue, and only the CPU it takes here
makes it heavy, not its time. `limits.task` and `graft stats` still count the
whole time.

graft refuses such a task when its last run here took more than `limits.light`
of CPU, or two of the last five did. The refusal says how many runs with
`--heavy` under the limit bring it back, one to four. If the work belongs here,
use `heavy: true` instead.

- `awaits` beside `heavy: true` or `test_db: true` is a config error, and a
  heavy task in its deps or steps is refused. `graft exec --heavy` and `graft
  <heavy task>` inside a step queue for themselves.
- A step that starts `docker`, `docker-compose`, `podman` or `nerdctl` here is
  refused, also when `DOCKER_HOST` or `docker -H` points elsewhere: run it
  through `ssh`. graft reads the step, its scripts and Makefiles, but not deps,
  inner tasks or names that only the run knows.
- The CPU of containers, `systemd-run` units, servers and processes left in the
  background is not counted, and memory and disk load are not judged. Keep such
  work out of the task.

### Install steps

```yaml
tasks:
  build:
    run: [[go, build, -o, bin/tool, ./cmd/tool]]
  install:
    desc: install bin/tool into ~/bin
    deps: [build]
    run: [{install: bin/tool}]
```

`{install: paths}` puts built files where programs live. The paths and globs are
relative to the task's `dir`, and a glob that matches nothing is an error. The
files go to `tools.bin_dir` of the user config, else to where `go install` puts
binaries. `{install: paths, to: dir}` names another directory, absolute or
starting with `~/`.

**What is installed.** Only what is committed. A Go binary must carry the commit
being installed and no uncommitted changes; any other file needs a clean work
tree. A linked worktree cannot give a Go binary its commit, so install from the
main worktree after merging. Each file is replaced atomically, a set of files is
not: a deploy step that starts meanwhile may see new and old ones together. A
running program keeps its old file. Files are executable, except one sent to a
`to` directory that is not executable at its source and has no `#!`.

**The gate and the clean clone.** An install takes one commit, HEAD after its
module raise, and runs the full gate, the deps and the steps in a clean local
clone of it, so work in the main tree does not disturb it. Later install tasks
of the same run use the same clone. The gate is skipped when it has already
passed for that commit, up to 12 hours ago (see [The gate](#the-gate)), also
when files of the main tree were edited since. It runs again with `--no-cache`
and when that gate started or ended with an ignored source in the tree: a Go
file, a module file of the root or one with an extension of
`checks.ignored_sources` that Git ignores. A task with an install step in its
graph is never cached.

Files that Git ignores, such as generated ones, `.env` or an earlier `bin/tool`,
are not in the clone. Commit what the task needs or make it in a dep. `dotenv`
keys still come from the main tree's `.env`. In the clone only tasks with
`tests` use the cache. In a project with an install step no task takes or leaves
a cached pass while the tree has an ignored source its `cache.files` does not
name.

**Installs from the main tree.** graft says so and why. A clean tree is used
itself when the install runs `graft release` or starts another install by a
`graft` command, and when a clone would not build the same: submodules, LFS
files, a shallow or sparse checkout, a local Go `replace` outside the
repository, a linked worktree. There the gate also runs again while the tree has
an ignored source, and a commit or an edit after it stops the install. With
uncommitted changes such a tree is refused before the gate, and so is one whose
`.graft.yaml` has them.

**A later commit is installed already.** Then the install leaves those files,
says `not installed: <path> has the later commit <revision>`, skips the steps
after it and succeeds. If only some of the files have the later commit, it fails
and asks to be run again. To put an older commit back, check it out and install
it.

**Other hosts.** With `install.hosts` in the user config, graft copies the files
by `rsync` to the same absolute path on each host after installing them here. A
host that cannot be reached gets a warning that names the missing files, and the
task goes on. An install stopped before the last copy fails and says what each
host lacks.

**Deploys on this machine.** Before the first write an install waits for running
`graft deploy` commands and says which. It does not wait for the deploy it runs
in, for one that started later, or for a top-level deploy that is waiting for a
person at its target's `confirm: sudo`. After the confirmation that deploy waits
until the install has replaced its files. The deps of a deploy run before its
confirmation, so they may use the old binaries and the steps after it the new
ones.

**Installed binaries that are behind.** After `graft commit`, `graft release`
and `graft merge` graft warns when the trunk has commits that change the Go
files, embedded files, `go.mod` or `go.sum` an installed binary is built from,
and names the task that updates it. When it cannot tell which files count, it
marks the number as approximate.

### Resource stats

graft records what every run on the machine costs. `graft stats` shows it for
the current project over the last 7 days, one row per task, the heaviest in
memory first. All projects share the journals in `<user cache dir>/graft`
(`$XDG_CACHE_HOME/graft`, or `~/.cache/graft` on Linux when it is not set):

| File | One line per |
|---|---|
| `stats.jsonl` | step, task, cache hit or miss, and graft command |
| `tests.jsonl` | package run of a task with `tests:` |
| `admissions.jsonl` | decision of the [load queue](#the-load-queue) |
| `refused-commits.jsonl` | raw `git commit` that the hook refused or that went past it |
| `remote-broken.jsonl` | broken path to the host (see [When the host fails](#when-the-host-fails)) |
| `crash.log` | text of a panic of graft itself, also printed on stderr |

A journal moves to `<name>.1` at 20 MB (`tests.jsonl` at 64 MB) and the older
copies move one number up. A copy is removed at a rotation when its last line
is more than 15 days old, so two weeks can always be compared. When a line
cannot be written, graft warns once per run and the task goes on.

#### Reports

| Command | What it shows |
|---|---|
| `graft stats` | the tasks of this project |
| `graft stats --task <name>` | the steps of one task, the tasks it ran (`task <name>`) and the grafts it started (`graft <task>`); `--task exec` lists the one-off commands |
| `graft stats --task <name> --in <task>` | the same, only for runs inside that task or deploy |
| `graft stats --failures` | failed steps, and tasks that failed before a step, with the recorded reason, newest first |
| `graft stats --refused` | refused raw commits: time, work tree, branch, agent session, `refused` or `bypass` |
| `graft stats --tests` | the slowest, failed, skipped and flaky tests |
| `graft stats --by here` | waits summed by the reason why heavy work stayed on this machine |
| `graft stats --by profile-task` | waits summed by repository and task |
| `graft stats --all --by repo` | the work trees of a repository as one row |
| `graft stats --value <what> --task <name>` | one number for a script, see below |
| `graft stats --admissions` | [waits in the heavy queue](#heavy-admission-waits) |

`--since` and `--until` take days (`30d`), a duration (`12h`) or an RFC 3339
time and select `[since, until)`. `--project <root>` selects another project,
`--all` every one. `--max-load 16` counts only the runs whose `load_max` stayed
below 16, in the main report, `--tests` and `--value`; runs without a complete
load sample are left out. graft refuses combinations that make no sense.

Columns that need an explanation:

- `WAIT MED`, `WAIT MAX`, `WAIT WHY`: how long the runs waited and for what.
- `CPU MED`, `CPU SUM`: user and system time without the tasks that a task ran,
  since they have rows of their own. `--nested-cpu` counts them in; the `--task`
  report always does.
- `TREE MEM` is the peak of the whole process tree, `MEM MAX` that of the
  largest single process, `CGROUP PEAK` that of the heavy scope.
- `SAVED`: the wall time of the runs that the cache made unnecessary, and how
  many there were. `--max-load` does not filter it.
- `DB CPU`, `DB MEM`, `READ MAX`, `WRITE MED`, `WRITE MAX` appear when recorded;
  `-` means that a row has no value.

**Runs over their limit.** `limits.gate` is for `graft gate`, `limits.commit`
for `commit` and `amend`, and `limits.task` for the outermost task or
`graft exec`, with its deps and inner tasks (defaults in
[User config](#user-config)). After such a gate, task or exec graft prints
`graft: over the limit: merge took 9m12s without waits, above 8m0s (user config
limits.task)`. Under the table of `graft stats` similar lines name the 10 tasks
whose medians are farthest over. The time is without waits, except that commits
count their lock waits and the push.

**A step that runs long.** Nothing ends a step for its time. Every 30 minutes
the outermost graft prints `graft: smoke: go test ./... on pc has not finished
in 1h0m0s, still waiting for it (its waits included)`. The preparation of
`test_db`, the built-in `install`, deploy commands and services are not steps
and get no such line. To see whether a test package hangs, run on the machine
that the line names `pgrep -af '\.test '`, then `ps -o etime,time -p PID`: it
tells whether the process still uses CPU. `kill -QUIT PID` prints the
goroutines, but it also ends the package.

**Repeated failures.** When a task fails with the same first line of the reason
as its previous failed run in this tree, graft prints how long ago that was and
how many times in a row. A successful run breaks the row.

**Raw commits.** `bypass` is a plain commit that skipped the hook, as
`git commit --no-verify` does; one given up later by an empty message is listed
too. Merges, rebases and branches in `commit.local_branches` are not listed.
The session is `CLAUDE_CODE_SESSION_ID`, or `-` without one.

**Tests.** `--tests` lists the 20 slowest top-level tests and packages, up to 20
tests that failed in some runs, the 20 most skipped with the last reason, and
the flaky ones. A test is flaky when it both failed and passed on the same tree,
so a failure that a change fixed is not counted. A task that failed and then
passed under the same outer graft is listed as a rerun: such a retry hides a
flake. Two runs by hand are not a rerun.

**One number.** `--value` prints seconds with at most three decimals:

```sh
graft stats --value wall-p50 --task build --since 24h
```

`wall-p50` and `wall-p95` are the time of successful runs without waits and
need `--task`. `wait-p95` is the wait; without `--task` it takes the outermost
tasks. With fewer than `--min-runs` runs (default 3) it prints no value, says so
on stderr and exits 3. The runs of all work trees of the project count.

**Waits by reason.** In `--by here` and `--by profile-task` the row `nested
(already in parents)` holds the waits of grafts started by other grafts: they
are part of the parent's wait. In `--by repo` a removed work tree that graft
cannot match to one repository stays apart as `name (?)`.

#### Light and heavy commands

A task without `heavy: true` and a `graft exec` without `--heavy` run at once,
as long as their history is light. graft compares the runs of the last 14 days
with `limits.light` (10s by default), which only the
[user config](#user-config) can set: a project that raised it would take its
own tasks out of the machine's queue. Interrupted runs do not count.

- A task without the mark is refused after 5 runs or more, when fewer than nine
  in ten fit in the limit, by time without waits or by CPU, or when three of the
  last five did not. Runs on a `remote_heavy` host count by their time only.
- A task with the mark runs without the queue after 5 runs or more on this
  machine, when nine in ten took under 80% of the limit in time and in CPU and
  fewer than three of the last five runs anywhere were over it.
- A task with `awaits` is judged by its CPU here alone (see [Tasks](#tasks)).
- Commands of `graft exec`: see [One-off commands](#one-off-commands). Their
  history belongs to a form, that is the program, its subcommand, the arguments
  that are not flags and the names of the flags that select tests or change the
  kind of run. `go test -run Foo ./api` and `go test -run Bar ./api` are one
  form; `go test ./...` and `go test -bench . ./api` are two others. In
  `sh -c '…'` graft looks for a command it knows as heavy, and otherwise takes
  the first one that is not `cd`, `export` and the like. A script that runs its
  arguments, `"$@"`, belongs to the command in them.

A run that went over the limit says so at its end. `graft stats` of one project
lists the tasks whose mark and history disagree, and every task with `awaits`:

```text
graft: light over the limit: build took 12.0s without waits, above 10s (user config limits.light); if this goes on, its next runs need --heavy; mark it heavy: true or split it
graft: unmarked over 10s: test in projectA takes 12.4s by p90 own time (11.8s CPU, 5 runs); refused without --heavy; mark it heavy: true (user config limits.light)
graft: marked under 8s: build in projectA takes 5.1s by p90 own time (4.8s CPU, 5 runs); runs without the queue; heavy: true can go
```

A refusal exits 75, so a script can repeat the command with `--heavy`. A light
task also exits 75 when a graft inside one of its steps refused, with
`keep_going` too. Other steps may have run before that, so repeat only what is
safe to run twice. A step's own exit status 75 is an ordinary failure. Inside
work that is admitted or in the queue, a deploy, the gate or a step on the host nothing
is refused and no line is printed.

graft marks a nested refusal with a file in `TMPDIR`. If it cannot create the
file, it warns `refusal marker unavailable`, and a nested refusal exits 1.

#### Journal fields

```json
{"time":"2026-01-05T10:00:03.1+01:00","kind":"step","project":"/workspace/projectA","profile":"projectA:lint","task":"lint","top":"commit","step":"shellcheck scripts/*.sh","wall_s":41.2,"user_s":38.9,"sys_s":2.4,"max_rss_mb":9123.4,"tree_mem_mb":11840.2,"read_mb":12.5,"write_mb":310.2,"peak_write_mbs":96.4,"load_start":4.12,"load_max":9.8,"exit":0}
{"time":"2026-01-05T10:00:03.1+01:00","kind":"task","project":"/workspace/projectA","profile":"projectA:lint","task":"lint","top":"commit","steps":2,"wall_s":44,"user_s":40.1,"sys_s":2.6,"max_rss_mb":9123.4,"tree_mem_mb":11840.2,"read_mb":12.6,"write_mb":310.4,"peak_write_mbs":96.4,"load_start":3.9,"load_max":9.8,"exit":0}
```

A field that has nothing to say is absent. `kind` is one of:

- `step`: a process that a step started, a deploy script included, or a check
  that graft made itself (`builtin`).
- `task`: a whole task with its deps and inner tasks. A deploy is the task
  `deploy <target>`.
- `cache-hit`: a task that the cache skipped, with the time of the run it
  reused.
- `cache-miss`: a task that had passed in this tree before. `cache_changed`
  tells what differs: `tree`, `definition`, `inputs` (environment, `.env`,
  arguments, declared files) or `graft`. The values are not recorded.
- `command`: one graft command with its own time and CPU. `help` and
  `hook pre-push` leave none when they succeed within a second, and
  `graft stats --admissions` writes nothing.

What ran:

- `task`, `step`: the task, and the step on one line, cut to 200 characters.
- `profile`: `<repository>:<task>`, the same for all work trees of a
  repository, or `<repository>:exec:<program>`.
- `top`: the graft command above the run (`commit`, `gate`, `deploy`), or the
  outermost task. `in`: the task or deploy that ran this task.
- `run`, `parent`: this graft process and the one that started it. graft passes
  its own `run` down in `GRAFT_RUN_ID`.
- `exit`: the status, or -1 without one (a signal, a failure outside the
  processes).
- `reason`: up to 10 lines of a failure. It is the end of stderr, or of stdout
  when stderr was empty; with `tests:` it is the failed tests. A task has the
  reason of its first failed step. Output that went straight to a terminal is
  not captured.
- `commit`: `HEAD` of a gate task, when the tree was clean before and after.
- `worker_job`: `GRAFT_WORKER_JOB`, or else the host's `WORKER_JOB`.

Time and waits:

- `wall_s`, `user_s`, `sys_s`: wall time and CPU time. Work graft did not wait
  for, such as a daemon, is not in them.
- `wait_s`: the part of a task's `wall_s` spent waiting, waits of nested grafts
  included and overlapping ones counted once. A step has it for its wait on the
  host and for the waits of grafts it started.
- `wait_why`: `wait_s` by reason.
  - the queue: `queue` (behind other tasks), `load`, `io`, `writeback`, `swap`, `memory`,
    `settle` (the interval between admissions), `quiet` (quiet mode), `output`
    (nobody reads the task's messages), `host` (the queue on the host);
  - others: `lock`, `sudo`, `deploy` and `install` (an install that waits for
    a deploy, or for another install), `load-check` and `host-check` (checks
    that took a second or more).
- `waited_behind`: the command and task that held the queue or the lock.
- `core_s`, `forecast_core_s`, `forecast_by`: under `load.order: cost`, what
  the task took and what the queue expected, in core seconds, and the history
  the forecast came from: `step`, `form`, `class`, `exec`, `profile` or `none`.
  `core_s` is the CPU time since the admission, including measured container CPU,
  but at least 0.3 of the wall time without waits: what ran before it, such as
  the gate of an install, is not in it.
- `container_cpu_s`: the CPU time of the docker and podman containers the step
  started, matched by `--name` or the Compose project. `container_unknown`: the
  step started one graft could not match or read, such as a `docker run` without
  `--name`; the cost of that run is not kept.

Where it ran:

- `host`: the `remote_heavy` host. The CPU, memory and IO of such a line are
  those of the client here, not of the work.
- `here`: why heavy work that has a host ran on this machine, as in the line
  [`heavy, on this machine:`](#when-a-step-goes-to-the-host). For an
  `exec --heavy --local` this is `--local`, and `local_needs` is what else keeps
  the command here, if anything does. Only the journal has the reasons of gate
  steps and these:
  - `in a gate split by step, each step placed for itself`;
  - `GRAFT_HEAVY=local`, then `(--local)`, `(from graft <run>)` or
    `(from the caller)`: who asked for it.
- `heavy`: the step ran on the same machine as its nearest heavy task.

Memory, load and disk, all on Linux only:

- `max_rss_mb` is the peak of **one** process, the largest. Eight linters of
  1 GB side by side show 1 GB.
- `tree_mem_mb` is the peak of the **sum** over the process tree, without
  binaries, libraries and page cache. Processes shorter than the sampling
  interval (200 ms, after 10 seconds 1 s, up to 5 s for a tree of thousands of
  threads) can be missed, memory that two
  processes share counts twice, and containers started through docker are not
  in the tree.
- `cgroup_peak_mb` is the peak of the heavy cgroup scope, page cache and tmpfs
  included. Only the graft that created the scope records it.
- `read_mb`, `write_mb` are what was read from and written to the storage.
  Reads from the page cache and writes to tmpfs do not count.
- `peak_write_mbs` is the most the tree wrote in a second, in MB/s. A step
  shorter than 0.9 s has none, and processes under `sudo` are not seen.
- `load_start`, `load_max`: the 1-minute load average at the start and the
  highest one. Compare the times of two runs only at a similar load. A task's
  line covers its waits; the load it was admitted at is the `load_start` of its
  first step. A run on the host, and a task with one, have none.
- `db_cpu_s`, `db_mem_mb`: the CPU time and peak memory of the test database's
  container during a task with `test_db: true`, without its start and
  `migrate`. The container is shared, so tests of another work tree count too.
  They need docker on this machine itself, not Docker Desktop.

`GRAFT_GATE_INDEX_DIR` moves the index of the closed journals from
`<user cache dir>/graft/gate-index`. The directory must be private (`0700`).

`tests.jsonl` has a line per package, or per test file for jest and playwright.
Go packages answered from the test cache did not run and have no line:

```json
{"time":"2026-01-05T10:00:03.1+01:00","project":"/workspace/projectA","task":"test","top":"commit","tree":"9f2c...","runner":"go","package":"example.com/a/store","result":"fail","wall_s":2.7,"tests":[["TestSave",2.5,"pass"],["TestLoad",0.1,"fail","load_test.go:18: database unavailable"],["TestTable/empty",0,"fail","want empty result"],["TestTable",0,"fail"]]}
```

- `tests` has the top-level tests and the subtests that failed or were skipped:
  name, seconds, result, and the reason of a failure or a skip.
- `result` is `pass`, `fail`, `skip`, `build-fail`, or `flaky` for a test that
  a retry passed. A package that was cut off fails, with the tests that were
  running.
- `wall_s` is the run of the test binary without the build. For playwright it
  is the sum of the file's tests.
- `tree` is a fingerprint of the content of the tracked and untracked files. A
  commit or a rebase that keeps the content keeps it. Ignored files are not part
  of it; the files of `go test -overlay` are.
- `reason` on a package is the build output or a failure outside its tests.
- The step of a host whose output was cut has no lines here, and graft warns.
  To see all its failures, repeat it here with `GRAFT_HEAVY=local`.

#### Heavy admission waits

```sh
graft stats --admissions --since 24h
graft stats --admissions --since 24h --pc-admissions pc/admissions.jsonl
graft stats --admissions --since 2026-12-14T12:00:00+01:00 --until 2026-12-15T12:00:00+01:00
```

The report covers the queue of this machine for all projects. It counts the
decisions made in the window, each with its whole wait, even if the wait began
earlier. The groups tell why a step took the queue here and not on the host:

| Group | Step that waited here |
|---|---|
| A | The host was tried. A1: its queue timed out and graft went on trying both. A2: it timed out, no second try seen. A3: another outcome, such as a repeat here after the step wrote files. |
| B | graft's choice, worth a review. B1: this machine was free; journals of earlier versions only. B2: inline Python. B3: a Go test pattern taken for a path. |
| C | A restriction. C1: the caller asked for this machine. C2: a gate. C3: the test database. C4: inputs or tools. C5: outputs or actions. C6: others. |
| U | The records cannot be linked, or give no reason. |

- `WAIT` is the sum of all waits. `BEHIND` divides the queue time among the
  tasks that held up the others. "Queue without an assigned head" is the time
  for which the report found no such task, though there may have been one.
- Withdrawals (the host won) and refusals stand apart. If the groups do not add
  up to the admissions, the command fails and prints the difference.
- FIFO replay shows what one strict queue in order of arrival would have given.
  Displacement is how far the real order went from it. Priorities, handovers
  and a backlog from before the window move it too. Zero replayed admissions
  mean that there is no measurement.
- Caller wait is the time a step waited here or on the host, overlaps counted
  once. Steps without reliable times are under "unknown bounds" and not in the
  sum. Zero linked steps mean that there is no measurement.
- `--pc-admissions` names a copy of the host's `admissions.jsonl`; graft reads
  its rotations too, but does not fetch them. It gives exact waits there. They
  never enter the totals of this machine.

[The placement study](docs/admission-pc-share.md#whose-laptop-wait-was-it)
explains the groups and the limits of the method.

#### Admission journal fields

`admissions.jsonl` has a `wait` line at the first busy measure and at each
change of the reason (a return to an earlier reason at most once a minute), and
one closing line per ticket. Its `verdict` is `admitted`, `withdrawn` (the host
won, or the task ended before its turn) or `refused` (a deadline, a cancelled caller, a failed measure). A
`budget_spent` line says that a deploy used up its `deploy.load_wait` while the
task waited. A light gate never enters the queue and has no line.

| Field | Meaning |
|---|---|
| `run`, `kind`, `pid` | the graft process and what it admits |
| `measure`, `why` | the reading that decided, and the short reason |
| `queue_at`, `waited_s` | entry into the queue, and the seconds since the ticket began |
| `waits`, `wait_spans`, `behind` | closing line: seconds by reason, the measured intervals (`Start`, `End`, `Why`), and the task ahead |
| `runnable`, `limit`, `la1` | mean number of runnable threads, its limit, and the load average |
| `since_last_s` | seconds since the previous admission on this machine |
| `short_window` | the readings of an admission without a full `load.settle` |
| `blocked`, `io_some`, `io_full` | tasks in D state, and IO pressure in percent |
| `dirty_mb`, `dirty_limit_mb` | data waiting to be written, and its limit |
| `slice_reread_mbs` | MiB/s the heavy tasks read again after eviction, while their slice is full |
| `capped`, `open`, `open_capped` | from the disk state source: the IO wait comes from an `io.max` cap, a freeze is still open, and that freeze comes from a cap |
| `disk_fault` | why the disk state source gave no reading |
| `priority`, `rerun`, `past_load` | a priority entry, a priority rerun, the reason of `--past-load` |
| `rush`, `rush_project`, `rush_ticket`, `rush_branches` | `rush: "pass"` for an admission by rush, and what the rush is for |
| `forecast_core_s`, `forecast_by`, `delay_s` | `load.order: cost`: the forecast, its source, and how far the order moved the ticket back |
| `graft_cpu_s`, `graft_cpu_set` | CPU seconds of all `*-graft.slice` cgroups; compare two readings only with the same set |

A step has one `step_id` for all its tries on both machines, and `attempt`
numbers them from 1. These keys join `admissions.jsonl`, `stats.jsonl` and
`remote-broken.jsonl`; times and process ids do not. In `stats.jsonl`:

- `gate_placement` is the key of the gate whose admission the step ran under;
- `control` is what graft saw and answered over `{control}`: `ready`, `answer`
  (`GO` or `CANCEL`), `write_failed`. `GO` does not prove a start;
- `worker_status` is the host's status file: `reason`, `error`, `stage`,
  `queue_wait_ms`, `queue_at`, `queue_end`, `started`, `exit` and, as the
  host wrote them, `stages_ms`, its stages before the command;
- `host_waits` are the waits on the host, placed by `host_wait_end`, the time
  the answer came here. The two clocks are never mixed.

graft gives the host two variables and removes them before the command runs.
They link the journals and provide the command key for `load.order: cost`:

| Variable | Value |
|---|---|
| `GRAFT_PLACEMENT` | `<step_id>:<attempt>` |
| `GRAFT_COST_KEY` | `<digest>:<profile>`, or `<digest>.<form>.<class>:<profile>` for `graft exec`: the command, for `load.order: cost` |

## Services

Local processes that run in the background while you work, as units of
`systemd --user`.

```yaml
services:
  api:
    desc: the API server
    build: build                 # a task to run before the start
    systemd_unit: api.service    # required
    addr: ':${API_PORT}'         # optional; ${KEY} from the environment or .env
```

graft uses `systemctl` and `journalctl`, with a `daemon-reload` first when the
unit file changed. The command, its environment and its log belong to the unit.

`graft start` refuses an `addr` that something else listens on. Then it runs
`build`, starts the unit and waits until the unit is active and `addr` listens.
The wait has no deadline: every 30 seconds graft says what it waits for, and it
fails when the unit fails or stops.

`graft stop` stops the unit. With `addr` it then waits until the address is
free, for 10 seconds at most, and fails if it is not.

`graft restart` of a service that runs builds it first. While the build waits in
the queue or runs, and when it is refused or fails, the old process stays up.
So the build task must not write over the file that runs: the write can fail, or
the running process can crash. `go build -o` replaces the file itself; with
another tool write a new file and rename it into place
(`cp dist/web bin/web.new && mv bin/web.new bin/web`). When the build has to
write over that file, run `graft stop`, then `graft start`.

`graft logs <service>` prints the end of the journal; `-f` follows it.

## Test database

```yaml
test_db:
  image: postgres:18-alpine
  container: app-test-pg
  port: 55432                    # published on 127.0.0.1 only
  # socket: true                 # a unix socket in place of port, Linux only
  database: app_test
  user: app
  password: app                  # a throwaway local database
  settings: [fsync=off, synchronous_commit=off, full_page_writes=off, jit=off]   # the default
  tmpfs: 2g                      # optional: data in RAM (k, m, g; min 64m)
  migrations: migrations         # optional: a database per set of files
  migrate: [go, run, ./cmd/migrate, up]   # on every up, DSN in dsn_var
  dsn_var: TEST_DB_DSN           # default
  ready_timeout: 60s             # default; how often it reports a wait
  # remote: false                # steps with this database never go to a host
```

A task with `test_db: true` gets the address of the database in `dsn_var`:

- If the variable is already set, as in CI, graft uses that server as it is,
  without `migrate`. The DSN must be a `postgres://` URL that names `database`
  or the database of the current migrations, so a DSN of real work never
  reaches the tests. A DSN that a graft above gave its step for the
  same `container` does not count as set: `graft exec --test-db` in such a step
  migrates the same server from the tree as it is by then.
- Otherwise graft creates or starts the container, waits for it and runs
  `migrate`. If `.env` exists, graft keeps `dsn_var` in it up to date, for tests
  started from an IDE. `ready_timeout` is not a deadline: graft waits as long as
  the container runs.

`migrate` runs every time, so it must work both on an empty database and on one
that is up to date. In it `${TEST_DB_DSN}` (the name in `dsn_var`) is always the
database just started, whatever `.env` says. A task on a `remote_heavy` host is
described in [Test database on the host](#test-database-on-the-host).

A `migrate` that failed or was interrupted needs no cleaning up. The next run
tries `migrate` on the database as it is. When that fails too, graft creates the
database and its template again and runs `migrate` once more. It keeps the
database:

- for a later run, while a connection to it or to a copy is open or the owner of
  a copy is alive;
- for good, once a `migrate` has succeeded on it, or if the `user` is not a
  superuser. Neither does graft drop one that an older graft left half migrated.
  The error names the two databases to drop by hand.

A `migrate` whose program is missing, or that uses a variable that is not set,
stops the run before it touches the database; `recreate` has emptied it by then.

One `migrate` runs at a time on a server. If graft alone is killed, its
`migrate` goes on, and the next run waits for it to end.

`graft testdb up`, `down` and `status` manage the container by hand. After a
change of `settings`, `tmpfs`, `port` or `socket` graft warns that the container
is older than the config; `graft testdb recreate` applies it, and the data is
lost.

graft starts a new server with `min_wal_size=32MB`, so that it keeps less spent
WAL than the 80 MB of PostgreSQL. The same setting in `settings` wins.

**`migrations`.** Each set of migration files gets a database of its own:
`app_test_source` becomes `app_test_<hash>_source`. Branches and work trees can
then share the container: a migration of one does not break the tests of
another. graft drops a set, with its template and copies, at the next `up`:

- after 7 days without use, or after 6 hours if graft can read the migrations
  of every work tree and none has this set. A step on a `remote_heavy` host gets
  the list of sets from the work trees of this machine;
- at once, if its "graft used" timestamp is missing or unreadable;
- never while a connection is open or the owner of a copy is alive.

The set of the configured `database` itself (a name that ends in `_source`)
always has 7 days. A `database` with another name is dropped only if two
`migrate` in a row failed on it and none has succeeded yet. The next `up`
creates a dropped set again.

**`socket: true`.** The container runs without a network, and the server listens
on a unix socket in `<user cache dir>/graft/testdb/<container>/`. A published
port creates a network device for every container, which network managers and
SELinux log each time. libpq, pgx and lib/pq read the directory from `host`:

```text
postgres://app:app@/app_test?host=%2Fhome%2Fu%2F.cache%2Fgraft%2Ftestdb%2Fapp-test-pg&sslmode=disable
```

The path of the socket must fit in 107 bytes, or graft refuses the config. With
`port` set too, the config is an error. Inside the container
`docker exec … psql -h 127.0.0.1` still works.

**`tmpfs`.** It pays off when tests write much, as with a database per test. The
size limits the template and all databases that exist at once, and it is taken
from RAM as they grow. Everything is lost when the container stops; the next
`up` runs `migrate` on an empty cluster.

**In a sandbox.** Under `no_new_privs`, as in the sandbox of a coding agent,
SELinux does not let graft start docker. graft notices this and uses the server
that already answers. So run `graft testdb up` outside the sandbox first, and
let the sandbox connect to the socket or port and write to
`<user cache dir>/graft/testdb` (locks). `down` and `recreate` are errors there,
and the statistics have no CPU of the database.

### A database per test in Go

The package `github.com/aiseeq/graft/v2/testdb` gives every Go test its own copy
of the migrated database, so tests can run in parallel:

```go
func TestOrders(t *testing.T) {
	pool := testdb.Connect(t)          // a pgxpool on a copy of the template
	testdb.Truncate(t, pool, "orders") // empty tables that the test needs empty
	// testdb.NewDSN(t) gives the copy's DSN for another driver
}
```

`TEST_DB_DSN` names the source database that `migrate` fills. Its name must
contain `test` and end in `_source`, for example `app_test_source`. It is a URL
or key=value text; the text must not end in an empty value or a backslash. The
source needs a table `schema_migrations` with one row whose `version` is a
number.

The package makes the template `app_test_template` from the source, and the
copies `app_test_<test>_<owner>p<random>` from the template. It makes the
template again when the version in `schema_migrations` changes. After another
change of the source data drop the template yourself. `Truncate` works as
`TRUNCATE … CASCADE`: it also empties the tables that reference the given ones.

From PostgreSQL 15 on, a copy is reset after a test and used again in the same
test binary. This costs the server a third to a half of a new copy (measured on
200 tests, with templates of 184 and 525 relations). A copy is not used again
after a test that changed the schema, a planner statistic, a materialized view
or another system catalog; `go test -v` prints the reason. Copies left by a
finished binary are dropped when the next one starts.

## Tools

```yaml
tools:
  linter:
    go_install: example.com/linter/cmd/linter   # @vX.Y.Z pins it
    tags: [netgo]
    check: [linter, rules]       # its output must contain expect
    expect: some-rule
  migrator:
    go_install: example.com/migrator/cmd/migrator@v2.3.0   # its --version prints "dev"
    tags: [postgres]             # no check: the build info is read
    binary: migrate              # optional: its name on PATH
  shellcheck:
    manual: sudo dnf install ShellCheck   # no Go module: you install it
    check: [shellcheck, --version]
    expect: 'version: 0.11'
```

`graft tools` checks the tools. `graft tools install` and `graft init` also
install what fails, into `tools.bin_dir` of the user config; `graft tools
install-dir` prints that directory.

- With `check` and `expect`, a tool is right when `check` prints `expect` within
  30 seconds: a version, or better something the project needs, such as a rule.
- Without them graft reads the Go build info of the program: the package, the
  version if it is pinned, and the build tags if `tags` is set, which must be
  exactly those.
- `manual` needs both `check` and `expect`. graft prints the command and never
  runs it.
- Without a version graft compares the tool with the latest release and installs
  `@latest`. If it cannot learn the latest release, it warns and keeps the
  installed one. A local build (`(devel)`, `+dirty`) is kept.
- A pin is the oldest release that works: graft installs it and, in the build
  info, accepts any later one, but no local build or pre-release. Pin only when
  the project cannot work with an older release: `expect` already says what it
  needs, and a pin that nobody raises grows stale. A module in `modules.latest`
  is installed at `@latest` even with a pin, and graft asks you to remove it.
- If the check still fails because `PATH` finds another copy first, graft names
  both files. If the new copy will hide another one, graft warns before it
  installs.

## Environments and .env

```yaml
dotenv: .env                    # default
dotenv_template: .env.example   # optional: graft init copies it to dotenv
envs:
  local: {}                     # this machine
  test: {ssh: {host: 10.0.0.1, user: deploy}}
  prod: {ssh: {host: 10.0.0.2, port: 2222, key: ~/.ssh/deploy, options: [ConnectTimeout=10]}}
```

A command of an environment is a **string** or a **list**. A string is run by a
shell: `sh -c` here, the login shell over ssh. A list is run as it is. In a list
for this machine `${KEY}` comes from the environment or else from `.env`; a key
that neither has is an error, and `$$` is a literal `$`.

A list for an ssh environment must not have `${KEY}`: a local secret would get
into the ssh command line. Write a string there, and the server's shell takes
`$KEY` from its own environment.

graft reads `.env` key by key. It never sources the file and never passes on
keys that nobody asked for. A copy made from `dotenv_template` is readable by
its owner only. An existing file is not overwritten, and a missing template is
an error.

The parser accepts `KEY=value`, `export KEY=value`, `'literal'`,
`"escaped \" \\ \n \$"`, empty lines and `#` comments. In `KEY=abc # note` the
value is `abc`. Lines that other parsers read differently are an error with the
line number: `KEY=  # note` and `KEY=abc#def`. Quote a value that has `#`, and
put the comment of an empty value on a line of its own.

## Flags

A project can keep a journal of events that a person must look at: failed
requests, stalled jobs, unexpected errors in the log. The flag is raised while
an open event is not muted by an exception. `graft flags` shows it and the
events, `show` prints one event, `ack` closes one with a reason, and `mute` adds
an exception and closes the event. `--env` selects the environment, by default
`flags.default_env`.

Once a day graft shows the flag by itself, in one line on stderr after a
successful command:

```text
graft: flag RAISED (prod): 2 events to review, 1 muted by exceptions: graft flags --env prod
```

It is the flag of `default_env`, and after `graft deploy` that of the target's
environment. `graft flags` counts as the look of that day. `commit`, `amend`,
help, the hooks and a graft started by another graft do not show it. The read
takes at most 15 seconds. If it fails, graft warns, the command still succeeds,
and the next try is a day later. An environment that the adapter does not name
is skipped.

The file in `exceptions` has one rule per line:

```text
# env|class|substring|reason
*|http_failure|timeout calling provider|provider retries on its own
prod,test|log_error|disk almost full|disk alerts come from monitoring
local|job_stalled|*|jobs stall while the laptop sleeps
test|log_error|body:userID=0f1e2d3c|one account's data on test
```

- `env` is `*` or a list of environments with commas between them.
- `substring` is a part of the subject, case included, or `*` for the whole
  class. `body:` and `key:` look in the body or the key instead, and `subject:`
  is for a subject that itself begins with such a word.
- Only the reason may be empty or contain `|`; an empty one reads `no reason
  given`.
- A malformed line is an error, and `graft check` finds it in the staged file.

`graft flags mute <id>` takes the whole subject, or the part given by
`--match <text>` (`--match '*'` for the class). `--in body` or `--in key` looks
there; `--in body` needs `--match`. The rule is for the current environment, or
for all with `--all-envs`. The rule stays even if the event turns out to be
closed already.

`ack` and `mute` refuse an event that is not open, to keep the note of whoever
closed it. The `sql` adapter does this in one statement. The `http` adapter
checks first and closes then, so a note written in between is overwritten.

The journal is read through one adapter, `sql` or `http`.

**sql** is a PostgreSQL table read with psql:

```yaml
flags:
  default_env: prod
  exceptions: tools/flags-exceptions.conf
  sql:
    table: app_events
    columns:                    # id, class, subject, status, last_seen, note required
      id: id
      class: kind
      subject: subject
      body: body
      status: status
      severity: severity
      key: object_key
      times: times_seen
      first_seen: first_seen_at
      last_seen: last_seen_at
      note: note
      noted_by: noted_by
      noted_at: noted_at
    open_statuses: [open]
    resolved_status: resolved
    actor: agent                # written to noted_by; default graft
    psql:
      local: [psql, '${DB_DSN}', -X, -q, -t, -A, -v, ON_ERROR_STOP=1]
      prod: "sudo -u app sh -c 'exec psql \"$DB_DSN\" -X -q -t -A -v ON_ERROR_STOP=1'"
```

Keep these psql flags: graft sends the SQL on stdin and expects JSON back. If
the table does not exist yet, the flag is down, and graft says so. Times are
shown in UTC. A `timestamp` column without a zone is read in the zone of the
database session.

**http** is a JSON API:

```yaml
flags:
  default_env: prod
  exceptions: tools/flags-exceptions.conf
  http:
    list: {path: /api/journal, query: {status: open}, items: data.items, total: data.total, page_size: 500}
    get: {path: '/api/journal/{id}', item: data}
    ack: {method: PUT, path: '/api/journal/{id}/status', body: {status: resolved, note: '{reason}'}}
    fields: {id: id, class: type, subject: subject, body: body, status: status, times: timesSeen, first_seen: firstSeenAt, last_seen: lastSeenAt, note: note}
    open_statuses: [new, in_progress]
    transport:
      local:
        base_url: http://localhost:8090
        headers: {Cookie: 'session={token}'}
        token: [./scripts/dev-token]          # run here; its output fills {token}
        dotenv: [ADMIN_PASSWORD!]             # .env keys for the token command, as for tasks
      prod:
        # run in the environment (over ssh); graft quotes the values for the shell
        command: "API_METHOD={method} API_PATH={path} API_BODY_B64={body_b64} sh -s"
        stdin_file: scripts/api-request.sh    # fed to the command
```

An environment has either `base_url`, with `headers` and `token` if needed, or a
`command` that prints the response. `items`, `total` and `item` are dotted paths
into the response. `fields` are names of the event's own top-level fields,
without dots. Times are RFC 3339. graft reads page after page up to `total` or
to a page shorter than `page_size`. The query parameters are `limit` and
`offset`; `list.limit_param` and `list.offset_param` rename them.

## Deploy

graft does not know how to deploy your project; your script does. graft runs it
in the foreground between the checks before it and the records, ticket notes and
Jira moves after it. A deploy is also noted in the tickets it brought to the
target ([ticket notes](#ticket-notes)).

```yaml
deploy:
  remote: origin                # HEAD must equal this remote's branch
  branch: main                  # its main; default: the current branch's name
  untracked: [backend, web]     # where untracked files block; default: anywhere
  load_wait: {budget: 10m}      # the default; past it a line, the wait goes on
  targets:
    test:
      env: test                 # see envs
      deps: [db-smoke]          # tasks run first, as a task's deps
      run: [bash, deploy/deploy.sh, --env, test]   # argv, run here
      version: "cat /opt/app/VERSION"              # prints what the target runs
      deployed_sha: {path: /opt/app/DEPLOYED_SHA, sudo: true}
      reviewer_reminder: {statuses: [Testing]}
      dotenv: [REGISTRY_TOKEN, 'SMTP_HOST?']       # .env keys for the script
      dotenv_sets: [db]
      status: "cat /opt/app/state.json"
      logs: "docker logs --tail {lines} app-{args} 2>&1"
      release_notes:
        transitions:            # In Progress goes to Testing, to the reviewer
          - from: [In Progress]
            to: Testing
            types: [Story, Task, Bug]          # default: every type
            assign: "<reviewer accountId>"
            keep_assignee_labels: [internal]   # these stay with their assignee
            require_comment: "How to check"    # no move without this comment
        glint: low              # no move while glint finds low and above
    prod:
      env: prod
      deps: [test]
      run: [bash, deploy/deploy.sh, --env, prod]
      requires: test            # only the version the test target runs
      confirm: sudo             # a password or a fingerprint before the run
      deployed_sha: {path: /opt/app/DEPLOYED_SHA, sudo: true}
      approved_release:         # only commits of checked items go out
        statuses: [Ready for release, Done]
        label_statuses: {internal: [Done]}     # also these, for the label
        prefix: "Product v"     # and in a "Product v…" version all approved
        ignore_paths: ["docs/**", "*.md"]      # such commits ship nothing
        non_release_parents: [PROJ-100]        # parents that only collect work
        dormant:                # see Dormant work
          - {key: PROJ-123, reason: "off in production, no live provider"}
          - key: PROJ-124
            reason: "checkout waits for its provider"
            disabled_by: "the checkout.v2 flag is off"
            outside_version: "Product v16.11"
        attribute:              # a commit that names no item, or a wrong one
          - commit: 0123456789abcdef0123456789abcdef01234567
            item: PROJ-123
            reason: "the key was left out of the message"
      release_notes:
        transitions: [{from: [Ready for release], to: Done}]
        subtasks: true          # subtasks follow their parent
        comment: "Released {release}, version {version}"   # for this target

release_notes:
  jira:
    project_keys: [PROJ]        # required: SHA-256 is shaped like a key too
    # the default text
    comment: "Deployed to {target}, version {version}, commit {short}"
    project: Product            # fills {project} in a comment
    skip_statuses: [On Hold]    # leave these items alone: no note, no move
    skip_keys: [PROJ-100]       # these too, and no subtask follows them
    description_words: [refactor, linter]
    require_time: true          # see Jira estimates and worklogs; default false
    quiet: {subtasks: true, labels: [internal]}   # no notes on these
```

More target keys are in [Release windows and
hotfixes](#release-windows-and-hotfixes), [Freeze](#freeze) and [Release
pages](#release-pages). Jira credentials are the user's, not the project's:
`jira.env_file` in the [user config](#user-config).

`graft deploy [--redeploy] [--take-back --reason TEXT] [--unapproved]
[--past-freeze REASON] [--glint-ticket KEY] <target> [-- args]` goes in this
order:

1. The required keys of `dotenv` and `dotenv_sets`, the `${KEY}`s in `run` and
   what the `deps` need must be set. All that are missing are listed.
2. The work tree must be clean, and HEAD must equal the branch on
   `deploy.remote`. A branch of the same name on another remote must not hold
   changes the deployed branch lacks, such as a pull request merged on a mirror.
   The refusal gives the merge and the push. A rebased commit counts as there
   when its exact lines are. A remote without that branch is skipped, and one
   that cannot be read stops the deploy.
3. The target's `window` must be open, except for a hotfix.
4. `requires`: that target's `version` must print the version being deployed.
5. `deployed_sha` tells what the target runs: the deploy prints its version and
   commit, and the commits it brings and takes back. Then the target's rules
   run: the same commit, a take-back, a hotfix, the [approved
   release](#approved-release) and the contents of the window's version.
6. `verify: full`, the Jira estimates and the freeze.
7. The `deps` run in order, each once. A failure stops the deploy before the
   script, except for a task in `freeze.advisory` on the frozen branch.
8. `confirm: sudo` asks for a [confirmation](#confirmation). The tree and HEAD
   are checked again after it.
9. `run` plus `args` run in the foreground with `GRAFT_DEPLOY_TARGET`,
   `GRAFT_DEPLOY_ENV`, `GRAFT_DEPLOY_SHA`, `GRAFT_DEPLOY_VERSION`,
   `GRAFT_DEPLOY_PREVIOUS_SHA` and the listed `.env` keys. An optional `KEY?`
   that is set nowhere is left out. Between building and shipping the script can
   call `graft deploy check-head`.
10. The tree and HEAD are checked once more, the deployed commit is recorded,
    and the merge into the trunk, the Jira versions, the release page, the
    [release notes](#release-notes-and-transitions) and the [sweep](#sweep)
    follow.

Two deploys to one target from one repository wait for each other.

What the commit on the target decides:

- **The same commit.** A target with `confirm` refuses it before anything runs,
  and `--redeploy` lets it through. Other targets deploy it again.
- **`--redeploy`** repeats only the commit already on the target. Another HEAD
  is refused, and so is a target whose deployed commit is unknown.
- **A take-back.** Without `approved_release`, a deploy that would drop commits
  the target runs is refused with up to 20 of them. Pass `--take-back --reason
  TEXT` when that is intended. The reason is recorded on the target in
  `<deployed_sha>.journal`, not in Jira. In a shallow clone, or when the
  deployed commit is unknown here, graft cannot see a take-back and does not
  refuse.
- **`deployed_sha.sudo`** reads the file with `sudo` in the target's
  environment, so on this machine it may ask for a password before the
  confirmation does.

### Exit codes of a deploy

- The script's own status, with `the deploy script failed with exit status N;
  nothing recorded`.
- 1 for a refusal, and also when the script succeeded but something after it
  failed: an assignee is not set, the Jira versions or the release page are not
  kept, the take-back, withheld or freeze record was not written, or HEAD moved
  or the tree changed during the run (then the deployed commit is not recorded).
  The lines above name what is left.
- 3 when the target is live and recorded but `merge_into_trunk` failed, with
  `deployment succeeded, trunk merge failed`. It wins over 1. A script can exit
  3 too, so automation reads that line and not the status alone.

A failed ticket note or Jira move is a warning and does not change the status.
Neither do release notes skipped because Jira cannot be read, nor a failed write
of `deployed_sha` (`the deployed commit is not recorded`). In the last case write
the commit into the file by hand before the next deploy, which reads from it what
goes out.

### Checking a deploy

`graft deploy check <target>` runs the checks of `graft deploy <target>` without
flags and lists every refusal in one pass. It writes nothing, asks for no
password (`sudo -n`), and does not run the deps or the confirmation. It also
prints `version.manual`, what the deploy will do and, when Jira answers, what
will happen to each item.

A deploy itself stops at the first of these: missing keys or deps, sudo that is
refused here, a dirty tree, unpublished commits, a closed window. Past them it
returns all refusals at once.

A check that lacks its input is named on a `not checked: …` line with the
refusal that closed it:

| Not read | Not checked |
|---|---|
| the deployed commit | `approved_release` and the version checks |
| the approved release did not run | the release version, the window version's contents |
| an item of the release | what the refusal of `version-select` closes |
| no single version (`version-select`) | `outside_version` and every check against the version; the statuses of the items and of their subtasks are still checked |
| the version's item list | `version-status`, `version-subtasks`, `version-human-check` |
| a commit the target already runs | the window version's contents |

`graft deploy versions` prints the version and the commit of every target.
`graft deploy status <target> [-- args]` and `graft deploy logs <target>
[--lines N] [--grep RE] [-- args]` run the target's `status` and `logs` in its
environment. `{args}` is filled and quoted as in tasks, so do not quote it
yourself; a command without `{args}` refuses arguments. With `deployed_sha`,
`status` names the deployed commit first.

### Confirmation

`confirm: sudo` proves that a person is there. graft drops cached credentials
first (`sudo -k`; with `timestamp_type=global` in your other sessions too) and
refuses the deploy when sudo then passes without asking (`NOPASSWD`, a PAM stack
that lets anyone through). Make sudo ask, or remove `confirm`.

- In a terminal sudo asks until the password is given. Ctrl-C stops it.
- Without a terminal only a fingerprint can confirm. graft asks the reader up to
  10 times and then stops the deploy; do not start it again until the user
  answers.
- When another sudo holds the reader, graft asks again every 3 seconds without
  counting and says so every 10 minutes. A machine whose sudo does not use the
  reader looks the same: stop the deploy and run it from a terminal, or set sudo
  up for the reader.
- With `pam_faillock` a refused finger may count as a failed login.

`graft install` does not wait for a deploy that waits for its confirmation.

### Which item a commit is for

Every check and every Jira step asks which items a commit is the work of. The
rest of its keys are mentions, which only `reviewer_reminder` looks at. A commit
is the work of:

- the item its `approved_release.attribute` names, whatever the message says;
- else the first key of the subject and the keys right after it, joined by
  spaces, `,`, `+`, `/`, `&`, `and` or `и`, and also a key right after `;` or
  opening a sentence, with the keys after that;
- else the lines of the body that are a key alone, as `graft commit` writes the
  key of the branch.

`fix: PROJ-1 x; PROJ-2 y` is the work of both, `fix: PROJ-1 after PROJ-2` of
PROJ-1 alone. graft cannot tell a key that opens the subject as a mention: begin
such a commit with the key of its own item, or attribute it.

`attribute` ties a commit already in history to its item. `commit` is the full
hash, `item` a key of `project_keys`, `reason` says why (graft names an entry
without one), and each target has its own list. The revert of an attributed commit follows it; a commit that
brings the work back needs its own entry. A bad entry is a config error, and so,
in `graft check` and in every `graft deploy` command, is one that names an
unknown commit or changes nothing.

### Approved release

`approved_release` lets a commit out only when every item it is the work of
passes. It needs `deployed_sha`, `release_notes.jira`, and `statuses` or
`prefix`:

- `statuses`: the item is in one of them, or in one its label adds in
  `label_statuses`.
- `prefix`: the item has a fix version that begins with it, and that version has
  approvers who all approved it in Jira. With `statuses` too, both must hold.
- A subtask is judged by its parent's status, labels and version, never by its
  own.
- An open subtask holds its parent. Only Done closes a subtask, not Ready for
  release, and `skip_keys` changes nothing here. A parent in
  `non_release_parents` holds nothing, and a plain `dormant` entry of the parent
  or the subtask lifts the hold.

Merges are not checked, and these commits pass without an item:

- a revert; a revert of a revert brings the work back and is checked;
- a change to nothing but `ignore_paths` and the version files graft bumps;
- the same with `go.mod` requirements and `go.sum`, while every module the main
  packages outside `ignore_paths` build from keeps its version. graft compares
  them for this machine's GOOS, GOARCH and GOFLAGS, so it does not see a module
  only another platform needs. A changed `go`, `toolchain` or `replace` line
  needs an item.

The deploy also stops when no deployed commit is recorded or Jira does not
answer. The refusal lists the commits, then each item with its status and
versions: what to fix in Jira. `--unapproved` ships anyway, with a warning and a
list of exceptions.

The release must contain the commit the target runs, or a hotfix would be taken
back out. The refusal gives the merge for each hotfix or release branch that has
it, and `--unapproved` does not skip this check. `--take-back` has no effect
here either: to roll back, commit a revert and deploy it.

`graft commit` warns when a commit names a subtask of a `non_release_parents`
item but changes files outside `ignore_paths`: that code belongs to a release
item. With `ticket.pattern` set, the listed keys must match it.

#### The whole Jira version

With `version` the release must be exactly one Jira version. It needs
`statuses`:

```yaml
approved_release:
  statuses: [Ready for release, Done]
  version:
    match: '^Product[ .]?\d\d\.\d\d\.\d\d$'   # default: any name
    manual: ["QA smoke on TEST passed"]        # reminders in deploy check
    human_check: {from: [Testing], labels: [noqa, internal]}
    refs: {version-subtasks: "2.2"}            # your rule numbers in refusals
```

graft takes the commits going out and their items, a subtask as its parent, and
refuses with these IDs ([dormant](#dormant-work) entries loosen some):

| ID | Rule |
|---|---|
| `commit-items` | every commit going out passes `approved_release` |
| `version-select` | the items share exactly one unreleased, unarchived version that matches `match` |
| `version-top` | each item is in that version and in its approved status, upper and lower case included |
| `version-status` | so is every other item in the version, with commits or not |
| `version-subtasks` | the version holds no subtasks, only their parents |
| `version-umbrella` | the subtasks of each item with commits are Done, with the exceptions above |
| `version-human-check` | see below |
| `version-approval` | the version has approvers and all of them approved |
| `version-items` | Jira gave the items and the version's list |

Items in the version without commits in the release are only a warning. When no
commit needs an item, these checks are skipped.

`human_check` wants proof that somebody else looked. An item carries one of
`labels`, or it last came into its approved statuses from one of `from`, moved
by an account other than the owner of the Jira token. If Jira counts the current
status as done and it is not an approved one, that last move is left out of the
history. An unreadable or unexplained history refuses. The check cannot tell a
person from another agent with an account of its own.

When a hotfix already took trunk work to the target, that work is not asked to
be in the current version, provided that git links the two commits: one names
the other by hash (at least 7 characters), it carries `(cherry picked from
commit …)`, or a commit of the release names both. Put onto the hotfix, the
trunk work must change nothing but version lines and raised `go.mod`
requirements with their `go.sum` lines. An unlinked pick is named in the refusal
with the command that links it, an empty commit with both hashes.

### Dormant work

`approved_release.dormant` lists code that ships while its feature is off. Each
entry needs `key` and `reason`; `disabled_by` names the flag or setting.

- A **plain entry** covers the item and its subtasks. The item, or its parent,
  must be in an approved version, but its status does not matter.
- An entry with **`outside_version`** lets code out though its item is not in
  the version. It needs `disabled_by`, its value must match `prefix` or
  `version.match`, and it covers its exact key only: not a parent's subtasks and
  not a subtask's parent. It excuses the item's status and version, nothing
  else, so an open subtask still holds its parent.

An `outside_version` entry works only in the release of that version: other work
of the version goes out in the same deploy, and the version is unreleased and
approved by everybody. Then the deploy prints `ships dormant outside <version>`,
and the release page lists the item only there. In any other release it is read
as a plain entry, so the item must be in an approved version. The contents check
of `release_version` still refuses a dormant item that has no commits in the
release.

A refusal for an item outside the version says who took it out, when Jira's
history tells, and shows an entry to add. Remove `outside_version` when the item
enters its version (graft says so), and the entry when the feature is on and
checked. Dormant items otherwise move through Jira like any others. For an item
that only collects work use `skip_keys` and `non_release_parents`.

### Release notes and transitions

After a deploy, graft comments on the items whose work it delivered and moves
them. It needs a previously recorded commit to know what was delivered. An item
gets this only when:

- it is assigned to the owner of the Jira token, now or at some point before;
- it is not in a to-do status, in `skip_statuses` or in `skip_keys`;
- the target runs its work ([Work on the target](#work-on-the-target));
- not all of its commits are of the types docs, test, style or ci. A merge
  counts by the commits it brings.

A done item gets only the comment. A comment may use `{target}`, `{version}`,
`{short}`, `{sha}`, `{project}` (needs `project`) and `{release}` (needs
`release_version`).

**`transitions`** move an item from a status in `from` to `to`. A status may be
in one `from` only. An item elsewhere, or of a type outside `types`, keeps its
status.

- `assign` hands the moved item to that account. The assignee stays when the
  item or its parent has a label of `keep_assignee_labels`, and when the item is
  a subtask, for the reviewer checks its parent. Subtasks of an item in
  `skip_keys` are handed over.
- `require_comment` (needs `assign`) holds an item to be handed over until the
  token's owner has commented with this text since the item last entered `from`.
  A release note that itself contains the text is a config error.
- `subtasks: true` moves the subtasks of a delivered parent from the same
  `from`. One whose own commits the target does not run stays, with the reason.

**`glint`** (`low`, `medium`, `high` or `critical`) holds every item while glint
finds anything of that severity and above in the deployed commit. It runs at
most once, when something would move, in a clean tree at that commit: yours, or
a temporary one set up as `graft worktree add` does. A failed setup or a run
without a report holds the items too.

A **held item** keeps its status and assignee, and the deploy prints `KEY: NOT
MOVED to …` with the reason and goes on. The next deploy tries again, and `graft
deploy handover <target> [KEY...]` does it without a deploy once the comment is
written or the findings are fixed. The command fails while an item is still
held. With keys it takes only items whose work is on the target. When the
findings left are accepted as an item of their own, name that open item with
`--glint-ticket KEY` on the deploy or the handover, and the items move.

**`quiet`** leaves out the comment on subtasks or on items with the labels, and
nothing else. The parent of a quiet subtask gets one comment per deploy, but no
move. Moves still notify by e-mail.

**`description_words`** lists word roots, in any case, that a description meant
for readers should not use. `graft deploy check` and `graft deploy` remind you
of each item graft will comment on that uses one or has no description. Subtasks
are left out, and a reminder stops nothing.

**`reviewer_reminder`** needs `project_keys` and works on every target not named
`prod`. After a deploy it names the items in its `statuses` that somebody else
is reviewing there, so that you write in them what changed. It looks at the
keys, and their parents, in the commits since the one on the `requires` target
or else on `prod`, or in the last 500 commits with a key, and leaves out what
this deploy delivered. A Jira error is only a warning.

### Jira estimates and worklogs

With `release_notes.jira.require_time: true` a deploy to the target named
`test`, and its `graft deploy check`, refuse before the deps when an item lacks
an estimate, when an item about to move lacks a worklog, or when Jira cannot be
read.

- **Estimate.** Each Task, Bug, Story and subtask the commits are the work of
  needs its own positive Original estimate. The commits are those since the
  deployed one, or the whole history when none is recorded; a shallow clone that
  cuts them must be fetched further. When the record cannot be read, the deploy
  is refused for that alone and no estimate is asked. Commits that change only
  version files, or only what every `approved_release` target has in
  `ignore_paths`, need none.
- **Worklog.** An item moves, by a deploy, a handover or an applied sweep, only
  with a worklog of its own that started after the item last entered a working
  status. Those are the `from` statuses of all `transitions`, except the ones
  that lead to a sweep's `done` without an `assign`. A worklog from In Progress
  still counts after Testing and Ready for release; a return to In Progress
  needs a new one. If the item never entered such a status, its creation time
  counts.

graft only reads worklogs. Write both with the Jira API, the time from the
refusal:

```text
PUT /rest/api/2/issue/PROJ-123
{"fields":{"timetracking":{"originalEstimate":"4h"}}}
POST /rest/api/2/issue/PROJ-123/worklog
{"timeSpent":"1h 15m","started":"2026-10-01T10:05:00.000+0000"}
```

Other targets deploy all the same: the item stays in its status, and the warning
names it. After logging the time, run `graft deploy sweep prod --apply` or wait
for the next applied sweep.

### Work on the target

The release notes, the handover, the sweep and `graft deploy check` ask whether
the target runs the work of an item. graft answers from git, over the whole
history of the deployed commit and the remote branches:

- **on the target**: every commit of the item is there, or its change is: a
  rebased or cherry-picked copy, or a change that would alter nothing. Version
  files and `ignore_paths` do not count;
- **missing**: a commit is only on another branch. That holds a subtask and the
  sweep, not an item this deploy delivers;
- **taken out**: a revert removed all of it, or the deploy withheld it. graft
  compares files here and does not trust the message of the revert;
- **unknown**: a revert left other files than a clean one gives, a part of the
  work is gone, no commit names the item, or the clone is shallow.

Unknown work stops no deploy but moves neither the item nor its parent. A line
says what to look at. Settle it by hand and move the item in Jira yourself, for
`graft deploy handover` refuses it too. In a shallow clone the items a deploy
delivers by their own commits still get their comment and move.

graft does not see work that a merge dropped (`git merge -s ours`, a conflict
resolved without it), nor work taken out by a commit that neither begins with
`revert` or `reapply` nor says `This reverts commit`. Both count as on the
target. A cherry-pick that was altered and changed again later is recognized
only by the line `git cherry-pick -x` adds.

### Sweep

A deploy moves only the items of its own commits. `release_notes.sweep` also
catches the rest: a first deploy, work that went out earlier, a parent whose
commits all name its subtasks.

```yaml
release_notes:
  transitions: [{from: [Ready for release], to: Done}]
  sweep:
    apply: true        # default false: only print the moves
    done: Done         # the default; one of the transitions must lead there
    days: 30           # the default: commits this recent choose the items
    stale_days: 3      # the default, see the table
    dropped: []        # statuses of subtasks closed without work
```

It runs after each deploy to the target, once a day after another graft command
(not `graft commit` or `graft amend`), and as `graft deploy sweep <target>
[--apply]`, which moves only with `--apply` whatever the setting says. Start
without `apply` and turn it on when the list reads right.

The sweep looks at the items of the token's owner, now or before, outside
`skip_keys`, that the commits of the last `days` are the work of:

| Item | Sweep |
|---|---|
| in the `from` of the transition to `done`, all its work on the target | moves it with that transition's `assign`, `require_comment` and the target's `glint`; with `approved_release` only if its commit would pass |
| a parent whose subtasks are all Done, all their work on the target | moves it by the target's transition from its status, or to `done`; with `approved_release.prefix` only in an approved version |
| such a parent not started, or in a status no transition or `approved_release` names | listed: it was put aside by hand |
| a parent with a subtask that has no commit (unless its status is in `dropped`), or with work that is missing, taken out, unknown or on a local branch only | stays, with the reason |
| Done, but its work is not in the trunk, not on the target or taken out (the last not for a status in `dropped`) | listed |
| not started or in `skip_statuses`, with commits in the trunk | listed |
| in another status, all its work on the target, the newest commit `stale_days` old | listed |
| ready, but some of its commits are only on branches outside the trunk | listed with the branches |

An item that lacks its comment is held for `graft deploy handover`. Adding a
held key to `skip_keys` drops it from the held list. Putting the sweep's `done`
into `skip_statuses` is a config error.

`graft deploy sweep` reads the target's commit with `sudo -n` and falls back to
the last recorded one. The daily sweep reads no server and uses that record, so
it starts after the first deploy or `graft deploy sweep <target> --apply` from
this repository. A failed sweep is a warning. Deploys, handovers and sweeps move
the items of a target one at a time; the daily sweep waits for them up to three
minutes and then leaves the work to the next command.

### Release windows and hotfixes

```yaml
version:
  mode: file
  build_branches: ['hotfix/*', 'release/*']   # builds 1.2.3.1, 1.2.3.2
deploy:
  hotfix:
    branches: ['hotfix/*']      # these go out any time, from what base runs
    label: hotfix               # every item of a hotfix carries it
    base: prod                  # the target a hotfix branch starts from
  targets:
    prod:
      requires: test
      window:
        days: [mon, thu]        # mon tue wed thu fri sat sun
        at: "15:00"
        until: "19:00"          # required
        tz: Europe/Berlin
      approved_release: {statuses: [Ready for release, Done]}
      merge_into_trunk: true    # record the release branch on the trunk
      verify: full              # every verify.full task passed on this tree
      release_version:
        enabled: true           # required
        name: "Product {dd}.{mm}.{yy}"
        hotfix: "Product {dd}.{mm}.{yy} hotfix"
```

- **Window.** Outside it the target refuses and names the next one. `GRAFT_NOW`
  (RFC 3339) replaces the clock, to rehearse a release.
- **Hotfix.** The branch must start from the commit `base` runs, and all items
  of each commit need `label`; reverts and changes to only the base target's
  `ignore_paths` pass. The window and `approved_release` do not apply,
  `requires` does. graft then prints the merge to make into the trunk and into
  an open release branch: the next release from either refuses without it.
  `hotfix` cannot be combined with `deploy.branch`.
- **Withheld work.** Revert a commit on a `build_branches` branch to keep it out
  of this release. The trunk keeps the commit, graft lists it on the target in
  `<deployed_sha>.withheld`, and later releases check it until it passes or is
  reverted in the trunk too. A deploy with `--unapproved` records nothing here:
  check the reverted commits by hand before the next release. A withheld commit
  already in the deployed history is checked again when a deploy changes its
  files. If a refusal names a withheld commit whose change is on the target
  already, remove its line from that file. Work that comes back in another
  item's commit or under another file name may go unnoticed.
- **`verify: full`** names the `verify.full` tasks without a passing full run on
  this tree and does not start them. A pass with skipped tests counts.
- **Failed tests.** After a test of a task in `deps` failed, every target refuses
  until that test, or the whole task, has passed on this line of work. The
  refusal comes before the deps and names the [rerun](#repeating-failed-tests)
  of the test first, then its task: a minute tells whether the fix helped. It
  goes by the run records, so the task needs `tests` and `cache` or a place in
  `verify.full`. Tests a deploy script starts by itself are not looked at.

`merge_into_trunk` (needs `deployed_sha`) pushes a merge that keeps the trunk's
tree, so the next deploy from the trunk contains what the target runs. The merge
goes to `deploy.remote` first, then to the other remotes. It is made only when
the trunk has all the work of the branch. A commit it lacks must be a revert,
change nothing when picked onto the trunk, or be linked by hash, in either
message, to a trunk commit it matches; version files do not count. Otherwise the
deploy names the commits and [exits 3](#exit-codes-of-a-deploy): cherry-pick
them onto the trunk and merge again.

`release_version` keeps one Jira version per window:

- A release refuses while the window's version lists an item that no commit
  going out is the work of. `--unapproved` and a repeated deploy skip this.
- After the release the window's version, or the earliest unreleased one renamed
  to the day, or a new one, gets the build in its description and is released.
  The next window's version is created.
- A hotfix puts its items into the day's `hotfix` version and releases it.
- Writing versions needs the Manage versions permission (in a team-managed
  project, the Administrator role). A failure after the release prints `versions
  NOT KEPT` and the deploy exits 1.
- `enabled: false` leaves Jira's versions alone, while `name` and `hotfix` still
  name the release for `{release}` and the release page.

### Freeze

A freeze holds the acceptance target at one release branch while the customer
reviews a Jira version. Put `freeze` on the release target. It needs `requires`
(the target it holds), `approved_release.prefix`, `deployed_sha` on both targets
and `release_notes.jira.project_keys`.

```yaml
freeze: {branch: "release/{version}", types: [Bug], advisory: [lint]}
```

- `branch` is `release/{version}` by default, `{version}` being the Jira version
  without the prefix. Quote it in a one-line mapping.
- `types` may join the version after the freeze. Other items added later are
  refused.
- `advisory` tasks only warn when they fail on the frozen branch, in a deploy, a
  merge or a file-mode release, and the failure is recorded. Each must be a
  direct dep of one of the two targets or a top-level gate step, and no other
  dep or gate step may run it.

`graft deploy freeze <target> <Jira version>`, run on the trunk, pushes the
branch and the tag `freeze/<target>/<version>`; without a version it shows the
freeze. The version may be renamed in Jira while frozen. To add a project to
`project_keys`, thaw and freeze again.

While the tag is on a remote, the acceptance target takes only that branch and
only commits of items in the version. [Dormant](#dormant-work) work with an
`outside_version` entry for that version passes too, on the same conditions.
`graft deploy --past-freeze 'reason' <target>` goes past these checks and
records the reason. A hotfix follows the hotfix rules and is recorded as well.

The freeze ends by itself when the frozen branch is deployed to the release
target and the commit, the release page (when configured) and the freeze journal
are all written. Otherwise it stays active and graft says so. `graft deploy thaw
<target> [--reason 'reason']` ends it by hand and leaves the tag
`freeze-thaw/<target>/<version>/<time>`; `git show <tag>` prints the reason. A
page that was not published is not retried.

The tags live on the remotes. To keep removed ones from coming back in a clone,
set `fetch.pruneTags`, or `remote.<name>.tagOpt --no-tags` for each remote.

### Release pages

```yaml
deploy:
  targets:
    prod:
      release_page:
        parent: "123456"                  # required: the parent page's id
        title: "{release}: release notes" # the default; needs {release}
        fix_types: [Bug]                  # the default: fixes, others changes
        subtasks: parent                  # default list: each on its own row
        technical_labels: [release-technical]
        labels: {changes: Changes, fixes: Fixes, technical: Technical changes}
```

After a release graft publishes a page in the Confluence of the Jira site, with
the same credentials. `{release}` is the version of the window or the hotfix
(`release_version`), or the approved versions the items came from
(`approved_release.prefix`); one of them must be configured. With `--unapproved`
there may be no approved version to name the page, so set `release_version`.

- The page starts with the release, linked to its Jira version when there is
  one, the day and the target. Each build has a section with its changes, its
  fixes and the items that wait for the next release. `--unapproved` adds the
  commits and items shipped by exception, with the reasons.
- A second release with the same title adds its section. A build already on the
  page is left as it is, except for its freeze journal.
- `subtasks: parent` shows the parent once in place of its subtasks. A parent
  with one of `technical_labels` goes into a single row named by
  `labels.technical`, unless it is on the list itself.
- `labels` renames `release`, `date`, `target`, `build` (default `Build
  {version}, commit {short}`), `changes`, `fixes`, `moved`, `none`, `issue`,
  `summary`, `type`, `technical`, `exceptions` and `freeze_journal`.
- A failure prints `release page NOT PUBLISHED`, and the deploy exits 1. The
  page is also not published when `--unapproved` could not read the approvals.

### Version modes

- **file**: the version is in `version.file`. `graft commit` raises it (a patch
  by default) together with every `sync` file, each of which must hold the same
  version. The checks compare them in the index, which catches a badly resolved
  merge.
- **git-tag**: versions are annotated tags `v<X.Y.Z>`, and `graft version`
  prints `git describe`. `graft release` tags the next patch, or `--minor`,
  `--major` or `--version X.Y.Z`; the first release is **v0.1.0**. Other tags,
  such as `v1.0.0-rc1`, are ignored.
- **none**: no version.

What `graft release` checks, pushes and tags is described in [graft
release](#graft-release).

### Checks

These run on what a commit stages, in `graft commit`, `graft check` and the
[pre-commit hook](#hooks). Exceptions are set under `checks` in
[.graft.yaml](#graftyaml).

- **Secrets**: private keys in PEM, AWS key ids, `PGPASSWORD=`, Google keys
  (`AIza`), quoted `re_` and `GOCSPX-` keys, Stripe keys (`sk_live_`,
  `sk_test_`, `rk_live_`, `rk_test_`) and JWTs, tokens of GitHub (`ghp_`,
  `github_pat_`), GitLab (`glpat-`), Anthropic (`sk-ant-`), OpenAI projects
  (`sk-proj-`), Slack (`xoxb-`, `xoxp-`, `xoxo-`, `xapp-`, `xwfp-`) and
  Telegram bots, and `extra_patterns`. Secret file names are refused too:
  `.env` and `.env.*` (not the templates `.example`, `.sample`, `.template` and
  `.dist`, also of one environment: `.env.production.example`), `*.pem`, `*.key`, `*.p12`, `*.pfx`, `id_rsa*` and
  `id_ed25519*` (not `*.pub`). A finding names the place and the kind, never the
  value. `checks.secrets.exceptions` exempts a path from both. Binary files and
  files committed earlier are not scanned.
- **Large files**: a binary file is refused unless its extension is in
  `binary_extensions`. Binary files over `max_binary_bytes` and text files over
  `max_text_bytes` are only printed. A symlink to an absolute path is refused,
  for it leads nowhere in another clone.
- **Ignored sources**: a commit that changes a `.gitignore` fails when a source
  file becomes hidden by it. A rule that names the exact file is taken as
  intended. Git reads the rules from the work tree, so every `.gitignore` in the
  scanned directories must match the index and be no symlink. Dependency and
  build directories (`node_modules`, `.next`, `.venv`; `out`, `dist` and `build`
  beside a `package.json`) and nested repositories are skipped, test reports are
  not. Set extensions and exceptions in `checks.ignored_sources`. `graft check
  --ignored-sources` audits all the rules, also without `.graft.yaml` or with
  the check turned off.
- **Reverts**: a commit must not silently take back one of the last `depth`
  commits of HEAD's first-parent line, as a tree from an old base does. For an
  intended revert, name the commit (7 characters of its hash or more) or the
  file in the message; `git revert` does. Moves, version files, `exceptions` and
  files that `git rm --cached` left on disk under an ignore rule do not count.
  Taking back only a part of a commit's change to a file is not noticed.

#### Leaks

With `leaks` in the [user config](#user-config), graft keeps private names out
of public repositories. It checks the added lines and the message of every
commit to a repository with a remote under `public_remotes`. A line moved within
the commit is not added.

- **names**: functions, methods and types in camel case, of at least
  `min_name_length` characters, declared in `private_sources`. A name that
  public Go code in GOROOT or the module cache also uses is dropped, and so is
  one this repository declares at the top level of its own non-test code. The
  first run indexes the module cache into `<user cache dir>/graft/leaks`.
- **terms**: every match of a pattern in `terms_file`.

A line with `graft:leak-ok <reason>` passes, and `leaks.allow` passes a name or
a term everywhere. Files git treats as binary (`-diff`, `binary`) and the
metadata of pictures and PDFs are not read. Only the check of a commit graft
makes sees them, through the `textconv` of a diff driver.

`graft leaks <revision>…` scans commits already made, merges included, with any
`git rev-list` arguments: `graft leaks --all` takes every branch and tag. It
needs Git 2.36 for merges and stops at one with more than two parents. Fetch
pull requests first: `git fetch origin '+refs/pull/*:refs/pull/*'`.

`graft init --global` installs a global `pre-push` hook that runs this check on
what the push URL does not have yet, and a global `pre-commit` hook that applies
the [hook](#hooks) rules in repositories with `.graft.yaml` where `graft init`
has not run. In other repositories graft does not start. It needs Git 2.54. A
test that commits into a scratch repository with a `.graft.yaml` sets
`GIT_CONFIG_GLOBAL=/dev/null`. `git push --no-verify` skips the check knowingly.
With `leaks.github_visibility: true` graft asks `gh` whether a GitHub repository
is private, and takes it as public when `gh` cannot tell.

## Worktrees

`add`, `sync`, `clean` and `deploy sweep` find the trunk in the same way:
`--trunk` where the command has it, or the HEAD branch of `deploy.remote` or of
the only remote. With several remotes it is the HEAD branch that a local branch
of the same name tracks; if none or two of them match, set `deploy.remote` or
pass `--trunk`. Without a remote it is `main` or `master`, whichever exists, or
the branch of the main worktree. When both exist and the main worktree is on
neither, or none exists and it is on no branch, pass `--trunk`.

### graft worktree add

`graft worktree add [--trunk <ref>] <branch> [<base>]` makes a worktree at
`<user cache>/worktrees/<repository>/<branch, / as ->`, `~/.cache` on Linux. The
branch is the existing one or a new one from `<base>`, by default the trunk;
`--trunk` and `<base>` exclude each other. A new branch gets its upstream from
its first `graft commit` push. A path in `go.work` or in a `replace` of `go.mod`
that leads out of the repository (`../kit`) is linked beside the worktree, so it
builds as the repository does. A link already there must lead to the same place.

A checkout lacks what git does not track. `worktree` in the `.graft.yaml` of the
branch brings it in, so the gate and the tasks run as in the main worktree:

```yaml
worktree:
  copy: [.env, oracle/]      # untracked files or folders, with permissions
  setup: [generate-config]   # tasks run in the new worktree after the copy
  link:
    - key: [frontend/package-lock.json]   # same files, same dependencies
      paths: [frontend/node_modules, frontend/admin-app/node_modules]
      setup: frontend-deps   # runs when a key differs or a directory is absent
  disposable: ["*.stamp", frontend/dist]  # ignored paths that can be rebuilt
```

- **`copy`** fails on a file the main worktree lacks, on one git tracks and on
  special files such as sockets. A failed copy or setup leaves the worktree, for
  the fix and a rerun of the task there.
- **`link`** links `paths` to the main worktree when every `key` file is the
  same and every directory exists there. Otherwise the group's `setup` task
  installs them in the worktree, once for all the groups that name it and before
  the tasks of `setup`; a group whose setup runs for another one is not linked
  either. Later that task removes the links first, so it never installs into the
  main worktree. `graft gate` warns when a key has come to differ and names the
  task to run.
- **`disposable`** patterns without `/` match a name at any depth. With `/`
  before the end they start at the root and cover what is below; `out/` matches
  only a folder, `/config.yaml` only the file at the root. Name only what the
  project can rebuild: `clean` deletes it without asking.

### graft worktree clean

`graft worktree clean` lists every worktree but the main one and every local
branch without a worktree. With `--apply` it removes those whose work is in the
trunk: the worktree, then the copies of the branch on the remotes, then the
local branch. Then it removes branches that exist only on a remote, by the rules
below. It fetches first and reads the `worktree` settings from the trunk's
`.graft.yaml`, not from yours.

Work is **in the trunk by content** in one of two ways:

- Merging it would leave the trunk's tree as it is, apart from the version.
- Each of its commits is in the trunk with the same subject and patch, though
  later commits may have changed the same lines. The trunk must then also hold
  what the branch changes in version files beyond the version and in the
  requirements of `go.mod`. A branch with a merge commit passes only the first
  way, and so do uncommitted and untracked files, which count as a commit on
  HEAD.

The hashes do not matter, so rebased and cherry-picked work counts.

| Label | When | What to do |
|---|---|---|
| `would remove`, `removed` | the work is in the trunk | `--apply` |
| `would prune`, `pruned` | the worktree's folder is gone | `--apply` |
| `in work` | locked, a process works or has a file open in it (Linux), used or its ignored data changed within `--min-age` (1h), an unfinished Git operation (rebase, merge, bisect), or uncommitted changes the trunk lacks | wait or finish it |
| `unmerged` | the trunk lacks lines, or they conflict | merge it, or `graft worktree archive` |
| `check` | the commit subjects are in the trunk but the content is not | look at the difference |
| `check` | ignored data, a submodule with files, a nested worktree or files hidden from `git status` would be lost | move the data, or name it in `disposable` |
| `check` with `not removed`, `not fully removed` or `removed, its branch stays` | the removal failed; the run goes on, the exit code stays 0 | follow the reason; the next run does not mention a folder git let go |
| `kept` | a remote branch may not go, see below | |
| `already gone` | the branch was deleted on the remote meanwhile | |
| `skipped` | another `clean` runs in this repository | |

Ignored files that do not hold a worktree: `disposable` and `link` paths,
unchanged `copy` files, symlinks, `node_modules` and other caches of build
tools. A `copy` file that changed, or that the main worktree lacks, is data. If
a tool works in a worktree in turns, with no process in between, lock it for the
whole job: `git worktree lock --reason TEXT`.

A **remote branch** goes, `release/` and `hotfix/` included, when the live trunk
of its remote contains its head and its last commit is older than `--min-age`.
With `worktree_clean.authors` set, a branch whose last commit is by somebody
else stays (`kept`), unless your local copy of it goes in the same run; without
the list graft does not look who made it. graft sees who wrote that commit, not
who pushed the branch: one that somebody has just started from your commit, with
no commits of its own yet, goes too. Protect a permanent branch such as
`staging` on the server, or pass `--trunk`, and read the run without `--apply`
first.

If the work is in that trunk only by content, the branch goes only when all of
this holds too:

- `worktree_clean.authors` in the user config names the author of each of its
  commits outside the trunk, and none of them is a merge or empty;
- it is no `release/` or `hotfix/` branch, and no local branch has its name;
- no open pull request comes from it or goes to it. graft asks `gh` or the
  `open_prs` command of the host; if they cannot answer, the branch stays, and
  so does the branch of a fork.

With `--trunk`, remote branches are left alone. A remote that pushes to other
URLs than it reads and an archived repository on GitHub keep theirs. The
deletion uses a lease, so new commits keep the branch. A force-push of the trunk
in the same moment can still slip through.

`--in <directory>` (repeatable) cleans each repository with a `.graft.yaml`
directly in that directory, and does not go with `--trunk`. The run goes on past
a repository that fails and then exits 1. With `--apply`, `clean` also removes
the golangci-lint caches of worktrees that are gone. The tree a killed merge left
goes by the rules above, as any other worktree. Its directory `graft-merge-*` in
the temporary directory goes once the tree is gone and nothing but links is left.

### graft worktree check

`graft worktree check [--trunk <ref>] [--json [--merged]] <path>` tells a tool that is
about to remove a linked worktree whether something would be lost. It removes
nothing, reaches no remote and uses the trunk as last fetched.

| Exit | `clear` | Meaning |
|---|---|---|
| 0 | true | nothing would be lost |
| 3 | false | something would go with it, the text says what |
| other | none | it could not tell: not a linked worktree, an unreadable folder, a missing object |

By the rules of `clean` it counts commits, the index, changed files, ignored
data and submodules. It also counts an unfinished operation, commits only the
worktree's own refs or reflog reach, files marked `assume-unchanged` or
`skip-worktree`, and nested worktrees. A lock, a running process and the age do
not count. Settings given only by `git -c`, `GIT_CONFIG_COUNT` or
`GIT_ALTERNATE_OBJECT_DIRECTORIES` do not reach it.

`--json` prints one object. Decide by `clear` or the exit code, since the other
fields only describe the tree:

| Field | Content |
|---|---|
| `path`, `clear`, `operation` | the worktree, the verdict, the unfinished operation |
| `detached_commits`, `changes`, `hidden_changes`, `nested_worktrees`, `submodules` | a number of commits, then lists for a person to read |
| `roots` | ignored data: `name`, `directory`, `files`, `bytes`, `partial` |
| `more_roots`, `files`, `bytes`, `limited` | totals; lower bounds when `limited`, after 1000 files |
| `newest` | the time of the newest ignored file; absent when there is none or the walk stopped |

`--merged` adds whether the commits of HEAD are in the trunk by content, as
`clean` judges them. It does not change `clear`, and what is not committed does
not change it:

| Field | Content |
|---|---|
| `merged` | the verdict |
| `trunk` | the ref they were looked for in |
| `unmerged_reason` | what it lacks; empty when merged |

### graft worktree archive

`graft worktree archive [--trunk <ref>] [--name <slug>] [--reason <text>]
<branch>` saves a rejected branch as an annotated tag `archive/<slug>` on every
push remote, then removes its worktree, the local branch and its copies on the
remotes. If a step fails, run the command again with the same `--reason` and
`--name`, and it goes on from there.

- Uncommitted and untracked files go into the local ref
  `refs/graft/archive/<slug>-draft`, which graft does not push. `git show
  --first-parent <ref>` shows it, `git switch --detach <ref>` brings it back and
  `git update-ref -d <ref>` drops it.
- It refuses before the tag when the worktree is locked or in use, or holds what
  neither the tag nor the draft keeps: ignored data, an unfinished operation,
  hidden files, submodules, nested repositories, files a filter would store
  otherwise. It also refuses when `worktree_clean.authors` is set and a commit
  outside the trunk is by somebody else. A branch that is only on a remote needs
  that list.
- A remote copy that is not in the trunk there goes only when the tag on that
  remote keeps all its commits, `worktree_clean.authors` names their authors, no
  open pull request uses it and it is no `release/` or `hotfix/` branch.
  Otherwise it stays, with the reason. With `--trunk` all copies stay, and so
  does one on a remote that pushes to other URLs than it reads.

`graft worktree archive --list [<RE>]` lists the tags and drafts with their
reasons, and exits 1 when a tag cannot be read.

### graft worktree stale

`graft worktree stale [--here] [--uncommitted 3h] [--unmerged 24h]` finds
forgotten work: files changed at least that long ago, and work outside the local
trunk whose latest commit is at least that old. Only the kinds you name are
checked, and at least one is required. It looks at the main worktree, the
registered ones and those under `<user cache>/worktrees`; `--here` looks at the
current one only, and `--in <directory>` adds directories. A `worktree.copy`
file counts as changed when it differs from the main worktree's, unless
`disposable` names it. Deleted files are skipped. It exits 0 with `nothing
stale`, 1 with findings, and 2 when a check could not be made, for instance
without a local trunk; then pass `--trunk`.

### graft worktree sync

`graft worktree sync [--trunk <ref>] [--push]`, run in a worktree, fetches,
rebases the branch onto the trunk and brings uncommitted changes back
uncommitted. It commits nothing.

- A commit that conflicts stops the rebase: `git rebase --continue` or
  `--abort`. Conflicts of module raises resolve as in [graft
  merge](#graft-merge).
- Uncommitted changes that conflict stay in the files with markers and in the
  stash too. Resolve them, then run the `git stash drop` command graft printed.
  All worktrees share one stash, so a bare `git stash drop` may drop another
  worktree's work.
- An untracked file that the trunk adds stops the sync before anything changes.

`--push` then updates the branch's upstream with `--force-with-lease`. The trunk
must be a branch, and the upstream must have the same name as yours; make the
first push with `git push -u <remote> <branch>`. It refuses before the rebase
when the upstream has commits that neither the branch nor its reflog has, when
the branch is the trunk or the HEAD branch of the server it pushes to, when that
HEAD cannot be read, and when the remote has several push URLs.

### Running cleanups daily

A systemd user service and timer keep the worktrees and the [Go build
cache](#go-build-cache) small:

```ini
# ~/.config/systemd/user/graft-worktree-clean.service
[Service]
Type=oneshot
ExecStart=/absolute/path/graft worktree clean --apply --in %h/projects
KillMode=mixed
Nice=10
IOSchedulingClass=idle
IOWeight=10

# ~/.config/systemd/user/graft-worktree-clean.timer
[Timer]
OnCalendar=daily
Persistent=true
OnStartupSec=15min

[Install]
WantedBy=timers.target
```

Make a second pair for `graft gocache trim --apply`, and add
`TimeoutStartSec=12h` to its service: a timer never starts a unit that still
runs, so one hung run would hold off all the later ones.

- systemd does not search `~/bin`, so give the absolute path.
- `KillMode=mixed` stops graft alone. It waits for the git command it runs and
  stops before the next repository; the default would kill git midway.
- `IOWeight=10` is what keeps the deletes behind other work on a busy disk, for
  the idle class does not reach the cgroup.
- `Persistent=true` records the start of a run, not its end, so a run cut short
  by a reboot counts as done. `OnStartupSec` starts it again after the boot.
- A failed repository fails the unit: `journalctl --user -u
  graft-worktree-clean` names it.

## Go build cache

Go keeps a build cache entry for five days after its last use and has no setting
for that, so on a machine with many worktrees the cache holds builds nobody will
repeat. `graft gocache trim` reports the entries of `go env GOCACHE` unused for
longer than `--older` (25h by default), and with `--apply` removes them. The
default keeps what was built in the last day; a project not built for longer
builds cold once. The fuzz corpus stays, and a directory that is not a Go cache
is refused.

It removes in batches of up to 1000 entries or 256 MiB. Before each one it waits
until the disk and memory are calm, and for up to two seconds until less than
64 MiB is dirty or being written on the whole machine. After `--max-wait` (4h)
of waiting in total it leaves the rest to the next run, which starts at the
subdirectory where this one stopped: `<GOCACHE>.graft-trim.next` names it. A
stopped run finishes its batch and prints a summary marked `interrupted`.
`--batch-sync fs` (or `GRAFT_GOCACHE_BATCH_SYNC=fs`) also syncs the filesystem
after each batch. The default is `none`, for on a shared filesystem such as
btrfs that sync stalls everybody's small writes for seconds.

Run it [daily](#running-cleanups-daily). If the disk still fills up, add a timer
with `OnCalendar=hourly` for

```sh
graft gocache trim --apply --free-below 80G --older 6h
```

It exits without reading the cache while the filesystem has that much free.
Below that it removes what was unused for 6 hours, so choose the threshold with
cold builds in mind. Trims of one cache run one at a time under
`<GOCACHE>.graft-trim.lock`; a run that waited three minutes for the lock skips.

## Development

graft builds, tests and commits itself through its own `.graft.yaml`:

```sh
go run . smoke     # the gate's task: glint and the quick tests
go run . all       # the gate and every test, with the race detector
go run . install   # ~/bin/graft, after the pilot's gate (see Install)
go run . commit -m "..."
```

`smoke` leaves out the tests that need Docker and the long scenarios (release,
deploy, merge, worktree, remote host); `all` runs them. go vet and gofmt are
steps of the gate itself; `go run . vet` and `go run . fmt-check` run them
alone.

Run the tests with `go run . test` or `go run . test-race`, not with `go test`,
which skips those that need PostgreSQL or Docker (`GRAFT_TEST_PG_DSN` and
`GRAFT_TEST_DOCKER`, set by the task). The task first runs everything with
PostgreSQL, on the `remote_heavy` host when the user's settings allow it, and
then reruns here, with Docker too, what was skipped. It fails if anything is still
skipped other than what `scripts/service-tests.go` lists with a reason. With
flags, as in `go run . test -- -run TestName`, the selection runs once here with
both services.

## License

MIT
