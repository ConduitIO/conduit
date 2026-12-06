# Kafka mirror: the pipeline does not halt, so recovery is bounded and the engine says so

## Summary

**Status: Proposed (2026-12-03).** Needs DeVaris' sign-off; merging this file is the acceptance. It
supersedes Decision 6 of `docs/design-documents/20261012-kafka-mirror-passthrough.md`
("Ordering after a post-enqueue error") and the premise of that design's "Error policy: halt, do not
dead-letter" section.

A Kafka-to-Kafka `mirror` pipeline that hits a produce error does not stop. Under the default
dead-letter queue (window 1, threshold 0) the nack is a recoverable error: the pipeline recovers,
re-reads the same batch and produces it again. Without a bound, each pass re-appends the records after
the rejected one to the destination partition. The `mirror` destination therefore refuses to open
unless the engine tells it that recovery is bounded: Conduit passes its effective
`pipelines.error-recovery.max-same-record-retries` to destinations that declare the reserved setting
`conduit.pipeline.maxSameRecordRetries`, and `mirror` needs it to be 1 or more. Connector settings under
the `conduit.` prefix are owned by the engine: a user cannot set them.

## Context

The mirror design accepted that invariant 4 (per-partition ordering) holds only until the first broker
or network error after enqueue, because "the pipeline halts, so the damage is bounded to the affected
destination partition". Its Drift check of 2026-12-03 found that premise false:

- `DefaultDLQ` is window 1, threshold 0. A nack under it is refused with a plain, non-fatal error, the
  pipeline goes `Recovering` and reads the same record again, with `max-retries = -1`, without end
  (#2997, observed on both engines by the tests in #3484).
- `20261202-engine-fatal-dlq-codes.md` makes a nack fatal only for a closed list of codes and states
  "a code whose cause can be a remote system never qualifies". Every `KAFKA_*` mirror code depends on
  the destination broker or topic, so none can join the list.
- #3521 added a per-source no-progress bound, `pipelines.error-recovery.max-same-record-retries`. With
  K >= 1 the (K+1)-th counted recovery degrades the pipeline with
  `pipeline.record_recovery_exhausted`, acking and dropping nothing. The default is -1 (off).

For a post-enqueue error that means one copy of the tail of the batch per recovery, without end. Nothing
is acked past the failure (invariants 1 and 3 hold), but invariant 4 degrades without a bound, and
CLAUDE.md does not accept "documented limitation" for that shape of gap.

The drift check left one decision open: how the engine makes a mirror pipeline refuse to run unbounded.

1. An additive connector-specification field (`requiresBoundedRecovery`). It touches
   `conduit-connector-protocol` and the SDK, which CLAUDE.md makes a versioning discussion first, and the
   check lives in the engine start path.
2. The engine passes its effective setting to the connector as a reserved setting, and the connector
   refuses at `Open` when it is -1 or absent. No protocol change.

## Decision

Option 2, as the design recommended, implemented in `conduit-connector-kafka#354` and
`ConduitIO/conduit#3561`.

- Settings whose key starts with `conduit.` are reserved. `connector.Service.Create` and `Update`
  refuse them with `connector.reserved_setting`; so does configuring a connector. The one in use is
  `conduit.pipeline.maxSameRecordRetries`.
- The engine adds it, with the effective `max-same-record-retries` (-1 when off), to the settings of a
  destination whose specification declares that key, and only then: the SDK rejects undeclared keys, so
  adding it everywhere would break every other connector. The value comes from the same config field
  the recovery tracker uses.
- Every path that hands settings to a plugin goes through one function (`Instance.pluginSettings`),
  which refuses or drops the reserved namespace, expands `${VAR}`, adds the engine values and checks the
  result. A test fails if another code path reaches the raw resolver.
- A reserved key stored by an earlier version does not trap the operator: an update that drops it is
  accepted, and the lifecycle-event and delete-hook paths drop it.
- The Kafka `mirror` destination refuses to open (`KAFKA_MIRROR_RECOVERY_UNBOUNDED`) unless the value is
  1 or more; absent or unparsable counts as unbounded, so an engine that predates the setting fails
  closed.
- The next Conduit release must pin a connector release that carries this refusal and
  `KAFKA_TOPIC_CONFIG_UNREADABLE`. `.github/scripts/kafka_pin_gate.py` fails the release otherwise
  (#3564).

The precise bound replaces Decision 6's "the pipeline halts": at most K+1 passes of re-produced records
after the rejected one reach the destination partition, then the pipeline is degraded with a stable
code. Duplicates inside that bound are the at-least-once floor. Invariant 4 holds per source partition
until the first broker or network error after enqueue, then the partition may hold later records before
an earlier one, within that bound. The loud metric, the WARN and the re-seed remedy from Decision 6
stay.

## Consequences

- A `mirror` pipeline needs `pipelines.error-recovery.max-same-record-retries` of 1 or more in Conduit's
  configuration. With the default (-1) it does not start, with a coded error that names the setting
  and a value (10).
- A Conduit older than this change does not pass the setting, so a connector release that carries the
  refusal refuses `mirror` on it. That is the intended direction (fail closed).
- Connector settings starting with `conduit.` are now reserved for every connector, including
  standalone ones. None of the built-in connectors uses one.
- Reversing to option 1 means a protocol and SDK change and a new engine refusal; the reserved
  namespace and its refusal stay useful either way. A reversal is a superseding ADR.
- When the engine default of `max-same-record-retries` changes from -1 to 10 (announced for a future
  release), the refusal stops firing for default configurations.
- The post-enqueue ordering exposure is bounded, not removed: the design's alternative of producing one
  record at a time per partition stays unchosen.

## Related

- `docs/design-documents/20261012-kafka-mirror-passthrough.md`, "Drift check (2026-12-03)", Premise 1
  and "Release pin"
- `docs/design-documents/20261202-poison-record-recovery-bound.md`, `20261202-engine-fatal-dlq-codes.md`
- `ConduitIO/conduit-connector-kafka#354`, `#355`; `ConduitIO/conduit#3561`, `#3564`
