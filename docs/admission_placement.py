"""Placement and queue replay for the December admission study. Standard library only."""

import csv
import json
import math
import statistics
import sys
from collections import Counter, defaultdict
from datetime import datetime
from pathlib import Path

TRACE = Path(__file__).with_name("admission-placement.csv")
START = datetime.fromisoformat("2026-12-14T12:00:00+01:00").timestamp()
GROUPS = {
    "A1": "parallel retry",
    "A2": "first timeout only",
    "A3": "other host result",
    "B1": "busy or price",
    "B2": "inline Python review",
    "B3": "Go test pattern review",
    "C1": "explicit local",
    "C2": "local gate work",
    "C3": "test database",
    "C4": "local input or tool",
    "C5": "local output or action",
    "C6": "other binding",
    "U": "unknown",
    "W": "withdrawn",
}


def sec(text):
    return datetime.fromisoformat(text).timestamp() - START


def records(paths, field="time", low=0, high=86400):
    for path in paths:
        with path.open() as f:
            for line in f:
                item = json.loads(line)
                t = sec(item[field])
                if low <= t < high:
                    item["t"] = t
                    yield item


def classify(a, task, steps, attempts):
    if a["verdict"] == "withdrawn":
        return "W"
    if attempts and attempts[0]["reason"] == "queue_timeout":
        return "A1" if len(attempts) > 1 else "A2"
    here = task.get("here", "")
    if a["kind"].endswith(":gate"):
        assert steps[0]["step"].endswith("--outputs-under <root>") and not steps[0].get("host")
        return "C2"
    writes = "wrote files on the host:"
    if here.startswith(("pc path broken:", writes)) or (
        not here and any(s.get("here", "").startswith(writes) for s in steps)
    ):
        return "A3"
    if here.startswith(("this machine would not", "cheaper here", "price probe")):
        return "B1"
    if here.startswith("GRAFT_HEAVY=local"):
        return "C1"
    if "uses the test database" in here:
        return "C3"
    if a["kind"].endswith(":exec:python3") and here.startswith('"python3 -c ') and (
        " where it runs, and the host's files" in here or " runs go " in here
    ):
        return "B2"
    if here.startswith('"go test ') and " -run " in here and " names /^" in here:
        return "B3"
    if not here or here == "here":
        return "U"
    if any(s in here for s in ("outside", "home directory", "links out", "cache.files",
                               ".env", "clean clone")):
        return "C4"
    if any(s in here for s in ("writes", "report is a file", "install steps",
                               "service steps", "runs docker", "runs psql")):
        return "C5"
    return "C6"


def pin_form(task, step):
    # Stats truncates shell text. Never try to recover the inner argv.
    cmd = step["step"]
    exe = Path(cmd.split()[0]).name
    if cmd.startswith("bash -c unset GRAFT_HEAVY") and " worker-accept " in cmd:
        if (step["wall_s"] < 1 and step["user_s"] + step["sys_s"] < 1
                and step.get("tree_mem_mb", math.inf) <= 300 and not task["wait_why"].get("host")):
            return "short"
        return "nested" if task["wait_why"].get("host") else "wrapper"
    if exe == "go":
        if cmd.startswith(("go test ", "go vet ")) and "-overlay" not in cmd and task.get("repo"):
            return "direct"
        if " test " in cmd:
            return "fixture"
        return "build" if " build " in cmd else "run"
    if exe in ("bash", "sh", "env"):
        return "shell"
    return "other"


def light_sample(steps):
    return (all(s.get("tree_mem_mb", math.inf) <= 300 and
                (not s.get("builtin") or s.get("builtin_cost_known")) for s in steps)
            and sum(s.get("user_s", 0) + s.get("sys_s", 0) for s in steps) <= 2)


