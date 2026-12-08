#!/usr/bin/env python3
"""Summarise one or more run directories (each holding runs.csv) into medians
with min-max per arm, the A/A spread, WAL pressure, per-round paired ratios and
an ADMISSIBILITY verdict.

Usage: summarize.py RESULTS_DIR [RESULTS_DIR ...]

Rows labelled warmup-* are discarded. Rates use the REAL elapsed window
(ts_after_ms - ts_before_ms), not a nominal 60 s. 'lag' is the source-side
cumulative counter minus the destination ground truth, sampled at the window
start and end; a bounded lag means the arm sustained the offered rate, a lag
that grows means it fell behind, a lag that shrinks means it was draining a
backlog (its rate is then NOT a sustained rate).

ADMISSIBILITY. Two ceilings bound what this harness can measure:

  the LOADER ceiling  — the `loader-ceiling` arm's rate: the loader against the
                        same Postgres with no CDC arm attached, flat out.
  the WAL ceiling     — that same arm's WAL bytes/s: the source database's WAL
                        generation under the maximum offered load.

An arm within CEILING_MARGIN of either was limited by the harness or by the
source database, not by its own capacity, so its number is not a capacity
measurement. When BOTH arms of a pair are limited, the ratio between them is
suppressed: two systems pinned to the same external ceiling look equal whatever
their real capacities are, and reporting that as a tie would be a false
finding. See ../README.md, "The ceiling rule".

Without a `loader-ceiling` arm in the given directories no ceiling is known,
and the verdict is UNQUALIFIED — not admissible.

The byte-cap arms (`ackbytes-*`, #3446) are the exception. They publish no
capacity number: scripts/ackbytes-gate.py compares each implementation arm with
its `main` control at the same fixed offered load, in the same session, and
does not need the ceiling for that. Without a ceiling arm they are therefore
marked "relative only", not UNQUALIFIED, and their rates must not be quoted as
capacity. The gate reads the same liveness checks as this script, per round.
"""
import csv, glob, gzip, re, statistics, sys, os, zlib

PAIRS = {  # arm -> its Kafka Connect counterpart
    "conduit": "connect", "conduit-aa": "connect",
    "conduit-pg": "connect-pg", "conduit-pg-aa": "connect-pg",
    "conduit-s3": "connect-s3", "conduit-s3-aa": "connect-s3",
    "conduit-kafka": "connect-kafka", "conduit-kafka-aa": "connect-kafka",
    # Multi-table arms: one source over 50 tables on each side (#3446).
    "conduit-50t": "connect-50t", "conduit-50t-aa": "connect-50t",
    "conduit-kafka-50t": "connect-kafka-50t",
    "conduit-kafka-50t-aa": "connect-kafka-50t",
}

# The ceiling arm, and the margin that makes a result inadmissible. 5% is wide
# relative to the pg_stat_user_tables flush uncertainty (about 1 s, ~2% of a
# 60 s window) and narrow relative to the effects we publish.
CEILING_ARM = "loader-ceiling"
CEILING_MARGIN = 0.05

# The byte-cap arms: judged against their control by scripts/ackbytes-gate.py,
# never as capacity, so the missing-ceiling verdict does not apply to them.
RELATIVE_PREFIX = "ackbytes-"

# How far below its target the loader may land before the round is treated as
# starved. 2% is wider than the loader's own reporting granularity (it prints a
# rounded rate every 5s) and far narrower than any shortfall worth reporting.
LOADER_SHORTFALL = 0.02

# /proc/<pid>/stat utime and stime are in USER_HZ, 100 on every mainstream
# Linux (getconf CLK_TCK).
USER_HZ = 100.0


