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

# -- The byte-cap gate (scripts/ackbytes-gate.py, #3446) ------------------------
#
# B against A and D against C fail on a loss of more than 10% that is also more
# than twice the A/A floor, and the gate refuses to call a result it cannot trust:
# too few rounds, no A/A twin, or an implementation round without a passing gauge
# check. Every case asserts on the printed verdict as well as the exit code, so a
# missing gate (python exits 2 on a missing script) cannot pass for "cannot resolve".
GATE = os.path.join(HERE, "ackbytes-gate.py")


def gate(arms, rounds=3, gauge=None, extra="", env="loader_rate 60000\n", logs=None,
         files=None):
    """Run the gate over one synthetic run.

    `arms` maps tool -> per-round delta (records in a 60 s window), or a list of
    per-round deltas. `gauge` maps label -> verdict; by default every
    implementation round passes and the controls are exempt. `env` is the run's
    environment.txt (None writes none); by default it records the design's
    60,000 records/s offered load. `logs` maps label -> that round's
    infra_postgres.log (None writes none); by default every round's loader met
    its 60,000/s target. `files` maps a path relative to the run directory ->
    bytes, written as given (a truncated archive, say).
    """
    text = HEADER
    gtext = "label,tool,verdict\n"
    labels = []
    for r in range(1, rounds + 1):
        for arm, d in arms.items():
            delta = d[r - 1] if isinstance(d, list) else d
            label = "r%d-%s" % (r, arm)
            labels.append(label)
            text += row(label, arm, delta)
            control = "-a-50t" in arm or "-c-200t" in arm or "-a-1t" in arm
            v = (gauge or {}).get(label, "exempt" if control else "pass")
            if v is not None:
                gtext += "%s,%s,%s\n" % (label, arm, v)
    text += extra
    with tempfile.TemporaryDirectory() as d:
        for label in labels:
            log = (logs or {}).get(label, loader_log(60000, 60000))
            if log is None:
                continue
            sub = os.path.join(d, label, "cdc-parity_x")
            os.makedirs(sub, exist_ok=True)
            with open(os.path.join(sub, "infra_postgres.log"), "w") as f:
                f.write(log)
        for rel, data in (files or {}).items():
            path = os.path.join(d, rel)
            os.makedirs(os.path.dirname(path), exist_ok=True)
            with open(path, "wb") as f:
                f.write(data)
        with open(os.path.join(d, "runs.csv"), "w") as f:
            f.write(text)
        with open(os.path.join(d, "ackbytes-gauge.csv"), "w") as f:
            f.write(gtext)
        if env is not None:
            with open(os.path.join(d, "environment.txt"), "w") as f:
                f.write(env)
        return subprocess.run([sys.executable, GATE, d], capture_output=True, text=True)


def expect(p, code, needle, what):
    if p.returncode != code or needle not in p.stdout:
        fail("%s: want exit %d and %r, got exit %d; stdout tail: %s; stderr tail: %s"
             % (what, code, needle, p.returncode, p.stdout.strip().splitlines()[-1:],
                p.stderr.strip().splitlines()[-1:]))


A = 3_600_000  # 60,000 records/s over the 60 s window
tight_50 = {"ackbytes-a-50t": [A, A + 6000, A - 6000], "ackbytes-a-50t-aa": A + 3000}

# B 15% below A with a floor near 0.2%: a regression.
expect(gate(dict(tight_50, **{"ackbytes-b-50t": int(A * 0.85)})), 1,
       "**Gate: FAIL** (B vs A (file, 50 tables))", "B 15% below A, tight floor")

# B 5% below A: inside the 10% budget, a pass.
expect(gate(dict(tight_50, **{"ackbytes-b-50t": int(A * 0.95)})), 0,
       "**Gate: pass**", "B 5% below A")

# B 15% below A, but A and its twin are 9% apart: twice the floor is 18%, so the
# loss cannot be told from noise. The design's decision rule turns on exactly a
# loss over 10%, so this is "cannot resolve", never a pass.
noisy = {"ackbytes-a-50t": A, "ackbytes-a-50t-aa": int(A * 0.91),
         "ackbytes-b-50t": int(A * 0.85)}
p = gate(noisy)
expect(p, 2, "**Gate: cannot resolve** (B vs A (file, 50 tables))",
       "B 15% below A with a 9% A/A floor")
if "- pass" in p.stdout or "Gate: pass" in p.stdout:
    fail("the gate printed a pass for a >10% loss inside twice the A/A floor")

# -12% with a 6% floor (the reviewer's case): same verdict.
expect(gate({"ackbytes-a-50t": A, "ackbytes-a-50t-aa": int(A * 0.94),
             "ackbytes-b-50t": int(A * 0.88)}), 2,
       "cannot resolve", "B 12% below A with a 6% A/A floor")

# A small loss with a noisy floor is still a pass: under 10% passes whatever
# the floor.
expect(gate({"ackbytes-a-50t": A, "ackbytes-a-50t-aa": int(A * 0.91),
             "ackbytes-b-50t": int(A * 0.97)}), 0,
       "**Gate: pass**", "B 3% below A with a 9% A/A floor")