def details(group, task, steps):
    """Add anonymous review cohorts. These are screens, never permission to move work."""
    here = task.get("here", "")
    if group == "C1":
        assert here == "GRAFT_HEAVY=local (--local)" and len(steps) == 1
        return pin_form(task, steps[0]), ""
    if group == "C2":
        assert len(steps) == task["steps"]
        returns = sum(bool(a.get("host")) and not b.get("host") for a, b in zip(steps, steps[1:]))
        local = [s for s in steps if not s.get("host")]
        rest = [s for s in local if not s["step"].startswith("staticcheck ")]
        assert len(local) - len(rest) <= 1
        if len(rest) < len(local):
            tag = "thin" if light_sample(rest) and not light_sample(local) else "static"
        else:
            tag = "gate"
        return tag, returns if len(local) != len(steps) else -1
    if group == "C3":
        if len(steps) == 1 and steps[0]["step"].startswith("go test "):
            tag = "integration" if task["task"] == "test-integration" else "dbgo"
        else:
            tag = "dbrest"
        return tag, task.get("db_cpu_s", "")
    if group == "C4":
        cmd = steps[0]["step"] if len(steps) == 1 else ""
        if "cache.files" in here:
            return "cache", len(steps)
        if cmd.startswith("/") and "/glint check " in cmd and " names " in here:
            return "absolute", ""
        if cmd.startswith("glint check") and "links out" in here:
            return "linked", ""
        return "inputs", ""
    if group == "C5":
        if "report is a file" in here:
            return "reports", len(steps)
        if " writes ." in here and steps[0]["step"] == "go vet ./...":
            return "marker", ""
        return "outputs", ""
    return "", ""


def private_pins(tasks):
    """Private report for owners. Omit paths, command text, run IDs and arguments."""
    local, _ = load_trace()
    _, _, behind = overlaps(local)
    assert len(tasks) == sum(k == "C1" for k, *_ in local.values())
    groups = defaultdict(list)
    for i, repo, profile, tag in tasks:
        assert local[i][0] == "C1"
        groups[repo, profile, tag].append(i)
    yield ["repository", "class", "form", "count", "queue_h", "behind_h"]
    for key, ids in sorted(groups.items()):
        yield [*key, len(ids), round(sum(local[i][3] for i in ids)/3600, 6),
               round(sum(behind[i] for i in ids)/3600, 6)]


def extract(export, cache, pc_file, pins=None):
    """Read the original window. Export only elapsed times, groups and row references."""
    def parts(name, n):
        return [cache / (name + (f".{i}" if i else "")) for i in range(n, -1, -1)]

    local = [a for a in records(parts("admissions.jsonl", 1))
             if a["verdict"] in ("admitted", "withdrawn")]
    assert Counter(a["verdict"] for a in local) == {"admitted": 1492, "withdrawn": 146}
    local.sort(key=lambda a: a["t"])
    runs = {a["run"] for a in local}
    stats, broken = defaultdict(list), defaultdict(list)
    for s in records(parts("stats.jsonl", 3), low=-9000, high=90000):
        if s.get("run") in runs and s["kind"] in ("task", "step"):
            stats[s["run"]].append(s)
    for b in records([cache / "remote-broken.jsonl"], "at", -9000, 90000):
        if b.get("host") == "pc":
            broken[b["pid"]].append(b)
    with (export / "laptop-joined.csv").open() as f:
        ends = {j["time"]: j["end_time"] for j in csv.DictReader(f)}
    assert len(ends) == 1485

    pc = [p for p in records([pc_file]) if p["verdict"] in ("admitted", "refused")]
    pc.sort(key=lambda p: p["t"])
    failed = [p for p in pc if p["verdict"] == "refused"]
    assert len(pc) == 6708 and len(failed) == 915
    wrapper, = {p["class"] for p in failed}
    grants = [p for p in pc if p["verdict"] == "admitted" and p["class"] == wrapper]
    claims = defaultdict(list)
    local_rows, short_by_repo = [], defaultdict(list)
    for index, a in enumerate(local, 1):
        t = a["t"]
        entry = t - a["waited_s"]
        q = a.get("waits", {}).get("queue", 0)
        head = sum(v for k, v in a.get("waits", {}).items() if k not in ("quiet", "queue"))
        ss = stats[a["run"]]
        match = [s for s in ss if s["kind"] == "task" and s["time"] == ends.get(a["time"])]
        if not match:
            match = [s for s in ss if s["kind"] == "task" and s.get("profile") == a["kind"]
                     and s["t"] >= t and abs(s.get("wait_why", {}).get("queue", 0) - q) < .01]
        task = match[0] if len(match) == 1 else {}
        steps = [s for s in ss if s["kind"] == "step" and t-.005 <= s["t"] <= task.get("t", t)]
        attempts = [b for b in broken[a["pid"]] if entry-4 <= b["t"] <= t+1]
        group = classify(a, task, steps, attempts)
        if group in ("A1", "A2", "W"):
            remote = [s for s in ss if s["kind"] == "step" and s.get("host") == "pc"
                      and entry-2 <= s["t"] < t+1]
            assert len(remote) == len(attempts) and abs(attempts[0]["t"] - entry) < 2
            for number, (step, b) in enumerate(zip(remote, attempts), 1):
                if b["reason"] != "queue_timeout":
                    continue
                assert abs(step["t"] - b["t"]) < 2
                choices = [p for p in failed if p["waited_s"] >= 179 and 0 <= step["t"] - p["t"] <= 1]
                if len(choices) == 1:
                    claims[choices[0]["t"]].append((index, number))
            if group == "W":
                winner, = [p for p in grants if 0 <= t - p["t"] <= .5]
                claims[winner["t"]].append((index, 0))
        tag, metric = details(group, task, steps)
        if group == "C1" and pins is not None:
            repo = Path(task["repo"]).parent.name if task.get("repo") else "(no repository)"
            pins.append((index, repo, a["class"], tag))
        cpu = sum(s.get("user_s", 0) + s.get("sys_s", 0) for s in steps if not s.get("host"))
        row = [group, round(entry, 5), round(t, 5), round(q, 6), round(head, 6), tag, metric,
               round(cpu, 3) if tag or group in ("B2", "B3") else ""]
        local_rows.append(row)
        if tag == "short":
            short_by_repo[task["repo"]].append(row)
    for cohort in short_by_repo.values():
        for row in cohort:
            row[6] = len(cohort)
    yield from local_rows

    # PC rows in observed decision order. Include queue-only cancellations
    # at their original FIFO positions during replay, with no head cost.
    for p in pc:
        t = p["t"]
        q = p.get("waits", {}).get("queue", 0)
        kind = "S" if p["class"] == wrapper else "P"
        if p["verdict"] == "refused":
            kind = "F" if p["waited_s"] - q >= .01 else "Q"
        names = claims[t]
        link, attempt = names[0] if len(names) == 1 else (0, 0)
        paid = round(sum(p.get("waits", {}).values()), 6) if link else ""
        yield [kind, round(t - p["waited_s"], 5), round(t, 5), link, attempt, paid]


