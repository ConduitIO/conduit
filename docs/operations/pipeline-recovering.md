# Pipeline cycling in Recovering

A pipeline whose status alternates `running` and `recovering` and never ends in `degraded` (#2997). Conduit restarts a
run that ended with a non-fatal error, with backoff, and by default retries without limit. A record that is nacked on
every run, and that the dead-letter queue does not take, keeps the loop going for as long as nobody fixes it. Nothing is
lost while it does: the record is never acked, and the source position stays where it is.

Conduit counts these recoveries per source and reports the count. A bound that ends the loop is available and off by
default (see [Ending the loop](#ending-the-loop-max-same-record-retries)).

## Symptom

- `GET /v1/pipelines/{id}` shows `state.status: STATUS_RUNNING` and `STATUS_RECOVERING` alternating.
- The status error of a `recovering` pipeline reads, for example:

  ```text
  recovering after a failed run (cause: nack_no_progress): error writing record: record too large [source "pg-source" at position hash 9f2c41d07a1be3c5: 3 recoveries in a row with no new record acked]
  ```

- `conduit_pipeline_recoveries_total{pipeline_name="my-pipeline",cause="nack_no_progress"}` rises by one per restart.
- The log carries a warning per counted recovery with `connector_id`, `position_hash` and `no_progress_recoveries`.
  From the tenth no-progress recovery on, while the bound is off, a second warning says that the default will change.

## Diagnosis

1. Read the status error of the pipeline while it is `recovering`. It starts with the cause class and continues with
   the error that ended the last run (it is replaced at each restart).
   - `cause: nack_no_progress`: a record was nacked, the dead-letter queue did not take it, and the record's source
     acked no new record during the run. The bracket at the end names the source connector, a hash of the position
     of the refused record, and how many recoveries in a row ended this way for that source. The default dead-letter queue
     (window size 1, threshold 0) takes nothing, so the pipeline stops, restarts from its last acked position and reads
     the same record again. What causes a nack depends on the engine:
     - Destination write or ack errors: a nack on both engines, so a recovery.
     - Processor errors (a processor returns an error record): on the arch v2 engine
       (`--preview.pipeline-arch-v2`) a nack, so a recovery. On the classic engine a processor
       error the dead-letter queue does not take is fatal: the pipeline goes `degraded` and never recovers, so it
       does not appear here.
   - `cause: nack`: a record was nacked and not taken, but the run did make progress: its source acked at least one
     record that it had not acked before. This is not counted against the source. A pipeline with a record that fails
     only now and then, among records that go through, shows this.
   - A nack with no error attached (a processor returned an error record without an error) is not dropped: the error
     reads `record nacked without an error` with the code `pipeline.nack_without_reason`, the cause is a nack
     cause as above, and the record is read again. Find the processor that nacked and make it say why.
   - `cause: other`: any other error. Connection loss, a failed connector open or a node error. Read the error text
     and the `pipeline stopped` log line; the fix is on the connector or the system behind it. These recoveries are
     not counted against a source and do not reset its count.
2. Compare the label values of `conduit_pipeline_recoveries_total`. A `nack_no_progress` count that rises while
   `other` stays flat means one record, or a destination that rejects whatever arrives, is the cause. A mixed or
   `other`-only count points at an unstable connection.
3. The error text names the failing record's error (cut at 512 bytes) and a hash of its position, not the record. The
   hash is the same one the log lines carry (`position_hash`); the position itself is in the source connector's state
   (`GET /v1/connectors/{id}`), which is how to find the record. Positions are kept out of logs and statuses because
   they can carry record content. To see the record, give the pipeline a
   dead-letter queue that stores records (below) or run the destination with debug logging.

A destination that is down looks the same as a poison record: its writes fail, every record is nacked, and no ack
reaches the source. Conduit cannot tell them apart from the ack alone, so read the error text, which for an outage is
the destination's own (connection refused, read-only, quota exceeded).

## What counts as progress

The count is kept per source connector, in memory, for the life of the pipeline's recovery sequence.

- A **progress ack** is an end-to-end ack of a position that source has not acked before in this process: the source
  was acked after every destination handled the record, or after the dead-letter queue took it. It resets that source's
  count. A healthy source acking does not reset another source's count.
- A record the source **replays** (it resumes at or before its last acked position) is acked again, but it is not new,
  so it is not progress. Conduit remembers the last 1024 acked positions per source; a replay window longer than that
  counts as progress and the loop continues as it does without the bound.
- The saved position is not consulted, and neither is whether positions repeat.
- A manual start of the pipeline begins with an empty count.

## Ending the loop: `max-same-record-retries`

If an error-recovery setting is invalid, `conduit doctor --json` reports
`common.invalid_argument`, the first invalid setting's `configPath`, and a
suggested correction. The message lists every error-recovery setting that
failed validation.

`pipelines.error-recovery.max-same-record-retries` (flag `--pipelines.error-recovery.max-same-record-retries`) is the
number of no-progress recoveries of one source after which the pipeline degrades instead of recovering again.

- `-1` (the default): off. The pipeline keeps recovering, exactly as in earlier releases. The count, the status text,
  the warnings and the metric are active either way.
- `1` or more: the number of restarts allowed after a no-progress nack, as for `max-retries`. When a source's count
  passes that value (recovery N+1) the pipeline goes `degraded` with the code
  `pipeline.record_recovery_exhausted`. The error names the source connector, a hash of the last position, the limit
  and the last nack error. Nothing was acked or dropped: the position is unchanged, so after the cause is fixed and
  the pipeline is started again, the record is read again, with a fresh count.
- `0` and values below `-1` are refused at startup.

With the default backoff (1s, doubling, capped at 10 minutes), a limit of 10 allows ten restarts, as `max-retries`
does, and degrades the pipeline at the eleventh recovery: about 17 minutes of backoff (1+2+...+512 seconds) plus the
time of the runs.

**The default will change.** In a future release, two minor versions after the one that introduced this key at the
earliest, the default becomes `10`. A pipeline that has been looping on one record will then degrade by itself instead
of cycling, and one that rides out destination outages longer than the budget will need an operator after the outage.
To keep today's behaviour, set the key to `-1` explicitly; to opt in now, set it to the number you want. A value you set
is never changed.

## Remediation

1. Fix the cause the error names: the record's content or size, the destination's schema or limits, or the processor
   that fails on it.
2. To get past a record that cannot be fixed, configure a dead-letter queue with a window size and nack threshold above
   zero and a plugin that stores records. Nacked records are then written there, acked at the source, and the
   pipeline moves on, up to the threshold; beyond it the pipeline degrades with the original error.
3. To stop the loop now, stop the pipeline (`POST /v1/pipelines/{id}/stop`). The position is kept, so the record is
   read again after the next start.
4. To have Conduit end the loop, set `pipelines.error-recovery.max-same-record-retries` (above), so the pipeline
   degrades and alerts instead of cycling. For connection errors that are not nacks, bound the loop with
   `pipelines.error-recovery.max-retries`.

## Status text and metric: stability

The status error of a `recovering` pipeline has the form

```text
recovering after a failed run (cause: <cause>): <error>[ [source "<id>" at position hash <hash>: <n> recoveries in a row with no new record acked]]
```

`<cause>` is `nack_no_progress`, `nack` or `other`. The text up to the colon that follows the closing parenthesis, and
the set of `<cause>` values, are stable: values may be added, never renamed or removed, and clients may parse them.
Everything after that colon is free text and may change between releases; the bracket appears only for
`nack_no_progress`.

`conduit_pipeline_recoveries_total` is incremented once per recovery, with the same `cause`. Summed over `cause` it
equals the older `pipeline_recovering_count`, which counts the same events without the cause label. Prefer the
new metric; the old one stays for existing dashboards.

`nack_no_progress` refines the earlier `nack` cause: a nack in a run in which the source made no progress
used to be counted as `nack` and is now `nack_no_progress`. Alert on
`rate(conduit_pipeline_recoveries_total{cause=~"nack.*"}[15m]) > 0`, or on `cause="nack_no_progress"` alone for a
pipeline that should not poison-loop.
