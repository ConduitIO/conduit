# Arch-v2: a destination that withholds acknowledgements

On the preview pipeline engine (`--preview.pipeline-arch-v2`) the engine writes to a destination ahead of that
destination's acknowledgements, so a connector that holds records and acknowledges only when it has seen enough of
them can make progress. The number of records written and not yet acknowledged is bounded. This page covers the one
failure that bound can produce. The default engine is not affected.

## How the write-ahead is bounded

For a pipeline with one destination the engine sends records without waiting for the acknowledgements of earlier
ones, up to `4 x B` records written and not yet acknowledged, where `B` is the destination's batch size: the resolved
`sdk.batch.size`, or 3000 when the destination does not batch or only `sdk.batch.delay` is set. That is 12,000
records for a destination the engine does not batch. When the bound is reached the engine stops sending and reading
from the source until the destination acknowledges something.

Source records are acknowledged upstream only after the destination acknowledges them, and in source order, exactly as
before. The write-ahead changes how many records may be in flight, not what is acknowledged.

The bound is not a configuration key. It is the in-flight limit the engine already used for read-ahead.

## The pipeline fails with `pipeline.destination_withheld_acks`

### Symptom

The pipeline stops with the error code `pipeline.destination_withheld_acks`, and the message names the destination:

```text
destination <id> has <n> records written and not acknowledged (the engine writes ahead of acks up to <limit>)
and sent no acknowledgement for 1m0s
```

The pipeline then follows its normal recovery policy: it restarts with backoff and, if it keeps failing, degrades. Each
restart replays the records that were not acknowledged.

### Diagnosis

The destination holds acknowledgements until it has more records than the engine will send ahead of them, and nothing
else releases them. The engine cannot send a flush request, so it cannot ask the destination to flush.

1. Check the destination connector's settings for its own batching: `sdk.batch.size`, `sdk.batch.delay`, or the
   connector's equivalent (a bulk size, a flush interval, a commit interval). A size larger than the bound in the message
   is the usual cause; a flush interval of minutes behind a source that stops producing is the other.
2. Check the destination's logs for the point at which it would have flushed.
3. A slow destination is not this error. The engine fails only when the bound is reached and no acknowledgement
   arrives for one minute. A destination that acknowledges anything inside that minute resets the clock.

No record is lost. The unacknowledged records were never acknowledged upstream, so the source replays them on restart.
The destination may have written them already: expect duplicates for up to the bound's worth of records, as after any
crash (at-least-once).

### Remediation

Lower the destination's batch size or flush interval so it acknowledges before the bound, then restart the pipeline.
A destination that holds N records before it acknowledges runs on arch-v2 when N is at most the bound in the message.

If the destination must hold more records than the bound, it cannot run on arch-v2 as it is configured. Do not work
around it by raising the stall time: it is a fixed engine constant (one minute), not a setting.

### Pipelines with more than one destination, and the dead-letter queue

These do not write ahead: the engine writes a chunk and waits for its acknowledgements. They fail with the same
error code when a wait sees no acknowledgement for one minute, and the message then has no write-ahead bound. The
remediation is the same: make the destination acknowledge within a minute. A destination that batches inside its
plugin with a flush interval above one minute cannot run in a multi-destination pipeline.