def load(path, dropped=None):
    """Measured rows from one run directory.

    `dropped` collects tool -> count of rounds this function skipped because the
    harness recorded no row count for them (rows_delta=NA, which means benchi
    logged no ROWS_* markers: the arm died, or never wrote). Skipping them
    silently is how a run with eight dead arms summarised as a clean run of the
    four that lived — the dead ones simply were not in the table.
    """
    rows = []
    with open(os.path.join(path, "runs.csv")) as f:
        for r in csv.DictReader(f):
            if r["label"].startswith("warmup"):
                continue
            if r["rows_delta"] == "NA":
                if dropped is not None:
                    dropped[r["tool"]] = dropped.get(r["tool"], 0) + 1
                continue
            rnd = r["label"].split("-")[0]
            try:
                tsb, tsa = int(r["ts_before_ms"]), int(r["ts_after_ms"])
                el = (tsa - tsb) / 1000.0
            except ValueError:
                tsb = tsa = None
                el = 60.0
            d = int(r["rows_delta"])
            lb = lag(r, "before"); la = lag(r, "after")
            wal, cpu = wal_pressure(os.path.join(path, r["label"]), tsb, tsa)
            rows.append(dict(round=rnd, tool=r["tool"], delta=d, elapsed=el, rate=d / el,
                             lag_before=lb, lag_after=la, wal=wal, walsender_cpu=cpu))
    return rows


def loader_health(dirs):
    """The loader's own statement about every round, from benchi's capture.

    benchi writes each infrastructure compose project's containers to
    <round>/<pipeline>/infra_<entry>.log, prefixed with the container name, so
    the loader's lines live in infra_postgres.log. This is the SECOND of the two
    independent checks the ceiling rule asks for: the ceiling arm says what the
    harness can do, and these lines say whether this particular round actually
    got the load it asked for.

    Returns (rounds_seen, underrun_rounds, shortfalls), where shortfalls lists
    (round_dir, achieved, target) for any round whose last reported rate is more
    than LOADER_SHORTFALL below its target. An offered rate the loader could not
    deliver means the arm was starved, so its number is a measurement of the
    loader and not of the arm.
    """
    seen, underrun, shortfalls = 0, [], []
    for d in dirs:
        for round_dir in sorted(glob.glob(os.path.join(d, "*"))):
            if not os.path.isdir(round_dir) or os.path.basename(round_dir).startswith("warmup"):
                continue
            text = ""
            for path in glob.glob(os.path.join(round_dir, "*", "infra_postgres.log*")):
                text += "".join(read_log_lines(path))
            lines = [ln for ln in text.splitlines() if ln.startswith("cdcparity-loader")]
            if not lines:
                continue
            seen += 1
            label = os.path.basename(round_dir)
            if any("UNDERRUN" in ln for ln in lines):
                underrun.append(label)
            # "loader: 174800 ops/s (target 175000), total 874000". The unbounded
            # ceiling arm prints "(unbounded)" and has no target to fall short of.
            rates = re.findall(r"(\d+) ops/s \(target (\d+)\)", text)
            if rates:
                achieved, target = (int(x) for x in rates[-1])
                if target > 0 and achieved < target * (1 - LOADER_SHORTFALL):
                    shortfalls.append((label, achieved, target))
    return seen, underrun, shortfalls


DISK_FULL = "No space left on device"

# Logs that could not be read to the end (a truncated .gz from an interrupted
# collection, a permission error). A log the checks cannot read is a check
# that did not run, so liveness fails on it rather than passing the round.
UNREADABLE = []


def read_log_lines(path):
    """Every line of a captured log that can be read, recording the log in
    UNREADABLE when it cannot be read to the end. Lines read before the
    failure are kept: a truncated archive still says what it says."""
    lines = []
    try:
        opener = gzip.open if path.endswith(".gz") else open
        with opener(path, "rt", errors="replace") as f:
            for ln in f:
                lines.append(ln)
    except (OSError, EOFError, zlib.error) as e:
        UNREADABLE.append(f"{path} ({type(e).__name__})")
    return lines


