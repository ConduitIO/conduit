# Bento / Redpanda Connect adapter: preview and GA

## Summary

**Status: Proposed (2026-12-03).** Design only. No code until DeVaris decides the items in _Open decisions_.

Roadmap items (v0.23): "Catalog: Bento/Redpanda Connect adapter (preview) — a new build with ack propagation and
resumable positions; the 2022 prototype acknowledges before the write is durable and is a reference only. Hosts inputs
and outputs, not Bloblang" and "Catalog: Bento/Redpanda Connect adapter GA".

The adapter is one standalone connector, `conduit-connector-bento`, that embeds the Bento Go library and runs one
Bento **input** as a Conduit source, or one Bento **output** as a Conduit destination. It is a bridge, so the registry
tier is `adapter`. Three rules carry the design:

1. **Default-deny admission.** An input or output runs only if it has an entry in an admission manifest that states its
   delivery class and the settings that make that class true. Everything else is refused at `Open` with a coded error.
2. **Ack is Conduit's.** A Bento `AckFunc` is called with `nil` only after Conduit delivers the record's `Ack`
   (invariant 1). Nothing else, including a timer, a full buffer or a shutdown, ever calls it with `nil`.
3. **No Bloblang.** Static configuration only. Interpolated fields, Bloblang fields, processors and batch `check`
   expressions are rejected from the component's own field schema.

Recommendation on the host library: **Bento** (`github.com/warpstreamlabs/bento`, MIT). Reasons are in _Licensing_.
Phase 1 (preview) ships the mechanism and a starter set. Phase 2 (GA) widens the set, adds the gates GA needs and
settles the at-most-once question. _What GA means_ is defined below.

## Problem

Conduit's connector catalog is small (inventory: 6 connectors in the registry index, 78 repositories of uneven quality).
Bento and Redpanda Connect carry a long tail of inputs and outputs. The roadmap's "Adapter" tier promises that users can
reach them. The only prior attempt, `conduitio-labs/conduit-connector-benthos` (2022), is unsafe:

- `source.go:154-158` (`Source.Write`, the Benthos output that feeds the source): `s.messages <- message; return nil`.
  Benthos treats a nil return from an output as "delivered" and acks its upstream. The record has only been handed to a
  channel. Conduit has not seen it, let alone written it.
- `source.go:126` builds the position as `sdk.Position(uuid.NewString())`: random, not resumable.
- `source.go:133-135` `Ack` logs and returns nil. Nothing is propagated.
- The destination (`destination.go:148-172`) counts acks in a shared `inFlight` field without a lock around `Write`,
  and runs on the 2022 SDK (`go.mod`: SDK `v0.2.1-0.20220908…`, Benthos v4.6.0).

(Cited at `conduitio-labs/conduit-connector-benthos@dfde7b7`, last commit 2022-09-16.) A user who ran this lost records
on any crash after the channel send, and could not tell.

## Constraints

- CLAUDE.md invariants 1 to 3: no early ack; positions crash-safe; at-least-once is the floor, and any path that can
  drop a record is a data-loss bug. October rule: "a documented limitation is never a resolution"; fail closed at
  decision points; an external-state catalogue is required for a connector design.
- "Never introduce a privileged integration for one broker vendor." The adapter is vendor-neutral, but the starter set
  must not be a Redpanda-only or Kafka-only set.
- "Never introduce a bespoke transformation DSL." Bloblang is out. The adapter must not grow a Bloblang subset either.
- "Never mark a connector supported without acceptance tests passing in CI." Applies to the adapter and, through the
  manifest, to every hosted component it lists.
- "Never move anything shipped as open source behind a paywall." Code under the Redpanda Community License (RCL) must
  not end up in the Conduit distribution.
- Inventory before building: a hosted component is worth listing only where Conduit has no native connector of equal
  quality (Kafka, S3, Postgres, MySQL, Mongo, NATS JetStream, Redis, SQS, Kinesis, Pub/Sub exist or are on the roadmap).
