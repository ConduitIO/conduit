# Kafka Connect connector JAR host (preview): an opt-in JVM sidecar

## Summary

**Status: Proposed (2026-12-03).** Design only; no code is written until DeVaris accepts it and decides the items in
[Open decisions](#open-decisions-for-devaris).

Roadmap item (v0.23): "Kafka Connect connector JAR host (preview): an opt-in JVM sidecar over the plugin protocol,
never inside the engine, built on the existing Kafka Connect wrapper." The v0.23 deliverable is this design, approved.
The build lands in v0.24 (the roadmap line moves in the PR that accepts this doc).

The host lets a pipeline run an existing Kafka Connect source or sink connector JAR (Debezium, Aiven JDBC, others the
operator installs) as a Conduit connector, without Kafka, a Connect worker or a Connect REST API in the loop. It is
**one JVM per Conduit connector instance**, launched by the engine as a standalone plugin over connector protocol v3,
the same mechanism the WASM component host ADR
([20261203](../architecture-decision-records/20261203-wasm-component-host-out-of-process-wasmtime.md)) uses for its
host. The engine stays a static Go binary. No JVM is bundled in it.

Four findings from reading the real sources change the shape of the work. They are detailed under
[Context](#context-verified-2026-12-03).

1. **The existing wrapper (`conduit-kafka-connect-wrapper` v0.4.3) is a starting point, not a base to extend
   unchanged.** It speaks only `connector.v1`, which warns in v0.23 and is removed no earlier than v0.25. On the
   sink side it ignores the return value of `preCommit`, so it acks records the connector has not made durable
   (invariant 1). On the source side it drops tombstones without committing them (invariant 3) and it hard-fails on
   keys without a schema. The design keeps the repository and its tested pieces and rewrites the bridge.
2. **Kafka Connect's own runtime already defines the ack model we need.** `SubmittedRecords` keeps a deque of
   submitted records per source partition and commits the contiguous acked prefix. The host copies that model, with
   Conduit's ack in the place of the producer callback. That removes the wrapper's "acks must arrive strictly FIFO,
   one at a time" assumption.
3. **SMTs and converters run inside the JVM, in the host, for hosted connectors.** The `migrate` SMT pack
   (`pkg/kcmigrate/smt`) translates to Go processors and is correct only inside its oracle-proven subset. A hosted
   connector's `transforms` chain is exact by construction when the real `Transformation` classes run. The two
   mechanisms are mutually exclusive per connector, so no SMT is ever applied twice.
4. **Debezium connectors with a schema history (SQL Server, Oracle, Db2, MySQL) need a durable history store the
   wrapper never wired up.** The roadmap sells the host as the path to those databases, so this is the largest and
   riskiest piece. Debezium recovers history only up to the recovered offset
   (`AbstractSchemaHistory.java:112`), which makes a host-managed journal that is written before the ack safe. It has
   to fail closed when the journal and the position disagree.

Risk tier: this document is **Tier 2** as a design. The implementation PRs are tiered individually in
[Risk tier per PR](#risk-tier-per-pr); the bridge, the schema-history journal and the conformance work are Tier 1.

## Problem

`ROADMAP.md` promises Java teams "existing Kafka Connect connector JARs (v0.23)" and says the host is "the path to
Debezium-grade CDC for SQL Server, Oracle, Db2 and HANA, whose current connectors are trigger-based". Today:

- `ConduitIO/conduit-kafka-connect-wrapper` exists (Apache-2.0, last tag v0.4.3 on 2024-02, JDK 20, Unix only) and
  passes one Debezium Postgres integration test. It is not wired into the engine, the registry or `migrate`.
- `conduit migrate kafka-connect` reports every connector class it cannot translate as unsupported and blocking.
  Without a host, "keep it on Kafka Connect" is the only answer for the long tail of Connect connectors.
- The `adapter` registry tier is defined as "a bridge to another plugin ecosystem, such as the Kafka Connect wrapper"
  ([registry license and tier](20261008-registry-license-and-tier.md)) with nothing behind it.

The risk is not that the host is hard to start. It is that a host that acks early, drops a tombstone or loses a
schema history corrupts the pipelines of the people we are asking to migrate. This doc fixes the contract first.

## Constraints

- **Invariants 1 to 3 and 7 hold across the bridge** (ack only after durable downstream; positions monotonic and
  crash-safe; at-least-once is the floor; graceful shutdown, `kill -9` recoverable). Invariant 5 holds for any state
  the host keeps: a schema-history journal is state.
- **Never inside the engine** (roadmap item, and "no JVM" in the product principles). No cgo, no JNI, no embedded
  JVM.
- **Broker-neutral.** The host must not require Kafka, ZooKeeper or a Connect worker. A connector that itself needs
  a Kafka cluster (for example Debezium's Kafka schema history) is configured for that cluster by the operator, and
  that is the connector's own dependency.
- **Connector protocol v3 only.** Protocol v2 is deprecated (warns v0.23, removed no earlier than v0.24); v1 is
  removed no earlier than v0.25 (`docs/operations/plugin-protocol-deprecated.md`). A new host does not start on a
  deprecated protocol.
- **Fail closed** at every decision point: a missing or replaced history journal, a position the host cannot decode,
  a sink that returns offsets the host did not ask about, a connector class not on the operator's allowlist.
- **Operator-installed code only.** Connector JARs are installed by an operator. A pipeline author, or an API caller,
  can name an installed class and supply settings, nothing else (see
  [Security isolation](#security-isolation)).
- **Never gate it or restrict it.** The host and the glue are Apache-2.0 and in the open-source repos. What may be
  redistributed with them is a licensing question answered below.
- **No performance claims** without benchi runs. This doc makes none.
- Solo maintainer plus Claude: the PR plan assumes Tier 1 review is DeVaris with fresh context.

## Context (verified 2026-12-03)

Sources and versions are pinned so a reviewer can re-run each check.

### Kafka Connect API, `apache/kafka` tag 4.2.0 (commit `a18251ba`, 2026-02-10)

Read from a sparse checkout of `connect/api` and `connect/runtime`.

| Fact | Where |
| --- | --- |
| `SourceTask.poll()` may return `null` to let the runtime pause the task; `commit()` is an advisory hook ("Kafka Connect will record offsets automatically"); `commitRecord(record, metadata)` is called "when the callback from the producer client is received", and also when a record is filtered by a transformation or dropped on error, with null metadata | `connect/api/.../source/SourceTask.java:105,117,151` |
| `SourceTaskContext` has `configs()`, `offsetStorageReader()`, `transactionContext()` (since 3.3) and `pluginMetrics()` (since 4.1, **abstract**, no default) | `source/SourceTaskContext.java:36,41,23,47` |
| `OffsetStorageReader.offset(partition)` and `offsets(partitions)`: both return maps keyed by the connector's own opaque partition map | `storage/OffsetStorageReader.java:41,60` |
| `SinkTask.put` may return before the data is durable only if the task implements `flush` or `preCommit`; `preCommit(currentOffsets)` returns the offsets that are safe to commit, and an empty map means "do not commit" | `sink/SinkTask.java` (`put`, `flush`, `preCommit` javadoc) |
| `SinkTaskContext` has `offset`, `timeout`, `assignment`, `pause`, `resume`, `requestCommit`, `errantRecordReporter()` (default) and `pluginMetrics()` | `sink/SinkTaskContext.java:49-147,123` |
| `Transformation.apply(R)` and `Converter.fromConnectData` / `toConnectData` are the SMT and converter contracts | `transforms/Transformation.java:39,55`; `storage/Converter.java:56,82` |
| The runtime keeps `Map<partition, Deque<SubmittedRecord>>` and commits per partition only the contiguous acked prefix | `connect/runtime/.../SubmittedRecords.java` (fields at the top of the class; `submit` adds to the partition's deque) |
| The runtime calls `task.commitRecord` for dropped records and swallows `Throwable` from `commitRecord` and `commit`, logging it | `WorkerSourceTask.java:131-133,190`; `AbstractWorkerSourceTask.java:581-593` |
| Plugins are isolated by a child-first `PluginClassLoader` per plugin | `runtime/isolation/PluginClassLoader.java:8-17` |
| The built-in SMTs in 4.2.0: Cast, DropHeaders, ExtractField, Filter, Flatten, HeaderFrom, HoistField, InsertField, InsertHeader, MaskField, RegexRouter, ReplaceField, SetSchemaMetadata, TimestampConverter, TimestampRouter, ValueToKey | `connect/transforms/src/main/java/org/apache/kafka/connect/transforms/` |
| Kafka's own README says to develop with JDK 17 | `README.md:143` |

`SourceTaskContext.pluginMetrics()` matters. The wrapper builds against `connect-api` 3.6.1 (`pom.xml:18`), whose
`SourceTaskContext` has no such method. A connector compiled against 4.1 or later that calls it would fail on that
context. This is read from the interface definitions in both versions; it was not run (UNVERIFIED by execution).

### The existing wrapper, `ConduitIO/conduit-kafka-connect-wrapper` v0.4.3 (commit `cbb20b1b`)

Read in full for the paths below. Lines are in `src/main/java/io/conduit/` unless noted.

| Behavior | Where | Verdict against the invariants |
| --- | --- | --- |
| Speaks `connector.v1` | `src/main/proto/connector.proto:3` | Removed no earlier than v0.25 on the engine. Must move to v3. |
| One `ConcurrentLinkedQueue<Pair<SourceRecord, Record>>`; `onNext(ack)` polls the head and errors if the acked position differs from the head | `DefaultSourceStream.java:52,105-111` | Assumes strict FIFO, one ack at a time. An empty queue is a `NullPointerException` at `pair.right`. |
| `commitRecord(rec, null)` then `commit()` after **every** ack | `DefaultSourceStream.java:115-116` | Correct order for invariant 1 (after Conduit's ack), but one `commit()` per record. |
| Records with a null value are not queued and not committed | `DefaultSourceStream.java:93` | **Drops tombstones and deletes** that carry no value, with no coded error: invariant 3. Also never calls `commitRecord` for them. |
| A key without a schema throws `UnsupportedOperationException` | `SourceRecordConverter.java:42` | Stops the stream on schemaless keys. |
| Source position is the cumulative map of every source partition seen, as JSON | `SourcePosition.java`, `DefaultSourceStream.java:132` | Sound as a checkpoint shape. Unversioned, unbounded in partitions. |
| The task is created from `connector.taskClass()` and started with the raw connector config; `Connector.start` and `taskConfigs()` are never called | `ClasspathTaskFactory.java:42-44`, `SourceService.java:73,88` | Connectors that compute task config in `taskConfigs()` (JDBC source) get the unprocessed config. |
| Sink: one record per `put`, then `preCommit(Map.of(tp, offset))`, then the record is acked; **the returned map is ignored** | `DefaultDestinationStream.java:85-90` | **Acks before the connector says the offset is safe**: invariant 1. |
| Sink offset is `System.currentTimeMillis()`, partition 0, topic is the schema name | `DefaultDestinationStream.java:104-111` | Two records in one millisecond share an offset. Wrong for any sink that names output by offset. |
| `SinkTask.initialize` is never called | `DestinationService.java:72,108` | A sink that reads its context gets a null. |
| All connector JARs share one `-cp libs/*` classpath | `scripts/conduit-kafka-connect-wrapper` | One JVM per Conduit connector instance already isolates connectors from each other; version clashes inside one instance are the operator's. |
| Build: JDK 20, `connect-api` and `connect-json` 3.6.1, Apache-2.0 | `pom.xml:12-18`, `LICENSE` | JDK 20 is not an LTS. |

### What the engine gives a standalone plugin

- Standalone plugins get a **scrubbed environment**: `SkipHostEnv = true` and only a base list plus operator-allowed
  names (`pkg/plugin/connector/standalone/env.go:212`, config key `connectors.standalone.env.allow`). `PATH` and
  `HOME` pass; `JAVA_HOME` and `JAVA_TOOL_OPTIONS` do not unless allowed.
- Standalone plugins are **not** covered by the ambient-credentials policy
  ([ADR 20261012](../architecture-decision-records/20261012-operator-policy-for-builtin-ambient-credentials.md),
  "Standalone plugins are out of scope", #3043) or by the path checks in
  [ADR 20261021](../architecture-decision-records/20261021-deny-by-default-settings-and-outbound-access.md) (line 79:
  "Standalone connectors other than one named `file` are not path-checked"). A JVM sidecar can reach whatever the
  engine host can reach.
- Protocol v3 is current; v2 negotiates with a warning (`docs/operations/plugin-protocol-deprecated.md`).
- The source ack path delivers acks in ascending `nextAckSeq` order, one `Ack` call's positions at a time
  ([DBZ-2 correctness suite](20260726-dbz2-cdc-correctness-suite.md), Q4). Ack **call** order is not derived from
  position. The host tolerates any order for `commitRecord` (see
  [Design 3](#3-offsets-to-positions-and-the-ack-contract)). **The checkpoint is a different matter.** The
  cumulative-map position is safe only because the engine persists positions in ack-sequence order
  (`onPersistFlushed` drains by `nextAckSeq`). If a future ack path persisted an older position after a newer one,
  a restart would resume behind or, worse, with a partition map that does not match what was committed. That is an
  engine-side dependency of this design, pinned by the DBZ-2 engine-seam test for Property 3 and by the KC6 chaos
  case `RestartResumesFromLatestAckedPosition`, and it must be named in the PR description of any change to the
  engine's ack persistence.
- Source acks are bounded by
  [the bounded ack backlog design](20261130-bounded-source-ack-backlog.md) (40,000 positions). The host's own
  unacked deque is bounded the same way (see [Failure modes](#failure-modes)).
- Position decoding is a measured cost: on arch-v2, 94% of a 8.0-8.9 us per-record ack cost is position decoding
  ([20261130-cdc-position-encoding-and-the-ack-path](20261130-cdc-position-encoding-and-the-ack-path.md)). A position
  that grows with the number of source partitions pays that cost on every ack.

### Licensing sources (Maven Central POMs and upstream `LICENSE` files, 2026-12-03)

| Component | License | Source |
| --- | --- | --- |
| Apache Kafka (`connect-api`, `connect-json`, `connect-transforms`) | Apache-2.0 | `apache/kafka` 4.2.0 `LICENSE` |
| Debezium (Postgres, SQL Server, Oracle, MySQL, Db2) | Apache-2.0 | `debezium/debezium` `LICENSE.txt`; `debezium-connector-db2` 3.8.0.Alpha2 POM: "Apache Software License 2.0" |
| Aiven JDBC connector | Apache-2.0 | `aiven-open/jdbc-connector-for-apache-kafka` `LICENSE`; the repo already carries `libs/jdbc-connector-for-apache-kafka-6.8.0.jar` |
| Confluent JDBC, Elasticsearch and S3 connectors | Confluent Community License 1.0 | each repo's `LICENSE`; section 1.1 excludes use "for an Excluded Purpose", a competing hosted service |
| Confluent schema-registry | Confluent Community License, "except some modules such as the `client-*` and `avro-*` libs" (Apache-2.0) | `confluentinc/schema-registry` `LICENSE` header |
| Oracle JDBC `ojdbc11` 23.26.4.0.0 | Oracle Free Use Terms and Conditions (FUTC) | Maven Central POM |
| IBM Db2 JCC 12.1.5.0 | IBM International Program License Agreement (IPLA) | Maven Central POM |
| SAP HANA `ngdbc` 2.30.12 | SAP Developer License Agreement | Maven Central POM |
| Microsoft `mssql-jdbc` 14.1.0 | MIT | Maven Central POM |
| Debezium Oracle connector | depends on `ojdbc11` at compile scope | `debezium-connector-oracle` 3.8.0.Alpha2 POM |
| Debezium main repository connectors | Postgres, SQL Server, Oracle, MySQL, MariaDB, MongoDB, JDBC; **no HANA connector** | `gh api repos/debezium/debezium/contents` |

The legal reading of FUTC, IPLA and the SAP agreement is **UNVERIFIED**: only the license names were read from the
POMs. DeVaris should have counsel read them before anything beyond "the operator supplies the driver" is decided.

## Design

### 1. Sidecar, one JVM per connector instance

```mermaid
flowchart LR
    E[Conduit engine<br/>pure Go] -- "go-plugin handshake,<br/>connector protocol v3 (gRPC)" --> H
    subgraph JVM[One JVM per connector instance]
      H[Host: protocol v3 server]
      B[Bridge: offsets, acks,<br/>typed records]
      T[Transformation chain<br/>+ predicates]
      C[Connector JAR + deps<br/>operator-installed]
      J[(Schema-history journal<br/>local file, Debezium only)]
      H --- B --- T --- C
      C --- J
    end
    C <--> X[(Source or sink system)]
```

- The host is a standalone connector plugin: executable launcher script, go-plugin handshake, `grpc.health.v1`,
  `GRPCController.Shutdown`, `GRPCStdio` for logs. The wrapper already does the stdio piece
  (`plugin.GRPCStdio/StreamStdio`, README "Logging").
- One JVM per Conduit connector instance, so a crash, an OOM or a class-loading conflict takes down one connector,
  which the engine already restarts under the pipeline's retry policy. Connect's `PluginClassLoader` isolation is not
  needed inside the JVM and is not ported.
- **Distribution is separate from the engine.** The host is a registry entry at tier `adapter`, installed with the
  existing registry install flow. The operator installs a JRE (21 LTS) and drops connector JARs in
  `<host dir>/libs/`. The engine never loads either.
- The host is built against the newest `connect-api` (4.2.x) and implements every method of both context
  interfaces, including `pluginMetrics()`. Connectors compiled against older Connect APIs call only methods the new
  interface still has.
- **Maven coordinates, not fat JAR.** The host's own dependencies are shaded and relocated so they cannot clash with
  a connector's. Connector JARs and their dependencies load from `libs/` on the application class path.

### 2. The Connect API surface the host implements

Everything outside this table is refused with a coded error at `Configure`, not ignored.

| Connect API | Host behavior |
| --- | --- |
| `Connector` (`initialize`, `start`, `taskConfigs(1)`, `config()`, `validate`, `stop`) | **Called**, unlike the wrapper. `validate` backs Conduit's config validation and returns the `ConfigDef` as the plugin's parameter spec. `taskConfigs(1)` supplies the task config. `maxTasks` is fixed at 1: one Conduit connector instance is one task. If `taskConfigs(1)` returns more than one config, `Configure` fails with `kcjar.multiple_tasks_unsupported`. |
| `ConnectorContext.requestTaskReconfiguration`, `raiseError` | `raiseError` fails the stream with a coded error. A reconfiguration request restarts the plugin through the engine's normal error path. |
| `SourceTask` (`initialize`, `start`, `poll`, `commit`, `commitRecord`, `stop`) | Full. `poll` returning `null` or empty is a normal idle poll. |
| `SourceTaskContext` | `configs`, `offsetStorageReader` (served from the last acked position), `pluginMetrics` (see [Observability](#observability)). `transactionContext()` returns `null`. |
| `SourceConnector.exactlyOnceSupport`, `canDefineTransactionBoundaries`, `alterOffsets` | Not used. Connect exactly-once is a Kafka transaction feature, not a Conduit one. |
| `SinkTask` (`initialize`, `start`, `put`, `preCommit`, `flush`, `open`, `close`, `stop`) | Full, with the coverage rule in [Design 4](#4-the-sink-side). `open` and `close` get a single synthetic assignment. |
| `SinkTaskContext` | `configs`, `offset`, `timeout`, `assignment`, `pause`, `resume`, `requestCommit`, `errantRecordReporter`, `pluginMetrics`. |
| `ConnectRecord`, `SourceRecord`, `SinkRecord`, `Schema`, `Struct`, `Headers` | Bridge types (see [Design 5](#5-record-mapping)). |
| `Transformation`, `Predicate`, `Converter`, `HeaderConverter` | Run in the JVM (see [Design 6](#6-smts-converters-and-the-migrate-pack)). |
| `ConfigDef`, `ConfigProvider` | `ConfigDef` backs `Specify`. **`config.providers` is refused**: pipeline settings are untrusted and `FileConfigProvider` reads arbitrary files. |

Not implemented in v0.24, each refused with a coded error: Connect REST, `connector.client.config.override.policy`
overrides, `errors.tolerance=all` with a Kafka DLQ topic (Conduit's DLQ replaces it), exactly-once source.

### 3. Offsets to positions and the ack contract

This is the part with the invariants. It is Tier 1.

**Position.** A versioned, canonical document, bounded in size:

```text
{"v":1,"p":[{"s":{<source partition map>},"o":{<source offset map>}}, ...]}   // sorted by canonical partition JSON
```

- A position is the cumulative map of the latest offset of every source partition seen up to and including this
  record. That is the wrapper's shape, kept because the engine persists exactly one position (the last acked) and
  that one blob must restore every partition. The alternative, a short sequence number with the map in a host-side
  side table, moves checkpoint state outside the pipeline checkpoint (invariant 5), so it lost.
- `v` is checked on `Open`. A version the host does not know is `kcjar.position_version_unsupported`, a refusal.
  Position changes need a versioned migration and an upgrade test (CLAUDE.md, serialized formats).
- Size is bounded: more than `kcjar.max-source-partitions` (default 256) distinct source partitions is
  `kcjar.too_many_source_partitions`, the stream stops. The limit exists because position decode is a measured
  per-ack cost and because an unbounded map is an unbounded checkpoint. Debezium has one partition per connector; a
  multi-table JDBC source has a handful. The default is a proposal, to be set from a benchi run (UNVERIFIED).

**Reads.** The bridge follows Connect's `SubmittedRecords`: on each polled record, it appends to the deque of its
`sourcePartition`, updates the cumulative map, and emits the record with the new position. Records whose partition
or offset is `null` are legal in Connect; they are emitted with the unchanged position and still tracked, so
`commitRecord` is called for them in order.

**Acks.** On `Ack(positions)` the bridge marks those records acked. For each source partition it advances the
contiguous acked prefix of its deque, and for every record that leaves the front it calls
`commitRecord(record, null)` **in read order**. After the batch it calls `commit()` once. Nothing is committed that
Conduit has not acked (invariant 1, `// Invariant 1:` at the enforcement site, with a `// guard:` and a test that
fails without it). Acks may arrive in any order and in any batch size: a record acked before an earlier record of
its partition simply waits for the prefix. The wrapper's head-of-queue equality check is removed.

**Filtered records.** If a host-side SMT returns `null` for a record, Connect calls `commitRecord(preTransform,
null)` (`WorkerSourceTask.java:131-133`). The host does the same, but through the same deque: the record is marked
acked immediately and leaves only when every earlier record of its partition has. A filter never lets an offset
advance past an unacked earlier record.

**Tombstones and deletes.** A record whose value is `null` is a delete: it is emitted as an OpenCDC `delete` with
the key and no payload, never dropped. If the connector's `SourceRecord` has a `null` key as well, the record is
refused with `kcjar.record_without_key_or_value` and the stream stops (fail closed, coded, with the connector class
and source partition in the error). Dropping is the wrapper's behavior and is a data-loss bug. With Debezium's
default `tombstones.on.delete=true`, a row
delete is a `d` event followed by a tombstone, so one delete becomes two OpenCDC deletes of the same key. That is
at-least-once compatible and idempotent for key-based destinations; the docs say so, and `tombstones.on.delete=false`
is the operator's choice.

**`commit`/`commitRecord` failures.** Connect logs and continues (`AbstractWorkerSourceTask.java:581-593`). The
hooks are advisory and a failed hook means redelivery after restart, which at-least-once allows. The host logs,
counts (`conduit_kcjar_commit_errors_total`) and continues, but a hook that fails repeatedly for 5 minutes (default)
fails the stream, because for Debezium it means the replication slot is not advancing and WAL is retained without
bound.

**Restart.** `Open(position)` decodes the position, serves `OffsetStorageReader` from it, then calls
`Connector.start`, `taskConfigs`, `task.initialize`, `task.start`. A position that does not decode is
`kcjar.position_corrupt` and the plugin does not start. The host never starts "from the beginning" because a
position was unreadable (fail closed).

**Stop.** `Stop` signals `task.stop()`, drains the poll loop, and returns the last **read** position, as the
protocol requires. The engine then waits for the acks. The host calls `commit()` once more after the final ack.

**Why not call `commit()` per ack.** The wrapper does (`DefaultSourceStream.java:116`). For Debezium that is one
replication-slot flush per record. Once per ack batch is what Connect does on its flush interval. The cadence is
tuned with benchi, not here.

### 4. The sink side

- Conduit `Write(batch)` becomes `put(batch)` then `preCommit(currentOffsets)`.
- **`preCommit` semantics, stated exactly.** Connect's offsets are _the next offset to consume_, not the last one
  processed: the runtime builds the committable map as `msg.offset() + 1`
  (`WorkerSinkTask.java:536`, `apache/kafka` 4.2.0). The host therefore passes `currentOffsets` as last offset + 1 per
  `(topic, partition)`, and a record is **covered if and only if `record.offset < returned.offset(tp)`**, strictly
  less. A record whose offset equals the returned value is **not** covered. A partition missing from the returned map
  covers nothing. An empty map acks nothing. Reading the returned value as inclusive acks the last record before the
  connector has made it durable, which is invariant 1 broken by one. The wrapper does not do this arithmetic at all:
  it passes the record's own offset (`DefaultDestinationStream.java:86-89`) and ignores the result
  (`:85-90`). The uncovered tail stays pending and the host calls `preCommit` again on a timer
  (`kcjar.sink.flush-interval`, default 1 s) until every record is covered. Enforcement site:
  `// Invariant 1: ack only records the connector's preCommit covers (offset < returned)` with
  `// guard: sink-coverage-strict tests=SinkCoverageTest#recordAtReturnedOffsetIsNotCovered`.
  Tests: `SinkCoverageTest#recordAtReturnedOffsetIsNotCovered`, `#recordBelowReturnedOffsetIsCovered`,
  `#absentPartitionCoversNothing`, `#emptyMapAcksNothing`; the jqwik property
  `SinkCoverageProperty#neverAcksAtOrAboveReturnedOffset` over random offsets and random returned maps; and the
  chaos case `SinkPreCommitHoldsBackAckChaos` (a fixture sink whose `preCommit` lags `put` by N records: no ack
  may precede its coverage, and a `kill -9` between `put` and `preCommit` loses nothing).
- **A connector that never reports coverage cannot ack.** If a record is still unacked after
  `kcjar.sink.ack-timeout` (default 60 s), the host nacks it and the pipeline's error policy and DLQ apply
  (invariant 3). It does not ack, and it does not wait forever.
- `SinkRecord` carries `(topic, partition, offset)`. **Real offsets** are used when the record came from a Conduit
  Kafka source: the Kafka source's own topic, partition and offset travel in record metadata (the exact keys are
  fixed in KC4 from the Kafka connector's source, UNVERIFIED here). Otherwise the topic is `kcjar.sink.topic` or
  `opencdc.collection`, the partition is `0`, and the offset is a per-`(topic, partition)` **synthetic** counter.
- **Offset-keyed sink configurations are refused at `Open`.** Whether a sink is safe is a predicate on the connector
  class **and its settings**, not a property of the class. Both families that a class-level allowlist would admit use
  `(topic, partition, offset)` as identity in common configurations, and a synthetic counter that restarts lower
  overwrites earlier output silently:

  | Class and setting | Use of the offset | Verdict with synthetic offsets |
  | --- | --- | --- |
  | Confluent and Aiven JDBC sink, `pk.mode=kafka` | the offset is part of the primary key | **refused** |
  | Elasticsearch sink, `key.ignore=true` | `topic+partition+offset` is the document id | **refused** |
  | S3, HDFS and other storage sinks | offset in object names | **refused** (class not in the table) |
  | JDBC sink, `pk.mode` in `none`, `record_key`, `record_value`; ES sink, `key.ignore=false` | not used for identity | accepted |
  | any class not in the table | unknown | **refused** |

  The table is a **positive list**: a class or a mode not in it is refused, so a new offset-keyed mode in a future
  connector release is refused by default. The configurations above are the reviewer-confirmed and documented
  behavior of those connectors; they have not been run against the host (UNVERIFIED by execution until KC4).
  The check runs at `Open`, the enforcement site, and the same predicate runs at `Configure` for early feedback. A
  refusal is the coded error `kcjar.sink_needs_durable_offsets`, naming the class, the setting (config path) and the
  fix ("use `pk.mode=record_key`, or feed this sink from a Conduit Kafka source so real offsets are preserved").
  **The exception is a provably continuous offset:** when every record carries a real Kafka offset in its metadata
  for one stable `(topic, partition)` mapping, the host uses it, and offset-keyed modes are accepted, because the
  offset is the source's own and cannot restart lower. A record missing that metadata mid-stream stops the stream
  with `kcjar.sink_offset_missing`; the host never mixes real and synthetic offsets. There is no opt-in flag to
  accept a synthetic counter for an offset-keyed sink: that would be a data-loss path behind a switch (CLAUDE.md,
  October 2026 rules), and the state layer (v0.25) is the way to a durable counter.
  Tests (`// guard: sink-offset-gate tests=SinkOffsetGateTest#jdbcPkModeKafkaRefusedAtOpen`):
  `SinkOffsetGateTest#jdbcPkModeKafkaRefusedAtOpen`, `#elasticsearchKeyIgnoreTrueRefusedAtOpen`,
  `#unknownSinkClassRefusedAtOpen`, `#storageSinkRefusedAtOpen`, `#recordKeyModeAcceptedWithSyntheticOffsets`,
  `#realKafkaOffsetsAcceptOffsetKeyedModes`, `#missingOffsetMetadataMidStreamStopsTheStream`; and the chaos case
  `SinkSyntheticOffsetRestartDoesNotOverwrite` (restart the host between two batches against a real Postgres: with
  `pk.mode=kafka` the second `Open` is refused and the first batch's rows are unchanged).
- `ErrantRecordReporter.report(record, error)` returns a `Future`. The host turns a report into a **nack** of that
  record, carrying the connector's error as the reason, and acks nothing for it. The Future completes when the
  engine has taken the nack (routed to the DLQ or failed the pipeline per policy). A reported record is never
  silently skipped.
- `RetriableException` from `put` is retried with the host's bounded retry; any other exception fails the batch.
- On `Stop` the host calls `preCommit` until everything is covered or `ack-timeout` passes, then `stop()`. It never
  acks a record the connector has not covered.

### 5. Record mapping

- **Typed, not JSON-through-doubles.** The wrapper maps a `Struct` by serializing it with a schemaless
  `JsonConverter` and parsing the text into a protobuf `Struct` (`SourceRecordConverter.java:73-74`, the `STRUCT` case).
  Every number becomes a double and bytes become base64 text. Protocol v3 exists to carry int64, uint64, bytes and
  decimal exactly ([ADR 20261015](../architecture-decision-records/20261015-lossless-structured-values-protocol-v3.md)).
  The bridge maps Connect logical types to v3 values: `INT64` to int64, `Decimal` to decimal, `BYTES` to bytes,
  `Timestamp`/`Date`/`Time` to the OpenCDC time representation. A Connect type with no exact v3 equivalent is
  refused with `kcjar.unmappable_connect_type`; it is never rounded or coerced (invariant 6).
- **Schema.** The Connect `Schema` is carried as record metadata so a downstream schema-aware destination can use
  it. Schema-carrying converters (below) refuse reshaping SMTs unless they are the host's own.
- **Keys.** A `Struct` key is a structured key. A primitive key is raw bytes with a documented encoding. A schemaless
  key is accepted (the wrapper refuses it); its type follows the JSON value.
- **Debezium.** The wrapper's `DebeziumToOpenCDC` maps the Debezium envelope to OpenCDC operations
  (`DebeziumToOpenCDC.java`). It is kept, ported to typed values, and checked against real Debezium goldens by the
  `migrate` diff harness (`tests/debezium`, #3075).
- Headers, partition and timestamp of a `SourceRecord` are mapped to OpenCDC metadata. The current
  `KafkaToOpenCDC.java` does not reference headers at all (searched, none found); this is new work in KC3.

### 6. SMTs, converters and the `migrate` pack

There are two ways to run a Connect `transforms=` chain, and they must never both run for one connector.

| | `migrate` SMT pack (Go) | Host chain (JVM) |
| --- | --- | --- |
| Where | Conduit processors after the connector | `Transformation` classes inside the host, before the bridge |
| Exactness | only inside the oracle-proven subset; everything else blocking | exact by construction: the real classes run |
| Custom SMT JARs | impossible | works, if the JAR is in `libs/` |
| Applies to | native Go connectors that replace a Connect connector | connectors that stay on the host |

Rules:

- `migrate kafka-connect` decides per connector. If the class maps to a native connector, the SMT pack translates the
  chain to processors, as today. If the class stays on the host (the report says `kc.hosted_on_jar_host`), the
  `transforms`, `predicates` and `header.converter` settings are passed through to the host **unchanged**, and the
  pack emits no processors for them. A test asserts that no pipeline contains both a hosted connector and an
  SMT-pack processor derived from the same chain.
- The host chain order is Connect's: `poll` -> transforms (each with its predicate) -> bridge. A record dropped by a
  transform is acked through the deque (see Design 3).
- **Converters.** On a source, Connect runs `Converter.fromConnectData` to produce bytes for Kafka. The host has no
  Kafka, so the default is the typed bridge above, which needs no converter. The settings `key.converter` and
  `value.converter` are **accepted and ignored for data shape** with a note in the compatibility report, because
  Conduit downstream, not Kafka, defines the shape. An opt-in **converter-bytes mode**
  (`kcjar.converter.mode=bytes`) runs the configured converter in the JVM and emits raw bytes, which is what a
  downstream Kafka consumer expecting Avro with a Schema Registry magic byte needs. It is a separate PR (KC3b below)
  because it pulls a converter JAR, a Schema Registry client and, for Avro, the Apache-2.0 `avro-*` modules of the
  otherwise Confluent-Community-licensed schema-registry repository.
- The `migrate` pack's refusal of reshaping SMTs on schema-carrying converters (SMT pack decision 8) does not apply
  to hosted connectors, because the real SMT runs on the real Connect `Schema`.

### 7. Debezium schema history

Debezium MySQL, SQL Server, Oracle and Db2 connectors need a schema-history store; Postgres does not. The wrapper
never wired one. DBZ-7 in [the Debezium roadmap](20260722-debezium-compete-roadmap.md) calls this "real
engineering".

- Debezium ships `KafkaSchemaHistory` (`debezium-storage-kafka`) and `FileSchemaHistory`
  (`debezium-storage-file`); both paths exist at tag `v3.8.0.Alpha2`. The host supplies its own `SchemaHistory`
  implementation, set through `schema.history.internal`, that writes to a **journal file** under the plugin's data
  directory: append, `fsync`, one record per entry, each entry carrying the `source` and `position` Debezium already
  puts in a `HistoryRecord`.
- **Why a journal is safe.** `AbstractSchemaHistory.recover` replays only records at or before the recovered offset:
  `comparator.isAtOrBefore(recovered, stopPoints.get(srcDocument))` (`AbstractSchemaHistory.java:112`). History
  written ahead of the offset is ignored on recovery, so the rule is: **the journal entry is durable (fsync) before
  the record that depends on the DDL is emitted**, so the journal always contains at least what the acked position
  needs. The checkpoint stays the Conduit position; the journal is a log that is only ever read up to it.
- **Fail closed on mismatch.** The position carries `h`, the journal's generation id and the byte length and hash of
  the prefix the position depends on. On `Open`, a missing journal, a different generation, or a prefix whose hash
  does not match is `kcjar.schema_history_missing` / `kcjar.schema_history_mismatch`, and the plugin does not start.
  It does not recreate the history and it does not re-snapshot (CLAUDE.md: "a state it did not create").
  This is the case of a pod restarted on a fresh volume with the position surviving in the Conduit database.
- Atomicity with the checkpoint (invariant 5): the journal is append-only with a length-prefixed, checksummed
  record format, written and synced before use, and truncated on recovery only at the first torn record. A
  `kill -9` mid-append leaves a torn tail the reader discards, because no position can reference it yet.
- The journal is local state under the engine's data directory (same placement rule as `badger.path`); on
  Kubernetes it needs a PersistentVolume. That requirement is stated in the docs and checked at `Configure`
  (`kcjar.history_dir_not_writable`).
- **Scope.** v0.24 supports Debezium Postgres first (no history), then SQL Server (the roadmap's first target).
  Oracle and Db2 each add driver supply, LogMiner or ASN setup and CI containers, and are estimated separately
  (see [Effort](#effort-estimate)). HANA has no Debezium connector in the main repository; which Connect connector
  is meant for HANA is **UNVERIFIED** and the roadmap sentence needs correcting.

### 8. Engine integration

- **Registry.** The host is one registry entry (`kafka-connect-host`, tier `adapter`). Each hosted connector is not
  a registry entry; the pipeline config names the host plugin and a connector class:

  ```yaml
  connectors:
    - id: orders-src
      type: source
      plugin: kafka-connect-host
      settings:
        kcjar.connector.class: io.debezium.connector.postgresql.PostgresConnector
        database.hostname: ...
  ```

- **Operator config.** `connectors.kafkaconnect.allow-classes` (list of installed connector classes). A class not on
  the list is refused with `kcjar.class_not_allowed` before any JVM starts. `connectors.standalone.env.allow` gains
  `JAVA_HOME` for the host's launcher only if the operator sets it; the launcher otherwise resolves `java` from `PATH`
  (passed by `env.go`).
- **Errors.** Stable codes for each refusal, with the failing config path and a fix, as for every user-facing error:
  `kcjar.jvm_not_found`, `kcjar.jvm_version_unsupported`, `kcjar.class_not_allowed`, `kcjar.class_not_found`,
  `kcjar.config_invalid` (wraps the connector's `ConfigException` with the key), and those named above.
- **CLI.** Any new command or flag ships `--json`. `conduit connectors` shows the host's `adapter` tier and the
  delivery-semantics note.
- **`migrate`.** Rule data marks the classes that stay hosted (`kc.hosted_on_jar_host`) and keeps classes with a
  native replacement on the native path.

### 9. Licensing and what is redistributed

| Item | Redistribute in Conduit artifacts? | Why |
| --- | --- | --- |
| Host code, protocol stubs | Yes, Apache-2.0 | ours |
| `connect-api`, `connect-json`, `connect-transforms`, `connect-runtime` classes the host needs | Yes, with the Kafka `LICENSE` and `NOTICE` | Apache-2.0 |
| Debezium connectors | **Not bundled by default.** Offered as a documented download by version, with a `NOTICE` | Apache-2.0 allows bundling; not bundling keeps the image small, avoids shipping a connector version we do not test, and keeps one clear support line |
| Aiven JDBC connector | Not bundled by default; the test fixture only | Apache-2.0, same reasoning |
| Confluent JDBC / Elasticsearch / S3 connectors | **No.** Operator supplies | Confluent Community License 1.0: free to use and distribute, but section 1.1 bars an "Excluded Purpose", a competing hosted service. Shipping it in our images would put every downstream hoster of Conduit under that clause. The project also does not put restricted code in open-source repos |
| Oracle `ojdbc11` | **No.** Operator supplies, or an installer step shows the FUTC terms and downloads from Maven Central | FUTC reading is UNVERIFIED (see above) |
| Db2 JCC, SAP `ngdbc` | **No.** Operator supplies | IPLA and SAP Developer License are not open-source licenses |
| `mssql-jdbc` | Yes if needed (MIT); not required by the host | MIT |
| JRE | Not bundled in the engine. A container variant (`conduit:<version>-jvm`) bases on a JRE image | the base image's own license applies; **UNVERIFIED** here, to be checked when the image is chosen |

A CI gate (KC8) lists every file in each published artifact with its license from the POM or `LICENSE` and fails on
a license outside an allowlist (Apache-2.0, MIT, BSD-2/3, EPL-2.0). This is not legal advice; the table records what
the license files say, and the open decision asks DeVaris to confirm the Oracle, IBM and SAP lines with counsel.

### Security isolation

The threat model is the one the ADRs already use: **pipeline settings are untrusted input** (ADR 20261021), and the
installed connector code is trusted because an operator installed it.

- **No sandbox inside the JVM.** The Java Security Manager is not a usable boundary (JEP 411 deprecated it and it is
  removed from current JDKs; this is background knowledge, not re-verified here). A connector JAR is arbitrary code
  with the host's privileges. Isolation is therefore at the OS level: separate process, scrubbed environment
  (`env.go:212`: no engine secrets, no cloud credentials unless the operator allows the names), the engine's data
  directory not readable by a hosted connector except its own journal directory, and, in containers, a read-only root
  filesystem plus a dedicated user. The deployment guide ships a container profile; an engine-level sandbox for
  standalone plugins is out of scope (#3043).
- **Network.** The standalone dial guard does not cover a JVM sidecar (ADR 20261012 and 20261021 exclude standalone
  plugins). The docs say so and recommend network policy at the platform level. A hosted Debezium connector must be
  able to reach its database; the host cannot tell that from a metadata-service request.
- **What a pipeline author can do.** Name an allowlisted class, pass `ConfigDef` keys. **Refused outright:**
  `config.providers`, `plugin.path` and any path- or URL-valued key that names a class or JAR location, and the
  settings Kafka documents as an RCE class through Connect (CVE-2023-25194, "Possible RCE/Denial of service attack
  via SASL JAAS JndiLoginModule configuration using Apache Kafka Connect API", listed on
  `kafka.apache.org/community/cve-list`). The host rejects `sasl.jaas.config` values that name `JndiLoginModule` and
  the `*.jaas.config` families the connector class does not need. JDBC URLs carry driver properties that have been
  RCE vectors in other drivers; a per-class denylist for JDBC URL properties is part of KC7 and the list is
  **UNVERIFIED** against the exact drivers until then.
- **Secrets.** Connection settings come from the pipeline config like any connector's. They reach the JVM as
  environment or process arguments only through the launcher's own mechanism; the host reads them from the
  `Configure` call, never from the command line, so they are not visible in `ps`.
- **Supply chain.** The host's artifact and its dependency set are pinned, signed at publish (registry keyless
  signing, [registry MVP](20260713-connector-registry-mvp.md)), with an SBOM. Operator-supplied connector JARs are the
  operator's responsibility; the host logs the SHA-256 of every JAR it loads at start.

## Alternatives considered

| Alternative | Why it lost |
| --- | --- |
| **Embed a JVM in the engine** (JNI or cgo, or a GraalVM native-image connector) | Breaks "never inside the engine": cgo ends the static binary and cross-compile-for-free, a JVM fault is a process fault for every pipeline, and it changes the engine's security surface. The roadmap item already excludes it. |
| **One shared JVM that hosts many connector instances** (a Connect worker without Kafka) | It reintroduces a worker: a crash or OOM takes every hosted connector, class-path conflicts between connectors need `PluginClassLoader`, resource limits are per JVM not per pipeline, and the engine's restart-per-instance model no longer maps to a process. The memory cost of one JVM per instance is the price; it is measured in v0.24 (UNVERIFIED) and, if it proves too high, the answer is a smaller default heap, not a shared JVM. |
| **Run a real Kafka Connect worker and read its output through Kafka** | Every ack and offset flows through Kafka topics, so invariant 1 would be "acked by the Connect producer", not "durable downstream in Conduit". It needs a broker, which defeats broker-neutral, and Connect's offset topic is an external state store we do not own. |
| **Debezium Engine (`io.debezium.engine`) embedded directly** | Debezium only. It does not run the long tail of Connect connectors that the roadmap names, so it would need a second host for those. The bridge, journal and ack design here also serve a Debezium-only host, so nothing is lost by hosting the Connect API. |
| **Extend the wrapper unchanged** | The four findings in the Summary: protocol v1, ack-before-durable on sinks, dropped tombstones, FIFO assumption. Each is a rewrite of the area the change touches. The repository, build, tests, Debezium envelope mapper and Postgres integration test are kept. |
| **Rewrite the Connect API in Go** | Not feasible; connectors are Java binaries compiled against the Java API. |

## Failure modes

For a data-path change, the question is answered before the code: crash, partition, duplicate, reorder, malformed
input, disk full.

| Case | What happens | Test |
| --- | --- | --- |
| `kill -9` the JVM mid-poll | Engine sees a plugin exit and restarts under the pipeline retry policy; `Open(lastAckedPosition)` resumes. Unacked records are redelivered (at-least-once). Nothing was committed to the source that Conduit had not acked. | chaos: SIGKILL the host, assert no loss and bounded duplicates |
| `kill -9` the engine | The plugin exits with its parent (go-plugin). Resume from the persisted position. | chaos |
| `kill -9` between `commitRecord` and the engine persisting the next position | `commitRecord` ran only after the ack, so the source retained nothing it should not have released; on resume Debezium re-reads from the recovered offset. Duplicates possible, loss not. | chaos, Debezium slot LSN assertion |
| Torn journal append | Reader discards the torn tail; no position can reference it | kill-mid-write recovery test (mandatory, invariant 5) |
| Journal missing or replaced; position survives | `kcjar.schema_history_missing`; does not recreate or re-snapshot | external-state case |
| Position survives, source replication slot or binlog position is gone | The connector's own failure surfaces as a coded error; the host does not start over. Per [the Oct 2026 postmortem rules](../postmortems/20261021-data-loss-and-process-failures.md): an expected-failure entry until the Debezium Postgres recreate path is verified | external-state case |
| Duplicate delivery from the connector | Allowed; at-least-once. Destinations handle idempotence per their claims | acceptance v2 |
| Acks out of order or in large batches | Handled by the per-partition prefix; commit only on prefix advance | property test (rapid is Go; the Java side uses jqwik, a new test dependency justified in KC3) |
| Poison record (unmappable type, key and value both null) | Coded error, stream stops; never dropped | unit and chaos |
| Unacked backlog grows (slow destination) | The host stops polling when the unacked deque reaches `kcjar.max-unacked` (default 40,000, matching the engine's bounded ack backlog) and resumes as acks arrive. Memory is bounded. | soak with a stalled destination |
| JVM OOM | Process exits, engine restarts it; the heap limit is explicit (`-Xmx` default) so the container limit is not the first signal | chaos |
| Disk full on the journal | `fsync` fails, the entry is not written, the record that depends on it is not emitted, the stream stops with `kcjar.history_write_failed` | fault injection |
| Connector hangs in `poll` | `task.stop()` from a separate thread; if `poll` does not return within `kcjar.stop-timeout` the JVM exits non-zero. The engine treats it as a plugin failure. | stop-timeout test |
| Sink: `preCommit` never covers a record | nack after `ack-timeout`; never acked | sink unit and chaos |
| Sink: `preCommit` returns exactly the offset of a record | that record is **not** covered (strict `<`); acked only when a later return passes it | `SinkCoverageTest#recordAtReturnedOffsetIsNotCovered` |
| Sink: offset-keyed mode with a synthetic counter after a restart | refused at `Open` with `kcjar.sink_needs_durable_offsets`; no overwrite | `SinkOffsetGateTest`, `SinkSyntheticOffsetRestartDoesNotOverwrite` |
| Engine persists an older position after a newer one | out of the host's control; resume would be behind. Pinned engine-side | DBZ-2 Property 3 seam test, `RestartResumesFromLatestAckedPosition` |
| Sink: connector throws mid-batch | batch fails, nacks, DLQ per policy | sink unit |
| Operator installs a connector JAR that is not the version Debezium history expects | The journal's records name the connector version; a major mismatch is `kcjar.connector_version_changed` and refuses to start | journal unit |
| Hosted connector reads a file or URL it was not meant to | Not prevented inside the JVM; see Security isolation | documented residual risk |

## Upgrade and rollback

- **Host upgrade.** Position format `v:1` is read by every later host. A host release that changes it ships a
  versioned migration and an upgrade test: run N, create a pipeline with state, upgrade to N+1, verify resume
  (CLAUDE.md "Upgrade/downgrade"). Journal format has its own version byte, same rule.
- **Wrapper users.** Pipelines using the v0.4.3 wrapper over protocol v1 are unaffected until the engine removes v1
  (no earlier than v0.25). Their position is the wrapper's unversioned JSON. The host reads that shape as `v:0`
  during a deprecation window of two minor releases (announce, warn, remove) and rewrites it as `v:1` on the first
  ack. A wrapper position that does not parse as `v:0` fails closed.
- **Rollback.** A pipeline on host `v:1` positions cannot roll back to the wrapper (it cannot read `v:1`). The docs
  say so. Rolling back the host version works within one position version. Removing the host leaves hosted pipelines
  stopped with `kcjar.host_not_installed`, never silently running elsewhere.
- **Connector JAR upgrades** are the operator's. The journal records the connector version and refuses a major
  change that Debezium itself could not recover across.
- **Engine compatibility.** The host declares `minConduitVersion` and `minProtocolVersion` in its registry entry
  (3), per the index schema.

## Observability

- **Metrics** (Prometheus, from the host through the plugin's own metrics path once the connector observability item
  lands; until then in the host log and `inspect`): `conduit_kcjar_unacked_records`, `conduit_kcjar_polled_records_total`,
  `conduit_kcjar_commit_errors_total`, `conduit_kcjar_poll_seconds`, `conduit_kcjar_journal_bytes`,
  `conduit_kcjar_jvm_heap_used_bytes`, `conduit_kcjar_sink_uncovered_records`. The v0.23 connector observability
  item ([20261203-connector-observability-lag](20261203-connector-observability-lag.md)) defines the source-lag and
  CDC-slot-lag surfaces the host feeds.
- **`pluginMetrics()`** (Kafka 4.1+): the host implements it by registering the connector's metrics into the same
  registry, namespaced by connector id.
- **Logs.** JVM logs stream over `GRPCStdio`; the host sets the logger level from `CONDUIT_CONNECTOR_LOG_LEVEL`.
- **`conduit pipeline inspect`** shows stall reasons for `kcjar` pipelines: `waiting-for-acks`,
  `waiting-for-preCommit`, `poll-idle`, `history-journal-sync`.
- **Alerts and runbooks** under `docs/operations/` for each coded error and for: unacked backlog at the limit,
  commit errors, journal growth, JVM restarts. Symptom, diagnosis, remediation, as for the other alertable failures.

## Test plan

- **Unit** (Java, JUnit 5): offset tracker (prefix advance, null partition/offset, filtered records), position codec
  (round trip, `v:0` read, corrupt input), record mapper (each Connect type to its v3 value, refusal cases),
  `preCommit` coverage logic, config refusals (`config.providers`, JNDI).
- **Property tests** (jqwik, justified as the Java counterpart to `pgregory.net/rapid`): any interleaving and batching
  of acks yields commits in read order per partition and never past an unacked record; position round trip; journal
  append/read round trip with random truncation.
- **Acceptance v2 over the wire** against the host with the Aiven JDBC source/sink pair and a Debezium Postgres
  source: depends on the runner seam in [the Rust SDK preview](20261203-rust-sdk-preview.md) section 4 (a launched
  binary as `pconnector.SourcePlugin`). The case IDs are the contract (acceptance v2 section 5).
- **Chaos** (`tests/chaos`, SIGKILL, not SIGTERM): mid-poll, between ack and `commitRecord`, mid-journal-append,
  mid-sink-flush; assert invariants 1 to 3 on recovery against a real Postgres replication slot (`confirmed_flush_lsn`
  never ahead of the last acked LSN).
- **External-state suite** (`CLAUDE.md`: catalogue external-state failures): slot dropped, slot recreated, restored
  from snapshot, journal deleted, journal replaced by another generation, connector JAR swapped to another version.
  Cases that cannot be fixed yet stay as expected failures.
- **Debezium goldens**: the `tests/debezium` harness against real Debezium for the envelope mapping.
- **Upgrade/downgrade**: `v:0` to `v:1`, N to N+1.
- **Soak**: 24 h with a slow destination, goroutine and heap leak detection on both sides.
- **Fuzz**: the position decoder, the journal reader and the config validator, native Java fuzzing is not mature, so
  these run as Jazzer targets (UNVERIFIED availability in our CI; if not available, a deterministic corpus plus the
  property tests).
- **Guard mutation gate**: every `// guard:` in the Java bridge must have a test that fails when the guard is
  removed. The existing `tools/guardmut` is Go-only; extending it to the Java host is part of KC6, or the Java guards
  carry a manual mutation checklist until then, stated in the PR.
- **Performance**: a benchi reference pipeline (Debezium Postgres to file, JDBC to Postgres), medians with variance,
  committed configs. No throughput claim is made before it exists.

## Risk tier per PR

| PR | Scope | Tier | Why |
| --- | --- | --- | --- |
| KC1 | Rework the wrapper repository: rename if decided, JDK 21, `connect-api` 4.2.x, shading, CI | 2 | build and packaging, no data path |
| KC2 | Protocol v3 server, go-plugin handshake, `Specify`/`Configure` from `ConfigDef`, health, stdio, no records | 2 | contract implementation, no record flow; the protocol itself is unchanged |
| KC3 | Source bridge: tracker, position codec, commit rules, tombstones, null keys, typed mapping, JVM transform chain | 1 | ack, position, record flow, serialization |
| KC3b | Converter-bytes mode (optional) | 1 | record serialization |
| KC4 | Sink bridge: `put`/`preCommit` coverage, nack on timeout, errant reporter, offset gate and synthesis | 1 | ack path |
| KC5 | Debezium schema-history journal and fail-closed checks | 1 | state, atomicity, serialization |
| KC6 | Acceptance over the wire, chaos, external-state suite, goldens, guard gate | 1 | test infrastructure for Tier 1 invariants (the PR changes tests, but the tier follows the surface it certifies) |
| KC7 | Engine and registry integration: class allowlist, env, coded errors, `--json`, docs | 2 | CLI and config |
| KC8 | Packaging: container variant, NOTICE and license gate, runbooks, llms.txt and docs | 2 | docs-adjacent |
| KC9 | `migrate` rules for hosted classes and report entries | 2 | CLI and rule data |

## Open decisions for DeVaris

1. **Repository.** Rename and rework `conduit-kafka-connect-wrapper` in place (keeps history, issues, Apache-2.0),
   or start `conduit-kafka-connect-host` and archive the wrapper. **Recommend in place, renamed to
   `conduit-kafka-connect-host`** with a redirect; the commit history is the evidence trail for the tested pieces.
2. **Scope of "preview" for v0.24.** Debezium Postgres and the Aiven JDBC source and sink first, Debezium SQL Server
   second, Oracle and Db2 after the preview. **Recommend exactly that**, and correct the roadmap sentence about HANA
   (no Debezium HANA connector exists in the main repository).
3. **Sink gate.** A positive predicate on connector class and settings (the table in Design 4), enforced at `Open`:
   offset-keyed modes (`pk.mode=kafka`, `key.ignore=true`) and unknown classes are refused with
   `kcjar.sink_needs_durable_offsets` unless real Kafka offsets are provably continuous. No opt-in flag for a synthetic
   counter. **Recommend**; durable synthetic offsets wait for the state layer (v0.25).
4. **Position and journal shape.** The cumulative map with a 256-source-partition bound, and a host-managed journal
   file for Debezium history. **Recommend both**, with the limit to be set from a benchi run before the v0.24 cut.
5. **Protocol floor.** Host v3-only, with `v:0` wrapper positions readable for two minors. **Recommend**, since v1 is
   removed no earlier than v0.25.
6. **Licensing lines.** Not redistributing Confluent-licensed connectors, Oracle, Db2 and SAP drivers; Debezium and
   Aiven not bundled by default. **Recommend**, and **have counsel read FUTC, IPLA and the SAP Developer License**
   before any installer that downloads a driver ships.
7. **JVM baseline.** JRE 21 LTS minimum. Debezium's main branch compiles connectors to Java 17 and builds with 21
   (`debezium.java.connector.target` 17, `debezium.java.source` 21 in its `pom.xml`), Kafka develops on 17.
   **Recommend 21**; the host's own floor is the one decision, connectors may need less.
8. **Converter-bytes mode (KC3b)** in v0.24 or later. **Recommend later**: the typed bridge covers Conduit-to-Conduit
   and Conduit-to-warehouse paths; byte-compatibility for Kafka consumers is the Kafka destination's job with
   `avro.encode`.
9. **`maxTasks` fixed at 1.** Parallelism belongs to the scheduling layer and partition claims. **Recommend fixed
   at 1** and the coded refusal for connectors that return more task configs.
10. **Roadmap placement.** Move "Kafka Connect connector JAR host (preview)" from v0.23 to v0.24 in the PR that
    accepts this doc, keeping "design approved" as the v0.23 line. **Recommend**, so the roadmap states what the
    release contains.

## Effort estimate

**Model.** Agent-days (one day is 8 hours). Each PR is build days plus review. Review is 4 rounds for a Tier 1 PR and
2 for a Tier 2 PR, at 0.5 to 2 hours per round: Tier 1 is 0.25 to 1.0 day, Tier 2 is 0.125 to 0.5 day. No padding for
contingency; the range is the uncertainty. Build days are an estimate from the scope above, not a measurement.

| PR | Tier | Build (days) | Review (days) | Total (days) |
| --- | --- | --- | --- | --- |
| KC1 repository rework | 2 | 1 to 2 | 0.13 to 0.50 | 1.1 to 2.5 |
| KC2 protocol v3 server | 2 | 2 to 3 | 0.13 to 0.50 | 2.1 to 3.5 |
| KC3 source bridge | 1 | 5 to 6 | 0.25 to 1.00 | 5.2 to 7.0 |
| KC4 sink bridge and gate | 1 | 4 to 5 | 0.25 to 1.00 | 4.2 to 6.0 |
| KC5 schema-history journal | 1 | 5 to 6 | 0.25 to 1.00 | 5.2 to 7.0 |
| KC6 conformance, chaos, external-state | 1 | 4 to 5 | 0.25 to 1.00 | 4.2 to 6.0 |
| KC7 engine and registry integration | 2 | 2 to 3 | 0.13 to 0.50 | 2.1 to 3.5 |
| KC8 packaging, license gate, docs | 2 | 1 to 2 | 0.13 to 0.50 | 1.1 to 2.5 |
| KC9 `migrate` integration | 2 | 1.5 to 2.5 | 0.13 to 0.50 | 1.6 to 3.0 |
| **Total** | | **25.5 to 34.5** | | **27.1 to 41.0** |

Excluded: KC3b (converter-bytes mode, Tier 1, about 3 to 4 build days plus 0.25 to 1.0 review); per-database hardening
beyond Postgres and SQL Server (Oracle, Db2: about 3 to 5 days each for driver supply, setup docs and a CI container,
plus the journal behavior those connectors need); the runner seam in `conduit-connector-sdk` that KC6 depends on,
which is counted in the Rust SDK preview. **Revision after review.** The estimate is the reviewer's, 27 to 41 days,
adopted. KC1, KC2 and KC7 to KC9 were padded and are cut (KC1 3 to 2, KC2 4 to 3, KC7 4 to 3, KC8 4 to 2, KC9 4 to 2.5
build days at the high end). I also took the high ends of KC3 (7 to 6), KC4 (6 to 5), KC5 (8 to 6) and KC6 (7 to 5)
down so the total lands on the reviewer's figure. I do not fully agree with the KC5 and KC6 cuts: KC5 depends on
whether Debezium's recovery needs more than the offset-bounded replay verified here, and KC6 now carries the sink-gate
chaos case and the engine-order case added in this revision. They are left at the reviewer's figure and flagged as the
lines most likely to move up. The biggest swing is KC5: if Debezium's recovery needs more than the offset-bounded
replay verified here, it grows. The v0.23 cost of this document is not included.

## Verification ledger

| Premise | Status | Evidence |
| --- | --- | --- |
| Connect API methods and javadoc semantics | Verified | `apache/kafka` 4.2.0, files and lines in Context |
| Runtime commits per-partition contiguous acked prefix; swallows `commit`/`commitRecord` throwables | Verified | `SubmittedRecords.java`, `AbstractWorkerSourceTask.java:581-593` |
| Wrapper behavior (v1, FIFO check, tombstone drop, ignored `preCommit` result, offsets, no `taskConfigs`, no sink `initialize`) | Verified by reading | `conduit-kafka-connect-wrapper` v0.4.3 `cbb20b1b`, lines in Context. Not executed |
| A 4.1+ connector calling `pluginMetrics()` fails on the wrapper's context | Reasoned from interfaces, not run | UNVERIFIED by execution |
| Debezium recovery replays only records at or before the offset | Verified by reading | `AbstractSchemaHistory.java:112`, tag `v3.8.0.Alpha2` (`debezium-connector-common`) |
| Debezium ships file and Kafka schema-history storage | Verified | paths under `debezium-storage/` at that tag |
| Standalone plugins get a scrubbed environment | Verified | `pkg/plugin/connector/standalone/env.go:212`, `main` at `2fe12b8c` |
| Standalone plugins are outside the dial guard and ambient-credential policy | Verified by reading ADRs | ADR 20261012, 20261021 |
| License names for Debezium, Aiven, Confluent, ojdbc, JCC, ngdbc, mssql-jdbc | Verified | Maven Central POMs and upstream `LICENSE` files |
| Legal effect of FUTC, IPLA, SAP Developer License, Confluent Community License for our redistribution | **UNVERIFIED** | needs counsel |
| Which Connect connector is meant for HANA | **UNVERIFIED** | no Debezium HANA connector in the main repo |
| JVM memory per host instance; throughput; the 256-partition bound | **UNVERIFIED** | needs benchi |
| OpenCDC Kafka metadata key names for sink offsets | **UNVERIFIED** | to be read from the Kafka connector in KC4 |
| Sinks that name output by offset (S3, HDFS) and offset-keyed modes (`pk.mode=kafka`, `key.ignore=true`) | reviewer-confirmed, documented behavior; **UNVERIFIED** by running | |
| `preCommit` offsets are next-to-consume (offset + 1) | Verified | `WorkerSinkTask.java:536`, `apache/kafka` 4.2.0 |
| The checkpoint relies on the engine persisting positions in ack-sequence order | Verified by reading | DBZ-2 Q4 (`onPersistFlushed` drains by `nextAckSeq`) |
| Jazzer availability in CI; JRE base image license | **UNVERIFIED** | |
| CVE-2023-25194 title | Verified | `kafka.apache.org/community/cve-list` |
| A real Docker or JVM run | Not done this session | Docker not used; no JVM run. All Java findings are from source |

## Related

- [Debezium roadmap](20260722-debezium-compete-roadmap.md) (DBZ-1, DBZ-2, DBZ-7)
- [DBZ-2 CDC correctness suite](20260726-dbz2-cdc-correctness-suite.md)
- [Kafka Connect SMT pack](20261110-kafka-connect-smt-pack.md) and [migrate kafka-connect](20261012-migrate-kafka-connect.md)
- [Kafka Connect REST API compatibility](20261203-kafka-connect-rest-api-compatibility.md)
- [Acceptance suite v2](20261013-acceptance-suite-v2.md) and
  [SDK parity and the open plugin protocol](20261008-sdk-parity-and-open-plugin-protocol.md)
- [WASM component host ADR](../architecture-decision-records/20261203-wasm-component-host-out-of-process-wasmtime.md)
- [Bounded source ack backlog](20261130-bounded-source-ack-backlog.md) and
  [CDC position encoding](20261130-cdc-position-encoding-and-the-ack-path.md)
- [Registry license and tier](20261008-registry-license-and-tier.md)
- `docs/operations/plugin-protocol-deprecated.md`
- Roadmap: v0.23 (design approved), v0.24 (build) "Kafka Connect connector JAR host (preview)"
