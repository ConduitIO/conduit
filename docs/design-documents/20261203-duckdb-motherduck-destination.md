# DuckDB / MotherDuck destination

Roadmap: v0.23, "**Catalog:** DuckDB / MotherDuck destination with the warehouse family: upsert and delete by source
key, schema evolution. Ships as a standalone gRPC connector so the DuckDB CGO driver never enters the engine binary. A
Postgres CDC to DuckDB/MotherDuck template is part of its definition of done." Risk tier of this PR: Tier 2 (docs only).
Every implementation PR below carries its own tier in _Risk tier per PR_. This document is design only: no product code.

## Summary

Build a standalone Go connector, `conduit-connector-duckdb`, that writes OpenCDC records into DuckDB. One code path
serves two targets: a **local DuckDB file** (embedded) and **MotherDuck** (remote, `md:` connection). Upsert and delete
go through one transaction per batch: the batch is folded in Go to one effective record per key (carrying only the
columns the records had), staged in a table, and applied with a single `MERGE INTO` (update, insert, delete). A batch
commits, or does not, as a unit; `Write` returns the batch length only after `COMMIT` returns. Replays are idempotent by
key.

Two facts shape everything. First, DuckDB allows **one read-write process per database file**: while the connector holds
a local file open, no other process can read or write it. That makes the embedded mode a poor "pipeline into a file my
BI tool reads" and a good "pipeline into a file that is queried when the pipeline stops, or served by something else".
The production story for concurrent readers is MotherDuck (or DuckDB 2.0's Quack remote protocol / DuckLake, which I
document but do not build in v0.23). Second, DuckDB's own `INSERT ... ON CONFLICT DO UPDATE` does not give
last-writer-wins when one statement contains several rows for one key (the documentation says so), and its `MERGE INTO`
errors in that case; the connector must never let a statement see duplicate keys. Both are handled by folding the batch
to one effective record per key and staging it. A third fact: records may be **partial** (a Postgres update that leaves
out an unchanged TOASTed value), and an upsert that writes NULL for the missing columns would silently blank them; the
connector updates only the columns a record carries, and refuses a partial record that has no existing row to patch.

Estimate: **13.8 to 19.0 agent-days** (8 PRs), the fresh-context reviewer's build-day figures, adopted. See _Effort
estimate_.

Everything about DuckDB and MotherDuck below is from their documentation fetched 2026-12-03 (cited, DuckDB documentation
version 2.0) or from the Go driver README. Nothing was run: Docker is hung, disk is tight, and there is no MotherDuck
account here. Everything not read is marked UNVERIFIED, and PR D2 starts by running each UNVERIFIED line against a real
DuckDB build and (for the MotherDuck lines) a real account, and citing the command and output.

## Context

### What exists

- Nothing in Go in the org. `docs/catalog-inventory.md` and the v0.23 catalog plan list DuckDB/MotherDuck as "nothing
  exists". The roadmap notes the v0.23 Parquet and Iceberg outputs are "already directly queryable by DuckDB"; this
  connector is the warehouse-style destination with upsert and delete, which those are not.
- The Go driver moved. `github.com/marcboeker/go-duckdb` states "This project has moved to
  [github.com/duckdb/duckdb-go](https://github.com/duckdb/duckdb-go) starting with `v2.5.0`" (README, fetched
  2026-12-03). New code uses `github.com/duckdb/duckdb-go`. It is a cgo driver: it needs CGO and a prebuilt DuckDB
  static library per platform; "the Go compiler automatically disables CGO when cross-compiling" and `v2` "drops
  pre-built FreeBSD support" (README). The exact current module version and the prebuilt-platform matrix for the DuckDB
  2.0 line are UNVERIFIED.
- The parallel BigQuery design (`20261203-bigquery-destination.md`) defines the "warehouse destination contract"
  (durable-prefix `Write`, keyed upsert and a delete mode, idempotent replays or a stated duplicate contract, no silent
  coercion with coded errors, additive-only schema policy with `halt` default, stated visibility after ack). This
  connector is the second instance of it, including its item (7): a record is a full row image or a partial one,
  explicitly, and an upsert never blanks a column the record did not carry.

### DuckDB facts this design relies on