# A checkpoint Postgres started because of WAL volume or its timer, not the
# shutdown at the end of an arm. infra/compose.yml spaces checkpoints so none
# falls inside a round; one that does writes every touched page to WAL in full
# for that round only, so the round measured a different Postgres.
CHECKPOINT_IN_ROUND = re.compile(r"checkpoint starting:[a-z ]*\b(wal|time)\b")


def checkpoint_rounds(dirs):
    """Measured rounds whose Postgres log records a WAL- or time-triggered
    checkpoint. At the default max_wal_size, pass N (2026-12-02) took one every
    3.5 s, and the full-page writes after each starved the loader in every
    round. Postgres starts one at about max_wal_size / (1 +
    checkpoint_completion_target) of WAL, or at checkpoint_timeout, so a
    longer or heavier round can reach either; this says so instead of letting
    that round's rate stand beside rounds that had none."""
    found = []
    for d in dirs:
        for round_dir in sorted(glob.glob(os.path.join(d, "*"))):
            if not os.path.isdir(round_dir) or os.path.basename(round_dir).startswith("warmup"):
                continue
            for path in glob.glob(os.path.join(round_dir, "**", "infra_postgres.log*"), recursive=True):
                if any(CHECKPOINT_IN_ROUND.search(ln) for ln in read_log_lines(path)):
                    found.append(os.path.basename(round_dir))
                    break
    return found


def disk_full_rounds(dirs):
    """Measured rounds in which any captured log reports a full disk.

    When Postgres's storage fills, it cannot extend a table or write WAL,
    PANICs and restarts, the loader's batches fail, and the arm's count covers
    a window with an outage in it. Pass M (2026-12-02) did exactly that in
    every Conduit file round: Postgres data was on tmpfs, and the WAL kept for
    the lagging slot filled it. The loader's UNDERRUN lines caught it,
    but only as a side effect, and a sink that hits ENOSPC with the loader
    still healthy would not be caught at all. So this reads every log the
    round captured, not only the loader's.
    """
    found = []
    for d in dirs:
        for round_dir in sorted(glob.glob(os.path.join(d, "*"))):
            if not os.path.isdir(round_dir) or os.path.basename(round_dir).startswith("warmup"):
                continue
            for path in glob.glob(os.path.join(round_dir, "**", "*.log*"), recursive=True):
                if any(DISK_FULL in ln for ln in read_log_lines(path)):
                    found.append(os.path.basename(round_dir))
                    break
    return found


def lag(r, side):
    try:
        return int(r["src_" + side]) - int(r["rows_" + side])
    except ValueError:
        return None


