# v0.23 catalog connector plan

## Summary

The plan for the v0.23 catalog items in `ROADMAP.md`: what exists for each, what stands between it and certification,
the work in order, and an order of attack. The inventory was taken on 2026-12-03 through the GitHub API (repository
lists of `ConduitIO` and `conduitio-labs`, `go.mod` at the default branch, the acceptance test source, the workflow
files and the logs of each repository's last scheduled run on `main`). It supersedes the 2026-10 snapshot in
[the catalog inventory](../catalog-inventory.md) for these connectors only.

Main findings:

1. **No labs connector on this list can reach `certified` in v0.23 as the tier is defined today.** `certified`
   requires "built on a native family core" ([scorecard](../catalog/scorecard.md), `ROADMAP.md` "Catalog track"),
   and no family core (warehouse, object storage, HTTP, messaging) has a design doc or code anywhere in the org. It
   also requires "maintained by the Conduit project", which the labs repositories are not until they move (as
   `mysql` and `elasticsearch` did on 2026-10-12). Both are decisions for DeVaris, listed under _Decisions needed_.
   Everything else in the bar (acceptance suite v2 in CI against the real system, kill -9 chaos, benchi baseline,
   delivery-semantics docs, signed publish) can be done per connector, and that is what the work items below do.
   This does not contradict `ROADMAP.md` v0.21's "MySQL CDC beta, certified from the labs `mysql` connector
   (#3202)": that PR set the migrate certification tier in `tests/migrate/corpus/certification.yaml` (the
   `conduit migrate kafka-connect` release gate), not the registry `certified` tier discussed here.
2. **Only two labs connectors on the list run their acceptance test in CI: `nats-jetstream` (against a real NATS
   server in docker compose) and `redis` (against `miniredis`, an in-memory fake).** Snowflake, ClickHouse and
   BigQuery skip it in CI (no credentials or no server); `http` has no acceptance test; GCS has no scheduled run.
3. **Every labs repository on the list is three to six SDK minors behind.** Current `conduit-connector-sdk` is
   v0.18.1 (2026-10-28). The labs repos are on v0.12.0 (`nats-jetstream`, `redis`, `clickhouse`, `bigquery`, GCS,
   Azure) or v0.14.1 (`snowflake`, `http`). The v0.12 → v0.13 step changed the connector API (`Config()` method,
   `connector.yaml` specification, `ReadN`), so the dependabot bump PRs on each of them are stale and red.
   Acceptance suite v2 (`sdk.AcceptanceTestV2`, revision 2.0.0, the certification bar) arrived in v0.16.0, protocol
   v3 in v0.17.0, ordered destination acks in v0.18.0.
4. BigQuery, GCS and Azure Blob exist in labs as **sources only**. The roadmap items are destinations, so they are
   new builds that can borrow client and auth code. DuckDB/MotherDuck and Iceberg have nothing in Go.

## Context

### What "certified" means here

- `ROADMAP.md`, "Catalog track": **Certified** = Verified + native family core + chaos-tested (kill and resume) +
  benchmark baseline + documented delivery semantics + maintained by the Conduit project. **Verified** = passes the
  plugin conformance suite (acceptance suite v2) + signed registry publish.
- [Scorecard](../catalog/scorecard.md): same definitions; no entry is `certified` or `verified` yet.
- [Catalog inventory](../catalog-inventory.md): "acceptance suite plus integration test against the real system,
  both running in CI; a kill -9 chaos test; a committed benchi configuration with a recorded run; and user docs
  covering configuration, delivery semantics and an example pipeline."
- `CLAUDE.md`: never mark a connector supported without acceptance tests passing in CI. A test that calls
  `t.Skip` in CI does not count, and neither does one that runs against a fake of the system.

### Inventory (2026-12-03)

"Acc in CI" is read from the log of the last scheduled `main` run, not from the workflow conclusion: a green run
with `--- SKIP: TestAcceptance` is a skip.

| Roadmap item | Repository | Last human commit | SDK | Acc test | Acc in CI | Open (issues / PRs) | License |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Snowflake | `conduitio-labs/conduit-connector-snowflake` (S+D) | 2026-10-08 (CI only) | v0.14.1 | v1 | **skips** (`SNOWFLAKE_CONNECTION` unset) | 5 / 11 | Apache-2.0 |
| ClickHouse | `conduitio-labs/conduit-connector-clickhouse` (S+D) | 2026-10-09 (CI only) | v0.12.0 | v1 | **skips** (no server in CI, URL unset) | 1 / 8 | Apache-2.0 |
| Redis | `conduitio-labs/conduit-connector-redis` (S+D) | 2026-10-14 (CI only) | v0.12.0 | v1 | passes, **against `miniredis`** | 1 / 6 | Apache-2.0 |
| BigQuery destination | `conduitio-labs/conduit-connector-bigquery` (**source only**) | 2026-10-08 (CI only) | v0.12.0 | v1 (source) | **skips** (no service account) | 2 / 3 | Apache-2.0 |
| DuckDB / MotherDuck | none | — | — | — | — | — | — |
| GCS (Parquet) | `conduitio-labs/conduit-connector-google-cloudstorage` (**source only**) | 2026-10-08 (CI only) | v0.12.0 | v1 (source; destination tests skipped) | no scheduled run (PR #73 open); needs GCP secrets | 0 / 1 | Apache-2.0 |
| Azure Blob (Parquet) | `conduitio-labs/conduit-connector-azure-storage` (**source only**) | 2026-10-09 (CI only) | v0.12.0 | v1 (source) | passes against Azurite, **flaky** (3 of the last 6 weekly runs red) | 2 / 4 | Apache-2.0 |
| Iceberg destination | `conduitio-labs/conduit-connector-s3-iceberg` (Java, reference only) | 2025-04 (deps) | — | — | CI red; no license on `main` (#299 open) | 1 / 8 | none |
| NATS JetStream | `conduitio-labs/conduit-connector-nats-jetstream` (S+D) | 2026-10-08 (CI only) | v0.12.0 | v1 | passes against real NATS (compose), **flaky**: 2 of the last 6 weekly runs fail `TestSource_Open_ResumeAtPosition*` | 2 / 4 | Apache-2.0 |
| HTTP / webhooks | `conduitio-labs/conduit-connector-http` (polling S + D) | 2026-11-06 | v0.14.1 | **none** | unit tests only | 0 / 0 | Apache-2.0 |
| MySQL CDC GA | `ConduitIO/conduit-connector-mysql` (S+D) | 2026-10-25 | v0.17.2 (#258 to v0.18.1 open) | **v2** | passes (`test`), plus nightly `chaos-upgrade` and `property-nightly` green | 25 / 12 (2026-12-03) | Apache-2.0 |
| (object-storage reference) | `ConduitIO/conduit-connector-s3` (builtin) | 2026-12 | v0.18.1 | v2 PR #1050 open | #1035 open | 9 / 7 | Apache-2.0 |

Also in labs and not on the list: `nats-pubsub` (core NATS, no persistence; acceptance passes against real NATS) and
a private, dormant `http-server`.

Registry today lists `redis` as `community` (`ConduitIO/conduit-connector-registry` `index/connectors/redis.json`);
none of the others in this table except `mysql` and `s3` are in the registry.

## Per connector

Sizes: S ≤ 3 days, M ≤ 2 weeks, L ≤ 1 month, XL > 1 month, for one maintainer with Claude, CI-verified.

### NATS JetStream — certify from labs, **M**

State: real-server acceptance in CI, source and destination, small codebase (~2.8k lines). Flaky resume.

Gap: SDK v0.12 → v0.18.1; acceptance v2; the resume flake; chaos; benchi; docs.

The flake is a data-path question, not test noise. The failing runs log `stop source: unsubscribe: nats: consumer
not found` and `not ack (when stopping): nats: message was already acknowledged`: the source nacks messages on
teardown and resumes from a consumer that may already be gone. Whether a record can be skipped on resume has to be
answered before this connector carries any tier.

Work, in order:

1. SDK v0.18.1 migration (`Config()`, `connector.yaml` via `conn-sdk-cli specgen`), keep v1 acceptance green
   against real NATS. Started: see _What started_.
2. Root-cause `TestSource_Open_ResumeAtPosition*` (consumer lifetime across stop/open, nack on teardown); fix with
   a regression test. Tier 1 in that repository.
3. Switch to `sdk.AcceptanceTestV2`; triage every case it adds.
4. kill -9 chaos test (source mid-read, destination mid-write) with a loss and duplicate count.
5. benchi config and a recorded run; README delivery-semantics section (at-least-once, durable consumer, ack wait).
6. Signed release, registry entry (`verified` once 1–5 hold).

### Redis — certify from labs, **M**

State: in the registry as `community`; acceptance passes only against `miniredis`.

Work: SDK v0.18.1 migration; run the acceptance suite (v2) against a real Redis in docker compose, keep `miniredis`
for unit tests only; decide #36 (the client library); chaos (stream mode source, kill and resume); benchi; docs.
`miniredis` hides real-server behaviour (consumer groups, `XACK`, persistence), so expect new failures in step 2.

### MySQL CDC GA — promote ConduitIO `mysql`, **L**

State: the best placed connector on the list: acceptance v2 in CI, nightly chaos-upgrade and properties green.

Gap: the open data-integrity issues below block GA. Under the October postmortem rules none of them can be closed by
documentation; each is fixed with a regression test or the path fails closed with a coded error.

| Issue | Title |
| --- | --- |
| #188 | Destination: DELETE on a table without a primary key deletes every row |
| #191 | Source: NULL becomes a zero value and DECIMAL becomes float64 (silent coercion) |
| #209 | Snapshot of a table with a BIT primary key delivers no rows and reports no error |
| #210 | Snapshot of a table with an ENUM primary key can deliver no rows and reports no error |
| #212 | source: skip-ahead past a halted CDC event (design needed, Tier 1) |
| #213 | source: record positions inside compressed transactions are 0 (prev becomes 0) |
| #220 | CDC position does not record which server it was read from |
| #240 | cdc: a resume against another server's binlog drops events silently (no server identity in positions; Tier 1, invariant 3) |
| #230 | CDC: rows in compressed transactions decode DATETIME/TIMESTAMP as strings (go-mysql payload parser drops options) |
| #236 | position: ToSDKPosition writes NaN and year-10000 keys that ParseSDKPosition refuses |
| #249 | CDC: checkSkippedColumns halts on events the resume drops as already delivered |

Issues #220 and #240 are one gap (no server identity in the position), so this is ten distinct problems. Also in the GA
list: #216 (tables with a BIT column cannot be read: Avro encoding of BIT fails) and #218 (table coverage does not
record which database it belongs to), which open PR #221 fixes. Open fix PR #235 addresses #230. GA is this list
plus SDK v0.18.1 (#258), a benchi baseline and the GA docs. MariaDB (#113, #136) is not part of GA.

### ClickHouse — certify from labs, **M**

State: source (polling an ordering column, inserts only) and destination. Acceptance skips in CI because the
workflow starts no server and sets no URL.

Work: SDK v0.18.1 migration; ClickHouse in docker compose in CI so acceptance v2 runs; delivery semantics for the
destination (ClickHouse has no transactional upsert: document ReplacingMergeTree / dedup by key, or fail closed on
updates and deletes the table engine cannot apply); chaos; benchi; the `kafka-clickhouse` template in
`cmd/conduit/root/pipelines/templates/`, exercised by an e2e test.

### Snowflake — certify from labs, **L**

State: source (Snowflake streams) and destination; SDK v0.14.1; acceptance skips in CI (no account). Dependabot's
`go_modules` update job has failed every day since 2026-11-09. Open design PRs #120 (multiple tables), #125
and #129 (schema evolution) are years old.

Blocker: there is no free local Snowflake, so acceptance in CI needs a real account and a repository secret. That is
a cost and credentials decision (see _Decisions needed_). Without it, Snowflake cannot be marked supported under
`CLAUDE.md`.

Work: account decision; SDK v0.18.1; acceptance v2 against the account, on a schedule plus same-repo PRs (forks get
no secrets); close or supersede #120/#125/#129; chaos; benchi; the `mysql-snowflake` template (depends on MySQL GA).

### HTTP / webhooks — rebuild on the HTTP family core, **L**

State: labs `http` has a polling source and a destination (two delete-identification fixes on 2026-11-06), SDK
v0.14.1, no acceptance test. The roadmap item is a rebuilt webhook source whose HTTP response waits for the ack, so
this is mostly new work, and it needs the HTTP family core designed first. The labs destination is the starting
point for the destination half.

Work: HTTP family core design doc; webhook source (respond after ack, timeout and retry contract with the sender,
request size limits, auth); destination port; acceptance v2 against an in-process server; chaos; docs.

### GCS and Azure Blob with Parquet — new destinations on the object-storage family, **M each after the core**

State: both labs repositories are sources only. The Parquet and partitioning work is open on S3 itself (s3#1033, s3#1034,
s3#1030), and S3 acceptance v2 is still a PR (s3#1050).

Work: object-storage family design doc, extracted from the S3 destination (key layout, Parquet writer, partitioning,
commit-on-ack); land it in S3 first; then GCS (fake-gcs-server in CI) and Azure (Azurite, already in the labs compose)
as thin backends. Fix the Azure source flake separately if the source is kept.

### BigQuery destination — new build, **L**

State: labs `bigquery` is a source; its acceptance skips without a service account.

Work: warehouse family design doc (shared with DuckDB and later Snowflake); destination on the Storage Write API with
committed streams so acks follow durable commits; CI against `goccy/bigquery-emulator` for the protocol and a real
project on a schedule; chaos; benchi.

### DuckDB / MotherDuck destination — new build, **L**

New standalone gRPC connector (CGO stays out of the engine binary). Upsert and delete by source key, schema evolution,
Postgres CDC → DuckDB template as part of done. Local DuckDB in CI needs no credentials, so this is the easiest of the
warehouse builds to certify once the family core exists; MotherDuck needs a token on a schedule.

### Apache Iceberg destination beta — new build, **XL**

Go-native, REST/Glue/Nessie catalogs, upserts. The labs Java connector is a behaviour reference only (CI red, no
license on `main`). Needs its own design doc (commit protocol vs ack, equality deletes, small-file compaction) before
any code; the size makes it the item most likely to move to v0.24.

## Recommended order

Front-load what already runs against a real system, then the shared cores, then the builds:

1. **NATS JetStream** (M): the only labs connector with real-server acceptance in CI. Started.
2. **Redis** (M): same migration recipe; real Redis in compose is cheap.
3. **ClickHouse** (M): same recipe plus a compose service; unblocks `kafka-clickhouse`.
4. **MySQL CDC GA** (L): runs in parallel from the start, since it is fix work in a ConduitIO repo with its gates
   already live; it gates `mysql-snowflake`.
5. **Family core design docs** (warehouse, object storage, HTTP): written alongside 1–3; they gate everything below
   and the `certified` tier itself.
6. **DuckDB/MotherDuck** (L), then **BigQuery** (L) on the warehouse core.
7. **GCS and Azure Parquet** (M each) after the object-storage core lands in S3.
8. **Snowflake** (L) once the account decision is made.
9. **HTTP/webhooks** (L) on the HTTP core.
10. **Iceberg beta** (XL), design first; expect it to move to v0.24.

Realistic v0.23 outcome: 1–4 reach `verified` (acceptance v2 in CI against the real system, signed publish) with
chaos and benchi done; the family core docs merge; 6–7 land if the cores do. Items 8–10 are at risk.

## What started

`conduitio-labs/conduit-connector-nats-jetstream#211` moves the connector to SDK v0.18.1 and the SDK config API
(work item 1 above), with acceptance suite v1 still running against real NATS in CI. Tier 1 in that repository; it
needs DeVaris's sign-off. Suite v2 and the resume investigation follow as separate PRs.

## Decisions needed (DeVaris)

1. **Family cores.** Define what a "native family core" is (a shared Go package per family in a ConduitIO repo, or a
   documented contract each connector meets), or drop the term from the `certified` definition. Until then nothing
   can be `certified`, only `verified`.
2. **Where certified labs connectors live.** `certified` says "maintained by the Conduit project". Transferring a repo
   to `ConduitIO` (as with `mysql` and `elasticsearch`) is the precedent; no transfer is proposed here.
3. **Cloud credentials for CI.** Snowflake has no emulator; BigQuery, GCS and MotherDuck need real-project runs on a
   schedule beyond their emulators. Each needs an account, a budget cap and repository secrets.

## Risks

- A labs connector can pass acceptance v2 and still lose records on resume (the JetStream flake is the live example).
  The chaos test, not acceptance, is the gate for that; no tier is assigned before it exists.
- SDK jumps of six minors pull in protocol v3 and ordered acks. A connector that acks out of order fails DST-01/02 in
  acceptance v2; that failure is the bar working, not a reason to pin the SDK.
- Cloud-backed suites that only run with secrets do not run on fork PRs. Scheduled runs on `main` are the evidence,
  and a red scheduled run blocks the tier.

## Related

- `ROADMAP.md`, "Catalog track" and "v0.23 — Drop-in"
- [Catalog inventory](../catalog-inventory.md), [scorecard](../catalog/scorecard.md),
  [v0.21 certification gaps](../catalog/v0.21-certification-gaps.md)
- [Registry license and tier](20261008-registry-license-and-tier.md)
- [Templates gallery](20260723-templates-gallery.md)
