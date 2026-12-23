# graft

One command line for the development workflow of every repository you work
in, in place of a Makefile and shell glue. `graft commit` stages changes,
bumps the version, checks content and staged Markdown lex outputs, commits
with the work item key taken from the branch name, and pushes to every remote.
`graft amend` performs the same content checks without pushing. Neither runs
the full gate or waits for the machine. Run `graft gate` for the full gate;
install and release also run it. Hooks installed by `graft init` keep
plain `git commit` out while letting git's own merges, rebases and
cherry-picks through content checks. Around the commit: project tasks with
dependencies and locks, background services, a disposable test database,
pinned tools, the event journal (flags) and a deploy wrapper.

What differs between projects lives in `.graft.yaml` at the repository root.
graft is a single Go binary with no shell dependency in its core.

## Install

```sh
git clone https://github.com/aiseeq/graft && cd graft
echo GRAFT_PILOT=$HOME/src/some-project > .env   # a project of yours that uses graft
go run . install    # builds, checks, runs the pilot's gate, atomically replaces ~/bin/graft
```

and later `git pull && go run . install` in that checkout. Every project's
hooks run `~/bin/graft`, so before replacing it `install` runs the gate of
one project, the pilot (`GRAFT_PILOT` in `.env`, which git ignores), with
the new binary first on `PATH`; a failing gate always refuses installation.
The installed graft runs the pilot gate only to diagnose the failure.
Without a pilot it refuses;
`go run . install -- --no-pilot` skips it,
for a first install or a machine with no project yet. Put `~/bin` on
`PATH`. `go install github.com/aiseeq/graft/v2@latest` works too, but puts a
second graft in GOBIN (`~/go/bin`): the hooks run whichever comes first on
`PATH`, so keep one. Requires git 2.31 or newer, `graft worktree clean` and
`check` 2.34. A project can require a graft version with
`graft: ">=X.Y.Z"` in `.graft.yaml`: an older graft refuses to work on it.
The install hints install the latest: graft versions are not pinned.

Settings that belong to the person rather than to a project live in
`<user config dir>/graft/config.yaml` (`~/.config/graft/config.yaml` on
Linux):

```yaml
jira:
  env_file: ~/secrets/jira.env   # deploy release notes: JIRA_BASE_URL, JIRA_EMAIL, JIRA_API_TOKEN
tools:
  bin_dir: ~/bin                 # where graft tools install puts binaries; default: go install's GOBIN
leaks:                           # keep private names out of public repositories (see Checks)
  public_remotes: [github.com/someone/]       # a repository with a remote under one of these is public
  private_remotes: [github.com/someone/secret-tool]  # private even under a public prefix: the narrower prefix wins
  private_sources: [~/work/projectA]          # private projects: their Go declarations are private names
  terms_file: ~/.config/graft/private-terms   # "kind: regexp" per line: keys, domains, addresses, names
  min_name_length: 10                         # default 10
  allow:
    - {term: SomeName, reason: why this name is fine everywhere}
worktree_clean:                  # what goes from the remotes by content (see Worktrees)
  authors: [you@example.com]     # your own author emails; none: only ancestors of the trunk go
  open_prs:                      # hosts other than GitHub: prints the branches open PRs come from and go to, one per line
    - {host: example.org, run: [list-open-prs, "{owner}", "{repo}"]}
load:                            # heavy tasks on a shared machine (heavy: true in a task)
  threads: 4                     # default 4: {threads}, GRAFT_THREADS and GOMAXPROCS in heavy tasks
  settle: 10s                    # sliding window for the mean runnable count
  interval: 5s                   # minimum gap between heavy admissions on this machine
  poll: 5s                       # default 5s; 0 anywhere here means the default
                                 # without a disk state source a poll under 5s waits 5s, the IO pressure window; a retry or a deadline can still end it early
  continue:                      # on a host of remote_heavy: the next step of a check passes the queue (see below); no key: every step queues
    passes: 2                    # tasks admitted this way that run at once
    load: 20                     # runnable count and LA1 must be below it, below half of it in half mode
    free: 10GB                   # MemAvailable must be at least this; units MB, GB, MiB, GiB
    work: 120s                   # run time of the steps since the last ordinary admission
    gap: 30s                     # longest pause between two steps
  order: arrival                 # default; cost: cheap tasks go ahead of dear ones that came up to an hour earlier (see below)
limits:                          # graft stats marks the tasks over them, by median without the waits; a run over says so when it ends; project .graft.yaml limits override these except machine-wide light
  gate: 1m                       # default 1m: the full graft gate
  task: 8m                       # default 8m: any other task, a test run before a deploy, merge or release
  commit: 10s                    # default 10s: commit or amend, including waits and any push
  light: 10s                     # default 10s: machine-wide heavy boundary; only this user config may set it
commit:
  conventional: true             # default false: graft commit refuses a subject that is not Conventional Commits
  local_branches: ['nightly/*']  # a plain git commit on these passes the hook after the checks: no gate, version or push
modules:
  latest: [github.com/someone/, example.org/team/] # raise these modules before graft release and install
remote_heavy:
  host: pc
  up: [scripts/remote.sh, up]
  run: [scripts/remote.sh, run]
  git: false                    # set true when run carries the tree's Git metadata
  test_db: [ssh, -o, BatchMode=yes, pc, graft, testdb, server] # optional: brings the test database server up on the host, outside run's sandbox
  load: [ssh, -o, BatchMode=yes, pc, cat, /proc/loadavg] # optional: prints the host's load average
  threads: 16
  when: busy                    # default for user config; also: always
  broken_exit: 125              # run's transport failure status
install:
  hosts: [pc]                   # copy installed binaries to the same absolute path
```

