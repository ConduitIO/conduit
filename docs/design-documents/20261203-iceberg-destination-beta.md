# Apache Iceberg destination (beta): a Go-native build on iceberg-go

## Summary

A new standalone connector, `conduit-connector-iceberg`, writes OpenCDC records to Apache Iceberg tables through
`github.com/apache/iceberg-go`. It has two write modes:

- **`append`**: every record becomes a row; deletes become rows marked `_conduit_op = 'delete'`. Nothing is ever
  deleted from the table. This is the default.
- **`upsert`**: the table holds current state, keyed on configured key columns. A batch is committed as one
  Iceberg `RowDelta` snapshot: new rows in data files, deleted and replaced keys in equality-delete files.

Catalogs in the beta: **REST** (which includes Nessie through its Iceberg REST endpoint; only Nessie and the
`iceberg-rest-fixture` image are tested, other REST servers are expected to work and are not claimed) and
**AWS Glue**. Hive, SQL, DynamoDB and Hadoop catalogs are out.

The one rule everything else follows from: **`Write` returns, and so the engine acks, only after the catalog has
accepted the snapshot that contains the records** (invariant 1). Every commit carries a unique commit token in its
snapshot summary. When the catalog's answer is ambiguous (5xx, timeout, cancelled context), the connector does not
guess: it reloads the table and looks for its token. Found: ack. Not found: nack. Catalog unreachable: nack with
a coded error.

Roadmap item: v0.23, "Apache Iceberg destination beta — a new Go-native build (the labs Java connector is a behavior
reference only): upserts, compaction-friendly writes, REST/Glue/Nessie catalogs". Risk tier of this document:
Tier 2 (docs only). Per-PR tiers are in _Risk tier per PR_.

Five findings from reading the sources shape the design, and each changes what a naive build would do:

1. An equality delete applies only to data files with a **strictly lower** sequence number than the delete
   (`spec.md:1420`). A delete cannot remove a row inserted in the same commit. A batch with `insert(k)` then
   `update(k)` committed naively leaves two rows for `k`. The connector therefore folds each batch to one operation
   per key before writing (see _Delivery semantics_).
2. An equality delete only applies to data files in the **same partition**, unless the delete file is written
   under an unpartitioned spec, when it is global (`spec.md:1421-1425`). If an update moves a row to another
   partition, the delete lands in the new partition and the old row survives: silent stale data. `upsert` therefore
   requires every partition source column to be a key column, checked when the connector opens.
3. `iceberg-go` classifies commit failures, but its "state unknown" error type is unexported
   (`table/table.go:1124`). The connector must reproduce the classification with `errors.Is` on the exported
   sentinels, and treat everything that is not provably rejected as unknown.
4. Format v4 prohibits equality deletes (`spec.md:1720`, `spec.md:1794`). `upsert` is a v2/v3 mechanism with a known
   end of life. The design keeps the delete writer behind one function so a deletion-vector writer can replace it.
5. The labs Java connector deletes and then inserts in separate operations and says in its README that a record
   "might be lost" if the insert fails after the delete. That is a documented data-loss gap, and the one thing this
   build must not copy. The delete and the insert are one snapshot here.

## Problem

Conduit has no Iceberg writer it can stand behind. The only one that exists is
`conduitio-labs/conduit-connector-s3-iceberg`: Java (JDK 17), last human commit 2024-07, CI red, no license on `main`
(`docs/catalog-inventory.md`, row `s3-iceberg`), and a README that states the loss gap above. The roadmap promises
"operational database to lakehouse in real time, no Kafka required", and the Phase 3 items
(`postgres-iceberg` template, OpenLineage, versioned training sets on Iceberg) all sit on top of this connector.

A usable Iceberg destination for CDC has to answer four things that a file writer does not:

- **When is a record durable?** Not when the data file is written. Not when the manifest is written. When the
  catalog's pointer moves to the snapshot that references them.
- **How do updates and deletes land** without rewriting data files on every batch?
- **How do the files stay compactable**, so the table does not turn into millions of small files and delete files?
- **What happens when the schema, the partition spec or the table itself changes under us?**

## Constraints

- **Invariants 1, 3, 4, 6, 7** of `CLAUDE.md` apply directly. Invariants 2 and 5 are not in play: the connector
  keeps no position or checkpoint state of its own (see _Delivery semantics_ for why that is a deliberate limit).
- **October rules.** No "documented limitation" for a loss or exposure gap; fail closed where the connector cannot
  tell whether continuing is safe; a catalogue of external-state failures with a test for each; guards marked
  `// guard: <name> tests=<regexp>`.
- **"Never mark a connector supported without acceptance tests passing in CI."** The beta label is the honest
  state until acceptance v2 and the chaos suite are green. The registry entry says `beta`, not `supported`.
