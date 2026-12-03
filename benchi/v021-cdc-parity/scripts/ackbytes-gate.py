#!/usr/bin/env python3
"""The regression gate for the byte-cap arms (#3446; design doc
docs/design-documents/20261130-bounded-source-ack-backlog.md, "Benchmark plan
and gate"): B against A and D against C, per shape (file, Kafka).

Usage: ackbytes-gate.py RESULTS_DIR [RESULTS_DIR ...]

Each RESULTS_DIR is a run.sh output directory (runs.csv, ackbytes-gauge.csv).
Rows are read with summarize.py's load(), so warmup rounds and NA rounds are
treated exactly as the summary treats them, and rates use the real elapsed
window.

THE RULE (the benchi gate in CLAUDE.md's process table, as bench-engine applies
it): an implementation arm FAILS when its median throughput is more than 10%
below its control's AND that loss is more than twice the A/A floor. The floor is
measured on the control and its -aa twin in the same session, the way
.github/scripts/bench_engine_compare.py measures it: the larger of the twin's
median distance from the control's median and the control's own half-range.

FAIL CLOSED. The gate cannot resolve, and exits 2, when a compared arm has fewer
than MIN_ROUNDS measured rounds, when the control's -aa twin is missing, when a
run directory's environment.txt does not record loader_rate 60000 (the design's
offered load), when a loss over 10% is within twice the A/A floor (the gate
cannot tell it from noise, and the design's decision rule turns on exactly that
loss), or when any implementation round in the results lacks a `pass` from the
gauge check (ackbytes-gauge.csv; rules 1-4 of the design). A round without a passing gauge
check is not known to have run the build the arm names, so it cannot count for
or against the implementation. "Cannot resolve" is not a pass here: this gate
exists to decide a default, and no comparison decides nothing.

E (64/256/512 MiB) and F (flush-on-wait off) are reported against C for the
decision rule in the design doc. They are not gated: they are not candidates
for shipping as built.

Exit: 0 pass, 1 regression, 2 cannot resolve.
"""
import csv
import os
import statistics
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from summarize import load  # noqa: E402

REGRESSION_THRESHOLD = 0.10
FLOOR_FACTOR = 2.0
MIN_ROUNDS = 3
# The design's offered load for every arm (scripts/ackbytes-arms.sh refuses any
# other before a run; this re-checks what environment.txt says was run).
LOADER_RATE = 60000

# (name, implementation arm, control arm). The control's twin is control + "-aa".
GATED = [
    ("B vs A (file, 50 tables)", "ackbytes-b-50t", "ackbytes-a-50t"),
    ("D vs C (file, 200 tables)", "ackbytes-d-200t", "ackbytes-c-200t"),
    ("B vs A (Kafka, 50 tables)", "ackbytes-kafka-b-50t", "ackbytes-kafka-a-50t"),
    ("D vs C (Kafka, 200 tables)", "ackbytes-kafka-d-200t", "ackbytes-kafka-c-200t"),
]
REPORTED = [
    ("%s vs C (%s, 200 tables)" % (arm.upper(), shape), prefix + arm + "-200t", prefix + "c-200t")
    for shape, prefix in (("file", "ackbytes-"), ("Kafka", "ackbytes-kafka-"))
    for arm in ("e64", "e256", "e512", "f")
]


def gauge_verdicts(dirs):
    """tool -> list of (label, verdict) for every non-warmup round."""
    out = {}
    for d in dirs:
        path = os.path.join(d, "ackbytes-gauge.csv")
        if not os.path.exists(path):
            continue
        with open(path) as f:
            for r in csv.DictReader(f):
                if r["label"].startswith("warmup"):
                    continue
                out.setdefault(r["tool"], []).append((r["label"], r["verdict"]))
    return out


def run_labels(dirs):
    """tool -> labels of every non-warmup round runs.csv recorded, NA included."""
    out = {}
    for d in dirs:
        with open(os.path.join(d, "runs.csv")) as f:
            for r in csv.DictReader(f):
                if not r["label"].startswith("warmup"):
                    out.setdefault(r["tool"], []).append(r["label"])
    return out


def offered_load_problems(dirs):
    """Every run directory must record the design's offered load. Below the
    arms' capacity B equals A by construction, so a pass would mean nothing."""
    out = []
    for d in dirs:
        rate = None
        try:
            with open(os.path.join(d, "environment.txt")) as f:
                for line in f:
                    parts = line.split()
                    if len(parts) >= 2 and parts[0] == "loader_rate":
                        rate = parts[1]
        except OSError:
            pass
        if rate != str(LOADER_RATE):
            out.append("%s offered loader_rate %s, the design's arms are defined at %d"
                       % (d, rate or "<not recorded>", LOADER_RATE))
    return out


def noise_floor(control, twin):
    med = statistics.median(control)
    if med <= 0:
        return None
    spread = (max(control) - min(control)) / (2 * med)
    return max(abs(statistics.median(twin) / med - 1), spread)


