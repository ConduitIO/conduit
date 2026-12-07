#!/usr/bin/env python3
"""End-to-end lag per arm, with the oracle that refuses to call it latency.

Throughput is the only axis this benchmark has ever published. Latency is the
one an operator feels: how far behind the destination is, and therefore how
stale the data at the other end is. This reads it out of the runs.csv the
harness already writes, so it also applies to every run already on disk.

THE MEASUREMENT. runs.csv records, per arm per round, the destination count and
the source count at the start and end of the window (run.sh:358). The
difference is the number of records in flight:

    backlog = src - rows

By Little's law, a queue of L items draining at rate lambda holds each item for
W = L / lambda, so

    seconds_of_lag = backlog_after / (rows_delta / elapsed)

is the time a record produced at the end of the window would wait before the
destination has it. That is a steady-state figure, not a per-record percentile:
it says what the pipeline's standing delay is, not what the worst record saw.
Named that way everywhere, because calling it p99 would be a lie.

THE ORACLE, which is the reason this script exists rather than a one-line awk.
The CDC parity runs offer far more load than most arms can take: Pass A offered
175k/s to arms delivering 16k-91k. In that regime the backlog grows for as long
as the loader runs, so "seconds of lag" is a measure of the overload, not of
the pipeline, and it would get worse the longer you ran. A latency number is
only meaningful when the arm KEPT UP. So:

  O1  the backlog must not have grown materially across the window. A growing
      backlog means the arm is saturated and its lag is unbounded; the arm is
      reported as SATURATED and no latency is printed for it.
  O2  src and rows must both be present. "NA" means the ground-truth hook did
      not report, and a lag computed from a missing counter is fiction.
  O3  the arm must have delivered something (rows_delta > 0), or there is no
      rate to divide by.
  O4  loader-ceiling is excluded by construction: its ROWS_* hooks read the
      SOURCE counter (run.sh:333), so its backlog is two reads of one
      instrument and is always near zero for reasons that say nothing.
  O5  a backlog below the per-round noise in the counters is reported as
      "within sampling noise" rather than as a precise small number.

Usage:
    scripts/lag.py <run-dir> [<run-dir> ...]      # dirs holding runs.csv
    scripts/lag.py --json <run-dir>
    scripts/lag.py --csv <path-to-runs.csv>       # a bare runs.csv, e.g. a salvaged one

Exit status is 0 when it could read the input, whatever the oracles decided: a
refusal is a result, not an error.
"""

import csv
import json
import os
import statistics
import sys

# O1's margin. A backlog that ends within this fraction of where it started is
# treated as flat; the counters are sampled by separate hooks a moment apart,
# so exact equality never happens.
GROWTH_MARGIN = 0.10

# O5. Below this many records the backlog is not distinguishable from the gap
# between the two counter reads.
NOISE_FLOOR_RECORDS = 5000

# O4. Its rows and src are the same instrument.
EXCLUDED_TOOLS = {"loader-ceiling"}


def load_rows(path):
    """Read a runs.csv. Returns a list of dicts, warmup rows dropped."""
    out = []
    with open(path) as f:
        for r in csv.DictReader(f):
            label = (r.get("label") or "")
            if label.startswith("warmup"):
                continue
            out.append(r)
    return out


def num(r, key):
    v = (r.get(key) or "").strip()
    if v in ("", "NA"):
        return None
    try:
        return int(v)
    except ValueError:
        try:
            return int(float(v))
        except ValueError:
            return None


def analyse_round(r):
    """One row -> a verdict dict. Never raises on bad input; says why instead."""
    tool = (r.get("tool") or "?").strip()
    out = {"tool": tool, "label": (r.get("label") or "").strip()}

    if tool in EXCLUDED_TOOLS:
        out["verdict"] = "EXCLUDED"
        out["reason"] = ("its ROWS_* hooks read the source counter, so backlog is "
                         "two reads of one instrument")
        return out

    rows_b, rows_a = num(r, "rows_before"), num(r, "rows_after")
    src_b, src_a = num(r, "src_before"), num(r, "src_after")
    ts_b, ts_a = num(r, "ts_before_ms"), num(r, "ts_after_ms")
    delta = num(r, "rows_delta")

    # O2
    missing = [k for k, v in (("rows_before", rows_b), ("rows_after", rows_a),
                              ("src_before", src_b), ("src_after", src_a),
                              ("ts_before_ms", ts_b), ("ts_after_ms", ts_a))
               if v is None]
    if missing:
        out["verdict"] = "NO DATA"
        out["reason"] = "missing " + ", ".join(missing)
        return out

    elapsed = (ts_a - ts_b) / 1000.0
    if elapsed <= 0:
        out["verdict"] = "NO DATA"
        out["reason"] = f"window is {elapsed:.3f}s"
        return out

    # O3
    if delta is None or delta <= 0:
        out["verdict"] = "NO DATA"
        out["reason"] = f"the arm delivered {delta} records, so there is no rate"
        return out

    rate = delta / elapsed
    backlog_b = src_b - rows_b
    backlog_a = src_a - rows_a
    out.update(rate=rate, elapsed=elapsed,
               backlog_before=backlog_b, backlog_after=backlog_a)

    # O1. The question is whether the arm kept up, so compare the two backlogs.
    if backlog_a > max(backlog_b * (1 + GROWTH_MARGIN), backlog_b + NOISE_FLOOR_RECORDS):
        grew = backlog_a - backlog_b
        out["verdict"] = "SATURATED"
        out["reason"] = (f"backlog grew {backlog_b:,} -> {backlog_a:,} "
                         f"(+{grew:,}) during a {elapsed:.0f}s window: the arm "
                         f"cannot take the offered load, so its lag is unbounded "
                         f"and no latency figure is admissible")
        return out

    if backlog_a < 0:
        # The destination is AHEAD of the source counter. Happens when the two
        # hooks count different universes (a pg arm's NET rows against upserts).
        out["verdict"] = "NOT COMPARABLE"
        out["reason"] = (f"backlog is negative ({backlog_a:,}): the destination "
                         f"counter is ahead of the source counter, so the two "
                         f"are not counting the same universe")
        return out

    out["seconds_of_lag"] = backlog_a / rate
    if backlog_a < NOISE_FLOOR_RECORDS:
        out["verdict"] = "KEPT UP"
        out["reason"] = (f"backlog {backlog_a:,} records is within sampling "
                         f"noise (<{NOISE_FLOOR_RECORDS:,}); lag is at or below "
                         f"{out['seconds_of_lag']:.2f}s")
        out["noise"] = True
    else:
        out["verdict"] = "KEPT UP"
        out["reason"] = (f"backlog {backlog_a:,} records at {rate:,.0f} rec/s")
        out["noise"] = False
    return out