- **Standalone, not built in.** The ambient-credentials operator policy covers built-in connectors only and puts
  standalone plugins out of scope (`20261012-builtin-connector-ambient-credentials.md`, Summary, #3043). A
  standalone connector must therefore take explicit credentials only, and refuse an ambient fallback (decision D2).
  Standalone also keeps Arrow, the AWS SDK and the Iceberg stack out of the engine binary.
- **The engine owns batching in arch-v2** (`20261103-archv2-destination-batch-timing.md`, decision 2): the
  effective `sdk.batch.size` and `sdk.batch.delay` come from the pipeline config, then the connector's spec
  default. One `Write` call is one commit. The connector must not add a second buffer behind the engine, because
  `Write` returns the acked count synchronously and a record held in a private buffer would have to be acked before
  it is durable.
- **The Avro library rule.** The archived `hamba/avro` must not enter the dependency graph
  (`20260823-avro-codec-archived-decoder-advisories.md`; govulncheck baseline). `iceberg-go` uses
  `github.com/twmb/avro v1.9.1` (`go.mod:54`) and its `go.sum` has no `hamba`. `arrow-go` v18.9.0 still lists
  `github.com/hamba/avro/v2 v2.31.0` in its `go.mod` (line 36) although `arrow/avro/schema.go` imports
  `twmb/avro`. Whether any hamba package is reachable from the packages this connector imports is **UNVERIFIED**;
  PR I1 runs `go mod why -m github.com/hamba/avro/v2` and `govulncheck` and fails the PR if it is reachable.
- **Go 1.26.3** is what `iceberg-go` requires (`go.mod:20`), which matches the v0.23 "Go 1.26 toolchain" item.

## Context: what exists, verified

All `iceberg-go` references are to `apache/iceberg-go` `main` at `603718b4` (2026-12-03), shallow-cloned for this
document. The latest release is **v0.8.0, published 2026-11-27**; v0.7.0 was 2026-10-01. The module is pre-1.0 and
cut two minors in eight weeks. Whether every cited line is identical at the v0.8.0 tag is **UNVERIFIED**; PR I1 pins
a tag and re-runs the checks below as tests against it.

### iceberg-go write paths today

| Capability | Evidence |
| --- | --- |
| Parquet data-file writes, rolling files, partition fan-out | `README.md:296-311` (Parquet: reads and writes); `table/write_records.go:169` (`WriteRecords`); `table/rolling_data_writer.go`; `table/partitioned_fanout_writer.go` |
| Append (stream, table, pre-written files) | `README.md` "Supported Write Operations"; `Transaction.Append`, `AppendTable`, `AddDataFiles` (`table/transaction.go:1008,1018,1736`). `AddDataFiles` fails with `ErrDuplicateDataFiles` if a concurrent commit added the same path (`transaction.go:1730-1733`) |
| Overwrite, copy-on-write delete, rewrite files | `transaction.go:2586,2656,1840,1985`; `table/transaction_delete.go` |
| **Equality-delete writer** | `table/equality_delete_writer.go:107` (`WriteEqualityDeletes`, needs format v2+ at `:119-122`; floating-point key columns rejected at `:76-80`) |
| **Position-delete writer, deletion vectors (v3)** | `table/delete_record_writer.go`, `table/pos_delete_collect.go`, `table/dv/`; README "Write Pos Delete" |
| **Row delta** (data files + delete files in one snapshot) | `table/row_delta.go:23-62`, `NewRowDelta` at `:87`. "primary API for CDC/streaming workloads". Operation is derived: data only is append, deletes only is delete, both is overwrite |
| Client-side conflict validation | `row_delta.go:36-52`: position-delete targets must still be reachable; on retry, added paths concurrent snapshots already hold are rejected; equality deletes under `write.delete.isolation-level=serializable` (the default) reject concurrent data files in the same partitions |
| Compaction and maintenance | `table/rewrite_data_files.go:99,472`, `table/compaction/`, `table/convert_equality_deletes_to_dv.go`, `table/maintenance/orphan_cleanup.go`, `Transaction.ExpireSnapshots` (`transaction.go:817`) |
| Schema evolution in the same transaction | `Transaction.UpdateSchema` (`transaction.go:688`); `Transaction.Commit` sends all staged updates in one `CommitTable` call (`transaction.go:2816-2840`) |
| Table-identity guard | `Commit` always adds `AssertTableUUID(meta.uuid)` (`transaction.go:2833`) |

What does **not** exist: a Nessie-native catalog (`grep -i nessie` over the repository returns nothing; Nessie is
reached through REST), a streaming "sink" abstraction (the library gives transactions and writers; the connector
owns batching, folding and the commit protocol), and anything about Conduit positions.

Catalog support (`README.md:248-274`): REST, Hive, Glue, SQL, Hadoop, DynamoDB. The Hadoop catalog refuses
object-store warehouses unless `allow-unsafe-commits` is set, with the message "this implementation is not atomic
and can lose data with concurrent commits" (`catalog/hadoop/hadoop.go:231`). The beta therefore rejects it at
configuration time, with a coded error, and offers no way to override.

### Commit protocol of the libraries

- Retries: `commit.retry.num-retries` default 4, min wait 100 ms, max wait 60 s, total timeout 30 min
  (`table/properties.go:191-225`). A retry reloads the catalog state and replays the update
  (`table/table.go:925-1010`).
- Classification in `doCommit` (`table/table.go:977-990`): a failure that matches `ErrCommitFailed` is a lost race
  and is retried; `ErrCommitRejected` returns at once (nothing was written); **anything else is treated as "commit
  state unknown"**: no retry, no orphan cleanup, because "the commit may have actually succeeded". The error is
  wrapped in the unexported `commitStateUnknownError`.
- REST: 409 maps to `ErrCommitFailed`; 500, 502, 503, 504 map to `ErrCommitStateUnknown`
  (`catalog/rest/rest.go:1895-1898`). The REST spec says the same: 409 `CommitFailedException`, "The client may
  retry"; 500, 502, 504 "the commit state is unknown" (`rest-catalog-open-api.yaml:1224-1271`, fetched 2026-12-03).
  Commit requests are keyed with an `Idempotency-Key` when the server advertises `idempotency-key-lifetime`
  (`rest.go:416,1243`, `catalog/rest/idempotency.go`); a key cannot be resent after an ambiguous commit failure
  (`idempotency.go`, `withCommitState`), so a keyed commit also ends in `ErrCommitStateUnknown`.
- Glue: the update is a compare-and-swap on the Glue table `VersionId`; a `ConcurrentModificationException` is
  wrapped as `ErrCommitFailed`, every other error is returned raw (`catalog/glue/glue.go:587-610`) and so is
  "unknown" to `doCommit`.
- Nessie: reached through its Iceberg REST endpoint. Nessie's own documentation states "Support for Iceberg REST is
  currently considered experimental in Nessie!" (`projectnessie/nessie`, `site/docs/guides/iceberg-rest.md:3-4`,
  Nessie 0.110.1, 2026-11-21). A Nessie warehouse needs an object store configured on the Nessie side; vended
  credentials and remote signing are the supported way for the client to reach it. `iceberg-go` implements
  remote signing (`catalog/rest/remote_signing.go`) and credential refresh
  (`catalog/rest/refresh_table_credentials_test.go` exercises it). Whether the Nessie server's signing and
  credential endpoints interoperate with that client is **UNVERIFIED** and is test E-NESSIE in PR I5.

