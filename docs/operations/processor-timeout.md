# Processor timeout (`processor.timeout`)

A standalone (WASM) processor did not finish a `Process` call within its time limit, and Conduit gave up on it
(#2998).
Before this change a guest that hung or looped inside `Process` stalled its pipeline node for as long as the pipeline
ran, and a guest in a CPU loop kept a core until Conduit exited (#3001).

## The pipeline went Degraded with `processor.timeout`

### Symptom

The pipeline status error and the log carry the code `processor.timeout` and a message like:

```text
standalone processor "my-pipeline:embed" did not finish Process within 5m0s (100 record(s)); the guest was terminated
```

The error log line is `processor did not finish Process in time, guest terminated`, with `code`, `timeout`,
`records` and `guest_stopped`.

### Diagnosis

1. Find the processor from the message and the `processor_id` in the log line.
2. Decide whether the guest is hung or only slow. Run the same batch against the processor with a larger limit
   (below).
   A processor that makes network calls (embeddings, lookups) can legitimately take minutes on a large batch. A
   processor that never answers is a bug in the guest.
3. The records of the call were nacked with this error, so the DLQ policy applied. With a DLQ that accepts nacks
   (window
   size and threshold above zero, and not exceeded) they are in the DLQ and acked at the source. With the default DLQ
   (threshold 0) nothing was acked and the records replay. On arch v2 a batch call cannot say which record hung, so
   every record of that call is nacked.
4. The pipeline then stops (`Degraded`), because a guest that did not answer has unknown state and Conduit does not
   call
   that processor again. No record was acked without being processed.
5. `guest_stopped=false` means the guest was blocked in a host call that Conduit could not interrupt. It is released
   when
   that call returns, and uses no CPU meanwhile.

### Remediation

1. If the processor is only slow, raise the limit in the processor settings and restart the pipeline:

   ```yaml
   processors:
     - id: embed
       plugin: standalone:my-embedder
       settings:
         sdk.process.timeout: 15m
   ```

   `sdk.process.timeout` is a Go duration greater than zero. The default is 5 minutes. It is read by Conduit and is
   not
   sent to the processor. A zero, negative or unparsable value stops the pipeline from starting with the code
   `processor.invalid_process_timeout`. There is no way to turn the limit off.
2. If the processor hangs, inspect the DLQ for the records of the failing call, if the DLQ accepted them, and find the
   one
   that triggers it. They keep their full content.
3. Report the bug to the processor's maintainers with the processor configuration and the failing record, or work
   around
   it: filter the record out with a processor condition, change the processor configuration, or replace the processor.
4. Restart the pipeline. It gets a fresh processor and a fresh guest. If the DLQ did not take the records, the same
   record is read again and the guest hangs again.

### Notes

- Only `Process` is bounded by this setting. A guest that hangs in `Open` blocks the pipeline start; a guest that
  hangs in
  `Teardown` is bounded by the engine's teardown limits.
- The pipeline stopping while a call is in flight is not a timeout and does not carry this code. Conduit stops the
  guest as part of shutdown.
- Guest code now runs on a wazero runtime built with close-on-context-done, which is what lets Conduit terminate a
  guest in a CPU loop. It makes guest code slower (see `docs/design-documents/20261202-wasm-process-timeout.md` for
  the
  measurement).
