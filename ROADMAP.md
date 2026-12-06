# Conduit Roadmap

**Mission:** Make Conduit the best runtime and tooling for real-time data pipelines built on the
standards teams already run — the Kafka Connect REST API, existing connector JARs, the Debezium
change-event format, Confluent Schema Registry, the `connect-offsets` topic, Apache Iceberg,
OpenLineage and MCP. Conduit works with any broker (Kafka, NATS, Redpanda, Hazelcast, Pulsar) or no
broker at all, runs anywhere from a laptop to Kubernetes to inside your application, and lets you
build connectors and processors in real programming languages.

We embrace the Kafka Connect ecosystem's standards instead of replacing them. Much of what is
below — `conduit kc lint`, `conduit kc diff`, the compatibility reports — is useful to teams that
never switch runtimes. The connector protocol and its acceptance suite are open, so other runtimes
can adopt them too.

This roadmap is a living document. Items move as we learn. We aim for a monthly train, but a
release ships when it meets its bar, not on a date; when a release gets tight we cut scope, not the
bar.

---

## Who this is for

In priority order:

1. **Teams moving off Kafka Connect**, starting with Postgres and MySQL change data capture. What
   we offer: Debezium-grade CDC that is free and Apache-2.0 with no license key, broker-neutral, a
   single binary, and drop-in with what you already run.
2. **AI and data-application builders** who need curated, stateful, AI-ready streams: deduplicated,
   joined, quality-checked records feeding vector stores, feature stores, lakehouses and agents.

---

## Principles

1. **Apache-2.0, forever.** No relicensing, no enterprise-only connectors, no rug pulls. Open
   governance with a public contributor ladder.
2. **Real languages, no bespoke DSL.** Transformations are code you can test, version, and reuse
   — written in Go, Python, TypeScript, Rust, Java or C# — not a config-language dialect you have
   to learn. Processors run in-process as WASM, or out-of-process over gRPC when they need native
   libraries. Prebuilt processors cover the common 90% with zero code. Established standard query
   languages (jq, JMESPath, SQL) are allowed as processor parameters; they are never a pipeline
   configuration language.
3. **Broker-neutral.** Conduit is Switzerland. Every streaming provider is a peer; none is
   privileged. No broker required at all for point-to-point pipelines.
4. **Boring to operate.** Single static binary, no JVM, no ZooKeeper, no worker cluster.
   Observability built in. Replay and recovery are first-class verbs, not incident-response
   archaeology.
5. **Migration is a product.** Moving off Kafka Connect should be a command, not a quarter-long
   project.
6. **Agent-legible by design.** Structured output, deterministic machine-actionable errors, and
   an MCP server — because the next generation of users includes AI agents building and
   repairing pipelines.
7. **Right-sized state.** Conduit handles the stateful processing integration and AI pipelines
   need — dedup, lookup tables and stream-table joins, keyed upsert, windows and aggregates with
   bounded lateness — in a local embedded store that commits atomically with the pipeline
   checkpoint. No distributed snapshots, no global watermarks, no pluggable state backends.
   Stream-stream joins, large-state joins and complex event time are served by integrating with
   streaming SQL engines rather than reinventing them. See
   [ADR 20261008](docs/architecture-decision-records/20261008-state-layer-scope-windows-and-bounded-lateness.md).
8. **Single-node engine, scale-out by scheduling.** The engine never grows membership protocols,
   leader election, or consensus. Distribution — running many pipelines across many instances, or
   one hot pipeline across several — is a scheduling problem solved a layer above
   (operator/control plane). This keeps the engine embeddable, boring to operate, and free of
   rebalance-protocol misery.
9. **Open core with a bright line.** The engine, all connectors, SDKs, registry, CLI, UI, Helm
   chart, and the Kubernetes operator are Apache-2.0 — a team can run Conduit in production at
   any scale for free, forever. Commercial products live above the open source (org-scale
   governance and federation), never inside it, and nothing shipped as open source is ever moved
   behind a paywall.
10. **Standards over reinvention.** Conduit speaks the formats and APIs teams already depend on —
    the Connect REST API, connector JARs, Debezium change events, Schema Registry subjects,
    `connect-offsets`, Iceberg, OpenLineage, MCP — so adopting it never means abandoning them.

---

## Language support

Six languages are officially supported, in two tiers. Official SDKs are maintained by the
project and must pass the same conformance suite in CI.

- **Full tier — Go, Python, TypeScript, Rust:** connectors over gRPC (standalone plugins),
  processors (WASM in-process and/or gRPC out-of-process), the processor state API, and an
  embedded client.
- **Enterprise tier — Java, C#:** connectors over gRPC (standalone plugins), processors on the gRPC
  out-of-process runtime including the state API, and an embedded client (generated gRPC bindings
  with a thin hand-written layer). WASM for Java and C# comes only once their component-model
  toolchains are production-grade; we re-evaluate that yearly.
- **Community tier — every other language** (Ruby, …): an open, documented protocol plus a
  conformance kit. Community SDKs that pass the kit are listed as community-maintained.

Java teams can also run existing Kafka Connect connector JARs (v0.23) and use the SMT compatibility
pack (reduced in v0.22, completed in v0.23); the Java SDK (v0.25–v0.26) is the native path
forward for Kafka Connect connector authors.

**Two processor runtimes, one contract.** Processors run either in-process as WASM (sandboxed;
suited to Go, Rust, TypeScript and untrusted logic) or out-of-process over gRPC (needed for Python
with native libraries such as tokenizers, numpy or model clients, which cannot run in WASM). Both
runtimes implement the same language-neutral contract — protobuf for gRPC, WIT for the WASM
component model — including the processor state API. WASM processors today use the existing
processor ABI; WIT/component-model processors depend on the WASM connector/component host ADR
planned for v0.23, which supersedes
[ADR 20260722](docs/architecture-decision-records/20260722-wasm-component-model-deferred.md) in
part. Connectors in every official language ship over gRPC.

