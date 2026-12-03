#!/usr/bin/env python3
"""Asserts that scripts/summarize.py reads a run containing a FAILED arm.

An arm whose every round delivered nothing has a median rate of 0, and the
spread column divides by that median. summarize.py raised ZeroDivisionError and
printed only the table header, so the run that most needs reading — the one with
a failed arm in it — was the one run it could not summarise. It did exactly that
on the 2026-11-28 120k pass, where every Conduit arm refused to start.

Synthetic fixtures in a temporary directory: no AWS, no Docker, no network.

Usage: scripts/test-summarize.py
"""
import os
import subprocess
import sys
import tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
SUMMARIZE = os.path.join(HERE, "summarize.py")

HEADER = ("label,tool,rows_before,rows_after,rows_delta,ts_before_ms,"
          "ts_after_ms,src_before,src_after\n")


def row(label, tool, delta, ms=60000):
    return "%s,%s,0,%d,%d,1000000000000,%d,0,0\n" % (
        label, tool, delta, delta, 1000000000000 + ms)


def run(csv_text, *extra_dirs, loader=None, rounds=()):
    """Summarise a synthetic run.

    `loader` is the text of each round's infra_postgres.log — benchi's own
    capture, where the loader's achieved rate and any UNDERRUN line live. It is
    written for every label in `rounds`, under the <round>/<pipeline>/ layout
    benchi uses, so the loader-side liveness check has something to read.
    """
    with tempfile.TemporaryDirectory() as d:
        with open(os.path.join(d, "runs.csv"), "w") as f:
            f.write(csv_text)
        if loader is not None:
            for label in rounds:
                sub = os.path.join(d, label, "cdc-parity_x")
                os.makedirs(sub, exist_ok=True)
                with open(os.path.join(sub, "infra_postgres.log"), "w") as f:
                    f.write(loader)
        p = subprocess.run([sys.executable, SUMMARIZE, d, *extra_dirs],
                           capture_output=True, text=True)
    return p


def loader_log(achieved, target):
    return "".join(
        "cdcparity-loader    | 2026/11/29 01:42:0%d loader: %d ops/s (target %d), total %d\n"
        % (i, achieved, target, achieved * i) for i in range(1, 4))


fails = []


def fail(msg):
    fails.append(msg)
    print("FAIL: " + msg, file=sys.stderr)


# A failed arm (every round zero) beside a working one.
csv = HEADER
for r in range(1, 4):
    csv += row("r%d-conduit" % r, "conduit", 0)
    csv += row("r%d-connect" % r, "connect", 5_400_000)

p = run(csv)
if p.returncode != 0:
    fail("summarize.py exited %d on a run with a failed arm; stderr: %s"
         % (p.returncode, p.stderr.strip().splitlines()[-1:] or ""))
if "conduit" not in p.stdout:
    fail("summarize.py did not report the failed arm at all")
if "n/a (no rows delivered)" not in p.stdout:
    fail("summarize.py did not mark the failed arm's spread as unavailable")
if "connect" not in p.stdout:
    fail("summarize.py dropped the working arm from a run with a failed one")
# A ratio of 0.000 reads like a measured result; a failed arm has no ratio.
if "0.000" in p.stdout:
    fail("summarize.py printed a 0.000 ratio for a failed arm instead of "
         "saying it delivered no rows")
if "delivered no rows in any round" not in p.stdout:
    fail("summarize.py did not say that the failed arm delivered no rows")

# Every arm failed: still a report, still no crash.
allzero = HEADER + "".join(
    row("r%d-conduit" % r, "conduit", 0) + row("r%d-connect" % r, "connect", 0)
    for r in range(1, 4))
p = run(allzero)
if p.returncode != 0:
    fail("summarize.py exited %d when every arm failed" % p.returncode)

# The normal path still works, and still refuses to qualify without a ceiling.
p = run(HEADER + "".join(
    row("r%d-conduit" % r, "conduit", 3_000_000) +
    row("r%d-connect" % r, "connect", 5_400_000) for r in range(1, 4)))
if p.returncode != 0:
    fail("summarize.py exited %d on a clean run" % p.returncode)
if "UNQUALIFIED" not in p.stdout:
    fail("summarize.py qualified a run with no loader-ceiling arm")