- The Conduit source contract has no nack. `Source.Ack(ctx, position)` is the only signal, and records that are never
  acked are replayed only because the source system replays them (`conduit-connector-sdk@b1f581a`, `source.go:104-110`).
  Positions are returned to `Open` as "the last record successfully processed" (`source.go:62-68`).

## Verified premises

All read from source on 2026-12-03. Commits: Bento `8dc2941`, Redpanda Connect `37f47c6`, Redpanda's `benthos` library
`d47babf`, Conduit SDK `b1f581a`. No server was run (Docker was unavailable), so everything about runtime behavior of a
specific broker is marked UNVERIFIED.

| # | Premise | Evidence |
| --- | --- | --- |
| P1 | Bento's `AckFunc` is `func(ctx, err error) error`: nil acks, non-nil nacks. It is "called for every message at least once, but there are no guarantees as to when". `ReadBatch` returns one `AckFunc` per batch. | `warpstreamlabs/bento` `public/service/input.go:15-24, 46-55, 86-96` (same text in `redpanda-data/benthos` `public/service/input.go`) |
| P2 | `AutoRetryNacks` is an **in-process** wrapper: a nack is retried by re-delivering the same message to the pipeline. It adds no durability. It is a config toggle on many inputs, default on. | `public/service/input_auto_retry.go:31`; `input_kafka_franz.go:97`, `input_list.go:30` (redis), `input_pubsub.go:37` (redis) |
| P3 | `kafka_franz` commits offsets only for acked records, through a checkpoint tracker, every `commit_period` (5s default) and on shutdown. | `internal/impl/kafka/input_kafka_franz.go:98-101, 892-895` |
| P4 | `kafka_franz` `start_from_oldest` defaults true and "is applied when creating a new consumer group or the saved offset no longer exists": an expired offset resets silently. | `input_kafka_franz.go:102-105` |
| P5 | `redis_list` pops with BLPOP (destructive); `redis_pubsub` has no persistence. A crash after the read loses the message regardless of acks. | `internal/impl/redis/input_list.go:24`, `input_pubsub.go` (spec: Redis pub/sub) |
| P6 | `nats_jetstream` uses `ManualAck` and calls `m.Ack()` / `m.Nak()` from the ack function. `amqp_0_9` nacks with requeue by default. `aws_sqs` deletes the message on ack (`delete_message` default true). `gcp_pubsub` calls `Ack()`/`Nack()` from the ack function. `redis_streams` calls `XAck` on a consumer group. | `nats/input_jetstream.go:255, 384-386`; `amqp09/input.go:100, 458-462`; `aws/input_sqs.go:105-108`; `gcp/input_pubsub.go:306-308`; `redis/input_streams.go:241, 315` |
| P7 | `cockroachdb_changefeed` resumes from a cursor stored in a Bento **cache resource**, and replays the full table on each run unless one is configured. `aws_kinesis` checkpoints into DynamoDB. Resume state lives in a store Bento owns, outside any Conduit checkpoint. | `cockroachdb/input_changefeed.go:34, 43-47`; `aws/input_kinesis_checkpointer.go:50-70` |
| P8 | `file` can delete the file on finish; `file_tail` has `start_position` start or end and no stored offset. | `io/input_file.go:18, 156-157`; `io/input_file_tail.go:23, 58` |
| P9 | A `BatchOutput.WriteBatch` may return a `BatchError` naming which messages failed; if none is named all are assumed failed. `Output.Write` blocks until sent or failed; parallel calls are bounded by `max_in_flight`. | `public/service/output.go:17-60`; `public/service/errors.go:66-97` (redpanda `benthos`) |
| P10 | A batch policy is `count`, `byte_size`, `period`, and also `check` (a Bloblang query) and `processors`. | `public/service/config_batch_policy.go:17-27, 131-150` |
| P11 | Component field schemas are introspectable: `FieldSpec` has `Interpolated` and `Bloblang` flags; `Environment.WalkInputs/WalkOutputs` expose each component's `ConfigView`. | `internal/docs/field.go` (Bento `:111,:114`; redpanda `benthos` `:119,:122`); `public/service/environment.go:282` (Bento), `:315, :423` (redpanda) |
| P12 | Redpanda's `benthos` library has `Environment.WithInputs/WithOutputs(names...)` to build an allow-listed environment. **Bento's public `service` package has no such method** (grep for `WithInputs` and `Without` in `public/service/*.go` finds only `WalkInputs`). | `redpanda-data/benthos` `public/service/environment.go:83, 93, 756, 766`; Bento: grep, no hits |
| P13 | Bento: `LICENSE` is MIT ("Copyright (c) 2024-present Bento contributors"; GitHub reports `NOASSERTION` because of the file's form). `redpanda-data/benthos` is MIT. Redpanda Connect is **two licenses in one tree**: Apache-2.0 for most, RCL for "enterprise features". | `warpstreamlabs/bento/LICENSE`; `redpanda-data/connect/licenses/README.md` |
| P14 | In Redpanda Connect, 766 `.go` files carry the header "Licensed as a Redpanda Enterprise file under the Redpanda Community License". 20 literal-name inputs and 12 outputs are RCL, among them `postgres_cdc`, `mysql_cdc`, `mongodb_cdc`, `oracledb_cdc`, `microsoft_sql_server_cdc`, `snowflake_streaming`, `iceberg`, `gcp_bigquery_write_api`, `salesforce`. Bento has none. | script over `internal/impl` (registration by literal name, so a lower bound); counts: Bento 67 inputs, 77 outputs; Redpanda Connect 46 open + 20 RCL inputs, 59 open + 12 RCL outputs |
| P15 | The Redpanda Connect "free" bundle (`public/components/community`) is **not source-pure**: following its imports reaches 79 non-test RCL-headered files (`internal/impl/mysql`, `postgresql/pglogicalstream`, `aws/dynamodb`, `otlp`, `gateway`, `internal/license`, ...). The enterprise inputs register, then refuse to run without a license. `shared_service.go:39-42` says so: "the community bundle can import enterprise components". | script over the import graph; `internal/license/shared_service.go:38-54`; `internal/impl/mysql/input_mysql_stream.go:229` |
| P16 | RCL section 2(d): enterprise use must not be "a Streaming or Queuing Service", and redistribution carries conditions (license copy, modified-file notices). | `redpanda-data/connect/licenses/rcl.md:105-122, 177-190` |
| P17 | Activity on 2026-12-03: Bento v1.23.0 (2026-11-16), v1.22.0 (2026-10-09), 29 distinct authors in the last 100 commits; Redpanda Connect v4.120.0 (2026-11-27). Bento's `go.mod` says `go 1.27.4`. | GitHub API |
| P18 | Bento's `http_server` input returns HTTP 408 on its `timeout` after it has already handed the message to the pipeline (`h.transactions <-` at `:617`, timeout while waiting for the result at `:641`). The message continues in flight. It also creates `&http.Server{Addr: ...}` with no read timeouts (`:402`) and has no HMAC code. | `internal/impl/io/input_http_server.go:402, 617-644` |

UNVERIFIED (not run): redelivery and ack behavior of each hosted component against a real broker; what Bento's
`Close` does with outstanding acks for each input (P3 shows `kafka_franz` waits on its shutdown signal; others not
read); whether an AckFunc that is never called blocks `Close` in any input; whether the Go version Bento's `go.mod`
requires (1.27.4) is available to the Conduit toolchain (Conduit is on Go 1.26.11).

## Licensing: which library to host

| | Bento | Redpanda Connect (via `redpanda-data/benthos` + `connect` modules) |
| --- | --- | --- |
| Core library | MIT | MIT |
| Components | MIT, none restricted (P13, P14) | Apache-2.0 plus RCL, mixed inside the same packages (P15) |
| Allow-list API | none; admission checked by the adapter before build (P12) | `Environment.WithInputs` (P12) |
| CDC inputs (postgres, mysql, mongo) | absent | present but RCL and licence-gated; Conduit has native connectors for these |
| Maintenance | WarpStream Labs, active (P17) | Redpanda Data, very active (P17) |
| Distribution risk | none | importing the community bundle statically links RCL code into our binary |

**Recommendation: host Bento.** Linking any RCL-headered file into a Conduit artifact puts source under a license with
a use restriction (P16) in a project whose rule is that nothing open ever goes behind a restriction. The "free" bundle
does not avoid that (P15). Importing individual Apache-only Redpanda packages is possible but needs a per-package
license audit on every bump, for components whose value is mostly overlap with Bento's. Bento's cost is the missing
allow-list API, which the adapter can do itself (it parses the YAML before building the stream and checks the type
name against the manifest, and then builds with only that component in the config).

The host API the adapter touches is two interfaces (`service.Input`/`BatchInput`, `service.Output`/`BatchOutput`) whose
signatures are identical in both libraries (P1, P9). The adapter keeps its hosting code behind a small internal
interface so a Redpanda-library build is a later, separate decision (see _Alternatives_). A CI check fails the build
if any dependency file carries the RCL header (PR 5 below).

## Design

### 1. Shape

- Standalone go-plugin connector, protocol v3. Bento's dependency tree stays out of the engine binary.
- Source parameters: `input.type` (manifest key), `input.config` (the component's own YAML object, static only),
  `maxPending` (default 1024, bounds records read but not yet acked), `shutdownGrace` (default 30s).
- Destination parameters: `output.type`, `output.config`, plus `batch.count`, `batch.byteSize`, `batch.period`. Bento's
  own `batching` field is rejected: Conduit's destination batching (`sdk.batch.*`) is the single batching layer.
- One component per connector instance. No `broker`, `switch`, `fallback`, `batched`, `resource`, `read_until`,
  `sequence`, `inproc`, `dynamic` wrappers: they hide which child owns an ack.

### 2. Admission manifest (default-deny)

`manifest/inputs.yaml` and `outputs.yaml` in the repository, embedded in the binary and published in the connector
README. One entry per component:

```yaml
kafka_franz:               # illustrative shape, not a proposal to host it (Conduit has a native kafka connector)
  class: A                 # A | B | C, see below
  identity: [seed_brokers, topics, consumer_group]
  require: { consumer_group: non-empty }
  forbid:  { auto_replay_nacks: false }
  conformance: tests/inputs/kafka_franz   # a real-system test; entry is invalid without it
```

Delivery classes for inputs:

| Class | Meaning | Examples (from P3 to P8) | Admission |
| --- | --- | --- | --- |
| **A** | The upstream owns delivery state and moves it on ack; an unacked record is redelivered after restart. | `nats_jetstream` (durable), `aws_sqs` (delete on ack), `gcp_pubsub`, `amqp_0_9`/`amqp_1`, `redis_streams` (consumer group), `azure_service_bus_queue`, `azure_queue_storage`, `kafka_franz` (consumer group) | Admitted at-least-once, only with the manifest's `require` settings. |
| **B** | Bento (or a file) owns resume state that Conduit's checkpoint cannot cover atomically. | `cockroachdb_changefeed` with a `cursor_cache`, `aws_kinesis` (DynamoDB checkpoint), `gcp_spanner_cdc` | **Refused in preview.** The state is not committed with the Conduit checkpoint (invariant 5). Reconsidered in GA only with a design per component. |
| **C** | The act of reading consumes or forgets the record; no replay. | `redis_list`, `redis_pubsub`, `nats` (core), `mqtt` QoS 0, `file` with `delete_on_finish`, `file_tail`, `socket*`, `stdin`, `websocket`, `generate`, `http_server`, `http_client` | **Refused** unless Phase 2 decision 3 admits a named opt-in (below). |

Output classes: **D** (durable on a successful `Write`/`WriteBatch` return, with a documented partial-failure form) and
**E** (a successful return means "handed to a client buffer", for example fire-and-forget producers). E is refused.

The manifest is the evidence. A class is written down only with the line that proves it (this document's P-table is the
model) and a conformance test. Anything not in the manifest cannot run, so a new Bento release that adds an input
cannot add a lossy path (failure mode 9).

### 3. Source: ack propagation and positions

State: a ledger of read batches in order `seq`: `{seq, ackFn, records, remaining}`.

- **Read.** A pump goroutine calls `ReadBatch` while `pendingRecords < maxPending`, appends the batch to the ledger,
  converts each message to a record, and hands records to the SDK. Backpressure is the pump not calling `ReadBatch`.
- **Position.** Versioned and small: `{v:1, session, seq, idx, inputType, identityHash}`. `identityHash` is a hash of the
  manifest's `identity` fields (never of secrets). It exists to fail closed, not to resume: Bento inputs cannot be told
  where to start, so resume is the upstream's job (class A).
- **Ack.** `Ack(position)` marks `idx` of batch `seq`. When a batch has `remaining == 0` and every earlier batch is
  done, the adapter calls `ackFn(ctx, nil)`. // Invariant 1: a Bento ack is called only from here.
  // guard: bento-ack-only-after-ack
- **Open(position).** If the position's `inputType` or `identityHash` differs from the configuration (someone changed
  the topic or consumer group), return `bento.source.identity_changed` and do not start. Changing identity on purpose
  needs an explicit `acceptIdentityChange` value equal to the new hash, the "loudly named opt-in" shape from
  `logrepl.allowWALGap`. // guard: bento-identity-change-refused
- **Teardown and failure.** Every ledger entry still open is nacked with a sentinel error, then the Bento input is
  closed with `shutdownGrace`. Nacks never become acks (P2: the retry wrapper re-delivers in process and the input
  then closes, which leaves the upstream unacked). If Close does not return within the grace period the connector
  returns an error and exits non-zero: the upstream still holds the unacked records (class A), so this is slow, not
  lossy. // Invariant 7: drain, then stop. // guard: bento-nack-never-acks
- **Stream errors.** If the Bento stream stops with an error, `Read` returns it. It is never converted to
  `ErrBackoffRetry` after a stop, so an input that died cannot look idle (the 2022 code selected on a 10s timer and
  returned `ErrBackoffRetry` forever while a dead stream sat there).
- **Out-of-order ack.** Conduit acks in order; the ledger tolerates any order and acks Bento in order, which is the
  conservative reading of P1.

### 4. Destination

`Write(records)` converts records to Bento messages and calls the output's `WriteBatch` (or `Write` per message with
`max_in_flight` parallelism for single-message outputs), **blocking until it returns**. Return mapping: nil means all
`n` written; a `BatchError` maps to the count of the longest successful **prefix** (Conduit's `Write` returns `n` and an
error: records after the first failure are not acknowledged, so a later success must not be reported); any other error
means 0. Order is preserved within a batch; across `max_in_flight` the adapter serializes when the manifest says the
output is not order-safe. // Invariant 1: return only after the output returns.

