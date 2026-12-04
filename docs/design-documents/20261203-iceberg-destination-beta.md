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
accepted the snapshot that contains the records** (invariant 1). Every commit carries an idempotency marker in
its snapshot summary: `conduit.commit-id` (a hash of the batch's records, content and positions),
`conduit.writer-id` (the pipeline and connector identity) and `conduit.run-nonce` (random per connector start). A
snapshot counts as ours **only when all three match**, so another pipeline's batch can never be mistaken for ours,
whatever its positions. The marker is checked **before every retry and after every error that is not a first-attempt
rejection**, by walking the table's snapshot ancestry. Found: ack, and never touch the files. Not provably absent or
ambiguous (ancestry incomplete, catalog unreachable, more than one match): nack with a coded error and delete nothing. The connector never deletes files it staged
except after a first-attempt `ErrCommitRejected`.

`iceberg-go` is pinned to the **v0.8.0 tag** (`31c1c25`, 2026-11-27). Every line citation below is to that tag unless
it says `main`.

Roadmap item: v0.23, "Apache Iceberg destination beta — a new Go-native build (the labs Java connector is a behavior
reference only): upserts, compaction-friendly writes, REST/Glue/Nessie catalogs". Risk tier of this document:
Tier 2 (docs only). Per-PR tiers are in _Risk tier per PR_.

Six findings from reading the sources shape the design, and each changes what a naive build would do:

1. An equality delete applies only to data files with a **strictly lower** sequence number than the delete
   (`spec.md:1420`). A delete cannot remove a row inserted in the same commit. A batch with `insert(k)` then
   `update(k)` committed naively leaves two rows for `k`. The connector therefore folds each batch to one operation
   per key before writing (see _Delivery semantics_).
2. An equality delete only applies to data files in the **same partition**, unless the delete file is written
   under an unpartitioned spec, when it is global (`spec.md:1421-1425`). If an update moves a row to another
   partition, the delete lands in the new partition and the old row survives: silent stale data. `upsert` therefore
   requires every partition source column to be a key column, checked when the connector opens.
3. `iceberg-go`'s commit errors **overlap**. `ErrConflictingDataFiles` and `ErrConflictingDeleteFiles` wrap
   `ErrCommitFailed` (`table/conflict_validation.go:148,160`), while `doCommit` wraps retry-time validation failures,
   `ErrDuplicateDataFiles` included, in `ErrTransactionUnusable` (`table/table.go:940,943`). One error can match three
   rows of a naive classification. If a gateway replays a commit that already landed, the client sees 409, the library
   finds our own snapshot among the "concurrent" ones and fails validation. Acting on that as "we lost" would delete
   files a committed snapshot references or re-add them. The "state unknown" type is also unexported
   (`table.go:982`). The connector therefore decides by looking at the table, not by classifying errors.
4. Format v4 prohibits equality deletes (`spec.md:1720`, `spec.md:1794`). `upsert` is a v2/v3 mechanism with a known
   end of life. The design keeps the delete writer behind one function so a deletion-vector writer can replace it.
5. The labs Java connector deletes and then inserts in separate operations and says in its README that a record
   "might be lost" if the insert fails after the delete. That is a documented data-loss gap, and the one thing this
   build must not copy. The delete and the insert are one snapshot here.
6. **An update that changes the key leaves the old row behind** unless the old key is deleted too. The old key exists
   only in the record's `Before`. The Postgres source does not emit it under the default replica identity (see
   _Upsert_). The connector refuses an update without a key-bearing `Before` by default.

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
  `github.com/twmb/avro v1.9.0` (`go.mod:54` at v0.8.0) and its `go.sum` has no `hamba`. `arrow-go` v18.9.0 still lists
  `github.com/hamba/avro/v2 v2.31.0` in its `go.mod` (line 36) although `arrow/avro/schema.go` imports
  `twmb/avro`. Whether any hamba package is reachable from the packages this connector imports is **UNVERIFIED**;
  PR I1 runs `go mod why -m github.com/hamba/avro/v2` and `govulncheck` and fails the PR if it is reachable.
- **Go 1.26.3** is what `iceberg-go` v0.8.0 requires (`go.mod:20`), which matches the v0.23 "Go 1.26 toolchain" item.

## Context: what exists, verified

`apache/iceberg-go` **v0.8.0**, tag `31c1c25` (published 2026-11-27), shallow-cloned at the tag for this revision.
v0.7.0 was 2026-10-01: the module is pre-1.0 and cut two minors in eight weeks, and the commit path differs between
the tag and `main` (at the tag, `ErrCommitStateUnknown` is in `catalog/rest`, not `table`, and idempotency keys are in
`catalog/rest/rest.go` at 402-417 and 685-690, not in a separate file). The pin is the tag. PR I1 adds tests that
assert the behaviour cited below, so a bump that changes it fails.

### iceberg-go write paths at v0.8.0

