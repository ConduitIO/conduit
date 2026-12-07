# Object-storage family: GCS and Azure Blob destinations with typed Parquet

## Summary

Two new standalone destination connectors, `conduit-connector-gcs` and `conduit-connector-azure-blob`, join the
S3 destination as members of one object-storage family. They share one core, extracted from
`ConduitIO/conduit-connector-s3`: the formats, the partitioners, the object-naming scheme, and (most important)
the batch-to-object write loop that decides how many records a `Write` may report as stored. A backend contributes
only what differs: the client, authentication, the "create this object only if it does not exist" call, and error
classification.

Five decisions:

1. **A Go module, `conduit-objectstore`, holds the core.** Shared by three connectors, so the interface at its
   seam (`Store`) has three real implementations.
2. **The commit point is one conditional create per object, and it differs by store.** S3: one `PutObject` with
   `If-None-Match: *`. GCS: the `Writer.Close()` that finalizes the (possibly multi-chunk, resumable) upload, with
   `DoesNotExist`. Azure: one `Put Blob` with `If-None-Match: *`, **not** the library's default. `gocloud.dev`'s Azure
   writer always streams in 8 MiB blocks, so any object above 8 MiB commits with `Put Block List`; the Azure `Store`
   therefore uses the native `azblob` SDK and a hard object-size bound under the 256 MiB single-request limit, so the
   block-list path is never used. `Write` returns, and the engine acks, after every object of the batch is stored. No
   private buffer behind the engine.
3. **Typed Parquet through `arrow-go`'s `pqarrow`**, replacing `xitongsys/parquet-go` for new layouts. Columns come
   from the record's attached schema, never from inference. The existing `opencdc` layout stays the S3 default.
4. **Idempotent create.** When the conditional create reports "already exists", the connector compares the stored
   object's size and a checksum **the service computed** with its own bytes. Identical: its earlier attempt, whose
   response was lost, did succeed, so the batch is stored and acked, with no duplicate object. Different, or no
   service-computed checksum available: `key_exists`, nack (a duplicate is the safe side).
5. **Fail closed on the store's state.** At Open the connector refuses a bucket or container it cannot show is
   protected against deletion (versioning, soft delete, retention or lock), refuses hierarchical-namespace accounts and
   buckets, and requires a **store pin**: a pin object, created once by conditional create, whose content and object
   identity the operator writes into the config. A recreated bucket or container, and a copy-based restore, fail Open.
   Every unsafe path is a loudly named opt-in.

Roadmap item: v0.23, "Catalog: GCS and Azure Blob with Parquet, as object-storage family members alongside S3".
Risk tier of this document: Tier 2 (docs only). Per-PR tiers are in _Risk tier per PR_.

## Problem

`conduit-connector-s3` is the only object-storage destination. GCS and Azure Blob have only labs **sources**
(`conduitio-labs/conduit-connector-google-cloudstorage`, `conduitio-labs/conduit-connector-azure-storage`;
`docs/catalog-inventory.md`). The v0.23 catalog plan (`20261203-v023-catalog-plan.md`) calls both "new builds that can
borrow client and auth code" and asks for a family core first.

Three things make "copy S3 and swap the SDK" the wrong plan:

- **The S3 destination's hardest code is not S3-specific.** The loop in `destination/destination.go`
  (`writePartitioned`) that groups a batch by directory, writes one object per group, and returns the index of the
  first record not stored, is the ack logic of the connector (invariant 1). Three copies of it will drift. The
  October postmortem rules are explicit about guards nobody tests.
- **Parquet is a weak spot.** The S3 destination writes fixed string columns (`operation`, `position`, `payload`,
  `key`, `metadata`; `destination/format/parquet.go`), with a `// TODO save schema type`, builds the whole file in
  memory, and uses `github.com/xitongsys/parquet-go` v1.6.2, last pushed 2026-05-08 with 119 open issues
  (GitHub API, 2026-12-03). Typed Parquet is open as s3#1034. A Parquet lake is only useful if its columns are the
  source's columns.
- **The stores differ where it matters for safety.** Naming rules, conditional-write behaviour, large-upload commit
  and credential models are not the same, and a standalone connector cannot use the ambient-credentials policy
  built for built-ins.

## Constraints

- **Invariants 1, 3, 4, 6, 7.** Invariants 2 and 5: the destination keeps no position or state.
- **October rules:** no documented limitation for loss or exposure; fail closed where continuing is unsafe; a
  catalogue of external-state failures with a named test each; `// guard: <name> tests=<regexp>` on data-path guards.
- **"Never mark a connector supported without acceptance tests passing in CI."** Both connectors ship as `beta`
  until acceptance v2, the chaos suite and the conformance suite are green in CI. Emulators prove the protocol;
  they do not prove the real service (see D3).
