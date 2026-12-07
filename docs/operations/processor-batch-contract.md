# Processor batch contract (`processor.batch_contract_violation`, `processor.batch_failed`)

A processor with the batch surface (`sdk.BatchProcessor`, `ProcessBatch`) processes many records in one call and answers
with exactly one outcome per record, in input order. Conduit checks that contract on every call. Design:
[`20261016-processor-batch-api`](../design-documents/20261016-processor-batch-api.md).

## The pipeline went Degraded with `processor.batch_contract_violation`

### Symptom

The pipeline status error, the DLQ record's nack metadata (if a DLQ took the records) and the log carry the code
`processor.batch_contract_violation` and a message like:

```text
processor "my-pipeline:embed" returned 7 result(s) from ProcessBatch for 8 record(s)
```

`from Process` instead of `from ProcessBatch` means a processor without the batch surface returned more results than it
was given records.

### Diagnosis

1. The processor returned a result with a different number of entries than the call had records. The result is
   positional (entry `i` answers record `i`), so Conduit uses none of it: every record of the call is nacked with this
   error, none continues and none is acked. A processor that wants to drop a record returns a filter record, and a
   processor that splits a record returns one multi-record entry; neither changes the number of entries.
2. This is a bug in the processor, the same for the same input on every replay, and its state is unknown after it.
   Conduit does not call it again: the code is on the closed engine-fatal list (`pkg/lifecycle/enginefatal`) and
   counts as unusable (`panicguard.Unusable`), exactly like `processor.panic`. Under the default DLQ (threshold 0) the
   pipeline degrades at once and nothing is acked, so the records replay. With a DLQ that accepts nacks the records of
   the call are in the DLQ with their full content, and are acked at the source.
3. When the processor is a built-in or a standalone one, check its version first; a custom processor's `ProcessBatch`
   should return `len(records)` entries on every path, including the empty batch and the error path.

### Remediation

1. Report the bug to the processor's maintainers with the processor configuration, the batch size and the input.
2. Until it is fixed, replace the processor, or work around it with a condition that keeps the triggering records away
   from it.
3. Restart the pipeline. It gets a fresh processor. If the DLQ did not take the records the same batch is read again.

## The pipeline cycles in `Recovering` with `processor.batch_failed`

### Symptom

The pipeline is `Recovering` (`cause: nack_no_progress` once a replay has made no progress), and the error and the log
carry `processor.batch_failed` with the processor's own error as the cause:

```text
processor "my-pipeline:embed" failed to process a batch of 8 record(s): embedding service unavailable
```

### Diagnosis

`ProcessBatch` returned an error instead of a result: the processor says the batch failed as a whole, not that a record
is bad. Conduit therefore does not nack any record of the batch, so none goes to the DLQ, and none is acked. On arch v2
the batch is replayed under the pipeline's error recovery. On the classic engine a batch is one record, and the error
is a nack of that record like any other processor error. The processor is not marked unusable, since the cause may be
transient.

The status error names the source and the position of the first record of the batch, and `conduit_pipeline_recoveries_total`
counts the replays.

A failure that does not clear (an embedding service that stays down, a processor bug that fails on every batch) keeps
the pipeline in `Recovering` until it clears. See the cause in the message.

### Remediation

1. Fix what the cause names (the service, the credentials, the configuration).
2. To stop a replay that cannot succeed, set `pipelines.error-recovery.max-same-record-retries` to 1 or more: past it
   the pipeline degrades with `pipeline.record_recovery_exhausted` and nothing is acked or dropped. Runbook
   [Pipeline cycling in Recovering](pipeline-recovering.md).
3. No records are lost: what was not acked replays.

## Notes

- A per-record error (an error record at one index) is not a batch failure. It nacks that record only, and the others
  of the batch continue.
- The SDK's schema-decode middleware reports a record it cannot decode as a whole-batch error from `ProcessBatch`, so
  on a processor with the batch surface one undecodable record replays its whole batch instead of reaching the DLQ. Use
  `sdk.schema.decode.payload.enabled: false` (and the key setting) on the processor if it does not need decoding, or
  filter such records out with a condition. A fix in the SDK is tracked separately.
- Standalone (WASM) processors with the batch surface are batched inside the guest: Conduit sends the whole batch in one
  `Process` command. A whole-batch failure inside the guest reaches the host as the error of that command, and the
  engine handles it as it handles any `Process` failure of a standalone processor.
- The `stateless` declaration in a processor's specification is read and carried by Conduit, and nothing acts on it
  yet: every processor stage still runs serially.
