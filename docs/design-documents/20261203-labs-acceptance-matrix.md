# Labs acceptance matrix: which labs connectors pass, and how the list is published

## Summary

**Status: Proposed (2026-12-03).** Design only. No code until DeVaris decides the items in _Open decisions_.

Roadmap item (moved from v0.21, now v0.23): "Catalog: list every labs connector that passes the acceptance suite in the
registry as Community tier with license metadata (from the nine listed today to roughly 30)".

This is a process and tooling design. It builds a **matrix runner** in `ConduitIO/conduit` that, for each
`conduitio-labs` Go connector, checks out a **pinned commit**, runs the connector's acceptance test in an ephemeral job
that has no secrets, and records a machine-readable result. A connector is listed only on a result that says the suite
**ran, was not skipped, and passed, against the real system**. Results are published as a generated page and JSON file,
and as an optional `conformance` evidence block on the registry entry. The registry **tier stays `community`**: there is
no new tier.

Two rules were added after review. **An open data-integrity gap blocks listing** whatever the test says (section 1a,
outcome `data-integrity-open`, immediate de-listing). **The matrix runs in a separate, empty repository**
(`ConduitIO/labs-acceptance`), never in `conduit`'s Actions context, and its results are untrusted, schema-validated
input to the bot commit (sections 1b and 2).

Measured on 2026-12-03 (primary data below): of the 61 Go connectors in labs, **32** call the v1 acceptance suite and
**none** call v2; **53** are on an old `conduit-commons`, and the same 53 carry the archived `hamba/avro` library. The
Go 1.26 / SDK v0.18.1 sweep is what moves a connector from v1 to v2 and off the archived library. This design runs
the matrix **first**, so the sweep is aimed at connectors the evidence says are worth sweeping.

## Problem

The roadmap wants roughly 30 labs connectors listed instead of nine, but nothing today can say which connectors pass.
The catalog inventory (2026-10-08) notes why that is hard: labs test workflows ran on pull requests only, tests that
need credentials skip themselves when the secret is absent, and a green run can contain a skipped acceptance test. The
catalog plan (2026-12-03) read individual logs and found the same: Snowflake, ClickHouse and BigQuery skip in CI;
Redis passes only against `miniredis`, an in-memory fake; NATS JetStream's resume tests are flaky.

A list built from workflow conclusions would publish connectors whose acceptance suite never ran. `CLAUDE.md`: "Never
mark a connector supported without acceptance tests passing in CI", and the registry's community admission bar already
says the suite must run "and passes, not skips" on the commit the release was built from
([registry license and tier](20261008-registry-license-and-tier.md)). Nothing enforces it.

## Constraints

- A skip is not a pass, and a fake is not the real system. The catalog plan's rule is kept: a test that calls `t.Skip` in
  CI does not count, and neither does one that runs against a fake of the system.
- The runner executes **third-party code** (labs repositories, their compose files, their images). It must hold no
  secrets, no signing identity and no write tokens.
- The registry index is signed; adding anything to an entry is a signed-content change (Tier 1) and must be additive
  under `schemaVersion` 1.
- Tier is display and filter metadata, never a trust input (registry license and tier document, constraint 4).
- The result must say which commit, which suite and which SDK it ran, and must be reproducible by a maintainer.
- No new tier unless one is needed: Community already means "passes the conformance suite" (`ROADMAP.md`, Catalog track).
- Docker was unavailable while this was written. Nothing below has been executed against a real system; counts are
  static analysis of source. Anything about runtime outcome is UNVERIFIED.

## Verified premises (measured 2026-12-03)

Method: `gh repo list conduitio-labs`, a depth-1 clone of every non-archived `conduit-connector-*` repository, then
static analysis of `go.mod`, `_test.go` files, `.github/workflows` and compose files. Scripts were run in a scratch
directory; the numbers are reproducible by the matrix runner's own `inventory` subcommand (PR 1).

