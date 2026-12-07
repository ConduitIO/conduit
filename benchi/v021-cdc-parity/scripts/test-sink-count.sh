#!/usr/bin/env bash
# Asserts the file-sink ground truth counts the sink at one instant and fails
# closed (scripts/sink-count.sh; README.md, "Metric").
#
# The count used to be `cat /sink/out*.txt | wc -l` while the destination kept
# writing. It counted whatever was there when the reader caught the writer, and
# at 60,000 records/s it never caught it: the 2026-12-03 byte-cap run read for
# twelve minutes, the disk filled, Postgres crashed and every file round was NA.
#
#   1. sink-count.sh: lines appended after the snapshot are not counted (the
#      old count included them), a partial last line is not a record, an empty
#      sink is 0, and a missing snapshot or a file that lost bytes prints no
#      number and exits 1.
#   2. bench.yml: for every file-sink arm the snapshot runs before the mark and
#      the count after it, in both pre-test and post-test, and no hook reads the
#      live sink with cat or wc.
#   3. infra/compose.yml mounts the script where the hooks call it.
#
# No Docker, no AWS, no network.
#
# Usage: scripts/test-sink-count.sh
set -euo pipefail
cd "$(dirname "$0")/.."

FAILS=$(mktemp)
T=$(mktemp -d)
trap 'rm -rf "$FAILS" "$T"' EXIT
fail() { echo "FAIL: $*" >&2; echo x >> "$FAILS"; }
SC=scripts/sink-count.sh

# -- 1. the script --------------------------------------------------------------
mkdir "$T/sink"
printf 'r1\nr2\nr3\n' > "$T/sink/out_0.txt"
printf 'r1\nr2\npartial' > "$T/sink/out_1.txt"
printf 'not a sink file\n' > "$T/sink/other.txt"

sh "$SC" any "$T/sink" || fail "any: a non-empty sink file was not seen"
sh "$SC" snapshot "$T/sink" "$T/snap" || fail "snapshot exited non-zero"
# The destination keeps writing after the snapshot. Those lines belong to the
# next window, not this count.
printf 'r4\nr5\n' >> "$T/sink/out_0.txt"
printf '\nr4\n' >> "$T/sink/out_1.txt"
got=$(sh "$SC" count "$T/snap") || fail "count exited non-zero on a growing sink"
# 3 complete lines in out_0, 2 in out_1 (the partial line has no newline yet).
[ "$got" = "5" ] || fail "count: want 5 lines inside the snapshot, got '$got' (the live sink holds $(cat "$T"/sink/out*.txt | wc -l | tr -d ' '))"

# Empty sink: nothing written is 0, not a refusal.
mkdir "$T/empty"
sh "$SC" any "$T/empty" && fail "any: an empty sink was reported as written"
: > "$T/empty/out_0.txt"
sh "$SC" any "$T/empty" && fail "any: a zero-byte sink file was reported as written"
sh "$SC" snapshot "$T/empty" "$T/snap-empty" || fail "snapshot of an empty sink exited non-zero"
[ "$(sh "$SC" count "$T/snap-empty")" = "0" ] || fail "count of an empty sink is not 0"

# Fail closed: no snapshot, and a file that lost bytes since the snapshot.
if out=$(sh "$SC" count "$T/missing" 2>/dev/null); then
  fail "count without a snapshot exited 0 (printed '$out')"
fi
[ -z "${out:-}" ] || fail "count without a snapshot printed '$out'"
sh "$SC" snapshot "$T/sink" "$T/snap2"
: > "$T/sink/out_1.txt"
if out=$(sh "$SC" count "$T/snap2" 2>/dev/null); then
  fail "count after a sink file was truncated exited 0 (printed '$out')"
fi
rm "$T/sink/out_0.txt"
if out=$(sh "$SC" count "$T/snap2" 2>/dev/null); then
  fail "count after a sink file was deleted exited 0 (printed '$out')"
fi

# -- 2. bench.yml ---------------------------------------------------------------
python3 - <<'PY' || fail "bench.yml's file-sink count is not snapshot -> mark -> count (above)"
import sys
import yaml

steps = yaml.safe_load(open("bench.yml"))["tests"][0]["steps"]
bad = []

def order(step, snap, mark, count):
    names = [h["name"] for h in steps[step]]
    hooks = {h["name"]: h for h in steps[step]}
    for n in (snap, mark, count):
        if n not in hooks:
            bad.append("%s has no hook %s" % (step, n))
            return set()
    if not names.index(snap) < names.index(mark) < names.index(count):
        bad.append("%s runs %s, %s, %s out of order: the snapshot must come before the "
                   "mark and the count after it" % (step, snap, mark, count))
    tools = set(hooks[snap]["tools"])
    for n in (mark, count):
        missing = tools - set(hooks[n]["tools"])
        if missing:
            bad.append("%s: %s is missing %s" % (step, n, sorted(missing)))
    if set(hooks[count]["tools"]) != tools:
        bad.append("%s: %s and %s cover different arms" % (step, snap, count))
    if "sink-count.sh snapshot" not in hooks[snap]["run"]:
        bad.append("%s: %s does not take a snapshot" % (step, snap))
    if "sink-count.sh count" not in hooks[count]["run"]:
        bad.append("%s: %s does not count the snapshot" % (step, count))
    return tools

pre = order("pre-test", "wait-and-snapshot-before", "mark-before", "count-before")
post = order("post-test", "snapshot-after", "mark-after", "count-after")
if pre != post:
    bad.append("pre-test and post-test count different file-sink arms")
for a in ("conduit", "conduit-50t", "ackbytes-a-50t", "ackbytes-b-50t", "ackbytes-d-200t"):
    if a not in pre:
        bad.append("%s is not counted by the snapshot hooks" % a)
# A hook that reads the live sink is the bug this replaces.
for step in ("pre-test", "post-test"):
    for h in steps[step]:
        run = h.get("run", "")
        if "/sink/out" in run and ("cat " in run or "wc -l" in run):
            bad.append("%s: %s reads the live sink with cat/wc; count a snapshot instead"
                       % (step, h["name"]))
for m in bad:
    print("FAIL: " + m, file=sys.stderr)
sys.exit(1 if bad else 0)
PY

# -- 3. the mount ---------------------------------------------------------------
python3 - <<'PY' || fail "infra/compose.yml does not mount scripts/sink-count.sh at /bench/sink-count.sh"
import sys
import yaml
vols = yaml.safe_load(open("infra/compose.yml"))["services"]["counter"]["volumes"]
sys.exit(0 if "../scripts/sink-count.sh:/bench/sink-count.sh:ro" in vols else 1)
PY

fails=$(wc -l < "$FAILS" | tr -d ' ')
if [ "$fails" -gt 0 ]; then
  echo "$fails check(s) failed" >&2
  exit 1
fi
echo "ok: the file-sink count is taken at one instant and fails closed"
