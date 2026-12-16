# Heavy work only on request; deploys check run records

Decision asked: approve this design before any code. Three choices in it need an explicit yes:

- C in section 1: past runs decide (p90 own time or CPU over 14 days, or 3 of the last 5 runs over the limit). An unmarked task heavy by them refuses at once and prints the explicit heavy form, and so does `graft exec` without `--heavy` by its program's history; a marked task light by them runs without the queue; the mark decides between 8 and 10 s and with fewer than 5 runs. This departs from the plan agreed before this design, where `graft stats` only reported a mismatch of the mark, and, in the band, from the rule that a run that fits in 10 s goes without the queue.
- D in section 2: the rerun of a test that failed on the agent's own line of work gets a priority ticket past the CPU limits, one at a time. This is a standing permission for a narrow `--past-load` without the user's word in the session, which `--past-load` needs today.
- B in section 3: the task cache (`cache: tree`) is extended to be the test cache that skips what changes do not touch, and deploys read it; prod requires a real run of every test, without the cache, on the exact tree. This departs from the agreed plan's base tree and diff and reaches the same outcome: a full run plus the affected tasks.

The slice order and its reasons are at the end.

## Requirements

1. Heavy work is a run that takes more than 10 s on a loaded machine. It waits in the `load.lock` queue and starts only on request: the agent who typed the command knows it is heavy. Light work runs without the queue. → section 1
2. A heavy command says how much work is ahead of it when it enters the queue, and the rerun of a single failed test gives feedback on a fix without waiting for the whole pipeline. → section 2
3. A test deploy runs no heavy tests itself (light dependencies run as today); it checks run records. A full run on one tree plus runs of the affected tasks on later trees prove a tree without a new full run. → sections 3, 5
4. A prod deploy requires a full run of all tests on the exact tree it deploys; `graft deploy check` for prod refuses without it. → sections 3, 4
5. When a deploy fails on test X, the next deploy of a new tree refuses until X's task has passed on it, and its first printed command runs X alone, then X's task, then the rest of the affected tasks. → section 6

