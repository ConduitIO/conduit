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
# shipped-defaults run, which reads as "a 100 ms batch delay was configured".
# It was not configured by the harness.
#
# What the effective value then is, is NOT "off": resolveDestinationBatching
# (pkg/lifecycle-poc/destination_batching.go:91) resolves each key from the
# pipeline settings FIRST and then from the connector spec's own default, so a
# destination whose spec defaults batching on gets it on with an empty pipeline
# config - and the engine neutralises the plugin's own batcher for those keys so
# the two layers cannot stack. Among the bundled connectors used by this
# harness, as of 2026-11-29: file 1000/100ms and s3 1000/1s default batching ON,
# while the postgres and kafka destinations declared none, so those arms ran the
# synchronous DestinationTask (confirmed by sdk.(*writeStrategySingle).Write at
# 16.11% cumulative in results-aws/arch-v2-diag-saturation-40k's cpu.pprof).
# conduit-connector-postgres#477 and conduit-connector-kafka#351 declare
# defaults for those two, so the per-connector answer MOVES with the connector
# version. That is why the line this script prints names the fallback rather
# than enumerating connectors: an enumeration in a provenance file is wrong the
# moment a connector ships a new default, and wrong provenance is what this
# script exists to stop.
#
# So this script reports what the HARNESS configured, and says explicitly that
# the effective value comes from the connector spec when the harness set
# nothing. It deliberately does not try to name the per-connector outcome: that
# needs each destination's spec, which only the running engine has.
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
  echo "conduit_batch_delay n/a (CONDUIT_BATCH_SIZE=default: the harness emits no sdk.batch.*, so this value was never applied)"
  echo "destination_batching harness-unset (each destination falls back to its own connector spec default; read the arm's connector version above and that connector.yaml to know what it was)"
else
  if [ -z "$delay" ]; then
    echo "CONDUIT_BATCH_DELAY is empty with an explicit size; refusing to write a provenance line" >&2
    exit 2
  fi
  echo "conduit_batch_delay $delay"
  echo "destination_batching harness-set (sdk.batch.size=$size sdk.batch.delay=$delay on every Conduit source and destination)"
fi
