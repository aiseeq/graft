"""Offline extension of the 15 December fixed-overlap calculation (Python 3.11+)."""

import argparse
import bisect
import csv
import json
import math
import statistics
import sys
from collections import defaultdict
from datetime import datetime
from pathlib import Path

# Terminal waits by reason in hours, before rounding in the two summaries.
# Each pair is admitted, refused. Keep cancellations in the baseline.
REASONS = "queue load reserve io quiet writeback".split()
WAITS = {
    "laptop": [(452.03792998, 12.04956083, 7.34973053, 3.80598414, 13.67411663, .11860185),
               (2.77518693, 0, .00146820, 0, 0, 0)],
    "pc": [(85.55501608, 1.80121217, 11.64389714, .22899629, 0, 0),
           (44.32741402, .29201773, .74272772, 0, 0, 0)],
}
LIMIT = 16
COLUMNS = ("skip,candidate,r_live,la_unseen,median,max_impact,cpu,impact,"
           "later_r_live,later_la_unseen,head_s,queue_s")
START = datetime.fromisoformat("2026-12-14T12:00:00+01:00").timestamp()


def timestamp(row, field="time"):
    return datetime.fromisoformat(row[field]).timestamp()


def key(row):
    return row["run"], int(row["pid"])


def opportunities(directory, journal):
    """Reduce the private export to numeric inputs. No names, IDs or timestamps."""
    for host, expected in WAITS.items():
        summary = json.loads((directory / f"{host}-summary.json").read_text())
        for verdict, hours in zip(("admitted", "refused"), expected):
            recorded = tuple(summary["wait_hours"][verdict].get(k, 0) for k in REASONS)
            assert recorded == tuple(round(x, 4) for x in hours)
        observed = summary["fixed_overlap_model"]["p50"]["observed_all_h"]
        assert abs(observed - sum(map(sum, expected))) < 1e-7

    jobs, samples, first = {}, [], {}
    with journal.open() as source:
        for line in source:
            a = json.loads(line)
            t = timestamp(a)
            if not START <= t < START + 86400:
                continue
            k = key(a)
            if a["verdict"] in ("admitted", "refused"):
                assert k not in jobs
                jobs[k] = a
            elif a["verdict"] == "wait":
                first[k] = min(first.get(k, t), t)
                if a["measure"] == "reserve":
                    samples.append((t, k, a))
    assert len(jobs) == 6708 and sum(k in jobs for _, k, _ in samples) == 4517
    queues = []
    for a in jobs.values():
        if a["verdict"] == "admitted":
            start = timestamp(a) - a["waited_s"]
            queues.append((start, start + a.get("waits", {}).get("queue", 0)))
    assert len(queues) == 5793
    for verdict, hours in zip(("admitted", "refused"), WAITS["pc"]):
        totals = [sum(a.get("waits", {}).get(r, 0) for a in jobs.values()
                      if a["verdict"] == verdict) / 3600 for r in REASONS]
        assert tuple(round(x, 8) for x in totals) == hours

    history, outcomes = defaultdict(list), {}
    with (directory / "pc-joined.csv").open() as source:
        for j in csv.DictReader(source):
            assert jobs[key(j)]["time"] == j["time"]
            duration, cpu = float(j["run_wall_s"]), float(j["cpu"])
            impact = cpu * (1 - math.exp(-duration / 60))
            end = timestamp(j, "end_time")
            outcomes[key(j)] = end, cpu, impact
            if duration >= 1:
                history[j["class"]].append((end, cpu, impact))
    assert len(outcomes) == 5791
    for rows in history.values():
        rows.sort()

    # Keep every reserve block that could flip for a cut of at most one
    # core with the median floor, even if it fails the peak or overlap test.
    events = []
    for t, k, s in sorted(samples):
        if k not in jobs:
            continue
        assert s["limit"] == LIMIT and not (s["priority"] or s.get("rush") or s.get("past_load"))
        c = s["candidate"]
        r, la = s["runnable"] + s["live_reserve"], s["la1"] + s["unseen"]
        if not 0 < c < LIMIT or r + c >= LIMIT or la + max(1, c - 1) >= LIMIT:
            continue
        assert la + s["la1_term_used"] >= LIMIT
        rows = history[s["class"]]
        i = bisect.bisect_left(rows, (first[k],))
        if i < 20:
            continue
        recent = rows[i-20:i]
        median = math.ceil(2 * statistics.median(x[1] for x in recent)) / 2
        peak = max(x[2] for x in recent)
        if la + median >= LIMIT:
            continue
        a = jobs[k]
        if a["verdict"] == "refused":
            events.append((t, t, c, r, la, median, peak, -1, -1, -1, -1, 0, 0))
            continue
        if k not in outcomes:
            continue
        end, cpu, impact = outcomes[k]
        decision = timestamp(a)
        head = min(a["waits"]["reserve"], decision - t)
        assert end >= decision and head > 0
        # An admitted follower's queue occupies the start of its wait.
        queue = sum(max(0, min(b, decision) - max(a0, decision - head))
                    for a0, b in queues)
        later_r = a["runnable"] + a["live_reserve"]
        later_la = a["la1"] + a["unseen"]
        events.append((t, end, c, r, la, median, peak, cpu, impact, later_r, later_la, head, queue))

    times = [event[0] for event in events]
    for i, (_, end, *values) in enumerate(events):
        skip = bisect.bisect_right(times, end) - i - 1
        yield [skip, *(round(x, 6) for x in values)]