| # | Fact | Value |
| --- | --- | --- |
| L1 | `conduit-connector-*` repositories in labs | 67, of which 1 archived; 61 Go, 4 Java, 1 shell, 1 with no language |
| L2 | Go repositories that call `AcceptanceTest(` (v1) / `AcceptanceTestV2(` | **32** / **0** |
| L3 | Go repositories with no acceptance test | 29 (including `http`, `salesforce`, `dynamodb`, `cassandra`, `spanner`, `benthos`) |
| L4 | `conduit-connector-sdk` pinned | v0.12.0 x 32, v0.14.1 x 19, v0.7.x x 4, v0.6.0, v0.8.0, v0.11.0, v0.13.3, two 2022 pre-release pins. Current is v0.18.1 |
| L5 | `conduit-commons` pinned | v0.6.0 x 46, v0.5.x x 7, none x 8. Current is v0.14.0. So **53 on an old commons** |
| L6 | `hamba/avro` (archived upstream 2026-01-18) in `go.mod` | **53**, and it is the **same 53** as L5 (set equality checked). Direct dependency in one (`snowflake`); indirect through `conduit-commons` in the rest. Current commons uses `iskorotkov/avro/v2` |
| L7 | `go` directive | 1.24.2 x 51, 1.23.2 x 4, older x 6. Conduit itself is on 1.26.11 |
| L8 | Of the 32 v1 callers: with a compose file or workflow `services:` | 17 (`activemq-artemis`, `activemq-classic`, `azure-storage` (Azurite), `db2`, `kinesis`, `materialize`, `mongo`, `nats-jetstream`, `nats-pubsub`, `neo4j`, `oracle`, `pulsar`, `rabbitmq`, `sftp`, `sqs`, `vitess`, `zeromq`) |
| L9 | Of the 32: no compose, workflow uses repository secrets | 11 (`bigquery`, `firebolt`, `gcp-pubsub`, `google-cloudstorage`, `google-sheets`, `marketo`, `redshift`, `snowflake`, `sql-server`, `stripe`, `zendesk`) |
| L10 | Of the 32: neither | 4 (`clickhouse`, `hubspot`, `redis`, `sap-hana`). `redis` is known to use `miniredis`; `clickhouse` skips (catalog plan) |
| L11 | Repositories with a `LICENSE` / `LICENSE.md` file | 55 of 61; 6 without |
| L12 | Repositories whose workflows mention cosign, attest or SLSA | 24 of 61. Registry community entries need a `publish.yml` identity (`registry/index/connectors/kinesis.json`) |
| L13 | Labs connectors in the registry index today | 9: `activemq-artemis`, `kinesis`, `materialize`, `mongo`, `neo4j`, `pulsar`, `rabbitmq`, `redis`, `sqs` (18 index files; the other 9 are `ConduitIO`). `redis` is listed `community` though its only passing acceptance run is against a fake |
| L14 | Test workflows that run on push / on a schedule | 58 / 49 of 61 (heuristic: workflow mentions `go test` or `make test`) |
| L15 | Acceptance v2 emits a JSON report when `CONDUIT_ACCEPTANCE_REPORT` is set: suite revision (2.0.1), case-set hash, SDK version, capabilities, exceptions and waivers, run id, test binary hash. It says: "The report is evidence that a run happened, not proof"; a registry should re-run in CI it controls. | `ConduitIO/conduit-connector-sdk@b1f581a` `acceptance_v2.go:44-50, 413-500` |
| L16 | The v0.12 to v0.13 SDK step changed the connector API (`Config()`, `connector.yaml`, `ReadN`). One data point for a sweep PR: `nats-jetstream#211` (SDK v0.12.0 to v0.18.1, a ~2.8k-line connector): +1218/-1579 over 20 files, 4 commits, opened and closed the same day (superseded by a source rewrite, not merged). | catalog plan; `gh pr view 211` |
| L17 | Community admission bar (registry): suite runs and passes on the release commit or a later commit with no Go or `go.mod` change; keyless cosign signature from the repository's own publish workflow plus SLSA provenance; a license file at the tag; no spec-name collision. | [registry license and tier](20261008-registry-license-and-tier.md) |

UNVERIFIED: how many of the 32 actually pass; L8 to L10 are source-level heuristics (a compose file existing does not
mean the test uses it), L12 is a text search, L14 is a text search. The first matrix run (PR 2) replaces these with
results. My expectation from L8 to L10 and the catalog plan is that no more than about 17 are evaluable without
secrets and the number that pass is lower, which is below the roadmap's "roughly 30"; the 32 callers is where "roughly
30" most likely came from, and 11 of them cannot be evaluated centrally (below).

## What "passes" means

A connector **passes** at a pinned commit when all of these hold, recorded per run:

1. **Ran.** `go test -json` for the acceptance test(s) reports `pass` for the top-level test and **no `skip`** event for
   any test whose name matches `Acceptance` (v1: the SDK's v1 test names; v2: the report's `expected_case_ids`).
   Zero events counts as "did not run", never a pass.
2. **Complete (v2).** The v2 report's results cover every `expected_case_ids` entry, and `case_set_hash` and
   `suite_revision` match the runner's pinned SDK for that revision.
3. **Real system.** The test ran against the real system, not a fake. The manifest entry declares
   `system: real` with the compose file or service container used. A connector whose only passing run uses an in-memory
   fake (`miniredis`) is `fake` and is not listed. The runner flags known fake libraries by import (`miniredis`,
   `sqlmock`, `go-sqlmock`) as a cross-check on the declaration, not as the definition.
4. **No exceptions.** For v2: `exceptions` is empty, or each is a maintainer-approved waiver recorded in the manifest.
   `goleak` `unreviewable` is false.
5. **Pinned.** The commit is the one the manifest pins, with the SDK version from that commit's `go.mod`; the runner never
   bumps dependencies to make a test pass.