### 5. Config linter (no Bloblang)

Before building the stream, walk the component's `ConfigView` field schema (P11). For every field flagged `Interpolated`
or `Bloblang`, or of processor-list type, or named `batching.check` / `batching.processors`, any non-default value is
rejected with `bento.config.bloblang_unsupported` and the config path. A string anywhere in the config containing
`${!` is also rejected, as a backstop for fields the schema does not flag. A component whose required setup needs an
interpolated field (most routing outputs) is not admitted, which keeps the manifest honest. Per-record routing is done
with Conduit's own processors, not here.

### 6. Error codes

Stable, with config path and a suggested fix, `--json` through the engine: `bento.input.not_admitted`,
`bento.input.class_refused` (names the class and why), `bento.config.bloblang_unsupported`,
`bento.config.require_violated`, `bento.source.identity_changed`, `bento.source.shutdown_unclean`,
`bento.destination.partial_write`.

### 7. External-state catalogue (October rule)

What can happen to the system behind a class A input while Conduit is not looking, and the test for each. Each runs in
the conformance suite against the real system in compose:

| Case | Expected | Test |
| --- | --- | --- |
| Queue/stream/subscription deleted and recreated under the same name | refuse, or redeliver from the new object's start; never skip silently. Where the component cannot tell, the entry is not admitted. | `ExternalState_Recreated` per entry |
| Consumer group or durable consumer deleted | same | `ExternalState_ConsumerGone` |
| Committed offset expired by retention (P4) | cannot be detected through Bento. Entries that reset silently are **not admitted** (the native connector is the answer). Shown as an expected failure for `kafka_franz`. | `ExternalState_OffsetExpired` (xfail) |
| Privilege revoked | `Connect` fails; coded error; no data change | `ExternalState_PrivilegeRevoked` |
| Half-open connection | read deadline or heartbeat surfaces it; no ack sent on a dead session | `ExternalState_HalfOpen` |
| Failover to a replica | redelivery allowed (duplicates), loss not | `ExternalState_Failover` |
| Shared by another consumer (same group) | partitions or messages split; not our records to lose; documented | `ExternalState_SharedGroup` |
| Restored from snapshot | cannot be detected; entry's class must say so, or entry not admitted | `ExternalState_SnapshotRestore` (xfail where undetectable) |