| Capability | Evidence |
| --- | --- |
| Parquet data-file writes, rolling files, partition fan-out | `README.md` "Read/Write Data Support"; `table/write_records.go:169` (`WriteRecords`), `WithClusteredWrite` at `:105`; `table/rolling_data_writer.go`, `table/partitioned_fanout_writer.go` |
| Append (stream, pre-written files) | `Transaction.Append` (`table/transaction.go:1025`), `AddDataFiles` (`:1723`); `AddDataFiles` commits fail with `ErrDuplicateDataFiles` if a concurrent commit added the same path |
| Overwrite, copy-on-write delete, rewrite files | `transaction.go:2611,1820`; `table/transaction_delete.go` |
| **Equality-delete writer** | `table/equality_delete_writer.go:107` (`WriteEqualityDeletes`); needs format v2+ (`:113`); floating-point key columns rejected (`:65`) |
| **Position deletes and deletion vectors (v3)** | `table/delete_record_writer.go`, `table/pos_delete_collect.go`, `table/dv/` |
| **Row delta**: data files and delete files in one snapshot | `table/row_delta.go`, `NewRowDelta` at `:88`. Operation is derived: data only is append, deletes only is delete, both is overwrite. Client-side validation: position-delete targets must be reachable; on retry, paths concurrent snapshots added are rejected; equality deletes under `write.delete.isolation-level=serializable` (the default) reject concurrent data files in the same partitions |
| Compaction and maintenance | `table/rewrite_data_files.go:99,472`, `table/compaction/`, `table/convert_equality_deletes_to_dv.go`, `table/maintenance/`; snapshot expiry `Transaction.ExpireSnapshots` (`:818`) |
| Schema evolution in the same transaction | `Transaction.UpdateSchema` (`:688`); `Commit` sends all staged updates in one `CommitTable` (`:2759`) |
| Table-identity guard | `Commit` always adds `AssertTableUUID(meta.uuid)` (`:2776`) |
| Snapshot ancestry helpers | `table.AncestorsOf`, `AncestorsOfChecked`, `AncestorsBetween` (`table/snapshot_ancestry.go:125,146,170`). What the `bool` of the checked forms means is read in PR I2; until then **UNVERIFIED**, and the connector treats a `false` as "incomplete ancestry" |

What does **not** exist: a Nessie-native catalog (reached through REST), a streaming sink abstraction (the library
gives transactions and writers; the connector owns batching, folding and the commit protocol), a way to list a table's
metadata directory through `iceberg-go`'s FileIO (`io/io.go` has no list call; **UNVERIFIED** how the connector lists
for case 17(b), see the catalogue), and anything about Conduit positions.

Catalog support (`README.md` "Catalog Support"): REST, Hive, Glue, SQL, Hadoop, DynamoDB. The Hadoop catalog refuses
object-store warehouses unless `allow-unsafe-commits` is set, with the message "this implementation is not atomic and
can lose data with concurrent commits" (`catalog/hadoop/hadoop.go:231`). The beta rejects it at configuration time,
with a coded error, and offers no way to override.

### Commit protocol of the libraries

- Retries: `commit.retry.num-retries` default 4, min wait 100 ms, max wait 60 s, total timeout 30 min
  (`table/properties.go:210-225`). A retry reloads the catalog state and replays the update (`table/table.go`
  `doCommit`).
- `doCommit` (`table.go:940-982`): a retry-time validator failure that matches `ErrCommitFailed` returns
  `ErrTransactionUnusable` ("validation conflict"); `ErrDataFilesMissing` and `ErrDuplicateDataFiles` return
  `ErrTransactionUnusable` ("validation failed"); a catalog error that matches `ErrCommitFailed` is retried;
  `ErrCommitRejected` returns at once; **anything else is "commit state unknown"**: no retry, no orphan cleanup,
  wrapped in the unexported `commitStateUnknownError`.
- REST: 409 maps to `ErrCommitFailed` and 500, 502, 503, 504 map to `ErrCommitStateUnknown`
  (`catalog/rest/rest.go:1898-1902`). The REST spec says the same: 409 `CommitFailedException`, "The client may
  retry"; 500, 502, 504 "the commit state is unknown" (`rest-catalog-open-api.yaml`, fetched 2026-12-03). A gateway
  that replays a request after losing the response is exactly how a 409 can follow a commit that landed.
- Glue: the update is a compare-and-swap on the Glue table `VersionId`; a `ConcurrentModificationException` is wrapped
  as `ErrCommitFailed`, every other error is returned raw (`catalog/glue/glue.go:603-607`), so is "unknown" to
  `doCommit`.
- Nessie: reached through its Iceberg REST endpoint. Nessie's documentation states "Support for Iceberg REST is
  currently considered experimental in Nessie!" (`projectnessie/nessie`, `site/docs/guides/iceberg-rest.md:3-4`,
  Nessie 0.110.1, 2026-11-21). A Nessie warehouse needs an object store configured on the Nessie side; vended
  credentials and remote signing are the supported way for the client to reach it. `iceberg-go` has
  `catalog/rest/remote_signing.go`. Interoperability with the Nessie server's signing and credential endpoints is
  **UNVERIFIED** and is test E-NESSIE in PR I5.

### The Iceberg spec points the design depends on

From `apache/iceberg` `format/spec.md` (fetched 2026-12-03):

- An equality delete applies to a data file when the file's data sequence number is _strictly less than_ the
  delete's, and the partitions are equal or the delete's spec is unpartitioned (`:1419-1422`).
