# Object-storage family: GCS and Azure Blob destinations with typed Parquet

## Summary

Two new standalone destination connectors, `conduit-connector-gcs` and `conduit-connector-azure-blob`, join the
S3 destination as members of one object-storage family. They share one core, extracted from
`ConduitIO/conduit-connector-s3`: the formats, the partitioners, the object-naming scheme, and (most important)
the batch-to-object write loop that decides how many records a `Write` may report as stored. A backend contributes
only what differs: the client, authentication, the "create this object only if it does not exist" call, and error
classification.

Four decisions:

1. **A Go module, `conduit-objectstore`, holds the core.** Shared by three connectors, so the interface at its
   seam (`Store`) has three real implementations.
2. **The commit point is one conditional create.** An object is durable when `PutIfAbsent` returns success, which
   on all three stores is a single atomic, conditional request (or a finalized upload). `Write` returns, and the
   engine acks, after every object of the batch is stored. No private buffer behind the engine.
3. **Typed Parquet through `arrow-go`'s `pqarrow`**, replacing `xitongsys/parquet-go` for new layouts. Columns come
   from the record's attached schema, never from inference. The existing `opencdc` layout stays the S3 default.
4. **Idempotent create.** When the conditional create reports "already exists", the connector compares the stored
   object's size and checksum with its own bytes. Identical: its earlier attempt, whose response was lost, did
   succeed, so the batch is stored and acked, with no duplicate object. Different: a real collision, `key_exists`.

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
  gocloudstore/ Store over gocloud.dev/blob (GCS, Azure)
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
    // AlreadyIdentical: an object exists whose size and checksum equal body's (an earlier attempt of this write).
    // ErrKeyExists:     an object exists with different content.
    PutIfAbsent(ctx context.Context, key string, body []byte, o Options) (Outcome, error)
    Rules() KeyRules // max length, max segments, forbidden suffixes and prefixes
}
```

Three implementations from day one: S3 (native AWS SDK, as today), GCS and Azure (both over `gocloud.dev/blob`,
which owns the conditional-write plumbing verified above, with the client built by us so that credentials,
endpoint rules and timeouts stay under our control; D1).

The S3 connector keeps its own SDK use. The first PRs create the core by lifting code from S3; S3 adopts the core in
a later, separate Tier 1 PR behind golden tests, so GCS and Azure are not blocked on a change to a built-in
connector.

### Commit point and ack

`Write(records)`:

1. `Encoder.Check` each record in batch order; the first refused record bounds the batch (`limit`).
2. Group records `[0, limit)` by `(directory, schema fingerprint)`, in first-appearance order.
3. Split each group into objects at the rollover bounds (below).
4. For each object, encode and call `PutIfAbsent`. Sequential, in first-appearance order.
5. Return `n = min { index(r) : r not durably stored }`, with the refusal error if any.

```go
// Invariant 1: report as stored only records whose object PutIfAbsent confirmed (Created or AlreadyIdentical).
// guard: stored-count-is-min-unstored-index tests=TestWriterProperty_StoredPrefix
```

Commit on each store:

| Store | One request or finalized upload | Atomic visibility | Conflict answer |
| --- | --- | --- | --- |
| S3 | `PutObject` with `If-None-Match: *` | yes | 412; 409 `ConditionalRequestConflict` (transient) |
| GCS | `Writer.Close()` with `DoesNotExist` | the object exists only after `Close` succeeds | 412 |
| Azure | `Put Blob` (<= 256 MiB) or `Put Block List` with `If-None-Match: *` | uncommitted blocks are not part of the blob | 409 `BlobAlreadyExists`, or `ConditionNotMet` |

Objects above the single-request limit are not a goal of the beta: the rollover bound keeps every object well under
256 MiB, so the Azure path is always a single `Put Blob` and the block-list path is not exercised. If a record is
larger than the bound on its own, the connector fails it (`<family>.destination.record_too_large`) rather than
splitting a record or switching protocols.

### Idempotent create

A conditional create can fail with "already exists" because the client's earlier attempt succeeded and its response
was lost, then the SDK retried it. The S3 connector documents this and nacks the batch, so the objects are duplicated
on redelivery (`writer/s3.go` `conditionalWriteError`: "the AWS SDK retried this writer's own PutObject after its
response was lost and the first attempt had succeeded").

The core instead reads back the object's size and checksum (GCS: `ObjectAttrs.CRC32C` and `MD5`; Azure: the stored
`Content-MD5`, which the connector sets on upload; S3: a `SHA-256` checksum requested on upload, an S3 change in the
adoption PR; whether every S3-compatible store returns it is **UNVERIFIED**) and compares them with its own.
Equal bytes under the connector's own unique key are the records the
connector was about to store, so acking is truthful whoever wrote them. Unequal is a genuine collision and fails
(`key_exists`). If the read-back itself fails, the write fails (nack): no guess.

This narrows, and does not remove, the duplicate window: a crash between a successful `PutIfAbsent` and the ack still
redelivers the batch under a new key.

### Rollover and file sizing

A `Write` produces, per group, one or more objects. Within a group, records are encoded in order and a new object
starts when the next record would push the encoded size estimate past `file.maxBytes` (default 128 MiB uncompressed
for Parquet, 64 MiB for line formats) or the object holds `file.maxRecords`. The estimate for Parquet is the Arrow
batch's buffer size, checked per row group; the bound is deliberately conservative because the final size depends on
compression.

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
| `typed` | the record's `After` fields as top-level columns, plus `_conduit_op` (string) and `_conduit_ts` (timestamp, micros, UTC); optionally `_conduit_before` (a struct, `format.parquet.includeBefore`) | schema-attached pipelines; what a lake user wants |

Why top-level (flat) fields: it is what Kafka Connect's `ParquetFormat` produces, so a table over a migrated
pipeline's prefix keeps working, and it is what BigQuery, Athena and DuckDB expect. `_conduit_op` is always
present: without it a delete record (whose `After` is empty) is a row of nulls that looks like an insert, which is
silent mangling (invariant 6). In `typed` layout every non-key column is written `OPTIONAL` regardless of the Avro
type, because a delete row cannot fill them; this is a documented difference from the source schema. A payload field
whose name starts with `_conduit_` is refused at Open (`<family>.config.reserved_column`).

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
   Lost for S3: it would replace the AWS SDK path that already handles `ConditionalRequestConflict`, SSE-KMS
   errors, ambient-credential scrubbing and the dialer, which is Tier 1 behaviour we would then re-prove. Kept for
   GCS and Azure.
2. **Native SDKs for GCS and Azure** (`cloud.google.com/go/storage`, `azblob`). Finer control: exact error codes,
   checksum on upload, the block-list path. Costs two more bespoke classifiers. Not chosen for the beta, and kept as
   the escape hatch: `Store` hides the choice, and the conformance suite is the same either way (D1).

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
| Process killed mid-upload | no object; or a stored object not acked | redelivery |
| Memory: batch too large for the encoder | rollover bounds and `sdk.batch.size` cap it; a single record above the bound fails `record_too_large` | error code |
| Partition explosion (high-cardinality field) | one object per value per batch: many small objects | `objectstore_objects_per_write` histogram; README guidance |
| Clock stepped back | keys carry writer id and a counter; conditional create fails instead of overwriting | `key_exists` |
| Credentials expire or are revoked | write error; nack; stops with a coded error | `<family>.destination.auth` |

## External-state catalogue

What can happen to the store while Conduit is not looking, and the test for each. The conformance suite
(`conduit-objectstore/conformance`) runs the store-level cases against MinIO, fake-gcs-server and Azurite; the
connector-level tests run the full pipeline in each connector repository (`test/externalstate`). A case that cannot
be fixed yet stays as an expected failure (XFAIL); the runner fails when it starts passing.

| # | Case | Required behaviour | Test |
| --- | --- | --- | --- |
| 1 | Bucket or container deleted between runs | `bucket_missing` at Open; never created | `TestExternalState_BucketDeletedBetweenRuns` |
| 2 | Bucket or container deleted mid-run | write fails; nack | `TestExternalState_BucketDeletedMidRun` |
| 3 | Bucket recreated empty (same name) | writes proceed into the new bucket; the records are stored. Pre-existing history is the operator's act, and the connector holds no state to detect it | `TestExternalState_BucketRecreated` |
| 4 | Key the store forbids (Azure trailing `.`, over-long key, GCS reserved prefix) | `key_invalid` before any request, or `%2E` escape on Azure; never a changed key | `TestExternalState_KeyRules_*` |
| 5 | Object already exists at our key, different content | `key_exists`; nack; nothing overwritten | `TestConformance_PutIfAbsent_DifferentContent` |
| 6 | Object already exists at our key, same content (lost response) | `AlreadyIdentical`; ack; one object | `TestConformance_PutIfAbsent_LostResponse` |
| 7 | Two writers race for the same key | exactly one `Created`; the other `AlreadyIdentical` or `key_exists` | `TestConformance_PutIfAbsent_Race` |
| 8 | Upload aborted before finalize or commit (connection cut, process killed) | no object is visible; nothing acked | `TestConformance_AbortedUploadLeavesNoObject`, `TestKill_MidUpload` |
| 9 | Response lost after the store committed | as case 6 | `TestExternalState_ResponseLostAfterCommit` |
| 10 | Half-open connection, request hangs | context deadline; nack; no ack | `TestExternalState_HalfOpenConnection` |
| 11 | Credentials revoked or expired mid-run | `auth` error; nack; stop | `TestExternalState_CredentialsRevoked` |
| 12 | Permission reduced to read-only or delete-only | write error classified as `auth`; nack | `TestExternalState_PermissionRevoked` |
| 13 | Object overwritten or deleted by another process after we acked | not detectable by a stateless writer. Versioning, retention and object lock are the operator's controls, listed in the README. **XFAIL** | `TestExternalState_ObjectDeletedAfterAck` (XFAIL) |
| 14 | Bucket versioning or soft delete on | no effect on correctness; unique keys are never overwritten | `TestExternalState_VersioningEnabled` |
| 15 | Retention or immutability policy on the bucket | writes proceed; no deletes issued | `TestExternalState_RetentionPolicy` |
| 16 | Endpoint redirected to another host | redirect not followed across hosts; coded error | `TestExternalState_CrossHostRedirect` |
| 17 | Store restored from a backup or snapshot | restored objects are readable; objects acked after the backup are gone and the connector cannot know. Same XFAIL class as case 13 | `TestExternalState_StoreRestored` (XFAIL) |
| 18 | Schema version changes mid-run (compatible, then incompatible) | new object per version; incompatible follows policy | `TestExternalState_SchemaVersionChanged_*` |
| 19 | `external_account` or file-path credentials supplied | refused at Open with `ambient_credentials_unsupported` | `TestConfig_RefusesAmbientCredentials` |
| 20 | Hierarchical-namespace account (Azure) or HNS bucket (GCS) | key rules for HNS limits applied; behaviour of conditional create under HNS **UNVERIFIED** | `TestExternalState_HierarchicalNamespace` (runs on real accounts only) |

Cases 13 and 17 are carried as expected failures for a stated reason: a writer that keeps no durable state cannot see
an operator delete or restore what it already acked. They are not accepted by being documented; they need DeVaris's
written acceptance on the PR (D6), with the interim being the operator controls in the README (versioning,
retention, object lock). The precedent is the postgres external-state suite's "snapshot restore on one timeline".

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
- **External-state suite:** the catalogue, one named test per row.
- **Acceptance v2** per connector (`opencdc` layout and `typed`), in CI, before the registry label changes.
- **Guard mutation gate:** `// guard:` on stored-count-is-min-unstored-index, put-if-absent-not-overwrite,
  read-back-before-already-identical, key-rules-before-write, refuse-ambient-credentials, schema-per-object. Each
  mutant must be killed.