### The Iceberg spec points the design depends on

From `apache/iceberg` `format/spec.md` (fetched 2026-12-03):

- Equality delete applies to a data file when the file's data sequence number is _strictly less than_ the delete's,
  and the partitions are equal or the delete's spec is unpartitioned (`:1419-1422`).
- Position deletes and deletion vectors apply to data files from the same commit (`:1424`). Equality deletes do not.
- A `null` in an equality column matches `IS NULL` (`:1800`).
- Equality deletes "may be created in v2 and v3 tables only" (`:124`), and "must not be added to v4 tables"
  (`:1794`).

### Reference behaviour of the labs connector

Inserts append, deletes use `Record.Key` as the condition, updates "first deleted according to its `Record.Key`
value, then the updated version inserted"; catalogs REST, Hadoop, JDBC; one table per connector; and the loss gap
quoted above (README "Known Limitations"). It is a behaviour reference for the settings surface only.

## Decision

### Shape

```text
Conduit batch (engine-owned, sdk.batch.*)
  -> Write(records)
       1. validate + map schema           (invariant 6; failures nack the prefix, see below)
       2. fold to one op per key          (upsert only)
       3. write data files + delete files (iceberg-go writers; invisible to readers)
       4. stage one RowDelta / AddDataFiles in one Transaction (+ schema update if policy says evolve)
       5. Commit with snapshot summary {conduit.commit-token, ...}
       6. resolve ambiguity by token lookup
       7. return n = records durably committed
```

A single goroutine commits; `Write` is called sequentially by the SDK, so there is at most one in-flight commit
per connector instance.

### Settings (names are proposals, to be fixed in PR I1)

| Setting | Values | Default | Notes |
| --- | --- | --- | --- |
| `catalog.type` | `rest`, `glue` | required | Nessie is `rest` with the Nessie `/iceberg` URI; no `nessie` value |
| `catalog.uri`, `catalog.warehouse`, `catalog.prefix` | | | REST |
| `catalog.auth` | `none`, `bearer`, `oauth2` | `none` | explicit token or client credentials only |
| `catalog.glue.region`, `catalog.glue.catalogId` | | | Glue |
| `table` | `namespace.name` | required | |
| `mode` | `append`, `upsert` | `append` | |
| `key.columns` | comma-separated | required for `upsert` | must resolve to table columns; float columns rejected |
| `createTable` | bool | `false` | loudly named opt-in; see E-MISSING |
| `table.expectedUUID` | UUID | none | optional pin; mismatch fails closed |
| `schema.onUnknownField` | `halt`, `dlq`, `evolve` | `halt` | invariant 6 policy |
| `schema.onTypeMismatch` | `halt`, `dlq` | `halt` | never coerces beyond Iceberg promotions |
| `files.targetSizeBytes` | | table property, else 512 MiB | `write.target-file-size-bytes` (`properties.go:165`) |
| `commit.retries`, `commit.timeout` | | library defaults | passed as table properties for this writer |

Credentials for the catalog and for object storage are explicit settings (secrets), with the same redaction rules as
the S3 connector. There is no ambient fallback (D2).

### Commit and ack (invariant 1)

```go
// Invariant 1: ack only after the catalog accepted the snapshot holding the records.
// guard: ack-after-catalog-commit tests=TestExternalState_CommitFails|TestKill_
```

`Write` returns `len(records)` only when one of two things is true: `Transaction.Commit` returned `nil`, or the
token lookup found the commit. Everything else returns `0, err`. There is no partial success inside one `Write`: a
batch is one snapshot, so it commits whole or not at all. (Records the schema policy refuses before step 3 are the
exception; see _Schema handling_.)

Classification, mirroring `doCommit` with only exported sentinels:

| `errors.Is` | Meaning | Connector action |
| --- | --- | --- |
| `table.ErrCommitRejected` | catalog wrote nothing | delete this batch's files; nack |
| `table.ErrCommitFailed` after the library's retries | lost every race; CAS failed, so nothing was written | delete this batch's files; nack (the engine retries or stops) |
| `table.ErrTransactionUnusable`, `ErrConflictingDataFiles`, `ErrConflictingDeleteFiles` | validator conflict with a concurrent writer or compaction | reload, revalidate schema and spec, rebuild the transaction **reusing the written files** (files are immutable), up to `commit.retries`; then nack |
| `table.ErrDuplicateDataFiles` on a retry | our own files are already in the table: the first attempt landed (a gateway retried it) | token lookup; found: ack |
| none of the above (5xx, timeout, `context.Canceled`, Glue raw error, anything unclassified) | **unknown** | do not delete files; token lookup (below) |

Token lookup: reload the table, walk the ancestors of the `main` ref (or the configured branch) and compare the
`conduit.commit-token` summary property against this batch's token. The token is a random 128-bit value per batch
attempt chain, written in the summary through the `snapshotProps` argument that `AddDataFiles`, `Append` and
`NewRowDelta` take. The summary carries it unchanged: `snapshot_producers.go:1454-1455` (`rebaseSummary`) copies caller
properties into the summary. Found: ack. Not found after a successful reload: nack with
`iceberg.destination.commit_not_found`. Reload fails: nack with `iceberg.destination.commit_state_unknown`.

Two residual cases, stated rather than hidden:

- **A late landing.** A slow server can apply a request after the gateway timed out and after our lookup found
  nothing. The batch is then nacked and redelivered, and its rows exist twice (append) or converge (upsert).
  A duplicate, never a loss (invariant 3). The window is bounded by the catalog's request timeout, and the lookup
  runs only after the client's own timeout has elapsed.
- **Expired snapshot.** If snapshot expiry removes our commit before the lookup, the lookup says not found; same
  outcome. The default retention makes this a window of seconds against hours or days.