## Phase 1: preview

Ships: the repository, the source and destination mechanism, the linter, the manifest with a **starter set that has no
native Conduit equivalent** (proposal: inputs `azure_service_bus_queue`, `amqp_1`, `nsq`, `beanstalkd`-class queues if
verified class A; outputs chosen from the Bento set that have a durable-return contract; final list is PR 3's output,
each with a real-system test). Registry tier `adapter`. Not in preview: class B, class C, GA claims.

## What GA means

All of these hold, each checkable:

1. Every manifest entry has a real-system conformance test, passing in CI on the commit being released, and the Conduit
   acceptance suite v2 passes for the adapter built with each entry (the suite needs an entry-specific driver).
2. The kill -9 chaos test (source mid-read, mid-ack; destination mid-write) shows zero loss and a counted duplicate
   figure for every class A entry, in `tests/chaos`-style nightly, green for 10 consecutive runs.
3. The external-state catalogue above has a test per row per entry, with xfails explicitly listed.
4. All guards marked `// guard: ... tests=...` and the guardmut gate kills their removal, baseline empty.
5. Position codec has an upgrade test N to N+1.
6. A benchi baseline for the adapter overhead against the component run natively in Bento on the same host (committed
   configuration; results as medians with variance; no claim without it).
7. A 24h soak without goroutine or memory growth.
8. The licence check (no RCL header in the dependency tree) is a required CI job.
9. Docs: connector README with the delivery-class table, runbook entries under `docs/operations/`, `conduit.io` docs and
   `llms.txt` together.