6. **Repeatable.** Two consecutive runs on the pinned commit agree (a flaky connector, like `nats-jetstream` today, is
   `flaky`, not `pass`). Flaky is reported separately and is not listed.

7. **No open data-integrity gap.** A connector with any open data-integrity gap is **never** listed as passing, whatever
   its test outcome. See _Integrity gate_ below. Acceptance v1 checks nothing about acks, crashes or ordering (the
   acceptance suite v2 document's own finding), so a green suite is not evidence against a loss path.

Outcomes: `data-integrity-open` (rule 7; takes precedence over every other outcome including `pass`), `pass`, `fail`,
`skipped` (suite skipped itself), `no-test`, `fake`, `flaky`, `needs-secrets` (not evaluable centrally), `build-failed`,
`timeout`. **Only `pass` is listed**, and `pass` is not assigned while a gap is open. Suite level: `v1` (SDK acceptance
v1) or `v2`.

The two lists are published together but must not be confused: **v1-pass** is what the roadmap item means by Community;
**v2-pass** is the registry's Verified bar ([registry license and tier](20261008-registry-license-and-tier.md): `verified`
= acceptance suite v2 in CI plus signed publish). A v1 pass says the connector can be written to and read from through
the SDK interfaces one call at a time (acceptance suite v2 document, "What v1 catches and what it lets through"). It
says nothing about acks, crashes, ordering or schema drift. The page and the registry block state the suite so users
do not read a v1 pass as safe for production.

## Design

### 1. Manifest

`catalog/labs-acceptance.yaml` in `ConduitIO/conduit`. One entry per labs Go repository, edited by PR:

```yaml
- repo: conduitio-labs/conduit-connector-nats-jetstream
  commit: <40-hex>             # pinned; bumped by PR or by the nightly's proposal PR
  command: make test           # or go test ./... -run Acceptance
  suite: v1
  system: real
  services: compose            # compose | service-container | none | secrets
  timeout: 15m
```

A manifest PR is the only way a repository enters the matrix or its commit changes. Entries are never generated from a
repository's own CI config at run time.

### 1a. Integrity gate (open data-loss gaps block the badge)

A badge on a known-lossy connector is exposure by documentation, which the October rules forbid. The gate:

- **Source of truth:** `catalog/integrity-gaps.yaml` in `ConduitIO/conduit`, one entry per gap:
  `{connector, id, class: LOSS|CORRUPTION|EXPOSURE, issue, source, status: open|fixed, fixedIn?}`. `source` is the
  issue or audit that found it. Seed content: the 13 Snowflake and 8 ClickHouse LOSS-class gaps from the audit in
  #3541 (each filed as an issue in the labs repository first; an audit item with no issue is an `open` entry linking
  the audit), the `nats-jetstream` resume question, and the open `mysql` GA issues (ConduitIO, not labs, listed for the
  same mechanism).
- **Cross-check, so the file cannot silently lag:** the nightly also queries each labs repository's open issues carrying
  the label `data-integrity` (to be created in each repository; label names are conventions, so the YAML is the
  authority and the label is only a trigger to add a row) and fails the run if an open labelled issue has no row.
- **Effect:** any `open` row for a connector sets its outcome to `data-integrity-open`. It is **not** listed, the
  registry `conformance` block is removed, and the generated page names the row and links the issue. This happens on
  the next run **immediately**, not after three nightlies (unlike an ordinary regression, section 5): the gap is known,
  so there is nothing to wait out.
- **Closing a row** needs the fix merged **and** a regression test named in the row (the October rule: every bug fix
  ships the test that would have caught it); a human reviews the YAML change (Tier 2 PR, DeVaris-owned decision for
  Tier 1 data-path gaps). A row cannot be closed by changing its `class` or by "documented limitation" (October rule).
- Neither Snowflake (`needs-secrets`) nor ClickHouse (skips) is listable today; the gate is there so the first
  clean-looking run does not list them while the #3541 gaps are open.

### 1b. Trust model for results

`pass` is **self-reported** by code the project does not control: `go test -json` is produced by `test2json`, which
parses the test binary's standard output, so test code can print `--- PASS` lines. Results are display metadata, not a
trust input (as the registry tier is), and the runner cross-checks rather than trusts:

1. The runner **compiles the test binary itself** (`go test -c -trimpath`) from the pinned commit, hashes it, runs it
   directly, and requires **exit status 0** from the process, not only `pass` events on stdout.
2. For v2, the report's `test_binary_sha256` and `suite_source_hash` must equal the runner's own hash of the binary it
   built and the pinned SDK's suite source hash, and `case_set_hash` must match the pinned revision.
