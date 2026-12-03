# Rust SDK preview: gRPC connectors and ABI v1 processors

## Summary

**Status: Proposed (2026-12-03).** Design only; no code is written until DeVaris accepts it and decides the items
in [Decisions for DeVaris](#decisions-for-devaris), including creating the repository.

Roadmap item (v0.23): "Rust SDK (preview): gRPC connectors and WASM processors on the existing processor ABI, with
`conduit connector new --lang rust`".

The preview ships one new repository, `ConduitIO/conduit-sdk-rust`, with a Cargo workspace that lets a Rust author
build:

- **source and destination connectors** that run as standalone go-plugin binaries over
  `conduit-connector-protocol` **v3 only**, served with `tonic`;
- **processors** compiled to `wasm32-wasip1` that speak the existing processor ABI v1 (the `conduit` host module
  and `processor.v1` protobuf commands), declaring `structured_values_v2`.

Nothing in the engine, the connector protocol or the processor ABI changes. The engine-side work is the
`--lang rust` scaffold templates and nothing else. One small seam lands in `conduit-connector-sdk` so the Go
acceptance suite v2 can drive a connector binary over the wire; that seam is how a Rust connector proves it is a
connector, and it serves Python too.

This builds on [the 2026-07-22 Rust connector SDK design](20260722-rust-connector-sdk.md), which remains the
reference for the go-plugin handshake (its §1.1–1.2, §1.5) and graceful shutdown (§2.5). This document narrows
it to a shippable preview and changes four of its decisions:

| 2026-07-22 design | This design | Why |
| --- | --- | --- |
| Protocol v2 (`google.protobuf.Struct` records) | Protocol v3 only (`opencdc.v2`, lossless values) | v3 shipped in v0.21; v2 gets its deprecation warning in v0.23 and can be removed from v0.24 |
| Rust-native, in-process port of the v1 acceptance suite | Go acceptance suite v2 run against the binary over gRPC | v2 is written against `pconnector` interfaces, so a launched binary is a drop-in; one suite, real `kill -9` |
| Connectors only; WASM out of scope | Connectors and ABI v1 processors, one repo | The roadmap item includes processors; both share the OpenCDC types and codegen |
| `async_trait` object-safe traits | Native `async fn` in traits, generic `serve` | No boxing per call; nothing needs a trait object |

The WASM component host is decided separately in
[ADR 20261203](../architecture-decision-records/20261203-wasm-component-host-out-of-process-wasmtime.md). The preview
does not depend on it.

## Context

### What exists

- **Connector protocol v3** (`conduit-connector-protocol` v0.12.x, `proto/connector/v3`) carries
  `opencdc.v2.Record` with int64, uint64, bytes and decimal values
  ([ADR 20261015](../architecture-decision-records/20261015-lossless-structured-values-protocol-v3.md)). Conduit
  offers `{1, 2, 3}` through go-plugin's `VersionedPlugins` (`pconnector/client/client.go`). v0.12.0 added
  `Destination.Open.Response.ordered_acks`: a plugin that sets it promises acks form a prefix of the received
  records, one ack per record, none after Teardown begins or the stream ends. The Go SDK sets it
  (`conduit-connector-sdk/destination.go`). Conduit v0.22.0 depends on protocol v0.12.0; v0.21.0 on v0.11.1, which
  has v3 but not `ordered_acks`.
- **Source ack contract.** Acks reach the source in the order its records were produced, and the SDK calls the
  connector's `Ack` once per position. The engine bounds how many admitted acks it holds
  ([bounded source ack backlog](20261130-bounded-source-ack-backlog.md)): a plugin that acks slowly slows the
  pipeline to its ack rate, with bounded memory.
- **Processor ABI v1.** WASI Preview 1 command module; `_start` loops on `command_request` / `command_response`
  imported from module `conduit`, plus `create_schema`, `get_schema` and `http_request` (host-mediated egress).
  Each import takes `(ptr, size) -> u32`; a return value larger than `size` means "grow the buffer and call again";
  values at or above `ErrorCodeStart` (`u32::MAX - 100`) are errors (`conduit-processor-sdk`, `wasm/imports.go`,
  `pprocutils/errors.go`). Commands are `Specify`, `Configure`, `Open`, `Process`, `Teardown`
  (`proto/processor/v1/processor.proto`). The host sends `records_v2` only to a guest that sets
  `structured_values_v2` (`pkg/plugin/processor/standalone/processor.go`). The host bounds each `Process` call
  with `sdk.process.timeout` and terminates a hung guest (#3487, open).
- **Acceptance suite v2** (revision 2.0.0, `conduit-connector-sdk` v0.16.0+,
  [design](20261013-acceptance-suite-v2.md)). Its cases drive `pconnector.SourcePlugin` /
  `pconnector.DestinationPlugin`, the interfaces Conduit uses over gRPC. Section 5 of that design says non-Go
  connectors reach the same cases by obtaining those interfaces from `pconnector/client`, and that the runner for
  it is not built yet. It still is not: there is no `conduit plugins conformance`, no spec repository, no
  kitchen-sink connector and no shared OpenCDC test vectors in the org today (checked 2026-12-03).
- **Python precedent.** `conduit-connector-sdk-python` ships its own in-process harness with its own contract tag
  (`CONTRACT_VERSION = "2026-08.v2"`, `src/conduit/connector/testing/acceptance.py`) and speaks protocol v2. It is
  a second suite that has already drifted from the Go one in name and content. This design does not repeat that.
- **Scaffolding.** `pkg/scaffold` drives `conduit connector new` / `conduit processor new`. Go templates are
  vendored snapshots of the upstream template repos; the Python connector template is authored in this repo
  (`pkg/scaffold/template/connector_python`). Errors are coded (`scaffold.toolchain_unavailable`,
  `scaffold.unsupported_language`, `scaffold.build_failed`, ...) and the command has `--json`.

### Constraints

- CLAUDE.md: Rust is a full-tier official language; never change `conduit-connector-protocol` without a versioning
  discussion (this design changes nothing in it); no speculative generality; data-integrity invariants 1–7 hold in
  any SDK, because a connector built on the SDK is on the data path.
- The parity rule in ROADMAP.md: a full-tier SDK reaches parity with a protocol change within one minor release.
- The engine stays one static Go binary. A Rust connector is a separate process, like every standalone connector.

## Scope of the preview

| In | Out (and where it goes) |
| --- | --- |
| `Source`, `Destination`, `Specify`, lifecycle hooks (`OnCreated`/`OnUpdated`/`OnDeleted`) on protocol v3 | Protocol v1/v2 (never) |
| Config struct derive producing the parameter spec and validations (`config.v1.Parameter` parity) | Schema extraction/encoding middleware (`sdk.schema.*`); records cross without schema metadata — see Decisions |
| Source read loop with bounded buffering, ordered acks, `Stop` returning the exact last position | SDK-side destination re-batching (`sdk.batch.size`/`delay`); the engine already batches |
| Destination write loop declaring `ordered_acks`, partial-batch results | Connector-utilities schema service client (follows schema middleware) |
| `Processor` trait on ABI v1 for `wasm32-wasip1`; `http_request`, `create_schema`, `get_schema` bindings | Component-model processors (ADR 20261203, v0.24+); gRPC `processor/v2` processors (future work: the runtime does not exist yet, planned v0.24; Rust within one minor of it) |
| `conduit connector new --lang rust` and `conduit processor new --lang rust` | Processor state API (v0.25, all languages at once) |
| Go acceptance suite v2 over the wire for connectors; e2e for processors | Rust embedded client (separate roadmap item) |
| crates.io releases at `0.x`, per-platform connector binaries in the template's release workflow | `1.0` / GA (criteria below) |

## Design

### 1. Repository and crate layout

New repository `ConduitIO/conduit-sdk-rust`, Apache-2.0, one Cargo workspace, all crates versioned together.

```text
conduit-sdk-rust/
  Cargo.toml                 # workspace; one version for every crate
  proto/                     # buf export of the pinned .proto sources (see §2), committed
  crates/
    conduit-opencdc/         # Record, Operation, Change, Data, Value (lossless), Position, Metadata;
                             #   opencdc.v2 <-> Rust conversion; no tokio, builds for wasm32-wasip1
    conduit-protocol/        # generated prost (always) + tonic (feature "grpc") code; #[doc(hidden)] API
    conduit-sdk-macros/      # #[derive(Config)]: parameter spec + validation from a struct
    conduit-connector-sdk/   # Source/Destination traits, serve(), go-plugin handshake, run loops (tokio, tonic)
    conduit-processor-sdk/   # Processor trait, export! macro, ABI v1 binding; wasm32-wasip1 only, no tokio
  kitchen-sink/              # config-driven reference connector + processor for the acceptance runs (§4)
  examples/
    generator-source/        # source, round-trips with file-destination in the acceptance fixture
    file-destination/
    field-upper-processor/   # ABI v1 processor
  acceptance/                # fixtures for the Go runner (§4)
  .github/workflows/         # lint, test, proto-drift, acceptance, compat-nightly, audit, release
```

Why one repository: the connector and processor crates share `conduit-opencdc` and the pinned protocol sources.
Two repositories, mirroring Go, would need a third for the shared crate or would duplicate it; the Python SDK
merged its two distributions for the same reason ([Python GA](20261016-python-ga-merged-distribution.md)).

Dependencies are kept to what the job needs: `tokio`, `tonic`, `prost`, `tower`, `serde`, `thiserror`,
`tracing` for connectors; `prost` and `serde` only for processors. Each is justified in the PR that adds it.

### 2. Tracking the protocol

- **Sources.** `proto/` holds a `buf export` of: `conduit-connector-protocol` `proto/connector/v3`; `conduit-commons`
  `opencdc/v2` and `config/v1`; `conduit-processor-sdk` `proto/processor/v1` and `proto/procutils/v1`; go-plugin's
  `GRPCController`/`GRPCBroker` protos (as in the 2026-07-22 design, §1.5). Each is pinned to a tag in
  `proto/PINS` (for example `conduit-connector-protocol v0.12.1`).
- **Generated code is committed**, so authors never need `protoc`. A `proto-drift` job regenerates from the pins on
  every PR and fails on any diff.
- **Version offered.** The SDK offers protocol v3 and nothing else. Against a Conduit that offers no v3 (before
  v0.21), go-plugin's negotiation fails at launch with a version error; the SDK's README states the minimum Conduit
  version, and the handshake failure message names it.
- **`ordered_acks`.** Always set. A v0.21 host does not know the field and ignores it, which is the conservative
  behaviour the protocol documents.
- **New protocol versions.** When `conduit-connector-protocol` adds v4, the SDK adds it within one minor release
  (parity rule) and keeps v3 until the engine removes it under the announce → warn → remove policy.
- **Early warning.** `compat-nightly` regenerates from each repository's `main`, builds, and runs the acceptance
  fixtures against the latest Conduit nightly. A failure opens an issue; it does not block PRs.

### 3. The connector API

Traits use native `async fn` (stable since Rust 1.75), with `Send` futures declared through `trait_variant`.
`serve::<MyConnector>()` is generic, so there is no dynamic dispatch on the record path.

```rust
pub trait Source: Send + 'static {
    type Config: Config;
    type Reader: SourceReader;
    type Acker: SourceAcker;

    fn new(cfg: Self::Config) -> Self;
    /// Called with the last position Conduit has durably processed, or None on first run.
    /// Returns two owned halves so reads and acks run concurrently without a shared lock.
    async fn open(self, position: Option<Position>) -> Result<(Self::Reader, Self::Acker), ConnectorError>;
}

pub trait SourceReader: Send + 'static {
    /// Up to `max` records. An empty Vec means nothing is available now; the SDK backs off and calls again.
    async fn read(&mut self, max: usize) -> Result<Vec<Record>, ConnectorError>;
    async fn teardown(self) -> Result<(), ConnectorError>;
}

pub trait SourceAcker: Send + 'static {
    /// Called once per position, in production order, only after Conduit reports the record durable downstream.
    async fn ack(&mut self, position: Position) -> Result<(), ConnectorError>;
}

pub trait Destination: Send + 'static {
    type Config: Config;
    fn new(cfg: Self::Config) -> Self;
    async fn open(&mut self) -> Result<(), ConnectorError>;
    /// Must return only after the records are durable in the target (invariant 1).
    async fn write(&mut self, records: &[Record]) -> Result<(), BatchError>;
    async fn teardown(&mut self) -> Result<(), ConnectorError>;
}

pub struct BatchError { pub written: usize, pub error: ConnectorError }
// Lifecycle hooks (on_created / on_updated / on_deleted) are default methods on Source and Destination.
```

The split reader/acker is the main change from the 2026-07-22 design. Conduit reads and acks concurrently; with a
single `&mut self`, either acks wait behind a long `read` (a CDC source blocks in `read` for seconds) or the SDK
would have to cancel `read`, which requires every author to write cancellation-safe reads. Owned halves, the same
pattern as `TcpStream::into_split`, avoid both.

Errors map to gRPC statuses with `google.rpc.ErrorInfo`, domain `conduit`, reason from the `plugin.*` registry in
the [parity design](20261008-sdk-parity-and-open-plugin-protocol.md). `ConnectorError::backoff_retry` is the
"try again later" signal, as in Go. Logs go to stderr as JSON lines in the format the engine's plugin log reader
parses; Phase 0 verifies the exact format against a running Conduit and cites it.

### 4. Acceptance plan

**One suite, over the wire.** Rust connectors pass the Go acceptance suite v2, not a Rust port of it.

1. **Seam in `conduit-connector-sdk` (Go, Tier 2).** Add a driver option that obtains `pconnector.SourcePlugin` and
   `pconnector.DestinationPlugin` from `pconnector/client` by launching a binary, instead of wrapping an in-process
   `sdk.Connector` (`AcceptanceTestDriver.Connector()` with `NewSourcePlugin`/`NewDestinationPlugin`, as
   `acceptance_v2_harness.go` does today). The cases, IDs and claims are unchanged. The report gains a `transport`
   field (`in_process` or `standalone`). That changes the report format, so it may need a suite revision bump: if
   the report schema is part of the revision's pinned content, it is at least a minor revision on top of the
   unreleased 2.0.1, decided in the seam PR with the `conduit-connector-sdk` maintainers, not assumed. This is the
   runner section 5 of the acceptance v2 design left unbuilt.
2. **A runner command** in the same repository, `cmd/acceptance-runner`, taking a fixture file: the binary,
   source and destination configs pointing at the same system (the `ConfigurableAcceptanceTestDriver` round trip),
   and the capability claims. It runs `AcceptanceTestV2` and writes the report. Because the connector is a real
   process, the crash cases can send it SIGKILL, which the in-process suite can only approximate (its
   `AcceptanceProcessDeathDriver` hook).
3. **Rust CI** runs the runner, pinned to a released `conduit-connector-sdk`, on every PR against: the kitchen-sink
   connector (config-driven: fail at record k, block for T, slow acks, configurable position format, as described
   in the parity design) and the `generator-source` + `file-destination` pair. A failing case blocks the PR.
4. **Record vectors.** A Go test in the seam PR writes `opencdc.v2` records covering every value kind, nil and raw
   payloads, tombstones, all four operations and metadata, as canonical JSON plus Go-deterministic protobuf bytes.
   The Rust crate tests decode → Rust type → encode → decode against them with `proptest` round trips on top.
   These become the shared vectors the parity design calls for.
5. **Processors have no conformance suite yet** (the runner's processor surface is v0.24). For the preview, CI
   builds the example processors and the kitchen-sink processor to `wasm32-wasip1` and runs them in a pinned
   Conduit release in a generator → processor → file pipeline, asserting the output records, including int64 and
   uint64 values beyond ±2^53, a filtered record and an error record. The README states that processor parity is
   unverified until the v0.24 suite.
6. **Later:** `conduit plugins conformance --mode plugin` (parity design) wraps the same runner. Python can move
   from its in-process harness to the runner with no new code.

Why not the Rust-native port the 2026-07-22 design proposed: it would be a third copy of 20-odd cases next to Go
and Python, already shown to drift; it tests the traits, not the handshake or the wire encoding where a Rust
connector differs from Go; and it cannot kill a process.

### 5. Processors on ABI v1

```rust
pub trait Processor: Default {
    type Config: Config;
    fn specification() -> Specification;
    fn configure(&mut self, cfg: Self::Config) -> Result<(), ProcessorError>;
    fn open(&mut self) -> Result<(), ProcessorError> { Ok(()) }
    /// Must return exactly one result per input, in input order.
    fn process(&mut self, records: Vec<Record>) -> Vec<ProcessedRecord>;
    fn teardown(&mut self) -> Result<(), ProcessorError> { Ok(()) }
}
conduit_processor_sdk::export!(MyProcessor);   // generates fn main(): the command loop
```

- Synchronous; `wasm32-wasip1` has no threads and the host calls one command at a time.
- `export!` generates `main`, which loops: `command_request` into a reusable buffer (grow and retry when the return
  value exceeds the buffer; cap growth at a fixed SDK maximum and fail with a coded error above it),
  decode, dispatch, `command_response`. `ErrorCodeNoMoreCommands` ends the loop and `main` returns.
- Imports are declared with `#[link(wasm_import_module = "conduit")]`. `http_request`, `create_schema` and
  `get_schema` are exposed as safe functions returning `Result` with the `pprocutils` error codes mapped to an enum.
- `Specify.Response.structured_values_v2` is always `true`. The SDK reads only `records_v2`. If a host sends `v1`
  records (a host older than v0.21 that does not know the capability), every record in the batch comes back as an
  error record naming the minimum Conduit version. It never decodes v1 into lossy values silently.
- Guest panics: the release profile the template generates sets `panic = "abort"`, so a panic traps, and the host
  handles the trap as `processor.panic` (#3478). The SDK does not catch panics and continue, because the
  processor's state after a panic is unknown.

### 6. `conduit connector new --lang rust` and `conduit processor new --lang rust`

- **Templates** authored in this repository, as Python's is: `pkg/scaffold/template/connector_rust` and
  `processor_rust`, embedded, with the pinned SDK version recorded in the snapshot (`--sdk-version` overrides it).
  Rewrite renames the crate and binary.
- **Contents.** `Cargo.toml` (pinned `conduit-connector-sdk` / `conduit-processor-sdk`, `rust-version` = MSRV),
  `src/main.rs` with a minimal source and destination (or processor), `README.md`, `acceptance/fixture.yaml`,
  `.github/workflows/ci.yml` (fmt, clippy, test, acceptance runner) and `release.yml` (per-platform binaries for
  linux/darwin/windows × amd64/arm64 for connectors; one `.wasm` for processors; registry manifest).
- **Request validation.** `--lang rust` is accepted for both kinds. The name must be a valid crate name
  (`^[a-zA-Z][a-zA-Z0-9_-]{0,63}$`), otherwise `scaffold.invalid_module` with the rule in the suggestion. `--module`
  is ignored, as for Python.
- **Preflight** (`scaffold.toolchain_unavailable`, exit bucket 3): `cargo` and `rustc` at or above the MSRV; for
  processors, `wasm32-wasip1` in `rustup target list --installed`, with `rustup target add wasm32-wasip1` as the
  suggested fix.
- **Verify step** (`scaffold.build_failed`, bucket 1): `cargo check` for connectors, `cargo check --target
  wasm32-wasip1` for processors. Like `go build` on the Go path, this needs the crates from crates.io or a warm
  cache; `--skip-generate` skips it.
- **Gate.** `--lang rust` stays `scaffold.unsupported_language` until the SDK crates are published, exactly as the
  Python path waited for its distribution. A nightly job scaffolds both kinds against the latest published crates
  and runs the template's own acceptance fixture, so template drift is caught before users hit it.
- `--json` output is the existing envelope; no new fields.

### 7. Release and versioning

- One version for every crate in the workspace. Preview releases are `0.y.z`: a breaking API change bumps `y` and
  is listed with a migration note; `z` is fixes only.
- Published from GitHub Actions with crates.io trusted publishing (OIDC, no stored token;
  <https://blog.rust-lang.org/2025/07/11/crates-io-development-update-2025-07>). crates.io requires the first
  version of each crate to be published with an API token, then trusted publishing can be required; that first
  publish is a maintainer action.
- `COMPATIBILITY.md` maps SDK version → protocol versions offered → minimum Conduit (v0.21 for connectors and
  processors; v0.22 for the `ordered_acks` guarantee to be honoured). CI runs the acceptance fixtures against the
  minimum and the latest Conduit.
- MSRV: latest stable minus two, raised only in a `y` release.
- Changelog from conventional commits. `cargo deny` (advisories and licences) runs on every PR as a ratchet, the
  equivalent of the engine's govulncheck gate.
- **Leaving preview (GA)** requires: two real connectors built on the SDK (at least one source and one destination)
  passing suite v2 in their own CI; no breaking API change for one minor release; the v0.24 processor conformance
  surface passing; the tutorial in the connector-tutorial set.

## Failure modes

The SDK sits on the data path of every connector built on it. These are the ways it could break an invariant and
what the design does about each. SDK PRs that touch the run loops (§3) are reviewed at the Tier 1 bar even though
the repository is outside the engine.

| Failure | Risk | Design response | Test |
| --- | --- | --- | --- |
| Ack before durable write (destination) | Invariant 1 | The SDK sends an ack for record i only after `write` returned for the batch containing it, and only for the first `written` records of a failed batch; the rest of a failed batch get the error as their one ack | acceptance v2 slow-ack and crash cases; unit test with a `write` that fails at k |
| Acks out of order or doubled (destination) | `ordered_acks` promise | One writer task; batches processed in receive order; each record acked once; nothing sent after Teardown begins or the stream ends | property test: random batch sizes and failure points, acks form a prefix |
| Source ack for a position Conduit did not ack | Invariants 1, 2 | `ack` is called only with positions received on the Run stream, in received order; the SDK never synthesises a position | acceptance v2 ordering and replay cases |
| `Stop` returns a position that is not the last one sent | Records after it dropped (invariant 3) | On `Stop` the reader stops, the bounded buffer is drained into the stream, and `Stop` returns the position of the last record actually sent; if nothing was sent, an empty position | acceptance v2 graceful-stop case; kitchen-sink with records buffered at stop |
| Unbounded memory under a slow consumer | OOM, then replay | Reader → stream channel is bounded (capacity = max read size); `read` is not called while it is full; h2 flow control pushes back to the engine. Destination reads the next request only when the writer is free | kitchen-sink with engine stalled reads (parity backpressure scenario) |
| Slow `ack` in the connector | Throughput, not loss | The engine's ack backlog bound throttles the pipeline to the ack rate. The SDK docs say `ack` must be cheap (record the position; commit upstream asynchronously in order) | benchmark in the repo, reported not gated in the preview |
| `SourceReader::read` returns an error (not `backoff_retry`) | Invariant 3 (records already sent must not be lost), invariant 1 | The reader stops; records already in the bounded buffer are still sent, then the Run stream ends with the coded error. The acker keeps running until the stream ends, so acks for records Conduit already received are delivered; after the stream ends no further `ack` is called. Unacked records are not durable and are replayed from the last acked position on restart. A later `Stop` returns the position of the last record actually sent, or empty if none was. `backoff_retry` is not an error: the SDK sleeps and calls `read` again | kitchen-sink "fail at record k"; acceptance v2 replay case |
| `SourceAcker::ack` returns an error | Invariants 2, 3 | Conduit has already stored position k before the plugin's `ack(k)` runs: `Source.Ack` (`pkg/connector/source.go`) queues the positions in `pendingAcks` and releases them to the plugin only from `onPersistFlushed`, after the persister has made them durable. So an ack error means the plugin's upstream commit (a Kafka offset, a replication slot's confirmed LSN) lags behind Conduit's stored position; no record is lost and none is nacked. The SDK surfaces the error to the engine as a coded error (`plugin.*` reason) and ends the Run stream; it does not retry silently or swallow it. On restart, `open(position)` receives Conduit's stored position, and the connector must resume from it, never from the upstream committed offset, so nothing is skipped (invariant 2) and anything between the upstream commit and the stored position is replayed at least once (invariant 3). The SDK docs and the template state this rule | kitchen-sink "fail ack at k" then restart: resumes after the stored position, not the upstream offset; acceptance v2 replay case |
| Process killed (SIGKILL) at any instant | Invariants 2, 3, 7 | The SDK keeps no state across restarts; recovery is `open(last acked position)`. Correct resume is the author's job; the runner's real SIGKILL cases are what checks it | acceptance v2 crash and replay cases over the wire |
| Connector code panics in a task | Hung stream or silent stop | The task boundary turns a panic into a `plugin.panic` status that ends the Run stream; the plugin refuses further calls, so the engine nacks and replays | unit test per trait method |
| Shutdown hangs on user code | Conduit's stop hangs (go-plugin `Shutdown` has no deadline) | Bounded drain from the 2026-07-22 design §2.5: the controller's `Shutdown` returns within a fixed budget whatever user code does | test with a `write` that never returns |
| Protocol drift from Go | Wrong decoding | Pinned protos, `proto-drift` gate, shared vectors, `compat-nightly` | as listed in §2 and §4 |
| Lossy value conversion | Invariant 6 | `Value` keeps int64, uint64, bytes, decimal and double distinct; conversion from the wire is total, and an unknown kind is an error, never a default | vectors + `proptest` round trips |
| Processor returns the wrong number of results | Records lost or misattributed | `export!` checks the count; on mismatch every input in the batch becomes an error record with a coded reason | unit test |
| Processor command larger than the buffer | Host parks it | Grow and retry, bounded by a maximum; above it, a coded error | unit test with the host's park path in the e2e pipeline |

## Alternatives considered

1. **A Rust-native in-process acceptance port** (the 2026-07-22 design, and what Python did). Lost: a third copy of
   the cases that drifts, no wire or handshake coverage, no real kill (§4).
2. **Two repositories mirroring Go** (`conduit-connector-sdk-rust`, `conduit-processor-sdk-rust`). Lost: the shared
   OpenCDC crate and protocol pins need a third repository or get duplicated; Python already merged for the same
   reason.
3. **Thin generated stubs only** (tonic services and prost types, no traits or run loops). Lost: every author would
   reimplement the handshake, ack ordering, `Stop` semantics and bounded shutdown, which is where data loss lives.
4. **Component-model processors now** (`wasm32-wasip2`, `wit-bindgen`). Lost: no host exists; ADR 20261203 places
   it in v0.24 at the earliest. ABI v1 runs on every Conduit from v0.21 today, and the `Processor` trait above is
   shaped so a component binding can replace `export!` later without changing author code.
5. **Offer protocol v2 too, for older Conduit.** Lost: v2 is deprecated (warning in v0.23, removal from v0.24),
   rounds integers beyond ±2^53, and a new SDK on a deprecated protocol starts with a migration.
6. **Build the runner as `conduit plugins conformance` in the engine first.** Lost for v0.23 only: it needs the
   declarative scenario format and spec repository the parity design describes, none of which exist. The Go seam is
   a few hundred lines in the repository that already owns the cases; the engine command can wrap it later.

## Upgrade and rollback

- The preview adds nothing to the engine except templates, so rolling back is removing `--lang rust` from the
  scaffold allowlist. Published crates are not yanked except for a security or data-loss defect.
- A Rust connector built on SDK 0.y keeps working on every Conduit that offers protocol v3. When the engine removes
  v3, it follows the two-minor deprecation policy and the SDK will already offer the successor.

## Observability

- The SDK logs the negotiated protocol version, SDK version and `ordered_acks` at `Open`, and the reason for every
  stream end.
- `tracing` spans per RPC; no metrics endpoint in the preview (connectors report through the engine's existing
  per-connector metrics).

## Work breakdown

| Phase | Deliverable | Repository | Tier |
| --- | --- | --- | --- |
| 0 | Repo, workspace, `proto/` pins, codegen, `conduit-opencdc` with vectors; go-plugin handshake proven against a real Conduit | `conduit-sdk-rust` | 2 |
| 1 | Acceptance seam + runner + vectors generator | `conduit-connector-sdk` | 2 |
| 2 | Source/destination run loops, kitchen-sink, examples, runner in CI | `conduit-sdk-rust` | 2, Tier 1 review bar |
| 3 | `conduit-processor-sdk` crate, example, e2e pipeline in CI | `conduit-sdk-rust` | 2 |
| 4 | Publish `0.1.0`; `--lang rust` templates and gate removal; tutorial; `llms.txt` and `conduit.io` docs | `conduit` | 2 |

## Decisions for DeVaris

1. **Create the repository** `ConduitIO/conduit-sdk-rust` (Apache-2.0, one workspace). Alternative name:
   `conduit-connector-sdk-rust`, if you prefer the Go naming even though it holds processors too.
2. **Reserve the crate names** `conduit-opencdc`, `conduit-protocol`, `conduit-sdk-macros`,
   `conduit-connector-sdk`, `conduit-processor-sdk` on crates.io (all unclaimed on 2026-12-03) with a first `0.0.0`
   publish from a maintainer token, then require trusted publishing. Who owns them: a ConduitIO GitHub team as
   crates.io owner, plus you.
3. **Protocol v3 only**, minimum Conduit v0.21 (v0.22 for the `ordered_acks` guarantee).
4. **Acceptance runner location** for v0.23: in `conduit-connector-sdk` (recommended), with the engine command
   wrapping it later, versus building `conduit plugins conformance` in the engine now.
5. **`conduit processor new --lang rust`** in v0.23 as well as `connector new` (recommended: the template is small
   and the processor crate ships in the same release). The roadmap item names only `connector new`.
6. **Schema middleware out of the preview.** Rust connectors emit records without schema metadata. Acceptance
   revision 2.0.1 turns source schema extraction on; if that makes extraction mandatory for a pass, the preview
   either adds extraction (Phase 2, roughly a week) or pins revision 2.0.0. Pick one before Phase 2.
7. **MSRV policy**: latest stable minus two.
8. **Registry tiers during preview**: Rust connectors that pass suite v2 can be listed as Verified or Community
   like any other; the SDK's own preview status does not block a connector's listing.
9. **Approve ADR 20261203** (separate file in this PR). The preview does not depend on it; it records what the
   v0.24 WIT processor work will build on.

## Related

- [20260722-rust-connector-sdk](20260722-rust-connector-sdk.md) — handshake and shutdown reference; superseded in
  part by this document (the four rows in the Summary)
- [ADR 20261203](../architecture-decision-records/20261203-wasm-component-host-out-of-process-wasmtime.md) — component
  host choice
- [ADR 20260722](../architecture-decision-records/20260722-wasm-component-model-deferred.md)
- [ADR 20261015](../architecture-decision-records/20261015-lossless-structured-values-protocol-v3.md)
- [20261013-acceptance-suite-v2](20261013-acceptance-suite-v2.md), §5
- [20261008-sdk-parity-and-open-plugin-protocol](20261008-sdk-parity-and-open-plugin-protocol.md)
- [20260707-connector-processor-scaffolding](20260707-connector-processor-scaffolding.md),
  [20261016-python-ga-merged-distribution](20261016-python-ga-merged-distribution.md)
- [20261130-bounded-source-ack-backlog](20261130-bounded-source-ack-backlog.md)
- #3487 (processor timeout and close-on-context-done), #3478 (processor panic degrade)
