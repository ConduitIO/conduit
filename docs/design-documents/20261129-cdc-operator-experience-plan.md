# Closing the CDC developer and operator experience gaps

## Summary

A file-by-file comparison of running the same Postgres→Kafka CDC pipeline on Conduit versus
Kafka Connect + Debezium
([`20261129-cdc-developer-experience-comparison.md`](20261129-cdc-developer-experience-comparison.md),
added in the same PR as this plan; measured on 2026-11-28 by counting leaf config values in the
two committed v0.21 CDC parity configurations, `benchi/v021-cdc-parity/pipelines/conduit-kafka.yml`
and the Debezium registration JSON in `benchi/v021-cdc-parity/bench.yml`, and services in the
`benchi/v021-cdc-parity/tools/compose-*.yml` files, with every count citing the file and lines it
came from) found that **the headline DX win does not
exist for this shape**: 21 config values against 20, and 2 containers against 2. The real
differences are one layer out (3 instance flags against 12 worker settings, 0 internal
coordination topics against 3) and Conduit **loses outright on operational verbs**.

This document plans the work to close that, with acceptance criteria written to be testable
before any code is written. Code is cited by symbol, with the line number on `main` at
2026-12-07 as a convenience; if a line number has drifted, the symbol is authoritative. It is
scoped to the gaps the comparison verified. It does not
propose performance work; that is
`20261129-funnel-flush-on-idle-and-the-ack-floor.md`.

The ordering principle: **trust, then visibility, then control, then recovery.** A developer who
cannot tell whether their pipeline is working will not stay long enough to need pause/resume.

The table below is the gap inventory and the order the gaps were FOUND in. It is not the delivery
order — see "Revised scope", which ships G3 alone this quarter alongside two items that are not
in this table at all. Read the two together or the plan reads as a commitment to seven things.

| # | gap | tier | found-order | disposition |
| --- | --- | --- | --- | --- |
| G1 | A pipeline that cannot start leaves `conduit run` running and moving nothing | 2 | 1 | re-specified as a `/readyz` deadline |
| G2 | A permanently recovering pipeline exposes no reason, by API contract | 2 | 1 | next quarter |
| G3 | Connector settings are never checked against the plugin's parameter spec on the file-provisioned path | 2 | 2 | **ship this quarter** |
| G4 | `conduit pipelines inspect` has no record tap, though the API streams records | 2 | 2 | next quarter; scope is `--records N` |
| G5 | No lag metric | 2 | 3 | ADR only |
| G6 | No native pause/resume (the KC REST `pause` is a graceful stop) | 2 | 4 | deferred, decoupled from the arch-v2 flip |
| G7 | No way to reset a source position (replay) | **1** | 5 | design spike; answer is no |

## Revision 2: what the CTO and CPO reviews changed

The first draft of this plan was reviewed from an engineering and a product lens. Both returned
REWORK, with eight findings verified against the code. They are recorded here rather than
silently fixed, because four of them are mistakes a reader of the first draft would otherwise
repeat.

**Factual errors in the first draft:**

1. **G1's mechanism could never fire.** The draft said "fail when recovery gives up".
   `pkg/conduit/config.go` (`DefaultConfig`, `:579`) sets
   `MaxRetries = lifecycle.InfiniteRetriesErrRecovery` (`-1`, `pkg/lifecycle/service.go:42`) and the
   give-up branch (`Service.StartWithBackoff`, `service.go:460`) is gated on
   `MaxRetries != InfiniteRetriesErrRecovery`. At shipped defaults recovery backs off to a
   10-minute poll forever. The criterion ("exits within a bounded time") and the edge case
   ("no fixed deadline") were mutually unsatisfiable.
2. **G1 contradicts a decision already in code.** `pkg/conduit/readyz.go:41-43` (`PipelinesReadiness`) states that degraded
   pipelines "do NOT make the engine 'not ready' — a degraded pipeline is an operational
   condition". The draft proposed the opposite contract and treated readiness as an afterthought.
3. **G4's premise was false.** `cmd/conduit/root/pipelines/inspect.go` exists, and
   `docs/design-documents/20260708-cli-pipeline-inspect-lint-dryrun.md` already specifies the
   record tap as a **bounded** `--records N`. The draft proposed a competing top-level
   `conduit inspect`, and its criterion 1 ("until interrupted") contradicted the merged design.
   Its criterion 4 (a slow consumer must not stall the pipeline) was already true by
   construction: `pkg/inspector/inspector.go` (`Session`, `:120-126`) drops records deliberately and
   meters it (`Session.Dropped`, `conduit_inspector_dropped_records`).