Orphan files from a definite failure are deleted by the connector (the library deletes only files it wrote itself,
`table/table.go:726-731`; ours are staged by the caller). Orphans from an unknown outcome are left alone, because
one of them may be the committed snapshot's content, and are the table owner's orphan-file job to clean.

### Upsert

Mechanism: equality deletes in a `RowDelta`. Alternatives are in _Alternatives considered_.

**Fold.** Within a batch, keep only the **last** record per key (batch order = delivery order = per-partition order,
invariant 4). For each surviving key:

| Last op | Data file | Equality-delete file |
| --- | --- | --- |
| create, update, snapshot read | the `After` row | the key |
| delete | none | the key |

The equality delete for an update removes every older row with that key; the new row has the same sequence number as
the delete and so survives (`spec.md:1420`). Folding is also what makes the batch's net effect equal to applying its
records one by one. It drops intermediate versions of a key that lived and died inside one batch; they were never
observable in the table, and an `append`-mode table (or the source's own history) is where intermediate states belong.
A `delete` for a key with no live row writes a harmless delete.

**Keys.** `key.columns` names table columns. A record's key comes from `Record.Key` when it is structured, else from
the same fields of `Payload.After` (or `Payload.Before` for a delete without a key). A raw key, a missing key column,
a null in a column the table marks required, or a float key column fails the record with
`iceberg.destination.key` (invariant 6): never a delete on a partial key, which would delete too much.

**Partition rule (finding 2).** In `upsert` mode every partition source column must be one of `key.columns`. Checked
when the connector opens, and re-checked whenever the table's partition spec changes under us. Violation fails closed
with `iceberg.destination.partition_not_in_key`, naming the spec field and the fix (partition on a key column, or
use `append`). An unpartitioned table is allowed, with a startup warning
`iceberg.destination.global_equality_deletes`: its deletes apply to every data file, which is correct and gets slow
as data grows.

**Read cost.** Every upsert commit adds delete files that readers must apply, and unpartitioned equality deletes
are global. The writer's contribution is to keep each delete file partition-local and small. Compaction is what
turns them back into data files (D4).

### Compaction-friendly writes

- One snapshot per `Write`; file size bounded by `write.target-file-size-bytes` (512 MiB default,
  `properties.go:165`) and delete files by `write.delete.target-file-size-bytes` (64 MiB). A real batch is far
  smaller than either, so the lever that matters is the **commit cadence**: the connector sets the spec defaults
  `sdk.batch.size` 50,000 and `sdk.batch.delay` 30 s for this connector (arch-v2 resolves them per key), trading
  30 s of ack latency for far fewer snapshots than a 1 s default. **UNVERIFIED** until benchi: these numbers are
  starting values, and the PR that sets them cites a committed benchi run (CLAUDE.md: no performance claims
  without one).
- Rows are written clustered by partition (`WithClusteredWrite`, `write_records.go:105`) so a batch touching many
  partitions does not hold a Parquet writer per partition in memory.
- Data files carry column statistics (the library default); table owners compact with whatever they already run.
  `iceberg-go` can do it too (`rewrite_data_files.go:99`, `convert_equality_deletes_to_dv.go`), and the beta
  documents this rather than running maintenance from inside a pipeline: a compaction commit competes with the
  connector's own commits for the same CAS and would make a data-path component depend on a maintenance schedule.

### What the connector refuses at Open

Fail closed, each with a stable code and the setting path:

| Condition | Code |
| --- | --- |
| Hadoop, Hive, SQL or DynamoDB catalog type | `iceberg.config.catalog_type` |
| Table does not exist and `createTable` is false | `iceberg.destination.table_missing` |
| `table.expectedUUID` set and different | `iceberg.destination.table_replaced` |
| Format version 1 in `upsert` mode | `iceberg.destination.format_version` |
| `upsert` with partition source columns outside the key | `iceberg.destination.partition_not_in_key` |
| `key.columns` not resolvable, or a floating-point column | `iceberg.config.key_columns` |
| Table has a sort order or write mode this build cannot honor (UNVERIFIED which; found by test) | `iceberg.destination.unsupported_table` |
| Static credentials absent while the catalog needs auth | `iceberg.config.credentials` |

## Alternatives considered

**Upsert mechanism.**

1. **Append-only changelog, consumers resolve** (no deletes). Simplest and safest, and it ships as `append` mode.
   It loses as the only mode because the roadmap's use case is a table that mirrors the source, and pushing
   "latest per key" into every reader is the cost users came to Iceberg to avoid.
2. **Equality deletes in a row delta** (chosen). Writes are cheap and need no read of the table; the cost is read
   amplification until compaction, and the v4 end of life (finding 4).
3. **Copy-on-write** (`Transaction.Overwrite`/delete by filter, `transaction.go:2586`). Correct with no read-time
   cost, but every batch rewrites each data file that holds a touched key, and it needs a scan to find them. At CDC
   rates that is write amplification proportional to table size, and every concurrent writer conflicts. Lost.
4. **Position deletes / deletion vectors.** Fastest reads, and the v3 direction. They need the file and row position
   of each old row, which means a key-to-position lookup (a scan or a persisted index) per batch. The state layer's
   ADR forbids pluggable state backends and a scan is out of scope; lost for the beta, and the delete writer sits
   behind one function so DVs can replace equality deletes later.
5. **Delete then insert as two operations** (the labs connector). It has the documented loss gap. Rejected outright.

**Catalog access.**

1. **Wrap the Java connector** (JVM sidecar). Keeps its bugs, its missing license and its Java dependency; the
   JAR-host item in v0.24 is separate. Lost.
2. **Call a REST catalog directly with our own client** and write Parquet ourselves. Reimplements manifest and
   metadata writing, the part of Iceberg that is hardest to get right. Lost.
3. **`iceberg-go`** (chosen). Its maturity is the main risk (D1), but the alternative is a bigger one.

**Packaging.**

1. **Built-in connector** (like `s3`). Gives ambient credentials through the operator policy but ships Arrow and
   the Iceberg stack in every engine binary. Lost (D2).
2. **Standalone, explicit credentials** (chosen).

## Delivery semantics

**Commit and ack line up** by construction: one `Write` is one snapshot; the ack follows the catalog's acceptance
or the token lookup. This is invariant 1 enforced at one place.

**Duplicates.**

| Mode | Crash after commit, before ack | Late-landing request | Gateway-retried commit |
| --- | --- | --- | --- |
| `append` | batch redelivered: rows twice | batch redelivered: rows twice | detected (`ErrDuplicateDataFiles`) and resolved by token: no duplicate |
| `upsert` | redelivered batch re-applies the same final state per key: converges, snapshot history shows two commits | same | same as append |

At-least-once is the floor (invariant 3) and the duplicate window in `append` mode is one batch. I read the October
rule ("a gap that can ... duplicate a record is fixed, failed closed, or the release is blocked") as aimed at
duplicates and drops the delivery guarantees do not permit, not at the at-least-once floor itself, which the S3
connector already documents. D5 asks DeVaris to confirm. The recommendation for CDC pipelines is `upsert`, where
the duplicate converges.

**A cross-restart watermark is not offered.** Storing the last committed Conduit position in the snapshot summary
and skipping redelivered records up to it is unsafe: positions are opaque and ordering is the source's business, so a
watermark that is never seen again would drop every later record (invariant 3). Not a beta feature; see D5.

**Ordering (invariant 4).** Batch order is delivery order. The fold keeps the last record per key. Commits are
serial, so key order is preserved across batches. Two pipelines writing the same key to one table have no defined
order between them, as for any destination.

**Shutdown (invariant 7).** On SIGTERM the engine drains in-flight batches through `Write`; the connector commits
or fails each one whole. `Teardown` closes clients and has nothing buffered because there is no private buffer.
`kill -9` mid-write leaves orphan data files (not referenced by any snapshot, invisible) and, mid-commit, either
the old head or the new head, because the catalog's pointer swap is atomic (REST server CAS, Glue `VersionId`).

## Schema handling (invariant 6)

Source of the schema, in order: the schema attached to the record (`opencdc.payload.schema.subject` and
`.version`, decoded by the SDK's `sdk.schema.extract.*` middleware, `conduit-connector-sdk/destination_middleware.go`
`DestinationWithSchemaExtraction`), then the existing table schema. There is **no inference from sample values**.
A pipeline whose records carry no schema must write to an existing table, and each record is validated against it.

Mapping (shared with the object-storage family, `20261203-gcs-azure-parquet-object-storage.md`, which owns the
Avro-to-Arrow converter; Iceberg adds field IDs):

- Lossless only. Avro `int` to Iceberg `int`, `long` to `long`, `float`/`double` to `float`/`double`,
  `decimal(p,s)` to `decimal(p,s)` exactly, `timestamp-millis` and `-micros` (UTC instants) to `timestamptz`
  (micros; millis is multiplied, lossless), `timestamp-nanos` to `timestamptz_ns` (v3 only), `local-timestamp-*`
  to `timestamp` / `timestamp_ns` (no zone, `spec.md:290-293`), `date`, `uuid`, `fixed`, `bytes`, `string`,
  `boolean`, record/array/map to struct/list/map.
- Refused with `iceberg.destination.schema_unsupported`: unions other than `[null, T]`, maps with non-string keys,
  recursive types, `duration`, and enums (the family doc decides the enum mapping; default string with the symbol
  list recorded as a field doc). No silent stringification.
- A type mismatch between record and table is accepted only for Iceberg's own promotions (int to long, float to
  double, decimal precision widening at fixed scale). Everything else follows `schema.onTypeMismatch`: `halt` (the
  default) stops the pipeline, `dlq` nacks the offending record. Never truncation, never coercion.
