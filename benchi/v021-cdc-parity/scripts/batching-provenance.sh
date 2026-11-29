#!/usr/bin/env bash
# batching-provenance.sh <CONDUIT_BATCH_SIZE> <CONDUIT_BATCH_DELAY>
#
# Prints the environment.txt lines that say whether destination batching was
# actually configured for a run. It exists as its own script, rather than as
# three lines inside run.sh, so there is something a test can call with a table
# of inputs — this is a provenance defect's regression test, and a provenance
# line nobody can test is how the defect happened.
#
# The defect: scripts/generate.sh emits NO sdk.batch.* settings when
# CONDUIT_BATCH_SIZE=default, so CONDUIT_BATCH_DELAY never reaches a pipeline.
# environment.txt printed `conduit_batch_delay 100ms` anyway, on every
# shipped-defaults run. A reader concludes a 100 ms batch delay was configured
# and that arch-v2's destination-batching path was exercised. It was not:
# funnel.batchingEnabled() is `sdk.batch.size > 1 || sdk.batch.delay > 0`, so
# with neither set the whole of destination_batch.go is off the path and the
# synchronous DestinationTask runs instead. Every published arch-v2 AWS result,
# including the capacity pass, ran that way.
#
# Exit 2 on a missing argument: a provenance line with an empty value is worse
# than no line, because it still reads as a measurement.
set -euo pipefail

if [ "$#" -ne 2 ]; then
  echo "usage: batching-provenance.sh <CONDUIT_BATCH_SIZE> <CONDUIT_BATCH_DELAY>" >&2
  exit 2
fi

size=$1
delay=$2

if [ -z "$size" ]; then
  echo "CONDUIT_BATCH_SIZE is empty; refusing to write a provenance line" >&2
  exit 2
fi

echo "conduit_batch_size $size"
if [ "$size" = "default" ]; then
  echo "conduit_batch_delay n/a (CONDUIT_BATCH_SIZE=default: no sdk.batch.* emitted, so the engine and SDK destination batching paths are both OFF)"
  echo "destination_batching off (shipped default)"
else
  if [ -z "$delay" ]; then
    echo "CONDUIT_BATCH_DELAY is empty with an explicit size; refusing to write a provenance line" >&2
    exit 2
  fi
  echo "conduit_batch_delay $delay"
  echo "destination_batching on (sdk.batch.size=$size sdk.batch.delay=$delay)"
fi