4. **G3's cited mechanism is not a spec check.** `PluginService.ValidateSourceConfig`
   (`pkg/plugin/connector/service.go:189`) runs the optional settings guard (file path confinement),
   dispenses the plugin and calls `Configure`. The parameter specs are available without
   dispensing through `PluginService.List` and `PluginService.Resolve` (`service.go:135,157`).

**Structural errors:**

1. **G6 is Tier 1.** Pipeline status is persisted as a bare enum value
   (`Store.encode` in `pkg/pipeline/store.go`, `encodableInstance.Status`, no custom marshaller),
   so a new `StatusPaused` changes a
   serialized format. Worse, `tests/upgrade/storecompat` guards unknown key _prefixes_, not
   unknown _values_, and `Service.Init` (`pkg/lifecycle/service.go:331-339`) auto-starts pipelines whose status is
   `StatusSystemStopped` — so an older build reading an unknown status either never resumes a
   paused pipeline or auto-starts it. Both are fail-open at a decision point.
2. **"No change to the classic engine" is not achievable.** The engine exists twice,
   `pkg/lifecycle` and `pkg/lifecycle-poc` (both imported by `pkg/conduit/runtime.go`), and arch-v2 is still a
   preview flag. Every gap touching the engine is a 2x implementation until the flip. That is the
   largest unestimated cost in the draft and the strongest argument for cutting scope.
3. **Three gaps re-plan committed roadmap items without reconciling.** `ROADMAP.md` commits
   source and CDC slot lag to v0.23 (`:439`); committed KC REST `pause, resume` (`:526`, since
   shipped, see G6); and places "Replay and backfill as first-class verbs… offset inspection and
   reset" after them (`:605-606`). G7 is the unsafe generic version of that last one.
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
Debezium offset import (`ROADMAP.md:433`, designed in
`20261012-migrate-debezium-postgres-offset-import.md`) plus a compatibility report that names what
a migrated pipeline loses. Re-snapshotting a large table is what kills migration POCs.

### Revision 3: the order changed again, after the shape measurement landed

Revision 2 scoped three items to ship: G3, G2, G4. **Revision 3 ships G3 alone**, and spends the
remainder on the two items the positioning finding named. This is DeVaris's call, taken
2026-11-29, and it reverses the author's own revision-2 resolution.

What changed is that the differentiator stopped being an assertion. `#3426` measured it, with
oracles, on a live 45-of-45-round AWS pass
(`benchi/v021-cdc-parity/results-operator-shape.md`): on the S3 destination Conduit runs **1
container at 141 MiB against Kafka Connect's 2 at 3,004 MiB — 21.4x, at delivered rates within
2%**; on the file destination 15.0x at equal work. The Kafka-destination row is the control, where
the broker is the job's own endpoint, both sides run two containers and the difference vanishes.
Kafka Connect's broker requirement is not a configuration choice: `connect-standalone`, the mode
with no internal topics, refuses to start at
`WorkerConfig.lookupKafkaClusterId` before any connector loads.

So the argument that previously had no evidence now has the only evidence in this programme that
is both measured and gated. G2 and G4 remain correct and cheap, and they stay in the plan — but
they remove objections from users this project does not yet have, and shipping them first spends
the quarter making a product nobody has refused yet slightly less refusable.

**This quarter:**

1. **G3** — spec validation. Unchanged from revision 2: the one item here that is marketable on
   its own and that prevents the bad experience rather than explaining it.
2. **Publish the broker-free comparison.** Postgres→S3 is measured; extend to Iceberg, close the
   `ROADMAP.md` "Honest comparison pages: vs Kafka Connect" item, and sweep any live copy that
   implies a CDC config-size win now that the comparison has measured that false. Note what
   `#3426` explicitly does not measure: time-to-first-record, and pgvector (no embedding step in
   the harness, and an arm whose rate depends on a third-party embedding API is not a benchmark).
3. **Debezium offset import, finished to a user-facing state**, plus the compatibility report.
   Re-snapshotting a large table is what kills migration POCs, and this is the only item that
   makes an existing Debezium pipeline movable.

G2 and G4 move to next quarter, ahead of G5. G1, G5, G6 and G7 keep revision 2's dispositions
below.

### Revised scope

