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
# Arm names: ackbytes-[kafka-|pg-]<arm>-<N>t[-aa]. The file shape (no prefix) and the
# Kafka shape run the same pipelines as conduit-<N>t and conduit-kafka-<N>t. The
# Postgres-destination shape (`pg-`) runs pipelines/conduit-pg.yml, the conduit-pg
# arm (builtin:postgres source -> builtin:postgres destination, one pipeline per
# table), at one table only: see "Postgres destination (#2990)" below.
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
# Postgres destination (#2990, the concurrent destination acks of #3498). The
# concurrent-ack and write-ahead change is a destination change, so the gate for
# it needs a real Postgres destination as well as the file and Kafka ones. Only
# the one-table shape exists for it: pipelines/conduit-pg.yml opens one source per
# table, so 50 tables would be 50 pipelines, each with its own slot decoding the
# whole WAL, and that measures the source. It has the same two gated arms, at one
# table, and the same -aa twin on the control:
#
#   arm      tables build    gauges must read
#   pg-a     1      control  (exempt, rule 4)
#   pg-b     1      impl     128 MiB, flush on
#
# The control may carry the byte cap (it does when the merge base is after #3471,
# as #3498's is). It is exempt all the same: the gauge check exists to prove the
# implementation arm runs the build it names, and the A/A twin shows the control
# is its own noise.
#
# Arm G (two pipelines in one process) is not here; see README.md, "Byte-cap
# arms", for why.

# The implementation's default cap, DefaultSourceAckBacklogBytes in #3471. Arms
# b, d and f request it. If the default changes after arms D and E, change it here
# and the gauge check will hold the harness to the new value.
ACKBYTES_DEFAULT_CAP=$((128 << 20))

# The offered load the design defines arm A at (60,000 records/s). Below the
# arms' capacity, B equals A by construction and the gate would call that a
# pass, so every byte-cap arm refuses any other LOADER_RATE, and
# scripts/ackbytes-gate.py refuses a run whose environment.txt records another.
ACKBYTES_LOADER_RATE=60000

# ackbytes_spec ARM — prints "<image> <build> <patch> <cap> <flush>" ('-' for none)
# for a byte-cap arm; returns 1 for any other name, including a real arm letter
# at a table count or -aa suffix the design does not run.
ackbytes_spec() {
  local arm=$1 shape letter n aa
  [[ $arm =~ ^ackbytes-(kafka-|pg-)?([a-z0-9]+)-([0-9]+)t(-aa)?$ ]] || return 1
  shape=${BASH_REMATCH[1]} letter=${BASH_REMATCH[2]} n=${BASH_REMATCH[3]} aa=${BASH_REMATCH[4]}
  if [ "$shape" = pg- ]; then
    # The Postgres shape runs only the gated pair at one table.
    case "$letter:$n:$aa" in
      a:1:|a:1:-aa) echo "ackbytes-$letter control - - -" ;;
      b:1:)         echo "ackbytes-$letter impl - $ACKBYTES_DEFAULT_CAP 1" ;;
      *) return 1 ;;
    esac
    return
  fi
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
# Reads ACKBYTES_CONTROL_REF, ACKBYTES_IMPL_REF, CONDUIT_ENGINE, LOADER_RATE and
# TABLES, so run-aws.sh can refuse all of it before it provisions anything.
ackbytes_check() {
  local here arm spec build patch bad=0
  here=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
  for arm in "$@"; do
    [[ $arm == ackbytes-* ]] || continue
    if ! spec=$(ackbytes_spec "$arm"); then
      echo "$arm is not a byte-cap arm; see scripts/ackbytes-arms.sh for the list" >&2
      bad=1; continue
    fi
    read -r _ build patch _ <<<"$spec"
    [[ $arm =~ -([0-9]+)t(-aa)?$ ]]
    if [ "${BASH_REMATCH[1]}" != "${TABLES:-1}" ]; then
      echo "$arm captures ${BASH_REMATCH[1]} tables, but TABLES=${TABLES:-1}; set TABLES=${BASH_REMATCH[1]}" >&2
      bad=1
    fi
    if [ "${LOADER_RATE:-}" != "$ACKBYTES_LOADER_RATE" ]; then
      echo "$arm is defined at LOADER_RATE=$ACKBYTES_LOADER_RATE offered (got '${LOADER_RATE:-<unset>}')" >&2
      bad=1
    fi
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

# ackbytes_connector_pair REPO CONTROL_REF IMPL_REF — returns 1, with the reason
# on stderr, when the two refs pin different conduit-connector-postgres versions
# in REPO's go.mod, or either pins none. The arms must differ only by the byte
# bound; the design's original control 78fbaf7f (v0.24.0) and #3471 (v0.24.1)
# would have measured the connector bump as well. run.sh calls this before it
# builds anything; scripts/test-ackbytes.sh tests it.
ackbytes_pg_version() { # repo ref
  git -C "$1" show "$2:go.mod" 2>/dev/null |
    awk '$1=="github.com/conduitio/conduit-connector-postgres"{print $2}'
}
ackbytes_connector_pair() {
  local ctl impl
  ctl=$(ackbytes_pg_version "$1" "$2")
  impl=$(ackbytes_pg_version "$1" "$3")
  if [ -z "$ctl" ] || [ "$ctl" != "$impl" ]; then
    echo "ACKBYTES_CONTROL_REF pins conduit-connector-postgres '${ctl:-?}' and ACKBYTES_IMPL_REF pins '${impl:-?}';" >&2
    echo "the arms would measure the connector change too. Use the implementation's merge base as the control." >&2
    return 1
  fi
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
    connector-pair)
      ackbytes_connector_pair "${1:-}" "${2:-}" "${3:-}"
      ;;
    *)
      echo "usage: $0 spec ARM | check ARM... | connector-pair REPO CONTROL_REF IMPL_REF" >&2
      exit 1
      ;;
  esac
fi
