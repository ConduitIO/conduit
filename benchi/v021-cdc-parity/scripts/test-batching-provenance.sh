#!/usr/bin/env bash
# Regression test for the provenance defect that made every published arch-v2
# AWS result look like it exercised destination batching.
#
# environment.txt printed `conduit_batch_delay 100ms` whenever CONDUIT_BATCH_DELAY
# had a value, including the shipped default where scripts/generate.sh emits no
# sdk.batch.* settings at all. The line said a delay was configured; it was
# never applied.
#
# The line must not claim the opposite either. With no sdk.batch.* in the
# pipeline, resolveDestinationBatching falls back to each connector spec's own
# default, so the effective setting is per-destination AND moves with the
# connector version. "harness-unset" plus a pointer to the connector spec is the
# only thing that stays true; an enumeration of connectors is wrong the moment
# one of them ships a new default.
#
# Usage: test-batching-provenance.sh   (exits non-zero on failure)
set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd)
script="$here/batching-provenance.sh"
root=$(cd "$here/.." && pwd)
fails=0

fail() {
  echo "FAIL: $1" >&2
  fails=$((fails + 1))
}

# want_line <description> <size> <delay> <grep -F pattern>
want_line() {
  local desc=$1 size=$2 delay=$3 pattern=$4 out
  if ! out=$(bash "$script" "$size" "$delay" 2>&1); then
    fail "$desc: script exited non-zero: $out"
    return
  fi
  if ! printf '%s\n' "$out" | grep -qF -- "$pattern"; then
    fail "$desc: output did not contain '$pattern'; got: $out"
  fi
}

# reject_line <description> <size> <delay> <grep -F pattern that must be absent>
reject_line() {
  local desc=$1 size=$2 delay=$3 pattern=$4 out
  out=$(bash "$script" "$size" "$delay" 2>&1)
  if printf '%s\n' "$out" | grep -qF -- "$pattern"; then
    fail "$desc: output contained '$pattern' and must not; got: $out"
  fi
}

# want_exit <description> <expected code> <args...>
want_exit() {
  local desc=$1 want=$2
  shift 2
  bash "$script" "$@" >/dev/null 2>&1
  local got=$?
  if [ "$got" -ne "$want" ]; then
    fail "$desc: expected exit $want, got $got"
  fi
}

# THE DEFECT. At the shipped default the delay must NOT be reported as a value.
reject_line "shipped default does not report a delay value" default 100ms "conduit_batch_delay 100ms"
want_line "shipped default marks the delay n/a" default 100ms "conduit_batch_delay n/a"
want_line "shipped default says the delay was never applied" default 100ms "never applied"
want_line "shipped default calls batching harness-unset" default 100ms "destination_batching harness-unset"
want_line "shipped default names the connector-spec fallback" default 100ms "connector spec default"

# It must not enumerate connectors: the per-connector answer moves with the
# connector version (conduit-connector-postgres#477 and
# conduit-connector-kafka#351 add defaults where there were none), and an
# enumeration baked into a provenance line is wrong the moment one of them ships.
reject_line "shipped default does not enumerate connectors" default 100ms "postgres and kafka do not"
reject_line "shipped default does not name per-connector values" default 100ms "s3 1000/1s"
want_line "shipped default still records the size" default 100ms "conduit_batch_size default"

# It must NOT claim batching was off: with no sdk.batch.* the file and s3
# destinations still batch from their own spec defaults. Claiming "off" is the
# error this wording replaced.
reject_line "shipped default does not claim batching was off" default 100ms "destination_batching off"
reject_line "shipped default does not claim both layers are off" default 100ms "both OFF"

# A tuned run must report both, and must say batching is on.
want_line "tuned run reports the size" 1000 100ms "conduit_batch_size 1000"
want_line "tuned run reports the delay" 1000 100ms "conduit_batch_delay 100ms"
want_line "tuned run says batching is harness-set" 1000 100ms "destination_batching harness-set (sdk.batch.size=1000 sdk.batch.delay=100ms"
reject_line "tuned run does not say harness-unset" 1000 100ms "harness-unset"

# A different delay must travel into the line rather than being hard-coded.
want_line "the delay is not hard-coded" 500 2s "sdk.batch.size=500 sdk.batch.delay=2s"

# size=1 is batching OFF by funnel.batchingEnabled (`> 1`), but generate.sh
# still emits sdk.batch.size: "1" plus the delay, and a non-zero delay turns
# the predicate back on. The script reports what was CONFIGURED; it does not
# re-derive the engine's predicate, because a second copy of that predicate
# here would be one more thing to drift. Pin the behaviour so the choice is
# deliberate rather than accidental.
want_line "an explicit size of 1 is reported as configured" 1 100ms "harness-set (sdk.batch.size=1 sdk.batch.delay=100ms"

# Refuse rather than emit an empty provenance value: a line with no value still
# reads as a measurement.
want_exit "an empty size is refused" 2 "" 100ms
want_exit "an empty delay with an explicit size is refused" 2 1000 ""
want_exit "a missing argument is refused" 2 default
want_exit "no arguments are refused" 2

# An empty delay at the shipped default is fine: it is never reported.
want_exit "an empty delay at the shipped default is accepted" 0 default ""

# run.sh must actually call this script, and must not have kept a bare echo of
# the delay. Without this, the seam could exist and be unused.
if ! grep -q 'batching-provenance.sh' "$root/run.sh"; then
  fail "run.sh does not call scripts/batching-provenance.sh"
fi
if grep -qE '^\s*echo "conduit_batch_delay \$CONDUIT_BATCH_DELAY"' "$root/run.sh"; then
  fail "run.sh still echoes conduit_batch_delay unconditionally"
fi

if [ "$fails" -ne 0 ]; then
  echo "$fails failure(s)" >&2
  exit 1
fi
echo "ok: environment.txt marks the delay never-applied and batching harness-unset at the shipped default (naming the connector-spec fallback rather than claiming batching was off), reports both values as harness-set on a tuned run, refuses an empty value, and run.sh uses the seam"