def load_trace():
    local, pc = {}, []
    last = order = -1e6
    with TRACE.open() as f:
        for k, a, b, x, y, *paid in csv.reader(f):
            a, b = float(a), float(b)
            if k in GROUPS:
                local[len(local)+1] = (k, a, b, float(x), float(y))
                continue
            # Keep decision order among actual heads, even when arrival
            # timestamps from two processes cross by milliseconds.
            if k == "Q":
                pos, service = a, 0
            else:
                assert order - a < .1
                pos = order = max(order, a)
                service = b - max(last, a)
                assert service >= 0
                last = b
            pc.append((pos, b, k, a, service, int(x), int(y), float(paid[0] or 0)))
    assert len(local) == 1638 and len(pc) == 6708
    return local, sorted(pc)


def overlaps(local):
    # Each head owns at most the interval since the previous decision.
    # Ignore quiet and leave uncovered queue seconds unattributed.
    heads, queue, behind = [], {}, Counter()
    last = -1e6
    for i, (k, a, t, q, h) in local.items():
        if k == "W":
            continue
        queue[i] = t-h-q, t-h
        heads.append((i, max(last, t-h), t))
        last = t
    for i, start, end in heads:
        for j, (u, v) in queue.items():
            if u < end and v > start:
                seconds = min(v, end) - max(u, start)
                assert i != j
                behind[i] += seconds
    return heads, queue, behind


def breakdown(local, behind):
    print("Laptop                   count    own h    behind h")
    for code, label in (GROUPS | {"A": "PC tried", "B": "policy review", "C": "local binding"}).items():
        ids = [i for i in local if local[i][0].startswith(code)]
        own = sum(local[i][3] for i in ids)
        print(f"{code} {label:23} {len(ids):4}  {own/3600:8.3f} {sum(behind[i] for i in ids)/3600:9.3f}")
    total = sum(q for k, _, _, q, _ in local.values() if k != "W")
    left = total - sum(behind.values())
    assert abs(total/3600 - 452.03792998) < 1e-6 and left >= 0
    print(f"Admitted {total/3600:.3f} h, attributed {sum(behind.values())/3600:.3f} h,"
          f" unassigned behind {left/3600:.3f} h")
    return total