# ---- Liveness ------------------------------------------------------------
# The gate that answers the question BEFORE admissibility: did the arm run, and
# did the loader give it the load it asked for. Three of this directory's
# benchmark incidents would have been caught here, and all three produced
# plausible output rather than a crash.

HDR_OK = "All arms delivered rows in every measured round"
UNQUAL = "UNQUALIFIED: this run is not reportable"

# A round with no row count at all (rows_delta=NA) used to be dropped SILENTLY,
# which is how a run with eight dead arms summarised as a clean run of four.
na = HEADER
for r in range(1, 4):
    na += "r%d-conduit,conduit,0,0,NA,1000000000000,1000000060000,0,0\n" % r
    na += row("r%d-connect" % r, "connect", 5_400_000)
p = run(na, loader=loader_log(20000, 20000), rounds=["r1-conduit", "r1-connect"])
if UNQUAL not in p.stdout:
    fail("a run whose arm recorded no row count was not disqualified")
if "conduit" not in p.stdout or "rows_delta=NA" not in p.stdout:
    fail("summarize.py did not name the arm whose rounds recorded no row count")
if "do not read a missing arm as a slow one" not in p.stdout:
    fail("the liveness verdict does not warn against reading a missing arm as a slow one")

# The loader falling short of its target means the arm was starved, so its
# number measures the loader. This is the #3414/#3416 class.
clean = HEADER + "".join(
    row("r%d-conduit" % r, "conduit", 1_200_000) +
    row("r%d-connect" % r, "connect", 1_200_000) for r in range(1, 4))
p = run(clean, loader=loader_log(39100, 120000), rounds=["r1-conduit"])
if UNQUAL not in p.stdout:
    fail("a round where the loader delivered 39,100/s against a 120,000/s target was not disqualified")
if "starved" not in p.stdout:
    fail("the loader shortfall was not reported as starvation")

# An explicit UNDERRUN line is the loader saying so itself.
p = run(clean, loader="cdcparity-loader    | loader: UNDERRUN offered 120000 achieved 39100\n",
        rounds=["r1-conduit"])
if UNQUAL not in p.stdout or "UNDERRUN" not in p.stdout:
    fail("an UNDERRUN line from the loader did not disqualify the run")

# A full disk disqualifies the run even when the loader never complained:
# the line can come from any container's log, here a sink's, not the loader's.
# Pass M (2026-12-02) filled its 50 GB volume in every Conduit file round.
with tempfile.TemporaryDirectory() as d:
    with open(os.path.join(d, "runs.csv"), "w") as f:
        f.write(clean)
    for label in ["r1-conduit", "r2-conduit", "r3-conduit"]:
        sub = os.path.join(d, label, "cdc-parity_x")
        os.makedirs(sub, exist_ok=True)
        with open(os.path.join(sub, "infra_postgres.log"), "w") as f:
            f.write(loader_log(20000, 20000))
    with open(os.path.join(d, "r2-conduit", "cdc-parity_x", "tool_conduit.log"), "w") as f:
        f.write("conduit | write /sink/out.txt: No space left on device\n")
    p = subprocess.run([sys.executable, SUMMARIZE, d], capture_output=True, text=True)
if UNQUAL not in p.stdout or "r2-conduit" not in p.stdout or "disk filled" not in p.stdout:
    fail("a round whose sink log reports 'No space left on device' did not disqualify the run: %s"
         % p.stdout[:300])

# A WAL- or time-triggered checkpoint inside a round disqualifies the run. With
# the default max_wal_size, pass N (2026-12-02) checkpointed every 3.5 s and the
# full-page writes after each one starved the loader; infra/compose.yml spaces
# them so none falls in a round, and a round that still logs one measured a
# different Postgres from its neighbours. Shutdown checkpoints are normal.
SHUTDOWN_CKPT = "cdcparity-postgres | 2026-12-03 00:10:00.000 UTC [27] LOG:  checkpoint starting: shutdown immediate\n"
for trigger in ["wal", "time"]:
    p = run(clean, loader=loader_log(20000, 20000) + SHUTDOWN_CKPT +
            "cdcparity-postgres | 2026-12-03 00:05:00.000 UTC [27] LOG:  checkpoint starting: %s\n" % trigger,
            rounds=["r1-conduit", "r2-conduit", "r3-conduit"])
    if UNQUAL not in p.stdout or "checkpoint" not in p.stdout:
        fail("rounds that logged a '%s' checkpoint did not disqualify the run: %s"
             % (trigger, p.stdout[:300]))