| item | this quarter | why |
| --- | --- | --- |
| G3 spec validation | **ship** | the only genuinely marketable item here (offline, in CI, in an agent loop); prevents the bad experience instead of explaining it |
| Broker-free comparison, published | **ship** | revision 3. The differentiator is now measured (`#3426`), not asserted: 21.4x footprint at equal work on a shape Kafka Connect structurally cannot run |
| Debezium offset import, user-facing finish | **ship** | revision 3. `ROADMAP.md:433`, designed in `20261012-migrate-debezium-postgres-offset-import.md`. The only item that makes an existing pipeline movable |
| G2 recovery reason | **next quarter**, as a coded sub-reason **enum** plus free text | revision 3 moved it out: correct and cheap, but objection removal for users we do not have yet. Accounting already exists (`runnablePipeline.recoveryAttempts`, incremented in `Service.StartWithBackoff`, `pkg/lifecycle/service.go:458`); answers open question 2 |
| G4 record tap | **next quarter**, as `--records N` on `conduit pipelines inspect` | revision 3 moved it out with G2. Finishing a tracked follow-up, not a new verb; smallest item in the plan |
| G1 startup clarity | **re-specify** | a named startup-readiness deadline driving `/readyz` with a coded reason, reconciled with `readyz.go`; process exit is a separate opt-in, not the default |
| G5 lag | **ADR only** | needs a `conduit-connector-protocol` answer, which CLAUDE.md calls breaking-change territory. Publish the definition (LSN bytes, answering open question 3) and the transport decision; implement after |
| G6 pause/resume | **defer, but NOT behind the arch-v2 flip** (revision 3); return as `STOPPED_REASON_PAUSED` over the existing `StopAndWait`/`Start` path | avoids a new persisted status value entirely. The KC REST compatibility commitment it was tied to shipped in v0.23 as a graceful stop, so G6 has no dated commitment left — see below |
| G7 position reset | **design spike only**; answer to open question 4 is **no** (DeVaris, 2026-11-29) | Tier 1, deliberate invariant-2 violation, and v0.24 already places it inside the replay/backfill verbs. A Debezium operator sends an incremental-snapshot signal; they do not reset offsets |

#### G6's dependency, decoupled (revision 3, updated 2026-12-07)

Revision 2 deferred G6 "past the arch-v2 flip". Revision 3 objected that this chained a dated
commitment to an undated one: at the time `ROADMAP.md` put Kafka Connect REST pause/resume
compatibility in v0.23, while the arch-v2 flip's own schedule depends on performance work whose
priority dropped — the in-process destination-batching cliff in
`20261129-funnel-flush-on-idle-and-the-ack-floor.md` turns out to describe a regime **no published
arch-v2 AWS run was ever in**. Its cliff needs a flush threshold _above_ the source's read size;
the file and s3 arms ran a 1000-row threshold (from their connector specs' own defaults, which
`resolveDestinationBatching` falls back to) against reads of about the same size, and the
postgres and kafka arms did not batch at all. See that document's comment thread and
`benchi/v021-cdc-parity/scripts/batching-provenance.sh`.

That commitment has since shipped. `ROADMAP.md:526` is checked: "`/connectors` create, config,
status, pause, resume, restart (#3558, #3567)". What KC REST `pause` does today
(`Server.pause` and `Server.halt`, `pkg/kcrest/lifecycle.go:100-133`) is a **graceful stop** of
the pipeline: "Conduit has one graceful stop, so both stop the pipeline; the record says which was
asked for, and the status reports it." It answers `202` like Connect, but unlike Connect it does
not keep the tasks assigned. So the Connect-compatible surface exists, and the paused state lives
in the KC REST connector record, not in the pipeline.

So the decision is: **G6 is deferred on its own schedule, not behind the flip, and it has no dated
commitment.** What G6 adds over KC REST pause is a native, engine-level pause that any client (CLI,
gRPC/HTTP API, MCP, KC REST) sees the same way. The `STOPPED_REASON_PAUSED` shape is what makes
that safe — it needs no new persisted status value, so it does not have to wait for one engine to
win. It will be built in both engines (see "What this plan does not do"). When it lands, KC REST
`pause` moves onto it, so the two cannot report different states for one pipeline.

**Added to scope from the product review**, each outranking G6 and G7: Debezium offset import's
user-facing finish; snapshot progress beside lag; first-run error quality on the four v0.21
security defaults (the `api.token_required` guard cost this project a 2.5-hour benchmark run, and
a new user loses an evaluation to it in minute three); and a migration compatibility report that
names the absent pause, offsets and `tasks.max`.

### Criteria the reviews found a lazy implementation would pass

Each of these is rewritten in its gap's section below; the section is what an implementer builds
from. They are listed here because they are the general lesson:

- **G3's old criterion 6** was a documented fail-open: "unknown spec means unchecked, not
  rejected". An implementation that treats any spec error as "declines to describe" never
  validates and passes every test. G3 criterion 6 now fails closed with a coded error; the
  unchecked path is a loudly named, per-plugin opt-in on the `logrepl.allowWALGap` model.
- **G1's "exits non-zero when recovery gives up"** could never fire at shipped defaults (factual
  error 1). G1 is now a named startup deadline that drives `/readyz` with a coded reason; process
  exit is a separate opt-in.