3. Event-stream and exit status must agree; any disagreement is `fail`, not `pass`.
4. These checks stop an accident or a naive spoof, not a determined hostile repository (it can emit a matching report
   from inside the binary). That is acceptable only because a listing is a display fact plus an evidence link; nothing
   installs or trusts on it, and the registry's signing and identity rules stay the trust path. The page says
   "reproduced by the project's runner, not independently attested".

### 2. Runner and isolation

**Decision: the matrix runs in a separate, empty repository, `ConduitIO/labs-acceptance`, not in `ConduitIO/conduit`.**
Rationale: `contents: read` does not stop a job writing to the repository's Actions cache scope, which other
workflows (for example `release.yml`) restore, and runners and artifacts of one repository share its trust boundary.
Untrusted labs code must not execute where a cache, an artifact or a token is consumed by anything that builds a
release. Rejected: running it per labs repository in each repository's own CI (self-attested, differing workflows, no
pinned commit, nothing the project controls; Alternative B).

- `ConduitIO/labs-acceptance` holds only the runner workflow and the pinned manifest copy. It has **no secrets, no
  deploy keys, no environments, no packages**; `default_workflow_permissions: read`; `can_approve_pull_request_reviews:
  false`; workflows declare `permissions: contents: read` and nothing more; **no workflow in it restores or saves a cache
  that another repository reads, and none of its artifacts is consumed except through the pull step below**. Fork PRs
  run only the manifest linter, never connector code, and `pull_request_target` is never used.
- The manifest in `conduit` is the source of truth; the empty repository reads it by pinned `conduit` commit and
  refuses to run an entry whose commit is not in the manifest at that pin.
- Per connector, in a matrix job on an ephemeral GitHub-hosted runner: clone the pinned commit and verify the SHA, build
  the test binary as in section 1b, run it with `go test -json` semantics, set `CONDUIT_ACCEPTANCE_REPORT` for v2, bring
  compose services up with a cap on time and size, run twice, and write `result.json`:
  `{repo, commit, suite, outcome, sdk_version, go_version, test_events, skips, report?, binary_sha256, image_digests,
  run_url, ran_at}`.
- **Publishing is a pull, and the result is untrusted input.** A job in `ConduitIO/conduit` (which holds no connector
  code) downloads the results through the GitHub API by run id, validates every `result.json` against a strict JSON
  Schema (size caps, enum outcomes, SHA and URL shapes, `run_url` must be a run of `ConduitIO/labs-acceptance`), merges
  them with `catalog/integrity-gaps.yaml`, and makes the bot commit. Nothing from a result is executed or templated into
  a shell, a workflow or Markdown without escaping. A `result.json` that fails the schema is `build-failed` for that
  connector.
- Cost control: compose-based connectors run nightly; the rest are `needs-secrets` and do not start a job.

**Why not read each repository's own CI?** Alternative B below.

`tools/labsaccept` (Go, in `conduit`) is the one codebase: the runner and classifier used by `labs-acceptance`, and
the pull-and-validate job in `conduit`.

### 3. Cloud and secret-bound connectors

11 of the 32 callers (L9) need credentials (Snowflake, BigQuery, GCS, Redshift, SaaS APIs). The central runner has none
and must not. Their outcome is `needs-secrets` and they are **not listed** from this matrix. They can be listed by one of
two routes, both decisions for DeVaris (decision 4): the connector's repository runs its own scheduled workflow with its
own secret and uploads a v2 report that the matrix verifies (header hash, case-set hash, run id tied to the workflow
run through the GitHub API); or they stay unlisted until the catalog plan's cloud-credentials decision (its decision 3)
gives them a funded account. Recommendation: stay unlisted; list only what the project can reproduce.

### 4. Publication

Three outputs, all generated, none hand-edited:

1. `docs/catalog/labs-acceptance.md` and `docs/catalog/labs-acceptance.json` in `ConduitIO/conduit`: every labs repository,
   its outcome, suite, commit, run link and date, and a column naming the blocker for each non-pass. The existing
   [scorecard](../catalog/scorecard.md) links to it. `docs/data/catalog-inventory.csv` gains `acceptance_outcome` and
   `acceptance_suite` columns from the same data (the CSV is regenerated, never hand-edited, per the inventory).
2. The registry. The tier stays **`community`** for a listed v1-pass connector and `verified` for a v2-pass connector
   (the tier definitions already say this). Each listed entry gets an optional, additive, display-only `conformance`
   object in the signed payload: `{suite, suiteRevision, caseSetHash?, commit, checkedAt, runURL}`. It is not a trust
   input. Alternative A below says why this beats a `community-tested` tier.
3. `conduit connectors` and the registry web UI can show the block (follow-up, not in this estimate).

Admission to the registry additionally needs the rest of the community bar (L17): a `publish.yml` with a keyless
signature and provenance, and a license file. Passing the matrix is necessary, not sufficient. That is why the number of
registry entries will be below the number of passing connectors (L11, L12).

### 5. Lifecycle and the ratchet

