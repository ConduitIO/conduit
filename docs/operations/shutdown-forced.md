# Forced stop at shutdown (`lifecycle_v2.shutdown_forced`)

`conduit run --preview.pipeline-arch-v2` exits with status 1 and prints `code: lifecycle_v2.shutdown_forced` after a
SIGTERM or SIGINT when the pipelines did not drain inside the shutdown budget, `shutdown.timeout`, 30 s unless you
set it (#3492). A clean drain exits 0.

This is a behavior change (v0.23): before, `conduit run` exited 0 after a forced stop, and embedders (the root `conduit`
package) got nil from `Handle.Stop`. Now `conduit run` exits 1, and `Handle.Stop` returns an error carrying
`lifecycle_v2.shutdown_forced` (find it with `conduiterr.Get`). Classic engine shutdown is unchanged.

`Engine.Run` reports it too. When file provisioning fails, `Run` stops the engine it just started and returns the
provisioning error (`common.invalid_argument`). If that stop was forced, the result is `errors.Join` of the
provisioning error and the forced-stop error: `conduiterr.Get` returns the provisioning code, the cause to fix first, and
`cerrors.ForEach` (or `errors.As` on each element of `Unwrap() []error`) reaches `lifecycle_v2.shutdown_forced`. Before
v0.24 that drain result was discarded (#3836).

Nothing is lost. A forced stop acks nothing: records the destination had not acknowledged stay unacknowledged at the
source and are delivered again on the next start, the same as after `kill -9`. Expect duplicates at the destination for
those records.

## Symptom

- Exit status 1 after SIGTERM, with this on stderr:

  ```text
  error: conduit runtime error: pipelines did not drain gracefully within the shutdown budget and were stopped forcefully; ...
  code: lifecycle_v2.shutdown_forced
  ```

- The log has `waiting for pipelines to stop running (time left: ...)` lines, then
  `pipelines did not drain gracefully, they were stopped forcefully`.
- Exit comes five sixths of `shutdown.timeout` after the signal (25 s at the default 30 s: the forced stop starts in the
  last sixth of the budget), or at `shutdown.timeout` when something had not stopped even then (the message says so).
  The API servers close inside the same budget, so the drain and the API close are bounded by it, not by it plus a
  second timeout. The connector position flush and the database close run after the drain and are not counted in the
  budget.

## Diagnosis

1. Which destination was still writing when the signal arrived? A destination that buffers and acks only on a flush the
   engine cannot request, or a write stuck on the network, holds the graceful stop until the forced one.
2. Is the drain simply longer than five sixths of `shutdown.timeout`, where the v2 forced stop starts (a large batch, a
   slow destination)? Then a healthy pipeline is cut short on every stop.

## Remediation

- Unblock or fix the destination (a stuck write, a flush that never comes). Set `sdk.batch.delay` on destinations that
  buffer so the buffer flushes by time.
- If the drain is healthy but long, raise `shutdown.timeout` (`--shutdown.timeout`, `CONDUIT_SHUTDOWN_TIMEOUT`, or
  `shutdown.timeout` in `conduit.yaml`) above the longest drain you see, or reduce the work in flight (smaller batches
  or `sdk.batch.size`). A longer budget costs only shutdown speed: a forced stop redelivers unacknowledged records on
  the next start, nothing is lost either way. A value below 1s (zero, negative, or a bare number in
  `conduit.yaml`, read as nanoseconds, so write `30s`) is refused at startup (`common.invalid_argument`, config path
  `shutdown.timeout`).
- Keep the supervisor's stop timeout a few seconds above `shutdown.timeout`, or it SIGKILLs a drain that would finish.
  On Kubernetes that is `terminationGracePeriodSeconds`, which defaults to 30 s, the same as `shutdown.timeout`: raise
  it whenever you raise `shutdown.timeout`, for example `terminationGracePeriodSeconds: 95` for `shutdown.timeout: 90s`.
  The `deploy/` examples set 45 s.
- Supervisors: treat exit 1 here as "stopped, will redeliver", not as a crash loop trigger.