# Offered load: the arms are defined at 60,000 records/s. A run at another rate
# (the harness default is 20,000), or one that does not record its rate, is
# unsaturated as far as the gate can tell, so B equals A by construction and a
# pass would mean nothing.
clean_b = dict(tight_50, **{"ackbytes-b-50t": A})
expect(gate(clean_b, env="loader_rate 20000\n"), 2,
       "loader_rate 20000, the design's arms are defined at 60000", "run at 20,000 offered")
expect(gate(clean_b, env=None), 2,
       "loader_rate <not recorded>", "run with no environment.txt")
expect(gate(clean_b), 0, "**Gate: pass**", "run at 60,000 offered")

# D vs C on the Kafka shape is gated the same way.
expect(gate({"ackbytes-kafka-c-200t": A, "ackbytes-kafka-c-200t-aa": A,
             "ackbytes-kafka-d-200t": int(A * 0.80)}), 1,
       "**Gate: FAIL** (D vs C (Kafka, 200 tables))", "Kafka D 20% below C")

# B vs A on the Postgres destination (one table; #3498) is gated the same way,
# and a run holding only that pair resolves on it.
pg_a = {"ackbytes-pg-a-1t": [A, A + 6000, A - 6000], "ackbytes-pg-a-1t-aa": A + 3000}
expect(gate(dict(pg_a, **{"ackbytes-pg-b-1t": int(A * 0.85)})), 1,
       "**Gate: FAIL** (B vs A (Postgres, 1 table))", "Postgres B 15% below A, tight floor")
expect(gate(dict(pg_a, **{"ackbytes-pg-b-1t": int(A * 1.20)})), 0,
       "**Gate: pass**", "Postgres B 20% above A")
expect(gate(dict(pg_a, **{"ackbytes-pg-b-1t": A}), gauge={"r1-ackbytes-pg-b-1t": "fail"}), 2,
       "r1-ackbytes-pg-b-1t: gauge check fail", "Postgres B round with a failed gauge check")
expect(gate({"ackbytes-pg-a-1t": A, "ackbytes-pg-b-1t": int(A * 0.5)}), 2,
       "ackbytes-pg-a-1t-aa has 0 measured rounds", "Postgres arms with no A/A twin")

# An implementation round whose gauge check failed is not known to have run the
# build it names: cannot resolve, whatever its rate.
expect(gate(dict(tight_50, **{"ackbytes-b-50t": A}), gauge={"r2-ackbytes-b-50t": "fail"}), 2,
       "r2-ackbytes-b-50t: gauge check fail", "B round with a failed gauge check")

# ...and the same for a round with no recorded verdict at all.
expect(gate(dict(tight_50, **{"ackbytes-b-50t": A}), gauge={"r3-ackbytes-b-50t": None}), 2,
       "r3-ackbytes-b-50t: gauge check not recorded", "B round with no gauge verdict")

# Two rounds are not enough (the design asks for at least three).
expect(gate(dict(tight_50, **{"ackbytes-b-50t": A}), rounds=2), 2,
       "has 2 measured rounds", "two rounds")

# No A/A twin, no floor: cannot resolve.
expect(gate({"ackbytes-a-50t": A, "ackbytes-b-50t": int(A * 0.5)}), 2,
       "ackbytes-a-50t-aa has 0 measured rounds", "no A/A twin")

# A round that died (NA) leaves two measured rounds: cannot resolve, not a pass
# on the two that lived.
dead = "r4-ackbytes-b-50t,ackbytes-b-50t,NA,NA,NA,NA,NA,NA,NA\n"
expect(gate(dict(tight_50, **{"ackbytes-b-50t": A}), rounds=3,
            gauge={"r1-ackbytes-b-50t": "missing"}), 2,
       "cannot resolve", "B round with a missing verdict")
p = gate(dict(tight_50, **{"ackbytes-b-50t": A}), extra=dead)
expect(p, 2, "r4-ackbytes-b-50t: gauge check not recorded", "B round that died (NA)")

# A run with no gated pair in it decides nothing.
expect(gate({"ackbytes-e64-200t": A}), 2, "no gated pair", "E alone")

# The cap sweep is reported against C, not gated.
p = gate({"ackbytes-c-200t": A, "ackbytes-c-200t-aa": A, "ackbytes-d-200t": A,
          "ackbytes-e256-200t": int(A * 0.5)})
expect(p, 0, "**Gate: pass**", "E 50% below C does not fail the gate")
if "E256 vs C (file, 200 tables)" not in p.stdout:
    fail("the gate did not report arm E256 against C")

# The gate needs no loader-ceiling arm (it compares at one fixed offered load),
# but it does need the load to have been offered in every compared round. A
# round the loader starved, or one whose disk filled, is not the design's load:
# cannot resolve, even when the rates look like a pass. Before this, the gate
# passed such a run while summarize.py called the same run not reportable.
starved = loader_log(60000, 60000) + (
    "cdcparity-loader    | 2026/12/03 04:28:06 loader: UNDERRUN: delivered 0 of 60000 "
    "offered ops/s.\n")