- **G1's "existing embed tests pass unchanged"** is unfalsifiable — they also pass if the gate
  never runs. G1 criterion 7 is a positive test that an embedded runtime with an unreachable
  connector does not exit.
- **G2's redaction** must be asserted on the **on-disk store value**, not the API response:
  `last_error` persists, so redacting at the API boundary writes the password to disk.
- **G4's "until interrupted" top-level `conduit inspect`** contradicted the merged inspect design.
  G4 is now `--records N` on `conduit pipelines inspect`, bounded in records and in time.
- **G6's "survives a restart as paused"** implied a new persisted status value, which is the Tier 1
  change `STOPPED_REASON_PAUSED` avoids. G6's `kill -9` case must kill **mid-drain during the pause
  transition**, the only interesting instant.
- **G7's "recorded durably — who, when"** is unimplementable: there is no identity model in the
  engine. The record keeps what the engine knows (time, positions, the surface the request came
  in on).
- **"No change to the classic engine"** was not achievable (structural error 2). Replaced in "What
  this plan does not do".

### Gate honesty

`tests/chaos` is a required context, so chaos criteria are real gates.
`tests/upgrade/storecompat/downgrade` is **not** required per CLAUDE.md's Process maturity table,
so "it needs a downgrade entry" is a convention, not a gate — stated so no one mistakes it for
enforcement.

## G1 — a pipeline that cannot start is invisible to readiness

### Evidence

`Runtime.initServices` (`pkg/conduit/runtime.go:1843-1848`): `lifecycleService.Init`'s error is
logged per-error and execution continues. Unlike the provisioning branch above it (`:1833`), there
is **no `ExitOnDegraded` check at all**. `Pipelines.ExitOnDegraded` (`pkg/conduit/config.go:374`)
carries no `default:` tag, so it is false at shipped defaults. And because recovery retries forever
at shipped defaults (factual error 1), the pipeline never reaches a terminal state that anything
could act on.

Verified empirically. A pipeline whose source points at a non-existent Postgres:

```console
$ conduit run --pipelines.path ./pipelines
$ curl -s localhost:8080/v1/pipelines
[{"id":"broken","state":{"status":"STATUS_RECOVERING","error":"",...}}]
```

18 dial attempts in the log, the process still running, no records moving. Conduit does **not**
claim the pipeline is healthy — `STATUS_RECOVERING` is accurate — but nothing non-interactive
distinguishes "starting up" from "will never work". `/readyz` returns 200: it is 503 only while the
engine is starting or its store is unavailable (`readyzHandler`, `pkg/conduit/readyz.go`).

### Proposed change

A named **pipeline startup deadline**. A provisioned pipeline whose desired state is running and
which has not reached `STATUS_RUNNING` within the deadline is reported by `/readyz` with a coded
reason. This is a startup check only: a pipeline that has reached running once is out of its
scope, and `readyz.go`'s rule that a degraded pipeline is an operational condition, not
not-readiness, stays as it is. The `readyz.go` doc comment is updated in the same PR to state the
one exception.

Process exit is a separate opt-in flag, off by default. In Kubernetes an exit buries a config error
under `CrashLoopBackOff`; a failing readiness probe with a coded reason surfaces it in the pod's
events and keeps the process and its API running. It does not keep the API reachable through the
Service: Kubernetes removes a pod that fails its readiness probe from the Service's endpoints, so
while `/readyz` is 503 the API is reachable only through the pod IP or `kubectl port-forward`. The
operator docs say so.

Flag and code names are fixed in the implementation PR; the criteria below refer to them as
`pipelines.startup-deadline`, `pipelines.exit-on-startup-failure` and
`pipeline.startup_deadline_exceeded`.