- **Benchmarks:** benchi configs for `typed` Parquet and `json`, per store, committed; the batch defaults are set from
  them.
- **Dependency gate:** `govulncheck` clean; `go mod why -m github.com/hamba/avro/v2` empty.

## Risk tier per PR

| PR | Scope | Tier | Why |
| --- | --- | --- | --- |
| O1 | Create `conduit-objectstore`: lift `format`, `partitioner`, `keys`, error taxonomy; S3 golden tests; the exact stored-count rule and its property test | **Tier 1** | Ack logic and serialization (invariants 1, 3) |
| O2 | `schemamap` (Avro to Arrow) and typed Parquet via `pqarrow`, `schema.on*` policies | **Tier 1** | Serialized format and invariant 6 |
| O3 | `Store` interface, `gocloudstore`, idempotent create, conformance suite | **Tier 1** | The commit point and what counts as stored |
| O4 | `conduit-connector-gcs`: config, credentials, wiring, chaos, external-state tests | **Tier 1** | First consumer of the core's ack logic on a new store, with the kill test |
| O5 | `conduit-connector-azure-blob`: same wiring on Azure | Tier 2 | All ack logic is in O1 and O3; this adds the client, credentials and error classification. Escalates to Tier 1 if it touches `Write` |
| O6 | Certification: acceptance v2, registry entries (`beta`), benchi, docs, `llms.txt`, runbooks, Kafka Connect GCS and Azure sink parity matrices | Tier 2 | Docs and certification |
| O7 | `builtin:s3` adopts the core, adds the SHA-256 read-back | **Tier 1** | Changes the write path of a built-in; golden tests are the gate. Optional for v0.23 |