def wal_pressure(run_dir, ts_before, ts_after):
    """WAL bytes/s and peak per-slot walsender CPU% over [ts_before, ts_after].

    Reads the kind-tagged wal.csv scripts/sample-wal.sh wrote during the run:
      wal,<ts_ms>,<wal_bytes>,,
      slot,<ts_ms>,<flush_lag_bytes>,<slot_name>,<active_pid>
      proc,<ts_ms>,<pid>,<utime_ticks>,<stime_ticks>
    Returns (None, None) when the file is absent or the window holds fewer than
    two samples: "not measured", never zero. Both ends of a run are expected to
    be missing — benchi brings the database up after the sampler starts and
    tears it down before it is killed.
    """
    path = os.path.join(run_dir, "wal.csv")
    if ts_before is None or ts_after is None or not os.path.exists(path):
        return None, None
    wal, slots, proc = [], {}, {}
    try:
        with open(path) as f:
            for r in csv.reader(f):
                if len(r) < 5 or r[0] == "kind":
                    continue
                try:
                    ts = int(r[1])
                except ValueError:
                    continue
                if not ts_before <= ts <= ts_after:
                    continue
                try:
                    if r[0] == "wal":
                        wal.append((ts, int(r[2])))
                    elif r[0] == "slot":
                        pid = int(r[4])
                        if pid:
                            slots.setdefault(r[3], set()).add(pid)
                    elif r[0] == "proc":
                        ticks = int(r[3]) + int(r[4])
                        lo, hi = proc.get(int(r[2]), (None, None))
                        proc[int(r[2])] = (ticks if lo is None else lo, ticks)
                except ValueError:
                    continue
    except OSError:
        return None, None

    bps = None
    if len(wal) >= 2:
        wal.sort()
        dt = (wal[-1][0] - wal[0][0]) / 1000.0
        if dt > 0:
            bps = (wal[-1][1] - wal[0][1]) / dt

    # Peak per-slot walsender CPU%: a slot may be served by more than one pid
    # over a run (a reconnect), so sum the pids attributed to each slot and
    # report the busiest slot.
    cpu = None
    if slots and proc and len(wal) >= 2:
        dt = (wal[-1][0] - wal[0][0]) / 1000.0
        if dt > 0:
            per_slot = []
            for pids in slots.values():
                # max(0, ...) because a pid can be recycled inside one window
                # (a walsender restart), which would otherwise read as negative
                # CPU time.
                ticks = sum(max(0, hi - lo) for p, (lo, hi) in proc.items() if p in pids)
                per_slot.append(ticks / USER_HZ / dt * 100.0)
            if per_slot:
                cpu = max(per_slot)
    return bps, cpu


def fmt(x):
    return "n/a" if x is None else f"{x:,.0f}"


def fmt_mb(x):
    return "n/a" if x is None else f"{x / 1e6:,.1f}"


def median_or_none(values):
    v = [x for x in values if x is not None]
    return statistics.median(v) if v else None