def by_tool(results):
    """Median the per-round verdicts into one verdict per arm."""
    tools = {}
    for r in results:
        tools.setdefault(r["tool"], []).append(r)

    out = []
    for tool, rs in sorted(tools.items()):
        verdicts = [r["verdict"] for r in rs]
        # A single saturated round disqualifies the arm: a latency claim needs
        # the arm to have kept up every time, not on average.
        if any(v == "EXCLUDED" for v in verdicts):
            out.append({"tool": tool, "rounds": len(rs), "verdict": "EXCLUDED",
                        "reason": rs[0]["reason"]})
            continue
        if any(v == "SATURATED" for v in verdicts):
            worst = next(r for r in rs if r["verdict"] == "SATURATED")
            out.append({"tool": tool, "rounds": len(rs), "verdict": "SATURATED",
                        "reason": worst["reason"]})
            continue
        if any(v in ("NO DATA", "NOT COMPARABLE") for v in verdicts):
            bad = next(r for r in rs if r["verdict"] in ("NO DATA", "NOT COMPARABLE"))
            out.append({"tool": tool, "rounds": len(rs), "verdict": bad["verdict"],
                        "reason": bad["reason"]})
            continue
        lags = [r["seconds_of_lag"] for r in rs]
        backlogs = [r["backlog_after"] for r in rs]
        rates = [r["rate"] for r in rs]
        out.append({
            "tool": tool, "rounds": len(rs), "verdict": "KEPT UP",
            "seconds_of_lag": statistics.median(lags),
            "seconds_of_lag_min": min(lags),
            "seconds_of_lag_max": max(lags),
            "backlog_records": statistics.median(backlogs),
            "rate": statistics.median(rates),
            "noise": all(r.get("noise") for r in rs),
        })
    return out


def fmt(summary, source):
    lines = []
    lines.append(f"# Steady-state lag — {source}")
    lines.append("")
    lines.append("Lag is backlog / throughput (Little's law): the standing delay a record")
    lines.append("waits before the destination has it. NOT a per-record percentile.")
    lines.append("")
    kept = [s for s in summary if s["verdict"] == "KEPT UP"]
    if kept:
        lines.append(f"{'arm':22s} {'rounds':>6s} {'lag (s)':>9s} {'backlog':>12s} {'rec/s':>10s}")
        for s in kept:
            note = "  (within noise)" if s.get("noise") else ""
            lines.append(f"{s['tool']:22s} {s['rounds']:>6d} {s['seconds_of_lag']:>9.2f} "
                         f"{s['backlog_records']:>12,.0f} {s['rate']:>10,.0f}{note}")
        lines.append("")
    withheld = [s for s in summary if s["verdict"] != "KEPT UP"]
    if withheld:
        lines.append("No latency figure for:")
        for s in withheld:
            lines.append(f"  {s['tool']} — {s['verdict']}: {s['reason']}")
        lines.append("")
    if not kept:
        lines.append("No arm kept up, so this run supports NO latency claim. That is the")
        lines.append("expected result for a saturation run: offer an arm more than it can")
        lines.append("take and its backlog grows for as long as the loader runs. Measure")
        lines.append("latency with LOADER_RATE below the slowest arm's throughput.")
        lines.append("")
    return "\n".join(lines)


def main(argv):
    as_json = "--json" in argv
    argv = [a for a in argv if a != "--json"]
    as_csv = "--csv" in argv
    argv = [a for a in argv if a != "--csv"]

    if not argv:
        print(__doc__.strip().split("Usage:")[1].strip(), file=sys.stderr)
        return 2

    rows = []
    names = []
    for p in argv:
        path = p if as_csv or os.path.isfile(p) else os.path.join(p, "runs.csv")
        if not os.path.isfile(path):
            print(f"no runs.csv at {path}", file=sys.stderr)
            return 2
        rows.extend(load_rows(path))
        names.append(os.path.basename(p.rstrip("/")))

    results = [analyse_round(r) for r in rows]
    summary = by_tool(results)

    if as_json:
        print(json.dumps({"source": names, "arms": summary}, indent=2))
    else:
        print(fmt(summary, ", ".join(names)))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
