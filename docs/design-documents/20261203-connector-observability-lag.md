# Connector observability beyond the v0.21 counters: source lag, CDC slot and binlog lag, stall reasons, runbooks

## Summary

v0.21 gave every connector `conduit_connector_records_total`, `_errors_total`, `_bytes` and execution-duration series
(#3013). None of them says how far behind a source is. An operator who runs Postgres CDC cannot see that a replication
slot is pinning WAL until the disk fills, and an operator coming from Kafka Connect has no equivalent of consumer lag to
alert on. This document specifies:

- nine engine-owned metrics for how far behind the source is, how much the source system is retaining on Conduit's behalf,
  and whether the number is fresh;
- where each number comes from. Kafka consumer lag, Postgres slot lag and MySQL binlog lag can only be read by the
  connector, so this needs one **additive, optional** connector-protocol RPC, `Source.Lag` (module release v0.13.0, a
  minor bump). Record age is engine-derived and needs no protocol change;
- the label set and a hard cardinality bound;
- exposure in `conduit pipelines inspect`, `--json`, the API and MCP, including **stall reasons**, which carry over from
  #2990 and #3498;
- six runbooks under `docs/operations/` with alert rules.

Roadmap item: v0.23, "Connector observability beyond the v0.21 counters: source lag, CDC slot lag, and runbooks", and
"Destination ack reader, bounded retries (#2997) and bounded stop (#2990), and stall reasons in `inspect`". The
"lag" metrics also feed the v0.24 item "OpenTelemetry metrics and prebuilt Grafana dashboards"; the names chosen here are
the ones that item should map, not rename.

Risk tier: **Tier 1 overall.** The change touches the connector protocol and the source node. It adds no write path, and
the poller never touches acks, positions or checkpoints (see _Invariants_). Each PR carries its own tier in
_Effort estimate_; three of the eight are Tier 2.

## Context

### What exists today

- `pkg/foundation/metrics/measure/measure.go` defines the connector series. Their labels are `pipeline_name`, `plugin`,
  `type` and `component_id` (the connector instance ID). `docs/metrics.md` says the counters record that an error
  happened, never its message, so the cardinality is bounded. That is the rule this document keeps.
- The source ack backlog (#3446, `docs/operations/source-ack-backlog.md`) added `conduit_source_ack_backlog`,
  `_bytes`, `_wait_seconds` and friends. These say the pipeline is slower than the destination. They say nothing about the
  source system.
- `conduit pipelines inspect PIPELINE_ID` (`cmd/conduit/root/pipelines/inspect.go`) returns the pipeline, its connectors
  and the DLQ. `Connector.SourceState` in `proto/api/v1/api.proto` carries only `position`. There is no lag and no stall
  information, and `--json` marshals the protos with protojson.
- The protocol (`conduit-connector-protocol` v0.12.1, `proto/connector/v3/source.proto`) has `Configure`, `Open`, `Run`,
  `Stop`, `Teardown` and the lifecycle RPCs. `Run` is a bidirectional stream of records and ack positions. Nothing on it
  can carry health data without changing the hot message.
- Records carry `opencdc.createdAt` (when the record was created in the source system) and `opencdc.readAt`
  (`conduit-commons/opencdc/metadata.go`). The MySQL connector sets `createdAt` from the binlog event header timestamp
  (`cdc_iterator.go:538` at `conduit-connector-mysql` main). The binlog header timestamp has one-second resolution, so
  MySQL record age is coarse; `source-lag.md` says so.
- Built-in connectors (Postgres, Kafka) run in the engine process (`pkg/plugin/connector/builtin/registry.go`). MySQL is
  a standalone plugin, as are all community connectors. Any design that only works in-process fails for MySQL.

### What an operator needs

Kafka Connect operators alert on four things: consumer lag, task state, error rate, and "is anything moving". The last
one is where Conduit is weakest. A pipeline can be `running` with every destination write blocked, and today the only way
to tell is to read `conduit_source_ack_*` and the logs together.

### Premises verified against real software

Each row was run on 2026-12-03. Nothing here is from documentation alone.

| Premise | Server | Command | Result |
| --- | --- | --- | --- |
| `pg_replication_slots` exposes `confirmed_flush_lsn`, `restart_lsn`, `wal_status`, `safe_wal_size` and `active` for a logical slot | PostgreSQL 16.10 (`postgres:16-alpine`, `wal_level=logical`) | `select slot_name, active, wal_status, safe_wal_size, restart_lsn, confirmed_flush_lsn from pg_replication_slots` | `obs_slot\|f\|reserved\|\|0/151B520\|0/151B558` |
| Same on PostgreSQL 17, which adds `inactive_since`, `invalidation_reason`, `failover`, `synced` | PostgreSQL 17.9 (`postgres:17-alpine`) | column list of `pg_replication_slots` | 16 has 15 columns ending `conflicting`; 17 adds the four above |
| Byte lag is `pg_wal_lsn_diff(pg_current_wal_lsn(), confirmed_flush_lsn)`; retained WAL is the same against `restart_lsn` | 16.10 and 17.9 | after inserting 20,000 rows of about 200 bytes with no consumer | lag `6684016` B, retained `6684072` B (16.10); `6684008` and `6684064` (17.9) |
| **Byte lag is not zero on an idle source.** WAL that is not for this slot still moves the head | 16.10 | `pg_replication_slot_advance('obs_slot', pg_current_wal_lsn())`, then 5,000 more rows | lag `1671288` B immediately after, with nothing for the slot to deliver |
| `wal_status` reaches `lost` and then `safe_wal_size` and the retained bytes are NULL | 16.10 | `max_slot_wal_keep_size='32MB'`, 250,000 rows of about 400 bytes, `checkpoint` | both slots `lost`, `safe_wal_size` NULL, `pg_wal_lsn_diff(.., restart_lsn)` NULL |
| MySQL 8.0 has `SHOW MASTER STATUS` and `SHOW BINARY LOGS` (name, size, encrypted); **`SHOW BINARY LOG STATUS` is a syntax error on 8.0** | MySQL 8.0.46 (`mysql:8.0`, `--log-bin --gtid-mode=ON`) | each statement | `SHOW MASTER STATUS` returned `binlog.000003 624529 .. ed15d04b-..:1-8`; `SHOW BINARY LOG STATUS` returned `ERROR 1064 (42000)` |
| MySQL 8.4 reverses it: `SHOW BINARY LOG STATUS` works, **`SHOW MASTER STATUS` is a syntax error** | MySQL 8.4.11 (`mysql:8.4`) | each statement, plus `SHOW BINARY LOGS` | `binlog.000002 158`; `SHOW MASTER STATUS` returned `ERROR 1064 (42000)` |
| Kafka lag is committed offset against log end offset per partition | Apache Kafka 4.0.0 (`apache/kafka:4.0.0`, KRaft) | group `g1` consumed 100 of a partition, then 50 more produced, `kafka-consumer-groups.sh --describe --group g1` | `CURRENT-OFFSET 100`, `LOG-END-OFFSET 150`, `LAG 50`; at the head `LAG 0` |
| The slot query and `pg_current_wal_lsn()` need no special privilege | PostgreSQL 16.10 | the lag query as a role with only `REPLICATION`, and as a role with no attributes | both returned `s\|reserved\|0` |
| MySQL binlog position is a (file, offset) pair and the connector already carries it | `conduit-connector-mysql` main | `common/position.go` `ReplicationEventPosition{Name, Pos}` | present |
| The Kafka connector commits offsets to the broker under a consumer group, and `kadm` can compute lag from them | `conduit-connector-kafka` main, `franz-go/kadm v1.19.0` | `go.mod`; `kadm.Client.Lag` in `groups.go:1599` | present |

The following are **UNVERIFIED** and are called out where they matter:

- **UNVERIFIED:** that `kadm` lag for a group equals the CLI's `LAG` column above. The CLI was run; `kadm` was not. The
  test plan runs both against one broker and compares them.
- **UNVERIFIED:** `pg_current_wal_lsn()` on a standby. The Postgres PR must report `unknown` there, not a number.
- **UNVERIFIED:** the byte arithmetic for MySQL (our file and offset against the sum of later file sizes plus the head).
  The inputs (`SHOW BINARY LOGS` sizes, head position) were verified on 8.0.46 and 8.4.11; the sum was not run against a
  live connector. PR 6 tests it across a binlog rotation.
- **UNVERIFIED:** the `unreserved` (`at_risk`) state. The run went straight from `reserved` to `lost`; `unreserved` and
  `extended` were not observed, so their mapping rests on the PostgreSQL documentation. PR 5 must reproduce each state or
  say it could not.
- **UNVERIFIED:** `promtool` behaviour for the alert rules; none were written or run for this document.

## Constraints

1. Observability never changes delivery. The poller does not ack, does not hold any lock on the ack, persister or funnel
   paths, and a failed poll never fails or restarts a pipeline.
2. A number that the connector cannot compute is **absent**, not `0`. A zero lag means "at the head" and a false zero is
   the worst result an alert can get.
3. Cardinality is bounded by the number of connector instances, not by the data or the source system's shape. No metric
   is labelled by table, topic, partition, slot or consumer group.
4. The protocol change is additive and optional. An old plugin on a new engine, and a new plugin on an old engine, both
   work, and so does an in-process connector that does not implement the optional interface.
5. Open source in full. No lag feature, metric, runbook or alert rule is gated, in this document or after it.

## Decision

### Where each number comes from

| Signal | Source | Protocol change | Why |
| --- | --- | --- | --- |
| Record age (`now - createdAt` of the newest record read) | Engine, at the source node | none | The data is already on every record |
| Last read time | Engine | none | A timestamp the engine already has |
| Lag in records (Kafka) | Connector, over `Source.Lag` | yes | Needs the broker's end offsets and the group's committed offsets |
| Lag in bytes (Postgres WAL, MySQL binlog) | Connector, over `Source.Lag` | yes | Needs a query to the source system the engine has no credentials for |
| Lag in seconds | Connector, only when it can say it truthfully | yes | See _Time lag_ below |
| Retention bytes and state (slot WAL, binlog) | Connector, over `Source.Lag` | yes | Same |

The engine owns metric names and labels. A connector never names a metric; it fills a typed message and the engine maps
it. That keeps the cardinality rule enforceable in one place.

### The protocol change

Add one unary RPC to the v3 `SourcePlugin` service in `conduit-connector-protocol`. The proto below is a sketch of the
shape for review, not the final text.

```text
rpc Lag(Source.Lag.Request) returns (Source.Lag.Response);

message Lag {
  message Request {}
  message Response {
    // Each field is optional; absent means "this connector cannot say", never zero.
    optional int64  records = 1;
    optional int64  bytes   = 2;
    optional double seconds = 3;
    google.protobuf.Timestamp measured_at = 4;
    Retention retention = 5;           // absent when the source has nothing it retains for us
    repeated Scope scopes = 6;         // at most 20, largest lag first; inspect only, never a metric label
  }
  message Retention {
    optional int64 bytes = 1;          // WAL retained by the slot; binlog bytes from our file to the head
    State state = 2;
    string detail = 3;                 // raw source value, for inspect, e.g. the wal_status string
  }
  enum State { STATE_UNSPECIFIED = 0; STATE_OK = 1; STATE_AT_RISK = 2; STATE_LOST = 3; }
  message Scope { string name = 1; optional int64 records = 2; optional int64 bytes = 3; optional double seconds = 4; }
}
```

Why this shape and not a generic key-value map: a map of named doubles lets any connector invent a series name, and the
engine would then need an allow-list, which is a second registry to keep in step with the protocol. A typed message fails
at the compiler. The cost is that a new kind of measure needs a protocol addition, which is the right amount of friction
for a public contract.

Versioning (flagged per CLAUDE.md: "Never change `conduit-connector-protocol` without an explicit versioning discussion"):

- **Version bump: minor, v0.13.0, not a patch.** The RPC and its message types add API surface to
  `conduit-connector-protocol` (currently v0.12.1). On a v0 module semver puts added API in the minor number, so this is
  v0.13.0. It is additive on the wire and therefore not a protocol-version change (still v3), but it is a module minor
  release, and CLAUDE.md requires an explicit versioning discussion before any protocol change. This document is that
  discussion's proposal; it is **not** approved by being written. See open decision 1.
- **Remote plugins (gRPC).** gRPC returns `UNIMPLEMENTED` for an RPC the plugin does not serve, so an old plugin on a new
  engine reports "lag unsupported" and nothing else changes. An old engine never calls it, so a new plugin on an old
  engine is unaffected.
- **In-process connectors (Postgres, Kafka built in).** `UNIMPLEMENTED` does not apply: they are not called over gRPC.
  The Go interface `pconnector.SourcePlugin` (v0.12.1: `Configure` through `LifecycleOnDeleted`) is implemented by the SDK
  and by the engine's built-in adapters, so **adding `Lag` to that interface would break compilation for every
  implementer**, which this document therefore must not do. Instead:
  - the protocol module adds a **separate optional interface**, `pconnector.SourceLagger { Lag(context.Context,
    pconnector.SourceLagRequest) (pconnector.SourceLagResponse, error) }`, and leaves `SourcePlugin` unchanged;
  - the engine, and the gRPC server and client adapters, check for it with a type assertion
    (`l, ok := src.(pconnector.SourceLagger)`). Not implemented means "lag unsupported", counted as
    `reason="unsupported"`, exactly like the gRPC `UNIMPLEMENTED` case, so both paths produce the same result;
  - a built-in connector or plugin rebuilt against the new protocol module **has to implement nothing**: it compiles and
    runs unchanged. Only a connector that wants to report lag implements `SourceLagger`, and the SDK wraps it
    (`SourceWithLag`) so connector authors never see the protocol type;
  - wrappers and decorators on the engine's path (the built-in adapter, the sandbox, any middleware) must forward the
    assertion or lag would silently disappear for built-ins. A test enumerates every wrapper of a source plugin in
    `pkg/plugin/connector` and asserts `SourceLagger` passes through each (see the test plan).
- `conduit-connector-sdk` gains the optional `SourceWithLag` interface, which the SDK server detects by type assertion.
  A
  connector that does not implement it is unchanged. No connector is forced to move.
- The deprecation policy in CLAUDE.md (announce, warn, remove over two minor versions) is not triggered because nothing
  is
  removed.

### Engine metrics

All gauges carry `pipeline_name`, `plugin` and `component_id`. `component_id` is the connector instance ID, the same
space as `conduit_connector_records_total`, so dashboards join on it.

| Metric | Type | Extra labels | Meaning |
| --- | --- | --- | --- |
| `conduit_source_lag_records` | Gauge | none | Records the source holds that this pipeline has not acked. Kafka: sum over partitions of end offset minus committed offset |
| `conduit_source_lag_bytes` | Gauge | none | Bytes behind the source head. Postgres: WAL from `confirmed_flush_lsn` to the head. MySQL: binlog bytes from our file and offset to the head |
| `conduit_source_lag_seconds` | Gauge | none | Time behind the head, **connector-reported**, only where the connector can compute it |
| `conduit_source_record_age_seconds` | Gauge | none | Engine-derived: `now - opencdc.createdAt` of the newest record read. Not lag at idle; see below |
| `conduit_source_last_read_timestamp_seconds` | Gauge | none | Unix time of the last record read. Lets an alert tell idle from stuck |
| `conduit_source_retention_bytes` | Gauge | none | Bytes the source system keeps for this connector (slot WAL, binlog) |
| `conduit_source_retention_state` | Gauge | `state` in `ok`, `at_risk`, `lost` | `1` for the current state, `0` for the others, as `conduit_pipelines{status}` does |
| `conduit_source_lag_measured_timestamp_seconds` | Gauge | none | Unix time of the last successful `Source.Lag`. A stale value means the numbers above are stale |
| `conduit_source_lag_poll_errors_total` | Counter | `reason` in `unsupported`, `timeout`, `error` | Failed polls. `unsupported` is expected for old plugins |

**Cardinality.** Per source connector: 7 single-series gauges plus 3 `retention_state` series plus up to 3 counter
series is at most 13 series. There is no label whose value comes from the data. A test (below) enumerates every family
registered by the new code and fails if a label name outside the table appears or a label value set is unbounded. For
500 source connectors in one engine the worst case is 6,500 series, which is small next to the per-record histograms
already exported.

**What each connector reports.**

| Connector | records | bytes | seconds | retention | scopes |
| --- | --- | --- | --- | --- | --- |
| Kafka | `kadm` lag over the group | absent | `0` when records is `0`, else absent | absent | top partitions by lag |
| Postgres | absent | `pg_wal_lsn_diff(pg_current_wal_lsn(), confirmed_flush_lsn)` | absent | bytes: `pg_wal_lsn_diff(pg_current_wal_lsn(), restart_lsn)`; state from `wal_status` | none |
| MySQL | absent | binlog bytes from (file, offset) to the head, from `SHOW BINARY LOGS` and the head from `SHOW MASTER STATUS` (8.0) or `SHOW BINARY LOG STATUS` (8.4) | absent | bytes: head minus the oldest file Conduit still needs; state `lost` when that file is purged | none |
| Anything else | absent | absent | absent | absent | none |

`wal_status` maps as `reserved` and `extended` to `ok`, `unreserved` to `at_risk`, `lost` to `lost`. A `NULL` or unknown
string maps to `unspecified`, which the engine exports as absent, and the raw string goes to `detail`.

### Time lag, honestly

There is no cheap source-side "timestamp of the head" for Postgres or MySQL. The engine-derived
`conduit_source_record_age_seconds` is `now - createdAt` of the last record read, which equals the time lag only while
records are flowing. At idle it grows without bound although nothing is behind. Rather than export a number that is
wrong half the time under the name "lag", the doc exports it as **record age**, pairs it with
`last_read_timestamp_seconds`, and tells the runbook to alert on `lag_bytes` or `lag_records` first.
`conduit_source_lag_seconds` is exported only when a connector reports it, which today means Kafka at the head (`0`) and
nothing else. This is a deliberate narrowing: the alternative is a metric whose first operator-visible behaviour is a
false page on every quiet table.

The idle false positive is not only a time-lag problem. The verified Postgres row above shows `lag_bytes` of 1.6 MB
immediately after the slot was advanced to the head, because unrelated writes moved the head. The Postgres runbook
therefore alerts on lag **growth with `active = false` or no `last_read` progress**, and on `retention_state`, never on
an
absolute byte count alone.

### The poller

One poller per running source, owned by the source node's supervisor, calling `Source.Lag` every
`engine.source-lag-interval` (default 15 s, minimum 5 s, `0` disables). It:

- calls with a 2 s deadline on its own goroutine and its own gRPC call, never on the `Run` stream;
- takes no lock on `Ack`, the persister, the funnel or the position store;
- caches the last response, and exports the cache. A scrape never triggers a call, so a slow scrape endpoint cannot slow
  the source system;
- on error, keeps the old gauges, stops advancing `lag_measured_timestamp_seconds`, increments the error counter, and logs
  at most once a minute per source (the same rate-limit pattern the ack backlog uses);
- is cancelled with the source node, and a leaked goroutine is a failing test.

The connector side must run its query on a connection that is not the replication connection (Postgres) or the binlog
syncer (MySQL), so a slow or blocked query cannot stall decoding. It must not run more than one query at a time and must
honour the deadline.

### `inspect` and `--json`

`conduit pipelines inspect` gains, per source connector:

```json
{
  "lag": {
    "records": null,
    "bytes": 6684016,
    "seconds": null,
    "recordAgeSeconds": 4.2,
    "lastReadAt": "2026-12-03T22:10:01Z",
    "measuredAt": "2026-12-03T22:10:04Z",
    "stale": false,
    "retention": { "bytes": 6684072, "state": "RETENTION_STATE_OK", "detail": "reserved" },
    "scopes": []
  }
}
```

`null` means absent. `stale` is true when `measuredAt` is older than three poll intervals. The API adds
`Connector.SourceState.lag` as an additive message field; no existing field changes. The CLI text view prints the same
data as a short table, and every verb already supports `--json`, so nothing new is needed for the flag itself. The MCP
`inspect_pipeline` tool uses the same code path as the CLI (CLAUDE.md, MCP section), so it returns the same fields.

### Stall reasons

`inspect` gains a pipeline-level `stall` object, absent when the pipeline is making progress:

```json
{
  "stall": {
    "code": "pipeline.stall.destination_withheld_acks",
    "since": "2026-12-03T22:09:10Z",
    "connector": "dest-1",
    "evidence": ["conduit_funnel_destination_flush_linger_seconds", "pipeline.destination_withheld_acks"],
    "suggestion": "Lower sdk.batch.size or raise the destination's write rate. See docs/operations/pipeline-stalled.md."
  }
}
```

Evidence is computed at `inspect` time from state the engine already keeps; no new data-path state is added for it. The
reasons, in evaluation order:

| Code | Condition | Comes from |
| --- | --- | --- |
| `pipeline.stall.recovering` | status is `recovering` | pipeline status, with the recovery `cause` |
| `pipeline.stall.stopping_drain` | a stop is in progress and drain is waiting | bounded stop, #2990 |
| `pipeline.stall.source_ack_backlog_full` | `conduit_source_ack_backlog` at its bound | #3446 |
| `pipeline.stall.destination_withheld_acks` | the destination holds acks for an unfilled batch | #3498, **not on `main` yet**: this reason is registered with that PR, and the code is a dependency, not a promise |
| `pipeline.stall.dlq_blocked` | DLQ write in flight longer than its timeout | existing DLQ metrics |
| `pipeline.stall.unexplained` | `running`, `lag_records > 0` or `lag_bytes` growing, and no record read and no ack for 60 s, and none of the above | `last_read_timestamp` and the ack position |

Codes are stable strings, registered through `conduiterr.Register` the way `pipeline.*` codes are today, each with a
suggested fix and the runbook path. `unexplained` exists so that "I can't tell" is a coded answer and not a missing one.
The 60 s window is a constant, not configuration, until a real pipeline needs it changed.

### Runbooks and alerts

Each lives under `docs/operations/`, with symptom, diagnosis, remediation and example Prometheus rules, in the format of
`source-ack-backlog.md`:

| File | Covers |
| --- | --- |
| `source-lag.md` | generic: reading the five gauges, idle vs stuck, how to tell a slow source from a slow pipeline |
| `postgres-slot-lag.md` | slot lag, `inactive`, retained WAL, `wal_status`, `max_slot_wal_keep_size`, dropping a dead slot safely |
| `mysql-binlog-lag.md` | binlog lag, purge risk (`binlog_expire_logs_seconds`), `lost` |
| `kafka-consumer-lag.md` | consumer lag, rebalances, a stuck partition |
| `pipeline-stalled.md` | one section per `pipeline.stall.*` code |
| `source-lag-poll-failing.md` | the poller's own failure: `unsupported`, `timeout`, `error` |

Every alert rule shipped in a runbook is parsed by `promtool check rules` in CI, and each is exercised with
`promtool test rules` against synthetic series. A rule nobody ever evaluated is not documented as an alert.

### What the Postgres runbook must say, from the verified rows

- A slot that is `active = f` holds WAL until it is consumed or dropped. On 16.10 a 250,000-row burst under a 32 MB
  `max_slot_wal_keep_size` took both slots to `lost` within one checkpoint. `lost` is terminal: the data between
  `restart_lsn` and the head is gone and the connector must re-snapshot. The existing guard in postgres#447 refuses to
  resume on an invalidated slot; this document only makes the approach to `lost` visible.
- `at_risk` (`unreserved`) is the page. `lost` is too late.
- `lag_bytes` alone is not an alert. See the idle row above.

## Invariants

This change is read-only with respect to the data path. Stated so a reviewer can check it:

- Invariant 1 (ack only after durable handling): untouched. The poller has no access to the ack path. A test asserts the
  poller goroutine holds no reference to the ack or persister types.
- Invariant 2 (positions monotonic and crash-safe): untouched. No position serialization changes.
- Invariant 3 (at-least-once): a failing `Source.Lag` is not an error path of `Run`. A guard asserts a lag error cannot
  reach `Run`'s error channel.
- Invariant 6 (no silent mangling), applied to observability: an unreported measure is absent, never `0`. Marked
  `// guard: lag-absent-not-zero tests=TestLagAbsentIsNeverZero` at the conversion site, and the guard mutation gate must
  kill the mutant that defaults a missing field to `0`.
- Invariant 7: shutdown cancels the poller before the source `Teardown`; a poller blocked in a query cannot delay stop
  past its 2 s deadline.

## Alternatives considered

1. **Scrape each connector's own `/metrics`.** Rejected. Standalone plugins are separate processes with no agreed port,
   the
   engine already is the scrape target, and a second endpoint doubles the operator's configuration. Built-in connectors
   would have two paths.
2. **Engine opens its own connection to the source system.** Rejected. It gives the engine the database credentials for
   every connector, spreads connector-specific SQL into the engine, and breaks the "never a privileged integration for one
   vendor" rule. The connector already has the credentials and the knowledge.
3. **A generic `map<string, double>` of named measures on the protocol.** Rejected for the allow-list problem above. If
   a
   fourth kind of measure appears, it earns a field.
4. **Put lag on the `Run` stream as a periodic response message.** Rejected. It changes the hot message every plugin
   implements, ties the cadence to the read loop (an idle source stops reporting exactly when it matters), and a version
   bump would be unavoidable.
5. **Engine-derived only, with record age standing in for lag.** Rejected for CDC. It cannot see slot retention, and slot
   retention is the failure that fills a disk.

## Failure modes

| Case | Behaviour |
| --- | --- |
| Plugin does not implement `Lag` | `UNIMPLEMENTED`, counted as `reason="unsupported"`, series absent, pipeline unaffected |
| Poll times out (source database slow or half-open) | old gauges kept, `measured_timestamp` stops, counter `reason="timeout"`, `stale` true in `inspect` |
| Source database down | `reason="error"`; the pipeline's own error handling is unchanged and unrelated |
| Standby or read replica (Postgres) | `unknown`, not a number (UNVERIFIED premise above, covered by a test) |
| Slot dropped or recreated while running | `retention_state` becomes `lost` or absent; the data-path refusal in postgres#447 is what protects records, this only reports |
| Role cannot run the query | not expected on PostgreSQL 16.10 (a role with no attributes ran it, per the verified row); on any connector where it happens: coded poll error, series absent, a log line naming the missing privilege once a minute |
| Binlog file purged under MySQL | `lost` |
| `Lag` returns negative or NaN | rejected at the engine, counted as `error`, never exported |
| Two engines poll one slot or group | read-only queries; no interaction |
| Scrape storm | scrape reads the cache; no calls to the source system |
| Engine crash mid-poll | nothing persisted, nothing to recover |
| Source with 10,000 partitions | scopes truncated to 20 by the connector; the poll cost is one admin request, bounded by the 2 s deadline |
| Clock skew between engine and source | `record_age` can go negative; clamp at `0` and count it (documented in `source-lag.md`) |

## Upgrade and rollback

- New metrics are new series; no existing series changes labels, so no counter resets (contrast the `component_id` change
  noted in `docs/metrics.md`).
- Upgrade order does not matter. Engine first: old plugins report `unsupported`. Plugin first: an old engine never calls.
- Rollback is `engine.source-lag-interval=0`, which stops every call without a restart of anything else, or downgrading;
  the API field is additive and ignored by old clients.
- `inspect --json` adds fields only. Consumers that parse strictly must tolerate unknown fields, which the repo's own MCP
  and CLI do.

## Observability of the feature itself

`lag_poll_errors_total` and `lag_measured_timestamp_seconds` are the feature's health. `source-lag-poll-failing.md` is the
runbook for them. An engine with every poll failing for 5 minutes should alert on its own.

## Test plan

Tier 1 PRs follow the baseline in CLAUDE.md: unit, integration, race detector, lint, guard marks.

1. **Protocol (PR 1):** generated-code diff reviewed; `pconnector.SourcePlugin` is unchanged (a compile test builds a
   minimal old-style implementer against the new module); `SourceLagger` is a separate interface; a compatibility test
   where a v3 plugin built from the previous release serves `Source` without `Lag` and the new engine client gets
   `UNIMPLEMENTED`; and the reverse (new plugin, old engine client) never calls. Fuzz the `Lag.Response` decoder with
   the repo's native fuzzing (a parser at a protocol boundary).
2. **SDK and in-process path (PR 2, and PR 3 for the engine side):** a built-in connector that does not implement
   `SourceLagger` compiles and reports `unsupported`; a test lists every wrapper of a source plugin and asserts the
   assertion passes through each, with a mutant that drops one; acceptance-suite cases: connector without `Lag` passes
   unchanged; with `Lag`, absent fields stay absent through the server (property test with `rapid`: any subset of fields
   set round-trips as that subset); `scopes` over 20 is truncated; a deadline is honoured.
3. **Engine (PR 3):**
   - `TestLagAbsentIsNeverZero`, with the guard mutated by `tools/guardmut`.
   - A cardinality test that registers every new family and asserts the label names and bounded value sets in the table.
   - Poller tests with a fake plugin: slow, erroring, `UNIMPLEMENTED`, negative, NaN; the pipeline's records and acks are
     identical with the poller on and off (differential test through `pkg/internal/enginetest`).
   - Goroutine-leak test on stop, and a stop during an in-flight poll finishing inside the deadline.
   - Chaos: SIGKILL with the poller mid-call; recovery is identical to the poller-off run. Added to `tests/chaos`, or
     explicitly justified as unaffected if the differential test already covers it.
   - benchi gate: the existing engine benchmark with the poller on must stay inside the gate; a regression above the
     noise floor blocks.
4. **inspect and API (PR 4):** golden `--json` output for each of: no lag, partial lag, stale, retention `lost`, each stall
   code; `stall` absent on a healthy pipeline; MCP parity test with the CLI; error-code registration test; an
   unknown-field-tolerance test for old clients.
5. **Postgres (PR 5):** integration against real PostgreSQL 16 and 17 for: active slot, inactive slot, advancing slot,
   `wal_status` `reserved` to `lost` under a small `max_slot_wal_keep_size`, slot dropped mid-run, a role with only
   `REPLICATION`, and a standby (expected unknown). The `test/externalstate` suite gains the lag-side assertion for each
   existing case (slot dropped, invalidated, privilege revoked). The poll query runs on a connection separate from the
   replication connection, asserted by test.
6. **MySQL (PR 6):** 8.0 and 8.4 both; `SHOW MASTER STATUS` vs `SHOW BINARY LOG STATUS` selected by server version, with
   the wrong-spelling error handled; binlog rotation between polls; purge of our file gives `lost`; GTID on and off.
7. **Kafka (PR 7):** against a real broker, `kadm` lag equals `kafka-consumer-groups.sh --describe` for the same group;
   a rebalance mid-poll; an empty topic is `0`, not absent; a group with no committed offsets is absent.
8. **Runbooks (PR 8):** every alert rule passes `promtool check rules` and a `promtool test rules` case; every code in
   `pipeline.stall.*` has a section (a test greps the code list against the file); `docs/metrics.md` lists every new
   metric (a test compares the registered families to the table); `llms.txt` updated with them.

No performance number is claimed in this document. The benchi run in PR 3 produces whatever number is quoted.

## Effort estimate

Model (the one used in #3529): build days per PR plus review rounds at 0.25 day per round, a review-plus-fix round
measuring 0.5 to 2 h of agent time. Tier 1 PRs: 4 rounds (point), range 2 to 4. Tier 2 PRs: 1 round (point), range 1 to
2. Human sign-off wait is not counted. Build days include the PR's own tests, chaos cases, guard marks and docs, each
counted once in the PR that owns it.

| # | PR (repo) | Tier | Build days | Rounds (low/point/high) | Review days (point) | Total point | Range |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | `Source.Lag` RPC, optional `SourceLagger` interface, bindings, protocol docs, module v0.13.0 (`conduit-connector-protocol`) | 1 | 1.0 | 2 / 4 / 4 | 4 x 0.25 = 1.0 | 2.0 | 1.5 - 2.0 |
| 2 | `SourceWithLag` optional SDK interface, server wiring, acceptance cases (`conduit-connector-sdk`) | 1 | 1.5 | 2 / 4 / 4 | 1.0 | 2.5 | 2.0 - 2.5 |
| 3 | Engine gauges, poller, record age, in-process type-assertion path and wrapper test, guard, cardinality test, chaos and benchi (`conduit`) | 1 | 3.0 | 2 / 4 / 4 | 1.0 | 4.0 | 3.5 - 4.0 |
| 4 | `inspect`, API field, CLI, MCP, stall reasons and codes (`conduit`) | 2 | 2.5 | 1 / 1 / 2 | 0.25 | 2.75 | 2.75 - 3.0 |
| 5 | Postgres slot provider, externalstate additions, guardmut marks (`conduit-connector-postgres`) | 1 | 2.0 | 2 / 4 / 4 | 1.0 | 3.0 | 2.5 - 3.0 |
| 6 | MySQL binlog provider, 8.0 and 8.4 (`conduit-connector-mysql`) | 1 | 1.5 | 2 / 4 / 4 | 1.0 | 2.5 | 2.0 - 2.5 |
| 7 | Kafka consumer-lag provider (`conduit-connector-kafka`) | 2 | 1.0 | 1 / 1 / 2 | 0.25 | 1.25 | 1.25 - 1.5 |
| 8 | Six runbooks, alert rules with `promtool` tests, `docs/metrics.md`, `llms.txt` (`conduit`) | 2 | 1.5 | 1 / 1 / 2 | 0.25 | 1.75 | 1.75 - 2.0 |
| | **Total** | | **14.0** | | **5.75** | **19.75** | **17.25 - 20.5** |

Arithmetic: review days are 5 Tier 1 PRs x 4 x 0.25 = 5.0 plus 3 Tier 2 PRs x 1 x 0.25 = 0.75, total 5.75. Point
14.0 + 5.75 = 19.75. Low: Tier 1 at 2 rounds (0.5 each, 2.5 in all) and Tier 2 at 1 round (0.75) gives 14.0 + 3.25 =
17.25. High: Tier 1 at 4 rounds (5.0) and Tier 2 at 2 rounds (0.5 each, 1.5) gives 14.0 + 6.5 = 20.5. The earlier
draft counted 3 rounds at 0.4 day (1.2 days of review per Tier 1 PR); the model gives 1.0.

Order: 1, 2, then 3 and 5, 6, 7 in parallel, then 4, then 8. Critical path (1, 2, 3, 4, 8) is 2.0 + 2.5 + 4.0 + 2.75 +
1.75 = 13.0 agent-days; the rest runs beside it. Tier 1 human sign-off waits are not counted: each Tier 1 PR needs one at
its head SHA.

Uncertainty drivers: the poller's chaos and benchi evidence in PR 3 (a benchi gate failure adds a design round), and the
MySQL byte arithmetic, which is UNVERIFIED against a live connector. A real objection to the protocol minor bump moves PRs
1 to 3, not the rest.

## Open decisions for DeVaris

1. **Protocol: additive, optional `Source.Lag` RPC as protocol module v0.13.0 (recommended), or a v4.** This is the
   explicit versioning discussion CLAUDE.md requires, and it needs your sign-off before PR 1. The RPC and messages are a
   **minor** bump on the v0 module (v0.13.0), not a patch. It is additive on the wire and optional in Go (a separate
   `SourceLagger` interface, so `SourcePlugin` implementers, including the built-in connectors, keep compiling). Recommend
   v0.13.0 on protocol v3. If you want a v4, PRs 1 to 3 grow by about 3 days and the v0.23 date is at risk.
2. **Poll interval default.** Recommend 15 s with a 5 s floor and `0` to disable. Shorter costs the source system a query
   per source per interval; longer makes `stale` fire on a healthy source.
3. **Exporting `record_age` under that name instead of `lag_seconds`.** Recommend yes, as above. The alternative is a
   single `lag_seconds` that is wrong at idle.
4. **Should `retention_state = lost` fail or pause the pipeline.** Recommend no here. The connectors already refuse to
   resume over a lost slot (postgres#447), and an observability feature should not gain a control action. A pause-on-lost
   policy would be its own design doc and Tier 1.
5. **Metric names versus the v0.24 OpenTelemetry item.** Recommend freezing the `conduit_source_*` names now and mapping
   them in the OTel exporter, not renaming. Renaming later costs every operator's dashboards.
6. **Which community connectors get providers.** Recommend only the three here in v0.23 and a documented 30-line SDK recipe
   after; a provider per community connector without an acceptance case contradicts "never mark supported without
   acceptance".

## Related

- `docs/design-documents/20261203-archv2-default-flip-plan.md` (#3498 write-ahead acks, a stall-reason dependency)
- `docs/operations/source-ack-backlog.md` (runbook format and rate-limited log pattern)
- `docs/metrics.md`
- `docs/architecture/guarantees.md`
- #3013 (v0.21 connector counters), #2990, #2997, #3446, #3498, postgres#447