def main(dirs):
    rows = []
    dropped = {}
    for d in dirs:
        rows += load(d, dropped)
    by = {}
    for r in rows:
        by.setdefault(r["tool"], []).append(r)

    med, wal_med, cpu_med = {}, {}, {}
    for tool, v in by.items():
        med[tool] = statistics.median(sorted(x["rate"] for x in v))
        wal_med[tool] = median_or_none([x["wal"] for x in v])
        cpu_med[tool] = median_or_none([x["walsender_cpu"] for x in v])

    ceiling = med.get(CEILING_ARM)
    wal_ceiling = wal_med.get(CEILING_ARM)

    print("| arm | n | median rate/s | min-max rate/s | spread (max-min)/median | median lag start -> end (events) | WAL MB/s | walsender CPU% | admissibility |")
    print("| --- | --- | --- | --- | --- | --- | --- | --- | --- |")
    for tool in sorted(by):
        v = sorted(x["rate"] for x in by[tool])
        m = med[tool]
        lb = [x["lag_before"] for x in by[tool] if x["lag_before"] is not None]
        la = [x["lag_after"] for x in by[tool] if x["lag_after"] is not None]
        # A median of 0 means every round of this arm delivered nothing — the arm
        # failed. Say so in the table instead of dividing by it: a crash here
        # would take the whole summary down for the one run that most needs
        # reading, which is what it did on the 2026-11-28 120k run where every
        # Conduit arm refused to start.
        spread = "n/a (no rows delivered)" if m == 0 else f"{(v[-1]-v[0])/m*100:.1f}%"
        print(f"| {tool} | {len(v)} | {m:,.0f} | {v[0]:,.0f} - {v[-1]:,.0f} | {spread} | "
              f"{fmt(median_or_none(lb))} -> {fmt(median_or_none(la))} | "
              f"{fmt_mb(wal_med[tool])} | {'n/a' if cpu_med[tool] is None else f'{cpu_med[tool]:.0f}'} | "
              f"{verdict_short(tool, med, wal_med, ceiling, wal_ceiling)} |")
    print()

    # ---- Liveness -------------------------------------------------------
    # The ceiling rule asks whether a number is the arm's own capacity. This
    # asks the prior question: did the arm run, and did it get the load it
    # asked for. Every benchmark incident in this directory produced PLAUSIBLE
    # OUTPUT rather than a crash, and three of them would have been caught
    # here: arms that died at startup (#3417) left no rows, a loader that
    # capped itself (#3414) left a shortfall, and a runner that dropped
    # LOADER_WRITERS (#3416) left the same shortfall at a different rate.
    dead = sorted(t for t in by if med[t] == 0)
    loader_rounds, underrun, shortfalls = loader_health(dirs)
    liveness = []
    if dropped:
        for tool in sorted(dropped):
            liveness.append(f"`{tool}`: {dropped[tool]} round(s) recorded no row count "
                            f"(rows_delta=NA — benchi logged no ROWS_* markers, so the arm "
                            f"died or never wrote). Those rounds are NOT in the table above.")
    for tool in dead:
        if tool != CEILING_ARM:
            liveness.append(f"`{tool}`: every measured round delivered 0 rows.")
    if underrun:
        liveness.append(f"the loader reported UNDERRUN in {len(underrun)} round(s) "
                        f"({', '.join(underrun[:4])}{', ...' if len(underrun) > 4 else ''}): "
                        f"it could not deliver the offered load, so those rounds measured the "
                        f"loader and not the arm.")
    full = disk_full_rounds(dirs)
    ckpt = checkpoint_rounds(dirs)
    if UNREADABLE:
        shown = sorted(set(UNREADABLE))
        liveness.append(f"{len(shown)} captured log(s) could not be read to the end "
                        f"({'; '.join(shown[:3])}{'; ...' if len(shown) > 3 else ''}), so the "
                        f"loader and disk-full checks did not see all of them. Re-collect "
                        f"the results before reading any number.")
    if full:
        liveness.append(f"the disk filled (`{DISK_FULL}`) in {len(full)} round(s) "
                        f"({', '.join(full[:4])}{', ...' if len(full) > 4 else ''}): "
                        f"Postgres or a sink failed mid-window, so those counts include an "
                        f"outage. Find what filled (EBS volume, a tmpfs, /dev/shm) before "
                        f"measuring again.")
    if ckpt:
        liveness.append(f"Postgres took a WAL- or time-triggered checkpoint in {len(ckpt)} round(s) "
                        f"({', '.join(ckpt[:4])}{', ...' if len(ckpt) > 4 else ''}): those rounds "
                        f"paid for full-page writes the others did not. Raise max_wal_size or "
                        f"checkpoint_timeout in infra/compose.yml (README.md, \"The disk limit\").")
    for label, achieved, target in shortfalls:
        liveness.append(f"`{label}`: the loader delivered {achieved:,}/s against a target of "
                        f"{target:,}/s ({100 * achieved / target:.1f}%), so that round was starved.")
    if loader_rounds == 0:
        liveness.append("no `cdcparity-loader` lines in any round's `infra_postgres.log`, so the "
                        "loader-side check is unavailable for this data — the ceiling rule's "
                        "second independent check is missing.")

    print("## Liveness")
    print()
    if liveness:
        print("**UNQUALIFIED: this run is not reportable.** The questions below come before "
              "admissibility: an arm that did not run, or one the loader starved, has no number "
              "to qualify.")
        print()
        for item in liveness:
            print(f"- {item}")
        print()
        print("Fix the run and measure again. Do not publish any rate from this data, and do not "
              "read a missing arm as a slow one.")
    else:
        print(f"All arms delivered rows in every measured round, and the loader met its target in "
              f"all {loader_rounds} round(s) it reported on. See ../README.md, \"The ceiling "
              f"rule\", for what this check is and is not.")
    print()

    print("## Admissibility")
    print()
    if liveness:
        print("Reported for completeness only — the liveness section above already "
              "disqualifies this run.")
        print()
    relative = sorted(t for t in by if t.startswith(RELATIVE_PREFIX))
    if ceiling is None and relative:
        print(f"Byte-cap arms ({len(relative)}): **relative only**. "
              "`scripts/ackbytes-gate.py` compares each implementation arm with its `main` "
              "control at the same offered load in the same session, so it does not need "
              f"the `{CEILING_ARM}` arm; it does need every compared round to pass the liveness "
              "checks above. Do not quote these rates as capacity.")
        print()
    if ceiling is None and len(relative) < len(by):
        print(f"**UNQUALIFIED: no `{CEILING_ARM}` arm in these directories.** The loader's own")
        print("ceiling was not measured in this session, so no arm's number is known to be its")
        print("own capacity rather than the harness's. Run the ceiling arm on the same box, in")
        print("the same session, with the same LOADER_WRITERS (see ../README.md, \"The ceiling")
        print("rule\") before publishing any of these rates.")
    elif ceiling is not None:
        print(f"Measured loader ceiling (`{CEILING_ARM}`, no CDC arm attached, flat out): "
              f"**{ceiling:,.0f} ops/s**"
              + (f", WAL **{wal_ceiling / 1e6:,.1f} MB/s**" if wal_ceiling else ", WAL not measured")
              + f". Margin {CEILING_MARGIN * 100:.0f}%.")
        print()
        for tool in sorted(by):
            if tool == CEILING_ARM:
                continue
            reasons = limits(tool, med, wal_med, ceiling, wal_ceiling)
            if reasons:
                print(f"- **{tool}: INADMISSIBLE** — {'; '.join(reasons)}. "
                      "The harness was the limiter, so this is not a capacity measurement.")
            else:
                print(f"- {tool}: admissible — {med[tool]:,.0f} ops/s is "
                      f"{med[tool] / ceiling * 100:.0f}% of the loader ceiling.")
    print()

    print("| pair | median ratio (conduit / connect) | per-round ratios |")
    print("| --- | --- | --- |")
    for a, b in PAIRS.items():
        if a not in by or b not in by:
            continue
        la = limits(a, med, wal_med, ceiling, wal_ceiling)
        lb = limits(b, med, wal_med, ceiling, wal_ceiling)
        if ceiling is not None and la and lb:
            # Two systems pinned to the same external ceiling look equal
            # whatever their capacities are, so the ratio is an artifact of the
            # harness and is SUPPRESSED, not labelled: printing 1.00 here would
            # manufacture a tie out of a measurement that resolved nothing.
            kinds = " and ".join(sorted(limit_kinds(a, med, wal_med, ceiling, wal_ceiling) |
                                        limit_kinds(b, med, wal_med, ceiling, wal_ceiling)))
            print(f"| {a} vs {b} | **suppressed: both arms are at the {kinds}** — the harness, "
                  f"not either engine, set this rate, so no \"N% faster\" claim is possible in "
                  f"this regime | suppressed |")
            continue
        ra = {x["round"]: x["rate"] for x in by[a]}
        rb = {x["round"]: x["rate"] for x in by[b]}
        # A round where the denominator arm delivered nothing has no ratio. Drop
        # that round and say how many were dropped, rather than dividing by zero
        # and losing the whole report: a failed arm is exactly when this has to
        # be readable.
        usable = [k for k in sorted(ra) if k in rb and rb[k] > 0]
        dropped = len([k for k in ra if k in rb]) - len(usable)
        rs = [ra[k] / rb[k] for k in usable]
        if not rs:
            print(f"| {a} vs {b} | **no ratio: {b} delivered no rows in any round** "
                  f"(a failed arm, not a measurement) | n/a |")
            continue
        if med[a] == 0:
            # 0.000 in the ratio column reads like a measured result. It is not:
            # the arm never delivered a row.
            print(f"| {a} vs {b} | **no ratio: {a} delivered no rows in any round** "
                  f"(a failed arm, not a measurement) | n/a |")
            continue
        if rs:
            # An unqualified ratio is still shown, loudly labelled: "nobody
            # measured the ceiling" is unknown, not known-to-be-an-artifact,
            # and hiding a number that is in the committed results would make
            # the published tables unreproducible.
            note = ""
            if dropped:
                note += (f" (**{dropped} of {dropped + len(rs)} rounds dropped**: "
                         f"{b} delivered no rows)")
            if ceiling is None:
                note += f" (**UNQUALIFIED**: no `{CEILING_ARM}` run in this session)"
            elif la or lb:
                note += (f" (**{a if la else b} is at the "
                        f"{' and '.join(sorted(limit_kinds(a if la else b, med, wal_med, ceiling, wal_ceiling)))}**: "
                        f"{'; '.join(la or lb)})")
            print(f"| {a} vs {b} | {statistics.median(rs):.3f}{note} | {', '.join(f'{x:.3f}' for x in rs)} |")
    print()

    for a in ("conduit", "conduit-pg", "conduit-s3", "conduit-kafka", "connect-kafka",
              "conduit-50t", "conduit-kafka-50t",
              # Byte-cap controls; scripts/ackbytes-gate.py gates B/D on these.
              "ackbytes-a-50t", "ackbytes-c-200t",
              "ackbytes-kafka-a-50t", "ackbytes-kafka-c-200t", "ackbytes-pg-a-1t"):
        b = a + "-aa"
        if a in by and b in by:
            ra = {x["round"]: x["rate"] for x in by[a]}
            rb = {x["round"]: x["rate"] for x in by[b]}
            # Same zero guard as the paired ratios above: an A/A twin that
            # delivered nothing has no noise floor to report.
            rs = [abs(ra[k] / rb[k] - 1) * 100 for k in ra if k in rb and rb[k] > 0]
            if rs:
                print(f"A/A ({a} vs {b}): per-round |delta| median {statistics.median(rs):.2f}%, max {max(rs):.2f}%")