### Acceptance criteria

1. `conduit run` with one provisioned pipeline whose source cannot be reached: before the deadline
   `/readyz` behaves as it does today; after it, `/readyz` returns 503 with reason
   `pipeline.startup_deadline_exceeded`, and the body (for a caller with the API token) names the
   pipeline, the connector and its last error. A test asserts the status code, the reason code and
   the pipeline ID, with the deadline set to a few seconds.
2. With two provisioned pipelines, one healthy and one unreachable, `/readyz` returns 200 after the
   deadline, lists the late pipeline with the same reason code, and the healthy pipeline keeps
   delivering records. A test asserts both. Readiness goes 503 only when **every** provisioned
   pipeline that should run missed the deadline.
3. A pipeline that reaches running before the deadline and degrades later never produces the
   reason code. A test asserts `/readyz` stays 200 and the pipeline appears only in the existing
   degraded list.
4. With `pipelines.exit-on-startup-failure` set, the criterion-1 case exits non-zero with the same
   error code on stderr and in the log. A test asserts the exit code and the error code. Without
   it, the same case keeps running; a test asserts the process is alive after the deadline.
5. **Release note.** A single-pipeline deployment whose source is still down when the deadline
   passes changes from `/readyz` 200 to 503 on upgrade, and in Kubernetes drops out of its
   Service. The release that ships G1 says this under "Before you upgrade", names the flag that
   lengthens the deadline, and states the 503-only-when-every-pipeline-missed rule.
6. The deadline is configurable and defaults generously (minutes, not seconds; the value is set in
   the implementation PR against the docker-compose quickstart). A test asserts the default value,
   so a change to it is a reviewed diff.
7. The embedded path (`Options.PipelinesDir` empty or `Pipelines.Disabled`): a positive test starts
   an embedded runtime with a pipeline created over the API against an unreachable connector and
   asserts that the runtime does not exit, `Ready` closes, and `ProvisioningErr` is unchanged.

### Edge cases

- **A source that is legitimately slow to become reachable** (Postgres still booting in a compose
  stack). The deadline covers it; recovery keeps retrying after the deadline, and a pipeline that
  reaches running late drops out of the late list and the reason clears. A test covers the
  late-recovering pipeline.
- **A pipeline deliberately provisioned `status: stopped`.** Not counted; a test asserts it.
- **Zero pipelines provisioned** (empty directory). `/readyz` returns 200 — that is how people run
  Conduit as an API server and create pipelines later. A test asserts it.
- **A connector that fails only on its second batch.** Out of scope by criterion 3; do not let the
  implementation widen into runtime supervision.
- **Both engines.** The deadline is measured from the lifecycle service's status reports, so it
  must be implemented and tested against `pkg/lifecycle` and `pkg/lifecycle-poc`.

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
- **Secret leakage.** Connector errors can embed a DSN with a password. `last_error` persists in
  the pipeline store and is exposed over an API that may be reachable, so it is redacted **before
  it is stored**, with the same redaction as logs. A test reads the raw stored value from the
  pipeline store and asserts that a password embedded in a connection URL is absent; a second
  assertion on the API response is not enough on its own.
- **Storage.** `last_error` persists in pipeline state, so it participates in the state format.
  Additive proto fields are safe, but a downgrade must ignore it — this needs an entry in the
  store-compat downgrade test (`tests/upgrade/storecompat/downgrade`).
- **Size.** A connector error can be kilobytes (a stack trace from a WASM processor). Cap it,
  and say so in the field doc.

## G3 — connector settings are not validated against the plugin's spec

### Evidence

`PluginService.ValidateSourceConfig`/`ValidateDestinationConfig` exist
(`pkg/plugin/connector/service.go:189,220`) and are called from the orchestrator's API-create path
(`ConnectorOrchestrator`, `pkg/orchestrator/connectors.go:446-448`) only. Neither checks keys
against the spec: they run a path-confinement guard and then the plugin's own `Configure`.
Provisioning's plugin interface is `NewDispenser` alone (`ConnectorPluginService`,
`pkg/provisioning/interfaces.go:81-83`) and `settings` is `map[string]string`, so a
file-provisioned pipeline accepts `logrepl.slotNmae` silently.

Combined with G1, that is the worst first-run experience available: a typo produces a pipeline
that starts, reports RECOVERING with no reason, and moves nothing.

### Acceptance criteria

