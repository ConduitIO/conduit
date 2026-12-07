# Publishing the open plugin protocol spec and the conformance suite

## Summary

**Status: Proposed (2026-12-03).** Design only; nothing here changes a wire format, a proto file or the acceptance
suite until DeVaris accepts it and decides the items in [Open decisions](#open-decisions-for-devaris).

Roadmap item (v0.23): "Open connector-protocol spec and acceptance suite (v2, from v0.21) published as a
certification ("Conduit Certified")". Related v0.24 items: "Processor protocol spec (protobuf + WIT) published beside
the connector protocol spec" and "SDK conformance suite and public parity matrix".

This doc decides what is published, where, under what version, what "conformant" means at each level, and how a
third-party SDK or plugin proves it without a maintainer in the loop. It builds on
[20261008-sdk-parity-and-open-plugin-protocol](20261008-sdk-parity-and-open-plugin-protocol.md), which designed the
spec repository, the runner and the community tier, and which leaves six gaps. They are listed under
[Relation to the parity design](#relation-to-20261008-sdk-parity-and-the-open-plugin-protocol).

The decisions, in one paragraph. **Publish one document set, "Conduit Plugin Spec 1.x", normative for connector
protocol v3.** Protocol v2 is an informative appendix ("what a v2 plugin does"), because it is removed no earlier
than v0.24 and a normative spec for a protocol that disappears one release later is waste. **Version the spec
separately from the wire protocol and from the suite revision**, with a rule that ties them together. **Four
conformance levels**, L0 wire, L1 data, L2 crash, L3 reproduced, where only L3 involves a maintainer-controlled run and
L0 to L2 are self-attested with signed evidence. **Run the conformance suite from `conduit-connector-sdk` first**
(the seam already designed in the Rust SDK preview), wrapped later by `conduit plugins conformance`. **Do not move the
proto files in v0.23.** And **rename the third-party mark**, because `certified` already means something else in the
registry.

Risk tier: this document is **Tier 2** (a design for a public contract). The implementation PRs are tiered in
[Risk tier per PR](#risk-tier-per-pr); the crash-level cases are Tier 1.

## Problem

- The protocol is open in name only. The handshake, lifecycle, ack and position semantics, and error model exist as
  Go source in `conduit-connector-protocol` v0.12.1, as comments in `conduit-connector-sdk` v0.18.1 and, for the
  handshake, reimplemented from go-plugin line numbers in the Python SDK. A Rust SDK author
  (`ConduitIO/conduit-sdk-rust`, pushed 2026-12-03, no release yet) has to read Go to learn what a source must do when
  an ack arrives out of order.
- The acceptance suite is Go-only and in-process. Revision 2.0.1 ships in `conduit-connector-sdk` v0.18.1
  (`acceptance_v2.go:44`). Its own report type says: "The report is evidence that a run happened, not proof: it is
  written by the process that ran the tests" (`acceptance_v2.go`, doc comment on `AcceptanceReport`). A non-Go
  plugin cannot run it at all today.
- The registry has no place for a conformance result: a search of `index-schema.json` and the index design for
  `conformance` finds nothing, although the parity design and the acceptance suite design both say the field exists.
- Vocabulary collides. "Suite v2", "protocol v2", the proto package `connector.v2`, "ABI v1" and `opencdc.v2` are five
  different things with overlapping numbers. A third-party author reading "passes v2" cannot tell which.
- `certified` is already a registry tier meaning "maintained by the Conduit project and meets the certification bar"
  ([registry license and tier](20261008-registry-license-and-tier.md)). The roadmap's "Conduit Certified" certification
  for third-party plugins reuses the word for a different claim.

## Constraints

- **`conduit-connector-protocol` is a public contract.** No wire or proto change here. Publishing a spec is a docs
  and tooling act; any text that implies a behavior change is a design for a separate versioning discussion.
- **Backward compatibility is a design input.** The spec, the report format and the claim format must be readable by
  N+1 versions, with announce, warn, remove over at least two minors.
- **The suite must be able to fail.** Each case in a published level has a reference mutant or an explained exception
  (acceptance v2 decision 6 is the model).
- **Self-certification is evidence, not proof.** A claim by a plugin's own CI is labelled as such until a
  maintainer-controlled run reproduces it.
- **Never mark a connector "supported" without acceptance tests passing in CI** (CLAUDE.md). A conformance mark does
  not mean the integration with the external system is good, and the docs say exactly that.
- **No speculative SDK for a community-tier language** (CLAUDE.md): the parity design's Ruby walkthrough has to be
  re-examined against this rule (see Design 8).
- Solo maintainer plus Claude: the work is automated by default and has no human gate other than DeVaris on Tier 1.

## Context (verified 2026-12-03)

| Fact | Source |
| --- | --- |
| `conduit-connector-protocol` is at v0.12.1 and contains `proto/connector/{v1,v2,v3}`, `proto/connutils`, and `pconnector/{v1,v2,v3}` with `pconnector/client` and `server`. Apache-2.0 | `go.mod` at the engine's pin; module cache listing of `conduit-connector-protocol@v0.12.1` |
| The engine offers protocol v1, v2, v3 and uses the newest both sides share; v2 warns in v0.23 and is removed no earlier than v0.24; v1 is removed no earlier than v0.25 | `docs/operations/plugin-protocol-deprecated.md` |
| The protocol repository publishes to `buf.build/conduitio/conduit-connector-protocol` | HTTP 200 on that BSR URL, 2026-12-03 |
| The handshake is HashiCorp go-plugin: a stdout line `CORE-PROTOCOL-VERSION \| APP-PROTOCOL-VERSION \| NETWORK-TYPE \| NETWORK-ADDR \| PROTOCOL`, protocol versions offered through `PLUGIN_PROTOCOL_VERSIONS`. It is documented upstream, including for non-Go plugins | `go-plugin@v1.8.0` `docs/internals.md:43`, `docs/guide-plugin-write-non-go.md:105`, `client.go:642`, `server.go:154` |
| go-plugin is licensed MPL-2.0 | `go-plugin@v1.8.0/LICENSE:3` |
| Standalone plugins start with a scrubbed environment; the engine adds `CONDUIT_CONNECTOR_*` variables | `pkg/plugin/connector/standalone/env.go:212`; `pconnector/env_vars.go` |
| The suite is `sdk.AcceptanceTestV2`, revision `2.0.1`, report schema version `1`. The report carries suite revision, case-set hash, claims, limits, exceptions, `run_id`, the test binary's SHA-256 and `ExpectedCaseIDs` | `conduit-connector-sdk@v0.18.1/acceptance_v2.go:44,375,410-520` |
| The cases are written against `pconnector.SourcePlugin` and `DestinationPlugin`, so a launched binary obtained through `pconnector/client` is a drop-in. The non-Go runner is "not built here" | acceptance suite v2 design section 5 |
| The suite's SDK-side doc is `docs/acceptance-tests-v2.md` in the SDK | SDK module tree |
| The Rust SDK preview plans a runner in `conduit-connector-sdk` (`cmd/acceptance-runner`) with a `transport` field in the report, over a launched binary | [Rust SDK preview](20261203-rust-sdk-preview.md) section 4 and decision 4 |
| `ConduitIO/conduit-plugin-spec` does not exist (GraphQL: "Could not resolve to a Repository") | `gh repo view`, 2026-12-03 |
| `ConduitIO/conduit-sdk-rust` exists, Apache-2.0, no tags. `ConduitIO/connector-publish-action` exists | `gh repo view`, `gh api .../tags` |
| The Python SDK's test suite is in-process, `CONTRACT_VERSION = "2026-08.v2"`, and drifted from Go's (it tests stable config-error codes; Go's does not) | parity design context, verified 2026-10-08, not re-verified |
| Registry tiers are `certified`, `verified`, `adapter`, `community`; `verified` is "passes acceptance suite v2 in CI, with signed artifacts and provenance" | registry license and tier, `$defs/tier` |
| Registry signing is keyless cosign through a reusable GitHub Action; `install` verifies the certificate identity and OIDC issuer | [registry MVP](20260713-connector-registry-mvp.md) |
| No CLA or DCO requirement was found in `CONTRIBUTING.md` (search for CLA, DCO, signed-off, contributor license) | `CONTRIBUTING.md` |

## Relation to 20261008 (SDK parity and the open plugin protocol)

The parity design settles the big architecture: a spec repository, generated bindings, a language-neutral suite
driven by a runner in the engine, feature manifests, a release gate and a community tier. Accepted decisions stand.
It only partly covers publishing, in six places.

| Gap in 20261008 | Why it matters | Resolution here |
| --- | --- | --- |
| **No spec versioning separate from the wire protocol.** It speaks of "spec 1.0.0" and "a supported spec version" but ties nothing to protocol v2/v3, the Go module version or the suite revision | A claim "conforms to spec 1.2" has to name a thing an author can pin | Design 2: a three-axis version rule |
| **No conformance levels.** It has two modes (`--mode sdk`, `--mode plugin`) and tiers, but a plugin author needs "what do I pass to claim L1" | Registry, badge and docs need a small fixed vocabulary | Design 3: L0 to L3 |
| **Runner location is contradictory across three documents.** 20261008: in the engine (`conduit plugins conformance`). Acceptance suite v2 section 5: belongs to that engine command. Rust SDK preview decision 4: `cmd/acceptance-runner` in `conduit-connector-sdk`, engine wraps later | Three documents cannot all be built first | Design 4, open decision 4 |
| **Two report formats.** 20261008 says `--json` gives "a versioned report: spec version, tier claimed, every scenario's ID, result, ..."; the SDK ships `AcceptanceReport` (schema version 1) | A registry can verify one format | Design 5: one schema, a superset of the SDK's |
| **Trust model is stated twice and not reconciled.** 20261008: "any-language plugins are accepted when their release attaches a `--mode plugin` report signed in their own CI". Acceptance v2: the report is "evidence ... not proof", registry-side re-run is an open item | What a badge means depends on this | Design 6: three assurance levels |
| **The mark collides with the tier.** 20261008 says "Conduit Certified: a listing badge"; the registry tier `certified` means maintained by the project | A community plugin could show "Certified" | Design 7, open decision 6 |

Also changed by what happened since 2026-10-08: protocol v3 shipped (v0.21), the spec repository was not created,
the Rust SDK preview chose the SDK-hosted runner, and protocol v2 now has a removal date. The parity design's
position, that the proto files move to the spec repository, is **deferred** here (Design 1).

## Design

### 1. What is published, and where

One site section, "Plugin protocol", under `conduit.io`, versioned in the URL (`/spec/plugin/1.0/`), built from a
repository. Contents:

1. **Normative reference** for connector protocol v3: handshake and negotiation, the lifecycle state machine, the
   `Run` stream message flows for source and destination, ack and position semantics (opaque positions, in-order
   delivery of acks, "durably handled", at-least-once, restart), the error model (gRPC status, `ErrorInfo` domain
   `conduit` and reason registry, config path in metadata), limits (`CONDUIT_CONNECTOR_MAX_RECEIVE_RECORD_SIZE`,
   timeouts), the environment contract, shutdown. Requirements use RFC 2119 words, and **each MUST has a scenario
   ID** in the case table. A requirement with no scenario is marked "untested" in the text.
2. **Handshake by reference.** The go-plugin stdout line and `PLUGIN_PROTOCOL_VERSIONS` are specified upstream. The
   spec links to `internals.md` and `guide-plugin-write-non-go.md` at a pinned go-plugin tag and restates only the
   Conduit-specific parts (magic cookie name, health service name `plugin`, the `CONDUIT_CONNECTOR_*` variables,
   `GRPCController.Shutdown`, `GRPCStdio`). Restating the generic part would fork a document we do not own, and go-plugin
   is MPL-2.0, which makes copying text from its docs a question to avoid.
3. **Protocol v2 appendix** (informative): the delta from v3, so an existing v2 plugin author knows what changes at
   removal. Marked "removed from the engine no earlier than v0.24". Not a conformance target.
4. **Machine-readable artifacts**: the `.proto` files by BSR module and commit digest, `features.yaml` (feature IDs
   with introduced-in and status), the scenario case table (IDs, level, surface, the features each covers), shared
   test vectors (OpenCDC records of every kind, configs, error cases), and the report JSON Schema.
5. **The suite**: the runner binary release, with the case table it implements.
6. **Conformance docs**: how to run it, what each level means, the self-certification workflow.
7. **A raw-gRPC walkthrough** (Design 8).

**Where it lives.** A new repository `ConduitIO/conduit-plugin-spec` (Apache-2.0), as the parity design decided, holds
items 1, 3, 4 (except protos), 6 and 7. **The `.proto` files stay in `conduit-connector-protocol` in v0.23.**
Moving them (parity design section 1) is a Tier 1 refactor of a public contract with a sync bot and import-path
guarantees, and it is not needed to publish: the spec pins the protocol repository by tag and BSR digest, and a CI
job in the spec repository fails when its pinned digest differs from the tagged protocol release. The move can still
happen later, with the spec repository's version unchanged, because proto package names do not change.

**Spec format.** Markdown with front matter (spec version, level it applies to), a JSON Schema for reports, YAML for
the case table and features. Diagrams are Mermaid, as the repo already uses. No custom DSL, per "Never introduce a
bespoke DSL".

### 2. Versioning: three axes and a rule

| Axis | What it is | Example | Changes when |
| --- | --- | --- | --- |
| **Wire protocol version** | go-plugin `AppProtocolVersion`; the proto package set | `3` (`connector.v3`) | a breaking wire change; negotiated per peer |
| **Spec version** (SemVer) | the published document set | `1.2.0` | see rule |
| **Suite revision** (SemVer) | the cases and report | `2.0.1`, suite major `2` | a case is added, changed or removed |

Rule: **a spec MAJOR bump if and only if the wire protocol version bumps** (spec 1.x describes protocol v3; spec 2.x
would describe v4). **A spec MINOR adds an optional capability or a new feature ID, or a new case that codifies
behavior the engine already has.** A MINOR never adds a MUST by decision of the spec alone: each new MUST in a MINOR
names the existing engine behavior it codifies, with a test against the engine's own client (`pconnector/client`) that
passes on the released engine before the text is written. A case that a previously conformant plugin could fail
because the engine does not require it today changes the behavioral contract on an unchanged wire. That is a protocol
versioning discussion with DeVaris, not a MINOR, and ships as a new wire version or an explicit optional capability. A
spec PATCH is a clarification with no case change. The suite revision is recorded in every report with the case-set
hash (it already is, in the SDK report), so "passes" always names the cases. The mapping `spec X.Y -> suite revisions
that implement it` is a table in `features.yaml`.

A conformance claim therefore reads: `spec 1.0, level L2, suite 2.1.0 (case-set sha256 ...)`. The words "v2" and "v3"
never stand alone in a claim, and the glossary in the spec disambiguates the five uses of the number.

**Deprecation of a spec version** follows announce, warn, remove across two minor Conduit releases, and the registry
shows a conformance claim against a removed spec version as "stale" rather than hiding it.

### 3. Conformance levels

Levels apply to a **plugin** (a connector binary) and, with a kitchen-sink plugin, to an **SDK**.

| Level | Name | What is checked | Needs |
| --- | --- | --- | --- |
| **L0** | Wire | Handshake and version negotiation (including offering v3 and failing cleanly when the peer offers none), health service, `Specify` validity, config validation with stable error codes and config paths, lifecycle order, `Stop` and `Teardown`, `GRPCController.Shutdown`, stdio, oversize-record behavior, exit behavior | the binary only |
| **L1** | Data | Everything in L0, plus the read/write contract over the real protocol: source `Run` emits records with positions and resumes from an acked position; destination acks only after the write is durable (the check acceptance v2 added for exactly this); ack ordering; mixed batch sizes; schema and large-record cases; graceful stop | a fixture config for a real or synthetic system |
| **L2** | Crash | Everything in L1, plus `kill -9` of the plugin mid-read, mid-write and mid-ack, and a restart from the last acked position with at-least-once preserved and redelivery bounded by the connector's declared `MaxRedelivery` (or `ExactResume`) | a fixture config, and the plugin as a real process the runner can SIGKILL |
| **L3** | Reproduced | L2, reproduced by a **maintainer-controlled run** from the published source at the release commit, with the report's case set matching, and the claims (idempotence, ordering, schema policy) accepted by a maintainer | a registry-side job, and a maintainer review of any exception |

The existing cases of acceptance suite v2 are assigned a level in the case table: the specification and
configuration tests are L0 and L1, the data-path and ordering cases are L1, the crash and replay cases (the ones that
use `AcceptanceProcessDeathDriver` in-process today) are L2 and become **real SIGKILL cases** when run through a
launched binary. (The in-process suite's claim count is from the design document, "13 tests in v1; 20 added cases
in v2"; the exact number of v2 cases is not re-counted here, UNVERIFIED.)

Cases that need a claim (idempotence, ordering by key, a schema policy) run only if the plugin declares the claim, and
a declared claim is verified, exactly as in acceptance v2. A claim that is declared and fails is a failure, not a skip.

**L0 is new work.** Today no case exercises the handshake, the negotiation, the health service or `Shutdown`,
because the suite runs in-process. Those cases only exist over the wire.

**Surfaces.** v0.23 covers the **connector** surface (source and destination). The processor surface (the ABI v1 and
the gRPC processor runtime) is covered by the v0.24 processor spec and a runner surface in the parity design; this
document names the slot (`surface: processor`) in the case table and does nothing else for it.

### 4. The runner

**Recommendation: the runner is a Go binary built from `conduit-connector-sdk` first.** It is the Rust SDK preview's
`cmd/acceptance-runner`: it obtains `pconnector.SourcePlugin` and `DestinationPlugin` from `pconnector/client` by
launching the artifact, and runs `AcceptanceTestV2` cases over the wire. `pconnector/client` is the same client
package the engine's standalone launcher uses (`pkg/plugin/connector/standalone/env.go` imports it), so the oracle is
the engine's protocol client, not a re-implementation. A later `conduit plugins conformance` wraps the same code.
This resolves the three-document contradiction by choosing the order, not the destination.

What the engine-hosted runner adds that the SDK-hosted one does not: the engine's own funnel, ack persistence and
bounded ack backlog. Those are engine properties, not plugin properties, and are covered by the engine's own chaos
suite. The L0 to L2 questions are plugin questions.

The runner gains: a `--level` flag, an `--spec` and `--suite` pin, a `--fixture` file (binary path, source and
destination configs against the same system, capability claims, optional seed and read-back hooks), and L0 cases that
do not exist in the in-process suite. It writes the report in Design 5.

### 5. The report

One JSON Schema, versioned (`report_schema_version`), published in the spec repository and used by the registry.
It is the SDK's `AcceptanceReport` (schema version 1) plus these fields, which a version-2 schema adds additively:

- `transport` (`in_process` | `standalone`), already planned in the Rust SDK preview;
- `spec_version`, `level_claimed`, `level_achieved`, the wire protocol version negotiated;
- `runner` (name, version, source hash) and `plugin` (name, version, artifact SHA-256, source commit);
- `levels` per case (the case table's level for each ID);
- `evidence` for L3: the run identifier and the registry job's attestation reference.

Compatibility is decided by suite revision and case-set hash, as in the SDK. A reader that does not know a field
ignores it; a reader that does not know the schema version refuses it and says so. `ExpectedCaseIDs` stays: an
incomplete run never reads as a pass.

### 6. Self-certification, and what it is worth

Three assurance levels, shown separately in the registry and the badge text:

1. **Self-attested.** The author runs the runner in their own CI against the **built artifact**, and the workflow
   attaches the report to the release. Anyone can produce this. It proves a run happened (the SDK's own wording:
   "evidence that a run happened, not proof").
2. **Provenance-attested.** The same, but the CI job signs the report and the artifact digest together with GitHub
   artifact attestations or keyless cosign, so the report is bound to a workflow identity and a commit. This is the
   model the registry already uses for artifacts. The registry index CI checks the certificate identity and issuer
   against the entry's pinned publisher identity and re-verifies the digest. It proves **who ran it and on what**, not
   that the run was honest.
3. **Registry-reproduced (L3).** A maintainer-controlled job rebuilds from the release commit with the pinned runner,
   runs the suite with fixtures (credentials held by the registry, not the author), and compares the case set,
   suite source hash and, where the build is reproducible, the binary hash, as the acceptance design's "registry-side
   re-run" describes. A mismatch fails the listing. This is the only level that may say "reproduced".

Conformance levels and registry tiers are independent axes: a plugin's tier (`verified`, `community`, and so on) is
assigned by the registry rules, and a level never implies a tier or the reverse. As a level or assurance name the word
"verified" is not used; it names only the registry tier.

Who builds the registry-side job is the acceptance suite design's open item and remains a decision here (open
decision 3). Until it exists, nothing is shown above "provenance-attested", and the docs say why.

**Third-party SDK self-certification** (Rust now, Python, others later) is the SDK-level analogue: the SDK repository
runs the runner against its own **kitchen-sink** plugin in CI at the surfaces it declares, publishes
`sdk-manifest.yaml` (language, version, spec versions, surfaces, level achieved, maintainer), and attaches the
attested report. The kitchen-sink behavior is specified once, in `kitchen-sink.md` in the spec repository, per the
parity design. The matrix of manifests feeds the v0.24 public parity matrix. A community SDK is listed when it
publishes a manifest, passes L1 at its declared surfaces and names a maintainer, and is marked unmaintained, not
removed, when it falls two spec minors behind (parity design section 7, unchanged).

**Rust today.** `conduit-sdk-rust` has no release and no CI-run report. Its first self-certification is the Rust SDK
preview's Phase 2 and is the first real test of this design: if a Rust connector cannot reach L1 through the runner
without special-casing, the levels or the runner are wrong.

### 7. The mark

- **Tier `certified` keeps its meaning** (project-maintained, full bar). The registry design already defines it.
- The third-party conformance claim is shown as **`Conformant: L<n>, spec <x.y>`** with the assurance level
  beside it, not as "Certified".
- **"Conduit Certified"** is dropped as a third-party mark. The roadmap line is reworded in the PR that accepts this
  doc ("published as a conformance level"). Reason: a community-tier plugin would otherwise show "Certified" next to a
  tier that says it carries no support commitment, which is the confusion the tier system was written to avoid.
- Use policy: the name "Conduit" and the conformance wording may be used for plugins whose registry claim is
  provenance-attested or reproduced at that level and spec. A claim against a removed spec version is "stale".
  Who owns the trademark and whether a written policy is needed is **UNVERIFIED** (no trademark text was found in
  the repositories read); the open decision asks DeVaris.
- The badge text states what it certifies: **protocol behavior at the stated level, not the quality of the integration
  with the external system, and not security review** (parity design: same sentence).

### 8. The raw-gRPC walkthrough

The parity design proposes a Ruby walkthrough (about 150 lines, nothing but generated stubs) that passes
`--mode sdk` and runs in the spec repository's CI so it cannot rot. That is a good proof that the spec is complete.
It conflicts with "Never start a speculative SDK for a community-tier language (Ruby, etc.) without documented
demand" in CLAUDE.md, because a maintained Ruby artifact is a Ruby SDK in everything but name.

**Recommendation: write the walkthrough in Python on plain `grpcio` stubs, with no use of `conduit-connector-sdk-python`.**
Python is an official-tier language we already maintain tooling for, so the artifact is not a new language commitment,
and it still proves "an author with only the spec and generated stubs can pass L1". The docs add a short list of what
to change for another language. If DeVaris wants Ruby specifically, that is a documented-demand decision.

### 9. Process and ownership

- **Spec change process.** A change to normative text, the case table or `features.yaml` is a PR to the spec
  repository with the scenario ID for each changed MUST and, for any change to L1 or L2 semantics, Tier 1 review.
  A spec MINOR is released at most every other Conduit release (parity design decision 6).
- **Ownership.** The spec repository's maintainers are the Conduit maintainers. Contributions are accepted under
  Apache-2.0; whether a CLA or DCO is required is **UNVERIFIED** (none found in `CONTRIBUTING.md`).
- **Docs move with code.** Every spec release updates the `conduit.io` source and `llms.txt` together.

## Alternatives considered

| Alternative | Why it lost |
| --- | --- |
| **Publish only the `.proto` files on the BSR and the existing README** (what is public today) | Protos do not say what a source must do on an out-of-order ack or what "durable" means. That is the part Go authors learn by reading source and everyone else gets wrong. It is the parity design's "specification by IDL only", already rejected there. |
| **Move all protos to the spec repository now** (parity design section 1) | It is a Tier 1 refactor of a public contract with a sync bot and import-path guarantees, and publishing does not need it. Package names do not change, so it stays possible later. Deferring costs a pin and a digest-check job, not a rewrite. |
| **One shared version number for protocol, spec and suite** | The three change at different rates for different reasons: a new case is not a wire change, and a clarification is neither. One number would force a spec MAJOR for a test addition or hide a wire break in a MINOR. |
| **Third parties port the Go suite to their language** | The Rust SDK's 2026-07-22 design proposed it and the Rust SDK preview rejected it: a third copy of the cases drifts (Go and Python already drifted), tests the language's traits instead of the wire, and cannot send `SIGKILL`. |
| **Embed the Go suite as a library in other languages** (FFI) | A cgo or WASM build per language for a test tool, with the same drift risk if the binding is hand-written. A launched Go binary over the wire needs nothing from the plugin's language. |
| **Run only a registry-side verification, no self-attestation** | It would gate every plugin on one maintainer-run job that does not exist yet, which blocks the community tier. Self-attested and provenance-attested levels let authors prove progress now, and the registry shows exactly how much weight each carries. |
| **One flat "certified" claim** | It hides the difference between "ran once on the author's laptop" and "reproduced by the project", which is the property the badge exists to convey. |

## Failure modes

| Case | What happens | Mitigation and test |
| --- | --- | --- |
| The runner is wrong, so every SDK is wrong the same way | A false pass or a false fail repeated across plugins | Reference mutants per case; runner changes touching ack, position or crash are Tier 1; the Go in-process suite stays as a cross-check on the shared cases |
| A report is forged or edited | A plugin shows a level it did not reach | Provenance-attested level binds report to identity and digest; only L3 may say "reproduced"; mismatch of `ExpectedCaseIDs` or case-set hash is a refusal |
| Author runs against a debug build or a different binary than released | Claim does not describe the shipped artifact | The report records the artifact SHA-256 and the workflow requires it to equal the release asset; the registry re-checks |
| Spec and proto drift (the spec says X, the protocol repo does Y) | Authors implement the spec and break | The spec repository pins the protocol tag and BSR digest and a CI job fails on a mismatch; scenario IDs are executed against the real engine client in CI |
| A spec MINOR adds a case that existing conformant plugins fail | Plugins turn "stale" or "failing" overnight | A MINOR may only codify behavior the engine already enforces, proven by a passing engine-client test; anything stricter goes through the versioning discussion. A plugin keeps its claim against the old spec version until it re-runs, and the registry shows both; no retroactive de-listing |
| Protocol v2 is removed while plugins still claim against it | Claims refer to a protocol the engine will not load | v2 is informative only; no new v2 claims are accepted from the spec's first release; existing claims show "stale" at removal |
| Fixture credentials leak through reports | Secrets in public CI artifacts | The runner redacts configured secret keys in the report and refuses to write a report containing a fixture value marked secret; the report schema has no free-text config field |
| Runner flakes (timing cases) fail honest plugins | Authors distrust the suite | Timing cases record a rate and fail only on a stall (acceptance v2 decision 7); every case runs in a flake-hunt job before it enters a released revision |
| An author cannot supply a fixture (no test system) | L1 and L2 unreachable | L0 remains available with the binary only; a synthetic-fixture path exists with a visible exception (`synthetic`), as in acceptance v2 |
| The spec repository is down or archived | Docs 404 | Spec text is built into the `conduit.io` release and the repository is mirrored in the release notes' links; artifacts are versioned and immutable once released |
| A real-source ambiguity found while writing a MUST | The doc would encode a guess | Write it as an explicitly "undefined" behavior with a tracked issue, not as a MUST; a MUST needs a scenario that passes on at least two implementations |

## Upgrade and rollback

- **Publishing is additive.** Nothing in the engine, the SDKs or the protocol changes on publication. Rollback is
  unpublishing a docs version and yanking a runner release; no data is touched.
- **Report schema.** `report_schema_version` 2 is a superset of 1; readers ignore unknown fields; the registry accepts
  both for two minor Conduit releases (announce, warn, remove).
- **Suite revision.** An author's claim is pinned to a revision and case-set hash. A new revision does not change an
  existing claim; it changes what a new run proves.
- **Spec version.** Authors pin `--spec`. The runner supports the current and the previous spec MINOR of the current
  MAJOR.
- **Level semantics.** A level's case set only grows across spec MINORs, and every added case ships with a mutant. A
  case moved between levels is a spec MAJOR.
- **Registry.** The `conformance` object is added to the index schema additively, with schema-version bump and the
  rollout order of the existing registry designs: schema first, then the entries, then the UI.

## Observability

- **For authors:** a human summary table and `--json`; a failing case names its ID, level, features covered and the
  spec section (anchor) that states the MUST; exit codes follow the repository's deterministic exit-code ADR.
- **For the registry:** each index build records, per entry, claimed and reproduced level, spec version, suite revision,
  assurance level and the age of the evidence; a nightly job re-runs L3 for reproduced entries and opens an issue on a
  regression (the same shape as the existing nightlies).
- **For maintainers:** a public dashboard (`conduit.io/spec/status`) of suite revisions, cases per level, mutant
  kill rates and the count of plugins at each level and assurance. A case with no failing mutant is flagged.
- **Runbooks** under `docs/operations/` for: runner disagreement between self-attested and reproduced results, a
  forged-report finding, an unsupported spec version in a claim.
- **Metric on the engine side:** none new. The deprecation counter `conduit_plugin_protocol_deprecated` already
  exists and the spec docs link to it.

## Test plan

- **The spec is tested against the engine's own client.** Every MUST's scenario passes against a Go reference plugin
  built on `conduit-connector-sdk` and against the Python SDK's kitchen-sink and the Rust kitchen-sink once they
  exist. A scenario that passes on only one implementation is not a MUST.
- **Mutants.** Each case in L0 to L2 has a mutant plugin that fails it (acceptance v2 and `ConduitIO/conduit#3011`
  already require "each new case can fail"). A case with no mutant needs a written reason, as DST-02 has.
- **Schema tests.** Report JSON Schema validation, both versions, with golden reports from Go, Python and Rust runs;
  round-trip and unknown-field tests.
- **Crash cases over the wire.** SIGKILL of a launched plugin mid-read, mid-write and mid-ack, restart from the last
  acked position, assert at-least-once and the bound on redelivery. This is the L2 class and is what the in-process
  suite cannot do.
- **L0 cases.** Handshake offers no common protocol, wrong magic cookie, missing health service, `Shutdown` ignored,
  oversize record, exit before handshake.
- **Provenance path.** An end-to-end test in a throwaway repository: build, run, sign, attach, verify, and a tampered
  report that fails verification.
- **Walkthrough in CI.** The raw-gRPC Python walkthrough passes L1 on every spec repository PR.
- **Spec-to-protocol sync.** The digest-check job fails on a mismatch, tested by pinning a wrong digest.
- **Docs.** The `conduit.io` build checks every scenario ID mentioned in the text exists in the case table, and the
  reverse.
- **Fuzzing** of the report parser and the fixture-file parser (these are parsing a protocol boundary of the
  registry): native Go fuzz targets, short in CI and long nightly.

## Risk tier per PR

| PR | Scope | Tier | Why |
| --- | --- | --- | --- |
| SP1 | `conduit-plugin-spec` repository, normative connector v3 reference, glossary, v2 appendix, case table, report schema | 2 | docs and tooling for a public contract; no behavior change |
| SP2 | Protocol pin and BSR digest check between the spec repository and `conduit-connector-protocol` | 2 | CI only; the protocol repo is read, not changed |
| SP3 | Runner increments in `conduit-connector-sdk`: `--level`, `--spec`, fixture file, report schema 2, level assignment of existing cases | 2 | test tooling and a registry-facing format |
| SP4 | L0 wire cases over the wire (handshake, negotiation, health, shutdown, oversize, early exit) with mutants | 2 | tests; no record flow |
| SP5 | L2 crash cases over the wire (SIGKILL mid-read, mid-write, mid-ack) and the claim verification for declared `MaxRedelivery` and `ExactResume` | 1 | asserts the ack, position and crash invariants the data path depends on; a wrong case certifies a bad connector |
| SP6 | Self-certification: composite GitHub Action, attestation, registry index CI verification, `conformance` object in the index schema | 2 | registry and CI; a signing and verification contract |
| SP7 | SDK manifest schema, `kitchen-sink.md`, wiring for the Rust SDK and the Python SDK, feed for the v0.24 parity matrix | 2 | tooling across repositories |
| SP8 | Docs on `conduit.io`, `llms.txt`, raw-gRPC Python walkthrough in CI | 2 | docs-adjacent |
| SP9 | Mark policy and wording, registry badge text and roadmap rewording | 2 | public wording; no code risk |

## Open decisions for DeVaris

1. **Scope of the spec in v0.23.** Connector protocol v3 normative with a v2 informative appendix, connector surface
   only. **Recommend**; processors wait for the v0.24 spec.
2. **Proto location.** Keep protos in `conduit-connector-protocol` in v0.23 and pin by digest; decide the move
   separately. **Recommend**; moving them is a larger Tier 1 change that publishing does not need.
3. **Who builds the L3 registry job, and when.** It is the acceptance design's open item. **Recommend building it in
   v0.24** after the self-attested and provenance-attested paths have run for at least one release, and shipping v0.23
   with the first two assurance levels only, stated as such.
4. **Runner home.** `conduit-connector-sdk` first, engine command later, as in the Rust SDK preview. **Recommend**; it
   unblocks Rust and Python without waiting for an engine feature.
5. **Version rule.** Spec MAJOR if and only if the wire protocol version changes; suite revision independent;
   claims name all three. **Recommend.**
6. **The mark.** Drop "Conduit Certified" for third parties and use `Conformant: L<n>`, because tier `certified`
   means project-maintained. **Recommend**, which means rewording the v0.23 roadmap line. The alternative is renaming
   the tier, which touches the registry schema and every doc that uses it. No level or assurance name reuses a
   registry tier word: levels are Wire, Data, Crash and Reproduced; assurance is self-attested, provenance-attested
   and reproduced.
7. **Walkthrough language.** Python on raw `grpcio` stubs instead of the parity design's Ruby, because of the "no
   speculative SDK for a community language" rule. **Recommend Python.**
8. **IP and process.** Apache-2.0 for the spec text, vectors and code; confirm whether a CLA or DCO and a written
   trademark policy are needed before third parties contribute or display the mark. **Recommend writing both before
   the first external contribution**; neither was found in the repositories read.
9. **Level names.** L0 Wire, L1 Data, L2 Crash, L3 Reproduced. **Recommend**; the words say what is exercised. "Reproduced"
   collides with none of the four registry tiers (`certified`, `verified`, `adapter`, `community`), which the earlier
   name "Verified" did.

## Effort estimate

**Model.** Agent-days (one day is 8 hours). Each PR is build days plus review. Review is 4 rounds for a Tier 1 PR and 2
for a Tier 2 PR, at 0.5 to 2 hours per round: Tier 1 is 0.25 to 1.0 day, Tier 2 is 0.125 to 0.5 day. No padding for
contingency. Build days are estimates from the scope above, not measurements.

| PR | Tier | Build (days) | Review (days) | Total (days) |
| --- | --- | --- | --- | --- |
| SP1 spec repository and normative text | 2 | 3.5 to 4.5 | 0.13 to 0.50 | 3.6 to 5.0 |
| SP2 protocol pin and digest check | 2 | 1 to 1.5 | 0.13 to 0.50 | 1.1 to 2.0 |
| SP3 runner increments and report schema 2 | 2 | 2 to 3 | 0.13 to 0.50 | 2.1 to 3.5 |
| SP4 L0 wire cases with mutants | 2 | 2.5 to 3.5 | 0.13 to 0.50 | 2.6 to 4.0 |
| SP5 L2 crash cases over the wire | 1 | 3.5 to 4.5 | 0.25 to 1.00 | 3.8 to 5.5 |
| SP6 self-certification and registry check | 2 | 3 to 3.5 | 0.13 to 0.50 | 3.1 to 4.0 |
| SP7 SDK manifests and kitchen-sink spec | 2 | 2 to 2.5 | 0.13 to 0.50 | 2.1 to 3.0 |
| SP8 docs, `llms.txt`, walkthrough | 2 | 2 to 2.5 | 0.13 to 0.50 | 2.1 to 3.0 |
| SP9 mark policy and wording | 2 | 0.5 to 1 | 0.13 to 0.50 | 0.6 to 1.5 |
| **Total** | | **20 to 26.5** | | **21.2 to 31.5** |

Excluded: the runner seam itself (a launched binary as a `pconnector` plugin, `cmd/acceptance-runner`, record vectors
generator) and the Rust connector SDK, both counted in the Rust SDK preview; the processor spec and a processor runner
surface (v0.24); the L3 registry re-run job (open decision 3, about 5 to 8 days if pulled in); moving the protos; the
Python SDK moving from its in-process harness to the runner (the Rust SDK preview says "no new code"). The swing is
SP1: normative text is written only as fast as each MUST can be backed by a scenario that passes on two
implementations, and the Rust implementation does not exist yet. **Revision after review.** The estimate is the
reviewer's, 21 to 32 days, adopted. SP2 (a digest-check CI job) is cut from 2 to 3 to 1 to 1.5 build days, SP9
(wording) from 1 to 2 to 0.5 to 1, and SP8 from 4 to 5 to 2 to 2.5; SP1, SP3, SP4, SP5 and SP6 are trimmed at both
ends so the total lands on the reviewer's figure. I do not fully agree with the SP1 and SP5 cuts: the new rule that
every MUST codifies existing engine behavior with a passing engine-client test makes SP1 slower per MUST, and SP5 is
the Tier 1 line. They are the lines most likely to move up.

## Verification ledger

| Premise | Status | Evidence |
| --- | --- | --- |
| Protocol repo version, packages, license | Verified | module cache `conduit-connector-protocol@v0.12.1` |
| Protocol versions offered, deprecation dates | Verified | `docs/operations/plugin-protocol-deprecated.md` |
| BSR module is published | Verified | HTTP 200, `buf.build/conduitio/conduit-connector-protocol` |
| go-plugin handshake documentation, protocol versions env, MPL-2.0 | Verified | `go-plugin@v1.8.0` files and lines above |
| Suite revision, report type and its "evidence ... not proof" comment | Verified | `conduit-connector-sdk@v0.18.1/acceptance_v2.go` |
| Spec repository does not exist; Rust SDK repo exists with no tags | Verified | `gh repo view`, `gh api` |
| Registry tier definitions; keyless signing model | Verified by reading | registry design documents |
| Registry index has no `conformance` field | Verified by search | `index-schema.json` and the index design |
| Exact count of acceptance v2 cases | **UNVERIFIED** | design doc says 13 v1 tests and 20 new cases; not re-counted in source |
| Python in-process suite drift | from the parity design, 2026-10-08, **not re-verified** | |
| Trademark ownership and a written mark policy; CLA/DCO | **UNVERIFIED** | not found in the repositories read |
| Whether a Rust connector reaches L1 through the runner without special-casing | **UNVERIFIED** | depends on work not yet done |
| Reproducible-build assumptions for L3 binary hashes | **UNVERIFIED** | the SDK comment says hashes are stable only in a pinned build environment |
| A real third-party SDK run against the suite | Not done | no runner exists yet |

## Related

- [SDK parity automation and the open plugin protocol](20261008-sdk-parity-and-open-plugin-protocol.md)
- [Acceptance suite v2](20261013-acceptance-suite-v2.md) and `docs/acceptance-tests-v2.md` in `conduit-connector-sdk`
- [Rust SDK preview](20261203-rust-sdk-preview.md)
- [Registry license and tier](20261008-registry-license-and-tier.md), [registry MVP](20260713-connector-registry-mvp.md),
  [registry index schema](20260714-connector-registry-index-schema.md)
- [Lossless structured values, protocol v3 (ADR 20261015)](../architecture-decision-records/20261015-lossless-structured-values-protocol-v3.md)
- [Kafka Connect connector JAR host](20261203-kafka-connect-jar-host.md) (consumes the runner over the wire)
- `docs/operations/plugin-protocol-deprecated.md`
- Roadmap: v0.23 "Open connector-protocol spec and acceptance suite"; v0.24 "Processor protocol spec" and "SDK
  conformance suite and public parity matrix"