def estimate(rows, cut, guard=True):
    free = hits = refused = 0
    head = queue = 0
    forecasts, stress, later = [], [], []
    for i, (skip, c, r, la, median, peak, cpu, impact, r0, la0, d, q) in enumerate(rows):
        assert r + c < LIMIT and la + c >= LIMIT and i + skip < len(rows)
        term = max(1, c - cut, median, peak if guard else 0)
        if i < free or r + c >= LIMIT or la + term >= LIMIT:
            continue
        if cpu < 0:  # No observed run. Keep this refusal and give it no savings.
            refused += 1
            continue
        free = i + 1 + int(skip)
        hits += 1
        head += d
        queue += q
        forecasts.append((r + c, la + term))
        stress.append((r + cpu, la + impact))
        later.append((r0 + cpu, la0 + impact))
    base = sum(map(sum, WAITS["pc"]))
    print(f"cut {cut:.1f} guard {guard} | starts {hits} refused snapshots {refused}"
          f" | head {head/3600:.3f} queue {queue/3600:.3f} h"
          f" | direct only {base-head/3600:.3f} with queue {base-(head+queue)/3600:.3f} h")
    if hits:
        for label, pred, proxy, original in zip(("R", "LA1"), zip(*forecasts), zip(*stress), zip(*later)):
            high = 1.1 * LIMIT
            print(f"  {label} forecast max {max(pred):.4f}, proxy >=16 {sum(x >= LIMIT for x in proxy)},"
                  f" >17.6 {sum(x > high for x in proxy)} (original {sum(x > high for x in original)},"
                  f" new {sum(x > high >= y for x, y in zip(proxy, original))})")


def run_report():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--extract", nargs=2, metavar=("EXPORT_DIR", "PC_ADMISSIONS"))
    args = parser.parse_args()
    if args.extract:
        writer = csv.writer(sys.stdout, lineterminator="\n")
        writer.writerow(COLUMNS.split(","))
        writer.writerows(opportunities(*map(Path, args.extract)))
        return
    with Path(__file__).with_suffix(".csv").open() as source:
        reader = csv.reader(source)
        assert next(reader) == COLUMNS.split(",")
        rows = [list(map(float, row)) for row in reader]
    for host, (admitted, refused) in WAITS.items():
        print(f"{host} waits | admitted {sum(admitted):.4f} refused {sum(refused):.4f}"
              f" all {sum(admitted)+sum(refused):.3f} h")
        for label, hours in (("admitted", admitted), ("refused", refused)):
            print(" ", label, " ".join(f"{k} {x:.3f}" for k, x in zip(REASONS, hours)))
    print(f"{len(rows)} PC snapshots after preselection")
    for cut in (0, .5, 1):
        estimate(rows, cut)
    estimate(rows, 1, guard=False)
    from admission_placement import report
    report(sum(map(sum, WAITS["laptop"])), sum(map(sum, WAITS["pc"])))


if __name__ == "__main__":
    run_report()