Tier 1 PRs need human sign-off with fresh context, failure-mode analysis and a verdict at the head SHA.

## Open decisions for DeVaris

| # | Decision | Recommendation |
| --- | --- | --- |
| D1 | **Seam for GCS and Azure:** `gocloud.dev/blob`, or the native SDKs. | `gocloud.dev/blob` behind `Store`. The conditional create is implemented and classified in the three drivers (verified), the Azure driver records that `BlobAlreadyExists` is what the real service returns, and we keep control of the client. Switch a store to its native SDK only if the real-account suite finds a gap. |
| D2 | **Credentials for standalone connectors:** explicit only, or build ambient support for standalone first (#3043). | Explicit only for the beta. Do not build a second ambient-credentials policy for plugins in this item. |
| D3 | **Cloud accounts for CI:** real GCS and Azure accounts, cost cap, repository secrets, scheduled and same-repo-PR runs. | Approve one account each with a cap. Without them the connectors cannot leave "emulator-tested", and the `beta` label must say so. Same decision as the v0.23 plan's item 3. |
| D4 | **Avro `enum` mapping:** string with symbols in field metadata (proposed), or refuse. | String. Refusing blocks common schemas; the symbol list in metadata keeps the information. Revisit if a reader needs a dictionary type. |
| D5 | **Duplicates after a crash** (one batch window) are the at-least-once floor, not the October rule's duplicate gap. | Confirm. Same question as the Iceberg document. The alternative needs offset-based names (s3#621) that a generic destination cannot have. |
| D6 | **Accept cases 13 and 17 as XFAIL** (objects deleted or restored after ack; a stateless writer cannot know). | Accept in writing on the PR that lands the suite, with the README controls as the interim. |
| D7 | **`typed` layout defaults:** flat `After` fields plus `_conduit_op` and `_conduit_ts`, `_conduit_before` opt-in. | Yes. Flat matches Kafka Connect and every reader; the op column is what makes deletes visible. |
| D8 | **Where the new connectors live:** new `ConduitIO` repositories named `conduit-connector-gcs` and `conduit-connector-azure-blob` (proposed), with the labs source repositories left alone. | New repositories. The labs repos are sources, differently named (`google-cloudstorage`, `azure-storage`), and the Azure source is flaky in CI (v0.23 plan). Adopt or retire the sources separately. |
| D9 | **O7 in v0.23 or later.** | Later unless there is slack. The core is useful without it, and the cost of waiting is three copies of the lifted code for one release, with the golden tests keeping them honest. |

## Effort estimate

Agent-days. Model: **build days** plus review rounds, **4 per Tier 1 PR and 2 per Tier 2 PR, 0.5 to 2 hours per
round**, one agent-day = 8 hours. Review days are 0.25 to 1.00 for Tier 1 and 0.13 to 0.50 for Tier 2. Build days are
the author's estimate with no padding; what could move them is listed after the table.

| PR | Tier | Build (d) | Review rounds | Review (d) | Total (d) |
| --- | --- | --- | --- | --- | --- |
| O1 core module, lifted code, goldens, exact stored-count rule | 1 | 3 | 4 | 0.25-1.00 | 3.25-4.00 |
| O2 Avro to Arrow, typed Parquet, schema policies | 1 | 6 | 4 | 0.25-1.00 | 6.25-7.00 |
| O3 `Store`, gocloud backend, idempotent create, conformance suite | 1 | 3 | 4 | 0.25-1.00 | 3.25-4.00 |
| O4 GCS connector | 1 | 5 | 4 | 0.25-1.00 | 5.25-6.00 |
| O5 Azure connector | 2 | 4 | 2 | 0.13-0.50 | 4.13-4.50 |
| O6 certification, registry, benchi, docs, parity matrices | 2 | 4 | 2 | 0.13-0.50 | 4.13-4.50 |
| **Subtotal O1-O6** | | **25** | | **1.25-5.00** | **26.3-30.0** |
| O7 `builtin:s3` adopts the core (optional, D9) | 1 | 3 | 4 | 0.25-1.00 | 3.25-4.00 |
| **Total with O7** | | **28** | | **1.50-6.00** | **29.5-34.0** |

Per member after the core, the incremental cost of a backend is the connector PR plus its share of certification:
GCS about 5.3 to 6.0 (O4), Azure about 4.1 to 4.5 (O5), certification 4.1 to 4.5 shared. The core is O1 to O3:
12.8 to 15.0.

Not in the number:

- **O2 also serves Iceberg.** About half of O2 (the converter and type map, about 3 build days) is the Avro-to-Arrow
  work the Iceberg connector needs. Built once here, it is not charged to Iceberg; if this document is not approved
  and Iceberg is, Iceberg carries it (3.25 to 4.00 days there).
- **Real-account CI cost and setup** (D3) and wall-clock time waiting for Tier 1 sign-offs.
- **UNVERIFIED items** that can change a PR's build days: real-service behaviour of conditional create under HNS
  (case 20), the `gocloud` Azure writer's behaviour at the 256 MiB boundary (avoided by the rollover bound), the
  `arrow-go` / hamba reachability check, and the SAS and IAM permissions a conditional create needs. A failing
  check changes the design in the PR that finds it.
- **The Kafka Connect GCS and Azure sink parity matrices** are in O6 as docs; the `migrate` rule data that consumes
  them is the migration lane's work.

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
