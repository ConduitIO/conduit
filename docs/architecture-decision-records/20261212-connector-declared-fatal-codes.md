# Connector-declared fatal codes

## Summary

Conduit treats a closed list of connector error codes as fatal: a source plugin error whose text carries a listed code
followed by a colon degrades the pipeline instead of being restarted by the error recovery. The list starts with
`postgres.schema_drift.halt` (#3789).

## Context

The Postgres source's `halt` drift policy stops with `postgres.schema_drift.halt` and documents the next restart as
the operator's approval of the schema change (`conduit-connector-postgres` B1 design, D1). Conduit's default error
recovery restarts a failed pipeline with backoff and no limit. On `main` at `36fc854a`, a dropped column was accepted
about 2 s after the halt with no operator (#3785, `conduit-connector-postgres#524`).

A connector cannot mark an error fatal today. The protocol keeps no error type: a plugin error arrives as its message
(`pconnector/internal.UnwrapGRPCError` returns `errors.New(message)`), and the SDK has no fatal error. Phase 2 of
`docs/design-documents/20240812-recover-from-pipeline-errors.md` (structured, classified connector errors) was never
built.

## Decision

- `pkg/connector` keeps a closed list of connector-declared fatal codes, each with a written argument, as
  `pkg/lifecycle/enginefatal` does for engine codes. `Source.Read` wraps a plugin error whose text contains
  a listed code followed by a colon in `cerrors.FatalError`. Both engines then degrade the pipeline.
- A code joins only when the connector's design requires an operator, not an engine restart, to decide what happens
  next. The list only turns a restart into a degraded pipeline, the fail-closed direction, so a match in text the
  connector did not mean costs an operator restart, never a record.
- An operator's start of the degraded pipeline is the restart the connector counts as approval.

Rejected: changing the Postgres connector to require an approval in its configuration (a new operator contract, and
the marker it removes is documented); classifying connector text in `enginefatal` (that list holds engine-owned codes
that a plugin string must not forge); a protocol change (needs its own versioning discussion; it is the long-term
answer, phase 2 above).

## Consequences

- A pipeline whose Postgres source halts on schema drift is `degraded` with the halt error until an operator starts
  it. Before, it was `recovering` for about 2 s and then `running`.
- The drift marker record is still written to the destination before the halt (documented in the connector README).
- When the SDK can mark errors fatal (#3791), connectors move to it and this list is emptied.

## Related

- #3789, #3785, `conduit-connector-postgres#524`, #3791 (protocol and SDK fatal errors)
- `docs/design-documents/20240812-recover-from-pipeline-errors.md`
- `pkg/lifecycle/enginefatal`
