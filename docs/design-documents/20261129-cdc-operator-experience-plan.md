# Closing the CDC developer and operator experience gaps

## Summary

A file-by-file comparison of running the same Postgres→Kafka CDC pipeline on Conduit versus
Kafka Connect + Debezium
(`20261129-cdc-developer-experience-comparison.md`) found that **the headline DX win does not
exist for this shape**: 21 config values against 20, and 2 containers against 2. The real
differences are one layer out (3 instance flags against 12 worker settings, 0 internal
coordination topics against 3) and Conduit **loses outright on operational verbs**.

This document plans the work to close that, with acceptance criteria written to be testable
before any code is written. It is scoped to the gaps the comparison verified. It does not
propose performance work; that is
`20261129-funnel-flush-on-idle-and-the-ack-floor.md`.

The ordering principle: **trust, then visibility, then control, then recovery.** A developer who
cannot tell whether their pipeline is working will not stay long enough to need pause/resume.

| # | gap | tier | order |
| --- | --- | --- | --- |
| G1 | A pipeline that cannot start leaves `conduit run` running and moving nothing | 2 | 1 |
| G2 | A permanently recovering pipeline exposes no reason, by API contract | 2 | 1 |
| G3 | Connector settings are never checked against the plugin's parameter spec on the file-provisioned path | 2 | 2 |
| G4 | `conduit inspect` does not exist, though the API streams records | 2 | 2 |
| G5 | No lag metric | 2 | 3 |
| G6 | No pause/resume | 2 | 4 |
| G7 | No way to reset a source position (replay) | **1** | 5 |

## Revision 2: what the CTO and CPO reviews changed

The first draft of this plan was reviewed from an engineering and a product lens. Both returned
REWORK, with eight findings verified against the code. They are recorded here rather than
silently fixed, because four of them are mistakes a reader of the first draft would otherwise
repeat.

**Factual errors in the first draft:**

1. **G1's mechanism could never fire.** The draft said "fail when recovery gives up".
   `pkg/conduit/config.go:522` sets `MaxRetries = lifecycle.InfiniteRetriesErrRecovery` (`-1`,
   `pkg/lifecycle/service.go:41`) and the give-up branch (`service.go:437`) is gated on
   `MaxRetries != InfiniteRetriesErrRecovery`. At shipped defaults recovery backs off to a
   10-minute poll forever. The criterion ("exits within a bounded time") and the edge case
   ("no fixed deadline") were mutually unsatisfiable.
2. **G1 contradicts a decision already in code.** `pkg/conduit/readyz.go` states that degraded
   pipelines "do NOT make the engine 'not ready' — a degraded pipeline is an operational
   condition". The draft proposed the opposite contract and treated readiness as an afterthought.
3. **G4's premise was false.** `cmd/conduit/root/pipelines/inspect.go` exists, and
   `docs/design-documents/20260708-cli-pipeline-inspect-lint-dryrun.md` already specifies the
   record tap as a **bounded** `--records N`. The draft proposed a competing top-level
   `conduit inspect`, and its criterion 1 ("until interrupted") contradicted the merged design.
   Its criterion 4 (a slow consumer must not stall the pipeline) was already true by
   construction: `pkg/inspector/inspector.go:118-126` drops records deliberately and meters it.
4. **G3's cited mechanism is not a spec check.** `ValidateSourceConfig`
   (`pkg/plugin/connector/service.go:150`) dispenses the plugin and calls `Configure`. The
   parameter specs are available without dispensing at `service.go:140-147`.

**Structural errors:**

1. **G6 is Tier 1.** Pipeline status is persisted as a bare enum value
   (`pkg/pipeline/store.go:134-138`, no custom marshaller), so a new `StatusPaused` changes a
   serialized format. Worse, `tests/upgrade/storecompat` guards unknown key _prefixes_, not
   unknown _values_, and `pkg/lifecycle/service.go:317-336` auto-starts pipelines whose status is
   `StatusSystemStopped` — so an older build reading an unknown status either never resumes a
   paused pipeline or auto-starts it. Both are fail-open at a decision point.