- An unknown field follows `schema.onUnknownField`. `halt`: stop. `dlq`: nack. `evolve`: add the column (optional,
  nullable) inside the same transaction as the data commit (`Transaction.UpdateSchema`, one `CommitTable`), so no
  reader sees data with a column the schema lacks. Dropped and renamed columns are never inferred.
- A null in a required column, a missing required field and a delete without a key fail the record.
- Refusal granularity: the records before the first refused one are written and acked (the S3 pattern,
  `destination.go` `Write` doc); the refused record and the ones after it are nacked. Because that makes one
  commit smaller than the batch, the count returned is the prefix length.

**UNVERIFIED, found by spike in PR I4:** writing data files against the _staged_ schema when `evolve` adds a column
in the same transaction. `Transaction.StagedTable()` (`transaction.go:2765`) returns a table view with the staged
metadata, and `WriteRecords` takes a `*Table` (`write_records.go:169`); whether field IDs line up end to end is not
established. If it does not, `evolve` commits the schema change first (its own snapshot-free metadata commit) and then
the data commit; the cost is a window where the schema has a column no data uses, which is harmless, and the
decision is recorded in the PR.

## Failure modes

| Failure | Effect | Detection |
| --- | --- | --- |
| Crash after data files written, before commit | orphan files; records unacked and redelivered | orphan-file job; connector logs `files_written` vs `snapshots_committed` |
| Crash after commit, before ack | records redelivered; duplicates in `append`, convergence in `upsert` | duplicate rows in `append` tables; two snapshots with different tokens carrying the same source positions (not logged) |
| Catalog 409 (lost race) | retried up to the limit, then nack | `iceberg.destination.commit_conflict_total` |
| Catalog 5xx or timeout | token lookup, then ack or nack; never a guess | `commit_state_unknown_total`, `commit_resolved_total{outcome}` |
| Object-store write fails | nack; partial files removed best effort | `iceberg.destination.write_files` |
| Disk full (local Parquet spool, if one is used) | the connector writes straight to the table's file IO; no local spool | n/a |
| Malformed record | prefix acked, record nacked | `iceberg.destination.schema_*`, `.key` |
| Unpartitioned `upsert` growth | slow reads, not wrong ones | startup warning; table's delete-file count |
| Compaction commit races ours | validator conflict, rebuild with the same files | `commit_conflict_total` |
| Two Conduit pipelines on one table and partition | CAS contention; livelock in the worst case, never a wrong ack | `commit_conflict_total` rising; test E-CONTENTION |