def replay(local, pc, variant, cost, extra=60, retire=True, candidates=()):
    # Extend attempt 1 or 2 at its former deadline. E adds a PC attempt.
    events = pc
    if candidates:
        offers = [(local[i][1], local[i][1]+180, "E", local[i][1], 0, i, 0, 0)
                  for i in candidates]
        events = sorted(pc + offers)
    clock = -1e6
    wins = {}
    offered, moved = Counter(), Counter()
    extra_wait = shift = retired = 0
    risk = 0
    for _, end, kind, a, service, i, n, paid in events:
        if i in wins and retire:
            retired += paid
            continue
        if kind in ("P", "S"):
            # A later head inherits delay until an idle gap absorbs it.
            # Never take credit for speeding up an incumbent.
            finish = max(end, max(clock, a) + service)
            shift += finish - end
            risk += kind == "S" and end - a < 180 <= finish - a
            clock = finish
            continue
        if kind == "F":
            clock = max(clock, end)
        if kind != "E" and (not i or not variant.startswith(f"D{n}")):
            continue
        k, _, local_end, _, _ = local[i]
        if variant == "D1-race" and k == "A2":
            continue
        offered[k] += 1
        base = a if kind == "E" else end
        deadline = end if kind == "E" else min(end + extra, local_end)
        ready = max(base, clock) + cost
        extra_wait += max(0, min(ready, deadline) - base)
        clock = max(clock, min(ready, deadline))
        if ready < deadline:
            moved[k] += 1
            wins[i] = ready
    return wins, offered, moved, extra_wait, shift, retired, risk


def savings(local, heads, queue, wins):
    own = own_queue = followers = 0
    intervals = []
    for i, start, end in heads:
        if i not in wins:
            continue
        k, entry, _, q, h = local[i]
        # A new PC-only offer avoids joining the laptop. An extension
        # keeps every local second through the new withdrawal.
        cut = wins[i] if k.startswith("A") else entry
        own += min(q+h, end-cut)
        own_queue += min(q, max(0, end-h-cut))
        if end > max(start, cut):
            intervals.append((max(start, cut), end))
    for j, (u, v) in queue.items():
        if j in wins:
            v = min(v, wins[j]) if local[j][0].startswith("A") else u
        followers += sum(max(0, min(v, end)-max(u, start)) for start, end in intervals)
    return own, followers, own_queue


