# WASM component host: wasmtime in a separate host process, wazero stays for processor ABI v1

## Summary

**Status: Proposed (2026-12-03).** This is a proposal for DeVaris to approve. Merging this file is the
acceptance; until then nothing here is in force and [ADR 20260722](20260722-wasm-component-model-deferred.md)
stands unchanged.

When Conduit runs WebAssembly components (WIT/component-model processors first, WASM connectors later), it runs
them in **a separate host process built on wasmtime**, launched by the engine as a standalone plugin over the same
go-plugin/gRPC mechanism standalone connectors already use. The engine binary stays pure Go with no CGO. The
existing processor ABI v1 (core WASM + WASI Preview 1 on wazero, in-process) is unchanged and is not deprecated by
this ADR; its eventual deprecation follows the dual-ABI plan in the
[parity design](../design-documents/20261008-sdk-parity-and-open-plugin-protocol.md) (§1, "Migrating the custom
wasip1 ABI to WIT", step 4).

This is **not** free for the engine. The host is effectively a new plugin kind, and Decision 3 adds a new
engine-to-plugin contract on the egress boundary. Both are public contracts and need the explicit versioning
discussion with DeVaris listed under [Contracts this ADR introduces](#contracts-this-adr-introduces) before any
implementation.

This **supersedes ADR 20260722 in part**:

- Its decision 3 (WASM connectors NO-GO, any wasmtime work only on a CGO branch that is never merged) is replaced:
  wasmtime is the component host, and it is never linked into the engine, so the CGO objection no longer applies.
- Its decision 4 (flip conditions: wazero adopts the component model, or a pure-Go component host ships a tagged,
  full-coverage release) is narrowed: those conditions now decide only whether components may later also run
  **in-process**. They no longer gate whether components can run at all.
- Its decisions 1 (gRPC standalone is the primary any-language plugin architecture) and 2 (WASM processors continue
  on core WASM + WASI Preview 1 via wazero) stand.

Nothing ships in v0.23 under this ADR except the decision. The host is built when the first component-model
surface is scheduled (the processor spec "protobuf + WIT", v0.24).

## Context

### What exists

- **Processor ABI v1.** `pkg/plugin/processor/standalone` runs processors as WASI Preview 1 command modules on
  wazero v1.12.0. The guest's `_start` loops on two host imports from the module `conduit`, `command_request` and
  `command_response`, plus `create_schema`, `get_schema` and `http_request` (`host_module.go`). Each takes a
  pointer and a size, and the payloads are `processor.v1` protobuf messages (`conduit-processor-sdk`,
  `wasm/imports.go`, `proto/processor/v1/processor.proto`). Lossless values are negotiated by the
  `structured_values_v2` flag in `Specify.Response`
  ([ADR 20261015](20261015-lossless-structured-values-protocol-v3.md)).
  Go and TinyGo guests exist; any language that compiles to `wasm32-wasip1` and can import functions can implement
  it.
- **Connectors** run only as standalone gRPC plugins (`conduit-connector-protocol`, protocol v3 since v0.21).
- **The interruptibility cost.** #3487 (open, Tier 1) makes the live wazero runtime use
  `WithCloseOnContextDone(true)` so that a hung guest can be stopped; without it a spinning guest blocked
  `runtime.GC()` for over 5m30s and froze the whole process. The reviewer measured `wasmProcessor.Process` end to
  end (wazero v1.12.0, compiler engine, M3 Max, `-benchtime 20x -count 10`):

  | guest / batch | off | on | factor |
  | --- | --- | --- | --- |
  | chaos / 1 | 112.9 µs | 332.7 µs | 2.9x |
  | chaos / 100 | 5.52 ms | 26.51 ms | 4.8x |
  | jsonset / 1 | 209 µs | 724 µs | 3.5x |
  | jsonset / 100 | 15.4 ms | 71.0 ms | 4.6x |

  DeVaris waived the regression rule for standalone WASM processors on that PR, and "wazero v1.12.0 has no cheaper
  interrupt". The measurement is in #3487's description; the benchmark it ran,
  `pkg/plugin/processor/standalone/bench_closeondone_test.go`, landed on `main` with #2996. This is the per-call
  price of running untrusted guest code in-process on a pure-Go runtime today, and it applies to any future
  in-process wazero host for components as much as to ABI v1.

### State of the component model and WASI (primary sources, checked 2026-12-03)

- **WASI 0.2** has had point releases through v0.2.12 (2026-06-02,
  <https://github.com/WebAssembly/WASI/releases/tag/v0.2.12>).
- **WASI 0.3.0 was ratified and released on 2026-06-11**
  (<https://github.com/WebAssembly/WASI/releases/tag/v0.3.0>; announcement
  <https://bytecodealliance.org/articles/WASI-0.3>). It rebases WASI on component-model async: `stream<T>` and
  `future<T>` replace `wasi:io` pollables and input/output streams, and `async func` replaces `start-foo` /
  `finish-foo` pairs. Point releases v0.3.1 (2026-08-11) and v0.3.2 (2026-10-13) followed. The announcement names
  Wasmtime (46 ships WASI 0.3.0 with component-model async on by default) and jco as the runtimes, and says guest
  toolchains for Rust, Go, JavaScript and Python are "in progress".
- **wazero** (pure Go, now at <https://github.com/wazero/wazero>) latest release is v1.12.0 (2026-05-29); its
  notes cover Wasm 3.0 proposals (exception handling, typed references, extended constant expressions) and nothing
  on components. The maintainers' position is unchanged on the record: "the answer is definitely no until it is
  standardized in the w3c recommendation, which I don't think will happen in at least for the next 5 years or so"
  (<https://github.com/wazero/wazero/issues/2200#issuecomment-2089311325>, 2024-05-02), and for WASI 0.2 "until
  WASI v1.0, I would recommend to use wasip1"
  (<https://github.com/wazero/wazero/issues/2289#issuecomment-2232072988>, 2024-07-17).
  Both issues are closed.
- **Pure-Go component shims on wazero.**
  - `partite-ai/wacogo` (<https://github.com/partite-ai/wacogo>): README status "Experimental"; supports the MVP
    type surface including resources; "Not yet supported: `async`, `stream<T>`, `future<T>`, `error-context`".
    No tags or releases. That excludes everything WASI 0.3 adds, which is exactly what a streaming connector needs.
  - `arcjet/gravity` (<https://github.com/arcjet/gravity>): a code generator, not a runtime. README: "This is a very
    early release of Gravity. Many WIT features are not yet implemented"; it processes "Wasm core modules with a
    WIT metadata custom section" only. No Git tags; the crate `arcjet-gravity` is at 0.0.2 (2025-02-26,
    <https://crates.io/crates/arcjet-gravity>).
- **wasmtime** (<https://github.com/bytecodealliance/wasmtime>) is at v51.0.0 (2026-11-20). It releases a major
  version monthly; "Each release that is a multiple of 12 is considered an LTS release and is supported for 24
  months" (<https://docs.wasmtime.dev/stability-release.html>), so v48.0.0 (2026-08-20) is the current LTS. Its
  tiers page lists the `component-model` proposal at Tier 1 and x86_64 Linux, macOS and Windows as Tier 1 targets,
  with aarch64 Linux and macOS at Tier 2 (<https://docs.wasmtime.dev/stability-tiers.html>). For interruption,
  "epoch-based interruption results in faster execution [than fuel] ... in some measurements, up to 2-3x", because
  it "only watches for a global rarely-changing counter to increment"
  (<https://docs.wasmtime.dev/api/wasmtime/struct.Config.html>).
- **wasmtime-go** (<https://github.com/bytecodealliance/wasmtime-go>) is at v51.0.0 and requires CGO. Component
  support is partial: the core bindings (component, linker, instance, primitive calls) merged in #281
  (2026-05-08), but function calls with composite values (#290), host functions and resources (#291), composite
  value types (#283) and WASI 0.2 linker registration (#292) are open PRs. Tracking issue: #280.
- **Others.** `wasmer-go`'s last release is v1.0.4 (2021-08-12, <https://github.com/wasmerio/wasmer-go/releases>).
  Extism's Go SDK (v1.7.1, 2025-03-19) is built on wazero and has no component model.
- **Rust guest targets.** `wasm32-wasi` was renamed `wasm32-wasip1` and the old name removed in Rust 1.84
  (<https://blog.rust-lang.org/2024/04/09/updates-to-rusts-wasi-targets/>); `wasm32-wasip2` is Tier 2 since Rust
  1.82 (<https://blog.rust-lang.org/2024/11/26/wasip2-tier-2/>).

### Constraints

- The engine is one static Go binary with no CGO ([ADR 20260704](20260704-wasm-component-model.md) chose wazero
  for exactly that reason; ADR 20260722 kept it; [ADR 20260724](20260724-embed-bindings-via-grpc.md) rejected cgo
  for embedding).
- Processors are a per-batch synchronous call on the hot path; connectors are long-lived bidirectional streams with
  out-of-order async acks (ADR 20260722, Context).
- A hung or malicious guest must be stoppable without freezing the engine (#3001, #3487).
- Egress for WASM guests is host-mediated and enforced in Go
  ([egress design](../design-documents/20260726-wasm-host-egress-capability.md),
  [ADR 20261021](20261021-deny-by-default-settings-and-outbound-access.md),
  [ADR 20261022](20261022-dial-guard-through-context-dialer.md)). A second implementation of that policy is a
  second place for an exposure bug.
- v0.24 already plans a gRPC out-of-process processor runtime (`processor/v2`) for Python
  ([parity design](../design-documents/20261008-sdk-parity-and-open-plugin-protocol.md), Phasing).

## Decision

1. **The component host is wasmtime, run out of process.** A new binary, provisionally `conduit-wasm-host`,
   written in Rust on the `wasmtime` crate, pinned to a wasmtime LTS release (v48 today, moving to the next LTS
   within its 24-month window). The engine launches it like any standalone plugin, one host process per plugin
   instance, over go-plugin. To the engine it is a gRPC plugin: it serves `conduit-connector-protocol` v3 for
   component connectors and `processor/v2` for component processors. **`processor/v2` does not exist yet**; it is
   the v0.24 gRPC processor runtime planned in the parity design, and component processors depend on it landing
   first. It loads one `.wasm` component and adapts
   between the gRPC service and the component's WIT world.
2. **The engine never links a WASM runtime other than wazero.** No `wasmtime-go`, no CGO, no second in-process
   runtime. ABI v1 processors keep running on wazero in-process exactly as today.
3. **The host has no ambient authority.** No preopened directories, no sockets, no environment beyond what the
   engine passes. Network access from a guest (`wasi:http`, `wasi:sockets`) is implemented in the host by calling
   back to a **new** engine-served gRPC egress service (see [Contracts](#contracts-this-adr-introduces)); nothing
   like it exists today. `conduit-connector-protocol` `proto/connutils/v1` has only `SchemaService`
   (`CreateSchema`, `GetSchema`), and ABI v1's `http_request` is a wazero host import, not gRPC. The policy behind
   the new service is the existing Go egress policy (allowlist, dial-time IP guard, no proxy, redirect suppression,
   timeout, size cap, host-injected credentials), enforced once, in the engine.
4. **Interruption uses wasmtime epochs**, not fuel. Each call into the guest runs under an epoch deadline derived
   from the engine's timeout (`sdk.process.timeout` for processors). A trapped or timed-out guest makes the host
   return a coded error, and the engine treats it as it treats `processor.timeout` after #3487.
5. **WIT worlds target WASI 0.3.** Connector worlds use `stream<T>` for records and acks and `future<T>` for
   lifecycle calls, so the bidirectional streaming that ADR 20260722 found too hard to hand-roll over core WASM is
   expressed directly. A WASI 0.2-only toolchain is not a supported guest.
6. **Order of adoption.** WIT/component-model processors first, after the `processor/v2` gRPC runtime (v0.24,
   future work).
   Component connectors are not scheduled; they need their own design doc and a named user before any work starts
   (CLAUDE.md, no speculative generality). This ADR picks their host so that the processor work does not choose
   one by accident.
7. **A benchmark gate before component processors are recommended for latency-sensitive pipelines.** When the
   host prototype exists, extend the #3487 benchmark so the same guest logic runs as (a) ABI v1 on wazero with
   close-on-context-done and (b) a component in the out-of-process wasmtime host with epoch interruption, and commit
   the result with its configuration. Until then the docs make no performance claim for either path. If (b) is
   slower than (a) by more than the noise floor at batch sizes 1 and 100, ABI v1 stays the recommended processor
   runtime and component processors are documented as the sandboxed, any-language option.
8. **In-process components stay possible later.** The narrowed flip conditions from ADR 20260722 still apply: if
   wazero ships the component model, or a pure-Go host ships a tagged release that covers WASI 0.3 async
   (`stream`/`future`) and has a production adopter, a new ADR may add an in-process host. The WIT worlds do not
   change in that case; only the host does.

### Options considered

| Option | Fit | Performance | Maintenance |
| --- | --- | --- | --- |
| **A. wazero core modules, extend ABI v1 to connectors** | Pure Go, in-process. Connectors would need a hand-rolled async ack stream over shared memory, the thing ADR 20260722 rejected. A private ABI that only Conduit SDKs speak; no WIT, no WASI 0.3. | Per-call interrupt cost 2.9x-4.8x today (#3487), no cheaper interrupt in wazero v1.12.0. | Low runtime risk (wazero is mature), high protocol cost: every SDK reimplements the ABI by hand. |
| **B. Component model in-process on wazero via wacogo or gravity** | Pure Go and WIT-native in principle. Neither covers `async`/`stream`/`future`, so WASI 0.3 connector worlds cannot be expressed. | Same interrupt cost as A, plus canonical-ABI lifting in Go. | Pre-release, no tags, one or two maintainers each. Conduit would be the production adopter. |
| **C. wasmtime-go in-process** | Full component model and epochs, but CGO in the engine breaks the static-binary, no-CGO rule. Component calls with composite values and host functions are still open PRs (#283, #290, #291). | Best possible: no IPC, cheap epoch interrupt. | CGO cross-compilation for every release target; a monthly wasmtime major to track through Go bindings. |
| **D. wasmtime out of process (chosen)** | Full component model and WASI 0.3 on the reference implementation. Engine stays pure Go. Reuses go-plugin, the connector protocol and the planned (not yet built) `processor/v2` service. New engine work: component detection, host discovery and launch, and a new egress service (see Contracts). | One gRPC round trip per batch, which is the same cost the gRPC processor runtime pays; epoch interrupt instead of close-on-done. Not measured yet: Decision 7 gates it. | One Rust binary on a wasmtime LTS, the WIT-to-gRPC adapter, a new egress contract, and engine code for a new plugin kind. |
| **E. Wait** (ADR 20260722 as is) | Nothing ships; WIT processors in the roadmap stay blocked indefinitely on wazero, which says no for five or more years. | n/a | None now; the decision recurs every release. |

D wins on fit and maintenance. It loses to C on raw latency, and that loss is bounded: D's per-batch cost is the
cost of the gRPC processor runtime the project is building anyway, and C's advantage is bought with CGO, which the
project has ruled out for the engine. A and B lose because neither can express the streaming connector world, and
both still pay wazero's interrupt cost.

## Contracts this ADR introduces

The host is a new plugin kind, and these are new public contracts. CLAUDE.md requires an explicit versioning
discussion for changes to the plugin protocols; this ADR does not settle any of the items below. Each is listed so
the discussion with DeVaris decides it, and the host design doc records the outcome.

### 1. Guest egress service (new, on the egress boundary)

A gRPC service the engine serves to a component host, so that `wasi:http` (and later `wasi:sockets`, if ever
allowed) inside a guest becomes a call the engine performs under the Go egress policy. Shape proposed for
discussion: `EgressService.HTTPRequest(HTTPRequest) returns (HTTPResponse)`, reusing the request/response messages
and error reasons of `procutils/v1` `http.proto` so ABI v1 and component guests see identical behaviour. Streaming
bodies are out of scope until a guest needs them.

To decide:

- where it lives: a new `connutils/v2` package, a new `egress/v1` package in `conduit-connector-protocol`, or the
  planned `conduit-plugin-spec` repository;
- how it is versioned and negotiated (a new go-plugin app protocol version for the host, a capability in
  `Specify`, or an env var such as `CONDUIT_EGRESS_GRPC_TARGET` whose absence means "no egress");
- how the engine binds a call to the plugin instance whose policy applies (per-instance target and token, as the
  connector-utilities service does with its context metadata) so one host cannot use another's allowlist;
- that a host that cannot reach the service fails the guest's call with the existing `ErrorCodeHTTPEgressDisabled`
  reason, never by opening its own socket (fail closed).

### 2. Component plugin kind (new engine code)

- **Detection.** The engine must tell a component from an ABI v1 core module before choosing a runtime. A
  component binary has a different preamble from a core module (the layer field of the WebAssembly binary header),
  so detection is a header read, not a guess. The parity design's `abi: wasip1-v1 | component` field in
  `conduit processor-plugins describe --json` reports it. An unknown preamble is a coded refusal at install.
- **Host discovery.** Where the engine finds `conduit-wasm-host`: next to the `conduit` binary, on `PATH`, or at a
  configured path. A missing host is a coded error at pipeline start naming the binary and the fix; the engine
  never falls back to wazero for a component and never skips the processor.
- **Shipping.** In the release archive beside `conduit`, as a separate artifact per platform, in the Docker image,
  or a combination. This also decides whether the host version is locked to the engine version.
- **Launch.** go-plugin `exec` of the host with the component path (or its bytes over a pipe) and the instance's
  config; one process per plugin instance; the same handshake, health and `GRPCController.Shutdown` handling as
  standalone connectors.
- **Version skew.** How engine and host versions are negotiated, and which WIT world versions a host supports.

### 3. WIT worlds

The connector and processor WIT worlds are themselves a contract. They are published with the `processor/v2`
protobuf spec (ROADMAP v0.24) and follow the same deprecation policy; this ADR fixes only that they target WASI 0.3.

## Consequences

- **Positive.** WIT/component-model processors get a host on the reference runtime with WASI 0.3, without CGO in
  the engine. Component guests in Rust, Go and later TypeScript get one typed contract. A hung guest is stopped by
  an epoch deadline in another process; it can neither freeze the engine's GC nor take its memory. Egress stays
  single-sourced in Go.
- **Negative.** Components are not in-process, so the "no sidecar" benefit that ADR 20260704 wanted does not
  arrive; the remaining benefits are the portable single artifact, the sandbox and the typed contract. A host crash
  takes down every component instance in it, which is why the host runs one plugin instance per process. The
  project now owns a Rust binary on a monthly-major dependency; pinning to LTS releases limits upgrades to roughly
  one a year plus security patches.
- **Platforms.** The host ships for the wasmtime Tier 1 and Tier 2 targets (Linux, macOS and Windows on x86_64;
  Linux and macOS on aarch64). The engine's `linux/386` build has no component host; a pipeline that needs one
  fails at start with a coded error naming the missing host, never by skipping the processor.
- **Failure modes the host design doc must cover.** Host process killed mid-batch (the batch is nacked and
  replayed, never acked: invariants 1 and 3); host version skew with the engine (protocol negotiation, as for
  connectors); a component that declares a WIT world version the host does not know (refuse to start, coded
  error); epoch deadline firing during a host callback; host OOM; a guest that never returns from `stream` reads
  during graceful stop (bounded drain, invariant 7).
- **No change** to ABI v1, its SDKs, or the `structured_values_v2` negotiation. The Rust SDK preview in v0.23
  targets ABI v1 ([Rust SDK design](../design-documents/20261203-rust-sdk-preview.md)).
- **Docs to update on acceptance:** ROADMAP.md (the v0.23 ADR item and the v0.24 "Processor protocol spec
  (protobuf + WIT)" item point here); `docs/design-documents/20261008-sdk-parity-and-open-plugin-protocol.md`
  ("the chosen component host").
- **New engine work**, not zero: the component plugin kind (detection, discovery, launch), the egress service and
  its per-instance binding, and the release packaging of a second binary. None of it starts before the
  contracts above are decided.
- Risk tier of the host implementation: Tier 1 (it sits on the record path and the egress boundary). Design doc,
  failure-mode analysis and DeVaris' sign-off are required on that PR.

## Related

- [20260722-wasm-component-model-deferred](20260722-wasm-component-model-deferred.md) — superseded in part
  (decisions 3 and 4, as stated in the Summary)
- [20260704-wasm-component-model](20260704-wasm-component-model.md) — the original component-model ADR, already
  superseded by 20260722
- [20261015-lossless-structured-values-protocol-v3](20261015-lossless-structured-values-protocol-v3.md)
- [20261021-deny-by-default-settings-and-outbound-access](20261021-deny-by-default-settings-and-outbound-access.md)
- `docs/design-documents/20261203-rust-sdk-preview.md` — the Rust SDK preview, which uses ABI v1 and is unaffected
- `docs/design-documents/20261008-sdk-parity-and-open-plugin-protocol.md` — the v0.23 host ADR and v0.24
  `processor/v2` placement
- `docs/design-documents/20260726-wasm-host-egress-capability.md`
- #3487 (close-on-context-done cost), #3001, #2998
