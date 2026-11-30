#!/usr/bin/env bash
# The Go runtime knobs for the Conduit arms, and the provenance line that says
# whether they were applied.
#
# Why this is its own script rather than a few lines in run.sh: the hazard here
# is not a wrong number, it is a run that CLAIMS to be tuned while executing
# the shipped default. The Go runtime silently ignores a GOGC it cannot parse
# and falls back to 100, and it silently ignores a GOMEMLIMIT without a valid
# suffix. A harness that passes those through would produce a results file
# labelled "GOGC=4OO" (letter O) whose numbers are the default's — exactly the
# defect in #3427, where environment.txt said a batch delay was configured when
# the harness had set nothing at all. So the values are validated here, the
# script refuses rather than warns, and the same seam prints the provenance
# line, so the label and the thing it labels cannot drift apart.
#
# Why the knobs are worth having: the Conduit arms hold a ~141 MiB live heap on
# a 32-vCPU box (results-operator-shape.md). At the default GOGC=100 the
# collector runs every time that heap doubles, which on a heap that small is
# often. Whether raising it buys throughput is a measurement; this is the seam
# that lets a labelled TUNED run answer it.
#
# Usage:
#   go-env.sh assignments   # "GOGC=400 GOMEMLIMIT=4GiB", or nothing at all
#   go-env.sh provenance    # the environment.txt line
#
# Reads CONDUIT_GOGC and CONDUIT_GOMEMLIMIT. Both empty (the default) prints
# nothing for `assignments`, which is what makes the shipped default genuinely
# unset in the container rather than set to something that looks like it.
set -euo pipefail

GOGC_IN=${CONDUIT_GOGC:-}
GOMEMLIMIT_IN=${CONDUIT_GOMEMLIMIT:-}

if [ -n "$GOGC_IN" ]; then
  case "$GOGC_IN" in
    off) ;;
    *[!0-9]*) echo "CONDUIT_GOGC must be a positive integer or 'off' (got '$GOGC_IN'); the Go runtime would ignore it and silently use 100" >&2; exit 1 ;;
    *) [ "$GOGC_IN" -ge 1 ] || { echo "CONDUIT_GOGC must be >= 1 or 'off' (got '$GOGC_IN')" >&2; exit 1; } ;;
  esac
fi

if [ -n "$GOMEMLIMIT_IN" ]; then
  # The runtime accepts a byte count with an optional B/KiB/MiB/GiB/TiB suffix
  # and nothing else. "4gb", "4G" and "4 GiB" are all ignored at startup.
  case "$GOMEMLIMIT_IN" in
    *[0-9]|*[0-9]B|*[0-9]KiB|*[0-9]MiB|*[0-9]GiB|*[0-9]TiB) ;;
    *) echo "CONDUIT_GOMEMLIMIT must be a byte count with an optional B/KiB/MiB/GiB/TiB suffix (got '$GOMEMLIMIT_IN'); the Go runtime would ignore it and leave the limit off" >&2; exit 1 ;;
  esac
  # A suffix alone, or a leading sign, is not a byte count.
  digits=${GOMEMLIMIT_IN%%[!0-9]*}
  [ -n "$digits" ] || { echo "CONDUIT_GOMEMLIMIT must start with a digit (got '$GOMEMLIMIT_IN')" >&2; exit 1; }
fi

assignments() {
  local out=""
  [ -z "$GOGC_IN" ] || out="$out GOGC=$GOGC_IN"
  [ -z "$GOMEMLIMIT_IN" ] || out="$out GOMEMLIMIT=$GOMEMLIMIT_IN"
  printf '%s' "${out# }"
}

provenance() {
  local a
  a=$(assignments)
  if [ -z "$a" ]; then
    # Deliberately NOT "GC tuning off": nothing was set, which is a different
    # statement from a value that happens to equal the default.
    echo "conduit_go_env <none: GOGC and GOMEMLIMIT are not set in the Conduit containers, the shipped default>"
  else
    echo "conduit_go_env TUNED ($a on every Conduit container)"
  fi
}

case "${1:-}" in
  assignments) assignments ;;
  provenance)  provenance ;;
  *) echo "usage: go-env.sh assignments|provenance" >&2; exit 2 ;;
esac