## External-state catalogue

What can happen to the system behind the connector while Conduit is not looking. Each case names its test, in
`test/externalstate` of `conduit-connector-iceberg` (the layout of `conduit-connector-postgres`
`test/externalstate`). A case that is not fixed yet stays in the suite as an expected failure (XFAIL); the runner
fails when an XFAIL case starts passing.

| # | Case | Required behaviour | Test |
| --- | --- | --- | --- |
| 1 | Table dropped between runs | `iceberg.destination.table_missing`, pipeline stops; recreated only with `createTable: true` | `TestExternalState_TableDroppedBetweenRuns` |
| 2 | Table dropped mid-run | next commit fails (404 or `AssertTableUUID`); nack; no ack | `TestExternalState_TableDroppedMidRun` |
| 3 | Table dropped and recreated (new UUID) mid-run | commit refused by the UUID requirement (`transaction.go:2833`); nack; with `table.expectedUUID` set, also refused at Open after restart. Without the pin, a restart writes into the new empty table: records are delivered, not lost; the old table's history is the operator's act | `TestExternalState_TableRecreatedMidRun`, `TestExternalState_TableRecreatedAfterRestart` |
| 4 | Metadata file deleted or corrupted | load fails; coded error; stops | `TestExternalState_MetadataFileMissing` |
| 5 | Schema changed externally mid-run (column dropped, renamed, type changed) | schema requirement fails the commit; connector reloads, revalidates the batch against the new schema, then writes or refuses by policy | `TestExternalState_SchemaChangedMidRun` |
| 6 | Partition spec evolved mid-run | requirement fails; files rewritten under the new spec; `upsert` re-checks the partition rule and fails closed if it no longer holds | `TestExternalState_PartitionSpecEvolvedMidRun` |
| 7 | Concurrent writer appends to the same partition | CAS conflict; library retries; under `serializable` an equality delete conflicts and the transaction is rebuilt; bounded; no wrong ack | `TestExternalState_ConcurrentWriter` |
| 8 | Concurrent compaction rewrites data files | validator conflict; rebuild reusing our files; commit lands or nacks | `TestExternalState_ConcurrentCompaction` |
| 9 | Commit response lost (server applied it, client saw 5xx or timeout) | token lookup finds it; ack; no duplicate rows | `TestExternalState_CommitAppliedResponseLost` |
| 10 | Gateway retries the commit | `ErrDuplicateDataFiles` or lost CAS, resolved by token; one snapshot | `TestExternalState_GatewayRetriedCommit` |
| 11 | Commit applied after the lookup (late landing) | batch redelivered; `append` duplicates, `upsert` converges; no loss | `TestExternalState_LateLandingCommit` |
| 12 | Catalog unreachable, half-open connection | context deadline; unknown; lookup fails; `iceberg.destination.commit_state_unknown`; nack | `TestExternalState_CatalogHalfOpen` |
| 13 | Credentials revoked or vended credentials expired mid-run | write or commit error; nack; credentials refreshed where the catalog vends them; stops with a coded error otherwise | `TestExternalState_CredentialsRevoked` |
| 14 | Our uncommitted data files deleted by an orphan-file job before the commit | commit must not produce a snapshot referencing missing files: the library check is UNVERIFIED, so the connector verifies the files exist (a `HEAD` per file) before `Commit` | `TestExternalState_StagedFilesRemoved` |
| 15 | Snapshot holding our commit expired before the lookup | lookup says not found; nack; duplicate possible, loss not | `TestExternalState_SnapshotExpiredBeforeLookup` |
| 16 | Catalog restored from an older backup or the branch moved back to an earlier snapshot, in the same process | the connector remembers its last committed snapshot id and checks that it is still an ancestor of the head before every commit; if not, `iceberg.destination.lineage_lost`, stop | `TestExternalState_BranchRolledBackMidRun` |
| 17 | Same restore, **across a restart** | **XFAIL.** The connector keeps no durable state, so it cannot know what it acked before the restart. Acked records that the restore dropped are not detected. Interim: none possible without durable connector state; the gap is in an operator action on the system of record, as in the postgres suite's "snapshot restore on one timeline" XFAIL. Needs DeVaris's written acceptance (D6) | `TestExternalState_CatalogRestoredAcrossRestart` (XFAIL) |
| 18 | Branch or tag `main` replaced by a tag, or configured branch deleted | requirement fails; coded error `iceberg.destination.branch`; stops | `TestExternalState_BranchDeleted` |
| 19 | Table format upgraded (v2 to v3) or downgraded externally | upgrade is fine; a table that now prohibits equality deletes (v4) fails `upsert` at the next Open with `iceberg.destination.format_version` | `TestExternalState_FormatVersionChanged` |
| 20 | Pooler or proxy between connector and REST catalog replays a stale `GET` | commit's requirements fail; refresh; no ack on stale state | `TestExternalState_StaleCatalogRead` |

Cases 2, 5 to 13, 16 and 20 need a fault-injecting proxy in front of the REST catalog (a small in-repo Go proxy;
no new dependency). Cases that need Glue (12 and 13 against Glue, plus the `VersionId` race) run on a schedule against
a real AWS account because Glue has no emulator in the open-source LocalStack tier (**UNVERIFIED**; the claim is
from memory, not from the LocalStack documentation).

## Upgrade and rollback

Nothing to migrate: the connector has no state of its own. Table state lives in Iceberg.

- A new connector version must read tables the previous one wrote. The summary property names
  (`conduit.commit-token`, `conduit.connector-id`, `conduit.mode`) are a public contract from the first beta:
  renaming one is a breaking change that needs a migration note.