2. **"No change to the classic engine" is not achievable.** The engine exists twice,
   `pkg/lifecycle` and `pkg/lifecycle-poc` (`pkg/conduit/runtime.go:56`), and arch-v2 is still a
   preview flag. Every gap touching the engine is a 2x implementation until the flip. That is the
   largest unestimated cost in the draft and the strongest argument for cutting scope.
3. **Three gaps re-plan committed roadmap items without reconciling.** `ROADMAP.md:426` commits
   source and CDC slot lag to v0.23; `:519` commits KC REST `pause, resume`; `:579-580` commits
   v0.24 "Replay and backfill as first-class verbs… offset inspection and reset". G7 is the
   unsafe generic version of that last one.
4. **The scope inherited a measurement's blind spot.** The draft said it was "scoped to the gaps
   the comparison verified" and presented that as discipline. The comparison's own "what this
   does not measure" section excludes the initial snapshot, schema-drift handling, day-two
   operations and first-run experience — which is where CDC evaluations actually fail.

### The positioning finding, which outranks everything else here

**Nothing in G1-G7 is a reason to choose Conduit.** Every item removes a reason not to. A team
successfully running Connect + Debezium does not migrate a production pipeline to gain pause and
a lag gauge it already has through JMX.

The honest differentiator is already true and has never been measured or published: **CDC with no
broker and no worker cluster.** From the comparison's own numbers, Postgres→Kafka is 24 vs 32
user-authored values (21+3 instance flags against 20+12 worker settings), 0 internal coordination
topics against 3, two config languages against three, no JVM, no schema-registry container, no
plugin install — and **1 container against 2 when neither endpoint is a broker**
(`benchi/v021-cdc-parity/tools/compose-conduit-pg.yml` declares 1 service;
`compose-connect-pg.yml` declares 2). Postgres → S3 / Iceberg / pgvector with no Kafka in the
path is a shape Kafka Connect structurally cannot run.

That is a category difference, not a percentage, and it is where the AI/RAG audience in
`ROADMAP.md` "Who this is for" lives. The work is not a terser config format — the comparison
measured parity there and inventing one would be cost with no user. The work is **measuring and
publishing the broker-free shape**: a committed comparison for Postgres→S3 and Postgres→pgvector,
the still-unchecked "Honest comparison pages: vs Kafka Connect" roadmap item, and a sweep of any
live copy that implies a CDC config-size win now that we have measured it false.

Second: **migration that resumes where Debezium left off** — `conduit migrate kafka-connect` plus
Debezium offset import (`ROADMAP.md:420`, designed in
`20261012-migrate-debezium-postgres-offset-import.md`) plus a compatibility report that names what
a migrated pipeline loses. Re-snapshotting a large table is what kills migration POCs.

### Revised scope

| item | this quarter | why |
| --- | --- | --- |
| G3 spec validation | **ship** | the only genuinely marketable item here (offline, in CI, in an agent loop); prevents the bad experience instead of explaining it |
| G2 recovery reason | **ship**, as a coded sub-reason **enum** plus free text | accounting already exists (`service.go:398,435,441`); answers open question 2 |
| G4 record tap | **ship**, as `--records N` on `conduit pipelines inspect` | finishing a tracked follow-up, not a new verb; smallest item |
| G1 startup clarity | **re-specify** | a named startup-readiness deadline driving `/readyz` with a coded reason, reconciled with `readyz.go`; process exit is a separate opt-in, not the default |
| G5 lag | **ADR only** | needs a `conduit-connector-protocol` answer, which CLAUDE.md calls breaking-change territory. Publish the definition (LSN bytes, answering open question 3) and the transport decision; implement after |
| G6 pause/resume | **defer** past the arch-v2 flip; return as `STOPPED_REASON_PAUSED` over the existing `StopAndWait`/`Start` path, and as the v0.23 KC REST compat surface | avoids a new persisted status value entirely, and avoids building it twice across two engines |
| G7 position reset | **design spike only**; answer to open question 4 is **no** | Tier 1, deliberate invariant-2 violation, and v0.24 already places it inside the replay/backfill verbs. A Debezium operator sends an incremental-snapshot signal; they do not reset offsets |