10. At least one release of the preview has been out for a full release train with no open data-integrity issue.

GA is a promise about the mechanism and the listed entries. It is not a promise about every Bento component.

## Alternatives considered

1. **Revive the 2022 prototype.** Lost: the ack and position design cannot be patched (the output-returns-nil model is
   the bug), and it is on Benthos v4.6.0 and a 2022 SDK.
2. **Host Redpanda Connect.** Lost for the licensing reasons above: its tree mixes Apache and RCL and the "free" bundle
   links RCL files. Revisit if Redpanda separates the modules; the internal host interface keeps the switch cheap.
3. **Embed Bento in the engine as a built-in plugin.** Lost: it pulls roughly 140 components' dependency tree into the
   engine binary, couples engine releases to Bento's, and breaks the "CGO and heavy deps stay out of the engine" line
   used for DuckDB.
4. **Run Bento as a sidecar process and talk to it over HTTP or a socket.** Lost: this is where acks go to die. A
   transport boundary between the Bento output and Conduit needs its own end-to-end ack protocol, which the embedded
   model gets for free through the `AckFunc`.
5. **A Bloblang subset for routing.** Lost: a bespoke DSL by another name, forbidden.
6. **Allow class C by default with a warning.** Lost: "log a warning and go on" at a point where continuing can drop
   records is exactly what the October rules forbid.