- **Standalone, explicit credentials.** The ambient-credentials policy covers built-in connectors only
  (`20261012-builtin-connector-ambient-credentials.md`, Summary; standalone is #3043). A standalone connector has no
  engine-supplied dial guard either (`20261022-dial-guard-through-context-dialer.md`). So the beta accepts explicit
  credentials only and refuses to fall back to a cloud identity found in the process environment (D2). This also
  removes a class of exposure: a pipeline author acting as the Conduit host.
- **The engine owns batching in arch-v2** (`20261103-archv2-destination-batch-timing.md`). One `Write` is the unit
  of durability. A connector cannot hold records across `Write` calls without acking them early.
- **Existing S3 behaviour is a contract.** `builtin:s3` object keys and bytes for `json`, `bytearray` and
  `parquet` (opencdc layout) must not change when S3 adopts the core. Golden tests pin them first.
- **No new Avro library.** `arrow-go`'s `arrow/avro` imports `twmb/avro` at v18.9.0 (`arrow/avro/schema.go:31`), but its
  `go.mod` still lists `hamba/avro/v2` v2.31.0 (line 36). Reachability is **UNVERIFIED**; the PR that adds
  `arrow-go` runs `go mod why -m github.com/hamba/avro/v2` and `govulncheck`, and fails if hamba is reachable. The
  Avro-to-Arrow converter is written against `conduit-commons/schema/avro` (already on `iskorotkov/avro`) and does not
  import `arrow/avro`.

## Context: what exists, verified

### The S3 destination (`ConduitIO/conduit-connector-s3`, `main` at `be25592`, `v0.11.2-10`)

| Piece | Where | Reusable as is |
| --- | --- | --- |
| Write loop: validate each record, group by directory in first-appearance order, one object per group, return first unstored index | `destination/destination.go` `Write`, `writePartitioned` | yes, with a fix (below) |
| Per-object write, unique key `<UnixNano>-<writerid>-<counter>.<ext>`, conditional create, error codes `s3.destination.key_exists`, `.conditional_conflict`, `.conditional_writes_unsupported` | `destination/writer/s3.go:283-345` | the naming and the error taxonomy; the call is S3 |
| Formats `json`, `bytearray`, `parquet`; gzip; `Encoder.Check` before writing | `destination/format/` | yes (depends only on `opencdc` and `logsafe`) |
| Partitioners `default`, `field`, `time`, `hourly`, `daily`; Joda `path.format` subset; Hive `Escape` | `destination/partitioner/` | yes (same imports) |
| Config redaction, endpoint warnings, host dialer, ambient credentials | `config/` | the redaction and endpoint rules; the AWS parts no |
| SIGKILL chaos test | `test/chaos/sigkill_test.go` | the harness idea |

What it does not have: acceptance v2 (no `AcceptanceTest` in the repository), typed Parquet (s3#1034), deterministic
names (s3#621).

One fact about the write loop matters for the core. `writePartitioned` returns `g.first`, the first record of the
failed group, on failure (`destination.go`, the loop over `groups`). That is correct and conservative: groups are
written in order of first appearance, so everything before `g.first` is stored. It is also **not the largest safe
count** once a group can span several objects (see _Rollover_): the exact rule, which the core states and tests, is

> `n = min { index(r) : r is in the batch and not durably stored }`

and everything before `n` is stored. For S3 today (one object per group) the two coincide only when no later group
has a record before the failed group's first unstored record; the conservative `g.first` is always `<= n`, so it never
acks too much. The core replaces it with the exact `n` and proves, by property test, that the stored set contains
`[0, n)` for every failure point.

### The libraries, verified at the sources

All fetched 2026-12-03.

| Premise | Evidence |
| --- | --- |
| `gocloud.dev/blob` has `WriterOptions.IfNotExist`, and the S3, GCS and Azure drivers implement it. A conflict is `gcerrors.PreconditionFailed`. | `blob/blob.go:1649-1654`; `s3blob/s3blob.go:864` (`IfNoneMatch: "*"`); `gcsblob/gcsblob.go:977` (`storage.Conditions{DoesNotExist: true}`); `azureblob/azureblob.go:1155` (`IfNoneMatch: azcore.ETagAny`). `iceberg-go` pins `gocloud.dev v0.49.0` |
| The Azure driver maps `BlobAlreadyExists` and `ConditionNotMet` to `FailedPrecondition`, and says why: "the documented error code is a variation of 'ConditionNotMet', but 'BlobAlreadyExists' has also been observed" | `azureblob/azureblob.go:876-880`. This is the one statement in hand that the real service, not an emulator, answers with `BlobAlreadyExists`. |
| GCS: `Conditions.DoesNotExist` means the object must not exist | `google-cloud-go/storage/storage.go:2271-2284` (`cloud.google.com/go/storage` v1.71.1, `internal/version.go:20`) |
| GCS: a non-appendable object is finalized "when `Writer.Close` returns without error"; a failed upload is not an object | `storage/writer.go:176-183`; GCS docs: "the object is not finalized in Cloud Storage until you call `Writer.Close()` and receive a success response" (`cloud.google.com/storage/docs/resumable-uploads`) |
| GCS: a write with `DoesNotExist` is classified idempotent, so the client retries it | `storage/writer.go:489` (`isIdempotent := ... conds.DoesNotExist`) |
| GCS: a failed precondition is HTTP 412 | `cloud.google.com/storage/docs/request-preconditions` |
| GCS: a resumable-upload session URI expires after one week | GCS resumable-uploads docs |
| GCS object names: 1-1024 bytes UTF-8 (flat namespace), no CR or LF, not `.` or `..`, must not start with `.well-known/acme-challenge/` | `cloud.google.com/storage/docs/objects` |
| **The `gocloud.dev` Azure writer always calls `UploadStream`** with an 8 MiB default block size (`blob/azureblob/azureblob.go:152,1114,1218`, `master`; v0.49.0 is the latest tag), so an object above 8 MiB is `StageBlock` + `CommitBlockList` and is committed by `Put Block List`. The conditional (`IfNoneMatch: *`) is on the commit, so it is still atomic, but the commit is not a `Put Blob`. | `azureblob.go:1142-1159` (the condition), as cited by the review of this document |
| Azure native SDK: `blockblob.Client.Upload` is the single-request `Put Blob`, with `AccessConditions` (`IfNoneMatch`) and `TransactionalContentMD5` plumbed to the request | `azblob/blockblob/client.go:161`, `models.go:57-72` (`master`) |
| Azure `Put Blob`: the `Content-MD5` request header is checked by the service against the arriving bytes and a mismatch is a 400. Whether the service **stores** that value as the blob's MD5 property is **UNVERIFIED** (the page does not say) | `learn.microsoft.com/rest/api/storageservices/put-blob` |
| Azure `Get Account Information` returns `x-ms-is-hns-enabled` (version 2019-07-07 and later); the Go SDK exposes it as `IsHierarchicalNamespaceEnabled` (**UNVERIFIED** in the SDK: the symbol was searched, not found in `service/responses.go`) | `learn.microsoft.com/rest/api/storageservices/get-account-information` |
| GCS `BucketAttrs` has `VersioningEnabled`, `RetentionPolicy`, `SoftDeletePolicy` and `HierarchicalNamespace` | `google-cloud-go/storage/bucket.go:461,483,550,557` |
| Azure: one `Put Blob` up to 256 MiB; larger uploads are `StageBlock` then `CommitBlockList`, up to 50,000 blocks of 4000 MiB; the access condition is plumbed to both the single-shot and the commit call | `azblob/blockblob/constants.go:14-21`; `blockblob/models.go:73,158,355` |
| Azure blob names: up to 1,024 characters, at most 254 path segments (63 with a hierarchical namespace), "no path segments should end with a dot" | `learn.microsoft.com/rest/api/storageservices/naming-and-referencing-containers--blobs--and-metadata` |
| Azurite 3.38.0 answers `If-None-Match: *` on an existing blob with `BlobAlreadyExists` (409) | `Azurite/src/blob/conditions/BlobCreateConditionsAndLeaseSync.ts:24`; `WriteConditionalHeadersValidator.ts:123-128` |
| `fake-gcs-server` implements `ifGenerationMatch` (including generation 0 as "not there") and applies it when the upload is finalized | `fakestorage/preconditions.go:22-45`; `fakestorage/upload.go:109` |
| `arrow-go` v18.9.0 `pqarrow`: `NewFileWriter`, buffered row groups, Snappy, Gzip, Zstd, LZ4, Brotli, per-column compression, statistics | `parquet/pqarrow/file_writer.go:142,219,309`; `parquet/compress/compress.go:48-70`; `parquet/writer_properties.go:225,369,420` |

Not verified, and treated as such: the behaviour of the **real** Azure and GCS services under every case below
(there are no cloud accounts in this session); Azure's `If-None-Match: *` against a hierarchical-namespace
account; Azurite's behaviour with a hierarchical namespace (it is not claimed to emulate one); and the exact
permissions a SAS token or service account needs for a conditional create (D3 resolves it by running the suite
against real accounts).

## Decision

### The core module

`ConduitIO/conduit-objectstore`, a library with no connector in it:

```text
objectstore/
  store/        Store interface, PutIfAbsent contract, error taxonomy
  gocloudstore/ Store for GCS over gocloud.dev/blob (gcsblob)
  azurestore/   Store for Azure over the native azblob SDK
  writer/       batch -> groups -> objects -> stored count (the ack logic)
  format/       json, bytearray, parquet (opencdc layout), parquet (typed layout)
  partitioner/  default, field, time, hourly, daily (from S3)
  keys/         object naming, per-store key rules
  schemamap/    Avro schema -> Arrow schema, shared with the Iceberg connector
  conformance/  one suite every Store must pass against its emulator
```

```go
// Store is what a backend implements. PutIfAbsent creates the object atomically or not at all.
type Store interface {
    // PutIfAbsent stores body under key if no object exists there.
    // Created:          this call created the object.
    // AlreadyIdentical: an object exists whose size and service-computed checksum equal body's.
    // ErrKeyExists:     an object exists with different content, or whose checksum cannot be compared.
    PutIfAbsent(ctx context.Context, key string, body []byte, o Options) (Outcome, error)
    MaxObjectBytes() int64 // hard bound; the writer re-splits above it
    Rules() KeyRules       // max length, max segments, forbidden suffixes and prefixes
    Protection(ctx context.Context) (ProtectionState, error) // for the Open-time checks
}
```

Three implementations from day one: S3 (native AWS SDK, as today), GCS (over `gocloud.dev/blob`, which owns the
conditional-write plumbing verified above) and Azure (native `azblob`, see below). The client is built by us so that
credentials, endpoint rules and timeouts stay under our control (D1).

The S3 connector keeps its own SDK use. The first PRs create the core by lifting code from S3; S3 adopts the core in
a later, separate Tier 1 PR behind golden tests, so GCS and Azure are not blocked on a change to a built-in
connector.

### Commit point and ack

`Write(records)`:

1. `Encoder.Check` each record in batch order; the first refused record bounds the batch (`limit`).
2. Group records `[0, limit)` by `(directory, schema fingerprint)`, in first-appearance order.
3. Split each group into objects at the rollover bounds (below).
4. For each object, encode, **check the encoded size against `MaxObjectBytes()`**, and call `PutIfAbsent`.
   Sequential, in first-appearance order.
5. Return `n = min { index(r) : r not durably stored }`, with the refusal error if any.

```go
// Invariant 1: report as stored only records whose object PutIfAbsent confirmed (Created or AlreadyIdentical).
// guard: stored-count-is-min-unstored-index tests=TestWriterProperty_StoredPrefix
// guard: encoded-size-bound-before-put tests=TestWriter_EncodedOverBoundIsResplit
```

**Hard size bound.** The rollover estimate (below) is uncompressed and checked per row group, so the encoded object
can overshoot it. After encoding, an object larger than `MaxObjectBytes()` is not sent: the writer splits that
object's records in half and encodes again, recursively, until each piece fits. A single record that does not fit on
its own fails with `<family>.destination.record_too_large`. This is the guarantee that the Azure path stays a single
`Put Blob`, and it holds for every store.

**Commit on each store.**

| Store | Request that commits | Atomic visibility | `MaxObjectBytes` | Conflict answer |
| --- | --- | --- | --- | --- |
| S3 | `PutObject` with `If-None-Match: *` | yes | 5 GiB single request; core default bound 256 MiB | 412; 409 `ConditionalRequestConflict` (transient) |
| GCS | `Writer.Close()` with `DoesNotExist`. Objects above the writer's chunk size (default 16 MiB) are a multi-chunk resumable upload; the object does not exist until `Close` returns success | yes, at finalize | 256 MiB (core bound) | 412 |
| Azure | `blockblob.Client.Upload` = one `Put Blob`, with `IfNoneMatch: *` and `TransactionalContentMD5` | yes | **200 MiB**, under the 256 MiB single-request limit (`blockblob/constants.go:14`, `MaxUploadBlobBytes`) | 409 `BlobAlreadyExists` or `ConditionNotMet` |

**Why not the `gocloud` Azure writer.** It would work, and the commit would still be atomic, but it commits through
`Put Block List`: uncommitted blocks sit on the service until a commit or until the service garbage-collects them (the
retention of uncommitted blocks is **UNVERIFIED**; the documented figure was not fetched), `Content-MD5` on that path is
a header we set ourselves (`BlobContentMD5`, `azureblob.go:1151`, per the review), and the conformance suite, kill test
and case 8 would each need a block-list variant. The single `Put Blob` has one request, one commit and one
checksum the service verifies. The cost is that the Azure `Store` is bespoke (error classification and checksum
read-back); the conformance suite is the same.

### Idempotent create

A conditional create can fail with "already exists" because the client's earlier attempt succeeded and its response
was lost, then the SDK retried it. The S3 connector documents this and nacks the batch, so the objects are duplicated
on redelivery (`writer/s3.go` `conditionalWriteError`: "the AWS SDK retried this writer's own PutObject after its
response was lost and the first attempt had succeeded").

The core instead reads back the stored object and compares **size and a checksum the service computed** with its own:

| Store | Size | Checksum compared | Why it counts |
| --- | --- | --- | --- |
| GCS | `ObjectAttrs.Size` | `CRC32C` (and `MD5` when present), computed by GCS at finalize | server-computed |
| Azure | `Content-Length` | blob `Content-MD5`, with our `Content-MD5` request header checked by the service on arrival (400 on mismatch) | the service verified the arriving bytes against our hash; whether it stores that value as the blob's MD5 is **UNVERIFIED**, see below |
| S3 | `ContentLength` | `ChecksumSHA256` requested on upload (an S3 change in the adoption PR; whether every S3-compatible store returns it is **UNVERIFIED**) | server-computed |

Equal size and checksum under the connector's own unique key are the records it was about to store, so acking is
truthful whoever wrote them. Anything else fails closed: unequal is `key_exists`; **no checksum available (an
Azure blob without an MD5 property, an S3-compatible store without `ChecksumSHA256`) is `key_exists` too**, which
nacks the batch and writes it again under a new key. That duplicates objects on a lost response and never loses a
record. If the read-back itself fails, the write fails (nack). `TestConformance_AzureStoredChecksum` runs against
Azurite and a real account to find out whether the stored MD5 property is set; until it is green on a real account
the Azure idempotent create is the fail-closed fallback above.

This narrows, and does not remove, the duplicate window: a crash between a successful `PutIfAbsent` and the ack still
redelivers the batch under a new key.

### Rollover and file sizing

A `Write` produces, per group, one or more objects. Within a group, records are encoded in order and a new object
starts when the next record would push the encoded size estimate past `file.maxBytes` (default 128 MiB uncompressed
for Parquet, 64 MiB for line formats; refused above the store's `MaxObjectBytes`) or the object holds
`file.maxRecords`. The estimate for Parquet is the Arrow
batch's buffer size, checked per row group; the bound is deliberately conservative because the final size depends on
compression, which is why the hard post-encode check above exists.

File sizing for downstream engines is therefore decided by batch size and delay, which the engine owns, not by a
rollover timer. The connector declares spec defaults `sdk.batch.size` 10,000 and `sdk.batch.delay` 5 s (arch-v2
resolves them per key; today the S3 default is 1,000 and 1 s, s3#1069). **UNVERIFIED** until benchi: those two numbers
are starting values, and the PR that sets them cites a committed benchi run.

### Layout and partitioning

Identical to S3 (`20261014-s3-sink-parity.md`): `<prefix>/<collection>/<dir>/<UnixNano>-<writerid>-<counter>.<ext>`,
with the same `partitioner`, `partitioner.*` settings, Joda `path.format` subset, and Hive-style escaping. Objects
are directory-less on GCS and Azure (flat namespaces; the "directory" is a prefix), and readers (BigQuery external
tables, Synapse, DuckDB, Spark, Trino) discover partitions from `name=value` segments as they do for S3.

Per-store key rules the S3 rules do not cover, checked **before** writing and failing the record with a coded error
(`<family>.destination.key_invalid`), never silently rewriting the key:

| Rule | S3 | GCS | Azure |
| --- | --- | --- | --- |
| Max key length | 1024 bytes | 1024 bytes UTF-8 | 1024 characters |
| Forbidden characters | none beyond escaping | CR, LF (already `%XX` by `Escape`) | none beyond escaping |
| Segment must not be exactly `.` or `..` | escaped today | escaped today; whole name `.`/`..` forbidden | escaped today |
| **Segment ends with `.`** | allowed | allowed | **rejected by the service rules**: core escapes a trailing `.` as `%2E` for Azure only |
| Reserved prefix | none | `.well-known/acme-challenge/` | none |
| Max path segments | none | none | 254 (63 with a hierarchical namespace) |

A partition value that ends in `.` on Azure becomes `%2E` in the segment; the Hive-style reader decodes it back.
Case 4 in the catalogue tests it.

### Parquet

**Writer: `arrow-go` `pqarrow`.** `xitongsys/parquet-go` (struct tags, reflection, stale since 2026-05) stays only
for the existing `opencdc` layout until S3 adopts the core, then goes. Reasons for `pqarrow`: typed schema, nested
types, logical types (decimal, timestamp with and without zone, UUID, date, time), Zstd and Snappy, statistics,
active maintenance (v18.9.0, 2026-11-16), and the Iceberg connector already needs `arrow-go` (`iceberg-go` takes
Arrow record batches), so one schema converter and one test oracle serve both.

**Two layouts**, selected by `format.parquet.layout`:

| `layout` | Columns | When |
| --- | --- | --- |
| `opencdc` (default, today's S3 layout) | `operation`, `position`, `payload`, `key` (strings), `metadata` (string map) | schemaless pipelines, backward compatibility |
| `typed` | the record's `After` fields as top-level columns, plus the `_conduit_*` row columns below; optionally `_conduit_before` (a struct, `format.parquet.includeBefore`) | schema-attached pipelines; what a lake user wants |

Why top-level (flat) fields: it is what Kafka Connect's `ParquetFormat` produces, so a table over a migrated
pipeline's prefix keeps working, and it is what BigQuery, Athena and DuckDB expect. `_conduit_op` is always
present: without it a delete record (whose `After` is empty) is a row of nulls that looks like an insert, which is
silent mangling (invariant 6). In `typed` layout every non-key column is written `OPTIONAL` regardless of the Avro
type, because a delete row cannot fill them; this is a documented difference from the source schema. A payload field
whose name starts with `_conduit_` is refused at Open (`<family>.config.reserved_column`).

**Row columns for readers (`typed` layout; the `opencdc` layout already has `position`).**

| Column | Type | Meaning |
| --- | --- | --- |
| `_conduit_op` | string | `create`, `update`, `delete`, `snapshot` |
| `_conduit_ts` | timestamp (micros, UTC) | the record's own time (`opencdc.createdAt`) |
| `_conduit_position` | binary | the record's position, opaque, unique per source record: **the dedupe key** |
| `_conduit_writer` | string | the writer id of the object (random per connector start) |
| `_conduit_seq` | long | the writer's object counter, as in the file name |
| `_conduit_row` | int | the row index inside the object |
| `_conduit_written_at` | timestamp (micros, UTC) | when the object was written |

A reader that wants each source record once keeps one row per `_conduit_position`, the earliest by
`_conduit_written_at`. See _Delivery semantics_ for what ordering the columns do and do not give.

**Avro to Arrow to Parquet type map** (owned by `schemamap`, shared with Iceberg):

| Avro | Arrow | Parquet logical type |
| --- | --- | --- |
| `boolean`, `int`, `long`, `float`, `double`, `string`, `bytes` | same | same |
| `fixed(n)` | `FixedSizeBinary(n)` | `FIXED_LEN_BYTE_ARRAY(n)` |
| `decimal(p,s)` on `bytes` or `fixed` | `Decimal128` (p <= 38) or `Decimal256` | `DECIMAL(p,s)`; `p` and `s` exact |
| `date` | `Date32` | `DATE` |
| `time-millis`, `time-micros` | `Time32(ms)`, `Time64(us)` | `TIME` |
| `timestamp-millis`, `-micros`, `-nanos` | `Timestamp(ms/us/ns, "UTC")` | `TIMESTAMP(isAdjustedToUTC=true)` |
| `local-timestamp-*` | `Timestamp(unit)` (no zone) | `TIMESTAMP(isAdjustedToUTC=false)` |
| `uuid` | `FixedSizeBinary(16)` | `UUID` |
| `enum` | `String` | `STRING` (symbol list kept in the field metadata); decision D4 |
| `array<T>`, `map<string,T>`, `record` | `List`, `Map`, `Struct` | `LIST`, `MAP`, group |
| `[null, T]` | nullable `T` | `OPTIONAL` |

Refused with `<family>.destination.schema_unsupported`, at Open for a pinned schema and per record otherwise:
unions other than `[null, T]`, maps with non-string keys, recursive types, `duration`, and any logical type not in
the table. No silent stringification. The converter is built on `conduit-commons/schema/avro`, not on
`arrow-go`'s Avro reader.

### Authentication, per cloud

Explicit credentials only (D2). Secrets are `secret`-typed parameters, redacted in logs and errors by the same rules
as `config/redact.go` in the S3 connector, and an endpoint's user info is never echoed (s3#1080).

| Store | Accepted | Refused |
| --- | --- | --- |
| GCS | `credentialsJSON` (inline service-account key). Optional `endpoint` for fake-gcs-server or a private endpoint, with the endpoint warnings of the S3 connector | any JSON whose `type` is not `service_account` (an `external_account` configuration can name a local file, a URL or an **executable** as its credential source; `authorized_user` is a person's login); a credentials **file path** (a pipeline author would turn it into a file-read primitive); the metadata server and Application Default Credentials |
| Azure Blob | account name + shared key; SAS token; connection string; Entra ID client secret (tenant, client id, secret) | managed identity, workload identity, the Azure CLI credential chain (all ambient) |

Everything refused here is **ambient**, and gets `<family>.config.ambient_credentials_unsupported` naming the setting
that would fix it. The `external_account` refusal is a design requirement; whether the Google client would otherwise
execute or fetch is **UNVERIFIED** (not read for this document), so the rule is fail closed regardless.

Neither connector creates the bucket or the container. Missing: `<family>.destination.bucket_missing` at Open.

### Store state checked at Open (fail closed)

The connector keeps no state, so the store itself has to be shown safe before the first write. Each check refuses
with a coded error that names the setting and the fix. Each unsafe path is a loudly named opt-in, off by default, and
logs at `warn` on every Open.

| Check | Passes when | Refusal | Opt-in |
| --- | --- | --- | --- |
| **Deletion protection** (case 13) | GCS: `VersioningEnabled`, or a `SoftDeletePolicy` with retention above zero, or a `RetentionPolicy` (`bucket.go:461,483,550`). Azure: blob versioning or blob soft delete, **and** container soft delete, or an immutability policy on the container | `<family>.config.bucket_unprotected` | `allowUnprotectedBucket: true` |
| **Protection not evaluable** | the credentials may read the bucket or service properties | `<family>.config.bucket_unverifiable` (a SAS or a key scoped to the container often cannot read service properties) | `allowUnprotectedBucket: true` |
| **Hierarchical namespace** (case 20) | GCS: `HierarchicalNamespace` is not enabled. Azure: `Get Account Information` says `x-ms-is-hns-enabled` is false | `<family>.config.hns_unsupported` | none until the real-account case is green (D10) |
| **Store pin** (cases 3 and 17; all stores) | `store.expectedPin` is set and the pin object at `<prefix>/_conduit/pin` exists with that UUID **and** that object identity (see below) | `<family>.config.store_unpinned` when `store.expectedPin` is empty; `<family>.destination.bucket_replaced` when the pin object is missing or its UUID differs; `<family>.destination.store_restored_suspected` when the UUID matches but the identity differs; `<family>.config.pin_unreadable` when the pin cannot be read | `store.allowUnpinned: true` (cases 3 and 17 then have no detector) |
| Bucket or container exists | | `<family>.destination.bucket_missing` | none; never created |

**The store pin.** One small object that the connector creates once and then only reads.

- **Creation.** `store.createPin: true` (a loudly named, first-run-only setting) writes `<prefix>/_conduit/pin` with
  `PutIfAbsent`, content a random UUID, and logs at `warn`: `set store.expectedPin to <uuid>.<identity>`. If the object
  already exists, it is read and compared like any pin; `createPin` never overwrites. The connector continues writing in
  that run, because this is by definition the first run against this store.
- **Identity.** The pin object's identity is what the store assigns on creation and changes on any rewrite: the GCS
  object `generation`, the Azure blob `ETag` (or version id when versioning is on), the S3 `VersionId` or `ETag`.
  `store.expectedPin` is `<uuid>.<identity>`.
- **Every later Open** reads the pin and compares both parts. A recreated bucket or container has no pin object:
  `bucket_replaced` (case 3, on Azure and GCS alike, with no dependence on a bucket creation time). A pin whose UUID
  matches and whose identity differs was rewritten: a copy-based restore, a bucket migration or a manual re-upload gives
  every object a new generation or ETag, so `store_restored_suspected` (case 17).
- **Exit.** After an intended migration or restore the operator sets a new `store.expectedPin` from the value the
  failing Open logged. That is a deliberate act, not an opt-out of the check.
- **Placement.** The `_conduit/` prefix starts with an underscore, which Hive-style readers and Spark ignore, and it is
  outside every partition directory the connector writes.
- **Not a guarantee.** The pin is immutable and tiny, but it is only as good as the identity the store reports.
  Whether Azure `ETag` and GCS `generation` stay unchanged across lifecycle tiering and storage-class changes, and
  whether they change under Azure point-in-time restore and GCS bucket restore, is **UNVERIFIED** and is
  `TestExternalState_PinIdentity_*` on real accounts. A false positive fails closed and has the exit above. A restore
  that preserves the pin object's identity is not detected (case 17's residual).

What the protection and pin checks do and do not give. Versioning, soft delete and retention make a delete or
overwrite **recoverable** within the retention window; they do not prevent it, and they do not tell the connector it
happened. The pin makes a replaced bucket or container, and a restore that rewrote objects, visible at Open.

### What is shared with S3, and what is not

| Shared (core) | Per connector |
| --- | --- |
| Write loop and stored-count rule | Client construction, credentials, endpoint rules |
| Formats, partitioners, key naming, key rules, error taxonomy | `PutIfAbsent` and the read-back for idempotent create |
| Avro-to-Arrow schema map, typed Parquet | Store-specific settings (SSE and KMS on S3; CMEK and storage class on GCS; access tier on Azure) |
| Config redaction and endpoint validation helpers | Spec defaults, README, registry entry |
| Conformance and kill-test harness | Emulator in CI (MinIO, fake-gcs-server, Azurite) |

## Alternatives considered

**Where the code lives.**

1. **GCS and Azure as extra destinations inside `conduit-connector-s3`.** One repository, one release. Lost: the S3
   repo is a built-in with its own credential policy and release train, a GCS user would carry the AWS SDK, and a
   bug in the Azure path would sit in the module `builtin:s3` ships from.
2. **Copy the S3 destination into each new repo.** Fastest to the first object. Lost: three copies of the ack
   logic, and the first time one gets a fix the other two are wrong. This is the failure the postmortem is about.
3. **A shared module** (chosen).

**The storage seam.**

1. **`gocloud.dev/blob` for all three, including S3.** One interface, `IfNotExist` verified in all three drivers.
   Lost for S3: it would replace the AWS SDK path that already handles `ConditionalRequestConflict`, SSE-KMS errors,
   ambient-credential scrubbing and the dialer, which is Tier 1 behaviour we would then re-prove. Lost for Azure: its
   writer commits through `Put Block List` above 8 MiB and its checksum is client-set (see _Commit point and ack_).
   Kept for GCS, where one `Writer.Close()` is the finalize and the server computes the checksums.
2. **Native SDKs for GCS and Azure** (`cloud.google.com/go/storage`, `azblob`). Finer control: exact error codes,
   checksum on upload. Chosen for Azure. For GCS it costs one more bespoke classifier and is the escape hatch if the
   real-account suite finds a gap in `gcsblob` (D1).
3. **Keep `gocloud` for Azure and cover the block-list path in the conformance suite.** Possible, and it keeps one
   code path for both clouds. Lost: it leaves the commit on `Put Block List` with a client-set `Content-MD5`, so
   idempotent create would compare a header we set against itself or be disabled, and every Azure test doubles.

**Parquet writer.**

1. **Keep `xitongsys/parquet-go`.** Already in S3. Lost: struct-tag schemas cannot express a schema known only at
   runtime without code generation or reflection tricks, no maintenance since 2026-05, and a second Parquet stack
   next to the one Iceberg needs.
2. **`parquet-go/parquet-go`.** Active (pushed 2026-12-04), lighter than Arrow, schema from Go types. Lost: Iceberg
   needs Arrow regardless; two writers means two type maps and two oracles for no gain.
3. **`arrow-go` `pqarrow`** (chosen).

**Durability model.**

1. **Append-capable objects** (GCS appendable objects, Azure append blobs): ack after each flush and grow one object.
   Lost: a Parquet file is unreadable without its footer, so this fits only line formats; GCS appendable writes are
   gRPC-only (`storage/writer.go:164-174`); and a half-written file visible to readers is the opposite of the
   atomic-visibility guarantee readers rely on.
2. **File rollover across `Write` calls** (accumulate rows into an open file, close on size or time). Lost: it
   needs records held after `Write` returns, which means acking before they are durable (invariant 1). The honest
   lever is batch size and delay.
3. **One conditional create per object per `Write`** (chosen).

## Delivery semantics

**Commits and acks line up.** An object is stored when `PutIfAbsent` returns `Created` or `AlreadyIdentical`. `Write`
returns after every object is stored (or reports the exact prefix `n`). The engine acks the returned prefix. Nothing
is acknowledged from a buffer.

**Duplicates.**

| Situation | Result |
| --- | --- |
| Crash after the last `PutIfAbsent`, before the ack | batch redelivered under new keys: objects exist twice. At-least-once floor |
| `Write` fails on object j of a multi-object batch | objects before j are stored; records past `n` are redelivered, so objects written for records `>= n` in earlier groups duplicate. Never a loss |
| SDK retry after a lost response | **no duplicate**: `AlreadyIdentical` |
| A retry loop in the engine after a nack | new keys: duplicates of anything stored past `n` |

**Stated plainly: object-storage output, `opencdc` and `typed`, is at-least-once with duplicates.** It is an append
log. Readers dedupe on `_conduit_position` (`position` in the `opencdc` layout), keeping the earliest by
`_conduit_written_at`.

**What ordering the columns give.** Within one writer's lifetime, `(_conduit_seq, _conduit_row)` is the write order.
Across objects there is no order, a rollover can split one key's records across objects, and after a restart the
writer id changes, so `_conduit_written_at` (wall clock) is the only cross-writer order and it is subject to clock
skew. A reader that resolves latest-per-key from these files can therefore pick a stale version around a restart or a
redelivery. **Readers must not treat this output as a keyed, merge-ready table.** Take the latest version from the
source's own ordering (a commit timestamp in the payload) or use the Iceberg `upsert` destination, which converges.

Duplicates are bounded by one batch and are the at-least-once floor that the S3 connector already documents. Whether
the October rule's "duplicate" wording covers that floor is D5; the same question is D5 of the Iceberg document. If
it does not, no object-storage destination can ship without deterministic names, and that is s3#621, which needs a
source offset the generic destination does not have.

**Ordering (invariant 4).** Within one object, records keep batch order. Across objects there is no order, as today.
Hive-style readers do not rely on object order. Records of one key written in one batch can land in different objects
if a rollover splits them, in order across the objects of that group.

**Shutdown (invariant 7).** SIGTERM drains in-flight batches through `Write`; each completes or fails. Teardown has
nothing buffered. `kill -9` leaves at most objects stored for records that were not acked (redelivered, duplicates)
and, on Azure or GCS for an upload in progress, an upload that never becomes an object. GCS resumable sessions expire
in a week and Azure uncommitted blocks are not part of the blob; neither is visible to readers. Garbage from them is
the bucket's lifecycle rule, documented in the README.

## Schema handling (invariant 6)

- **`opencdc` layout:** records are not interpreted. Payload and key are written as strings exactly as today
  (`dataString`); non-UTF-8 binary in `json` is refused (`invalid_utf8`, from the parity design).
- **`typed` layout:** the schema comes from the record (`opencdc.payload.schema.subject` and `.version`, decoded by
  the SDK's `sdk.schema.extract.*` middleware), never from sampling values. A record without a schema in `typed`
  layout fails with `<family>.destination.schema_missing`: never written as strings.
- **One schema per object.** The group key includes the schema fingerprint (subject, version), so a batch holding two
  versions writes two objects in the same directory. Readers merge compatible versions (Spark `mergeSchema`,
  BigQuery and Athena column addition).
- **Compatible change** (a new `[null, T]` field): accepted, new objects carry the new column. **Incompatible**
  (type change, removed required field, renamed field): `schema.onIncompatible`, `halt` (default) or `dlq`. Never
  a coercion, never a truncation. A field in structured data that is not in the schema follows
  `schema.onUnknownField` (`halt` or `dlq`).
- Values outside the declared type (a decimal that does not fit `(p,s)`, a timestamp out of range for its unit) fail
  the record; they are not clamped.
- Records before the first refused one are written and acked; the refused record and everything after it are nacked.
  The count follows the stored-count rule.

## Failure modes

| Failure | Effect | Detection |
| --- | --- | --- |
| `PutIfAbsent` fails on object j | prefix `n` acked, rest nacked; redelivery duplicates objects stored past `n` | `<family>.destination.put_failed` with the key hash |
| Lost response, SDK retry | `AlreadyIdentical`; no duplicate | counter `objectstore_put_total{outcome="already_identical"}` |
| Real key collision | `key_exists`, nack | counter and error code |
| Bucket or container deleted | write fails with `bucket_missing`; nack | error code |
| Object store rejects `If-None-Match` or precondition (older S3-compatible store) | `conditional_writes_unsupported`; setting `conditionalWrites: false` is S3 only, and not offered for GCS or Azure, whose conditions are core features | error code |
| Process killed mid-upload | no object (GCS finalizes on `Close`; Azure is one `Put Blob`, no staged blocks); or a stored object not acked | redelivery |
| Encoded object over the store's bound (estimate undershot) | re-split in halves and re-encode; a single record over the bound fails `record_too_large` | `objectstore_object_resplit_total`, error code |
| Bucket unprotected, unpinned, HNS or unverifiable at Open | refused with a coded error; opt-in logs a warning each Open | error code |
| Partition explosion (high-cardinality field) | one object per value per batch: many small objects | `objectstore_objects_per_write` histogram; README guidance |
| Clock stepped back | keys carry writer id and a counter; conditional create fails instead of overwriting | `key_exists` |
| Credentials expire or are revoked | write error; nack; stops with a coded error | `<family>.destination.auth` |

## External-state catalogue

What can happen to the store while Conduit is not looking, and the test for each. The conformance suite
(`conduit-objectstore/conformance`) runs the store-level cases against MinIO, fake-gcs-server and Azurite; the
connector-level tests run the full pipeline in each connector repository (`test/externalstate`). A case that has a
fail-closed interim ships the interim and its tests; only the **residual** that the interim cannot see stays as an
expected failure (XFAIL), and the runner fails when it starts passing. An XFAIL is not a resolution: each residual
is a written decision for DeVaris (D6).

| # | Case | Required behaviour | Test |
| --- | --- | --- | --- |
| 1 | Bucket or container deleted between runs | `bucket_missing` at Open; never created | `TestExternalState_BucketDeletedBetweenRuns` |
| 2 | Bucket or container deleted mid-run | write fails; nack | `TestExternalState_BucketDeletedMidRun` |
| 3 | Bucket or container recreated empty (same name), across a restart | the pin object is gone: `bucket_replaced` at Open, on GCS and Azure alike, so Azure's lack of a container creation time no longer matters. `store.expectedPin` is required (`store_unpinned`) unless the loud opt-in. No residual except the opt-in | `TestExternalState_BucketRecreated_GCS`, `TestExternalState_BucketRecreated_Azure`, `TestExternalState_PinObjectDeleted`, `TestConfig_UnpinnedStoreRefused` |
| 4 | Key the store forbids (Azure trailing `.`, over-long key, GCS reserved prefix) | `key_invalid` before any request, or `%2E` escape on Azure; never a changed key | `TestExternalState_KeyRules_*` |
| 5 | Object already exists at our key, different content | `key_exists`; nack; nothing overwritten | `TestConformance_PutIfAbsent_DifferentContent` |
| 6 | Object already exists at our key, same content (lost response) | `AlreadyIdentical`; ack; one object | `TestConformance_PutIfAbsent_LostResponse` |
| 7 | Two writers race for the same key | exactly one `Created`; the other `AlreadyIdentical` or `key_exists` | `TestConformance_PutIfAbsent_Race` |
| 8 | Upload aborted before finalize or commit (connection cut, process killed): GCS mid-chunk of a resumable upload; Azure mid-`Put Blob` | no object is visible; nothing acked. For Azure the design uses a single `Put Blob`, so there are no staged blocks; the test asserts that no `Put Block` is ever sent | `TestConformance_AbortedUploadLeavesNoObject`, `TestKill_MidUpload`, `TestAzureStore_NeverStagesBlocks` |
| 9 | Response lost after the store committed | as case 6 | `TestExternalState_ResponseLostAfterCommit` |
| 10 | Half-open connection, request hangs | context deadline; nack; no ack | `TestExternalState_HalfOpenConnection` |
| 11 | Credentials revoked or expired mid-run | `auth` error; nack; stop | `TestExternalState_CredentialsRevoked` |
| 12 | Permission reduced to read-only or delete-only | write error classified as `auth`; nack | `TestExternalState_PermissionRevoked` |
| 13 | Objects deleted or overwritten by another process after we acked | **Fail-closed interim at Open:** the bucket must show versioning, soft delete, retention or lock (table above), else `bucket_unprotected`, unless the loud opt-in. With protection the loss is recoverable inside the retention window. Not detected by the connector: a deletion by a principal that can also purge versions, or after the window. That residual needs a written decision (D6) | `TestConfig_UnprotectedBucketRefused`, `TestConfig_ProtectionUnverifiableRefused`, `TestExternalState_ObjectDeletedAfterAck_Recoverable`, `TestExternalState_ObjectPurgedAfterAck` (XFAIL, residual) |
| 14 | Bucket versioning or soft delete on | no effect on correctness; unique keys are never overwritten | `TestExternalState_VersioningEnabled` |
| 15 | Retention or immutability policy on the bucket | writes proceed; no deletes issued | `TestExternalState_RetentionPolicy` |
| 16 | Endpoint redirected to another host | redirect not followed across hosts; coded error | `TestExternalState_CrossHostRedirect` |
| 17 | Store restored from a backup or snapshot, across a restart | **Fail-closed interim:** the store pin. A copy-based restore (objects re-written) gives the pin object a new generation or ETag, so the UUID matches and the identity differs: `store_restored_suspected`, refused at Open; a restore that also drops the pin gives `bucket_replaced`. The operator's exit is re-pinning from the logged value. **Residual:** a restore that preserves object identity (a storage-layer snapshot or in-place point-in-time restore, **UNVERIFIED** which products do) is not detected; acked objects after the restore point are gone and not redelivered. The residual needs DeVaris's written decision (D6) | `TestExternalState_StoreRestored_CopyBased` (refused), `TestExternalState_PinIdentity_*` (real accounts), `TestExternalState_StoreRestored_IdentityPreserved` (XFAIL, residual) |
| 18 | Schema version changes mid-run (compatible, then incompatible) | new object per version; incompatible follows policy | `TestExternalState_SchemaVersionChanged_*` |
| 19 | `external_account` or file-path credentials supplied | refused at Open with `ambient_credentials_unsupported` | `TestConfig_RefusesAmbientCredentials` |
| 20 | Hierarchical-namespace account (Azure) or bucket (GCS) | **refused at Open** with `hns_unsupported` until the real-account case below is green; no opt-in | `TestConfig_HNSRefused_GCS`, `TestConfig_HNSRefused_Azure`, `TestExternalState_HierarchicalNamespace` (real accounts only; flips the refusal when green) |

The residuals of cases 13 and 17 are carried as expected failures for a stated reason: a writer that keeps no durable
state cannot see an operator purge, or a restore that preserves object identity, of what it already acked. They are not
accepted by being documented, and the interim is not a README paragraph: it is the Open-time refusal of an
unprotected, unpinned or rewritten store. Case 3 has no residual beyond the loud opt-in. What is left needs DeVaris's
written acceptance on the PR that lands the suite (D6). The precedent is the postgres external-state suite's "snapshot
restore on one timeline".

## Upgrade and rollback

- **`builtin:s3` is unchanged** by the first five PRs. Its adoption of the core (O7) is behind golden tests of keys
  and bytes for every existing format and partitioner; any golden that changes blocks the PR.
- **Layout contract.** Object keys and the `opencdc` Parquet bytes are a public contract from the first beta.
  `typed` is opt-in; the default layout never changes under a user.
- **Settings** follow the deprecation rule (announce, warn, remove, two minors). Unknown settings fail at
  configuration time on rollback.
- **Rollback** of a connector is stop and reinstall the previous version; written objects stay valid for readers.
  Moving a pipeline from `opencdc` to `typed` writes a different column set into the same prefix: documented, and a
  setting (`prefix` or a new directory) separates them.
- **Core version skew.** A connector pins one `conduit-objectstore` version; core changes that touch `writer` or
  `store` are Tier 1 and run every connector's chaos and conformance suites.

## Observability

Metrics through the SDK, per connector id (names are proposals):

| Metric | Meaning |
| --- | --- |
| `objectstore_put_total{outcome}` | `created`, `already_identical`, `key_exists`, `error` |
| `objectstore_put_seconds` | histogram |
| `objectstore_objects_per_write` | histogram; spots partition explosion |
| `objectstore_object_bytes` | histogram; spots small files |
| `objectstore_records_refused_total{reason}` | schema, key, size refusals |
| `objectstore_duplicate_window_records` | records past `n` in failed writes |

Errors carry a stable code, the config path and a suggested fix. Logs hash keys and positions (`logsafe`). Runbooks
under `docs/operations/`: `key_exists`, `bucket_missing`, `auth`, small files and partition explosion, and the
bucket lifecycle rules for abandoned uploads (GCS sessions, Azure uncommitted blocks).

## Test plan

- **Property (`rapid`) on the writer:** for any batch, any group structure, any rollover bounds and any failing
  object `j`, the set of stored records contains `[0, n)` and `n` is the minimum unstored index
  (`TestWriterProperty_StoredPrefix`). Also: the partitioner round trips, the key-rule escape, the Arrow type map
  (every row of the table, plus the refusals), and Parquet encode-then-decode equality for `typed` records.
- **Golden tests** for S3: keys and bytes of every format and partitioner, recorded from the current connector before
  any code moves.
- **Conformance suite**, one run per `Store`: the cases marked `TestConformance_*` above, against MinIO,
  fake-gcs-server and Azurite. Emulators are the protocol oracle only. A scheduled run against real GCS and Azure
  accounts (D3) is the evidence for the `beta` label; a red scheduled run blocks the label.
- **Independent reader:** Parquet written by the connector is read back by DuckDB (`read_parquet`) and PyArrow, not
  only by `arrow-go`, so a bug symmetric between our writer and our reader does not hide.
- **Chaos** (`test/chaos`, per connector): SIGKILL mid-batch, mid-object, and between the last object and the ack;
  restart; every acked record is in the bucket (invariant 1), every record at least once (invariant 3).
- **External-state suite:** the catalogue, one named test per row, including the Open-time refusals for protection,
  pin and HNS, and `TestAzureStore_NeverStagesBlocks` (a fake Azure endpoint that fails the test on any `Put Block`).
- **Writer property:** `TestWriter_EncodedOverBoundIsResplit`: for any records and any bound, no `PutIfAbsent` receives
  a body over `MaxObjectBytes()` and the stored set still contains `[0, n)`.
- **Azure checksum:** `TestConformance_AzureStoredChecksum` on Azurite and a real account decides whether the idempotent
  create is live on Azure or in its fail-closed fallback.
- **Acceptance v2** per connector (`opencdc` layout and `typed`), in CI, before the registry label changes.
- **Guard mutation gate:** `// guard:` on stored-count-is-min-unstored-index, encoded-size-bound-before-put,
  put-if-absent-not-overwrite, read-back-before-already-identical, key-rules-before-write, refuse-ambient-credentials,
  schema-per-object, protection-check-at-open, hns-refused, store-pin-required,
  pin-identity-checked. Each mutant must be killed.
- **Benchmarks:** benchi configs for `typed` Parquet and `json`, per store, committed; the batch defaults are set from
  them.
- **Dependency gate:** `govulncheck` clean; `go mod why -m github.com/hamba/avro/v2` empty.

## Risk tier per PR

| PR | Scope | Tier | Why |
| --- | --- | --- | --- |
| O1 | Create `conduit-objectstore`: lift `format`, `partitioner`, `keys`, error taxonomy; S3 golden tests; the exact stored-count rule and its property test | **Tier 1** | Ack logic and serialization (invariants 1, 3) |
| O2 | `schemamap` (Avro to Arrow), typed Parquet via `pqarrow`, `_conduit_*` row columns, `schema.on*` policies | **Tier 1** | Serialized format and invariant 6 |
| O3 | `Store` interface, `gocloudstore` (GCS), `azurestore` (native, single `Put Blob`), idempotent create, size-bound re-split, conformance suite including the Azure no-block test | **Tier 1** | The commit point and what counts as stored |
| O4 | `conduit-connector-gcs`: config, credentials, Open-time checks (protection, pin, HNS), wiring, chaos, external-state tests | **Tier 1** | First consumer of the core's ack logic on a new store, with the kill test |
| O5 | `conduit-connector-azure-blob`: same wiring on Azure, with its Open-time checks | Tier 2 | All ack logic is in O1 and O3; this adds the client, credentials and error classification. Escalates to Tier 1 if it touches `Write` |
| O6 | Certification: acceptance v2, registry entries (`beta`), benchi, docs, `llms.txt`, runbooks, Kafka Connect GCS and Azure sink parity matrices | Tier 2 | Docs and certification |
| O7 | `builtin:s3` adopts the core, adds the SHA-256 read-back | **Tier 1** | Changes the write path of a built-in; golden tests are the gate. Optional for v0.23 |

Tier 1 PRs need human sign-off with fresh context, failure-mode analysis and a verdict at the head SHA.

## Open decisions for DeVaris

| # | Decision | Recommendation |
| --- | --- | --- |
| D1 | **Seam for GCS and Azure.** | GCS over `gocloud.dev/blob` behind `Store`; Azure over the native `azblob` SDK with a single `Put Blob`. The `gocloud` Azure writer commits through `Put Block List` above 8 MiB with a client-set MD5; the native path has one commit and a checksum the service verifies. Switch GCS to its native SDK only if the real-account suite finds a gap. |
| D2 | **Credentials for standalone connectors:** explicit only, or build ambient support for standalone first (#3043). | Explicit only for the beta. Do not build a second ambient-credentials policy for plugins in this item. |
| D3 | **Cloud accounts for CI:** real GCS and Azure accounts, cost cap, repository secrets, scheduled and same-repo-PR runs. | Approve one account each with a cap. Without them the connectors cannot leave "emulator-tested", and the `beta` label must say so. Same decision as the v0.23 plan's item 3. |
| D4 | **Avro `enum` mapping:** string with symbols in field metadata (proposed), or refuse. | String. Refusing blocks common schemas; the symbol list in metadata keeps the information. Revisit if a reader needs a dictionary type. |
| D5 | **Duplicates after a crash** (one batch window) are the at-least-once floor, not the October rule's duplicate gap. | Confirm. Same question as the Iceberg document. The alternative needs offset-based names (s3#621) that a generic destination cannot have. |
| D6 | **Residuals of cases 13 and 17** after the Open-time interims: a purge of versions or a deletion past retention, and a restore that preserves the pin object's identity. Acked records are lost silently. | The interims ship in O4 and O5: refuse unprotected, unverifiable, unpinned and rewritten stores (the pin closes case 3 entirely). For the residuals, accept in writing per case on the PR that lands the suite: **13 accept for beta** (the store's own retention is the control and the connector refuses stores without it), **17 accept for beta, block GA on durable connector state**. Blocking both means a stateful writer and its own design. |
| D7 | **`typed` layout defaults:** flat `After` fields plus `_conduit_op` and `_conduit_ts`, `_conduit_before` opt-in. | Yes. Flat matches Kafka Connect and every reader; the op column is what makes deletes visible. |
| D8 | **Where the new connectors live:** new `ConduitIO` repositories named `conduit-connector-gcs` and `conduit-connector-azure-blob` (proposed), with the labs source repositories left alone. | New repositories. The labs repos are sources, differently named (`google-cloudstorage`, `azure-storage`), and the Azure source is flaky in CI (v0.23 plan). Adopt or retire the sources separately. |
| D9 | **O7 in v0.23 or later.** | Later unless there is slack. The core is useful without it, and the cost of waiting is three copies of the lifted code for one release, with the golden tests keeping them honest. |
| D10 | **HNS.** Refused at Open until a real-account test shows `If-None-Match` and `DoesNotExist` are honoured there. | Keep refused for the beta; revisit with the real accounts of D3. |

## Effort estimate

Agent-days. Model: **build days** plus review rounds, **4 per Tier 1 PR and 2 per Tier 2 PR, 0.5 to 2 hours per
round**, one agent-day = 8 hours. Review days are 0.25 to 1.00 for Tier 1 and 0.13 to 0.50 for Tier 2. Build days are
the reviewer's re-derivation of the first draft's numbers (17 against 25), adopted here, plus half a build day in O3
for the store pin that the second review added (17.5). What could move them is listed
after the table.

| PR | Tier | Build (d) | Review rounds | Review (d) | Total (d) |
| --- | --- | --- | --- | --- | --- |
| O1 core module, lifted code, goldens, exact stored-count rule | 1 | 2.5 | 4 | 0.25-1.00 | 2.75-3.50 |
| O2 Avro to Arrow, typed Parquet, row columns, schema policies | 1 | 4 | 4 | 0.25-1.00 | 4.25-5.00 |
| O3 `Store`, GCS and Azure stores, idempotent create, size re-split, store pin, conformance (incl. the Azure no-block test) | 1 | 3.5 | 4 | 0.25-1.00 | 3.75-4.50 |
| O4 GCS connector, Open-time checks | 1 | 3 | 4 | 0.25-1.00 | 3.25-4.00 |
| O5 Azure connector, Open-time checks | 2 | 2 | 2 | 0.13-0.50 | 2.13-2.50 |
| O6 certification, registry, benchi, docs, parity matrices | 2 | 2.5 | 2 | 0.13-0.50 | 2.63-3.00 |
| **Subtotal O1-O6** | | **17.5** | 20 | **1.25-5.00** | **18.8-22.5** |
| O7 `builtin:s3` adopts the core (optional, D9) | 1 | 2 | 4 | 0.25-1.00 | 2.25-3.00 |
| **Total with O7** | | **19.5** | 24 | **1.50-6.00** | **21.0-25.5** |

The core is O1 to O3: 10.8 to 13.0. Per member after it: GCS 3.3 to 4.0 (O4), Azure 2.1 to 2.5 (O5), certification 2.6
to 3.0 shared.

Not in the number:

- **O2 also serves Iceberg.** About half of O2 (the converter and type map, about 3 build days) is the Avro-to-Arrow
  work the Iceberg connector needs. Built once here, it is charged here and not to Iceberg; if this document is not
  approved and Iceberg is, Iceberg carries it.
- **Real-account CI cost and setup** (D3) and wall-clock time waiting for Tier 1 sign-offs.
- **UNVERIFIED items** that can change a PR's build days: whether Azure stores the request `Content-MD5` (decides
  whether idempotent create is live on Azure), real-service conditional create under HNS (refused until known), the
  SAS and IAM permissions a conditional create and the protection reads need, whether the pin object's generation and
  ETag behave as assumed under tiering and restore (`TestExternalState_PinIdentity_*`), and the `arrow-go` / hamba
  reachability check. A failing check changes the design in the PR that finds it.
- **The Kafka Connect GCS and Azure sink parity matrices** are in O6 as docs; the `migrate` rule data that consumes them
  is the migration lane's work.

The v0.23 plan sized GCS and Azure at "M each after the core", with the core designed first. This estimate agrees on
shape: core first (O1 to O3), then one backend each (O4, O5), certification last (O6).

## Related

- `ROADMAP.md`: v0.23, "Catalog: GCS and Azure Blob with Parquet, as object-storage family members alongside S3"
- `docs/catalog-inventory.md` (labs GCS and Azure sources; the Parquet row of the Benthos mapping)
- `20261203-v023-catalog-plan.md` (family cores decision; cloud-credential decision)
- `20261203-iceberg-destination-beta.md` (shares `schemamap`, the Arrow stack and the duplicate-window question)
- `20261014-s3-sink-parity.md` (layout, partitioners, write-count pattern this document generalizes)
- `20261012-builtin-connector-ambient-credentials.md`, `20261022-dial-guard-through-context-dialer.md`
- `20261103-archv2-destination-batch-timing.md`, `20260823-avro-codec-archived-decoder-advisories.md`
- `ConduitIO/conduit-connector-s3` (`be25592`): s3#1034 (typed Parquet), s3#621 (deterministic names), s3#1066,
  s3#1069, s3#1080
- Sources cited: `google/go-cloud` `blob`, `s3blob`, `gcsblob`, `azureblob`; `googleapis/google-cloud-go` `storage`
  v1.71.1; `Azure/azure-sdk-for-go` `sdk/storage/azblob`; `Azure/Azurite` 3.38.0; `fsouza/fake-gcs-server`;
  `apache/arrow-go` v18.9.0; Google Cloud Storage and Azure Storage documentation pages named in the tables