p = run(clean, loader=loader_log(20000, 20000) + SHUTDOWN_CKPT,
        rounds=["r1-conduit", "r2-conduit", "r3-conduit"])
if UNQUAL in p.stdout or HDR_OK not in p.stdout:
    fail("a shutdown checkpoint disqualified an otherwise healthy run: %s" % p.stdout[:300])

# A truncated .gz log (an interrupted collection) must not crash the summary.
with tempfile.TemporaryDirectory() as d:
    with open(os.path.join(d, "runs.csv"), "w") as f:
        f.write(clean)
    sub = os.path.join(d, "r1-conduit", "cdc-parity_x")
    os.makedirs(sub, exist_ok=True)
    import gzip as _gz, io as _io, random as _rnd
    buf = _io.BytesIO()
    # Incompressible padding, so the truncation lands after the PANIC line and
    # the readable part still carries it.
    pad = "".join("%08x" % _rnd.getrandbits(32) for _ in range(20000))
    with _gz.GzipFile(fileobj=buf, mode="wb") as g:
        g.write((loader_log(20000, 20000) +
                 "cdcparity-postgres | PANIC: could not write to file: No space left on device\n" +
                 pad).encode())
    with open(os.path.join(sub, "infra_postgres.log.gz"), "wb") as f:
        f.write(buf.getvalue()[: len(buf.getvalue()) * 3 // 4])
    p = subprocess.run([sys.executable, SUMMARIZE, d], capture_output=True, text=True)
if p.returncode != 0 and "Traceback" in p.stderr:
    fail("a truncated .gz log crashed summarize.py: %s" % p.stderr.strip().splitlines()[-1])
elif UNQUAL not in p.stdout or "could not be read to the end" not in p.stdout:
    fail("a truncated .gz log did not disqualify the run: %s" % p.stdout[:300])
elif "disk filled" not in p.stdout:
    fail("the readable part of a truncated .gz log (a disk-full PANIC) was thrown away")

# And a healthy run passes, so the gate is not simply always red.
p = run(clean, loader=loader_log(20000, 20000), rounds=["r1-conduit", "r2-conduit", "r3-conduit"])
if HDR_OK not in p.stdout:
    fail("a healthy run did not pass the liveness check: %s" % p.stdout[:200])
if UNQUAL in p.stdout:
    fail("a healthy run was disqualified by the liveness check")

# No loader lines at all means the second independent check is unavailable, and
# that must be said rather than assumed fine.
p = run(clean)
if "loader-side check is unavailable" not in p.stdout:
    fail("a run with no loader capture did not report the loader-side check as unavailable")

# ---- Multi-table arms ------------------------------------------------------
# The -50t arms (#3446, conduit-connector-postgres#482) must be paired with
# their Connect counterparts and get an A/A line, exactly like the one-table
# arms. An arm missing from PAIRS is silently left out of the ratio table.
mt = HEADER
for r in range(1, 4):
    for arm, delta in (("conduit-50t", 3_000_000), ("conduit-50t-aa", 3_030_000),
                       ("connect-50t", 2_400_000),
                       ("conduit-kafka-50t", 1_800_000), ("conduit-kafka-50t-aa", 1_790_000),
                       ("connect-kafka-50t", 2_000_000)):
        mt += row("r%d-%s" % (r, arm), arm, delta)
p = run(mt)
if p.returncode != 0:
    fail("summarize.py exited %d on a multi-table run" % p.returncode)
for want in ("conduit-50t vs connect-50t", "conduit-50t-aa vs connect-50t",
             "conduit-kafka-50t vs connect-kafka-50t",
             "A/A (conduit-50t vs conduit-50t-aa)",
             "A/A (conduit-kafka-50t vs conduit-kafka-50t-aa)"):
    if want not in p.stdout:
        fail("summarize.py did not report %r for the multi-table arms" % want)

if fails:
    print("%d check(s) failed" % len(fails), file=sys.stderr)
    sys.exit(1)
print("ok: summarize.py reads a run with a failed arm, one with every arm "
      "failed, and a clean run, and the liveness gate gates")