## Failure modes

1. **Crash after read, before ack (class A).** The upstream redelivers. Duplicates, no loss. Chaos test.
2. **Crash after Conduit ack, before Bento ack call.** Same: duplicate. The ack order is Conduit then Bento, never the
   reverse.
3. **Conduit pipeline stops on a destination error.** Ledger nacked on Teardown; upstream redelivers on restart.
4. **Bento ack function blocks or errors.** Logged with the input name; the ledger entry stays pending; no further
   `ReadBatch` when `maxPending` is reached; the pipeline stalls visibly (stall reason in `inspect`), not silently.
5. **Position from an older or newer codec.** `v` checked; unknown version refuses with a coded error.
6. **Identity changed** (different topic, group, queue). Refused (identityHash).
7. **Input stops by itself** (`ErrEndOfInput`): the source returns the context-style graceful end, once, after the
   ledger drains.
8. **Duplicate delivery.** Expected under at-least-once; records carry the upstream's id in metadata when the component
   provides one, so downstream dedup can key on it.
9. **A new Bento release adds a lossy input.** Cannot run: not in the manifest. Bumping Bento is a Tier 1 PR that runs
   the conformance suite; a new entry needs its own PR.
10. **Misclassified entry** (listed A, really C). The conformance test must kill the process after read and assert the
    record is redelivered; an entry without that test is invalid.
