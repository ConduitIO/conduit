# Developer and operator experience of the same CDC pipeline: Conduit vs Kafka Connect + Debezium

Measured 2026-11-28 against `main` at `b3bd678b3`. Since then, Conduit's Kafka Connect REST listener
(#3558, #3567) answers `PUT /connectors/{name}/pause` and `/resume`; its pause is a graceful stop of the
pipeline, not a Connect-style pause, and the native API still has no pause. The counts below are as
measured on that date.

## Summary

This is a count, not an argument. It compares what a developer has to write, run, learn and reach for to
operate **one Postgres logical-replication CDC pipeline into a Kafka topic**, on Conduit and on Kafka
Connect + Debezium, using the two configurations that already exist in this repository for the v0.21 CDC
parity benchmark. Both sides capture the same table over the same `pgoutput` wire protocol with the initial
snapshot disabled, so the pipelines are comparable.

**No throughput or latency numbers appear here.** Those come from `benchi` and live in
`benchi/v021-cdc-parity/results*.md`. Nothing in this document is evidence about speed, and nothing here
should be cited as such.

The headline result is not the one the framing invites. At the level of the pipeline definition the two
systems are a **tie** — 21 config values on Conduit, 20 on Debezium — and for a Postgres→Kafka pipeline
the container count is a tie too (2 and 2). Conduit's measurable advantages are in the layers _around_ the
pipeline: no worker configuration, no coordination substrate, no broker when neither endpoint is a broker,
offline config validation. Conduit's measurable losses are in **operational verbs**: it has no pause/resume,
no lag surface, and no way to reset a source position, all three of which Connect has.

Risk tier: Tier 2 (documentation that a Tier 2 plan rests on; no code, no CI, no data path).

## Context

Checked against `main` (`b3bd678b`). Every count below names the file and lines that produced it and, where
a count came from a command, the command. Claims about Conduit are taken from the code in this repository.
Claims about Kafka Connect and Debezium are taken from the configuration in this repository where that
configuration settles the question, and are explicitly marked **[docs]** where they come from the documented
behaviour of the pinned images (`quay.io/debezium/connect:3.2`, `apache/kafka:4.0.0`) instead.

The two configurations compared:

| side | pipeline definition | runtime definition |
| --- | --- | --- |
| Conduit | `benchi/v021-cdc-parity/pipelines/conduit-kafka.yml` | `benchi/v021-cdc-parity/tools/compose-conduit-kafka.yml` |
| Connect + Debezium | the connector registration JSON inline at `benchi/v021-cdc-parity/bench.yml:293` | `benchi/v021-cdc-parity/tools/compose-connect-kafka.yml`, `benchi/v021-cdc-parity/tools/connect.Dockerfile` |

Compose files are harness scaffolding and are excluded from the configuration-size count, but they are the
only place the runtime surface and the worker configuration are written down, so metrics 2 and 3 read them.

## Counted metrics

| metric | Conduit | Connect + Debezium |
| --- | --- | --- |
| Pipeline/connector config values (leaf scalars) | **21** (19 without the optional `name`/`description`) | **20** |
| Pipeline/connector config lines | **28** non-comment non-blank YAML lines | **24** lines pretty-printed (1 line as authored) |
| Pipeline/connector config files | **1** | **1** document (inline in a shell heredoc) |
| Additional worker/instance config values | **3** CLI flags, 1 of them pipeline-related | **12** worker settings |
| Processes/containers for Postgres→Kafka | **2** (engine + the destination broker) | **2** (worker + broker) |
| Processes/containers for Postgres→Postgres | **1** | **2** (broker is structural) |
| Internal coordination topics | **0** | **3** |
| Separate plugin install step for this pipeline | **no** (connectors compiled in) | **no** (bundled in the Debezium image) |
| Distinct config formats a developer must know | **2** | **3** (**4** to get metrics) |
| Config errors rejected before any record moves | pipeline structure, instance config — but **not fatal by default** | connector config, synchronously at registration **[docs]** |
| Pause / resume a running pipeline | **absent** | `PUT …/pause`, `PUT …/resume` **[docs]** |
| Read CDC lag from the engine | **absent** | **absent in this config**; JMX MBean exists **[docs]** |
| Reset a source position (replay) | **absent** | `DELETE …/offsets`, `PATCH …/offsets` **[docs]** |
| Stream live records out of a running pipeline | **present** (`InspectConnector`) | **absent** |
| Validate the config without a running server | **present** (`validate`, `lint`, `dry-run`) | **absent** (REST validate needs a live worker) **[docs]** |

## 1. Configuration size

### Conduit

`benchi/v021-cdc-parity/pipelines/conduit-kafka.yml` lines 20–49 are the whole pipeline: `version`, one
pipeline with `id`/`status`/`name`/`description`, a `builtin:postgres` source with 7 settings (lines 34–40),
and a `builtin:kafka` destination with 3 settings (lines 47–49).

```console
$ grep -vcE '^\s*(#|$)' benchi/v021-cdc-parity/pipelines/conduit-kafka.yml
28
```

Three of those 28 lines are the folded continuation of `description:` (lines 26–28), and four are container
keys (`pipelines:`, `connectors:`, and two `settings:`). Counting leaf scalars instead of lines:

```console
$ python3 -c "
import yaml
d=yaml.safe_load(open('benchi/v021-cdc-parity/pipelines/conduit-kafka.yml'))
def leaves(o):
    if isinstance(o,dict): return sum(leaves(v) for v in o.values())
    if isinstance(o,list): return sum(leaves(v) for v in o)
    return 1
print(leaves(d))"
21
```

`name` (line 24) and `description` (lines 25–28) are not required, so the floor for this pipeline is 19
values in 1 file.

### Connect + Debezium

The registration document is one JSON object, authored as a single line inside a heredoc in the
`register-connect-kafka-connectors` step (`benchi/v021-cdc-parity/bench.yml:277–297`, the JSON itself at
line 293):

```console
$ sed -n '293p' benchi/v021-cdc-parity/bench.yml | python3 -c "
import sys,json
d=json.loads(sys.stdin.read().strip())
print('values:', len(d)-1+len(d['config']))
print('lines pretty-printed:', len(json.dumps(d,indent=2).splitlines()))"
values: 20
lines pretty-printed: 24
```

20 values: `name`, plus 19 keys under `config` — `connector.class`, five `database.*`, `topic.prefix`,
`table.include.list`, `plugin.name`, `slot.name`, `publication.name`, `publication.autocreate.mode`,
`snapshot.mode`, `tombstones.on.delete`, `heartbeat.interval.ms`, and four converter keys.

`tasks.max` is **not** set on this connector, unlike the sink connectors in the other arms
(`bench.yml:193`, `:227`, `:263`), so it takes its default.

### The worker configuration is where the counts diverge

Conduit's instance configuration for this arm is one command line
(`tools/compose-conduit-kafka.yml:67`): `--pipelines.path`, `--api.http.address`, `--api.grpc.address` — 3
flags, of which only `--pipelines.path` concerns the pipeline. The other two exist because Conduit refuses
to start with a network-reachable, tokenless API (see metric 4).

Connect's worker configuration is 12 settings (`tools/compose-connect-kafka.yml:52–63`): the bootstrap
servers, a `GROUP_ID`, three internal-topic names, three replication factors for them, and four converter
settings. In a non-container deployment this is `connect-distributed.properties`. None of it describes the
pipeline; all of it is required before the pipeline can exist.

**Total user-authored config values for this pipeline: Conduit 21 + 3 = 24; Connect 20 + 12 = 32.**

Note also that converter configuration is written **twice** on the Connect side — at the worker
(`compose-connect-kafka.yml:60–63`) and again per-connector (`bench.yml:293`). The per-connector values win,
so the worker's four are dead config in this arm. The duplication is not an error in the harness; it is how
the two scopes overlap.

## 2. Runtime surface

### Conduit

`tools/compose-conduit-kafka.yml` declares 2 services (lines 17, 43): `kafka` and `conduit`.

- `kafka` — **the destination**. Required only because the pipeline's sink is a Kafka topic. The file's
  header comment states this directly: "This arm needs a Kafka broker to produce into, so the tool compose
  brings one up" (lines 7–8).
- `conduit` — one process. It holds the pipeline, the source and destination connectors, the HTTP and gRPC
  APIs, the web UI and the state store.

**No broker is required for Conduit as infrastructure.** The proof is in the same directory:
`tools/compose-conduit-pg.yml` declares exactly 1 service (`conduit`, line 12) for the Postgres→Postgres
arm, with no broker at all.

**No separate schema registry.** `pkg/conduit/config.go:525` sets `cfg.SchemaRegistry.Type =
SchemaRegistryTypeBuiltin` as the default, so the registry runs in-process. This matters for this pipeline
because the Postgres source's `logrepl.withAvroSchema` ships `true` and is left at its default here
(`benchi/v021-cdc-parity/README.md:167–171`), so schemas really are being registered — into the in-process
registry, not a fourth container.

**No separate worker, no state store.** `pkg/conduit/config.go:482–483` defaults `cfg.DB.Type` to `badger`
with the store at `<basePath>/conduit.db`: an embedded KV in the same process.

**No plugin install step.** `builtin:postgres` and `builtin:kafka` are compiled into the binary —
`pkg/plugin/connector/builtin/registry.go:46,48` register `conduit-connector-kafka` and
`conduit-connector-postgres` directly.

### Connect + Debezium

`tools/compose-connect-kafka.yml` declares 2 services (lines 23, 44): `kafka` and `connect`.

- `kafka` — serves **two** roles. It is the destination (Debezium's producer writes
  `cdcparitykafka.public.bench_source_i`), and it is the Connect cluster's own storage and coordination
  substrate: `CONFIG_STORAGE_TOPIC`, `OFFSET_STORAGE_TOPIC` and `STATUS_STORAGE_TOPIC`
  (`compose-connect-kafka.yml:54–56`) are 3 internal topics, and `GROUP_ID` (line 53) names the consumer
  group the worker joins. That second role is why `tools/compose-connect-pg.yml` still declares a broker
  (line 20) for the Postgres→Postgres arm, where no endpoint is Kafka.
- `connect` — the worker process. One JVM.

**No plugin install step for this pipeline either.** `tools/connect.Dockerfile:4–5` records that
`quay.io/debezium/connect:3.2` "ships the Debezium source/sink connectors on its plugin path
(/kafka/connect)". The 20 non-comment lines in that Dockerfile install the file, JDBC and S3 sinks for the
_other_ arms (lines 1–2, 7–27); the connect-kafka arm needs none of them. A Connect deployment using a
connector that is not in the base image does need a plugin-path step — that is what the rest of the
Dockerfile demonstrates — but it is not a cost of this pipeline, and claiming it as one would be wrong.

Both sides build a local image in this harness (`image: conduit-bench:v021-cdc-parity` with
`pull_policy: never`, `compose-conduit-kafka.yml:44–47`; `image: connect-debezium:3.2`,
`compose-connect-kafka.yml:48–50`), so image-building is not a differentiator here.

### Summary of metric 2

| | Conduit | Connect |
| --- | --- | --- |
| Postgres→Kafka: containers | 2 | 2 |
| of which exist only to serve the engine itself | 0 | 0 (the broker is shared with the destination role) |
| Postgres→Postgres: containers | 1 | 2 |
| internal topics | 0 | 3 |
| coordination/group membership | none | consumer group (`GROUP_ID`) |

The container count is a tie for this pipeline. The difference is structural, not numeric: Connect's broker
is load-bearing for Connect regardless of where the data goes, Conduit's is not.

## 3. Distinct config languages and formats

### Conduit — 2

1. **Pipeline YAML**, versioned. `pipelines/conduit-kafka.yml:20` declares `version: "2.2"`; the parser for
   that version is `pkg/provisioning/config/yaml/v2`.
2. **CLI flags / environment variables** for instance config. `tools/compose-conduit-kafka.yml:67` uses the
   flag form; `pkg/conduit/config.go:351` shows the flag/`mapstructure` pairing (`--pipelines.exit-on-degraded`
   / `exit-on-degraded`) that gives every flag an environment equivalent.

Connector settings are dotted string keys _inside_ the YAML (`logrepl.slotName`,
`logrepl.publicationName`, `logrepl.autoCleanup`, lines 38–40), and the type is `map[string]string`
(`pkg/provisioning/config/yaml/v2/model.go:93`). A developer has to learn the namespace, but not a second
syntax.

### Connect + Debezium — 3, or 4 to get metrics

1. **Connector config JSON**, flat dotted keys, all values strings (`bench.yml:293`).
2. **Java fully-qualified class names as config values.** `io.debezium.connector.postgresql.PostgresConnector`
   and `org.apache.kafka.connect.json.JsonConverter` at `bench.yml:293`;
   `io.confluent.connect.s3.format.json.JsonFormat` and
   `io.confluent.connect.storage.partitioner.DefaultPartitioner` at `bench.yml:263`. These are not
   free-form: a typo is only discoverable by the worker's classloader.
3. **Worker properties**, as an env-var dialect — and this arm uses **two prefixing conventions in the same
   12-line block**: `KEY_CONVERTER` and `VALUE_CONVERTER` (`compose-connect-kafka.yml:60–61`) alongside
   `CONNECT_KEY_CONVERTER_SCHEMAS_ENABLE` and `CONNECT_VALUE_CONVERTER_SCHEMAS_ENABLE` (lines 62–63). The
   bare names are the Debezium image's own launch-script variables; the `CONNECT_`-prefixed form is the
   generic Kafka Connect Docker mapping of `key.converter.schemas.enable` **[docs]**. Both work; which one a
   given setting needs is not derivable from the setting.
4. **JMX object names**, if you want the engine's own metrics. Not configured in this harness — no JMX port
   or `KAFKA_JMX_*` variable appears in `compose-connect-kafka.yml` — so Debezium's connector metrics are
   unreachable in this arm. Reaching them requires learning MBean object names, a fourth format **[docs]**.

## 4. Failure surface: what is rejected at startup, what waits for runtime

### Conduit

Rejected before Conduit serves anything, with a coded error:

- **Instance config.** `pkg/conduit/config.go` fails `Validate` on a malformed
  `api.http.allowed-hosts` entry (lines 605, 611), on `api.token_required` when the HTTP or gRPC API is bound
  to a non-loopback address with no token configured (line 630; the code is registered at
  `pkg/http/apisec/codes.go:22–25` — "Conduit refuses to serve an unauthenticated API to the network"), on an
  invalid `processors.egress.allow` (line 718), and on error-recovery values that cannot hold (lines 773, 779).
  This guard is why `compose-conduit-kafka.yml:67` pins both API addresses to loopback, and the file's own
  comment (lines 56–66) records that an earlier run of this harness lost every Conduit arm to
  `code: api.token_required`. The guard worked exactly as designed; it was still a startup failure a user had
  to diagnose.
- **Pipeline file structure.** `pkg/provisioning/config/validate.go:42` onwards: missing `id`, over-length
  `id`/`name`/`description`, a `status` that is neither `running` nor `stopped`, a connector with no `id`,
  no `plugin` or no `type`. Each error carries a code, a JSON-pointer `configPath` and a suggested fix; some
  carry a machine-appliable `Fix` that `conduit pipelines repair` can apply.
- **Duplicate pipeline IDs** across files (`pkg/provisioning/service.go:219`, `ErrDuplicatedPipelineID`).
- **YAML shape.** The parser reports unrecognized struct fields and version fallbacks as located warnings
  (`pkg/provisioning/config/yaml/parser.go:291` handles `*yaml.UnknownFieldError`; `:247`, `:255` the version
  fallback), surfaced by `conduit pipelines lint` and escalated to a failure with `--strict`
  (`cmd/conduit/root/pipelines/lint.go:49`).

And all of it can be checked **offline, before anything starts**: `conduit pipelines validate` (errors),
`conduit pipelines lint` (errors + advisory warnings), `conduit pipelines dry-run` (errors + the enriched
graph `conduit run` would load, plus a check that referenced builtin plugins exist —
`cmd/conduit/root/pipelines/dry_run.go:71–81`). All three are documented as never contacting a running
Conduit.

Only discovered at runtime:

- **Every connector setting value, and every misspelled setting key.** `settings` is `map[string]string`
  (`pkg/provisioning/config/yaml/v2/model.go:93`), so `logrepl.slotNmae` is a perfectly valid YAML mapping
  entry and the `UnknownFieldError` path above never sees it. The plugin-side validators
  `ValidateSourceConfig` / `ValidateDestinationConfig` exist (`pkg/plugin/connector/service.go:150`, `:181`)
  but are called **only from the orchestrator's API-create path**
  (`pkg/orchestrator/connectors.go:287–289`). The provisioning service's view of the plugin service is a
  one-method interface — `NewDispenser` only (`pkg/provisioning/interfaces.go:81–83`) — so the file-provisioned
  path does not validate settings against the plugin's parameter spec. A wrong `url`, a table that does not
  exist, a slot name that collides, a misspelled setting key: all of these surface when the connector is
  configured and opened.
- **The failure is not fatal by default.** `pkg/conduit/runtime.go:1739–1757`: when
  `ProvisionService.Init` returns an error, Conduit logs each error (`cerrors.ForEach`) and continues —
  it only returns and shuts down when `Config.Pipelines.ExitOnDegraded` is set. That flag is a plain `bool`
  (`pkg/conduit/config.go:351`) and `DefaultConfigWithBasePath` never assigns it, so it defaults to `false`.
  The same holds one step later for pipelines that fail to _start_: `runtime.go:1759–1764` logs
  `lifecycleService.Init`'s errors and returns `nil`. **At shipped defaults, `conduit run` with a broken
  pipeline stays up, serves its API, and moves no records.** The error is in the log; nothing in the process's
  exit status or health carries it.

### Connect + Debezium

Rejected at registration: `POST /connectors` runs the connector's own `validate()` and returns HTTP 400
with per-field error messages when configuration is invalid; `PUT /connector-plugins/{class}/config/validate`
is the standalone pre-check **[docs]**. This is a genuine structural advantage: the connector's own
validator — which knows every valid key and every value constraint — runs synchronously before the connector
is accepted, which is precisely what Conduit's file path does not do.

Only discovered at runtime on the Connect side: the database being reachable and the replication slot being
creatable (a credential or privilege problem fails the task, not the registration), and anything a converter
or a transform does to a record shape.

One harness note, not a property of Connect: the registration step at `bench.yml:281–297` runs
`wget -q -O- --post-file=…` inside a `run: |` block with no `set -e` and no exit-status check, so a 400 from
Connect would be swallowed and the step would print `connect-kafka connectors registered (N=$N)` anyway. The
validation happens; this harness does not read the answer.

## 5. Operational verbs

### Conduit

Pipeline lifecycle, from `proto/api/v1/api.proto` and `cmd/conduit/root/pipelines/`:

| verb | CLI | HTTP |
| --- | --- | --- |
| start | `conduit pipelines start PIPELINE_ID` (`start.go:55`) | `POST /v1/pipelines/{id}/start` (`api.proto:513–514`) |
| stop (graceful drain) | `conduit pipelines stop PIPELINE_ID` (`stop.go:69`) | `POST /v1/pipelines/{id}/stop` (`api.proto:543–547`) |
| stop (immediate) | `conduit pipelines stop PIPELINE_ID --force` (`stop.go` `Force` flag) | same endpoint, `force` in the body |
| live status | `conduit pipelines inspect PIPELINE_ID` (`inspect.go:105`) | `GET /v1/pipelines/{id}` (`api.proto:416–418`) |
| static config | `conduit pipelines describe PIPELINE_ID` (`describe.go:116`) | `GET /v1/pipelines/{id}` |
| list | `conduit pipelines list` (`list.go:51`) | `GET /v1/pipelines` (`api.proto:375–377`) |
| stream live records | — | `InspectConnector` (streaming, `api.proto:840`), `InspectProcessorIn`/`Out` (`:1095`, `:1102`) |
| deploy/apply a config change | `conduit pipelines apply` / `deploy` (`apply.go:73`, `deploy.go:85`) | `PlanPipeline` / `ApplyPipeline` (`api.proto:610`, `:625`) |
| DLQ config | — | `GET`/`POST /v1/pipelines/{id}/dead-letter-queue` (`api.proto:576–583`) |

`stop` is graceful by default and `--force` is documented as behaving like a crash rather than a data-loss
escape hatch, because positions are crash-safe and delivery is at-least-once (`stop.go`, the `Force` field
comment). Start-after-stop resumes from the stored position; `GET /v1/connectors/{id}` exposes
`SourceState.position` (`api.proto:147–149`) as opaque bytes.

**Pause/resume: absent.** The RPC list in `api.proto` has `StartPipeline` and `StopPipeline` and nothing
between them. A stop drains and tears down connectors; it is not a pause.

**Lag: absent.** The metric registry (`pkg/foundation/metrics/measure/measure.go`) registers 24 `conduit_*`
metrics — pipeline status, connector/DLQ record and error counters, byte histograms, execution-duration
timers, funnel flush counters — and **no lag, LSN or watermark metric**. Counted with
`grep -cE 'metrics\.New(Labeled)?(Gauge|Counter|Histogram|Timer)\("conduit_' pkg/foundation/metrics/measure/measure.go`
(10, name inline) plus `grep -cE '^\s+"conduit_' …` (14, name on the following line). The `SourceState.position` bytes are
an opaque serialized position, not an LSN you can subtract from `pg_current_wal_lsn()` without decoding it.

**Replay / position reset: absent.** No RPC in `api.proto` writes a connector position. `UpdateConnector`
(`:922`) takes config; `pipelines repair` (`repair.go:82`) repairs config files. There is no verb that says
"re-read from here".

Beyond the pipeline verbs, Conduit has two things with no Connect analogue in this configuration: the
streaming `InspectConnector` (watch real records flow through a running connector) and the offline
`validate`/`lint`/`dry-run`/`repair` family.

### Connect + Debezium **[docs for every endpoint below]**

Against a Kafka 4.0.0 worker:

| verb | endpoint |
| --- | --- |
| pause | `PUT /connectors/{name}/pause` |
| resume | `PUT /connectors/{name}/resume` |
| stop (release tasks, keep offsets) | `PUT /connectors/{name}/stop` |
| status, per task | `GET /connectors/{name}/status` |
| restart | `POST /connectors/{name}/restart?includeTasks=true&onlyFailed=true` |
| read offsets | `GET /connectors/{name}/offsets` |
| **alter offsets (replay)** | `PATCH /connectors/{name}/offsets` |
| **reset offsets (full re-read)** | `DELETE /connectors/{name}/offsets` |
| config | `GET`/`PUT /connectors/{name}/config` |
| validate config, no connector created | `PUT /connector-plugins/{class}/config/validate` |

Offset alter/reset require the connector to be stopped first, and the offset format is connector-specific.
The validate endpoint still needs a running worker, so it is not an offline check the way
`conduit pipelines validate` is.

**Lag in this configuration: also absent.** Debezium's streaming metrics
(`MilliSecondsBehindSource`, `LastEventLSN` on the `debezium.postgres:type=connector-metrics,context=streaming`
MBean) are JMX-only **[docs]**, and `compose-connect-kafka.yml` configures no JMX exporter or port. So in the
configuration that is actually committed here, neither side can answer "how far behind am I?" from the
engine.

### How the harness actually measures lag — and what that says

Both arms get their lag from **Postgres**, not from either engine.
`benchi/v021-cdc-parity/scripts/wal-sample.sql:24–30` samples, once a second, per replication slot:

```sql
SELECT 'slot',
       (extract(epoch from clock_timestamp()) * 1000)::bigint,
       COALESCE((pg_current_wal_lsn() - confirmed_flush_lsn)::bigint, 0),
       slot_name,
       COALESCE(active_pid, 0)
FROM pg_replication_slots
ORDER BY slot_name;
```

The file's own comment states the interpretation: "A slot whose lag grows is not keeping up with the WAL"
(lines 15–17). That the benchmark had to go to the database for this — identically for both engines — is the
honest answer to "how do you inspect lag": for Postgres CDC you query `pg_replication_slots`, on either
system. Conduit's gap is that it offers nothing better; Connect's gap is that its something-better is behind
JMX and unconfigured here.

## Where Conduit is worse or incomplete

Stated at the same prominence as the wins, because a comparison that only finds wins is worthless.

1. **No pause/resume.** Connect has `PUT /connectors/{name}/pause` and `/resume`, which hold the connector's
   assignment and offsets while stopping consumption. Conduit's only lever is stop (drain and tear down) and
   start. `api.proto`'s pipeline RPC list (lines 375–625) has no pause. For an operator throttling a
   downstream system during an incident, "stop and restart the pipeline" is a bigger hammer than "pause".

2. **No way to reset or alter a source position.** Connect has `DELETE /connectors/{name}/offsets` and
   `PATCH /connectors/{name}/offsets`. Conduit has no equivalent RPC — nothing in `api.proto` writes
   `SourceState.position`. Re-reading from a chosen point means deleting and recreating the connector (and
   its replication slot), with all the correctness questions that raises. This is the single clearest
   functional loss in the comparison.

3. **No lag metric.** 24 `conduit_*` metrics in
   `pkg/foundation/metrics/measure/measure.go` and not one of them is lag. Debezium at least _has_ the
   number (behind JMX). An operator asking "is my CDC pipeline keeping up?" has to query the source database.

4. **Connector settings are not validated against the plugin's parameter spec on the file-provisioned
   path.** The validators exist (`pkg/plugin/connector/service.go:150`, `:181`) but only the API-create path
   calls them (`pkg/orchestrator/connectors.go:287–289`); provisioning's plugin interface is `NewDispenser`
   alone (`pkg/provisioning/interfaces.go:81–83`), and `settings` is `map[string]string`
   (`…/yaml/v2/model.go:93`), so a misspelled setting key is silently accepted. Connect validates every
   connector config key synchronously at registration **[docs]**. `conduit pipelines dry-run` resolves plugin
   _names_ but not plugin _parameters_ (`dry_run.go:71–81`) — closing this is a concrete, bounded
   improvement.

5. **`conduit run` does not fail on a broken pipeline by default.** `runtime.go:1739–1757` and `:1759–1764`
   log and continue; `ExitOnDegraded` defaults to `false` (`config.go:351`, never set in
   `DefaultConfigWithBasePath`). A container that starts, stays up, serves a healthy-looking API
   and moves no records is a worse default than Connect's, where a bad registration returns 400 to the
   caller. The flag exists; the default is the problem.

6. **The configuration-size win does not exist at the pipeline level.** 21 values against 20. Any claim that
   Conduit needs dramatically less configuration for a CDC pipeline is false on these two files. The real
   win is the 12 worker settings and the 3 internal topics Conduit does not have, which is a different and
   smaller claim.

7. **The container-count win does not exist for Postgres→Kafka.** 2 and 2. It appears only when neither
   endpoint is a broker (`compose-conduit-pg.yml`: 1 service; `compose-connect-pg.yml`: 2).

8. **Conduit's startup guards can cost a whole run.** `compose-conduit-kafka.yml:55–64` documents that three
   guards landed after the harness was written and that `api.token_required` took out every Conduit arm of
   the 2026-11-28 run while the Debezium arms were unaffected. Failing closed is correct. It is also a DX
   cost that should be counted, not waved away: the guard's error has to be good enough that nobody loses a
   run to it twice.

9. **No `conduit connectors inspect` on the CLI.** Record streaming is a real Conduit advantage, but it is
   reachable only over gRPC/HTTP and the built-in UI — `cmd/conduit/root/connectors/` has `list`, `describe`,
   `install`, `uninstall`, `audit`, `bundle`, `new`, and no `inspect`. The best thing Conduit has that
   Connect does not is the thing with no CLI verb.

10. **No connector-level parallelism knob.** Connect's `tasks.max` is a per-connector field (used at
    `bench.yml:193`, `:227`, `:263`; not set on the Debezium source at `:293`). Conduit's `workers` field is
    on processors, not connectors (`…/yaml/v2/model.go:103`). For Debezium Postgres this is near-moot — one
    replication slot is one stream — but the knob's absence is real for other connectors.