def bound_options(local, pc, heads, queue, behind, laptop, host, average, high, penalty):
    # A tag is a lead for owner review, not permission to ignore a local pin.
    tags, returns, database, cpu, lengths = {}, {}, {}, {}, {}
    short_counts = {}
    with TRACE.open() as f:
        for i, item in enumerate(csv.reader(f), 1):
            if i not in local:
                break
            k, _, _, _, _, tag, metric, seconds = item
            cpu[i] = float(seconds or 0)
            if tag == "short":
                short_counts[i] = int(metric)
            if tag in ("reports", "cache"):
                lengths[i] = int(metric)
            assert k == local[i][0]
            tags[i] = tag or k
            if k == "C2":
                returns[i] = int(metric)
            if k == "C3" and metric:
                database[i] = float(metric)
    print("Local screens            count   queue h  behind h")
    cohorts = defaultdict(list)
    for i, tag in tags.items():
        if local[i][0] in ("C1", "C2", "C3", "C4", "C5"):
            cohorts[tag].append(i)
    for tag, ids in sorted(cohorts.items(), key=lambda pair: local[pair[1][0]][0]):
        q = sum(local[i][3] for i in ids)
        b = sum(behind[i] for i in ids)
        print(f"{local[ids[0]][0]} {tag:20} {len(ids):4} {q/3600:9.3f} {b/3600:9.3f}")
    largest = max(short_counts.values())
    recurring = [i for i, n in short_counts.items() if n == largest]
    assert len(recurring) == largest
    print(f"Short checks from largest caller {largest},"
          f" queue {sum(local[i][3] for i in recurring)/3600:.3f} h")
    print("Multi-step counts (steps, tickets)", {tag: sorted(Counter(
        n for i, n in lengths.items() if tags[i] == tag).items()) for tag in ("reports", "cache")})
    rejoin = sum(max(0, n)*local[i][3] for i, n in returns.items())
    print(f"Gates with PC steps {sum(n >= 0 for n in returns.values())},"
          f" with returns {sum(n > 0 for n in returns.values())},"
          f" extra joins {sum(max(n, 0) for n in returns.values())},"
          f" at same queue wait +{rejoin/3600:.3f} h")
    print(f"DB CPU readings {len(database)}, sum {sum(database.values())/3600:.3f} core h")

    def calculate(name, choices, cost=average, light=False, static=False, effort=0):
        ids = [i for i, tag in tags.items() if tag in choices or local[i][0] in choices]
        wins, _, _, wait, shift, _, risk = replay(local, pc, name, cost, candidates=ids)
        count = len(wins)
        # Remote staticcheck can remove a ticket only with a light local remainder.
        if static:
            wins = {i: t for i, t in wins.items() if tags[i] == "thin"}
        if light:
            for i in recurring if light == "largest" else cohorts["short"]:
                assert i not in ids
                wins[i] = local[i][1]
        own, followers, own_q = savings(local, heads, queue, wins)
        gain = (own+followers)/3600
        delta = (wait+shift)/3600
        assert own >= own_q >= 0 and 0 <= gain <= laptop and delta >= 0
        print(f"{name:17} {len(ids):4} {count:4} {len(wins):4} {own/3600:8.3f}"
              f" {followers/3600:8.3f} {(own_q+followers)/3600:8.3f} {gain:8.3f}"
              f" {laptop-gain:8.3f} {delta:8.3f} {host+delta:8.3f} {risk:5}")
        if name == "+marker":
            remaining = (sum(v-u for u, v in queue.values()) - own_q - followers)/3600
            print(f"Chosen queue {remaining:.3f} h, drop {100*(own_q+followers)/sum(v-u for u,v in queue.values()):.2f}%,"
                  f" trial CPU {sum(cpu[i] for i in wins if tags[i] != 'short')/3600:.3f} core h,"
                  f" stressed laptop {laptop-gain+risk*penalty/3600:.3f} h,"
                  f" half credit {((own+.5*followers)/3600):.3f} h")
        if effort:
            per_unit = (own + .5 * followers)/3600/effort
            prices.append((name, effort, per_unit, own/3600/effort,
                           sum(cpu[i] for i in wins if tags[i] != "short")/3600,
                           sum(database.get(i, 0) for i in wins)/3600))

    prices = []

    print("All tickets removed in isolation, including followers once")
    for k in ("C1", "C2", "C3", "C4", "C5"):
        all_wins = {i: a for i, (group, a, *_) in local.items() if group == k}
        own, followers, own_q = savings(local, heads, queue, all_wins)
        print(f"{k} queue {(own_q+followers)/3600:.3f} all {(own+followers)/3600:.3f} h")
    print("Option            sent wins gone      own   behind  queue -   wait -   laptop     PC +       PC cross")
    for k in ("C1", "C2", "C3", "C4", "C5"):
        calculate(k+" bundle", [k])
    calculate("C1 review", [], light=True, effort=1)
    calculate("C1 direct", ["direct"], effort=4)
    calculate("C2 targeted", ["thin"], effort=4)
    calculate("C2 all static", ["thin", "static"], static=True)
    calculate("C3 first", ["integration"], effort=6)
    calculate("C3 Go", ["integration", "dbgo"], effort=8)
    calculate("C4 path", ["absolute"], effort=1)
    calculate("C4 deps", ["linked"], effort=4)
    calculate("C4 cache", ["cache"], effort=6)
    calculate("C5 reports", ["reports"], effort=8)
    calculate("C5 marker", ["marker"], effort=4)
    calculate("E Go", ["B3"], effort=2)
    calculate("E full", ["B2", "B3"], effort=5)
    for label, chosen in [
        ("light+path", ["absolute"]),
        ("+marker", ["absolute", "marker"]),
        ("+marker+Go", ["absolute", "marker", "B3"]),
        ("+marker+DB", ["absolute", "marker", "integration", "dbgo"]),
    ]:
        calculate(label, chosen, light=True)
        calculate(label+" p90", chosen, high, light=True)
    calculate("path+marker", ["absolute", "marker"])
    calculate("largest+PC", ["absolute", "marker"], light="largest")
    print("Option             cost  h/unit  own/unit  local CPU h  DB CPU h")
    for name, effort, score, direct, seconds, db in prices:
        print(f"{name:17} {effort:4} {score:8.3f} {direct:9.3f} {seconds:12.3f} {db:9.3f}")


