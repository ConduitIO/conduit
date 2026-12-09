# Vector destination family: a shared core, Qdrant, Turbopuffer, LanceDB, and Pinecone and pgvector on the same rules

## Summary

**Status: Proposed (2026-12-08).** Design only. No connector code until DeVaris decides the items in _Open decisions_.
Requested by DeVaris on 2026-12-08.

Roadmap items touched: v0.24 "Qdrant destination" (`ROADMAP.md`, "Not before this release: Qdrant destination (a new
build; the repository is empty)"), v0.28 "certify Pinecone from labs; build a Turbopuffer destination", the
"Keep your RAG index fresh" template line (v0.20), and a new item, LanceDB. Risk tier of this document: Tier 2 (docs
only). Per-PR tiers are in _Risk tier per PR_.

Five decisions:

1. **One vector-family core, built first as `internal/vectorcore` in the Qdrant repository, extracted to its own module
   (`github.com/conduitio/conduit-vectorcore`) when the second real consumer starts.** It owns what is the same for
   every store and is where data is lost or mangled when it is done twice: vector decoding and validation (dimension,
   NaN, infinity, missing), key and id derivation, one-operation-per-key folding of a batch, the ack rule, retry and
   backoff classification, rate limiting, payload mapping, and the stale-chunk sweep. A store contributes a
   four-method `Store` interface and its own error classification. Only a fake store and the pgvector destination
   exist today, and CLAUDE.md says an interface earns its existence with two real implementations, so the module
   is not published (and no API is promised) until Qdrant has proven the shape and a second real store is about to
   import it (extraction PR E1, before pgvector adoption or Turbopuffer).
2. **Qdrant first** (v0.24, container-tested, `qdrant/qdrant:v1.20.3`, official Go client over gRPC), as the first
   implementation of the core. Every Qdrant behaviour this design depends on was run against that image on
   2026-12-08 and is cited as such.
3. **Turbopuffer next, pulled from v0.28 to v0.25.** Its API is a clean fit (atomic batched upsert, deletes by id and
   by filter, conditional writes, an official MIT Go client). It has **no emulator and no self-hosted edition**, so it
   cannot be tested without an API key and a budget cap from DeVaris, which are not provisioned. Without them it is
   **unverified and cannot be marked supported**.
4. **LanceDB: a Go connector on the official `lancedb/lancedb-go` bindings, as a beta, with a hard platform gate;
   Rust on the Conduit Rust SDK as the GA path.** `lancedb-go` exists and is official, but it is a `v0.2.x` preview
   that loads a native library at runtime, needs glibc 2.35 or newer, and **the Conduit image is Alpine (musl)**. So
   the Go path works for the standalone binary on glibc hosts and not in the official container image. That is an
   explicit refusal at Open, not a surprise. See _LanceDB_.
5. **Pinecone is rebuilt on the core, not certified from labs**, and **pgvector adopts the core** to close three gaps
   found in its current code. Weaviate and `openai-vectorstore` stay in labs and are out of the family.

Six findings from reading the code and running the stores shape the design:

1. **The existing pgvector destination does not write the chunk text**
   (addresses `ConduitIO/conduit-connector-pgvector#40`). `queueUpsert` writes the key, the vector, the
   record metadata as JSONB and `source_key`, and nothing else (`conduit-connector-pgvector@334d594`,
   `destination.go:291-380`; `buildMetadata` writes only `rec.Metadata`, `destination.go:537`). Its own comment says
   "configurable field selection and typed mapping is a later slice". A RAG consumer that retrieves a chunk gets a
   vector and offsets, and must join back to the source table. Payload field selection is therefore in the core, for
   every store.
2. **An update that shrinks a document leaves stale chunks**
   (addresses `ConduitIO/conduit-processor-ai#8`). `ai.chunk` re-emits a delete only for a tombstone and
   emits `ai.chunk.index`, `ai.chunk.offset`, `ai.chunk.length` and `ai.chunk.source_key` per chunk, but **no chunk
   count** (`conduit-processor-ai@6224a5e`, `chunk/doc.go:92-104`, and a grep of every `ai.*` metadata key in the
   repository). pgvector's `source_key` fan-out runs on delete only. A document edited from 10 chunks to 7 leaves
   chunks 7 to 9 in the index, retrievable and wrong. This is a silent staleness gap in the shipped RAG path, so by the
   October rules it is fixed, not documented: the chunker emits the count and the core sweeps (see _Stale-chunk sweep_).
3. **Today a bad record fails the whole batch**
   (addresses `ConduitIO/conduit-connector-pgvector#41`). pgvector `Write` returns `n = 0` with an error for the first invalid
   record anywhere in the batch (`destination.go:233-250`, the dimension guard at `:318-326`). Under the SDK contract the
   tail of a short write is nacked with the same error (`conduit-connector-sdk@9e2ad54`, `destination.go:536-546`:
   `ackFn(batch[:n], nil)`, then `ackFn(batch[n:], err)`), so under a DLQ policy valid records are dead-lettered beside
   the bad one. Nothing is lost and nothing is silent, but a single NaN poisons a batch. The core validates the batch
   before the first write and returns the longest valid prefix, which bounds the damage to the tail after the first bad
   record (still UNVERIFIED for arch-v2; see _Poison records_).
4. **NaN and infinity are rejected by pgvector, and by nothing else in the connectors.** On `pgvector/pgvector:pg17`
   (extension 0.8.7), `select '[1,NaN,3]'::vector` is `ERROR: NaN not allowed in vector`, `'[1,Infinity,3]'` is
   `infinite value not allowed in vector`, and inserting two dimensions into `vector(3)` is `expected 3 dimensions, not
   2` (run 2026-12-08). The pgvector connector's `ParseVector` does not check for either (`internal/vector.go`), so
   the first NaN reaches Postgres and surfaces as a raw `write_failed`. Qdrant's JSON API cannot carry NaN at all
   (`Format error in JSON body`, run 2026-12-08), but its gRPC API takes `float` and **the behaviour with NaN over gRPC
   is UNVERIFIED**; the core refuses non-finite values before any store sees them.
5. **Turbopuffer fails a write that repeats an id** (`HTTP 400`, `write` docs), **Qdrant keeps the last occurrence**
   (run 2026-12-08: two points with id 5 in one request, `payload.v` is 2 afterwards). A batch that carries two
   changes to one key is therefore an error on one store and last-write-wins on another. The core folds to one
   operation per key, in order, before the store sees the batch.
6. **Pinecone Local is end of life** ("has reached end of life and is no longer available", Pinecone 2026 changelog).
   Pinecone can only be tested against a real project. Turbopuffer and Pinecone share the same CI decision (D3).

## Problem

Conduit's AI-pipeline story is `CDC -> ai.chunk -> ai.embed -> vector store`. One store is shipped (pgvector,
`v0.1.1`, the required `rag-e2e` check). Three more are on the roadmap, and each is a separate team of decisions that
the first one already got partly wrong or left open:

- **Qdrant**: `ConduitIO/conduit-connector-qdrant` holds a README and a licence (`docs/catalog-inventory.md`, "placeholder").
- **Pinecone**: `conduitio-labs/conduit-connector-pinecone` exists (`@e2a417d`, `v0.2.0`, 2024-09-18) on connector SDK
  `v0.12.0` and `go-pinecone v1.1.1`. It validates no dimension at Open, takes the vector from a JSON payload with
  `json.Unmarshal` and no finiteness check, has no source-key fan-out delete, and batches by consecutive operation
  type (`batches.go:161-200`).
- **Turbopuffer**: nothing exists.
- **LanceDB**: nothing exists, and it is the first store in this family that is a file format on object storage rather
  than a server.

Building each from scratch repeats the same twelve decisions with the same chance of getting each wrong: what is a key,
what happens to a wrong-length vector, what is acked when, what retries, and what a re-delivered batch does. CLAUDE.md
gives the bar for these (fail fast at Open with a coded error, never drop silently, invariants 1, 3 and 6) and the
workflow for them ("AI-pipeline components": pluggable provider, batching, rate limits, upsert semantics, dimension
validation at pipeline start, "every AI component ships with a working RAG-sync template update").

## Constraints

- **Invariants 1, 3 and 6** (CLAUDE.md). `Write` returns, and so the engine acks, only after the store has confirmed the
  write durably. A path that could drop a record is a data-loss bug. A wrong-length, non-finite or missing vector is
  refused with a coded error, never coerced, truncated, padded or skipped.
- **October rules.** Fail closed where the state of an external resource cannot be told; catalogue external-state
  failures with a test each; no "documented limitation" for data loss or exposure; every data-path guard marked
  `// guard: <name> tests=<regexp>`.
- **No speculative generality.** An interface earns its place with two real implementations or a design doc saying why.
  The `Store` interface here has four methods, each used by every consumer, and the vectors are not abstracted beyond
  `[]float32`.
- **No vendor privilege** and **no enterprise gating** (CLAUDE.md, "Things to never do"): every store is a plain
  standalone destination in the same shape, Apache-2.0.
- **Errors are API**: stable code, failing config path, suggested fix. The namespace is shared with the AI subsystem:
  `ai.vector_dimension_mismatch` is already used by pgvector and by the AI design (`20260724-ai-pipeline-components.md`
  section 9) and keeps its name.
- **No new engine, protocol or SDK change.** The protocol is `conduit-connector-protocol` v3 and breaking-change
  territory. Everything here is connector-side. Where a better outcome needs a per-record result from `Write`, it is
  a question, not a plan (see _Poison records_).
- **Claims need evidence.** A premise about an external system is from a real run or from the vendor's public
  documentation, with the URL and the date. Anything else is marked UNVERIFIED.

## Verified premises

All pages fetched 2026-12-08 unless a run is named. "Run" means executed in this design session on the stated image.