**Added to scope from the product review**, each outranking G6 and G7: Debezium offset import's
user-facing finish; snapshot progress beside lag; first-run error quality on the four v0.21
security defaults (the `api.token_required` guard cost this project a 2.5-hour benchmark run, and
a new user loses an evaluation to it in minute three); and a migration compatibility report that
names the absent pause, offsets and `tasks.max`.

### Criteria the reviews found a lazy implementation would pass

Fixed in the sections below, recorded here because they are the general lesson:

- **G3's old criterion 6** was a documented fail-open: "unknown spec means unchecked, not
  rejected". An implementation that treats any spec error as "declines to describe" never
  validates and passes every test. Now fails closed, with the unchecked path behind a loudly
  named opt-in on the `logrepl.allowWALGap` model.
- **G2's redaction** must be asserted on the **on-disk store value**, not the API response:
  `last_error` persists, so redacting at the API boundary writes the password to disk.
- **G1's "existing embed tests pass unchanged"** is unfalsifiable — they also pass if the gate
  never runs. Needs a positive test that an embedded runtime with an unreachable connector does
  not exit.
- **G6's `kill -9` while paused** must kill **mid-drain during the pause transition**, the only
  interesting instant.
- **G7's "recorded durably — who, when"** is unimplementable: there is no identity model in the
  engine. Dropped.

### Gate honesty

`tests/chaos` is a required context, so chaos criteria are real gates.
`tests/upgrade/storecompat/downgrade` is **not** required per CLAUDE.md's Process maturity table,
so "it needs a downgrade entry" is a convention, not a gate — stated so no one mistakes it for
enforcement.

## G1 — a pipeline that cannot start does not stop Conduit

### Evidence

`pkg/conduit/runtime.go:1759-1764`: `lifecycleService.Init`'s error is logged per-error and
execution continues. Unlike the provisioning branch immediately above it (`:1750`), there is
**no `ExitOnDegraded` check at all**. `Pipelines.ExitOnDegraded` (`pkg/conduit/config.go:351`)
carries no `default:` tag, so it is false at shipped defaults.

Verified empirically. A pipeline whose source points at a non-existent Postgres:

```console
$ conduit run --pipelines.path ./pipelines
$ curl -s localhost:8080/v1/pipelines
[{"id":"broken","state":{"status":"STATUS_RECOVERING","error":"",...}}]
```

18 dial attempts in the log, the process still running, no records moving. Conduit does **not**
claim the pipeline is healthy — `STATUS_RECOVERING` is accurate — but the process does not fail
closed, and nothing non-interactive distinguishes "starting up" from "will never work".

### Proposed change

Treat "every provisioned pipeline failed to start" as a startup failure for `conduit run`
specifically. Not a change to `ExitOnDegraded`'s meaning, and not a change for the embedded API,
whose callers already read `ProvisioningErr` after `Ready`.

### Acceptance criteria

1. `conduit run` with one pipeline whose connector cannot be reached exits non-zero within a
   bounded time, with a coded error naming the pipeline and the failing connector.
2. The exit code and the error code are stable and documented; a test asserts both.
3. `conduit run` with two pipelines, one healthy and one broken, **keeps running** and serves the
   healthy one. Partial failure is not total failure.
4. `--pipelines.exit-on-degraded=false` explicitly restores today's behaviour, and a test
   asserts that path still runs.
5. The embedded path (`Options.PipelinesDir` empty, `Pipelines.Disabled`) is byte-identical in
   behaviour; the existing embed tests pass unchanged.
6. A pipeline that starts, runs, and _later_ degrades is **not** affected by this change. This is
   a startup gate only; runtime degradation remains `ExitOnDegraded`'s business.

