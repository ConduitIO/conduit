# Certify Snowflake and ClickHouse from labs

Roadmap: v0.23, "**Catalog:** certify Snowflake, ClickHouse and Redis from labs; the `mysql-snowflake` and
`kafka-clickhouse` templates ship with their certified paths". Redis is out of scope here (its audit is
`conduitio-labs/conduit-connector-redis` #201-#206). Risk tier of this PR: Tier 2 (docs only). Every implementation PR
below is Tier 1 in its own repository. This document is design only: no product code.

## Summary

I read the code of `conduitio-labs/conduit-connector-snowflake` (`c9664a0`) and
`conduitio-labs/conduit-connector-clickhouse` (`656e0b7`) the way the Redis connector was audited: every path that acks
a record, every place a record can change shape, and every state the connector depends on outside its process. The code
reading found **13 gaps classed LOSS in Snowflake (9 destination, 4 source) and 8 in ClickHouse (6 destination, 2
source)** (tables below). Seven of the 21 rest on a vendor behavior I could not check and are marked suspected or
UNVERIFIED. None of them is documented as a limitation that fail-closes; under the October rules none can be closed by
documentation. Neither connector can be called supported today: both acceptance suites skip in CI, and for Snowflake the
skip is not even caused by a missing secret (the workflow exports `connection`, the test reads `SNOWFLAKE_CONNECTION`).

Recommendation: certify both, in the order ClickHouse first (a real server runs in docker compose, so every claim here
can be checked for free) then Snowflake (needs a paid account for CI, see decision 1). Each connector gets: SDK v0.18.1,
acceptance suite v2 against the real system in CI, a fix PR per gap class with a regression test, an external-state
suite (the catalogue below, one named test per case), a kill -9 chaos test, a benchi baseline, and docs. The two
templates ship last. Snowflake's `hamba/avro` import is replaced in the SDK-migration PR.

Estimate: **26.6 to 34.5 agent-days** for everything (Snowflake 14.9 to 19.0, ClickHouse 10.6 to 14.0, this document 1.1
to 1.5). The build days are the fresh-context reviewer's re-derivation, which I adopt (see _Effort estimate_). Reviewed
estimates are in _Effort estimate_.

Nothing in this document was run against a live Snowflake account or a live ClickHouse server. Docker is hung and disk
is tight, and no Snowflake account exists. Every connector behavior below is "by reading the code at the SHA above";
every vendor behavior is cited to vendor documentation or marked UNVERIFIED. The first task of each implementation PR is
to turn each UNVERIFIED line into a test that fails or passes against the real system. A gap that a test then shows not
to exist is deleted from the catalogue, not kept.

## Context

### Current state

| | Snowflake | ClickHouse |
| --- | --- | --- |
| Repo / SHA | `conduit-connector-snowflake` `c9664a0` | `conduit-connector-clickhouse` `656e0b7` |
| SDK | v0.14.1 | v0.12.0 (pre-`Config()`, `spec.go`) |
| Modes | Source (snapshot + Snowflake stream CDC), Destination (CSV to stage, then `MERGE`) | Source (poll an ordering column, inserts only), Destination (`INSERT`, `ALTER TABLE ... UPDATE/DELETE`) |
| Acceptance | v1; `t.Skip` when `SNOWFLAKE_CONNECTION` unset (`acceptance_test.go:103-105`); `.github/workflows/build.yml` exports `connection`, `table`, `columns`, `key`, so the skip happens even when the secret exists | v1; `t.Skipf` when `CLICKHOUSE_URL` unset (`acceptance_test.go:94-96`); the workflow starts no server |
| Direct archived dependency | `github.com/hamba/avro/v2 v2.31.0`, imported by `destination/format/csv.go` (`avro.Parse`, `avro.Type` maps, `avro.RecordSchema`). Upstream archived 2026-01-18 | `hamba/avro` appears only as an indirect dependency |
| Vendor client | `snowflakedb/gosnowflake v1.19.1` | `ClickHouse/clickhouse-go/v2 v2.46.0` |
| Registry | not listed | not listed |
| Template | none exists (`cmd/conduit/root/pipelines/templates/` has `generator-*`, `postgres-cdc-kafka`, `postgres-pgvector-rag`, `postgres-s3`) | none exists |

The Conduit repo already uses `github.com/iskorotkov/avro/v2 v2.35.0` (`go.mod:40`), which is what the `govulncheck`
baseline note in `CLAUDE.md` names as the replacement for archived hamba. The swap in Snowflake is mechanical: one
non-test file imports `hamba/avro` (`destination/format/csv.go`); the API surface used is `Parse`, `RecordSchema`,
`Field`, `PrimitiveSchema.Logical()` and the `avro.Type` constants. Whether the fork keeps that exact surface is
UNVERIFIED (the module cache has no `iskorotkov/avro` source to read here); PR S1 compiles against it first.

### The Redis audit pattern, applied