11. **License regression** (a dependency bump brings in an RCL file). The CI licence job fails.
12. **Destination partial failure with `max_in_flight` > 1.** Mapped to the successful prefix; entries that cannot
    guarantee prefix semantics run with `max_in_flight: 1`.
13. **Secrets in config.** Config YAML is redacted in logs and errors; values come through the engine's secret
    references.

## Upgrade and rollback

- New connector; nothing existing changes. Position `v:1` is versioned from day one with a decode test for every
  released version.
- Upgrade: the adapter ships in the registry as `adapter`; engine untouched.
- Rollback: pin the previous connector version in the pipeline. A position written by a newer codec is refused, not
  misread, so a downgrade across a codec bump needs the upstream's own offsets (class A resumes from the broker, so a
  re-read, not a loss).
- Manifest changes are additive; removing an entry follows announce, warn, remove across two minors.

## Observability

Per instance: records read, records acked, ledger depth (pending batches and records), oldest pending age, nacks at
teardown, ack-function latency, Bento component errors (counted by input type), refusals by code. `inspect` shows the
stall reason when `maxPending` is reached. Runbooks under `docs/operations/`: ledger stalled, identity changed,
shutdown unclean, Bento component reconnect loop.

## Test plan

- Unit: ledger ordering and out-of-order ack; position codec round trip with `rapid`; linter against every flagged
  field of the starter set; manifest validity (every entry has a conformance test).
- Property tests (`pgregory.net/rapid`): for any sequence of reads, acks and teardown, the Bento ack is called only for
  records Conduit acked, in order; never for others.
- Guards and guardmut for the three marked guards.
- Real-system conformance per entry in compose (kill -9 between read and ack; redelivery asserted), with the external-state
  rows. Docker was unavailable while writing this design, so none of these have been run.
- Acceptance suite v2 for the source and destination with a mock Bento component, and with each entry.
- Chaos: SIGKILL source and destination at each step of read, ack, write.
- Fuzz: YAML config and position decoding.
- License job: scan Go dependency source for the RCL header.

## Risk tier per PR

See _Effort estimate_. PRs touching ack, position, the manifest or the Bento version are Tier 1.

## Open decisions for DeVaris

1. **Host library.** Recommend **Bento (MIT)**. Alternative: Redpanda Connect, rejected for the mixed-license tree.
2. **Preview scope.** Recommend preview with class A inputs and class D outputs only, a starter set of about 4 inputs and
   4 outputs that have no native Conduit connector. Alternative: also include inputs that duplicate native connectors
   to widen the story; recommend no.
3. **Class C (at-most-once sources).** Recommend **refuse in preview**; in GA add a named per-input opt-in
   (`allowAtMostOnce: <input type>`), recorded in record metadata and shown in `inspect`. This is a choice of
   availability over safety, so under CLAUDE.md it needs your approval; if you say no, class C stays refused for good and
   Phase 2 PR 6 is dropped (saves 1.0 build day plus review).
4. **Class B (Bento-held checkpoints).** Recommend **not hosted**. The state is outside the Conduit checkpoint; the
   native connector is the fix.
5. **Interpolation (`${!...}`).** Recommend **no, ever**. Alternative: allow `${!meta("k")}` only. That is a Bloblang
   subset, and the rule says no DSL.
