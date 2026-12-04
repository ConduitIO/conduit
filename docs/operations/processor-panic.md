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
   `processor.panic` and `processor.timeout` (a standalone processor terminated at its process timeout), in
   `pkg/lifecycle/enginefatal`. Every other code, including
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
4. Restart the pipeline. It gets a fresh processor (unless the stop logged `processor.teardown_timeout`: then see the
   next section and restart Conduit). If the DLQ did not take the records, the same record is read again
   and the processor panics again.

## Shutdown logs `processor.teardown_timeout`, or start fails with `processor.teardown_abandoned`

### Symptom

Stopping the pipeline logs `processor did not return in time, abandoning the call and continuing teardown` with the
code `processor.teardown_timeout`, `processor_id` and `duration`. On a requested stop the pipeline ends `Stopped`
with this error kept in its status; a pipeline that was already failing ends `Degraded`. Usually a `processor.panic`
for the same processor came first (#3479).

After a timeout on a stop, starting the pipeline or updating or deleting the processor fails with the code
`processor.teardown_abandoned`, naming the processor. (Before it, the same refusal was the uncoded
`processor already running`.) After a timeout on the old processor of a live reconfigure, only a further live
reconfigure of that processor fails with this code; the pipeline keeps running and can be stopped, restarted, updated
and deleted as usual.

### Diagnosis

A processor that panics while holding a lock (or another resource) that its own `Teardown` needs can never finish
`Teardown`. Conduit gives `Teardown` 10 seconds (less if the stop deadline is nearer), then abandons the call and
tears down the rest of the pipeline, so the source still checkpoints and the destination and DLQ still close. The
abandoned `Teardown` goroutine cannot be stopped: it stays blocked until the Conduit process exits.

When the timeout happens on a stop, Conduit then refuses to start, update or delete that processor, on purpose: a restart
would run a second plugin instance beside the stuck one. The refusal lasts until the stuck `Teardown` returns, which it
normally never does.

When it happens on the old processor of a live reconfigure, the pipeline keeps running with the new processor and
Conduit refuses further live reconfigures of that processor. The instance is not reserved: after a normal stop the
pipeline can be restarted while the old `Teardown` is still stuck, and a processor that hangs again leaks one more
goroutine each time. Restart Conduit to release them.

### Remediation

1. Restart the Conduit process. After a stop timeout, restarting the pipeline or fixing the configuration does not
   help: the processor stays reserved by the stuck `Teardown` for the life of the process. After a reconfigure
   timeout, restarting the pipeline works (it builds a new node and clears the reconfigure refusal), but the stuck
   `Teardown` goroutine stays until the Conduit process restarts.
2. Fix or replace the processor first, as for `processor.panic` above, or it gets stuck again.
3. No records are lost: what was not acked replays on restart, as for `processor.panic`.

## Notes

- Panics in goroutines that a processor starts itself are not recovered. Conduit only recovers panics on its own
  call path (`Open`, `Process`, `Teardown`). A panic in a goroutine the processor spawned unwinds that goroutine and
  ends the whole Conduit process, with every pipeline in it. Processors that start goroutines must recover in them.
- Standalone (WASM) processors that panic or trap are not affected: the guest module stops and the pipeline gets
  `plugin not running` for the call.
- A panic with record content in its value shows that content in the error and the log. Processors should not do that.