**Parity.** The connector and processor protocols are specified first, bindings are generated per
language, and a language-neutral conformance suite plus a published parity matrix show what each
SDK supports. After a protocol change, full-tier SDKs reach parity within one minor release and
enterprise-tier SDKs within two; until then the feature is labelled Go-only preview. Protocol spec
minor versions come at most every other release, and plugin spec v1 includes stable error codes.
Design: `docs/design-documents/20261008-sdk-parity-and-open-plugin-protocol.md` (#2948).

**Embedding, plainly stated.** True in-process embedding is Go-only. Python, TypeScript, Java, C#
and other clients manage a local or remote engine over the gRPC control API
([ADR 20260724](docs/architecture-decision-records/20260724-embed-bindings-via-grpc.md)); the
record data path never crosses into the host language.

---

## Catalog track

Reuse and certify first; build only real gaps. A connector inventory
(`docs/catalog-inventory.md`, #2951) found far more existing connectors — many in
`conduitio-labs` — than the registry lists. The catalog work below starts from that inventory.

Every connector carries a quality tier in the registry and on a public parity scorecard:

- **Certified** — everything in Verified, plus: built on a native family core, chaos-tested
  (kill and resume), a benchmark baseline, documented delivery semantics, and maintained by the
  Conduit project.
- **Verified** — passes the plugin conformance suite, and the publisher's identity is verified
  (signed registry publish).
- **Adapter** — runs through the Kafka Connect JAR host or the Bento/Redpanda Connect adapter;
  delivery semantics are inherited from the hosted component and documented.
- **Community** — passes the conformance suite; maintained by the community.

Catalog items are placed in the release train below, prefixed **Catalog**.

---

## Shipped so far (v0.15 – v0.21)

The project restarted active maintenance in mid-2026. v0.15.0 through v0.19.0 shipped in July
2026; the August and September trains were missed. v0.20.0 was released on 2026-10-12 and
v0.21.0 on 2026-10-26. Both lines have patch releases, summarised after the feature lists below.

### Revival

- [x] Triage all open issues and PRs — every item closed, merged, or labeled with a decision
- [x] **v0.15.0 stable** off the nightly train: dependency upgrades, security patches, bug fixes,
      Go version bump
- [x] Roadmap published; release milestones on GitHub
- [x] Governance doc: Apache-2.0 commitment, maintainer ladder, decision process
- [x] Foundational ADRs in `docs/architecture-decision-records/`: single-node engine, no bespoke
      DSL, WASM component model, local-state-only (scope since amended by ADR 20261008)
- [x] Community discussion moved to
      [GitHub Discussions](https://github.com/ConduitIO/conduit/discussions)

### First hour and first week

- [x] Install script (`curl https://conduitdata.io/install.sh | bash`), Homebrew, and single-binary
      downloads for all platforms; deb/rpm packages
- [x] `conduit init` and `conduit quickstart` — a working pipeline with zero manual config
- [x] `conduit pipelines init --template <name>` — template gallery (v0.19; five templates as of
      v0.20: `generator-log`, `generator-file`, `postgres-s3`, `postgres-cdc-kafka`,
      `postgres-pgvector-rag`)
- [x] Built-in UI, rebuilt and embedded in the engine binary (v0.18): live record flow, per-stage
      inspection, pipeline graph, start/stop
- [x] `conduit pipelines validate | lint | dry-run | inspect | deploy | apply | repair`
- [x] `conduit doctor` — environment and config diagnostics
- [x] Hot-reload of pipeline configs in dev mode (`conduit run --dev`)
- [x] `--json` structured output on every command
- [x] Deterministic, machine-actionable errors: error code + failing config path + suggested fix
- [x] Official Conduit MCP server: agents can scaffold, validate, deploy, inspect, and repair
      pipelines
- [x] `llms.txt` + single-page condensed documentation dump for LLM context, CI-enforced
- [x] `conduit generate "<natural language>"` — AI-assisted pipeline generation, **preview** (v0.20)
- [x] `conduit connector new` (Go) and `conduit processor new`

### Registry, AI pipelines and embedding

- [x] Signed connector registry: `conduit connectors install`/`uninstall`/`audit`/`bundle` (v0.18).
      The published index must be re-signed inside the client's 7-day freshness window or
      installs fail with `registry.index_stale`; an unattended freshness design is approved and
      lands with v0.21 clients
- [x] `conduit processor-plugins install` for WASM processors from the registry (v0.20)
- [x] Chunking and embedding processors (`conduit-processor-ai`: OpenAI, Voyage, Ollama, Cohere)
- [x] pgvector destination (`conduit-connector-pgvector` v0.1.0)
- [x] "Keep your RAG index fresh from Postgres": `postgres-pgvector-rag` template (v0.20; requires
      the `--preview.pipeline-arch-v2` engine)
- [x] WASM host egress for processors, with an SSRF guard and host-injected secrets (v0.20)
- [x] Stable Go library API for embedding Conduit — the root `github.com/conduitio/conduit` package
      with a pipelines-in-code builder, on a frozen import path, with an
      [embedding guide](https://conduitdata.io/docs/developing/embedding-go)

### Operations and correctness

- [x] Env-var configuration for all engine settings
- [x] `/healthz`, `/readyz` and a Prometheus metrics endpoint
- [x] Graceful SIGTERM drain (checkpoint, then exit)
- [x] systemd unit file for VM deployments
- [x] `conduit run --pipelines <dir>` — run a directory of pipeline configs (GitOps-friendly)
- [x] Official container image (`ghcr.io/conduitio/conduit`); releases and images signed with
      keyless cosign, an SBOM per archive (v0.20) and a signed SBOM attestation per platform image
      (v0.20.1)
- [x] Pipeline error recovery with retry/backoff (`pipelines.error-recovery.*`)
- [x] Destination-side dead-letter queues; Confluent Schema Registry with Avro
- [x] Chaos suite (SIGKILL mid-batch and mid-checkpoint) as a required CI check; Postgres CDC
      correctness properties under crash
- [x] Partition-claims protocol RFC accepted (design; the protocol itself ships in v0.24)
- [x] Built-in Postgres snapshot no longer skips rows keyed 0 or below, and a snapshot that
      finished on an affected version logs a warning with the recovery steps
      (`conduit-connector-postgres` v0.20.0, with backports in v0.18.1 and v0.14.7; #458)

### v0.20.x patch line

v0.20.1 to v0.20.6 were cut from `release/v0.20.x` between 2026-10-15 and 2026-10-26. Each tag has
its own notes on the [releases page](https://github.com/ConduitIO/conduit/releases).

- [x] **v0.20.1** Built-in Postgres CDC no longer loses rows on restart: interleaved transactions,
      `COPY` and multi-row inserts, and a replication slot confirmed past rows still in flight
      (built-in connector v0.14.3, `conduit-connector-postgres`#331). The first restart after the
      upgrade can re-deliver records once, and downgrading to v0.20.0 is not safe; the release notes
      say how
- [x] **v0.20.1** Lifecycle: a failed status write no longer orphans a live run, skips cleanup, or
      lets one pipeline run twice. `Start` is refused while a config write is in progress. A source
      failing during stop no longer hangs shutdown
- [x] **v0.20.1** Maintained Avro codec in the schema path, with a decode limit
      (`schema.avro.max-elements`); built-in S3 connector v0.9.4 adds `aws.endpoint` and
      `aws.pathStyle` for MinIO and other S3-compatible stores
- [x] **v0.20.2** `avro.encode` no longer writes records with another schema's encoder when
      pipelines in one process share type names (`conduit-commons`#305, #308)
- [x] **v0.20.3 – v0.20.4** `split` no longer panics on nested fields (#3155), SIGTERM exits
      promptly with SDK destination batching (#3122), and `Source.Read` honours its context (#2980)
- [x] **v0.20.5** Records are no longer changed silently: copies of a record no longer share
      nested data (`conduit-commons`#336), Avro decoding keeps map keys, Avro encoding no longer
      rewrites its input (`conduit-commons`#342), and a self-referencing Avro schema no longer
      hangs the pipeline
- [x] **v0.20.6** Backport of the v0.21.0 security hardening (see v0.21 below). Read its release
      notice before upgrading to it

### v0.21

Released 2026-10-26. v0.21.0 is a security release that also carries the first part of the Kafka
Connect migration work. Its [release notes](docs/releases/v0.21.0.md) list the breaking changes;
most of the security fixes change a default. v0.21.1 was tagged but never built; v0.21.2 replaces
it and fixes pipelines using the default DLQ being refused at start.

- [x] **Security hardening** (v0.21.0): the API binds to localhost and needs a token off loopback;
      `${VAR}`, file, JavaScript and outbound-HTTP access is allowlisted; the log connector is
      metadata-only; record values no longer appear in logs or errors; Kafka refuses SASL without
      TLS; Postgres refuses a replaced replication slot (`postgres.source.slot_replaced`)
- [x] **`conduit migrate kafka-connect`** (#3074 and the `kcmigrate` series): compatibility report
      for every run, `--json`, an MCP `kc_migrate` tool (#3195). Rules cover Debezium Postgres,
      the S3 sink and MirrorMaker 2; the other connector classes are reported as unsupported until
      their rules land (v0.23)
- [x] **Certified connectors** for the `migrate` targets (#3202): Postgres CDC with Debezium
      parity, MySQL CDC (beta), Elasticsearch, Kafka and the S3 sink, against acceptance suite v2
- [x] **Protocol v3** and lossless structured values: int64, uint64, bytes and decimal cross the
      plugin boundary exactly (#3191)
- [x] **Protobuf decode** for Confluent Schema Registry (`protobuf.decode`, #3179)
- [x] **Secrets at rest**: `${VAR}` references are stored, not values, and resolved at provision
      time (#3180)
- [x] Processor input isolation, which keeps DLQ records faithful (#3190). The batch API and the
      `stateless` declaration are designed (#3178); wiring them is #3184, still open
- [x] **Engine**: arch-v2 destination-write batching and read-ahead (#3201, #3210), the benchi
      regression gate (#3187), and the guarantees page and life-of-a-record guide (#3194)
- [x] Per-connector record and error counters (#3185), docker-compose quickstart and `deploy/`
      examples (#3056), public connector tiers and license scorecard (#3186)

---

## Release train

Each release has a theme. Items are listed in the release they target; anything that slips moves
to the next release rather than holding the train.

**How a release ships.** A release is cut from a release branch when its bar is met, not on a date.
A lane that misses the bar drops to the next release; the release does not wait for it.

### v0.21 — Migrate from Kafka Connect, part 1 (released 2026-10-26)

v0.21.0 shipped on 2026-10-26, followed by v0.21.1 (never built) and v0.21.2 (2026-10-27). It
delivered the certified connectors and the compatibility report. It did not deliver the full
`migrate` story as planned: rules exist for Debezium Postgres, the S3 sink and MirrorMaker 2 only,
there is no offset import, and Debezium-compatible Postgres output did not ship. Everything that
did not ship moved to a later release and is marked _moved from v0.21_ there; live-eval numbers are
under [Later](#later) and the design-partner call is under [How to contribute](#how-to-contribute).
**No migrated pipeline resumes from imported offsets yet; every migration re-snapshots until
v0.23.**

The v0.21 bar was a certified connector for every output `conduit migrate kafka-connect` emits,
and two green nightlies on the release branch.

#### Migrate

- [x] `conduit migrate kafka-connect` v1, first slice: reads Kafka Connect worker and connector
      configs and emits Conduit pipeline config plus a compatibility report. Never silently drops
      config it can't translate. Rules for Debezium Postgres, S3 sink and MirrorMaker 2
      (#3074, #3078, #3188, #3181, #3118). The remaining classes are in v0.23
- [x] **Postgres CDC, Debezium parity** (connector v0.15.0), certified (#3202)
- [x] Groundwork for Debezium-compatible Postgres output: the diff harness and real Debezium
      goldens (#3075) and `debezium.encode` (#3183). The output mode itself moved to v0.23
- [x] **MySQL CDC beta**, certified from the labs `mysql` connector (#3202)
- [x] **Elasticsearch** certified from labs (#3202). OpenSearch is not certified yet
- [x] **Kafka→Kafka**, first part: the connector is certified (#3202) and MirrorMaker 2 configs
      translate (#3118). Partition, header and timestamp preservation moved to v0.23
- [x] **S3 sink** format and partitioning parity with the Kafka Connect S3 sink, and the AWS
      default credential chain (`conduit-connector-s3`#1021, #1022; design #3083). `migrate` still
      blocks S3 sink migrations on `kc.output_shape_differs`
- [x] Migration harness: corpus, report contract and CI job (#3071, #3072)

#### Connector platform

- [x] SDK schema-extraction speedup (`conduit-connector-sdk`#391)
- [x] Acceptance suite v2, the basis for "Conduit Certified" (design #3036; the certifications in
      #3202 run against it)

#### Engine

- [x] arch-v2 grows into the single engine: staged design and ADR (#2971), destination-write
      batching and read-ahead (#3201, #3210). The gate evidence and the deprecation
      announcement are v0.23, the flip is v0.24, and the deletion of the v1 engine is v0.25
- [x] Groundwork: a simulated-connector test kit, `make bench-engine`, and a per-PR benchmark comment
- [x] The guarantees page and the life-of-a-record guide (#3194)

#### Formats and security

- [x] Protobuf decode for Confluent Schema Registry, PB-1 to PB-6 (#3176, #3179;
      [design](docs/design-documents/20260823-protobuf-schema-support.md))
- [x] Secrets passed as `${VAR}` are no longer stored in plaintext (#2988, #3180)

#### Languages

- [x] SDK parity: spec and conformance groundwork (#2948)

#### Catalog

- [x] Add missing `LICENSE` files
- [x] Labs connector CI runs on the default branch
- [x] Archive the empty labs `conduit-processor-textgen` stub
- [x] Retire the labs `redpanda` connector in favour of the `kafka` connector (its Redpanda profile
      is in the v0.23 Kafka→Kafka item)
- [x] Quality tiers (Certified / Verified / Adapter / Community) and a public parity scorecard
      seeded from the inventory (#3186)

#### Operations and contributors

- [x] docker-compose quickstart, and `deploy/` examples: docker-compose, systemd, ECS task
      definition, Nomad job spec (examples, not supported products) (#3056)
- [x] Coverage floor and benchmark-regression gates in CI — coverage ratchet (`.github/workflows/coverage.yml`) and
      the benchi regression gate (`.github/workflows/bench-engine.yml`: >10% throughput regression beyond the A/A
      floor fails the build). Both are live and blocking; see the Process-maturity table in `CLAUDE.md` for what is
      and is not yet a required context
- [x] An engine section in `CONTRIBUTING.md` (#3031)
- [x] Reliability follow-ups, done: `Source.Read` honouring its context (#2949, #2980) and bounded
      status writes on badger (#2964). The rest moved to v0.23

### v0.22 — Correct data on the default path

v0.22 ships on the monthly train with what is ready instead of waiting for the whole Kafka Connect
part 2 list (decided 2026-11-08; scope set 2026-11-10). It carries the data-integrity and
Avro-correctness work that the Debezium-shaped output and a migrated pipeline both depend on. The
rest of part 2 moved to v0.23 and is marked _moved from v0.22_ there. Performance work is arch-v2
only.

Status (2026-11-25 UTC): the scope above is complete on `main` and the release line is open.
`release/v0.22.x` was cut from `main` at `da0fd2d4`, once `GO-2026-6278` was cleared on `main`
(#3374, which is what turned `govulncheck` red there on 2026-11-24) and the v0.22 upgrade notes
landed (#3380). The 2026-11-21 freeze and 2026-11-23 cut passed without the branch being cut, so
the original 2026-11-25 tag date is gone; the dates are dropped rather than reset, because what is
left is a sequence and not a schedule. The tag follows two consecutive green release-branch
nightlies. Items that were not finished have already moved to v0.23 and are marked there.

- [x] _Moved from v0.21._ Adaptive source batching by default; design #3293, implemented in #3309
      (merged 2026-11-03, ships in v0.22). No throughput claim without a committed benchi run
- Engine correctness on `main` since v0.21.2: source acks are released in order and on stop, and
  destination writes are capped by size (#3294–#3301, #3307). These ship in v0.22
- [x] **Processor SDK v0.10.0** (#3352): the built-in processors re-encode schema-attached records
      with the carried schema; `sdk.schema.encode.*.strategy` is opt-in
- [x] `avro.encode` can register the record's own schema instead of one inferred from values
      (`schema.strategy: fromRecord`, #3340)
- [x] **Avro values survive the encode path**: decimals that do not fit their schema are refused,
      not rounded (`conduit-commons`#363), and record data stays out of schema and metadata error
      messages (`conduit-commons`#365, #366), shipped in `conduit-commons` v0.13.1 and bumped in
      #3375
- [x] **Postgres Avro schemas match the table**: nullable columns are `["null", T]`, and
      `json`/`jsonb` keep their exact text with Debezium's `io.debezium.data.Json` name
      (`conduit-connector-postgres` v0.21.0 and v0.21.1, built in; #3348, #3351)
- [x] **File destination survives a crash**: no torn last line after a kill, and acknowledged
      records survive an operating-system crash or a power loss (`conduit-connector-file` v0.13.0,
      built in; #3348)
- [x] arch-v2 owns destination batching: the pipeline's value, then the connector's declared
      default (design #3322; #3335, #3339)
- [x] `conduit migrate kafka-connect` translates a Debezium Postgres `table.include.list` exactly
      (#3353)
- [x] Go toolchain 1.26.11 (#3347)
- [x] **Kafka Connect SMT compatibility pack, processors only** (design #3342): the translator
      framework (B3, #3346), the Kafka Connect oracle (B11, #3349), typed values and an explicit
      `from` copy mode for `field.set` (#3343), `flatten` (#3344) and `field.hoist` (#3345). The
      `migrate` translators (B4/B5) moved to v0.23
- [x] **Debezium-compatible output mode for Postgres: groundwork only in v0.22.** The diff harness
      and goldens (#3075) and `debezium.encode` (#3183) are the groundwork; the mode itself ships
      in v0.23

### v0.23 — Drop-in

Moved from v0.22 (not in v0.22.0). The v0.23 scope is re-planned once v0.22 ships: an item that
will not make v0.23 moves on to v0.24 in the same way.

- [ ] _Moved from v0.22._ `conduit migrate kafka-connect` rules for Debezium MySQL, JDBC source and
      sink, and Elasticsearch and OpenSearch sink. Until they land the command reports these
      classes as unsupported and blocking. Debezium MySQL has landed: every key is classified, and a
      migration carries the blocking `kc.output_shape_differs` note until the MySQL Debezium output
      mode ships. JDBC source has landed for PostgreSQL and MySQL URLs (any other database is
      refused): every key is classified, and a migration carries the blocking
      `kc.output_shape_differs` note. The JDBC sink has landed (PostgreSQL and MySQL destinations):
      every key is classified, and four outcomes that would silently change stored rows
      (`delete.enabled` absent, false or true, `pk.mode` none or absent, and
      `insert.mode=upsert`, which carries the fail-closed interim for
      `conduit-connector-postgres#386`) are blocking notes that `--accept-gaps` alone does not
      accept; each needs `--accept-gap-code`. The Elasticsearch sink has landed (the Confluent class;
      the OpenSearch class stays unsupported): every key is classified, and two outcomes that would
      silently change stored documents (`write.method` insert or absent, and document ids that
      differ) are blocking notes that `--accept-gaps` alone does not accept; each needs
      `--accept-gap-code`. OpenSearch sink remains
- [ ] _Moved from v0.22._ **Kafka→Kafka through `migrate`**: preserve partition, headers and
      timestamp, and confirm the Redpanda profile. Per-partition ordering depends on the partition
      being kept
- [ ] _Moved from v0.22._ `conduit kc lint` — lint Kafka Connect configs, including KIP-1188
      override risks
- [ ] _Moved from v0.22._ `conduit kc diff` — diff connector-config versions and check schema
      compatibility against the registry. Both `kc` commands are useful without switching runtimes
- [ ] _Moved from v0.22._ **Debezium offset import for Postgres**, so a migrated Postgres pipeline
      resumes without a re-snapshot: the CLI surface and the fresh-slot strategy (design in
      `docs/design-documents/20261012-migrate-debezium-postgres-offset-import.md`; automated reset
      and rollback #3044)
- [ ] _Moved from v0.22._ Destination ack reader, bounded retries (#2997) and bounded stop
      (#2990), and stall reasons in `inspect`
- [ ] _Moved from v0.22._ Connector observability beyond the v0.21 counters: source lag, CDC slot
      lag, and runbooks
- [ ] _Moved from v0.22._ Reliability follow-ups: standalone WASM processor timeout and CPU-loop
      containment (#2998, #3001) and serialized config writes (#2992)
- [ ] _Moved from v0.22._ Consolidate embeddings on `ai.embed`: deprecate the built-in OpenAI and
      Cohere embedding processors (#2957; warned in v0.24, removed in v0.25), and fold
      `enhanced-generator` and the labs `textgen` test-data intent into the built-in `generator`
      connector (#2959)
- [ ] _Moved from v0.22._ `conduit generate`: processor-aware generation (#2937) and the
      intent-judge false positives (#2943)
- [ ] _Moved from v0.22._ Processor batch API and a `stateless` declaration for processors
      (design #3178, wiring #3184), ahead of the gate measurement below
- [ ] _Moved from v0.22._ Go 1.26 toolchain across the connector fleet, and the archived Avro
      library removed from every connector
      ([design](docs/design-documents/20260823-avro-codec-archived-decoder-advisories.md))
- [ ] _Moved from v0.22._ A connector scaffold (`conduit connector new`) that passes acceptance v2
- [ ] _Moved from v0.22._ One merged Python distribution with `conduit.connector` and
      `conduit.client` namespaces, published to PyPI as a pre-release early in the cycle. The
      v0.21 `--lang python` scaffold depends on it, so scaffolded Python projects do not install
      until it is published
- [ ] _Moved from v0.22._ Registry web UI deployed, with search, verified badges and download stats
      (built in v0.21)
- [ ] _Moved from v0.22._ Postgres offset import by reusing the Debezium replication slot, after the
      fresh-slot strategy
- [ ] _Moved from v0.22._ Offset import for the other `migrate` outputs (MySQL and the rest), from
      Debezium offsets and `connect-offsets`, so they resume without a re-snapshot as Postgres does
- [ ] _Moved from v0.22._ **Debezium-compatible output mode for Postgres**: register
      `debezium.encode` (#3183) as a built-in and let the Postgres and Kafka connectors carry its
      output, verified with the diff harness against real Debezium goldens (#3075). The v0.22
      groundwork is in; the MySQL mode below builds on this one
- [ ] _Moved from v0.22._ **`migrate` translators for the SMT pack (B4/B5)**: the `migrate`
      translators for the SMTs the oracle proves exact — Filter with predicates, RegexRouter,
      ReplaceField exclude/rename, ExtractField, HoistField, InsertField static/topic, ValueToKey
      and ExtractNewRecordState (Flatten is refused, see the drift check). `pkg/kcmigrate/smt` has
      the framework and the oracle. B4a (Filter, `TopicNameMatches`, `HasHeaderKey` on a sink chain,
      `RegexRouter` on Debezium Postgres, and the Java/RE2 regex gate) is built and waits on A-1 to
      A-4. B4b (`ReplaceField` exclude and rename, `ExtractNewRecordState` in its default mode and
      `ExtractField` of `after`, all on Debezium Postgres after the unwrap, with
      `replace.null.with.default=false`) is built and waits on the same prerequisites; each diffs
      clean in the offline replay of the committed goldens. B5 (`HoistField`, `InsertField` static
      field or topic, and `ValueToKey`, on Debezium Postgres after the unwrap; the `$Key` variants stay
      refused) is built the same way, and cannot merge before A-4: `InsertField` and `ValueToKey` can
      fail a record (a duplicate field, a delete), and under the default dead-letter queue that retries
      without end until the engine-fatal codes land. `RecordIsTombstone` stays refused
      (its handling after an unwrap has no diff yet), and `Flatten` is refused on every class. The
      other SMTs still fall through to the placeholder outcome.
      Each translator ships only if it passes the oracle. Prerequisite A-2 (drift check 2026-12-03, A5 and
      A11): a refused chain is blocking under `--accept-gaps` alone and needs
      `--accept-gap-code kc.smt_unsupported`; named acceptance now covers entries as well as notes. A-3: the SMT pass
      refuses every SMT on a class it has not verified (`kc.smt_class_unverified`, Debezium MySQL), a translated
      Debezium chain whose converter may write a default in place of NULL blocks (`kc.smt_converter_default`), and
      Debezium output mode refuses data-changing SMTs (`kc.smt_debezium_output`); each needs its own
      `--accept-gap-code`. A-4 (A4 of the drift check): a record a migrated chain fails halts the pipeline under the
      default DLQ instead of replaying in `Recovering`: `flatten.key_collision`, `flatten.not_structured`,
      `field.set.from_missing`, `field.set.side_not_structured` and the new `smt.record_rejected` (the `error`
      processor's new `code` setting, set by `migrate`) join the engine-fatal list, each with a written argument; the
      translators that can fail a record do not merge before it
- [ ] _Moved from v0.22._ **Rest of the Kafka Connect SMT pack**: Cast, TimestampConverter,
      TimezoneConverter, ExtractChangedRecordState, EventRouter, PartitionRouting,
      DropHeaders/InsertHeader/HeaderFrom, ReplaceField include, and the schema-carrying sides
      (type-preserving schema derivation). Until then `migrate` reports these as blocking
- [ ] _Moved from v0.22._ **Debezium-compatible output mode for MySQL**, using the Postgres diff
      harness from v0.21 (#3075) against real Debezium on the same database. The Connect model and
      JsonConverter port it builds on are `debezium.encode` (#3183), not the superseded PR #3076;
      #3384 tracks the two gaps left in it
- [ ] **Announce and warn: the classic (v1) engine is deprecated.** Decided by DeVaris on #3499:
      announce in v0.23, flip the default in v0.24, delete v1 in v0.25, remove the
      `--preview.pipeline-arch-v2` flag in v0.26 (plan:
      [20261203-archv2-default-flip-plan](docs/design-documents/20261203-archv2-default-flip-plan.md)).
      This release ships the announcement in the release notes, a coded startup warning whenever
      the classic engine runs (defaulted or selected), and the docs and `llms.txt` update. The flip
      and the deletion moved to v0.24 and v0.25. The throughput criterion of the
      [graduation gate](docs/architecture-decision-records/20261006-archv2-graduation-gate.md) is
      **met**: on a dedicated `c7i.metal-24xl` with CPU steal at zero, arch-v2's median is +97.4%
      at 1x1 against an A/A floor of 2.2% and +42.6% at 2x2 against 1.6%, with four A/A control
      sessions reproducing both arms to within a percent
      (`benchi/archv2-gate/results/20261127-metal-c7i24xl/`). The parity work the flip needs
      lands here where it can: the N-source DLQ gaps #3500 and #3501, the DLQ `sdk.batch.*`
      refusal, processor `workers`, #3235, and the cross-engine resume test
- [ ] **arch-v2 gate evidence, the rest of it**: the cross-engine harness landed in #2956 and the
      gate run is done (above). The
      superlinear fan-out cost the ADR's decision 2 blocks on is fixed: `BenchmarkEngineFanOut`
      per-record cost is now sub-proportional to destination count (1.0x / 2.04x / 2.59x at 1, 2
      and 4 destinations, against 1.0x / 5.2x / 8.9x in the ADR), so a 2x2 session measures the
      engine rather than the clone defect. What remains: a scheduled cross-engine run, so a
      regression is caught between releases
      instead of at the next flip attempt; migration-shaped benchmarks beside the 1x1 and 2x2
      shapes, so the Kafka Connect and Debezium parity work is measured on the pipelines people
      actually migrate; and confirm-or-kill for the stop-and-wait diagnosis behind #2978,
      including a sign-off on `docs/design-documents/20261009-staged-batch-engine.md`, which still
      asks for one. The #2978 staged batch engine and #3184 ProcessBatch are the performance
      substrate and land here.
- [ ] _Moved from v0.22._ **Protocol v2 deprecation:** warn on protocol v2 negotiation, announced in
      the v0.21 notes; protocol v2 is removed no earlier than v0.24
- [ ] _Moved from v0.22._ NATS JetStream source and destination (certified from labs
      `nats-jetstream`)
- [ ] _Moved from v0.22._ **Catalog:** Bento/Redpanda Connect adapter (preview) — a new build with
      ack propagation and resumable positions; the 2022 prototype acknowledges before the write is
      durable and is a reference only. Hosts inputs and outputs, not Bloblang
- [ ] _Moved from v0.22._ Apache Iceberg destination beta — a new Go-native build (the labs Java
      connector is a behavior reference only): upserts, compaction-friendly writes, REST/Glue/Nessie
      catalogs — operational database to lakehouse in real time, no Kafka required
- [ ] _Moved from v0.22._ Secrets: Vault, AWS and GCP KMS, Kubernetes secrets (PR #3128 secretref is
      the first slice)
- [ ] _Moved from v0.22._ Source-side dead-letter queue
- [ ] _Moved from v0.22._ JSON Schema support in the Schema Registry integration
- [ ] _Moved from v0.22._ **Catalog:** GCS and Azure Blob with Parquet, as object-storage family
      members alongside S3

- [ ] Kafka Connect REST API compatibility: `/connectors` create, config, status, pause, resume,
      restart — so Strimzi `KafkaConnector` resources, Kafka Connect Terraform providers and Kafka
      UI keep working
- [ ] Design doc: active/passive HA on Kubernetes, approved so the v0.24 build starts from it.
      Clustering stays in the scheduling layer, not the engine
- [ ] Design doc: Kafka Connect connector JAR host, approved so the v0.24 build starts from it.
      Depends on the protocol versioning discussion and on moving the Kafka Connect wrapper to
      protocol v3 (#3512)
- [ ] **Catalog:** certify Snowflake, ClickHouse and Redis from labs; the `mysql-snowflake` and
      `kafka-clickhouse` templates ship with their certified paths
- [ ] **Catalog:** BigQuery destination (new build) with the warehouse family
- [ ] **Catalog:** DuckDB / MotherDuck destination with the warehouse family: upsert and delete by
      source key, schema evolution. Ships as a standalone gRPC connector so the DuckDB CGO driver
      never enters the engine binary. A Postgres CDC → DuckDB/MotherDuck template is part of its
      definition of done. (The v0.23 Parquet object-storage and Iceberg outputs are already
      directly queryable by DuckDB.)
- [ ] **Catalog:** Bento/Redpanda Connect adapter GA
- [ ] _Moved from v0.21._ **Catalog:** list every labs connector that passes the acceptance suite
      in the registry as Community tier with license metadata (from the nine listed today to
      roughly 30)
- [ ] MySQL CDC GA
- [ ] Rust SDK (preview): gRPC connectors and WASM processors on the existing processor ABI, with
      `conduit connector new --lang rust`
- [ ] ADR: WASM connector/component host choice (supersedes ADR 20260722 in part).
      WIT/component-model processors depend on it
- [ ] TypeScript embedded client
- [ ] _Moved from v0.21._ Python connector SDK GA, with `conduit connector new --lang python`
      (scaffold: #3182), on the merged distribution above
- [ ] _Moved from v0.21._ Python embedded client GA
- [ ] Kafka Queues (share groups) source mode
- [ ] OpenLineage events
- [ ] Published, reproducible [benchi](https://github.com/ConduitIO/benchi) results vs Kafka Connect
- [ ] Profiling as a CI gate
- [ ] **Catalog:** HTTP/webhooks on the HTTP family core — a rebuilt source whose response waits for
      the ack, plus a destination
- [ ] Open connector-protocol spec and acceptance suite (v2, from v0.21) published as a
      certification ("Conduit Certified")

### v0.24 — Production at scale

- [ ] Kubernetes operator (Apache-2.0): `Pipeline` CRD, import of Strimzi resources, bin-packing of
      pipelines across pods, health-based rescheduling, lag-based autoscaling
- [ ] MongoDB CDC (certified from labs `mongo`) and SQL Server CDC (the trigger-based labs
      connector certified as an interim; log-based capture later)
- [ ] **Catalog:** certify Kinesis, SQS and Google Pub/Sub from labs; MQTT (new build) with the
      messaging family
- [ ] **Catalog:** certify Salesforce, Stripe and HubSpot from labs (three of five native SaaS
      targets)
- [ ] Apache Iceberg destination GA, with the `postgres-iceberg` template
- [ ] Checkpoint-aware rolling upgrades in the operator (drain → checkpoint → reschedule)
- [ ] Engine-wide schema contracts and drift policy — halt, DLQ or evolve on drift, generalizing
      the Postgres connector's policy, surfaced in the UI
- [ ] **Catalog:** SNS with the messaging family
- [ ] OpenTelemetry traces
- [ ] Exactly-once Kafka destination (transactional), and documented delivery semantics for every
      source/destination pair
- [ ] Community publishing to the registry (GitHub Action + signing) and private registries
- [ ] **Partition-claims protocol** shipped in the connector protocol
- [ ] **Protocol v2 removed**, no earlier than this release (announce v0.21 → warn v0.23 → remove
      v0.24). **Blocked on** moving the Python connector SDK and the Kafka Connect wrapper to
      protocol v3 (#3512). Neither has a v3 release: the Python SDK (`v0.1.0.dev1` and `main`) offers
      only protocol 2, and the wrapper (`v0.4.3`) speaks protocol v1. Removing v2 in v0.24 would break
      every Python connector, and removing v1 would break the Kafka Connect migration path, until they
      move. Also still on v2 or older: pgvector `v0.1.1`, the connector template, and the nine
      community connectors in the registry index. Protocol v1 was first announced with the v0.23
      warning, so it is removed no earlier than v0.25. Whether to hold v0.24 for these is DeVaris's
      decision.
- [ ] **Replay and backfill as first-class verbs**: `conduit pipeline replay --from <position>`,
      snapshot re-runs, offset inspection and reset in CLI and UI
- [ ] `conduit connector generate --from-openapi <spec>` — connector scaffolding from API specs
- [ ] gRPC out-of-process processor runtime and the Python processor SDK; the WASM-based
      `conduit-processor-sdk-python` is archived
- [ ] Processor protocol spec (protobuf + WIT) published beside the connector protocol spec
- [ ] SDK conformance suite and public parity matrix
- [ ] **Catalog:** the built-in OpenAI and Cohere embedding processors warn on use (deprecated
      v0.23, removed no earlier than v0.25); use `ai.embed`
- [ ] Not before this release: Qdrant destination (a new build; the repository is empty)
- [ ] _Moved from v0.23._ **Default engine flip**: arch-v2 becomes the default, with a hidden
      classic fallback for one release; `--preview.pipeline-arch-v2` is accepted, ignored and
      warns. Needs the rest of the
      [graduation gate](docs/architecture-decision-records/20261006-archv2-graduation-gate.md)
      (recovery parity with v1, the chaos bar, Tier 1 sign-off, the remaining criteria of
      [20260704](docs/architecture-decision-records/20260704-pipeline-architecture-v2.md)) and the
      ADR that settles the bar (plan step 0). **This is also the precondition for every comparison
      against Kafka Connect**: until it ships the default engine is v1, which runs at roughly half
      arch-v2's 1x1 rate, so any "Conduit at shipped defaults" claim measured before the flip
      measures v1 and would have to be withdrawn
- [ ] _Moved from v0.23._ Helm chart: Deployment/StatefulSet, pipeline configs via ConfigMap or
      git-sync, ServiceMonitor — static pipeline-to-instance assignment before the operator exists.
      Once it passes its tests, the chart can publish its own versioned releases independently of
      the Conduit release train
- [ ] _Moved from v0.23._ **Active/passive HA on Kubernetes**: lease, failover, resume from
      checkpoint, chaos-tested
- [ ] _Moved from v0.23._ Kafka Connect connector JAR host (preview): an opt-in JVM sidecar over the
      plugin protocol, never inside the engine, built on the existing Kafka Connect wrapper.
      Meanwhile it is the path to Debezium-grade CDC for SQL Server, Oracle, Db2 and HANA, whose
      current connectors are trigger-based
- [ ] _Moved from v0.23._ OpenTelemetry metrics and prebuilt Grafana dashboards, with metrics
      covering what Kafka Connect operators alert on: lag, task and pipeline status, error rate

### v0.25 — State foundations

- [ ] State layer per
      [ADR 20261008](docs/architecture-decision-records/20261008-state-layer-scope-windows-and-bounded-lateness.md):
      embedded KV, partition-scoped, every state write atomic with the pipeline checkpoint
- [ ] Processor state API (get/put/TTL/timers) in Go, Python, TypeScript and Rust at once, on both
      processor runtimes
- [ ] Deduplication with TTL
- [ ] Stream-table joins: lookup/enrichment tables kept current from CDC or a topic
- [ ] Kill-mid-write chaos tests for every state feature
- [ ] Clear documentation of what the state layer is and isn't
- [ ] _Moved from v0.23._ **v1 engine deletion**: `pkg/lifecycle`, the classic fallback and their
      tests are deleted, two minors after the v0.23 announcement
- [ ] Arrow columnar record spike, gated on the cross-engine benchmark harness
- [ ] Java and C# embedded clients (generated gRPC bindings)
- [ ] Kafka consumer-group parallelism right after partition claims ship (full scheduler-driven
      parallelism is v0.30+)
- [ ] Terraform provider for the Conduit API (pipelines, connectors, processors as resources);
      until then, Connect REST API compatibility (v0.23) keeps existing Kafka Connect Terraform
      providers working
- [ ] **Catalog:** Shopify and GitHub connectors (new builds) on the HTTP/SaaS family core
- [ ] **Catalog:** log-based SQL Server CDC begins (v0.25 or later)
- [ ] Java SDK begins, informed by the labs Java SDK proof of concept: gRPC connectors and gRPC
      processors, including the state API (completes in v0.26)
- [ ] TypeScript connectors over gRPC, with `conduit connector new --lang ts` (full tier — pulled
      forward from v0.26 so full-tier TS and enterprise-tier Java land in the same release)
- [ ] TypeScript processor SDK, with the processor state API (full tier)
- [ ] Rust embedded client over the gRPC control API (full tier; the TypeScript client ships in
      v0.23)
- [ ] **Catalog:** built-in OpenAI and Cohere embedding processors removed (deprecated v0.23,
      warned v0.24); use `ai.embed`

### v0.26 — Curate

- [ ] Keyed upsert and entity merge across sources
- [ ] Data-quality checks with quarantine to the DLQ
- [ ] PII redaction GA
- [ ] Schema harmonization across sources
- [ ] Curated Iceberg output with OpenLineage
- [ ] **Catalog:** Databricks/Delta Lake
- [ ] Templates such as "unify customers from Postgres, Salesforce and events"
- [ ] Pipelines-as-code builders in Python and TypeScript
- [ ] One-call local mode for non-Go embedded clients
- [ ] `--preview.pipeline-arch-v2` removed, with its CLI and MCP mirrors (ignored and warning since
      the v0.24 flip)
- [ ] Java SDK complete (connectors, processors, state API), with `conduit connector new --lang java`

### v0.27 — Windows and aggregations

- [ ] Tumbling, sliding and session windows, built crash-safe on the state API (the existing
      `aggregate` prototype is a reference only)
- [ ] Processing time first; event time with **bounded lateness only** — late records go to the
      DLQ or a late-data output per policy, never silently dropped
- [ ] Aggregates: count, sum, min, max, avg, distinct (HLL), top-K, last
- [ ] Emit on window close
- [ ] Published benchmark vs Kafka Streams for equivalent jobs
- [ ] C# SDK (gRPC connectors and processors, state API), scoped with early adopters

### v0.28 — AI on streams

- [ ] `ai.extract`, `ai.classify`, `ai.summarize` with schema-bound structured output, batching,
      rate limits and model routing
- [ ] One provider-pluggable text-generation processor in place of today's per-provider ones
- [ ] **Catalog:** certify Pinecone from labs; build a Turbopuffer destination
- [ ] Cost controls: token budgets, sampling
- [ ] LLM results cached by input hash, so replay is deterministic and cheap
- [ ] Windowed summarization
- [ ] Agent triggers (MCP, webhook, A2A) with human-in-the-loop routing
- [ ] **Read-only state lookups by key over the API and MCP** — agents read live context; no SQL,
      no scans

### v0.29 — Keep models fresh

- [ ] Embedding-model migration in one command: replay → dual-write a versioned index → verify →
      cut over
- [ ] Online feature-store destinations
- [ ] Versioned training and evaluation-set snapshots on Iceberg, with lineage
- [ ] Drift monitors: windowed aggregates over model inputs and outputs, with alerts

### v0.30+ — Scale and partners

- [ ] Keyed state across instances via partition claims
- [ ] Hot-pipeline parallelism: the scheduler assigns partition claims so one pipeline runs across
      several instances
- [ ] Reference architectures with RisingWave, Materialize and ClickHouse for stream-stream joins,
      large-state joins and complex event time — first-class ingest and egress for each
- [ ] Fleet console (open source core): registers many Conduit instances; fleet-wide visibility,
      health and versions; GitOps-native (the console reads state, pipeline config stays in git);
      shares a scheduling brain with the operator; rolling upgrades across a fleet

---

## Later

Kept on the list, not scheduled in a release yet:

- Public GitHub Project board
- CNCF Sandbox application
- Monthly community call on a public calendar
- `shopify-warehouse` template; community-contributed templates with the same publishing flow as
  connectors
- WASM connectors and WIT/component-model adoption beyond what the v0.23 host-choice ADR decides
  (deferred by [ADR 20260722](docs/architecture-decision-records/20260722-wasm-component-model-deferred.md))
- WASM support for Java and C# processors and connectors, once their component-model toolchains
  are production-grade (re-evaluated yearly)
- Official SDKs beyond the six official languages — community tier via the conformance kit; promoted
  only on demand
- Log-based CDC for Oracle, Db2 and HANA — they stay on the Debezium engine through the JAR host
  until there is demand
- Evaluate a DuckDB source and DuckLake support, on demand
- Production reference architectures beyond the streaming SQL partners
- Live-eval numbers from a weekly eval, reported as medians with the model and run ID (in-sample
  numbers are not a claim). Scheduled once the weekly eval runs in public

## Documentation (parallel track)

- [ ] Getting-started rewrite around the 5-minute path; per-broker quickstarts (Kafka, NATS,
      Redpanda, Hazelcast, none)
- [ ] "Migrating from Kafka Connect": concept mapping (worker→instance, task→pipeline,
      SMT→processor, converter→schema), per-connector guides for the top 10 Kafka Connect
      connectors — growing with `migrate` from v0.21
- [ ] "AI data pipelines with Conduit": RAG sync, embedding pipelines, vector store patterns, and
      Conduit as the data layer for AI applications
- [ ] Connector development tutorial per official language (Go, Python, TypeScript, Rust, Java, C#)
- [ ] Processor cookbook: 30+ copy-paste recipes
- [ ] Embedding guide per language, stating plainly that only Go embeds in-process
- [ ] Honest comparison pages: vs Kafka Connect, vs Redpanda Connect / Bento, vs Flink (when you
      need it, when you don't), vs batch ELT tools
- [ ] Architecture deep-dive: ordering guarantees, end-to-end ack propagation, delivery
      semantics, state and checkpointing model
- [x] `llms.txt` and LLM-optimized doc formats maintained alongside human docs

## UI note

Conduit's historical UI was Ember-based and later de-emphasized. The built-in UI was rebuilt from
scratch and ships embedded in the engine (v0.18): it observes and operates pipelines on the same API
the CLI and MCP server use, and config-as-code stays the source of truth. We keep the built-in UI
minimal. Later UI surfaces: replay and offset management alongside the v0.24 replay verbs,
schema-drift visibility (v0.24), the registry web UI (v0.23), and the fleet console (v0.30+).
Deeper org-scale console features are the commercial product.

---

## Open source vs. enterprise (the bright line, stated publicly)

We're an open-core project and we'd rather tell you where the line is than let you guess.

**Apache-2.0, forever — everything a team needs to run Conduit in production at any scale:**
engine · all connectors and processors · all SDKs · registry and templates · CLI · built-in UI ·
Helm chart · **Kubernetes operator** (scheduling, rescheduling, autoscaling, checkpoint-aware
rolling upgrades) · fleet console core

**Commercial (separate product, separate repo) — what an _organization_ needs to govern Conduit
at fleet scale:** multi-cluster/multi-region federation · SSO/SAML/SCIM, RBAC, audit logs · data
lineage, PII policy packs, org-level schema-contract enforcement, compliance reporting ·
cross-fleet upgrade orchestration, SLA alerting, cost/throughput analytics · support and SLAs ·
air-gapped and FIPS-hardened distributions

Where the two meet: open source Conduit emits lineage events (OpenLineage) and performs per-pipeline
PII redaction; the commercial offering is the org-level lineage graph and centrally governed policy
packs.

**The one-way ratchet:** nothing shipped as open source will ever be moved behind a paywall.
Commercial features may become open source over time; the reverse never happens.

---

## How to contribute

- Check the [GitHub Project board](https://github.com/orgs/ConduitIO/projects) for issues labeled
  `good first issue` and `help wanted`
- Build a connector — the scaffolding makes it a weekend project, and the registry gets it
  distributed
- Contribute a pipeline template — the gallery is community-driven
- Join the conversation in [GitHub Discussions](https://github.com/ConduitIO/conduit/discussions)
- Migrating off Kafka Connect? We are looking for three teams to work with us as design partners —
  open a [discussion](https://github.com/ConduitIO/conduit/discussions)
- Everything here is open for discussion; open an issue against this roadmap

**North-star metrics we hold ourselves to:** time-to-first-pipeline < 5 minutes ·
time-to-first-custom-connector < 30 minutes · an AI agent can go from zero to a running pipeline
using only the MCP server and llms.txt · monthly release cadence · zero untriaged issues older
than 14 days.
