#!/usr/bin/env python3
"""Tests scripts/lag.py — above all its refusals.

A latency instrument that always prints a number is worse than none: the CDC
parity runs deliberately offer more load than most arms can take, and in that
regime "seconds of lag" measures the overload and grows with the length of the
run. So the thing under test is not the arithmetic, it is each oracle firing.

Every case here builds a runs.csv in a temporary directory, so no run data and
no Docker are needed.

Usage: scripts/test-lag.py
"""

import json
import os
import subprocess
import sys
import tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
LAG = os.path.join(HERE, "lag.py")

HEADER = ("label,tool,rows_before,rows_after,rows_delta,"
          "ts_before_ms,ts_after_ms,src_before,src_after")

fails = []


def fail(msg):
    fails.append(msg)
    print(f"FAIL: {msg}", file=sys.stderr)


def run(rows, args=()):
    """Write a runs.csv holding `rows` and return lag.py's JSON for it."""
    d = tempfile.mkdtemp()
    with open(os.path.join(d, "runs.csv"), "w") as f:
        f.write(HEADER + "\n")
        for r in rows:
            f.write(",".join(str(x) for x in r) + "\n")
    out = subprocess.run([sys.executable, LAG, "--json", d, *args],
                         capture_output=True, text=True)
    if out.returncode != 0:
        fail(f"lag.py exited {out.returncode}: {out.stderr.strip()}")
        return {"arms": []}
    return json.loads(out.stdout)


def arm(doc, tool):
    for a in doc["arms"]:
        if a["tool"] == tool:
            return a
    return None


# A row where the arm KEPT UP: the backlog ends where it started. 60s window,
# 1.2M delivered = 20k/s, standing backlog 200k -> 10.0s of lag.
kept_up = ["r1-conduit", "conduit", 1_000_000, 2_200_000, 1_200_000,
           1_000_000_000_000, 1_000_000_060_000, 1_200_000, 2_400_000]

# The same arm saturated: the backlog grows tenfold across the window.
saturated = ["r1-conduit", "conduit", 1_000_000, 2_200_000, 1_200_000,
             1_000_000_000_000, 1_000_000_060_000, 1_200_000, 12_400_000]

# --- the happy path, so a refusal everywhere is not mistaken for working -----
doc = run([kept_up])
a = arm(doc, "conduit")
if not a or a["verdict"] != "KEPT UP":
    fail(f"an arm whose backlog stayed flat was not reported as KEPT UP: {a}")
else:
    if abs(a["seconds_of_lag"] - 10.0) > 0.05:
        fail(f"lag should be 200,000/20,000 = 10.0s, got {a['seconds_of_lag']}")
    if abs(a["backlog_records"] - 200_000) > 1:
        fail(f"backlog should be 200,000, got {a['backlog_records']}")

# --- O1: a growing backlog must be refused -----------------------------------
a = arm(run([saturated]), "conduit")
if not a or a["verdict"] != "SATURATED":
    fail(f"O1 did not fire: an arm whose backlog grew 10x was reported as {a}")
elif "unbounded" not in a["reason"]:
    fail(f"O1 fired without explaining why the number is inadmissible: {a['reason']}")

# O1 must fire on the ARM when ANY round saturated, not on the median: a
# latency claim needs the arm to have kept up every time.
mixed = [kept_up, [*saturated]]
mixed[1][0] = "r2-conduit"
a = arm(run(mixed), "conduit")
if not a or a["verdict"] != "SATURATED":
    fail(f"one saturated round out of two did not disqualify the arm: {a}")

# A backlog that grows by less than the margin is still KEPT UP, or every real
# run would be refused for sampling jitter.
jitter = list(kept_up)
jitter[8] = 2_400_000 + 1_000   # backlog 200k -> 201k
a = arm(run([jitter]), "conduit")
if not a or a["verdict"] != "KEPT UP":
    fail(f"a 0.5% backlog change was treated as saturation: {a}")

# --- O2: missing counters ----------------------------------------------------
for i, col in ((7, "src_before"), (8, "src_after"), (2, "rows_before"),
               (5, "ts_before_ms")):
    bad = list(kept_up)
    bad[i] = "NA"
    a = arm(run([bad]), "conduit")
    if not a or a["verdict"] != "NO DATA":
        fail(f"O2 did not fire for a missing {col}: {a}")
    elif col not in a["reason"]:
        fail(f"O2 fired for a missing {col} without naming it: {a['reason']}")

# --- O3: an arm that delivered nothing ---------------------------------------
dead = list(kept_up)
dead[4] = 0
a = arm(run([dead]), "conduit")
if not a or a["verdict"] != "NO DATA":
    fail(f"O3 did not fire for an arm that delivered 0 records: {a}")

# --- O4: loader-ceiling is excluded by construction --------------------------
ceiling = ["r1-loader-ceiling", "loader-ceiling", 1_000_000, 2_200_000, 1_200_000,
           1_000_000_000_000, 1_000_000_060_000, 1_000_000, 2_200_000]
a = arm(run([ceiling]), "loader-ceiling")
if not a or a["verdict"] != "EXCLUDED":
    fail(f"O4 did not fire: loader-ceiling was given a lag figure: {a}")

# --- O5: a backlog inside sampling noise must be flagged, not stated ---------
tiny = list(kept_up)
tiny[7] = 1_000_100          # backlog_before 100
tiny[8] = 2_200_100          # backlog_after 100
a = arm(run([tiny]), "conduit")
if not a or a["verdict"] != "KEPT UP":
    fail(f"a tiny flat backlog should be KEPT UP: {a}")
elif not a.get("noise"):
    fail(f"O5 did not fire: a 100-record backlog was reported as a precise lag: {a}")

# --- a negative backlog is not comparable ------------------------------------
neg = list(kept_up)
neg[8] = 2_100_000           # destination ahead of the source counter
a = arm(run([neg]), "conduit")
if not a or a["verdict"] != "NOT COMPARABLE":
    fail(f"a negative backlog was not refused: {a}")

# --- warmup rows must never reach a published figure -------------------------
warm = list(saturated)
warm[0] = "warmup-conduit"
doc = run([kept_up, warm])
a = arm(doc, "conduit")
if not a or a["verdict"] != "KEPT UP":
    fail(f"a warmup round was counted and disqualified the arm: {a}")

# --- the text output must carry the refusals, not only the JSON --------------
d = tempfile.mkdtemp()
with open(os.path.join(d, "runs.csv"), "w") as f:
    f.write(HEADER + "\n")
    f.write(",".join(str(x) for x in saturated) + "\n")
text = subprocess.run([sys.executable, LAG, d], capture_output=True, text=True).stdout
for want in ("SATURATED", "No latency claim".lower(), "LOADER_RATE"):
    if want.lower() not in text.lower():
        fail(f"the text report of a fully saturated run does not mention {want!r}")
if "seconds_of_lag" in text or "lag (s)" in text:
    fail("the text report printed a lag column for a run where every arm was saturated")

if fails:
    print(f"{len(fails)} check(s) failed", file=sys.stderr)
    sys.exit(1)
print("ok: lag.py reports a flat-backlog arm's standing lag and refuses a growing backlog, "
      "a missing counter, a dead arm, loader-ceiling, a noise-floor backlog and a negative one")