1. A file-provisioned connector with an unknown setting key is rejected at provisioning time with
   a coded error naming the key, the connector, the plugin and the file, and a suggested fix: correct
   the key, or list the plugin in `connectors.allow-unchecked-settings` (criterion 7).
2. The error names the closest valid key when one exists within a small edit distance (the
   `fuzzymatch` package already in the tree).
3. A setting with a valid key and an invalid value (non-numeric where an int is required) is
   rejected the same way.
4. Validation runs before any connector is opened, so a bad pipeline costs no external
   connection attempt.
5. `conduit pipelines validate` (offline) rejects the same file with the same error code, so
   `validate` and `run` cannot disagree.
6. **Fail closed when the spec cannot be checked.** If the parameter spec cannot be obtained for
   any reason (the plugin is not in the registry's cache, its specification failed to load when it
   was registered, or it declares no specification), provisioning
   rejects the connector with a coded error naming the connector, the plugin and the file. It never
   provisions unchecked by default. A test covers each of the three causes, and a test asserts that
   a plugin whose spec is present but declares zero parameters is checked (any key is unknown), not
   treated as "no spec".
7. **The unchecked path is a loudly named opt-in**, on the `logrepl.allowWALGap` model: an instance
   flag that lists plugin names (working name `connectors.allow-unchecked-settings=<plugin>,…`),
   empty by default, never a global on/off. With a plugin listed, its connectors provision without
   the check and Conduit logs a warning at every start naming the plugin, the connector and the
   flag. Tests assert the default is empty, that an unlisted plugin is still rejected while
   another is listed, and that the warning is emitted.
8. **Upgrade test.** A pipeline config file with an unknown setting key, which provisions on the
   previous release, fails to provision with criterion 1's code after upgrading to the release that
   ships G3, and provisions when its plugin is listed in `connectors.allow-unchecked-settings`. The
   test runs both releases against the same file and asserts the code and the opt-in path.
9. **Release note.** The release that ships G3 states the change under "Before you upgrade": which
   configs stop provisioning, the error code, how to find affected files beforehand
   (`conduit pipelines validate`), and the opt-in.

### Upgrade path: reject immediately (DeVaris, 2026-12-07)

Rejecting unknown keys breaks the pipeline config contract: a file-provisioned pipeline that every
released build accepts, with a stale or misspelled key, stops provisioning after the upgrade.
CLAUDE.md's deprecation policy (announce, warn, remove, at least two minor versions) would have it
warn for two minors first.

**DeVaris decided on 2026-12-07 to reject immediately, with no warning period**, as an explicit
exception to that policy. The reason: a silently ignored key is not cosmetic. A typo in a setting
such as `logrepl.slotName` or a table filter can change which records move, and the October 2026
rule is to fail closed at a decision point Conduit cannot evaluate rather than continue with a
warning. A warn period would keep the silent case alive for two more minors. The cost is carried by
the coded error's suggested fix, the per-plugin opt-in (criterion 7) and the release note
(criterion 9). The rejection itself is fail-closed, so the break stops a pipeline but cannot lose
or change records.

### Edge cases

- **Standalone plugins.** Validation reads the spec from the registry's cache
  (`PluginService.Resolve`), not by dispensing the plugin (finding 4). The standalone registry
  loads each binary's specification once, when it registers the plugin at startup
  (`Registry.loadSpecifications`, `pkg/plugin/connector/standalone/registry.go`), so validation
  starts no process and opens no connection, and criterion 4 holds for standalone plugins too. A
  test asserts that validating a standalone connector's settings starts no plugin process.
- **Middleware-injected keys.** `sdk.batch.*`, `sdk.schema.*` and DLQ keys are added by the SDK,
  not by the user, and must not be reported as unknown.
- **Forward compatibility.** A config written for a newer connector than the one installed will
  have keys the installed spec lacks. Rejecting is correct, but the message must say "unknown to
  connector X v1.2.3", not "invalid".
- **`conduit migrate kafka-connect` output.** Its emitted pipelines must pass this validation, or
  the migration path breaks. That is a cross-check, not a reason to weaken the gate.

## G4 — `conduit pipelines inspect` has no record tap

### Evidence

The API streams live records (`InspectConnector`), which Connect has no equivalent for.
`conduit pipelines inspect` exists (`cmd/conduit/root/pipelines/inspect.go`) and reports live
status, per-stage state and the DLQ, but its record sample is "a tracked follow-up" (its
`InspectCommand` doc comment). The merged design
(`docs/design-documents/20260708-cli-pipeline-inspect-lint-dryrun.md`) specifies that sample as a
**bounded** `--records N`. Until it ships, the best differentiator in the comparison is invisible
to anyone not writing a gRPC client.

