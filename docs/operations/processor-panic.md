# Processor panic (`processor.panic`)

A processor panicked and Conduit recovered. The panic is a bug in the processor, not in your record or your pipeline
configuration (#3474). Before this change a panic in a built-in processor ended the whole Conduit process, and every
pipeline in it with it.

## The pipeline went Degraded with `processor.panic`

### Symptom

The pipeline status error and the log carry the code `processor.panic` and a message like:

```text
processor "my-pipeline:enrich" panicked during process: runtime error: index out of range [3] with length 3
```

The error log line is `processor panicked, recovered at the processor node boundary`, with `processor_id`, `phase`
(`open`, `process` or `teardown`), `panic` and `code`.

### Diagnosis

1. Find the processor from `processor_id` in the log line.
2. The stack trace is in the debug log, line `processor panic stack`. Run Conduit with `--log.level=debug` (or
   `CONDUIT_LOG_LEVEL=debug`) and reproduce to get it.
3. `phase=process`: the processor panicked on the records of one call. The records were nacked with this error, so the
   DLQ policy applied. With a DLQ that accepts nacks (window size and threshold above zero, and not exceeded) they are
   in the DLQ and acked at the source. With the default DLQ (threshold 0) nothing was acked and the records replay.
   Under the default DLQ the panic is fatal at once on both engines: `processor.panic` is on the closed list of
   engine-owned codes that degrade the pipeline instead of sending it through `Recovering` (#2997). The list is
   `processor.panic` only, in `pkg/lifecycle/enginefatal`. Every other code, including
   `processor.avro_encode.registry_unavailable` and `schema.avro.limit_exceeded`, keeps today's behaviour.
   On arch v2 a batch call cannot say which record panicked, so every record of that call is nacked.
4. `phase=open`: the pipeline did not start; no record was read.
5. The pipeline then stops (`Degraded`), because a processor that panicked has unknown state and Conduit does not call
   it again. No record was acked without being processed.

### Remediation

1. Inspect the DLQ for the records of the failing call, if the DLQ accepted them, and find the one that triggers the
   panic. They keep their full content.
2. Report the bug to the processor's maintainers with the processor configuration and the failing record.
3. Work around it until it is fixed: filter the record out with a processor condition, change the processor
   configuration, or replace the processor.
4. Restart the pipeline. It gets a fresh processor. If the DLQ did not take the records, the same record is read again
   and the processor panics again.

### Notes

- Standalone (WASM) processors that panic or trap are not affected: the guest module stops and the pipeline gets
  `plugin not running` for the call.
- A panic with record content in its value shows that content in the error and the log. Processors should not do that.