def limits(tool, med, wal_med, ceiling, wal_ceiling):
    """Why `tool`'s number is not its own capacity, as a list of reasons."""
    out = []
    if ceiling is None:
        return ["no measured loader ceiling (UNQUALIFIED)"]
    if med[tool] >= (1 - CEILING_MARGIN) * ceiling:
        out.append(f"{med[tool]:,.0f} ops/s is {med[tool] / ceiling * 100:.1f}% of the "
                   f"{ceiling:,.0f} ops/s loader ceiling")
    w = wal_med.get(tool)
    if w is not None and wal_ceiling and w >= (1 - CEILING_MARGIN) * wal_ceiling:
        out.append(f"WAL {w / 1e6:,.1f} MB/s is {w / wal_ceiling * 100:.1f}% of the "
                   f"{wal_ceiling / 1e6:,.1f} MB/s WAL ceiling")
    return out


def limit_kinds(tool, med, wal_med, ceiling, wal_ceiling):
    """Which ceiling(s) `tool` is pinned to, as short names for one-line prose."""
    kinds = set()
    if ceiling is None:
        return kinds
    if med[tool] >= (1 - CEILING_MARGIN) * ceiling:
        kinds.add("loader ceiling")
    w = wal_med.get(tool)
    if w is not None and wal_ceiling and w >= (1 - CEILING_MARGIN) * wal_ceiling:
        kinds.add("WAL ceiling")
    return kinds


def verdict_short(tool, med, wal_med, ceiling, wal_ceiling):
    if tool == CEILING_ARM:
        return "ceiling (not an arm)"
    if ceiling is None:
        return "relative only (ackbytes-gate.py)" if tool.startswith(RELATIVE_PREFIX) else "UNQUALIFIED"
    return "INADMISSIBLE" if limits(tool, med, wal_med, ceiling, wal_ceiling) else "ok"


if __name__ == "__main__":
    main(sys.argv[1:])