### Edge cases

- **A source that is legitimately slow to become reachable** (Postgres still booting in a
  compose stack). The bound must be configurable and default generously; failing closed at 2s
  would break every docker-compose quickstart. Proposal: reuse the existing recovery backoff
  budget rather than inventing a timer — fail when recovery gives up, not on a fixed deadline.
- **A pipeline deliberately provisioned `status: stopped`.** Must not count as a failure.
- **Zero pipelines provisioned** (empty directory). Must remain a successful start — that is how
  people run Conduit as an API server and create pipelines later.
- **A connector that fails only on its second batch.** Out of scope by criterion 6; do not let
  the implementation widen into runtime supervision.
- **`conduit run` inside a Kubernetes liveness/readiness regime.** Exiting non-zero is the
  _correct_ behaviour there and is why this matters, but the readiness endpoint's semantics must
  be checked so a crash-loop is distinguishable from a config error in the pod's events.

## G2 — a recovering pipeline exposes no reason

### Evidence

`proto/api/v1/api.proto:63-71`. `State.error` is documented: _"Always set when status is
STATUS_DEGRADED. … Empty while the pipeline is running or recovering."_ So the empty string on a
permanently-recovering pipeline is the **contract**, not a defect. `STATUS_RECOVERING` itself
covers three different situations (`:56-59`): being restarted, backing off before a restart, and
being health-checked after a restart.

This is the single worst developer-experience fact found. A pipeline that will never work is
indistinguishable, over the API, from one that is mid-restart — and the field that would say why
is specified to be empty.

### Proposed change

Add to `State`, without changing `error`'s meaning:

- `last_error` — the most recent failure that caused a recovery attempt, set while recovering.
- `recovery_attempts` — count since the pipeline last ran successfully.
- `next_attempt_at` — when the backoff will next fire.

### Acceptance criteria

1. A pipeline recovering from an unreachable source reports a non-empty `last_error` containing
   the connector's coded error, within one recovery cycle.
2. `recovery_attempts` increases monotonically across attempts and resets to 0 on a successful
   run.
3. `error` keeps its documented semantics exactly; existing clients see no change in it.
4. The three `STATUS_RECOVERING` situations are distinguishable by a client without parsing
   English — either by these fields or by a sub-reason enum.
5. `conduit pipelines list` and `--json` surface `last_error`, and the human output shows it
   truncated rather than hiding it.
6. Field numbers are additive; a client built against the old proto decodes new responses.

### Edge cases

- **Error churn.** A flapping connector must not make `last_error` a firehose; it is the last
  error, not a log. No unbounded growth in the stored state.
- **Secret leakage.** Connector errors can embed a DSN with a password. `last_error` is exposed
  over an API that may be reachable; it must go through the same redaction as logs, and a test
  must assert a password in a URL never appears.
- **Storage.** `last_error` persists in pipeline state, so it participates in the state format.
  Additive proto fields are safe, but a downgrade must ignore it — this needs an entry in the
  store-compat downgrade test (`tests/upgrade/storecompat/downgrade`).
- **Size.** A connector error can be kilobytes (a stack trace from a WASM processor). Cap it,
  and say so in the field doc.

## G3 — connector settings are not validated against the plugin's spec

### Evidence

`ValidateSourceConfig`/`ValidateDestinationConfig` exist (`pkg/plugin/connector/service.go:150,181`)
and are called from the orchestrator's API-create path (`pkg/orchestrator/connectors.go:287-289`)
only. Provisioning's plugin interface is `NewDispenser` alone
(`pkg/provisioning/interfaces.go:81-83`) and `settings` is `map[string]string`, so a
file-provisioned pipeline accepts `logrepl.slotNmae` silently.

Combined with G1, that is the worst first-run experience available: a typo produces a pipeline
that starts, reports RECOVERING with no reason, and moves nothing.

### Acceptance criteria

1. A file-provisioned connector with an unknown setting key is rejected at provisioning time with
   a coded error naming the key, the connector and the file.
