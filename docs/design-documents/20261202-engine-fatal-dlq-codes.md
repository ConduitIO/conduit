# Engine-owned fatal codes under the default DLQ

## Summary

Under the DLQ default (window 1, threshold 0) a nack is refused with a plain error, and both engines treat that as
recoverable: the pipeline goes `Recovering` and reads the same record again (#2997). This change makes a nack carrying a
code on one closed list fatal, so the pipeline degrades once. The list was `processor.panic` only; #3487 adds
`processor.timeout`. It lives in one place,
`pkg/lifecycle/enginefatal`, and is applied where each engine's DLQ refuses a nack (`stream.DLQHandlerNode.Nack`,
`funnel.DLQ.Nack`). Tier 1 (record flow, DLQ, invariants 1 and 3). This is the "A2" item of
`20261202-poison-record-recovery-bound.md`, shipped before the counter as the maintainer decided on #3481.

## Context

- Arch v2: `ProcessorTask` nacks every active record of a panicking call and the next `Do` returns a fatal error
  (`20261202-processor-panic-recovery.md`). But the worker routes the nack first, `DLQ.Nack` returns a non-fatal error
  under threshold 0, and that error reaches the service before the fatal one: `Recovering`, same record, forever.
  Reproduced by `TestWorker_DefaultDLQ_EngineFatalCodes` on `origin/main`.
- Classic: `ProcessorNode.Run` returns `FatalError` itself after a panic nack, so a panic already degrades. A nack that
  reaches `DLQHandlerNode.Nack` through another route (the destination acker) returned the plain reason. The same
  classification is applied there so both engines share one rule; `TestDLQHandlerNode_Nack_EngineFatalCodes` fails on
  `origin/main`.

## Decision

`enginefatal.Classify(err)` returns `cerrors.FatalError(err)` when the error chain carries a code on the list, else err
unchanged. It runs only on the threshold-0 refusal path. With threshold above 0 the existing fatal wrapping is untouched.
On arch v2 every refused record of the batch is checked, because a panic nacks all records of its call.

Why `processor.panic` qualifies: after a panic the processor's state is unknown and the engine does not call it again
(#3478). That, not determinism of the record, is the argument.

Adding a code needs a written argument in its PR that it cannot be transient: it recurs without any external system
changing, or continuing is unsafe. A code whose cause can be a remote system never qualifies.

### Not on the list

- `processor.avro_encode.registry_unavailable` (gRPC `Unavailable`): a registry blip must keep recovering.
- `schema.avro.limit_exceeded`: every site that produces it derives it from an error-text match
  (`schemaregistry.ClassifyDecodeError`), so a nack carrying it cannot be told apart from text a plugin reported. It can
  join once errors carry an engine-origin marker a plugin string cannot forge.

### Alternatives

1. Every engine-owned code is fatal: lost, it degrades pipelines on a registry blip.
2. Fatal at the processor node only: lost on arch v2, where the nack is routed by the worker before the next `Do`.
3. Classify error strings: lost, a wrong match degrades a pipeline over a transient failure with no way back.

## Failure modes

- A listed code later becomes transient: pipelines hitting it degrade instead of recovering. Nothing is lost or acked
  (the record stays unacked and replays), the cost is availability: an operator restart is required. This is why the
  list is closed, guarded by `TestFatalCodes_ClosedList`, and needs a determinism argument per entry. Rollback is a revert.
- Crash or `kill -9` mid-nack: nothing was acked, the source replays.
- A code outside the list: unchanged behaviour.

## Upgrade and rollback

No serialized format, config or protocol change. Revert restores the previous behaviour.

## Observability

The degraded status and error log carry the code. Runbook: `docs/operations/processor-panic.md`.

## Related

- #2997, #3481, #3478, `20261202-processor-panic-recovery.md`, `20261202-poison-record-recovery-bound.md`
