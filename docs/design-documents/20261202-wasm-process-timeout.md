# Bounding a standalone WASM processor's Process call

## Summary

`wasmProcessor.Process` passes the caller's context straight to the guest and adds no limit of its own. A standalone
(WASM) guest that hangs or loops inside `Process` stalls the pipeline node for as long as the pipeline lives (#2998),
and a guest in a CPU loop keeps a core and a goroutine until Conduit exits, once per pipeline restart (#3001). This
change gives every `Process` call a time limit (default 5 minutes, setting `sdk.process.timeout`), nacks the records
of
a call that exceeds it with the stable code `processor.timeout`, degrades the pipeline like a panic (the guest's state
is unknown), and terminates the guest so its goroutine and core are released. Termination needs wazero's
close-on-context-done on the live runtime, which costs about 4 to 5x on guest code (measured below); this document
chooses
to pay it. Tier 1 (record flow, invariants 1, 3 and 7). Full design doc, not a waiver: it adds a public config key and
an error code and changes the failure behaviour of the data path.

## Context

Reproduced on `origin/main` with a test guest (`test/wasm_processors/hang`) that answers every lifecycle command and
then loops (`spin`) or sleeps for an hour in a host call (`block`) inside `Process`:

| Case on `main` | Behaviour |
| --- | --- |
| `Process` with a caller context that never ends | blocked after 3 s, and for as long as the context lives, for `spin` and `block` |
| `Process` with a context that ends after 200 ms, then `Teardown` | `Process` returns an uncoded error record (one record for a batch of any size). `Teardown` returns, reporting the skipped command. 1 s later the guest is still running (`moduleStopped` not closed) for both `spin` and `block` |
| Live runtime and `Teardown` kill | the live runtime is built without `WithCloseOnContextDone`, so cancelling the guest's context does nothing. The fallback `Module.CloseWithExitCode` from another goroutine cannot stop native code in a loop |

So there are two defects. Nothing bounds the call while the pipeline is healthy (#2998), and nothing can stop the
guest
once the host stops waiting (#3001).

Existing behaviour on the touched path:

- `executeCommand` already abandons a command whose context ends after the guest accepted it (`abandon`): later
  commands
  fail fast, so a stale response is never paired with a newer request (the protocol has no correlation id). `Teardown`
  skips the guest's own Teardown handler on an abandoned processor (accepted by DeVaris in the #2996 review:
  standalone
  processors are stateless by contract).
- The record's context is the pipeline's. Both engines call `Process` with it, so a stopping pipeline cancels the
  call.
  That is not the guest's fault and keeps its plain error (not coded as a timeout, no degrade).
- A returned `ErrorRecord` is nacked by both engines: classic `ProcessorNode.handleProcessedRecord`, arch v2
  `ProcessorTask.markBatchRecords` then `Worker.Nack` and the DLQ. #3478 added the node-boundary handling for a panic
  (`pkg/processor/panicguard`): nack with `processor.panic`, then stop (classic) or refuse further batches (arch v2).
  #3479 bounds `Teardown`; this change does not touch it.
- wazero compiles a termination check into every loop header of the guest when the runtime has close-on-context-done
  (`wazero@v1.12.0/internal/engine/wazevo/frontend/lower.go`, `if c.ensureTermination`; the interpreter has the
  equivalent). A check is a call out to Go, so the cost is paid per loop iteration of guest code.
  v1.12.0 has no other interrupt (no fuel, no epoch): `grep -rn ensureTermination` finds only this mechanism. A guest
  can therefore only be stopped if the runtime was built with it.

## Constraints

- A record whose processor timed out is neither acked nor dropped: it is nacked, so the DLQ policy decides.
  Invariants 1 and 3.
- After a timeout the guest's state is unknown, and its late answer must never reach a later request. The processor is
  not called again.
- Silently retrying is not an option: the call may have had effects.
- A new config key and a new error code are public contracts: documented, validated, listed in `llms-full.txt`.
- A slow guest that works must not be killed by default. The default is a bound on "never", not a latency policy.
- No change to the processor SDK or the connector protocol.

## Decision

### What is bounded

Only `Process`. `Configure`, `Open` and `Teardown` already take the caller's context, and `Specification` and
`Teardown`
have their own bounds. A guest that hangs in `Open` blocks the pipeline start, which the operator sees, and the start
is
cancelled with the pipeline.

`Process` runs under `context.WithTimeout(ctx, processTimeout)`. If that deadline passes while the caller's context is
still alive, the call timed out.

### The limit

`DefaultProcessTimeout = 5 * time.Minute`, set per processor with the host-reserved key `sdk.process.timeout`, a Go
duration greater than zero (`"30s"`, `"10m"`). The key is read host-side in `wasmProcessor.Configure` and is not
forwarded to the guest, the same contract as the `sdk.egress.*` keys, so a guest that validates its parameters
strictly
does not reject it. A zero, negative or unparsable value fails `Configure` with the code
`processor.invalid_process_timeout`, config path `/settings/sdk.process.timeout` and a suggested fix. There is no way
to
disable the limit: a processor that may hang forever is the defect.

**The default is the part to review.** 5 minutes is conservative on purpose. A guest that calls out over the network
(embeddings, lookups; the egress per-call limit is 30 s) can spend minutes on a large batch, and killing a working
processor is worse than waiting for a broken one, because the pipeline degrades. The cost of the long default is that
a
hung guest stalls its node for up to 5 minutes before the pipeline degrades. An operator with a fast processor sets
`10s` and gets a faster failure. If DeVaris wants a shorter default, change one constant.

### What a timeout becomes

1. `executeCommand` returns when the deadline passes. The processor is abandoned (every later command fails fast).
2. The guest is terminated (below).
3. `Process` returns one `ErrorRecord` per input record, each carrying a `*conduiterr.ConduitError` with code
   `processor.timeout` (gRPC `DeadlineExceeded`), the config path and a suggestion, wrapping `ErrCommandTimeout` and
   the
   context error. One per input, because a batch call cannot say which record hung, and so that arch v2 nacks the
   whole
   call instead of marking the missing ones `Retry`.
4. At the node boundary, `panicguard.UnusableResult` finds the code in the returned records and both engines handle it
   exactly like a recovered panic: classic nacks the record and returns `FatalError` (the pipeline goes `Degraded`);
   arch v2 nacks every record of the call and refuses the next batch with the same code as `FatalError`, leaving that
   batch unacked so the source replays it. The DLQ policy applies to the nacks as for any nack; the default DLQ makes
   the nack fail and the pipeline stops with the timeout error.
5. Restarting the pipeline builds a fresh processor and a fresh guest. A record that always hangs the guest hangs it
   again after the restart; the operator filters it out or raises the limit (runbook).

### Terminating the guest (#3001)

The guest's `_start` runs under its own context (`runCtx`, detached from the pipeline's so a graceful shutdown can
still
deliver Teardown). The runtime is now built with `WithCloseOnContextDone(true)`, so cancelling `runCtx` makes wazero
close
the module from inside the guest's own call at the next loop header or function entry. That stops a CPU loop, does not
race with the guest's host calls, and ends the run goroutine, which releases the goroutine and the core. `kill`
already
does exactly this (cancel, wait a grace period, fall back to an outside close); a timeout calls it directly, and
`Teardown` calls it for a processor that is torn down while stuck.

A guest sleeping in a host call is not running guest code, so close-on-done cannot reach it until the call returns.
The
host's nanosleep, the only host call a guest can park in indefinitely without host cooperation, now wakes when
`runCtx` is
cancelled. Other host calls that block (HTTP egress) are bounded by their own timeouts. If the guest still has not
stopped within `moduleKillWait`, `Process` returns anyway and the error says the guest could not be confirmed stopped.

### The cost, and why it is paid

Every pipeline with a standalone processor now runs guest code with termination checks. Measured with
`BenchmarkWASMProcessor_Process` (chaos test processor, about 1 KiB payloads, compiler engine, Apple M-series):

| Batch | close-on-done off (median ms/op) | close-on-done on (median ms/op) | Factor |
| --- | --- | --- | --- |
| 10 | 0.83 | 4.38 | 5.3x |
| 100 | 10.3 | 38.8 | 3.8x |
| 1000 | 54.2 | 261.7 | 4.8x |

Three runs each (`-benchtime 20x -count 3`) on a developer laptop shared with other jobs, so single runs vary by more
than 2x (the batch-10 runs span 2.6 to 22.6 ms with it on). Read the factor as "about 4 to 5x", not as the three
digits
above; the earlier unloaded run of the same benchmark gave 0.40 to 1.83 ms at batch 10 (#2996). The interpreter engine
measured +1% in #2996 and was not re-run.

The cost is per guest work, not per call: batching does not amortize it, and #3001's hope that a fixed per-call cost
would be amortized at larger batches does not hold. Real processors spend part of their time outside the guest (the
host's HTTP, schema registry and the engine), so the end-to-end cost is smaller than the guest-only factor, but this
document does not claim a number it did not measure on a realistic pipeline. No benchi run was made: benchi is not
available for this change, and the engine gate (`bench-engine`) uses fake connectors and no WASM, so it does not
exercise
this path.

Why it is accepted:

- **Without it #3001 is a process-wide freeze, not a leaked core.** Native guest code cannot be async-preempted, so a
  guest in a loop blocks Go's stop-the-world. Measured in review on the compiler engine: `runtime.GC()` called while a
  guest spun had not returned after 5m30s (the whole process frozen), and returned in 6 ms with close-on-done on. Even
  a healthy guest without the checks delays every GC pause until its current call returns.
- Review measurement through `wasmProcessor.Process` (M3 Max, load about 20): chaos batch 1: 112.9 us to 332.7 us
  (2.9x),
  batch 100: 5.52 ms to 26.51 ms (4.8x); a JSON decode/set/encode guest batch 1: 209 us to 724 us (3.5x), batch 100:
  15.4 ms to 71.0 ms (4.6x).

- The alternative leaves #3001 open: a guest that is only abandoned keeps a core and a goroutine until Conduit exits,
  once
  per restart, and a pipeline that restarts on a hung processor (a `Recovering` loop) would accumulate
  them; `processor.timeout` is on the engine-fatal list (below), so the default DLQ degrades instead of
  restarting. That is a resource-exhaustion path on the data path, not a tuning matter.
- Perf work on this tree is arch-v2 and fastest-safe-defaults; this is the safe default.
- The interpreter engine (non-amd64/arm64 hosts) pays about 1%.

Waived by DeVaris (#3487): this changes the throughput of every standalone processor.
There is no opt-out.

### Alternatives

1. **Timeout without close-on-done (stop waiting only).** Cheapest: no throughput change. The call returns, the
   records are
   nacked, the pipeline degrades. Lost: the guest keeps its core and goroutine until the process exits, which is #3001
   unchanged, and each restart after a timeout leaks another. It also leaves the processor in the very state the
   timeout
   was meant to resolve.
2. **Per-processor opt-out (`close-on-done` off for a processor that asks).** Rejected, and not offered in any form.
   Without
   close-on-done native guest code cannot be preempted by Go, so a guest in a loop blocks the runtime's
   stop-the-world:
   the review measured `runtime.GC()` not returning after 5m30s with the guest spinning, against 6 ms with
   close-on-done
   on. One pipeline's setting would freeze every pipeline, the API and the health checks. It would also need the
   module
   compiled for two runtimes. If an opt-out is ever built it belongs in operator-level Conduit configuration, never in
   pipeline config, and must state this effect. DeVaris waived the performance rule for always-on (#3487).
3. **Move a stuck instance to its own runtime that can be closed.** A runtime without termination checks cannot
   interrupt native code in a loop, whatever it is closed from; the checks are compiled into the module, so a module
   compiled without them has none. Closing the runtime from another goroutine also races with the guest's host calls
   (the reason `kill` prefers cancelling from inside). Lost: it does not work.
4. **Run guests in a separate runtime per pipeline.** Isolates the blast radius of a close but does not make a CPU
   loop
   stoppable, and costs one compile per pipeline. Lost: same limit as 3, and extra memory.
5. **Fuel or epoch interrupts.** What other runtimes offer at lower cost. wazero v1.12.0 has none. Revisit on a wazero
   upgrade.
6. **A timeout in the engine node instead of the processor.** The node could cancel the context it hands to `Process`.
   Lost: for built-in processors a cancelled context does nothing to a stuck function, and for WASM the node cannot
   terminate the guest. The standalone processor owns the guest, so it owns the limit, and the engine only needs the
   code.

## Failure modes

- **Guest hangs in `Process`** (the subject): after the limit, records nacked with `processor.timeout`, guest
  terminated,
  pipeline degraded. Tested for a CPU loop and for a sleeping guest, on the live-runtime configuration.
- **Guest is slow, not hung, and exceeds the limit**: killed anyway. The operator raises `sdk.process.timeout`. The
  error says so and names the key.
- **Guest answers just after the deadline**: the result is discarded, never delivered; the records are nacked, so they
  are redelivered or DLQ'd (at-least-once). `executeCommand` selects between the deadline and the response; a response
  that wins the race is used normally.
- **Guest is blocked in a host call that ignores the context**: `Process` returns after `moduleKillWait` (5 s) with
  the
  guest not confirmed stopped; the goroutine is released when the host call returns. HTTP egress is bounded by its own
  30 s limit. Only nanosleep needed help, and has it.
- **Crash or `kill -9` during or after a timeout**: nothing was acked for the records in flight, so the source replays
  them. Position and checkpoint state are untouched.
- **Duplicate delivery**: a record whose `Process` call timed out may have had side effects in the guest (an egress
  call).
  At-least-once already means a replayed record is processed again. A processor with side effects must be idempotent,
  as
  for any retry.
- **DLQ accepts the nacks**: the whole call goes to the DLQ with the timeout error (full records kept), the batch is
  acked
  at the source because it is preserved, and the pipeline then degrades. With the default DLQ the nack fails, nothing
  is
  acked, and the pipeline degrades on both engines: `processor.timeout` is on the closed engine-fatal list in
  `pkg/lifecycle/enginefatal` (same reason as `processor.panic`: a terminated guest has unknown state), so arch v2 does
  not loop in `Recovering` with a fresh guest per run. Pinned by `TestWorker_DefaultDLQ_EngineFatalCodes/processor.timeout`
  and `TestDLQHandlerNode_Nack_EngineFatalCodes/processor.timeout`.
- **Pipeline stopping during `Process`**: the caller's context ends first, so it is not a timeout and not coded. The
  guest is stopped by `Teardown`'s `kill`, which now works on the live runtime.
- **Invalid `sdk.process.timeout`**: `Configure` fails with a coded error, the pipeline does not start. Fails closed.
- **A dropped, never-opened processor** (#2998's related leak): `MakeRunnableProcessor` and the reconfigure variant
  built
  the processor and then returned an error for an invalid condition without tearing it down, leaking its guest
  goroutine,
  parked in `command_request`, for the life of the process. Both now tear it down before returning.
- **Malformed record**: unchanged. A conversion error returns before any command is sent and does not touch the guest.

## Upgrade and rollback

No serialized format, protocol or state changes. The new key is optional; a pipeline that does not set it gets the
default. A processor whose `Process` legitimately takes longer than 5 minutes will be terminated after upgrade and
must
set `sdk.process.timeout`: that is a behaviour change, called out in the release notes. The new codes
`processor.timeout`
and `processor.invalid_process_timeout` are added to the registry and `llms-full.txt`. Rollback is a revert: a hung
guest
stalls the node again, and the live runtime returns to no close-on-done.

## Observability

- Error log, once per timeout: `processor did not finish Process in time, guest terminated`, with `code`, `timeout`,
  `records` and `guest_stopped`.
- The code travels through the pipeline status, the DLQ nack reason and the API.
- Runbook: `docs/operations/processor-timeout.md`.
- No new metric. The `Degraded` pipeline status and DLQ write metrics show the effect.

## Tests

- `standalone`: `TestWASMProcessor_Process_Timeout_Spin` (returns after the limit, one coded error per record, guest's
  run
  goroutine gone, process CPU back to idle, later calls fail fast), `_Block` (a guest asleep in a host call is woken
  and
  stopped), `_WithinTimeout_Unchanged`, `_CallerCancel_IsNotATimeout` (plain error, not coded, `Teardown` stops a
  spinning
  guest on the live runtime), `TestWASMProcessor_Configure_ProcessTimeout` (default, applied, not forwarded, invalid
  values).
- Node boundary: classic `TestProcessorNode_Timeout_*` and arch v2 `TestProcessorTask_Do_Timeout*`: nack, stop or
  refuse
  further batches, no call after the first.
- `panicguard`: `Unusable` and `UnusableResult`.
- `pkg/processor`: a processor built and dropped on a bad condition is torn down.
- Guards (`// guard:`), killed by guardmut: `wasm-process-timeout-bounds-call`, `wasm-process-timeout-is-coded`,
  `wasm-process-timeout-kills-guest`, `classic-processor-unusable-result-degrades`,
  `funnel-processor-unusable-result-degrades`. `pkg/plugin/processor/standalone` is added to the guardmut directories.
- Chaos (`tests/chaos`): no new case. The change adds no ack, position, checkpoint or serialization step: it routes a
  hung
  call to the nack and error paths that the worker-level tests and the existing chaos suite already cover, and nothing
  is
  acked for an unprocessed record, so the `kill -9` properties are unchanged.

## Related

- #2998, #3001, #2981, #2996 (the abandon and bounded-teardown work this builds on)
- #3478 (`processor.panic`, the node-boundary behaviour this reuses), #3479 (bounded `Teardown`), #2997
- `docs/design-documents/20261202-processor-panic-recovery.md`, `docs/operations/processor-timeout.md`