2. The error names the closest valid key when one exists within a small edit distance (the
   `fuzzymatch` package already in the tree).
3. A setting with a valid key and an invalid value (non-numeric where an int is required) is
   rejected the same way.
4. Validation runs before any connector is opened, so a bad pipeline costs no external
   connection attempt.
5. `conduit pipelines validate` (offline) rejects the same file with the same error code, so
   `validate` and `run` cannot disagree.
6. A plugin that declines to describe its parameters does not block provisioning — unknown spec
   means unchecked, not rejected, and that case is logged once per connector.

### Edge cases

- **Standalone plugins.** Validation needs the plugin's spec, which means dispensing it. For a
  standalone binary that is a process start; criterion 4 must not turn into "start every plugin
  twice".
- **Middleware-injected keys.** `sdk.batch.*`, `sdk.schema.*` and DLQ keys are added by the SDK,
  not by the user, and must not be reported as unknown.
- **Forward compatibility.** A config written for a newer connector than the one installed will
  have keys the installed spec lacks. Rejecting is correct, but the message must say "unknown to
  connector X v1.2.3", not "invalid".
- **`conduit migrate kafka-connect` output.** Its emitted pipelines must pass this validation, or
  the migration path breaks. That is a cross-check, not a reason to weaken the gate.

## G4 — `conduit inspect` does not exist

### Evidence

The API streams live records (`InspectConnector`), which Connect has no equivalent for. There is
no CLI verb for it, so the best differentiator in the comparison is invisible to anyone not
writing a gRPC client.

### Acceptance criteria

1. `conduit inspect connector <id>` streams records to stdout, one JSON object per line, until
   interrupted.
2. `--json` is the default shape; a `--pretty` or table mode is optional.
3. Exits 0 on SIGINT after flushing, non-zero with a coded error if the connector or pipeline
   does not exist.
4. Back-pressure: a slow consumer (`| head -1`) must not stall or crash the pipeline being
   inspected. A test asserts the pipeline's throughput is unaffected while an inspector attaches
   and detaches.
5. Documented in the CLI reference and in `llms.txt`, with a worked example.

### Edge cases

- **Inspecting a connector carrying sensitive payloads.** The command prints records verbatim,
  which is its purpose, but the docs must say so plainly and the output must not be enabled by
  default anywhere.
- **Two inspectors on one connector.** Must both work, or fail the second with a clear error —
  not silently starve one.
- **A connector that is not running.** Say so; do not hang.

## G5 — no lag metric

### Evidence

24 `conduit_*` metric registrations in `pkg/foundation/metrics/measure.go`; none for lag or LSN
position. Connect exposes lag through JMX only, so this is a chance to be better rather than
level, but it needs a definition before it needs code.

### Acceptance criteria

1. A documented definition of "lag" per source kind, published before implementation: for
   Postgres logical replication, bytes between the slot's `confirmed_flush_lsn` and the server's
   `pg_current_wal_lsn`.
2. The metric is sourced from the connector, not inferred by the engine, because only the
   connector knows its upstream's notion of position.
3. Exposed as a Prometheus gauge with the connector and pipeline as labels, and in
   `conduit pipelines list --json`.
4. A pipeline with no meaningful lag concept (generator, file) reports absent, not zero. Zero
   means caught up; absent means unknown, and conflating them is a monitoring trap.
5. An integration test asserts the gauge grows when the destination is paused and shrinks when it
   resumes.

### Edge cases

- **Cost.** Querying `pg_current_wal_lsn` per record is unacceptable; sample on an interval and
  document the interval as the metric's resolution.
- **Permissions.** A role that cannot read the server LSN must degrade to absent with a logged
  reason, not fail the pipeline.
- **Clock-free by construction.** Report bytes or LSN distance, not seconds; a time-based lag
  needs event timestamps and invites a wrong answer under clock skew.
- **Multiple slots per pipeline** (the `TABLES>1` harness shape) — the metric is per connector,
  and the label set must make that unambiguous.