The Redis certification (`conduit-connector-redis` #201-#206) is the template:

1. A migration PR (#201) that moves the SDK, runs acceptance against the real server in CI, and **commits the audit as
   `docs/external-state.md`** (a table: case, what the connector did, now, test).
2. One narrow fix PR per gap class (#202-#206), each Tier 1 with a failure-mode analysis, each adding a coded error and,
   where the unsafe behavior has a legitimate use, a loudly named opt-in (`stream.allowGap`, `pubsub.allowMessageLoss`).
3. Premises about the system are run against a real server and the command and output are cited.

This document follows the same structure, with one change: because neither Snowflake nor ClickHouse was driven here, the
audit tables say "by reading" and every row names the test that will confirm or refute it.

## Constraints

- `CLAUDE.md` invariants 1 (no ack before durable), 3 (no drop without DLQ), 6 (no silent coercion or truncation).
- Rule: "documented limitation is never an acceptable resolution". Every gap below is fixed, fails closed with a coded
  error, or blocks certification.
- Rule: "never mark a connector supported without acceptance tests passing in CI". A skipped test or a test against a
  fake does not count.
- `certified` also needs a native family core and Conduit maintenance (v0.23 catalog plan, decisions 1 and 2). Neither
  exists. This plan targets `verified` plus everything else in the bar; the last step to `certified` is DeVaris's call.
- Snowflake has no emulator. CI needs an account, a budget cap and repository secrets, and does not run on fork PRs.
- SDK v0.18.1 requires ordered destination acks (DST-01/02 in `acceptance_v2_destination.go`). A destination that acks
  out of order fails there; that is the bar working.
- Standing rule on destination writes: `Write` returns `n < len(records)` only when records `[0,n)` are durably handled.

## The gaps (read from the code)

Line references below were confirmed by a fresh-context review against the cited SHAs: SD-1 `csv.go:174`,
`writer.go:143`; SD-2 `csv.go:382`; SD-4 `csv.go:370,382`, `writer.go:626`; SD-6 `csv.go:269-270`; SD-7
`csv.go:458,479`; SD-10 `writer.go:614` (`CREATE OR REPLACE STAGE`), `writer.go:119` (`DROP STAGE`); SS-1
`repository/snowflake.go:296-298,307,312`; CD-1 `destination/writer/writer.go:114-117,190-193` and
`destination/destination.go:131-151`; CD-2 `writer.go:36-37` (`updateFmt`, `deleteFmt`, no `mutations_sync` anywhere);
CD-4 `writer.go:257`; acceptance skips `acceptance_test.go:103-105` and `.github/workflows/build.yml:25-29` (Snowflake),
`acceptance_test.go:94-96` (ClickHouse).

Severity: **LOSS** = a record is acked and not delivered, or delivered as different data, with no error. **LOUD** = the
pipeline stops with an error and no loss (not a data-integrity gap, but an operability one). Each LOSS row is a
regression test in the fix PR.

### Snowflake destination (`destination/writer/writer.go`, `destination/format/csv.go`)

| ID | Gap (file:line at `c9664a0`) | Class |
| --- | --- | --- |
| SD-1 | **Schema comes from the first record only.** `GetDataSchema` builds columns from `records[0]` (`csv.go`, "r := records[0]") and `createCSVRecords` writes only those columns. A field present in record 2 and absent in record 1 is dropped from the row with no error. `CheckTable` also looks at `records[0].Operation` only: if record 1 is a delete, the exact-schema check is skipped (`writer.go:CheckTable`, delete branch returns when the key column exists) and a drifted update later in the batch is not checked. | LOSS (invariant 6) |
| SD-2 | **Nested values written with Go formatting.** `getColumnValue` default branch is `fmt.Sprint(data[c])`; maps and slices are typed `VARCHAR` (`default:` in the type switch). `{"a":1}` is stored as `map[a:1]`, `[1,2]` as `[1 2]`, `[]byte` as `[104 105]`. Same bug class as Redis #205. | LOSS (silent corruption) |
| SD-3 | **Avro decimal becomes FLOAT; avro bytes become VARCHAR.** `mapAvroToSnowflake` (`csv.go`) maps `avro.Decimal` to `FLOAT` and `avro.Bytes` to `VARCHAR`. Decimals lose precision above 15-17 digits; bytes lose their meaning. | LOSS (silent coercion) |
| SD-4 | **Empty string becomes NULL.** Rows are staged as CSV and read with a `FILE_FORMAT` created with `FIELD_OPTIONALLY_ENCLOSED_BY='"'` and no `EMPTY_FIELD_AS_NULL = FALSE` (`initFormats`). Snowflake's documented default for `EMPTY_FIELD_AS_NULL` is `TRUE` ([CREATE FILE FORMAT](https://docs.snowflake.com/en/sql-reference/sql/create-file-format), TYPE = CSV). Whether the same default applies when querying a staged file in `MERGE ... USING (SELECT $1 ... FROM @stage/file (FILE_FORMAT => ...))` is UNVERIFIED. The connector also cannot distinguish `null` from `""` on the way in (both are the empty CSV field). | LOSS (probable; test decides) |
| SD-5 | **Timestamps are staged as epoch microsecond integers** (`getColumnValue`: `fmt.Sprint(t.UTC().UnixMicro())`) and parsed by Snowflake's `TIMESTAMP_INPUT_FORMAT`. Snowflake interprets an integer timestamp as seconds, milliseconds, microseconds or nanoseconds by magnitude, so values near the epoch can be read at the wrong unit. UNVERIFIED (I could not fetch the section of the date/time input documentation that states the thresholds); the test writes 1960, 1970-01-02, 2024 and year 9999. The same path also parses `opencdc.readAt` with `time.UnixMicro` (`csv.go:263-267`), but `Metadata.SetReadAt` stores `UnixNano` (`conduit-commons` `opencdc/metadata.go:168-169`), so `created_at`/`updated_at` carry a wrongly scaled value; the test asserts those columns too. | LOSS (suspected) |
| SD-6 | **A key field missing from the record key collapses the batch.** `key := fmt.Sprint(k[primaryKey])` (`MakeCSVBytes`): a missing key yields `<nil>`, all records with it dedup into one row. With a `VARCHAR` key column the load succeeds with one row. Composite keys are worse: only the single configured `primaryKey` column deduplicates, so two records that differ only in the second key column merge into one. The error check on `extractKey` comes after the use of `k`. | LOSS (conditional on a `VARCHAR` key or composite key) |
| SD-7 | **Raw payloads decode into the wrong variable.** `extractPayload` unmarshals `RawData` into `&payload` (the `opencdc.Change` argument) and returns the still-empty `data` map; `extractKey` does the same into `&key`. A raw JSON payload therefore yields a row of NULLs when the columns come from Avro metadata (`postgres.avro.schema`) and a loud error otherwise (empty schema, no key column). | LOSS (when Avro metadata is present) / LOUD |
| SD-8 | **`DELETE` is a soft delete that also inserts.** The delete branch of the second `MERGE` is `UPDATE SET <prefix>_deleted_at, <prefix>_operation` and, when the key does not exist, `INSERT` a row of NULLs with only the key and the delete markers (`WHEN NOT MATCHED AND ... = 'delete' THEN INSERT`). The row is never removed. This is a defensible CDC-history design, but a user who expects `DELETE` to remove the row gets stale rows, and consumers have to filter. It must be an explicit mode, not the only behavior. | Semantic (decision 3) |
| SD-9 | **Pooled-connection race in `CheckTable`.** The code runs `SHOW COLUMNS` on `s.db` (a `database/sql` pool) and then `SELECT ... FROM TABLE(RESULT_SCAN(LAST_QUERY_ID()))` on `s.db`. `LAST_QUERY_ID()` is per session; if the pool hands the second statement a different connection the connector reads another statement's result, and compares the wrong schema. The source comment itself says "this is ugly" and has a TODO. `SHOW TABLES LIKE '%s'` also treats `_` and `%` in the table name as wildcards, and no identifier is quoted anywhere. | LOSS (rare) / LOUD |
| SD-10 | **`CREATE OR REPLACE STAGE` at Open, `DROP STAGE` at Close**, with a default stage name. Two pipelines (or a restart overlapping an old process) that share a stage name replace each other's stage between `PUT` and `MERGE`. What `MERGE ... FROM @stage/file` does when the file is gone is UNVERIFIED; if it selects zero rows the batch is acked and nothing was written. | LOSS (conditional, UNVERIFIED) |
| SD-11 | **First-record type inference.** A column first seen as `null` becomes `VARIANT`; a column first seen as an integer-valued JSON number becomes `INTEGER` and a later `1.5` fails the exact-schema check. Both are loud on an existing table, silent on a new one (the table is created from the first batch and later batches are compared). | LOUD / semantic |

### Snowflake source (`source/`, `repository/`)

| ID | Gap | Class |
| --- | --- | --- |
| SS-1 | **CDC position is an `OFFSET` into a tracking table ordered by a column with ties.** `GetTrackingData` first runs `INSERT INTO <tracking> SELECT *, current_timestamp() FROM <stream>` and then `SELECT ... ORDER BY METADATA$TS OFFSET n LIMIT m` (`buildGetTrackingData`). `current_timestamp()` is evaluated once per statement, so every row of one drain has the same `METADATA$TS`. Rows that tie have no guaranteed order between executions, so `(BatchID, IndexInBatch)` can resume at a different row than the one acked: skip or duplicate. The Snowflake `ORDER BY` documentation on ties was not retrievable here; UNVERIFIED, and the test resumes 10,000 tied rows 200 times. | LOSS (suspected) |
| SS-2 | **Snapshot ordering column is not required to be unique.** `WHERE <ordering> > <last>` with `LIMIT` skips every row that ties with the last row of a batch; rows inserted later with a value `<= last` are never read by the snapshot. | LOSS |
| SS-3 | **`prepareCDC` runs only when the position is nil.** A pipeline restarted without a position (state reset, new pipeline id) reuses `CREATE STREAM IF NOT EXISTS` and `CREATE TRANSIENT TABLE IF NOT EXISTS` and so inherits another run's stream offset and tracking rows. That duplicates rather than loses, but a stream that the previous run advanced _past_ rows this run's snapshot predates means those rows are only in the old tracking table, which the new run reads from offset 0: duplicates. A stream or table created by someone else under the same derived name is silently adopted. Names are `conduit_stream_<table>` / `conduit_tracking_<table>` with no pipeline identity. | Duplicate / adoption of foreign state |
| SS-4 | **Tracking table is never trimmed and `Ack` is a no-op.** Not loss (the tracking table is the durable buffer and is what makes the design sound), but it grows without bound, and dropping or truncating it makes every stored position point at different or missing rows with no error. | LOSS on external truncation; cost otherwise |
| SS-5 | **Stale stream** after retention. The documentation states a stream becomes stale when its offset falls outside the source table's retention and "historical data and any unconsumed change records ... are no longer accessible" ([Introduction to streams](https://docs.snowflake.com/en/user-guide/streams-intro), "Data retention period and staleness"). The connector surfaces the Snowflake error (loud), but there is no coded error and no documented recovery; the fix is `CREATE STREAM`, which is a gap by definition. | LOUD, recovery must fail closed |
| SS-6 | **Schema drift on the source table.** The tracking table is `LIKE` the source at first run. With no `columns` configured, a later `ADD COLUMN` makes the positional `INSERT ... SELECT *` fail (loud). With `columns` configured, a new column is silently never captured. The documentation says incompatible schema changes between the offset and the advance "can cause query failures" ([streams](https://docs.snowflake.com/en/user-guide/streams-intro), "Offset storage"). | LOUD / silent by user choice |
| SS-7 | **Value fidelity on read.** Rows are scanned into `interface{}` and `json.Marshal`ed (`snapshot.go`, `cdc.go`). `NUMBER` with scale arrives as a float or string depending on the driver mode, `BINARY` becomes base64 text, `VARIANT` arrives as a JSON string inside a JSON string. Whether `NUMBER(38,x)` loses precision in `gosnowflake v1.19.1` without `WithHigherPrecision` is UNVERIFIED (not read in the module). Payloads are `RawData`, so downstream cannot tell. | LOSS (suspected) |

### ClickHouse destination (`destination/`)

| ID | Gap | Class |
| --- | --- | --- |
| CD-1 | **Update and delete on an engine without mutations are warned and acked.** `Update` and `Delete` begin with `if !w.supportsMutations { Logger.Warn(...); return nil }` (`writer.go`). `Write` then counts the record as written. `Log`, `Memory`, `Null` and other non-MergeTree engines drop every update and delete. Direct violation of invariant 3. | LOSS |
| CD-2 | **Mutations are asynchronous.** `ALTER TABLE ... UPDATE` and `... DELETE` return before the mutation is applied unless `mutations_sync` is set; the documentation states "By default, it is asynchronous" ([ALTER TABLE ... UPDATE](https://clickhouse.com/docs/sql-reference/statements/alter/update)). The connector sets no `mutations_sync`, so a record is acked while its change is queued, and a failed mutation (reported in `system.mutations`, not to the client) is never seen. Invariant 1. | LOSS (ack before durable) |
| CD-3 | **Inserts are not idempotent.** Every `create`, `snapshot` and update-as-insert is a plain `INSERT`. After a crash the SDK redelivers un-acked records and a MergeTree table stores them twice. ClickHouse deduplicates identical insert blocks only under conditions (replicated tables, or `non_replicated_deduplication_window`), and "if you're inserting rows with ... `DEFAULT now()` ... your rows are guaranteed to be unique" ([Deduplication strategies](https://clickhouse.com/docs/guides/developer/deduplication)). The connector sends one row per statement, so there is no stable block to deduplicate. | Duplicate (at-least-once with no dedup) |
| CD-4 | **Numbers pass through float64.** `structurizeData` does `json.Unmarshal(data.Bytes(), &structuredData)` for every record, so an `Int64`/`UInt64` above 2^53 and any `Decimal` are rounded before the driver sees them. | LOSS (silent corruption) |
| CD-5 | **Time handling.** `formatDatetime` uses layout `2006-01-02 15:04:05` for every column whose type contains `Date` (`Date`, `Date32`, `DateTime`, `DateTime64`): sub-second precision is dropped from `DateTime64(n)`. The string branch formats without `.UTC()`, while the `time.Time`, `int` and `float64` branches convert to UTC, so `2024-01-01T10:00:00+05:00` is stored as `10:00:00`. | LOSS (truncation, shift) |
| CD-6 | **`clickhouse.table` metadata overrides the table.** A record that carries metadata `clickhouse.table` is written to that table, while `columnTypes` was read only for the configured table (`getTableName`, `convertStructureData`). Conversions are then applied with the wrong table's types. | LOSS (wrong conversion) |
| CD-7 | **One statement per record and no batching.** Not a loss. ClickHouse recommends large inserts to avoid too many parts; at v0.18.1 `Write` receives a batch and issues N statements. A performance and part-count risk; benchi. | Performance |
| CD-8 | **Array columns wrap the value in `clickhouse.ArraySet`.** Whether an `Array(T)` insert receives the intended value is UNVERIFIED (the type is documented for `IN`-list expansion). The test inserts `Array(Int32)`, `Array(String)` and `Array(Nullable(String))`. | LOSS (suspected) |

### ClickHouse source (`source/iterator/`)

| ID | Gap | Class |
| --- | --- | --- |
| CS-1 | **Ordering column with ties.** `WHERE <ordering> > <last> ORDER BY <ordering> LIMIT n`: rows tying with the last row of a batch are skipped, and rows inserted later with a value `<= last` (same-second `DateTime`, late inserts across replicas) are never read. | LOSS |
| CS-2 | **Position is a JSON `any`.** `Position{LastProcessedValue any}` round-trips through `encoding/json`, so a `UInt64`/`Int64` above 2^53 loses precision on resume (skip or duplicate) and `DateTime64` comes back as an RFC 3339 string compared to a typed column. | LOSS (suspected) |
| CS-3 | **"CDC" is an append-only tail.** Updates and deletes in the table are never seen; an updated `ReplacingMergeTree` row appears only if the application re-inserts it, as a new `create`. The mode is documented as "CDC" in the README. Must be named for what it does. | Semantic |
| CS-4 | Minor: `loadRows` assigns `iter.rows` without closing the previous result set (connection and cursor leak per poll); `checkSupportMutations` tests an `err` that `QueryRowx` never sets. | Resource leak |

## Alternatives considered

### A. Fix in place, per connector, in the labs repositories (chosen)

One migration PR, then one fix PR per gap class, like Redis. Each repo keeps its history and its issues; the registry
entry points at the same module path. The labs repos are Apache-2.0 and CI is already configured.

### B. Rewrite both on a warehouse family core first

Build the shared warehouse core (types, stage-and-merge, schema policy) once and port Snowflake and ClickHouse onto it.
Lost: the core has no design and no code anywhere in the org (v0.23 catalog plan, finding 1), BigQuery and DuckDB are
being designed separately and will not agree on one core in time, and ClickHouse is not a stage-and-merge system. A core
earns its place with two real implementations (the YAGNI rule in `CLAUDE.md`); there will be two (BigQuery, DuckDB), so
extraction after both land is the cheaper order. Snowflake and ClickHouse certify now and can move to a core later
without a serialized-format change (neither stores state beyond the position and, for Snowflake, a tracking table).

### C. Declare Snowflake destination "early stage" and certify only ClickHouse

The README already says "The Snowflake Destination is still in early stages of development". Lost: the roadmap item
and the `mysql-snowflake` template need it; "early stage" is a documented limitation, which the October rules refuse
for the silent-corruption rows (SD-1 to SD-7). The honest version of this alternative is already in the plan as the
fallback: if decision 1 (a CI account) is refused, Snowflake cannot be marked supported at all, and it stays Community.

### D. Replace the Snowflake source tracking-table design with `CHANGES` queries

Snowflake `CHANGES` clauses read change data by time travel without a stream. Lost: they depend on time-travel
retention (a hard external limit on resume age) and still need a durable position that is not an `OFFSET`. The tracking
table is the right buffer; the defect is its ordering key (SS-1), which a monotonic sequence column fixes.

### E. ClickHouse updates and deletes as `ReplacingMergeTree` rows instead of mutations

Write every change as an insert with a version and a deleted flag, and leave resolution to `FINAL` or background
merges. This is the idiomatic ClickHouse answer and the one the docs recommend for "frequent deletions or corrections"
([ALTER TABLE ... DELETE](https://clickhouse.com/docs/sql-reference/statements/alter/delete)). It is the recommended
second mode, not the only one: it requires a table engine the user chose (`ReplacingMergeTree(version, is_deleted)`),
which the connector can check at Open, and it makes inserts idempotent for free. Mutations stay as the mode for plain
`MergeTree`, made synchronous and bounded.

## Decision

### Snowflake

1. **Migration PR (S1).** SDK v0.18.1, `connector.yaml` as the spec, `Config()` API, hamba to iskorotkov swap, fix the
   CI env names so acceptance reads the secret, run acceptance v1 against the account, coded-error package,
   `docs/external-state.md` with the catalogue. Tier 1.
2. **Destination fixes (S2).** Per batch, derive the schema from the union of all records (or from the record schema in
   metadata), never from record 1. A column absent from the table is `SNOWFLAKE_SCHEMA_DRIFT` unless `schema.evolve:
   add` (add nullable columns only; never narrow, rename or drop). Nested values are written as JSON text into
   `VARIANT`; `[]byte` into `BINARY` (hex); Avro decimals into `NUMBER(p,s)`; a type with no exact mapping is
   `SNOWFLAKE_VALUE_UNSUPPORTED` (opt-in `value.allowLossy` for the old behavior). Empty string versus NULL is preserved
   by `EMPTY_FIELD_AS_NULL = FALSE` and an explicit `NULL_IF = ('\N')` sentinel, or by staging Parquet/JSON instead of
   CSV if the test shows CSV cannot carry both. Timestamps are staged as ISO-8601 strings with an explicit offset, never
   as integers. A missing key field is `SNOWFLAKE_KEY_MISSING`; composite keys are supported (`primaryKey` accepts a
   list). Raw payloads are decoded into the right variable and tested. Identifiers are quoted; `SHOW TABLES LIKE` is
   replaced by an `INFORMATION_SCHEMA` lookup on one pinned connection (`db.Conn(ctx)`), which removes the `RESULT_SCAN`
   race. Tier 1.
3. **Delete mode and stage isolation (S3).** `delete.mode`: `soft` (today's behavior, still the default so existing
   tables keep working, with the delete-marker insert for a missing key made opt-in) and `hard` (`WHEN MATCHED AND op =
   'delete' THEN DELETE`). The stage name defaults to a name derived from the pipeline and connector id; `CREATE STAGE`
   (not `OR REPLACE`) and a stage that exists and is not ours is `SNOWFLAKE_STAGE_FOREIGN`. After `MERGE`, the connector
   verifies the staged file was read (`ROWS_PARSED` from the `MERGE` result or a `COUNT` over the file) equals the rows
   written; a mismatch is `SNOWFLAKE_STAGE_FILE_MISSING` and the batch is not acked. Tier 1.
4. **Source fixes (S4).** The tracking table gets a monotonic sequence column (`IDENTITY`/`AUTOINCREMENT` is not
   guaranteed gap-free or ordered under concurrency, so the drain assigns `ROW_NUMBER() OVER (ORDER BY METADATA$ROW_ID,
   METADATA$ACTION)` plus a persisted per-drain base offset in a one-row control table, written in the same transaction
   as the drain); position becomes that sequence value, not `OFFSET`. Position gets a version field and a migration for
   existing `(BatchID, IndexInBatch)` positions (the old position is accepted once, converted by re-reading the old
   table in its legacy order and failing closed if the tracking table has more than one drain:
   `SNOWFLAKE_POSITION_LEGACY_AMBIGUOUS`). Snapshot requires a unique ordering column (verified at Open against the
   primary key or a uniqueness query; else `SNOWFLAKE_SNAPSHOT_ORDERING_NOT_UNIQUE`). Stream and tracking table names
   include the pipeline and connector id; an existing object not created by this connector instance (comment tag
   `conduit:<connector-id>`) is `SNOWFLAKE_CDC_STATE_FOREIGN`. Stale stream, tracking table missing, tracking table row
   count below the position, stream recreated since the position: each a coded error and a stop. The recovery verb is a
   documented re-snapshot, never an automatic `CREATE STREAM`. The tracking table is trimmed only after a position is
   acked past it (the SDK calls `Ack`; the iterator deletes rows at or below the acked sequence in batches). Tier 1.
5. **Verification (S5).** Acceptance v2 against the account on a schedule plus same-repo PRs, the external-state suite,
   kill -9 chaos (destination mid-`PUT`, mid-`MERGE`; source mid-drain), upgrade test for the position. Tier 1.
6. **Templates, benchi, docs (S6).** `mysql-snowflake` template with its e2e (needs MySQL GA, v0.23 plan item 4), benchi
   baseline, README delivery semantics, registry entry. Tier 2.

### ClickHouse

1. **Migration PR (C1).** SDK v0.18.1, `connector.yaml`, coded errors, ClickHouse in docker compose and as a CI service
   container so acceptance v1 runs, `docs/external-state.md`. Tier 1.
2. **Destination fixes (C2).** Engine capability is checked at Open and per record: `Update`/`Delete` on a table whose
   engine cannot take them is `CLICKHOUSE_ENGINE_UNSUPPORTED_OP`, not a warning. `write.mode`: `mutation` (plain
   MergeTree; `mutations_sync = 2` on the statement so the ack follows application; a failed mutation surfaces as the
   statement's error) or `versioned` (ReplacingMergeTree with a version and `is_deleted` column, verified at Open;
   updates and deletes are inserts).

   **Ordering within a key is preserved (invariant 4).** The batch is processed in order. Only a _run of consecutive
   inserts_ is sent as one batched `INSERT`; that run is flushed (and its result awaited) before the next update or
   delete is issued, and a mutation is awaited before the next run starts. Records for one key therefore reach
   ClickHouse in arrival order whatever the batching. (Batching across a mutation would put, for example, `create k,
   update k, delete k, create k` in the wrong final state.) A property test (`pgregory.net/rapid`) generates random
   operation sequences over a small key space, splits them into random batches, runs them against a real ClickHouse and
   compares the final table with an in-memory model; it is the gate for this PR.

   **What `versioned` mode stores in the version column.** Not the record's position (opaque bytes, no order across
   sources or restarts) and not `opencdc.readAt` (the SDK re-stamps it with `time.Now()` every time a record is read, so
   a record re-read after a restart gets a newer value than the original:
   `conduit-connector-sdk@v0.18.1/source.go:531,553,576,599`). The version is **a source-provided order that is
   monotonic per key and identical on every re-read of the same change**, named in config as `version.from:
   metadata:<key>` (for example a log sequence number or binlog coordinate the source writes into record metadata) or
   `version.from: payload:<column>` (a column the application keeps monotonic per key, such as a row version). It is
   converted to `UInt64` (or `DateTime64` for an event-time column) exactly, never through `float64`. A delete takes its
   version from the delete record's own order value, which a CDC source assigns to the delete event, so a delete
   outranks the last upsert of its key. A redelivered record carries the same version and collapses at merge; a
   re-snapshot after a restart carries order values at or below the current rows, so it cannot overwrite newer rows. If
   `version.from` is not set, or a record lacks the value, `versioned` mode refuses with `CLICKHOUSE_VERSION_UNDEFINED`;
   there is no wall-clock fallback. Whether the Postgres, MySQL and other connectors write a usable order value into
   metadata is UNVERIFIED and is a prerequisite check in C2 (the template pairs `kafka-clickhouse`, whose source is
   Kafka: there the Kafka offset is per partition and not an order across partitions, so Kafka-sourced `versioned`
   pipelines must use a payload column or stay in `mutation`/`plain`). Numbers are never routed through `float64`
   (decode with `UseNumber` and convert per column type; a value that cannot fit the column is
   `CLICKHOUSE_VALUE_UNSUPPORTED`). `DateTime64(n)` keeps its fractional digits to `n`; strings are converted to UTC.
   `clickhouse.table` metadata is honored only when it equals the configured table or an allow-list entry, and column
   types are loaded per table. There is **no `insert_deduplication_token`**: a token derived from a batch's first and
   last position cannot work, because batch boundaries change after a restart, so a redelivered batch is a different
   block; `plain` mode states duplicates as its contract. Tier 1.
3. **Source fixes (C3).** The source **refuses to start** unless the table's ordering column is declared with
   `ordering.guarantee: insert-monotonic` (no default; absent is `CLICKHOUSE_SOURCE_ORDERING_UNDECLARED` at Open). The
   declaration is the stated contract that every new row has an ordering value strictly greater than all rows already
   visible, which a polling cursor needs and which ClickHouse cannot enforce or verify. The connector checks what it can
   check at Open (the column exists, is not `Nullable`, and is the leading column of the sorting key or a documented
   exception) and says in the README that a wrong declaration is the user's. No detector is claimed to catch a
   violation: a `count() WHERE ordering <= cursor` comparison can be masked by concurrent deletes, TTL or
   ReplacingMergeTree merges, so it exists only as a warning counter and is never relied on. Ties are removed by a
   `(ordering, key)` tuple cursor (`WHERE (ordering, key) > (last_ordering, last_key)`). Position stores typed values
   with a type tag and a version. The mode is renamed in docs and spec to "append-only tail". Result sets are closed.
   For sources that cannot give the guarantee the answer is not this connector. Tier 1.
4. **Verification (C4).** Acceptance v2, the external-state suite, kill -9 chaos, upgrade test. Tier 1.
5. **Template, benchi, docs (C5).** `kafka-clickhouse` template with its e2e, benchi baseline, README, registry. Tier 2.

## Delivery semantics

### Snowflake destination

- **Upsert.** One `MERGE` per file, keyed on the configured key column(s). Within a batch, records are deduplicated to
  the last record per key _by arrival order within the batch_ (not by `opencdc.readAt` alone), so a single `MERGE` never
  has two source rows for one target row. Without that, Snowflake's own rule applies: with
  `ERROR_ON_NONDETERMINISTIC_MERGE` at its default of `TRUE` the merge errors, with `FALSE` "one row from among the
  duplicates is selected ... the row selected is not defined"
  ([MERGE](https://docs.snowflake.com/en/sql-reference/sql/merge), "Duplicate join behavior"). The connector must never
  rely on that parameter (it is session-settable by the account). The current dedup is correct in intent and is kept,
  with the missing-key hole (SD-6) closed.
- **Delete.** `soft` or `hard` per `delete.mode`; see SD-8.
- **Idempotency.** `MERGE` by key is idempotent for redelivery: a redelivered batch writes the same final row per key,
  because the batch is the unacked tail and no later batch has run. `created_at`/`updated_at` columns are written from
  `opencdc.readAt`, which the SDK re-stamps on every read, so a replayed record writes a newer timestamp than the first
  attempt; that is a value difference in bookkeeping columns, not in data columns, and the README says so. In-batch
  ordering by `readAt` is replaced by arrival order, which is stable.
- **At-least-once.** `Write` returns `len(records)` only after the `MERGE` transaction commits. A failure returns `(0,
  err)`; the whole batch is retried. No partial progress is acked.
- **Duplicates at the destination.** None for keyed tables. For a keyless pipeline the connector refuses to start
  (`SNOWFLAKE_KEY_REQUIRED`), because an append with no key duplicates on every redelivery.
- **Ordering.** Per key, in batch order. Across keys, none.

### Snowflake source

At-least-once. A record is a position `(drain sequence)`; `Ack` advances the trim watermark. A crash between delivery
and ack redelivers from the last acked sequence. Updates arrive as a delete/insert pair from the stream; the connector
emits one `update` (the pair is collapsed by `METADATA$ISUPDATE`) and never a lone delete for the pair half. Ordering is
per drain sequence, which follows stream order within a drain and drain order across drains.

### ClickHouse destination

- **`mutation` mode.** Update and delete are `ALTER TABLE ... UPDATE/DELETE ... WHERE <key>` with `mutations_sync = 2`.
  Idempotent by key (the same mutation twice yields the same state). Throughput is bounded (mutations rewrite parts);
  the mode is for low-rate corrections, which the documentation says outright ("a heavy operation not designed for
  frequent use").
- **`versioned` mode.** Every record is an insert with `version` taken from the configured source order (`version.from`,
  see _Decision_) and an `is_deleted` flag; readers use `FINAL` or `argMax`. Idempotent: a redelivered record has the
  same version and is collapsed by merge. Undefined order is refused.
- **`plain` mode (insert only).** Duplicates on redelivery are the contract unless the table dedups the batch. The
  connector refuses `update`/`delete` records in this mode with `CLICKHOUSE_ENGINE_UNSUPPORTED_OP`.
- **Ordering.** Per key, arrival order: consecutive inserts are batched, and the run is flushed and awaited before any
  update or delete.
- **At-least-once.** A record is acked only after its statement returns (`mutations_sync = 2` for mutations; the insert
  batch returns). `Write` returns `i` for the first failed record.

### ClickHouse source

At-least-once, append-only. Position is the `(ordering, key)` tuple. Updates and deletes are not captured.

## Schema handling (invariant 6)

| Case | Snowflake destination | ClickHouse destination |
| --- | --- | --- |
| New column in a record | `SNOWFLAKE_SCHEMA_DRIFT` and stop; `schema.evolve: add` adds a nullable column with the inferred or record-schema type, then writes | `CLICKHOUSE_SCHEMA_DRIFT` and stop; `schema.evolve: add` runs `ALTER TABLE ADD COLUMN IF NOT EXISTS` with a nullable type |
| Column missing from a record | NULL for nullable columns; for a NOT NULL column `SNOWFLAKE_NULL_VIOLATION` and stop | same, `CLICKHOUSE_NULL_VIOLATION` |
| Type mismatch (string into number, wider into narrower) | `SNOWFLAKE_VALUE_UNSUPPORTED` and stop; never coerced | `CLICKHOUSE_VALUE_UNSUPPORTED` and stop |
| Value that does not fit (int above 2^63, decimal scale overflow, `DateTime64` precision) | error, never rounded | error, never rounded |
| Nested object / array | `VARIANT`/`ARRAY`/`OBJECT` as JSON, exact | `JSON`, `Map` or `Array` only if the column type matches, else error |
| Column rename or drop in the source | the connector never renames or drops; the next record with the old name is drift | same |
| Source schema change while reading | `SNOWFLAKE_CDC_STATE_FOREIGN`/schema error and stop (SS-6) | n/a (poll reads current table) |

The policy is the SDK's own (`schema.extract` and the record schema in metadata), not a connector DSL.

## External-state catalogue

What can happen to the system behind the connector while Conduit is not looking. Test names are the names the tests will
have; each lives in `test/externalstate/` of its repo (the layout `conduit-connector-postgres#451` uses). A row marked
**expected failure** stays in the suite as an expected failure until its fix PR lands, and the runner fails when it
starts passing for another reason.

### Snowflake

| Case | Today (by reading) | After | Test | Real account needed |
| --- | --- | --- | --- | --- |
| Source table dropped and recreated (`CREATE OR REPLACE TABLE`) while stopped | stream and tracking table survive or break; position resumes against a different table (SS-3, SS-6) | `SNOWFLAKE_CDC_STATE_FOREIGN` | `TestSourceExternalState_TableRecreated` | yes |
| Stream dropped | `GetTrackingData` fails (loud) | coded, no auto-recreate | `TestSourceExternalState_StreamDropped` | yes |
| Stream dropped and recreated by someone else | silently adopted by the next fresh start; mid-run: INSERT sees only new changes, gap is silent | `SNOWFLAKE_CDC_STATE_FOREIGN` (comment tag mismatch) | `TestSourceExternalState_StreamRecreated` | yes |
| Stream stale (retention passed, connector stopped) | Snowflake error surfaced | `SNOWFLAKE_STREAM_STALE`, no auto-recreate | `TestSourceExternalState_StreamStale` | yes (needs a 1-day retention table and a day, or the account parameter; marked **scheduled**, not per-PR) |
| Tracking table dropped | `GetTrackingData` fails (loud) | coded | `TestSourceExternalState_TrackingDropped` | yes |
| Tracking table truncated or rows deleted | position reads other rows or none, no error (SS-4) | `SNOWFLAKE_TRACKING_REWOUND` (row count below position) | `TestSourceExternalState_TrackingTruncated` | yes |
| Tracking table restored by `UNDROP` or cloned | positions refer to a different drain history | `SNOWFLAKE_TRACKING_REWOUND` (control-table identity mismatch) | `TestSourceExternalState_TrackingRestored` | yes |
| Source restored from a clone/time travel | stream offset predates data | `SNOWFLAKE_CDC_STATE_FOREIGN` | `TestSourceExternalState_SourceRestored` | yes |
| Account failover/replication to another region | UNVERIFIED whether streams replicate | catalogued, expected failure until a test shows the behavior | `TestSourceExternalState_AccountFailover` | no (cannot be reproduced on a trial account; marked **expected failure, UNVERIFIED**) |
| Two pipelines on one table | both share one stream and one tracking table (SS-3) | distinct names per connector id | `TestSourceExternalState_TwoPipelines` | yes |
| Ordering ties on resume | skip or duplicate (SS-1) | sequence position, no ties | `TestSourceResume_TiedRows` | yes |
| Snapshot ordering not unique | skips tie rows (SS-2) | `SNOWFLAKE_SNAPSHOT_ORDERING_NOT_UNIQUE` | `TestSourceSnapshot_NonUniqueOrdering` | yes |
| Destination stage replaced or dropped between `PUT` and `MERGE` | UNVERIFIED (SD-10) | `SNOWFLAKE_STAGE_FILE_MISSING` | `TestDestinationExternalState_StageReplaced` | yes |
| Stage owned by another pipeline | replaced (SD-10) | `SNOWFLAKE_STAGE_FOREIGN` | `TestDestinationExternalState_StageForeign` | yes |
| Target table dropped mid-run | `MERGE` fails (loud) | coded, no auto-create after the first batch | `TestDestinationExternalState_TargetDropped` | yes |
| Target table recreated with a different schema | exact-schema check fails or, if records[0] is a delete, is skipped (SD-1) | `SNOWFLAKE_SCHEMA_DRIFT` | `TestDestinationExternalState_TargetRecreated` | yes |
| Column added/dropped/retyped on the target | as above | drift error, or `schema.evolve: add` | `TestDestinationExternalState_TargetColumnChanged` | yes |
| Privilege revoked (`USAGE` on stage/warehouse, `INSERT`/`UPDATE` on table) | statement error (loud) | unchanged, coded | `TestDestinationExternalState_PrivilegeRevoked` | yes |
| Warehouse suspended or dropped | auto-resume or error | unchanged, coded | `TestDestinationExternalState_WarehouseSuspended` | yes |
| Session expired / connection half-open | `KeepSessionAlive: true`; failure is a statement error | retried with a fresh connection; ack only after commit | `TestDestinationExternalState_SessionExpired` | yes |
| Connection through a pooler or proxy | unsupported by Snowflake | out of scope | none | no |
| `ERROR_ON_NONDETERMINISTIC_MERGE = FALSE` on the account/user | undefined row chosen if batch dedup fails (SD-6) | batch dedup proven by test, never relies on the parameter | `TestDestinationMerge_NondeterministicOff` | yes |

### ClickHouse

| Case | Today (by reading) | After | Test | Real server needed |
| --- | --- | --- | --- | --- |
| Table engine without mutations (`Log`, `Memory`, `Null`) with update/delete records | warn and ack, dropped (CD-1) | `CLICKHOUSE_ENGINE_UNSUPPORTED_OP` | `TestDestinationExternalState_EngineNoMutations` | yes (compose) |
| Mutation accepted and later fails (`system.mutations` has `latest_fail_reason`) | acked, never seen (CD-2) | statement error with `mutations_sync = 2` | `TestDestinationExternalState_MutationFails` | yes |
| Mutation queued behind a long mutation, connector killed after ack | change not applied (CD-2) | ack follows application | `TestDestinationChaos_KillAfterMutationAck` | yes |
| Redelivery after crash: duplicate inserts | duplicates (CD-3) | per `write.mode` contract | `TestDestinationRedelivery_Plain`, `..._Versioned` | yes |
| `versioned` mode with no `version.from`, or a record missing the value | undefined | `CLICKHOUSE_VERSION_UNDEFINED`, stop | `TestDestinationVersioned_UndefinedRefused` | yes |
| `versioned`: re-snapshot or re-read after a restart carries older or re-stamped values | n/a today | an older order value cannot overwrite a newer row; `readAt` is never used | `TestDestinationVersioned_ReSnapshotAfterRestart` | yes |
| Insert batched across an update or delete of the same key | n/a today (per-record) | runs flushed before mutations; final state equals the model | `TestDestinationOrdering_RandomOpsMatchModel` | yes |
| Table dropped and recreated while running | `INSERT` fails (loud); cached `columnTypes` stale if recreated with new types | refresh `DESCRIBE` on error; `CLICKHOUSE_SCHEMA_DRIFT` | `TestDestinationExternalState_TableRecreated` | yes |
| Column type changed (`ALTER ... MODIFY COLUMN`) | `columnTypes` cached at Open: conversions use old types (CD-5) | re-describe on drift | `TestDestinationExternalState_ColumnModified` | yes |
| Column added/dropped | INSERT of unknown column fails (loud) | drift error | `TestDestinationExternalState_ColumnAdded` | yes |
| Replica lag / failover to a replica behind (Replicated tables) | inserts to a promoted replica succeed; earlier rows absent | out of connector's control; documented with `insert_quorum` guidance | `TestDestinationExternalState_ReplicaFailover` | yes (two-node compose) |
| Insert quorum not reached | error (loud) | unchanged | `TestDestinationExternalState_QuorumFails` | yes |
| Privilege revoked | error (loud) | unchanged, coded | `TestDestinationExternalState_PrivilegeRevoked` | yes |
| Connection half-open (server restart mid-batch) | error at statement; batch retried from the failed record | unchanged | `TestDestinationExternalState_ServerRestart` | yes |
| Large int / decimal / `DateTime64` / tz string | rounded or shifted (CD-4, CD-5) | exact or error | `TestDestinationValues_*` | yes |
| `clickhouse.table` metadata names another table | wrong conversions (CD-6) | refused unless allow-listed | `TestDestinationExternalState_MetadataTable` | yes |
| Source: ordering ties at a batch boundary | skipped (CS-1) | tuple cursor | `TestSourceResume_TiedOrdering` | yes |
| Source: row inserted below the cursor (late insert, replica lag, same-second `DateTime`) | never read (CS-1); no detector can see it soundly (deletes, TTL and merges mask a count-based check) | source refuses to start without `ordering.guarantee: insert-monotonic`; a violation is the declarer's, stated in the README; warning counter only | `TestSourceExternalState_OrderingUndeclaredRefused`, `TestSourceExternalState_LateRowNotClaimedDetected` (asserts the counter is advisory and the row is still skipped, so the limitation stays visible) | yes |
| Source: table truncated or recreated | cursor ahead of data; new rows below it are skipped | `CLICKHOUSE_SOURCE_REWOUND` (max(ordering) below cursor) | `TestSourceExternalState_TableTruncated` | yes |
| Source: large int / `DateTime64` position round trip | precision loss (CS-2) | typed position | `TestSourcePosition_TypedRoundTrip` | yes |

## Failure modes

For the fixes this document proposes (the data-path questions in `CLAUDE.md`):

- **Crash mid-operation.** Snowflake destination: a crash after `MERGE` commit and before ack redelivers; idempotent by
  key. A crash between `PUT` and `MERGE` leaves an orphan staged file (cleaned by name prefix at the next Open; never
  read, because `MERGE` names its file). Snowflake source: the drain `INSERT` and the control-table update commit in one
  transaction; a crash leaves either both or neither. ClickHouse: crash after the batch statement and before ack
  redelivers; see `write.mode`.
- **Network partition.** Statement errors are retried by the SDK with the batch; no partial ack.
- **Duplicate delivery.** Covered per mode above.
- **Out of order.** Snowflake: dedup within a batch is last-by-arrival; across batches ordering follows the pipeline.
  ClickHouse `versioned`: version is the source position order, not wall-clock.
- **Malformed input.** Coded error and stop (or DLQ per pipeline policy). No silent skip.
- **Disk full / quota.** Snowflake stage storage and ClickHouse disk full surface as statement errors; the tracking
  table trim (S4) is what bounds Snowflake source growth.
- **A fix itself fails.** The position migration (S4) fails closed on ambiguity rather than guessing.

## Upgrade and rollback

- **Config.** New parameters have defaults that preserve today's behavior where today's behavior is not a data-integrity
  gap (`delete.mode: soft`, `write.mode: plain` for ClickHouse tables whose engine cannot take updates/deletes). Where
  today's behavior is silent loss, the default changes to fail closed (announce in the v0.23 release notes, warn one
  minor, remove: the deprecation policy in `CLAUDE.md`; for loss gaps the fail-closed default ships immediately and the
  old behavior is the explicit opt-in).
- **Serialized state.** Snowflake source position changes (S4): versioned, N+1 reads N, one-time conversion, upgrade
  test in the PR. Downgrade (N reads N+1) is not supported and is stated in the notes; the tracking table keeps its old
  columns, so a rollback to the old connector sees the old table and a stale `(BatchID, IndexInBatch)`; the control
  table is additive. ClickHouse source position gains a version and typed fields; old positions are accepted.
- **Rollback.** Per PR: revert the commit. S4 and C3 are the only PRs with a state-format change; both ship behind the
  version field and the upgrade test.

## Observability

Metrics (SDK connector metrics plus counters the fix PRs add), per connector: records written, batches,
`MERGE`/statement duration, retries, schema-drift stops, coded-error counts by code, tracking-table rows and trim lag
(Snowflake source), mutations pending and failed (ClickHouse, read from `system.mutations` at Open and on error), stage
files orphaned. Each coded error has a runbook entry in `docs/operations/` (symptom, diagnosis, remediation) in the docs
PR: the `SNOWFLAKE_*` and `CLICKHOUSE_*` codes above, one entry each.

## Test plan

Per connector, in its repo:

1. **Acceptance v2 against the real system in CI** (`AcceptanceTestV2`, revision 2.0.0). ClickHouse: compose service
   plus CI service container. Snowflake: the account on a schedule and on same-repo PRs; fork PRs skip with a loud
   message that says the check did not run, and the tier cannot rest on a fork run.
2. **The external-state suite**, one named test per catalogue row (names above). Expected-failure rows run and must fail
   for the stated reason.
3. **Property tests** (`pgregory.net/rapid`): position round-trip (Snowflake sequence, ClickHouse typed tuple), record
   to CSV/row round-trip for every supported type (no value changes between the record and the stored column), in-batch
   dedup equals last-wins model, and (ClickHouse destination) random create/update/delete sequences split into random
   batches end in the same table state as an in-memory model.
4. **Fuzz**: the CSV writer input, the position parser, the DDL-from-record path.
5. **Chaos (`kill -9`)**: destination mid-`PUT`/`MERGE`/insert/mutation, source mid-drain/mid-poll; count loss and
   duplicates; the pass criterion is zero loss and duplicates only where the mode's contract allows.
6. **Upgrade test**: N to N+1 with a populated tracking table and positions (Snowflake), typed positions (ClickHouse).
7. **Guard mutation**: guards marked `// guard: <name> tests=<regexp>` in each repo; the postgres gate
   (`conduit-connector-postgres#452`) is the template. Not a required check until a green history, per the process
   table.
8. **benchi**: committed configs and environment spec, medians with variance.

## Verification of premises

| Premise | How checked | Result |
| --- | --- | --- |
| Snowflake acceptance skips in CI | read `acceptance_test.go:103-105` and `.github/workflows/build.yml` at `c9664a0` | Skips; workflow env names (`connection`) differ from the name the test reads (`SNOWFLAKE_CONNECTION`) |
| ClickHouse acceptance skips in CI | read `acceptance_test.go:94-96` and workflow at `656e0b7` | Skips; no server |
| Snowflake destination derives schema from `records[0]` | read `csv.go` `GetDataSchema`, `writer.go` `CheckTable` | Confirmed by reading |
| ClickHouse update/delete are acked when the engine lacks mutations | read `writer.go` `Update`/`Delete` | Confirmed by reading |
| `ALTER TABLE ... UPDATE` is asynchronous by default | [ClickHouse docs](https://clickhouse.com/docs/sql-reference/statements/alter/update) fetched 2026-12-03: "By default, it is asynchronous" | Confirmed (documentation) |
| `MERGE` with duplicate source rows errors by default | [Snowflake MERGE docs](https://docs.snowflake.com/en/sql-reference/sql/merge), "Duplicate join behavior" | Confirmed (documentation) |
| Stream stale after retention, and schema change can fail the advance | [Snowflake streams](https://docs.snowflake.com/en/user-guide/streams-intro) | Confirmed (documentation) |
| `EMPTY_FIELD_AS_NULL` default TRUE for CSV file formats | [CREATE FILE FORMAT](https://docs.snowflake.com/en/sql-reference/sql/create-file-format) | Confirmed for loading; **UNVERIFIED** for `SELECT ... FROM @stage` in `MERGE` |
| Integer timestamps are read by magnitude | not retrieved | **UNVERIFIED** |
| `ORDER BY` ties are not stable across executions | not retrieved | **UNVERIFIED** (standard SQL semantics; no Snowflake guarantee found) |
| `MERGE` on a missing staged file selects zero rows | not run | **UNVERIFIED** |
| Snowflake streams replicate on account failover | not checked | **UNVERIFIED** |
| `gosnowflake v1.19.1` returns `NUMBER(38,x)` as float by default | not read | **UNVERIFIED** |
| ClickHouse `Array` insert through `ArraySet` | not run | **UNVERIFIED** |
| `iskorotkov/avro` keeps the `hamba` API surface used | `go.mod:40` shows the module; source not in the cache | **UNVERIFIED** |
| Insert block deduplication cannot help here | [ClickHouse deduplication guide](https://clickhouse.com/docs/guides/developer/deduplication) describes block-level dedup and `insert_deduplication_token`; batch boundaries change after a restart (reasoning), so the token is not used | Confirmed (documentation + reasoning) |
| `opencdc.readAt` is re-stamped on every read, as `UnixNano` | read `conduit-connector-sdk@v0.18.1/source.go:531,553,576,599` and `conduit-commons@v0.13.1/opencdc/metadata.go:168-169` | Confirmed (source read) |
| Source connectors put a usable per-key order value in metadata | not checked | **UNVERIFIED**; C2 prerequisite |

## Effort estimate

Unit: agent-days (8 hours). Build days are one author session including tests and local CI. Review is **4 rounds per
Tier 1 PR and 2 per Tier 2 PR at 0.5 to 2 hours a round**: Tier 1 is 0.25 to 1.0 days, Tier 2 is 0.125 to 0.5 days. No
padding. The two ends are shown instead of one number because the round length is the unknown; the middle is a fair
planning number.

| PR | Repo | Scope | Tier | Build | Review (lo-hi) | Total (lo-hi) |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | Conduit | This design doc | 2 | 1.00 | 0.125-0.50 | 1.13-1.50 |
| S1 | snowflake | SDK v0.18.1, hamba swap, CI env fix, acceptance v1 on the account, coded errors, `external-state.md` | 1 | 2.00 | 0.25-1.00 | 2.25-3.00 |
| S2 | snowflake | Destination: union schema, exact values, key handling, quoting, pinned connection | 1 | 3.00 | 0.25-1.00 | 3.25-4.00 |
| S3 | snowflake | `delete.mode`, stage isolation, staged-file verification | 1 | 1.00 | 0.25-1.00 | 1.25-2.00 |
| S4 | snowflake | Source: sequence position, control table, foreign-state guards, trim, position migration and upgrade test | 1 | 3.00 | 0.25-1.00 | 3.25-4.00 |
| S5 | snowflake | Acceptance v2, external-state suite, chaos | 1 | 3.00 | 0.25-1.00 | 3.25-4.00 |
| S6 | snowflake + Conduit | benchi, docs, runbooks, registry, `mysql-snowflake` template and e2e | 2 | 1.50 | 0.125-0.50 | 1.63-2.00 |
| C1 | clickhouse | SDK v0.18.1, compose and CI service, acceptance v1, coded errors, `external-state.md` | 1 | 1.50 | 0.25-1.00 | 1.75-2.50 |
| C2 | clickhouse | Destination: engine check, `write.mode`, ordered insert runs, versioned mode, sync mutations, exact values, model-based property test | 1 | 3.00 | 0.25-1.00 | 3.25-4.00 |
| C3 | clickhouse | Source: ordering declaration, tuple cursor, typed position | 1 | 1.50 | 0.25-1.00 | 1.75-2.50 |
| C4 | clickhouse | Acceptance v2, external-state suite, chaos, upgrade test | 1 | 2.00 | 0.25-1.00 | 2.25-3.00 |
| C5 | clickhouse + Conduit | benchi, docs, runbooks, registry, `kafka-clickhouse` template and e2e | 2 | 1.50 | 0.125-0.50 | 1.63-2.00 |
| | | **Total** | | **24.00** | **2.63-10.50** | **26.6-34.5** |

Build days are the fresh-context reviewer's re-derivation (S1 2, S2 3, S3 1, S4 3, S5 3, S6 1.5, C1 1.5, C2 3, C3 1.5,
C4 2, C5 1.5, this document 1). I adopt them in place of my earlier 34.0: the earlier figures priced each PR as a
first-of-kind build, while the Redis migration (#201) and fix PRs (#202-#206) show the recipe repeating, and the per-PR
code in each fix is small next to its tests. The added scope from this revision (ordered insert runs, the version
definition, the ordering declaration) fits inside C2 and C3 at these numbers; if the model-based property test needs
more than a day, C2 grows first.

Subtotals: Snowflake (S1-S6) 14.9 to 19.0; ClickHouse (C1-C5) 10.6 to 14.0; this document 1.1 to 1.5.

Sequence: C1 then C2, C3 (independent), then C4, C5. S1 first, then S2, S3 and S4 (independent of each other), S5, S6.
The two connectors run in parallel. Critical path for ClickHouse about 8 build days (C1, C2, C4, C5); for Snowflake
about 9.5 (S1, S4, S5, S6), and S5/S6 cannot start before decision 1 (the account). S6's template needs MySQL GA (v0.23
plan, item 4) and is the item most likely to slip. The estimate assumes the account exists; without it S1 to S6 do not
reach `verified` and the Snowflake total is S1-S4 only (9.0 build days) with no tier.

## Risk tier per PR

| PR | Tier | Why |
| --- | --- | --- |
| 1 (this) | 2 | Docs only |
| S1, C1 | 1 | SDK under the source read/ack path and destination write path (same reasoning as `conduit-connector-redis#201`) |
| S2, C2 | 1 | Destination write path, value fidelity |
| S3 | 1 | Delete semantics, stage ownership |
| S4, C3 | 1 | Position and state format, ack and resume logic |
| S5, C4 | 1 | Chaos and external-state suites gate the data path; test-only but they define what "safe" means |
| S6, C5 | 2 | Docs, benchmark, template |

## Open decisions for DeVaris

1. **A Snowflake account for CI.** Without it Snowflake cannot be marked supported. Recommend: one trial-then-paid
   account under a dedicated org with an XS warehouse, auto-suspend 60 seconds, a resource monitor capped at a fixed
   monthly credit budget, key-pair authentication with the private key as a repository secret, a role limited to one
   database, scheduled nightly plus same-repo PRs. The alternative is "Snowflake stays Community, `mysql-snowflake`
   drops from v0.23", which is the honest fallback and costs nothing. I cannot estimate the credit spend without running
   the suite on a real account; UNVERIFIED, the S1 PR reports measured credits per run.
2. **Delete default for the Snowflake destination.** Recommend keep `soft` as the default (existing tables keep working,
   and the history is what many CDC users want) with `hard` as an option and the delete-marker insert for a missing key
   made opt-in. The alternative, `hard` by default, is the least surprising to new users but changes behavior for anyone
   running it today.
3. **ClickHouse default `write.mode`.** Recommend `plain` for tables whose engine is MergeTree with no version column
   and `versioned` auto-selected when the engine is `ReplacingMergeTree` and the version/deleted columns are configured;
   in `plain` an `update` or `delete` record is a coded error, not a mutation, unless `write.mode: mutation` is set
   explicitly. Mutations are the dangerous default (heavy, synchronous cost), and the explicit name is the point.
4. **Source naming.** Recommend renaming the ClickHouse "CDC" mode to "append-only tail" in spec and docs now (CS-3),
   with a one-minor alias.
5. **Certification target.** Recommend aiming both at `verified` plus the rest of the bar and asking for the tier
   decision (family core, project maintenance) separately, per decisions 1 and 2 of the v0.23 catalog plan. If you want
   `certified` in v0.23, both repos must also move to `ConduitIO`, which this plan does not schedule.
6. **Order and cut line.** Recommend ClickHouse C1 to C5 first, Snowflake S1 to S4 immediately after in parallel (they
   need no account until S5), and treat S5/S6 and the `mysql-snowflake` template as the v0.23 items at risk. If time
   forces a cut, cut S6 and C5's template, not S2/S3/C2 (the loss fixes).
7. **Where the fix PRs land.** Recommend the labs repositories, per the Redis precedent, and the registry lists them as
   Community until a tier decision; no transfer proposed here.

## Related

- `ROADMAP.md` v0.23 catalog items; [v0.23 catalog connector plan](20261203-v023-catalog-plan.md);
  [catalog inventory](../catalog-inventory.md); [scorecard](../catalog/scorecard.md)
- `conduitio-labs/conduit-connector-redis` #201-#206 and its `docs/external-state.md` (the template)
- `conduitio-labs/conduit-connector-postgres` #451 (external-state suite), #452 (guard mutation gate)
- [Registry license and tier](20261008-registry-license-and-tier.md), [templates gallery](20260723-templates-gallery.md)
- Companion designs: BigQuery destination and DuckDB/MotherDuck destination (`20261203-bigquery-destination.md`,
  `20261203-duckdb-motherduck-destination.md`)
