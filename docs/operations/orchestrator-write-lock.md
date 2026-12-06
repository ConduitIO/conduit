# Config writes refused: `orchestrator.pipeline_config_busy`

Every change to a pipeline, its connectors or its processors takes that
pipeline's write lock, so two changes to one pipeline never overlap. A change that
cannot get the lock within 5 seconds is refused with the error code
`orchestrator.pipeline_config_busy` (gRPC `Aborted`, HTTP 409). Nothing was
written. Changes to other pipelines, reads, `Start` and `Stop` are not affected.

## Symptom

- A create, update or delete of a pipeline, connector or processor fails with
  `orchestrator.pipeline_config_busy`, naming the change that holds the lock.
- `conduit_orchestrator_write_lock_refusals_total{op}` rises.
- The tail of `conduit_orchestrator_write_lock_wait_seconds{op}` approaches 5 s.

## Diagnosis

A refusal means another change to the same pipeline did not finish for 5 seconds.
A change holds the lock across store writes, which take milliseconds, and across
the connector's delete hook when a connector is deleted. The hook runs under the
request context and has no bound of its own, so a hook that hangs (the external
system is unreachable, a lock on the source database) holds the lock until its
request ends.

1. The error message names the holder, for example `connectors.Delete`. Find that
   request in the log.
2. For `connectors.Delete`, check the connector's source or destination system:
   the delete hook is what is waiting.
3. If the holder is a plain store write, check the store (disk, latency to the
   database).

## Remediation

- Retry the refused change once the holder has finished: the error is retryable
  and idempotent, as nothing was written.
- If the holder is stuck, cancel its request (the client gives up, or the
  request timeout ends it). The lock is released when the request returns.
- Restarting Conduit releases every lock; it is not needed for a stuck hook that
  can be cancelled.

A change whose update was validated against settings that another change then
modified is refused with the same code, with a message saying the entity was
changed while the update was being validated. Read the current config and retry.

Design: `docs/design-documents/20261203-serialized-config-writes.md`.

## Kafka Connect REST requests

The Kafka Connect REST adapter's `PUT .../config`, `POST /connectors` and
`DELETE` take the same per-pipeline lock, so they are also refused with
`orchestrator.pipeline_config_busy` when a change of the same pipeline through
the HTTP or gRPC API (or another REST request) does not finish in 5 seconds. The
adapter answers it as `409` with `conduit_code` `conflict_retry`; retry the
request.
