#!/bin/sh
# Checks a Conduit /metrics scrape against the byte-cap arm it was built for:
# the fail-closed gauge check of the byte-cap benchmark arms (#3446,
# docs/design-documents/20261130-bounded-source-ack-backlog.md, "Benchmark plan
# and gate", rules 1-4).
#
#   ackbytes-gauge-check.sh CAP_BYTES FLUSH_ON_WAIT SOURCES MODE < metrics.txt
#
#   CAP_BYTES      the byte cap the arm requested (134217728 for 128 MiB)
#   FLUSH_ON_WAIT  1 or 0, the flush-on-wait mode the arm requested
#   SOURCES        how many sources the arm's pipelines open
#   MODE           poll | final. In poll mode a scrape that does not yet carry
#                  a series for every source exits 2 (try again: the gauges are
#                  set when each source opens). In final mode the same scrape is
#                  a missing series and fails.
#
# Reads the Prometheus text exposition on stdin and applies, per series:
#   conduit_source_ack_backlog_bytes_cap{component_id=...}
#   conduit_source_ack_flush_on_wait{component_id=...}
#
# Rule 1: a missing series, more than one distinct value, or any source whose
#   series differs from what the arm requested fails the arm. "Missing" covers a
#   source with one gauge and not the other.
# Rule 2: the log level is irrelevant; only the gauges are read.
# Rule 3 is the engine's: both gauges are set from the accessors admitAck reads,
#   so a patch that changes one and not the other shows here as a mismatch.
# Rule 4: the `main` controls (arms A and C) have no such series and are exempt.
#   This script is not called for them (bench.yml lists only the implementation
#   arms on the hook that calls it); do not call it with relaxed arguments to
#   make a control pass.
#
# Prints exactly one ACKBYTES_GAUGE_VERDICT=<pass|fail|incomplete> line, which
# run.sh reads out of benchi.log. The token is printed only by this script, never
# spelled out in bench.yml, because benchi logs each hook's command text too.
#
# Exit: 0 pass, 1 fail, 2 incomplete (poll mode only). Usage errors exit 1: an
# arm whose expected values did not reach the container must fail, not pass.
#
# POSIX sh and awk only: it runs inside the Conduit image (alpine, busybox).
# scripts/test-ackbytes.sh covers every branch.

want_cap=${1:-}
want_flush=${2:-}
want_n=${3:-}
mode=${4:-}

usage_fail() {
  echo "ACKBYTES_GAUGE_VERDICT=fail usage: $*"
  exit 1
}
case "$want_cap" in ''|*[!0-9]*) usage_fail "CAP_BYTES '$want_cap' is not a positive integer" ;; esac
[ "$want_cap" -gt 0 ] || usage_fail "CAP_BYTES must be positive"
case "$want_flush" in 0|1) ;; *) usage_fail "FLUSH_ON_WAIT '$want_flush' must be 0 or 1" ;; esac
case "$want_n" in ''|*[!0-9]*) usage_fail "SOURCES '$want_n' is not a positive integer" ;; esac
[ "$want_n" -gt 0 ] || usage_fail "SOURCES must be positive"
case "$mode" in poll|final) ;; *) usage_fail "MODE '$mode' must be poll or final" ;; esac

awk -v want_cap="$want_cap" -v want_flush="$want_flush" -v want_n="$want_n" -v mode="$mode" '
# component_id label of a sample line, "" when the series has no such label.
function cid(line,   s) {
  if (match(line, /component_id="[^"]*"/) == 0) return ""
  s = substr(line, RSTART + 14, RLENGTH - 15)
  return s
}
# The sample value: the first field after the label set (or the name).
function val(line,   s) {
  s = line
  sub(/^[^ {]*(\{[^}]*\})?[ \t]+/, "", s)
  split(s, f, /[ \t]+/)
  return f[1]
}
/^conduit_source_ack_backlog_bytes_cap[{ ]/ {
  id = cid($0); ncap++; capv[id] = val($0); ids[id] = 1; next
}
/^conduit_source_ack_flush_on_wait[{ ]/ {
  id = cid($0); nflush++; flushv[id] = val($0); ids[id] = 1; next
}
END {
  nids = 0
  for (id in ids) nids++
  # Every source must carry both gauges.
  missing = ""
  for (id in ids) {
    if (!(id in capv))   missing = missing " " id ":conduit_source_ack_backlog_bytes_cap"
    if (!(id in flushv)) missing = missing " " id ":conduit_source_ack_flush_on_wait"
  }
  if (nids > want_n + 0) {
    printf "ACKBYTES_GAUGE_VERDICT=fail %d sources expose the gauges, the arm opens %d\n", nids, want_n
    exit 1
  }
  if (nids < want_n + 0 || missing != "") {
    if (mode == "poll") {
      printf "ACKBYTES_GAUGE_VERDICT=incomplete %d of %d sources;%s\n", nids, want_n, (missing == "" ? "" : " missing" missing)
      exit 2
    }
    printf "ACKBYTES_GAUGE_VERDICT=fail missing series: %d of %d sources expose the gauges;%s\n", nids, want_n, (missing == "" ? "" : " missing" missing)
    exit 1
  }
  dcap = 0; dflush = 0; bad = ""
  for (id in ids) {
    c = capv[id] + 0; fl = flushv[id] + 0
    if (!(c in seencap))   { seencap[c] = 1; dcap++ }
    if (!(fl in seenflush)) { seenflush[fl] = 1; dflush++ }
    if (c != want_cap + 0)   bad = bad sprintf(" %s cap=%s want %s;", id, capv[id], want_cap)
    if (fl != want_flush + 0) bad = bad sprintf(" %s flush_on_wait=%s want %s;", id, flushv[id], want_flush)
  }
  if (dcap > 1 || dflush > 1) {
    printf "ACKBYTES_GAUGE_VERDICT=fail more than one distinct value (cap %d, flush_on_wait %d):%s\n", dcap, dflush, bad
    exit 1
  }
  if (bad != "") {
    printf "ACKBYTES_GAUGE_VERDICT=fail mismatch:%s\n", bad
    exit 1
  }
  printf "ACKBYTES_GAUGE_VERDICT=pass sources=%d cap=%s flush_on_wait=%s\n", nids, want_cap, want_flush
  exit 0
}
'