## What this does not measure

- **Throughput, latency, resource use, or any performance property.** Deliberately out of scope. Those live
  in `benchi/v021-cdc-parity/results.md`, `results-arch-v2.md` and `results-arch-v2-capacity.md`, measured by
  `benchi` with ground-truth record counts. Nothing in this document supports a speed claim in either
  direction.
- **Correctness or delivery semantics.** Whether either side can drop, duplicate or reorder a record under
  failure is a different investigation. This document counts config and verbs; it does not verify an
  invariant. The `tests/chaos` suite and `benchi/v021-cdc-parity/README.md`'s equivalence notes are the
  relevant surfaces.
- **The initial snapshot.** Both configurations set `snapshotMode`/`snapshot.mode` to `never`
  (`pipelines/conduit-kafka.yml:37`, `bench.yml:293`). Snapshot configuration, restart and resume are a large
  part of real CDC DX and are entirely untouched here.
- **Schema handling as experienced by a consumer.** Conduit's source runs with `logrepl.withAvroSchema` at
  its shipped `true` against the in-process registry; Debezium here runs schemaless JSON with
  `schemas.enable: false`. The wire formats differ, which is recorded as a deliberate non-equivalence in
  `README.md:167–171`. Comparing schema-evolution DX would need a configuration that does not exist in this
  repo, plus a real Confluent Schema Registry container for the Connect side.