### Acceptance criteria

1. `conduit pipelines inspect <pipeline> --records N` prints at most N in-flight records per
   inspectable stage, one JSON object per line, then exits 0. A test with a generator source
   asserts the count and that the process exits.
2. The wait is bounded: if fewer than N records arrive within a timeout (a flag with a default set
   in the implementation PR), the command prints what it has, says how many it got, and exits 0. A
   test with an idle source asserts it exits within the timeout plus a small margin.
3. A pipeline or connector that does not exist, or a pipeline that is not running, exits non-zero
   with a stable coded error, without waiting for the timeout. A test asserts each code.
4. `--json` puts the records in the command's existing JSON output; the human output prints them
   after the status view.
5. A slow consumer (`| head -1`) does not stall the pipeline. This is already true because the
   inspector drops records for a full session buffer and meters it; the criterion is a regression
   test asserting the pipeline keeps delivering and `Session.Dropped` increases.
6. Documented in the CLI reference and in `llms.txt`, with a worked example.

### Edge cases

- **Inspecting a connector carrying sensitive payloads.** The command prints records verbatim,
  which is its purpose. The docs say so plainly, and records are printed only when `--records` is
  given.
- **Two inspectors on one connector.** Both get records; a test attaches two sessions and asserts
  each receives records.
- **API token.** The command uses the same token handling as the rest of `conduit pipelines`; a
  test asserts an unauthenticated call fails with the existing auth error code.

## G5 — no lag metric

### Evidence

No lag or LSN-position metric is registered in `pkg/foundation/metrics/measure/measure.go` (the
comparison counted 24 `conduit_*` registrations on 2026-11-28; the count has grown since, still
with none for lag). Connect exposes lag through JMX only, so this is a chance to be better rather than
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

## G6 — no native pause/resume

### Evidence

`proto/api/v1/api.proto` has `StartPipeline` (`:513`), `StopPipeline` (`:543`) and
`UpdatePipeline` (`:437`). No pause, no resume. Connect has `PUT …/pause` and `…/resume`, which
keep the tasks assigned.

Conduit's KC REST listener has those endpoints since v0.23 (#3558, #3567), and its `pause` is a
graceful stop of the pipeline, with "paused" recorded in the KC REST connector record
(`Server.halt`, `pkg/kcrest/lifecycle.go:103-133`). Over the native API, CLI and MCP a paused
pipeline looks like a user-stopped one.

### Proposed change

`PausePipeline` and `ResumePipeline` over the existing graceful `StopAndWait` and `Start` paths,
with the stop reason `STOPPED_REASON_PAUSED`. No new `pipeline.Status` value is persisted: a paused
pipeline is stored as user-stopped, which every released build already reads as "do not
auto-start" (`Service.Init` starts only `StatusSystemStopped`). Pause is a stop that says why, not
a new engine state, so connector resources are released exactly as on stop.

### Acceptance criteria

1. `PausePipeline` goes through the same graceful stop as `StopPipeline`: sources stop reading,
   in-flight records drain to the destination and are acked, positions are checkpointed.
   `ResumePipeline` restarts from that checkpoint. An integration test asserts no record is lost
   or skipped across pause and resume.
2. The persisted `pipeline.Status` after a pause is a value released builds already know. A
   store-compat test asserts the stored status bytes after pause equal those after a user stop.
3. After a Conduit restart, a paused pipeline is not started, and `ResumePipeline` resumes it from
   its checkpoint. A test asserts both. Whether the `PAUSED` reason itself survives a restart is
   decided in G6's design doc; if it does, it is an additive stored field with a downgrade entry in
   `tests/upgrade/storecompat/downgrade`, and a test asserts an older build reads the pipeline as
   user-stopped.
4. `kill -9` **mid-drain during the pause transition** loses nothing (invariants 1–5 hold) and
   re-delivers at most what at-least-once allows. A case in `tests/chaos` kills between the pause
   request and the drain completing, restarts, resumes, and verifies every record.
5. KC REST `pause` and `resume` call the same path, and `GET /connectors/{name}/status` agrees with
   the native API on whether a pipeline is paused. A test drives pause over one surface and reads
   it from the other.
6. CLI verbs with `--json`; stable error codes for pausing a stopped or already-paused pipeline
   and resuming a running one. A test asserts each code.
