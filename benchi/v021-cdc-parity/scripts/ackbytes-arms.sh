#!/usr/bin/env bash
# The byte-cap benchmark arms (#3446; design doc
# docs/design-documents/20261130-bounded-source-ack-backlog.md, "Benchmark plan
# and gate"), in one place: which build each arm runs, which patch it applies and
# what its gauges must read. run.sh sources this file; run-aws.sh calls `check`
# before it provisions anything; scripts/test-ackbytes.sh tests it.
#
#   ackbytes-arms.sh spec ARM      print "<image> <build> <patch> <cap> <flush>"
#   ackbytes-arms.sh check ARM...  refuse (exit 1, reasons on stderr) any byte-cap
#                                  arm that cannot run as the design specifies
#
# Arm names: ackbytes-[kafka-]<arm>-<N>t[-aa]. The file shape (no `kafka-`) and the
# Kafka shape run the same pipelines as conduit-<N>t and conduit-kafka-<N>t.
#
#   arm   tables build    patch            gauges must read     doc
#   a     50     control  none             (exempt, rule 4)     A
#   b     50     impl     none             128 MiB, flush on    B
#   c     200    control  none             (exempt, rule 4)     C
#   d     200    impl     none             128 MiB, flush on    D
#   e64   200    impl     patches/e64      64 MiB, flush on     E
#   e256  200    impl     patches/e256     256 MiB, flush on    E
#   e512  200    impl     patches/e512     512 MiB, flush on    E
#   f     200    impl     patches/f        128 MiB, flush off   F
#
# Only the controls have -aa twins: their spread is the A/A floor the gate in
# scripts/ackbytes-gate.py needs. 128 MiB has no patch (it is arm D), so a patch
# that failed to apply there could not be detected.
#
# control = ACKBYTES_CONTROL_REF, impl = ACKBYTES_IMPL_REF; both must be full
# 40-hex commit SHAs, so environment.txt names exactly what was built and the
# instance can fetch a commit that is on no branch (a PR head).
#
# Arm G (two pipelines in one process) is not here; see README.md, "Byte-cap
# arms", for why.

# The implementation's default cap, DefaultSourceAckBacklogBytes in #3471. Arms
# b, d and f request it. If the default changes after arms D and E, change it here
# and the gauge check will hold the harness to the new value.
ACKBYTES_DEFAULT_CAP=$((128 << 20))

# ackbytes_spec ARM — prints "<image> <build> <patch> <cap> <flush>" ('-' for none)
# for a byte-cap arm; returns 1 for any other name, including a real arm letter
# at a table count or -aa suffix the design does not run.
ackbytes_spec() {
  local arm=$1 letter n aa
  [[ $arm =~ ^ackbytes-(kafka-)?([a-z0-9]+)-([0-9]+)t(-aa)?$ ]] || return 1
  letter=${BASH_REMATCH[2]} n=${BASH_REMATCH[3]} aa=${BASH_REMATCH[4]}
  case "$letter:$n:$aa" in
    a:50:|a:50:-aa|c:200:|c:200:-aa) echo "ackbytes-$letter control - - -" ;;
    b:50:|d:200:) echo "ackbytes-$letter impl - $ACKBYTES_DEFAULT_CAP 1" ;;
    e64:200:)     echo "ackbytes-$letter impl e64 $((64 << 20)) 1" ;;
    e256:200:)    echo "ackbytes-$letter impl e256 $((256 << 20)) 1" ;;
    e512:200:)    echo "ackbytes-$letter impl e512 $((512 << 20)) 1" ;;
    f:200:)       echo "ackbytes-$letter impl f $ACKBYTES_DEFAULT_CAP 0" ;;
    *) return 1 ;;
  esac
}

# ackbytes_check ARM... — every reason a byte-cap arm in the list cannot run, on
# stderr; returns 1 if there is any. Arms that are not byte-cap arms are ignored.
# Reads ACKBYTES_CONTROL_REF, ACKBYTES_IMPL_REF and CONDUIT_ENGINE.
ackbytes_check() {
  local here arm spec image build patch cap flush bad=0
  here=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
  for arm in "$@"; do
    [[ $arm == ackbytes-* ]] || continue
    if ! spec=$(ackbytes_spec "$arm"); then
      echo "$arm is not a byte-cap arm; see scripts/ackbytes-arms.sh for the list" >&2
      bad=1; continue
    fi
    read -r image build patch cap flush <<<"$spec"
    local ref_var=ACKBYTES_CONTROL_REF
    [ "$build" = impl ] && ref_var=ACKBYTES_IMPL_REF
    if ! [[ ${!ref_var:-} =~ ^[0-9a-f]{40}$ ]]; then
      echo "$arm builds from $ref_var, which must be a full 40-hex commit SHA (got '${!ref_var:-}')" >&2
      bad=1
    fi
    if [ "$patch" != "-" ] && [ ! -f "$here/patches/$patch.patch" ]; then
      echo "$arm needs patches/$patch.patch, which does not exist" >&2
      bad=1
    fi
    if [ "${CONDUIT_ENGINE:-classic}" != "v2" ]; then
      echo "$arm is an arch-v2 arm (the design's benchmark plan); set CONDUIT_ENGINE=v2" >&2
      bad=1
    fi
  done
  return "$bad"
}

if [ "${BASH_SOURCE[0]}" = "$0" ]; then
  set -euo pipefail
  cmd=${1:-}
  shift || true
  case "$cmd" in
    spec)
      ackbytes_spec "${1:-}" || { echo "${1:-} is not a byte-cap arm" >&2; exit 1; }
      ;;
    check)
      ackbytes_check "$@"
      ;;
    *)
      echo "usage: $0 spec ARM | check ARM..." >&2
      exit 1
      ;;
  esac
fi
