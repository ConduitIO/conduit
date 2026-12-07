# Debezium-compatible output: source-typed records, a trailing encode processor, destination-owned message plans

## Summary

The Debezium-compatible output mode for Postgres is split across three places, each doing the one thing it has the
information to do:

1. The **Postgres source** decodes WAL text into Debezium-typed values and emits **exactly one record per WAL
   change**, carrying an in-record Connect descriptor, the `source` and `transaction` blocks as metadata, and the
   Debezium topic name.
2. The **`debezium.encode` builtin processor** builds the envelope, serializes key and value with the Avro (Confluent
   wire format) or JSON converter, applies the subject strategy, and expands one record into the **message plan**
   Debezium would have produced: one message for an insert, a delete plus a tombstone, delete + tombstone + create
   for a primary-key change. It runs last, so processors before it still see structured data.
3. The **Kafka destination** writes a record's message plan as one unit and acknowledges the record only when every
   message in the plan is durably produced.

This ADR records the decision and the alternatives that lost. The design is
[the Debezium-compatible output design](../design-documents/20261012-debezium-compatible-output.md); that document
carries the failure modes, settings and test plan. The decision was approved by DeVaris on 2026-10-12 (decision 1 of
that document), conditional on the primary-key and multi-table designs, the `conduit-connector-kafka#308`
prerequisite (met) and the in-record descriptor.

## Context

A team moving from Debezium on Kafka Connect should not have to touch a consumer. Consumers depend on topic names,
key and value bytes (including the Schema Registry schema IDs, which decide key partitions), headers, tombstones and
the Debezium encodings of decimals, time types and JSON. Byte compatibility is therefore the goal, and invariant 6
(no silent mangling) means a shape Conduit cannot reproduce fails with a coded error instead of being approximated.

What constrains where the logic can live:

- The default Postgres record has none of what a Debezium record needs (transaction id and commit time, LSN, numeric
  scale, catalog nullability and defaults, enum members, unchanged-TOAST markers, the schema-qualified name). Numeric
  scale cannot be recovered from the pgx value at all, so a Debezium-exact decode has to start from the WAL text.
- One WAL change can become several Kafka messages: a delete and its tombstone, a primary-key change (delete,
  tombstone, create), a multi-table truncate. The Postgres flush gate and the `(TxCommitLSN, TxSeq)` ordering assume
  one record per WAL change (invariant 2), so the source cannot emit the extra records.
- The delete and its tombstone must share a producer with `acks=all` and idempotence to keep their order in a
  partition, which is a Kafka property, not a Postgres or an engine one.
- The Kafka destination is broker-neutral and database-neutral, and Postgres semantics stay out of it.

## Decision

Source-side typed output, a trailing encode processor, and a Kafka destination that writes a plan as one acked unit.

The record between the source and the processor is the OpenCDC record with a documented content (Debezium-typed
values, `debezium.*` metadata, an in-record descriptor), not a new interface. It has one producer in v0.23 and a
committed second one (MySQL, a different `source` block). It lets type-preserving processors (mask, filter by
`.Payload.After.col`, route by metadata) run between decode and encode, the position Kafka Connect SMTs have.

The processor writes the plan into `Payload.After` as a framed payload and sets `kafka.messages.version=1`. The frame
is `{"version":1,"messages":[{"topic","key","value","headers"}...]}` with base64 key and value, `null` for an absent
key and for a tombstone value, so the destination can tell absent from empty. The Kafka destination, seeing the
marker, produces every message of the plan and acknowledges the record only when all succeeded. A failed message
fails the record; a crash replays the whole plan (at-least-once); the destination tracks produce results by message
index, not completion order.

Rejected alternatives, with why each lost:

- **A. A processor only, over the unchanged OpenCDC output.** It cannot recover what the default record lacks
  (numeric scale above all); adding it to every default record is the connector change anyway, paid by users who never
  use the mode. Its processor half is the part that survives.
- **B. The source emits finished bytes.** The simplest flow, and it makes the bytes opaque to processors, removing the
  position Kafka Connect SMTs run in, and puts Schema Registry code in every source that wants the mode.
- **C. A format on the Kafka destination (extend `sdk.record.format: debezium`).** The SDK serializer has no context
  and no registry access, sees the same impoverished record as A, makes a broker-neutral connector carry Postgres
  semantics, and serves only Kafka. The existing converter is lossy by construction.
- **D. Run real Debezium through `conduit-kafka-connect-wrapper`.** Byte-compatible by construction, and kept as the
  documented fallback for anything outside this mode. It loses on the product thesis: a JVM sidecar, Debezium offsets
  instead of Conduit positions, and none of the Conduit CDC guarantees apply to code Conduit does not own.
- **E. Fan-out in the engine (`MultiRecord`, or a new group-ack contract).** `MultiRecord` is handled only in the
  arch-v2 funnel, a new group-ack contract is an engine change on the ack path (invariant 1) and a Kafka-specific need
  would shape it. The destination-owned plan gives the same group-ack semantics without touching the engine. The
  classic-engine objection weakens once arch-v2 is the only engine, the other two stand.

## Consequences

- The source never exceeds one record per WAL change, so positions, change keys and the flush gate are unchanged.
- Records are larger: a descriptor on every record and a plan frame in `Payload.After`. The source ack byte cap
  (#3446) bounds the in-flight backlog sooner. The cost needs a committed benchi config before any claim.
- The plan frame is a public contract between `debezium.encode` and any plan-aware destination. A destination is
  plan-capable by declaring the `conduit.capability.messages.version` parameter with a default of at least the frame
  version; a protocol-level capability field replaces that once the protocol versioning discussion happens, which
  needs a connector protocol change and is not part of this decision.
- Delivering plan bytes to anything but a plan-aware destination is not designed. A pipeline-level `debezium.encode`
  is refused when any destination is not plan-capable; the encoder has to be last on the path.
- Debezium's multi-message cases are visible to consumers as transient windows during replay after a crash (a delete
  without its tombstone yet). The plan reproduces Debezium's order and replays whole; there is no one-message-at-a-time
  fallback (design D18, pending DeVaris's confirmation there).
- The encoder's Avro and message bytes are checked against real Debezium captures committed in
  `tests/debezium/testdata/golden`; a shape no capture pins fails with a coded error (maps, truncate events,
  unverified default types) rather than being guessed.
- MySQL reuses the encoder and the plan; only its source block and descriptor differ.

## Related

- [Debezium-compatible output design](../design-documents/20261012-debezium-compatible-output.md), including its
  "Drift check (2026-12-03)"
- [Debezium compete roadmap](../design-documents/20260722-debezium-compete-roadmap.md)
- #3032, #3183, #3384, #3075, #3446; `conduit-connector-kafka#308`