- A connector is **de-listed immediately** when the integrity gate opens a row for it (section 1a), and after 3
  consecutive nightly runs that are not `pass` for ordinary regressions (a connector that regresses must
  not keep its badge), by an automated PR that removes the `conformance` block and sets the entry to
  unlisted. The registry change is a Tier 1 PR but pre-approved in kind: DeVaris approves the _policy_ once (decision 5),
  not each removal.
- `labs-acceptance.json` is checked by a ratchet in the same shape as the coverage ratchet: the number of listed
  connectors may not drop without a matching manifest removal **or a matching `delisted:` record** in the PR. The
  de-listing bot's PRs (ordinary regressions and `data-integrity-open`) write that record and carry the label
  `delist-bot`; the ratchet accepts exactly those and checks that every drop has one, so automation can lower the count
  and a hand edit cannot, and no connector may be marked `pass` in the
  committed file unless the nightly produced it (the file is only written by the workflow's bot commit).
- Nightly, not per-PR: labs repositories are not this repository's PRs. The workflow is **not** a required check.

### 6. How the Go 1.26 / SDK v0.18.1 sweep fits

The sweep (roadmap v0.23: "Go 1.26 toolchain across the connector fleet, and the archived Avro library removed from
every connector") touches **53** labs repositories (L5, L6) and is the step from v1 to v2 (v2 needs SDK v0.16.0 or
later; protocol v3 and ordered destination acks arrived in v0.17 and v0.18; L16 shows the v0.12 step is a real
migration, not a version bump). Its three relationships to this design:

1. **Baseline first.** Run the matrix on every connector **as it is today** (v1, old SDK) before any sweep PR. That is
   the roadmap's "list" and it ships without waiting for the sweep. It also tells the sweep which connectors are worth
   the effort.
2. **The matrix is the sweep's verification.** A sweep PR for a connector is accepted when the matrix shows the
   connector's outcome did not get worse (before and after at the pinned commits), and the target is `suite: v2` with
   `pass`. A bump that turns `pass` into `fail` is the suite working, as the catalog plan says; it is fixed, not pinned
   around.
3. **Sweep by evidence, not by headcount.** Sweeping all 53 is the expensive reading. The matrix gives three tiers:
   (i) v1-pass connectors: sweep to v2, publish as verified when it passes; (ii) connectors with an acceptance test that
   fails, skips or is flaky: sweep only on demand, since a fix is real work; (iii) the 29 with no acceptance test:
   write one only for connectors someone asks for. All 53 still carry the archived avro library; that part is a
   security matter (govulncheck baseline holds 3 `hamba/avro` findings in `conduit` itself) and is done as a plain
   mechanical bump for **every** repository that is listed or is kept in the registry, whatever its test status. A
   connector that stays unlisted and unmaintained is left alone and its README says so.

The sweep itself (per-repository PRs in labs) is **not** in this document's estimate; it is sized separately below as a
lever for DeVaris.

## Alternatives considered

A. **A new tier, `community-tested`.** Lost: `community` already means "passes the conformance suite" in the roadmap and
   the registry's admission bar; a second name for the same fact splits the enum, needs a schema and every client's
   handling of a new value (the Go type tolerates it; the web UI and docs would not), and still cannot say which suite
   or when. The evidence block says more with one additive field and no new meaning.
B. **Read each labs repository's own latest CI result through the Actions API.** Lost: self-attested by workflows the
   project does not control per commit; logs expire (GitHub keeps them 90 days by default, UNVERIFIED for these
   repositories' settings); a green workflow can contain a skipped test (the inventory's finding) so the result needs the
   log parsed anyway; workflows differ in what they run. It is useful as a _cross-check_, not the source.
C. **Make each repository upload a v2 report and have the registry consume it.** Lost for now: zero repositories call v2
   (L2), and the report is "evidence, not proof" (L15). It is the right shape for the v2 phase and for secret-bound
   connectors (section 3), so the report format is what the matrix ingests.
D. **Wait for the sweep, then list v2-pass connectors only.** Lost: it delays the roadmap item behind about 50
   repository migrations, and gives no evidence about which migrations matter.
E. **List every labs connector that has a green `main` build.** Lost: the finding that started this (skips and fakes).
F. **Run the connectors' tests unmodified inside the registry repository.** Lost: the registry repository holds the
   signing environment; it should not execute third-party test code.

## Failure modes

1. **A skipped suite reported as a pass.** The skip rule (zero skip events, expected events present) plus the v2 case-set
   check. Test: a fixture connector whose acceptance test calls `t.Skip`.
2. **A fake counted as real.** The manifest declares `system`; the import check flags fakes. Test: a `miniredis` fixture.
3. **Malicious or compromised labs repository.** Runs in the separate empty `ConduitIO/labs-acceptance` repository: no
   secrets, read-only token, no cache or artifact consumed elsewhere, ephemeral runner, pinned SHA reviewed by PR. It can
   still exhaust the runner or reach the network: timeouts, size caps and no persistent runner are the mitigation;
   GitHub-hosted runners do not restrict egress (UNVERIFIED for any restriction we can apply). Its result is untrusted
   input to the pull job (schema-validated).
3a. **Spoofed `pass`.** Test code can print `--- PASS`. The runner builds the binary, requires exit status 0 and, for v2,
   matching binary and suite hashes (section 1b). A determined hostile repository can still forge a matching report;
   the listing is display-only for that reason.
3b. **Listed connector with a known loss path.** The integrity gate removes it on the next run (section 1a).
4. **Flaky connector listed on a lucky run.** Two consecutive passes required; de-listing after 3 non-passes.
5. **Pinned commit drifts from the released tag.** The registry entry's `conformance.commit` is compared with the
   release's tag commit at registry-PR time; a mismatch blocks the entry unless the later commit changed no Go or
   `go.mod` file (the registry rule L17).
6. **v1 pass read as production-safe.** The suite is named on the page and in the block; docs say what v1 does not
   check.
7. **Stale list.** Each result carries `ran_at`; the page shows age; the existing freshness style of alarm (the registry
   already has a staleness alarm for the index) applies to the JSON: no nightly success in 3 days opens an issue.
8. **Registry change re-signs the index and breaks older clients.** The block is additive under schema version 1, with
   the same compatibility tests as `license` and `tier` (that design's failure mode 1 to 7, including the content-hash
   caveat); PR 3b repeats them.
9. **Cloud connector listed without evidence.** `needs-secrets` is not listable; only decision 4's route changes that.
10. **The sweep changes behavior and the matrix does not notice.** Acceptance v1 does not test acks or crashes. The
    sweep's gate is v2 `pass`; for connectors that stay on v1, no sweep claim is made.
11. **Runner cost or Docker unavailability.** Compose connectors are bounded by timeouts and run nightly; an
    unavailable Docker daemon marks the whole run `infra-failed` and never `fail` or `pass` for any connector.
12. **Repository transferred, renamed or archived.** The manifest check fails closed: an unresolvable repo is `build-failed`,
    and three in a row de-list.

### External-state catalogue (October rule)

The "system behind it" here is the runner's own environment and the repositories it checks out:

| Case | Expected |
| --- | --- |
| Labs repository force-pushed, deleted, transferred or archived | pinned SHA unreachable: `build-failed`; never run a different commit |
| A compose image tag moved upstream (`latest`) | the result records the image digests used; a changed digest is shown on the page, a connector is not re-listed on a different digest silently |
| Docker unavailable or the daemon hangs (as during this design) | `infra-failed` for the whole run, no per-connector outcome written |
| GitHub Actions outage or runner shortage | no result written; the previous results stay with their `ran_at` and the staleness alarm fires |
| SDK version in the pinned commit is below the minimum for the manifest's suite | the manifest linter refuses `suite: v2` there |
| Registry changed under the runner (entry removed, tier edited by hand) | the registry-side check in PR 3b compares entries with `labs-acceptance.json` and fails on drift |

## Upgrade and rollback

New tooling and an additive registry field. Nothing in the engine changes. The registry block is optional and ignored by
older clients; rolling it back means removing the block and re-signing, which restores the previous bytes (the same
property the license and tier fields have). The manifest and the generated files roll back with a revert; the nightly
bot never force-pushes. The runner is disabled by removing the workflow; nothing depends on it at runtime.

## Observability

Per run: counts by outcome, connectors listed, listed-and-de-listed delta, runner duration per connector, `infra-failed`
runs, result age. The job summary prints the outcome table with the blocker per non-pass (same shape as the coverage
ratchet summary). A red nightly is a bug to fix and not a merge block (the nightly jobs are not in branch protection).
Runbook entry under `docs/operations/`: "labs acceptance run is red or stale".

## Test plan

- Runner tests against fixture connectors in `tools/labsaccept/testdata`: passes, skips, fake, flaky, fails to build,
  times out, v2 report with a missing case, v2 report with a waiver, v2 report with an unreviewable goleak.
- Manifest linter tests: unpinned commit, unreachable SHA, unknown suite, `suite: v2` on an SDK older than v0.16.0.
- Property test (`rapid`) on the event-stream parser: for any interleaving of `run/pass/skip/fail` events, `pass` is
  produced only when the top-level test passes, no `Acceptance` test skipped, and at least the expected tests ran.
- Integrity gate: a connector with an `open` row and a clean `pass` run is `data-integrity-open` and unlisted; closing
  a row without a named regression test is refused; an open `data-integrity`-labelled issue with no row fails the run.
- Trust model: a fixture test that prints `--- PASS` and exits 1 is `fail`; a fixture v2 report with a wrong binary hash
  is `fail`; a `result.json` that violates the schema (oversized, wrong `run_url` origin) is rejected by the pull job.
- Isolation: a workflow-lint test over `ConduitIO/labs-acceptance` asserts no `secrets.` reference, no `cache` action, no
  `pull_request_target`, and `permissions` limited to `contents: read`.
- Ratchet: a de-list bot PR with a `delisted:` record passes; the same drop by hand fails.
- The generated files are deterministic (regenerate twice, compare).
- A dry run of the full matrix on the 61 repositories (PR 2) with the results reviewed by hand for the first 10 per
  class to check the classifier against what the logs say. Requires Docker; not run yet.
- Registry side (PR 3b): the same forward-compatibility tests as `license` and `tier` (older clients `v0.18.0`,
  `v0.19.0`, `v0.20.0` verify and install an index that carries the block), schema rejection of a malformed block, and a
  drift test between the registry entries and `labs-acceptance.json`.

## Risk tier per PR

See _Effort estimate_. PR 1 is Tier 1 by path (`.github/` is in the CODEOWNERS Tier 1 block) and because it runs
third-party code (it includes creating the isolated repository and its workflow-lint test); PR 3b changes signed index
content, so it is Tier 1. The rest are Tier 2. No PR here touches the data
path.

## Open decisions for DeVaris

1. **Tier name.** Recommend **keep `community`**, add the `conformance` evidence block. Alternative: a new
   `community-tested` tier (rejected, A).
2. **What counts for Community.** Recommend **v1 pass against the real system** for `community`, **v2 pass** for
   `verified`, with the suite named wherever the tier is shown. Alternative: require v2 for any listing; that makes the
   list start at zero (L2) and needs the sweep first (rejected, D).
3. **Where the matrix and manifest live.** Recommend `ConduitIO/conduit` (it owns `docs/catalog/` and the scorecard).
   Alternative: the registry repository; rejected, it holds the signing environment (F).
4. **Secret-bound connectors (11).** Recommend **stay unlisted** until the cloud-credentials decision in the catalog plan.
   Alternative: let a repository upload a v2 report from its own secret-backed scheduled run, verified against the case
   set; allowed later for connectors someone maintains.
5. **De-listing policy.** Recommend automatic de-listing after 3 consecutive non-pass nightlies, and **immediately** on
   an open integrity row, with you approving the policy once. Alternative: manual removal; it leaves badges on
   connectors that no longer pass.
6. **Sweep scope.** Recommend: mechanical go/commons/avro bump for every connector that is listed or kept in the registry,
   v2 migration only for connectors the matrix shows as v1-pass. Alternative: sweep all 53 now (about 43 agent-days,
   below).
7. **Orphans.** Recommend marking the unmaintained, untested labs repositories (29 without an acceptance test, most
   deps-only) "unlisted, no support" in the generated page rather than archiving them. Archiving is your call.
8. **Fake-backed tests: `redis` is the default de-list.** Under rule 3 (real system) `redis` does not qualify, so PR 3b
   includes removing its `community` entry until a real-Redis run passes, consistent with the catalog plan. It changes a
   published entry; it is the default and you may veto it before PR 3b merges. This design does not do it itself.
9. **Integrity gap register.** Recommend `catalog/integrity-gaps.yaml` as the authority, seeded from #3541, with a
   `data-integrity` label as a trigger. Alternative: labels only; labels are per-repository conventions the project does
   not control.
10. **Where untrusted code runs.** Recommend the separate empty repository `ConduitIO/labs-acceptance`. Alternative: an
    isolated workflow inside `conduit` with no secrets; rejected because the Actions cache scope is shared with
    release workflows.

## Effort estimate

Model (set by the request): build days plus review rounds, **4 rounds per Tier 1 PR and 2 per Tier 2 PR**, each round
0.5 to 2 h of agent time. Point: the midpoint, 1.25 h per round, at 8 h to the agent-day: one round is 0.156 day, so a
Tier 1 PR's review is **0.625 day** (range 0.25 to 1.0) and a Tier 2 PR's is **0.3125 day** (range 0.125 to 0.5). This
adopts the fresh-context reviewer's re-derivation on PR #3549 (lower build days; my first draft used 1 h per round and 15
days). The integrity gate (section 1a), the isolated repository and the trust-model checks added in this revision fall
inside PR 1 (isolation, trust checks), PR 2 (seeding the register) and PR 5 (the gate's nightly behavior and the
ratchet record) and are **absorbed in the reviewer's build figures, not added to them**; that absorption is a judgement
I could not measure (UNVERIFIED). Human sign-off wait is not counted.