6. **Repository.** Recommend `ConduitIO/conduit-connector-bento`, Apache-2.0.
7. **Is "GA" gated on one train of preview soak (GA item 10)?** Recommend yes.

## Effort estimate

Model (set by the request): build days plus review rounds, with **4 rounds per Tier 1 PR and 2 per Tier 2 PR**, each
round 0.5 to 2 h of agent time. I convert at 8 h to the agent-day, point 1 h per round: one round is 0.125 day (range
0.0625 to 0.25). Tier 1 PR review = 0.5 day (0.25 to 1.0); Tier 2 PR review = 0.25 day (0.125 to 0.5). This is lighter than
the 0.25-day-per-round figure in other recent design docs; I did not re-measure rounds. Human sign-off wait is not
counted. Build days include each PR's tests and docs and are my estimates, not measurements (UNVERIFIED), sized against
the throughput other docs cite (a 3k-line connector PR in about a day of agent time).

| # | PR | Tier | Build | Review point | Total point |
| --- | --- | --- | --- | --- | --- |
| **Phase 1: preview** | | | | | |
| 1 | Repo, host core: stream embed, source ledger, position codec, teardown nacks, bounded pending, linter, error codes, guards | 1 | 3.0 | 0.50 | 3.50 |
| 2 | Destination: record/message mapping, blocking write, prefix mapping, ordering rule | 1 | 2.0 | 0.50 | 2.50 |
| 3 | Manifest and starter set: classification evidence, real-system conformance tests (compose), external-state cases | 1 | 2.5 | 0.50 | 3.00 |
| 4 | Acceptance v2, kill -9 chaos, property tests, guardmut wiring, nightly | 1 | 2.5 | 0.50 | 3.00 |
| 5 | Release and registry (`adapter` tier), licence CI job, docs, `llms.txt`, runbooks | 2 | 1.5 | 0.25 | 1.75 |
| | **Phase 1 subtotal** | | **11.5** | **2.25** | **13.75** |
| **Phase 2: GA** | | | | | |
| 6 | At-most-once named opt-in, metadata marking, `inspect` (only if decision 3 says yes) | 1 | 1.0 | 0.50 | 1.50 |
| 7 | Widen the manifest to the GA set (about 12 inputs, 10 outputs), each with real-system tests | 1 | 3.0 | 0.50 | 3.50 |
| 8 | GA gates: position upgrade test, benchi baseline, 24h soak, 10-night chaos record, GA docs | 2 | 2.0 | 0.25 | 2.25 |
| | **Phase 2 subtotal** | | **6.0** | **1.25** | **7.25** |
| | **Total** | | **17.5** | **3.50** | **21.00** |

Review arithmetic: Tier 1 PRs 1, 2, 3, 4, 6, 7 = 6 x 0.50 = 3.00; Tier 2 PRs 5, 8 = 2 x 0.25 = 0.50; 3.50. Range: low
review 6 x 0.25 + 2 x 0.125 = 1.75, high 6 x 1.0 + 2 x 0.5 = 7.0, so the total is **21.0 agent-days (19.25 to 24.5)**.
Phase 1 alone: **13.75 (12.6 to 16.0)**: low 11.5 + (4 x 0.25 + 0.125) = 12.625, high 11.5 + (4 x 1.0 + 0.5) = 16.0.
Without PR 6 (decision 3 = no): 19.5.

Order: 1, then 2 and 3 in parallel, then 4, then 5; Phase 2 starts after one preview release. PR 7 is the long tail and
the most likely to be cut to the number of entries that pass their conformance tests.

## Related

- `ROADMAP.md`, "Catalog track" and "v0.23 — Drop-in"
- [v0.23 catalog plan](20261203-v023-catalog-plan.md), [catalog inventory](../catalog-inventory.md) (overlap: the 2022
  `benthos` prototype versus a new Bento adapter)
- [Acceptance suite v2](20261013-acceptance-suite-v2.md), [registry licence and tier](20261008-registry-license-and-tier.md)
- `conduitio-labs/conduit-connector-benthos@dfde7b7` (reference only), `warpstreamlabs/bento@8dc2941`,
  `redpanda-data/connect@37f47c6`, `redpanda-data/benthos@d47babf`