## G6 — no pause/resume

### Evidence

`proto/api/v1/api.proto` has `StartPipeline` (`:513`), `StopPipeline` (`:543`) and
`UpdatePipeline` (`:437`). No pause, no resume. Connect has `PUT …/pause` and `…/resume`.

### Acceptance criteria

1. `PausePipeline` stops reading from sources, drains in-flight records to the destination, and
   checkpoints — then holds. `ResumePipeline` continues from that checkpoint.
2. A paused pipeline survives a Conduit restart as paused, and resumes from the same position.
3. Pause is not stop: connector resources (replication slot, consumer group membership) are
   **retained**, so pausing does not accumulate WAL loss risk differently from running — and the
   docs state what a long pause costs upstream (WAL retention on Postgres).
4. `kill -9` while paused loses nothing (invariants 1–5 hold); a chaos case covers it.
5. CLI verbs with `--json`; stable error codes for pausing a stopped pipeline and resuming a
   running one.
6. Pause during a snapshot either completes or refuses — it does not leave a half-snapshot that
   resume cannot reason about.

### Edge cases

- **Pause while draining.** A pause request during a stop must be rejected, not queued.
- **WAL retention.** A paused Postgres source holds its slot, so the upstream accumulates WAL.
  This is the dangerous edge: a long pause can fill the primary's disk. The docs must state it
  and the metric in G5 makes it visible — which is why G5 precedes G6.
- **Pause with a DLQ mid-window.** The nack window must not be silently reset.

## G7 — no way to reset a source position

### Evidence

Nothing in the API writes `SourceState.position` (`proto/api/v1/api.proto:147-148`). Replay today
means deleting the connector and its replication slot and starting over. Connect has
`DELETE …/offsets` and `PATCH …/offsets`.

### Why this is Tier 1 and last

Resetting a position is a **deliberate violation of invariant 2** ("positions are monotonic and
crash-safe"). It is the one gap here that cannot be built safely without a design document of its
own, because it hands users a supported way to make the pipeline re-deliver or skip records.

### Acceptance criteria

1. A design document precedes implementation, covering: what re-delivery means for an
   at-least-once destination, what skipping means for data completeness, and how an operator is
   warned.
2. The operation is refused on a running pipeline; it requires a stopped one.
3. The operation is recorded durably — who, when, from what position to what position — and is
   visible in the API, because this is the one action that can silently create data loss.
4. Setting a position a source cannot honour (an LSN the server has recycled) fails closed with a
   coded error, rather than starting from an arbitrary point. This is the `logrepl.allowWALGap`
   decision shape and must match it.
5. A chaos case covers reset → crash → restart, asserting the pipeline resumes from the reset
   position and not the old one.

### Edge cases

- **Reset to a position in the future.** Refuse.
- **Reset on a connector whose plugin has no notion of arbitrary positions** (an HTTP poller).
  Refuse with a capability error, do not pretend.
- **Reset mid-snapshot.** Refuse; snapshot and CDC positions are not interchangeable.
- **Reset on a pipeline with a DLQ containing records from the old range.** The docs must say the
  DLQ is not rewound.

## What this plan does not do

- No performance work.
- No change to the classic engine.
- No new config DSL, and no expression language in any of the above.
- Does not close the config-size gap (21 vs 20 values), because there is nothing to close: the
  comparison found parity, and inventing a terser format would be a cost with no user.
- Does not add clustering, leader election or a control plane. Pause/resume is per-instance.

## Open questions for review

1. Is G1's "exit non-zero when every pipeline failed to start" the right default, or does it
   break more embedded/operator workflows than it fixes?
2. Should G2's fields be a sub-reason enum rather than free text, given the secret-leakage risk?
3. Is G5's definition (LSN bytes) the one operators actually want, or do they want seconds
   despite the clock-skew hazard?
4. Is G7 worth building at all before a replay/backfill verb exists, or is it the wrong shape for
   the need?