def pct(x, sign=False):
    return ("%+.1f%%" if sign else "%.1f%%") % (x * 100)


def describe(rates):
    if not rates:
        return "no rounds"
    m = statistics.median(rates)
    return "median %s rec/s, min-max %s - %s, n=%d" % (
        f"{m:,.0f}", f"{min(rates):,.0f}", f"{max(rates):,.0f}", len(rates))


def gauge_problems(tool, labels, verdicts):
    """Why the implementation arm's rounds are not known to run its build."""
    got = dict(verdicts.get(tool, []))
    bad = []
    for label in labels.get(tool, []):
        v = got.get(label)
        if v != "pass":
            bad.append("%s: gauge check %s" % (label, v or "not recorded"))
    return bad


def main(dirs):
    if not dirs:
        print("usage: ackbytes-gate.py RESULTS_DIR [RESULTS_DIR ...]", file=sys.stderr)
        return 2
    rows = []
    for d in dirs:
        rows += load(d)
    rates = {}
    for r in rows:
        rates.setdefault(r["tool"], []).append(r["rate"])
    labels = run_labels(dirs)
    verdicts = gauge_verdicts(dirs)
    load_problems = offered_load_problems(dirs)

    failed, unresolved, evaluated = [], [], 0
    print("## Byte-cap gate: implementation vs `main` control (>%s loss beyond %gx the A/A floor fails)"
          % (pct(REGRESSION_THRESHOLD), FLOOR_FACTOR))
    print()
    for name, impl, ctl in GATED:
        twin = ctl + "-aa"
        if not any(t in labels for t in (impl, ctl, twin)):
            continue  # this pair was not in the given runs (TABLES is one value per run)
        evaluated += 1
        print("### " + name)
        print("- %s: %s" % (impl, describe(rates.get(impl, []))))
        print("- %s: %s" % (ctl, describe(rates.get(ctl, []))))
        print("- %s: %s" % (twin, describe(rates.get(twin, []))))
        reasons = []
        for t in (impl, ctl, twin):
            if len(rates.get(t, [])) < MIN_ROUNDS:
                reasons.append("%s has %d measured rounds, the gate needs %d"
                               % (t, len(rates.get(t, [])), MIN_ROUNDS))
        reasons += gauge_problems(impl, labels, verdicts)
        reasons += load_problems
        floor = None
        if not reasons:
            floor = noise_floor(rates[ctl], rates[twin])
            if floor is None:
                reasons.append("%s delivered nothing, so there is no A/A floor" % ctl)
        if reasons:
            print("- **cannot resolve**: " + "; ".join(reasons))
            unresolved.append(name)
            print()
            continue
        delta = statistics.median(rates[impl]) / statistics.median(rates[ctl]) - 1
        line = "- delta %s, A/A floor %s (a loss must exceed %s and %s)" % (
            pct(delta, sign=True), pct(floor), pct(REGRESSION_THRESHOLD), pct(FLOOR_FACTOR * floor))
        print(line)
        if delta < -REGRESSION_THRESHOLD and -delta > FLOOR_FACTOR * floor:
            print("- **FAIL**: %s loses %s against %s, beyond %gx the A/A floor" % (
                impl, pct(-delta), ctl, FLOOR_FACTOR))
            failed.append(name)
        elif delta < -REGRESSION_THRESHOLD:
            # A loss over the threshold that the floor cannot tell from noise is
            # exactly the case the design's decision rule turns on ("D loses
            # more than 10% against C"). Calling it a pass would decide the
            # default on noise, so it is unresolved, not passed.
            print("- **cannot resolve**: %s loses %s against %s, but twice the A/A floor (%s) "
                  "covers it; a %s loss needs a floor under %s" % (
                      impl, pct(-delta), ctl, pct(FLOOR_FACTOR * floor), pct(-delta),
                      pct(-delta / FLOOR_FACTOR)))
            unresolved.append(name)
        else:
            print("- pass")
        print()

    reported = [(n, a, c) for n, a, c in REPORTED if a in labels]
    if reported:
        print("## Cap sweep and flush-on-wait (reported, not gated)")
        print()
        for name, arm, ctl in reported:
            note = ""
            bad = gauge_problems(arm, labels, verdicts)
            if bad:
                note = " (**gauge check not passed**: %s)" % "; ".join(bad)
            if rates.get(arm) and rates.get(ctl):
                d = statistics.median(rates[arm]) / statistics.median(rates[ctl]) - 1
                print("- %s: %s, delta %s%s" % (name, describe(rates[arm]), pct(d, sign=True), note))
            else:
                print("- %s: %s%s" % (name, describe(rates.get(arm, [])), note))
        print()

    if failed:
        print("**Gate: FAIL** (%s)" % ", ".join(failed))
        return 1
    if unresolved or evaluated == 0:
        why = ", ".join(unresolved) if unresolved else "no gated pair (B/A or D/C) in these runs"
        print("**Gate: cannot resolve** (%s). This is not a pass." % why)
        return 2
    print("**Gate: pass**")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
