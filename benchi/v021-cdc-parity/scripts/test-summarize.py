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


def run(csv_text, *extra_dirs):
    with tempfile.TemporaryDirectory() as d:
        with open(os.path.join(d, "runs.csv"), "w") as f:
            f.write(csv_text)
        p = subprocess.run([sys.executable, SUMMARIZE, d, *extra_dirs],
                           capture_output=True, text=True)
    return p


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

if fails:
    print("%d check(s) failed" % len(fails), file=sys.stderr)
    sys.exit(1)
print("ok: summarize.py reads a run with a failed arm, one with every arm "
      "failed, and a clean run")