def report(laptop, host):
    local, pc = load_trace()
    heads, queue, behind = overlaps(local)
    queued = breakdown(local, behind)
    transition = min(entry for k, entry, *_ in local.values() if k == "W")
    assert all((a < transition) == (k == "A2") for k, a, *_ in local.values() if k in ("A1", "A2"))
    durations = [s for _, end, k, a, s, *_ in pc if k == "S" and end-a >= 150]
    average = statistics.mean(durations)
    high = statistics.quantiles(durations, n=10, method="inclusive")[8]
    print(f"PC slow wrapper starts {len(durations)}, mean {average:.3f} s, p90 {high:.3f} s")
    serial = [i for i, row in local.items() if row[0] == "A2"]
    penalty = statistics.mean(local[i][3]+local[i][4]+behind[i] for i in serial)
    print(f"Mean serial fallback with followers {penalty/3600:.3f} h")
    central = {}
    for variant, cost, extra, retire in [
        ("base", average, 0, True), ("D2", average, 180, True),
        ("D2", average, 60, True), ("D1", average, 60, True),
        ("D1-race", average, 60, True), ("D1", high, 60, True),
        ("D1", average, 60, False), ("E-Go", average, 0, True),
        ("E", average, 0, True), ("E", high, 0, True), ("E-race", average, 0, True),
    ]:
        groups = {"E-Go": ("B3",), "E": ("B2", "B3"), "E-race": ("B2", "B3")}.get(variant, ())
        candidates = [i for i, (k, a, *_) in local.items()
                      if k in groups and (variant != "E-race" or a >= transition)]
        args = local, pc, variant, cost, extra, retire, candidates
        wins, offers, moved, wait, delay, saved, risk = replay(*args)
        own, followers, own_queue = savings(local, heads, queue, wins)
        assert 0 <= own_queue <= own and own_queue+followers <= queued
        if variant == "base":
            assert not (own or followers or wait or delay or saved or risk)
        total = laptop - (own+followers)/3600
        if variant in ("D1", "E") and cost == average and retire:
            central[variant] = total
        print(f"{variant} +{extra}s cost {cost:.3f} retire {retire} offers {dict(offers)} wins {dict(moved)}"
              f" queue {(queued-own_queue-followers)/3600:.3f} h")
        print(f"  laptop {total:.3f} (own -{own/3600:.3f}, behind -{followers/3600:.3f})"
              f" PC {host+(wait+delay-saved)/3600:.3f} (extra +{wait/3600:.3f} delay +{delay/3600:.3f}"
              f" removed -{saved/3600:.3f}) crossings {risk} stressed laptop {total+risk*penalty/3600:.3f}")

    threshold = math.ceil((central["E"] - central["D1"]) * 3600 / penalty)
    print(f"Serial fallbacks to erase D1's laptop advantage over E: {threshold}")

    bound_options(local, pc, heads, queue, behind, laptop, host, average, high, penalty)
    # Separate sensitivity only, conditional on callers removing unnecessary pins.
    pinned = [i for i in local if local[i][0] == "C1"]
    values = []
    for offset in range(10):
        wins, _, _, wait, delay, _, risk = replay(local, pc, "audit", average, candidates=pinned[offset::10])
        own, following, _ = savings(local, heads, queue, wins)
        values.append((laptop-(own+following)/3600, host+(wait+delay)/3600, risk))
    print("One in ten local pins cleared by callers, mean laptop/PC/crossings",
          *(f"{statistics.mean(x):.3f}" for x in zip(*values)))


if __name__ == "__main__":
    private = sys.argv[1:2] == ["--private-pins"]
    if len(sys.argv) != 4 + private:
        sys.exit("Expected the export directory, laptop journal directory and PC admissions file")
    writer = csv.writer(sys.stdout, lineterminator="\n")
    pins = [] if private else None
    rows = extract(*map(Path, sys.argv[1+private:]), pins=pins)
    if private:
        with TRACE.open() as f:
            actual = [[str(value) for value in row] for row in rows]
            if actual != list(csv.reader(f)):
                sys.exit("Placement trace differs from original records")
        writer.writerows(private_pins(pins))
    else:
        writer.writerows(rows)
