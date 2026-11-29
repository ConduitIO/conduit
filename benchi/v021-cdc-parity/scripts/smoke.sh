#!/usr/bin/env bash
# End-to-end smoke test of the parity harness: one arm, one round, a short
# window, and assertions on what came out.
#
# It exists because every harness defect this directory has paid for produced
# PLAUSIBLE OUTPUT rather than a crash, so no static test could have caught it:
#
#   #3414  the loader capped itself at 39.1k and measured its own cap. The
#          numbers looked like results.
#   #3416  run-aws.sh dropped LOADER_WRITERS and three other tunables, so an
#          AWS run silently reproduced that cap whatever the caller asked for.
#   #3417  every Conduit arm refused to start on `code: api.token_required`.
#          The report said `exited 1` and the summariser then crashed.
#
# The assertions below are the shortest set that fails on all three classes:
# rows must actually arrive at the destination, the rate must be a real
# fraction of the offered load rather than a trickle, and environment.txt must
# record the tunables this run was given — a dropped tunable shows up there
# before it shows up in a rate.
#
# Needs Docker and the benchi binary. No AWS. About 3 minutes once the conduit
# image is built.
#
# Usage: scripts/smoke.sh [ARM]            (default arm: conduit)
set -euo pipefail
cd "$(dirname "$0")/.."

arm="${1:-conduit}"
rate="${SMOKE_RATE:-20000}"
writers="${SMOKE_WRITERS:-2}"
window="${SMOKE_WINDOW:-10s}"
# A trickle is a failure, not a slow pass. 20% of the offered load is far below
# anything this harness has ever measured for a working arm (the slowest, the
# Postgres destination, sustains about 60% of a 24k offered load) and far above
# the handful of rows a half-broken arm delivers.
floor_fraction="${SMOKE_FLOOR_FRACTION:-0.20}"

out="${OUT:-results/smoke-$(date +%Y%m%dT%H%M%S)}"
export OUT="$out"

echo "==> smoke: arm=$arm rate=$rate writers=$writers window=$window out=$out"
LOADER_RATE="$rate" LOADER_WRITERS="$writers" WINDOW="$window" \
  RUN_LABEL="smoke-$arm" bash run.sh 1 "$arm"

fails=0
fail() { echo "FAIL: $*" >&2; fails=$((fails + 1)); }

csv="$out/runs.csv"
env_txt="$out/environment.txt"
[ -f "$csv" ] || { echo "FAIL: no $csv — the run produced no results at all" >&2; exit 1; }
[ -f "$env_txt" ] || fail "no $env_txt — the run recorded no environment"

# The measured row for this arm, warmup excluded. A missing row is the #3417
# class: the tool container never started, so no ROWS_* markers were logged.
row=$(awk -F, -v a="$arm" '$1 !~ /^warmup/ && $2 == a {print; exit}' "$csv" || true)
if [ -z "$row" ]; then
  fail "no measured row for arm '$arm' in runs.csv — the arm did not run"
  awk -F, 'NR==1 || $1 !~ /^warmup/ {print "  " $1 "," $2 "," $5}' "$csv" >&2 || true
else
  delta=$(printf '%s' "$row" | cut -d, -f5)
  tsb=$(printf '%s' "$row" | cut -d, -f6)
  tsa=$(printf '%s' "$row" | cut -d, -f7)
  if [ "$delta" = "NA" ]; then
    fail "arm '$arm' reported rows_delta=NA — benchi logged no ROWS_* markers (the arm died or never wrote)"
  elif [ "$delta" -le 0 ] 2>/dev/null; then
    fail "arm '$arm' delivered $delta rows — nothing reached the destination"
  else
    # Rate over the REAL elapsed window, the same arithmetic summarize.py uses.
    read -r achieved pct <<EOF
$(python3 -c "
d, b, a, r = $delta, $tsb, $tsa, $rate
secs = (a - b) / 1000.0
print('%.0f %.1f' % (d / secs, 100.0 * (d / secs) / r))
")
EOF
    echo "==> arm '$arm' delivered $delta rows, $achieved/s, ${pct}% of the $rate/s offered"
    if ! python3 -c "import sys; sys.exit(0 if $pct >= 100 * $floor_fraction else 1)"; then
      fail "arm '$arm' delivered ${pct}% of the offered load, under the ${floor_fraction} floor — a trickle, not a result"
    fi
  fi
fi

# environment.txt must echo back what this run was told. A tunable that the
# runner dropped (the #3416 class) is visible here before it is visible in a
# rate, and this is the cheapest place to see it.
check_env() {
  grep -qE "^$1 $2( |\$)" "$env_txt" || fail "environment.txt does not record $1 as $2 — a tunable was dropped before it reached the run"
}
check_env loader_rate "$rate"
check_env loader_writers "$writers"

# The loader's achieved rate and any UNDERRUN line, from BENCHI's own capture:
# the loader is a service of the compose project bench.yml registers as the
# `postgres` infrastructure entry, so benchi files its output under that entry's
# name, prefixed with the container name:
#
#   cdcparity-loader | loader: 174800 ops/s (target 175000), total 874000
#
# Read benchi's file rather than re-capturing with `docker logs`. A hand-rolled
# capture in run.sh wrote an empty loader.log in all 152 rounds of every
# published AWS run and made this check look unavailable when the data was
# always there — the same mistake as the tool-container capture in #3417.
loaderlines=$(grep -rhE '^cdcparity-loader' "$out"/*/*/infra_postgres.log 2>/dev/null || true)
if [ -z "$loaderlines" ]; then
  fail "no cdcparity-loader lines in any $out/*/*/infra_postgres.log — benchi did not record the loader's output, so the loader-side admissibility check is unavailable"
else
  achieved=$(printf '%s\n' "$loaderlines" | grep -oE '[0-9]+ ops/s \(target' | grep -oE '^[0-9]+' | tail -1 || true)
  [ -n "$achieved" ] && echo "==> loader last reported ${achieved} ops/s against the ${rate}/s offered"
  if printf '%s\n' "$loaderlines" | grep -q UNDERRUN; then
    printf '%s\n' "$loaderlines" | grep UNDERRUN | head -2 >&2
    fail "the loader could not deliver the offered load, so this run measured the loader, not the arm (see README.md, 'The ceiling rule')"
  fi
fi

if [ "$fails" -ne 0 ]; then
  echo "$fails check(s) failed" >&2
  exit 1
fi
echo "ok: the harness delivered rows end to end for arm '$arm'"
