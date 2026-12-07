#!/bin/sh
# Ground truth for the file-sink arms: the number of complete lines in the sink
# files at ONE instant. bench.yml runs it in the counter container (busybox),
# mounted at /bench/sink-count.sh.
#
#   sink-count.sh any DIR                 exit 0 when a non-empty out*.txt exists
#   sink-count.sh snapshot DIR SNAPFILE   record each out*.txt's size, now
#   sink-count.sh count SNAPFILE          print the complete lines inside those sizes
#
# WHY A SNAPSHOT. The count used to be `cat /sink/out*.txt | wc -l` while the
# destination kept writing. cat reads a growing file until it finds EOF, so the
# count chased the writer: it returned only once the reader overtook it, and
# reported the lines present at THAT moment. At 20,000 records/s the reader won
# within seconds. At 60,000 records/s across 50 tables the sink grew faster than
# busybox could read it, so the pre-test count never returned: on 2026-12-03
# (results-aws/20261203T033819-ackbytes-50t, r1-ackbytes-a-50t) it read for
# twelve minutes while the loader kept writing, the sink and Postgres filled the
# 200 GB root volume, Postgres crashed on ENOSPC, and every file-shape round was
# NA. A count bounded by sizes taken at one instant does a fixed amount of work
# however fast the sink grows.
#
# WHY SNAPSHOT AND COUNT ARE SEPARATE. The rate's window comes from mark-before
# and mark-after (Postgres clock, plus the source counters for the lag). The
# snapshot runs immediately before the mark and the count immediately after it,
# so the line count is the one at the marked instant to within one `docker
# exec`, however long the counting takes. A single count-then-mark hook would
# date a count taken at the start of a long read with the time at its end.
#
# FAIL CLOSED. This is a published number's instrument. `count` prints nothing
# and exits 1 when the snapshot is missing, unreadable, or names a file that no
# longer holds the bytes the snapshot saw (truncated, replaced, deleted): run.sh's
# getv then finds no ROWS_* value and the round is NA, never a plausible smaller
# number. A partial last line inside the snapshot is not counted: it has no
# newline yet, so it is not a delivered record.
set -u

die() { echo "SINK_GROUND_TRUTH_REFUSED: $*" >&2; exit 1; }

# size FILE: its length in bytes without reading it. `ls -ln` field 5 is the
# same on busybox, GNU and BSD; busybox `wc -c` would read the whole file.
# shellcheck disable=SC2012 # one named file, and busybox has no stat -c in every build
size() { ls -ln "$1" 2>/dev/null | awk 'NR==1 {print $5}'; }

case "${1:-}" in
any)
  for f in "$2"/out*.txt; do
    [ -f "$f" ] || continue
    s=$(size "$f")
    [ "${s:-0}" -gt 0 ] && exit 0
  done
  exit 1
  ;;
snapshot)
  [ $# -eq 3 ] || die "usage: snapshot DIR SNAPFILE"
  tmp="$3.tmp"
  : > "$tmp" || die "cannot write $tmp"
  for f in "$2"/out*.txt; do
    [ -f "$f" ] || continue
    s=$(size "$f")
    [ -n "$s" ] || die "cannot stat $f"
    printf '%s %s\n' "$s" "$f" >> "$tmp" || die "cannot write $tmp"
  done
  # Written then renamed, so `count` never reads a half-written snapshot.
  mv "$tmp" "$3" || die "cannot write $3"
  ;;
count)
  [ $# -eq 2 ] || die "usage: count SNAPFILE"
  [ -f "$2" ] || die "no snapshot at $2 (the snapshot hook did not run or failed)"
  total=0
  while read -r want f; do
    [ -n "$want" ] || continue
    # One read of exactly the snapshotted bytes: wc -lc gives the lines and the
    # bytes it actually got, so a file that shrank shows as got < want.
    # shellcheck disable=SC2046 # split wc's two numbers into $1 and $2
    set -- $(head -c "$want" "$f" 2>/dev/null | wc -lc)
    lines=${1:-}; got=${2:-}
    [ -n "$lines" ] && [ "$got" = "$want" ] ||
      die "$f held $want bytes at the snapshot, read ${got:-nothing} now"
    total=$((total + lines))
  done < "$2"
  echo "$total"
  ;;
*)
  die "usage: sink-count.sh any DIR | snapshot DIR SNAPFILE | count SNAPFILE"
  ;;
esac