7. Built and tested against both `pkg/lifecycle` and `pkg/lifecycle-poc`.

### Edge cases

- **Pause while a stop is already draining.** Rejected with a coded error, not queued.
- **WAL retention.** A paused Postgres source has released its replication connection but the slot
  still exists, so the upstream accumulates WAL exactly as when stopped. A long pause can fill the
  primary's disk. The docs state it, and the G5 lag metric makes it visible — which is why G5
  precedes G6.
- **Pause during a snapshot.** Behaves exactly as a stop during a snapshot does today; the design
  doc states what that is, with a test, so resume never has to reason about a half-snapshot it was
  not told about.
- **Pause with a DLQ mid-window.** The nack window must not be silently reset; a test asserts the
  window state across pause and resume.

## G7 — no way to reset a source position

### Evidence

Nothing in the API writes `SourceState.position` (`message SourceState`, `proto/api/v1/api.proto:147-148`). Replay today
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
3. The operation is recorded durably — when, from what position to what position, and which
   surface the request came in on (CLI, API, MCP) — and is visible in the API, because this is the
   one action that can silently create data loss. There is no identity model in the engine, so the
   record does not claim to say who.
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
- No single-engine implementation. Until the arch-v2 flip, every item that touches the engine (G1,
  G2, G6, G7) is built and tested in both `pkg/lifecycle` and `pkg/lifecycle-poc`. Its estimate
  counts both, and an item that cannot be built in both is deferred rather than shipped in one.
- No new config DSL, and no expression language in any of the above.
- Does not close the config-size gap (21 vs 20 values, from the comparison's count), because there
  is nothing to close: the comparison found parity, and inventing a terser format would be a cost with no user.
- Does not add clustering, leader election or a control plane. Pause/resume is per-instance.

## Open questions, and their answers

All four are now answered. They are kept rather than deleted so the reasoning is recoverable
without reading the review threads.

1. **Is G1's "exit non-zero when every pipeline failed to start" the right default?** **No.** G1's
   section now states the replacement.
   Answered by the revision-2 re-specification: the mechanism was unsatisfiable anyway
   (`config.go:579` sets `MaxRetries = InfiniteRetriesErrRecovery`, and the give-up branch at
   `pkg/lifecycle/service.go:460` is gated on exactly that, so recovery never gives up at shipped
   defaults), and process exit in Kubernetes buries a config error under `CrashLoopBackOff`
   instead of surfacing it. A named startup-readiness deadline drives `/readyz` with a coded
   reason; exit is a separate, explicit opt-in.
2. **Should G2's fields be a sub-reason enum rather than free text?** **Enum plus free text.** The
   enum is what an operator and an agent can branch on; the free text is what a human debugs
   with. The redaction criterion asserts on the **on-disk store value**, not the API response,
   because `last_error` persists and redacting at the API boundary writes the password to disk.
3. **Is G5's definition (LSN bytes) what operators want, or seconds?** **LSN bytes**, published in
   the ADR. Seconds require a clock the engine does not have and a source-side timestamp the
   protocol does not carry; a wrong-by-skew number in an alert is worse than an honest byte count.
   Seconds can be derived later by whoever owns both clocks.
4. **Is G7 worth building at all before a replay/backfill verb exists?** **No** (DeVaris,
   2026-11-29). It is the wrong shape for the need: a Debezium operator sends an
   incremental-snapshot signal, they do not reset offsets. v0.24 already places this inside the
   replay/backfill verbs, and building the raw position-reset first means shipping a deliberate
   invariant-2 violation as a user-facing verb and then deprecating it. Design spike only.

### What still needs a decision

Nothing in G1–G7. The open item is one layer out, and it is a spend rather than a design:

- **The AWS re-measure.** `results-arch-v2-capacity.md` holds the only harness-qualified numbers,
  and it was measured with destination batching off on both layers, with postgres v0.21.1 — before
  v0.21.2's two fixes (#3425) landed, which the one available AWS CPU profile attributes
  **34.5%** of cumulative CPU to (`updateAvroSchema` 22.09%, `position.ParseSDKPosition` 12.51%).
  A re-measure needs its own ceiling arm, a dedicated worktree, the provenance guard, and an arm
  with `CONDUIT_BATCH_SIZE` set so arch-v2's batching path is measured end-to-end for the first
  time. Until that runs, no claim in this plan about Conduit's throughput relative to Kafka
  Connect should be published.