- **Multi-table, multi-connector and scale-out operation.** Everything above is the committed `TABLES=1`
  single-pipeline case. Connect's group membership and task rebalancing — the thing its broker dependency
  buys — is not exercised at one table, and Conduit's partition-claims work is not in this comparison.
- **Day-two operations.** Upgrades, version skew between worker and connector, secret rotation, RBAC,
  multi-tenancy, HA and failover. None of it is in either configuration.
- **Documentation and first-run experience.** No time-to-first-pipeline was measured, nothing was installed
  and nothing was run. This is a reading-and-counting exercise over committed files.
- **Connect behaviour not settled by these files.** Every REST endpoint and every JMX MBean named above is
  marked **[docs]**: taken from the documented behaviour of `apache/kafka:4.0.0` and
  `quay.io/debezium/connect:3.2`, not observed here. A follow-up that actually exercises those endpoints
  against the pinned images would upgrade them from documented to verified.

## Related

- `benchi/v021-cdc-parity/README.md` — the parity kit: arms, equivalence notes, ground-truth method.
- `benchi/v021-cdc-parity/bench.yml` — connector registration steps and count hooks.
- `benchi/v021-cdc-parity/results.md`, `results-arch-v2.md`, `results-arch-v2-capacity.md` — the performance
  results this document deliberately does not touch.
- `docs/design-documents/20260708-cli-pipeline-inspect-lint-dryrun.md` — the offline
  `inspect`/`lint`/`dry-run` family counted in metric 4.
- `docs/design-documents/20261110-kafka-connect-smt-pack.md` — the SMT translation side of the Kafka Connect
  migration path.