- Settings follow the deprecation rule in `CLAUDE.md` (announce, warn, remove, two minors).
- **Rollback of the connector** is safe at any point: stop, install the previous version. Tables stay valid Iceberg.
- **Rollback of a data mistake** is the table owner's `ROLLBACK TO SNAPSHOT` or `expire`; `iceberg-go` exposes
  `Transaction.RollbackToSnapshot` (`transaction.go:563`). The connector never rolls back its own commits.
- Changing `mode` on an existing table is refused when the table holds equality deletes written by the other
  mode's history, not silently reinterpreted (`iceberg.destination.mode_changed`; the summary property
  `conduit.mode` is what it checks).
- iceberg-go minor bumps are Tier 1 when they touch `table`, `catalog/rest` or `catalog/glue`, because the commit
  classification above depends on them, and the commit-classification tests (`TestClassify_*`) run against every
  bump.

## Observability

Counters and gauges through the SDK's metrics (names are proposals), all labelled with connector id:

| Metric | Meaning |
| --- | --- |
| `iceberg_commits_total{result}` | `ok`, `conflict`, `rejected`, `unknown_resolved_committed`, `unknown_resolved_absent`, `unknown_unresolved` |
| `iceberg_commit_seconds` | histogram, commit latency |
| `iceberg_commit_retries_total` | library retries observed |
| `iceberg_batch_records`, `iceberg_batch_bytes` | per commit |
| `iceberg_files_written_total{kind}` | `data`, `equality_delete` |
| `iceberg_files_orphaned_total` | files left by an unknown or failed commit |
| `iceberg_schema_refused_total{reason}` | schema and key refusals |
| `iceberg_snapshot_lag_seconds` | now minus the commit time of our last committed snapshot, from the table |

Every error carries a stable code (listed above), the config path, and a suggested fix. Logs never include record
keys or payloads, and positions are hashed, as in the S3 connector (`internal/logsafe`). Runbook entries under
`docs/operations/` for: commit state unknown, lineage lost, partition-not-in-key, table missing, and "my table has
thousands of small files" (symptom, diagnosis, compaction guidance).

## Test plan

- **Unit and property** (`pgregory.net/rapid`): the fold. Property: applying a folded batch to a model table equals
  applying the unfolded records in order, for any sequence of create, update, delete over a small key space. Also:
  key extraction round-trips, the commit classification table (`TestClassify_*`) over wrapped and unwrapped
  sentinels, Avro-to-Iceberg mapping against the lossless rules.
- **Integration** against `apache/iceberg-rest-fixture` (the image the `iceberg-go` README uses,
  `README.md:318-323`) and MinIO: append, upsert, delete, schema evolve, partitioned and unpartitioned, read back
  with `iceberg-go`'s own scan **and** an independent reader (DuckDB's `iceberg` extension, or PyIceberg in a
  container) so that a bug symmetric between our writer and `iceberg-go`'s reader does not hide.
- **Nessie:** the same suite against the Nessie container through its REST endpoint (`E-NESSIE`), allowed to be
  red-but-tracked because Nessie labels REST experimental.
- **Glue:** the suite against a real AWS account on schedule and same-repo PRs; forks get no secrets (D3).
- **Chaos** (`test/chaos`): SIGKILL of the Conduit process mid-write, mid-commit and between commit and ack;
  restart; verify every acked record is in the table (invariant 1) and every record is there at least once
  (invariant 3). The kill points are driven by the fault-injecting proxy (hold the commit response, kill, release).
- **External-state suite:** the catalogue above, one named test per row.
- **Acceptance v2** (SDK conformance suite) with `mode: append` and a second run with `upsert` and a key. Running
  it is the precondition for the registry label.
- **Guard mutation gate:** `// guard: <name> tests=<regexp>` on: ack-after-commit, token lookup before ack on
  unknown, partition-not-in-key, fold-last-wins, lineage check, staged-file existence check, key-must-be-complete.
  The mutant that removes each must be killed.
- **Upgrade:** write a table with version N, upgrade to N+1, resume, read back.
- **Benchmarks:** benchi config committed; throughput and commit latency at a fixed batch shape. The sdk batch
  defaults above are set from it.
- **Dependency gate:** `govulncheck` clean; `go mod why -m github.com/hamba/avro/v2` empty.

## Risk tier per PR

| PR | Scope | Tier | Why |
| --- | --- | --- | --- |
| I1 | Scaffold, config, REST and Glue clients, Open-time checks, `createTable`, test harness and fault proxy | Tier 2 | No record flow; all fail-closed checks live here and are tested |
| I2 | `append` write path, commit and ack, classification, token lookup, orphan handling, kill test | **Tier 1** | Ack logic and commit protocol (invariant 1) |
| I3 | `upsert`: fold, key extraction, equality-delete row delta, partition rule | **Tier 1** | Record flow and what the table contains (invariants 3, 4, 6) |
| I4 | Schema policy and evolution, type mapping | **Tier 1** | Invariant 6 on data written |
| I5 | External-state suite remainder, Nessie and Glue lanes, guard marks, chaos | Tier 2 | Tests and CI; the Tier 1 PRs ship the tests for their own behaviour |
| I6 | Acceptance v2, registry entry (`beta`), benchi, docs, `llms.txt`, runbooks, example pipeline | Tier 2 | Docs and certification |

Tier 1 PRs need human sign-off with fresh context, a failure-mode analysis and a verdict at the head SHA, per
`CLAUDE.md`. The `conduit-connector-iceberg` repository gets the same CODEOWNERS Tier 1 paths and the `tier1-review`
status before I2 merges.

## Open decisions for DeVaris

