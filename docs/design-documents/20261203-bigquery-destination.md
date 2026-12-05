# BigQuery destination

Roadmap: v0.23, "**Catalog:** BigQuery destination (new build) with the warehouse family". Risk tier of this PR: Tier 2
(docs only). Every implementation PR below is Tier 1 or Tier 2 as listed in _Risk tier per PR_. This document is design
only: no product code.

## Summary

Build a Go BigQuery destination on the **Storage Write API default stream**, with two modes: `upsert` (keyed, uses
BigQuery's native change data capture: `_CHANGE_TYPE` = `UPSERT`/`DELETE` and an optional `_CHANGE_SEQUENCE_NUMBER`) and
`append` (insert only). Both modes ack a batch only after every `AppendRows` response for it has succeeded. `upsert`
converges under redelivery because ordering never depends on the host clock or on `opencdc.readAt` (the SDK re-stamps
`readAt` with `time.Now()` on every read, so it differs on a replay): the default, `ordering: source`, uses an order the
source supplies (a log sequence number in metadata, or a payload column), which is stable across replays. `ordering:
ingest-unverified` (BigQuery's own ingest time, with serialized appends and one record per key per batch) is an explicit
opt-in that rests on an assumption Google does not document, and the connector checks it at runtime. `append` is
at-least-once and says so: a redelivered batch is written twice, and the connector offers a position column so
downstream views can deduplicate. Exactly-once append (committed streams with offsets) is deliberately not in v0.23: it
needs the destination to remember a stream offset across restarts, and a Conduit destination has no state to put it in.

The destination is new code; the existing `conduitio-labs/conduit-connector-bigquery` is a source only (SDK v0.12.0,
service-account JSON only, acceptance skipped in CI). Recommendation: add the destination to that repository after it
moves to `ConduitIO` (decision 1), reusing its module, its auth parameter and its source; the first PR there migrates it
to SDK v0.18.1.

CI cannot rely on an emulator: BigQuery CDC is a server-side feature and I found no evidence that an emulator implements
it (UNVERIFIED). Certification evidence comes from a real project, nightly and on same-repo PRs, with a capped budget
and self-expiring test tables.

Estimate: **15.8 to 21.0 agent-days** (8 PRs): the fresh-context reviewer's build-day figures plus 0.5 day in B4 for the
ingest-order probe. See _Effort estimate_.

Everything about BigQuery's behavior below is from Google's documentation fetched 2026-12-03 (cited) or from reading the
Go client source in the module cache (`cloud.google.com/go/bigquery@v1.72.0`, `storage/managedwriter`). Nothing was run
against a real project (no project, no credentials here, Docker is hung). Anything not read is marked UNVERIFIED, and
the first task of PR B3 is to run each UNVERIFIED line against a real project and put the command and output in the PR.

## Context

### What exists

- `conduitio-labs/conduit-connector-bigquery` (`44bfc6f`): source only (`googlesource/`), SDK v0.12.0,
  `cloud.google.com/go/bigquery v1.72.0`, auth by inline service-account JSON (`option.WithCredentialsJSON`,
  `googlesource/source.go:115`), `hamba/avro` indirect. Acceptance skips without a service account.
- `docs/catalog-inventory.md`: "CDC to BigQuery: `bigquery` (labs) is source only. Build a destination. 4-6
  engineer-weeks".
- The v0.23 catalog plan names the shared "warehouse family design doc" (BigQuery, DuckDB, later Snowflake). None
  exists. The parallel DuckDB document (`20261203-duckdb-motherduck-destination.md`) and this one overlap on one thing:
  a small **warehouse destination contract** (below). I define it here and the DuckDB document references it; decision 4
  asks whether to extract a shared package now or after both exist.

### The Storage Write API, as documented

All from [Introduction to the Storage Write API](https://cloud.google.com/bigquery/docs/write-api),
[best practices](https://cloud.google.com/bigquery/docs/write-api-best-practices),
[CDC](https://cloud.google.com/bigquery/docs/change-data-capture) and
[quotas](https://cloud.google.com/bigquery/quotas), fetched 2026-12-03.

| Stream type | Semantics | Notes |
| --- | --- | --- |
| **Default stream** | "uses an at-least-once form of the committed type"; rows are readable as they are written | Several connections allowed; "has fewer quota limitations and can scale better than using application-created streams" (best practices); **the only stream CDC supports** ("You must use the Storage Write API (gRPC) in the default stream", CDC prerequisites) |
| **Committed** (application-created) | Rows visible immediately; with an explicit offset on each append the write is idempotent: `ALREADY_EXISTS` (`OFFSET_ALREADY_EXISTS`) means "already written", `OUT_OF_RANGE` means "a previous write failed, retry from the last successful write" | "Application-created streams can only have a single active connection". Offsets must be tracked by the client; "these errors can also happen if you set the wrong offset value" |
| **Pending** | Rows invisible until `BatchCommitWriteStream`; atomic across streams | up to 10,000 streams per `BatchCommitWriteStream` (quotas) |
| **Buffered** | Rows visible only after `FlushRows` | Client-managed flush offset |

CDC specifics ([change data capture](https://cloud.google.com/bigquery/docs/change-data-capture)):

- Pseudocolumn `_CHANGE_TYPE` accepts only `UPSERT` and `DELETE`. Optional `_CHANGE_SEQUENCE_NUMBER` is a `STRING` in a
  fixed hexadecimal format (up to four sections of up to 16 hex characters separated by `/`); on a key conflict the
  record with the larger value wins. Without it, "the record most recently ingested with the latest timestamp takes
  precedence" (BigQuery system ingest time).
- The table must declare a primary key (`PRIMARY KEY NOT ENFORCED`), up to 16 columns, and BigQuery "doesn't perform key
  enforcement, so it's essential that your primary keys are unique". The format must be protobuf.
- Mutating DML (`DELETE`, `UPDATE`, `MERGE`) is blocked while a table is actively receiving CDC streams or while
  unmerged changes remain.
- A `DELETE` "is considered to be applied only when the `upsert_stream_apply_watermark` timestamp has passed" the stream
  time; BigQuery keeps a two-day delete retention window to apply out-of-order deletes. CDC apply uses BigQuery compute:
  on-demand, or a `BACKGROUND` reservation, in which case "processing CDC operations, including deletion, might take
  longer than anticipated".
- `max_staleness` is a table option; reads within it may merge at query time. Tables with CDC that run runtime merges
  cannot be copied, cloned or snapshotted, and cannot use the Storage Read API.

Quotas and limits (same quotas page): `AppendRows` request size 20 MB; Storage Write API throughput 3 GB/s per project
in the `us` and `eu` multi-regions and 300 MB/s in other regions; concurrent connection default 10,000 in multi-regions
and 1,000 in small regions (stated in a note on the page); application-created streams: "if you exceed 40-50
[`CreateWriteStream`] calls per second, the latency of the API calls grows substantially (>25s)" and there is a
longer-term `CreateWriteStream` quota (value not read: UNVERIFIED). A connection that stays idle is closed by BigQuery
("the response code is HTTP 409"). The Go client (`managedwriter`) has `WithType`, `WithDestinationTable`,
`WithSchemaDescriptor`, `WithOffset`, `EnableWriteRetries`, `WithMaxInflightRequests`, an `adapt` package that converts
a table schema to a proto descriptor (`adapt.StorageSchemaToProto2Descriptor`), and `AppendResult.UpdatedSchema(ctx)`
which returns the table schema the backend sends back when it changes (`appendresult.go:128-138`).

## Constraints

- Invariants 1, 3, 5, 6 (ack after durable, no drop, atomic, no silent coercion). 7 (graceful shutdown drains).
- Never mark supported without acceptance v2 passing in CI against the real system; a fake does not count.
- A destination holds no state of its own. Anything that must survive a restart (a stream offset, an applied-sequence
  marker) has to live in BigQuery or be derivable from the records.
- Ordered destination acks (SDK v0.18.1, DST-01/02): acks may not be released out of order; `Write` returns `n` such
  that `[0,n)` is durably handled.
- Standalone gRPC connector built on `conduit-connector-sdk` v0.18.1; no engine-binary dependency on the Google client.
- Auth must respect the ambient-credentials rule: a pipeline config must not be able to make the connector use the
  host's identity (`docs/operations/ambient-credentials.md`: "whoever can create a pipeline would act as the Conduit
  host").
- Record limits: `AppendRows` 20 MB per request (documented); the SDK batch default is 1000 records and 1 MiB per record
  (DST-08).

## Alternatives considered

### A. Default stream with CDC for `upsert`, default stream for `append` (chosen)

Idempotent upsert and delete by key with no connector state; scales; the only CDC-capable stream. Duplicates under
redelivery for `append`.

### B. Committed streams with offsets (exactly-once)

The documented exactly-once path. Lost for v0.23 because (1) CDC does not work on it, so upsert and delete would need
another mechanism; (2) it needs the next offset after a restart, and the destination has nowhere to keep it. The client
can recover the end offset only if the API reports it for an existing stream (`GetWriteStream` returning committed row
counts; UNVERIFIED), and the stream itself has to be found again (a stream name stored where? a table row would need its
own transaction and reintroduces the duplicate window). (3) one active connection per stream and a stream per pipeline
spends the `CreateWriteStream` quota and caps throughput. Revisit for `append-exact` if a user needs it, with its own
design.

### C. Pending streams and `BatchCommitWriteStream`

Atomic batch visibility and a natural fit for "commit after ack". Lost: one stream per batch, with the creation-rate
latency cliff quoted above; commit limits; no CDC; and a crash between create and commit leaves uncommitted streams that
need cleanup. It would be the right shape for a bulk-load mode, which is not requested.

### D. Load jobs from Cloud Storage plus `MERGE`

Free of streaming ingestion cost and the oldest path. Lost: minutes of latency, a staging bucket and a second set of
credentials, job-per-batch quotas (values not read: UNVERIFIED), and `MERGE` DML contends with CDC-blocked tables. It is
the sensible batch mode on top of the future GCS Parquet destination, not a replacement for streaming.

### E. Legacy `tabledata.insertAll` streaming

`insertId` deduplication is best effort and time-limited (the documentation behind that claim was not fetched here:
UNVERIFIED), it has no CDC, and Google's own guidance points to the Storage Write API. Lost.

### F. Do `MERGE` from a staging table ourselves

What the Snowflake destination does. Lost: BigQuery CDC does the same thing server-side without a staging table, DML
jobs are quota-limited and billed per scan, and a custom merge reproduces the Snowflake destination's batch-dedup and
delete-semantics problems (see the Snowflake audit in `20261203-certify-snowflake-and-clickhouse.md`).

## Decision

### Modes

- **`upsert`** (default when the record key is present). Requires a table with `PRIMARY KEY NOT ENFORCED` on the key
  columns. `create`, `snapshot` and `update` records append a row with `_CHANGE_TYPE = UPSERT`; `delete` appends a row
  with the key and `_CHANGE_TYPE = DELETE`. If the target is not a CDC-ready table the connector stops at Open with
  `BIGQUERY_PRIMARY_KEY_MISSING` and the DDL needed. It never creates a table with an unenforced key silently (see
  _Schema handling_). **Upserts need full row images:** every table column must be present in the record's payload (an
  explicit `null` for a nullable column is a value; an absent key is not). A record that lacks a column is refused with
  `BIGQUERY_PARTIAL_ROW`, naming the column. Reason: whether a CDC `UPSERT` replaces the whole row or only the columns
  sent is not stated on the documentation page I read (UNVERIFIED; PR B3 tests it), and the Storage Write API's
  missing-value interpretation (`managedwriter.WithMissingValueInterpretations`) fills an omitted column with NULL or
  its default, never with "keep the old value". If it replaces the row, a partial record (a Postgres TOASTed value left
  out of a logical-replication update, a Mongo update description) would blank the columns it omitted: silent data
  change (invariant 6). There is no "merge" option: if B3 shows `UPSERT` updates only the columns sent, relaxing the
  refusal becomes a separate decision with its own test, not an assumption.

  **Ordering (`ordering`, default `source`; `ingest-unverified` is an explicit opt-in):** with no `ordering` set the
  connector requires `ordering.from`; if neither is configured, `Open` fails with `BIGQUERY_ORDERING_UNDEFINED` and says
  to set `ordering.from` or to choose `ordering: ingest-unverified` knowingly.
  - `ingest-unverified` (explicit opt-in, **its core assumption is UNVERIFIED**): no `_CHANGE_SEQUENCE_NUMBER`; BigQuery
    orders by the system time at which each row was ingested ("the record most recently ingested with the latest
    timestamp takes precedence", CDC documentation). That clock is Google's, so a host clock step, an NTP correction or
    a pipeline moved to another node cannot make a re-sent record lose to a stale one. This is only sound under three
    connector rules, each a guard with a test: (1) appends are **serialized**: the next `AppendRows` request starts only
    after the previous one succeeded, so two requests never race for ingest order; (2) the batch is **deduplicated to
    the last record per key** (by arrival order) before sending, so a key appears once per batch and the rows of one
    request never tie; (3) on a failed request the whole unacked tail is re-sent in order, so after a restart the replay
    is ingested later than anything already applied. A second writer on the same table that sets
    `_CHANGE_SEQUENCE_NUMBER` makes ordering undefined (the CDC page: mixing rows with and without it gives
    "unpredictable ordering"), so the connector assumes it is the only writer of its keys.

    **The assumption nothing documents.** This mode is correct only if BigQuery assigns ingest times that increase
    across sequential requests on one connection. I found no statement of that in Google's documentation, and a
    violation would be silent: a re-sent record could lose to a stale row with no error anywhere. So the mode is opt-in,
    and the connector verifies the assumption while it runs (**ingest-order probe**). In `ingest-unverified` mode the
    connector also owns a small append-only probe table `<table>__conduit_ingest_probe` (not a CDC table, so rows stay
    readable), with a connector-assigned `probe_seq` (monotonic per process start, with a per-start random run id) and a
    `TIMESTAMP` column whose default is `CURRENT_TIMESTAMP()`, left out of the written row so BigQuery fills it at
    ingestion (the missing-value interpretation `DEFAULT_VALUE`; that the default is evaluated at ingest rather than at
    table creation, and that it uses the clock the CDC ordering uses, are both UNVERIFIED and are B4's first tests).
    After every Nth acked request (default 50, and at `Open` and `Teardown`) the connector appends a probe row in the
    same serialized sequence, and every M seconds it reads the last probes back and checks that ingest timestamps are
    **strictly increasing in `probe_seq` order**. A non-increasing pair is `BIGQUERY_INGEST_ORDER_VIOLATION`: the
    connector stops, does not ack the batch in flight, and the message says the opt-in assumption failed and to move to
    `ordering: source`. This is a sampling check on a sibling table, not a proof about the CDC table: it can miss a
    violation that falls between probes. That limit is stated in the README and is the reason `source` stays the default
    and the recommendation.

    **Residual risk, in plain words (used verbatim in the README, the config parameter description and a startup
    warning).** "`ordering: ingest-unverified` orders rows by BigQuery's own ingest time, and Google does not document
    that this time always increases. Conduit samples it, but records can be reordered undetected between samples: an
    older version of a row can silently replace a newer one. Use `ordering: source` unless your source provides no
    order." The connector logs that text at WARN on every start in this mode (code
    `BIGQUERY_INGEST_UNVERIFIED_ORDERING`), once per start, not once per batch. The config description for the
    `ordering` parameter carries the same sentence, and the README states it in the first paragraph of the ordering
    section and again beside the `ingest-unverified` example. A test (`TestIngestUnverified_WarnsAtStart`) asserts the
    warning is logged and that the parameter description contains the text.
  - `source`: `_CHANGE_SEQUENCE_NUMBER` is set from a source-provided order named in config, `ordering.from:
    metadata:<key>` (for example a log sequence number or binlog coordinate that the source writes into record metadata)
    or `payload:<column>`. It must be monotonic per key and identical on every re-read of the same change. It is encoded
    in the documented grammar with **each section at a fixed width of 16 hexadecimal characters**, so a replay writes
    the same sequence number and an older record can never overwrite a newer one, whatever the clock does. BigQuery
    compares sections "as unsigned numeric values"; fixed width makes string order agree with numeric order as well. A
    record without the value is `BIGQUERY_ORDER_KEY_MISSING`; there is no clock fallback. Whether the Postgres and MySQL
    sources write a usable order value into metadata is UNVERIFIED and is a B4 prerequisite check. Prefer this mode
    wherever one exists.
- **`append`**. Insert only; `update` and `delete` records are refused (`BIGQUERY_OP_UNSUPPORTED_IN_APPEND`). Optional
  `append.positionColumn` writes the record's position (base64; the same when the source re-reads the record) so a
  downstream view can deduplicate. `readAt` is never used as an identity or an order.

### Components

1. `config`: `project`, `dataset`, `table`, `mode`, `auth.*`, `ordering` (`source` or `ingest-unverified`) and
   `ordering.from`, `batch.maxBytes` (default 8 MiB, below the documented 20 MB, hard-capped at 16 MiB), `schema.evolve`
   (`halt`, `add`), `location` (checked against the dataset at Open).
2. `auth`: see below.
3. `schema`: `bigquery.Table.Metadata` at Open, a pinned `storagepb.TableSchema`,
   `adapt.StorageSchemaToProto2Descriptor` for the descriptor, a record-to-proto row encoder with an explicit type map
   (below).
4. `writer`: one `managedwriter.ManagedStream` on the default stream per connector instance, `EnableWriteRetries(false)`
   (retry policy is the connector's, so an ack is never inferred from a retry that the library swallowed), appends split
   by `batch.maxBytes`, results awaited in order. `Write` returns `n` for the longest prefix whose
   `AppendResult.GetResult` succeeded. A batch is split into requests; if request k fails, requests `0..k-1` are already
   durable, and the connector returns the record count of those requests, not zero. Requests after k may also have
   landed (they were in flight); that is harmless for `upsert` (same rows, convergent) and gives duplicates in `append`,
   which its contract already states.
5. `errors`: coded errors (`BIGQUERY_*`) with the failing config path and a suggested fix.

### Type map (exact or refuse)

| OpenCDC / Avro / Go value | BigQuery column | Rule |
| --- | --- | --- |
| bool | `BOOL` | exact |
| int8-int64, uint8-uint32 | `INT64` | exact; `uint64` above 2^63-1 is `BIGQUERY_VALUE_UNSUPPORTED` |
| float32/float64 | `FLOAT64` | exact; NaN and infinities accepted only if the column is `FLOAT64` |
| string | `STRING` | exact; invalid UTF-8 is `BIGQUERY_VALUE_UNSUPPORTED` |
| `[]byte` | `BYTES` | exact |
| `time.Time` | `TIMESTAMP` (micros), `DATETIME`, `DATE` | sub-microsecond precision refuses unless `value.truncateNanos: true` (explicit opt-in, counted in a metric); never integer-guessing |
| Avro decimal (p, s) | `NUMERIC` (38, 9) / `BIGNUMERIC` | refuse when precision or scale does not fit; never to `FLOAT64` |
| map / array / nested record | `JSON`, `STRUCT`, `ARRAY<T>` | `JSON` as exact JSON text; `STRUCT` only if the column type matches field for field |
| nil | NULL | NULL into a `REQUIRED` column is `BIGQUERY_NULL_VIOLATION` |

The wire encoding of each type in the protobuf descriptor (for example how `NUMERIC` and `TIMESTAMP` are represented) is
in Google's "data type conversions" table, which I did not fetch: UNVERIFIED. PR B3 reproduces each row against a real
table and cites the output; until then no type in the table is considered supported.

### Auth

- `auth.type: serviceAccountJSON` (inline or `auth.serviceAccountFile`), the form the labs source already uses and the
  only one safe to set from a pipeline.
- `auth.type: adc` (Application Default Credentials: Workload Identity, GCE metadata, `GOOGLE_APPLICATION_CREDENTIALS`)
  is **refused unless the connector process was started with `CONDUIT_BIGQUERY_ALLOW_ADC=true`** in its environment,
  which a pipeline config cannot set. That follows the ambient-credentials policy for built-ins, applied to a standalone
  process. Where Conduit runs under Workload Identity this is the preferred way, and the operator opts in once.
- `auth.impersonateServiceAccount` is out of v0.23.
- Required IAM is verified in PR B3 and written into the README. I expect `bigquery.tables.get` and
  `bigquery.tables.updateData` (and `bigquery.tables.update` for `schema.evolve: add`); the exact role names are
  UNVERIFIED.
- Secrets are config values marked `sensitive` so the SDK never logs them (secrets-at-rest ADR).

### Schema evolution

Policy is `schema.evolve: halt` (default) or `add`.

- A record field that is not a column is `BIGQUERY_SCHEMA_DRIFT` and the batch is not written. With `add`, the connector
  applies an additive table update (new `NULLABLE` column, type taken from the record schema or the type map), re-reads
  the table schema, rebuilds the descriptor, reconnects the stream and retries the batch. After an update, the backend
  returns the new schema through `AppendResult.UpdatedSchema`; the connector treats that as the signal to rebuild, and
  treats the old descriptor as invalid. Whether BigQuery accepts rows for a new column immediately or after a
  propagation delay is UNVERIFIED (Google documents the Java `JsonStreamWriter` reconnecting automatically; the Go
  client does not).
- Never drop, rename, narrow (`INT64` to `INT32`-like or `NUMERIC` scale decrease) or relax-then-tighten. A record whose
  value type no longer fits is `BIGQUERY_VALUE_UNSUPPORTED`. Relaxing `REQUIRED` to `NULLABLE` is not done by the
  connector.
- The connector never creates the table implicitly in `upsert` mode. In `append` mode it may create the table when
  `table.autoCreate: true` (default false), partitioned by ingestion time, with a 1-day default expiration only if
  `table.expireAfter` is set.

### Warehouse destination contract (shared with DuckDB)

A warehouse destination, in this org, must: (1) take a batch and return `n` for the durable prefix; (2) key rows by the
record key and apply `create`/`update` as upsert and `delete` as a documented delete mode; (3) be idempotent for a
replayed batch, or say that it is not; (4) refuse silent coercion, with a coded error per refusal; (5) have an
additive-only schema policy with `halt` as the default; (6) state its commit visibility (when a read sees an acked row);
(7) treat a record as a full row image or a partial one explicitly: an `upsert` must never blank a column a record did
not carry, so a partial record is applied column-by-column or refused with a coded error. This document is the first
instance; DuckDB is the second. Extracting a Go package happens after both land (decision 4).

## Delivery semantics

- **At-least-once.** `Write` returns `n` only for records whose `AppendRows` result succeeded. A failure mid-batch
  returns the durable prefix. SIGTERM drains in-flight appends before the connector exits; the SDK calls `Teardown`,
  which waits for outstanding `AppendResult`s up to a bound and returns an error if any is unknown (never acked as
  written).
- **`upsert` idempotency and convergence.** A replay re-sends the unacked tail. The SDK re-stamps `opencdc.readAt` with
  `time.Now()` when it reads a record (`conduit-connector-sdk@v0.18.1/source.go:531,553,576,599`), so a re-read record
  carries a **different** `readAt` than its first attempt, and nothing in this design uses it for identity or order.
  Convergence comes from elsewhere. With `ordering: source`, the sequence number is the source's own order value,
  identical on a replay: a replayed record rewrites its row with itself, a replayed delete deletes again, and BigQuery
  keeps the larger sequence number, so a stale replay cannot win. With `ordering: ingest-unverified`, BigQuery's ingest
  time decides; the replay of the unacked tail is ingested after everything already applied and in its original order
  (rules 1-3 above), so the key's final row is the last record of the tail, which is the correct state. The failure to
  name: if rule 1 were violated (two requests in flight for overlapping keys) ingest order could differ from arrival
  order; the serialization guard and a test (`TestUpsertIngestOrder_SerializedAppends`) cover it, and whether BigQuery
  assigns strictly increasing ingest times to rows of sequential requests on one connection is **UNVERIFIED and
  undocumented** (B4 tests it against a real table, and the runtime ingest-order probe keeps checking it in production;
  if the B4 test fails, `ingest-unverified` is removed and `ordering` must be `source`). With either mode a clock step
  on the host changes nothing, because neither reads the host clock.
- **`append` duplicates.** A redelivered batch is written again. The documented contract is at-least-once with
  duplicates possible after a crash between the append and the ack; `append.positionColumn` makes them findable. This is
  not data loss; it is the stated floor.
- **Delete.** `delete` is `_CHANGE_TYPE = DELETE`; the row disappears from query results once the delete is applied, and
  BigQuery's own words apply: a delete is applied only after `upsert_stream_apply_watermark` passes it, and out-of-order
  deletes use a two-day retention window. The connector exposes `upsert_stream_apply_watermark` as a metric. A delete
  for a key that never existed is accepted by BigQuery with no error (UNVERIFIED) and is a no-op.
- **Visibility vs ack.** An acked record is durable in BigQuery's write-optimized storage and visible to reads within
  `max_staleness` (or immediately through the merge-on-read path). It is not yet in the baseline table. The README says
  so, with the `max_staleness` guidance Google gives (the higher of tolerable staleness and twice the apply time).
- **Ordering.** Per key, by `_CHANGE_SEQUENCE_NUMBER`. Across keys, none.

## Schema handling (invariant 6)

| Case | Behavior |
| --- | --- |
| Record field not in the table | `BIGQUERY_SCHEMA_DRIFT`; `add` evolves additively |
| Table column not in the record, `upsert` | `BIGQUERY_PARTIAL_ROW`; not written (never NULL-filled) |
| Table column not in the record, `append` | NULL if nullable; `BIGQUERY_NULL_VIOLATION` if `REQUIRED` |
| Type does not fit the column | `BIGQUERY_VALUE_UNSUPPORTED`, never cast |
| Key field missing from a record in `upsert` | `BIGQUERY_KEY_MISSING`; not written; no placeholder |
| Key columns of the record differ from the table's primary key | `BIGQUERY_PRIMARY_KEY_MISMATCH` at Open and on the first record |
| Primary key not unique in the source | BigQuery does not enforce uniqueness ("essential that your primary keys are unique"); the connector cannot detect it; documented as a source property and covered by a test that shows the later sequence wins |
| Table has no primary key in `upsert` | `BIGQUERY_PRIMARY_KEY_MISSING` with the DDL |
| Precision loss (decimal scale, timestamp nanos) | refuse unless the named opt-in is set |
| Table created by the connector | only in `append` with `table.autoCreate: true` |

## External-state catalogue

Each case is a test in `test/externalstate/` against a real project (an emulator may run the connector-side half of a
case but is never the certification evidence). Test names are fixed here. **EF** marks an expected failure that stays in
the suite until a fix lands. All dataset and table names are per-run and the test dataset has a default table expiration
of 1 day so a crashed run cannot leave cost behind.

| Case | Behavior | Test |
| --- | --- | --- |
| Table dropped while running | next append fails; connector stops with `BIGQUERY_TABLE_NOT_FOUND`; no auto-create; no ack | `TestBigQueryExternalState_TableDropped` |
| Table dropped and recreated with the same schema | detected by table id/creation time change at each reconnect; `BIGQUERY_TABLE_REPLACED`; stop (rows before are gone, which the connector cannot repair) | `TestBigQueryExternalState_TableRecreated` |
| Table recreated with a different schema | `BIGQUERY_SCHEMA_DRIFT` or `PRIMARY_KEY_MISMATCH` | `TestBigQueryExternalState_TableRecreatedNewSchema` |
| Column added by another actor | additive: written as NULL for unknown-to-record columns; schema refreshed through `UpdatedSchema` | `TestBigQueryExternalState_ColumnAddedExternally` |
| Column dropped or retyped by another actor | `BIGQUERY_SCHEMA_DRIFT` or `VALUE_UNSUPPORTED`; stop | `TestBigQueryExternalState_ColumnDropped` |
| Primary key constraint dropped (`upsert`) | `BIGQUERY_PRIMARY_KEY_MISSING`, stop. What BigQuery does with `_CHANGE_TYPE` on a table with no key is UNVERIFIED | `TestBigQueryExternalState_PrimaryKeyDropped` |
| `max_staleness` changed or removed | metric and log; correctness unaffected; reads change | `TestBigQueryExternalState_StalenessChanged` |
| Mutating DML run against a table with active CDC | blocked by BigQuery per the limitation; the other actor sees the error, ours does not | `TestBigQueryExternalState_ForeignDML` |
| DML run after CDC drains, then CDC resumes | "ensure that changes do not cause data drift" (docs); the connector cannot detect it; documented | `TestBigQueryExternalState_DMLBetweenRuns` (EF: demonstrates the drift to keep the limitation visible) |
| Table restored from time travel / snapshot / copy | positions are not in BigQuery, so this is data older than the connector's belief; copy/clone/snapshot of a CDC table is blocked while runtime merges run (docs) | `TestBigQueryExternalState_TableRestored` |
| Partition or table expiration deletes rows | external deletion; documented, metric of rows older than the expiry; not detectable per record | `TestBigQueryExternalState_PartitionExpired` |
| Dataset deleted, or moved/recreated in another location | `BIGQUERY_DATASET_NOT_FOUND` / `BIGQUERY_LOCATION_MISMATCH` | `TestBigQueryExternalState_DatasetRecreated` |
| Permission revoked (`updateData`, `get`) | append returns PermissionDenied; coded; stop | `TestBigQueryExternalState_PermissionRevoked` |
| Service account key disabled or deleted | auth error at reconnect; coded; stop, no fallback to ADC | `TestBigQueryExternalState_KeyDisabled` |
| Billing disabled / project suspended | coded, stop | `TestBigQueryExternalState_BillingDisabled` (EF where a billing toggle is not available in CI: UNVERIFIED) |
| Quota exceeded (throughput, connections) | `ResourceExhausted`: bounded backoff and retry; never dropped; coded after the bound | `TestBigQueryExternalState_QuotaExceeded` (unit-level with an injected error; the real quota is not forced) |
| Idle connection closed (`HTTP 409`), server restart | reconnect with the pinned descriptor; the failing request is retried by the connector; the batch is acked only after success | `TestBigQueryExternalState_ConnectionClosed` |
| Reservation exhausted: CDC apply delayed | acks unaffected; watermark metric rises; documented | `TestBigQueryExternalState_ApplyLag` (EF-style: asserts the metric, not a timing) |
| Row or request too large | request split to `batch.maxBytes`; a single record over the limit is `BIGQUERY_RECORD_TOO_LARGE`, never truncated | `TestBigQueryExternalState_RecordTooLarge` |
| Other writers write the same keys | BigQuery arbitrates by `_CHANGE_SEQUENCE_NUMBER` or ingest time; documented single-writer-per-key guidance | `TestBigQueryExternalState_ConcurrentWriter` |
| Table `requirePartitionFilter` or other table options changed | no effect on appends | none |
| Writes through a proxy or pooler | not applicable (gRPC to Google) | none |

## Failure modes

- **Crash after append, before ack.** Redelivery. `upsert`: the row converges to the same state (see delivery
  semantics). `append`: duplicate, by contract.
- **Crash mid-batch (split requests).** The durable prefix is already in BigQuery; the ack covers only what returned
  success, so the replay re-sends the whole unacked tail. `upsert`: idempotent. `append`: duplicates of the prefix.
- **Network partition / `Unavailable`.** Bounded exponential backoff with jitter, then a coded error; the SDK retries
  the batch. No partial ack beyond the durable prefix.
- **Duplicate delivery.** See delivery semantics.
- **Out of order within a key.** `ordering: source` resolves it by the source's order; `ordering: ingest-unverified` by
  serialized appends and per-batch dedup. `append` stores both.
- **Malformed record.** Coded error and stop (or DLQ per pipeline policy); never skipped.
- **Disk full.** Not applicable (no local state). BigQuery storage quota errors are coded.
- **Descriptor stale after table change.** `UpdatedSchema` or a schema-mismatch error triggers a rebuild; if the rebuild
  shows drift under `halt`, stop. The failure that must not happen is writing with a stale descriptor that silently
  drops a column; the descriptor is pinned to the table schema read at Open and rechecked on every reconnect and every
  `UpdatedSchema`.
- **CDC primary-key duplicates in the source.** Last sequence wins; documented as a property of BigQuery CDC.
- **Tearing down while appends are in flight.** `Teardown` waits for all results; an unknown result is returned as an
  error, never as success.

## Upgrade and rollback

- New connector; no serialized state, no position format, no registry format change. Config keys are new.
- `append.positionColumn` is additive. Adding it later does not change earlier rows.
- Rolling back to an earlier connector version is a config-compatible downgrade (keys are additive); a table with a
  primary key and CDC is untouched by an `append`-only older version, which refuses it.
- SDK v0.18.1 migration of the labs source (PR B2) is Tier 1 because it changes the source read/ack path; rollback is a
  revert.
- The BigQuery table is the system of record; deleting the connector does not delete data.

## Observability

Metrics (SDK plus connector): rows appended, requests, bytes, append latency, retries by code, schema-drift stops,
`schema.evolve: add` events, descriptor rebuilds, truncated-nanos count (opt-in), **`upsert_stream_apply_watermark`
lag** (read from `INFORMATION_SCHEMA` at an interval), connection resets, quota-exceeded counts. Logs carry the table,
stream and coded error. Runbook entries in `docs/operations/` (symptom, diagnosis, remediation) for each `BIGQUERY_*`
code in the docs PR, plus one for "acked but not yet visible" (staleness) and one for quota exhaustion.

## Test plan

1. **Acceptance v2** (`AcceptanceTestV2`, revision 2.0.0) against a real project in `upsert` and `append` modes, nightly
   and on same-repo PRs. Fork PRs skip loudly; the tier does not rest on a fork run. DST-01/02 (out-of-order acks),
   DST-04 (at-least-once after a crash), DST-06 (same key stored in write order), DST-07 (schema evolution follows
   policy) are the ones that bind this design.
2. **External-state suite**, one test per catalogue row (names above).
3. **Property tests** (`pgregory.net/rapid`): record-to-row round trip for every supported type (value in equals value
   out after a query), the `_CHANGE_SEQUENCE_NUMBER` encoding is order-preserving under **numeric** (unsigned)
   comparison of each section and, because sections are fixed at 16 hex characters, under string comparison too;
   `ordering: ingest-unverified` serialization (no two requests in flight); partial records are refused for every column
   of the table, batch split preserves order and the durable-prefix return value.
4. **Fuzz**: the descriptor builder and record encoder, the config parser, the sequence-number encoder.
5. **Chaos (`kill -9`)**: SIGKILL mid-`AppendRows` stream of N records with deletes interleaved; after restart and
   drain, query and assert zero missing keys and, for `upsert`, zero duplicate keys and the right final state; for
   `append`, duplicates are only of records after the last ack.
6. **Emulator smoke** (if an emulator supports the Write API: UNVERIFIED): connector-side logic only (descriptor,
   encoding, batching). Never certification evidence.
7. **Guard mutation**: guards marked `// guard: <name> tests=<regexp>` (durable-prefix return, descriptor pinning,
   key-missing refusal, ADC refusal); the `conduit-connector-postgres#452` tool is the template.
8. **Cost control**: per-run dataset with 1-day default table expiration, a billing budget alert, and a nightly cleanup
   of datasets older than 24 hours; the PR reports measured cost of one acceptance run (UNVERIFIED until run).
9. **benchi**: committed config, medians with variance, `upsert` and `append`, against the real project; throughput
   against the documented per-connection floor of 1 MB/s ("a single connection supports at least 1 MBps").

## Verification of premises

| Premise | Source | Result |
| --- | --- | --- |
| CDC requires the default stream and protobuf | [CDC prerequisites](https://cloud.google.com/bigquery/docs/change-data-capture) | Confirmed (documentation) |
| `_CHANGE_TYPE` accepts only `UPSERT` and `DELETE`; `_CHANGE_SEQUENCE_NUMBER` is a hex `STRING`, larger wins | same | Confirmed (documentation) |
| Mutating DML blocked on tables with active CDC; no key enforcement | same, Limitations | Confirmed (documentation) |
| `DELETE` applied after `upsert_stream_apply_watermark`; two-day delete window; reservations can delay apply | same, Deleted data considerations | Confirmed (documentation) |
| Default stream is at-least-once; committed with offsets is exactly-once; error codes on offsets | [Write API](https://cloud.google.com/bigquery/docs/write-api), [best practices](https://cloud.google.com/bigquery/docs/write-api-best-practices) | Confirmed (documentation) |
| Application-created streams: one connection; default stream: many | same | Confirmed (documentation) |
| 20 MB `AppendRows`; 3 GB/s multi-region and 300 MB/s regional throughput; 10,000 and 1,000 connection defaults; 10,000 streams per batch commit | [quotas](https://cloud.google.com/bigquery/quotas) | Confirmed (documentation) |
| `CreateWriteStream` latency above 40-50 calls/s | best practices | Confirmed (documentation) |
| `managedwriter` exposes `WithType`, `WithOffset`, `EnableWriteRetries`, `AppendResult.UpdatedSchema`, and an `adapt` descriptor package | read `cloud.google.com/go/bigquery@v1.72.0/storage/managedwriter/{options.go,appendresult.go}`, `adapt/protoconversion.go` | Confirmed (source read, not run) |
| `opencdc.readAt` is re-stamped with `time.Now()` on every read | read `conduit-connector-sdk@v0.18.1/source.go:531,553,576,599` | Confirmed (source read) |
| `_CHANGE_SEQUENCE_NUMBER` sections compare as unsigned numbers; mixing rows with and without it gives unpredictable order | CDC documentation, per the fresh-context review | Confirmed (documentation) |
| A CDC `UPSERT` replaces the whole row | not stated on the page read | **UNVERIFIED**; B3 test (refusal of partial rows stands either way) |
| BigQuery ingest time is strictly increasing across sequential requests on one connection | not documented anywhere I read | **UNVERIFIED**; B4 test gates `ordering: ingest-unverified`, a runtime probe checks it while running, and `ingest-unverified` is opt-in |
| A `DEFAULT CURRENT_TIMESTAMP()` column is filled at ingestion (missing-value interpretation `DEFAULT_VALUE`) and shares the CDC ordering clock | not read | **UNVERIFIED**; B4 |
| Sources write a usable per-key order value into metadata | not checked | **UNVERIFIED**; B4 prerequisite |
| The labs source authenticates with inline service-account JSON only | read `googlesource/source.go:115`, `config/config.go` at `44bfc6f` | Confirmed (source read) |
| Wire encoding of NUMERIC, TIMESTAMP, DATE, JSON in the descriptor | not fetched | **UNVERIFIED** |
| Additive table schema update is accepted immediately by an open default-stream connection | not run | **UNVERIFIED** |
| `GetWriteStream` can report the committed row count of an existing stream | not read | **UNVERIFIED** |
| An emulator implements the Storage Write API and CDC | not checked | **UNVERIFIED** (assume no) |
| A `DELETE` for a missing key is a no-op without error | not run | **UNVERIFIED** |
| `_CHANGE_TYPE` on a table with no primary key | not run | **UNVERIFIED** |
| Required IAM roles | not fetched | **UNVERIFIED** |
| `CreateWriteStream` long-term quota value; load-job quotas; `insertId` dedup window | not read | **UNVERIFIED** (not on the chosen path) |
| Cost of an acceptance run | not run | **UNVERIFIED** |

## Effort estimate

Unit: agent-days (8 hours). Build days are one author session including tests and local CI. Review is **4 rounds per
Tier 1 PR and 2 per Tier 2 PR at 0.5 to 2 hours a round**: Tier 1 is 0.25 to 1.0 days, Tier 2 is 0.125 to 0.5 days. No
padding.

| PR | Repo | Scope | Tier | Build | Review (lo-hi) | Total (lo-hi) |
| --- | --- | --- | --- | --- | --- | --- |
| B1 | Conduit | This design doc | 2 | 1.00 | 0.125-0.50 | 1.13-1.50 |
| B2 | bigquery | Migrate the source to SDK v0.18.1 and `connector.yaml`, hamba swap, repo CI, shared auth package, coded errors, acceptance for the source against the real project | 1 | 1.50 | 0.25-1.00 | 1.75-2.50 |
| B3 | bigquery | Destination core: config, auth (service account, gated ADC), schema pinning, descriptor and type map, default-stream `append`, durable-prefix `Write`, coded errors; runs every UNVERIFIED line against a real project | 1 | 3.00 | 0.25-1.00 | 3.25-4.00 |
| B4 | bigquery | `upsert`: CDC columns, `ordering` (`source` default and encoding; opt-in `ingest-unverified` with guards and the runtime ingest-order probe), full-row refusal, primary-key checks at Open, delete, apply-watermark metric | 1 | 2.50 | 0.25-1.00 | 2.75-3.50 |
| B5 | bigquery | Schema evolution (`halt`, `add`), descriptor rebuild on `UpdatedSchema`, drift tests | 1 | 1.50 | 0.25-1.00 | 1.75-2.50 |
| B6 | bigquery | CI: real-project nightly and same-repo PR job, budget cap and cleanup, acceptance v2, external-state suite | 1 | 2.00 | 0.25-1.00 | 2.25-3.00 |
| B7 | bigquery | Chaos kill -9, property and fuzz tests, guard mutation, benchi baseline | 1 | 1.50 | 0.25-1.00 | 1.75-2.50 |
| B8 | bigquery + Conduit | README, runbooks, `llms.txt`/docs entry, registry entry, a CDC-to-BigQuery cookbook recipe | 2 | 1.00 | 0.125-0.50 | 1.13-1.50 |
| | | **Total** | | **14.00** | **1.75-7.00** | **15.8-21.0** |

Build days are the fresh-context reviewer's re-derivation (B1 1, B2 1.5, B3 3, B4 2, B5 1.5, B6 2, B7 1.5, B8 1),
adopted in place of my earlier 23.25, except B4, which I raise from 2 to 2.5 for the ingest-order probe (a probe table,
a periodic read-back and the coded error, with tests); the other seven stay at the reviewer's figures. The earlier
figures priced a first-of-kind build; the labs source, the `managedwriter` library and its `adapt` descriptor package
already exist, and most of the cost is tests. The scope added by this revision (the `ordering` modes and the full-row
refusal) lives in B4 at 2.5 days; B4 is where the estimate would grow first if the UNVERIFIED ingest-order test fails
and `source` ordering must become the only mode.

Sequence: B1, B2, B3, then B4 and B5 in either order, B6 once B3 exists (it can start with `append` and gain `upsert`
cases as B4 lands), B7 after B4/B5/B6, B8 last. Critical path about 9.5 build days (B2, B3, B4, B7, B8; B1 is this
document). The estimate assumes a Google Cloud project, a budget cap and a service account exist for CI (decision 3);
without them B6 and B7 cannot produce certification evidence. It does not include moving the repository to `ConduitIO`
(decision 1) or a shared warehouse package (decision 4).

## Risk tier per PR

| PR | Tier | Why |
| --- | --- | --- |
| B1 (this) | 2 | Docs only |
| B2 | 1 | Changes the SDK under the source read/ack path and position handling |
| B3 | 1 | New destination write path and its ack rule |
| B4 | 1 | Upsert/delete semantics and the ordering key |
| B5 | 1 | Schema handling (invariant 6) |
| B6 | 1 | CI and external-state suite define what "safe" means; test-only code in a data-path repo |
| B7 | 1 | Chaos and guard mutation |
| B8 | 2 | Docs and registry |

## Open decisions for DeVaris

1. **Where the destination lives.** Recommend the existing `conduitio-labs/conduit-connector-bigquery` repository, moved
   to `ConduitIO` first (as `mysql` and `elasticsearch` were), then the destination added in the same module. It shares
   auth and the client, and one repository gives one registry entry for source and destination. The alternative is a new
   `ConduitIO/conduit-connector-bigquery-destination`, which is cleaner to certify but splits one product across two
   repositories.
2. **Exactly-once append.** Recommend not in v0.23: `append` ships at-least-once with `positionColumn`. The cost of
   exactly-once is a stream-and-offset state the destination does not have, one connection per stream and no CDC. Add
   `append-exact` only when a user asks, with its own design doc.
3. **Cloud credentials and budget for CI.** Required. Recommend a dedicated project, one service account with a role
   limited to one test dataset, a monthly budget alert and cap, and nightly plus same-repo PR runs. Without it BigQuery
   stays unverified (v0.23 plan decision 3). I cannot estimate the monthly cost without a measured run; PR B3 reports
   it.
4. **Warehouse family core: extract now or after DuckDB.** Recommend after: keep the contract above as a document, build
   BigQuery first, build DuckDB against the same contract, then extract only the parts both used (batch durable-prefix
   helper, type-map table, schema-policy enum). This follows the "two implementations before an interface" rule. The
   alternative is one shared package up front, which delays both and would be designed from one example.
5. **ADC for standalone connectors.** Recommend the env-var gate (`CONDUIT_BIGQUERY_ALLOW_ADC`) described above, so a
   pipeline config cannot borrow the host identity. The alternative is a pipeline-level `auth.type: adc` default off;
   that is exactly the shape the ambient-credentials ADR rejected for built-ins.
6. **`schema.evolve` default.** Recommend `halt`. `add` is available and tested. A default of `add` would make a source
   typo a permanent table change.
7. **Ordering default.** Recommend `ordering: source` as the default and `ordering: ingest-unverified` as an explicit
   opt-in with the runtime probe, as above; and removal of `ingest-unverified` if the B4 test of ingest-time
   monotonicity fails. Because `source` needs a source that writes an order value (UNVERIFIED which do), a pipeline
   whose source writes none cannot run `upsert` until its owner chooses `ingest-unverified` knowingly. The alternative,
   keeping `ingest-unverified` as the default, is easier to start with and rests on an undocumented guarantee with no
   way to see a violation except the sampling probe.
8. **Table creation.** Recommend the connector never creates a keyed table (it will not guess a primary key) and only
   creates `append` tables behind `table.autoCreate`. A helper `conduit connector bigquery ddl` that prints the DDL is
   cheap and out of v0.23.

## Related

- `ROADMAP.md` v0.23; [v0.23 catalog connector plan](20261203-v023-catalog-plan.md);
  [catalog inventory](../catalog-inventory.md)
- [Certify Snowflake and ClickHouse](20261203-certify-snowflake-and-clickhouse.md) (the audit pattern and the Snowflake
  `MERGE` lessons this design avoids)
- [DuckDB / MotherDuck destination](20261203-duckdb-motherduck-destination.md) (second instance of the warehouse
  contract)
- [Ambient credentials](../operations/ambient-credentials.md), `20261012-builtin-connector-ambient-credentials.md`
- SDK: `conduit-connector-sdk` v0.18.1 `acceptance_v2_destination.go` (DST-01 to DST-11)
- Google: [Storage Write API](https://cloud.google.com/bigquery/docs/write-api),
  [best practices](https://cloud.google.com/bigquery/docs/write-api-best-practices),
  [CDC](https://cloud.google.com/bigquery/docs/change-data-capture), [quotas](https://cloud.google.com/bigquery/quotas)