| Premise | Evidence |
| --- | --- |
| Qdrant `v1.20.3`: a request whose second point has the wrong dimension is rejected **whole**: `Wrong input: Vector dimension error: expected dim: 4, got 3`, and the collection count stays 0 (the first, valid point is not applied) | Run, `qdrant/qdrant:v1.20.3` (server `1.20.3`, commit `0e7061a`) |
| Qdrant: a point id must be a `uint64` or a UUID; the string `abc` is `value abc is not a valid point ID`. A missing `vector` is `missing field vector`. Deleting an id that does not exist completes with `status: completed` (deletes are idempotent) | Run, same image |
| Qdrant: two points with one id in one request are both accepted and the last wins | Run, same image |
| Qdrant: `update_filter` makes an upsert conditional on the stored point (an upsert with `range: v > 5` against a stored `v = 2` left the point unchanged). `update_mode: insert_only` ignored an upsert of an existing id | Run, same image. Docs: "All update operations ... support configurable pre-conditions based on filters", `https://qdrant.tech/documentation/manage-data/points/index.md` |
| Qdrant: collection `metadata` can be set at creation and changed with `PATCH /collections/{c}`, and is returned by `GET /collections/{c}` | Run, same image. This is what the collection pin uses |
| Qdrant: deleting a collection and recreating it with another size is visible to the next write as `expected dim: 8, got 4`. A recreation with the **same** size is not visible to a write | Run for the first (same image). The second follows from the first and from the response shape; no identity is returned except through the collection metadata |
| Qdrant: points ids are `uint64` or UUID; "All APIs in Qdrant, including point loading, are idempotent"; updates are applied in the background, eventually consistent, and `wait=true` returns "only after the operation is finished" | `https://qdrant.tech/documentation/manage-data/points/index.md`. gRPC clients expose `Wait` on the upsert request |
| Qdrant Go client: `github.com/qdrant/go-client`, release `v1.20.3` (2026-11-27), matching the server | GitHub releases API, 2026-12-08 |
| pgvector `0.8.7`: NaN and infinity rejected, wrong dimension rejected (see Finding 4) | Run, `pgvector/pgvector:pg17`, PostgreSQL 17.12 |
| Turbopuffer: upsert overwrites "an entire document"; "If the same document ID appears multiple times in the request, the request will fail with an HTTP 400 error"; ids are "unsigned 64-bit integers, 128-bit UUIDs, or strings up to 64 bytes"; a namespace name matches `[A-Za-z0-9-_.]{1,128}` | `https://turbopuffer.com/docs/write` |
| Turbopuffer: "All writes in an upsert are applied simultaneously" (atomic batch); "Writes are committed to object storage upon successful return by turbopuffer's API" (durable); conditional writes "evaluate their condition atomically with writing" | `https://turbopuffer.com/docs/guarantees` |
| Turbopuffer: `upsert_condition` / `delete_condition` with `$ref_new`, evaluated per document, billed as a query and a write; `create_namespace: false` returns 404 if the namespace does not exist; a namespace is otherwise created implicitly by the first write | `https://turbopuffer.com/docs/write` |
| Turbopuffer: vector attribute type `[N]f32` / `[N]f16` / `[N]i8`, "Elements of a vector attribute must have the same number of dimensions", a namespace has up to 8 vector columns and "can't change after you create the namespace"; an attribute type cannot be changed in place (HTTP 400) | `https://turbopuffer.com/docs/schema` |
| Turbopuffer limits: 512 MB per upsert batch, max 10k writes/s and 32 MB/s per namespace, dense vectors up to 10,752 dimensions, backpressure `HTTP 429` when unindexed data exceeds 2 GB or 1M rows | `https://turbopuffer.com/docs/limits`, `/docs/write` (`disable_backpressure`) |
| Turbopuffer auth: `Authorization: Bearer <API_KEY>`; errors are `{"status":"error","error":"..."}`; `429` on writing too fast | `https://turbopuffer.com/docs/api-overview` |
| Turbopuffer testing guidance: "we suggest hitting production turbopuffer" with a random namespace per test, deleted afterwards. Self-hosting is **BYOC only**: a commercial deployment into the customer's cloud account run on Kubernetes with turbopuffer's control plane. **There is no emulator and no open-source self-hosted edition in the docs** | `https://turbopuffer.com/docs/testing`, `https://turbopuffer.com/docs/byoc` |
| Turbopuffer Go client: `github.com/turbopuffer/turbopuffer-go/v2`, MIT, `v2.10.0` (2026-10-21), retries connection errors, 408, **409**, 429 and 5xx automatically (README `Retries`; the README says "4 times by default" in prose and "default is 2" in a code comment, so the real default is UNVERIFIED) | GitHub API and README, 2026-12-08 |
| Pinecone: 1,000 records or 2 MB per upsert batch, max dense dimension 20,000, record id up to 512 characters. **Pinecone Local is end of life.** Go SDK `v7.0.0` targets API `2026-07` (the Documents API); `v6` targets `2026-04`. Labs connector uses `go-pinecone v1.1.1` | `https://docs.pinecone.io/reference/api/database-limits/operation-limits`, `https://docs.pinecone.io/release-notes/2026`, `go.mod` of the labs repository |
| LanceDB: an official Go SDK exists, `github.com/lancedb/lancedb-go`, Apache-2.0, `v0.2.0` (2026-11-30) and `v0.2.1-preview.1` (2026-11-30), 64 stars. It "loads the published `lancedb-c` shared library at runtime", `CGO_ENABLED=0`, Linux amd64/arm64 and Windows and macOS Apple Silicon, "Intel macOS is not supported", Linux libraries "require **glibc 2.35 or newer**". It exposes merge insert, optimize, time travel, schema evolution, and a DynamoDB commit handler via `s3+ddb://` | `https://github.com/lancedb/lancedb-go` (README), GitHub releases API |
| Lance S3 commit safety: "Safe concurrent writes through `s3://` require the store to atomically enforce create-only `PutObject` requests with `If-None-Match: *`. Some S3-compatible stores, including Garage, accept this header but ignore the condition ... Concurrent writers can then both report success while silently losing acknowledged data. **Lance does not check whether the store enforces this condition**" | `https://lance.org/guide/object_store` |
| Lance commit protocol: manifests are immutable versions committed with put-if-not-exists or rename-if-not-exists; an external manifest store (DynamoDB) is the alternative for stores without it | `https://lance.org/format/table/transaction` |
| Lance `merge_insert`: with several source rows matching one key "the behavior is undefined. Currently this causes multiple copies of the row to be created"; `conflict_retries` default 10; `commit_retries` default 20; a default 30 s timeout enforced after the first attempt | `https://docs.rs/lancedb/latest/lancedb/table/merge/struct.MergeInsertBuilder.html`, `https://docs.rs/lance/latest/lance/dataset/write/merge_insert/struct.MergeInsertBuilder.html` |
| Lance `merge_insert` has **had duplicate-key bugs under concurrency**, three closed in November 2026 and one open: #10604 (a scalar index on the declared primary key turns the uniqueness check off, closed 2026-11-02), #10659 (stale handle after cleanup, closed), #6018 (concurrent merge_insert without primary-key metadata, open) | `https://github.com/lance-format/lance/issues/10604`, GitHub issues search 2026-12-08. The Lance version that `lancedb-go v0.2.0` embeds, and whether it contains the fixes, is **UNVERIFIED** |
| LanceDB cleanup: `cleanup_older_than` defaults to 7 days, the latest version is never removed, tagged versions are kept; `optimize()` runs compaction and cleanup in embedded mode | `https://docs.lancedb.com/enterprise/v1-16-1/maintenance/cleanup` |
| MinIO supports `If-None-Match` on `PutObject`, `CopyObject` and `CreateMultipartUpload` (AIStor docs); the community server fixed a multipart conditional case in September 2025 (`minio/minio#21567`). Whether the **current community MinIO image enforces it on the paths Lance uses** is **UNVERIFIED**, and Lance does not check | `https://docs.min.io/aistor/developers/s3-api-compatibility`, `https://github.com/minio/minio/commit/07c3a42` |

## Inventory

Checked 2026-12-08 against `ConduitIO` and `conduitio-labs` (memory rule: inventory before proposing builds).