| # | Decision | Recommendation |
| --- | --- | --- |
| D1 | **Depend on iceberg-go at v0.8.0**, a pre-1.0 module released six days before this document, with two minors in eight weeks. | Yes, pinned to a tag, with the classification tests run on every bump. The alternatives (own metadata writer, JVM sidecar) cost more and fail more. Mark the connector `beta` until iceberg-go reaches 1.0 or has three releases without a commit-path change. |
| D2 | **Standalone with explicit credentials only**, or built in with the ambient-credentials operator policy. | Standalone, explicit only. The policy covers built-ins only (#3043 is open for standalone), and the engine binary stays small. Revisit ambient for standalone after #3043. |
| D3 | **Cloud accounts for CI.** Glue needs a real AWS account on schedule; Nessie needs only a container. Needs a budget cap and repository secrets (same decision as the v0.23 plan's item 3). | Approve one AWS account with a cap; run Glue on a schedule and on same-repo PRs. |
| D4 | **Compaction.** Ship none in the beta, or an opt-in `maintenance.*` that runs `RewriteDataFiles` and `ExpireSnapshots` from the connector. | None in the beta. Document external compaction (Spark, Trino, the catalog's optimizer). A maintenance loop competes for the same CAS and ties a data-path component to a schedule; decide it for GA from beta feedback. |
| D5 | **Duplicates in `append` after a crash** (one batch window) count as the at-least-once floor, not as the October rule's duplicate gap. And no cross-restart watermark. | Confirm yes. Point CDC users at `upsert`. If you read the rule the other way, `append` cannot ship and the connector offers `upsert` only. |
| D6 | **Accept case 17 as an XFAIL** (catalog restored across a restart; the connector has no durable state). | Accept in writing on the PR that lands it, with the in-process check (case 16) as the interim. The only fix is durable connector state (a persisted last-snapshot id), which needs its own design. |
| D7 | **`upsert` partition rule.** Require partition columns to be key columns (fails closed) or allow arbitrary partitioning with a `Before` image requirement. | Fail closed on the key rule. Requiring `Before` images pushes `REPLICA IDENTITY FULL` onto every source and still cannot be proven per record. |
| D8 | **Order of work.** Iceberg depends on the family's Avro-to-Arrow converter (O2 in the object-storage doc). | Build the converter once, in the family core, and land it first. If the family doc is not approved, add the converter to this estimate (see below). |

## Effort estimate

Agent-days. Model: **build days** plus review rounds, **4 per Tier 1 PR and 2 per Tier 2 PR, 0.5 to 2 hours per
round**, one agent-day = 8 hours. Review days are therefore 0.25 to 1.00 for Tier 1 and 0.13 to 0.50 for Tier 2.
Build days are the author's own estimate with no padding; the unknowns that could move them are listed after the
table instead of being folded in.

| PR | Tier | Build (d) | Review rounds | Review (d) | Total (d) |
| --- | --- | --- | --- | --- | --- |
| I1 scaffold, catalogs, Open checks, harness | 2 | 5 | 2 | 0.13-0.50 | 5.13-5.50 |
| I2 append write path, commit protocol, kill test | 1 | 6 | 4 | 0.25-1.00 | 6.25-7.00 |
| I3 upsert | 1 | 5 | 4 | 0.25-1.00 | 5.25-6.00 |
| I4 schema policy and evolution | 1 | 4 | 4 | 0.25-1.00 | 4.25-5.00 |
| I5 external-state suite, Nessie and Glue lanes | 2 | 5 | 2 | 0.13-0.50 | 5.13-5.50 |
| I6 acceptance, registry, benchi, docs, runbooks | 2 | 4 | 2 | 0.13-0.50 | 4.13-4.50 |
| **Total** | | **29** | | **1.13-4.50** | **30.1-33.5** |

Midpoint about 32 agent-days. Not in the number:

- **The Avro-to-Arrow converter and Parquet type map.** About 3 build days plus one Tier 1 review (0.25 to 1.00),
  built once in the object-storage family (O2). If that document is not approved, add it here: 3.25 to 4.00 days.
- **Real-cloud CI cost and account setup** (D3), and wall-clock time waiting for DeVaris's Tier 1 sign-offs.
- **iceberg-go surprises.** The two named spikes (staged-schema writes, the Nessie signing interop) and the
  unknown "unsupported table" list (Open-time checks) are where the build days are least certain. A spike that fails
  changes the design in the PR that finds it, not the estimate.
- **In-connector compaction** (D4): not estimated; roughly a Tier 1 PR of its own if chosen.
- **GA** (the `postgres-iceberg` template, OpenLineage): later roadmap items.

These are agent-days, not the engineer-weeks in `docs/catalog-inventory.md` ("8-12 engineer-weeks"); the two
are not comparable and the inventory figure is not restated here.

Realistic shape: I1 and I2 can show a working `append` pipeline in roughly 11 agent-days; `upsert` and schema policy
follow; the item is "beta" when I1 to I6 are merged and the chaos and external-state suites are green on `main`.
The v0.23 catalog plan expects this item to slip to v0.24; this estimate does not contradict that.

## Related

- `ROADMAP.md`: v0.23, "Apache Iceberg destination beta"; Phase 3 "Apache Iceberg destination GA, with the
  `postgres-iceberg` template", "Curated Iceberg output with OpenLineage"
- `docs/catalog-inventory.md` (row `s3-iceberg`; golden-path "CDC to Iceberg")
- `20261203-v023-catalog-plan.md` (Iceberg section; "family cores" decision)
- `20261203-gcs-azure-parquet-object-storage.md` (Avro-to-Arrow converter, shared type map)
- `20261012-builtin-connector-ambient-credentials.md`, `20261022-dial-guard-through-context-dialer.md`
  (why standalone takes explicit credentials)
- `20261103-archv2-destination-batch-timing.md` (engine-owned batching)
- `20261014-s3-sink-parity.md` (write-count and ack pattern this document follows)
- `20260823-avro-codec-archived-decoder-advisories.md`
- `apache/iceberg-go` `603718b4`, v0.8.0; Iceberg spec `format/spec.md` and `rest-catalog-open-api.yaml` (2026-12-03);
  `conduitio-labs/conduit-connector-s3-iceberg` README; Nessie `site/docs/guides/iceberg-rest.md`