Outside this design: the commit gate, which is brought to the same 10 s limit by separate work; what a deploy script runs inside (graft runs the script as one step, and moving tests out of it is the project's side); making the tools themselves faster.

## Why

From graft's own journals on one shared machine over 16 days:

- 98 tasks in 21 projects take more than 10 s by p90 and have no `heavy` mark: 91 by own time and 7 more by CPU alone. Agents ran 66 of them directly, 2522 times, and those runs took no queue ticket themselves.
- Unmarked commands also waited for heavy work started inside them: the four most frequent, 771–1466 s by median.
- 309 of 793 `graft exec` runs without `--heavy` took more than 10 s.
- A single-test run of a task bound to this machine (`graft <task> -- args`) waited in 81% of 740 runs; those that waited waited 602 s by median and 2332 s by p90, for 20 s of own work by median.
- In one project `deploy test` runs no dependencies and its script runs the tests: the script took 467 s by median, and 42 of its 83 test deploys failed.

## Terms

- **Own time** of a run: `wall_s − wait_s` in `stats.jsonl`, that is without waits for the queue, locks, sudo and the host; with its dependencies and inner tasks included.
- **`heavy` mark**: `heavy: true` on a task in `.graft.yaml`, the project's declaration.
- **Heavy by history**: a task whose p90 own time or p90 CPU (`user_s + sys_s`) over 14 days, at least 5 runs, is above `limits.light`, or 3 of whose last 5 runs were. Runs count wherever the task ran: typed by an agent or nested as a dependency. **Light by history**: both p90 values are below 0.8 of the limit, counted on runs on this machine only. Between the two (the band), and with fewer than 5 runs, the mark decides (section 1).
- **Heavy command**: a run admitted as heavy: a marked task that is not light by history, a task run with `--heavy`, `graft exec --heavy`, and everything started inside them. The commit gate and `graft deploy` follow their own rules. Everything else is **light**.
- **Admission**: the queue `load.lock` letting a heavy command start. A **queue ticket** is a command's place in that queue; a **priority ticket**, which deploys and `--past-load` get today, goes ahead of the ordinary ones.
- **Run record**: an entry of the task cache for a checking task, kept for every run, pass or failure: what passed or failed, on which content and on which stack.
- **Task paths**: `cache.paths` of a task, the tree paths it and its dependencies read. `verify.all` lists paths that every checking task reads, `verify.none` paths that no test reads.
- **Stack**: what a task's tests run against besides the tree, such as the containers of the application built from it; its id is the label of the tree inputs it was built from, which `verify.stack.id` prints.
- **Full run**: a real run, not a cache hit, of every task in `verify.full` on one tree, without arguments, each of which ran at least 80% of the packages and tests of the task's usual full pass.

## 1. Where heavy starts and how it shows

### The measure

A task is over the limit if, over 14 days and at least 5 runs, its p90 own time or its p90 CPU is above `limits.light`: 10 s by default; or if 3 of its last 5 runs were. Own time includes the task's dependencies, since that is what the caller waits for. Runs count at every level, so a dependency that runs almost only nested (30 unmarked tasks over 10 s have fewer than 5 top-level runs) has a history of its own. Runs on the `remote_heavy` host give no CPU, since their records hold the sender's CPU. Interrupted runs are not counted, so a task that runs until stopped, such as a dev server, does not become heavy.

- Why not only runs on a loaded machine: the machine is loaded almost all the time (77% of steps start at load average 8 or more, on 22 threads), so all runs are already a loaded sample. Selecting by load at start changes p90 little and cuts the sample.
- Why p90 and not the median: a task with a 6 s median and a 24 s p90 holds the agent half a minute in every tenth run.
- Why 3 of the last 5 as well: p90 over 14 days moves only after more than a tenth of the runs are slow; a task with 927 runs in 16 days would run about 80 more times without the queue after the change that made it heavy.
- Why not the maximum: the maximum is outliers (swap, a hung test); by it every task would be heavy.
- Why CPU as well: about one core is free on a loaded machine, so a task with 32 s of CPU in 9 s of own time runs longer than 10 s there.
- A task turns light again only below 0.8 of the limit (8 s by default), so that a task near the limit does not switch every week. A task light by p90 but with 3 of its last 5 runs over the limit is heavy; by the measurement this happened to one task, for one run in 16 days.
- Toward light only runs on this machine count, and at least 5 of them: a marked task that mostly runs on the host has a short own time there and no CPU, and would otherwise turn light and run here, where it is slower.

`limits.light` differs from the existing `limits.gate` and `limits.task` on purpose. Those report a project's speed targets: the median of runs without waits, and a project's value overrides the user's. `limits.light` decides who waits in the shared machine's queue. That is the machine owner's rule, so only the user config sets it: a project that raised it would take its own tasks out of the queue.

The history is a new small file per task and per `exec` form with own time and CPU of its runs over 14 days, written from the same runs as `stats.jsonl`. The admission history graft keeps for loads (`load.cores.v2.json`) does not serve: it keeps CPU and active time of the last 20 runs per class, without host runs, while this rule needs own time, host runs and 14 days per task.

### The mark and the history

Variants:

- A. The project sets the mark; graft only reports a mismatch with lines in `graft stats` and at the end of the run. This is the plan agreed before this design. Cost by the measurement: the 98 unmarked tasks over the limit, 66 of them run directly 2522 times in 16 days, keep running without the queue until each project marks them, and nothing makes a project do so.
- B. History alone decides and queues silently: a task over the limit waits for admission, a task under it does not, whatever the mark says. Rejected: the agent does not learn that its command is heavy. An agent's shell tool returns a command's output only when the command ends or after a timeout of about 2 minutes, so a start line does not reach the agent before it waits; the history is not visible before the run either.
- C. History decides both ways outside the band, and the mark decides inside it. An unmarked task heavy by history refuses in under a second, exits with 75 and prints the explicit form; a marked task light by history runs without the queue; between 8 and 10 s or with fewer than 5 runs, as marked. Chosen.

Why C: the requirement sends a run over 10 s to the queue only on request, and lets a run that fits go without it. A refusal is the one answer that reaches the agent before any wait, and the explicit form is one flag; `graft exec` is refused by the same reasoning below. A leaves 2522 runs out of the queue for as long as the projects take. The band keeps a task near the limit from switching every week, and inside it the mark, which the project chose, is the fairest tie-break.

Where C departs from what was agreed:

- From the agreed plan (variant A): history changes admission instead of only reporting a mismatch.
- From the rule that a run that fits in 10 s goes without the queue: a marked task with p90 between 8 and 10 s stays queued. The reason is the band above; the two marked tasks in it today have own time 9.9 s and CPU 9.97 s.

The explicit forms are `graft <task> --heavy`, a new flag for one run, and `heavy: true` in `.graft.yaml`:
`graft: refused: install is heavy by its history (1m12s by p90 without waits, 163 runs) and has no heavy mark; run it as graft install --heavy, and mark it heavy: true in .graft.yaml`
`graft: build: light by its history (4s by p90, cpu 6s, 927 runs); runs without the queue; heavy: true can go`

History moves only the admission; the mark keeps what else it gives. A task run with `--heavy` but not marked runs its steps as before: no `{threads}` or `GOMAXPROCS` change, and no `remote_heavy` host, since a task nobody marked was never checked for running without the caller's variables. A marked task light by history keeps `{threads}` and `GOMAXPROCS` and runs here without admission.

Cost by the measurement:

- The 66 unmarked tasks run directly 2522 times in 16 days are refused until the project marks them or the agent adds `--heavy`, and then wait in the queue like other heavy work: about 8 minutes by median, and 93% of admissions waited.
- 6 marked tasks have p90 own time and CPU under 10 s. Four of them, with 1564 runs in 16 days, fall under 8 s and leave the queue; the other two stay in the band and stay queued as marked.
- The decision lives in this machine's history and not in the config; a new task follows its mark for its first 5 runs.

### `graft exec` without `--heavy`

Variants:

- A. A line at the end of the run and in `graft stats`. A line does not stop anyone: 309 of 793 such runs already took more than 10 s.
- B. Refuse `graft exec` without `--heavy` by history. Chosen: the fix is one flag the agent types, and with it the command is explicit and queued.
- C. Queue it by history, as variant B for tasks. Rejected: the agent does not see it, and `--heavy` also moves a command to the host, where it sees none of the caller's variables, so doing that silently would change what the command does.

Whose history decides:

- The class of the command, on the whole machine: the program and its subcommand (`go test`, `npm run`, `cargo build`), with launchers such as `npx` taken off, and for `sh -c` and `bash -c` the same taken from the script. A class with at least 5 runs and p90 over the limit is refused.
- Known test and build runners (`go test`, `go build`, `go vet`, `playwright test`, `jest`) are heavy before any history.
- Either is overruled by the exact form in this repository when it is light by history: at least 5 runs, p90 under 8 s. The form is the class plus the arguments that are not flags (packages, paths, spec files) and the names of test-selecting flags (`-run`, `--grep`) without their values. Its runs with `--heavy --local` build that history; runs on the host give it none.

`graft: refused: exec "go test ./api/..." is a go test run, heavy until this form has a light history here; run it as graft exec --heavy -- go test ./api/..., or with --heavy --local when the command needs something this machine has and the host does not`

By the measurement (447 `exec` runs without `--heavy` and without a nested graft over 16 days, replayed in order): the rule refuses 87–96 of the 118 runs over 10 s (74–81%), and 18–25% of the 329 runs of 10 s or less, depending on how the class is parsed from the command line. Those wait in the queue until their form has five light runs; a form that cannot go to the host builds that history only through `--heavy --local`, that is five times through the queue, about 8 minutes by median each. Narrower rules catch less: by the exact form alone 22 of 118 (19%), since 69 of 74 slow forms appeared fewer than 5 times; by program and subcommand per repository 55 of 118 (47%).

What follows from it:

- A single test run with `go test -run X ./api` is a new form of a runner and needs `--heavy` until it has its own light history. By the measurement single-test `exec --heavy` runs took 8 s by median and 20 s by p90.
- `-run .` does not escape: it is a runner and builds its own slow history.
- A rerun of a recorded failure goes through its task's `rerun` template and the priority ticket of section 2.

### How a mismatch shows

1. Every graft command writes a `"kind":"command"` line to `stats.jsonl`: the command, the task, own time and CPU. Built-in commands without tasks (`deploy check`, `stats`, `worktree clean`, `leaks`) are not in the journal at all today. They stay light; one over the limit is graft's own defect, which `graft stats` shows like a task's, to be fixed in graft by speeding it up or giving it a heavy form, command by command.
2. `graft stats` prints under its table, like the `over the limit` lines:
   `unmarked over 10s: test takes 3m15s by p90 without waits (240 runs); refused without --heavy; mark it heavy: true (user config limits.light)`
   and the reverse: `marked under 8s: build takes 4s by p90 (927 runs); runs without the queue; heavy: true can go`.
3. A light command that ran longer than the limit says so at its end, whether it failed or not:
   `graft: light over the limit: install took 46s without waits, above 10s (user config limits.light); if this goes on, its next runs need --heavy; mark it heavy: true or split it`.

### A light command does not start heavy work

Variants:

- A. A light command whose heavy dependency misses its cache refuses and prints the commands to run. Chosen.
- B. A light command that needs heavy work becomes heavy itself and queues with a warning. Rejected: the agent learns it from a line that does not reach it before the wait, as above.
- C. A 10 s deadline: a light command that misses it is stopped or queued. Rejected: it breaks finished work and depends on the load.

Rules:

1. If a dependency or nested task of a light command is heavy, a cache hit (`cache: tree`) skips it, as today. On a miss the command refuses before its first step, runs nothing and exits with 75, and prints both ways on:
   ```
   graft: refused: check is light; its dep test is heavy and has no pass on this tree. Run it explicitly, then check again:
     graft test
   or run all of it as heavy: graft check --heavy
   ```
   With several misses, all are listed in run order.
2. When the dependency cannot be skipped this time, only the second way is printed: `--no-cache` or `GRAFT_NO_CACHE=1`, a `cache.commands` command that fails, a dependency whose passes are not kept (no `cache`, `skip: false`, install steps), or a pass lost because the tree changed during the run. Running the dependency first would not help there, and the refusal would come back every time. A task whose graph always holds such a dependency is named by `graft check` and `graft help` with the advice to mark it `heavy: true`. It is not a config error, so that a graft update does not break config loading in every project at once.
3. A graft nested under a light command refuses heavy work in the same way and names its parent command. Heavy work started inside admitted heavy work or inside the gate is not refused. `graft exec -- graft <heavy task>` refuses as well; the explicit forms are `graft exec --heavy -- graft <heavy task>` and `graft <heavy task> --heavy`.
4. A heavy command names itself heavy at its start (the line is in section 2).
5. Every command graft prints in a refusal or in `graft verify` (the dependency to run, the `--no-cache` run for prod, the rerun and the whole task of section 6) is the form graft will accept: with `--heavy` when the task is unmarked and heavy by history. Otherwise the printed command would be refused in turn.

Queueing the parent silently in the cases of rule 2 is rejected, so that the only way into the queue stays a command the agent typed as heavy.

`graft deploy` is neither light nor heavy. A graft its script starts waits for admission as today, with the deploy's priority (priority admissions waited in 27% of cases, 30 s by median), and neither rule 3 nor a missing mark refuses it. Which dependencies a deploy runs is in sections 4 and 5.

Risks and workarounds:

- Mark everything heavy so nothing refuses: a marked task light by history still runs without the queue; only the band and new tasks follow the mark.
- Wrap the command in `graft exec` without `--heavy`: refused by its class.
- A project breaks on update: a script that calls an unmarked task heavy by history, outside a deploy and outside admitted heavy work, stops with a refusal. That includes the 5 tasks whose own steps are light but whose dependencies are heavy, since their own time includes the dependencies. Slice 1 (lines only) is released before slice 2, so that projects can set marks by the lines a release ahead.
- The refusal of a light command whose heavy dependency happens to miss its cache is not measured; it should be rare, because a command whose dependency misses often has those long runs in its own history and needs `--heavy` itself.

Cost: slice 1 is small (a journal line, the report, a line at the end, the per-task history file); slice 2 is medium (history lookup at the start, the graph check before the first step, refusal of unmarked tasks, nested graft and `exec` classes). Reading the small history files at the start adds milliseconds (an estimate, not measured); graft already computes the graph and the cache keys.

## 2. Queue estimate and single runs

### What a queued command prints

Variants:

- A. How much work is ahead: tickets ahead, the sum of their expected work by medians, and how many heavy commands run now. Chosen.
- B. A forecast of the wait from history. Rejected as the headline: admission follows the machine's load rather than the queue alone, so a forecast errs both ways, and a false number is worse than an honest sum.
- C. Nothing; look at `graft locks`. Rejected: the agent that started the command has to see it itself.

Lines:

- On entering: `graft: test: heavy, ~1m14s by median (p90 3m15s) without waits; queue: 7 ahead (~23m of their work by medians, 2 unknown), 3 heavy commands running`.
- Once a minute while waiting: `graft: test: queued, 3rd of 9, 4m waited; ahead ~8m of work`.
- Admitted at once: only the first part, that the command is heavy and how long it usually takes.

The expected work of a ticket is the median own time from the history of section 1, which is written from the same runs as `stats.jsonl`, so the queue reads no journal; a task or form without history counts as unknown and is shown separately.

The caller sees nested waits too: the parent reads its children's tickets and shows their wait in its own output once a minute, `graft: deploy test: child graft analyze queued, 3rd, 2m waited`, even when the script sends the nested graft's output to its own log. `graft locks` lists the whole queue in order (place, task, pid, session, time waited, expected work), and `graft locks --mine` lists only the tickets of the caller's session.

### Single runs

The measurement over 16 days:

- `graft exec --heavy` running one test: 36 309 runs, 34% waited. Those that waited for the host: 3 s by median, 27 s by p90. Those that waited here (14% of all): 478 s by median, 1800 s by p90; over the last 7 days 633 s by median.
- `graft <task> -- args` running one test: 740 runs, 81% waited; those that waited, 602 s by median and 2332 s by p90, and over the last 7 days 1102 s by median. Almost all waited here (583), because such tasks are bound to this machine: a playwright report, a test database. The work itself takes 8 s for `exec` and 20 s for a task by median, 20 s and 48 s by p90.

So the first command section 6 prints, a rerun of X alone, avoids the whole pipeline but still waits in the queue: 10 minutes by median over 16 days and 18 over the last 7 among the runs that waited (81% of runs waited over 16 days, 72% over the last 7), and every round of "fix, rerun X" pays that again.

Variants:

- A. Nothing new: a single run waits in the common queue with the estimate above. Cost: no code; running X alone already avoids the whole pipeline, and each fix round of a bound test keeps that wait.
- B. The host where possible. Under `remote_heavy` with `when: always` this is already the case for `graft exec --heavy` and heavy tasks without bound steps, and they wait 3 s by median. Its limits: a task bound to this machine (a playwright report, a test database, a local stack, install or docker steps) cannot go; the host is waited for at most 3 minutes, after which the run joins the queue here; the host has no network and sees none of the caller's variables. Moving more tasks there is project work, such as browsers and a test database on the host. It does not reach the 583 bound single runs, which are the ones that wait.
- C. A priority ticket for every run with arguments. Priority admission already exists (deploys, `--past-load`), so the cost is only the rule of who gets it. Its risks: any run with arguments qualifies, `-run .` included, and a stream of priority admissions once filled the machine so that the head of the ordinary queue waited about 3 hours (an earlier incident, outside this measurement).
- D. A priority ticket only for the rerun of a recorded failure on the agent's own line of work, one at a time. Chosen.

D in detail:

- Only `graft T --rerun [X]` can receive the rerun priority ticket. Graft builds the arguments from T's template and its last failed record on the agent's own line. It takes up to five selections (section 6). Arguments supplied by the caller after `--` never qualify, even if identical to those graft builds. The own line is a record on the same tree, or a record of a clean tree whose HEAD is an ancestor of this HEAD; a record of a dirty tree counts only in the same worktree, since its HEAD is often the trunk commit every branch starts from. A failure recorded in another worktree on an unrelated branch does not qualify.
- For a given task definition on this machine at most one priority rerun may select anything other than X. After that, priority stays disabled until the definition changes. Dependencies follow their usual cache and admission rules before the request for priority. Nested tasks and graft commands do not inherit the rerun ticket.
- It is the existing priority ticket, not a new kind of slot: like `--past-load`, it skips the load average, runnable, live-reservation and forecast checks, and quiet mode, disk freeze, IO pressure, writeback limits and memory pressure while swapping still block it.
- Priority tickets stay first in, first out among themselves, so a rerun waits behind a deploy's priority ticket that is already queued, as `--past-load` does today.
- At most one rerun holds the priority place at a time on the machine. Graft tries to take the place before choosing a host. The holder runs here even with `remote_heavy.when: always`. When it is taken, another rerun uses ordinary placement and can go to the PC. The place is held at most 10 minutes (an estimate: single runs of a task take 48 s by p90); a rerun that runs longer keeps running and frees the place, so a hung test does not hold it.
- This is the standing permission named at the top: today graft passes the CPU limits only when the user authorizes `--past-load` explicitly in the session, and D grants it without that word for this one narrow case.

Why D: by the numbers, A leaves each fix round at 10 to 18 minutes, and B does not reach the bound tasks, which are the ones that wait. D restricts priority to reruns built by graft from the failures in section 6. The actual selection is checked after execution. One rerun at a time cannot fill the machine the way a stream of priority admissions did, and its load is one short run (20 s by median). A single run that is not the rerun of a recorded failure, such as a new test being written, stays in the common queue with the estimate. D goes beyond the requirement's minimum: running X alone instead of the pipeline is A; D also takes that run past the common queue.

Risks: a rerun that takes minutes (a slow end-to-end test) holds the priority place for up to 10 minutes, and other reruns take ordinary tickets meanwhile; reruns and their own time show in `graft locks` and `graft stats`.

Cost: the queue estimate is medium (ticket metadata, two lines, `graft locks`). D is small: the eligibility check, the one place and its expiry on top of the existing priority ticket. It needs run records (section 3), so it comes after them.

## 3. Run records: the task cache, extended

The question behind this section: can a test cache skip, by itself, the tests that the changes do not touch? graft has such a cache already, `cache: tree`: a task whose key (the content of its `cache.paths`, its definition, inputs and the graft version) matches a kept pass is skipped. As it is, it does not serve deploys:

- its key includes the graft version, so every graft release voids every pass and a deploy would need a new full run;
- it keeps one pass per key and no failures, while section 6 needs failures and section 4 needs every run;
- a file that no task lists in `cache.paths` changes no key, so a new folder nobody declared skips the tests silently;
- it hands nothing to the deploy and does not know which tree the stack was built from.

### Variants

- A. Record the tree and find a base. Every run records its git tree; a deploy finds base X, a tree with a full run, computes `git diff X Y`, picks the affected tasks by their paths and requires them to pass on Y. This is the plan agreed before this design.
- B. Extend `cache: tree` for the tasks of `verify.full`: no graft version in their key, files that no checking task lists go into every key, every run is kept with its result, and the entry keeps the stack id and the whole-tree content. `cache.paths` is what a task reads, for the cache and for the deploy alike. Chosen.
- C. A separate record store with its own named areas per task. Rejected: it is a second way to declare what a task reads, next to `cache.paths`, and two declarations of the same thing drift apart. Its area key would also ignore what the dependencies read, which `cache.paths` already covers by requiring paths on every dependency.
- D. `cache: tree` as it is. Rejected for the four reasons above.

Why B: it is the cache that skips what changes do not touch, and the deploy reads the same entries. For task T the base is the last tree where T passed with the same key, and equal keys mean that the changes since then touch none of T's paths. B looks for no base and builds no chains X→Y1→Y2 after several fixes, and it adds no second concept: one key, one store, one declaration of paths. A plain `graft unit` on a proven tree is skipped by the same entry the deploy reads. B departs from the agreed plan (variant A) in how the affected tasks are found, by keys instead of a diff against base X; the outcome is the same, a full run plus the affected tasks.

### The record

Every real run of a task in `verify.full`, or of a task with `cache: tree` and `tests:`, writes one: typed by an agent, nested in a deploy script, or inside the gate, and with `--no-cache` too, which skips nothing but still records what it ran. A cache hit writes no record. Fields:

- task, time, run, host;
- the key (below), and the whole-tree content: the content of the whole work tree, dirty or not, with the version masked; by it prod recognizes exactly the same tree;
- HEAD and whether the tree was dirty, for output and for the own line of section 2;
- the stack id, for tasks in `verify.stack.tasks`;
- result `pass` or `fail`, and the failed and `flaky` tests from the report (`tests: go`, `jest`, `playwright`) as `[runner, package, test]`;
- the numbers of packages, tests run and tests skipped;
- arguments: a run with arguments is partial; it never counts as a pass of the task, and its tests count one by one (section 6).

A run without arguments is full only if it ran at least 80% of the packages and tests of the task's usual pass (the median of its last full passes, so narrowed passes do not lower it; tests removed from the tree since those passes are taken off it), so a run narrowed by `GOFLAGS=-run=…`, `-short` or tests skipped without a test database does not count for prod; tests skipped beyond the usual number are named in `graft verify`.

Storage: the cache's own store under `<user cache dir>/graft/`, shared by all worktrees, with every record of a key kept rather than one entry per key, dropped after 30 days as today. A lookup takes the newest record of the key; a `fail` is never a cache hit.

Tasks the project keeps without a cache on purpose, because their result depends on a started stack or a local database, stay so. They declare their paths with `cache: {paths: […], skip: false}`: their records serve only the deploy check, and their runs are never skipped. A task in `verify.full` without `cache` is never skipped either; it reads the whole tree, so every change requires it again.

Inside the gate, a task's record has the same key as a direct run of it; the gate's own cache key, which also holds the gate base and the commit message, is not the record's key.

### The key of a checking task

For a task in `verify.full` the `cache: tree` key changes in four ways:

- the graft version is left out;
- the content of `verify.all` paths, and of files that no task of `verify.full` lists in `cache.paths` and that are not in `verify.none`, is added: a new folder that nobody declared causes a full run rather than tests silently skipped. A task without `cache.paths` lists nothing for this rule, so it does not take that net away from the others;
- the config's `verify` section is added;
- the stack id is added, if the task is in `verify.stack.tasks`.

Cost: the ids of unchanged tracked files come from the git index, and only changed and untracked files are hashed; on a tree of a few thousand files this should take a fraction of a second for all tasks (an estimate, not measured). The gate pass, which graft keeps separately for whole gates, can move into this store later, as separate work.

### The stack

A stack id that only names the running image says nothing about the tree it was built from: an agent in tree Y running `e2e` against a stack built from tree Z would record a pass on Y with Z's image, and a deploy of Y would ship Z. So the stack is tied to the tree:

- `verify.stack.id` prints the label of the tree inputs the running stack was built from; the project's build sets that label. A rebuild from the same tree keeps the id.
- `verify.stack.check` exits with 0 only if the running stack was built from this tree. A task of `verify.stack.tasks` runs it at the start and again before writing its record. If it fails at the start, the run goes on for debugging with a line that it will not count and the command that rebuilds the stack. A record is written only if both checks passed with the same id; if the final check fails, no record is written at all, neither pass nor fail, and the run ends with a line `stack changed during the run; not recorded`, so a test broken by a rebuild under it does not become a failure of the tree.
- `verify.stack.tasks` without `id` and `check` is a config error. The section is new, so no existing config breaks, and without the check a pass on a stack from another tree would be written again.
- The stack lock is a first-in, first-out read-write lock built on the FIFO tickets graft already has (`internal/lock`): a shared ticket at the head runs alongside the shared ones before it, an exclusive ticket waits for them, and shared tickets that come after an exclusive one wait behind it, so a rebuild is not starved by a stream of test runs. Tasks of `verify.stack.build` take it exclusively and tasks of `verify.stack.tasks` shared, each after its admission and after its dependencies, for its own steps only: `e2e` with a dependency `stack-up` rebuilds first and then tests. A build started from the steps of a stack task (an inner `graft stack-up`) would wait for its own parent's hold; `graft check` names it, and running it refuses. A wait for the stack lock may end with a refusal only while nothing has run yet: at a deploy's check, and for a task before its dependencies, after 20 minutes (an estimate), naming the holders. Once work has started (a stack task whose dependencies have run, a build nested in a deploy script), the wait does not end by time: it goes on and prints the holders once a minute, as a long wait is a reason to look into it and not to drop the work done.
- A deploy with `verify` takes the lock from its check until its script ends: shared, or exclusive at once if the target declares that its script rebuilds the stack (`stack_lock: exclusive`). A build nested in the script of such a target runs under the deploy's own hold, so no shared hold is ever raised to exclusive. A build nested in the script of a target without that declaration refuses before its first step and says to declare it, so it is found on the first such deploy.

A deploy runs the check (prod compares the label of the shipped image instead, section 4), refuses if it fails, and passes `GRAFT_DEPLOY_STACK=<id>` to its script, so the script ships the stack the tests ran on; `graft deploy check-head` checks the stack as well.

Why the lock and why after admission: in one project the shared stack was rebuilt 12.8 times a day, the gap between rebuilds was 32 minutes by median and under 30 minutes in 47% of cases, and 54 of 198 rebuilds came from another worktree than the previous one. Without a lock a rebuild between the tests and the deploy is common. Taken before admission, the shared lock would also be held through the queue: over 16 days 36 rebuilds in that project started while a stack task or deploy of another worktree ran or waited, and they would have waited 597 s more by median, 2630 s at most. Two test deploys from different worktrees did not overlap there once in 84, so deploys waiting on each other's hold are not expected on those data.

Cost: the check runs at the start and end of each stack task and at each deploy, seconds each (an estimate, not measured); a rebuild waits for the stack tests already running, and they wait for a rebuild in progress, holding their admission meanwhile.

## 4. Prod: a full run

A target with `verify: full` requires every task of `verify.full` to have a `pass` record of a full run, without arguments and not a cache hit, on the deployed tree's whole-tree content. For stack tasks, prod compares the stack id in those records with the label of the image the target ships, which the target's `stack` command prints, rather than with the local stack: prod may ship an image already on another environment, and the local stack is rebuilt many times a day without bearing on it. A target without `stack` uses the local stack check. The masked version does not get in the way: tests on a dirty tree and then `graft commit` raising the version give the same content. Otherwise `graft deploy check prod` and `graft deploy prod` refuse, name the missing tasks and print `graft <task> --no-cache` for each; heavy dependencies of the target are not run by the deploy. A record counts for as long as it is kept, 30 days: the same tree is the same code.

How the full run is declared:

- A. A list of tasks, `verify.full`. Chosen: records and paths are per task, and the list says directly what is checked.
- B. One task (`full: test-all`) whose graph is the full run. Rejected: the graph pulls in builds and helper tasks without test reports, and passing the graph as a whole takes one run even when parts have already passed on this tree. A `test-all` task stays a handy command for the agent.

What to require:

- A. A real full run on the exact tree. Chosen.
- B. A sum of parts, as for the test deploy. Rejected: prod needs every test run on the code that ships, and parts proven on different trees do not show that.
- C. A full run no older than N hours. Rejected: age says nothing about the code, and repeating it on the same tree is extra load.

A cache hit does not count for prod, and this follows from A: after a full run on Y1 and a commit that changes only docs, the keys stay the same, so `graft test-all` would skip everything, write nothing for Y2, and prod would refuse again in a loop. Counting the hit would make prod accept a sum of parts, which is B. So prod prints the commands with `--no-cache`, and they run every test on Y2. Cost: a real full run on every tree that goes to prod, even after a change of docs only. How long that run takes in projects is not measured: in the project checked, its full-run task ran once in 16 days.

The list must be complete. `graft check` prints a line for each task with `tests:` that is neither in `verify.full` nor in `verify.subsets` (tasks that run part of the same tests, such as smoke runs): `graft check: web-unit has tests: jest but is not in verify.full or verify.subsets; prod does not require it`.

A `flaky` test, one that passed on a retry inside the run, counts as a failure for prod: the runner retries only the failed test and reports the run green, so the failure disappears from the result. A second full run on the same tree is different: every test runs again, the agent starts it on purpose, and the first failure stays in the records, so it counts, and the prod check names it, `e2e failed on this tree before it passed (1 of 2 full runs)`, without refusing. Measured over 15 days of `tests.jsonl`: 5176 full runs, none with a `flaky` test (go tests do not retry, and the checked playwright config retries only under CI); 306 of them failed (5.9%). Of 285 trees whose first full run of a task failed, 10 passed on a later full run of the same tree. A project's own runner that retries a failed stage writes a fail and then a pass of that task: that counts as a second full run, and prod passes with the line above.

Risks and workarounds:

- A full run, then a rebase on a fresh trunk: the tree differs, refused. That is the intent: the full run is made on the tree that goes to prod.
- A full run with arguments, or narrowed through the environment: partial, it does not count.
- A full run on a stack built from another tree: no pass is written, refused.
- Inputs that git ignores, such as installed packages or a generated config, are not in the whole-tree content. The tracked lock files stand for installed packages; what else matters the project lists in `cache.files`, which goes into the key and the record.

Cost: small on top of section 3, plus the real full run per prod tree named above. A full run before every prod release becomes the agent's explicit work, done before declaring the code ready to deploy, and `graft verify --full` shows whether it is done; the prod deploy itself becomes technical.

## 5. Test deploy: `verify: affected`

Before dependencies and the script, graft runs the stack check, takes the stack lock, computes for every task of `verify.full` the key on the deployed tree and looks up the newest record with it:

- `pass`: the task is proven; graft prints where it passed, `unit: passed on 3f2a1c9 2h ago; changes since touch none of its paths`;
- `fail` or no record: the deploy refuses and prints the commands, failed tests first (section 6), then the missing tasks.

As for prod, the deploy does not run the heavy dependencies of the target, and light dependencies run as today. `graft deploy check` does the same read-only and exits with 1.

A target without `verify` works as today, and nothing refuses. Turning it on is the project's decision and does not wait for the script: while the script still runs the tests, the check before it refuses an unproven tree, and on a proven one the script runs the affected tests a second time. That double run lasts until the project moves the tests out of the script.

Risks and workarounds:

- Paths declared incompletely: a test is not rerun although the change touched it. The full run before prod catches it (section 4); on the test environment the breakage shows as it does today. Files nobody lists go into every task, and only an explicit `verify.none` frees them.
- An edit of `verify` (dropping a task from `full`, adding to `none`) shows in the commit diff, and the keys of all checking tasks change with the section.
- External state (the database schema of an environment, a service) is not in the key, as in the cache; what matters the project names in `cache.commands` and `cache.files`.

Cost: a large slice (the cache extension, config, deploy, `graft verify`); on a deploy, a fraction of a second and a read of a few small files plus the stack check (an estimate, not measured). For projects: the unit of skipping is a task. A project whose tests are one task, choosing what to run inside its script, saves nothing on a test deploy until it splits the tests into tasks by the paths they read.

## 6. After a failure on X

Records keep the failed tests. If task T failed on tests F on the agent's own line (section 2) and has not passed on this tree, the deploy's refusal and `graft deploy check` print, in order:

1. `graft T --rerun X` for each failed selection X, up to five, with the rest as a number. Each can get the priority ticket in section 2.
2. The whole task: `graft T`.
3. The other missing tasks.

Example:
```
graft: refused: e2e failed on 3f2a1c9 (12m ago) and has not passed on this tree:
  1. graft e2e --rerun 'wrong code keeps status'
  2. graft e2e
  3. graft web-unit
```

A test from F that passed alone on this tree (the whole-tree content) is marked so: `e2e: wrong code keeps status passed alone 2m ago; now the whole task: graft e2e`. Only a pass of the whole of T on the tree's key lets the deploy through, since the fix may have broken neighbouring tests of the task. A test of F that is now skipped is named separately: `was failing, now skipped`.

Without X, `graft T --rerun` runs the first five selections separately from a single snapshot of the failure. With X, it runs just that selection. `verify` qualifies equal names with the package or file as `package::name`. T is the failed task, even when `rerun.task` names another task.

The template gives the target task and its arguments. Its step passes `{args}`. Use `{package}` for a Go package or a web test file. Include a positive test selector with `{test_re}` as its value in the template itself. Graft validates the template and checks what the steps actually ran from the reports. Go accepts `-run` and `-test.run`, Playwright `--grep` and `-g`, Jest `-t` and `--testNamePattern`. They interpret regular expressions, so the raw `{test}` is unsafe. The expression matches an escaped top-level Go name or Jest title exactly. Playwright reads both the file argument and the title filter as regular expressions. Graft escapes the file in both. The title expression allows a project prefix and trailing tags such as `@fast` around the file, describe titles and test name joined by spaces. For `tests: go` with `{args}` in a `go test` step the default arguments are `-run {test_re} {package}`. Without either form, only `graft T` is printed, with a line that `rerun` is undeclared.

Only a record of the requested rerun with exactly the expected executed test IDs counts as `passed alone`. Each skipped ID gets one notice. Tests run by dependencies or nested graft commands rule out a single pass. A priority run with extra, different or zero tests produces a warning and disables priority for that definition across worktrees. A bad selection preserves the previous failure for the next `verify`.

Graft reserves the definition hash exclusively before priority admission. The reservation survives expiry of the machine place. Only a verified selection with a stored, readable run record clears it after a priority run. Failure to reserve the definition or read the history means ordinary placement whenever a failed test can still be identified. A failed write, an interrupted run without a result or an unverified selection leaves the definition blocked. This bounds bad priority selections to one per definition even if a script changes its arguments.

With `verify` on, this works while the tests are still in the deploy script: a `graft e2e` nested in the script writes a record with the failure, and the next deploy refuses with X first.

Risks and workarounds: run X, see it pass and deploy at once: refused, the whole task has not passed. A test that fails every other run passed once without a fix: the whole task is still required. X "fixed" by skipping it: shown by the `now skipped` line.

Cost: small on top of section 3.

## `.graft.yaml`: new keys

```yaml
verify:
  all: [go.mod, go.sum, 'common/**', 'config/**']   # read by every checking task
  none: ['docs/**', '**/*.md']    # read by no test
  full: [unit, web-unit, e2e]     # the full run: prod requires it on the exact tree
  subsets: [smoke]                # tasks that run part of the full run's tests
  stack:
    id: [docker, container, inspect, -f, '{{index .Config.Labels "projectA.inputs"}}', projectA-app]   # the tree inputs the stack was built from
    check: [bash, scripts/stack-check.sh]   # exit 0: the running stack was built from this tree
    build: [stack-up]             # tasks that rebuild the stack: exclusive stack lock
    tasks: [e2e]                  # tasks that run against it: shared stack lock

tasks:
  e2e:
    heavy: true
    cache:                        # the map form of cache: tree
      paths: ['api/**', 'web/**', 'e2e/**']   # what it reads; verify.all and unlisted files are added
      skip: false                 # recorded for deploys, never skipped: it depends on the stack
    tests: playwright
    rerun: {task: e2e, args: ['{package}', --grep, '{test_re}']}   # a run of one test
    run: [[env, 'PLAYWRIGHT_JSON_OUTPUT_FILE=${GRAFT_TEST_REPORT}', npx, playwright, test, '--reporter=dot,json', '{args}']]

deploy:
  targets:
    test:
      verify: affected            # check the records; run no heavy tests
      stack_lock: exclusive       # its script rebuilds the stack
      run: [bash, deploy/deploy.sh, --env, test]
    prod:
      verify: full                # a real full run on this tree
      stack: [bash, deploy/shipped-label.sh, prod]   # prints the tree-inputs label of the image this target ships
      requires: test
      run: [bash, deploy/deploy.sh, --env, prod]
```

User config:
```yaml
limits:
  light: 10s                      # the light limit: p90 own time and p90 CPU
```

New commands and flags: `graft <task> --heavy`; `graft verify [--full]`, read-only: for every task of `verify.full`, whether it passed on this tree, where and when, and the commands for the missing ones in the order of section 6; `graft locks --mine`.

## Slices

1. Accounting without behavior changes: the `"kind":"command"` line, the per-task and per-form history, the mark lines in `graft stats`, the line at the end of a light command over `limits.light`. After the release projects set and remove marks by `graft stats`.
2. Admission by history both ways with the refusal of unmarked heavy tasks and `graft <task> --heavy`, refusal of `graft exec` without `--heavy` by class, refusal of a light command and of a graft nested under it, the start lines. Tests on synthetic config: an unmarked task whose history has p90 over 10 s exits with 75 in under a second and prints `graft <task> --heavy`; a light `check` with a heavy `unit` under `cache: tree` refuses on a miss with `graft unit`, and the `unit` step did not start; `GRAFT_NO_CACHE=1 graft check` prints only `graft check --heavy`, which then runs; a new form `go test ./x` without history needs `--heavy`; every command a refusal prints for an unmarked heavy task carries `--heavy` and is accepted.
3. The cache extension for checking tasks (key, every run kept, counts, stack id, check and lock, `skip: false`, whole-tree content), the `verify` section, `graft verify` and the completeness line of `graft check`: recording and showing only. Tests: after a graft version change a pass of `unit` still hits; a new unlisted folder misses every checking task; a task with `skip: false` runs again after a pass; a stack labelled with tree Z and `e2e` run in tree Y write no pass; a rebuild during an `e2e` run leaves no record; `verify.stack.tasks` without `check` fails config loading; `e2e` with a dependency `stack-up` completes, and one whose step runs `graft stack-up` refuses; a rebuild queued behind running tests is not passed by tests that come after it.
4. The rerun priority ticket, the `rerun` template and the order after a failure in `graft verify`. Tests: an `e2e` record with failed test X; with the common queue held by a synthetic ticket, the rerun of X that `graft verify` prints is admitted, a run of the same task with `-run .` waits in the queue, and with the priority place taken a second rerun takes an ordinary ticket; X failed on an unrelated branch, or on a dirty tree of another worktree with the same HEAD, gives no priority.
5. `verify: full` in `deploy check` and `deploy`. Tests: without a full run record on this tree `graft deploy check prod` exits with 1 and names the missing tasks; after a full run on Y1 and a commit of docs only, it refuses on Y2 and prints the `--no-cache` commands, and after they pass it exits with 0; a full run whose stack id differs from the label the target's `stack` prints is refused, whatever the local stack is.
6. `verify: affected` and the deploy's stack check and lock. Tests: the `e2e` record with failed X on one tree, an edit under `e2e/`; `graft deploy check test` refuses, and its first command runs X alone by `rerun`; a stack built from another tree makes `graft deploy check test` refuse; a target with `stack_lock: exclusive` whose script runs `stack-up` completes, and the same script under a target without it refuses before the build's first step; a stack task whose dependencies have run keeps waiting for the lock past 20 minutes and prints the holders.
7. The queue estimate: ticket metadata, the entry and waiting lines, the nested wait in the parent's output, `graft locks` for the whole queue.

Why this order:

- Slices 1 and 2 come first because every later slice relies on knowing what is heavy, and slice 1 gives projects a release to fix marks before anything refuses.
- The stack check is in slice 3 and not with the deploys, because a record written on a stack from another tree would later prove the wrong tree.
- Fast feedback on a fix is slice 4, the earliest it can be: the rerun ticket is given only for a recorded failure, so it needs the records of slice 3. Building it earlier on the test journal would mean a second source of failures to replace later.
- Prod comes before the test deploy: a full run on the exact tree is simpler than the sum of parts, and both reuse slices 3 and 4.
- The queue estimate needs only the history of slice 1 and can be done alongside any later slice; it is placed last only because it changes no decision, while the others do.