| # | PR | Repo | Tier | Build | Review point | Total point |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | `tools/labsaccept` (inventory, manifest linter, runner that builds and hashes the test binary, event-stream classifier, v1 and v2 handling, pull-and-validate job), the isolated `ConduitIO/labs-acceptance` repository and its workflow-lint test, fixtures and property tests | `conduit`, `labs-acceptance` | 1 | 2.0 | 0.625 | 2.625 |
| 2 | Manifest bootstrap for 61 repositories, first full run, triage of the 61 results, classifier corrections, `catalog/integrity-gaps.yaml` seeded from #3541, first generated page and JSON (Docker triage is the main risk) | `conduit` | 2 | 2.0 | 0.3125 | 2.3125 |
| 3a | Generated `docs/catalog/labs-acceptance.*`, scorecard and inventory CSV columns, docs, `llms.txt`, runbook | `conduit` | 2 | 0.75 | 0.3125 | 1.0625 |
| 3b | Registry: additive `conformance` block in the schema and Go type, entries for connectors that pass the whole community bar, the `redis` removal, drift check, old-client compatibility tests | `conduit`, `registry` | 1 | 1.5 | 0.625 | 2.125 |
| 4 | Sweep tooling: a script that bumps go, commons, SDK and the avro library, runs `specgen`, opens a PR, and gates on the matrix before and after | `conduit` | 2 | 1.5 | 0.3125 | 1.8125 |
| 5 | Nightly operations: integrity-gate and de-listing automation, the ratchet with `delisted:` records, staleness alarm, summary | `conduit` | 2 | 1.0 | 0.3125 | 1.3125 |
| | **Total (this design)** | | | **8.75** | **2.5** | **11.25** |