From [Concurrency](https://duckdb.org/docs/2.0/connect/concurrency.html),
[INSERT](https://duckdb.org/docs/2.0/sql/statements/insert.html), [MERGE
INTO](https://duckdb.org/docs/2.0/sql/statements/merge_into.html),
[Appender](https://duckdb.org/docs/2.0/data/appender.html), all DuckDB 2.0 documentation, fetched 2026-12-03:

- **Single writer process.** "Read-write mode: one process can both read and write to the database. Read-only mode:
  multiple processes can read from the database, but no processes can write." Within the process "multiple concurrent
  writes will succeed", appends never conflict, and two threads editing (update or delete) the same row conflict ("the
  second thread ... will fail with a conflict error"). Access is controlled with file locks, "exercise extra caution
  when accessing a DuckDB database file in a shared directory (e.g., ... network attached storage)".
- **Multiple processes, 2.0.** "Writing to DuckDB's native database format from multiple processes is supported through
  the Quack remote protocol ... first released in DuckDB 1.5.3" with a "polished version" in 2.0; alternatively DuckLake
  with a PostgreSQL catalog ("DuckLake 1.1, intended for production use, was released alongside DuckDB 2.0"). Maturity
  of Quack is UNVERIFIED beyond that page.
- **`ON CONFLICT DO UPDATE`.** Conflict target defaults to the primary key. "When a single `INSERT` statement contains
  multiple to-be-inserted rows that share the same conflict target, DuckDB applies only one update per conflicting key,
  and the row that wins is not guaranteed to be the last one in insertion order ... If you need last-writer-wins
  semantics, deduplicate" the input.
- **`MERGE INTO`.** An alternative to `ON CONFLICT` "that doesn't need a primary key". "A `MERGE INTO` statement may not
  affect the same target row more than once": a target row that matches several source rows with an applicable `WHEN
  MATCHED` clause "throws an error" ("MERGE INTO command cannot affect the same target row more than once ... ensure the
  source rows are deduplicated or the ON condition is unique"). That is the safe failure: loud, not silent.
- **Appender.** Tied to one connection and one table, uses the connection's transaction; rows are cached and become
  visible on flush or close; "PRIMARY KEY, UNIQUE ... are checked when the cache is flushed"; on a conflict "the entire
  append operation fails and no rows are inserted". So the Appender cannot upsert, and is only used into an
  unconstrained staging table.

### MotherDuck facts

From [Authenticating to
MotherDuck](https://motherduck.com/docs/key-tasks/authenticating-and-connecting-to-motherduck/authenticating-to-motherduck/)
and [Architecture and capabilities](https://motherduck.com/docs/concepts/architecture-and-capabilities/), fetched
2026-12-03:

- Access-token authentication; the token can be set as the `motherduck_token` environment variable ("this is the best
  practice for security reasons") or in the connection string (`md:my_db?motherduck_token=<token>`). A token cannot be
  given to `ATTACH md:` directly, "only when connecting".
- `attach_mode=single` scopes the connection to one database; the default "workspace mode" attaches every database in
  the saved workspace. `saas_mode` ("`SET motherduck_saas_mode = true`" or `&saas_mode=true`) disables local file
  access, local database access, extension loading and local config changes: a good fit for a connector that must not
  touch the host.
- Every user or service account runs on its own "Duckling" (isolated DuckDB instance) over shared storage; more
  concurrency comes from more Ducklings (read scaling). Whether several connections may write the same MotherDuck
  database at once, and the exact conflict behavior, is UNVERIFIED (not on the pages fetched).

## Constraints

- Invariants 1, 3, 5, 6, 7. Ack only after the transaction commits.
- Never supported without acceptance v2 in CI against the real system. Local DuckDB needs no credentials, so this is the
  one warehouse target where CI evidence is free. MotherDuck needs a token and a scheduled job.
- The DuckDB cgo driver must not enter the engine binary: the connector is a separate repository and a separate process
  (standalone gRPC plugin), built per platform on a native runner. A cgo cross-compile is not the plan.
- The destination keeps no state beyond what is in the database.
- Ordered destination acks and durable-prefix `Write` (SDK v0.18.1, DST-01/02).
- Secrets (the MotherDuck token) never appear in logs, in the DSN string we log, or in error text.

## Alternatives considered

### A. `MERGE INTO` from a staging table, one transaction per batch (chosen)

Dedup in Go, stage with the Appender, `MERGE INTO` with update, insert and delete clauses, `COMMIT`. A duplicate key
reaching `MERGE` is a loud error, never a silent pick. Works with or without a primary key; the connector still requires
one (below) to make uniqueness checkable.

### B. `INSERT ... ON CONFLICT DO UPDATE` per row

Simple, per-record. Lost: one statement per record is slow on a columnar engine, and batching it into one multi-row
statement hits the documented hazard (several rows for one key, winner not guaranteed to be last). With per-batch dedup
it becomes correct, at which point it is `MERGE` with fewer features (no delete clause).

### C. Appender straight into the target

Fastest. Lost: it cannot update or delete, and a duplicate key fails the whole append, so it is an `append`-only mode at
best. Kept for the `append` mode into an unconstrained table.

### D. `INSERT OR REPLACE`

Replaces every column of the existing row. Lost: a record that carries a subset of columns would null the rest (the
chosen design avoids exactly this with per-column presence); the same last-row-in-statement issue as B; and delete is
not expressible.

### E. Bulk path through Parquet files and `read_parquet`

Excellent for backfills. Lost as a destination: requires a landing directory and compaction, and a delete or update
still needs a merge. The v0.23 Parquet object-storage output already covers "files DuckDB can read".

### F. In-process embedded DuckDB inside the engine

Lost by the roadmap: the CGO dependency stays out of the engine binary. A standalone plugin also isolates a DuckDB crash
from the engine (`kill -9` of the plugin is the chaos case we test).

### G. DuckLake or Quack as the primary target

DuckDB 2.0 documentation names both as the multi-writer answer. Lost for v0.23 as _the_ design: both are new, and the
roadmap already scopes "DuckLake support, on demand" to later. The design keeps the destination's SQL to `MERGE`,
`DELETE` and `INSERT`, which run unchanged against an attached DuckLake catalog, so adding a target later is a
connection-string change plus a test suite, not a rewrite (UNVERIFIED until run).

## Decision

### Targets

| `target` | Connection | Notes |
| --- | --- | --- |
| `file` | `path: /var/lib/conduit/analytics.duckdb` | Opens read-write, holds the file lock for its lifetime; see _File locking_ |
| `motherduck` | `md:<database>?attach_mode=single` | Token from the `motherduck_token` environment variable of the connector process or `motherduck.token` config (sensitive); `saas_mode` default on |
| `memory` | `:memory:` | Refused unless `allowEphemeral: true` (data lost on exit; for tests and benchmarks only) |

`target: quack` and `target: ducklake` are named, not built; config validation says "not supported in this version" with
a code.

### Write path (per `Write(records)`)

1. Validate every record against the pinned table schema and the type map. Any refusal returns the **durable prefix**
   (zero, since nothing in this batch is committed before step 6) and a coded error. A `create` or `snapshot` record
   must carry **every** table column (an explicit `null` is a value; an absent key is not) or it is refused with
   `DUCKDB_PARTIAL_ROW`, naming the column. An `update` record may be partial: a column it does not carry means
   "unchanged". A raw payload with no record schema is refused.
2. **Fold** the records of each key, in arrival order, into one effective record. A `delete` makes the effective record
   a delete. A `create`/`snapshot` makes it a `replace` (all columns from that record). An `update` after a `replace`
   overlays its columns on the replace (still a full image); an `update` with no earlier record in the batch is a
   `patch` (only its columns); an `update` after a `patch` overlays the patch (later columns win). An `update` after a
   `delete` of the same key with no `create` between is `DUCKDB_UPDATE_AFTER_DELETE` (an impossible order from a CDC
   source; refused rather than guessed). Folding, not "keep the last", is what stops a partial update from erasing the
   columns of an earlier update to the same key in the same batch. Compound keys are the tuple of key columns. A missing
   key field is `DUCKDB_KEY_MISSING`; no placeholder key is ever substituted.
3. `BEGIN`.
4. Stage the folded records in a staging table (no constraints) filled by the Appender: target columns, `_kind`
   (`replace`, `patch`, `delete`) and one presence flag `_has_<column>` per column. Where the staging table lives, and
   whether it can be a `TEMP` table, is the **staging gate** below.
5. Pre-check inside the transaction: `SELECT count(*)` of staged `patch` rows whose key is absent from the target. If
   any, roll back with `DUCKDB_PATCH_NO_TARGET` (an update for a row the table does not have is refused, not turned into
   an insert of a half-empty row).
6. Apply with one `MERGE INTO target USING staging ON <key equality>`: `WHEN MATCHED AND _kind = 'delete' THEN DELETE`;
   `WHEN MATCHED THEN UPDATE SET <c> = CASE WHEN _kind = 'replace' OR _has_<c> THEN staging.<c> ELSE target.<c> END` for
   every non-key column; `WHEN NOT MATCHED AND _kind = 'replace' THEN INSERT`. Exact clause syntax is UNVERIFIED; PR D3
   confirms it against a real build. A delete for a missing key is a no-op (documented, tested).
7. `COMMIT`; drop or truncate the staging table. Return `len(records)`.
8. Any error before `COMMIT` rolls back; the batch is not acked and the SDK retries it.

### Staging gate (build-time verification, blocks the PRs that depend on it)

The atomic-batch design stages into a table and `MERGE`s from it inside one transaction. Three premises are
**UNVERIFIED** and each has to hold on the real target, with the command and output cited in the PR, before D3 (local)
and D5 (MotherDuck) can merge:

1. A `TEMP` table can be created and written inside a transaction that also writes the target table. Local DuckDB:
   expected (the temp catalog is in-process) but not read. MotherDuck: whether a temp table lives locally or remotely,
   and whether one transaction may write both the temp catalog and an attached remote database, is not on any page I
   read.
2. `saas_mode=true`, which "disables reading or writing local database access" per the MotherDuck page, does not block
   the temp table (if temp tables are local, it may).
3. The Appender can fill the staging table in the same connection and transaction, and `MERGE INTO ... USING` can read
   it.

**Fallback if any fails (named now so the design does not collapse):** a permanent staging table in the **target
database**, named `_conduit_stage_<connector id>`, created at `Open` if absent (owner check: a table of that name with a
different shape is `DUCKDB_STAGE_FOREIGN`), emptied with `DELETE FROM` as the first statement inside each batch's
transaction and filled by `INSERT` (or the Appender if premise 3 holds), so the emptying, the fill and the `MERGE`
commit or roll back together. Costs: one extra table in the user's database and slower fills on MotherDuck. Local-file
mode can keep `TEMP` if only the MotherDuck premises fail; the two targets may then differ in staging, and the test
suite runs both.

In `append` mode steps 2 and 4-6 are replaced by an Appender straight into the target (creates only; `update` and
`delete` records are refused).

### File locking and process model

- The connector opens the file at `Open` and closes it at `Teardown`. If the file is locked by another process, `Open`
  fails with `DUCKDB_FILE_LOCKED`, naming the path and the fix (stop the other process, or use MotherDuck, Quack or
  DuckLake). There is no retry loop at `Open`; a lock is a deployment error, not a transient one.
- Two pipelines pointing at one file are two processes (one plugin process per connector). The second fails at `Open`.
  One pipeline with several tables is one connector per table or, later, a multi-table mode; the first version is one
  table per connector instance.
- While the connector runs, nobody else can open the file, even to read. This follows from the documented model (one
  read-write process; other processes can only read when no process is writing), and PR D2 confirms it with a test. The
  README leads with this. The mitigation for "I want to query while it runs" is `target: motherduck`, not a sidecar
  copy.
- Lock behavior on network filesystems is not trusted: the connector refuses a path on a known network mount type when
  it can tell (`DUCKDB_PATH_NETWORK_FS`), per DuckDB's own warning; the check is best effort and says so.
- `kill -9` leaves a WAL; the next `Open` replays it. Whether DuckDB makes a committed transaction durable on `COMMIT`
  (a WAL fsync) and recovers a half-written transaction without loss is the premise the whole ack rule rests on. I did
  not find the statement in the pages fetched: **UNVERIFIED**, and the kill-mid-write chaos test is the evidence; it is
  the first test written.

### MotherDuck auth

- **The token is explicit config only: `motherduck.token` (a `sensitive` parameter, so the SDK redacts it).** The
  connector never reads it from the host environment. A pipeline author who sets `target: motherduck` with no token gets
  `DUCKDB_MOTHERDUCK_TOKEN_REQUIRED` at Open, not a write under the operator's account. That closes the exposure that an
  ambient `motherduck_token` would open: any pipeline author could name any database and write as the account whose
  token happens to be in the plugin's environment.
- Because the MotherDuck client reads `motherduck_token` from the environment by itself (the authentication page's
  documented use: set the variable, then `duckdb "md:my_db"`), the connector **removes `motherduck_token` from its own
  process environment before it opens anything** and passes the configured token explicitly. If both are present, the
  config token is the only one used. Whether the client has other ambient token sources (a file in the home directory,
  for example) is UNVERIFIED; D5's first test starts the plugin with an environment token and a home-directory token set
  to a _different_ account and asserts that only the config token authenticates, and that an absent config token fails
  even when both ambient tokens are valid. A rejected alternative: an operator opt-in
  `CONDUIT_MOTHERDUCK_ALLOW_ENV_TOKEN` (the BigQuery ADC gate). It is more convenient and still lets a pipeline borrow
  the host's account once enabled; for a token (unlike Workload Identity) there is no reason to. Pipeline configs
  reference the secret through the secrets mechanism like any other sensitive parameter.
- The DSN logged by the connector never contains the token; the connection string is built in memory, and the token is
  passed as a separate parameter where the driver allows (UNVERIFIED: whether `duckdb-go` can take the token other than
  in the DSN). If it can only be in the DSN, the DSN is never logged or placed in an error.
- `attach_mode=single` and `saas_mode=true` are the defaults, so a connector pointed at one database cannot attach the
  user's other databases and cannot read host files. `saas_mode: false` is an explicit opt-out.
- The ambient-credentials rule applies in full: a pipeline config cannot make the connector use a credential it did not
  supply.
- **MotherDuck extension loading.** The connector bundles the MotherDuck extension where the driver allows it and
  disables runtime extension install and autoload (`autoinstall_known_extensions` and `autoload_known_extensions` off),
  so air-gapped and supply-chain-sensitive installs never fetch code at runtime. Whether the driver's prebuilt library
  includes the MotherDuck extension or has to download it on first connect is UNVERIFIED; if it must download, that is
  documented, the extension version is pinned, and the README says the first `md:` connect needs network access to the
  extension repository. D5 settles it.
- **`file` target path.** `path` must resolve under an operator-set base directory (`CONDUIT_DUCKDB_DATA_DIR` in the
  plugin's environment, default `./data` next to the plugin's working directory); absolute paths outside it, `..`
  escapes and symlink escapes are refused (`DUCKDB_PATH_OUTSIDE_BASE`). A pipeline author therefore cannot create a
  database file anywhere the plugin can write.

### Schema evolution

Policy `schema.evolve`: `halt` (default) or `add`.

- A record field that is not a column is `DUCKDB_SCHEMA_DRIFT`. With `add`, the connector runs `ALTER TABLE ... ADD
  COLUMN` (nullable) inside the batch's transaction before the `MERGE`, so the column and the rows that need it commit
  together. DDL transactional behavior in DuckDB is UNVERIFIED and is a PR D4 test.
- Never drop, rename or narrow a column. A value whose type no longer fits the column is `DUCKDB_VALUE_UNSUPPORTED`.
  Widening (for example `INTEGER` to `BIGINT`) is not done implicitly; a user alters the table.
- The connector never creates a keyed table by guessing. `table.autoCreate: true` (default false) creates it from the
  first batch's record schema with the key columns as `PRIMARY KEY`, and refuses when there is no schema (a raw
  payload).
- Keys: the table needs a `PRIMARY KEY` (or `UNIQUE`) over the key columns, checked at `Open`
  (`DUCKDB_PRIMARY_KEY_MISSING` with the DDL). This is stricter than `MERGE` needs, on purpose: uniqueness is what makes
  "upsert by key" mean something, and `MERGE` alone would let a keyless table accumulate duplicates through a second
  writer.

### Type map

| Record value | DuckDB column | Rule |
| --- | --- | --- |
| bool | `BOOLEAN` | exact |
| int8-int64 | `TINYINT`..`BIGINT` | exact; out of range for the column is `DUCKDB_VALUE_UNSUPPORTED` |
| uint64 | `UBIGINT` | exact; into a signed column only if it fits |
| float32/float64 | `FLOAT`/`DOUBLE` | exact |
| Avro decimal | `DECIMAL(p,s)` | refuse when precision or scale does not fit; never to `DOUBLE` |
| string | `VARCHAR` | exact; invalid UTF-8 refused |
| `[]byte` | `BLOB` | exact |
| `time.Time` | `TIMESTAMP`, `TIMESTAMPTZ`, `DATE`, `TIME` | exact to microseconds; sub-microsecond refuses unless `value.truncateNanos: true` |
| map / array / nested | `JSON`, `STRUCT`, `LIST`, `MAP` | `JSON` as exact JSON text; typed columns only if the shape matches |
| nil | NULL | into `NOT NULL` is `DUCKDB_NULL_VIOLATION` |

The Appender's per-type behavior (for instance how it accepts `DECIMAL`, `TIMESTAMPTZ` and `HUGEINT`) comes from the
driver; not read here: UNVERIFIED, and PR D2/D3 prove each row with a round-trip test before it is listed as supported.

### Embedded vs remote summary

| | Local file | MotherDuck |
| --- | --- | --- |
| Readers while running | none (file lock) | yes, other Ducklings |
| Writers | one process | one connector; concurrent writers UNVERIFIED |
| Latency of commit | local disk | network round trip per `COMMIT` |
| CI | free, every PR | token, scheduled and same-repo PRs |
| Failure that is new | file locked, disk full, WAL | token revoked, network, region, quota |
| Best for | tests, one-shot loads, analytics on a stopped pipeline | production dashboards |

## Delivery semantics

- **At-least-once.** Ack only after `COMMIT` returns. A crash before it leaves no trace (the transaction rolls back or
  the WAL is discarded); a crash after it and before the ack redelivers.
- **Upsert idempotency.** The same batch replayed yields the same rows: `MERGE` by key writes the same values; a
  replayed delete deletes an absent key (no-op). A replay of an _older_ record after a newer one was applied would
  overwrite; that cannot happen within a pipeline because redelivery covers only the unacked tail and later batches have
  not run. For the same reason there is no per-row sequence column in the target by default; `ordering.from` (optional;
  a source-provided order value named as `metadata:<key>` or `payload:<column>`, never `opencdc.readAt`, which the SDK
  re-stamps with `time.Now()` on every read: `conduit-connector-sdk@v0.18.1/source.go:531,553,576,599`) adds a monotonic
  `_conduit_seq` column and a `WHEN MATCHED AND source._seq > target._seq` guard, for pipelines where a second writer or
  a re-snapshot can reintroduce old rows.
- **Delete.** Hard delete by key (`delete.mode: hard`, default) or `soft` (`_deleted_at` timestamp, row kept). Hard is
  the default because DuckDB deletes are cheap and a warehouse with no deletes surprises users; the contrast with the
  Snowflake destination's soft-only behavior is deliberate (see the Snowflake audit in
  `20261203-certify-snowflake-and-clickhouse.md`).
- **Duplicates at the destination.** None for keyed upsert (primary key plus `MERGE`). In `append` mode the stated
  contract is at-least-once with duplicates after a crash between commit and ack; `append.positionColumn` records the
  position for downstream dedup.
- **Ordering.** Per key, the batch is folded in arrival order (later columns and later ops win); across batches,
  pipeline order. DuckDB's own in-statement hazard (one update per conflicting key, not necessarily the last) cannot
  occur because the batch is folded to one effective record per key before staging, and `MERGE` fails loudly if the fold
  were ever wrong. That failure is a guard (`// guard: batch-fold tests=...`), and its test feeds duplicate keys past
  the fold step to prove the loud error.
- **Visibility.** After `COMMIT`, the batch is visible to the next statement in the same process and to other processes
  (MotherDuck) at the service's commit visibility, which is UNVERIFIED for MotherDuck.

## Schema handling (invariant 6)

| Case | Behavior |
| --- | --- |
| Record field not in the table | `DUCKDB_SCHEMA_DRIFT`; `add` evolves additively inside the batch transaction |
| `create`/`snapshot` record missing a table column | `DUCKDB_PARTIAL_ROW`; not written (an explicit `null` is a value, an absent key is not) |
| `update` record missing a column | the column is left unchanged (per-column presence); never NULL-filled |
| `update` for a key with no existing row | `DUCKDB_PATCH_NO_TARGET`; batch rolled back |
| `update` after `delete` with no `create` | `DUCKDB_UPDATE_AFTER_DELETE` |
| NULL into a `NOT NULL` column | `DUCKDB_NULL_VIOLATION` |
| Type does not fit | `DUCKDB_VALUE_UNSUPPORTED`, never cast |
| Key field missing | `DUCKDB_KEY_MISSING` |
| Key columns differ from the table's primary key | `DUCKDB_PRIMARY_KEY_MISMATCH` at Open and on the first record |
| Table has no primary key | `DUCKDB_PRIMARY_KEY_MISSING` with the DDL |
| Duplicate key reaching `MERGE` | `DUCKDB_DUPLICATE_KEY_IN_BATCH` (the engine's loud error, wrapped); batch rolled back |
| Raw payload with no record schema and no table | refused (`DUCKDB_SCHEMA_UNKNOWN`); no all-VARCHAR guess |
| Sub-microsecond timestamps, decimal scale overflow | refused unless a named opt-in is set |

## External-state catalogue

Each case is a test in `test/externalstate/` of the connector repository, local-file cases against a real DuckDB build
in CI and MotherDuck cases against a real account on a schedule. **EF** marks an expected failure that stays in the
suite until a fix lands. Names are fixed here.

| Case | Behavior | Test |
| --- | --- | --- |
| File locked by another process at Open | `DUCKDB_FILE_LOCKED`; no retry; no ack | `TestDuckDBExternalState_FileLockedAtOpen` |
| Second pipeline on the same file | second `Open` fails with `DUCKDB_FILE_LOCKED` | `TestDuckDBExternalState_TwoPipelinesOneFile` |
| Another process opens the file read-only while the connector runs | the other process fails (documented DuckDB behavior); the connector is unaffected | `TestDuckDBExternalState_ForeignReaderRefused` |
| File deleted while the connector is open | writes go to the unlinked inode and are lost when the process exits; the connector checks the path's inode at each `Write` and stops with `DUCKDB_FILE_REPLACED` | `TestDuckDBExternalState_FileDeleted` |
| File replaced (restored from backup, `mv`) | same inode check; `DUCKDB_FILE_REPLACED` | `TestDuckDBExternalState_FileReplaced` |
| File truncated or corrupted between runs | `Open` fails with DuckDB's error wrapped in `DUCKDB_FILE_CORRUPT`; no auto-recreate | `TestDuckDBExternalState_FileCorrupt` |
| File copied while the connector runs (backup) | the copy may be inconsistent (no checkpoint); documented, with `CHECKPOINT` guidance and an optional `checkpoint.interval` | `TestDuckDBExternalState_LiveCopy` (EF: demonstrates, keeps the limitation visible) |
| Disk full | statement error, rollback, coded `DUCKDB_DISK_FULL`; no partial ack | `TestDuckDBExternalState_DiskFull` |
| Network filesystem or shared directory | refused when detectable; otherwise documented | `TestDuckDBExternalState_NetworkFS` (EF where the mount cannot be simulated in CI) |
| Table dropped while running | `MERGE` fails; `DUCKDB_TABLE_NOT_FOUND`; no auto-create after Open | `TestDuckDBExternalState_TableDropped` |
| Table recreated with another schema | `DUCKDB_SCHEMA_DRIFT` / `PRIMARY_KEY_MISMATCH` (schema re-read on error and every N batches) | `TestDuckDBExternalState_TableRecreated` |
| Column added/dropped/retyped externally | additive tolerated (NULL), others coded | `TestDuckDBExternalState_ColumnChanged` |
| Primary key dropped | `DUCKDB_PRIMARY_KEY_MISSING` at the next schema check | `TestDuckDBExternalState_PrimaryKeyDropped` |
| `kill -9` mid-transaction | no partial batch visible after restart; replay is idempotent | `TestDuckDBChaos_KillMidMerge` |
| `kill -9` after commit, before ack | batch present once; replay writes the same state | `TestDuckDBChaos_KillAfterCommit` |
| WAL left behind, restart | replayed at Open; committed batches present | `TestDuckDBExternalState_WALReplay` |
| Extension or driver mismatch (DuckDB library version differs from the file's) | `Open` fails with DuckDB's version error, wrapped; no downgrade | `TestDuckDBExternalState_VersionMismatch` |
| MotherDuck token revoked or expired | statement error; `DUCKDB_AUTH_FAILED`; stop; no fallback to another credential | `TestMotherDuckExternalState_TokenRevoked` |
| Database dropped or renamed on MotherDuck | `DUCKDB_DATABASE_NOT_FOUND`; stop | `TestMotherDuckExternalState_DatabaseDropped` |
| Database restored / replaced from a share or snapshot | schema and key checks catch shape changes; content rewind is undetectable and documented | `TestMotherDuckExternalState_DatabaseRestored` |
| Network drop mid-`COMMIT` (commit outcome unknown) | the batch is retried; the retry is idempotent by key; documented, never acked on unknown | `TestMotherDuckExternalState_CommitOutcomeUnknown` |
| Connection half-open / Duckling restart | reconnect with the same token; retry the batch | `TestMotherDuckExternalState_DucklingRestart` |
| Concurrent writer to the same MotherDuck database | UNVERIFIED conflict behavior; the test records what happens; a write conflict is a retry, and a silent overwrite is a bug | `TestMotherDuckExternalState_ConcurrentWriter` (EF until characterized) |
| Quota or plan limit reached | coded error and stop | `TestMotherDuckExternalState_QuotaExceeded` (EF, no way to force it in CI: UNVERIFIED) |
| `saas_mode` on and a config asks for a local path | refused at config validation | `TestMotherDuckConfig_SaasModeRefusesLocal` |

## Failure modes

- **Crash mid-operation.** Before `COMMIT`: nothing. After: replay is idempotent. The `kill -9` tests above are the
  evidence; the WAL premise is UNVERIFIED until they run.
- **Network partition (MotherDuck).** A `COMMIT` whose outcome is unknown is retried as a whole batch; idempotent by
  key. The connector never infers success from a timeout.
- **Duplicate delivery.** Covered.
- **Out-of-order within a key.** Folded in arrival order within a batch; `ordering.from` guards cross-batch
  reintroduction.
- **Malformed input.** Coded error and stop (or DLQ per pipeline policy).
- **Disk full.** Rollback and coded error; the WAL and temp staging tables share the disk, so the connector checks free
  space at `Open` against `disk.minFreeBytes` (default 256 MiB) and refuses to start below it.
- **Memory.** DuckDB uses memory aggressively; `memory_limit` and `temp_directory` are exposed config (defaults
  conservative: the plugin inherits the host's cgroup limit when one is set: UNVERIFIED how the driver sees it) and a
  batch larger than `batch.maxBytes` is split before staging.
- **cgo crash.** A DuckDB crash takes down the plugin, not the engine; the engine restarts the plugin and the pipeline
  resumes from the last ack.
- **Platform without a prebuilt library.** The connector is released only for platforms with a native-runner build; the
  registry entry lists them, and a missing platform is a published fact, not a build failure at install.

## Upgrade and rollback

- New connector: no serialized state, no position format. Config keys are new and additive.
- The database file is DuckDB's own format. A DuckDB library bump that changes the storage format is a connector release
  note and a test (open an N file with N+1, and N+1 file with N: DuckDB's version policy for the file format is
  UNVERIFIED and gets cited in PR D2). Rolling back the connector to a version with an older DuckDB may be unable to
  open a file the newer wrote; the release notes say so and the connector fails closed at `Open`
  (`DUCKDB_VERSION_MISMATCH`).
- Rolling back a pipeline from DuckDB to another destination loses nothing: the source position is in Conduit.
- Schema evolution is additive and not undone by a rollback.

## Observability

Metrics: batches, rows upserted and deleted, `MERGE` and `COMMIT` duration, stage and apply time, rollbacks by code,
schema-drift stops, evolve events, truncated-nanos count (opt-in), file size, free disk, WAL size, memory in use,
lock-wait refusals. Logs carry the target (path or `md:<db>` without any token), the table and the coded error. Runbook
entries in `docs/operations/` for each `DUCKDB_*` code in the docs PR, plus "file locked", "disk full" and "MotherDuck
token revoked".

## Test plan

1. **Acceptance v2** (`AcceptanceTestV2`) against a real DuckDB file on every PR and nightly, and against MotherDuck
   nightly and on same-repo PRs. DST-01/02 (ordered acks), DST-04 (at-least-once after crash), DST-06 (same key stored
   in write order), DST-07 (schema evolution follows policy), DST-08 (1 MiB record intact) bind this design.
2. **External-state suite**, one test per catalogue row.
3. **Property tests** (`pgregory.net/rapid`): batch fold equals a per-column last-wins model; record to row round trip
   for every supported type; `MERGE` result equals a map-based oracle for random sequences of upserts and deletes split
   into random batches (the oracle is the strongest test of the delete and partial-update paths); the generator **emits
   partial update records** (random column subsets) and update-after-delete sequences, and the oracle applies per-column
   patch semantics.
4. **Fuzz**: the type-map and DDL builder, the config parser (paths, DSNs, tokens), the key extractor.
5. **Chaos (`kill -9`)**: SIGKILL mid-stage, mid-`MERGE`, after `COMMIT`; reopen; compare to the oracle; zero loss, zero
   duplicate keys.
6. **Guard mutation**: guards marked `// guard: <name> tests=<regexp>` (batch fold, durable-prefix return, key-missing
   refusal, file-identity check, token redaction); template `conduit-connector-postgres#452`.
7. **Template e2e**: Postgres CDC to DuckDB file, Postgres CDC to MotherDuck (scheduled). Insert, update, delete in
   Postgres and assert the DuckDB table equals the Postgres table.
8. **benchi**: committed configs; local file and MotherDuck; medians with variance; records/s versus batch size.
9. **Build matrix**: per-platform native build and acceptance run (linux amd64/arm64, macOS arm64, others per what the
   driver ships), because cgo cross-compilation is not used.

## Verification of premises

| Premise | Source | Result |
| --- | --- | --- |
| One read-write process per file; multiple readers only in read-only mode; file locks | [DuckDB concurrency](https://duckdb.org/docs/2.0/connect/concurrency.html) | Confirmed (documentation) |
| Multi-process writes via Quack (DuckDB 2.0) or DuckLake with a PostgreSQL catalog | same | Confirmed that the documentation says so; maturity **UNVERIFIED** |
| `ON CONFLICT DO UPDATE` with several rows for one key applies one update, not necessarily the last | [INSERT](https://duckdb.org/docs/2.0/sql/statements/insert.html) | Confirmed (documentation) |
| `MERGE INTO` errors if a target row matches several source rows | [MERGE INTO](https://duckdb.org/docs/2.0/sql/statements/merge_into.html) | Confirmed (documentation) |
| `MERGE INTO` supports `DELETE` in a `WHEN MATCHED` clause, with a condition | the page names UPDATE or DELETE as applicable clauses; conditional-clause syntax not shown in the part read | Partly confirmed; syntax **UNVERIFIED** |
| Appender checks constraints at flush; a conflict fails the whole append | [Appender](https://duckdb.org/docs/2.0/data/appender.html) | Confirmed (documentation) |
| Go driver moved to `github.com/duckdb/duckdb-go` from v2.5.0; needs CGO; cross-compile disables CGO | go-duckdb README | Confirmed (documentation); current version and platform matrix **UNVERIFIED** |
| MotherDuck token via `motherduck_token` env or connection string (documented usage; this design uses neither ambiently); `attach_mode=single`; `saas_mode` | [MotherDuck auth](https://motherduck.com/docs/key-tasks/authenticating-and-connecting-to-motherduck/authenticating-to-motherduck/) | Confirmed (documentation) |
| Per-user dedicated compute (Ducklings), read scaling | [MotherDuck architecture](https://motherduck.com/docs/concepts/architecture-and-capabilities/) | Confirmed (documentation) |
| A committed DuckDB transaction survives `kill -9` | not found in the pages read | **UNVERIFIED**; the chaos test is the evidence |
| DDL (`ADD COLUMN`) participates in the batch transaction | not read | **UNVERIFIED** |
| Concurrent writers to one MotherDuck database; conflict behavior | not on the pages read | **UNVERIFIED** |
| `duckdb-go` can take the MotherDuck token outside the DSN | not read | **UNVERIFIED** |
| Staging: a `TEMP` table can be written in one transaction with the target, locally and on MotherDuck; `saas_mode=true` does not block it; Appender can fill it | not read | **UNVERIFIED; build-time gate** (D3 local, D5 MotherDuck); fallback named in _Staging gate_ |
| The MotherDuck client has no ambient token source other than `motherduck_token` | not read | **UNVERIFIED**; D5 first test |
| The MotherDuck extension is bundled in the driver's library, not downloaded at connect | not read | **UNVERIFIED**; D5 |
| `opencdc.readAt` is re-stamped on every read | read `conduit-connector-sdk@v0.18.1/source.go:531,553,576,599` | Confirmed (source read) |
| DuckDB storage-format compatibility across releases | not read | **UNVERIFIED** |
| Appender type coverage (`DECIMAL`, `TIMESTAMPTZ`, `HUGEINT`, nested) | not read | **UNVERIFIED** |
| How the driver sees cgroup memory limits | not read | **UNVERIFIED** |

## Effort estimate

Unit: agent-days (8 hours). Build days are one author session including tests and local CI. Review is **4 rounds per
Tier 1 PR and 2 per Tier 2 PR at 0.5 to 2 hours a round**: Tier 1 is 0.25 to 1.0 days, Tier 2 is 0.125 to 0.5 days. No
padding.

| PR | Repo | Scope | Tier | Build | Review (lo-hi) | Total (lo-hi) |
| --- | --- | --- | --- | --- | --- | --- |
| D1 | Conduit | This design doc | 2 | 0.75 | 0.125-0.50 | 0.88-1.25 |
| D2 | duckdb | New repo from the SDK template (v0.18.1), cgo build and native-runner release matrix, config, `file` (base directory) and `memory` targets, `append` mode via Appender, durable-prefix `Write`, coded errors; runs every UNVERIFIED DuckDB line against a real build | 1 | 2.50 | 0.25-1.00 | 2.75-3.50 |
| D3 | duckdb | Upsert and delete: fold, staging table (local half of the staging gate), presence-mask `MERGE INTO`, patch pre-check, hard and soft delete, primary-key checks, optional `ordering.from` guard, oracle property test with partial records | 1 | 2.00 | 0.25-1.00 | 2.25-3.00 |
| D4 | duckdb | Schema evolution (`halt`, `add`), type map, `table.autoCreate`, drift tests | 1 | 1.50 | 0.25-1.00 | 1.75-2.50 |
| D5 | duckdb | MotherDuck target: explicit-token-only auth and env scrubbing, redaction, `attach_mode`, `saas_mode`, extension bundling, **MotherDuck half of the staging gate (and fallback if it fails)**, commit-outcome-unknown handling | 1 | 1.00 | 0.25-1.00 | 1.25-2.00 |
| D6 | duckdb | File locking: lock detection and coded errors, file-identity check, disk and WAL guards, network-fs refusal, `checkpoint.interval` | 1 | 1.00 | 0.25-1.00 | 1.25-2.00 |
| D7 | duckdb | CI: per-PR local acceptance v2, nightly MotherDuck job with token and cleanup, external-state suite, chaos kill -9, guard mutation, benchi baseline | 1 | 2.00 | 0.25-1.00 | 2.25-3.00 |
| D8 | duckdb + Conduit | Postgres CDC to DuckDB/MotherDuck template with e2e, README (leading with the file-lock fact), runbooks, `llms.txt`/docs entry, registry entry | 2 | 1.25 | 0.125-0.50 | 1.38-1.75 |
| | | **Total** | | **12.00** | **1.75-7.00** | **13.8-19.0** |

Build days are the fresh-context reviewer's re-derivation (D1 0.75, D2 2.5, D3 2, D4 1.5, D5 1, D6 1, D7 2, D8 1.25),
adopted in place of my earlier 20.5. The earlier numbers priced each PR as a first-of-kind build; once D2 has the
repository, driver and release matrix, each later PR is a small change with a large test. This revision's added scope
(the fold with per-column presence, the patch pre-check, token scrubbing, the staging gate) sits in D3 and D5; those two
are where the estimate grows if the staging gate fails and the fallback table has to be built.

Sequence: D1, D2, then D3, then D4, D5 and D6 (independent of each other, all after D3), D7 after D3 and growing as D4
to D6 land, D8 last. Critical path about 9 build days (D2, D3, D5, D7, D8). The estimate assumes a MotherDuck account
and token for CI (decision 3) and a build matrix on native runners; without the account D5's evidence and D7's
MotherDuck job cannot exist, and MotherDuck stays unverified while the local-file target can still reach `verified`. It
does not include DuckLake or Quack targets.

## Risk tier per PR

| PR | Tier | Why |
| --- | --- | --- |
| D1 (this) | 2 | Docs only |
| D2 | 1 | New destination write path and its ack rule; new process with a cgo dependency |
| D3 | 1 | Upsert/delete semantics, key handling, the transaction boundary |
| D4 | 1 | Schema handling (invariant 6) |
| D5 | 1 | Credentials and the commit-outcome-unknown path |
| D6 | 1 | File integrity and crash-safety guards |
| D7 | 1 | Chaos and external-state suites define what "safe" means |
| D8 | 2 | Template, docs, registry |

## Open decisions for DeVaris

1. **What the embedded mode is for.** Recommend shipping `file` with the file-lock fact first in the README and in the
   template's description, and making MotherDuck the template's documented production target. The alternative is to hide
   `file` behind `allowEphemeral`-style friction; that removes the free CI target and the easiest first-run experience.
   Keep it, label it.
2. **Repository and name.** Recommend `ConduitIO/conduit-connector-duckdb` (one connector, two targets), not separate
   `duckdb` and `motherduck` connectors: they share every line of SQL and differ only in the connection.
3. **MotherDuck account for CI.** Recommend a dedicated organization account, a dedicated database per run (dropped at
   the end and swept nightly), a token stored as a repository secret, and scheduled nightly plus same-repo PR runs.
   Without it MotherDuck stays unverified. I cannot estimate the cost without a plan page; UNVERIFIED, and PR D5 reports
   what a run consumes.
4. **Delete default.** Recommend `hard`. The Snowflake destination is soft-only today; DuckDB deletes are cheap and
   `soft` is available. If you want one default across the warehouse family, say so and I will align BigQuery (which
   deletes through CDC, so it is hard already) and Snowflake (soft by default, hard optional, in the Snowflake audit).
5. **Primary key required.** Recommend required, checked at `Open`, even though `MERGE` does not need one. The
   alternative lets keyless tables work and turns every second writer into a duplicate-row source.
6. **Quack and DuckLake.** Recommend naming them in config validation and docs now, building neither in v0.23, and
   revisiting when the roadmap's "DuckLake support, on demand" item fires. If a design partner needs concurrent readers
   on a self-hosted server before MotherDuck is an option, Quack is the first thing to characterize; its maturity is
   UNVERIFIED.
7. **MotherDuck token.** Recommend explicit config only, never ambient, with the plugin scrubbing `motherduck_token`
   from its environment (above). The alternative, an operator opt-in environment token like the BigQuery ADC gate, is
   rejected for the reason given under _MotherDuck auth_.
8. **`file` path restriction and extension loading.** Recommend the operator-set base directory
   (`CONDUIT_DUCKDB_DATA_DIR`) for `file` targets and a bundled, pinned MotherDuck extension with runtime install
   disabled. The alternative of any writable path and runtime-fetched extensions is easier to try and is the
   supply-chain and path-escape surface a pipeline author should not get.
9. **Partial `update` for an absent row.** Recommend refuse (`DUCKDB_PATCH_NO_TARGET`). The alternative, insert a row
   with the columns carried and NULLs for the rest, is exactly the silent partial image this design exists to prevent.
10. **Warehouse family core.** Recommend extracting a shared package only after BigQuery and DuckDB both exist, per the
   BigQuery document's decision 4. The parts both already share are the durable-prefix `Write` helper, the type-map
   table and the schema-policy enum; nothing else.

## Related

- `ROADMAP.md` v0.23; [v0.23 catalog connector plan](20261203-v023-catalog-plan.md); [catalog
  inventory](../catalog-inventory.md)
- [BigQuery destination](20261203-bigquery-destination.md) (the warehouse destination contract, first instance)
- [Certify Snowflake and ClickHouse](20261203-certify-snowflake-and-clickhouse.md) (audit pattern; delete-mode and
  batch-dedup lessons)
- [Templates gallery](20260723-templates-gallery.md); existing template
  `cmd/conduit/root/pipelines/templates/postgres-s3`
- [Ambient credentials](../operations/ambient-credentials.md)
- SDK: `conduit-connector-sdk` v0.18.1 `acceptance_v2_destination.go` (DST-01 to DST-11)
- DuckDB: [concurrency](https://duckdb.org/docs/2.0/connect/concurrency.html),
  [INSERT](https://duckdb.org/docs/2.0/sql/statements/insert.html), [MERGE
  INTO](https://duckdb.org/docs/2.0/sql/statements/merge_into.html),
  [Appender](https://duckdb.org/docs/2.0/data/appender.html); MotherDuck:
  [authentication](https://motherduck.com/docs/key-tasks/authenticating-and-connecting-to-motherduck/authenticating-to-motherduck/)