Machine pressure limits are shared with akit's `busy` command. Set them in
`<user config dir>/akit/pressure.yaml` (Linux: `~/.config/akit/pressure.yaml`),
using the [akit pressure keys and defaults](https://github.com/aiseeq/akit/blob/main/pressure/limits.go).
The keys are `runnable`, `max_io_full`, `max_dirty_mb`, `max_mem_some`,
`max_swap_kbs` and `swap_window`; graft's `load:` holds only its task queue
settings.

With `commit.conventional` graft commit wants the subject as `type(scope)!:
description`, the type one of build, chore, ci, docs, feat, fix, perf,
refactor, revert, style, test; git's own `Revert "..."` passes. The project
setting overrides the user config, including `false` overriding `true`.

`commit.local_branches` are branches whose commits stay on the machine until
the project merges them, such as a batch of edits a scheduled tool leaves for
the project to look at: there a plain `git commit` passes the pre-commit hook
after the checks (secrets, large files), without the gate and the version
bump, and nothing is pushed. Merging the branch brings the gate (see Hooks).

`modules.latest` lists Go module and npm git repository path prefixes. Before
`graft release` and before an install task builds a binary, graft raises
matching Go requirements in tracked `go.mod` files to the latest versions
visible through the user's Go proxy settings, then tidies the module and
refreshes an existing vendor tree. Set `modules.foreign_go: true` in the user
config to also raise every other Go requirement, within its current major
version; if Go reports that one requested version conflicts with another
module's requirement, graft removes that module's pin and retries, letting Go
select a compatible version. Add a `replace` with no version on its left side
for a foreign module to `go.mod` to keep the replacement source code in use;
Go may still raise its `require` version as a transitive dependency, while
builds use the version or source named by `replace`, and one for a single
version stops applying then. Replaced modules are skipped as direct raise
candidates. A failed foreign Go raise, a downgrade of an existing requirement,
or a change to the `go` or `toolchain` directive is rolled back with its
`go.sum` changes and reported as a warning, while raises of `modules.latest`
remain. A `vendor/modules.txt` tree skips the foreign Go raise with a warning.
Set `GRAFT_MODULES_HOLD=1` to skip the raise during `graft release` and
install. An install at a commit that carries a version tag installs that
release as it is, and a `graft release` inside an install task keeps the
modules the install has raised. `graft gate` checks the current tree and does not raise modules.
Graft also
raises npm dependencies in `package.json` whose
git URL is under one of those prefixes and ends in a `#vX.Y.Z` semver tag; npm
ranges, shorthand specs, branches, and commit hashes stay as they are. When a
`package-lock.json` covers the package, graft refreshes its resolved commit
with `npm install --package-lock-only` followed by
`npm update <name> --package-lock-only`. npm must be installed when a matching
dependency can be raised.

A public Go proxy answers `@latest` from a cache that lags a push by up to half
an hour, so list your own Go prefixes in `GONOPROXY` (`go env -w
GONOPROXY=example.com/you/*`): their latest version then comes from the
repository itself.
A hotfix or release branch (`deploy.hotfix.branches`, `version.build_branches`)
keeps its Go and npm dependency versions, and graft says so: it carries a
candidate someone approved, and a raise there would ship a change outside the
approval (`approved_release` counts a changed `go.mod` as shipped unless no
shipped binary's module moves); the
trunk takes the raise.
Projects can also set `modules.hold_branches` to branch globs for this behavior
without enabling any of the deploy or version behavior of those other settings.
On matching branches graft leaves module requirements alone and reports
`modules.hold_branches` as the reason.
Offline or otherwise unknown latest versions produce a warning and leave that
dependency alone. Release and install raise modules in a temporary worktree
and gate the resulting dependency commit before advancing the main branch.
An unrelated dirty file does not block that fast-forward and stays local; if
a dirty path overlaps a path in the raise commit, graft reports
`graft: modules not raised` with the conflicting path and leaves the raise
unapplied. Install makes its build clone from the raised commit, so the
installed binary includes the raised module versions.
Install pushes a raised trunk only when every configured push URL has that
branch exactly at the raise commit's parent; otherwise it warns and leaves the
raise unpublished. Publish local commits with `git push <URL> <branch>` after
reconciling any remote changes. A failed gate discards the raise, reports
`graft: modules not raised`, and
continues on the original commit; a release then runs its full gate on that
commit before publishing. Without
`modules.latest` or `modules.foreign_go`, module versions are left alone.

A gate whose last 5 runs that really ran their steps each stayed under 2 s CPU
and 300 MB, since the last change to the parts of the config the gate depends
on, does not wait for a busy machine. Changes to `version`, `ticket`, `push`,
`checks`, `commit`, `merge`, `deploy`, `release_notes`, `release`, `flags`,
`limits` and `worktree` do not reset that history:
it says so, its heavy tasks run with it, under the same memory ceiling. When a
busy gate splits steps between this machine and its host, the local remainder
can also skip the queue after five matching runs whose local steps stay under
those limits. A heavy
task, and any other gate as a whole, starts when the machine is not busy,
using measurements from `github.com/aiseeq/akit/v2/pressure`. The mean number
of runnable tasks must be below `runnable` in `pressure.yaml` (the machine's
thread count by default, halved in half mode). The 1-minute load average must
be below that same `runnable`, or below the machine's thread count when
`runnable` is unset or higher, halved in half mode too: the ten-second mean can
fall into the gaps between the bursts of a multi-process task, and LA1
still sees that load. The wait names LA1 and its limit, `pressure.yaml
runnable` or `machine threads`. Equality blocks in both checks.
The queue head reads `procs_running` in `/proc/stat`, subtracting the reader
each time. It averages the readings over a sliding `load.settle` window
(10 seconds by default). It samples once a second, or more often for windows
shorter than three seconds. Sampling continues between pressure checks and
across polls while the queue waits. The count covers the whole machine,
including processes in containers outside the command's process tree.

Heads share observations in `load.lock.runnable` in the user cache. The
next head can use a full window immediately, including after a cancellation.
If the window is incomplete it waits for the remaining coverage. With no
observations, or a gap of more than 1.5 seconds between samples, it collects
a fresh window before admission, unless one of two other measurements covers
it.

The first is the kernel's own count. Each sample, and each admission, keeps
the run and wait time of `/proc/schedstat` (format `version 17`) in the same
file; its growth over a gap is the load of that gap, also while no graft
sampled. A mean over the gap would hide a load that came at its end, so all
the work counted is taken to have come within the last `load.settle`. While
even that is below the `runnable` limit, and the current samples and LA1 are
too, the head is admitted once `load.settle` has passed since the last sample
before the gap. The count must not begin before the last admission. Without
the file, in another format, after a change of the CPU set, a counter that
went back, a reboot or a suspend, it is not used. Where the kernel counts more than
`procs_running` shows, the head just samples as usual.

The second: one second of samples is enough when the
load of the last minute is known to be low: LA1 and the mean of those samples
are both below 0.75 of the limit (the lower of the `runnable` limit in force,
halved in half mode, and the LA1 limit), and no heavy task admitted within
the last minute still runs, as LA1 may not show such a task yet. The task
admitted this way is a fresh one itself, so while it runs the next head
collects the full window: several tasks queued on an idle machine do not
start together. An unknown LA1, no recorded last admission, or a live
admission marker that cannot be read or has no boot time (written by an older
graft) keeps the full window. Each sampling interval carries equal
weight even if pressure checks run more often. Just before leaving the
queue, the head checks the age of the last sample under the queue guard.
If it is over 1.5 seconds old, the head keeps its tickets and checks all
pressure measures again. A placement probe may use a short initial sample
to choose where to queue. Only the head can admit a task.

The machine must also be free of disk freezes, with
the IO pressure of the last 5 seconds below `max_io_full`, no write-out
going on (dirty and writeback memory of `/proc/meminfo` below
`max_dirty_mb`, by default the machine's own background write-out threshold
`vm.dirty_background_bytes` or `_ratio`), and not the
memory pressure above `max_mem_some` while the machine swaps more than
`max_swap_kbs`: swap in use is no harm, and swapping without memory pressure
neither. The disk is read from the disk state source on
`$XDG_RUNTIME_DIR/io-state.sock`; without the
source, or when it fails, graft says so once per look at the machine (a task
with `remote_heavy` under `when: busy` looks twice: before it chooses the
host, and when it waits here) and
measures the IO pressure by the `full` total of `/proc/pressure/io` over
`swap_window` (between readings while it waits); a system without that file
either leaves the disk unchecked, and says so. The quiet mode of `busy --quiet-until TIME`
or `busy --quiet DURATION` (akit) makes the machine busy until that time,
whatever it measures: the wait says "quiet mode until HH:MM" (the date too
when it is not today), and `busy --quiet-off` ends it sooner. A priority task
of `graft deploy` waits for it as for any busy machine, as long as it lasts,
using the same FIFO queue as ordinary heavy tasks; `deploy.load_wait` only
measures that wait. A measure akit reports as busy also blocks work when
graft does not recognize its name. Graft reports missing measurements.
With a runnable limit, ordinary admissions wait for missing runnable or LA1
readings. Without `/proc/stat` and without a configured runnable limit, the
queue can still operate on systems without these measures.

Heavy tasks of all projects share the machine's queue in the user cache
(`graft/load.lock`). The queue head checks the time since the last admission
and the current machine measurements. It records its admission time atomically
in `load.lock.last` before releasing the queue lock. On Linux the timestamp
and samples use `CLOCK_BOOTTIME` and the kernel boot ID, so changing the wall
clock cannot shorten the interval. Other systems use the wall clock. The
head replaces a malformed timestamp, a timestamp from a previous boot or
an old-format timestamp with the current time under the lock. The queue
then waits one interval, collecting samples during that wait. A read-only
placement probe for `when: busy` ignores a valid timestamp from another
boot, so it can choose the local queue after a reboot.

The interval is `load.interval` (5 seconds by default) after the last
admission, so that the load of that task shows in the readings before the
next one starts. `load.lock.last` also names the live admission marker of
that task (`load.lock.*.admitted`); the marker is gone once the task releases
its admission or its process exits. Then the task has no load left to show,
and the next head does not wait out the rest of the interval: it is admitted
as soon as the runnable mean, LA1 and the other measures are below their
limits. A head that already waits finds that out at its next reading, once
the interval or `load.poll` has passed, whichever is sooner. A timestamp without a marker (an older graft, or one the head
replaced) keeps the whole interval. With the defaults and a steady queue
below the limits, the first task on an idle machine starts at once or after one
second of sampling (10 when the full `load.settle` window is needed). While it
and the next ones still run, the second starts at 10 seconds, with the
window full, and the next at 15 and 20 seconds: up to 12 tasks per minute.
Tasks shorter than the interval do not cap the queue this way.
The runnable window carries over to the next head only while sampling
goes on, with no gap over 1.5 seconds: a head that finds the queue idle
longer collects it again, unless the kernel's count or one second of samples
will do, as above. To keep the
previous spacing, set `load.interval` to the same duration as `load.settle`. A task that starts using CPU late
can still push the machine over the threshold. The queue delays subsequent
starts when the readings show the overload. Task CPU history and `--cores`
have no effect on this decision. Older settings `mean_candidate`,
`no_first_measure` and `la1_impact` are accepted and ignored.

`admissions.jsonl` records the mean `runnable`, its effective `limit`, `la1`,
`since_last_s` (seconds since the previous admission on this machine) and
`waited_s` (including the FIFO wait). An admission without a full runnable
window has `short_window`: the readings and the limit it went by.
Unavailable readings and the interval before the first admission are omitted. When available, `graft_cpu_s` sums
the CPU seconds of all `*-graft.slice` cgroups under `user@<uid>.service`.
Compare two readings only when `graft_cpu_set` matches across both lines,
since creating, removing or recreating a slice changes the set.

A check that sends its steps to a `remote_heavy` host one by one would wait
in the queue there before each of them. With `load.continue` in the host's
user config, a step that arrives within `gap` of the end of the previous one
sent by the same graft process is admitted without the queue. A step whose
command started leaves a mark as it ends, failed or stopped too, in
`continues/` beside `load.lock`; the next step takes the mark away, so one
mark admits one step. Such a step does not wait for `load.lock` or the
interval and does not move them, but it queues as usual when `passes` tasks
admitted this way are running, when `runnable` or LA1 is at `load` or cannot
be read, when `MemAvailable` is below `free`, when the steps since the last
ordinary admission ran for `work`, when quiet mode, the disk, writeback or
swap would hold the queue, and, unless it is a priority task itself, while a
priority task is queued. A lost or damaged mark means the ordinary queue too,
with the reason on stderr. The file `continues/continues.pause` or
`continues/continues.off` stops the passes while it exists: the first is for
timers, the second for a person. The `admitted` line of such a step in
`admissions.jsonl` has `continues` and `mem_available_mb`; the mark holds
`runnable`, `la1` and `mem_available_mb` as the step ended.

A task whose messages nobody reads, as when the session that sent it is gone and
its pipe is full, is not admitted: at its turn it leaves the queue, the tasks
behind it go on, and it comes back to its place once the messages are read. A
pipe that fills up only after the admission stops the task as it stops any
program, and the queue goes on beside it.

With `load.order: cost` the ordinary tickets of the queue do not go by arrival
alone: a ticket stands 10 seconds behind its arrival for each core second its
task is expected to take, an hour at most. A task of 5 core seconds goes ahead
of one of 2500 that came up to an hour earlier, and none that comes an hour
later passes anybody, even with the clock set back. The order says only who is next; whether the machine
takes the next one is still decided by its load. The expectation is the mean of
the last 10 runs of the same command in the same project (numbers and hashes in
its text aside), of the last 30 runs of its profile until the command has two,
and 60 core seconds when neither has run. What a run took is its CPU time, or
0.3 of its own time when that is more; a failure that took less than expected
tells nothing. `heavy-history/cost/` and, for the profiles of the steps another
machine sent, `heavy-history/cost-sent/` beside `stats.jsonl` keep it for 14
days. A step sent by another graft names its
command in `GRAFT_COST_KEY`. Priority tickets stay ahead of all of them, in
order of arrival. `order: arrival` turns it off for the tickets that join from
then on.

A heavy task inside
a heavy task or the gate was admitted with it, and so is a graft that the
steps of an admitted task start (they carry `GRAFT_ADMITTED`). Priority tasks
from graft deploy use the same FIFO queue and move ahead of ordinary queued
tasks. The queue head that waits for the machine does not hold `load.lock`
while it waits: for each pause between its readings it gives the lock up and
keeps its ticket, its place in the queue; before the next reading it takes the
lock back with that ticket and reads the machine again, quiet mode included. A
priority ticket that joined meanwhile heads the queue and takes the lock
first, so a priority task waits for a holder only while that holder reads the
machine or records the admission time. A task of
`exec --settle` keeps a ticket in the settle queue as well and holds the
settle lock only beside `load.lock`, while it reads the machine: it joins the
load queue once its settle ticket heads the settle queue and no settling
period holds the lock, and holds no settle lock while it waits in the load
queue, so a `--past-load` settle task passes it there. A task is admitted only
when, with the locks held, its tickets still head their queues, checked under
the guard of the settle queue and, inside it, of the load queue, and it leaves
both queues in that one check: a priority ticket that joined before it goes
first, one that joins after it finds the admission time recorded, or, in the
settle queue, the settling period it waits for. A settle task that finds the
settle lock taken when it comes to read the machine, by a settle task that
went first or by its settling period, leaves the load queue, so tasks without
a settling period do not wait for it, waits for its settle turn holding no
lock and rejoins the load queue at the place it left: ahead of the tasks that
joined after it, which a task reading the machine at that moment lets go first
as it lets a priority ticket. A ticket names its holder, the pid and the time
it queued, so a task queued behind a head that gave the lock up names it as it
names a holder. A task that dies while it waits drops its ticket and its lock
with its process. Under `when: busy` a heavy task finds the queue busy here
when a task holds `load.lock` or a ticket is queued; a deploy's priority task
counts a holder and the priority tickets only, as it goes ahead of the
ordinary ones. Its waits count each interval once: by what the machine
reading found, or as the queue (or quiet mode) while it waited to take the
lock back; a priority task spends its budget for the same wall time once, the
pause before it waits to take the lock back included, so the budget left
bounds that wait, and `admissions.jsonl` gets one `admitted`, `withdrawn` or `refused` line
per admission. What this does not give: a steady stream of priority tasks can
keep an ordinary one waiting, and its wait line for load or the interval names the
running priority tasks; between two steps of a deploy no priority
ticket is queued, and an ordinary task that reaches its admission in that gap
starts before the next step; priority tickets stay FIFO among themselves, so a
`--past-load` task waits behind a deploy's priority task that waits for the
load. The yield works when the holder is a graft that has it: a holder from
graft 2.146.2 or older keeps the lock until its admission. An observer from
graft 2.146.2 or older does not see a head that gave the lock up: its `graft
locks` says `no locks held`, and its `remote_heavy` under `when: busy` may
take the queue for free. The tickets and lock files are the ones older graft
reads, so a mixed queue keeps its order.
A task behind the head watches only the ticket ahead of it, five times a
second, and reads the whole queue every 5 seconds, so a long queue does not
load the machine it waits for.
When the user explicitly authorizes runs to pass CPU limits, `--past-load
REASON` gives each such run deploy-style queue priority: it moves ahead of ordinary
queued tasks and passes a holder that waits for the load, as above. It skips the CPU
checks. The interval still applies. Quiet mode, disk freeze, IO
pressure, dirty/writeback limits, and memory pressure while swapping still
block it. The option is available on `graft commit`, `graft merge`, `graft <task>` and
`graft run <task>`, `graft exec --heavy`, and `graft deploy <target>`. A
`remote_heavy` step on another host uses that host's ordinary queue. The
admitted task's existing `GRAFT_ADMITTED` behavior for its steps and nested
grafts is unchanged; the reason is not passed through an environment variable.
Use this only after an explicit user instruction in the current agent session;
it covers the runs that instruction names — one top-level run unless the user
named more, such as every task of one release — and a run outside that scope
needs a new instruction.
`REASON` must point to that instruction, for example `tl dd4a9367:6208`.
When the user's instruction covers every heavy run of a project until further
notice, `past_load: REASON` at the top of its `.graft.yaml` gives every heavy
run of the project the same admission, with no flag: commit, merge, gate,
tasks, `exec --heavy`, deploy, nested runs and runs started by other tools
in the project's trees. The admission's `past_load` field reads
`.graft.yaml past_load: REASON`; a `--past-load` on the command wins over the
key. Remove the key when the instruction ends.

A heavy [rerun of a failed test](#checking-tasks-and-run-records) can get
the same priority with `graft <task> --rerun [TEST]`. Graft builds each
command from the latest failure on this line of work. Arguments supplied
after `--` use ordinary placement even if they match the generated arguments.
A clean record qualifies on identical tree content or when its HEAD is an ancestor of the current HEAD. A dirty record qualifies only
in its own worktree.
One rerun at a time on this machine may use it. Graft tries to take the
priority place before choosing a host. The holder runs here even with
`remote_heavy.when: always`. If the place is taken, another rerun uses
ordinary placement immediately and can run on the PC in its regular queue.
Dependencies use their usual cache and placement rules before the rerun
asks for priority. Nested tasks and graft commands do not inherit it.
The priority lasts up to ten minutes from taking the place.
A running test continues after that, and a test still
waiting continues in the ordinary queue. Reruns wait behind earlier
priority tickets and observe the same quiet, disk and memory limits as
`--past-load`. `graft locks` shows locally admitted reruns and their elapsed
time. `graft stats` reports their count, priority count and time without waits.

akit's rush mode (`busy --rush`, see akit) puts one project first until its
ticket closes. Graft reads it automatically. A local heavy run in a tree of
that project (a linked work tree too, and a clean clone standing in for one)
queues as a deploy's does and passes CPU load limits. The admission interval still applies. Quiet mode
(which wins over rush), disk freeze, IO pressure, dirty/writeback limits,
memory pressure while swapping and memory ceilings still hold it. Every
admission by rush records `rush: "pass"`, `rush_project` and `rush_ticket`.

Rush affects only its own project. Heavy work from other projects does not
wait for rush to end on any host: it is placed and admitted as without rush,
under the load limits and the queue. Ordinary tickets stand behind the rush
project's tickets here and on hosts configured with `{first}` (see below).

Quiet mode during rush holds new heavy runs of the rush project at entry.
This applies to commit and amend, file-mode
`release --patch|--minor|--major`, merge, deploy, a heavy gate, tasks with
heavy work in their graph, and `exec --heavy`. A heavy service build is part of the task graph, including for
`start` and `restart`. These commands check before taking locks or starting
the work. Deploy handover and sweep with `--apply` also check before the moves
lock when `release_notes.glint` is configured, since glint can need a heavy
setup from the deployed worktree. Empty gates and gates with confirmed light
history can proceed. A CLI gate that becomes heavy when its plan is read again
checks at that point. A task's own cache hit skips its entry check. Entry
checks for a task graph or a service build before taking its outer lock use
the configured graph, regardless of cached dependencies or build results.
A held command waits until quiet ends even if rush ends or its ticket closes.
If rush moves to another project, the command leaves the entry hold and
proceeds to ordinary placement. Other projects and commands outside Git
check quiet mode in the load queue as usual. Turning rush or quiet on or
off sends no signals.

A held process polls about every five seconds and reports its wait once a
minute. Its `~/.cache/graft/rush-held.<pid>` contains the PID and the rush's
project and ticket, and stays locked while the entry is held, so llmark's
worker pauses its deadlines. Each poll checks the marker and takes its flock
again if the file disappears or another process had it locked. A marker
failure is reported at most once a minute while the wait continues. If a rush
read fails, graft warns once per process and keeps the last successful
decision. With no successful read, the usual admission rules apply. SIGKILL
can leave the marker file behind. Observers check its flock to identify a
live hold.

A command that passed the entry check, took a project or task lock, obtained
local admission or got permission to send a step to the remote host can
continue its later steps during the hold. This includes `merge.after` and a
command already waiting in the load queue when quiet begins.
Git hooks, including post-merge, continue the Git operation that launched
them. Holding a hook can leave Git's index locked, for example during
`git commit -a` or a commit with paths, and make other Git commands in the
repository fail.

Children inherit `GRAFT_ROOT` from a command that passed the entry check,
obtained local admission, belongs to the active rush project with priority,
or runs as a Git hook. A project or task lock lets the current command
continue its own steps. A heavy child of a light wrapper without a live
root checks on entry. A wrapper that passed the entry check or obtained
admission before the hold can launch more graft commands while its root lives.
If the root exits or a container clears the inherited environment, a new
graft enters as an external process.
The usual `remote_heavy` placement still applies to work that can proceed.

Ctrl-C, SIGTERM, or an unignored SIGHUP stops the wait and command. If both
caller output pipes close, graft stops them too; deploy keeps its existing
signal behavior.

On Linux every local command of a task's step and of `graft exec` runs under
a reaper, graft's own binary between graft and the command
(`PR_SET_CHILD_SUBREAPER`, seen as `graft-reap` in `ps`): a process the
command leaves behind becomes the reaper's child, not the session manager's.
An orphan that signals its `$PPID` thus reaches the reaper, which ends this
command, instead of `systemd --user`, which would end the user's whole
session. The reaper passes SIGTERM on to the command and not SIGINT, SIGQUIT
or SIGHUP, which a terminal sends to the command's process group itself.
Once the command ended, the processes it left in its session get SIGTERM
after 0.5 s and SIGKILL 2 s later: a step does not leave a test's background
process running. One that left the session (`setsid`, a daemon such as
`gpg-agent` or an ssh control master) stays and is not waited for; a step
that starts a server for later has it leave the session or run under
systemd. The command's exit status, or the signal that ended it, is the
reaper's. `graft reap -- <command> [args]` runs any command so, without the
config, the queue or the stats of `graft exec`.

Heavy tasks, gate steps and `graft exec --heavy` get the admitted thread
count as `GOMAXPROCS` where they run. Go uses it as the default `-p`, the
number of packages it can build or test at once. For steps with a thread
count (including steps using `{threads}`), graft removes inherited `-p` and
`--p` from the caller's `GOFLAGS`, reading the caller's go env file when the
variable is empty or unset. If no flags remain, graft sets
`GOFLAGS=-modcacherw=false` (Go's default) so an empty value cannot bring
back the file's `-p`. The count stays out of `GOFLAGS`, so tests that read it
can reuse cached results across admissions with different thread counts.

A task's own `GOMAXPROCS` and `GOFLAGS` take precedence. Graft appends the
task's expanded `env` flags unchanged, including any `-p` supplied through
`${GOFLAGS}` or another variable. A requested `.env` key belongs to the task
only when the caller's environment does not already supply it.
A bare `go test` and light steps without a thread count keep the environment's
defaults, which can limit them to one thread. A light step with `{threads}`
gets `GOMAXPROCS` only when the environment leaves it unset.

On Linux, when akit's `busy --half` mode is active, a newly started local heavy scope
gets a CPU quota of half the `runnable` limit of akit's `pressure.yaml`, or half
the machine's threads without one. Child commands get `GOMAXPROCS` set to that half, rounded up to an integer, when the caller did
not set it. The mode does not change tasks already running when enabled, and
does not affect a `remote_heavy` host; off Linux it sets neither.

A heavy command that is no task of the project (a one-off `go test`, a
build, an e2e run) takes the same queue with `graft exec --heavy -- <command>
[args]`: it runs in the current directory once the machine admits it, `{threads}`
in its arguments, `GRAFT_THREADS` and `GOMAXPROCS` set to `threads`
as for a heavy task, and graft exits with
its exit status, 128 and the signal for one a signal ended. SIGTERM, an
unignored SIGHUP, or both closed caller output pipes stop the command. Its own
failures exit as `env`'s do, with a `graft: …` line, so a caller tells them from the
command's: 75 a heavy command refused by its history without `--heavy`, 125 graft itself (a usage error, `-C`, the config, the queue,
`remote_heavy`'s `run` that does not start, an interrupt that ended the
command), 126 a command found but not started, 127 one not found, these two
with the line `graft: exec: start <command>: …`, as a command of its own
that exits 126 or 127 has none. On the
host of `remote_heavy` the status is the one its `run` gives, so a failing
`ssh` says 255. `graft stats` records it as the task `exec` of the work tree
around (`--task exec` lists the commands); without `--heavy` it runs at once
and is only recorded. `--settle <duration>` holds a separate FIFO lock for
that long from admission, or until the command ends if sooner. Only another
`exec --settle` waits for this lock. All heavy tasks still use the ordinary
queue with `load.interval` and the `load.settle` window. The extra lock is
for a command whose load comes later than its start,
such as an agent that takes a minute to get going. `--cores <n>` remains available
with `--heavy` for compatibility. The value must be positive and at most
the machine's thread count. It has no effect on placement or admission.

After admission, Linux graft moves heavy work from an unlimited user scope
into a shared `*-graft.slice` with `IOWeight=10`: all heavy work of that slice
shares the one weight. Work from a login session, including SSH, moves into
`app-graft.slice`. That move has no `PartOf` or `After` link to the session
scope, which belongs to logind rather than the user manager. With
`KillUserProcesses=no`, logind leaves processes running when SSH disconnects,
so work continues as it would without the move. With `KillUserProcesses=yes`,
stopping the session no longer stops work already moved to the user manager.
If no user manager is running (neither linger nor an active login), graft says
`no memory ceiling` with the missing manager reason, unless `memory.max` of a
parent holds the work. Graft leaves services,
scopes with memory or CPU limits (a swap limit alone does not keep work: the
heavy scope allows no swap), a scope graft is alone in
(`systemd-run --scope graft …`: the move would empty it and take the caller's
handle away), systems without a user systemd manager in place, and sandboxes
that mount no cgroup hierarchy (`worker pc`'s on the host of `remote_heavy`,
which placed the work itself): there a memory high says `not applied: no
cgroup hierarchy here`. An agent's session scope,
`agent-<name>-<pid>[-r<n>].scope` in `agents.slice`, is moved out of even with a memory ceiling:
its ceiling is the session's, and the heavy scope has its own; a `cpu.max` on
it keeps the work there. For other
user scopes, the heavy scope is `PartOf` its source: stopping the source scope
stops the work, while the caller exiting first leaves it running.

The heavy scope has a memory ceiling: `MemoryMax` 34% of RAM (`MemTotal`)
by default, `MemorySwapMax=0`, and `OOMPolicy=continue`. A runaway test or
build then dies alone at the ceiling instead of pushing the machine into swap,
and graft, which systemd would otherwise stop with the whole scope, reports it.
The default is at least twice the largest peak measured of a heavy task
without a ceiling of its own, and under the memory a busy workstation has free
99% of the time. A task sets its own ceiling with `memory_max: 12G` (binary
K, M, G) or `memory_max: 45%` beside `heavy: true`; `graft exec --heavy --memory-max 12G
-- …` does it for one command, and for the graft it starts (`graft exec
--heavy --memory-max 16G -- graft all`: the larger of 16G and the task's
own). A heavy scope's ceiling only goes up: a later heavy task of the same
graft, a task of a gate split between machines, or a graft started inside it
(`GRAFT_HEAVY_SCOPE` names the scope to its steps) raises it to its own when
that is larger. All heavy work of a `*-graft.slice` together stays under
`MemoryMax` 50% of RAM, and a scope ceiling above that is held to it (on a 32 GB
machine `--memory-max 16G` gets 50%). A scope graft is alone in and that has no limits gets
`MemoryMax` and `MemorySwapMax=0` in place; systemd does not change
`OOMPolicy` on a running scope, and with its default, stop, the first kill at
the ceiling stops the scope, graft with it (graft still reports the ceiling,
exit 125); start it with `-p OOMPolicy=continue` to keep graft running. Where
graft sets no ceiling and nothing above its cgroup has `memory.max`, it says
so once: `no memory ceiling: …`; an asked ceiling it cannot set (a service,
a scope with its own limits) is named as not applied.

The move into a new heavy scope waits for systemd without a time limit: on a
busy machine the user manager may run the start job of the scope long after it
accepted it. While it waits, graft says every 60 seconds how long it has
waited and what systemd holds of the unit. The admission interval runs from admission,
including any time spent waiting for systemd. A failed call to start
the scope decides nothing by itself: graft reads the unit and waits on while
its start job is queued or runs; an unread unit state or cgroup only adds a
line to the wait. When systemd refuses the slice, busctl cannot reach the user
manager, or the unit has no job left without the work (it failed or was never
made), the task runs on where it is and graft says `not moved into heavy scope
…` with the reason and the ceiling not applied. Graft never stops or kills a
heavy scope it did not enter.

New heavy scopes also set `TasksMax=4096`, above the measured legal-run peak
of 1107 tasks, including threads (`glint -p 32`). If `pids.events` shows that `max` grew
during a heavy command, graft reports how many process or thread creations
were refused. The counter also counts limits of cgroups inside the scope, so
the limit hit may be one of theirs; this can explain a failure but does not
establish its cause.

For a heavy task that reads a lot, such as a scan or corpus pass, page cache
can evict neighbors' cache and drive them into swap. `memory_high` on the task
or `graft exec --heavy --memory-high 20G -- …` sets `MemoryHigh` on its new
scope, making that task reclaim its own page cache sooner. It is unset by
default, must not exceed the memory ceiling, and should stay above the task's
peak anonymous memory or the kernel will throttle the task itself.

A step during which the kernel killed processes of the heavy scope fails,
even when it exited 0 (`graft exec` then exits 125), and the error says which
limit it was:

    heavy scope graft-heavy-123.scope hit its memory ceiling 10.5 GiB (34% of RAM, the default): the kernel killed 1 process(es) during this step; to give it more, set memory_max of task test in .graft.yaml above 10.5 GiB

or, when the scope's own ceiling was not reached, a limit above it (the
slice's) or the machine's lack of memory. The same text is the step's reason in
stats. Other systems accept `memory_max` and `--memory-max` and set nothing.

Before creating a Linux heavy scope, graft atomically writes its task kind to `$XDG_RUNTIME_DIR/graft/heavy/<scope-name>`. A cgroup monitor that profiles finished work can read it to know the task kind of a `graft-heavy-*.scope`; files stay after the scope ends, for such a reader, and are pruned after a day on a later write.

`graft exec --heavy -- graft <task>` takes no queue slot itself: it starts the
inner graft with `GRAFT_EXEC_HEAVY=1`, by which that graft runs its top-level
task, or the command of its `graft exec`, as heavy (placed on the host or
admitted here once, as any heavy task), even when `.graft.yaml` does not mark
it heavy; the inner graft's own steps do not inherit the variable. Other
graft commands than a task and `exec` run unadmitted there. `gate` handles
admission for its checks.

A project with another machine for heavy work names it in `.graft.yaml`, and
the steps of its heavy tasks and its `graft exec --heavy` go there first,
skipping this machine's queue. A project's `when` defaults to `always`. The
same fields may be set in the user config; a project's setting replaces the
whole user setting. In user config, `when` defaults to `busy`: graft reads
the machine measurements, queue and time since the last admission,
and sends eligible work to the host only when this machine's heavy queue would
wait. On a calm machine it runs locally and says so: `heavy, on this
machine: this machine would not make it wait`, for a gate `heavy, on this
machine whole, its heavy tasks with it: …`; the heavy tasks inside an
admitted one run with it and say nothing. The choice is made once, at the
start: a machine that gets loaded later does not move the work. Set
`when: always` to send eligible work every time.

With the user's `remote_heavy` under `when: always` the host takes heavy work
first, and this machine runs it only when it is bound here or the host is
busy: any `graft exec --heavy` command and any heavy task without `remote:`,
marked so or run with `--heavy`, go to the host unless one of their steps
needs this machine, and a gate is
split by step whether this machine is busy or not (see below). Only the
top of a project's git work tree is sent: `graft exec --heavy` outside a
git work tree stays here and says so, and so does any heavy task or
gate step whose tree is the home directory. The exception is a plain
`go test` or `go vet` run outside git in the directory of a self-contained
Go module of the user: that directory is sent. It stays here when it is or
holds the home directory, has a `go.work` in it or above, a local `replace`,
a symlink that is absolute or leads out of it, a file that is neither regular
nor a directory, `out` or `pc-out` at
its top, more than 20000 entries or 256 MiB, or a file named as keys, passwords
and tokens are: `.env`, `*.env`, a private key or a key store, a file other than a
source or a page with `secret`, `credential`, `token` or `passw` in its name, a
`.py` or `.sh` named just so (`credentials.py`, `secret.sh`),
`.netrc`, `.npmrc`, a `credentials` directory, a nested `.git`
(`outsideGoKeeps` has the whole list; a key under another name is sent);
when the command has `-C`, `-modfile` or a package above
the directory; and for `go test` when a string or a `Join` of strings in the Go
source names a file above the module (`"../x"`, `"../*.json"`) that exists here:
the host does not have it, and a test would fail or be skipped there. A path
built another way (`"../" + name`) or an absolute one is not seen. A step needs
this machine, and its task or exec stays here saying which step and why,
when it is an install or service step; runs `docker`, `podman`,
`docker-compose`, `nerdctl`, `systemctl`, `journalctl`, `sudo`, `graft` or `worker` (they place their
own heavy work), `ssh`, `scp`, `rsync`, `curl`, `wget` (the host runs
without network), `psql`, `pg_dump`, `mysql` or `redis-cli`, as its program,
as a word of its arguments or of its shell text; runs a program under the
home directory outside the tree (the host hides the home directory: tools in
`~/go/bin` or `~/bin`), except `go`, `gofmt` and a `glint check` whose copy
install recorded for the host (otherwise it says which hashes differ); names
`~`, `$HOME` or an absolute path outside the work tree
other than the system's (`/usr/`, `/bin/`, `/etc/`, `/dev/null`, …); starts
a script that a path up from the tree finds outside it (`bash ../../x.sh`, after
the `cd` before it);
redirects output to a file by `>`, `>>`, `>|`, `&>`, `&>>`, `<>` or `>& out`
(not to a device as `/dev/null`, to a descriptor as `&2` or `&-`, or to a file
in a variable, `> "$log"`); writes files where it runs: `go build` (unless
`-o /dev/null`, or without `-o` on a pattern with `...`: Go drops the result,
and the program of a pattern that matches one main package alone is seen on the
host and built here again; shell text with such a build stays here when it runs
more than `go` and a few words that write nothing, as `mv` may take that
program away, and a script file with one always does), `go run`, `go install`,
`go generate`, `go mod`, `go get`, `go fix` without `-diff`, `go test` or
`go vet` with an output flag, `gofmt -w`, `goimports -w`,
`glint check --cpuprofile`, or a `tee` to a file under the same rule; a non-go
step also stays when a `worktree.link` path links out of the tree.

The address of a `sed` program and the pattern of an `awk` one (`sed -n '/a/,/b/p'`,
`awk '$1~/a/ {...}'`) are no paths; the files such a program names are
(`w /tmp/out`, `print > "/tmp/out"`). Every `/word/` counts as a path still in a
program with a variable in it, read from a file or given by a long option,
after an option graft does not know, after `sed`'s `a`, `i`, `c`, `r`, `w` or
`e`, where a set of the regex holds the `/` (`[/]`), and in a Makefile or a
script of another language; a `~` apart from the regex (`$1 ~ /a/`) counts as
the home directory. A `>` of awk writes a file only after `print` or `printf` in
the same statement: `NR > 1` compares. What goes on after a quote or an
expansion, `/*` in `"${TMPDIR:-/tmp}"/*` or `/x` in `"$d"/x`, is no path by
itself; a quoted path before it still is.

A shell script from outside the tree goes to the host as the text of the
command, `graft exec --heavy -- bash -c "$(cat /var/tmp/x.sh)"`, when it keeps
its temporary files in `mktemp -d` and prints its result: the files it writes
stay there. When `graft exec --heavy` keeps `bash /var/tmp/x.sh` or
`/var/tmp/x.sh` here, with `--local` too, and the text would go, graft prints
that command with the flags of `graft exec` but `--local` and the options of the
shell. It prints none when the text would stay here as well, the script has
arguments, uses `$0` or `BASH_SOURCE` to find itself or the files beside it,
runs a program of the home directory, is for a shell other than `sh`, `bash` and
`dash`, or is longer than the 131071 bytes Linux takes in one argument; nor for a
script started under `env`, `timeout` or within `sh -c`.

graft parses the shell text of a step, the text of `sh -c` (and `bash`, `dash`,
`zsh`, `ksh`) or `eval`, a here-document of a shell and the lines of a script
in one way, and reads every script they start: by a shell with any of its
options (`bash -O extglob --rcfile rc x.sh`), by its path, from `< x.sh`, by
`source`, under `env`, `timeout`, `nice`, `xargs` and other wrappers, after
`cd` or `env -C`, with the script's own arguments and the variables the text
sets once put in. The arguments of any other program are no command:
`grep -n bash x.sh` starts nothing. A `>` in a word is no redirection: printed,
compared or searched for (`echo "a -> b"`, `[[ a > b ]]`, `grep '<x>'`) it
writes nothing; in a word another program, a variable or a pipe to either gets
it counts, as that program may run the text or write by it
(`awk '{print > "out"}'`), and so it does in text graft cannot parse and in
other languages.

A program in a variable, an array or a substitution may be a wrapper or nothing
(`$SUDO ./x.sh`, `$(command -v nice) bash x.sh`, `"${cmd[@]}"`, make's `$(Q)`):
graft reads as a command each value the text gives the name, with what `+=`
adds and the items of a `for`, and the first word after it that is no option,
number, assignment or another such program, when it is a shell, a program graft
knows or a script file that exists. It skips comments, follows scripts up to
eight levels and does not repeat cycles.

For `make` graft reads `GNUmakefile`, `makefile` and `Makefile` or each file of
`-f FILE`, `-fFILE` and `--file=FILE` and the files these include by a
plain name: the recipes after a tab or after the `;` of a rule, without the `@`,
`-` and `+` before them, and `$(shell ...)`, with variables, `define` blocks,
`$(call ...)` and `$(if ...)` put in; of a variable with several values it reads
each. For Python, Node, Perl and Ruby it reads the script file, not the code of
`-c` or `-e`, and looks in it for shell commands by their words only.

A step that starts a shell script graft cannot read stays here and says which:
its name or text is in a variable the text does not set (`bash "$X"`,
`sh -c "$X"`), it comes from a pipe, a device or another command's descriptor,
which graft never opens, it follows a `cd` to a directory only the run knows,
the shell has an option graft does not know, the text does not parse, or it is
more than eight scripts deep. Let go unread are a file sourced by a name or in
a directory only the run knows (`. "$LIB/x.sh"`), a program in a variable
(`"$GO" test`) unless its name ends as a shell script's does or a script
follows it as above, what a launcher graft does not know by name starts
(`xvfb-run`, `chronic`, `hyperfine`, `parallel`, `gosu`), a command made by
`set --` (`set -- bash x.sh; "$@"`), `read`, `mapfile` or `printf -v`, an
alias, what a Makefile includes by a variable, the code of `-c` and `-e`, what
the words of another language do not show, and a script that does not exist
yet.

With `remote_heavy.git: false` (the default), graft treats references to
`git` and `.git` in the text it reads as a reason to run here. A host
wrapper intercepts Git found through `PATH`. If Git exits 128 with “not a
git repository” and its repository location is inside the copy, graft reruns
the step here and remembers the reason in stats for 15 days from the host
run. A run here does not extend that time; after it expires, the step tries
the host again. Git's location follows its options: when `GIT_DIR` is set,
graft checks `GIT_DIR` and, if set, `GIT_WORK_TREE`, without considering the
working directory; otherwise it checks the working directory after `-C` and
`GIT_WORK_TREE`. Graft removes the wrapper's marker from the step output.
Only records for the current Git detection rule are reused. A step
that reads the tree's metadata directly, calls Git by absolute path, or
launches a script in one of the forms let go above may give a
different result on the host. This includes Go tests that read `.git`.

For a user `remote_heavy` that uses `when: always`, `run_git` may name a
second host command that transfers the tree's Git metadata, using the same
`{root}` substitution and working-directory rule as `run`. Graft uses it for
steps whose text contains `git` as a whole word (case-insensitive) or `.git`
as a path component, and for steps previously remembered as needing Git on
the host. Thus `digit`, `glint`, `gitleaks` and `.github` do not select it.
Other steps keep using `run`. If a fresh step uses Git in a way the text scan
did not find, graft retries that step once with `run_git` and remembers the
result for all worktrees of the repository. After one `go test` under
`graft exec` used Git this way, every later `go test` under `graft exec` in
that repository goes through `run_git`, whatever its flags and packages. A tree without a Git repository
retries here with a message explaining that its tree has no Git repository;
it never selects `run_git`. If that retry cannot reach the host, graft runs the
step here. Steps that write in the tree or `.git` run here with
either command. `run_git` cannot be combined with `git: true`.

Set `remote_heavy.git: true` when `run` carries the tree's Git metadata.
For example, if the project's transfer script accepts a flag to include
that metadata:

```yaml
remote_heavy:
  host: pc
  up: [scripts/remote.sh, up]
  run: [scripts/remote.sh, run, --with-git, --tree, "{root}", --]
  git: true
  when: always
```

Graft then skips the checks for `git` and `.git` in script text, leaves the
step's Git on `PATH` as provided by the host, and ignores remembered Git
lookups. The wrapper excludes `index` and `index.lock` in Git directories
inside the copied tree, including nested repositories and Git directories
named by an in-tree `.git` file. Other Git metadata changes count as writes
and make the step run here. A `.git` file that points to a Git directory
outside the copied tree is the boundary: writes in that external directory
are not visible to host write detection. Steps that read the metadata follow
the ordinary placement rules.

`remote_heavy.test_db` is the command that brings the project's test
database server up on the host, outside `run`'s sandbox: there docker answers
and the user's own home holds the container's lock (`~/.cache/graft/testdb/<container>.lock`)
that `graft testdb up` and every `test_db` task on the host take, while a
sandbox such as `worker pc` has neither docker nor that home. Usually it is
ssh to the host running `graft testdb server`:

```yaml
remote_heavy:
  test_db: [ssh, -o, BatchMode=yes, pc, graft, testdb, server]
```

With it, a task with `test_db: true` and `graft exec --heavy --test-db` go to
the host like other heavy work, unless the project's `test_db` says `remote:
false`. Before the first such step graft runs the
command once, from the work tree root, and writes the server part of
`test_db` (image, container, port or `free_port`, database, user, password,
settings, tmpfs, ready_timeout) to its stdin as JSON, so the password stays out of
every process list; what the command writes to stderr is shown. `graft
testdb server` needs no work tree: it checks that section as `.graft.yaml`'s
is checked, creates or starts the container under the lock (`--restart
unless-stopped`, published on the host's `127.0.0.1`, as here), waits for
it to answer and prints the port it publishes, all the command has to
print: that of a container created with another `port` is the one printed,
and one that publishes none on `127.0.0.1` is an error. The step
then runs on the host as `graft exec --test-db -- <step>`, without a second
admission there (`run` admitted it, as any step), with `GRAFT_TREE_ROOT` naming the work tree root, so that graft finds the tree's
`.graft.yaml` in a copy without Git metadata, and `GRAFT_TESTDB_PORT` the
port. That graft asks no docker: it reaches the server at `127.0.0.1:<port>`
(the sandbox shares the host's network; a port that does not answer in a
minute fails the step), creates the source database, runs
`test_db.migrate` from the tree, one graft at a time under a PostgreSQL
advisory lock that every sandbox sees (graft waits for it, with a line every
`lock.timeout`), and hands the step the DSN as a
`test_db` task here does (see `test_db`). A DSN already in the host's
environment is used as is, `.env` there is not kept in step, and nothing is
brought up on this machine.

A database on a socket (`test_db.socket: true`) is on a port there: the
step in the sandbox sees the host's network, not the directory of the
socket. graft sends `free_port: true` instead of a port, the container is
published on a port of `127.0.0.1` docker picks, and the DSN the step gets
names that port, not a socket. Its name is `<container>-port`: `<container>`
on that machine serves the socket to the project's runs started there. After
a change of `settings` or `tmpfs` remove it there (`docker rm -f -v
<container>-port`), the next run makes it anew. A graft on the host that does
not know `free_port` refuses the section, and the task stays here. A task that
checks the socket itself, or runs docker, says `remote: false`.

The task stays here, its database brought up here, and says why: with
`test_db.remote: false`, without the key, with a `run` that names no `{root}`, and when the command fails, prints no port (`hostA did not bring the test
database up (<its last stderr line>)`) or does not finish in `ready_timeout`
and 5 minutes, left for pulling the image: graft then stops it. A `run` that could not carry the
step (`broken_exit`) runs the task here with the database here. A graft on
the host that could not migrate the server or reach it once the step has
started fails the task: with a `{status}` file a started step is not run
again here. The container stays up after the task
on the host as it does here; `db_cpu_s` and `db_mem_mb` are absent for a
task whose steps ran there. graft on the host must be no older than the
graft that sends the step: an older one may not know the commands it gets
(`graft testdb server`, `exec --test-db` without `--heavy`) or
`GRAFT_TESTDB_PORT`. Install it there (`install.hosts`).

A step's writes stay on the host. For an exec or a task without `remote:`,
the wrapper lists files in the tree whose status changed since a stamp
made before the step (`find -cnewer`, so a copy keeping its old time counts
too). It adds the list to stderr on lines graft removes from the output.
Left out are caches no run here needs and tools make again:
`__pycache__`, `.pytest_cache`, `.mypy_cache`, `.ruff_cache`,
`node_modules/.cache` and `.eslintcache`. The wrapper compares tree paths
before and after the step as well as listing changed files, so new empty
directories and deleted files or directories count too (`deleted: path` is
shown in the reason). Permission or metadata changes to an existing directory
alone are not visible to the wrapper, like writes outside the tree. A step
that changed paths stops its task or exec there, whatever it exited with, and
graft runs the writing step again here,
admitted, saying `graft: <task>: pc exited <code> and wrote files there:
a.txt, deleted: old.txt, running here`; later task steps continue here,
without repeating earlier steps. The stats keep the host's run with its
exit and the run here with the here reason `wrote files on the host: a.txt,
deleted: old.txt`. graft then keeps that step here at once while the newest
8 MB of the stats hold such a run of it in this work tree (each run here
records it again). This memory is keyed in stats by project, task and the
step source before `{threads}` is filled (for `exec --heavy`, by project and
command source); a literal step equal to the filled template stays distinct.
Older stats lines without a memory key are still read by their recorded step
text. It does not override a task's explicit `remote: true`. A listing that fails names its error as the file, and
the step runs here too. The wrapper needs `run` to name `{root}` (the host
copies the tree there); without `{root}`, under the user's `when: always`
only go test and go vet steps without output files can use the host. A task
whose script writes a file needed here may still say `remote: false`, an exec
`--local`, to skip the host's run. The exec line says that the files stay
there: `graft: exec: heavy, on
pc (the caller's variables, TMPDIR too, stay here, the files it writes stay
there: …)`. A task with `remote:
true` goes as before; one with `remote: false`, `--local`, `GRAFT_HEAVY=local`,
`--test-db` and the other reasons below stay here. When the host's queue
does not take the step within run's own limit (`worker pc --queue-timeout`),
the default is to take the local queue after `broken_exit`.

When `run` or `run_git` invokes `worker pc`, include `--status-file, "{status}"`
in that command (both commands must either name `{status}` or omit it). Graft
replaces `{status}` with a temporary local path and reads the worker's JSON
result after the command; `stage` is informational and may name a new worker
stage. A status with `started: false` proves the command was
not sent: graft records `reason` and `queue_wait_ms`, then tries the local
queue. `started: true` with reason `ok` keeps the command's exit status as its
result, including exit 125. `started: true` with another reason fails the step
with `исход на PC: <reason>` and does not retry it here. If the file is missing
or unreadable, the step fails with `исход на PC неизвестен` and is not retried.
Without either placeholder, `broken_exit` and queue messages still govern
fallback.

To keep trying the PC while waiting here, use a two-phase `worker pc` in
`run` and, if configured, `run_git`. Both must agree on `{control}`.
Every command with `{control}` must also include `{status}`.

```yaml
run: [worker, pc, --queue-timeout, 3m, --status-file, "{status}", --control-fd, "{control}", --tree, "{root}", --]
run_git: [worker, pc, --queue-timeout, 3m, --status-file, "{status}", --control-fd, "{control}", --tree, "{root}", --git, --]
```

Graft gives each attempt a fresh status path and a private socket on fd 3
(`{control}`). The first attempt gets `GO` on `READY`. After a confirmed
`started: false` with `queue_timeout`, `cancelled` or `control` (the control
channel broke before `GO`), a portable step keeps
its place in the local FIFO. Graft tries the PC again 60–75 seconds
after each refusal, one attempt at a time. If a retry fails before the
worker starts, graft reports the error, keeps the local ticket and retries
on the same schedule. Without `{control}` the step stays in the local queue
after the first refusal.

If local admission is available when graft handles `READY`, the local
admission wins. Graft holds it, sends `CANCEL` to any outstanding worker
and waits for it to exit. Only a valid final status with `started: false`
permits a local launch. An uncertain outcome fails the step.

Otherwise graft sends `GO` and leaves the local queue so other work can
proceed. The worker's queue timeout can still expire before it accepts
`GO`. If the worker confirms `started: false`, graft rejoins at the original
FIFO position and continues trying both machines. Parent cancellation
stops the worker in either phase just as it would for a command without
`{control}`. Before `GO`, graft sends `CANCEL` first.

Graft keeps the winner's output and exit code,
records each refusal, and counts overlapping waits once. A task that has
already started on the host keeps its placement.

```yaml
remote_heavy:
  host: pc                       # the machine, in graft's lines and in stats
  up: [scripts/remote.sh, up]          # exits 0 when the host takes commands, within 30s
  run: [scripts/remote.sh, run]        # runs the appended argv on the host from the work tree root; with {root}, from the step's directory
  run_git: [scripts/remote.sh, run, --with-git, --tree, "{root}", --] # optional user command for steps that need Git metadata
  git: false                     # set true when run carries the tree's Git metadata
  load: [ssh, -o, BatchMode=yes, pc, cat, /proc/loadavg] # optional: host 1-minute load, read at the start and every 5s
  threads: 16                    # {threads}, GRAFT_THREADS and GOMAXPROCS there; 0 leaves them unset and refuses {threads}
  when: always                   # project default; user config defaults to busy
  broken_exit: 125               # run's transport failure status; a project's has none unless named
```

The project's `run` carries the tree to the host and runs the command there;
graft only decides where a step runs and appends `env GRAFT_HEAVY=local
K=V… <argv>`: the variables it sets for the step (`env`, `GRAFT_VERSION`,
`GRAFT_THREADS`), since the host does not get this machine's environment,
and `GRAFT_HEAVY=local GRAFT_HEAVY_BY=<run>`, which names the graft run
that sent the command, so a graft the step starts there keeps its heavy work
and can name its source in stats. If a caller clears `GRAFT_HEAVY`, it must
clear `GRAFT_HEAVY_BY` too; clear both before setting `GRAFT_HEAVY=local`
itself so an inherited run is not reported as the source. `run` starts from
the work tree root; when it names `{root}`, filled
with the work tree root, it starts from the step's directory instead (a
task's `dir`, `graft exec` in a subdirectory), as a `run` that carries the
whole tree and runs the command where it was started needs. A step
interrupted here sends `run` SIGTERM, so it can take its work off the host,
and kills it 30 seconds later. `up` runs once per graft, at the first heavy task. With user-configured
`remote_heavy` under `when: busy`, tasks whose every step is a `go test` or `go vet` command
that writes no output file can use the host. A `glint check` step (glint by name or by an absolute path; a relative path
stays here) can use it too when that glint, found here as the step finds it,
has the same SHA-256 as the file the install step recorded for that host and
absolute destination in `<user cache dir>/graft/hosts.json`; the host then
runs that destination by its path, not what its `PATH` finds. Otherwise the
step stays here and says which hashes differ. `glint check` with `--cpuprofile` stays here; `-o` and
`--output` select the report format and are allowed. The registry records what install copied, so a glint replaced
by hand on the host is not detected, and the host has its own cold glint
cache. glint also reads its user configuration, `glint/config.yaml` under
`$XDG_CONFIG_HOME` (else `~/.config`), and the `tickets_dir` it names (rule
`exception-ticket-closed`). graft sends both with the step: it lists the
configuration's directory and an existing `tickets_dir` in a file under
`<user cache dir>/graft/pc-trees/` and names that file in `WORKER_PC_TREES`
of `run` (worker pc mounts these paths on the host at the same places),
merged with the list the task or the caller already names there, an entry
inside another folded. Before glint starts, the host wrapper checks that the
configuration glint finds there has the same SHA-256 as here, and that
`tickets_dir` is a directory there when it is one here and is missing when it
is missing here; otherwise it hands the step back, and that step runs here. A
`run` that does not read `WORKER_PC_TREES` passes only when the host has the
same configuration itself; the wrapper does not compare the files inside
`tickets_dir`. With no configuration here, one on the host hands the step
back too. The step stays here when the configuration cannot be read or
parsed, is not a regular file or sits in a linked directory, when
`tickets_dir` is relative or not a directory, or when either path overlaps the
work tree or holds the home directory. A bare `glint check` also stays here
for inputs the host copy lacks: an explicit `GOWORK` or one from `GOENV`, a
`go.work` module outside the tree or behind a link (not under `GOWORK=off`,
from the environment or `GOENV`, when go.work is not read), a linked Git excludes file
(`.git/info/exclude`, or the common Git directory's in a linked worktree), and a Markdown link leading outside the copy. A task with a `glint check` step, `remote: true` too, stays here and
says why when a path of `worktree.link` is a link that does not stay inside
the work tree, absolute or leading out of it: the packages it points to are
not on the host. glint started from a shell or a nested graft is not seen, so
such a task with `remote: true` is the project's to keep here. A task with `remote: true` can
send any other heavy work. Output flags such as `-o`, `-coverprofile` and `-trace`
(also as `-test.coverprofile`), `-fuzz` and `-mod=mod` keep the task here, in the step or in the arguments given for `{args}`: a
`go test -v {args} ./...` task goes with `-run TestX` and stays with
`-coverprofile=c.out`. A heavy task that would not queue here (a graft a step
of an admitted heavy task starts, a heavy task inside another) does not
overflow under `when: busy`. A gate started inside an admitted heavy task is an
exception: under `when: busy` it checks machine load without queueing or
checking the admission interval, then splits eligible steps to the host; the rest runs
under the admitted task. Project configuration keeps its existing rule: every
heavy task can go to its host except tasks that need local files or data.
The gate's built-in `go vet` and `go fix -diff` follow the project's
`remote_heavy` placement too, including its local fallback on transport failure.
With `graft exec --heavy --local -- graft gate` (for a gate that needs something
only this machine has), those built-in checks stay here
as part of exec's own command, while project heavy tasks follow their own
`remote_heavy` rule.
With host threads configured, graft sends the same explicit `GOFLAGS` it
would set locally. This replaces the host's go env file's `GOFLAGS`, including
any other flags in that file. Without host threads, the task's or caller's
`GOFLAGS` goes as supplied.
The host's command gets the task's `env`, `GRAFT_HEAVY=local`, the threads
as `GOMAXPROCS` and the caller's `GOOS`, `GOARCH`, `GOFLAGS`, `CGO_ENABLED` and
`GOEXPERIMENT` (the task's own value wins), not the rest of the caller's
environment: `FLAG=1 graft exec --heavy -- go test ./...` does not see
`FLAG` there. Pass such a variable with `graft exec --heavy --env FLAG --
…` (repeatable; it sets `GRAFT_PASS_ENV`, a comma-separated list the grafts
the command starts read too), or keep the run here with `graft exec --heavy
--local` or `GRAFT_HEAVY=local` when the command needs something only this
machine has. These go as `NAME=value` words of the host's command, which `ps`
shows; a word of `run` and `run_git` with `{env}` in it, `--env={env}` for
`worker pc`, takes them by name instead, one word each, and the values go in
the environment of `run` (not `HOME`, `TMPDIR`, the variables above or those
graft sets there, such as `WORKER_PC_TREES`); `{env}` must come before a `--`.
`graft exec` prints both choices on the line that sends the run:
`graft: exec: heavy, on pc
(the caller's variables, TMPDIR too, stay here: --env NAME passes one, --local
runs here, for what only this machine has)`; a test that depends on the file
system of `TMPDIR` is such a case.

To give the rush project and a deploy priority in the host's queue, add
`--queue-first={first}` to `worker pc --tree` in `remote_heavy.run` and
`run_git` (if configured). As with `{env}`, use `{first}` before `--` in
both commands or omit it from both. Just before each dispatch, graft
replaces `{first}` in the same argument: with `rush TICKET` if the project
qualifies for rush, else with `graft deploy TARGET` for a step of a deploy.
Otherwise it drops the entire argument. Turning on rush after a step has
joined the host's queue leaves that ticket ordinary.

`worker pc` sets `GRAFT_QUEUE_FIRST` for the host's outer `graft exec --heavy`.
The ticket goes ahead of ordinary tickets. The host still checks CPU load,
the admission interval, IO, memory and quiet mode as usual. Where a graft
has both, `GRAFT_LOAD_PRIORITY` takes precedence over `GRAFT_QUEUE_FIRST`.
The command's children do not inherit `GRAFT_QUEUE_FIRST`.

A worker job identity goes to the host only as `GRAFT_WORKER_JOB`, and only
when nonempty. It is staged with the placement key so the host graft can read
it before starting the command, then passes it to nested grafts; the user's
command does not receive `WORKER_JOB` from the coordinator.
A nested project task still follows its own `remote_heavy` rule; set
`remote: false` when it needs data only this machine has. A graft running on a
`remote_heavy` host keeps nested heavy work there to prevent forwarding it again.
A graft prints `graft: <task>: heavy, admitted after <seconds>s` to stderr at
each heavy-command start, with `<seconds>` to three decimal places. This
includes an immediate or inherited admission, which prints `0.000s`, here as
on the host; a `run` of its own may print the same line.
Graft reads the first such line from `run`'s stderr and adds that duration,
up to the step's wall time, to the step and task's wait statistics under
`wait_why.host`.
A gate under the user config's `when: always`, in a project without its own
`remote_heavy`, is split by step every time, inside an admitted heavy task
too, while the host answers and some step may go: built-in `go vet`, `go
fix -diff` and `staticcheck` and the steps of its tasks without `remote: false` that need
nothing of this machine (the list above; other steps of a multi-step task
stay here, as below), at no price comparison: the price here leaves out the
wait for this machine. Its line reads `graft: gate: <what> on pc, the rest
waits for this machine, not held over host steps`. The built-in `go vet`,
`go fix -diff` and `staticcheck` of all modules that go there in a row go as
one command, so the gate waits in the host's queue once for them. The host runs them one
after another and stops at the first that fails; each still has its `gate
N/M` line as it starts and its own stats record, the wait in the record of
the first. The output of such a command comes on stderr, the diff of `go fix`
included. If the host does not start it, all its steps run here under one
admission; if it exits 0 without starting them all, the gate fails. A step
that used Git there sends the whole command again through `run_git`. If one
of them wrote files there, or used Git without `run_git`, each is run again
as a step of its own, on the host first: only the command that does it again
is kept here, in every module, and the next gate sends the others as one
command. What `staticcheck` is to check is found here before the gate waits
for anything: with no changed lines it takes neither an admission here nor a
place in the host's queue. Its answer from the host is used only whole: the
host's `staticcheck -version` and Go (language version, as 1.26 of 1.26.3,
target, `CGO_ENABLED`, `GOEXPERIMENT`, build tags) are those of this machine, its output came to the
last byte and is read in full, every path in it is a file here, and the
changed lines are still the same. Otherwise graft prints `graft: gate: <step>:
staticcheck of <host> not used: <why>, running here`, runs the step here,
admitted, and keeps the reason in `here` of its stats record. The gate's own
process and shell steps (`gate:` of `.graft.yaml`) run here as under `when:
busy` to check the local tree. The built-in gofmt and lex checks run here
as below, light ones without an admission, and before the steps of the host
when a `staticcheck` goes there, so that they do not come between two of them; install and service steps and
bound steps run here admitted, as below. A gate's step that wrote files on the host runs again here at once
(of `go vet` and `go fix -diff` sent as one command, as said above),
and the gate's later steps still go; a step the host refused (`broken_exit`)
runs here, and so does every later step of the gate.
A gate under the user config's `when: busy`, in a project without its own
`remote_heavy`, that would wait here while the host answers and has a task
with `remote: true` (the project vouches that its tests pass on the host:
they read nothing outside the tree that only this machine has, a tool on
`PATH` or state under the home directory), or built-in `go vet` or `go fix
-diff` steps, runs split. Its `graft: gate: busy here: …` line names the
built-in checks and the task steps sent to the host. It takes no admission as
a whole, nor do its heavy tasks. A `remote: true` task made only of eligible
`go test`, `go vet` and `glint check` steps is placed step by step. Other
steps of a task with `remote: true` stay here, except when that task has
exactly one process or shell step and no deps; that one step may go to the
host. Install, service and nested task steps stay here, but an install or
service in a task does not hold its eligible Go checks here. A multi-step
task's shell steps therefore remain together here, while a single shell step
may run on the host. A one-step glint still needs its recorded host copy to
match. Built-in `go vet` and `go fix -diff` can still go to the host. The
built-in gofmt and lex checks run here; while what they read is small they
are light and take no admission: gofmt over at most 20 MiB of the Go files
it checks, none of them over 1 MiB (some 5 s of one thread, up to 15 s when
it is all data literals), lex over at most 2 codices (0.2 to 2.2 s each). Each is sized again as it starts; `here` of its stats record
says `gofmt is a light local gate check: <size> MiB of Go, …` or `lex is a
light local gate check: <n> codex(es), …`. Over the bound, or when it cannot
be sized, the check waits for this machine as below and its `here` is
`gofmt is a local gate check` or `lex is a local gate check`. A gate whose
steps here are only light checks says `the rest is built-in gofmt or lex
within the bounds of a light check, not waiting for the machine`. Heavier
checks, installs, services and steps of tasks without `remote: true` run here
admitted: the first of a run of such steps in a row waits for this machine,
the rest of the run, in the same task or the next, share its admission, so a
busy machine does not queue each cheap step again. A task light by its
history (the rule of a marked task that runs alone) takes no admission and
does not wait, unless it has deps or runs other tasks or graft itself; after
an admitted step it runs under that step's admission. Only runs wholly on
this machine make it light, and only runs with arguments a run with
arguments; a run on the host over the limit still counts against it. Runs
recorded by a graft that did not note this do not count, so a task needs five
new runs here first. The gate gives that admission back before its next host step: a
step on the host neither waits for this machine nor holds it, and waits only in the host's queue, and the
next local step waits here again; each such wait is counted in the gate's
`wait_s` and journaled in admissions. The gate's start line says so, `the
rest waits for this machine, not held over host steps`. A gate without such
a step waits here whole. A host step whose path breaks is said and rerun
here admitted the same way, and the gate's later go steps run here too. A gate whose host does not answer waits
here whole and says why; none of its steps says `cheaper here`.
For each step eligible for the host, graft compares the median wall time of
its last up to five successful local runs of the same profile and step, from
any tree of the project, with the minimum wall time of the last up to five
successful host steps for this tree. A single local run is enough to set a
price. Both local prices and host fees expire seven days after their recorded
`time`. Graft first reads the newest 8 MiB of the journal, selecting this
repository's records; if a local price or host fee is missing, it makes at
most one deeper read in that gate, capped at 256 MiB of raw journal data.
When the host fee is known but no fresh local price exists, the step is tried
here; only a successful record with positive wall time becomes a local price.
If no host fee is known, the
first eligible step is probed on the host, and later steps in the same gate
use its measured wall time. When the local time is known and less than the
host time, the step stays here; otherwise it goes to the host. A
`remote: true` task's local placement reason is printed once per task and
recorded on each affected step. If every eligible step stays here, the gate
waits here whole instead of splitting.
Each heavy task
says where it runs, `graft: build: heavy, on pc`, or why it stays here and
queues as before, `graft: build: heavy, on this machine: <why>`:

- `GRAFT_HEAVY=local` from the caller or from a remote_heavy host (any other
  value is an error); `graft exec --heavy --local`, for what only this machine
  has, keeps its command here, but
  nested project tasks follow their own `remote_heavy` rule. Set `remote: false`
  on a task that needs this machine's data; a graft on the remote host keeps
  nested heavy work there;
- `remote: false` in the task: its steps write files needed here;
- the task uses the test database and `test_db` says `remote: false`, or
  `remote_heavy` has no `test_db`
  command (`the task uses the test database`), or has it but its `run` names
  no `{root}` or the command did not bring the server up, the reason says which (see
  `remote_heavy.test_db` below);
- the task uses a playwright report file (its tests need the stack of this
  machine), `.env` keys (`dotenv`, `dotenv_sets`) or a `${KEY}` that is no
  variable of the task, or names `GRAFT_COMMIT_MESSAGE_FILE` in a gate: none
  of these is on the host. A `tests: jest` step does go: see below;
- the task runs outside the work tree root (`dir`, `graft exec` in a
  subdirectory) and `run` names no `{root}`;
- the task names a file outside the tree in `cache.files`, by its path or
  through a link: the host has none of them. With files of the tree that git
  ignores the task goes, and each step starts there only when the host has
  every one of them with the same SHA-256, or none where there is none here.
  Otherwise the step does not start there and runs here: `<file>
  (cache.files) there is not the one here`. The next run tries the host again;
- under `when: always`, a step that needs this machine (see above): `"<step>"
  runs docker: containers run on this machine`, `"<step>" names
  /var/tmp/x.sh, outside the work tree, which the host does not have`, and
  the like; `wrote files on the host: a.txt` for a step that wrote files on
  the host, then and on its later runs (see above); under `when: busy`, a
  step that is no `go test`, `go vet` or
  matching `glint check`: `only go test and go vet steps that write no file
  can use user remote_heavy`;
- `up` failed or timed out; its first line of output is in the reason.

A `tests: jest` step on the host writes its report to a file there, named in
`GRAFT_TEST_REPORT`, and graft takes the file back through the step's stderr
with the id of the run, its SHA-256 and the step's exit. The test
files are named as a run here names them. The host's result, green or red,
stands only with that report whole: when it is missing, cut short, of another
run, lists no test file or one that is not here, or the exits differ, graft
says `hostA exited 1 and its jest report is not used: <why>, running here` and
runs the step here. Such a step is not remembered: the next run tries the host
again. When the worker's status leaves the outcome unknown, or a project's
`remote_heavy` has no `broken_exit`, the step fails instead of running twice.

A `run` exit of `broken_exit`, and for a user-configured host an `up`
failure too, means the transport path broke (a host queue that did not admit
the step in time counts: a `run` may give up waiting and exit with it), so
graft writes the reason and runs the task here through the heavy queue; a
project host whose `up` fails keeps the task here as before. The user's
`broken_exit` defaults to 125, and 0 there means that default too; a
project's `run` has none unless `broken_exit` names one, and 0 there means
none. graft tells a broken path only by that status: a
command that exits with it on the host, 125 of `graft exec`, `docker run`,
`timeout` or `env`, is taken for one, and the task runs here again from its
first step, the steps that ran there included. A project whose heavy steps
must not run twice leaves `broken_exit` out or gives its `run` a status its
commands never exit with; the user's host always has one. The same fallback applies to `graft exec --heavy`.
It appends one JSON line per occurrence to
`<user cache dir>/graft/remote-broken.jsonl`, beside `stats.jsonl`, with the
time, project, task, host, reason and process/session identifiers. A different
`run` exit is the task's failure and is not retried.

A heavy task inside a heavy task decides for itself, and a task that is not
heavy runs here wherever its caller runs.

`graft deploy` gives its heavy tasks, and those of every graft its script
starts, a priority (`GRAFT_LOAD_PRIORITY`, `GRAFT_LOAD_BUDGET`): they use the same FIFO queue and load lock as other heavy
tasks, ahead of ordinary tasks but after the current lock holder; a holder
that waits for the load gives the lock up between its readings, so they wait
for it only while it reads the machine (see the load queue above). A queue head
already waiting for the lock in an older graft version may acquire it first.
Deploy tasks wait for the same measurements and admission interval as
ordinary tasks, as long as needed. `--past-load` skips the CPU checks.
The interval, IO, memory, disk-freeze and quiet-mode checks still apply. The deploy's
heavy tasks and grafts its script starts share one `deploy.load_wait` budget,
a measure of their wait;
settle, FIFO queue and load waits count once by wall time across parallel
children. When the budget is exhausted, each task that waits says so once, in
one line, and waits on exactly as before: the same ticket and place in the
queue, the same pauses between readings, the same admission. The line names
the budget and who used it up. If other tasks exhausted it, the line says
whether that happened before this task entered or while it waited. It also
reports the last reason for waiting (machine busyness, a FIFO lock holder
or a ticket ahead, quiet mode, a held queue guard), the wait time, the
balance on entry and the current sample (`now: load average 1m …, runnable …,
limit …`). The admission log records it as `budget_spent`. A budget that cannot be counted
(its lock held, its file unreadable) gets one warning and the task waits on.
It waits for its queue turn past the 24 hours an ordinary heavy task waits
at most, with the same ticket. A task that waits for a queue's guard, which
a task holds for milliseconds to read or join the queue, with the load lock
held (at its admission, or as it takes the settle lock beside the load
lock) gives the lock up past a second, keeps its tickets, waits for the
guard holding nothing and tries again. A ticket records guard waits in memory.
The task charges them once it holds neither the guard nor the load lock,
so the message can come after the guard is released.
`deploy.load_wait.then` is ignored with a warning for any value,
including null, a list or a mapping.
`graft deploy` still sets `GRAFT_LOAD_THEN=fail`, which older graft
versions its script starts require; this version takes that value silently
and warns of any other. Update the grafts the deploy script runs before
updating the one that starts the deploy. Older versions use a different
file format, cannot share a wait budget with this version and may fail
when their budget runs out. For the duration
of the deploy, `GRAFT_LOAD_BUDGET` names the base path in the user cache.
Graft stores the balance and charged intervals together in
`graft/load-budget-*.state`. The wait shows in
`graft stats` (`wait_s`). Priority tasks use the same 1-minute load average
and runnable count as ordinary heavy tasks; equality with the limit blocks.
If a task cannot count its wait at admission or release, that debt is dropped
when the task ends and is not carried to another deploy.

## Commands

| Command | What it does |
|---|---|
| `graft commit [--no-deps --reason TEXT] -m "fix: ..."` | lock, stage work, bump patch (version mode `file`), capture the staged tree, check that tree and staged Markdown lex output, create a commit from it, push to every remote; no gate or `merge.deps` |
| `graft commit --allow-empty -m "chore: link PROJ-123 …"` | content checks and push an empty hash-link commit without a version bump |
| `graft commit --minor` / `--major` | same with a minor / major bump (version mode `file` only) |
| `graft commit -F msg.txt` / `-F -` | message from a file / from stdin, byte for byte |
| `graft amend [--reset-author]` | lock, stage work, capture and check the staged tree, amend without pushing or running the gate. Refuses a clean tree unless `--reset-author` is set, and refuses a published commit unless it is published only on branches in `push.force_with_lease`. `--reset-author` sets the author to the current Git identity and permits an author-only amend |
| `graft release` | check authors and committers of commits not included in any reachable version tag against `release.authors` when set; raise modules in a separate commit when configured (not for the version committed already in mode `file`); run the full gate before publishing, again when HEAD, its tree, `.graft.yaml` or `go env` changed while it ran; refuse a HEAD no remote has yet, before the gate; push the current branch to the remotes whose branch lacks HEAD (one fast-forwarded to pushed work), tag HEAD with the version, push the tag to every remote. Release publishes (pushes the branch and the tag) only a commit that passed the gate exactly as it is published and that a remote has already or that is release's own commit over a published HEAD: the dependency raise (`build(deps): raise modules`, changing only `go.mod`, `go.sum`, `go.work.sum`, `vendor/` and `package.json` or `package-lock.json` of existing modules, with graft's `refs/graft/raise/<commit>` provenance ref; an install or a release whose main gate was red leaves it local, and the next release gates and publishes it) or the version commit |
| `graft release --patch` / `--minor` / `--major` | in version mode `file`, bump, commit and tag that version in one step: on a clean tree whose HEAD carries no version tag yet and is published (as for `graft release`), the release commit holds only the version files and needs no work item; release raises modules first, in a separate preceding commit when configured. The gate runs on the tree with the new version; a gate that changes any path while it runs stops the release before the commit. In `git-tag` mode `--patch` is the default |
| `graft release --version X.Y.Z` | choose the exact next tag (version mode `git-tag` only) |
| `graft version` | print the project version |
| `graft version bump [--minor\|--major]` | raise the version in the version file and its synced files without committing, for a script that folds the bump into its own commit or `graft amend`; `graft commit` raises it again, so a merged work branch is released with `graft release --minor` |
| `graft version --describe` | the build identity for stamping binaries: `v1.4.0-3-gabc1234[-dirty]`, `1.4.0[-dirty]` in mode `file`, `v0.0.0-<commits>-g<hash>` without a tag |
| `graft init` | install the hooks and set `core.hooksPath`, create the `.env` file from `dotenv_template` when it is missing, install pinned tools that fail their check; safe to repeat |
| `graft verify [--full]` | show the latest run of each task in `verify.full` on matching inputs, where and when it ran, and the commands still needed. `--full` asks for full runs on the exact tree. Neither form starts tests or changes the task cache |
| `graft check [--secrets \| --ignored-sources]` | check staged content and new ignore rules; `--secrets` scans secrets alone, `--ignored-sources` audits all ignored sources. Both work without `.graft.yaml` and use its settings when present |
| `graft leaks <revision>…` | scan commits, including merge resolutions and messages (Git 2.36 or newer for merges), for the private names and terms of the user config (`leaks`) |
| `graft gate` | run the gate commands (`go vet ./...` in every Go module first, see `go_vet`, then `go fix -diff ./...` with `go_fix`, `staticcheck` SA checks on changed lines with `staticcheck`, then `gofmt -l` with `go_fmt`) |
| `graft merge [--mode rebase\|merge] [--no-deps --reason TEXT] [-m MESSAGE] [--past-load REASON] <branch>` | build and check a trunk update in a temporary worktree, push it to configured remotes when present, then fast-forward the local trunk |
| `graft hook pre-commit` / `prepare-commit-msg` / `post-merge` | what the installed hooks call |
| `graft flags [status]` | is the flag raised: open journal events no exception mutes |
| `graft flags show <id>` | one event in full; `<id>` is its id or a prefix only one open event has; a closed event takes its full UUID |
| `graft flags ack <id> --reason R` | close an open event with a reason |
| `graft flags mute <id> --reason R [--match S] [--in subject\|body\|key] [--all-envs]` | add an exception for the event, then close it if it is open |
| `graft deploy [--redeploy] [--take-back --reason TEXT] [--unapproved] [--past-freeze REASON] [--glint-ticket KEY] [--reviewer-agreed KEY@ACCOUNT,...] <target> [-- args]` | run the project's deploy script between graft's checks; `--redeploy` permits deploying again only when HEAD is the commit the target already runs (`deployed_sha`), `--take-back --reason` permits taking back deployed commits on targets without `approved_release` and records the reason, `--unapproved` collects approval results without refusing the deploy, `--past-freeze` records a reason for deploying through an active freeze, `--glint-ticket` names the item that takes the glint findings of the deployed commit (`release_notes.glint`), `--reviewer-agreed` records reviewer account IDs that answered yes |
| `graft deploy freeze <target> [Jira version]` | cut and push the configured freeze branch and annotated freeze tag; without a version, show the active freeze |
| `graft deploy thaw <target> --reason REASON` | end the active freeze and remove its freeze and journal tags from every remote |
| `graft deploy check [--reviewer-agreed KEY@ACCOUNT,...] <target>` | what `graft deploy [--reviewer-agreed ...] <target>` would refuse now, read only: missing `.env` keys and deps, unpublished work, the window, `requires`, the hold, `approved_release` with the items of the commits outside it (summary, status, fix versions), the review guard, the integrations; exit 1 when it would refuse |
| `graft deploy versions` | the version and the commit each target runs, with the remote branches at it, required targets first |
| `graft deploy cutoff <target>` | the release candidate of the target's window: its unchecked commits and the commands that revert them on a release branch; with `test_db.migrations`, it compares migration numbers and file contents in the candidate and the tree after planned reverts |
| `graft deploy status <target>` / `logs <target> [--lines N] [--grep RE]` | the target's status and logs commands |
| `graft deploy check-head` | for deploy scripts: HEAD is still the commit being deployed |
| `graft deploy check-integrations [build]` | for deploy scripts: the uploaded build configures every integration the target from `requires` runs (see Integrations) |
| `graft <task> [-- args]` / `graft run <task> [-- args]` | run a task with its deps. Use `--rerun [TEST]` to repeat failed tests individually |
| `graft tasks` | every task, building blocks and deps included |
| `graft start` / `stop` / `restart [service]` | background services, all of them without a name |
| `graft logs <service> [--lines N] [-f]` | the end of a service's log, or its journal; `-f` follows until Ctrl-C |
| `graft stats --admissions [--pc-admissions <file>] [--since 7d] [--until <time>]` | [heavy admission waits](#heavy-admission-waits) on this machine across all projects |
| `graft stats [--failures|--refused] [--since 7d] [--until <time>] [--project <root>\|--all] [--task <name>]` | recorded resource use and recent failure reasons (see [Resource stats](#resource-stats)) |
| `graft exec [--heavy [--past-load REASON] [--local] [--test-db] [--env <name>]... [--settle <duration>] [--cores <n>] [--memory-max <value>] [--memory-high <value>]] -- <command> [args]` | run a command that is no task: `--heavy` queues it for the machine as heavy tasks are, with `{threads}` (see Install, the user config), or sends it to the host of `remote_heavy` unless `--local` (use `--local` only when the command needs something this machine has that the host does not); `--past-load REASON` passes CPU load limits for this run only and requires `--heavy`; `--test-db` gives it the configured test database DSN and keeps it on this machine unless `remote_heavy` has a `test_db` command, which brings the database server up on the host; the host gets no variable of the caller's but the go command's own unless `--env <name>` names it; `--settle` holds a separate FIFO lock from admission for this long or until the command ends, whichever comes first, and only another `exec --settle` waits for it; `--cores` is accepted for compatibility and has no effect on placement or admission; `--memory-high` limits page cache of the heavy scope; heavy history without `--heavy` exits 75; `graft exec` usage errors exit 125 (see `graft help exec`) |
| `graft reap -- <command> [args]` | run a command as the reaper of what it leaves behind (Linux): its orphans become graft's children, not the session manager's, and those left in its session end with it, as for the local commands of tasks and `graft exec` (see Install) |
| `graft status` | services, the test database, held locks |
| `graft locks` | who holds graft's locks; the load queue head's profile, runnable mean, LA1, seconds since the last admission, elapsed wait and reason when available. Older tickets without metadata report an unknown profile, and a head with no current wait says `starting or settling` |
| `graft testdb up` / `down` / `status` / `recreate` | the disposable test PostgreSQL |
| `graft testdb server` | bring up the server of the test database whose `test_db` part comes as JSON on stdin, without a work tree, and print its port: `remote_heavy.test_db` runs it on the host |
| `graft worktree add [--trunk <ref>] <branch> [<base>]` | a worktree under the user's cache, go.work's neighbours linked (see Worktrees) |
| `graft worktree archive [--trunk <ref>] [--name <slug>] --reason <text> <branch>` / `graft worktree archive --list [<RE>]` | tag a rejected branch with its reason, push the tag, keep its uncommitted changes in a local ref, then remove its worktree and the branch here and on the remotes; list archived reasons |
| `graft worktree check [--trunk <ref>] [--json] <path>` | whether removing one linked worktree would lose data `git status` does not show; removes nothing (see Worktrees) |
| `graft worktree clean [--apply] [--trunk <ref>] [--min-age 1h] [--in <directory>]...` | remove the worktrees and branches whose work is in the trunk by content; list the rest |
| `graft worktree stale [--here] [--uncommitted 3h] [--unmerged 24h] [--trunk <ref>] [--in <directory>]...` | report old changed files and work not merged into the local trunk; `--here` limits both checks to the current worktree; does not change refs, the index or worktrees |
| `graft worktree sync [--trunk <ref>] [--push]` | move this worktree's work onto the fresh trunk, uncommitted changes kept uncommitted; `--push` updates its upstream with a lease (see Worktrees) |
| `graft tools [install]` | check the pinned tools; install the failing ones |
| `graft gocache trim [--older 25h] [--apply] [--max-wait 2h] [--free-below SIZE]` | remove the Go build cache entries unused for longer than `--older`, optionally only when filesystem space is low (see [Go build cache](#go-build-cache)) |
| `graft gomodcache trim --root DIR... [--older 14d] [--apply]` | remove old module cache versions unused by module files under the required roots (see [Go module cache](#go-module-cache)) |
| `graft help` | the commands the project's `.graft.yaml` uses, its tasks (those with `desc`, with their arguments) and services |
| `graft help --json` | the same for programs, as one JSON object: `tool`, `version`, `global_flags`, `global_value_flags`, `commands` (each with `path`, `flags`, `value_flags`, `desc`, `rest`), `tasks` (every task of the project, sorted), `heavy_tasks` (sorted: the tasks that take the heavy admission themselves, the machine's queue or the host of `remote_heavy`, when run as `graft <name>`, that is those marked `heavy: true`; one light by its history is listed too, graft itself lets it run without the queue; a light task with heavy deps or `task:` steps is not listed: run as `graft <name>` it is refused unless they hit the cache, so it runs as `graft <name> --heavy` or under `graft exec --heavy`), `test_db_tasks` (an object: each task marked `test_db: true` and the variable it gets the test database address in, `test_db.dsn_var`), `test_db_var` (that variable whenever the project has `test_db`, for `graft exec --test-db` too; empty without) and `tasks_error` when the project's tasks could not be read (then `tasks`, `heavy_tasks`, `test_db_tasks` and `test_db_var` are empty). `graft gate` is no task and is not listed: when it has steps it takes the admission itself, whole or step by step, unless it is light by its history |
| `graft help <command>`, `graft <command> -h` | one command's part of `graft help`, with details such as the exit codes of `exec`; a command with flags lists them after it |
| `graft --version` | print graft's own version |

`graft gate` chooses a change base for changed-only checks: a supplied base, otherwise the merge base with the local trunk on a work branch, otherwise the highest reachable plain version tag before `HEAD`, or the one on `HEAD` without such a tag (`v` prefix by default; so the gate of an install right after a release has the base of the release's gate and may reuse its pass), or the empty tree when history has no base. Shallow clones also use the empty tree. The gate for a file-mode release commit uses the same base selection as `graft gate`; merge gates use the trunk tip from before the merge. The chosen id is passed to every gate task and dependency as `GRAFT_GATE_BASE`. Changed-line and changed-file checks compare against it, so code before the base is not rechecked.

A clean direct `graft gate` may reuse a successful full-gate pass for the same tree, base, config, Go environment, tools, and declared task inputs for up to 12 hours. Dirty trees, active `go.work`, external local `replace` paths or tracked symlinks, `GOFLAGS` overlays/modfiles, and mechanical errors bypass pass reuse. The key does not see the project version (`GRAFT_VERSION`), tags or other Git refs: a release tag alone does not run the gate again, so a check of the tag or the version belongs in the release or install task, not in the gate. Nor does it see ignored files, undeclared `.env` keys, the network, or tools outside the tree; declared `.env` keys used by task inputs are included. After changing anything the key does not see, run `graft gate --no-cache`. `graft gate --no-cache` and `GRAFT_NO_CACHE=1` run the full gate and remove the matching pass; `GRAFT_NO_CACHE=0` disables that setting. An install's gate in its clean clone takes a pass of the main tree while that tree is clean and at the installed commit, and stores its own passes apart, for later installs of the commit. Other gate callers do not read or write these passes. A task cache hit inside the gate does not create a full-gate pass.

### graft merge

Run `graft merge <branch>` on the local trunk. When remotes are configured, it
fetches the configured push remotes; without remotes, it uses the local trunk
and source commits without fetching. It builds a candidate in a
temporary worktree, runs the result config's gate and content checks, runs
`merge.deps`, pushes to the trunk's primary remote and mirrors, then
fast-forwards the local trunk to the accepted result (`local main moved to
<sha>`). Without remotes, it performs the same checks and local fast-forward
without pushing, and prints `no remotes configured, nothing pushed`. It runs
no install task: like `graft commit`, it warns when an
installed Go binary is behind the trunk by commits that change its Go package
inputs and names the task that updates it. The check uses the configured trunk
branch (its remote tracking ref when no local branch exists) in every version
mode, including `git-tag`; it counts changes to non-test Go files in the
installed package and its dependencies, their embedded files, and that package
module's `go.mod` and `go.sum`. Documentation, test files and unrelated
packages do not make a binary stale. If `go list` cannot identify the inputs,
the warning marks its filtered count as approximate. Go workspace and local replace
neighbours are linked beside the temporary tree as they are for `graft worktree add`.
A required primary remote must be in
`push.remotes`; a refused primary push leaves mirrors and the local trunk
untouched. A mirror refusal is reported after the local trunk has moved to
the accepted primary result. A repo with replace refs or a grafts file is refused: the
checks would read the substitutes while the push sends the originals.

After the local trunk moves, `merge.after` runs its named tasks in this tree,
under `graft-locks/merge-after.lock`, without the task cache and on this
machine (dependencies too). `merge.after_timeout` reports when a task has run
longer than the configured duration (10 minutes by default); it does not cancel
the task. Context cancellation still stops it. A task failure leaves the merge in place and prints a command
to rerun it. These tasks must write only their own generated outputs; graft
does not require a clean tree. `git pull`, `graft worktree sync` and
`graft commit` do not run `merge.after`. The last HEAD wins: if another merge
moves it during a task, the after runner repeats the tasks for the new HEAD.
It takes the after lock without waiting; when another runner holds it, that
runner picks up the new HEAD. After releasing the lock, it checks HEAD again
and reacquires if needed. The final generated output comes from the last HEAD;
an intermediate output may come from an earlier one.

The default `rebase` mode replays source commits onto the trunk; commits empty
by content, including originally empty commits, are skipped. `--mode merge`
preserves the source commits and creates a two-parent merge commit. Conflicts
in `version.file` keep the larger semantic version from either side. In either
mode, a conflict limited to `version.file` and one module's `go.mod` and
`go.sum` is resolved when both sides raised the same `modules.latest`
requirement. With user setting
`modules.foreign_go: true`, it also resolves raises of other existing
requirements when each side's move is one the foreign raise itself makes (same
major, not `+incompatible`, not from a release to a pseudo-version); on a
branch held by
`modules.hold_branches`, `deploy.hotfix.branches` or
`version.build_branches`, only `modules.latest` requirements qualify. The
higher version wins and `go.sum` is reconciled with `go mod download` and
`go mod tidy`. With `foreign_go`, a higher trunk version wins over a lower
manual pin on the source branch too; to keep a pin, hold the branch with
`modules.hold_branches`. Other conflicts, including a `version.sync` conflict
without a corresponding `version.file` conflict, stop without publishing. The
`go.mod` resolver accepts only those recognized
require-version raises; unrelated directive or requirement changes in a
conflicting module file are left unresolved, so graft refuses the merge instead
of discarding the source branch's module changes. When the result version is
not above the trunk's, graft adds a patch bump. The result tree and
`.graft.yaml` drive the gate and dependencies; `--no-deps` skips only
`merge.deps` and requires a printed `--reason TEXT`.

`graft commit` never runs `merge.deps`, including on trunk. `graft merge`
runs those tasks before push; `--no-deps --reason TEXT` skips them with a
printed reason.

Dirty work, unfinished Git operations, local trunk commits absent from the
remote, an unsupported version tag/build branch, failed checks and failed
dependencies stop the operation. The source ref is resolved once and left
alone. The repository lock stays held through the gate and dependencies, so
`graft commit` in the same repository waits for those checks. `merge.after`
runs after that lock is released.

```yaml
merge:
  deps: [test, lint]            # tasks run after the gate and content checks
```

Put `-C <directory>` before a command to run it as if graft had been started
in that directory. Repeat `-C` to change directories in sequence; each relative
path starts from the directory selected by the previous one. This applies to
commands and tasks. `-C <directory>` after the command (before any `--`) is
refused with the form that works: `graft -C <directory> <command> …`.

### graft commit, step by step

On a first commit with no remote, `graft commit` reports the configured `user.email` (or says when it is unset or empty) and suggests adding a remote then running `graft amend --reset-author` if it is wrong. That amend also works on the clean tree left by the commit.

When merging, Jira hints inspect the messages of commits entering trunk before
the push. Jira unavailable or slow produces a warning and does not stop merge.

`graft commit` accepts `--no-deps` and `--reason` only for compatibility and
prints one notice that it no longer runs `merge.deps`. `graft merge` runs
those tasks when configured. Ordinary commits and amends run content checks;
the full gate is `graft gate`, and also runs as part of `graft install` and
`graft release`.

1. Read the message (`-m`, repeatable, one paragraph each; `-F file`; `-F -`).
   An empty message is refused: there is no default subject. Warn when the
   hooks are not what `graft init` would install now: `core.hooksPath` not
   set to `hooks.dir` as written, or a shim missing or written by another
   graft.
2. Take a ticket for the repository lock. Grafts take `graft.lock` in ticket
   order; a waiter reports the tickets ahead, the lock holder, and elapsed wait
   every `lock.timeout`. It waits until the lock is released or the command is
   cancelled. The lock is an OS file lock and dies with its process. An older
   graft that polls the lock can pass a ticketed waiter once; that waiter keeps
   its place and takes the lock before later ticketed grafts. With
   `lock.scope: worktree` each worktree has its own commit lock and its own
   ticket queue, so agents in separate worktrees commit in parallel;
   `graft release` still takes the repository lock, which the main worktree's
   commits share.
3. Refuse if a rebase, cherry-pick or revert is in progress, if HEAD is
   detached, or if there is nothing to commit. A merge in progress, a
   conflict or `git merge --no-commit`, is finished as a commit of its own
   by every step below, once `git add` has marked its conflicts resolved;
   files still in conflict are refused by name. With `ticket.required`, refuse
   a commit that names no work item, in the message or by the branch: only a
   revert and a commit whose files all match the
   `approved_release.ignore_paths` of every target that has one need none (with
   at least one such target), and so does every commit on a
  branch in `ticket.skip_branches`. The ticket check uses the staged result
  after version changes and content checks.
4. Stage the work tree as `git add -A` would, in a copy of the index, and
   capture it once as a Git tree; new files are listed before checks.
   Ordinary commit does not run the gate or wait for the machine. Until
   `HEAD` advances graft writes neither the live index nor the work tree.

5. Bump the version file and every file synced with it, except on a branch
   in `version.skip_branches` (`--minor` and `--major` are refused there; use
   `graft release --minor` on the branch the work is merged into).
   On a branch in `version.build_branches` the bump counts builds in a fourth
   part instead: 1.2.3 -> 1.2.3.1 -> 1.2.3.2, a number the trunk never takes
   (`--minor` and `--major` are refused there too). A fourth part anywhere
   else, left by a merge from such a branch, is refused: put back the version
   the branch had.
   The bump reads the version files from the captured tree and writes them
   into the commit's tree through a temporary index, not into the work tree.
6. Content checks, ticket checks, version sync and `lex check` read the
   commit's tree. They cover secrets, binaries, sizes, version drift, and in a
   public repository private names in additions and the message. A failure
   stops with nothing to take back: the work tree and the index are as they
   were, with whatever other writers changed since.
7. Create a commit directly from the checked tree and advance `HEAD` only if it
   still names the commit checked above. Then the committed paths are staged
   over it, and graft's own files, the version files and the ticket note, are
   also written to the work tree, each only where the index or the file still
   holds what was captured: another writer's change since stays (for graft's
   own files one line names the path), and paths staged after the capture
   remain staged for the next commit. The index is read and written under
   git's own `index.lock`: a `git add` running meanwhile is refused by git, and
   a lock another git holds for more than a few seconds leaves the index as it
   was, with a line saying so (the commit stays made). Git has no lock on work
   tree files: graft judges a file, through git's filters where its bytes
   differ, then reads it again without following a symbolic link and renames
   its new content over it only if its type, permissions and bytes are still
   the ones judged, with no other process run in between; a file turned into
   a link, given other permissions or edited stays, with the line above. Only
   a change made between that last read and the rename is lost, as under
   `git checkout`. The message is kept verbatim: `$`, quotes,
   backticks and lines starting with `#` survive. When the branch name contains
   a work item key (`ticket.pattern`) and the message does not mention it yet,
   the key is added as a paragraph of its own, before a closing trailer block
   (`Co-Authored-By: ...`) so git still sees the trailers; a branch in
   `ticket.skip_branches` lends no key. The only trailers graft adds are
   `Worker` ones (see [Worker trailers](#worker-trailers)). Projects with
   `ticket` refuse Jira Smart Commit commands in commit messages; change ticket
   transitions and comments in the ticket itself.
8. Push to all remotes at once, with `--force-with-lease` on a branch in
   `push.force_with_lease`. A push still running after 60 seconds prints `graft: push to <remote> is
   taking longer than 60s; still waiting` and continues to wait for completion. A failing remote does not stop the others; the
   summary names every failure with the command to retry, and the exit status
   is non-zero.

When the ticket file is in the repository tree (its resolved path is inside the
checkout and Git does not ignore it), a commit in the main checkout adds
`graft commit after <parent12> on <branch>: <subject>` to that ticket before
committing, so the note is part of the same commit. The first commit has no
parent clause. This selection requires the ticket slug or ticket filename ID
in the message or branch. `tk` notes a copy of the ticket as the captured tree
holds it, in a scratch directory; the note reaches the work tree only with the
commit, as the version files do. A failed check or commit leaves the ticket
alone. Push has no separate note.
From a linked worktree, commits with an in-tree ticket print a `not noted`
message and leave the main checkout unchanged.

When the ticket file resolves outside the checkout or Git ignores it, graft
keeps the existing behavior: after a successful push (or a commit with no
remote), it asks `tk` to note the commit hash when the message or branch names
the ticket slug or filename ID. A failed push leaves the ticket alone; an
unnamed ticket is never selected.
Journaling is skipped when the shared Git directory is not `<main checkout>/.git`, including separate-git-dir repositories and worktrees based on them.

### Hooks

`graft init` writes small `sh` shims into `hooks.dir` (`.githooks` by
default) and points `core.hooksPath` at it with a relative path. Commit the
shims; every clone runs `graft init` once. The shim exits with an error and an
install hint when `graft` is not on `PATH`, so a missing binary never lets a
commit through unchecked.

- **pre-commit**: lets graft's own commits through (graft already ran
  everything). `graft commit` and `graft amend` create commits from the
  checked tree directly, so Git does not run hooks for those commands. For a
  commit git's machinery drives (merge, rebase, cherry-pick,
  revert) it runs content checks; run `graft gate` for the full gate. A hand-written `git commit` is
  refused with the graft commands this project's config allows, except on a
  branch of the user config's `commit.local_branches`, where it runs the
  checks alone.
- **prepare-commit-msg**: adds the `Worker` trailers to a message git
  commits itself (`git commit`, a merge, `git merge --squash`). Graft adds
  those trailers directly when it creates a light commit.
- Git's `reference-transaction` hook can run while graft advances `HEAD`.
  The commit object already names the captured tree at that point; staged
  writes made by that hook stay in the live index for a later commit.
- **post-merge**: prints a reminder to run `graft gate` before push and before
  `graft merge`. Fast-forwards also receive the reminder.

`graft init` rewrites shims an older graft wrote. It refuses to overwrite hooks it did not
write and to repoint a
`core.hooksPath` that leads elsewhere. An absolute `core.hooksPath` to the same
directory is rewritten as relative.

### Worker trailers

A tool that runs a coding agent on a job leaves a marker while the job
lives: the file `<git common dir>/worker/<id>`, a JSON object

```json
{"id": "job1", "models": ["vendor/model-a"], "client": "cli-a",
 "dir": "/abs/path/of/the/worktree", "pid": 12345, "finished": false,
 "started": "2026-01-02T03:04:05Z"}
```

written under a name starting with a dot and renamed (such names are skipped),
and removed when the job is over. `models` lists the exact model ids, in
order; `pid` is the process that lives as long as the job's round runs, its
command line naming the `id`; `finished: true` marks a round that ended as it
should, its work not yet taken: the marker stays until then, the process gone.
The tool writes the marker with `finished: true` when the round ends, after
the job's files: the marker's modification time is the round's end.
`graft commit`, `graft amend` and the `prepare-commit-msg` hook add a
`Worker: <model>` trailer for each model whose work the commit carries, once,
and not when the message already names it:

- a marker whose `dir` is this worktree and whose round is finished or
  whose process lives: the job's work is here;
- a marker of another worktree whose round is finished, when the commit
  stages some file byte for byte as the job left it there, committed or not,
  and the job changed that file since its worktree forked from `HEAD`, and
  not after its round ended (a file changed there later is the master's
  edit): its changes were carried over by hand (`git diff` there,
  `git apply` here), the master's own edits on top of some files aside.
  A finished marker with `fighter_files` (path from the job's worktree root
  to the blob the job left, `""` for a file it deleted; `{}` when nothing
  is the job's) is matched by that list instead: a staged file with that
  blob or a staged deletion of a `""` path, with no look at the job's
  worktree, which may be gone;
- the `Worker` trailers of the commits a merge (`MERGE_HEAD`) or
  `git merge --squash` brings in.

Project version files and files named `go.mod`, `go.sum`, `go.work` or
`go.work.sum` do not count as carried work. The marker of another worktree
whose job still runs names no model, nor does one whose files the commit
changes to other text, or puts back as they were
before the fork: two jobs on the same code do that for their own reasons. The
commit says how many files it carries of which job. A marker is a hint and
never stops a commit: one that cannot be read, does not parse or names no id,
model, dir or one of pid and finished, one whose worktree is gone or cannot be
read, and one of a round not finished whose process is gone (the job was
killed and left it) is reported and passed over. On Linux a pid whose
command line does not name the `id` counts as gone: another program took it.
Without markers the message is left as it is.

## .graft.yaml

```yaml
schema: 1                       # required
graft: '>=0.5.0'                # optional: the oldest graft this config works with
limits: {gate: 30s, task: 8m}   # project overrides user config, then built-in defaults
commit: {conventional: false}   # project override of user config
merge:
  deps: [test]                  # optional tasks after graft merge's checks
  after: [generate-types]       # optional tasks in the tree after its trunk moves
  after_timeout: 10m            # optional limit per task (default 10m)

# Commands run before every commit, in order, stopping at the first failure.
# A string is split into words by shell quoting rules but is NOT run by a
# shell: pipes, &&, redirects, $VAR, globs and VAR=value prefixes are
# rejected. Use the list form for exact argv, or call a script.
gate:
  - task: smoke                 # a task from the tasks section
  - [go, test, -short, ./...]
  - sh: go vet ./... && go test ./...   # run by sh -c

# The gate starts with go vet ./... of its own, before the steps above: vet
# analyzers such as composites and copylocks catch what linters do not. It
# runs in the root when it has go.mod and in every directory below it with a
# go.mod that git lists (tracked, or untracked and not ignored), at any depth,
# except paths with a testdata, vendor or node_modules segment; a module below
# the root shows as "go vet ./... (backend)". With a go.work in the root only
# the modules of its use are vetted: a go.mod outside it is not part of the
# build. A failing vet fails the gate like
# any step. Turning it off needs a reason. A project that builds with flags
# of its own (GOFLAGS=-tags=...) gives them in go_vet.env: vet with other
# flags is another build, which neither shares the build cache nor sees the
# same files. A vet step of the project's own gate then only repeats it.
go_vet:
  enabled: true                 # default true; false turns all vet steps off
  # env: {GOFLAGS: -tags=foo}   # variables of the vet steps, as a task's env
  # exclude: [tools/gen]        # module directories left unvetted (with everything below)
  # reason: ...                 # required with enabled: false or exclude

# Before a non-light gate queues for admission, it checks gofmt on changed Go
# files and, when enabled, runs go fix -diff on their packages. A finding fails
# immediately; no files are rewritten, and both checks still run in the gate.
# go fix before the queue takes 2 threads and at most 60s, one check on the machine
# at a time; it waits up to twice that limit for the machine lock (and says so after 10s).
# A busy CPU does not stop it; busy disk, writeback, swap or quiet mode leaves it to the gate,
# as does a timeout, error, package that does not compile or nested admitted gate.
# Skip reasons appear in stderr and stats.jsonl as pre_queue_skip: "busy: io",
# "busy: writeback", "busy: swap", "busy: quiet", "turn", "timeout" or "error".
# gofmt -l checks every Go file git lists inside the modules, after go vet and
# go fix. It skips testdata, vendor, node_modules and go_vet.exclude. Files
# with different formatting or parse errors fail the gate; CRLF is treated as
# LF. It is on by default so unformatted Go files do not enter a commit.
go_fmt:
  enabled: true                 # default true; false turns the check off
  # reason: ...                 # required with enabled: false

# go fix -diff ./... after the vet steps, in the same modules with go_vet.env,
# shown as "go fix -diff ./... (backend)" below the root: a rewrite go fix
# would make fails the gate with its diff. Run go fix ./... in the module
# until go fix -diff ./... is empty (one pass skips rewrites that overlap)
# and commit them. Off by default: a new Go release brings new rewrites, and
# after a Go upgrade the step fails in every project that turns it on at
# once, whatever the change; the failure says so.
go_fix:
  enabled: false                # default false

# staticcheck runs only SA* checks in each Go module and fails only for
# findings on lines changed against HEAD (including staged and unstaged edits).
# It analyzes only packages containing changed Go lines; it analyzes ./... when
# go vet is disabled or excludes the module, a //line directive exists, the
# package set is unknown, a Go file cannot be scanned, or staticcheck.conf changed.
# It adds -trimpath to share staticcheck's cache between worktrees unless GOFLAGS
# already names -trimpath, and maps cached findings to files in this module.
# Unrecognized paths trigger one rerun with -trimpath=false.
# It probes `staticcheck -version` on every enabled run. The shared record in the
# Git common directory is keyed by module path and stores the staticcheck version,
# the contents of staticcheck.conf files applying to the module (including
# parent directories), Go toolchain version, GOOS, GOARCH, CGO_ENABLED,
# GOEXPERIMENT and only the `-tags` value from GOFLAGS.
# A missing record or a changed key triggers a full `./...` pass. A completed full
# pass records the key even when staticcheck exits 1 with SA findings; launch,
# config and other analysis errors do not. A config edited in the working tree is
# not recorded until the next full pass after that edit is committed.
# Untranslated diagnostic paths trigger one rerun with `-trimpath=false` only
# when the path names a `.go` file; config paths are reported directly.
# Under the user config's `when: always` it runs on remote_heavy's host when the
# host has the same staticcheck and Go 1.N, and here otherwise (see remote_heavy); a
# full pass made there is recorded like one made here.
# Requires staticcheck in PATH; install with go install
# honnef.co/go/tools/cmd/staticcheck@latest. Off by default.
staticcheck:
  enabled: false

version:
  mode: file                    # required: file | git-tag | none
  file: VERSION                 # file mode; default VERSION, MAJOR.MINOR.PATCH (.BUILD on build branches)
  tag_prefix: v                 # default v
  # reason: ...                 # mode none: why the project has no version; without it every
                                # graft commit warns. git-tag mode without a version tag warns
                                # too, until graft release tags the first (v0.1.0)
  tag_on_commit: false          # graft commit ignores this; graft release creates version tags
  skip_branches: ['w/*']        # file mode: commits on these branches leave the version alone;
                                # after merging, use graft release --minor (or another step)
  build_branches: ['hotfix/*', 'release/*']  # file mode: commits here bump a fourth part, 1.2.3.1
  sync:                         # file mode: files that repeat the version
    - path: web/package.json
      format: json              # value at the key path; formatting is preserved
      key: [version]
    - path: web/package-lock.json   # npm keeps the version twice in the lock:
      format: json                   # several targets in one file are applied
      key: [version]                 # together and the file is written once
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
  required: false               # true: a commit must name a work item
  hint: 'Find a key in the issue tracker, such as PROJ-123.' # appended to the refusal when required and missing
  skip_branches: ['agent/*']    # commits on these branches need no work item and take no key from the branch

release:
  authors: [dev@example.org]    # optional: e-mail addresses allowed for unreleased commits
                                # an empty list or null value is invalid

push:
  remotes: []                   # empty: every configured remote
  force_with_lease: ['w/*']     # branches rebased after a push: pushed with --force-with-lease

checks:
  secrets:
    enabled: true               # default true
    extra_patterns: []          # more regexes, matched line by line
    exceptions:
      - path: 'testdata/**'
        reason: synthetic keys for tests   # a reason is required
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
  timeout: 15m                  # default 15m; waiting message interval, not a failure deadline
  scope: repository             # repository (default) | worktree: one commit lock per worktree;
                                # not with version.tag_on_commit
```

The gate checks generated Markdown files when the first body line begins
`<!-- lex:`. It reads the codex path from the header (a path starting with `~/` is under
the home directory, the form lex writes so public repositories carry no home
path) and runs
`lex check --codex <codex> --outputs-under <repository root>` once per codex,
even when the project has all Go checks disabled. The step runs after the
built-in `go vet` and `go fix`, next to `staticcheck` and `gofmt`: like `gofmt`
it runs only on this machine, and a split gate admits a row of local steps once.
When a `staticcheck` goes to the `remote_heavy` host, both run before `go vet`.
Files without such headers
add no gate step. If lex reports an output edited by hand, follow its `lex
absorb` suggestion and commit the result. In a linked git worktree, graft sets
`--outputs-under` to the main checkout and adds `--tree` for the current tree,
so lex checks each output against its worktree copy.

With `version.mode: file`, merge a work branch by fast-forward and release the
combined work in one step: the work branch skips version changes, then the
trunk runs `graft release --minor`.

Unknown keys are errors, so a typo cannot silently switch a check off. All
paths are relative to the repository root and use forward slashes.
Exception paths are globs: `*` and `?` stay within one directory, `**` spans
directories.

### Checking tasks and run records

Declare the checks that together test the project in `verify.full`.
`graft check` names tasks with a `tests` report missing from both
`verify.full` and `verify.subsets`. List a smoke test that runs part of a
larger suite in `subsets`. Use `graft verify` to see what still needs a run.
Deploys and the gate have no new prerequisites.

```yaml
verify:
  full: [unit, e2e]
  subsets: [smoke]
  all: [go.mod, go.sum, 'common/**']
  none: ['docs/**', '**/*.md']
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

For each task in `full`, the key covers its `cache.paths`, including the
paths of dependencies and inner tasks, plus `verify.all`. A file outside
every declared set of paths belongs to every check unless it matches
`verify.none`. For these tasks `verify.none` replaces `cache_exclude` and
only affects unclaimed files. This catches a new directory as soon as
someone adds a file to it. A task without paths reads the whole tree and
claims no paths for other checks. The key includes the `verify` section and the stack label
when applicable. It stays the same across graft upgrades and inside the
gate regardless of the gate base or commit message.

`cache.skip` defaults to true. Set it to false to keep the task's records
and always run its steps. A task in `full` without `cache` also runs every
time. Each real run, even with `--no-cache`, keeps its result for 30 days
in the task cache shared by worktrees. Cached tasks with `tests` also keep
these records. A cache hit adds no run. A newer failure supersedes a pass
on the same key. Arguments make a run partial.

`graft verify` shows which checks passed on the current inputs.
`graft verify --full` also requires matching content of the entire tree,
including uncommitted files and changes under `verify.none`, with the
project version masked. It lists `--no-cache` commands for missing runs.
A full run takes no arguments and covers at least 80% of the median
package and test counts of the last nine full passes, discounting removed
tests. A task with `tests` must run at least one test. A selection flag
such as Go's `-run`, `-skip` or `-short` (including in `GOFLAGS`), Jest's
`-t` or Playwright's `--grep` makes the run partial even with a baseline.
Graft sees the step arguments and common runner flags in the environment.
A wrapper or runner config can hide a filter.

Go counts leaf tests, including subtests. A package reused by `go test`
counts towards the run even when the task uses `--no-cache`.
The record and `graft verify` show how many packages came from the Go
test cache. Graft uses the replayed test events or, for an unfiltered
cache hit without events, the package's last full pass. The timing journal
still omits cache hits.
The report names failed, skipped and flaky tests. A retry within
a run that hid a failure counts against that run in `--full`. A fresh
full pass supersedes the failure. Missing runs are informational.

After a failure on your line of work, `graft verify` lists the failed
tests first, up to five distinct commands per task, with a count of the
rest. Next come the whole failed tasks, then the other missing checks.
For example, after fixing a login test you might see

```text
  1. graft e2e --rerun 'wrong code keeps status'
  2. graft e2e
  3. graft web-unit
```

If the first command passes on the current whole tree and its report
shows that exactly the selected tests ran, the next report says
`passed alone` and asks for the whole task. Only that task can prove
its check. A test that now skips gets a `was failing, now skipped` line.

Use `graft e2e --rerun` to run the first five selections one at a time.
Supply the exact name printed by `verify` to run just one. When packages
share a test name, use the printed `package::name`. The command names
the failed task even when `rerun.task` points to a dedicated runner.
That runner must record runs through `verify.full` or `cache` with `tests`.
Use the same test reporter so graft can match the result.

Set `rerun.args` to the arguments the runner receives at `{args}`.
Use `{package}` for a Go package or a Jest or Playwright file. Put the
selector flag in the template itself. It takes exactly `{test_re}`, the escaped test name. Go uses `-run` or
`-test.run`, Playwright uses `--grep` or `-g`, and Jest uses `-t` or
`--testNamePattern`. These flags interpret regular expressions, so a raw
`{test}` could also select neighbours. Go matches the top-level name.
For Playwright, graft escapes the file path in both the file argument
and `--grep`. The expression matches the file, `describe` titles and test
name joined by spaces, allowing the project prefix and trailing tags
such as `@fast`.

For `tests: go` with `{args}` in a `go test` step, the default arguments are
`-run {test_re} {package}`. Without a template or default, `graft verify`
reports that `rerun` is undeclared and lists the whole task.

For each task definition on this machine, **at most one priority rerun
can select anything other than the requested test**. Graft checks the
reported tests after execution. Extra tests in dependencies or nested
graft commands count too. A different selection, including zero tests,
gets a warning and no `passed alone`. An empty report leaves the original
failure first in `graft verify`.
Each executed step, including preparation, needs a complete report to
keep priority. Go JSON must include a `pass`, `fail` or `skip` event for
every package and test it starts. Jest and Playwright must write a valid
report file for each step. A task cache hit executes no steps.

Graft reserves the definition before admission. Only an exact result
that graft can save and read back restores priority. A failed reservation
uses ordinary placement. A mismatch or a missing record leaves priority
disabled across worktrees until the template or task definition changes.
You can still use `--rerun` with an ordinary ticket.

A project with a task called `verify` keeps its shortcut until it adds
this section. Use `graft run verify` to keep calling the task afterwards.

`stack.tasks` requires both commands. `stack.id` prints the label of the
tree inputs used to build the running stack. `stack.check` exits with
zero only when those inputs match this tree. Checks run before and after
testing. A mismatch permits debugging but leaves no record. Shared test
locks and exclusive rebuilds in `stack.build` take turns in FIFO order
across worktrees. The lock covers the task's own steps after admission
and dependencies. To rebuild first, put `stack-up` in `deps`. Calling
`graft stack-up` inside a test step would wait for its parent and is refused.

## Tasks

Tasks replace Makefile targets. `graft smoke` runs the task `smoke` (a task
cannot take the name of a graft command); `graft help` lists tasks that have
a `desc` or require confirmation, the rest are building blocks.

```yaml
tasks:
  build:
    desc: build the binary
    run:
      - go build -o bin/app ./cmd/app          # argv, no shell
  test:
    desc: all tests
    deps: [build]              # run first, each task at most once per invocation
    test_db: true              # pass the test database DSN (see below)
    heavy: true                # wait while the machine is loaded (user config load), GRAFT_THREADS set
                               # (a task that only waits for another machine: awaits: host-b instead, see below)
    memory_max: 12G            # heavy only: scope memory ceiling; size in binary K/M/G or 1..100% of RAM
    memory_high: 8G            # heavy only: reclaim page cache sooner; at or below memory_max
    remote: false              # heavy: stay here with remote_heavy (true: busy gates can send eligible checks or one process/shell step with no deps)
    tests: go                  # read go test -json: print plain go test output, record every test
    dotenv: [API_KEY!, 'LOG_DIR?']  # only these .env keys reach the steps; KEY? optional, KEY! must not be empty
    dotenv_sets: [db]          # plus the keys of named sets
    env: {LOG_LEVEL: debug, API_URL: 'http://${HOST}:8080'}   # ${KEY}: environment, then .env
    run:
      - go test -json -p {threads} -count=1 {args} ./...   # graft test -- -run TestX; {threads}: user config load.threads
  publish:
    desc: publish projectA
    confirm: sudo              # after deps, confirm with sudo before running this task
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

dotenv_sets:                   # key lists several tasks and services share
  db: [DB_HOST, DB_NAME, 'DB_POOL?']
```

- A task with `run: [['{task}', full, selected, '{args}']]` uses the
  definition of `full` by default. With arguments after `--` graft runs
  `selected` with those arguments instead. Both targets must be ordinary
  tasks. Only `desc` and `usage` may accompany this form. The choice
  precedes admission so each target uses its own queue and placement.
  Aliases cannot be used with `--rerun` or as a `rerun.task` target.
- In a local inline task an argv word `{go_skips}` names a temporary JSON
  file mapping package paths to arrays of skipped Go test and subtest names.
  An empty array means tests ran without skips. A null value marks a
  skipped package or one that completed without test results. The report
  must come from the immediately preceding step of the parent task,
  including output sent back from a host. An intervening inline task
  consumes the report even on a cache hit. Use `-count=1` to avoid cached
  packages. A missing, incomplete or cached report fails the step. The file
  is removed when the step finishes.
- `confirm: sudo` asks for human confirmation after the task's deps and before
  its run, with the same terminal, fingerprint and cache rules as a deploy
  target (see below). A task chain and its deploy share one confirmation.
  A heavy task confirms locally before it can run on a remote host. The same
  script run outside graft does not ask for confirmation. A task with `confirm`
  cannot also have `cache`, nor be reached from a task with `cache` (see Cache):
  a hit skips the task and cache commands run before confirmation.
- `awaits: host-b` marks a task whose heavy work another machine does, over
  `ssh` say, while its steps here wait for it. The value names that machine
  in messages. The task takes no place in this machine's queue, and only the
  CPU its processes took here makes it heavy, not its own time. Runs before
  the field was set do not count. It is refused while its last run here took
  more than `limits.light` of CPU, or two of its last five did; the first run
  is not judged, and says at its end that the next will be refused. `--heavy`
  queues the task whole, and such runs count: after one to four of them that
  pass under the limit it runs without the flag again, and the refusal says
  how many. A run that failed or was interrupted counts only if it was over
  the limit; one whose graft was killed by `SIGKILL` leaves no record. Work
  that belongs here needs `heavy: true` in place of `awaits`.
  `limits.task` and `graft stats` still count the whole time.
  - `graft exec --heavy` and `graft <heavy task>` in a step queue for
    themselves; their CPU here still counts toward the task. A heavy task in
    `deps` or a task step is refused as under any light task.
  - Runs of the task side by side are ordered by when they end, and those
    already started are not refused.
  - `awaits` beside `heavy: true` or `test_db: true` is a config error.
  - A step that starts `docker`, `docker-compose`, `podman` or `nerdctl` on
    this machine is refused at the start, in its own text and in the scripts
    and Makefiles it runs, wherever `ssh` stands beside them; what `ssh` runs
    on the other machine is not. Scripts of other languages are read by their
    words: one of these names refuses the step unless `ssh` stands before it
    in the same statement. Not noticed: a name only the run knows, the
    arguments of a program graft does not know and a nested `graft`.
  - The CPU is that of the steps' processes and their descendants that ended
    before the step did. Containers, `systemd-run` units, servers the step
    only talks to, processes still running when the step ends, in the
    background or detached, and children of one that ignores `SIGCHLD` are
    not in it: keep them out of such a task.
  - Memory and disk load here are not judged.
- A step is a string (split into words, no shell; pipes, `$VAR` and
  redirects are errors), a list (argv as is), `{sh: "..."}`, `{task: name}`,
  `{service: action [name]}` or `{install: paths}` (below). A string with
  `: ` in it is a map to YAML: quote the whole step.
- `{install: paths}` puts built files where programs live: the paths, globs
  among them, are relative to the task's `dir`, and a glob that matches
  nothing is an error. They go to `tools.bin_dir` of the user config, or
  where `go install` puts binaries; `{install: paths, to: dir}` names
  another directory, absolute or starting with `~/`. A file is installed
  only from what is committed: a Go program's build info must say the commit
  being installed and no uncommitted changes, and a file without it needs a
  clean work tree. A Go binary without
  `vcs.revision` built in a linked worktree is refused because `go build`
  does not embed VCS metadata there; install it from the main worktree after
  merging.

  Before an install step, graft runs the full gate. A task with `cache:` in
  its dependency graph that includes an install step does not use that cache;
  it prints `graft: <task>: cache ignored: install always runs the gate`.
  The install task takes one commit, `HEAD` once its module raise is done,
  and runs its gate, its deps, nested tasks and steps in a clean local clone
  of that commit under the temporary directory (its objects are hard links,
  or copies on another file system: about 35 MB and a tenth of a second for
  graft itself). A commit, a merge or an edit made in the main tree meanwhile
  neither stops the install nor gets into it. Graft prints
  `graft: <task>: building HEAD <sha> in a clean clone (what its steps write
  there goes with it)`. Later install tasks of the same run take the same
  clone and commit, even if `HEAD` has moved; only a module raise of their own
  replaces it. Other tasks in the outer task's graph run in the main tree.

  A clone, not a linked worktree: `go build` stamps the revision only where
  `.git` is a directory. The tasks are the clone's `.graft.yaml`; the steps
  run there, `sh` steps with the clone as `PWD`. Files git ignores (generated
  ones, a `bin/tool` built earlier, `.env`, `worktree.copy`) are not in the
  clone: a task that needs them fails naming the clone; commit what it needs
  or make it in a dep. The deps run in the clone without the task cache; its
  heavy tasks go to the `remote_heavy` host as the main tree's do, with the
  clone as `{root}`, and the install step itself runs on this machine. The
  task's `dotenv` keys come from the main tree's `.env`, and `GRAFT_VERSION`
  is the commit's, without `-dirty`. A build without `-trimpath` holds the
  clone's path, so installing the same commit again rewrites the file.

  The gate in the clone compares with the base the main tree's gate would
  take: the branch point, or the highest version tag. It is skipped, with a
  line saying so, when a gate has already passed with the same base, config,
  tools and inputs: while the main tree is clean and at the commit, the pass
  of its `graft gate` or `graft release` and the gate of this run's module
  raise; and for up to 12 hours the pass of an earlier install of the commit,
  so an install repeated after a failed dep does not wait for the gate again.
  A Go
  source or an `ignored_sources` file that git ignores in the main tree, and
  `--no-cache`, make the gate run. A gate that leaves files git ignores in the
  clone, which the build may need, or in the worktree of the raise does not
  count for a later one.

  Some installs run in the main tree, and graft says so with the reason:
  `graft: <task>: installs from the main tree, not from a clean clone: …`.
  These are an install that runs `graft release` in its steps or deps, one
  with a step that starts an install task by a `graft` command of its own, and
  one from a clean tree whose plain clone would not build what it builds:
  submodules or LFS files at `HEAD`, a shallow repository, a sparse checkout,
  a local Go replace outside the repository, a linked worktree. There a
  commit or an edit made after the gate refuses the install with `install:
  the tree changed after the gate`. With uncommitted changes such a tree, or
  one whose `.graft.yaml` has them, is refused before the gate.

  Two installs into one directory replace files one at a time. An install that
  ends after a later commit has been installed there leaves its files, here
  and on the `install.hosts`, says `graft: install: <name> <revision> not
  installed: <path> has the later commit <revision>`, does not run the steps
  after it, nor those of the install task around it, and succeeds. The same
  is checked before each step that follows an install step. When the later
  commit is in only some of the binaries, those of the steps not run
  included, or one of their files is missing, the install fails and asks to
  be run again. What a step before the first install step has put in place
  stays. A task cut short this way is recorded neither as passed nor as
  failed. To install
  an older commit on purpose, check it out and run the install: while `HEAD`
  is the commit being installed, it replaces a later one.

  A graft killed with its clone (SIGKILL, or SIGTERM in `graft deploy`,
  which does not catch it) leaves it behind; the clone's lock file is held
  by graft, by the reaper of each step and by the client of a step on the
  `remote_heavy` host (an inherited descriptor the command and its daemons do
  not get), and the next clone removes it once none of them lives.

  Each file is replaced atomically, but a set of two or more files is not
  replaced as one: a deploy whose step starts while install is writing may
  run the new copy of one file and the old copy of another.

  The copy is atomic, and executable when the source is, when it starts with
  `#!` or when no `to` is named; a file that is none of these, like a systemd
  unit sent to a `to` directory, keeps the source's mode, at most 0644. A
  running program keeps its old file, an identical file whose executable bit
  is right is left alone (a symlink there, say to the build output, is
  replaced with a file), and each file prints `graft: install: <name> <revision> ->
  <path>`. After a successful `graft commit`, `graft release` or `graft merge`, graft warns
  if an installed Go binary is behind the configured trunk by commits that
  change its Go package inputs; run `graft <task>` to update it. The count
  includes non-test Go files and embedded files in the installed package's
  dependency graph, plus that package module's `go.mod` and `go.sum`; docs,
  tests and unrelated packages are ignored. If package inspection fails or
  times out, the warning marks its filtered count as approximate. With `install.hosts` in the
  user config, the same file is sent by
  `rsync` to each host at that absolute path, creating its directory, once
  every file is installed here; before the first write, install waits for other
  `graft deploy` processes on this machine, naming their project and target and
  reporting elapsed wait every `lock.timeout`. An install step running inside that
  same deploy does not wait for itself, nor for a deploy that started after it
  (or after the deploy it runs in), so two deploys installing at once do not
  wait for each other: the later one waits. Nor does it wait for a top-level
  deploy (one not started inside another deploy) while that deploy's own
  process asks a person, by its target's `confirm: sudo`, for the password or
  a finger: its deps are done and its script has not started. One line,
  `graft: install: not waiting for deploy: project … target …: it waits for a
  person to confirm it`, names it, and install goes on, so a deploy left at
  the prompt overnight holds no installs on the machine. Once confirmed, that
  deploy runs no step until an install that began meanwhile has renamed every
  file it replaces and finished copying them to the `install.hosts`, failed
  or not (`graft: confirmed; waiting for install to finish replacing …`);
  from then on install waits for it as for any running deploy. A task's
  `confirm: sudo`, in the deps or in a graft the script runs, and the
  confirmation of a deploy nested in another mark nothing: the deploy may run
  other steps meanwhile, so install waits for it as for any running deploy.
  The deps run before the confirmation, so they may run the old binaries and
  the steps after it the new ones; a step after it never starts between an
  install's check and its last copy. A deploy started by an older graft marks
  no confirmation and is waited for. An unreachable host gets a warning
  naming the host and files it missed, and the task continues. A host that
  fails is not tried for the rest of the files. Successful host copies are
  recorded by host and absolute path in
  `<user cache dir>/graft/hosts.json` for the glint check placement rule. A task with an install step is
  never cached. The usual install
  of a project's program:

  ```yaml
  tasks:
    build:
      run: [[go, build, -o, bin/tool, ./cmd/tool]]
    install:
      desc: install bin/tool into ~/bin
      deps: [build]
      run: [{install: bin/tool}]
  ```

  Steps a project needs around it (a check that nothing runs the old
  program, a config file) stay `sh` steps of the same task.
- `{args}` receives the arguments after `--` verbatim: as separate words
  when it is a whole argv word, as the one argument inside a word, and
  shell-quoted in `sh` steps. `${KEY}` is expanded in the configured words
  only, never in what the user passed. A task without `{args}` refuses
  arguments; `graft help` shows which tasks take them. Inside `[...]`,
  quote it: `'{args}'`, `'--run={args}'`. Unquoted, YAML reads `{args}` as a
  map and cannot parse `--run={args}`; graft says so.
- Steps get graft's environment without git's hook variables, without
  `PWD` (the caller's directory, which the go command would hash into the
  key of a test that calls `os.Getwd`: the same code called from elsewhere
  would miss the test cache; a shell sets its own), and without
  the `.env` file: only the keys listed in `dotenv` and `dotenv_sets`, the
  `env` values, the test database DSN and `GRAFT_VERSION` are added.
  `testinputs` reads every variable they inherit, `GOFLAGS` as-is, except
  the per-run ones graft sets anew and the few that tell sessions apart
  (`INVOCATION_ID`, `CLAUDE_PID`, `WORKER_JOB` and the like), and reads git's,
  ssh's and go's variables (`EMAIL`, `SSH_AUTH_SOCK`,
  `GIT_CEILING_DIRECTORIES`, …) even when unset, so their change misses the
  test cache.
  `GRAFT_VERSION` is `graft version --describe`; before the first commit
  there is none. During the commit gate for `graft merge` or `graft release`,
  `GRAFT_COMMIT_MESSAGE_FILE` names a file with the message being checked
  (the final text, work item key included), for checks that hold
  the message to what the change does; it is removed after the checks. Argv
  words see all of them as `${KEY}`.
- Each work tree gets a golangci-lint cache of its own:
  `GOLANGCI_LINT_CACHE` is set to a directory under the user cache
  (`~/.cache/graft/golangci-lint/<hash of the tree's path>`) unless the
  environment or the task's `env` sets it. golangci-lint keys a package's
  results by content but keeps the paths of the tree that produced them, so a
  shared cache hands one worktree another's findings and reads their
  `//nolint` there: once that tree is changed or removed, suppressed findings
  fail the lint ([golangci-lint#6695](https://github.com/golangci/golangci-lint/issues/6695)).
  A new worktree's first lint runs cold; where the directory cannot be made,
  graft says so once and the steps share golangci-lint's own cache. A value
  graft set itself, inherited by a graft in another work tree, is replaced.
  `graft worktree clean --apply` removes the caches of work trees that are
  gone.
- `go build`, `go install`, `go run` and `go test`, as a step's argv or a
  `graft exec` command, get `-trimpath` after the subcommand unless their
  flags or `GOFLAGS` name it already, `-trimpath=false` included; `GOFLAGS`
  is resolved with `go env` in the step's directory and environment, including
  settings from `go env -w` and the Go toolchain's `go.env` file. The fields are
  split with Go's quoted field rules, so a quoted `"-trimpath=false"` counts
  too. Without `-trimpath`, the go command keys each package of the module by
  its directory, and every
  worktree of a repository fills the build cache with its own copy of what
  the others built. A test that finds files through `runtime.Caller` gets a
  path from the module root under it, not one on disk: take paths from the
  working directory, the package's own, instead; a step that cannot
  sets `GOFLAGS: -trimpath=false`. Under `-trimpath` a program or test takes
  `runtime.GOROOT()` from its environment only, so `go run` and `go test`
  given it get `GOROOT` from `go env GOROOT`, run in the step's directory,
  unless their environment sets it: `go/importer` and `go/build` find the
  standard library through it. On the host of `remote_heavy`, which does
  not get this machine's environment, `go run` and `go test` go without
  `-trimpath`. A binary `go build` or `go install` made
  reports no `GOROOT` where it runs unless the environment sets it.
  The gate's built-in `go vet ./...` run on this machine gets `-trimpath`
  by the same rule, using `GOFLAGS` resolved by `go env` for its environment.
  Under
  `-trimpath` vet can replay what another worktree of the revision cached,
  with that tree's paths (`../other/pkg/p.go`), so graft holds the output of
  that run, its own lines too, and its stats record: when vet exits non-zero
  by itself or prints anything, graft says `graft: go vet reported; rerun
  without -trimpath for this tree's paths` and runs it again without
  `-trimpath` on the same machine; the step, its output, exit, reason and
  the record of `graft stats` and `--failures`, is that run, its CPU and
  time both runs'; either run not starting is the step's failure, recorded
  with the cost of what ran. A clean vet prints nothing and is not run
  again; nor is one cancelled, stopped by a signal or not started, or one
  during which the kernel killed processes of the heavy scope, which fails
  the step: the held output is then shown. Vet sent to the host of
  `remote_heavy` goes without `-trimpath`: the host's `GOFLAGS` and the paths a rerun there shows are
  not known here. `go fix` goes without, and `GOFLAGS` is left alone for
  project steps that run `go vet` or `go fix` and for the commands steps
  start themselves: `go fix` under `-trimpath` rewrites the files of the
  worktree whose cached result it replays.
- Before the first step, deps included, graft fits the arguments into the
  steps and checks every required key and `${KEY}` the task and all its deps
  need, listing everything missing at once. An optional `KEY?` set nowhere is
  left out; a `KEY!` set but empty is an error. Inside `[...]` it must be quoted:
  YAML does not take `KEY?` unquoted in a flow list.
- Locks are named read/write locks shared by all worktrees of the
  repository; a task inside a task under the same lock reuses it, and asking
  for write inside read is an error. Unknown deps and cycles are config
  errors.
- `tests: go` reads the steps' stdout as a `go test -json` stream; the step
  passes `-json` itself, graft adds nothing to the command. The terminal
  shows what plain `go test` would: package lines, build errors, benchmark
  results and the output of failing tests; with `-v` in the command, every
  line. A testdb long wait notice marked `[testdb-wait]` appears as soon as
  the running test writes it. Lines that are not events pass through. Unlike
  plain `go test`, it names the skipped tests, subtests included, under their package line
  with the message of their t.Skip as the reason, not earlier logs nor the
  stderr of parallel tests go test hands them (`skipped 2 tests in m/a:`, then
  `    TestCorpus: a_test.go:9: no corpus`), a cached package's too, and
  counts them all in a last line (`skipped 3 tests in 2 packages`): a test
  skipped for want of a file or a service looks green otherwise. Every package run is
  recorded in the tests file (see below). A step with `go test` in it that
  prints no events gets a warning: `-json` is missing. Packages after `--`
  replace the ones a `go test … {args} ./...` step names itself, with a line
  saying so: `graft test -- -run TestX ./cmd/x` tests `./cmd/x` alone, while
  flags alone keep `./...`. For `-run`, each top-level regexp alternative in
  a direct argv `go test` step must match a test that emitted a `run` event;
  unmatched alternatives fail the step and name the tests no package ran, but
  only when the process exited successfully, no package failed, and the
  stream had events. The check accepts simple regexp values using letters,
  digits, `_`, `-`, and regexp operators; shell steps, wrappers, values with
  character classes, escapes, spaces, or non-printable characters are not
  checked. Nor is a command line with a word the check does not know: every
  word after `go test` must be a package path (`.`, `./…`, `../…`, or one
  with a slash) or one of `-run -skip -count -p -timeout -tags -parallel -cpu
  -shuffle -coverprofile -covermode -coverpkg -vet -mod -ldflags -gcflags`
  with its value, or the switches `-json -short -race -v -failfast -trimpath
  -cover` (on), the package paths one run of words and `-count` at least 1;
  so `-args`, `--`, `-v=false`, `-count=0`, `-n`, `-list`,
  `-bench`, `-fuzz` and a path after flags that follow the packages (an
  argument of the test binary) leave the step unchecked. The flags of
  `GOFLAGS` (as `go env GOFLAGS` gives them, `go env -w` included) count as
  words before the command's own, so `GOFLAGS=-bench=.` leaves it
  unchecked too, as does a field of it without `=`. A test `-skip` takes emits
  no run event, so a name only it matches fails the step like a mistyped one,
  and the line names the step's `-skip`. On the `remote_heavy` host the check
  reads the `GOFLAGS` the step is sent with, not the host's own.
  Alternatives matching the empty string, such as `^$`, are not checked
  either.
- `cache: tree` skips a task that already passed on the same inputs, its
  deps and inner tasks with it: `graft: lint: passed on this tree
  2026-10-16 10:12, skipped`. For tasks outside `verify.full`, the key
  covers the work tree by content (every
  file `git add -A` would commit; a rebase or a commit of the same changes
  keeps it), less `cache_exclude` and the version file graft commit bumps;
  a sync file the tree holds counts with every version field it keeps
  masked (a bump alone keeps the key, a change beside the version does not;
  a sync file whose version key is missing runs the task without the cache);
  the definition of the task, its deps and inner tasks, `graft <task>` in a
  step too; the values their
  `env` and `.env` keys take; the arguments; the
  platform; and, in the gate, the commit message when one of them names
  `GRAFT_COMMIT_MESSAGE_FILE` and the change base when one names
  `GRAFT_GATE_BASE`: a script that reads the base must be told of in
  `cache.env`, or a pass against another base skips it. A new graft keeps the
  passes, unless it changes how a task runs. `GRAFT_VERSION` is left out: it
  changes with every commit. What else the result depends on goes in a map:

  ```yaml
  lint:
    cache:
      paths: ['**/*.go', .golangci.yml]    # work tree files this task reads
      env: [GOFLAGS]                       # values of these variables; GOFLAGS less its -p
      files: ['~/.config/linter.yaml']     # content of files outside the tree or ignored
      commands: [[go, version], [docker, image, inspect, -f, '{{.Id}}', 'postgres:18']]   # their stdout
    run: [golangci-lint run]
  ```

  `paths` narrows the work tree files in the key to the union of this task's
  paths and the paths of its deps and inner tasks. Every dep and inner task
  must declare `cache.paths`; otherwise graft cannot narrow the key for its
  input, which may depend on the whole tree. Include every file the check reads
  outside those paths, such as source files, includes or a linter config in the
  tree, or a change to that file will not rerun the task.

  Outside the [run records](#checking-tasks-and-run-records) above,
  only passes are kept, under `<user cache dir>/graft/passed`, for 30 days,
  shared by every worktree and clone of the machine: one that holds the same
  content skips what another one passed. A pass is not kept when the tree
  or an input changed while the task ran. A command of `commands` that fails
  runs the task, and so does one that may not start in a sandbox (docker
  under no_new_privs, see the test database), which graft does not start.
  `--no-cache` on `graft <task>`, `graft commit` and `graft deploy`, or
  `GRAFT_NO_CACHE=1`, runs everything. A skip is recorded
  in the stats (see below) with what the passed run cost.

  Cache only checks that change nothing outside the work tree. A task that
  runs `graft deploy`, `release`, `commit`, `git push`, `docker push`, acts
  on services or has `confirm` (a hit would skip the confirmed run), itself,
  through its deps and inner tasks or through a `graft <task>` or `graft run
  <task>` command (inside `graft exec` too), is refused; a command that only
  names such a task as an argument (`echo graft push`) is refused as well; what
  graft cannot see (a script that deploys) is the author's to keep out. A
  check whose result depends on something outside the tree that the key
  does not cover (a database state, a remote service) must name it in
  `env`, `files` or `commands`, or go without cache.
- `tests: jest` and `tests: playwright` read the JSON report the runner
  writes to the file named in `GRAFT_TEST_REPORT` (also `${GRAFT_TEST_REPORT}`
  in argv and task `env` values); the terminal shows the runner's own output.
  A test file is a package; a jest test is its full name, a playwright one
  `[project] describe › title` with the time of all its attempts. A test a
  retry passed within the run is recorded as `flaky`. Playwright errors with
  a file location fail that file's package; errors without a file location,
  such as configuration errors, fail the `.` package. Each step of a task
  configured with Jest or Playwright gets its own report path, task `env`
  included. A step that names the runner but writes no report gets a
  warning. The report of a jest step that ran on the `remote_heavy` host
  comes back from there (see `remote_heavy`).

  ```yaml
  jest-unit:
    tests: jest
    run: [[npx, jest, --json, '--outputFile=${GRAFT_TEST_REPORT}']]
  e2e:
    tests: playwright
    run: [[env, 'PLAYWRIGHT_JSON_OUTPUT_FILE=${GRAFT_TEST_REPORT}', npx, playwright, test, '--reporter=dot,json']]
  ```

### Resource stats

Every process a step starts (task steps, the gate, a deploy's deps and the
deploy script) is recorded when it ends: one JSON line in
`<user cache dir>/graft/stats.jsonl` (`$XDG_CACHE_HOME/graft` where set, else
`~/.cache/graft`), shared by every project and every graft on the machine.
A task gets a line of its own when it ends, covering everything it ran,
deps and inner tasks included.

Every graft invocation also writes a `kind: command` row, including
built-ins such as `stats` and `leaks`. Its `command`, optional `task`, own
`wall_s`, `user_s` and `sys_s` fields identify the invocation; its `top` is
the command and its subcommand only (`commit`, `deploy check`), and `parent`
names the graft that started it, as on other rows. Task histories are
recorded from task rows at every nesting level; interrupted tasks and the
`exec` and `gate` pseudo-tasks do not contribute. Host runs retain their own
time and record zero CPU.

A `graft exec` command has a class and a form. The class is its program and
the first word after it when that word is a subcommand, not a flag or a path:
`go test`, `npm run`, `glint check`; `go -C dir test` is `go test`. The form
is the class plus the arguments that are not flags (packages, paths, spec
files), the names of test-selecting flags (`-run`, `--grep`, `-t`,
`--testNamePattern`, `-k`, `-g`) and, for `go`, of the flags that change the
kind of run (`-bench`, `-fuzz`, `-c`, `-list`, `-skip`), all without their
values: `go test -run Foo ./api` and `go test -run Bar ./api` share the form
`go test -run ./api`, while `go test ./...`, `go test -bench . ./api` and
`npm run lint` versus `npm run test:e2e` are forms of their own. Other flags
stay out of the form, and so does the value after a flag known to take one
(for `go`: every flag of `go help testflag` and `go help build` that takes a
value), so `-fuzztime 30s` and `-fuzztime=30s` give one form; after an
unknown flag the next word counts as an argument. Prefixes that only start
the command (`env`, variable assignments, `exec`, `timeout`, `nice`,
`ionice`, `time`, `command`, `stdbuf`, `nohup`) and launchers such as `npx`
are taken off. For `sh -c` and
`bash -c` the script is split at `;`, `&&`, `||`, `|` and newlines,
redirections are dropped, segments that only set up the shell (`cd`, `set`,
`unset`, `export`, `true`, `:`, assignments) are skipped, and the first
remaining segment gives the class and the form; a script without one is `sh`.

The rolling fourteen-day samples live in small JSONL files under
`<user cache dir>/graft/heavy-history/{task,exec}/`, named by a hash of the
repository and task, or of the repository, exec class and form. Worktrees of
one repository share task history: for synthetic repository `repoA`, tasks
`build` and `test` have separate histories, and `go test ./x` has its own
exec history. Each file holds JSON lines with the run's time, own seconds, CPU
seconds, and whether the run was on a remote host. A write drops rows older
than 14 days. Once a day a write also removes history files untouched for 14
days and temporary files left for more than a day; the file `.pruned` in
`heavy-history` holds the time of that sweep.

`limits.light` is the user's machine-wide threshold, defaulting to `10s`.
Setting it in a project's `.graft.yaml` is a config error, since a project
that raised it would take its own tasks out of the machine's queue.
`graft stats` reports a task by the rule its runs are admitted by. An
unmarked task is over the limit when, over at least five runs, its p90 own
time or p90 CPU is above the limit or three of its last five runs were; runs
on the `remote_heavy` host count here by their own time, with no CPU. A
marked task is under 80% of the limit when at least five runs on this machine
have both p90 below it and fewer than three of the last five runs anywhere
were over the limit: host runs have no CPU and a short own time, so they
would pull a task toward light. The task's config comes from the newest
worktree of its repository that still has a readable `.graft.yaml`; tasks with
five runs and no such worktree are counted on one line under the table. Each
line names the task and its repository, and what graft now does with the task:

```text
graft: unmarked over 10s: test in projectA takes 12.4s by p90 own time (11.8s CPU, 5 runs); refused without --heavy; mark it heavy: true (user config limits.light)
graft: marked under 8s: build in projectA takes 5.1s by p90 own time (4.8s CPU, 5 runs); runs without the queue; heavy: true can go
graft: awaits host-b: suite in projectA takes 1204.3s by p90 own time; its last run took 1.9s CPU on this machine (41 runs with awaits); runs without the queue
graft: 2 task(s) skipped: no readable .graft.yaml
```

A task with `awaits` (see Tasks) is always listed, and judged by its CPU alone.

A refusal of heavy work without `--heavy` exits 75, so a caller tells it from
the command's own failure and can repeat the run with `--heavy`. A light task also exits 75 when a failed step contains a refusal from a nested graft,
including with `keep_going`. A step’s own exit 75 remains an ordinary failure;
likewise, a light `graft exec` maps its command's own 75 to 1, while a heavy
one passes it through. The mapping holds wherever a light exec runs, inside a heavy exec or an admitted step too: only a nested graft's refusal marker makes a light run exit 75. The marker is a file under `TMPDIR`: where graft cannot create it, it warns once (`refusal marker unavailable`) and a nested refusal then exits 1 as an ordinary failure. A nested refusal may follow other work in the run, so
repeat with `--heavy` only when repeating the command is safe, as for checks.

A light task or `graft exec` command that runs beyond the limit says so at
its end, whether it failed or not, naming an exec command by its class. A
graft that runs under a deploy, inside heavy work this machine admitted,
under `graft exec --heavy`, inside the gate or in a step of heavy work on the
`remote_heavy` host prints no such line: nothing there will need `--heavy`.
`graft exec -- graft build` prints one line, the nested graft's, which names
the task.

```text
graft: light over the limit: build took 12.0s without waits, above 10s (user config limits.light); if this goes on, its next runs need --heavy; mark it heavy: true or split it
graft: light over the limit: exec go test took 14.2s without waits, above 10s (user config limits.light); if this goes on, its next runs need --heavy; run it as graft exec --heavy -- …
graft: suite awaits host-b, but took 14.2s of CPU on this machine, above 10s (user config limits.light); its next run will be refused without --heavy; move that work off this machine, or mark it heavy: true in place of awaits
```

Light gate history and deepen price windows read closed rotated files through
a derived index in `<user cache dir>/graft/gate-index` (override with
`GRAFT_GATE_INDEX_DIR`). The directory must be private (`0700`). Rotation
builds an index for the file it closes; a missing index is read through the
regular journal path during the decision, then at most one missing index is
rebuilt after the decision. The active `stats.jsonl` file is always read
directly. Its key uses the source path, inode, size, modification time, and
hashes of the first and last 4 KiB. Graft only appends to the journal; an edit
in the middle of a closed file with its size and modification time restored is
not detected. Cleanup may remove stale temporary files matching its
`os.CreateTemp` name pattern inside the private index directory.
Because that directory is private, cleanup may remove another file that matches
the same temporary-name pattern.

A panic of graft itself goes to `crash.log` in the same directory as well as
to stderr, so a caller that keeps only the tail of graft's output still has
its text; a panic of graft's main goroutine comes after a line with the time,
graft's version, pid and command line. A
`crash.log` that cannot be opened is said on stderr and graft runs on.

```json
{"time":"2026-01-05T10:00:03.1+01:00","kind":"step","project":"/workspace/projectA","profile":"projectA:lint","task":"lint","top":"commit","step":"shellcheck scripts/*.sh","wall_s":41.2,"user_s":38.9,"sys_s":2.4,"max_rss_mb":9123.4,"tree_mem_mb":11840.2,"read_mb":12.5,"write_mb":310.2,"peak_write_mbs":96.4,"load_start":4.12,"load_max":9.8,"exit":0}
{"time":"2026-01-05T10:00:03.1+01:00","kind":"task","project":"/workspace/projectA","profile":"projectA:lint","task":"lint","top":"commit","steps":2,"wall_s":44,"user_s":40.1,"sys_s":2.6,"max_rss_mb":9123.4,"tree_mem_mb":11840.2,"read_mb":12.6,"write_mb":310.4,"peak_write_mbs":96.4,"load_start":3.9,"load_max":9.8,"exit":0}
```

- `profile` is the kind of run, for telling what a run of the same kind
  cost before: `<repository>:<task>`, the repository named by the folder of
  its main work tree, so every worktree of it shares the profile, and for
  a `graft exec` `<repository>:exec:<program>`, the program its command
  starts with. Outside a repository, the folder graft ran in names it.
- `top` is the graft command the task ran under (`commit`, `amend`, `gate`,
  `hook`, `deploy`, `start`), or the outermost task for `graft <task>`. A
  deploy is recorded as task `deploy <target>`: its deps, the `sudo`
  confirmation (a wait) and the script, which is its step.
- `in`, on a task line, is the task or deploy it ran in, as a dep or a
  step, in the same graft; absent for the outermost.
- `run` names the graft process that wrote the line, `parent` the graft
  that started it: graft passes its run to every process it starts in
  `GRAFT_RUN_ID`, so a `graft <task>` in a step or a deploy script records
  the outer graft as its parent. Lines of a graft started by no graft have
  no `parent`.
- `wait_s`, on a task line, is the part of `wall_s` the task and the tasks
  it ran waited before their steps: for the load in the queue of heavy
  tasks, their locks and sudo confirmations, and preliminary machine load
  and remote host checks that take at least one second. A step
  `remote_heavy`'s host ran has the host's admission wait (`wait_why.host`,
  see remote_heavy) on its own
  line too, and its tasks add it; it counts no more than the step's
  `wall_s`. Absent when nothing waited.
  Waits of nested grafts are included in the enclosing task's `wait_s` and
  `wait_why`, and in its step's line, with overlapping waits counted once:
  graft passes every step a file in `GRAFT_CHILD_WAITS` where a graft it
  starts reports its wait spans.
- `wait_why` splits `wait_s` by what was waited for, in seconds: `queue`
  (behind other heavy tasks), `load`, `io`, `writeback`, `swap` (each over its limit;
  the time between two readings goes to what the first found), `quiet` (the
  quiet mode of akit's busy), `settle` (waiting for the admission interval
  or filling the runnable window), `output` (out of the queue until
  somebody reads the task's own messages), a
  measure graft does not know yet by its own name, `lock` (a task lock) and
  `host` (the heavy queue on `remote_heavy`'s host), `sudo` (a deploy's
  confirmation), `deploy` (another active deployment blocking install),
  `install` (after a confirmation inside a deploy, an install already
  replacing files),
  `load-check` (the preliminary machine check) and `host-check` (the remote
  host availability check); these checks are counted only when each takes at
  least one second. Absent when nothing waited.
- `pre_queue_s`, on a gate task line, is the time from the gate's start until it first asks to join the load queue (the short wait for the queue guard inside joining is not included), minus waits in that interval already counted in `wait_s` and `wait_why` (including `load-check`, `host-check` and `prequeue turn`). It does not add to those wait fields. Written as 0 when every second of that interval is already a counted wait; absent when the gate never reaches a load queue.
- `pre_queue_skip`, on a gate task line, gives the short reason the go fix check was skipped before the queue: `busy: io`, `busy: writeback`, `busy: swap`, `busy: quiet`, `turn`, `timeout` or `error`. Absent when the check was not skipped.
- `core_s`, `forecast_core_s` and `forecast_by`, on the line of a task admitted
  with `load.order: cost`, are what it took in core seconds, what the queue
  expected, and by what: `step`, `profile` or `none`. An interrupted run has no
  `core_s`. The admission's line in `admissions.jsonl` has the forecast too, and
  `delay_s`, how far behind its arrival it put the ticket.
- `waited_behind`, on a task line that waited for a queue or lock, names the
  command and task ahead of it (for example `graft build (starting a heavy
  task)`). Queue time overlapping quiet mode is counted as `quiet`, not
  `queue`.
- `host`, on the lines of a task run on the host of `remote_heavy` and of
  its steps, names that host; absent for this machine. Their CPU time,
  memory and disk IO are those of the command that sent the step there, not
  of the work. `graft stats` says so when its report includes records with
  a host.
- `heavy`, on a step line, says the step ran on the same machine as its
  nearest heavy task. Absent when the step ran elsewhere or has no heavy
  task above it.
- `builtin`, on a step line, marks work done in graft's own process; its
  light split gate estimate uses the enclosing graft task's cost.
- `here`, on the line of a heavy task that had a `remote_heavy` host and
  ran on this machine, is why: the reason its `heavy, on this machine:`
  line gave (`this machine would not make it wait` for `when: busy` on a
  calm machine among them), the broken path, or, where graft says nothing,
  `inside an admitted heavy task, which waits for the machine`. A gate is placed by
  step only for the user's `remote_heavy` (under `when: busy` only when busy); the line of a
  gate with a host says how it went: `in a gate split by step, each step
  placed for itself` (also on the lines of its heavy tasks), or why it ran
  here whole: `GRAFT_HEAVY=local (--local)` when this graft got `--local`,
  `GRAFT_HEAVY=local (from graft <run>)` when `GRAFT_HEAVY_BY` names a
  parent graft run, and `GRAFT_HEAVY=local (from the caller)` when that
  marker is absent. A caller that replaces `GRAFT_HEAVY` must clear a stale
  `GRAFT_HEAVY_BY` as well;
  also `inside an admitted heavy task, …`,
  `this machine would not make it wait`, `<host> did not answer (…)`, `no
  step of the gate may go to the host`, `each step of the gate that may go
  to the host is cheaper here or being tried here`, `the project's remote_heavy places the gate's heavy tasks,
  not its steps`. Absent for a task the host ran and without a host. On a
  step line, a heavy task that stayed here gives its `here` to each step;
  a gate step's own placement reason takes priority; a step of a gate that
  did not split and ran here without one takes the gate's. A heavy task sent to
  the host gives no `here` to its steps. In a busy gate, each step records
  its own local reason, including why a step of a multi-step `remote: true`
  task stays here. Built-in checks and steps of tasks without `remote: true`
  record their reasons without printing a line for each one. Eligible steps
  kept here after a fresh local price say `cheaper here: …`; a step without
  a fresh local price, when the host has a known fee, is tried here and says
  `price probe here: …`. A broken host path says
  `<host> path broken: …` on the fallback step and later eligible steps.
- Old task records with `reserve_cores`, `reserve_s` or `reserve_end` remain
  readable. Only those historical tasks contribute to the reserve summary.
- `step` is the step as written in `.graft.yaml`, on one line, cut to 200
  characters. `exit` is -1 when there is no exit status: killed by a signal,
  or a task that failed outside its processes.
- `worker_job` is the worker job identity attached to every stats record. A
  graft-specific `GRAFT_WORKER_JOB` takes precedence over the host's
  `WORKER_JOB`; absent when the selected value is empty. Remote steps pass
  this identity to graft processes on the host, including nested grafts.
- `max_rss_mb` is the peak memory of **one** process: the step's own or that
  of a descendant it waited for, whichever is largest (`ru_maxrss` of
  `wait4`). It is not the sum over the process tree: eight linters in
  parallel at 1 GB each show 1 GB. Processes that are never waited for
  (daemons, detached children) are not counted, in memory or in CPU time.
- `tree_mem_mb` is the peak of the memory the whole process tree held at
  once: the step's process and every descendant, summed, so four test
  binaries of 1 GB running side by side show 4 GB. graft reads it from
  `/proc` every 200 ms for the step's first 10 seconds and every second
  after them: per process `RssAnon` plus
  `RssShmem` of `/proc/<pid>/status`, the memory that is not backed by
  files. Binaries, libraries and page cache are left out: processes share
  them and the kernel takes them back under pressure. A process that lives
  less than the interval may be missed; shared memory two processes map is
  counted in each. Processes that leave the tree (daemons, containers
  started through a docker daemon) are not counted. A task line has its
  largest step's. For a step on another host it is the memory of its client
  here, read every 5 seconds. Linux only; elsewhere the field is left out.
- `cgroup_peak_mb` is `memory.peak` for the heavy cgroup scope this graft
  created, in MiB, read as the heavy work ends. It includes memory charged to
  the cgroup such as page cache and tmpfs. It is absent for an inherited
  heavy scope, and when the kernel does not expose `memory.peak`.
- `read_mb` and `write_mb` are what the step and the descendants it waited
  for read from and wrote to the storage (`ru_inblock` and `ru_oublock` of
  `wait4`); a task line has its steps' sum. A write counts when it dirties
  the page, before the kernel writes it out; reads from the page cache and
  writes to tmpfs count nothing. Linux only.
- `peak_write_mbs` is the most the process tree wrote in a second, MB/s:
  graft sums `write_bytes` of `/proc/<pid>/io` over the tree, read
  with `tree_mem_mb`, and takes the fastest growth over a stretch of
  0.9 seconds or more. A parent's `write_bytes` takes in those of the children
  it reaps; what a child gone from the tree was counted for comes off the
  growth of its nearest ancestor still there over the next two readings
  after it is gone.
  What graft may not read (a process under `sudo`, while it is so) is left
  out, and so is that ancestor's growth over the two readings after such a
  process is gone; a step whose tree graft cannot read at all, and a step
  shorter than that stretch, have no peak. Writes after the last reading of a
  step are not counted. A task line has its largest step's. Linux only.
- `load_start` and `load_max` are the machine's 1-minute load average when
  the step or task started and the highest seen while it ran, read every
  second. For a record with `host`, they are sampled on that host
  every 5 seconds through `remote_heavy.load`; without that key the fields are absent. A task
  line with `host` aggregates its host steps' samples, so waits before its
  steps are not included. A task without `host` starts when it is called, so
  its line covers waits before its steps too (admission, lock): the load a
  waiting task was admitted at is its first step's `load_start`. Wall time on a machine
  at load 30 does not compare with wall time at load 5: they tell such runs
  apart. Absent where there is no `/proc/loadavg`.
- `db_cpu_s` and `db_mem_mb`, on the line of a task with `test_db: true`,
  are what PostgreSQL in the test database's container cost, which the
  task's own processes do not show: the CPU time of the container's cgroup
  from the task's first step to its end, and the highest `memory.current`
  read every 200 ms, page cache and tmpfs data included. Bringing the
  container up and `migrate` come before and are not counted. The container
  is shared: tests run at the same time from another worktree or session
  against it count in this task's numbers too. Only when graft runs the
  container (not with a DSN from the environment) and sees its cgroup v2
  from the host: Linux with docker on the host itself, not Docker Desktop.
- A line is one append-mode write, so concurrent grafts never split each
  other's lines. At 20 MB the file moves to `stats.jsonl.1` and the older
  copies one number up (`.2`, `.3`…, the highest the oldest); a copy whose
  last line is more than 15 days old is removed then, so two weekly windows
  can be compared; one that cannot be removed is warned about, and the line
  still written. `graft stats` reads the copies that reach `--since`; from an
  older copy it reads only the first line to report when the log began.
  Reports may use a gzip copy of a rotated file; its edge-hash key is an
  identity heuristic rather than a full content hash, and only reports use it.
- A failure to record is not a failure of the task: graft warns once per run
  and goes on.

A task with `tests:` also writes `tests.jsonl` next to it: one line per
package run, the test binary's time without the build, the top-level tests
as `[name, wall_s, result]`, and the subtests that failed or were skipped.
A fourth field holds a skipped test's reason or the first lines of a failed
test's output; package `reason` holds build output or package-level failure
output when no test failed. Reasons have at most 10 lines, 300 characters per
line and 2000 characters total, with terminal color codes removed. Cached
packages did not run and are left out.

If `remote_heavy`'s `worker pc` truncates the stdout of a `tests: go` step, graft warns and writes no package records for that step because its test statistics may be incomplete. If the step failed, rerun it here with `GRAFT_HEAVY=local` to see failures that may have been in the omitted output.

```json
{"time":"2026-01-05T10:00:03.1+01:00","project":"/workspace/projectA","task":"test","top":"commit","tree":"9f2c...","runner":"go","package":"example.com/a/store","result":"fail","wall_s":2.7,"tests":[["TestSave",2.5,"pass"],["TestLoad",0.1,"fail","load_test.go:18: database unavailable"],["TestTable/empty",0,"fail","want empty result"],["TestTable",0,"fail"]]}
```

- `tree` identifies what the work tree held: HEAD, the changes to tracked
  files and the untracked files that are not ignored. Two runs with the same
  tree ran the same code.
- `runner` is the report the line was read from: `go`, `jest` or
  `playwright`. For jest and playwright a package is a test file; its time
  is the file's run for jest and the sum of its tests for playwright, whose
  files run spread over workers.
- `reason` on a failing package holds up to 10 lines of build output or
  package-level failure output. A failing test's fourth field is its output,
  without Go test framing lines.
- `load_start` and `load_max` are those of the step, as on its stats line.
- `result` is `pass`, `fail`, `skip`, `build-fail` or, for a test a retry
  passed within the run, `flaky`: it counts as failed and passed on its
  tree. A package cut off (a timeout, a killed process) fails with the tests
  that were running.
- A test takes about 45 bytes, so a suite of 2000 tests writes 90 KB a
  run. The file moves to `tests.jsonl.1` at 64 MB, its copies kept as those
  of `stats.jsonl` are: at least 15 days, and 700 runs of such a suite a
  copy.

A failing `step` or `task` line in `stats.jsonl` has a `reason` with up to
10 lines of stderr's tail, or stdout's tail when stderr was empty; for
`tests: go`, `jest` and `playwright`, it uses the parsed failed package or
test reasons (of jest and playwright, from the step's report), falling back to
the tail when there are none. A task line uses the first failing step's reason.
Output sent directly to a terminal is not captured, so its failing step has
no `reason`; this keeps the child connected to the terminal.

`graft stats --refused` lists the raw `git commit`s the pre-commit hook refused
for going past `graft commit` (a branch of `commit.local_branches` is not refused
that way, nor is it listed when its checks fail),
newest first: time, work tree, branch, the Claude Code session
(`CLAUDE_CODE_SESSION_ID`, `-` outside one) and the kind: `refused`, or `bypass`
for a plain commit that skipped the hook, as `git commit --no-verify` does
(seen from `prepare-commit-msg`, which that flag leaves running; a merge, a
rebase and a `commit.local_branches` branch are not one; one given up after
that hook, by an empty message, still shows). Lines are in
`refused-commits.jsonl` next to `stats.jsonl`, one JSON object each, kept like
it. `--since`, `--project` and `--all` work as below.

#### Heavy admission waits

```sh
graft stats --admissions --since 24h
graft stats --admissions --since 24h --pc-admissions pc/admissions.jsonl
graft stats --admissions --since 2026-12-14T12:00:00+01:00 --until 2026-12-15T12:00:00+01:00
```

This read-only report covers the shared queue across all projects. It reads
the journals and their numbered rotations without writing a command record.
It selects terminal decisions in `[since, until)`, including the whole wait
when entry was earlier. Related attempts can lie outside the window. The
default window is seven days.

| Group | Step that took the local ticket |
|---|---|
| A | Host tried. A1 means a first queue timeout and a parallel retry, A2 a first timeout without an observed retry, A3 another host outcome including a local rerun after writes. |
| B | Placement policy to review. B1 covers busy and price decisions, B2 inline Python, B3 Go test patterns classified as paths. |
| C | Local restriction. C1 covers a local override, C2 a gate, C3 the test database, C4 inputs or tools, C5 outputs or actions, C6 other restrictions. |
| U | Unlinked or ambiguous records, including older admissions without keys, or a step with no informative placement reason. |

Indented rows explain their parent. A + B + C + U must equal the admitted
count and durations before rounding. The balance check verifies only these
sums. It cannot detect a ticket assigned to the wrong group. A mismatch
reports the differences.
Withdrawals and refusals are separate. WAIT sums all `waits` reasons,
including QUEUE and QUIET. BEHIND attributes the same queue time to the
admitted heads holding up followers, using recorded intervals clipped at
the previous admission. Quiet time cannot own followers. Gaps and missing
intervals remain unassigned. "Queue without an assigned head" is the wait
for which the report could not identify a head. A head may have been present.

FIFO replay models a single load-queue head. It orders tickets by
`queue_at` and starts each at the later of entry and the preceding simulated
finish. Service sums recorded wait reasons other than queue and quiet.
Recorded quiet intervals pause the head at their original times. If an
earlier ticket already covered part of a pause, the head waits only for
the remainder. Refusals with less than 10 ms of service occupy no head. Other refusals
release it by their deadline. Displacement sums absolute differences
between simulated and recorded admission times. A consistent synthetic
trace gives zero. Real traces may differ because of handover time,
priority changes and backlog before the window. Trace errors count
arrival inversions in decision order and invalid intervals. Missing entry
times are counted separately and skipped. Zero replayed admissions means
there is no measurement.

Caller wait counts overlapping local and PC intervals once **per step**,
including withdrawals. A step completed only on the host is selected by
its final step record. The coordinator timestamps receipt of READY or,
when the payload never started, the worker's final reply. Caller wait uses
that local end time and subtracts the duration measured on the PC. A fixed
offset between the clocks cancels out. Delivery delay shifts the interval
later by an unknown amount. The report makes no correction for this delay.

Supply a local copy of the PC `admissions.jsonl` with `--pc-admissions`
to use the matching terminal decision's duration (`time` minus `queue_at`).
It takes precedence over the worker status duration, which can include
handshake time. The report also reads numbered rotations. PC tickets never
enter the local totals. No files are fetched from the host.

If an attempt lacks reliable endpoints, the report counts the whole step
under "unknown bounds" and excludes it from the union. This includes
ambiguous PC decisions, older records without local receipt times and
successful payloads with no observed READY. Payload completion cannot
locate the end of the queue wait. Zero linked steps means no caller measurement is available.
See [the placement study](docs/admission-pc-share.md#whose-laptop-wait-was-it)
for the groups and the limits of follower attribution.

#### Admission journal fields

A random `step_id` identifies a placement across retries. `attempt` counts
attempts from one in launch order, including the local ticket. For example,
a host timeout, local join and host retry have numbers 1, 2 and 3.
A paused ticket keeps its number on return. The keys link these records
without matching timestamps or process IDs.

- `admissions.jsonl` carries the key on decisions. `queue_at` records first
  entry into the load queue when available. `wait_spans` gives the measured
  intervals with `Start`, `End` and `Why`. The terminal `verdict` distinguishes
  local admission, a host win with withdrawal and refusal.
- In `stats.jsonl` the task key marks its first local ticket, including
  a gate that first queues inside a nested task. The local `step` with the
  same key supplies `here`. If the first local step retries a host attempt
  under a whole gate's admission, it keeps the host's `step_id`, advances
  `attempt` and records the gate's key in `gate_placement`. Both waits
  count toward that one step. Later gate steps cannot change the attribution.
  Each host step records `host` and its attempt key.
  When available, `control` records `ready`, the
  attempted `answer` (GO or CANCEL) and any `write_failed`.
  `worker_status` preserves the validated `reason`, the worker's `error` text
  when it gives one (shown after the reason of a refusal), `stage`, `queue_wait_ms`,
  `started` and `exit`. Optional RFC3339 timestamps `queue_at` and `queue_end`
  give a PC duration. When both are absent, a positive `queue_wait_ms`
  supplies it. `host_wait_end` records the local receipt time used to place
  that duration in `host_waits`. GO alone cannot confirm a start.
- The coordinator passes `GRAFT_PLACEMENT=<step_id>:<attempt>` to the
  worker and in the payload's leading `env` arguments. On the PC the outer
  heavy exec can read this key from its environment or from the staged
  command prefix in `$J/cmd` before the payload starts. A second `env`
  removes the key before running the command and its children. The key
  labels the admission and names the mark of `load.continue`. Missing or
  unsupported metadata leaves the journals unlinked and does not affect
  placement or admission.
- `GRAFT_CONTINUES=<step_id>` after that key names the last step this process
  finished on the host, for `load.continue`. One step carries each name, a
  repeat carries none, and the second `env` removes it too.
- `GRAFT_COST_KEY=<digest>:<profile>` after them names the command of the step
  for `load.order: cost` on the host: there every sent step is the same
  wrapper. The second `env` removes it as well.
- `remote-broken.jsonl` includes the key on the failure record, including
  retries whose launcher failed before a process step could be recorded.

`admissions.jsonl` beside `stats.jsonl` records each heavy-task admission decision. A `wait` line is written on the first busy measure and whenever its measure, reason key or set of running priority names changes; a new measure and reason key pair is immediate, while a return to a pair already recorded in the same wait, such as a wait flapping between load and settle, is written no sooner than one minute after the last `wait` line; repeated polls of the reason last written add no lines. An `admitted` line marks the single admission. A `withdrawn` line records a local wait when the host won admission. Parent cancellation counts as `refused`. A `refused` line records a deadline, priority-budget, measurement, queue or context failure. One process can admit several heavy tasks of the same `kind` under one `run`. Join placement records by `step_id` and `attempt`. Each line has `time`, `run`, `kind`, `verdict`, `measure`, `why`, `waited_s` (from the start of the admission, the queue for the load lock included), `dirty_mb` and `dirty_limit_mb` of the measure the decision used (absent on a decision before the first measure), `blocked` (tasks in D state), `io_some` (PSI io some avg10, percent), and `io_full` (measured full IO pressure, percent). With a disk state source, `io_full` comes from its 5-second window and is recorded even when PSI is unavailable. Without that source, `io_full` is the PSI full-pressure delta over the measurement window. These load fields are omitted when the corresponding measure was not read. It also records `disk_fault` (why the disk state source gave no reading, when it gave none: no source, or its error), and `priority`; `admitted`, `withdrawn` and `refused` lines add `waits` (seconds by why, the queue too) and `behind` (the holder the task queued behind). Tasks that never reach the load gate, as a light gate, have no line. The file rotates like `stats.jsonl`; a write failure warns on stderr and does not stop the task.

`graft stats --admissions` includes the latest admission's runnable mean,
LA1, time since the previous admission and wait in seconds for the selected
window. In older journals `runnable` is an instantaneous reading. Missing
values are displayed as unknown.

`graft stats --failures` lists recent failed steps and task failures that
happened before a step ran, newest first. Each row shows the time, project
tree, task, step, exit code and the complete recorded reason. `--since` sets
the window; `--task` selects a task, `--project` selects a project tree, and
`--all` includes every project. Use `--in <task>` with `--task` to select
failures from runs in that task. A red gate points to this report. When a task
fails with the same first reason as its previous failed run in the same tree,
graft prints how long ago that reason appeared and the consecutive failure
number. Successful runs break the streak. Captured reasons omit graft status
lines and warnings.

A task the cache skipped is a `"kind":"cache-hit"` line with the wall and
CPU time of the run whose pass it reused: the time the skip saved.

A task cache miss is recorded as `"kind":"cache-miss"` when an earlier pass
of that task exists in the same work tree. `cache_changed` lists the parts
that differ from that pass: `tree`, `definition`, `inputs` (environment,
`.env`, arguments and declared cache inputs), or `graft`. The cache stores a
hash of each part alongside the pass; input values themselves are not written
to stats.

`graft stats` reports the current project for the last 7 days, one row per
task, the heaviest in memory first: runs, median and maximum wall time,
when some run waited the median and maximum wait within it (`WAIT MED`,
`WAIT MAX`) and what the runs waited for, the longest first, with its total
(`WAIT WHY`, from `wait_why`), median and total CPU time (user + system,
`CPU MED`, `CPU SUM`) without the tasks run in the task (its deps and inner
tasks, a graft its steps started: they have rows of their own, so the rows
add up to the machine's CPU; `--nested-cpu` counts them in, as the task's
line records them; `--task` breakdowns always do), peak process
tree memory (`TREE MEM`) and single-process memory (`MEM MAX`), and, if any
run recorded it, the largest cgroup peak across runs (`CGROUP PEAK`, `-` on
rows without a value), the share of failed runs, and the wall time the cache
saved (`SAVED`, with the number of skips); a last line sums the skips, wall
and CPU time. When tasks recorded
their test database, `DB CPU` and `DB MEM` follow: its median CPU time and
largest memory. When disk IO fields were recorded, `READ MAX` is the largest
read amount, while `WRITE MED` and `WRITE MAX` are the median and largest
write amounts. They show `-` when a field was not recorded, including on
non-Linux systems and in older stats lines. `--since` and `--until` take days
(`30d`), a duration (`12h`), or an absolute RFC3339 time. Together they
select `[since, until)`; `--until` must be later than `--since`. `--project`
selects another project's root, `--all` every project; `--task <name>` breaks one task down
into its steps, the tasks it ran and the grafts it started: a dep or a
task step is a row `task <name>`, and a step or deploy script that runs
`graft <task>` shows that graft's outermost task as a row `graft <task>`,
their wall time part of the task's own.

`graft stats --by here` sums task `wait_s` by the recorded `here` reason;
`--by profile-task` groups by profile and task. Each row gives total wait in
seconds, the number of runs that waited, and all runs, sorted by total wait.
Records with `parent` appear in `nested (already in parents)`: their wait is
included in the parent graft's task record and is excluded from the groups.
Use `graft stats --all --by repo` to combine copies of each repository into one
row. New records use their absolute shared Git directory, while older records
use live `.git`/`commondir` metadata. For removed copies, Profile matches only
when exactly one known common directory has that repository name; a deleted
graft worktree without Profile uses the repository directory in its worktree
path the same way. Ambiguous matches remain separate as `name (?)`.

Under the table a line `over the limit: <task> takes 1m12s by median without
waits, above 1m0s (user config limits.gate)` shows a task that exceeds its
limit. Project values override
user config, which overrides the built-in defaults (1m for `limits.gate`, 8m for
`limits.task` and 10s for `limits.commit`). `limits.gate` is the limit for `graft gate`; `limits.commit`
applies to `graft commit` and `graft amend`. The line names
the source. Commit and amend times include lock waits and any push. Other
medians exclude waits for load and locks. The 10 farthest over show, with the
rest counted. `--max-load` leaves busy-machine runs out.

When `graft gate`, `graft <task>` or `graft exec` exceeds the outermost task
limit without its waits, graft prints `graft: over the limit: merge took 9m12s
without waits, above 8m0s (user config limits.task)` after it, failed or
not. Inner tasks and deps count in the outermost.

Nothing ends a step for its time. While one runs on, the outermost graft says
every 30 minutes `graft: smoke: go test ./... on pc has not finished in 1h0m0s,
still waiting for it (its waits included)`, the host only for a `remote_heavy`
step. The preparation of `test_db`, the built-in `install`, deploy commands and
services are not steps and are not told of. To see whether a test package hangs,
on the host the line names: `pgrep -af '\.test '`, then `ps -o etime,time -p
PID` tells whether it still uses CPU. `kill -QUIT PID` prints the goroutines of
the package and ends it: that is already stopping it.

`graft stats --tests` reports the tests file instead: the 20 slowest
top-level tests and packages by median wall time, with their runs, maximum
and share of failed runs, the tests that failed in some runs (20 at most and
how many more), ranked by failure count and share, and the 20 most skipped tests (skipped ones are left
out of the timing) with how many runs skipped them, the runs of their
package and the reason of the last skip, and the flaky tests: those that both failed and
passed on the same tree, with how many trees saw that. A test that fails
after a change and passes after the next one is not flaky; runs with `-overlay`
use their own tree fingerprint; the same code
failing and passing is. The flaky tasks follow: a task that failed and then
passed under the same graft, as when a test script run by a task reruns a
failed stage `graft e2e`, is a retry that hides a flake the way a test
runner's retry does; the table counts the runs of the outer graft that did
it and the failed attempts. Two runs by hand are not a rerun, and lines
written before graft 2.19 carry no run to tell. `--since`, `--project`,
`--all` and `--task` select the runs as above.

`--max-load 16`, in both reports, counts only the runs whose `load_max`
stayed below 16; for records with `host`, `load_max` is the host's load
sampled through `remote_heavy.load`, and is absent when that key is unset.
Task load includes waits before steps only for records without `host`; host
records use their completed step samples. Runs with an incomplete load
sample are left out with runs recorded without a load. Pass
a positive value when setting `--max-load`; zero and non-finite values are
usage errors.

For a nightly speed check, `graft stats --value wall-p50 --task build --since 24h`
prints one number of seconds, with at most three decimal places.
The wall values are a run's own time, `wall_s - wait_s`: its wall time without
the wait for the machine. `wall-p95` gives the nearest-rank 95th percentile, and
`wait-p95` gives the
95th percentile of waits. Wall values use successful runs; `wait-p95` without
`--task` uses outer task runs. The default minimum is three runs. Fewer runs
prints no value, explains the count on stderr and exits with code 3; set
`--min-runs` to change the threshold. The project counts the runs of all its trees: the main
checkout and its worktrees; runs nested under a recorded parent from another project are
excluded; `--all` counts every project.

Use `--in <task>` with `--task <name>` to select runs of that task whose
`in` field names the task or deploy that ran it. For example,
`graft stats --task lint --in smoke` reports only `lint` runs in `smoke`;
`--value wall-p50` and `--value wall-p95` use the same selection.
`--in` requires `--task` and cannot be used with `--tests` or `--value wait-p95`; the report keeps the steps, inner tasks and grafts of the selected runs, matched by the graft process that ran them (a process that ran the task in two parents shows the steps of both).

## Services

Long-running local processes started in the background, the native
counterpart of a dev container.

```yaml
services:
  api:
    desc: the API server
    build: build                 # a task run before start
    run: [bin/app, serve]
    dotenv: all                  # the whole .env, or a list of keys
    env: {LOG_FORMAT: json}
    addr: ':${API_PORT}'         # ${KEY} from the environment or .env; start waits until it accepts connections, stop until it is free
    pidfile: tmp/api.pid
    log: tmp/api.log             # appended to, one header line per start
    start_timeout: 30s           # default 30s; readiness report interval, not a failure deadline
    stop: "curl -fsS -X POST http://localhost:8080/stop" # optional shell command
    stop_timeout: 10s            # default 10s to stop gracefully, then signals
    lock: work-tree              # held for writing while starting or stopping
  worker:
    systemd_unit: worker.service # a systemd --user unit: start, stop, status and logs go through
                                 # systemctl and journalctl (daemon-reload first when the unit file
                                 # changed); run, pidfile, log, dotenv, env belong to the unit
    addr: ':9090'                # still waited for, if given
```

`graft start` refuses an address something else already listens on, waits
for the process to listen (without `addr`: to survive a second). `start_timeout`
sets how often it reports that readiness is still pending, including the last
check error; a live process keeps being checked until it listens. The wait fails
if the process exits or its context is canceled. When configured, `stop` runs as a shell
command from the project root with the service environment and `.env` values.
The deadline starts at the stop command launch; time spent delivering the
reaper's start notification consumes `stop_timeout`. The reaper records a
monotonic timestamp immediately before starting the command. If it never
reports a launch, `graft stop` bounds the wait from reaper start by the same
`stop_timeout` and then ends the command, which may already run, as one still
running at the deadline. The stop command and service share that one deadline. A
command still running at the deadline gets SIGTERM through its reaper, which
ends what the command left in its session before `graft stop` goes on; a
command that had already exited 0 and only left processes behind still counts
as done. If the
command fails or the service does not exit before it, `graft stop` sends SIGTERM to the
process group, so wrappers like `go run` do not leave the server behind, then
SIGKILL after `stop_timeout`. Without `stop`, it sends SIGTERM immediately as
before. A pid file whose process is gone, or now runs another program, is
removed. `graft logs`
prints the end of the log file, or `journalctl --user -u` for a unit; with
`-f` it follows until Ctrl-C.

## Test database

```yaml
test_db:
  image: postgres:18-alpine
  container: app-test-pg
  port: 55432                    # published on 127.0.0.1 only
  # socket: true                 # instead of port: a unix socket, no network (Linux)
  database: app_test
  user: app
  password: app                  # a throwaway local database
  settings: [fsync=off, synchronous_commit=off, full_page_writes=off, jit=off]   # the default
  tmpfs: 2g                      # optional: keep the data in RAM (k, m or g; at least 64m)
  migrations: migrations          # optional: a source database per set of migration files
  migrate: [go, run, ./cmd/migrate, up]   # run after up with the DSN in dsn_var
  dsn_var: TEST_DB_DSN           # default; letters, digits and underscores, no digit first
  ready_timeout: 60s             # default; readiness report interval, not a failure deadline
  # remote: false                # every step with this database stays on this machine, graft exec --test-db too: migrate copies data only it has
```

A task with `test_db: true` gets the DSN in `dsn_var`; when its steps go to
the host of a `remote_heavy` with a `test_db` command, that command brings
the container up on the host and graft on the host does the rest of the
below there (see `remote_heavy`). If that variable is
already set (a CI service container) graft uses it, after checking that it
names `database`; a DSN left over from real work never reaches the tests.
Otherwise graft starts the container (creating it if needed), waits for
`pg_isready`, reports every `ready_timeout` while readiness is pending (with
the last check error), and continues while the container is running. The wait
fails if the container stops or disappears, or its context is canceled. It then
runs `migrate` and, when `.env` exists, keeps `dsn_var` there
in step for tests started from an IDE. In `migrate`, `${<dsn_var>}` (say
`${TEST_DB_DSN}`) is the DSN of the database just brought up, whatever `.env`
holds; other `${KEY}` are looked up as usual. A container created with other
settings, another `tmpfs` or listening elsewhere (`port` or `socket`) gets
a warning; `graft testdb recreate` applies the config. `jit=off` is in the default settings since 2.15: a container
made earlier without `settings` warns until it is recreated. graft creates the container with `initdb --no-sync`
(`POSTGRES_INITDB_ARGS`): nothing in the cluster needs to survive a crash, and
a busy disk takes some 8 seconds to sync a fresh one, against 1.5 without.

With `migrations`, every set of migration files gets a database of its
own: `app_test_source` becomes `app_test_<hash>_source`, the hash of the
files' names and contents. Branches and worktrees share the container, and a
migration one of them applied no longer lands in the database another one
tests against (a migrate tool that finds a version it has no file for
refuses to run). graft creates the database on the first `up` of a set and
marks it used on every `up`. After 7 days without use, graft drops the set
with its template and copies (`app_test_<hash>_template`, `app_test_<hash>_*`).
The wait drops to 6 hours only if graft can list the repository's worktrees,
read the migrations in every tree and confirm that none has that set.
If a tree gains the set after this check, its next `up` recreates it as needed.

The configured `database` ending in `_source` and its `app_test_template`
form a separate set with the full 7-day wait. Under another name `database`
itself stays. For either kind of set, a missing or unreadable `graft used`
timestamp makes the set eligible for immediate cleanup. graft keeps a set
while any of its databases has a connection or any copy has a live owner; a
copy whose owner is gone is dropped on the next `up` either way.
A DSN from the environment (a CI service container) may still name `database`.

`socket: true` serves the database on a unix socket instead of a port. The
container runs without a network (`docker run --network none`): a published
port gives every container a network device on the host, a veth, created and
removed with it, which network managers and SELinux log each time. The
socket lives in `<user cache>/graft/testdb/<container>/` (bind-mounted with
`:z` for SELinux), and the DSN names that directory in its `host` parameter,
which libpq, pgx and lib/pq read:
`postgres://app:app@/app_test?host=%2Fhome%2Fu%2F.cache%2Fgraft%2Ftestdb%2Fapp-test-pg&sslmode=disable`.
`port` is then not used, and the path of the socket must fit in the 107 bytes
Linux allows (graft refuses a config that does not). Tools in the container
(`docker exec ... psql -h 127.0.0.1`) still reach the server over its
loopback. Moving an existing container to the socket takes `graft testdb
recreate`; `graft testdb down` removes the socket's directory too.

A process running with no_new_privs, as sandboxes run the commands of a coding
agent, cannot start docker where SELinux labels it a container runtime
(`container_runtime_exec_t`): SELinux refuses the move into the runtime's
domain and the desktop shows an alert each time. graft checks
`/proc/self/status` and the label before the first docker command and does
not start docker there. It uses the server as it answers on the DSN instead:
`graft testdb up` and every `test_db` task find it running once it listens
where the config asks, compare the configured settings with what the server
reports, create the source of a migration set over the connection and run
`migrate`. So a database brought up outside the sandbox (`graft testdb up`)
serves the tests run inside it, on a unix socket as well (the sandbox must
allow connecting to sockets; Codex does with network access on). The
sandbox must also let graft write its cache: the lock that keeps worktrees
from changing a container at once is
`<user cache>/graft/testdb/<container>.lock`. A server that does not answer is an error that says to bring it up outside the
sandbox, and so are `down` and `recreate`; the stats get no database CPU.

`tmpfs` mounts a tmpfs of that size in place of the image's data volume
(`/var/lib/postgresql` for postgres 18 and later, `/var/lib/postgresql/data`
before), so no volume is created on disk. It pays off when tests write a lot:
a database per test made with `CREATE DATABASE ... TEMPLATE` copies the whole
template through the WAL each time, and the settings above do not stop those
writes. The price: the size is taken from RAM as the data grows (the cap
must hold the template and every database the tests keep at once), and
everything is lost whenever the container stops or restarts, a reboot
included. The image initializes an empty cluster on the next start, and
since `testdb up` and every `test_db` task run `migrate` each time, not only
after creating the container, the next test run brings the schema back.
`migrate` must therefore work on an empty database.

### A database per test in Go

The package `github.com/aiseeq/graft/v2/testdb` gives every Go test its own
copy of the migrated database, so test binaries run in parallel without
seeing each other's rows:

```go
func TestOrders(t *testing.T) {
	pool := testdb.Connect(t)          // a pinged pgxpool on a copy with the template's data
	testdb.Truncate(t, pool, "orders") // empty tables the template's data would leak into the test
	// testdb.NewDSN(t) gives the copy's DSN for another driver
}
```

`TEST_DB_DSN` names the source, the database `migrate` brings up; its name
must contain `test` and end in `_source`, say `app_test_source`. It is a URL
or key=value text; `NewDSN` returns it with only the database changed, and
refuses key=value text that ends in an empty value or a backslash, where an
added database name would be read as that value. The package
copies it once into `app_test_template` and makes the copies
`app_test_<test>_<owner>p<random>` from the template; a binary that finds the
version in the source's `schema_migrations` changed rebuilds the template
first. An advisory lock keyed by the source name lets copies be made side by
side and keeps them off a template being rebuilt.

The source is analyzed before the template is made, so the template and
every copy carry the planner statistics of the rows `migrate` loaded:
without them the planner takes the tables for empty and may pick plans
thousands of times slower. On PostgreSQL 15 and later the template and the
copies are made with `STRATEGY FILE_COPY`, which copies the files instead of
writing the whole template to the WAL and costs less CPU while tests write
in parallel. `Truncate` empties the given tables and every table that
references them, as `TRUNCATE ... CASCADE` does, in one statement, and
leaves the empty ones alone: a fresh copy holds only what the template had.

A copy a test is done with goes to the next test of the same binary once its
data is as the template had it, which costs the server a third to a half of
what a new copy does (200 tests on templates of 184 and 525 relations). The
reset sees in the cumulative statistics, flushed as the test's connections
end, which tables the test wrote to, and in their files which it truncated;
those alone are emptied, with the foreign keys off, the template's rows are
copied back, the tables vacuumed and analyzed, and the sequences set back.
The tables the test did not write keep the template's rows. A test that
changed the schema, a planner statistic, a materialized view or any other
system catalog leaves its copy to be dropped, as every copy was before, with
the reason in the test's log (`go test -v`). The reset needs PostgreSQL 15
or later; older servers get a new copy per test. Each pooled copy keeps one
connection open for the reset, whose catalog caches a new connection would
read anew at a cost above the reset's. The copies outlive their binary in
the pool: the next binary's first copy drops the copies of the binaries that
are gone, whose owner key, an advisory lock, nobody holds.

## Tools

```yaml
tools:
  linter:
    go_install: example.com/linter/cmd/linter   # installed @latest; @vX.Y.Z pins the oldest release that works
    tags: [netgo]
    check: [linter, rules]       # its output must contain expect
    expect: some-rule
  migrator:
    go_install: example.com/migrator/cmd/migrator@v2.3.0   # its --version prints "dev"
    tags: [postgres]             # without check/expect: the Go build info is checked
    binary: migrate              # optional: the program on PATH, default the go install name
  shellcheck:
    manual: sudo dnf install ShellCheck   # not a Go module: installed by hand
    check: [shellcheck, --version]
    expect: 'version: 0.11'
```

A binary on PATH says nothing about its version, so a tool counts as present
only when `check` prints `expect`: a version, or a capability such as a rule
the project relies on. Leave the version out of `go_install`, or write
`@latest`, unless the project cannot work with an older release: `expect`
already says what it needs, and a pin nobody raises only grows stale. For an
unpinned tool, graft checks the build against the module's latest release and
installs `@latest`; with a pin it installs that release. Local builds stay in
place, and when the latest version cannot be learned, graft warns and keeps
the build on PATH. `graft tools` reports, `graft tools install` and
`graft init` run `go install` for the failing ones into `tools.bin_dir` from
the user config (by default where go install puts binaries) and check again.
When a `go_install` tool pins a module listed in `modules.latest`, graft warns
that the pin should be removed. Before installing, graft warns when the new
copy will come ahead of another one on PATH, such as a development build; when
PATH still finds another copy first after the install, graft says where both
are.

A tool that go install cannot provide, such as a system package, takes
`manual` instead of `go_install`: it is checked the same way, and when the
check fails graft prints that command and never runs it.

Some Go tools print no real version (`dev`). A `go_install` tool may then
leave out `check` and `expect`: graft finds the program on PATH (`binary`, or
the name go install gives it: the last element of the package path, a `/vN`
suffix skipped) and reads its Go build info. The main package must be the
`go_install` path, the main module version, when `go_install` pins one,
the pinned release or a later one (the pin is the oldest release that works:
a newer copy on PATH is never replaced by an older one) and, with `tags`, the build tags exactly
those. A mismatch is reported as such (`built from
example.com/migrator/cmd/migrator@v2.2.0, pinned v2.3.0`, `built without tags
postgres`), and so is a program with no Go build info. A copy built from a
local checkout carries `(devel)` or a `+dirty` version, a pre-release
`-rc1`, and never matches a pin; without a pin any build of the package
counts. `check` and `expect` go together; a `manual` tool needs both.

## Environments and .env

```yaml
dotenv: .env                    # default; read key by key, never sourced or exported whole
dotenv_template: .env.example   # optional: graft init copies it to dotenv when dotenv is missing
envs:
  local: {}                     # this machine
  test: {ssh: {host: 10.0.0.1, user: deploy}}
  prod: {ssh: {host: 10.0.0.2, port: 2222, key: ~/.ssh/deploy, options: [ConnectTimeout=10]}}
```

Commands bound to an environment are either a **string**, run by that
environment's shell (`sh -c` here, the login shell over ssh), or a **list**,
run as argv. In a list run on this machine, `${KEY}` is replaced by KEY from the
process environment or, failing that, from the `.env` file; a key found in
neither is an error. `$$` is a literal `$`. Commands graft runs on a remote
host never see local `${KEY}` expansion: `$VAR` there belongs to the remote
shell. A list bound to an ssh environment with `${KEY}` in it is a config
error: local values, secrets included, would land in the ssh command line;
write that command as a string, and the server's shell expands it from its
own environment.

With `dotenv_template`, `graft init` creates the dotenv file as a copy of the
template, readable by the owner only (mode 0600), and says so. An existing
dotenv file is never overwritten. A template that does not exist is an error.

The `.env` parser accepts `KEY=value`, `export KEY=value`, `'literal'` and
`"escaped \" \\ \n \$"` values, blank lines and `#` comment lines. In an
unquoted value a `#` after a blank starts a comment: `KEY=abc # note` is `abc`,
as for the shell and the common dotenv parsers. Where those parsers disagree,
graft refuses the line: `KEY=  # note` (empty to the shell and Node dotenv,
`# note` to godotenv) and `KEY=abc#def` (`abc` to Node dotenv only). Write an
empty value as `KEY=` with the comment on a line of its own, and quote a value
that holds `#`. Anything else is an error naming the line too.

## Flags

A project keeps a journal of events that need a human look (failed requests,
stalled jobs, unexpected log errors). `graft flags` shows whether the flag is
raised, that is, whether any open event is not muted by an exception, and closes
events with a reason. Every command takes `--env` (default
`flags.default_env`). Times are shown in UTC, with the zone named; a SQL
`timestamp` column without a time zone is read in the database session's
zone, as PostgreSQL itself reads it.

The flag is meant to be looked at daily, and graft takes that look for whoever
forgot it: once a day per repository and environment, a command of the
project that succeeded (a task, `graft exec`,
`graft stats` and the like) prints, on stderr, the flag of `flags.default_env`,
and `graft deploy` (after a deploy that succeeded) the flag of the target's
environment, in one line. Help, guide, `--version`, `graft flags`, the hooks
graft installs and a graft another graft started print nothing:

```
graft: flag RAISED (prod): 2 events to review, 1 muted by exceptions: graft flags --env prod
```

`graft flags` itself counts as that day's look. The read is bounded by 15
seconds; a journal it cannot read is a warning that fails neither the commit
nor the deploy, and the next try is a day later all the same. An environment
the adapter has no way to (no `psql` or `transport` entry) is skipped.

The exceptions file has one rule per line:

```
# env|class|substring|reason
*|http_failure|timeout calling provider|provider retries on its own
prod,test|log_error|disk almost full|disk alerts come from monitoring
local|job_stalled|*|jobs stall while the laptop sleeps
test|log_error|body:userID=0f1e2d3c|one account's data on test
```

`env` is `*` or a comma-separated list of configured environments; `class` is
the event class; `substring` is matched literally and case-sensitively against
the subject (`*` mutes the whole class); the reason is required and may contain
`|`. A substring `body:text` or `key:text` is looked for in the event's body or
key instead, for a class whose subject is shared and whose object (an account,
an order) is named only there; `subject:text` matches a subject that itself
starts with such a word. The body of an event of a class with a body rule is
read one event at a time when the listing leaves it out. A malformed line is
an error, and `graft check` validates the staged file.
`graft flags mute` appends a rule for the current environment (`--all-envs`
for `*`), using the whole subject unless `--match` narrows it, and then closes
the event; with `--in body` the rule matches `--match` in the body (`--match`
is required), with `--in key` in the key (the whole key by default). Closing
refuses an event that is not open, so another person's note is never
overwritten.

The journal is read through one adapter.

**sql**: a PostgreSQL table read with psql. graft builds the SQL from the
column mapping and sends it on psql's stdin; every answer is one JSON value.
The psql command must be `-X -q -t -A -v ON_ERROR_STOP=1`, reading SQL from
stdin; output that is not JSON is reported as an error.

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

If the table does not exist yet, `graft flags` reports the flag down and says so.

**http**: a JSON API.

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
        dotenv: [ADMIN_PASSWORD!]             # .env keys the token command gets, as for tasks
      prod:
        # run in the environment (over ssh); {method}, {path}, {body_b64} are shell-quoted
        command: "API_METHOD={method} API_PATH={path} API_BODY_B64={body_b64} sh -s"
        stdin_file: scripts/api-request.sh    # fed to the command
```

Listing follows `limit`/`offset` pages until `total`. Fields are dotted paths
into the response; times are RFC 3339. A direct request that fails shows the
response body; a command transport returns the response on stdout.

## Deploy

graft does not know how to deploy your project; your script does. graft runs
it in the foreground and wraps it with the steps every deploy needs.
After a deploy finishes, graft asks `tk` to note the target, version (or commit
hash), and outcome for the ticket named by the deployed commit message when its
file is outside the checkout or ignored by Git. For a ticket in the repository
tree, graft prints `not noted (docs/tasks is tracked)` and leaves the file
unchanged. A deploy that fails its initial tree, published-head, or lock checks
does not write a ticket note. The deployed commit message must name the ticket
slug or filename ID; graft does not select a ticket from the current branch or
from its work status.

```yaml
deploy:
  remote: origin                # HEAD must equal this remote's branch
  branch: main                  # optional: deploy only main; default: the current branch
  untracked: [backend, web]     # optional: where untracked files block; default: anywhere
  load_wait: {budget: 10m}      # default: the measure of the deploy's shared wait; past it, a line, and the wait goes on (then: ignored with a warning)
  targets:
    test:
      env: test                 # see envs
      deps: [db-smoke]          # tasks run first, as task deps: a quick check here
      run: [bash, deploy/deploy.sh, --env, test]   # argv, run here in the foreground
      version: "cat /opt/app/VERSION"              # prints what the target runs
      deployed_sha: {path: /opt/app/DEPLOYED_SHA, sudo: true}
      review_guard: {jira_version: "Product v{version}", statuses: [Testing, In QA]} # block while another Jira account reviews this target's Jira release
      reviewer_reminder: {statuses: [Testing]} # after non-prod deploys, remind other reviewers to record the result
      release_notes:
        transitions:            # In Progress moves to Testing and goes to the reviewer
          - {from: [In Progress], to: Testing, types: [Story, Task, Bug], assign: "<reviewer accountId>", keep_assignee_labels: [internal], require_comment: "How to check"}   # optional: types limits the issue types that move; items labelled internal move but stay with their assignee; the others wait for a comment with "How to check"
        fix_version: {prefix: "Product v"}  # add the next unreleased "Product v…" version
        glint: low              # optional: no item moves while glint finds anything of low and up in the deployed commit
      dotenv: [REGISTRY_TOKEN, 'SMTP_HOST?']        # .env keys the script gets, as for tasks
      dotenv_sets: [db]
      status: "cat /opt/app/state.json"
      logs: "docker logs --tail {lines} app-{args} 2>&1"   # graft deploy logs test -- blue
    prod:
      env: prod
      deps: [test]              # the full test task before production
      run: [bash, deploy/deploy.sh, --env, prod]
      requires: test            # prod only gets the version test already runs
      confirm: sudo             # sudo -v before the run: password in a terminal, fingerprint without
      deployed_sha: {path: /opt/app/DEPLOYED_SHA, sudo: true}
      approved_release:         # only commits of checked items go out
        statuses: [Ready for release, Done]  # the item, or a subtask's parent, is in one of these
        dormant:                    # ships in an approved version with work disabled
          - {key: PROJ-123, reason: "test stand; production stays off without a live provider"}
          - {key: PROJ-124, reason: "checkout waits for provider", disabled_by: "checkout.v2 flag is off", outside_version: "Product v16.11"}
        label_statuses:         # additionally allow these statuses for items carrying each label
          internal: [Done]
        prefix: "Product v"     # optional: and in a "Product v…" version every approver approved
        ignore_paths: ["docs/**", "*.md"]   # a commit changing only these ships nothing and passes
        non_release_parents: [PROJ-123] # subtasks of these tasks contain work that does not ship
        attribute:              # optional: a commit whose message names no item, or the wrong one, as a commit of the item
          - {commit: 0123456789abcdef0123456789abcdef01234567, item: PROJ-123, reason: "the key was left out of the message"}

      release_notes:
        transitions: [{from: [Ready for release], to: Done}]
        subtasks: true
        comment: "Released {release}, version {version}"   # this target's text; {release} needs release_version

release_notes:
  jira:
    project_keys: [PROJ]        # required: SHA-256 is shaped like a key too
    comment: "Deployed to {target}, version {version}, commit {short}"   # default; {sha} and, with project, {project} too
    project: Product            # optional: the product's name for {project}; a comment with {project} requires it
    skip_statuses: [On Hold]    # leave these items alone: no note, no move
    skip_keys: [PROJ-100]       # these too, and no subtask follows them; a subtask named by its own key goes as any item
    require_time: true          # no test deploy without estimates, no transition without a worklog; default false
    quiet: {subtasks: true, labels: [internal]} # suppress release note comments on subtasks and items with these labels; moves and other release work still run
```

`review_guard` is opt in per target and requires `jira_version`: an exact Jira
version name template. `{version}` is replaced with the version reported by
the target (or read from its deployed commit), so `Product v{version}` maps a
target version `2.23.38` to Jira's `Product v2.23.38`. Graft looks for that exact
unreleased, unarchived version across every `release_notes.jira.project_keys`;
if it is missing, deploy stops and lists the computed name and up to five
nearby unreleased versions. `approved_release` and `release_notes.fix_version`
do not select the guard's Jira version.

The guard checks tasks in that Jira version and their subtasks in the configured
statuses. Commit keys are read from commit messages, so a body mention can block
the guard even when it is not work delivered by the commit. It separately lists every issue key in the version, regardless of
status, then searches subtasks of those tasks and eligible commit-key tasks in
batches of 100 parents. A parent in `Done` can therefore still have a subtask
that blocks the deploy. It also checks keys found in commits from the target SHA back to the
SHA of `requires`, else `prod`; without either reference, graft scans at most
the 500 newest commits that name a configured Jira project key. A commit key
is included only when its Jira task has no fix versions or one of them is the
target Jira version; keys assigned to another fix version are skipped. The
version search includes tasks without commits; if the target has no recorded
deployed SHA, only the Jira version can supply tasks. Searches are batched: for one
matching Jira version, up to 100 version tasks share one search and their
keys share one search; subtasks share one search per batch of 100 parents, and
commit keys are searched in batches of 100. With one Jira project, one matched
version, up to 100 commit keys, and one page per search, one pass uses at most
six Jira GET requests.
When blocked, `graft deploy <target> --reviewer-agreed KEY@accountId,...` must
cover every current key and reviewer pair, and the set is checked again after
deps immediately before the deploy script; `graft deploy check` refuses with
the same message, as the deploy without the flag does, and takes the flag as
well: with the pairs that cover the guard it passes it. The guard cannot identify an
unassigned reviewer or a reviewer hidden by the graft account; environments
sharing one Jira version stop together. A same-pair agreement can outlive a SHA
change, and a new check can begin between the final Jira read and the script.

`reviewer_reminder` is opt in per target and requires
`release_notes.jira.project_keys`. After a successful deploy to a non-prod
target, it checks tasks and their parent/subtasks whose keys appear in commits
already on that target. It excludes keys this deploy delivers, commits leaving
an earlier hold included, and subtasks successfully moved after their parent, except for
`release_notes.jira.skip_keys`. This follows commit classification, not the
result of release note actions: a key can be excluded when release notes leave
its task in place, as a task whose commits a deploy to a held target reverts,
Jira fails, or the target has no
`release_notes`. Reverted, quiet-only and newly withheld work remains eligible
for reminders. Tasks in the configured statuses assigned to another Jira
account get a one-line reminder to record what changed in the task. Jira
errors produce a warning and do not change the deploy result.

Use `approved_release.dormant` when checked-in work ships while its feature is
disabled. `{key, reason}` keeps the existing rule: the item or its parent must
be in an approved version; its status need not be approved. Add `disabled_by`
to describe the flag or setting. To ship outside the Jira version, add
`outside_version` with its name and a nonblank `disabled_by`; the version must
match `prefix` or `version.match`; an explicitly empty `outside_version` is an
error. Such an entry applies only to its exact key: a parent's entry covers no
subtask, a subtask's none of its parent. It stands in for one check alone,
the item being in the selected or an approved version; every other check
(open subtasks of a parent, the release version's tops and umbrellas, the
freeze's history) runs as without it, and an open subtask holds its parent
whatever entries either has. With `version`, a parent outside it whose commits
in the release are all of subtasks with linked entries is not asked for a status
either: of its work only the code of those subtasks goes out, dormant. Any other
commit checked against the version asks it. An entry is linked to a release
only while live work of that version goes out in it, live meaning items with no
dormant entry of either kind, and the version is unreleased, unarchived and
approved by every approver: with `version`, the selected version; with `prefix`
alone, an approved version of a live item of the same deploy (the named
version is never looked up by its name); for the freeze, the frozen version.
A linked item goes out without being
in the version, is printed `ships dormant outside <version>: …` and is listed
on the release page only under ships dormant. An entry that is not linked is
the old form: the item must be in the selected or an approved version,
without a status. Graft tells to drop `outside_version` for every entry whose
item (or its parent) has the selected or an approved version of the release
among its fix versions, whether or not the item has commits in it. A linked
entry takes the place of the old form of the same item in the release's
dormant list. A refusal for
work outside the version never suggests adding it back: it names who took it
out (from the Jira history) and gives an example entry per subtask the commits
name, never one for their parent. No target's `fix_version` puts an item with
an `outside_version` entry back into a version. This check does not support the `release_version` content list:
that list can still reject dormant items without code in the range. Graft
deploy, release notes and sweep move dormant work through configured status
transitions just like other work. Its entry remains in the deploy summary and
release notes to explain why the shipped feature is disabled. Use
`release_notes.jira.skip_keys` for umbrella items that collect
work from subtasks, and name such an item in `approved_release.non_release_parents`
too, so that its open subtasks do not hold a release. Remove `outside_version` when the task enters its version;
remove the dormant entry once the feature is enabled and checked.

`graft deploy [--redeploy] [--take-back --reason TEXT] [--unapproved] <target> [-- args]`:

0. Check that every required key of `dotenv` and `dotenv_sets` and every
   `${KEY}` in `run` is set, and everything the `deps` tasks need, listing all
   that are not; nothing else happens before this passes.
1. The work tree must be clean; `git fetch <remote>`; HEAD must equal the remote
   branch. Then every other remote is fetched (a failed fetch stops the
   deploy), and the deploy is refused while one's branch of the same name has
   commits whose change the deployed branch lacks, a pull request merged on a
   mirror say: the refusal names the remote, the count and the first commits,
   with the merge and push that bring them in. Content counts, not ancestry:
   the exact changed lines, including whitespace, must already be present for a
   rebased or cherry-picked commit to count as there. Merge commits are not
   counted, the non-merge commits they bring are.
2. With `requires`, the required target's `version` must print the version
   being deployed: a quick read-only check, so it fails before a long deps run.
3. With `deployed_sha`, read the commit the target runs. If checks continue,
   two lines show what changes there: what the target runs, its
   version (from `version`, or else the version files of that commit), the
   commit and the remote branches at it (or else containing it), as
   `graft deploy versions` shows it; then the commits the deploy brings and
   those it takes back (`git log <deploying>..<deployed>`), the hotfix a
   deploy from another branch would drop. `graft deploy check` prints them too.
   With `--redeploy`, `deployed_sha` must be readable and contain a commit
   SHA; otherwise the deploy refuses because the target's deployed commit is
   unknown.
   A `--redeploy` mismatch is refused immediately after reading `deployed_sha`,
   before these two lines, deps or target actions: the refusal names the target
   commit and HEAD, and says that `--redeploy` repeats only the commit already
   on the target. To deploy HEAD, run the ordinary `graft deploy <target>`.
   Without `--redeploy`, a different HEAD is deployed as usual. When the
   commit the target runs is the one being deployed, a target with
   `confirm` refuses before deps, sudo and the script (`test already runs
   <sha> <subject>; pass --redeploy to deploy it again`); `--redeploy` permits
   it again. Other targets print `test already runs <sha>, deploying it again`
   and continue. `graft deploy check` applies this same-commit rule too. With
   `deployed_sha.sudo`, this read runs
   `sudo` in the target environment before the confirmation prompt: on this
   machine it may ask for its own password there. A target without
   `deployed_sha` is deployed whatever it runs, unless `--redeploy` is set;
   then it refuses because the deployed commit is unknown.
   Without `approved_release`, a deploy that takes back commits already
   deployed there stops before target actions and lists up to 20 commits.
   Use `--take-back --reason TEXT` when taking them back is intended; the
   reason is recorded with the deployment and is not added to Jira comments,
   which testers read.
   With `approved_release` (it needs `deployed_sha` and `release_notes.jira`),
   every commit going out, merges aside, must name an item that passes:
   with `statuses`, the item is in one of them, or in the statuses configured
   for one of its `label_statuses` labels. Without a matching label, only
   `statuses` apply. A subtask passes by its parent alone, by the parent's
   status and labels: its own status and labels do not let its code out, and
   the parent waits until the subtask is in Done. With
   `prefix`, the item has a fix version that begins with
   `prefix` and that has approvers, every one of whom approved it in Jira,
   or it is a subtask whose parent has such a version; a subtask's own fix
   version does not count. With both, both. Every
   item the commit names must pass. A commit let out by
   a done-category item gets a line of its own: it may only refer to old
   work. A revert (`Revert "…"`, `revert:`) passes; a Conventional revert
   whose body names a revert commit is checked by its own key. A git revert of a revert
   (`Revert "Revert "…""`, `Reapply "…"`) brings the work back and is checked
   like any commit. A commit that changes only `ignore_paths` passes too
   (globs as in exceptions; the version file and `sync` files that graft
   commit bumps do not count), and so does one that besides them changes
   only `go.mod` requirements and `go.sum` while every module the main
   packages outside `ignore_paths` build from keeps its version: graft writes
   the commit's tree and its parent's to a temporary directory, no hook runs,
   and compares their `go list -deps` modules at the versions of `go list -m
   all` (or `go list -deps` with a vendor directory) in every module of the
   tree, with this machine's GOOS, GOARCH and GOFLAGS: a module needed only
   under other build tags or another GOOS is not seen. Another `go.mod`
   directive (`go`, `toolchain`, `replace`) still needs approval; when `go
   list` fails the check stops with its error. Otherwise the deploy stops here, before deps
   and the script, listing each commit outside the release: one naming no
   item, or naming items that do not pass, and why. With no deployed commit
   recorded, or Jira unreachable, it stops too. After the commits it lists
   their items once each, with summary, status and the fix versions of
   `prefix` and their approval: what to fix in Jira. `--unapproved` collects
   the results without refusing the deploy and warns about exceptions and
   collection failures. `graft deploy check <target>` runs this check and
   the others before the deps (unpublished work, the window, `requires`, the
   hold) without deploying: it lists every refusal rather than the first,
   records nothing (not even the hold's candidate) and reads the deployed
   commits with `sudo -n`, so a server that wants a sudo password answers
   with an error instead of a prompt.
   `attribute` ties a commit already in the history whose message names no
   item, or the wrong one (a standing parent instead of its subtask, say), to
   the item it belongs to, without rewriting history: the commit is checked
   exactly as a commit naming that item alone (`statuses`, a subtask by its
   parent, `prefix` with every approval), the deploy prints `attributed to
   PROJ-123: <reason>` for it (`attributed to PROJ-123 instead of PROJ-100:
   <reason>` when its message names others), and the release notes, the release page,
   `graft deploy cutoff`, `.withheld`, the window versions and, on the
   hotfix `base` target, the hotfix label check count it as the item's, and
   so its revert too; a commit that brings the reverted work back (`Reapply`,
   a revert of the revert) needs an attribute of its own.
   `commit` is the full hash (40 lowercase hex digits, 64 in a SHA-256
   repository), `item` a key of `project_keys`, `reason` is required. A short
   or repeated hash, a missing reason, a commit the repository does not have
   and a commit whose message names the attributed item alone already are config errors: the
   first ones when the config loads, the last two in `graft check` (and so
   `graft commit`) and every `graft deploy` command. Each target has its own
   list.
   Before it, an approved release must contain the commit the target runs:
   a hotfix or a release branch not merged back would be taken back out. The
   refusal names the branches that have it and how to merge each (see
   Release windows). `--unapproved` does not skip this.
   With a `window`, a hotfix branch and a held candidate, more checks come
   here; see Release windows below.
   With `integrations`, the target must configure every integration the
   target from `requires` runs; see Integrations below.
4. Run the `deps` tasks, exactly as a task's deps run: in order, each at most
   once (deps of deps included), a `test_db: true` task with the test database
   up and its DSN. A failure ends the deploy before the deploy script runs or
   anything is written in the target environment. A `deps` entry that is not
   a task is a config error.
5. With `confirm: sudo`, run `sudo -k` first, so credentials cached by a sudo
   run a moment ago do not stand for this confirmation (with
   `timestamp_type=global` this clears them in the user's other sessions too;
   the `sudo -v` below caches them again, for a deploy script that asks sudo
   itself). Then `sudo -n -v`: with sudoers' default `noninteractive_auth`
   off it does not authenticate at all, so its success means sudo passes
   without a password or a finger (`NOPASSWD`, a PAM stack that lets anyone
   through), and the deploy is refused; where `noninteractive_auth` is on, a
   success is refused all the same, since a prompt for a finger does not tell
   that one was read. Make sudo ask, or remove `confirm` from the target. Then
   `sudo -v` asks until the password is given in a terminal (Ctrl-C stops).
   Without a terminal it confirms through a
   PAM method that types nothing (a fingerprint reader): while
   the reader refuses (no finger in time, an unknown finger) graft prints the
   attempt and asks again, up to 10 requests to the reader. After 10 refusals
   the deploy stops; do not restart it until the user responds. Every 10 minutes
   graft reports how long confirmation has been waiting (Ctrl-C stops). When sudo
   says it needs a terminal and `fprintd-list` shows a finger enrolled for the
   current user (or does not answer within 5 seconds), another sudo is taken to
   hold the reader: graft asks again every 3 seconds for as long as that lasts,
   and says so at first and every 10 minutes; these busy checks do not count
   toward the 10 requests. A host whose sudo does not use the
   reader at all looks the same and waits too: stop it and deploy from a
   terminal, or set sudo up to ask the reader. Any other refusal ends
   the deploy, since nobody can type a password there. The reader is recognized
   by the messages of pam_fprintd, so sudo runs with `LC_ALL=C`.
   While the confirmation of a top-level deploy waits, `graft install` on the
   machine does not wait for this deploy (see the `install` step).
   If the PAM auth stack uses `pam_faillock`'s `authfail`, a refused sudo
   authentication can count as a failure; `Verification timed out` is a
   `pam_fprintd` refusal, not a special faillock result. The configured stack
   determines whether it is tallied.
6. Run `run` plus `args` in the foreground, with `GRAFT_DEPLOY_TARGET`,
   `GRAFT_DEPLOY_ENV`, `GRAFT_DEPLOY_SHA`, `GRAFT_DEPLOY_VERSION` and
   `GRAFT_DEPLOY_PREVIOUS_SHA` in its environment, plus the listed `.env`
   keys (an optional `KEY?` set nowhere is left out). Between building and
   shipping, the script can call `graft deploy check-head`.
7. Check again that the tree is clean and HEAD has not moved.
8. Record the deployed commit and post release notes: a comment on every
   `project_keys` item mentioned in the delivered commits (subjects and bodies)
   or tied to one by the target's `approved_release.attribute`, but not one
   named only by reverts and the commits they revert among them: those take
   the item's work out (a release branch's reverts reaching the target that
   holds the candidate, say), and graft says so,
   and with `transitions`, a move of the items in one of a transition's `from`
   statuses to its `to` (a status is in one `from` at most); an item
   elsewhere, paused or not started, gets the comment and keeps its status.
   An optional `types` list on a transition limits it to those Jira issue types,
   compared without regard to case; without it, every type can move. An item of
   another type stays in place and the output says which types the transition moves.
   A transition with `assign` (an account id) hands the moved item over to
   that account, the reviewer of Testing say, unless it is assigned there
   already or has one of the transition's `keep_assignee_labels`, or its
   parent has one: such an item, technical work nobody checks on a screen
   say, moves and stays with its assignee. With `require_comment` (text,
   "How to check" say) an item to be handed over moves only when a comment
   of the owner of the Jira token written since the item last came into
   the transition's `from` from elsewhere (a return from review starts
   anew) contains that text in any case; a subtask following its parent
   counts the parent's comment too. Without one the item keeps its status
   and assignee, the deploy prints `graft: KEY: NOT MOVED to Testing: …`
   and goes on with its exit status unchanged, and the item waits: the next
   deploy to the target, or `graft deploy handover <target> [KEY...]` once the
   comment is written, moves it; named keys must have a work commit in the
   deployed history; for handover, a deployed subtask commit counts for its
   parent. An item that has left `from` by hand
   waits no more. `graft deploy handover` fails while any item still waits.
   With `glint` (a severity: `low`, `medium`, `high`, `critical`) no item
   moves by the transitions while `glint check . -s <severity> -o json`
   reports anything in the deployed commit: an item is done only with the
   project clean, the commit gate failing on the high findings alone. graft
   runs glint once a deploy, in the work tree when it is at the deployed
   commit and clean, else in a work tree of its own at that commit, which
   receives the matching `worktree.link` links, `worktree.copy` files and
   setup tasks just like `graft worktree add`; a clean existing worktree at
   the deployed commit is used directly. A failed setup holds the items with
   the tail of its output; if the deployed commit has no readable
   configuration, graft warns and runs glint without preparation.
   It counts the report's findings whatever glint's exit status; a run without
   a report, or with rules that panicked, holds the items too. A held item
   keeps its status and assignee, the deploy prints `graft: KEY: NOT MOVED
   to Testing: glint: N findings of low and above in <commit>
   (release_notes.glint); …` and goes on, and the item waits as for its
   comment: the next deploy with the findings fixed, or `graft deploy
   handover <target>`, which checks the commit the target runs again,
   moves it. At a release acceptance, the findings left for an item of
   their own, `--glint-ticket KEY` on the deploy or the handover names that
   item, an open one of `project_keys`, read before the deploy runs its script: one
   not open refuses the deploy. The items move, each saying `KEY moved to
   Testing with N glint findings in <commit>: PROJ-123 takes them
   (--glint-ticket)`; graft cannot tell an acceptance from another deploy,
   so naming the item is the acceptance's to do. The sweep (below) moves no
   item to its done status either while glint finds anything in the commit
   the target runs: it lists the item instead.
   The release note itself must not contain the text, `{project}` and
   `{target}` filled in: a quiet item, with no note, would wait where one
   with its note moves. The values only a deploy knows (`{version}`,
   `{short}`, `{sha}`, `{release}`) are not checked: a require_comment of
   words, not a version or a hash, keeps clear of them. A key mentioned in a
   commit does not make the item yours, so only open items of the owner of
   the Jira token get notes: not in a done-category status (Done, Won't do),
   a to-do-category one (To Do, Backlog: work not started) or `skip_statuses`, and assigned to the owner now or at some point in
   the item's history (an item handed over for review keeps its notes). Other
   items are left alone with a warning, and so is an item whose commits in
   the deploy are all of the Conventional Commits types docs, test, style or
   ci: they change nothing the target runs, so the item is not delivered
   (no note, fix version or move). A merge commit delivers what the commits
   it brings do: an item the deploy's other commits name goes by them, and
   one only the merge's message names is delivered when the merge brings a
   commit of another type. A failed comment or move is printed
   as a warning and does not change the exit status.
   With `subtasks: true` (it needs `transitions`), subtasks follow their
   parent: when a delivered item is in, or has just reached, the `to` of a
   transition, its subtasks in that transition's `from` move there by it,
   `assign` included. A subtask with commits of its own on remote branches
   (its key in their message, or an `approved_release.attribute` to it, which
   overrides the message) follows only when each is on the target, by hash
   or by content; otherwise it stays and names them: `PROJ-12 stays In
   Progress after its parent PROJ-10: its commits not on prod: <hash>`.
   A subtask further on, Ready for release when its
   parent comes to Testing, say, stays, and so do subtasks that are not
   yours, as above. The single `transition` and `from` of graft 1.x are replaced by
   `transitions`; the old keys are a config error that shows the rewrite.
   With `release_page`, the release is published in Confluence; see Release
   pages below.
9. With `fix_version`, every item that gets a note also gets a fix version:
   the version of its Jira project that is neither released nor archived,
   whose name begins with `prefix`, and whose release date is the nearest,
   that is the earliest (an overdue version still unreleased is the next
   one); versions without a date come after the dated ones. A version that
   anybody has approved in Jira is passed over: its approved set of items is
   final, and they go to the next one. graft never guesses:
   no such version, two sharing the nearest date, or several undated ones
   and no dated one are errors naming the candidates. With `name: "Product
   {dd}.{mm}.{yy}"` instead of `prefix`, the versions are those whose names
   follow the template exactly, the earliest day in the name first; a name
   that looks like the template but does not follow it ("Product.19.10.26")
   is an error naming it. The version is added
   with an `update` `add`, so the item's other fix versions stay; an item
   that has it already is left as it is, without an edit request. Editing
   the item is the only permission `fix_version` takes; `release_version`
   (see Release windows) creates and releases versions. The release is live by then, so a fix version that is
   not set (no version to pick, Jira unreachable, the edit refused) does not
   stop the rest: graft prints `graft: PROJ-123: fix version NOT SET: <why>`,
   one line per item, finishes the notes, and exits 1 with the list of items
   left without it. An item moved but not handed over to `assign` is
   reported the same way: `graft: PROJ-123: assignee NOT SET: <why>`.

graft exits with the deploy script's exit status, or 1 when the script
succeeded but a fix version or an assignee is not set, or 3 when the script
succeeded and the deployment is recorded but `merge_into_trunk` failed (see
below); with both, 3, and the lines name the fix version and the assignee. A failing script's status, 3 included, is passed through unchanged
with `the deploy script failed with exit status N; nothing recorded`; exit 3
after `deployed <sha> to <target>` and `deployment succeeded, trunk merge
failed` is the trunk merge. Two deploys to the same target from one
repository wait for each other.

`graft deploy status <target> [-- args]` and `graft deploy logs <target>
[--lines N] [--grep RE] [-- args]` run the target's `status` and `logs` in
its environment. `{args}` receives the arguments as in tasks: verbatim,
shell-quoted by graft, all of them as a whole word, exactly one inside a word;
do not put it inside quotes of your own. `{lines}` is filled in `logs`. A
command without `{args}` refuses arguments. With `deployed_sha`, status first
names the deployed commit with its subject from the local repository, reading
the file with `sudo -n` so that it never waits on a password prompt.

Jira credentials are the user's, not the project's: `jira.env_file` in the
user config (see Install).

### Jira estimates and worklogs

`release_notes.jira.require_time: true` turns these checks on; without it
graft asks for neither. `graft deploy check test` and `graft deploy test`
then check Jira before running dependencies or the deploy script. A missing estimate, a missing worklog for a planned transition, or a
failed Jira read needed for either check refuses the test deploy.

Each Task, Bug, Story and subtask named as work needs its own positive
**Original estimate**. Set it with `PUT /rest/api/2/issue/PROJ-123` and
`{"fields":{"timetracking":{"originalEstimate":"4h"}}}`. The check covers
the commits from the previous deployed SHA to HEAD and previously withheld
commits going out now. Without a known previous SHA, every commit reachable
from HEAD might be new, so graft checks the whole history. If a shallow
boundary cuts that range, fetch the missing history first. Version-only
commits are exempt, as are commits whose other files every
`approved_release` target ignores through `ignore_paths`.

Graft only reads worklogs. Before a transition through release notes,
handover or an applied sweep, graft requires a worklog on the issue being
moved, including a subtask under its own key. Its `started` must be strictly
later than the last transition into a working status in the Jira changelog.
Graft collects the `from` names from `release_notes.transitions` across all
targets, excluding transitions to a sweep's `done` status (default `Done`)
unless a transition with `assign` hands items over in that status.
Without a matching entry or any configured working statuses, graft uses the
issue's creation time.

A worklog during In Progress still counts after Testing, reassignment to a
reviewer and Ready for release. A return to In Progress starts a new period
and requires a new worklog. The test deploy checks planned moves in advance
and checks again at the transition. A two-step sweep checks once before
the first step.

To log work, use the key and timestamp from the refusal. For example, run
`tl --all --worktime --workweek --grep PROJ-123 --since 2026-10-01T10:00:00Z`.
The single line `total<TAB>1h 15m` gives Jira time for an 8-hour day and
5-day week, already rounded up to 15 minutes.
Send `POST /rest/api/2/issue/PROJ-123/worklog`
with your duration and actual start time, for example
`{"timeSpent":"1h 15m","started":"2026-10-01T10:05:00.000+0000"}`.

A prod deploy continues if the sweep cannot confirm a worklog. The issue
stays in its current status and the warning lists the blocked keys. After
logging time, run `graft deploy sweep prod --apply` or wait for the next
applied sweep. Each pass checks eligible work again while its commits
remain in the configured sweep window.

### Sweep

The release notes of a deploy see only its own commits: the first deploy
of a target, an item whose last commit went out earlier, a parent whose
commits all name its subtasks get no move. `release_notes.sweep` on a
target reconciles the items with the commits the target runs, after each
deploy to it, once a day after an eligible graft command (not after `graft commit` or
`graft amend`), and on `graft deploy sweep
<target> [--apply]`:

Commits found on another branch are also checked against the trunk by content.
This follows `landed`'s model: version-only commits count as shipping nothing, and matching a change does not prove its base commits are present.

```yaml
    prod:
      release_notes:
        transitions: [{from: [Ready for release], to: Done}]
        sweep:
          apply: true
          done: Done       # default status for finished items
          dropped: []      # project-specific statuses for subtasks closed without work
```

For a subtask in `dropped`, the sweep does not require a commit in the window.
Its older or local work, a revert, or a commit missing from the target can
still hold the parent.

Everything that asks which items a commit is for asks what it is the work of,
not what it mentions: the first key
of its subject, the keys right after that one (separated by spaces, commas,
`и`, `and`, `+`, `/` or `&` alone), a key right after a `;` or opening a
sentence with the keys right after that, or else the lines of its body that are
a key alone, or its `approved_release.attribute`. The rest are mentions. So
`fix: PROJ-1 x; PROJ-2 y` and `fix: PROJ-1 x. PROJ-2 y` are the work of both and
`fix: PROJ-1 after PROJ-2` of PROJ-1 alone, and a
commit with only a mention names no item. This covers the gate, the release
notes, the release page, the items taken out of a window version, the hotfix
label, the freeze, the trunk merge check and the items `reviewer_reminder`
excludes as named work:

- a commit passes `approved_release`, the hotfix label and the freeze only when
  all the items of its work do, not one of them;
- an item in a done-category status whose work the deploy delivers gets the
  note and keeps its status and fix versions, and its subtasks go by their own
  commits: another product's deploy may have closed it. `skip_statuses` naming
  the sweep's `done` is a config error, for it would take that note away;
- `approved_release` refuses a ready item (in `statuses`, or in the `from` of
  a transition to the sweep's `done`) while any subtask is not in Done. With
  `prefix`, any parent status keeps its open subtasks and the parent's release
  in; without `prefix`, a subtask of a parent that is not ready keeps the
  existing parent-status refusal. A subtask is closed only in Done; Ready for
  release and reviewer statuses remain open even when the reviewer accepted
  the subtask with its parent. A subtask is judged by its parent's status and
  labels, and under `prefix` by its parent's approved version; its own fix
  version does not count. A key in `skip_keys` exempts neither the parent nor
  the subtask, a parent in `non_release_parents` holds nothing by its subtasks;
- the sweep counts such a commit for every item of its work;
- a subtask moved by a transition with `assign` stays with its assignee, named
  in a commit or following its parent, and so needs no `require_comment`: the
  reviewer checks the item. A subtask of an item in `skip_keys` is handed over
  as before, for nobody reviews a standing item.

`release_notes.jira.quiet` leaves the release note out of a subtask when
`subtasks` is true and out of an item carrying any label in `labels`; the
deploy says so in one line per item. A quiet subtask's parent gets one text
note per deploy when its key is in `project_keys` and it is not skipped or
quiet itself; the parent gets no fix version and is not transitioned. When
only quiet subtasks name it, `graft deploy check` lists it as a note-only item
from a quiet subtask if it belongs to `project_keys` and is not skipped, quiet
or otherwise left alone. The quiet item's other
release work continues as before: its fix version, move, handover, sweep and
gates. A quiet item's fix version is set with `notifyUsers=false`; Jira lets
only those who administer the project silence it, so on a 400 or 403 the call
goes again with notifications and the deploy says so. Jira has no such
parameter for a transition: a quiet item's move notifies as any other. A label
may not be empty.

graft cannot tell a key that opens the subject as a mention from work: give
such a commit the key of its own item first, or an attribute.

To check the complete Jira release version on a target, add `version` to
`approved_release` (which then requires `statuses`):

```yaml
approved_release:
  statuses: [Ready for release, Done]
  label_statuses: {internal: [Done]}
  ignore_paths: ["docs/**"]
  version:
    match: '^Product[ .]?\d\d\.\d\d\.\d\d$'
    manual: ["QA smoke on TEST passed"]
    human_check: {from: [Testing], labels: [noqa, internal]}
    refs: {version-subtasks: "2.2"}
```

`approved_release.non_release_parents` is an optional list of Jira task keys
that are used as umbrellas for work that does not ship in this target's
release. When `ticket.pattern` is configured, each key must match it. During
`graft commit`, if the commit key is a subtask of one of these tasks and any
changed path is outside this target's `ignore_paths`, graft prints a warning:
release code belongs under a subtask of the release task. Open subtasks of such
a parent do not hold a release that one of its commits goes out with. The warning uses the
parent already returned with the Jira issue; it does not make another Jira
request. Commits changing only ignored paths remain quiet. Jira commit hints
check at most five keys across the message and branch together.

The gate takes active commits since the deployed commit, including previously
withheld work, excluding reverts, reverted work and commits changing only
`ignore_paths`. For each commit's item it uses the parent if it is a subtask.
The unreleased, unarchived fix versions of those top-level items must identify
exactly one version matching `match`; an omitted `match` accepts any name.
Every such top-level item must be in that version, and every top-level item
in the version, named by a commit or not, must be in its approved status
(`statuses` plus any matching `label_statuses`). A subtask in the version is
refused by `version-subtasks`. When a commit names a top-level item with
subtasks or a subtask, all subtasks of that top-level item must be in Done, a
key in `release_notes.jira.skip_keys` included and one in `non_release_parents`
not. A subtask's own approved status does
not close it. The version must have approvers and every one must have
approved; when they have, check and deploy print `approved release: version
<name> (<id>) approved by <names>`, an approver whose name does not read
named by the account. Items in the version without code in the range also draw a warning.
With `version.human_check`, every top-level task in the version must also carry
one of its configured labels or have its latest entry into the approved status
set (`statuses` plus matching `label_statuses`) made from one of the configured
`from` statuses by an account other than the Jira token's account. If the
current status is outside the approved set and Jira marks it as done,
human-check ignores the final transition into that status and checks the
history before it. Every other move outside the approved set clears the entry
and requires a new check.
Human-check compares configured and changelog statuses without case. The
version's current-status gate compares the Jira status to its configured
approved statuses with case, so a case-only mismatch fails `version-top`.
Human-check also requires the final changelog status to match the current
status without case; a renamed or otherwise mismatched status does not pass.
Jira changelog or `/myself` read errors refuse the task and say
what failed. A configured label skips its changelog and `/myself` reads. This
check runs with the complete version check, so no active commits skip it too.
It is independent of `prefix`; `--unapproved` bypasses its refusal like the
other `approved_release` refusals.
With no active
commits the version checks are skipped. `prefix`, when set, still checks the
items' approved versions independently.

Refusals carry check IDs; `refs` optionally maps them to project rule numbers.
`graft deploy check` lists the refusals and prints the `manual` reminders even
when checks fail. It checks `graft deploy <target>` without flags but `--reviewer-agreed`, which it takes too: what it
names is what that deploy from the same branch to the same target refuses
before the deps; only the deps, the confirmation and, for an `integrations`
command with `{staged}`, the comparison the deploy script makes run during
the deploy alone. The check names, in one pass, the missing `.env` keys and
deps, a dirty tree, unpublished commits, sudo refused here, the window,
`requires`, the same-commit refusal (`--redeploy` passes it), the take-back,
the hotfix, every holding window and a `.candidate` record the hold could
not write, `commit-items`, the release version checks, the window version
contents, the review guard (`--reviewer-agreed` passes it), the freeze and
the integrations (for `{staged}`, the exceptions file); a Jira read that
fails refuses its commit or task alone. The deploy stops at the first of the
missing `.env` keys and deps, sudo refused here, a dirty tree, unpublished
commits and the window, the check that comes first; past them it runs the
rest whatever the others found and returns every refusal at once. Once one
refused (a failed read of the deployed commit and a freeze's branch refusal
too), the deploy reads no record under sudo with a password prompt: it
reads them as the check does, with `sudo -n`, and when that fails names
what it did not check; should no refusal stand beside such a read, the read
refuses as it is. The hold records its candidate only when nothing
refused; before the write the deploy runs the same writability check as
deploy check, which only runs it, so both refuse alike. The path, if it is
there, must be a regular file, with sudo or without: graft writes the
candidate through no symbolic link, a dangling one or one to a writable file
too, nor into a directory or a device (an earlier graft deploy followed such a link). Without sudo the file, or its
directory, must be writable to the deploy user; under sudo the check asks
`sudo -n -l` about the write's own command, `tee <path>`, and wants the
directory to exist and not to be on a file system mounted read-only
(`findmnt -T`; when findmnt cannot tell, `not checked: writing <path> —
findmnt cannot tell the mount of its directory`). The check writes nothing,
so what only a write shows (an immutable file, a full disk, a security
policy such as SELinux) it does not catch. When `sudo -n` wants the
password for that, it names it `not checked: writing <path> — needs the
sudo password`, and when the deploy user cannot look into the directory,
`not checked: writing <path> — its directory is not visible to the deploy
user`; in these not-checked cases the deploy leaves it to the write. The check runs the `integrations` command as the deploy
does: a command with `sudo` in it may ask for the password there too. A check that needs what a refusal failed to give is skipped and
named on a line `not checked: <checks> — closed by the refusal <refusal>`:

- the deployed commit not read: the hold, `approved_release` and the version
  checks;
- the approved release not run at all (no deployed commit recorded, the
  `.withheld` record unread): the release version checks and the window
  version contents;
- a task of the release not read from Jira: `version-select`, then as below;
- `version-select` refused: the outside_version entries and everything
  checked against the version (the membership in `version-top`,
  `version-items`, `version-status`, `version-subtasks`,
  `version-human-check`, `version-approval`); the statuses of `version-top`
  and `version-umbrella` are still checked;
- the version's item list unread: `version-status`, `version-subtasks`,
  `version-human-check`.

The same-commit refusal does not stop the rest: the check runs what
`--redeploy` would. The window version contents count the items of every
commit going out, refused by `approved_release` or not, so a refused task is
not refused again as missing from the release. A redeploy takes nothing
out, and which items the target already runs is what earlier releases took
out, which graft does not record: neither the check nor the deploy checks the
contents then, and both print `not checked: version contents — the target
already runs this commit`. With `--unapproved` the version contents are not
checked, as before. The check's final block
describes dependencies, confirmation, release note rules and configured
release effects, and ends with the deploy command.
It reads Jira to preview the delivered items when possible; if it cannot read
them, it says why. It does not write to Jira or deploy anything.
`--unapproved` bypasses refusals from `approved_release` while collecting its results; hotfixes
do not run it. The gate reads deploy rules from the branch being deployed. It
does not restore the deployed commit or Jira statuses on rollback, or judge
whether an umbrella's content is technical. The human check treats a status
change by an account other than the token's account as a review signal, not
proof of a person: agents for the same project can use one shared token.

The sweep takes the commits of the last `days` on any remote branch or on
the target, merges left out, and groups them by the item each is the work
of: the first key of its subject, or else a line of its body that is a key
alone, as graft commit adds the key of the branch, or its
`approved_release.attribute`. A key the body only mentions ("after
PROJ-12") refers to another item and counts for nothing; so does a key
that opens the subject only as a mention ("answers on PROJ-12"): graft
cannot tell it from work, give such a commit the key of its own item first.
A revert and the commits it reverts deliver nothing; a commit withheld from
the target is not on it, though its history has it.

A commit changing only the version files passes, as with the version bump after
`graft merge`.

A commit of the trunk the target does not run by history is on it by
content when, put onto the commit the target runs, it changes no file but
the version files and those `approved_release.ignore_paths` names: a
cherry-pick to a release branch, two commits taken in one, a commit of docs
alone. An item whose commits change nothing but `ignore_paths` moves saying
its work `ships nothing to <target>`: it needs no deploy. A commit that also
changes other files, taken to the target without its ignored ones, is on
it. A commit the target runs names what it took with the line `git
cherry-pick -x` adds, `(cherry picked from commit <sha>)`, one per commit:
the commits named are on the target and the pick is in the trunk once they
are, whatever shape the release needed; without the line a pick of a
change the trunk has changed further since is not recognised and stays
listed. A commit the target runs is in the trunk by content the same way.

The version checks (the item in the current version, `version-top`) leave
out a trunk commit whose work a hotfix already took to the target: a
commit P the target runs is linked to it by hash (P names it, including an
unambiguous hash prefix of at least seven characters; it carries
`(cherry picked from commit P)`; or a commit of the deploy names both), its
linked commits put onto P change nothing outside the version line, and no
line of what the deploy changes on the target comes from them, from a
merge or from a revert of the deploy (`git blame`), nor do they remove a
line the target has, change a binary file or a mode. A pick with no hash
link is named in the refusal with the way to link it: an empty trunk
commit naming both hashes. Hash links accept a prefix of at least seven
characters only when it resolves to one commit in the repository and matches
one commit in the release range.

When replay compares the hotfix port with the linked trunk work, differences
in `go.mod` are ignored only when they consist solely of version increases
for requirements already present on both sides and not covered by a replace
directive. The changed require lines must otherwise be identical, including
comments and other tokens. Differences in `go.sum` are ignored only when
they affect those same modules and the old or raised versions. A new require,
a downgrade, or any other module-file change makes replay fail.

For version checks, a line rewritten by another commit still counts as the
linked commit's work when the rewritten line came from it. A later version
raise of a `modules.latest` requirement stops the search only if that module
is required on the target; `go.sum` rewrites also stop it. A commit stays
active when the search reaches its depth limit.

Of the token owner's items (assigned
to them now or once), not in `skip_keys` (a subtask of an item there is
judged by its own key):

- an item in the `from` of the target's transition to `done`, all of whose
  commits the target runs, moves to `done` by that transition, with its
  `assign` and `require_comment` as a deploy: one without the comment stays
  held, listed, until `graft deploy handover`, where the sweep once moved
  it without either; with `approved_release`, only
  when it passes as a commit of it would (`statuses`, a version every
  approver approved), otherwise it is listed with the reason;
- a parent all of whose subtasks are done, whose work and its subtasks'
  the target runs in full, moves by the target's transition from its
  status, with its `assign` and `require_comment`, as a deploy moves an
  item, or else to `done` where Jira's move there is of the done category
  (a move whose category Jira does not give is listed, not made):
  `done: Testing` on a target before the last moves a parent whose code is
  all in its subtasks to Testing. With `approved_release.prefix`, only in
  an approved version. Work the sweep cannot place keeps the parent with a
  line: a subtask without a commit of the window (unless its status is in
  `dropped`), work a revert of the window took out, work older than `days` or
  only on a local branch; a
  withheld commit is not on the target whatever its content. A held parent
  is judged so again before any move, a deploy of its own commit too; one
  not held moves at a deploy of its own commit as any delivered item does. A held key
  later added to `release_notes.jira.skip_keys` is left alone and removed from the held record.
  A parent not started, or in a status no transition or `approved_release`
  names (Paused), is listed instead: it was put aside by hand;
- listed by hand, nothing moved: a done item with a commit outside the
  trunk or not on the target yet; an item not started (To Do), or in
  `skip_statuses` (put aside by hand: Blocked, On Hold), with commits in
  the trunk; an item in any other status (In Progress, Testing, Paused
  unless `skip_statuses` names it), all its work on the target, whose
  newest commit is `stale_days` old; a finishing item partly on the target
  with its other commits only on branches outside the trunk is listed for a look by hand with those branches.

Without `apply` the sweep only prints the moves it would make: start that
way and switch it on once the list reads right. `graft deploy sweep` moves
only with `--apply`, whatever `apply` says, and reads the commit the target
runs with `sudo -n`, the record below standing in when that needs a
password; the daily sweep reads no server
and takes the commit the last deploy or `graft deploy sweep` from this
repository recorded (in the user cache), so it waits for one of them. A
failed sweep is a warning: the deploy and the commit go on. The release
notes of a deploy with its sweep, `graft deploy handover` and a sweep that
moves take turns on a target: each holds the target's lock of its moves
(waiting and reporting every `lock.timeout`) from reading the commit the
target runs, the statuses and the held items to recording what stays held, so
none moves by what a deploy it waited for changed, moves an item another moved
or drops what another held. Only such a run records the commit for the daily
sweep; the daily sweep waits up to three minutes for the lock and reports
while waiting. If the lock remains held, it warns and defers the sweep until
the next eligible command.

### Release windows and hotfixes

```yaml
version:
  mode: file
  build_branches: ['hotfix/*', 'release/*']   # their builds are 1.2.3.1, 1.2.3.2
deploy:
  hotfix:
    branches: ['hotfix/*']      # these go out any time, from what base runs
    label: hotfix               # every item a hotfix commit names carries it
    base: prod                  # the target a hotfix branch starts from
  targets:
    prod:
      requires: test            # test holds the candidate
      window:
        days: [mon, thu]        # mon tue wed thu fri sat sun
        at: "15:00"
        until: "19:00"          # required: when the window closes
        tz: Europe/Berlin
        cutoff: {days_before: 1, at: "18:00"}   # optional: when test starts holding the candidate
      approved_release: {statuses: [Ready for release, Done]}
      merge_into_trunk: true    # optional: record the release branch on the trunk after the release
```

- Outside its window a target refuses, before `requires`, deps and sudo,
  naming the next window. A hotfix branch goes any time.
- From the cutoff until the window closes, or until the windowed target
  runs the candidate or work on top of it, the target named in `requires`
  holds the release candidate: the commit it ran at the cutoff, recorded
  beside its `deployed_sha` (`.candidate`) on the first deploy there after
  the cutoff that no check refuses, or when the hold is over. Every deploy there after the release
  in the window passes the hold, not only the first.
  Meanwhile it takes only commits on top of the candidate that revert, that
  change only the windowed target's `ignore_paths`, or that the windowed
  target already runs (a merged hotfix); a hotfix branch goes there too.
- `graft deploy cutoff <target>`, run on the trunk, prints the window, the
  candidate and the commits of the candidate that `approved_release` would
  refuse, grouped by item, with the commands that take them out: a branch
  `release/DD.MM.YY` from the candidate, a reverse patch per commit without
  the version files (`git diff <sha>^ <sha> -- . ':(exclude)VERSION' | git
  apply -R --3way --index`) and one `graft commit -m 'revert: …' -m 'This
  reverts commit <sha>.'` per item; then the deploys, and after the release
  `git merge -s ours` of the release branch into the trunk. With nothing to
  revert it prints the branch and the deploy alone.
- The printed diffs ignore `diff.ignoreSubmodules`. As `graft commit` stages
  the whole work tree, a revert that moves or removes a submodule pointer is
  followed by `git submodule update --init --recursive --checkout` (which also
  overrides `submodule.<name>.update`), and the revert of a commit that adds a
  submodule is preceded by `git submodule deinit -f`, so the submodule is
  gone rather than staged again.
- When `test_db.migrations` is set, cutoff compares migration files directly
  in that directory in the candidate with the files left after simulating the
  planned reverts. It groups files by their leading number and compares each
  number's blobs, counting two files with the same content twice. Files containing `.down.` are excluded because the up
  migrator does not apply them. If the candidate has files for a number at or
  below the highest remaining number and that number's files differ or are
  missing after the reverts, cutoff identifies the commits whose changes
  touch that number and excludes all their affected migration paths from the
  reverse patch. A path whose reverse patch does not apply on the candidate
  stays in the release and is excluded from every planned revert. If its
  number is above the highest remaining number, cutoff prints a `stays in the
  release` line explaining that it runs on prod and how to keep it from
  shipping. You can keep the migration, renumber it above the remaining
  numbers, or keep the whole task by skipping its item: its `git diff` lines
  and its `graft commit`. If excluding those paths leaves nothing in a
  commit's patch, cutoff says “nothing left to revert” and omits that commit
  from the item's graft commit. The option to keep a task whole is listed
  before any revert and names paths touched by other items that would be lost
  only in that case. Without `test_db.migrations`, cutoff keeps its usual
  output.
- A deploy from a `build_branches` branch withholds the commits a revert in
  it names: they pass now, the trunk keeps them, and graft records them
  beside `deployed_sha` (`.withheld`). Every later release checks them with
  its own commits until they pass or a revert takes them out of the trunk.
  In any deploy, a previously withheld commit that remains reverted in
  the deployed history and is absent from its tree stays in `.withheld` and is not
  checked again. Once its change is present in the deployed tree, it is checked
  again. graft matches neither content nor file renames: when a commit of
  another item brings that code back, or it returns under another file name,
  the withheld commit may go unchecked, and the restoring commit passes the
  usual release rules, exceptions included. When a withheld commit itself is
  refused, graft names its short hash and the target's `.withheld` file; remove
  that commit's line there if its change is already on the target. A version
  refusal names withheld commits only when its failed item is linked to those
  commits; unrelated or unlinked version refusals have no marker hint.
  Release notes leave out withheld commits and the reverts that withheld
  them; a withheld commit that a later release lets out gets its notes
  there, though it is outside that release's range.
- A hotfix branch must start from the commit `base` runs and every commit on
  it must name an item with `label` (a revert, or a change only to the base
  target's `ignore_paths`, passes). The window, the hold and
  `approved_release` do not apply; `requires` does. After the hotfix reaches
  `base`, graft prints how to merge it into the trunk; the next release from
  the trunk refuses until it has.
- `merge_into_trunk: true` on a target makes the deploy record a branch
  other than the trunk on the trunk once the target runs it, so that the
  next deploy from the trunk finds what the target runs among its
  ancestors: a merge commit keeping the trunk's tree, as `git merge -s ours`
  makes, pushed to the trunk's remote (`deploy.remote`, whose HEAD names the
  trunk) and then to the others, the local trunk following when it was where
  the remote was. It merges only when the trunk has all the branch's work
  by content: every commit of the branch the trunk lacks is a revert (work
  the release withheld, which the trunk keeps), picks onto the trunk
  without changing it, the version files aside, or is a port of trunk work:
  it names a real trunk commit by hash, in either commit message, and picking
  it onto that commit changes nothing outside version files. A trunk commit
  naming the branch commit must be after the branch fork; a branch commit may
  name any commit ancestral to the trunk. For a named trunk commit before the
  fork, graft checks the pick on the merge-base, so restoring an older state
  does not count as a port. A fix made on
  the branch and not in the trunk would be dropped by such a merge: the
  deploy, live by then, names those commits, says to cherry-pick them onto
  the trunk and retry the merge. The release is live by then: the deploy
  prints `deployment succeeded, trunk merge failed` and exits 3; the ticket
  journal notes `live, the merge into the trunk failed`, and the daily flags
  run as after a complete deploy. The script's own statuses are passed
  through as before, so a script that exits 3 exits 3 too, reported as `the
  deploy script failed with exit status 3; nothing recorded`: automation
  that must tell the two apart reads that line or the
  `deployment succeeded, trunk merge failed` one, not the status alone. It
  needs `deployed_sha`.
- `release_version: {enabled: true, name: "Product {dd}.{mm}.{yy}", hotfix:
  "Product {dd}.{mm}.{yy} hotfix"}` on the windowed target keeps one Jira
  version per window (`enabled` is required; false leaves the Jira versions
  alone and needs no permission, while `name` and `hotfix` still name the
  release for `release_page` and `{release}` in the target's
  `release_notes.comment`). Enabled, it needs the Manage versions permission
  (MANAGE_VERSIONS; in a team-managed project the Administrator role):
  without it every step below is an error saying so.
  - A deploy to the held target that reverts commits of the candidate moves
    their items from the window's version to the next window's (created when
    missing) and posts them no note: the version QA approves lists what goes
    out.
  - A release refuses, before deps, while the window's version lists an item
    none of its passing commits names.
  - After a release the window's version gets the build (`build <version>,
    commit <short>`) appended to its description and is released on the
    window's day; the earliest unreleased window version is renamed to that
    day when it carries another (the window moved), and created when there is
    none. Then the next window's version is created with its release date.
  - A hotfix reaching its base puts its items into the day's `hotfix`
    version (created when missing) and releases it with the build.
  Failures after the release is live print `graft: versions NOT KEPT: <why>`
  and make the deploy exit 1.
- `GRAFT_NOW` (RFC 3339), when set, is the time these checks use instead of
  the clock: for tests and for rehearsing a cutoff.

### Freeze

Add `freeze` to a release target that has `requires`; it holds that required
acceptance target while the customer reviews a Jira version. Freeze requires
`approved_release.prefix`, `deployed_sha` on both targets, and
`release_notes.jira.project_keys`. `freeze.types` allows items of those Jira
types that joined the version after the freeze. `freeze.advisory` names tasks
that must be direct deps of the frozen target, its required target, or a
top-level gate step, and must not be nested in any other task those deps or
gate steps run: a task that a gate step depends on has to come out of that step
and become a gate step of its own or a direct dep of a target. They run in configured order and failures warn and are
recorded during deploys to either target, merges and file-mode releases. Without this setting,
deploy behavior is unchanged.

For example, with `release_notes.jira.project_keys: [PROJ]`, configure both
targets with `deployed_sha`, set `approved_release.prefix: "Product "` on the
frozen target, and list `lint` among that target's or its required target's
deps (or as a top-level gate step):

```yaml
freeze: {branch: "release/{version}", types: [Bug], advisory: [lint]}
```

Quote `branch` when it holds `{version}` in a one-line mapping, or YAML reads
the braces as another mapping.

Run `graft deploy freeze <target> <Jira version>` from the trunk to cut and
push `release/{version}` and the annotated `freeze/<target>/<version>` tag.
The Jira version can be renamed while frozen; the project list is fixed when
it is frozen, so thaw and freeze again to include a new project or replace an
older tag made without version ids.
The version prefix is removed from `{version}`. While the tag is on a remote,
the required target accepts only that branch and commits naming an item in the
frozen version. A dormant entry whose `outside_version` names the frozen
version makes a subtask in it by its own fix versions a member, shipping as
the old dormant form; it lets in its exact key when neither the item nor its
parent is in the frozen version only while that version anchors it as above
(live work of it goes out, and it is unreleased, unarchived and approved).
The parent's and the subtask's own additions after the freeze are checked
first and still refuse, both when both are in the version. Items added to the version after the freeze pass only when
their type is in `freeze.types`. Use `graft deploy --past-freeze 'reason'
<required target>` to pass any of these checks; graft warns and records the
bypass. A hotfix still follows the configured hotfix checks and is recorded
in the freeze journal. Advisory tasks run on the frozen branch during deploy
and during `graft merge`; failures warn and are recorded without stopping
the operation. A successful deploy of the frozen branch to the release target
removes the freeze and journal tags from every remote only after `deployed_sha`
and the release page journal succeed. If approval collection fails, the page
is not published and the freeze remains active. If no release page is configured,
the journal is reported as having no page and `deployed_sha` is sufficient. `graft deploy thaw
<target> --reason 'reason'` ends it manually and removes the active freeze and journal tags. Before removing them, it writes an annotated `freeze-thaw/<target>/<version>/<time>` tag to each remote; inspect the tag with `git show <tag>` to read the reason later.
Existing deploy records do not preserve the previous SHA and approval results
needed to reconstruct a missing page reliably; there is no automatic page retry.

Freeze, thaw, and journal tags live on the remotes. To keep removed tags from
returning in local clones, enable `fetch.pruneTags` or set
`remote.<name>.tagOpt --no-tags` for each remote.

### Release pages

```yaml
deploy:
  targets:
    prod:
      release_page:
        parent: "123456"                 # the id of the page release pages go under
        title: "{release}: release notes" # the default; {release} is required
        fix_types: [Bug]                  # the default: these are fixes, the rest changes
        subtasks: parent                  # list (default) or group under one parent row
        technical_labels: [release-technical] # only parents with these labels use the technical row
        labels: {changes: Changes, fixes: Fixes, moved: Moved to the next release, technical: Technical changes}
```

- After a release graft publishes a Confluence page of what went out, with
  the Jira credentials (a Confluence of the same site). `{release}` is the
  window's version (`release_version.name`), the hotfix's
  (`release_version.hotfix`), or the approved versions the release took its
  items from (`approved_release.prefix`); one of them is required.
- A new page starts with a table of the release (linked to its Jira
  version), the day and the target. Then a section per build: a heading
  (`labels.build`, default `Build {version}, commit {short}`) and tables of
  the items the release took out (the ones `approved_release` passed, or a
  hotfix's labelled items) by issue type, with links, summaries and types,
  and the items of withheld commits, which wait for the next release.
- `subtasks: parent` hides subtasks and adds their parent once. Parents with a
  label from `technical_labels` use one technical row; its summary is
  `labels.technical` (default `Technical changes`). Other parents appear with
  their Jira summary and type in the changes or fixes section, or under
  `labels.moved` when their subtasks wait for the next release. With no
  `technical_labels`, every parent appears with its Jira summary and type. A
  parent Jira does not give gets the technical row without a type, and a
  warning says why.
  `subtasks: list` continues to list subtasks individually.
- With `--unapproved`, the page lists failing commits and their reasons under
  `labels.exceptions` (default `Shipped by exception (--unapproved)`). If
  a release version check fails, its affected shipped items and their reasons
  appear there too. Reverted work waits under `labels.moved`. If approval
  collection fails, the deploy proceeds but the page is not published. If no
  approved version names the page, configure `release_version` to name it.
- A title is unique in a space: a second release with the same name, such as
  a second deploy in one window, adds its build section to the page; a
  build the page lists already is left alone.
- Labels: `release`, `date`, `target`, `build`, `changes`, `fixes`, `moved`,
  `none`, `issue`, `summary`, `type`, `technical`, `freeze_journal`, `exceptions`.
- The release is live by then: a failure prints `graft: release page NOT
  PUBLISHED: <why>` and makes the deploy exit 1.

### Integrations

```yaml
deploy:
  targets:
    prod:
      requires: test
      integrations:
        command: app --print-integrations     # one integration a line
        exceptions: deploy/integration-exceptions.conf
```

- `command` runs in the environment of the target and of the one from
  `requires`, and prints the integrations each configuration turns on, one a
  line. An integration `requires` runs that this target lacks stops the
  deploy before deps and sudo, unless `exceptions` excuses it; `graft deploy
  check` compares them too, and refuses alike.
- `exceptions` is a file of `integration|reason` lines, `#` comments and
  blank lines skipped. A line without its reason, a name twice or a missing
  file is an error; an exception the comparison does not need any more (the
  target has it now, or `requires` no longer runs it) is a warning.
- A command that only the new build answers right, the build asking its own
  configuration by the rules it starts with, takes `{staged}`: `command: sudo
  -u app {staged} --print-integrations` with `running: /opt/app/bin/app`,
  the build the target from `requires` runs, as `{staged}` there. graft
  deploy then leaves the comparison to the deploy script, which calls
  `graft deploy check-integrations <uploaded build>` once the build is on the
  target and before it switches to it; graft records the deploy only after
  that call passed for the commit being deployed. Then `graft deploy check`
  and the deploy before deps read the exceptions file only.
  For `{staged}`, the marker in `.git/graft-deploy` must be a regular file or
  absent; check and deploy refuse alike if that path is a directory or a link.

### Version modes

- **file**: the version lives in `version.file`. `graft commit` bumps it
  (patch by default) together with every `sync` file; each must exist and
  contain the version, or the bump fails before anything is written. The
  checks verify in the index that the sync files agree with the version file,
  which catches a hand-resolved merge conflict. `graft release` tags the
  committed version.
- **git-tag**: no version file; versions are annotated tags `v<X.Y.Z>`.
  `graft version` prints `git describe` from the highest version tag reachable
  from HEAD, or `no version tags yet (HEAD <hash>)`. `graft release` tags the
  next patch (or `--minor`, `--major`, `--version X.Y.Z`); with no version tag in
  the history the first release is **v0.1.0**. A HEAD that already carries a
  version tag is refused, unless `--version` names the new one: a release run
  after a commit that failed would tag the same code again. Tags that are not
  plain `vX.Y.Z` (such as `v1.0.0-rc1`) are ignored. On an already-released
  refusal, graft suggests `git push --no-follow-tags -- <remote>
  refs/tags/<tag>` for each local version tag on HEAD. The command only pushes
  that tag: pushing the same tag is a no-op, and Git rejects a tag that points
  to a different object without force.
- **none**: no version at all.

`graft release` keeps to Go's major version rule for a Go module: a version
v2 or later is taken only from a module path ending in `/vN` (`.vN` for
`gopkg.in`), a v0 or v1 version only from a path without it. The module is the
`go.mod` at HEAD that Go reads the tag from: the root one for the tag prefix
`v`, `dir/go.mod` for `dir/v`. When the release version does not match the
module line (`module example.com/proj` and v2.0.0, or v2.0.1 after a v2.0.0
tag was already pushed), release refuses before the raise, the release commit
and the tag, in both modes and with `--version`, and names the version, the
current path and the one it needs (`example.com/proj/v2`): change the module
line and the imports of the module's packages to that path, commit, then
release again. Without a `go.mod` there, with another tag prefix or a
four-part version, nothing is checked.

`graft release` only tags a HEAD that every push remote already has. On a
branch, it first pushes that branch to the remotes whose branch lacks HEAD
(a branch fast-forwarded to pushed work), asking the remote when the clone has
no copy of its branch; a branch that is already there, behind its remote, or
absent from the remote is not pushed. A remote branch that moved past HEAD
since the last fetch is not known to hold HEAD: its push is rejected. A failed
branch push leaves no tag: when the remote rejected it, fetch, bring the branch
up to date and release again.
In `git-tag` mode, release runs the full gate before pushing or tagging. It
records HEAD and the tree and environment inputs, then checks them again under
the release lock. If they changed during the gate, it retries up to three
times; after three changing attempts it asks you to run release again. A red
gate never pushes or creates a tag. In `file` mode, the gate runs as part of
the release commit before its branch is pushed.

### Checks

- **Secrets**: the staged content of added and modified files is scanned line
  by line for PEM private keys, AWS access key ids, `PGPASSWORD=` assignments,
  quoted `sk_live_`, `re_`, `GOCSPX-` keys and quoted JWTs, GitHub
  (`ghp_`, `github_pat_`), Anthropic (`sk-ant-`), OpenAI project (`sk-proj-`)
  and Slack (`xoxb-`, `xoxp-`, `xapp-`, `xwfp-`, with a random part of 20 characters or more) tokens, plus `extra_patterns`,
  which a finding names by number (a literal pattern is the secret itself). Findings name the file, line and kind, never the secret.
  Secret filenames are refused too: `.env`, `.env.*` except `.env.example`,
  `.env.sample` and `.env.template`, `*.pem`, `*.key`, `*.p12`, `*.pfx`,
  `id_rsa*` and `id_ed25519*` except names ending in `.pub`. These findings
  show the path and `secret filename`; the value is not included in the output.
  Exempt a path with the same `checks.secrets.exceptions` entries used for
  content findings; for example, `- path: 'config/.env.production'` with a
  required explanatory `reason` exempts that file from the secrets check.
  Binary contents are skipped. Files already committed are not rescanned.
- **Large files**: a binary file (NUL byte in the first 8000 bytes, git's own
  test) is refused unless its extension is in `binary_extensions`; binary
  files over `max_binary_bytes` and text files over `max_text_bytes` are
  refused, and so is a symlink to an absolute path (`/x`, `C:\x`), which
  leads into this machine and nowhere in another clone: one made by mistake
  inside the tree is staged by a commit that stages all.
- **Ignored sources**: a commit that changes a `.gitignore` fails when a
  source file is hidden now and was not under HEAD's rules (its regular
  `.gitignore` files and `info/exclude`, asked with `git check-ignore
  --no-index` in an empty repository under the repository's
  `core.excludesFile` and `core.ignoreCase`): a rule added, repeated after its
  negation or moved counts
  by what git does with it. Without staged `.gitignore` changes there is no
  tree scan. Each finding names the rule's file, line and pattern. Git reads
  ignore rules from the worktree, so when a `.gitignore` is staged, every
  `.gitignore` in the scanned directories must match the index. An untracked,
  ignored, changed or missing `.gitignore` (its directory gone too) fails the
  check, and so does a symlinked one: git reads no rules through it and warns,
  so what it hides cannot be told. An untracked one hidden by a rule of its own
  and without a `!` rule passes: it cannot be staged, and its rules count for
  nothing here, only those the commit holds. A missing `.gitignore` marked
  `skip-worktree` is read from the index. Excluded directories
  and nested repositories are skipped. `graft check --ignored-sources`
  audits all current ignore rules, even without `.graft.yaml`; an explicit
  audit runs even when the commit check is disabled. A literal rule naming the
  exact file is treated as intentional. Ignored directories
  are traversed except nested repositories, configured exceptions, and generated
  directories `node_modules`, `.next`, `.nuxt`, `.svelte-kit`, `.turbo`,
  `__pycache__`, `.venv` and `.git`. `out`, `dist` and `build` are skipped
  only next to a `package.json`; generated `next-env.d.ts` is skipped too.
  Test reports are not excluded by default. Extensions and path exceptions
  can be configured under `checks.ignored_sources`.
- **Reverts**: a commit must not silently take back merged work, a tree from
  an old base committed on a fresh parent say. For each staged file and each
  of the `depth` recent commits of HEAD's first-parent line that changed it:
  when that commit's diff of the file applies to the staged tree and did not
  apply to HEAD's, the file takes it back, a deleted file as much as changed
  lines. A revert that is meant names the commit (7 characters of its hash
  or more, the short form git prints) or the file in the message; `git revert` names the commit, and in
  a rebase, merge, cherry-pick or revert the message git prepared counts.
  Moves, the version files and `exceptions` do not count, nor does a file
  taken out of the index that stays on disk and that `.gitignore` ignores
  (`git rm --cached` and a rule, as the hint for a committed file says), or
  whose folder an ignored symbolic link replaced that still reaches it. A
  file whose folder a plain file or a symbolic link .gitignore does not
  ignore replaced, or that a folder replaced, is taken back: the commit loses
  it. A partial take-back, part of a commit's diff of a file, is not seen.
- **Leaks**: with `leaks` in the user config, a commit to a repository that
  has a remote under `public_remotes` is checked for private names in the
  lines it adds and in its message; a line the commit removes elsewhere,
  in the same or another file, is moved, not added. A remote under
  `private_remotes` is private even under a public prefix. The lists live in the user config, never
  in the public repository:
  - **names**: camel-case functions, methods and types of at least
    `min_name_length` characters declared in `private_sources` (parts of test
    names included, the test's own name not). A name the public Go code in
    GOROOT and the module cache also uses is common and dropped; modules under
    `public_remotes` or `private_remotes` and the private sources' own
    modules do not count as public code. The first run indexes the module cache, later runs only the
    new modules (`<user cache dir>/graft/leaks`). A name the repository
    declares at the top level of its own non-test Go code (a function,
    method, type, variable or constant) is its vocabulary; a mention in
    tests, fixtures, comments, docs or the message is a finding.
  - **terms**: every match of a `terms_file` regexp.

  A finding names the file, line and the name or term. Only the files git's
  diff shows as text are checked (graft does not pass `--text`): a binary
  file, and a text file that `.gitattributes` marks `-diff` or `binary`, is
  skipped. A picture's metadata (PNG text chunks, EXIF, PDF XMP) is not
  read either, unless the file has a diff driver with `textconv` (a `diff=`
  attribute in `.gitattributes` and the driver's command in any git config,
  the repository's too): the check of a commit graft makes reads the staged
  diff with that driver's text, of any file it opens, while the pre-push
  hook and `graft leaks` read the commits' raw diff without it. Binary files meet the large files check
  instead, in the checks of a commit graft makes (`graft commit`, `--amend`,
  `graft check`, the pre-commit hook): the pre-push hook and `graft leaks`
  do not run it.
  A line containing
  `graft:leak-ok <reason>` passes; `leaks.allow` passes a name or term
  everywhere. `graft leaks <revision>…` runs the same scan over existing commits,
  including merge messages and lines introduced while resolving or editing a
  merge. Merge lines are found with Git's remerge diff, which compares the
  recorded merge with Git's automatic merge and excludes ordinary changes
  already present in either branch; scanning merge commits requires Git 2.36
  or newer. Git does not remerge an octopus merge (more than two parents), so
  `graft leaks` stops with an error naming it. Pass any `git rev-list`
  revisions as separate arguments; for example, `graft leaks --all` scans all
  branches and tags. `graft init --global` installs Git's global `pre-push`
  leak check and `pre-commit` hook. The pre-commit hook refuses raw commits in
  repositories with `.graft.yaml`, unless `graft init` has already installed
  the local hook there. Its command tests for `.graft.yaml` at the top of
  the work tree in the shell and starts graft only there, so a commit in any
  other repository, a test's scratch one with a stub `graft` on its PATH too,
  runs no graft. A test that commits raw into a scratch repository with
  `.graft.yaml` sets `GIT_CONFIG_GLOBAL` to a file of its own (or
  `/dev/null`). Git 2.54 or newer is required. The leak check checks
  the push URL and objects currently at that
  destination. Findings stop the push. `git push --no-verify` knowingly skips
  hooks. Set `leaks.github_visibility: true` in the user config to ask `gh`
  for GitHub repository visibility. Private and internal repositories are
  treated as private. If `gh` cannot answer, the check treats the target as
  public and explains why. A clone has no pull request refs (`refs/pull/*`) unless
  they are fetched: `git fetch origin '+refs/pull/*:refs/pull/*'` first.

## Worktrees

`graft worktree archive [--trunk <ref>] [--name <slug>] --reason <text> <branch>`
saves a rejected branch as an annotated `archive/<slug>` tag on every push
remote, then removes its worktree and the branch here and on the remotes. Every
step first saves and then removes: what fails leaves the worktree, the branch
and its copies, and the repeated command goes on from there.

- The branch may have no worktree, and may be only on the push remotes, at one
  commit. With `worktree_clean.authors` in the user config (below), a commit
  outside the trunk by another author refuses the branch before the tag; a branch
  that is only on a remote needs that list.
- Uncommitted and untracked files are saved before the tag in the local ref
  `refs/graft/archive/<slug>-draft`, which graft pushes nowhere: its tree is the
  files, its first parent HEAD and its second one the index. `git show
  --first-parent <ref>` shows it, `git switch --detach <ref>` brings it back, `git
  update-ref -d <ref>` drops it. A ref with other content is not overwritten: give
  another `--name`. A changed file git stores with other bytes (a filter, an
  end-of-line conversion) refuses the branch.
- A worktree stays, before the tag, when it is locked, a process works in it, or
  it holds what neither keeps: ignored data, an operation in progress, files
  hidden from git status, nested worktrees, submodules or repositories, commits
  only its own refs reach. Right before the removal it is looked at again, and
  one that changed meanwhile stays.
- The branch on a remote goes when it is in the trunk there, or when the tag on
  that remote holds it, its commits outside the trunk are all by
  `worktree_clean.authors`, it is no `release/` or `hotfix/` branch, and no open
  pull request uses it. A remote whose pushes go to other URLs than it reads keeps
  it. Otherwise it stays, and the line says why. With
  `--trunk` the branches of the remotes are left alone.

`graft worktree archive --list [<RE>]` lists the archive tags and the local
drafts with their reasons.

`graft worktree add [--trunk <ref>] <branch> [<base>]` makes a worktree at
`<user cache>/worktrees/<repository>/<branch, / as ->` (`~/.cache` on Linux),
out of the directory the repositories live in, on the branch: a new one from
`<base>`, by default the trunk (below), or the existing one. Use `--trunk` to
select the starting ref when no `<base>` is given; `--trunk` and `<base>` cannot
be combined. A newly created branch does not track its starting ref; its first
`graft commit` push sets the first configured push remote as its upstream. If
the push is rejected, its retry command keeps `--set-upstream`. Existing
branches keep their upstream. A relative path in
go.work's `use` and `replace` or go.mod's `replace` that leads out of the
repository (`../kit`) is linked at the same place beside the worktree, so the
worktree builds as the repository does; a link already there must lead to the
same directory, or nothing is made.

A checkout lacks what git does not track: the local setup (`.env`) and the
files the project generates. `worktree` in `.graft.yaml`, as the branch has
it, brings them in, so the gate and the tasks run in the new worktree as in
the main one:

```yaml
worktree:
  copy: [.env, oracle/]      # files or folders of the main worktree, copied with permissions
  setup: [generate-config]   # tasks run in the new worktree after the copy
  link:
    - key: [frontend/package-lock.json] # matching files identify shared dependencies
      paths: [frontend/node_modules, frontend/admin-app/node_modules]
      setup: frontend-deps    # run when a key differs or a directory is missing
  disposable: ["*.stamp", frontend/dist] # ignored paths that can be regenerated
```

`graft worktree clean` takes `copy`, `link[].paths` and `disposable` from the
trunk's `.graft.yaml`, so the template applies to cleaning when it is in the
trunk. If that file is absent from the trunk, only the built-in list applies.
For `worktree.disposable`, a pattern without `/` matches that
component at any depth; a pattern with `/` before its end is rooted at the
worktree root and also matches paths below the named folder, so a leading `/`
roots a name: `/config.yaml` is that file at the root only. A pattern ending in
`/` names a folder and not a file of that name: `out/` is any folder `out`,
`/out/` that folder at the root. A file under `worktree.copy` goes
with the tree only while it matches the main worktree's: one changed since, or
one the main worktree lacks, is the tree's own data, and a tree whose setup
rewrites a copy names it in `disposable` too. `disposable` comes first.

`worktree.copy` accepts an untracked file or folder, with or without a trailing
`/`; folders are copied recursively with file permissions and symbolic links
preserved. Special files such as sockets and FIFOs cannot be copied. A copied
file counts as tree data only when it differs from the main worktree or the
main worktree no longer has it.

For each `link` group, `add` links its untracked directories to the main
worktree when all key files match and all directories exist there. Otherwise,
it runs the group's setup task in the new worktree, once for all the groups
that name it, before the tasks of `setup`; a group whose key matches but
whose setup runs for another group is not linked either (`not linking
<paths>: graft <setup> installs it with another group`). A group needs
`key`, `paths` and `setup`; a path the checkout tracks is an error. A
directory link the system does not make is warned and the group's setup installs instead. A setup task run
in a worktree, on its own or as a dependency or step of another task, first
removes its groups' links to the main worktree (links there only, never a
directory), so it installs into the worktree, not into the main one. `graft
gate` in a worktree warns, one line a path, of
a link whose group's key file now differs from the main worktree's:
`worktree.link <path>: a link to the main worktree, but <key> differs from it:
run graft <setup>`; the gate goes on.

A file of `copy` missing in the main worktree, or one the checkout has
(tracked), is an error, and so is a failing `setup` task; the worktree stays,
for the fix and a rerun of the task there.

`graft worktree stale` reports changed files older than `--uncommitted` and
commits not merged into the local trunk older than `--unmerged`; `--trunk`
selects the local ref when it cannot be resolved automatically. With `--here`,
it checks only the current Git worktree for both kinds of stale work; outside a
Git worktree `--here` exits 2. Without `--here`, it checks the
main worktree, registered worktrees and worktrees under
`<user cache>/worktrees`, the same root used by `graft worktree add`; repeat
`--in <directory>` to scan more catalogs. Its content comparison can create
unreachable Git objects, as the `worktree clean` report does; it does not
change refs, the index or worktrees. Deleted files have no current mtime and are skipped; files inside
submodules are checked using the submodule's own status. Files copied by
`worktree.copy`, ignored by Git, count as changed when they differ from the
main worktree's copy or were added inside a copied directory, unless
`worktree.disposable` names them; when the main worktree's `.graft.yaml`
cannot be read, this check is skipped for that repository with a note and the
command exits 2. If no local trunk can
be resolved, unmerged work is skipped for that repository with a note and the
command exits 2. It prints `nothing stale` and exits 0 when there are no
findings, or exits 1 when it finds stale work.

`graft worktree clean` lists every worktree but the main one and every local
branch no worktree holds; with `--apply` it removes the ones whose work is in
the trunk. On SIGTERM or SIGINT, cleanup stops between repositories:

- the trunk is `--trunk`, or the HEAD branch (`refs/remotes/<remote>/HEAD`) of
  `deploy.remote`, or of the only remote, or with several remotes the HEAD
  branch `<remote>/<b>` of the one the local branch `b` tracks (none or two
  such remotes is ambiguous, and asks for `deploy.remote` or `--trunk`);
  every remote is fetched first;
  without a remote it is the local `main` or `master` when only one of them
  is there, else the branch of the main worktree, and `--trunk` is needed
  only when both are there and the main worktree is on neither (the same
  trunk serves `add`, `sync` and `deploy sweep`);
- in work, left alone: locked (`git worktree lock --reason`, the reason
  shown), a process works in it (its working directory or a file it has open
  there, read from /proc, so Linux only), used within `--min-age` (its HEAD
  reflog, and the changed files' times when there are uncommitted changes),
  or uncommitted changes the trunk lacks, those files named. A tool that
  runs in a worktree in turns, with pauses where no process is there, locks
  it for the whole job and
  unlocks it when the job is done: between the turns nothing else shows the
  worktree is taken, and `git worktree remove` refuses a locked one too;
- in the trunk: merging it into the trunk (`git merge-tree --write-tree`)
  gives the trunk's tree, the version files graft bumps aside; or, when every
  commit the trunk does not reach has its subject there, each of them has its
  patch there too, as for a remote branch below: a rebased or cherry-picked
  commit whose lines later ones changed. A merge commit and a commit that
  changes nothing but the files left aside keep the branch; a worktree with
  uncommitted changes goes by trees only, its HEAD too. Ancestry is no
  measure: a rewritten commit has another hash. Uncommitted changes and
  untracked files (ignored ones aside) count as a commit on HEAD: when the
  trunk has them by content, merged there by other commits, the worktree
  goes as a clean one, after a second look that nothing changed since the
  check;
- with `--trunk`, remote branches are left alone; otherwise the project trunk
  name is checked on each remote;
- a worktree is removed with `git worktree remove` (`--force` for one whose
  uncommitted changes are in the trunk), then its branch, and the branch of
  the same name on every remote only when its live head is an ancestor of that
  remote's live trunk or is in it by content (below). The live branch, trunk and HEAD are read together just
  before deletion; the branch is deleted with `--force-with-lease` on its
  checked SHA. New branch commits keep it, listed as `kept`; one deleted there
  during the run is listed as `already gone`, no error. A force-push of trunk
  or server-side change to symbolic HEAD between that read and the branch
  deletion can still leave a branch deleted after its trunk or HEAD changed;
  both races are outside this guarantee;
- a remote branch is in the live trunk of its remote by content when merging
  it gives the trunk's tree, as above, or when each of its commits has the
  patch id (`git patch-id --verbatim`, so whitespace counts) of a commit of the
  trunk after their merge base, the version files, `go.mod` and `go.sum` aside:
  a rebased or cherry-picked commit is in the trunk though later ones changed
  or reverted the same lines. It is removed only with all of this: `authors` of
  `worktree_clean` in the user config name the author of every commit the trunk
  does not reach (the committer does not count); none of those is a merge or
  changes nothing but the files left aside; its name does not start with
  `release/` or `hotfix/`; no local branch of that name stays; and no open pull
  request of any host it is pushed to comes from it or goes to it. GitHub is
  asked by `gh`, another host by its command of `open_prs`, each remote once a
  run; a host that could not be asked, a list gh may have cut and a fork, whose
  pull requests are open in its parent, keep the branch (`kept`). The branch
  and the trunk are read again before the deletion. A branch whose commit
  subjects are all in the trunk but whose content is not is a `check`, as below;
- ignored files keep a worktree for a look and name the data that would go
  with it. Move the data or list regenerable paths in `worktree.disposable`;
  `node_modules` and the other build and tool caches are skipped, so a file
  inside `node_modules` does not count as data. A broad pattern can hide data:
  choosing what the project can regenerate is the project's decision;
- a submodule whose folder holds anything keeps its worktree for a manual look
  inside it, as git status does not look there, and so does a deinitialized
  one, whose commits stay in the worktree's git dir. An empty folder of a
  submodule never initialized in that worktree does not keep it;
- ignored data changed within `--min-age` is listed as `in work`;
- one worktree failing does not stop the run or change the exit code: it is
  listed as `check` with the reason, `not removed` while git still lists it,
  `not fully removed` when git let it go with files left on disk: the next run
  does not mention that folder, and `removed, its branch stays` when only the
  branch could not go;
- the rest is listed: `unmerged` with the lines or conflicts it adds, and
  `check` when its commit subjects are all in the trunk but its content is
  not: it looks merged, a look decides.
- `--in <directory>` (repeatable) checks immediate subdirectories in
  alphabetical order when each has `.graft.yaml` and a `.git` directory;
  worktree directories and other entries are skipped. It cannot be combined
  with `--trunk`, since each repository chooses its own trunk. Each repository
  has a heading; the summary line then counts repositories, removed (without
  `--apply`, would remove) worktrees and branches, in work, unmerged, to check
  and failed, and each failed repository follows on a line with its reason. A
  failed repository does not stop the scan; the command exits 1 if any failed,
  otherwise 0.
- An in-progress rebase, merge, cherry-pick, or revert leaves the worktree
  listed as `in work`. A non-waiting lock in the common git directory prevents
  two clean runs from changing one repository at once; a repository already
  being cleaned is listed as `skipped` and does not fail the command.
- with `--apply`, the golangci-lint caches (see Tasks) of work trees that
  are gone, in any repository, are removed too.

`graft worktree check <path>` answers for one linked worktree, for a tool about
to remove it: exit 0 when nothing would be lost, 3 when something would go with
it, anything else when it could not tell: a folder that is not the top of a
linked worktree, a `.git` leading to another tree, a folder it could not read, a
HEAD or reflog naming a missing object, a config blob a partial clone lacks. What it counts as lost:
the content of HEAD and its commits, the index, and the working tree, each
compared with the trunk by the rules of `clean` (a state already present in the
trunk by content does not hold the tree); ignored and submodule data by the
rules of `clean`; a rebase, `am`, merge, cherry-pick, revert or bisect under
way; commits only its own refs reach, a deleted branch's by the reflog;
files marked assume-unchanged or skip-worktree that are on disk; and a worktree
inside it. It reads the rules from the trunk as last fetched, found by the main
worktree's config: fetch first for the latest. It answers for `<path>` whatever
`GIT_DIR` it is called with, does not reach a remote and removes nothing. Like
`clean`, it drops what `git rev-parse --local-env-vars` lists, so a hook's
`GIT_DIR` does not answer for another tree: a setting only in `git -c` or
`GIT_CONFIG_COUNT`, and objects only in `GIT_ALTERNATE_OBJECT_DIRECTORIES`, do
not reach it. It
takes no age: `newest` is there for the caller to weigh. A lock or a process
working in the tree is not data. The text answer includes the hold reason.
`--json` prints one object: `path`, `clear`, `operation`, `detached_commits`, `changes`,
`hidden_changes`, `nested_worktrees`,
`submodules`, `roots` (`name`, `directory`, `files`, `bytes`, `partial`),
`more_roots`, `files`, `bytes`, `limited`, `newest`. Decide by the exit status or
`clear`: `changes` and `detached_commits` can be nonzero when `clear` is true;
they describe the tree, while `clear` is the verdict. Names are for a person,
with a name that is not UTF-8 blurred, and `submodules` holds descriptions as
well as names. The walk stops at 1000 files:
then `limited` is true and the totals are lower bounds. `newest` is left out when
no ignored data was found and when the walk stopped, for the age of the rest is
unknown.

For all repositories directly under a directory, a systemd user service and
timer can run clean daily (systemd does not look in `~/bin`, hence the absolute
path; a failed repository marks the unit failed, `journalctl --user -u
graft-worktree-clean` shows which; `KillMode=mixed` sends the stop signal
to graft alone, which ends the git it runs and stops before the next
repository, where the default would stop that git midway too;
`IOSchedulingClass=idle` does not reach the cgroup, so `IOWeight=10`, the
weight of graft's heavy slice, keeps its deletes behind other work when the
disk is contended):

```ini
# ~/.config/systemd/user/graft-worktree-clean.service
[Service]
Type=oneshot
ExecStart=/absolute/path/graft worktree clean --apply --in %h/projects
KillMode=mixed
Nice=10
IOSchedulingClass=idle
IOWeight=10
```

```ini
# ~/.config/systemd/user/graft-worktree-clean.timer
[Timer]
OnCalendar=daily
Persistent=true
OnStartupSec=15min

[Install]
WantedBy=timers.target
```

`Persistent=true` records the time a run started, not that it finished: a run
that a reboot or a stop of the user's service manager cuts short counts as
done, and the next one comes a day later. `OnStartupSec=15min` runs it again
15 minutes after every start of the service manager; a second run in a day
finds nothing left to do.

`graft worktree sync [--trunk <ref>] [--push]`, run in a worktree, moves its work onto
the fresh trunk: it fetches every remote, rebases the branch's own commits
onto the trunk (found as for clean) and brings the uncommitted changes back
uncommitted, untracked files left where they are (`git rebase --autostash`).
Nothing is committed or pushed by default, so a worktree is synced in the
middle of its work without a temporary commit past the hooks. Add `--push` to
update the current branch's upstream after a successful sync, using
`git push --force-with-lease`; with several remotes, only the upstream remote's
copy of the branch is updated. The upstream must name the same branch as the
worktree; make the first push with `git push -u <remote> <branch>`. Sync refuses
if the upstream has commits absent from the branch and its reflog. With
`--push` the trunk must be a branch (local or `<remote>/<branch>`), and sync
refuses before rebasing when the worktree branch is the trunk or the branch
the server's HEAD names (read with `git ls-remote --symref <remote> HEAD`),
or when that HEAD cannot be read or names no existing branch. These checks
use the remote's fetch URL; a `pushurl`, a second `url` or `pushInsteadOf`
is not checked, and branch names are compared case-sensitively. Uncommitted changes that
conflict with the trunk are left with their markers and kept in the stash
too (resolve, then `git stash drop`); a commit of the branch that conflicts
stops the rebase (`git rebase --continue` or `--abort`); an untracked file
the trunk adds stops it before anything changes.

When a rebase conflict is only in one module's `go.mod` and `go.sum`, sync
resolves it if both sides raised the same `modules.latest` requirement. With
user setting `modules.foreign_go: true`, it also resolves raises of other
existing requirements when each side's move is one the foreign raise itself
makes (same major, not `+incompatible`, not from a release to a
pseudo-version); on a branch held by `modules.hold_branches`, `deploy.hotfix.branches` or
`version.build_branches`, only `modules.latest` requirements qualify. The
higher version wins. With `foreign_go`, a higher trunk version wins over a
lower manual pin on the worktree branch too; to keep a pin, hold the branch
with `modules.hold_branches`. Sync starts `go.sum` from onto, then runs `go mod
download` and `go mod tidy`; a vendor manifest or tidy changes outside the
raised require lines leave the rebase stopped.

## Go build cache

The go command keeps a build cache entry for five days after its last use and
gives no way to shorten that; on a machine that builds many projects and
worktrees the cache holds days of builds nobody will repeat. `graft gocache
trim` removes the entries of `go env GOCACHE` unused for longer than
`--older` (25h by default: a day, plus the hour go waits before it marks an
entry used again), the way go's own trim does: files `<hash>-a` and
`<hash>-d`, and directories `<hash>-d` with the executables `go run` and `go
tool` built, in the subdirectories `00`…`ff`. The fuzz corpus and the cache's
own files stay, and a directory without the README go writes there is
refused. Without `--apply` it only reports what it would remove and what it
keeps. A removed entry is a cache miss: go rebuilds the package the next time
it is needed, so a project not built for a day builds cold once, and a
project in use stays warm. With `--apply`, graft removes entries in batches
of up to 1000 entries or 256 MiB (an entry bigger than that is a batch
of its own). Set `--batch-sync fs` or `GRAFT_GOCACHE_BATCH_SYNC=fs` to sync
the cache filesystem after each batch; `none`, no sync, is the default: on a
filesystem shared with other work, such as btrfs `/home`, that sync flushes
everyone's dirty data and stalls small writes for seconds. An empty
environment variable uses the default, and the flag overrides the
environment. Before a batch it waits until `Dirty` plus
`Writeback` in
`/proc/meminfo` is below 64 MiB (where the system reports it: Linux) and
the machine is calm by the busy check for disk pressure, writeback,
memory pressure while swapping, and `busy --quiet`; CPU is not a constraint
because trimming is already-running work whose added load is on the disk.
`--max-wait` (2h by default) bounds the total wait; when it expires, graft
reports what remains for the next run. Without `--apply` it reports the
would-be removals immediately. Each applied batch logs its start time, entry
and byte counts, unlink and syncfs times, the sync mode, and time spent
waiting to stderr; the final summary also reports the sync mode.
Trim also starts a normal-priority write probe in a separate systemd user unit;
it logs operations over 250ms, reports stuck writes each second, and prints a
latency summary. Set `GRAFT_GOCACHE_PROBE=off` to disable it, or set a program path to replace `systemd-run` with that program and the same arguments. Run it daily from a timer,
for instance a systemd user unit with `ExecStart=` the absolute path of graft and `gocache
trim --apply`, and `OnCalendar=daily` with `Persistent=true` and
`OnStartupSec=15min`, as for the worktree cleanup: systemd does not look in `~/bin`. Set
`TimeoutStartSec=12h` as well: a timer does not start a unit that is still
active, so a hung run would hold off every later one. A run stopped this way
fails the unit and exits at the end of its batch, without the summary line, and
the next run removes the rest. Give it `Nice=10`, `IOSchedulingClass=idle` and `IOWeight=10` like the cleanup unit.

Keep the daily 25h trim: its age preserves cold builds for projects that were
not used for roughly a day. For low-space emergencies, add a second systemd
user timer with `OnCalendar=hourly` and
`ExecStart=<absolute-path-to-graft> gocache trim --apply --free-below 80G --older 6h`.
While the filesystem containing `go env GOCACHE` has at least 80 GiB available
to the unprivileged user, graft checks free space and exits without walking
the cache. Below the threshold it trims entries unused for 6h and reports
available space before and after. The shorter `--older` age makes projects
that have not been built for those hours cold again; the threshold should be
chosen with that tradeoff in mind.
A `gocache trim` run that is going to walk the cache first takes a lock beside
it (`<GOCACHE>.graft-trim.lock`), so trims of one cache run one at a time; a run
whose `--free-below` is already met exits before the lock. After waiting for the
lock, it checks `--free-below` again and skips the walk if enough space is
available.

## Go module cache

`graft gomodcache trim --root DIR... [--older 14d] [--apply]` reports old
module cache versions that are not needed by any `go.mod`, `go.sum`,
`go.work` or `go.work.sum` found below the supplied roots. Repeat `--root` for
each project tree. A checksum for `example.com/m v1.2.3/go.mod` protects the
whole `example.com/m@v1.2.3` cache version, and the `go` and `toolchain`
lines of a `go.mod` or `go.work` protect the `golang.org/toolchain` version
they select. The scan also reads the live worktrees of every Git repository
holding a `go.mod` (from `git worktree list`; a failing git stops the command
before anything is removed) and the directories that symbolic links below a
root lead to when those lie below a root or such a worktree, each tree once.
A link to a directory outside them, such as `var/run -> /run` in a container
layer, is not followed and gets a `skipped` line. Vendor trees,
`node_modules` and nested Git metadata are skipped. A directory below a root
that the user may neither list nor search, and a module file the user may not
read, are skipped with a `skipped` line: go run by the same user cannot read
them either. Versions only such a directory names may be removed, since no
build of this user can read the module files that name them. A directory
the user may search but not list stops the command, since go can open a file
in it by name. A `go.mod` or `go.work` that does not parse is named in a
`skipped` line, and every module it mentions keeps all its versions. Without
`--apply`, the command only reports candidates.

Applied removals take Go's download lock of each version and leave lock
files in place. Before the extracted directory goes, a `<version>.partial`
mark is written beside the version's download files, as go writes one
during extraction, and removed once the directory is gone: a removal stopped
inside the directory leaves a copy go extracts again instead of building
from. The cache filesystem is synced after bounded batches. The command
requires at least one root and serializes trims of the same module cache
with a lock beside it. A `golang.org/toolchain` version whose `bin/go` a
running process executes is kept. Processes whose executable the kernel does
not show (other users' processes and this user's non-dumpable ones, such as
`systemd` or `ssh-agent`) cannot run a toolchain from this cache and are
passed over. Any other failure reading `/proc` stops the command before its
first removal; one met later keeps that toolchain version with a `skipped`
line.

For example, save these as `graft-gomodcache-trim.service` and
`graft-gomodcache-trim.timer` in the systemd user unit directory:

```ini
[Unit]
Description=Trim old unused Go module cache versions

[Service]
Type=oneshot
ExecStart=<absolute-path-to-graft> gomodcache trim --root /srv/projectA --root /srv/projectB --apply
TimeoutStartSec=12h
Nice=10
IOSchedulingClass=idle
IOWeight=10
```

```ini
[Unit]
Description=Daily Go module cache trim

[Timer]
OnCalendar=daily
OnStartupSec=15min
Persistent=true

[Install]
WantedBy=timers.target
```

Use the absolute path to graft because systemd does not search `~/bin`.
`TimeoutStartSec` matters as for the build cache trim: a timer does not start
a unit that is still active, so a hung run would hold off every later one. A
run stopped this way leaves every version whole or absent, and the next run
removes the rest.

## Development

`admissions.jsonl` records the `past_load` reason on an admitted override, along
with the measurements available on that admission. The task and step records
in `stats.jsonl` carry the same `past_load` field. An admission the rush mode let
past the CPU load limit has `rush`, `rush_project` and `rush_ticket` in
`admissions.jsonl` instead; `stats.jsonl` keeps the field of the key.

graft builds, tests and commits itself through its own `.graft.yaml`:

```sh
go run . smoke     # the gate's task: glint, the tests but the docker container ones; go vet and gofmt are the gate's own steps (go run . vet, go run . fmt-check alone)
go run . all       # the gate (go vet, go fix, smoke) + race, the docker tests included
go run . install   # ~/bin/graft, after the pilot's gate (see Install)
go run . commit -m "..."
```

Run `go run . test` or `go run . test-race` from this checkout. The first
step sets `GRAFT_TEST_PG_DSN` and `GRAFT_TEST_DOCKER` to empty strings.
With `remote: true` the user's `remote_heavy` policy can send that step to
a host without PostgreSQL or Docker. The local step uses `remote: false`,
`test_db: true` and `GRAFT_TEST_DOCKER=1`.

The local step checks `{go_skips}` against the packages with test files
reported by `go list`. A missing package result fails the suite. A skipped
package or one with no test results runs in full here. Otherwise a skip
anywhere in a test selects the entire top-level test, including its other
subtests. A missing top-level result, an empty local package result or
another skip fails the suite. The only permitted skips are helper processes
and scope checks listed with their exact reasons in `scripts/service-tests.go`.

`graft test -- <go test flags>` and `graft test-race -- <go test flags>`
run the selection once locally with both services. Full runs choose their
host before taking any local admission.

## License

MIT