- Position deletes and deletion vectors apply to data files from the same commit (`:1424`). Equality deletes do not.
- A `null` in an equality column matches `IS NULL` (`:1800`).
- Equality deletes "may be created in v2 and v3 tables only" (`:124`), and "must not be added to v4 tables" (`:1794`).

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
       2. compute commit-id               (hash of the records' content and positions, in order)
       3. look up (writer-id, run-nonce, commit-id) in the ancestry (found? then ack, touch nothing)
       4. fold to effects per key         (upsert only)
       5. write data files + delete files (iceberg-go writers; invisible to readers)
       6. stage one RowDelta / AddDataFiles in one Transaction (+ schema update if policy says evolve)
       7. Commit with snapshot summary {conduit.commit-id, conduit.writer-id, conduit.run-nonce, ...}
       8. on any error but a first-attempt rejection: look the marker up before doing anything else
       9. return n = records durably committed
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
| `table.expectedUUID` | UUID | **required** | the table's identity; mismatch fails closed (case 3) |
| `table.allowUnpinned` | bool | `false` | loudly named opt-in that lets `table.expectedUUID` be empty; each Open logs the UUID it found at `warn` |
| `writer.id` | string | required | the writer's identity, written to every snapshot as `conduit.writer-id`. Recommended value `<pipeline id>/<connector id>`; whether the SDK hands those to the connector is **UNVERIFIED**, hence a setting. Two connectors sharing a value is a misconfiguration the connector cannot detect, and the design does not rely on uniqueness (see _The idempotency marker_) |
| `mode` | `append`, `upsert` | `append` | |
| `key.columns` | comma-separated | required for `upsert` | must resolve to table columns; float columns rejected |
| `upsert.beforeMissing` | `refuse`, `assumeKeyUnchanged` | `refuse` | what to do with an update that has no key-bearing `Before` (see _Upsert_). `assumeKeyUnchanged` is the unsafe opt-in |
| `metadata.columns` | bool | `true` | write `_conduit_*` row columns (see _Delivery semantics_) |
| `createTable` | bool | `false` | loudly named opt-in; see case 1 |
| `schema.onUnknownField` | `halt`, `dlq`, `evolve` | `halt` | invariant 6 policy |
| `schema.onTypeMismatch` | `halt`, `dlq` | `halt` | never coerces beyond Iceberg promotions |
| `files.targetSizeBytes` | | table property, else 512 MiB | `write.target-file-size-bytes` (`properties.go:165`) |
| `commit.retries`, `commit.timeout` | | library defaults | passed as table properties for this writer |
| `commit.lookback` | snapshots | 200 | how far the marker lookup walks; see _Commit and ack_ |
| `lineage.allowUnverified` | bool | `false` | loud opt-in for a table whose lineage cannot be checked |
| `lineage.acceptRolledBackTo` | snapshot id | none | the explicit exit from `lineage_lost` after an intended rollback or restore (see case 17) |

Credentials for the catalog and for object storage are explicit settings (secrets), with the same redaction rules as
the S3 connector. There is no ambient fallback (D2).

### Commit and ack (invariant 1)

```go
// Invariant 1: ack only after the catalog accepted the snapshot holding the records.
// guard: ack-after-catalog-commit tests=TestExternalState_CommitFails|TestKill_
```

**The idempotency marker.** Three summary properties, written through the `snapshotProps` argument of `Append`,
`AddDataFiles` and `NewRowDelta` (`rebaseSummary` copies caller properties into the summary,
`table/snapshot_producers.go:1449-1450`):

| Property | Value |
| --- | --- |
| `conduit.commit-id` | hex SHA-256 over the batch's records in order: for each record its operation, key, `Before`, `After` and position, each length-prefixed. **Content as well as position**: positions are opaque and unique per source, not per table, so two pipelines can produce identical position bytes (two Postgres databases at one LSN, two Kafka topics at one partition and offset) with different payloads |
| `conduit.writer-id` | the `writer.id` setting: the pipeline and connector identity |
| `conduit.run-nonce` | 128 random bits drawn at Open, so a restart is a different run |

**A snapshot is ours only if `writer-id`, `run-nonce` and `commit-id` all equal ours.** Consequences, each deliberate:

- Another pipeline's snapshot never matches, even with identical positions and identical content: the writer identity
  differs. A misconfigured twin with the **same** `writer.id` still differs by nonce, and a batch with different
  content differs by `commit-id`. Three independent properties have to collide, so a match proves these exact records
  were committed by this run of this writer.
- A snapshot from an **earlier run** of the same writer (same `writer-id`, other nonce) does not match. After a
  restart, a redelivered batch is therefore written again: a duplicate, never a loss. The marker is a within-run
  guard against replays, lost responses and internal retries; it is not a cross-restart dedupe.
- More than one snapshot matching all three is not possible for correct code. If it happens the lookup is
  _indeterminate_ (`iceberg.destination.commit_marker_ambiguous`): nack, delete nothing.
- A snapshot whose marker properties are present but unparseable counts as _indeterminate_, not as a non-match.

```go
// Invariant 1: a batch is acked as already committed only for a snapshot with our writer-id, our run-nonce and its commit-id.
// guard: marker-scoped-to-writer tests=TestExternalState_TwoWritersSamePositionsOneTable
```

**The lookup.** Reload the table, then walk the ancestry of the target branch from its head back to **the base
snapshot of this batch's first attempt**: the head observed before the first send, kept unchanged across every
internal library retry and every rebuild of this batch. (Stopping at a later base would miss an earlier attempt that
landed, and row 6 below would then rebuild on top of it.) The walk is bounded by `commit.lookback` snapshots, whichever
is shorter, comparing the three properties. The result has three values: _present_, _absent_ (the walk reached the
first attempt's base snapshot, or the start of history, with a successful reload and no match), and _indeterminate_
(the reload failed, the base snapshot is no longer an ancestor, the lookback ran out, the ancestry is reported
incomplete, or the match was ambiguous). **Under heavy contention from other writers, `commit.lookback` can run out
before the walk reaches the base, and the result is _indeterminate_: the batch is nacked as
`commit_state_unknown`. Contention therefore looks like a commit-state problem in the logs and metrics.** It is safe
and it is not a catalog fault; raise `commit.lookback` or reduce writers.

**The rule.**

> The connector deletes no file and rebuilds no transaction except on a lookup that returned _absent_. The only
> exception is `ErrCommitRejected` on the first attempt, where the catalog wrote nothing.

Order of decisions, evaluated top to bottom, first match wins. Overlapping `errors.Is` matches are therefore harmless:
the lookup, not the error type, decides.

| # | Condition | Action |
| --- | --- | --- |
| 0 | Before the first send: lookup finds our `(writer-id, run-nonce, commit-id)` (an identical batch that this run already committed, for example after a nack whose commit had landed) | ack; no file is written |
| 1 | `Commit` returned `nil` | ack |
| 2 | `errors.Is(err, table.ErrCommitRejected)` and this is the first attempt | delete this batch's staged files; nack |
| 3 | any other error, including every `ErrCommitFailed`, `ErrTransactionUnusable`, `ErrConflictingDataFiles`, `ErrConflictingDeleteFiles`, `ErrDuplicateDataFiles`, `rest.ErrCommitStateUnknown`, a Glue raw error, a timeout, `context.Canceled` | run the lookup, then 4 to 6 |
| 4 | lookup _present_ | ack. **Delete nothing, rebuild nothing** (the commit landed; the error was a replay or a lost response) |
| 5 | lookup _indeterminate_ | nack with `iceberg.destination.commit_state_unknown`; delete nothing |
| 6 | lookup _absent_, and the error chain contains `ErrCommitFailed` or a validator conflict | reload, revalidate schema and spec, rebuild the transaction **reusing the written files**, up to `commit.retries`; run the lookup again before each send. Out of retries: nack with `iceberg.destination.commit_conflict`; **delete nothing** |
| 7 | lookup _absent_, any other error | nack with the error's code; delete nothing |

Staged files are deleted in exactly one case (row 2). Every other failure leaves them, because on a failure the
connector cannot prove that no snapshot references them: a late landing (below) can still make them live. They are the
table owner's orphan-file job, counted by `iceberg_files_orphaned_total`.

Two residual cases, stated rather than hidden:

- **A late landing.** A slow catalog can apply a request after the client timed out and after the lookup found nothing.
  Row 0 catches a redelivery that lands later (same ids), but only if the batch boundaries repeat. Otherwise the
  records exist twice (`append`) or converge (`upsert`). A duplicate, never a loss (invariant 3). Every commit asserts
  its base snapshot, so a late landing cannot apply on top of a newer batch of ours.
- **Expired snapshot.** If expiry removes our commit before the lookup, the lookup says _absent_ or _indeterminate_;
  same outcome. Default retention makes this a window of seconds against hours or days.

### Upsert

Mechanism: equality deletes in a `RowDelta`. Alternatives are in _Alternatives considered_.

**Effects per record.** Each record yields effects in order, on keys:

| Record | Needs | Effects |
| --- | --- | --- |
| create, snapshot read | key from `After` (or `Record.Key`) | `upsert(k_new, After)` |
| update | `k_new`, and a key-bearing `Before` | if `k_old != k_new`: `delete(k_old)`; then `upsert(k_new, After)` |
| update without a key-bearing `Before` | the same | by `upsert.beforeMissing`: `refuse` fails the record with `iceberg.destination.update_before_missing`; `assumeKeyUnchanged` treats it as `k_old == k_new` |
| delete | key from `Record.Key`, else `Before` | `delete(k)` |

"Key-bearing `Before`" means a structured `Before` that contains every key column. A `Before` that lacks a key
column, or holds a null in one, is not key-bearing.

**Fold.** Within a batch, keep the **last effect per key**; the effects of one record count in the order above. For
each surviving key: an `upsert` writes the row to a data file and the key to the equality-delete file; a `delete`
writes the key to the equality-delete file only. A key-changing update therefore always deletes its old key, and an
old key that a later record in the same batch re-creates folds away correctly. The equality delete removes every older
row with that key; the new row shares the delete's sequence number and survives (`spec.md:1420`). Folding makes the
batch's net effect equal to applying its records one by one. It drops intermediate versions of a key that lived and
died inside one batch; they were never observable in the table, and `append` mode (or the source's own history) is
where intermediate states belong.

**What the sources actually send, read from source and not yet run.** `conduit-connector-postgres` at `8ab8b0d`,
`source/logrepl/handler.go:840-862` (`buildRecordBefore`): with `REPLICA IDENTITY FULL`, `Before` is the whole old row;
under `DEFAULT` or `USING INDEX`, "Before is left empty", including for an UPDATE that changes the key. The comment
says why: emitting the key-only tuple would report NULL for other columns (invariant 6) and break the Avro encode
(postgres#379). So **a Postgres source on default replica identity gives the destination no old key**, and with
`upsert.beforeMissing: refuse` every update on such a table is refused. That is the correct fail-closed behaviour
(silently keeping stale rows is the alternative) and it has a cost: `upsert` from Postgres needs
`ALTER TABLE ... REPLICA IDENTITY FULL`, or a source change (D7). The behaviour has not been run against a server for
this document; PR I3 adds a Postgres key-change test against a real server and cites the output. Other sources are
unverified until the same test exists for them.

**Keys.** `key.columns` names table columns. A record's key comes from `Record.Key` when structured, else from the same
fields of `Payload.After` (`Payload.Before` for a delete without a key). A raw key, a missing key column, a null in a
column the table marks required, or a float key column fails the record with `iceberg.destination.key` (invariant 6):
never a delete on a partial key, which would delete too much.

**Partition rule.** In `upsert` mode every partition source column must be one of `key.columns`. Checked when the
connector opens, and re-checked whenever the table's partition spec changes under us. Violation fails closed with
`iceberg.destination.partition_not_in_key`, naming the spec field and the fix. An unpartitioned table is allowed, with
a startup warning `iceberg.destination.global_equality_deletes`: its deletes apply to every data file, which is
correct and gets slower as data grows.

**Read cost.** Every upsert commit adds delete files that readers must apply, and unpartitioned equality deletes are
global. The writer keeps each delete file partition-local and small; compaction turns them back into data files (D4).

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
| `table.expectedUUID` empty without `table.allowUnpinned` | `iceberg.config.table_unpinned` |
| `table.expectedUUID` set and different | `iceberg.destination.table_replaced` |
| Snapshots carrying our `conduit.writer-id` exist but are not ancestors of the head (branch rolled back) | `iceberg.destination.lineage_lost` |
| Metadata files newer than the catalog's pointer exist under the table location (catalog restored) | `iceberg.destination.lineage_lost` |
| Cannot evaluate either lineage check (no list permission, no snapshot history) | `iceberg.destination.lineage_unverifiable`, unless `lineage.allowUnverified: true` |
| Format version 1 in `upsert` mode | `iceberg.destination.format_version` |
| `upsert` with partition source columns outside the key | `iceberg.destination.partition_not_in_key` |
| `key.columns` not resolvable, or a floating-point column | `iceberg.config.key_columns` |
| `metadata.columns: true`, table lacks the `_conduit_*` columns, `createTable` false | `iceberg.config.metadata_columns` |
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
or a lookup that found the batch's `conduit.commit-id`. This is invariant 1 enforced at one place.

**Duplicates, stated plainly.** `append` mode is **at-least-once with duplicates**: after a crash between commit and
ack, the batch is redelivered and its rows are written again. The window is one batch. Within one run, when a
redelivered batch has the same records as one this run already committed, row 0 of the commit table finds the marker
and acks without writing. After a restart the nonce differs, so the batch is written again; batch boundaries also
depend on timing. The marker is best effort and never a cross-restart guarantee.

**Readers can dedupe.** With `metadata.columns: true` (the default), every row carries:

| Column | Type | Meaning |
| --- | --- | --- |
| `_conduit_op` | string | `create`, `update`, `delete`, `snapshot` |
| `_conduit_position` | binary | the record's position, opaque, unique per source record: **the dedupe key** |
| `_conduit_commit_id` | string | the `conduit.commit-id` of the snapshot that holds the row |
| `_conduit_written_at` | timestamp (micros, UTC) | when the batch was written |

A reader that wants each source record once takes one row per `_conduit_position`, preferring the earliest
`_conduit_written_at`. A reader that wants latest-per-key in an `append` table orders by the source's own ordering
(for example a commit timestamp in the payload); positions are opaque and the connector does not claim an order from
them. For an exact latest-per-key table use `upsert`.

| Mode | Crash after commit, before ack | Late-landing request | Gateway-replayed commit |
| --- | --- | --- | --- |
| `append` | batch redelivered: rows twice (dedupe on `_conduit_position`); no duplicate only within a run when the batch repeats exactly (row 0) | batch redelivered: rows twice | one snapshot: lookup finds the id, ack, files untouched |
| `upsert` | redelivered batch re-applies the same final state per key: converges, history shows two commits | same | same as append |

At-least-once is the floor (invariant 3). Whether it satisfies the October rule's wording ("a gap that can ... duplicate
a record is fixed, failed closed, or the release is blocked") is DeVaris's decision (D5), not mine: the duplicate
window above is neither fixed nor failed closed, and `append` stays a documented at-least-once log until D5 says
otherwise. The recommendation for CDC pipelines is `upsert`, where the duplicate converges.

**A cross-restart watermark is not offered.** Storing the last committed Conduit position in the snapshot summary
and skipping redelivered records up to it is unsafe: positions are opaque and ordering is the source's business, so a
watermark that is never seen again would drop every later record (invariant 3). Not a beta feature.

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
| Crash after commit, before ack | records redelivered; duplicates in `append`, convergence in `upsert` | duplicate `_conduit_position` values in `append` tables |
| Catalog 409 (lost race, or a replay of a commit that landed) | lookup first: found means ack and no file is touched; absent means rebuild with the same files up to the limit, then nack; no file is deleted | `iceberg_commits_total{result}` |
| Catalog 5xx or timeout | lookup, then ack, or nack with `commit_state_unknown`; never a guess | `iceberg_commits_total{result}` |
| Object-store write fails | nack; files from a failed write are left for the orphan job (only a first-attempt rejection deletes) | `iceberg.destination.write_files` |
| Disk full (local Parquet spool, if one is used) | the connector writes straight to the table's file IO; no local spool | n/a |
| Malformed record | prefix acked, record nacked | `iceberg.destination.schema_*`, `.key` |
| Unpartitioned `upsert` growth | slow reads, not wrong ones | startup warning; table's delete-file count |
| Compaction commit races ours | validator conflict; lookup, then rebuild with the same files | `iceberg_commits_total{result="conflict"}` |
| Two Conduit pipelines on one table and partition | CAS contention; livelock in the worst case, never a wrong ack | `iceberg_commits_total{result="conflict"}` rising; test E-CONTENTION |

## External-state catalogue

What can happen to the system behind the connector while Conduit is not looking. Each case names its test, in
`test/externalstate` of `conduit-connector-iceberg` (the layout of `conduit-connector-postgres`
`test/externalstate`). A case that is not fixed yet stays in the suite as an expected failure (XFAIL); the runner
fails when an XFAIL case starts passing.

| # | Case | Required behaviour | Test |
| --- | --- | --- | --- |
| 1 | Table dropped between runs | `iceberg.destination.table_missing`, pipeline stops; recreated only with `createTable: true` | `TestExternalState_TableDroppedBetweenRuns` |
| 2 | Table dropped mid-run | next commit fails (404 or `AssertTableUUID`); nack; no ack | `TestExternalState_TableDroppedMidRun` |
| 3 | Table dropped and recreated (new UUID), mid-run or across a restart | `Commit` always asserts the table UUID (`transaction.go:2776`), so mid-run the commit is refused and nacked. Across a restart, `table.expectedUUID` is **required** (`iceberg.config.table_unpinned` without it, unless the loud opt-in `table.allowUnpinned`), and a mismatch at Open is `table_replaced`. A pipeline that was started with the opt-in and never pinned is the operator's explicit choice, and each Open logs the UUID it found | `TestExternalState_TableRecreatedMidRun`, `TestExternalState_TableRecreatedAfterRestart`, `TestConfig_UnpinnedTableRefused` |
| 4 | Metadata file deleted or corrupted | load fails; coded error; stops | `TestExternalState_MetadataFileMissing` |
| 5 | Schema changed externally mid-run (column dropped, renamed, type changed) | schema requirement fails the commit; connector reloads, revalidates the batch against the new schema, then writes or refuses by policy | `TestExternalState_SchemaChangedMidRun` |
| 6 | Partition spec evolved mid-run | requirement fails; files rewritten under the new spec; `upsert` re-checks the partition rule and fails closed if it no longer holds | `TestExternalState_PartitionSpecEvolvedMidRun` |
| 7 | Concurrent writer appends to the same partition | CAS conflict; library retries; under `serializable` an equality delete conflicts and the transaction is rebuilt; bounded; no wrong ack | `TestExternalState_ConcurrentWriter` |
| 8 | Concurrent compaction rewrites data files | validator conflict; rebuild reusing our files; commit lands or nacks | `TestExternalState_ConcurrentCompaction` |
| 9 | Commit response lost (server applied it, client saw 5xx or timeout) | lookup finds our marker triple; ack; no duplicate rows; no file touched | `TestExternalState_CommitAppliedResponseLost` |
| 10 | Gateway replays the commit after it landed, then the replay gets a 409 | the library refreshes, finds our own snapshot among the concurrent ones and fails validation as `ErrConflictingDataFiles` (upsert) or `ErrDuplicateDataFiles` (append). The connector looks the id up, finds it, acks, and **deletes nothing and rebuilds nothing**. The assertion is that every data and delete file of the committed snapshot still exists and is referenced, and the row count is exact. Both modes, both error shapes | `TestExternalState_GatewayReplayedCommit409_Append`, `TestExternalState_GatewayReplayedCommit409_Upsert` |
| 11 | Commit applied after the lookup (late landing) | batch redelivered; `append` duplicates, `upsert` converges; no loss | `TestExternalState_LateLandingCommit` |
| 12 | Catalog unreachable, half-open connection | context deadline; unknown; lookup fails; `iceberg.destination.commit_state_unknown`; nack | `TestExternalState_CatalogHalfOpen` |
| 13 | Credentials revoked or vended credentials expired mid-run | write or commit error; nack; credentials refreshed where the catalog vends them; stops with a coded error otherwise | `TestExternalState_CredentialsRevoked` |
| 14 | Our uncommitted data files deleted by an orphan-file job before the commit | the connector verifies that each staged file exists before every `Commit` send (a `HEAD` per file; the library's own check is **UNVERIFIED**) and rebuilds from the records if one is gone, never committing a snapshot with a missing file | `TestExternalState_StagedFilesRemoved` |
| 15 | Snapshot holding our commit expired before the lookup | lookup says not found; nack; duplicate possible, loss not | `TestExternalState_SnapshotExpiredBeforeLookup` |
| 16 | Branch moved back to an earlier snapshot, or the catalog restored, **in the same process** | the connector remembers its last committed snapshot id and checks it is still an ancestor of the head before every commit; if not, `iceberg.destination.lineage_lost`, stop | `TestExternalState_BranchRolledBackMidRun` |
| 17 | Same restore or rollback, **across a restart** | **Fail-closed interim at Open, with an explicit exit; the residual needs a written decision.** (a) If snapshots carrying our `conduit.writer-id` exist in the snapshot list or `snapshot-log` but are not ancestors of the head, the branch was rolled back: `lineage_lost`. (b) If metadata files newer than the catalog's pointer exist under the table's `metadata/` location, the catalog was restored from an older state: `lineage_lost`. If neither can be evaluated: `lineage_unverifiable`. **Exits:** after an intended rollback or restore the operator sets `lineage.acceptRolledBackTo: <snapshot id>` (the head they are rolling back to), which is checked, logged at `warn`, and silences (a) and (b) for exactly that snapshot id and nothing else. `lineage.allowUnverified` is only for `lineage_unverifiable`, never for `lineage_lost`. Not detected: a restore that also removed the newer metadata files and the snapshots. Acked records in that window are lost without a trace and are not redelivered; D6 puts that residual to DeVaris. Feasibility of (b): `iceberg-go`'s FileIO has no list call, so it needs the object-store client and the list permission: **UNVERIFIED**, and if it cannot be built, (a) alone ships and D6 says so | `TestExternalState_CatalogRestoredAcrossRestart_RolledBackSnapshots` (a), `..._MetadataNewerThanPointer` (b), `..._Unverifiable`, `TestConfig_AcceptRolledBackTo_ExitsLineageLost`, `TestConfig_AcceptRolledBackTo_WrongSnapshotStillRefused`, `..._ResidualUndetected` (XFAIL) |
| 18 | Branch or tag `main` replaced by a tag, or configured branch deleted | requirement fails; coded error `iceberg.destination.branch`; stops | `TestExternalState_BranchDeleted` |
| 19 | Table format upgraded (v2 to v3) or downgraded externally | upgrade is fine; a table that now prohibits equality deletes (v4) fails `upsert` at the next Open with `iceberg.destination.format_version` | `TestExternalState_FormatVersionChanged` |
| 20 | Pooler or proxy between connector and REST catalog replays a stale `GET` | commit's requirements fail; refresh; no ack on stale state | `TestExternalState_StaleCatalogRead` |
| 21 | Two pipelines write one table, with identical position bytes and different payloads (two Postgres databases at the same LSN, two Kafka topics at the same partition and offset); also two connectors sharing one `writer.id` | each batch is written; neither is acked as "already committed" because of the other's snapshot. The marker triple differs by writer identity, by nonce, and by content hash. Row counts and contents are exact for both writers, in both modes, including after a replayed commit and a 409 | `TestExternalState_TwoWritersSamePositionsOneTable`, `TestExternalState_TwoWritersSameWriterIDSamePositions` |

Cases 2, 5 to 13, 16, 17, 20 and 21 need a fault-injecting proxy in front of the REST catalog (a small in-repo Go proxy;
no new dependency). Cases that need Glue (12 and 13 against Glue, plus the `VersionId` race) run on a schedule against
a real AWS account because Glue has no emulator in the open-source LocalStack tier (**UNVERIFIED**; the claim is
from memory, not from the LocalStack documentation).

## Upgrade and rollback

Nothing to migrate: the connector has no state of its own. Table state lives in Iceberg.

- A new connector version must read tables the previous one wrote. The summary property names
  (`conduit.commit-id`, `conduit.writer-id`, `conduit.run-nonce`, `conduit.mode`) are a public contract from the first beta:
  renaming one is a breaking change that needs a migration note.
- Settings follow the deprecation rule in `CLAUDE.md` (announce, warn, remove, two minors).
- **Rollback of the connector** is safe at any point: stop, install the previous version. Tables stay valid Iceberg.
- **Rollback of a data mistake** is the table owner's `ROLLBACK TO SNAPSHOT` or `expire`; `iceberg-go` exposes
  `Transaction.RollbackToSnapshot` (`transaction.go:563`). The connector never rolls back its own commits.
- Changing `mode` on an existing table is refused when the table holds equality deletes written by the other
  mode's history, not silently reinterpreted (`iceberg.destination.mode_changed`; the summary property
  `conduit.mode` is what it checks).
- iceberg-go minor bumps are Tier 1 when they touch `table`, `catalog/rest` or `catalog/glue`, because the commit
  decision table above depends on them, and the decision-table tests (`TestCommitDecision_*`) run against every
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
  key extraction round-trips, the commit decision table (`TestCommitDecision_*`): every row, with errors wrapped in
  every combination that `iceberg-go` v0.8.0 produces (`ErrConflictingDataFiles` inside `ErrTransactionUnusable`,
  `ErrDuplicateDataFiles` inside `ErrTransactionUnusable`, `ErrCommitFailed` alone, `ErrCommitStateUnknown`), asserting
  that no combination reaches a file deletion without a lookup returning _absent_. Key-change property: for any
  sequence of create, update (with and without key changes) and delete, the folded table equals the model.
  Avro-to-Iceberg mapping against the lossless rules.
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
- **Concurrent writers:** `TestExternalState_TwoWritersSamePositionsOneTable` (same positions, different payloads, one
  table, both modes; asserts both writers' rows are present and no ack came from the other's snapshot) and
  `TestExternalState_TwoWritersSameWriterIDSamePositions`. A mutant that drops the writer-id, the nonce or the content
  hash from the match must fail one of them.
- **Guard mutation gate:** `// guard: <name> tests=<regexp>` on: ack-after-commit, marker-scoped-to-writer, lookup-before-any-delete,
  lookup-before-retry, delete-only-on-first-attempt-rejection, old-key-delete-on-key-change,
  update-without-before-refused, partition-not-in-key, fold-last-wins, lineage checks, table-pin-required,
  staged-file existence check, key-must-be-complete. The mutant that removes each must be killed.
- **Source premise test:** an update that changes the primary key, from a real Postgres under `REPLICA IDENTITY
  DEFAULT` and `FULL`, through Conduit into an `upsert` table: the output is cited in PR I3 (it is the check that
  the `buildRecordBefore` reading above is true).
- **Upgrade:** write a table with version N, upgrade to N+1, resume, read back.
- **Benchmarks:** benchi config committed; throughput and commit latency at a fixed batch shape. The sdk batch
  defaults above are set from it.
- **Dependency gate:** `govulncheck` clean; `go mod why -m github.com/hamba/avro/v2` empty.

## Risk tier per PR

| PR | Scope | Tier | Why |
| --- | --- | --- | --- |
| I1 | Scaffold, config, REST and Glue clients, Open-time checks (table pin, lineage), `createTable`, test harness and fault proxy | Tier 2 | No record flow; all fail-closed checks live here and are tested |
| I2 | `append` write path, commit and ack, the writer-scoped `conduit.commit-id` marker and lookup, the decision table, orphan handling, `_conduit_*` columns, kill test | **Tier 1** | Ack logic and commit protocol (invariant 1) |
| I3 | `upsert`: fold, key extraction, key-change deletes, `upsert.beforeMissing`, equality-delete row delta, partition rule, Postgres key-change test | **Tier 1** | Record flow and what the table contains (invariants 3, 4, 6) |
| I4 | Schema policy and evolution, type mapping | **Tier 1** | Invariant 6 on data written |
| I5 | External-state suite remainder, Nessie and Glue lanes, guard marks, chaos | Tier 2 | Tests and CI; the Tier 1 PRs ship the tests for their own behaviour |
| I6 | Acceptance v2, registry entry (`beta`), benchi, docs, `llms.txt`, runbooks, example pipeline | Tier 2 | Docs and certification |

Tier 1 PRs need human sign-off with fresh context, a failure-mode analysis and a verdict at the head SHA, per
`CLAUDE.md`. The `conduit-connector-iceberg` repository gets the same CODEOWNERS Tier 1 paths and the `tier1-review`
status before I2 merges.

## Open decisions for DeVaris

| # | Decision | Recommendation |
| --- | --- | --- |
| D1 | **Depend on iceberg-go at the v0.8.0 tag**, a pre-1.0 module released six days before the first draft, with two minors in eight weeks, and a commit path that already differs between the tag and `main`. | Yes, pinned to the tag, with the decision-table tests run on every bump. The alternatives (own metadata writer, JVM sidecar) cost more and fail more. Mark the connector `beta` until iceberg-go reaches 1.0 or has three releases without a commit-path change. |
| D2 | **Standalone with explicit credentials only**, or built in with the ambient-credentials operator policy. | Standalone, explicit only. The policy covers built-ins only (#3043 is open for standalone), and the engine binary stays small. Revisit ambient for standalone after #3043. |
| D3 | **Cloud accounts for CI.** Glue needs a real AWS account on schedule; Nessie needs only a container. Needs a budget cap and repository secrets (same decision as the v0.23 plan's item 3). | Approve one AWS account with a cap; run Glue on a schedule and on same-repo PRs. |
| D4 | **Compaction.** Ship none in the beta, or an opt-in `maintenance.*` that runs `RewriteDataFiles` and `ExpireSnapshots` from the connector. | None in the beta. Document external compaction (Spark, Trino, the catalog's optimizer). A maintenance loop competes for the same CAS and ties a data-path component to a schedule; decide it for GA from beta feedback. |
| D5 | **Duplicates in `append` after a crash** (one batch window) count as the at-least-once floor, not as the October rule's duplicate gap. And no cross-restart watermark. | Confirm yes. Point CDC users at `upsert`. If you read the rule the other way, `append` cannot ship and the connector offers `upsert` only. |
| D6 | **Residual of case 17**: a catalog restore or branch rollback across a restart that the Open-time checks cannot see (the restore also removed the newer metadata files and snapshots). Acked records are lost silently. | The Open-time checks (a) and (b), the explicit `lineage.acceptRolledBackTo` exit and the required table pin are the fail-closed interim and ship with I1. For the residual, accept in writing on I5's PR, or block GA on durable connector state (a persisted last-snapshot id with its own design). Recommendation: accept for beta, block GA. |
| D7 | **Key-changing updates need the old key, and the Postgres source drops it under default replica identity** (`handler.go:840-862`). Options: refuse updates without a key-bearing `Before` (the default here), require `REPLICA IDENTITY FULL` on source tables, or change the Postgres source to carry the old key (Tier 1 in that repository, with the Avro nullability problem of postgres#379). | Keep `refuse` as the default and document `REPLICA IDENTITY FULL`. Open a separate design for the source to emit the old key. Do not ship `assumeKeyUnchanged` as a recommendation. |
| D8 | **Order of work.** Iceberg depends on the family's Avro-to-Arrow converter (O2 in the object-storage doc). | Build the converter once, in the family core, and land it first. If the family doc is not approved, add the converter to this estimate (see below). |
| D9 | **`table.expectedUUID` required.** It makes every pipeline config carry a UUID and a create-then-pin step. | Required, with the `table.allowUnpinned` opt-in. Without a pin a replaced table is not detectable after a restart, and the October rule says fail closed at a replaced resource. |

## Effort estimate

Agent-days. Model: **build days** plus review rounds, **4 per Tier 1 PR and 2 per Tier 2 PR, 0.5 to 2 hours per
round**, one agent-day = 8 hours. Review days are therefore 0.25 to 1.00 for Tier 1 and 0.13 to 0.50 for Tier 2.
Build days are the reviewer's re-derivation of the first draft's numbers (20 against 29), adopted here. The unknowns
that could move them are listed after the table instead of being folded in.

| PR | Tier | Build (d) | Review rounds | Review (d) | Total (d) |
| --- | --- | --- | --- | --- | --- |
| I1 scaffold, catalogs, Open checks (pin, lineage), harness | 2 | 3 | 2 | 0.13-0.50 | 3.13-3.50 |
| I2 append write path, commit marker and lookup, decision table, kill test | 1 | 4 | 4 | 0.25-1.00 | 4.25-5.00 |
| I3 upsert, including the key-change fix | 1 | 3.5 | 4 | 0.25-1.00 | 3.75-4.50 |
| I4 schema policy and evolution | 1 | 3 | 4 | 0.25-1.00 | 3.25-4.00 |
| I5 external-state suite, Nessie and Glue lanes | 2 | 4 | 2 | 0.13-0.50 | 4.13-4.50 |
| I6 acceptance, registry, benchi, docs, runbooks | 2 | 2.5 | 2 | 0.13-0.50 | 2.63-3.00 |
| **Total** | | **20** | 18 | **1.13-4.50** | **21.1-24.5** |

Not in the number:

- **The Avro-to-Arrow converter and Parquet type map**, charged to the object-storage family document (its PR O2). If
  that document is not approved and this one is, this connector carries it: about 3 build days plus one Tier 1 review.
- **Real-cloud CI cost and account setup** (D3), and wall-clock time waiting for DeVaris's Tier 1 sign-offs.
- **iceberg-go surprises.** The named spikes (staged-schema writes, the Nessie signing interop, listing metadata files
  for case 17(b), the meaning of the checked ancestry helpers) are where the build days are least certain. A spike that
  fails changes the design in the PR that finds it, not the estimate.
- **Source change for old keys** (D7): a separate design and a Tier 1 PR in `conduit-connector-postgres`, not estimated.
- **In-connector compaction** (D4) and **GA** (the `postgres-iceberg` template, OpenLineage): later.

These are agent-days, not the engineer-weeks in `docs/catalog-inventory.md`; the two are not comparable.

Shape: I1 and I2 give a working `append` pipeline in roughly 8 agent-days; `upsert` and schema policy follow; the item
is "beta" when I1 to I6 are merged and the chaos and external-state suites are green on `main`. The v0.23 catalog plan
expects this item to slip to v0.24; this estimate does not contradict that.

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
- `apache/iceberg-go` v0.8.0 (`31c1c25`); Iceberg spec `format/spec.md` and `rest-catalog-open-api.yaml` (2026-12-03);
  `conduitio-labs/conduit-connector-s3-iceberg` README; Nessie `site/docs/guides/iceberg-rest.md`
