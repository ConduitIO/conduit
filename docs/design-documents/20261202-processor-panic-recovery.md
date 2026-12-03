# Recovering a panicking processor at the node boundary

## Summary

A processor that panics is not recovered on either engine. The panic unwinds to the top of the engine goroutine and
ends the whole Conduit process (#3474). A record that triggers it deterministically crash-loops the process, with no
DLQ routing, no `Degraded` status and no code naming the processor. This change recovers at the processor node
boundary on both engines (`pkg/lifecycle/stream.ProcessorNode`, `pkg/lifecycle-poc/funnel.ProcessorTask`) through one
helper, `pkg/processor/panicguard`. A panic in `Process` nacks the records of the call with the stable code
`processor.panic`, so the configured DLQ policy applies, and then stops the pipeline (`Degraded`) because the
processor's state is unknown. A panic in `Open` or `Teardown` becomes an error of that phase. Tier 1 (record flow,
invariants 1, 3 and 7). Full design doc, not a waiver: it changes a public contract (a new error code) and the failure
behaviour of the data path.

## Context

Observed by running tests on `origin/main` (a panicking processor under each engine's own test harness):

| Path | Behaviour on `main` |
| --- | --- |
| Classic, `ProcessorNode.Run`, panic in `Process` | panic escapes `Run`; message stays `Open`, no nack |
| Classic, panic in `Open` or in `Teardown` | panic escapes `Run` (Teardown runs in a defer, so it also panics while unwinding) |
| Arch v2, `ProcessorTask.Do` / `Open` / `Close` | panic escapes each of them |
| Standalone (WASM) guest panic or trap in Configure, Open or Process | contained already: the guest module exits, the host returns `plugin.ErrPluginNotRunning` as an error record or error (`TestWASMProcessor_{Configure,Open,Process}_Panic`); the process survives |

So the gap is the in-process (built-in) processors and any Go code that runs under a node. WASM needs no change. A
panic in a host function called by a guest runs on the host side of the wazero call; it is not covered here and is not
reachable from the processors in this repo's tests.

Existing behaviour on the touched path:

- Classic: `ProcessorNode.Run` already nacks and then returns `FatalError` for an unknown record type and for a
  fan-out result. A processor-side nack with the default DLQ (threshold 0) returns `FatalError`, so the pipeline ends
  `Degraded` (#2997 lists this as the unaffected case). The recovered panic uses the same shape.
- Arch v2: `ProcessorTask.Do` marks batch records `RecordFlagNack`; `Worker.doTaskAttempt` sends nacked sub-batches to
  `Worker.Nack`, which routes them through `DLQ.Nack`. With the default DLQ the nack returns a non-fatal error and the
  worker is recovered, which is the `Recovering` loop of #2997. An error returned from `Do` leaves the batch neither
  acked nor nacked, so the source replays it (precedent: `CodeRetryNotConverging`, returned as `FatalError`).
- `RunnableProcessor` (`pkg/processor`) is shared by both engines and is called only from these two places. Live
  reconfigure (`applyPendingSwap`) also calls `Open` and `Teardown` on processors and is covered too.

## Constraints

- A record whose processor panicked is neither acked nor dropped: it is nacked (so the DLQ policy decides) or left
  unacked (so it replays). Invariants 1 and 3.
- A panic is never swallowed: error log with the processor ID, phase and panic value; stack at debug level.
- One recovery point per engine, at the node boundary. No `recover` inside processors.
- No change to the processor SDK or the connector protocol.

## Decision

`panicguard.Call(ctx, logger, procID, phase, fn)` runs `fn` and turns a panic into a `*conduiterr.ConduitError` with
code `processor.panic` (gRPC `Internal`, the engine is at fault, not the configuration), a message naming the processor,
phase and panic value, and a suggestion that points at the runbook.

Classic (`ProcessorNode.Run`): `Open`, `Process` and `Teardown` go through `Call`. A panic in `Process` nacks the
message with the coded error. If the nack handler fails (default DLQ) the node returns that error as `FatalError`; if it
succeeds the node still returns the coded error as `FatalError`. The record was not forwarded, so it is neither acked
nor dropped.

Arch v2 (`ProcessorTask`): `Open`, `Do` and `Close` go through `Call`. A panic in `Process` marks every active record of
the call `Nack` with the coded error, which the worker routes by DLQ policy, and sets a `panicked` flag on the task. The
next `Do` returns the coded error as `FatalError` without calling the processor; that batch is unacked and replays.

### Degrade after a recovered panic: yes

After a panic the processor's internal state is unknown: a half-updated buffer, a held lock, a closed client. Calling
it again can write wrong values to the next records, and nothing in the engine can tell. That is the situation the
"fail closed at decision points" rule names, so the default is to stop. Cost: one poison record stops the pipeline
instead of one record going to the DLQ. That is the right trade for a bug in the processor: the operator is told with a
code, the record is already in the DLQ (when the DLQ accepts it) and is not read again after the restart, and the restart
builds a fresh processor (arch v2 builds its tasks per run; classic builds the processor per run). Continuing after a
recovered panic needs a way to rebuild a processor in place and its own design doc.

The two engines differ in when the stop happens: classic stops at the panicking record; arch v2 stops at the next batch
(a task cannot return both an error and nack statuses without losing the nacks). An idle arch-v2 pipeline therefore
stays `Running` until the next batch arrives. No unsafe call happens in between, because the flag blocks them.

### Batch granularity on arch v2

A batch call cannot say which record panicked, so every active record of the call is nacked. With a DLQ that accepts
them all go to the DLQ with the same error (none is lost, and the DLQ keeps the full record); records that did not
cause the panic can be replayed from there. Isolating the record by re-running it alone would call a processor of
unknown state again.

### Alternatives

1. **Recover inside `RunnableProcessor.Process`.** One place for both engines, but it hides the node from the error,
   leaves `Open`/`Teardown` and non-`RunnableProcessor` processors (test doubles, future built-ins) unguarded, and puts
   engine policy (nack, degrade) in a wrapper. Lost: the policy belongs to the node.
2. **Recover per record deep in each processor.** Hides the bug, and a processor that does not recover still crashes the
   process. Lost on the issue's own terms.
3. **Fatal only, no nack.** Simplest. The panic error ends the pipeline and the record never reaches the DLQ, so the same
   record panics the processor after every restart and the DLQ policy is ignored. Lost: no way out for the operator
   short of editing the pipeline.
4. **Nack and continue with the same processor.** Honours the DLQ fully but runs on unknown state. Lost: fail closed.

## Failure modes

- Crash mid-panic-handling or `kill -9`: nothing was acked for the records in flight, so the source replays them
  (at-least-once). A record DLQ'd and acked before the crash is not replayed.
- DLQ accepts nothing (default, threshold 0): the nack fails, nothing is acked, the pipeline stops with the panic error.
  On arch v2 this is the existing recovery loop of #2997 (the default retry limit is infinite); each restart gets a
  fresh processor.
- Nack handler error on the classic engine: returned as `FatalError`, record unacked.
- Panic in `Open`: the pipeline fails to start with the coded error, no record is read. Panic in `Teardown`: logged and
  the error replaces nothing that is already failing; it does not end the process.
- Teardown on the classic engine does not return its error today (`Run` assigns it to a local, not a named result);
  unchanged here. The recovered panic is still logged at error level.
- Panic value that contains record data: it appears in the error and the log like any processor error text. Processors
  should not panic with record content.
- A panic in a goroutine a processor starts itself is not on the node's stack and is not recovered. Out of scope.
- A panic inside `RunnableProcessor.Process` before the user processor runs (the input clone, a condition) is recovered
  the same way, since the recovery is at the node.

## Upgrade and rollback

No serialized format, config, protocol or state changes. A new error code, `processor.panic`, is added to the registry
and listed in `llms-full.txt`. Rollback is a revert: the behaviour returns to a process crash.

## Observability

- Error log, once per panic: `processor panicked, recovered at the processor node boundary`, with `processor_id`,
  `phase`, `panic` and `code`. Debug log: `processor panic stack` with the stack.
- The error carries code `processor.panic` through the pipeline status, the DLQ nack reason and the API.
- Runbook: `docs/operations/processor-panic.md`.
- No new metric. The existing pipeline `Degraded` status and DLQ write metrics show the effect.

## Tests

- `pkg/processor/panicguard`: panic values (string, error, nil) become the coded error; error log names the processor;
  stack is at debug level.
- Classic: panic in `Process` nacks and stops, nothing is forwarded; nack handler failure is fatal; panic in `Open` and
  in `Teardown` do not escape.
- Arch v2: panic in `Do` nacks every record and refuses more; real worker with a DLQ routes the batch there, the
  destination gets nothing, the source acks only the preserved batch, the next batch fails without an ack; with the
  default DLQ nothing is acked; `Open` and `Close` panics.
- Guards (`// guard:`): `processor-panic-recovered`, `classic-processor-panic-nacks-and-stops`,
  `funnel-processor-panic-nacks-batch`, `funnel-processor-panicked-refuses-more-records`; guardmut kills each.
- Chaos (`tests/chaos`): no new case. The change adds no ack, position, checkpoint or serialization step; it routes a
  panic to the nack and error paths that the worker-level tests above and the existing chaos suite already cover, and
  the `kill -9` properties are unchanged because nothing is acked for an unprocessed record.

## Related

- #3474 (this issue), #2997 (poison record loops in `Recovering`; the default-DLQ behaviour on arch v2 is unchanged)
- `docs/operations/processor-panic.md`
