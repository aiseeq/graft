# Giving the PC more heavy work within its load limit

**Start with the callers of three recurring command forms.** Review short
acceptance checks (C1), use the verified PC linter for direct checks (C4),
then split Git decisions from merge checks (C5). Keep the laptop limit at
**12**, the PC limit at **16**, the predictor and retry timers unchanged.

Of 452.038 laptop queue hours, **397.065** belonged to work with a local
restriction. The three changes together could remove **64.024 queue hours
(14.16%)** and **65.762 total laptop wait hours**, adding **3.068 PC wait
hours**. This is conditional on caller review and equivalent results. Only
the last two changes send work to the PC. Without a single light acceptance
check the same PC offers still save **37.304 laptop hours** in the replay.

The previous choice E saves 9.942 laptop hours in its optimistic scenario.
The larger opportunity is to avoid
creating a laptop ticket when only coordination has to stay local.

## Requirements

1. Reduce laptop queue time and caller wait. Complete more portable checks on
   the PC. Account for other people waiting behind a moved check on either
   machine. Count overlapping waits once per step in a live trial.
2. Preserve the user's 12 December PC setting. Both machines keep their own
   effective limits, FIFO order, priority budgets, pressure checks, quiet
   mode, half mode and reservation lifetime.
3. Preserve results, files and exit status. Do not infer permission to move
   work from `python3`, a long wait or a low CPU reading. A local requirement
   wins. Never retry a command with an uncertain execution outcome.
4. Make each placement change independently reversible. No increase in
   threads or automatic override of `--local`.

## Evidence and reproduction

The admission calculation (`admission-pc-share.py`) and the placement
replay (`admission_placement.py`) are kept outside this repository, next to
the journals they read: graft's scripts are written in Go or shell. They
use two anonymous traces (`admission-pc-share.csv`, PC pressure, and
`admission-placement.csv`, queue events). Run with Python 3.11 or newer:

```sh
python3 -B admission-pc-share.py
```

The command needs neither a live journal nor a connection to either machine.
It prints the controls, the breakdown and the scenario results below.

The 15 December analysis selects terminal decisions from noon on 14 December
to noon on 15 December 2026 CET. Include the entire wait even if it started
earlier. Exclude unfinished attempts. Hours sum over attempts. The scenarios
use `waits` by reason, including refusals. The separate elapsed field
`waited_s` sums to 489.063 and 100.054 hours for admissions alone.

| Machine and outcome | Attempts | Queue | Load | Reserve | IO | Quiet | Writeback |
|---|---:|---:|---:|---:|---:|---:|---:|
| Laptop admitted | 1,492 | 452.038 | 12.050 | 7.350 | 3.806 | 13.674 | 0.119 |
| Laptop refused | 28 | 2.775 | 0 | 0.001 | 0 | 0 | 0 |
| PC admitted | 5,793 | 85.555 | 1.801 | 11.644 | 0.229 | 0 | 0 |
| PC refused | 915 | 44.327 | 0.292 | 0.743 | 0 | 0 | 0 |

The laptop was near LA1 12. A PC reading around 11 on 32 threads leaves
some room below 16, depending on runnable tasks, live reserves and unseen
load. The 915 PC refusals report `context canceled` and 45.366 elapsed
hours. Of these, 900 round to 180 seconds. A worker status is needed to
distinguish a timeout from another cancellation. One caller can account for
several attempts.

### Whose laptop wait was it?

The first hours column partitions the **452.038** hours of admitted laptop
queue time. The second attributes the same queue time to the admission
heads that held followers up. **Do not add the columns.** Rows below a
subtotal explain that subtotal. Rounding is independent.

| Placement of the work that needed admission | Tickets | Own queue h | Others behind it, h |
|---|---:|---:|---:|
| **A. Tried PC** | **148** | **46.281** | **35.539** |
| A1. Local winner with parallel retry | 15 | 5.534 | 2.494 |
| A2. First timeout then local, no repeat observed | 125 | 39.760 | 30.436 |
| A3. Other host result, including writes requiring a local run | 8 | 0.986 | 2.608 |
| **B. No attempt, placement policy worth reviewing** | **19** | **6.975** | **6.253** |
| B1. Eligible but kept by busy or price decision | 0 | 0.000 | 0.000 |
| B2. Inline Python, possible mistaken write detection | 15 | 5.802 | 4.863 |
| B3. Go subtest pattern read as a path | 4 | 1.173 | 1.390 |
| **C. Bound here under current constraints** | **1,319** | **397.065** | **373.478** |
| C1. Explicit `--local` | 326 | 104.467 | 85.994 |
| C2. Local gate work | 305 | 101.468 | 78.017 |
| C3. Test database | 169 | 49.913 | 44.983 |
| C4. Outside path, local tool, cache input, link, environment or clone | 231 | 70.721 | 73.301 |
| C5. Local output, install, service or other local action | 217 | 52.939 | 71.470 |
| C6. Remaining restrictions including nested placement, network and `remote: false` | 71 | 17.557 | 19.714 |
| U. Missing task or uninformative `here` | 6 | 1.717 | 4.223 |
| No head assigned | — | — | 32.545 |
| **Total admitted** | **1,492** | **452.038** | **452.038** |