expect(gate(clean_b, logs={"r2-ackbytes-b-50t": starved}), 2,
       "r2-ackbytes-b-50t: loader UNDERRUN", "B round the loader starved")
expect(gate(clean_b, logs={"r1-ackbytes-a-50t": loader_log(41600, 60000)}), 2,
       "r1-ackbytes-a-50t: loader delivered 41600/s of 60000/s", "A round with a loader shortfall")
full = loader_log(60000, 60000) + (
    "cdcparity-postgres  | ERROR:  could not extend file \"base/16384/16474\": "
    "No space left on device\n")
expect(gate(clean_b, logs={"r3-ackbytes-a-50t-aa": full}), 2,
       "r3-ackbytes-a-50t-aa: disk full", "A/A round whose disk filled")
expect(gate(clean_b, logs={"r1-ackbytes-b-50t": None}), 2,
       "r1-ackbytes-b-50t: no loader lines", "B round with no loader log")
# A WAL- or time-triggered checkpoint inside a compared round: that round paid
# for full-page writes the others did not, so it is not the same Postgres.
ckpt = loader_log(60000, 60000) + (
    "cdcparity-postgres  | 2026-12-03 04:20:01.000 UTC [61] LOG:  checkpoint starting: wal\n")
expect(gate(clean_b, logs={"r2-ackbytes-a-50t": ckpt}), 2,
       "r2-ackbytes-a-50t: in-round Postgres checkpoint", "A round with an in-round checkpoint")
# A captured log that cannot be read to the end (a truncated .gz from an
# interrupted collection) is a check that did not run, so the round does not
# count, even though its plain loader log looks healthy.
import gzip as _gzip
truncated = _gzip.compress(b"cdcparity-loader    | loader: 60000 ops/s (target 60000)\n" * 200)[:40]
expect(gate(clean_b, files={"r1-ackbytes-b-50t/cdc-parity_x/infra_postgres.log.gz": truncated}), 2,
       "r1-ackbytes-b-50t: unreadable log", "B round with a truncated log")

# A starved round of an arm outside the compared pair does not void the pair.
expect(gate(dict(clean_b, **{"ackbytes-kafka-e64-200t": A}),
            logs={"r1-ackbytes-kafka-e64-200t": starved}), 0,
       "**Gate: pass**", "a starved round outside the gated pair")

# summarize.py on a byte-cap run: no loader-ceiling arm is needed for a
# relative comparison, so it says "relative only" and names the gate instead of
# calling the run UNQUALIFIED for a missing ceiling. A non-byte-cap arm in the
# same directories still gets UNQUALIFIED.
ab_rounds = ["r%d-%s" % (r, a) for r in (1, 2, 3) for a in ("ackbytes-a-50t", "ackbytes-b-50t")]
ab_csv = HEADER + "".join(row(l, l.split("-", 1)[1], A) for l in ab_rounds)
p = run(ab_csv, loader=loader_log(60000, 60000), rounds=ab_rounds)
if p.returncode != 0:
    fail("summarize.py crashed on a byte-cap-only run: %s" % p.stderr.strip().splitlines()[-1:])
if "no `loader-ceiling` arm" in p.stdout or "| UNQUALIFIED |" in p.stdout:
    fail("summarize.py called a byte-cap-only run UNQUALIFIED for a missing loader ceiling")
if "relative only" not in p.stdout or "ackbytes-gate.py" not in p.stdout:
    fail("summarize.py did not mark the byte-cap arms relative only and name the gate")
mixed = ab_csv + "".join(row("r%d-conduit-50t" % r, "conduit-50t", A) for r in (1, 2, 3))
p = run(mixed, loader=loader_log(60000, 60000),
        rounds=ab_rounds + ["r%d-conduit-50t" % r for r in (1, 2, 3)])
if "no `loader-ceiling` arm" not in p.stdout:
    fail("summarize.py dropped UNQUALIFIED for a non-byte-cap arm without a ceiling")
# ...and per row: the table must not label a non-byte-cap arm "relative only".
# That label means "judged by ackbytes-gate.py", which never looks at it.
rows_by_arm = {ln.split("|")[1].strip(): ln for ln in p.stdout.splitlines()
               if ln.startswith("| ") and not ln.startswith("| arm")}
if not rows_by_arm.get("conduit-50t", "").rstrip().endswith("| UNQUALIFIED |"):
    fail("summarize.py's row for conduit-50t (no ceiling) is not UNQUALIFIED: %r"
         % rows_by_arm.get("conduit-50t"))
if "relative only" not in rows_by_arm.get("ackbytes-b-50t", ""):
    fail("summarize.py's row for ackbytes-b-50t is not relative only in a mixed run")

if fails:
    print("%d check(s) failed" % len(fails), file=sys.stderr)
    sys.exit(1)
print("ok: summarize.py reads a run with a failed arm, one with every arm "
      "failed, and a clean run, and the liveness gate gates")
