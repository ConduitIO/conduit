# Pipeline cycling in Recovering

A pipeline whose status alternates `running` and `recovering` and never ends in `degraded` (#2997). Conduit restarts a
run that ended with a non-fatal error, with backoff, and by default retries without limit.

## Symptom

- `GET /v1/pipelines/{id}` shows `state.status: STATUS_RUNNING` and `STATUS_RECOVERING` alternating.
- The status error of a `recovering` pipeline reads, for example:

  ```text
  recovering after a failed run (cause: nack): error writing record: record too large
  ```

- `conduit_pipeline_recoveries_total{pipeline_name="my-pipeline",cause="nack"}` rises by one per restart.

## Diagnosis

1. Read the status error of the pipeline while it is `recovering`. It starts with the cause class and continues with
   the error that ended the last run (it is replaced at each restart).
   - `cause: nack`: a record was nacked and the dead-letter queue did not take it. The default dead-letter queue
     (window size 1, threshold 0) takes nothing, so the pipeline stops, restarts from its last acked position and
     reads the same record again. A record that fails every time keeps the loop going until someone fixes it. What
     causes a nack depends on the engine:
     - Destination write or ack errors: a nack on both engines, so `cause: nack` and a recovery.
     - Processor errors (a processor returns an error record): on the arch v2 engine
       (`--preview.pipeline-arch-v2`) a nack, so `cause: nack` and a recovery. On the classic engine a processor
       error the dead-letter queue does not take is fatal: the pipeline goes `degraded` and never recovers, so it
       does not appear here.
   - A nack with no error attached (a processor returned an error record without an error) is not dropped: the error
     reads `record nacked without an error` with the code `pipeline.nack_without_reason`, the cause is `nack`, and the
     record is read again. Find the processor that nacked and make it say why.
   - `cause: other`: any other error. Connection loss, a failed connector open or a node error. Read the error text
     and the `pipeline stopped` log line; the fix is on the connector or the system behind it.
2. Compare the two label values of `conduit_pipeline_recoveries_total`. A `nack` count that rises while `other` stays
   flat means one record, or a destination that rejects whatever arrives, is the cause. A mixed or `other`-only count
   points at an unstable connection.
3. The error text names the failing record's error, not the record. To see the record, give the pipeline a
   dead-letter queue that stores records (below) or run the destination with debug logging.

## Remediation

1. Fix the cause the error names: the record's content or size, the destination's schema or limits, or the processor
   that fails on it.
2. To get past a record that cannot be fixed, configure a dead-letter queue with a window size and nack threshold above
   zero and a plugin that stores records. Nacked records are then written there, acked at the source, and the
   pipeline moves on, up to the threshold; beyond it the pipeline degrades with the original error.
3. To stop the loop now, stop the pipeline (`POST /v1/pipelines/{id}/stop`). The position is kept, so the record is
   read again after the next start.
4. For connection errors, bound the loop with `pipelines.error-recovery.max-retries` so the pipeline degrades and
   alerts instead of cycling.

## Status text and metric: stability

The status error of a `recovering` pipeline has the form

```text
recovering after a failed run (cause: <cause>): <error>
```

`<cause>` is `nack` or `other`. The text up to the colon that follows the closing parenthesis, and the set of
`<cause>` values, are stable: values may be added, never renamed or removed, and clients may parse them. `<error>` is
free text (the error that ended the run, with the same content the `degraded` status error would carry) and may change
between releases.

`conduit_pipeline_recoveries_total` is incremented once per recovery, with the same `cause`. Summed over `cause` it
equals the older `pipeline_recovering_count`, which counts the same events without the cause label. Prefer the
new metric; the old one stays for existing dashboards.

Alert on `rate(conduit_pipeline_recoveries_total{cause="nack"}[15m]) > 0` for a pipeline that should not poison-loop.

This page describes visibility only. Conduit does not yet end a nack loop by itself.