| Repository | State | Verdict |
| --- | --- | --- |
| `ConduitIO/conduit-connector-pgvector` | `v0.1.1`, active (pushed 2026-12-07), SDK `v0.18.2`, ~2,750 lines, required `rag-e2e` | **Extend and adopt the core.** Keep the repository, config names and codes; replace the validation, fold and ack code with the core in one behaviour-preserving Tier 1 PR; add payload fields (Finding 1) and the sweep (Finding 2) |
| `ConduitIO/conduit-connector-qdrant` | README and licence only | **Build**, on the core. The first consumer |
| `conduitio-labs/conduit-connector-pinecone` | `v0.2.0` (2024-09-18), SDK `v0.12.0`, `go-pinecone v1.1.1` (legacy vectors API), no dimension check, no fan-out delete | **Rebuild on the core in `ConduitIO`** (transfer precedent: `mysql`, `elasticsearch`), reusing its namespace-template and batch-splitting ideas. "Certify from labs" is not available: it cannot pass the bar it would be certified against |
| `conduitio-labs/conduit-connector-weaviate` | `v0.1.1` (2024-11-13), `licenseInfo` null, one object per call, vector taken from a metadata string, no dimension check, CI failure in the inventory | **Leave in labs; not in the family.** If demand appears, rebuild on the core with Weaviate's batch API. No roadmap line, so no plan |
| `conduitio-labs/conduit-connector-openai-vectorstore` | `v0.1.0` (2024-12-11), deps-only | **Leave; out of scope.** OpenAI vector stores ingest files and embed server-side, there is no client-supplied vector, so the core's contract does not apply |
| `conduitio-labs/*` turbopuffer, lancedb | none (searched by name, 2026-12-08) | **Build** |
| `ConduitIO/conduit-processor-ai` | `ai.chunk`, `ai.embed` at `6224a5e` | **Extend**: `ai.chunk` emits `ai.chunk.count` (Finding 2). Additive metadata |
| `ConduitIO/conduit-sdk-rust` | exists (preview, pushed 2026-12-03), Phases 0 to 4 of `20261203-rust-sdk-preview.md` not all merged | **Dependency** of the LanceDB GA path, not of anything else |
| `ConduitIO/conduit-connector-sdk-python` | active, protocol v2 only (ROADMAP v0.24 and #3512) | **Not a candidate** for LanceDB (see _LanceDB_) |

## Decision

### 1. The core: where it lives and why

**Decision: internal first, extract at the second real consumer.** V1 lands as `internal/vectorcore` in
`ConduitIO/conduit-connector-qdrant`, with the `storetest` suite and `fakestore` beside it, and no API promise. PR E1
moves it, unchanged, to `ConduitIO/conduit-vectorcore` (Go module `github.com/conduitio/conduit-vectorcore`,
Apache-2.0, semver, tagged) when pgvector adoption (G1) or Turbopuffer (T1) is about to start, whichever is first. This
follows the HTTP family core, which stayed inside its connector until a second consumer existed
(`20261203-http-webhooks-family-core.md`). Why not a module now: today there is one real store implementation to
design against (Qdrant, not yet written) plus the pgvector code that is read, not shared. A published module would
freeze an interface (and its error codes) that one consumer has not tested, and would have to ship semver-breaking
changes while Qdrant finds the mistakes. Why not a multi-connector repository: every connector is its own repository
and registry entry (`20260724-ai-pipeline-components.md`, section on repos).

The cost is one extraction PR and one rule while the core is internal: nothing outside the Qdrant repository imports it,
and `storetest` is written against the `Store` interface only, so E1 is a move and an import-path change.

What the core contains, and what it does not:

```text
conduit-vectorcore/
  config.go      embeddable Config (vector.*, key.*, payload.*, batch.*, retry.*, rate.*, sweep.*)
  decode.go      record -> Point: vector extraction, dimension, finiteness, id and key derivation
  fold.go        one operation per key per batch, with sweep barriers
  write.go       Writer: validate -> fold -> store calls -> (n, err) for sdk.Destination.Write
  retry.go       backoff with jitter, Retry-After, classification, rate limiter
  errors.go      coded errors (ai.* shared, vector.* family)
  store.go       the Store interface (below)
  storetest/     the conformance suite every Store must pass (run in each connector's CI)
  fakestore/     an in-memory Store with fault injection, used by the core's own tests
```

The `Store` interface, four methods:

```go
type Store interface {
    // Open checks the target and returns what it found. It never creates unless
    // asked to (config), and it returns a coded error for a missing, replaced or
    // mismatched target.
    Open(ctx context.Context) (Target, error)
    // Upsert writes points; every point has a distinct Key. nil means the store has
    // durably confirmed all of them. On error, any subset may have been applied
    // (Turbopuffer applies a request atomically, a Qdrant request and a Pinecone batch are
    // not documented to, pgvector uses a transaction), so the caller treats every
    // point as possibly applied and relies on idempotent replay, never on "none applied".
    Upsert(ctx context.Context, pts []Point) error
    // Delete removes points by key. A key that does not exist is not an error.
    Delete(ctx context.Context, keys []Key) error
    // DeleteBySource removes every point whose source key is sk, except those whose
    // chunk index is below keepBelow (keepBelow is zero to remove all). It is the sweep.
    DeleteBySource(ctx context.Context, sk string, keepBelow int) error
}
// Target reports Dimension (0 if the store does not fix one), MaxBatchPoints, MaxBatchBytes,
// IDKind (string, uuid, uint64) and the pin it found.
```

Each store maps `Key` to its id kind: pgvector `text`, Turbopuffer a string up to 64 bytes (longer keys are refused,
not truncated or hashed silently; `key.hash: sha256` is an explicit setting), Pinecone a string up to 512 characters,
Qdrant a UUID derived as UUIDv5 over a fixed namespace of the key bytes, with the original key stored as the payload
field `conduit_key` (a Qdrant id cannot be an arbitrary string, run 2026-12-08). The derivation is part of the
connector's contract and never changes (a changed derivation orphans every stored point).

**Why this is not speculative.** The interface is exactly the set of calls all four consumers make; the vector type is
`[]float32`; there is no query side, no collection management beyond the optional create at Open, and no DSL. If a
store needs something outside the four methods it is that connector's code, not a fifth method. The conformance
suite (`storetest`) is what makes the abstraction pay: one set of behavioural tests (idempotent retry, fold,
delete of a missing key, wrong-dimension refusal at Open and per record, sweep) that every connector runs against its
real store in its own CI.

### 2. Configuration (names are proposals, fixed in PR V1)

| Setting | Default | Meaning |
| --- | --- | --- |
| `vector.field` | `.Payload.After.vector` | The field holding the vector (the `ai.embed` default `outputField`). A native array of numbers; `[]float32`, `[]float64`, `[]any` and base64 little-endian float32 `bytes` are accepted, every other type is refused |
| `vector.dimension` | required | The dimension the pipeline produces. Compared with the store's at Open |
| `vector.zero` | `refuse` | An all-zero vector: `refuse` or `allow`. A zero vector has no direction under cosine, so it never matches (a silent miss, invariant 6); refused by default |
| `key.source` | `record.key` | The key is the record key. `key.hash: sha256` is an explicit opt-in for stores with short ids |
| `payload.fields` | none | Payload fields copied into the store's payload or attributes, by path (`.Payload.After.text`). **This is the missing text field (Finding 1).** A listed field that is absent in a record is a coded error, not an omission |
| `payload.metadata` | `ai.*`, `opencdc.collection` | Record metadata keys copied, by glob. `*` copies all (what pgvector does today) |
| `source.key`, `chunk.index`, `chunk.count` | `ai.chunk.source_key`, `ai.chunk.index`, `ai.chunk.count` | Metadata keys for the fan-out delete and the sweep |
| `batch.size`, `batch.delay` | store-specific | Passed to the SDK's batch middleware. The core additionally splits at the store's limits (`MaxBatchPoints`, `MaxBatchBytes`) |
| `retry.max`, `retry.min`, `retry.max_backoff` | 5, 200 ms, 30 s | Bounded; see _Retry_ |
| `rate.rps` | 0 (off) | Client-side limiter for stores with documented per-namespace limits |
| `sweep.allowStale` | `false` | Loud opt-in: run without `ai.chunk.count` and accept that a shrinking update leaves stale chunks (see _Stale-chunk sweep_). Logs at `warn` on every Open. Not for new pipelines |
| `writer.id` | empty | Written on every point as the payload field `conduit_writer`. Empty means single writer. Required when `collection.shared` / `namespace.shared` is set; the sweep and the fan-out delete then filter on `source_key` **and** `conduit_writer`, so two pipelines sharing a collection cannot delete each other's chunks |

### 3. Decode and validate (invariant 6)

Every record is decoded and validated **before any record of the batch is sent**. A record is refused, with a coded
error and its config path, when:

| Condition | Code | Notes |
| --- | --- | --- |
| no vector at `vector.field` | `ai.vector_missing` (kept `pgvector.missing_vector_field` as an alias for one release) | An update that deletes the vector is not a no-op |
| wrong type or non-numeric element | `ai.vector_invalid` | |
| length differs from `vector.dimension` | `ai.vector_dimension_mismatch` | Existing code, same text |
| any element NaN, +Inf or -Inf | `ai.vector_not_finite` | Names the index of the first bad element |
| all zero and `vector.zero: refuse` | `ai.vector_zero` | |
| no usable key | `ai.vector_missing_key` | |
| key too long for the store and no `key.hash` | `vector.key_too_long` | Never truncated |
| a `payload.fields` entry absent | `vector.payload_field_missing` | |
| `source.key` absent while `sweep` or fan-out delete is on | `ai.vector_missing_source_key` | |

There is no `skip`. The only policies are the engine's: the record is returned as the failing record of `Write` and
the pipeline's DLQ or stop policy decides (invariant 3: never silently dropped).

At Open, the configured `vector.dimension` is compared with `Target.Dimension` (pgvector `atttypmod`, Qdrant
`config.params.vectors.size`, Turbopuffer the declared `[N]f32` from the namespace schema, Pinecone the index
`dimension`; each read at Open, each **verified in that store's spike before its connector merges**). A mismatch is
`ai.vector_dimension_mismatch` and the pipeline does not start. A store with no fixed dimension (a Turbopuffer
namespace that does not exist yet) is created by the connector at the first write **only** when `create: true`, with
the dimension declared in the schema from `vector.dimension` so that the store itself refuses a later wrong-length
vector.

### 4. Write path, fold, and the ack rule (invariants 1, 3, 4)

`Writer.Write(ctx, recs) (n, err)`:

1. **Decode and validate** all records (section 3). Let `i` be the index of the first invalid record, or `len(recs)`.
   Only `recs[:i]` is eligible. The tail is returned with the coded error for `recs[i]`.
2. **Fold** `recs[:i]` to one operation per key. Order within a key is preserved and the last operation wins: an upsert
   then a delete of one key is a delete; a delete then an upsert is an upsert. A delete-by-source or a sweep is a
   **barrier**: operations before it are applied first, then it, then the operations after it. This keeps ordering per
   key (invariant 4) and keeps Turbopuffer's duplicate-id rule from ever being reached.
3. **Split** at `MaxBatchPoints` and `MaxBatchBytes`, preserving order.
4. **Apply** each chunk through the store with `retry` (section 6). The store call returns only after the store has
   confirmed the write (Qdrant `wait=true`; Turbopuffer's response, which is after the commit to object storage;
   pgvector's commit; Pinecone: see _Pinecone_).
5. **Return** `n` as the number of leading records of `recs` whose operations are all confirmed, and an error if
   `n < len(recs)`. A record is counted in `n` only when its operation and every operation folded into it are
   confirmed.

```go
// Invariant 1: n counts only operations the store confirmed durable. // guard: vector-ack-after-confirm tests=^TestWriter_AckAfterStoreConfirm
// Invariant 6: no record reaches a store without passing decode. // guard: vector-validate-before-send tests=^TestWriter_InvalidNeverSent
// Invariant 3: a folded-away operation is acked only with the winning one. // guard: vector-fold-acks-with-winner tests=^TestFold_
```

**What a crash does.** Records are acked only up to `n`. A crash after the store confirmed batch B and before the engine
acked it replays B. Upsert by key is idempotent and delete by key is idempotent (Qdrant: run; Turbopuffer: an upsert
"overwrites an entire document"; pgvector: `ON CONFLICT DO UPDATE`), so the replay converges. A replay can briefly
restore an older value of a key before the later batch is replayed after it; the end state is the same. A
store-side version guard (Qdrant `update_filter`, Turbopuffer `upsert_condition` with `$ref_new`) can stop even the
transient regression. It is **not in the first release** (see D8: it needs a monotonic field in the record, which no
source guarantees).

**Ordering within a source partition** is kept: one writer per connector instance, one in-flight `Write`, chunks applied
in order. Concurrency across chunks is a performance feature for a later PR with its own benchi evidence; it is not
needed for correctness and is not in V1.

### 5. Stale-chunk sweep (Finding 2)

`ai.chunk` is extended to emit `ai.chunk.count` (the number of chunks this source record produced in this run) on every
chunk. This is additive metadata (Tier 2, `conduit-processor-ai`). When the core sees a chunk with `ai.chunk.count = C`
and `ai.chunk.index = k`, then after the **last** chunk of that source key in the batch is upserted, it calls
`DeleteBySource(sourceKey, keepBelow = C)`: delete every point of that source key whose chunk index is `>= C`. The
sweep runs after the new points are confirmed, so there is never a moment with fewer chunks than the new document
has. A crash between the upsert and the sweep replays the batch and the sweep runs again.

When chunks of one source key are split across two `Write` calls (a batch boundary), the sweep runs only after the call
that carries the chunk with `index = C-1`, because only then are all of the document's current chunks confirmed.
If `ai.chunk.count` is **absent**, the connector fails closed: the first record with a chunk index but no count is
refused with `ai.vector_missing_chunk_count`, the pipeline stops, and nothing is written for it. The same applies to
**pgvector after adoption**: there is no "warn and continue" default, because an off-by-default fix is not a
resolution under the October rules. The only way past it is the loudly named `sweep.allowStale: true`, which logs at
`warn` on every Open and is rejected by `conduit pipelines lint` for new configurations. **Ordering that makes the
stop survivable:** the pgvector adoption release is cut only after an `ai.chunk` release that emits the count is in
the registry, and its release notes lead with "upgrade `ai.chunk` first" (D4).

**Legacy rows in pgvector (fail closed at Open).** Rows written before adoption have `chunk_index IS NULL`. The sweep
cannot classify them, so by default they would remain stale after the first shrink. The chosen resolution is a coded
refusal, not a silent skip: at Open, when the sweep is on, the connector runs `SELECT count(*) FROM <table> WHERE
source_key IS NOT NULL AND chunk_index IS NULL` and, if it is non-zero, refuses with `pgvector.legacy_rows_unindexed`,
naming the count and the backfill statement. The backfill is deterministic because chunk ids are
`{source_key}:{index}` (`chunk/doc.go`): `UPDATE <table> SET chunk_index = split_part(id, ':', ...)::int ...` (the exact
statement, which must handle a `source_key` that itself contains `:`, is written and tested in PR G1 using
`substring(id from length(source_key) + 2)`). Rows whose id does not match that pattern are listed by the refusal and
need the operator's decision (delete or hand-set). Exit: run the statement, restart. Opt-out: `sweep.allowStale`.
Recommended over a connector-run backfill because a destination that rewrites rows it did not write is a surprise on
the data path, and the statement is auditable and reversible by the operator. Tests: `TestOpen_LegacyRowsRefused`,
`TestOpen_LegacyRowsAfterBackfillPasses`, `TestOpen_LegacyRowIDNotParseable_Listed`,
`TestSweep_NeverDeletesNullIndexRows`.

Per store the sweep is a delete by filter: Qdrant `points/delete` with a `filter` (docs; the filter syntax verified in
the docs, the call itself in the Qdrant spike), Turbopuffer `delete_by_filter` (capped at 5M rows per call with a
`rows_remaining` flag, so the core loops; it is **not atomic and not repeatable-read**: the filter is evaluated by a
query per request, so each loop iteration sees the state at its own time, and rows not yet visible to queries are missed
("once a namespace has more than 128MiB of outstanding writes, further writes are not visible until they are indexed",
`/docs/guarantees`). The core therefore **verifies after the loop**: a strongly consistent query for `source_key = sk AND
chunk_index >= count` must return zero rows, else the batch is nacked and replays; see T12), pgvector
`DELETE ... WHERE source_key = $1 AND chunk_index >= $2` (a new
`chunk_index` column; the migration is in _Upgrade and rollback_), Pinecone delete by metadata filter
(**UNVERIFIED** for the index types in use; the Pinecone spike decides, and if it cannot be done the connector refuses
the sweep at Open instead of skipping it).

### 6. Retry, backoff and rate limits

- **Retryable**: connection errors, timeouts, `408`, `429`, `5xx` (Qdrant gRPC `UNAVAILABLE`, `DEADLINE_EXCEEDED`,
  `RESOURCE_EXHAUSTED`). **Terminal**: every other `4xx` and every refusal the core itself raised. A terminal store error
  on a chunk returns `n` as of the chunk's first record and the coded error `vector.store_rejected` with the store's
  message.
- Exponential backoff with full jitter, bounded by `retry.max` attempts and `retry.max_backoff`; `Retry-After` is
  honoured when present and capped at `retry.max_backoff`. A `429` never counts as a failure of the record.
- **An ambiguous write** (timeout after the request was sent) is retried, because every call is idempotent. The retry
  budget exhausted is `vector.write_state_unknown`: `n` excludes the chunk, the batch is nacked and replays. Duplicates
  are impossible by key; the replay is the at-least-once floor.
- The Turbopuffer and Pinecone clients retry internally. The connector sets the client's max retries to 0 and owns the
  policy, so the budget is one number and the `409` retry in the Turbopuffer client (which retries on conflict, UNVERIFIED
  why a write would see one) cannot multiply attempts.
- `rate.rps` limits calls per second per namespace. The Turbopuffer documented ceiling (10k writes/s, 32 MB/s per
  namespace) is per document, so the default is off and the core's batching is what stays under it.

### 7. Poison records and the tail (Finding 3)

With the SDK's `(n, err)` contract (`sdk/destination.go:536-546`), the core can say "the first `i` records are done,
record `i` is bad", and the SDK nacks `recs[i:]`, which includes valid records after `i`. Under the default DLQ policy
those valid records are dead-lettered with the bad record's error, which is correct for the bad one and misleading for
the rest. They are not lost (the DLQ holds them with the error) and the effect is bounded to one batch. Whether arch-v2
attributes a tail nack to the first record or to all is **UNVERIFIED**; PR V1 includes a test through the real engine
(`rag-e2e` shape, one NaN record mid-batch) and the doc is updated with what it shows. If the tail is dead-lettered, the
options are (a) a per-record result in the SDK's destination adapter, an additive SDK change, no protocol change, which
is its own design doc; (b) accept and document the DLQ behaviour. Option (b) is not "documenting a data-loss gap", since
no record is lost or changed, but it is DeVaris's call (D6).

### 8. Observability

Per connector, labels `connector_id`, `store`, `target`:

| Metric | Meaning |
| --- | --- |
| `conduit_vector_points_written_total{op="upsert\|delete\|sweep"}` | confirmed operations |
| `conduit_vector_records_refused_total{code}` | decode refusals by code, the alert for a bad upstream |
| `conduit_vector_folded_total` | operations removed by folding, a non-zero value is normal for CDC |
| `conduit_vector_store_retries_total{class}` and `..._backoff_seconds` | retries by class (429, 5xx, timeout) |
| `conduit_vector_write_latency_seconds` | per store call |
| `conduit_vector_sweep_pending` | source keys with a sweep not yet confirmed (gauge) |
| `conduit_vector_target_dimension` | the dimension found at Open |

Logs at `warn` for `vector.sweep_unavailable`, each Open that used an opt-in, and each refusal code once per minute with
the count. Runbooks under `docs/operations/`: `vector-dimension-mismatch.md`, `vector-record-refused.md`,
`vector-target-replaced.md`, `vector-write-state-unknown.md`.

## Qdrant (v0.24, first implementation)

`ConduitIO/conduit-connector-qdrant`, SDK latest, `github.com/qdrant/go-client` pinned to the server's minor
(`v1.20.3` today; Qdrant's compatibility rule between client and server minors is **UNVERIFIED**, so CI runs the
connector against `qdrant/qdrant` at the pinned version and at the latest).

- **Open.** `GetCollectionInfo`: the collection must exist (`qdrant.collection_missing`, never created unless
  `collection.create: true`, which sets size, distance and the pin); vector size equals `vector.dimension`
  (`ai.vector_dimension_mismatch`); a collection with **named vectors** is refused unless `vector.name` is set
  (`qdrant.vector_name_required`), so a write cannot land in the wrong space; the collection pin matches
  (`collection.expectedPin`, see the catalogue).
- **Write.** `Upsert` with `Wait: true`, points with UUIDv5 ids and payload `conduit_key`, `source_key`, `chunk_index`
  and the mapped fields. Deletes by id; the sweep and the fan-out delete by payload filter on `source_key`. A payload
  index on `source_key` is created at Open when `collection.create: true` and **checked** otherwise; a missing index is
  `qdrant.payload_index_missing`, because a filter delete on an unindexed field scans (a performance fault, not a
  correctness one, so the opt-in `payload.allowUnindexed` exists).
- **Consistency.** `Wait: true` is what the ack rests on. `ordering` is left at the server default (the page that
  defines `weak`/`medium`/`strong` was not in the fetched content, so their semantics are **UNVERIFIED**); the connector
  does not rely on them.
- **Test.** A compose project with `qdrant/qdrant:<pinned>` on its own port; the `storetest` suite; the kill test
  (`SIGKILL` mid-batch, restart, point count and contents exact); the external-state suite below.

### External-state catalogue: Qdrant

Test names are in `test/externalstate` of `conduit-connector-qdrant` (the layout of `conduit-connector-postgres`).
A case that cannot be fixed yet stays as an expected failure, and the runner fails when it starts passing.

| # | Case | Required behaviour | Test |
| --- | --- | --- | --- |
| Q1 | Collection missing at Open | `qdrant.collection_missing`; stops; created only with `collection.create` | `TestExternalState_CollectionMissingAtOpen` |
| Q2 | Collection deleted mid-run | the next write gets `Not found: Collection ... doesn't exist` (run 2026-12-08); nack; **never recreated** | `TestExternalState_CollectionDeletedMidRun` |
| Q3 | Collection deleted and recreated with a **different** size, mid-run | `expected dim: 8, got 4` (run); terminal; nack; stops with `ai.vector_dimension_mismatch` | `TestExternalState_CollectionRecreatedOtherSize` |
| Q4 | Collection deleted and recreated with the **same** size, mid-run | not visible to a write. The pin is **re-read every `pin.recheck` (default 30 s) and before the first write after a reconnect**; a missing or different pin is `qdrant.collection_replaced`, stop. **Interim (fail closed):** the pin is also verified **after every confirmed batch and before `Write` returns** (`pin.verify: every_write`, default; one metadata read), so a batch is acked only if the incarnation that took it was still the pinned one a moment later. A recreation after the check is caught at the next batch, and the connector stops with `qdrant.collection_replaced` and the time of the last good verification, so the operator replays from the source for the interval since then. Points acked before the recreation are gone with the old collection; that is loud, not silent | `TestExternalState_CollectionRecreatedSameSize_PinRecheck`, `..._PostWriteVerification` |
| Q5 | Same, across a restart | `expectedPin` is **required** (`qdrant.config.collection_unpinned` unless the loud opt-in `collection.allowUnpinned`); a recreated collection has no pin metadata: `collection_replaced` at Open | `TestExternalState_CollectionRecreatedAfterRestart`, `TestConfig_UnpinnedCollectionRefused` |
| Q6 | Collection restored from a snapshot | the pin metadata travels with the snapshot, so a restore is not visible in the pin. **Interim (fail closed):** Open refuses with `qdrant.config.restore_undetectable` unless `collection.allowUndetectedRestore: true`, a loudly named opt-in that logs at `warn` on every Open, states "points acked after the snapshot are lost without a trace" and cites the decision (D12). The residual itself needs DeVaris's written acceptance (D12) before the connector ships | `TestConfig_RestoreUndetectableRefused`, `TestConfig_AllowUndetectedRestore_Logs`, `TestExternalState_SnapshotRestore_PinPreserved` (XFAIL, documents the loss behind the opt-in) |
| Q7 | Payload schema or vector config changed (named vectors added) | `qdrant.vector_name_required` at the next Open; mid-run the write is refused by the server and nacked | `TestExternalState_NamedVectorsAdded` |
| Q8 | Response lost after the server applied the write | the retry applies it again; contents identical; no duplicate point (same id) | `TestExternalState_UpsertAppliedResponseLost` |
| Q9 | Half-open connection, server hung | per-call deadline; `vector.write_state_unknown`; nack; replay converges | `TestExternalState_HalfOpenConnection` |
| Q10 | API key revoked or rotated mid-run | gRPC `UNAUTHENTICATED`/`PERMISSION_DENIED` terminal; nack; stops with a coded error; never retried as transient | `TestExternalState_KeyRevoked` |
| Q11 | Node restart or leader change in a cluster (replication) | `UNAVAILABLE`, retried within budget; `wait=true` means the ack is after the operation completed on the node that answered. Whether it is replicated to `write_consistency_factor` replicas before `wait` returns is **UNVERIFIED**, single-node only in CI, cluster case is XFAIL pending the spike | `TestExternalState_ClusterFailover` (XFAIL) |
| Q12 | Disk full on the server | server error, `5xx` or `RESOURCE_EXHAUSTED`; retried within budget, then nack | `TestExternalState_ServerDiskFull` |
| Q13 | Two pipelines write one collection with the same keys | last writer per key wins, by design; with different `source_key` conventions the sweep of one cannot delete the other's points, because the sweep filters on `source_key` **and** `conduit_writer` (a payload field written by every upsert) | `TestExternalState_TwoWritersOneCollection` |
| Q14 | A payload filter delete matches more points than expected (a source key that is a prefix of another) | the filter is an exact match on `source_key`, never a prefix; a key containing separators is tested | `TestSweep_ExactMatchOnly` |

## Turbopuffer (v0.25)

`ConduitIO/conduit-connector-turbopuffer`, `github.com/turbopuffer/turbopuffer-go/v2`. Standalone, explicit credentials.

- **Auth and region.** `apiKey` (required) and `region` (required; there is no default that could point a pipeline at
  the wrong region), base URL override for BYOC. The key is a secret setting and is never logged.
- **Namespace.** `namespace` is a static name or a Go template over the record (the Pinecone connector's convention),
  matching `[A-Za-z0-9-_.]{1,128}`; a resolved name outside it is `turbopuffer.namespace_invalid` for that record.
  Turbopuffer's own advice is a namespace per isolated document space, so the template is a first-class use.
- **Writes.** Column-based `upsert_columns` (the docs recommend it for bulk) with the vector as base64 little-endian
  float32 or a JSON array, `distance_metric` from config (required at namespace creation: `cosine_distance`,
  `euclidean_squared`), `deletes` by id, `delete_by_filter` for the sweep. **`create_namespace: false` on every write
  after Open found the namespace** (docs: "a 404 is returned if the namespace does not exist"), so a deleted namespace is
  never silently recreated by our own write. The first write to a namespace that does not exist needs `namespace.create:
  true`, which creates it with an explicit schema `{id: ..., vector: {type: "[N]f32", ann: true}}` so that the store
  itself enforces the dimension.
- **Ids.** Strings up to 64 bytes. A longer key is `vector.key_too_long` unless `key.hash: sha256` (then the original
  key is stored as the attribute `conduit_key`).
- **Ack.** The write response is the ack: "Writes are committed to object storage upon successful return". Read
  visibility lags (up to indexing time on a namespace past 128 MiB outstanding); that affects freshness, not durability,
  and is documented as such. It is **not** a reason to wait for visibility.
- **Backpressure.** `429` is retried with `Retry-After`; `disable_backpressure` is not set (it only exists for bulk loads
  and makes strongly consistent queries error).
- **Cost.** Writes are billed per byte, conditional writes also as a query. The connector does not use conditional
  writes in V1 (D8).

### CI and verification without a key

Turbopuffer cannot be run locally. The vendor's testing guidance is production with a random namespace per test,
deleted afterwards. That needs **an organisation or project, an API key held as a repository secret, and a monthly
spend cap**, none of which exist (D3). What each piece can claim without it:

| Claim | Without a key | With a key |
| --- | --- | --- |
| Unit tests of the mapping, fold, id and key rules, config validation, the `storetest` suite against `fakestore` | yes, in CI | yes |
| Request shapes (that a duplicate id is never sent, that `create_namespace: false` is set, that schema declares the dimension) | yes, against a recording HTTP test server built from the doc'd JSON shapes (an **assertion about our request, not about Turbopuffer's response**) | yes, and the response is real |
| The external-state catalogue below | **no**; cases T1 to T9 are UNVERIFIED | scheduled nightly and on same-repo PRs touching the connector |
| Marking the connector `supported` or `verified` | **never** (CLAUDE.md: "Never mark a connector supported without acceptance tests passing in CI") | after green acceptance, kill test and the catalogue on a real namespace |

So until D3 is decided the connector can be merged as **`experimental`, unverified**, with the registry entry carrying
that and `conduit pipelines lint` warning. It cannot be certified.

### External-state catalogue: Turbopuffer

All cases need the real service (D3). Each test creates a random namespace and deletes it afterwards.

| # | Case | Required behaviour | Test |
| --- | --- | --- | --- |
| T1 | Namespace deleted between runs | `create_namespace: false` gives 404; `turbopuffer.namespace_missing`; stops; recreated only with `namespace.create` | `TestExternalState_NamespaceDeletedBetweenRuns` |
| T2 | Namespace deleted mid-run | the next write is 404; nack; **never implicitly recreated** (this is the case the `create_namespace: false` setting exists for) | `TestExternalState_NamespaceDeletedMidRun` |
| T3 | Namespace deleted and recreated by another actor, with the same dimension | not detectable from a write. Namespace metadata may expose an identity (the metadata page was not readable in the fetch, **UNVERIFIED**). If it does, it is the pin and recreation is refused at Open and re-checked after every batch as for Q4. **Interim if it does not (fail closed):** Open refuses with `turbopuffer.config.recreate_undetectable` unless `namespace.allowUndetectedRecreate: true`, a loud opt-in with a `warn` on every Open and the same acceptance gate (D12) | `TestConfig_RecreateUndetectableRefused`, `TestExternalState_NamespaceRecreatedByOther` (needs D3; XFAIL behind the opt-in if the metadata exposes no identity) |
| T4 | Namespace schema changed externally (vector column absent, other dimension) | write returns HTTP 400 (schema) or the dimension error; terminal; `ai.vector_dimension_mismatch`; stops | `TestExternalState_SchemaChangedExternally` |
| T5 | Write applied, response lost | retried; same ids overwritten; document count exact | `TestExternalState_WriteAppliedResponseLost` |
| T6 | Two requests with the same id in a batch | never sent by us (fold). The test sends one deliberately through a raw client and asserts `400`, to prove the premise stays true | `TestStore_DuplicateIDIs400` |
| T7 | API key revoked mid-run | `401`/`403` terminal; coded error; never retried as transient | `TestExternalState_KeyRevoked` |
| T8 | Rate limited (`429`) and backpressure (unindexed data over the threshold) | bounded retry with `Retry-After`; no failure of the record; if the budget is exhausted, nack and replay | `TestExternalState_Backpressure429` |
| T9 | Region unreachable or wrong region | connection or `404`; coded error at Open | `TestExternalState_WrongRegion` |
| T10 | Batch over the size limit (512 MB) | the core splits at `MaxBatchBytes` and never reaches it; asserted with a synthetic large batch against `fakestore` | `TestWriter_SplitsAtMaxBatchBytes` |
| T11 | Branch or copy of the namespace by another actor | independent after creation (docs: "Branch isolation"); our writes go to ours only | `TestExternalState_BranchIsolated` |
| T12 | `delete_by_filter` sweep against a namespace with unindexed writes (above 128 MiB outstanding) or a concurrent writer of the same source key | each loop iteration is its own query, not repeatable-read; the core loops until `rows_remaining` is false, then **verifies** with a strongly consistent query that no `source_key = sk AND chunk_index >= count` row remains, and nacks the batch if one does (replay re-sweeps). A concurrent writer of the same source key with a larger count is excluded by `writer.id` | `TestSweep_VerifyAfterDeleteByFilter`, `TestSweep_UnindexedWritesNotVisible` (needs D3) |

## LanceDB (beta, v0.26)

### What exists

- **An official Go SDK exists**: `github.com/lancedb/lancedb-go` (Apache-2.0). `v0.2.0` and `v0.2.1-preview.1` were
  released on 2026-11-30, the repository was created 2025-09-24. It is **not CGO**: it loads a `lancedb-c` shared
  library at runtime (a companion module `go.lancedb.io/lancedb-go/artifacts/<target>` carries the binary and the first
  `Connect` extracts it to a per-user cache). Supported: Linux amd64 and arm64 with glibc 2.35 or newer, Windows,
  macOS Apple Silicon. **Not** supported: Intel macOS. Exposed: connect with storage options (S3 endpoint, path style,
  profile), table create, Arrow batch insert, merge insert, update, delete, optimize, time travel, schema evolution
  (README and `docs/api-guide.md` list them; the exact Go signatures and their error types are **UNVERIFIED** until the
  spike).
- **The Conduit container image is `alpine:3.24`** (`Dockerfile:10`), which is musl. The README says glibc 2.35 and
  gives no musl build. A standalone plugin installed into the official image therefore **cannot load the library**. This
  is inferred from those two facts, **UNVERIFIED by a run** (the first spike item).
- **Provenance of the binary.** The native payload is a compiled binary delivered as a Go module. `go.sum` pins its
  bytes, but `govulncheck` cannot see inside it, and the build is not reproducible from our repository. Same class of
  risk as any prebuilt dependency, larger because it holds the whole storage engine.
- **Lance concurrency has recent bugs** (see _Verified premises_): duplicate keys under concurrent `merge_insert`, three
  closed in November 2026 and one open. The Lance version inside `lancedb-go v0.2.0` is **UNVERIFIED**.

### Options compared

| Option | For | Against | Verdict |
| --- | --- | --- | --- |
| **A. Go on `lancedb-go`** | The connector is Go like the family core, one SDK, no new toolchain. Official bindings, merge insert and S3 options exposed. `CGO_ENABLED=0` keeps cross-compilation | `v0.2.x` preview, 8 days old at the time of writing. glibc 2.35 only, so **not the official image**; no Intel macOS. Opaque native binary. Unknown Lance version. Crash in native code kills the connector process (the engine survives and restarts it) | **Recommended for the beta**, behind a platform gate (below) and pinned to a stable tag |
| **B. Rust connector on the `lancedb` crate, on `conduit-sdk-rust`** | The reference implementation: `merge_insert` with `conflict_retries`, `commit_retries`, `timeout`, all commit handlers, no FFI. Static musl builds are possible, so it runs in the official image | The Rust SDK is a **preview** (the roadmap says v0.23 and `20261203-rust-sdk-preview.md` lists Phases 0 to 4, not all merged). The vector core is Go, so the core's rules would be reimplemented in Rust or reached through a shared test vector set. Two toolchains | **GA path.** Decide at v0.26 once the Rust SDK has `0.1.0` and passes acceptance v2. The shared `storetest` expectations are exported as a language-neutral vectors file so a Rust connector is held to the same behaviour |
| **C. Python connector (`lancedb`/`pylance`)** | Richest API surface | The Python connector SDK offers **protocol v2 only** (ROADMAP v0.24, #3512) and cannot be installed against protocol v3. A Python runtime and `pyarrow` per host. Memory and start-up cost | **Not a candidate** until #3512 is resolved |
| **D. Go via CGO on `lancedb-c` or the Rust crate** | Static link possible | The same native dependency as A plus a C toolchain in CI and in every release; loses `CGO_ENABLED=0` | **Rejected**: A already gets the same engine without the toolchain cost |
| **E. A Go-native Lance writer** | No native binary, runs anywhere | **Does not exist** (searched `lance-format`, `lancedb` and `pkg.go.dev`, 2026-12-08, no result). Would mean implementing the Lance v2 file format, manifests, transactions, conflict resolution and `merge_insert` planning. `iceberg-go` took years and still has open commit-path bugs (`20261203-iceberg-destination-beta.md`, D1) | **Rejected.** Not a build we can verify |
| **F. Append-only, write Lance via Arrow/Parquet into a table another tool registers** | No Lance engine in the connector | It is not a LanceDB destination; there is no upsert | Rejected |

### The platform gate (fail closed)

`lance.platform_unsupported` at Open, naming the OS, architecture, libc and the supported set, unless the library loads
**and** `lancedb.RuntimeVersion()` equals the version the module was built against. Never "continue with a warning".
The official image is musl: the documentation says so, and the connector's registry entry lists `linux/amd64 (glibc)`,
`linux/arm64 (glibc)`, `darwin/arm64`. This means "LanceDB in the official container" is **not available in the beta**,
and the RAG template for LanceDB targets a host or a glibc-based image. If DeVaris cannot accept that, option B is the
only path (D5).

### Write semantics

- **Keyed upsert is `merge_insert` on the key column** (`when_matched_update_all`, `when_not_matched_insert_all`), one
  call per `Write` chunk, one Lance version per call. Deletes are a `delete` with a predicate, or in the same
  transaction where the SDK allows it (UNVERIFIED).
- **The core's fold is load-bearing here.** With several source rows for one key "the behavior is undefined ... multiple
  copies of the row are created". The core folds to one row per key before the call, so a duplicate can only come from
  the existing table. At Open and in the test suite, **a table with duplicate keys is refused**
  (`lance.destination.duplicate_keys`, checked by a grouped count on the key column, bounded by `check.maxRows`;
  beyond it the check is skipped with a `warn` and an opt-in). After every K commits the connector re-checks the
  committed batch's keys for duplicates (`check.postCommit`, default on), because of the closed and open Lance
  duplicate-key bugs; a duplicate is `lance.destination.duplicate_after_merge`, stop. This is a guard with a test
  (`// guard: lance-duplicate-after-merge`).
- **Single writer by default.** `writers: sole` (default) refuses to start when a foreign non-maintenance version is
  seen. `writers: shared` is an explicit opt-in that tolerates other appenders and still refuses `Restore`.
- **Declared primary key.** The table is created with the key as the declared primary key (Lance's unenforced primary
  key metadata), because the conflict resolver uses it (#10604 explains what happens when an index and the key
  interact). `check.postCommit` stays on even then.
- **No scalar index on the key column in the beta** (the closed bug #10604 and open #6018 sit exactly there), until the
  Lance version inside the bindings is known to include the fixes. An index is a read-side optimisation the user
  can add later; the connector refuses to open a table whose key column carries a scalar index while the Lance version
  is not on the verified list (`lance.destination.key_index_unverified_version`).
- **Vector column**: `FixedSizeList<Float32, N>` with N from `vector.dimension`, compared at Open with the table's
  schema (`ai.vector_dimension_mismatch`).

### Commit protocol on S3 and the other stores

| Store | Commit | What the connector does |
| --- | --- | --- |
| `file://` local | rename-if-not-exists | allowed; tests use it |
| AWS S3 | `If-None-Match: *` on `PutObject` (native; "Safe" in the Lance issue table) | allowed |
| GCS, Azure | native conditional put | allowed |
| S3-compatible (MinIO, Ceph, Garage, R2) | **depends on whether the store enforces the condition; Lance does not check** | **Open runs a conditional-put probe** (below) and refuses on failure |
| `s3+ddb://` | DynamoDB commit store (external manifest store) | allowed; `lancedb-go` exposes the profile and endpoint; needs a real DynamoDB or a local compatible emulator (UNVERIFIED which) |

**The probe.** At Open, for any `s3://` URI that is not AWS S3, the connector writes `_conduit/probe-<uuid>` under the
database root twice with `If-None-Match: *` using the S3 client, and requires the second to fail with `412`/`409`
(`PreconditionFailed`). It also issues a conditional multipart completion (the default `copy_if_not_exists` path Lance
documents) when the library uses it. Passing: proceed. Failing: `lance.config.store_unsafe_commit` and the pipeline does
not start; the exits are `s3+ddb://`, or the explicit `store.allowUnsafeCommit: true`, which logs at `warn` on every
Open and states the consequence in the message ("acknowledged data can be lost silently"). The probe object is deleted
afterwards; a leftover is harmless. The test matrix runs the probe against MinIO at the pinned image tag and against a
store that ignores the header (a tiny in-repo S3 stub), expecting refusal.

### Table identity, restore and rollback

A Lance table is a directory of immutable versions. The ways it can change under us:

- **Restore/checkout of an older version** creates a **new** version equal to the old (`restore`), so the latest version
  number still increases and acked records written after the restored version are gone.
- **The table dropped and recreated**: versions restart at 1.
- **Cleanup/compaction by another process**: new versions, same data.

**The pin.** `table.expectedPin` is required (`lance.config.table_unpinned` unless `table.allowUnpinned`). The pin is a
UUID written when the connector creates the table (`table.create: true`) as a **table-level metadata/config entry**
`conduit.pin` and mirrored as an object `<root>/_conduit/<table>.pin` created with a conditional put (the object-storage
family's store pin, `20261203-gcs-azure-parquet-object-storage.md`, "The store pin"). A recreated table has neither:
`lance.destination.table_replaced`. Whether the Go bindings expose table metadata is **UNVERIFIED**; if not, the pin
object plus a column-schema-level metadata key is the fallback, and the spike decides.

**Version lineage.** The connector keeps its last committed version in memory and, before every commit, reads the
latest version and the operation types of the versions in between. Rule: every version after ours must be a
maintenance operation (compaction, index build, cleanup) or one of ours. Anything else, including a `restore`, is
`lance.destination.lineage_lost`, stop. Across a restart the same rule applies from the **oldest version the connector
can see that carries our writer id** (every transaction we commit carries `conduit.writer-id` and `conduit.run-nonce` in
the transaction properties, **if the binding exposes them: UNVERIFIED**). If the version history cannot be read or the
operation types are not exposed, the fail-closed interim is `lance.destination.lineage_unverifiable` at Open unless
`lineage.allowUnverified`, as in the Iceberg design (case 17). The residual (a restore that also removes versions) is
D7.

### Version and compaction growth

One commit is one version, so version count grows with batches, not records. Manifests accumulate and so do small data
files. A pipeline that commits every 100 ms makes 860k versions a day.

- `batch.delay` has a **floor of 1 s** for this connector (a lower value is `lance.config.batch_too_frequent`) and the
  default is 5 s with 10,000 records, so a busy pipeline makes at most ~17k versions a day.
- The connector exposes `conduit_lance_versions` (latest version number) and `conduit_lance_data_files`, and warns above
  `versions.warn` (default 10,000). It does **not** run compaction or cleanup in the beta (the same decision as the
  Iceberg design, D4): that is `optimize()` by a separate scheduled process, with the 7-day default retention. Running
  it concurrently with our writes is exactly the foreign-maintenance case above, and the conflict retries are Lance's.
  A runbook documents the schedule. Decided for GA from beta feedback.
- Cleanup interacts with the lineage rule: after cleanup the old versions are gone, so lineage is evaluated from the
  oldest surviving version.

### External-state catalogue: LanceDB

Testable on local filesystem and MinIO. A real AWS S3 and DynamoDB lane runs on a schedule (D3).

| # | Case | Required behaviour | Test |
| --- | --- | --- | --- |
| L1 | Platform unsupported (musl, old glibc, Intel macOS, library version mismatch) | `lance.platform_unsupported`; stop | `TestPlatform_MuslRefused` (runs in an Alpine job), `TestPlatform_VersionMismatch` |
| L2 | Table missing at Open | `lance.destination.table_missing`; created only with `table.create` | `TestExternalState_TableMissing` |
| L3 | Table dropped and recreated (any dimension), mid-run or across a restart | pin missing: `table_replaced` at the next Open; mid-run the lineage check at the next commit sees versions restart and refuses | `TestExternalState_TableRecreatedMidRun`, `..._AfterRestart` |
| L4 | `restore` to an older version mid-run | `lineage_lost` before the next commit; stop | `TestExternalState_RestoredMidRun` |
| L5 | `restore` across a restart | `lineage_lost` if our writer id is visible in a version that is not an ancestor of the head, `lineage_unverifiable` otherwise; exit `lineage.acceptRestoredTo: <version>` for exactly that version | `TestExternalState_RestoredAcrossRestart`, `TestConfig_AcceptRestoredTo_ExactVersionOnly` |
| L5b | A restore that also removed the newer versions and every version carrying our writer id (undetectable by lineage) | **Interim (fail closed):** Open refuses with `lance.config.restore_undetectable` unless `lineage.allowUndetectedRestore: true`, a loud opt-in with a `warn` on every Open and the acceptance gate (D12). The version history must show at least one version we wrote for the check to be meaningful; a brand-new table is exempt (`table.create` run) | `TestConfig_RestoreUndetectableRefused`, `TestExternalState_RestoreRemovedOurVersions` (XFAIL behind the opt-in) |
| L6 | Concurrent writer appends (another process) | `writers: sole`: `lance.destination.foreign_writer`, stop; `shared`: Lance conflict retry, the commit lands or nacks, never a wrong ack | `TestExternalState_ForeignAppend_Sole`, `..._Shared` |
| L7 | Concurrent compaction/optimize while writing | conflict retry by Lance (`conflict_retries`, `commit_retries`); bounded by the call timeout; the batch lands or nacks; no duplicate key afterwards | `TestExternalState_ConcurrentOptimize` |
| L8 | S3-compatible store ignores `If-None-Match` | probe fails: `lance.config.store_unsafe_commit`; with the opt-in, a two-writer test **demonstrates the loss** and is kept as an expected failure documenting why the opt-in is loud | `TestExternalState_ConditionalPutIgnored_Refused`, `..._Opted_DemonstratesLoss` (XFAIL) |
| L9 | Conditional put honoured (MinIO at the pinned tag, real S3) | probe passes; two concurrent connectors write disjoint keys; every record present, no manifest lost | `TestExternalState_TwoWritersConditionalPut` |
| L10 | Commit response lost (server applied the manifest, client saw an error) | the retry is a `merge_insert` of the same keys: converges; row count exact; no duplicate key (post-commit check) | `TestExternalState_CommitAppliedResponseLost` |
| L11 | Duplicate keys present in the table at Open | `lance.destination.duplicate_keys`; stop | `TestExternalState_DuplicateKeysAtOpen` |
| L12 | Duplicate key appears after a merge (Lance bug class #10604/#10659/#6018) | `check.postCommit` catches it: `duplicate_after_merge`; stop. Test uses the known-bad condition (scalar index on the key) on an affected Lance version and is skipped, not passed, on fixed versions | `TestExternalState_DuplicateAfterMerge` |
| L13 | Schema changed externally (column dropped, vector dimension changed, a column renamed) | the next Open or the next commit refuses by schema check; `ai.vector_dimension_mismatch` | `TestExternalState_SchemaChangedExternally` |
| L14 | Credentials revoked, bucket policy changed | write error terminal; nack; coded error | `TestExternalState_CredentialsRevoked` |
| L15 | Version count grows past the warn threshold; manifests listing slows | metric and `warn`; no behaviour change; runbook | `TestMetrics_VersionGrowth` |
| L16 | Native library crash (SIGSEGV in the loaded library) | the connector process dies; the engine restarts it; the batch is replayed; contents converge. The test kills the process mid-merge | `TestExternalState_NativeCrashMidMerge` (this is the `SIGKILL` kill test) |
| L17 | Cleanup removed versions the lineage rule needs | lineage evaluated from the oldest surviving version; no false `lineage_lost` | `TestExternalState_CleanupThenLineage` |

## Pinecone (v0.26) and pgvector adoption

**Pinecone.** `ConduitIO/conduit-connector-pinecone`, rebuilt on the core. `go-pinecone` `v7.x` (Documents API,
`2026-07`) or `v6.x`/`v1.x` (legacy vectors) is a **spike decision**: the labs connector uses the legacy API and the
current SDK targets the new one. Batch limits are 1,000 records and 2 MB (core splits). Ack: Pinecone's upsert returns
after the write is accepted; whether it is durable at return and whether "freshness" lag matters for the ack is
**UNVERIFIED** (the consistency page was not fetched), so the connector is `experimental` until the spike cites it.
**No emulator** (Pinecone Local is EOL), so CI needs a real project and the D3 decision. Delete by metadata filter on
serverless indexes: **UNVERIFIED**, decides whether the sweep is available.

**pgvector.** One Tier 1 PR in `conduit-connector-pgvector` that: (1) replaces its decode/validate/ack code with the core
(behaviour-preserving, proven by its existing acceptance and integration suites unchanged); (2) adds
`ai.vector_not_finite` (Finding 4); (3) adds `payload.fields` (Finding 1) and the `chunk_index` column and sweep
(Finding 2); (4) returns the valid prefix and the first bad record instead of `n = 0` (Finding 3). Config names and
codes already shipped are kept; new ones are additive. It must not weaken anything pgvector does today.

## Alternatives considered

1. **Copy the pgvector connector for each store** (what the AI design implies: "Qdrant fast-follow follows the identical
   shape"). Lost: it copies Findings 1 to 4 into every store, and the next fix must be applied four times. The pgvector
   destination is 567 lines, and its validation, key extraction, metadata mapping and batching do not depend on Postgres.
2. **One connector, many stores** (`conduit-connector-vector` with a `store:` setting). Lost: one release train and one
   dependency graph for stores with unrelated clients (pgx, gRPC, an HTTP client, a native Lance library), and the
   native Lance library would be loaded, or at least shipped, for every user. It breaks the repository-per-system and
   registry-entry-per-system convention.
3. **The core as its own module from the first PR.** Lost for now: only one real store implementation is being built, and
   a published module would freeze an interface and its error codes before Qdrant has tested them. Kept as the next
   step (E1), triggered by the second real consumer.
4. **A processor that does validation and fold, with destinations kept thin.** Lost: a processor cannot know the store's
   dimension or key kind, runs before batching so it cannot fold across the batch the destination builds, and ack
   correctness belongs at the destination. A `vector.validate` processor could still be useful as an early check; it is
   not needed for correctness and is not built (YAGNI).
5. **Skip bad records (a `skip` policy).** Lost, and prohibited: invariant 3 and the October rule. The engine's DLQ is the
   only policy.
6. **LanceDB by writing Lance files from Go ourselves.** Lost: see option E.
7. **Wait for the Rust SDK before doing LanceDB at all.** Lost for the beta, kept as GA: it delays a store people ask for
   behind an SDK in preview, while option A is real today with a hard gate. The cost is the platform restriction, which
   is explicit.

## Failure modes (core)

| # | Case | Required behaviour | Test |
| --- | --- | --- | --- |
| C1 | Wrong-length vector mid-stream | refused before send; `ai.vector_dimension_mismatch`; prefix acked; DLQ or stop per policy; store never sees it | `TestWriter_WrongDimensionMidBatch` |
| C2 | NaN, +Inf, -Inf at any index | `ai.vector_not_finite` with the element index | `TestDecode_NonFinite` (property test, `rapid`, all float32 specials) |
| C3 | Missing vector, wrong type, empty array | `ai.vector_missing` / `ai.vector_invalid` | `TestDecode_MissingAndInvalid` |
| C4 | All-zero vector | refused by default; allowed with `vector.zero: allow` | `TestDecode_ZeroVector` |
| C5 | Duplicate key in a batch | folded; last operation wins; the folded-away records are acked with the winner | `TestFold_LastWins`, property `TestFold_Property_EqualsSequentialApply` |
| C6 | Upsert then delete of one key in a batch | one delete | `TestFold_UpsertThenDelete` |
| C7 | Delete-by-source barrier between operations on one key | order preserved across the barrier | `TestFold_BarrierOrder` |
| C8 | Store error mid-batch, partial application | `n` counts only confirmed chunks; the error chunk and everything after is returned; replay converges | `TestWriter_StoreErrorMidBatch` |
| C9 | Ambiguous timeout | retried; if budget exhausted, `write_state_unknown`, not acked | `TestWriter_AmbiguousTimeout` |
| C10 | `429` with `Retry-After` | waited, retried, not a record failure | `TestRetry_RetryAfter` |
| C11 | Batch above the store's limits | split in order | `TestWriter_SplitsAtLimits` |
| C12 | `SIGKILL` mid-batch (real engine, `tests/chaos` shape) | restart, replay, store contents equal the source contents; no duplicate | `TestChaos_KillMidBatch_<store>` per connector |
| C13 | `SIGTERM` | in-flight batch completes or is nacked; checkpointed; no loss | `TestShutdown_Drains` |
| C14 | Update that shrinks a document | sweep removes the stale chunks after the new ones are confirmed; crash between the two converges | `TestSweep_ShrinkingDocument`, `TestSweep_CrashBetweenUpsertAndSweep` |
| C15 | Document grows | no sweep needed; new chunks inserted | `TestSweep_GrowingDocument` |
| C16 | Chunks of one document straddle two `Write` calls | sweep only after the call carrying `index = count-1`; a crash between replays both | `TestSweep_SplitAcrossBatches` |
| C17 | `ai.chunk.count` absent | `ai.vector_missing_chunk_count`, pipeline stops; passes only with `sweep.allowStale` and a `warn` on every Open | `TestSweep_CountAbsent_FailsClosed`, `TestSweep_CountAbsent_AllowStale` |
| C23 | pgvector rows with `chunk_index IS NULL` at Open | `pgvector.legacy_rows_unindexed` with the count and the backfill statement; never swept | `TestOpen_LegacyRowsRefused`, `TestSweep_NeverDeletesNullIndexRows` |
| C18 | Tombstone for a source key with many chunks | `DeleteBySource(sk, 0)`; every chunk gone | `TestDelete_FanOutBySource` |
| C19 | A source key that is a prefix of another | exact match only | `TestSweep_ExactMatchOnly` |
| C20 | Payload field configured but absent | `vector.payload_field_missing`; never an omitted field | `TestDecode_PayloadFieldMissing` |
| C21 | A key longer than the store's id limit | refused; never truncated | `TestDecode_KeyTooLong` |
| C22 | Tail after a bad record under DLQ | measured through the real engine; result recorded in this doc | `TestEngine_BadRecordTail_DLQ` |

## Upgrade and rollback

- **New connectors** (Qdrant, Turbopuffer, LanceDB, Pinecone-rebuilt): new configs; nothing to migrate.
- **Core versioning.** `conduit-vectorcore` follows semver with a compatibility test: each connector's CI runs the
  `storetest` suite of the core's `vN` and of `vN+1` (the pending release). Error codes and config names are public:
  renaming one is a breaking change, announce (release notes), warn (a deprecation log with the code), remove after two
  minors (CLAUDE.md).
- **pgvector.** The PR adds a nullable `chunk_index int` column with the migration `ALTER TABLE ... ADD COLUMN IF NOT
  EXISTS chunk_index int`, run by the connector at Open **only** when `schema.migrate: true` (a loud, first-run opt-in;
  otherwise Open refuses with `pgvector.schema_outdated` naming the statement). Existing rows have `NULL`
  `chunk_index`: Open then **refuses** with `pgvector.legacy_rows_unindexed` until the operator runs the documented
  backfill (see _Stale-chunk sweep_), or sets `sweep.allowStale`. The sweep never deletes a `NULL` row. Rollback: the
  old connector ignores the extra column. `payload.fields` adds an optional column; the default is none, so nothing
  changes without opting in.
- **`ai.chunk.count`.** Additive metadata. An older `ai.chunk` simply lacks it (C17). Rollback of the chunker removes it
  and the sweep then fails closed (`ai.vector_missing_chunk_count`), by design.
- **Qdrant.** The UUIDv5 namespace and `conduit_key` payload field are frozen at first release and recorded in the
  connector's package doc. A different derivation would orphan every stored point, so it needs a versioned migration and
  an upgrade test.
- **Rollback of a connector release.** Stores keep their points; the older connector reads and writes the same ids.
  Config settings added later are ignored by older versions only if they are optional; every new setting in this design
  is optional or has a default that preserves the previous behaviour.
- **LanceDB table pin.** Adding the pin to an existing table is a one-time `table.createPin: true` first-run step
  (the object-storage family's `createPin`), logged at `warn`.

## Test plan

Each connector ships these before it is marked supported, and none is claimed before it is in CI
(CLAUDE.md, "Process maturity"):

- **Unit and property** (`rapid`): decode, fold (equivalence with sequential apply), key derivation (stable bytes across
  releases: a golden test for the UUIDv5 derivation), retry classification.
- **`storetest` conformance** against the real store: idempotent upsert, delete of a missing key, wrong-dimension
  refusal at Open and per record, fold, sweep, fan-out delete, batch splitting at the store's limits.
- **Acceptance suite v2** of the connector SDK (the connector contract).
- **Kill test**: `SIGKILL` mid-batch and mid-sweep with a real engine, then compare store contents with the source.
- **External-state suite**: the catalogues above, one named test per row.
- **Guard mutation** (`tools/guardmut`): each `// guard:` line has a named test that must fail without it.
- **benchi** shape per store for the throughput claim, committed config; no number is published without it.
- **RAG template e2e** per store (below).

**What cannot be tested today**, stated so no one claims it: Turbopuffer and Pinecone (no emulator, no key, D3);
LanceDB on real S3 and DynamoDB (an AWS account with a cap, D3); Qdrant clustering (single node in CI); MinIO's
conditional-put enforcement on the paths Lance uses (the probe test is the evidence, UNVERIFIED until it runs).

## RAG templates

One template per store, per CLAUDE.md ("every AI component ships with a working RAG-sync template update"), in
`cmd/conduit/root/pipelines/templates/`, same shape as `postgres-pgvector-rag` (Postgres CDC, `ai.chunk`, `ai.embed`,
the destination), each with a README stating the delivery semantics, the dimension setting that must match the model,
and the store's pin step:

| Template | Needs | CI |
| --- | --- | --- |
| `postgres-qdrant-rag` | `qdrant/qdrant` container | `rag-template-e2e` (compose), path-filtered like the existing one |
| `postgres-turbopuffer-rag` | API key, region | scheduled, secrets-gated, **cannot run on fork PRs**; template ships `experimental` until D3 |
| `postgres-lancedb-rag` | glibc host (not the official image) | compose with MinIO on a glibc image; the README states the platform gate |
| `postgres-pinecone-rag` | API key, index | scheduled, secrets-gated, as Turbopuffer |

The existing `postgres-pgvector-rag` template gains the `payload.fields` text example and the backfill step when the pgvector
adoption PR merges. `rag-template-e2e` is path-filtered and so cannot become a required context without the
always-report restructure (CLAUDE.md, Process maturity); each new template follows that caveat and is not made required
here.

## Risk tier per PR

| PR | Scope | Tier | Why |
| --- | --- | --- | --- |
| V0 | This document | Tier 2 | Docs |
| V1 | `internal/vectorcore` in `conduit-connector-qdrant`: decode, fold, writer, retry, `storetest`, `fakestore`, guards | **Tier 1** | Ack logic and validation (invariants 1, 3, 6) |
| E1 | Move `internal/vectorcore` to `ConduitIO/conduit-vectorcore` unchanged, tag `v0.1.0`, Qdrant imports it | Tier 2 | A move and an import-path change, tests unchanged |
| V1b | `ai.chunk` emits `ai.chunk.count` (`conduit-processor-ai`) | Tier 2 | Additive metadata; the data-path change is in V1 |
| Q1 | Qdrant scaffold, config, Open checks, pin, compose, `collection.create` | Tier 2 | No record flow |
| Q2 | Qdrant write path on the core, sweep, kill test, external-state suite | **Tier 1** | Record flow, ack |
| Q3 | Qdrant acceptance, registry entry, benchi, docs, `llms.txt`, runbooks, template `postgres-qdrant-rag` | Tier 2 | Docs and certification |
| G1 | pgvector adopts the core, adds `payload.fields`, `chunk_index`, sweep | **Tier 1** | Record flow, serialized table shape |
| T1 | Turbopuffer scaffold, Open checks, request-shape tests, recording server | Tier 2 | No record flow |
| T2 | Turbopuffer write path, sweep, catalogue (needs D3 for verification) | **Tier 1** | Record flow, ack |
| T3 | Turbopuffer acceptance on a real key, registry, docs, template | Tier 2 | Blocked on D3 |
| L1 | Platform gate, probe, pin, lineage checks, MinIO and local harness | Tier 2 | Open-time checks, no record flow |
| L2 | LanceDB write path on `merge_insert`, post-commit duplicate check, kill test | **Tier 1** | Record flow, ack, commit protocol |
| L3 | Catalogue remainder, S3/DynamoDB lane, registry (`beta`), docs, template | Tier 2 | Tests and docs |
| P1 | Pinecone rebuild on the core (after a consistency spike) | **Tier 1** | Record flow, ack |
| P2 | Pinecone acceptance, registry, template | Tier 2 | Blocked on D3 |

Tier 1 PRs need DeVaris's sign-off with fresh context, a failure-mode analysis, and a verdict at the head SHA.
Each new connector repository gets the CODEOWNERS Tier 1 paths and the `tier1-review` status before its first Tier 1
PR merges, the same condition as the Iceberg and object-storage designs.

## Roadmap changes proposed

| Today | Proposed | Why |
| --- | --- | --- |
| v0.24: "Not before this release: Qdrant destination" | v0.24: **Qdrant destination** on the vector core (Q1 to Q3), with `postgres-qdrant-rag` | The roadmap already names it; the core is built with it |
| v0.28: "certify Pinecone from labs; build a Turbopuffer destination" | **Turbopuffer to v0.25**, built on the core (needs D3 for verification). **Pinecone to v0.26 as a rebuild** (not "certify from labs"; it cannot pass the bar) | The core exists after Qdrant, so each added store is small; waiting for v0.28 for a store whose API fits the core is the wrong order. The labs connector fails every check certification applies |
| (none) | **v0.26: LanceDB destination (beta)**, Go on `lancedb-go`, glibc only; GA decision between that and Rust at v0.28 | New; a hard platform gate and a Rust follow-up |
| (none) | **v0.25: core extracted (E1), then pgvector adopts it** (G1) and `ai.chunk.count` (V1b) | Closes findings 1 to 3 on the shipped RAG path |
| "Keep your RAG index fresh" template line | one template per store, each landing with its connector | CLAUDE.md |

v0.24 is "Production at scale" and already carries protocol v2 removal, the arch-v2 default flip, replay and backfill,
and the Rust SDK carry-over. Q1 to Q3 are about 10 build days plus the core (V1, about 5). Whether v0.24 can hold that
is DeVaris's call; the alternative is Qdrant in v0.25 together with the pgvector adoption, which changes nothing else
here (D2).

## Open decisions for DeVaris

| # | Decision | Recommendation |
| --- | --- | --- |
| D1 | **Core location**: internal package in the Qdrant repository with extraction at the second real consumer (chosen), or a separate module now. | Internal first. Only the fake store and the unwired pgvector code exist to design against, and a published module freezes an untested interface. Extraction is PR E1 (a move), done before G1 or T1 starts. If you want the module now, E1 folds into V1 and nothing else changes. |
| D2 | **v0.24 scope.** Hold Qdrant and the core in v0.24, or move both to v0.25 with pgvector adoption and Turbopuffer. | Hold Qdrant and the core in v0.24 if the arch-v2 flip and protocol work are not slipping; the core's first PR (V1, Tier 1) needs your sign-off week budgeted. Otherwise v0.25 for all of it, and say so in the roadmap now. |
| D3 | **Cloud accounts and budget caps for CI**: a Turbopuffer organisation and API key with a monthly cap, a Pinecone project and key with a cap, and an AWS account (S3, DynamoDB) with a cap for the LanceDB lane. None is provisioned. Secrets are repository secrets, scheduled runs on `main` are the evidence, fork PRs cannot use them. | Approve one cap per vendor (Turbopuffer and Pinecone are small; Lance needs S3 and a DynamoDB table). Without D3: Turbopuffer and Pinecone ship **experimental, unverified, not certifiable**, and the registry entry says so. |
| D4 | **Sweep default for pgvector.** Fail closed at adoption (`ai.vector_missing_chunk_count`; legacy `NULL` rows refused at Open with a backfill statement), or any softer default. | Fail closed, as designed: no warn-only default (October rules). Make it survivable by order of release: `ai.chunk` with the count ships and is in the registry first; the pgvector adoption release notes lead with the upgrade order and the backfill statement; `sweep.allowStale` is the loud exit for users who accept stale chunks. You may still decide to hold the adoption release until you are comfortable with the stop. |
| D5 | **LanceDB: Go beta on `lancedb-go` with the glibc-only gate** (not the official Alpine image, no Intel macOS), or wait for the Rust SDK and build in Rust. | Go beta behind the gate; Rust is the GA path, decided at v0.28. If "not in the official image" is unacceptable for the beta, the answer is Rust and LanceDB moves to v0.27 or later. |
| D6 | **Tail after a bad record.** If V1's engine test shows valid records after a bad one are dead-lettered under a DLQ policy, choose: an additive per-record result in the SDK destination adapter (a design doc and a Tier 1 SDK PR), or accept the DLQ behaviour for the first releases. | Do the engine test first (it is in V1). If the tail is dead-lettered, write the SDK design; do not merge it in this family's PRs. Nothing is lost either way. |
| D7 | **Residuals that cannot be detected** (a Qdrant or Lance restore that preserves the pin or removes our versions, a Turbopuffer namespace recreated with no identity exposed). | Each has a fail-closed interim in its catalogue row: Open refuses (`*.restore_undetectable`, `*.recreate_undetectable`) unless a loudly named opt-in is set, and detectable variants stop the pipeline loudly (post-write pin verification, lineage). For GA, a durable per-connector watermark design (a persisted last-write identity checked at Open) removes the residual; block GA on it. |
| D12 | **Written acceptance of each residual, per connector.** Under the October rules only you can accept a deferral, in writing on the PR, and it still needs the fail-closed interim above. One acceptance per connector: Qdrant, Turbopuffer, LanceDB. | Accept for beta, one line on each connector's first Tier 1 PR (Q2, T2, L2); that PR is not merged without it. Without it the connector ships with the opt-in as the only way to start and `experimental` in the registry. |
| D8 | **Version guards** (Qdrant `update_filter`, Turbopuffer `upsert_condition`): reject a write whose version is older than the stored one, which stops the transient regression on replay. | Not in V1. It needs a monotonic field in the record that no source guarantees, and the convergence argument already holds. Revisit with a concrete user and a design doc. |
| D9 | **Native binary supply chain** for `lancedb-go` (an opaque `lancedb-c` payload delivered as a Go module, not reproducible from our repository): accept with `go.sum` pinning and a hash recorded in the connector's release notes, or require a build from source in our CI. | Accept for the beta with the hash recorded; require source builds for GA. Record the Lance version in the connector's package doc and check it against the list of versions with the duplicate-key fixes. |
| D10 | **Pinecone: Go SDK generation** (`v7` Documents API versus `v6`/`v1` legacy vectors). | Decide in the Pinecone consistency spike, with the delete-by-filter question, before P1. The labs connector's legacy API is a reason to check, not a reason to keep it. |
| D11 | **Ownership**: transferring `conduitio-labs/conduit-connector-pinecone` (and anything else reused) into `ConduitIO`, as with `mysql` and `elasticsearch`. | Rebuild fresh in `ConduitIO` and archive the labs repository with a pointer, rather than transferring a connector that fails its own bar. |

## Effort estimate

Agent-days. Model as in `20261203-iceberg-destination-beta.md`: **build days** plus review rounds, 4 rounds per Tier 1
PR and 2 per Tier 2 PR, 0.5 to 2 hours per round, one agent-day = 8 hours. Review days are therefore 0.25 to 1.00 for
Tier 1 and 0.13 to 0.50 for Tier 2.

| PR | Tier | Build (d) | Review (d) | Total (d) |
| --- | --- | --- | --- | --- |
| V1 core in the Qdrant repository, `storetest`, `fakestore`, guards, engine tail test | 1 | 5 | 0.25-1.00 | 5.25-6.00 |
| E1 extract to `conduit-vectorcore` | 2 | 1 | 0.13-0.50 | 1.13-1.50 |
| V1b `ai.chunk.count` | 2 | 0.5 | 0.13-0.50 | 0.63-1.00 |
| Q1 Qdrant scaffold, Open, pin | 2 | 2 | 0.13-0.50 | 2.13-2.50 |
| Q2 Qdrant write path, sweep, kill, catalogue | 1 | 3.5 | 0.25-1.00 | 3.75-4.50 |
| Q3 acceptance, registry, docs, template | 2 | 2 | 0.13-0.50 | 2.13-2.50 |
| G1 pgvector adopts the core | 1 | 3 | 0.25-1.00 | 3.25-4.00 |
| T1 Turbopuffer scaffold, recording server | 2 | 2 | 0.13-0.50 | 2.13-2.50 |
| T2 Turbopuffer write path, sweep | 1 | 3 | 0.25-1.00 | 3.25-4.00 |
| T3 acceptance on a real key, docs, template | 2 | 1.5 | 0.13-0.50 | 1.63-2.00 |
| L1 LanceDB gate, probe, pin, lineage, harness (the first spike is here: musl, API surface, table metadata, version operations) | 2 | 6 | 0.13-0.50 | 6.13-6.50 |
| L2 LanceDB write path, duplicate check, kill | 1 | 4 | 0.25-1.00 | 4.25-5.00 |
| L3 LanceDB catalogue, cloud lane, docs, template | 2 | 3 | 0.13-0.50 | 3.13-3.50 |
| P1 Pinecone rebuild on the core | 1 | 3.5 | 0.25-1.00 | 3.75-4.50 |
| P2 Pinecone acceptance, docs, template | 2 | 1.5 | 0.13-0.50 | 1.63-2.00 |
| **Total** | | **42.5** | | **44.2-53.0** |

Not in the number: waiting for DeVaris's Tier 1 sign-offs; account setup and caps (D3); the Rust LanceDB GA path (a
separate design after the Rust SDK reaches `0.1.0`); the SDK per-record result (D6); a durable watermark design (D7);
`lancedb-go` surprises (the first spike item, L1, is where the build is least certain: musl, the exposed API surface,
table metadata and version-operation visibility, the embedded Lance version).

**Named spikes**, each a short document in the PR that runs it, with commands and outputs cited:

1. LanceDB: the Go signatures of merge insert, delete, version listing, table metadata, and the operation type of a
   version; whether `lancedb-c` loads on Alpine; the Lance version inside `v0.2.0`.
2. Qdrant: the `delete` by payload filter call over gRPC on `v1.20.3`; NaN over gRPC; replication and `wait`.
3. Turbopuffer: namespace metadata fields (is there an identity?); duplicate-id behaviour; dimension error shape; the
   client's real default retries. Needs D3.
4. Pinecone: durability at upsert return, delete by metadata filter, the Go SDK generation. Needs D3.
5. Engine: what happens to the tail after a short `Write` under a DLQ policy on arch-v2.

## Related

- `ROADMAP.md`: v0.24 "Not before this release: Qdrant destination"; v0.28 "certify Pinecone from labs; build a
  Turbopuffer destination"; "Keep your RAG index fresh from Postgres" (v0.20)
- `docs/design-documents/20260724-ai-pipeline-components.md`: sections 5 and 6 (the vector destination and upsert
  idempotency), section 9 (error codes); this document extends them to a family and corrects the delete-only fan-out
- `docs/design-documents/20261203-embeddings-consolidation-and-generator-fold.md`: `ai.embed` as the one embedding
  processor, the producer of the vector field
- `docs/design-documents/20261203-iceberg-destination-beta.md` and `20261203-gcs-azure-parquet-object-storage.md`: the
  external-state catalogue style, the store pin, lineage and fail-closed interims reused here
- `docs/design-documents/20261203-http-webhooks-family-core.md` and `20261203-v023-catalog-plan.md`: what a family core
  is, and the CI-credential decision (item 3) that D3 extends
- `docs/design-documents/20261203-rust-sdk-preview.md` and `20260722-rust-connector-sdk.md`: the Rust path for LanceDB GA
- `docs/design-documents/20261129-funnel-flush-on-idle-and-the-ack-floor.md`: the engine's ack path the core's `n`
  rests on
- `ConduitIO/conduit-connector-pgvector`, `ConduitIO/conduit-processor-ai`, `ConduitIO/conduit-connector-qdrant`,
  `conduitio-labs/conduit-connector-pinecone`, `lancedb/lancedb-go`, `turbopuffer/turbopuffer-go`, `qdrant/go-client`
- External: `https://turbopuffer.com/docs/{write,guarantees,limits,schema,api-overview,testing,byoc}`,
  `https://qdrant.tech/documentation/manage-data/points/index.md`, `https://docs.pinecone.io/release-notes/2026`,
  `https://lance.org/guide/object_store`, `https://lance.org/format/table/transaction`,
  `https://docs.lancedb.com/enterprise/v1-16-1/maintenance/cleanup`, `https://github.com/lancedb/lancedb-go`