Separately, **146 withdrawn laptop tickets** spent **32.553 queue hours**
before the PC won. These are direct evidence of a race. They never became
laptop admissions and contribute zero to the 452.038. Keep them in the PC
replay so winning those same jobs earlier earns no second laptop saving.

**Assignment.** Start from the local admission, including its exact time.
Use the 1,485 unambiguous task matches from the original run/profile/time
join. For missing matches accept a unique later task in the run with the
same profile and queue duration within 10 ms. Use `stats.jsonl` task
`here`, individual step `host` and `here`, and the local failure journal
`remote-broken.jsonl`. For A1, A2 and withdrawals require the first
`queue_timeout` on the same PID within two seconds of local queue entry.
Check the ordered PC steps against the failure timestamps. A later attempt
during this wait distinguishes A1 from A2. A single timeout supplies no
proof of parallel waiting.

**Why the gate is local.** All 305 gates started their recorded work after
admission with a local `lex check` of generated outputs. This can require the
main checkout and local manifests. [Gate execution](../internal/tasks/tasks.go)
takes one local admission for the remainder. A later PC vet, host timeout
or nested step can change the task's final `here` or `pc_steps`. Counting
that as a PC retry for the earlier local check misattributes the wait.
Moving just one later step would still leave that ticket.

**What could have gone.** With the user's `when: always`,
[placement](../internal/tasks/remote.go) offers eligible work to the host
first. The `busy` path has narrower eligibility and can keep a cheap step or
a price probe here. There is no positive evidence for that last choice in
this cohort. B2 and B3 are **currently rejected** by the command classifier.
They are candidates for changing the rule. Strictly eligible but untried
work accounts for zero confirmed hours. C records restrictions to respect,
including caller choices. It cannot prove that every caller needed the flag.

**Follower estimate.** For each admitted decision at time `t`, let `q` be
`waits.queue` and `h` the sum of load, reserve, IO and writeback. Put the
queue in `[t−h−q, t−h)` and the head in `[t−h, t)`. Clip the head at
the preceding admission time to avoid counting two heads for one instant.
Intersect it with every other admitted ticket's queue. This assigns 419.493
hours. Leave gaps, quiet time, pre-window heads and uncertain handovers
unassigned. Priority interruptions and the order of quiet and queue can
change attribution. A long-running job can also raise pressure after it
leaves the head. The trace cannot assign that later CPU cost to its owner.

## Where local work could move

