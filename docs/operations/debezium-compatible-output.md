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
- the destination declares it reads message plans (the Kafka destination does, from connector v0.20.0, which
  `go.mod` pins, through `conduit.capability.messages.version`);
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
| Postgres source CDC records, composite keys, schema-qualified topics | built (`conduit-connector-postgres#499`), released in connector v0.25.0 (the built-in is v0.26.0) |
| Kafka destination message plans | built (`conduit-connector-kafka#361`), released in connector v0.20.0 (the built-in is v0.21.0) |
| Start-time placement checks | built |
| Snapshot (`op: r`) in Debezium mode (planned 6c) | **not built**: use `snapshotMode: never` or resume from an imported Debezium offset |
| Logical decoding messages from the source (planned 6b) | **not built; the source fails closed**: it fails with `debezium.logical_message_unsupported` on the first message and the pipeline retries in `Recovering`, unless `debezium.skipLogicalMessages` is on, which skips and loses them (below) |
| Truncate records, `tx_seq_m` position field | **not built; the source fails closed**: from connector v0.25.2 a `TRUNCATE` stops the source with `postgres.source.truncate_refused` unless `logrepl.allowTruncateSkip` is on, which skips it (Debezium's default, `skipped.operations=t`) and loses the truncated rows at the destination; the encoder refuses `op: t` with `debezium.operation_unsupported` |
| `<prefix>.transaction` topic | not produced (decided: the per-event `transaction` field is filled with `debezium.provide.transaction.metadata`) |
| `conduit migrate kafka-connect` for a Debezium Postgres connector (planned 9) | **built for the connector alone** (#3682, #3683): the pipeline is written in Debezium mode, with what it cannot reproduce refused by code (see [Migrating a Debezium Postgres connector](#migrating-a-debezium-postgres-connector)). A connector with `transforms` keeps the OpenCDC pipeline and the blocking `kc.output_shape_differs` note. It does not import Debezium's offset |

Both connectors are pinned in Conduit's `go.mod` (Kafka v0.21.0, Postgres v0.26.0), so the start checks accept the
Postgres, `debezium.encode`, Kafka path. The end-to-end diff ran on `main` at `5676af27` (Postgres connector
v0.25.0, Kafka connector v0.20.0) and all 14 jobs passed: Debezium 2.7.4 and 3.7.0 across `json`, `json-noschema`,
`json-txmeta`, `json-numeric`, `avro`, `messages-skipped` and `messages-refused`
([run 47707890768](https://github.com/ConduitIO/conduit/actions/runs/47707890768)). It used v0.25.0 and
v0.20.0, not the pinned versions; it has not been re-run on Postgres v0.26.0 and Kafka v0.21.0.
A Kafka destination that does not declare plans is still refused with `debezium.encode_destination_unsupported`.

## Migrating a Debezium Postgres connector

`conduit migrate kafka-connect` writes a connector of class `io.debezium.connector.postgresql.PostgresConnector` as a
pipeline in Debezium mode: the Postgres source with `debezium.enabled`, `debezium.topic.prefix` (from `topic.prefix`),
`snapshotMode: never`, `cdcMode: logrepl` and `sdk.schema.extract.*` off, and the `debezium.encode` processor on the
Kafka destination with `key.converter`, `value.converter`, `key.json.schemas.enable`, `value.json.schemas.enable`,
`json.decimal.format` and `tombstones.on.delete` from the converter and Debezium keys. The destination gets `acks: all`
and the pipeline the halting dead-letter queue (`window-size: 1`, `window-nack-threshold: 0`) whatever the config says,
because the start checks refuse anything else. The report says which key became which setting (`target.configPath`).

**Slot and publication.** The source always gets `logrepl.slotName` and `logrepl.publicationName` of
`conduit_<connector name>_<8 hex digits of its hash>` (at most 63 bytes, a valid Postgres identifier), never
Debezium's names and never the connector's defaults. Two migrated connectors on one database therefore never share
either, whatever they are called. Debezium keeps its own slot, which the overlap handoff needs.

**Fill the variables, and allow them.** Conduit expands a `${VAR}` in a pipeline file only for the names on its allow
list, so start it with `--env.allow` naming every variable of `secrets.env.template` (the template's header lists them
as one line). A pipeline that names another variable does not start.

**What the config cannot say, you fill in.** Debezium's version is not in a connector config, and the output differs
by version, so the pipeline sets `debezium.compat` on the source and the encoder to `${KC_<NAME>_DEBEZIUM_COMPAT}`
(`2.6` for Debezium 2.6 up to 3.4, `3.5` for 3.5 and later) and, when the config does not set
`extended.headers.enabled`, the encoder's `debezium.extended.headers.enabled` to
`${KC_<NAME>_DEBEZIUM_EXTENDED_HEADERS}` (`true` from Debezium 3.3, `false` before). A `key.converter` or
`value.converter` the connector does not set (the worker's, or Kafka Connect's default) is
`${KC_<NAME>_KEY_CONVERTER}` or `${KC_<NAME>_VALUE_CONVERTER}` (`json` or `avro`), because the encoder's own default
is Avro. Each is a blocking `kc.setting_required` note and a line of `secrets.env.template`. migrate does not guess.

**Where the pipeline starts is the one decision migrate does not make.** Debezium mode has no snapshot, and migrate does
not write a pipeline that imports Debezium's offset, so the pipeline starts at the consistent point of its own new
replication slot. The class's blocking `kc.resume_unavailable` note says so: stop Debezium before the pipeline has
started and the changes between its last event and that point are in neither topic. Use the overlap handoff
(`docs/design-documents/20261204-debezium-postgres-cutover-overlap-handoff.md`): start the pipeline while Debezium
runs, wait until Debezium's committed offset has passed the slot's consistent point, then stop Debezium. Changes in
the overlap reach the topics twice. `--accept-gaps` alone does not accept this note: it takes
`--accept-gap-code kc.resume_unavailable`, which writes the pipeline running and does not make the handoff.

**What is refused, each with its code and a fix.** Nothing is written as an approximation, and plain
`--accept-gaps` does not accept a refusal: the pipeline would run without the setting, so it would publish a column
the connector excluded or masked, or write other bytes, operations or topics. Each refusal carries
`kc.debezium_mode_refused` (the absent `plugin.name` note carries `kc.default_differs`), and
`--accept-gap-code kc.debezium_mode_refused` accepts them, next to `--accept-gap-code kc.resume_unavailable` for where
the pipeline starts. A refused converter is written as a variable on the encoder, so
accepting it still does not leave the encoder on its Avro default.

| Key | Refused when | Code |
| --- | --- | --- |
| `plugin.name` | `decoderbufs` or absent (the default). The output is verified against Debezium reading `pgoutput` | `kc.debezium_mode_refused` |
| `key.converter`, `value.converter` | not `JsonConverter`. The Confluent `AvroConverter` needs registry settings in Conduit's engine configuration, which migrate does not write | `kc.debezium_mode_refused` |
| `*.converter.replace.null.with.default` | `false`: the encoder always writes a column's default in place of NULL, as the converter does by default | `kc.debezium_mode_refused` |
| `*.converter.decimal.format` | the key and the value differ (an unset side is `BASE64`): the encoder has one `json.decimal.format` | `kc.debezium_mode_refused` |
| other `*.converter.*`, `header.converter` | any setting the encoder has no counterpart for; a header converter other than `SimpleHeaderConverter` | `kc.debezium_mode_refused` |
| `time.precision.mode`, `decimal.handling.mode`, `binary.handling.mode`, `interval.handling.mode`, `hstore.handling.mode` | not Debezium's default | `kc.debezium_mode_refused` |
| `skipped.operations`, `topic.delimiter`, `topic.naming.strategy`, schema and field name adjustment | not the default | `kc.debezium_mode_refused` |
| `provide.transaction.metadata` | `true`: the `<prefix>.transaction` topic is not produced | `kc.debezium_mode_refused` |
| `column.include.list`, `column.exclude.list`, `message.key.columns`, `message.prefix.*`, `include.unknown.datatypes` | set: the source has no such setting | `kc.debezium_mode_refused` |
| `snapshot.mode` | anything but `initial`, `never` and `no_data` | `kc.debezium_mode_refused` |
| `table.exclude.list`, `schema.include.list`, `schema.exclude.list`, their legacy `*.whitelist` and `*.blacklist` names, a `table.include.list` that is a pattern or spans schemas, an absent `table.include.list` | set: the source reads one literal table list and has no exclusion | `kc.debezium_mode_refused` (`kc.default_differs` for the absent list) |
| `heartbeat.*`, `topic.heartbeat.*`, `notification.*` (Debezium writes heartbeats and sink notifications to topics), `schema.refresh.mode`, a key migrate has no rule for (`post.processors`, a setting a later Debezium adds) | set | `kc.debezium_mode_refused` |
| `signal.*`, `incremental.snapshot.*`, `slot.stream.params`, `publish.via.partition.root`, `event.processing.failure.handling.mode`, `replica.identity.autoset.values` | set (the failure mode other than `fail`) | `kc.debezium_mode_refused` |
| every connector | the publication Debezium streams may carry a column list or a row filter (Postgres 15 and later), which migrate cannot read | `kc.publication_unverified` (blocking note); the cutover preflight reads the server, clears it, or refuses with `migrate.kafka_connect.debezium_publication_restricted` |
| `publication.autocreate.mode` | any value: Debezium uses the publication it finds, which can carry a column list or a row filter; the pipeline's own publication covers whole tables | `kc.debezium_mode_refused` |
| `producer.override.acks` | not `all` | `kc.delivery_semantics_differ` |
| converters set in the **worker** file | any but `ByteArrayConverter`: a worker converter is inherited by every connector, so it blocks them all | `kc.key_unsupported` |

A connector that sets `transforms` is not written in Debezium mode. Its transforms translate to processors on OpenCDC
records, which `debezium.encode` cannot read (it writes the final bytes from the source's descriptor), so its pipeline
stays the OpenCDC one, and the blocking `kc.output_shape_differs` note says why. Remove the transforms to get the
Debezium-mode pipeline.

## Logical decoding messages fail closed

> **Warning: the database's disk can fill.** While the pipeline is `Recovering` on this error, the replication slot holds
> back WAL on the **database server**: nothing past the message is acknowledged, so Postgres keeps every WAL segment from
> the slot's `restart_lsn` on, for as long as the loop lasts. Act on it the same day, and watch it on the database:
>
> ```sql
> SELECT slot_name, active,
>        pg_size_pretty(pg_wal_lsn_diff(pg_current_wal_lsn(), restart_lsn)) AS retained_wal
> FROM pg_replication_slots;
> ```
>
> `retained_wal` for the pipeline's slot (`logrepl.slotName`) grows while the pipeline loops, and `active` flips between
> `t` and `f` on each retry. Alert on it, and on free disk where the database's `pg_wal` lives.

Debezium writes every `pg_logical_emit_message` message to `<prefix>.message`. The source of this version cannot, so in
Debezium mode it does not run past one: it fails with `debezium.logical_message_unsupported`, which names the message
prefix and its LSN, and nothing at or after the message is acknowledged.

What the pipeline does next: the engine treats the error as recoverable, so the pipeline does **not** stop. It goes to
`Recovering`, restarts, reads the same message from the WAL and fails again, with backoff, until you change the
configuration. (Degrading it instead needs the code on the engine's fatal list; that is not done, and this page
describes today.) No change is lost while it loops: the message and everything after it stay in the WAL.

| Symptom | Diagnosis |
| --- | --- |
| `conduit pipelines list` shows `recovering`; `conduit pipelines describe <id>` has an error naming `debezium.logical_message_unsupported`, a prefix and an LSN. `retained_wal` grows. | A session or application called `pg_logical_emit_message`. The message is already in the WAL, so restarting alone does not help, and neither does stopping new messages. The connector's own slot identity beacons (prefix `conduit.postgres.slot_identity`) are never refused. |

**Decide first.** If anything reads `<prefix>.message`, do not continue: keep Debezium for those consumers until the
messages are supported. If nothing does, set `debezium.skipLogicalMessages: "true"` on the source connector and restart
the pipeline, as below. The source then reads the message again, skips it, and goes on with the changes after it.

What the opt-in does to the message: it is **lost**. Each skipped message is logged at warn level with its prefix, LSN
and a running `skipped_total`, and is written nowhere, not to `<prefix>.message` and not to a dead-letter queue. The
setting stays on until you remove it, so later messages are skipped the same way; remove it, using the same steps, to
have them refused again. Before Postgres 14 the server sends no messages to pgoutput, so none is refused and Debezium
would not see them either. Support for the messages themselves comes in a later release.

The steps differ by how the pipeline was created. Both sequences below were run against a real Conduit build, Postgres
and Kafka (the commands are in the pull request that added this page).

### The pipeline is provisioned from a YAML file (`--pipelines.path`)

A file-provisioned pipeline cannot be changed through the API (it is read-only there), and Conduit does not watch the
file in a normal run. The change takes effect when Conduit starts:

1. Add the setting to the source connector's `settings` in the YAML:

   ```yaml
   settings:
     # ... the existing settings ...
     debezium.skipLogicalMessages: "true"
   ```

2. Stop the Conduit process (SIGTERM; it exited in about 2 seconds with the pipeline `Recovering`) and start it again
   with the same flags:

   ```sh
   kill <conduit-pid>
   conduit run --pipelines.path ./pipelines   # plus the flags you started it with
   ```

   On start it logs `pipeline configs provisioned`, the pipeline goes to `running`, the source logs
   `debezium.skipLogicalMessages is on: skipping a logical decoding message`, and the changes after the message are
   delivered.

Do not use `conduit pipelines apply` for this. It refuses to touch a running pipeline unless
`--api.allow-live-restart-apply` is set, and the plan it printed for this file deleted and recreated the connectors
instead of updating the source. `conduit run --dev` (the hot-reload watcher) would pick the file edit up, but it is a
development mode and was not run for this page.

### The pipeline was created through the API

An API-created connector can only be changed while its pipeline is stopped, and a `Recovering` pipeline counts as running
(`pipeline.running`). A graceful `stop` works on a `Recovering` pipeline; `--force` was not needed.

1. Stop the pipeline:

   ```sh
   conduit pipelines stop <pipeline-id> --api.grpc.address <host:port>
   ```

2. Update the source connector. The update **replaces the whole connector config**, so send every setting, and send
   `plugin` too: leaving `plugin` out sets it to the empty string and the connector can no longer be updated or
   started. The API shows every setting value as `***` in a `GET`, and refuses `***` in an update that changes anything
   else, so send the real values (the connection URL included):

   ```sh
   curl -X PUT -H 'Content-Type: application/json' http://<host>:<http-port>/v1/connectors/<source-connector-id> -d '{
     "plugin": "builtin:postgres",
     "config": {"name": "<name>", "settings": {
       "url": "<real connection URL>", "tables": "...", "cdcMode": "logrepl", "...": "... every existing setting ...",
       "debezium.skipLogicalMessages": "true"}}}'
   ```

3. Start the pipeline:

   ```sh
   conduit pipelines start <pipeline-id> --api.grpc.address <host:port>
   ```

The pipeline goes to `running`, the source logs the skipped message, and the changes after it are delivered.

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
  version and converter combinations reproduced the goldens when it was introduced, with a Conduit binary built
  with `go mod edit -replace` onto what were then the unreleased branches of `conduit-connector-postgres#499` and
  `conduit-connector-kafka#361`. The commit SHAs of that run were not recorded. The branch heads on 2026-12-04 were
  `7ba2bc53` (postgres#499) and `222b97f2` (kafka#361); to reproduce, build with those and run
  `tests/debezium/diff.sh`. The Kafka change is in connector v0.20.0 and the Postgres change in connector v0.25.0.
  `go.mod` pins later versions of both (Kafka v0.21.0, Postgres v0.26.0); the run cited under _Status today_ passed
  on v0.20.0 and v0.25.0. `debezium-diff.yml` is manual.
- `.github/workflows/debezium-golden.yml`: re-captures the goldens from the pinned Debezium images weekly and
  fails if they stop reproducing.
