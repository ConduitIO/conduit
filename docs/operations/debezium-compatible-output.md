# Debezium-compatible output for Postgres

A team that runs Debezium Postgres on Kafka Connect can have Conduit write the streaming change events it writes,
for the tables and settings this page lists, so a consumer of those events does not change: the Postgres source in
Debezium mode, a `debezium.encode` processor and the Kafka destination write the topics, keys, envelope, Schema
Registry subjects and tombstones Debezium would write. It is not a full replacement yet. The initial snapshot, the
`<prefix>.transaction` topic, heartbeats and logical decoding messages are missing (see [Status today](#status-today)),
so a consumer that reads any of them still needs Debezium. The default output of the Postgres connector does not
change. The design is
[the Debezium-compatible output design](../design-documents/20261012-debezium-compatible-output.md) and the
decision record is
[the placement ADR](../architecture-decision-records/20261203-debezium-output-placement.md).

This page says what works, what is verified and how, and what is not there yet. Where Conduit cannot match
Debezium it fails with a coded error instead of approximating (the failure runbook is
[debezium-output-start-checks](debezium-output-start-checks.md)).

## The pipeline

Three pieces, each doing the one thing it has the information to do:

1. The built-in **Postgres source** with `debezium.enabled: "true"` decodes WAL changes into Debezium-typed
   values and emits exactly one record per WAL change, with the topic, the `source` block and a Connect schema
   descriptor in the record's metadata.
2. The built-in **`debezium.encode` processor** builds the envelope, serializes key and value with the Avro or
   JSON converter, and expands the record into the messages Debezium would write (a delete and its tombstone;
   delete, tombstone and create for a primary-key change).
3. The **Kafka destination** writes all the messages of a record and acknowledges the record only when the broker
   has confirmed every one.

```yaml
version: 2.2
pipelines:
  - id: orders-cdc
    status: running
    connectors:
      - id: pg
        type: source
        plugin: builtin:postgres
        settings:
          url: postgres://app:${PGPASSWORD}@db:5432/shop?search_path=public
          tables: orders,customers
          cdcMode: logrepl
          snapshotMode: never
          sdk.schema.extract.key.enabled: "false"
          sdk.schema.extract.payload.enabled: "false"
          debezium.enabled: "true"
          debezium.compat: "3.5"
          debezium.topic.prefix: shop
      - id: kafka
        type: destination
        plugin: builtin:kafka
        settings:
          servers: kafka:9092
          topic: unused
          acks: all
        processors:
          - id: enc
            plugin: debezium.encode
            settings:
              debezium.compat: "3.5"
              debezium.extended.headers.enabled: "true"
```

This is the shape the end-to-end diff runs (see below); with Avro, start Conduit with
`--schema-registry.type confluent` pointed at the registry your consumers use.

Requirements checked when the pipeline starts (the codes are in the runbook above):

- the source is the built-in Postgres connector (a standalone one is refused: records would cross the plugin
  protocol and lose int64 and bytes fidelity), and so are all processors before the encoder;
- `debezium.encode` is the last processor on the path to the destination and has no `condition`;
- the destination declares it reads message plans (the Kafka destination does, from the release that adds
  `conduit.capability.messages.version`);
- the dead-letter queue halts on the first failed record (`window-size: 1`, `window-nack-threshold: 0`, the
  default).

Requirements that are **not** checked at start, and where each is enforced instead:

- the Kafka destination's `acks` must be `all`. Nothing checks it when the pipeline starts. The destination refuses to
  write a message plan otherwise and fails with `KAFKA_ACKS_REQUIRED` on the first plan record. The design
  plans a `pipelines validate` rule (`debezium.acks_all_required`); it is not built.
- for Avro, the engine's schema registry must be a Confluent one (`--schema-registry.type confluent`). Nothing checks it
  when the pipeline starts. The encoder refuses a registry of another type with `debezium.registry_not_confluent` on the
  first Avro record.

## Debezium versions

`debezium.compat` (on the source and on the encoder, the same value) selects the output shape at the points where
Debezium's output changed.

| `debezium.compat` | Debezium versions | Verified against |
| --- | --- | --- |
| `2.6` | 2.6.0.Beta1 to 3.0.4 | real Debezium 2.7.4 |
| `3.5` | 3.5 and later | real Debezium 3.7.0 |

`3.0.5` (the Avro `snapshot` enum change, DBZ-8496) and `pre-2.6` are refused with `debezium.config_invalid`:
there is no capture to verify them against.

## The encoder's settings

| Setting | Default | Notes |
| --- | --- | --- |
| `key.converter`, `value.converter` | `avro` | `avro` or `json` |
| `key.json.schemas.enable`, `value.json.schemas.enable` | `true` | JsonConverter `schemas.enable` |
| `json.decimal.format` | `BASE64` | `BASE64` or `NUMERIC` |
| `tombstones.on.delete` | `true` | a delete is followed by a tombstone with the same key |
| `schema.subject.name.strategy.key` / `.value` | `TopicNameStrategy` | also `RecordNameStrategy`, `TopicRecordNameStrategy` |
| `schema.auto.register` | `true` | `false` only together with `schema.use.latest` |
| `schema.use.latest`, `schema.latest.cache.ttl.sec` | `false`, `-1` | uses the subject's latest schema when it is the schema Debezium would register; a different one fails with `debezium.latest_schema_mismatch` |
| `debezium.extended.headers.enabled` | `false` | the four `__debezium.context.*` headers; Debezium 3.3 and later enable them by default |
| `header.converter` | `SimpleHeaderConverter` | the only value verified |
| `debezium.compat` | `3.5` | see above |

Settings Conduit does not implement (`avro.connect.meta.data=false`, `avro.enhanced.schema.support`,
`avro.scrub.invalid.names`) fail at configure time with the setting's path. Conduit never writes Schema Registry
subject configuration; the registry's compatibility rules apply as for Debezium.

## What the output contains

- The Debezium envelope on `<prefix>.<schema>.<table>`, with `before`, `after`, `source`, `transaction`, `op` and
  the timestamps, the key from the primary key (composite keys included), and Debezium's types for decimals,
  time types, JSON, arrays, enums, UUIDs and bytea.
- A delete is the delete event plus a tombstone. A primary-key update is a delete (header `__debezium.newkey`),
  a tombstone (same header) and a create (header `__debezium.oldkey`).
- A NULL in a column that has a DEFAULT is written as the default, as Debezium does.
- With `debezium.extended.headers.enabled`, `__debezium.context.connectorLogicalName`, `taskId`, `connectorName`
  and `runId` on every table message.
- The encoder can build `<prefix>.message` events from logical decoding messages, but the source does not emit them
  yet; see [Logical decoding messages](#logical-decoding-messages-fail-closed).

## Status today

| Piece | State |
| --- | --- |
| `debezium.encode`: JSON and Avro, tombstones, primary-key changes, context headers, `op: m` events | built, byte-checked against real Debezium |
| Postgres source CDC records, composite keys, schema-qualified topics | built (`conduit-connector-postgres#499`), not yet released |
| Kafka destination message plans | built (`conduit-connector-kafka#361`), not yet released |
| Start-time placement checks | built |
| Snapshot (`op: r`) in Debezium mode (planned 6c) | **not built**: use `snapshotMode: never` or resume from an imported Debezium offset |
| Logical decoding messages from the source (planned 6b) | **not built; the source fails closed**: it fails with `debezium.logical_message_unsupported` on the first message and the pipeline retries in `Recovering`, unless `debezium.skipLogicalMessages` is on, which skips and loses them (below) |
| Truncate records, `tx_seq_m` position field | **not built**: the source does not emit `op: t`; the encoder refuses `op: t` with `debezium.operation_unsupported` |
| `<prefix>.transaction` topic | not produced (decided: the per-event `transaction` field is filled with `debezium.provide.transaction.metadata`) |
| `conduit migrate kafka-connect` rows for Debezium output shape (planned 9) | **not built**: the migrate rules do not rewrite for the Debezium output shape; every migration still carries the blocking `kc.output_shape_differs` note |

Until the Postgres and Kafka releases are in Conduit's `go.mod`, a pipeline that uses the mode is refused at start
(`debezium.encode_destination_unsupported` for a Kafka destination that does not declare plans).

## Logical decoding messages fail closed

Debezium writes every `pg_logical_emit_message` message to `<prefix>.message`. The source of this version cannot, so in
Debezium mode it does not run past one: it fails with `debezium.logical_message_unsupported`, and nothing at or after
the message is acknowledged.

What the pipeline does next: the engine treats the error as recoverable, so the pipeline does **not** stop. It goes to
`Recovering`, restarts, reads the same message from the WAL and fails again, with backoff, until you change the
configuration. (Degrading it instead needs the code on the engine's fatal list; that is not done, and this page
describes today.) Nothing is lost while it loops: the message and everything after it stay in the WAL, and the slot
holds the WAL back, so a long loop grows the WAL on the database server.

| Symptom | Diagnosis | Remediation |
| --- | --- | --- |
| The pipeline is `Recovering` and its error names `debezium.logical_message_unsupported`, a message prefix and an LSN. | A session or application called `pg_logical_emit_message`. The message is already in the WAL, so restarting does not help, and neither does stopping new messages. The connector's own slot identity beacons (prefix `conduit.postgres.slot_identity`) are never refused. | Decide whether anything reads `<prefix>.message`. If nothing does: set `debezium.skipLogicalMessages: "true"` on the source connector, then restart the pipeline. The source reads the message again, skips it, and goes on with the changes after it. If something does, keep the pipeline as it is and keep Debezium for those consumers until the messages are supported. |

What the opt-in does to the message: it is **lost**. Each skipped message is logged at warn level with its prefix, LSN and
a running `skipped_total`, and is written nowhere, not to `<prefix>.message` and not to a dead-letter queue. The setting
stays on until you remove it, so later messages are skipped the same way; remove it to have them refused again. Before
Postgres 14 the server sends no messages to pgoutput, so none is refused and Debezium would not see them either.
Support for the messages themselves comes in a later release.

## Differences from Debezium that apply today

- The envelope timestamps (`ts_ms`, `ts_us`, `ts_ns`) are the encode wall clock; the Kafka record timestamp is
  send time. `source.version` is the configured emulated version.
- No snapshot, no heartbeat topic and no `<prefix>.transaction` topic.
- Incompatible DDL halts at the source's schema-drift policy instead of at the registry.
- Producer behavior (batching, compression, `acks`) is the Kafka destination's, not the Connect worker's.
- The delivery guarantee is at-least-once: after a crash the whole set of messages of a change is written again,
  so consumers can see the first messages twice, and in some replay orders a delete before its tombstone.
- Incremental snapshots and `signal.*` are not supported.
- Avro schema IDs are assigned by the registry in registration order. Messages written against the registry
  Debezium used reuse its schemas and IDs, so keys keep their partitions; against an empty registry the IDs, and
  with them the partition of a key, can differ.

The design lists the full set (D1 to D19) with each comparison rule.

## How it is verified

- `go test ./pkg/plugin/processor/builtin/impl/debezium`: every message of the committed real-Debezium captures
  (`tests/debezium/testdata/golden`, Debezium 2.7.4 and 3.7.0, four JSON settings and Avro) is rebuilt as the
  record the source emits and run through the encoder; key, value, headers and Avro schema IDs must equal the
  captured bytes.
- `tests/debezium/diff.sh <version> <converter>`: a real Conduit pipeline on a real Postgres, Kafka and Schema
  Registry, compared with the goldens by `goldendiff -stream-only`. It compares the streaming events; snapshot
  reads, the transaction topic and logical messages are dropped from the expected side and reported. All ten
  version and converter combinations reproduced the goldens when it was introduced.
- `.github/workflows/debezium-golden.yml`: re-captures the goldens from the pinned Debezium images weekly and
  fails if they stop reproducing.