C1–C5 below are placement groups. Option C later in the document is a
separate change to the load forecast. The estimates use the same [PC queue
replay](#how-d-and-e-are-priced) as E. All hours are summed task-hours.

### Bounds for whole groups

The first column removes every ticket in one group immediately, including
avoidable head time and followers. Each follower second is credited only
once. Quiet time stays. This is a ceiling within the fixed trace. The next
columns instead offer each ticket as one PC job with a 180 s deadline.
They assume every dependency and output can be handled and retain all
existing PC traffic. This deliberately unrealistic exercise prices the
size of each pool. In particular it cannot license moving an install, a
service, an explicit pin or a complete gate.

| Group | Ceiling, laptop h saved | PC wins / offers | Laptop h saved with timeout | Added PC wait h | Crossings |
|---|---:|---:|---:|---:|---:|
| C1 explicit local | 171.883 | 243 / 326 | 140.131 | 28.893 | 188 |
| C2 gates | 166.580 | 247 / 305 | 128.235 | 24.252 | 164 |
| C3 test DB | 92.275 | 128 / 169 | 65.883 | 14.673 | 91 |
| C4 inputs | 135.209 | 187 / 231 | 108.505 | 16.605 | 74 |
| C5 outputs and actions | 120.113 | 186 / 217 | 102.238 | 12.808 | 43 |

PC cost includes the extra wait of other PC callers. It excludes execution,
transfer and provisioning. A crossing is an existing PC success pushed over
its 180 s deadline in the simulation. The model keeps it successful. Real
fallback could undo much of the apparent gain. The one-job assumption
requires bundling for multi-step tasks. Sending a separate request for
each step would require another replay. Never add rows across scenarios.

### Decision by laptop hours per unit of work

One unit is one bounded change or review with its tests and rollback.
These relative costs are planning judgments. Charge one for a caller-only
correction, two for a parser and its
placement integration, four for a multi-part change within one workflow,
six to eight for a new shared environment or transport across workflows.
Include owner work outside graft. Rank by **(own saving + half the follower
saving) / units**. The half weight discounts the uncertain placement of
head intervals. The table still reports the full modeled saving. Use
crossings, operational risk and independent reversibility to break close
calls. Each row assumes all named candidates pass review.

| Slice | PC wins / offers | Laptop h saved | Added PC h | Crossings | Units | Weighted h/unit |
|---|---:|---:|---:|---:|---:|---:|
| **C1 short acceptance review** | 0 / 0 | 29.125 | 0.000 | 0 | 1 | 24.526 |
| C1 direct Go checks | 23 / 28 | 18.077 | 3.812 | 28 | 4 | 3.041 |
| C2 targeted static analysis | 11 / 12 | 4.972 | 0.569 | 3 | 4 | 1.174 |
| C3 integration tests first | 55 / 69 | 21.605 | 5.869 | 30 | 6 | 2.985 |
| C3 all direct Go tests | 87 / 113 | 47.758 | 11.379 | 75 | 8 | 4.617 |
| **C4 absolute linter path** | 12 / 14 | 6.029 | 0.866 | 2 | 1 | 4.559 |
| C4 linked packages | 14 / 19 | 6.025 | 0.972 | 7 | 4 | 1.361 |
| C4 cache inputs | 55 / 69 | 25.199 | 4.916 | 25 | 6 | 3.197 |
| **C5 merge checks** | 30 / 31 | 31.421 | 2.187 | 9 | 4 | 5.227 |
| C5 file reports | 64 / 74 | 35.533 | 4.192 | 10 | 8 | 2.850 |
| E Go pattern | 4 / 4 | 2.666 | 0.217 | 0 | 2 | 0.986 |
| E Go and reviewed Python | 16 / 19 | 9.942 | 0.848 | 2 | 5 | 1.549 |

Choose C1 first. C4 can run alongside it with a single caller change and
two crossings. C5 has the best PC return per unit in this ranking. Give
it the next four units. With no follower credit C5 falls to 2.599 h/unit,
below C4 at 3.089 and C3 Go at 3.264. C3 needs twice the work of C5 and
risks 75 crossings plus a new database service. Revisit it after measuring
PC headroom and actual fallback. The difference between 4.617 and 4.559
cannot establish a reliable ranking.

### C1. Which callers asked for a local run?

All 326 task records say `GRAFT_HEAVY=local (--local)`. All have one
recorded exec step. The wrapper signature identifies an acceptance runner.
The other records identify exec classes and sometimes a repository.
They lack person or agent attribution. A private roll-up groups by repository,
class and the forms below. Unversioned directories keep their class prefix.
The public trace contains no repository identifiers.

| Class and recorded command form | Tickets | Own queue h | Behind h |
|---|---:|---:|---:|
| `exec:bash` acceptance wrapper, short local step | 38 | 19.518 | 10.273 |
| Same wrapper with nested host wait | 37 | 13.536 | 7.838 |
| Remaining acceptance wrappers | 5 | 0.970 | 0.825 |
| Other `bash`, `sh` or `env` commands, including local data and service calls | 86 | 23.077 | 15.840 |
| `exec:go` direct `go test` or `go vet`, repository present, no visible overlay | 28 | 6.242 | 11.880 |
| Other Go tests, including overlays and scratch copies | 49 | 17.092 | 16.817 |
| Go builds, often with a local output | 41 | 13.149 | 7.711 |
| Other Go invocations such as `go run` | 8 | 1.810 | 1.501 |
| Other executables, including scripts, browsers and benchmarks | 34 | 9.074 | 13.308 |

The `worker-accept` wrapper accounts for 80 tickets across the first
three rows. A single repository contributed 36 of the 38 short checks
and 18.393 queue hours. Start the one-unit review there. The two
remaining checks need independent confirmation. The wrapper uses
`graft exec --heavy --local -- bash -c …` to
write progress and logs locally. It clears the local override inside the
wrapper, so inner work can already go to the PC. The short screen requires
step wall and CPU each below one second, tree memory at most 300 MB and
no recorded host wait. It is an **audit list**. The truncated shell line
does not prove what ran, especially on early failure. At the submitting
caller, use the existing `--accept-light` option only for verified bounded
file or result checks. Retain all checks, logs, failure semantics and the
outer admission for unknown or heavy shell work. A wrapper with heavy
children can lose its outer ticket only when every such child has its own
admission. No benefit from those 37 nested cases is booked.

For direct Go calls, four caller audits would need to verify inputs,
selected tests and skips before callers drop pins. A plain test command
can read a template from an environment variable and silently skip without
it. Local replay data, benchmark hardware and outputs consumed on the
laptop also stay pinned. Staging a declared fixture and returning a named
output are separate changes. No global override is safe.

### C2. Can the gate release local admission between steps?

Yes, with a new admission on return. [Gate execution](../internal/tasks/tasks.go)
already sends eligible steps separately. `admitGateStep` chooses a host and
`enterSplit` waits once for the first local step. `splitLeave` outlives a
PC step, while the startup reserve can expire much earlier. The waiting
head has already left the FIFO. Releasing the scope later cannot recover
the 101.468 hours spent waiting for the first admission.

Of 305 gates, 295 recorded PC steps. In 290 of them the next local block
would need to rejoin, **401 additional joins** in all. Charging each return
the original gate's queue time adds **130.195 laptop hours** with zero new
PC offers. This sensitivity assumes identical backlog at return. Even free
re-entry would save zero initial queue hours. If tried, close only an owned
scope after its last child, preserve the parent and memory ceiling, clear
the local admission state and reacquire before any local fallback. Preserve
step order, advisory handling and cancellation. Never carry a stale
admission past a release.

Instead consider sending built-in `staticcheck` with verified tool, module
directory and flags. Of 222 gates with that local step, just 12 move below
the [light remainder thresholds](../internal/stats/lightgate.go) when it is
removed. Count known local process CPU at most 2 s in aggregate and tree
memory at most 300 MB per step. Real eligibility needs five matching,
successful uncached histories under the same gate key. These 12 are an
optimistic retrospective screen. Keep lex, formatting and local manifests
here. A host refusal requires heavy fallback before running here. Pricing
all 222 offers gives 182 wins but still only 11 avoided tickets for
**15.315 added PC hours and 111 crossings**. Targeting requires placement,
tool verification, history and fallback work. Keep the single local
admission.

### C3. What would a PC test database require?

Read-only `ssh pc` inspection on 15 December found a working Docker
server 29.9.3, Compose 5.7.1 and a cached `postgres:18-alpine` image.
The three main application configurations checked and this repository
use that image with Unix sockets. No host `psql`, `postgres` or
`pg_isready` was on PATH. No active system PostgreSQL, TCP listener on
5432 or graft test socket was visible. An unrelated application runs its
own PostgreSQL container. Leave it alone. No database was started. Docker
access in the login shell does not prove access in the remote worker.

[Placement](../internal/tasks/remote.go) binds `test_db` before command
placement. Start with 69 one-step integration tests. Another 44 direct
Go tests have a similar shape. Keep the 56 remaining cases, including
shell orchestration, local until reviewed. Six work items cover a trusted
host-side provisioner, isolated socket and test-only DSN, migration hashes
and locking, worker handoff, resource accounting and lifecycle cleanup.
Two more cover additional command forms and cross-project validation.

Reuse [test DB semantics](../internal/testdb) on a dedicated PC instance.
Pass a project and test specification, never the laptop DSN, Docker socket,
production environment or arbitrary host mounts. Validate the database
name, isolate concurrent copies, run migrations against the exact tree
and keep generated state outside the source. Charge provisioning and DB
CPU to host admission. Cap memory, tmpfs and concurrency. Test clean start,
schema divergence, service loss, cancellation and leak cleanup. Require
the same tests and results. The 169 container readings sum to 20.159
core-hours. Shared activity can appear more than once and startup is
missing. They cannot establish spare capacity on the PC.

### C4. Which inputs can travel?

Fourteen single-step checks name an absolute `glint check` executable
outside the tree. Use a caller-side tool name resolving to the verified
copy. The laptop and PC binary hashes matched at inspection. Check the
[installed copy](../internal/tasks/tasks.go), effective arguments, package
roots and output mode on each offer. A different binary or actual outside
argument keeps the job local. Never strip arbitrary absolute prefixes.

Nineteen other checks have linked packages. Rebuild pinned dependencies
in a PC cache, verify versions, resolve links inside the isolated tree
and compare results. The 69 `cache.files` cases need input manifests,
dependency provisioning, cache identity, a bundled runner, output handling
and validation. Sixty have 24 steps each. Uploading a lock file alone
would leave the scripts without their dependencies. The other 129 include
scratch trees, clone state, tools and environment. Require a reproducible
snapshot and explicit inputs or keep them local. Never send an entire
environment to solve a missing variable.

### C5. What actually has to be written here?

The high-return slice is 31 merge checks beginning with `go vet`. A
script-wide scan sees a success marker. The reviewed quick merge branch
returns before that write, yet still reads Git state to select checks.
A blanket write exemption would be wrong. Four work items cover local
selection, a read-only PC bundle, result reconciliation and equivalence
tests. Keep the tree digest, base, changed paths, skip decisions and any
marker ownership local. Send the matching snapshot and selected inputs.
Run the same ordered checks, including any final consistency check, under
one PC admission. Recheck the digest before accepting the result. If Git
preparation itself requires heavy admission, keep that ticket and claim
no saving for it.

The 74 file-report cases include 51 one-step and 23 three-step runs.
The latter include service preparation. Returning a test report alone
cannot move the service. Budget for report transport, validation and
atomic publication, versioned browser and package inputs, service and
fixture isolation, cleanup and equivalence tests. Reject missing, stale,
oversize or partial results. The remaining 112 include builds, installs
and service actions. Only move a build with a declared artifact and a
verified return path. Leave local state transitions on their owner.

### Joint replay of the chosen slices

| Enabled slices | Laptop h saved | Laptop total h | Added PC h | PC total h | Crossings |
|---|---:|---:|---:|---:|---:|
| C1 review only | 29.125 | 462.688 | 0.000 | 144.591 | 0 |
| C1 and C4 path | 35.126 | 456.687 | 0.866 | 145.457 | 2 |
| Largest short-check caller only, C4 path and C5 merge | 64.357 | 427.455 | 3.068 | 147.659 | 10 |
| **C1, C4 path and C5 merge** | **65.762** | **426.050** | **3.068** | **147.659** | **10** |
| Same three at p90 PC head time | 65.447 | 426.365 | 5.276 | 149.867 | 20 |
| Just C4 path and C5 merge | 37.304 | 454.508 | 3.068 | 147.659 | 10 |
| Chosen plus E Go | 68.380 | 423.433 | 3.295 | 147.886 | 10 |
| Chosen plus C3 direct Go | 106.071 | 385.741 | 14.704 | 159.295 | 95 |

For all remote slices insert the extra offer at the original local queue
entry. This approximation also applies to a later gate step and ignores
the time needed for Git selection. Preserve old PC traffic for nested
steps. A short check cleared by its caller runs locally with no heavy
admission, retains its execution time and adds no PC offer.

The chosen trial removes 38 local tickets by review and 42 through PC
wins on 45 offers. The three misses keep their old local wait. Queue time
falls to **388.013 h**. Total saving comprises **33.413 own and 32.349
follower hours**. At half follower credit the saving is **49.588 h**.
The displaced commands used 1.592 core-hours of recorded local step CPU.
Actual PC demand could differ. With the same severe fallback charge used
below, the laptop total rises to 431.798 h. Run the slices together in the
model because followers and PC conflicts overlap.

## Other options and costs

### A. Replace the candidate and reserve by measured class CPU

Let `d = wall_s − wait_s` and `u = (user_s + sys_s) / d` in cores. Waiting
must not make a task look cheap. The original analysis floors d at 1 ms.
The matched sample includes 1,485 laptop and 5,791 PC admissions.

| Example class | Runs | Candidate p50 / p90 | Post-admission CPU p50 / p90 |
|---|---:|---:|---:|
| Laptop split gate | 79 | 1.50 / 2.50 | 0.27 / 1.67 |
| Laptop unit tests | 61 | 1.50 / 2.00 | 1.23 / 1.65 |
| PC shell wrapper | 4,416 | 3.50 / 4.00 | 1.40 / 3.18 |
| PC environment wrapper | 281 | 4.50 / 8.50 | 1.83 / 5.52 |

The original `analyze.py` fixed-overlap model gives laptop hours of
491.81 → 413.21 at p50 or 449.84 at p90, PC 144.59 → 35.46 or 69.24.
It trains on the whole day, including future runs and 428 singletons among
434 PC classes. It also scales both live reserves and unseen load by the
machine-wide mean CPU/candidate ratio. Some unseen load already comes from
measured CPU. Changing the quantile cannot justify that reduction.

The median misses the tail and lowers the rate required to drop the
reservation. P90 already protects variable classes in the default
[20-sample history](../internal/stats/stats.go). Substituting whole-run
CPU during `reserve_s` suggests excess reservations averaging 0.19 cores
on the laptop and 1.10 on the PC. Actual startup CPU was unobserved.

### B. Release by observed CPU

The [reserve poll](../internal/loadgate/loadgate.go) already releases after
observing at least half the estimate over two seconds, at completion or at
the settle cap (default 30 s). Held reservations wait for start. Unseen load
uses the positive part of rate minus its 60 s moving average with decay once
measured. Replacing the reserve with the first low reading risks concurrent
compiler starts after setup. Measure startup bursts before revisiting it.

### C. Reduce only the PC head's LA1 term

The first design kept full runnable and live reserve C. It offered a second
LA1 check to one ordinary task at a time after a forecast-only block. For
the last 20 same-class runs of at least one active second define

```text
M = ceil(2 × median(u)) / 2
H = max over recent runs of u × (1 − exp(−d / 60))
T = max(1, C − 1, M, H)
runnable + live_reserve + C < 16
LA1 + unseen + T < 16
```

Use completions before the first logged wait and start history empty. Of
4,517 reserve snapshots associated with terminal attempts, 273 could fit
before H and ownership checks. Keep the slot occupied until the original
finish (`skip` subsequent snapshots). For an earlier pass at s and decision
at t, credit `min(waits.reserve, t−s)` immediately before t. Credit its
overlap with the initial queue interval of admitted followers. Keep refusals
fixed, including nine passing snapshots without measured outcomes. The
export lacks explicit-core, half-mode and interruption flags. The estimate
assumes ordinary eligible work where readings exist.

This advances 144 PC starts, saving 0.307 head and 1.484 follower hours.
The maximum forecasts are 15.5000 runnable and 15.9966 LA1. Substituting
the eventual CPU and duration gives one runnable proxy over 17.6, also
present at the original start, and zero LA1 proxies over 17.6. This leaves
very little margin and earns no measurable laptop saving with fixed
placement. Retain the existing calm boundary and leave C out of the trial.

### D. Keep a PC attempt longer

With [two-phase control](../internal/tasks/remote_queue.go), a portable step
can join the local FIFO after a confirmed refusal and retry on the PC every
60–75 seconds after refusal. It retains the local position. Without control
a refusal can send it to the laptop alone.

- **D2** keeps the first 180 s timeout. Extend the first retry to 360 s
  while local admission remains active. Also test 240 s to stay within
  the existing gap before the next retry.
- **D1** keeps the initial PC ticket another 60 s and joins the laptop at
  180 s. This requires a soft timeout notification and cooperative worker
  support. Simply increasing the configured timeout delays the local join.
  D1 tests the upside even if the laptop can join on time.

D1 has the largest historical laptop saving. Of 70 additional PC wins over
local admissions, **66 came from A2**. Every A2 join predates the first
observed withdrawal's queue entry. The later race cohort alone saves only
2.115 laptop hours and puts 73 existing PC starts across the 180 s line.
The increase in PC delay and the change in retry behavior within the day
make a broad extension a poor first choice.

### E. Move narrowly identified command forms

[Command classification](../internal/tasks/bound.go) scans joined argument
text for paths and writes. Four direct Go tests named a slash-separated
subtest pattern after `-run`. The recorded outside path starts with `/^`.
Treat a proven pattern value as a pattern for the path check. Preserve the
original argv. Keep real paths, output flags, wrapper commands, shell text,
Git requirements and all other placement checks in force. An uncertain
parse keeps the old decision.

The laptop had 28 matched `exec:python3` admissions and the PC had 97.
Fifteen laptop `python3 -c` calls tripped a write or embedded Go-command
rule, including comparison text read as redirection. The recorded text is
truncated and cannot establish portability. Under the separate
`exec-remote-optin` work, allow a reviewed tree-only check with known
interpreter, dependencies, working directory and stdout result. Prefer a
named check with declared inputs. Require explicit opt-in for each approved
form. Keep database, service, local file, environment and output requirements
binding. Do not exempt arbitrary inline code.

### F. Raise the PC limit

A higher limit admits more forecasts at the cost of headroom for games and
other foreground work. The user chose 16 on 12 December. Hardware threads
do not establish usable capacity. Exclude this option.

## Waiting estimates for C, D and E

Each row changes one rule. Queue is the laptop queue component for the
original admitted cohort. Laptop and PC totals include all six wait reasons
and both terminal outcomes on that machine. Keep local time through a new
withdrawal, so a changed verdict alone cannot erase a wait. Trials include
simultaneous waits and retries. **Do not sum the machine columns as caller
time.** Crossings count previously successful PC wrapper attempts shifted
from below 180 s to at least 180 s.

| Rule | Laptop queue h | Laptop total h | PC total h | Crossings |
|---|---:|---:|---:|---:|
| Recorded | 452.038 | 491.813 | 144.591 | — |
| C, one-core LA1 reduction at most | 452.038 | 491.813 | 142.801 | — |
| D2, first retry 360 s | 450.757 | 490.505 | 151.296 | 130 |
| D2, first retry 240 s | 451.233 | 490.988 | 146.327 | 50 |
| D1, initial attempt 240 s, local joins at 180 s | 412.108 | 450.710 | 154.898 | 161 |
| D1, only observed races | 449.960 | 489.697 | 146.360 | 73 |
| E, Go pattern only | 449.475 | 489.147 | 144.808 | 0 |
| E, Go plus all reviewed Python candidates | 442.395 | 481.871 | 145.439 | 2 |
| E, only entries since the first observed race | 449.792 | 489.546 | 144.862 | 1 |

The last two restricted comparisons leave earlier traffic unchanged in the
same 24-hour totals. Only four Python candidates and no Go patterns entered
in the later period. Two of the four win. This sample is too small to rank
the alternatives by a few minutes.

### How D and E are priced

1. **Link attempts.** PC run IDs differ from the laptop's. For each timed-out
   host step use a unique PC refusal lasting at least 179 s ending within
   one second before the laptop step record. Drop contested links. Link
   each withdrawal to the unique PC wrapper admission in the preceding
   half second. D1 can price 110 A2, 13 A1 and 105 withdrawals. D2 can price
   13 A1 and 89 withdrawals with a timed-out first retry. Leave ambiguous
   attempts in baseline traffic. No shared ID proves these time matches.
2. **Calibrate the PC queue.** Preserve the observed order of heads. A
   refusal spending less than 10 ms outside queue has no service time.
   Its arrival sets its position if extended. For other heads take the
   decision time less the later of arrival and the preceding head's end.
   Clamp sub-100 ms arrival inversions to head order. This includes the
   handover and measurement time omitted by a simple sum of reasons. The
   zero-change run must reproduce both totals with zero displacement.
3. **Price added work.** Use the PC wrapper common to the refusals.
   Among 474 successful starts with elapsed wait at least 150 s, mean
   head time is 15.537 s and p90 is 26.196 s. Use the mean as the additional
   service required at an extended deadline or at an E arrival. An attempt
   starts after that service and any preceding backlog only if it beats
   its deadline. D also has to beat the original local decision. E joins
   the PC at the original local entry and has 180 s. Keep the old local
   wait on a miss and charge the PC attempt. This freezes the local queue
   even though the caller would join it later and might retry. Ignore
   migration overhead and changes in execution speed. Actual work still
   has to pass the unchanged pressure gate.
4. **Propagate delay.** Delay later PC heads until idle gaps absorb the
   added service. Keep the original finish as a floor for each incumbent.
   Preserve unrelated refusals at their deadlines. On a D win remove linked
   later retries and any superseded PC winner, subtracting their recorded
   wait components. Keep unmatched traffic. On a miss retain later traffic
   as background, even if a 360 s attempt would reschedule the next retry.
   The long-timeout row is particularly uncertain. A real coordinator must
   never run two attempts concurrently. D1 without any credit for removed
   attempts costs 160.279 PC hours.
5. **Remove only avoidable laptop time.** On a PC win remove the saved
   suffix of the local head and queue. E avoids joining locally altogether.
   Subtract the intersections of removed head intervals with the queue
   time each follower still actually pays. Exclude quiet. Hold all other
   arrivals, CPU pressure and priorities fixed. Earlier PC wins for the 146
   withdrawals affect PC traffic only. The combined E row moves four Go
   and twelve Python calls. It saves 5.548 own hours and 4.394 behind them.
   PC attempts add 0.349 h and displacement adds 0.499 h.

**Sensitivity.** At p90 service, E yields 481.871 laptop and 146.036 PC
hours, D1 yields 457.753 and 161.739. The model keeps delayed PC incumbents
successful. Some could time out instead. As a separate stress case, assign
each crossing the average A2 cost including followers (0.575 h). D1 then
reaches 543.247 laptop hours, D2 at 360 s reaches 565.225 and E reaches
483.020. Just 55 of the 161 crossings at that cost would erase D1's
advantage over the central E estimate. This deliberately severe case does
not reprice PC traffic, resolve overlaps or claim every delayed attempt
falls back.

For comparison with the earlier exploratory model, consider explicit local work. If callers
independently clear one in ten pins, replaying each of ten offsets in
decision order gives mean totals of 475.663 laptop and 147.048 PC hours,
with 19.8 crossings. This measures exposure to the assumption. There is
no evidence that a tenth is movable. Keep these hours out of E.

### Audit trail

The original `analyze.py` summaries supply the baseline by reason. Retain
eight decimals before summing and round the displayed results independently.
For a private source check, use the original export directory, the laptop
journal directory with the rotations used on 15 December, and the
concatenated PC admissions journal. The two commands below regenerate the
anonymous inputs. They require the original records, which rotate.

```sh
python3 -B admission-pc-share.py --extract "$EXPORT_DIR" "$PC_ADMISSIONS" | cmp - admission-pc-share.csv
python3 -B admission_placement.py "$EXPORT_DIR" "$LAPTOP_LOGS" "$PC_ADMISSIONS" | cmp - admission-placement.csv
```

The placement file lists laptop rows in decision order with group, entry
and decision seconds relative to noon, queue and non-quiet head seconds,
review tag, a group-specific measurement and sampled local step CPU seconds
where used. For short C1 checks the measurement counts checks from the
same repository. For C2 it counts PC-to-local transitions (−1
means no PC step), for C3 it records container CPU seconds and for cache
and report jobs it counts steps. W denotes withdrawals. PC rows follow
with outcome, entry and decision seconds, linked laptop row (one-based,
zero if absent), attempt number
(zero for the eventual winner) and recorded wait seconds for linked rows.
S denotes a wrapper admission, P another admission, F a head refusal and
Q a queue-only refusal. The file contains no commands, directory names,
process IDs or run IDs. The optional private owner report uses the same
arguments as the second command with `--private-pins` before the paths.
It verifies the public trace before printing names. Keep that output
outside the repository.

## Adversary

**A fast failure looks like a light acceptance check.** A failed lookup
or a missing fixture can finish in milliseconds. A later invocation may
launch a compiler. The caller must review the full command on both success
and failure paths and opt in only a bounded check. Preserve the heavy
wrapper for ambiguous shell text. If all reviews fail, the two PC changes
still stand on their own.

**An absolute path or a marker can change the result.** A second linter
on PATH, missing generated input, stale base or partial diff can turn a
failure into a pass. Verify the executable and snapshot at dispatch and
the result identity on return. Keep the previous placement if any input
is missing. A host failure after a possible start never authorizes another
execution. A change of tree invalidates the result. A local write stays
under the original local success conditions.

**The follower gain may disappear.** A blocked head may reflect CPU or
IO pressure that will still face its successor. Removing that head need
not advance the next ticket at all. Use the own-only result and half-credit
ranking alongside full overlap. The combination of no light candidates
and no follower credit leaves just **13.486 laptop hours** for the PC
changes before displacement. Reject the trial if measured caller wait
does not improve.

**Why defer the database or longer PC waits?** The database addition
takes the selected trial to 95 crossings and requires a new service under
load. A longer first attempt mostly helps the earlier serial fallback
cohort. Both can create new laptop arrivals just as the queue starts
shrinking. Measure displacement on the current retry policy first.

**A burst can spoil a game even below the PC limit.** The trial preserves both admission rules. Every heavy PC bundle queues and publishes its full
reserve under the existing lock. Keep runnable and LA1 forecasts strictly
below the effective limit for ordinary starts. Preserve IO, dirty data,
quiet and half-mode gates on each machine independently. Separate existing
exceptional starts, including the five PC starvation hatch admissions in
the window. A valid start cannot cap later peaks. Suspend further offers
on a foreground regression. Disabling the trial cannot reclaim CPU from
a running command. Never increase the thread count to meet the estimate.

**CPU accounting and timing links can be wrong.** The sender omits remote
CPU. Missing children, concurrent database users and cached steps distort
samples. Preserve the predictor and conservative placement on missing
evidence. Measure process trees on the executing host and compare
`graft_cpu_s` only across identical `graft_cpu_set` values, allowing for
peers. Replace timestamp inference with a stable step ID and attempt
number in the next measurement.

## Slices and tests

1. **Measure the control.** Correlate placement reason, local entry, host
   attempt, `READY`, answer, status, withdrawal and winner. Record the
   first step needing the local ticket. Test a gate with later PC timeout,
   a retry, a quiet interval, duplicate run IDs and an unmatched record.
   Require the partition to balance and an unchanged replay to give zero
   displacement. Measure caller wait as the union of overlapping waits.
2. **Review C1 at submission.** Compare the actual commands behind short
   wrappers. Test a file check, missing input, a fast failure before a
   heavy branch, unknown shell syntax and an independently admitted
   child. Preserve start signals, logs, timeout accounting and exit status.
   Verify no heavy child can inherit an unearned admission. Revert each
   approval independently.
3. **Offer C4 direct checks.** Compare identical inputs, package coverage,
   diagnostics and exit status. Test an absolute tool, a shadowed binary,
   stale hash, linked packages, profile output, an unrelated outside path
   and explicit local execution. Fall back to the original caller command
   when eligibility is uncertain.
4. **Pilot C5 on one merge workflow.** Verify the base, snapshot, file
   list, all checks and order against the local result. Exercise a
   documentation-only change, cached success, dirty tree, rename, missing
   input, changed tree during execution and failure of the last check.
   A stale result cannot update a marker. Disabling the bundle restores
   the full local workflow.
5. **Verify transport for both offers.** Cover `run` and `run_git`. Local
   admission complete at `READY` wins. Hold its reserve through `CANCEL`
   until valid `started: false`. On `GO` pause the local ticket. A confirmed
   timeout before worker start restores its FIFO position. Test cancellation,
   contradictory status, a started command exiting 125, one output stream
   and no duplicate execution.
6. **Measure and roll back.** Alternate control and trial over comparable
   hours and weekdays under stable retry settings. Record demand, carry-over
   queues, completed portable steps, PC share of execution CPU, oldest
   ticket and caller wait sum and p50/p95. Keep the original 15-hour target
   tied to its original selection, which became empty after placement
   changed. Also measure ordinary laptop wait against the later goals of
   halving a matched baseline and reaching p50 at most two minutes.

   Require more PC work and less caller wait without worse starvation or
   foreground latency. Compare equally covered 10-minute `sar` samples above
   110% of the effective LA1 threshold (13.2 and 17.6 in normal mode).
   Require no increase on either machine. Separate half mode and exceptional
   starts. Stop on a bypass, duplicate execution, result mismatch or
   interactive regression. Disable the affected change and drain existing
   work. Leave it off if the gain is lost in day-to-day variation. The
   replay establishes neither live load safety nor the laptop target.