Review arithmetic: Tier 1 PRs 1 and 3b = 2 x 0.625 = 1.25; Tier 2 PRs 2, 3a, 4, 5 = 4 x 0.3125 = 1.25; 2.5.
Point 8.75 + 2.5 =
**11.25 agent-days**. Low: 2 x 0.25 + 4 x 0.125 = 1.0, so 9.75. High: 2 x 1.0 + 4 x 0.5 = 4.0, so 12.75. Range **9.75 to
12.75**.

Order: 1, then 2 (the roadmap's list can ship from PR 2 plus 3a, about 5.5 days in), then 3b and 4 in parallel, then 5.
The Docker-dependent triage in PR 2 is the main schedule risk: Docker was hung while this was written.

**Sweep, separate and not included above (a lever, not a commitment).** The reviewer's figure is about **0.8 agent-day
per repository** once the PR 4 tooling exists (one data point behind it, `nats-jetstream#211`, a closed PR, so
UNVERIFIED): about **43 agent-days for all 53**, about 26 for the 32 v1 callers, and about **14 for the roughly 17
connectors evaluable without secrets** (my expectation of how many are worth sweeping; UNVERIFIED until the first
matrix run). This is why decision 6 recommends sweeping by evidence.

## Related

- `ROADMAP.md`, "Catalog track", "v0.23 — Drop-in" (the list item and the Go 1.26 sweep item)
- [v0.23 catalog plan](20261203-v023-catalog-plan.md), [catalog inventory](../catalog-inventory.md),
  [scorecard](../catalog/scorecard.md)
- [Registry license and tier](20261008-registry-license-and-tier.md), [acceptance suite v2](20261013-acceptance-suite-v2.md)
- [Avro codec archived decoder advisories](20260823-avro-codec-archived-decoder-advisories.md)
- `conduitio-labs` repositories at depth 1, 2026-12-03; `ConduitIO/conduit-connector-sdk@b1f581a`

## Implementation notes (2026-12-09)

Where the build departs from the text above. The design's decisions are unchanged.

- The runner, the manifest and the waivers live in `ConduitIO/labs-acceptance` (PRs 1 to 6 there), not in `conduit`
  as `tools/labsaccept`: the manifest is a file of that repository and its nightly workflows read it. `conduit` holds
  the consuming side, `internal/labscatalog` and `cmd/labscatalog`: the integrity-gap register
  (`catalog/integrity-gaps.yaml`), binding of a result to its run, the gate, the de-listing policy, the generated page
  and JSON, and the ratchet.
- Binding: each entry's workflow is its own workflow file, so a result counts only for the run the GitHub API
  describes as that file's scheduled or manual run on `main`, from `ConduitIO/labs-acceptance` itself, whose
  artifact's `manifest_sha256` equals the digest of `manifest.yaml` read from git at the run's head
  (`labscatalog.Bind`, `scripts/labs-acceptance-fetch.sh`). A pull request's run, a feature branch, a fork, another entry's
  workflow and a run at another pin are refused.
- De-listing history is kept in the listing JSON itself (`observations`, `delisted`), so the page needs no second
  state file. The ratchet is `labscatalog ratchet`; it needs the nightly's `delist-bot` label to be wired (not yet).
- The registry `conformance` block is emitted per listed connector in the JSON (`conformance`) in the shape section 4
  gives. The registry schema change and the `redis` removal (decision 8) are PR 3b, in
  `ConduitIO/conduit-connector-registry`, and are not part of the PRs that built the above.
