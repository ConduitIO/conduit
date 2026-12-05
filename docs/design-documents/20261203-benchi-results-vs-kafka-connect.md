# Published, reproducible benchi results against Kafka Connect and Debezium

Roadmap: v0.23, "Published, reproducible benchi results vs Kafka Connect". The project's benchmark goal, as written, is
"5–10% better than Kafka Connect/Debezium on reproducible runs"
([20261130-cdc-position-encoding-and-the-ack-path](20261130-cdc-position-encoding-and-the-ack-path.md), "What the
three-item program is worth"). This document is design only: no product code. Risk tier of this PR: **Tier 2** (docs).
Each implementation PR carries its own tier in _Effort estimate_.

## Summary

There is a qualified, committed AWS result, **Pass O** (2026-12-03), and nothing is published from it. It is not ready
to be, for reasons the repo already records and one it does not:

- It has **3 measured rounds**, one instance, one table, and the arch-v2 **preview** engine, which is not the shipped
  default until v0.24 (ROADMAP v0.24, default engine flip).
- Its Postgres-destination ratio (1.391) is marked "not for publication" until Connect's drop from about 17.7 to 18.8k
  rows/s to 11.0k is explained.
- **Parity on Kafka**, the only like-for-like arm: 0.975, with the Conduit A/A pair's maximum spread (2.52%) as wide as
  the gap.
- The loader ceiling is 2.3x the fastest arm, under the kit's own 3x target.
- **Connect has no A/A twin.** Every Conduit arm has one (`conduit-aa`, `conduit-pg-aa`, ...); no Connect arm does
  (`benchi/v021-cdc-parity/scripts/summarize.py:42-49` maps only Conduit twins, and no `connect-aa` exists in
  `bench.yml`, `run.sh` or the README arm table). The noise floor of the arm being beaten is unmeasured. Pass O's
  Connect file arm spread was 6.8% on 3 rounds.
- `summarize.py` never reads `vmstat` steal (`grep -i steal scripts/summarize.py` finds nothing), and `c6i.8xlarge` is
  not a metal host, so shared-tenant interference is invisible to the admissibility check even though every arm's
  `vmstat.txt` records it.

This document proposes: a **publication gate enforced by a script**, not by discipline; the harness changes that close
the gaps above; a generated results page, with the raw results in the repo as the source of truth; a one-command
reproduction; a per-minor-release cadence; and honest-reporting rules that put losses in the table by construction.

**Where the goal stands on Pass O: not demonstrated.** The goal is "5–10% better than Kafka Connect/Debezium on
reproducible runs", and this document does not change it. The only like-for-like arm is **Kafka**: Debezium writes
straight to the broker with no sink connector, and Conduit's Kafka destination does the same job. There Conduit is at
**0.975**: Conduit's median is 2.5% below Connect's (per-round 0.979, 0.935, 0.975, so up to 6.5% below in one round),
"within about 6.5% of Connect, no Connect A/A floor measured yet". That is not better, and it is not shown to be equal
or worse beyond noise either, because Connect's own run-to-run spread (4.3% on this arm, 3 rounds) is unmeasured as an
A/A. "Parity" below means only this. **Measuring the Connect A/A floor (P2) is a prerequisite for any public
comparison**, this one included. The other three pairs are not like-for-like:

- **File** compares Conduit's file destination with Apache's example `FileStreamSinkConnector` behind Debezium and a
  broker (README arm table). That is a demo sink, not a production-grade one, and its 1.661 must not be read as "faster
  than Kafka Connect".
- **S3** runs on MinIO on tmpfs, so storage cost is removed on both sides.
- **Postgres** is withheld until the Connect drop is explained.

No Pass O pair is **resolved** under rule 3 below, because Connect has no A/A floor and n is 3.

Effort: **19.75 agent-days** (range 18.4 to 22.5), about **24 instance-hours and $52** of AWS to build it, then about
**0.75 agent-day and $10.5** per release to keep it current. Prices UNVERIFIED.

## Context

### What the repo has (verified 2026-12-03 on `origin/main` at `2fe12b8c`)

The kit is `benchi/v021-cdc-parity/` (README 573 lines). It runs Postgres CDC, a fixed-rate loader (70/20/10
INSERT/UPDATE/DELETE), and each system's pipeline, and counts what the sink holds. Four destination kinds, each a
Conduit/Connect pair, 1-table and 50-table variants (`README.md`, "The pipelines"). Method follows
`benchi/METHODOLOGY.md`: ground truth at the sink, an A/A control, medians with variance. Redpanda Connect is a
committed arm that cannot run on the free edition (`postgres_cdc` is an Enterprise component; `README.md`, "Redpanda
Connect: blocked by licensing").

### Pass O, the only qualified pass with Postgres paying for fsyncs

Data: `benchi/v021-cdc-parity/results-aws/20261203T010311-passO-v2-defaults-pg0241-pgebs-ckpt/` (`NOTES.md`,
`environment.txt`, `runs.csv`, per-round directories). Numbers below are the committed `summarize.py` output quoted in
`NOTES.md`, not recomputed:

| destination | Conduit median/s | Connect median/s | ratio | per-round ratios | Conduit A/A max | status |
| --- | --- | --- | --- | --- | --- | --- |
| file | 143,437 | 86,425 | 1.661 | 1.571, 1.688, 1.661 | 2.10% | admissible; Connect spread 6.8%. **Not like-for-like**: Connect side is Apache's example `FileStreamSinkConnector` |
| S3 | 60,295 | 35,724 | 1.677 | 1.677, 1.665, 1.715 | 1.20% | admissible; MinIO on tmpfs, so storage cost is absent on both sides; not production-shaped |
| Postgres | 15,285 | 11,013 | 1.391 | 1.406, 1.388, 1.391 | 1.64% | **not for publication**: Connect fell from 17.7-18.8k to 11.0k, cause not established |
| Kafka | 148,067 | 155,287 | **0.975** | 0.979, 0.935, 0.975 | 2.52% | **Parity, unresolved.** The only like-for-like arm. Conduit median 2.5% below Connect (up to 6.5% in a round); no Connect A/A floor measured yet, so neither "equal" nor "worse" is established |

Environment (`environment.txt`): `c6i.8xlarge` (32 vCPU, 62 GiB), gp3 at 1192 MiB/s and 40,000 IOPS, 200 GiB, Postgres
17.12 on EBS with `max_wal_size=32GB checkpoint_timeout=30min wal_init_zero=off`, `LOADER_WRITERS=8`,
`LOADER_RATE=175000`, 3 rounds. Conduit at harness commit `936a472c`, `CONDUIT_ENGINE=v2`, shipped defaults, connectors
postgres v0.24.1, kafka v0.18.0, s3 v0.13.0, file v0.13.0, sdk v0.18.1. Connect side: Debezium 3.2.4.Final on Kafka
Connect 4.0.0, JDBC sink 10.9.6, S3 sink 12.1.11, broker `apache/kafka:4.0.0`. Images are pinned by digest
(`environment.txt`, `image` lines). Loader ceiling 360,924 ops/s measured in the same session, 2.3x the fastest arm. The
52 arm-runs spanned 2.06 h (`runs.csv` timestamps).

### State of the parity work, honestly

| Item | State | Evidence |
| --- | --- | --- |
| Harness: ground truth, A/A twin per Conduit arm, ceiling rule, defaults audit | Done | `README.md`, "The A/A floor rule", "The ceiling rule", "What shipped defaults means here" |
| Disk and WAL artefacts that made earlier file/S3 ratios meaningless | Fixed 2026-12-02 and 2026-12-03; earlier ratios superseded | `README.md`, "The disk limit"; `results-arch-v2-capacity.md` lines 27-35 |
| A qualified result | One (Pass O), n = 3 | `NOTES.md` |
| Goal ("5–10% better than Kafka Connect/Debezium on reproducible runs") | **Not demonstrated.** Kafka, the only like-for-like arm, is parity (0.975). File is against an example sink, S3 on tmpfs MinIO, Postgres withheld | table above |
| Kafka gap closing | A model, not a measurement: removing the position parse leaves the next single-goroutine wall at about 172,000/s, about 9% above Debezium's measured 158,017. Needs a serialized-format change, and the doc says "reaching 5-10% better on the Kafka arm needs more than this document contains" | `20261130-cdc-position-encoding-and-the-ack-path.md:405-440` |
| 50-table arms | Committed (`results-aws/20261202T010719-multitable-50t-v5`, `...-v6`, and earlier) | UNVERIFIED: I did not read their results; this document makes no claim from them |
| Publication-grade claim about "shipped defaults" | **Blocked until v0.24** | ROADMAP v0.24 flip item: until it ships the default engine is v1, "so any 'Conduit at shipped defaults' claim measured before the flip measures v1 and would have to be withdrawn" |
| Earlier published-in-repo results | `results.md` (classic, Avro off and error logging, the audit note says both favour Conduit) and `results-arch-v2.md` | Superseded by Pass O; keep as record |

### Non-equivalences the kit already documents

The README's "What is NOT equivalent" lists, among others: Kafka arms need a broker and Connect has an extra hop; the
Postgres arms count net live rows and not events; JDBC sink encodes a JSON schema per message; shipped batching defaults
differ (Debezium `max.batch.size` 2048, JDBC `batch.size` 3000); Debezium emits schemaless JSON while Conduit's Postgres
source defaults to Avro, which "favours Connect"; resource limits are not normalised. These go beside every published
table, not in a link.

## What is published

- **Shapes.** Wave 1: Postgres CDC to Kafka, to Postgres (the JDBC sink on the Connect side), to S3, to file; one table
  and fifty tables. The file sink is the harness's ground-truth sink, not a migration target, and is labelled so. Wave 2
  adds the shapes in `20261203-archv2-gate-evidence-scheduled-run-and-migration-shapes.md`, Part B (Kafka mirror, MySQL
  CDC, an SMT chain) as they land. Fan-out (4x4) is never published against Connect: Connect has no fan-out primitive
  (`benchi/archv2-gate/README.md`, "Shapes").
- **Versions.** Conduit release or RC SHA, Conduit engine and its label, each built-in connector version
  (`environment.txt` already records `conduit_connectors`); Debezium, Kafka Connect runtime, JDBC and S3 sink connector
  versions, broker, Postgres. Competitor versions are the latest stable on the run date, pinned by digest, and bumped at
  each publication. The version that was current when the run happened is stated, since a newer one may exist by reading
  time.
- **Destinations.** File, S3, Postgres, Kafka. The file row is labelled in the table as "vs Kafka Connect's example
  FileStreamSink" and **is excluded from the generated headline**; it stays in the table as the harness's ground-truth
  arm. The S3 row carries its MinIO-on-tmpfs label. Redpanda Connect appears as a row reading "not measured: the
  Postgres CDC input requires an Enterprise licence", with the error text.
- **Headline.** Generated from the like-for-like pairs only (today Kafka, and Postgres once explained), per destination,
  from the verdict classes below, in the words "better", "parity" or "worse" and never more than the class supports.
  Today it would read "within about 6.5% on Kafka, Connect A/A floor not yet measured". There is no pooled "N% faster
  than Kafka Connect": a pooled number would average a gain against a demo sink with a parity result into a figure that
  describes neither.

## Environment spec

Published with each run, from `environment.txt` and `terraform/main.tf`:

- Instance type and count, vCPU, memory, kernel, Docker version, disk type, size, throughput and IOPS, Postgres
  configuration, `LOADER_WRITERS`, `LOADER_RATE`, rounds and warmup, the loader ceiling and WAL ceiling, steal during
  each window (new), image digests. Region and date.
- **Instance choice.** The 2.3x ceiling margin means the loader is nearly the limiter. Proposal: the loader and the
  source database run on a second host (a `c6i.4xlarge`, UNVERIFIED sizing) so the system under test and the load
  generator do not share CPU, and the ceiling margin target of 3x can be met. This changes the numbers; Pass O is then
  not comparable with later runs, which is stated, and Pass O stays as a record.
- **Steal.** `vmstat.txt` records `st` per 5 s sample (header observed in
  `r1-connect/vmstat.txt`). The proposal is to disqualify a round whose window mean steal exceeds 1%, and to publish the
  maximum. On a shared instance type this is the only evidence the host was quiet. Whether a metal host (as the engine
  gate uses) is worth the cost here is decision 4.

## How anyone reproduces it

One command from a clean checkout, in the reader's own AWS account, documented in `benchi/v021-cdc-parity/REPRODUCE.md`:

```text
make bench-publish-aws AWS_PROFILE=<profile> CONDUIT_REF=<release tag or sha> RUN_LABEL=<label>
```

(A name for the proposal; the existing entry point is `benchi/v021-cdc-parity/run-aws.sh`, whose `CONDUIT_REF` pins the
**image**, not the harness, which is rsynced from the local tree; `run-aws.sh` refuses a mismatch unless
`HARNESS_MISMATCH_OK=1`, recorded in `environment.txt`.) It provisions the instances through the committed Terraform,
runs the 17 arms, writes the results directory, runs `summarize.py` and `publish_check.py`, and does not destroy a box
whose results it cannot confirm were collected (`scripts/should-destroy.sh`, fail closed). Expected cost about $10.5 and
4.5 h (_Cost_), stated in the guide. A local `run.sh` is for checking the harness works and is never a result. The
reproduction guide states the tolerance: a reproduction agrees if each pair's ratio lies within the larger of the two
published A/A floors of the published ratio; a disagreement beyond that is an issue with a template asking for
`environment.txt`.

## Publication venue

Recommended, in order of authority:

1. **The repo is the source of truth**: raw results under `benchi/v021-cdc-parity/results-aws/<run>/`, a
   `published.json` naming the run directories behind each page, and a **generated**
   `docs/benchmarks/vs-kafka-connect.md`. CI regenerates the page and fails on a diff, as `validate-generated-files`
   does for other generated files. A number on the page that is not in a committed result cannot exist.
2. **The Conduit docs site** (`conduit.io`) carries the same generated page, and `llms.txt` links it, **only once a
   shipped-default run exists (v0.24)**; until then the page lives in the repo, labelled preview, and is not linked from
   the site or `llms.txt` (`CLAUDE.md`:
   "Update `conduit.io` docs source AND `llms.txt` when behavior changes"). The docs source is the separate
   `conduit-site` repository; the path convention seen in the staged-batch document is `0-what-is/...mdx`. The PR there
   is separate and UNVERIFIED against that repo's current layout.
3. **No blog post or announcement until the v0.24 re-run at the shipped default.** A post is read for its headline and
   the headline is what a withdrawal cannot recall (`benchi/METHODOLOGY.md` records one).

## Update cadence

- **Every minor release**, on the release-candidate SHA, before the 48 h merge freeze begins, so the numbers describe
  the tag. The page header shows Conduit version, run date, and the engine label.
- **Re-run when a connector in the measured shapes is bumped** to a version that changes its write or read path
  (postgres, kafka, s3). Judged by the release notes of the bump; not automated.
- **Staleness check**: a daily workflow, like `release-docs-drift.yml`, fails when the page's Conduit version is more
  than one minor behind the latest release. A red run is a bug to fix, not a merge block.
- The v0.24 run at the shipped default is the headline run. v0.23's run is labelled "preview engine".

## Honest-reporting rules

Enforced by `publish_check.py` (the renderer refuses to write the page when a rule fails), so that they do not rely on
the person publishing:

1. **Only committed results.** The page is generated from `published.json` and the run directories it names. Hand-edited
   numbers fail the regenerate-and-diff check.
2. **No best-of.** Medians with min to max and every per-round ratio shown. At least **5 measured rounds** after one
   discarded warmup (Pass O used 3; `run.sh` defaults to 3, `run.sh:54`, and its own comment says "the published runs
   used 5").
3. **A/A on both sides.** Every Conduit arm and every Connect arm has an A/A twin in the same session. A pair is
   **resolved** only if its median delta exceeds twice the larger of the two floors and 2%, the rule `bench-engine` uses
   (`.github/scripts/bench_engine_compare.py:56-60`); otherwise the page says "within noise" and gives the width.
4. **Admissibility is a precondition, not a footnote.** Loader ceiling at least 3x the fastest arm (today 2.3x), WAL
   ceiling respected, no checkpoint or disk-full round (already enforced by `summarize.py`), steal at most 1% (new). An
   inadmissible arm is listed with its reason and its number withheld, never silently removed.
5. **Losses are shown by construction.** Every measured pair appears. The headline is generated: "faster beyond noise on
   X, within noise on Y, slower beyond noise on Z", naming destinations. A pair cannot be left out of the table; a
   missing pair fails the check.
6. **Engine label.** The engine and whether it is the shipped default are in the table header. The words "shipped
   defaults" appear only when the measured engine is the default.
7. **The non-equivalence list sits under the table**, in full.
8. **Tuned numbers are labelled, and both sides tune or neither is published as tuned.** Today the kit has TUNED
   variants for Conduit only. Publishing Conduit tuned against Connect at defaults would be the comparison the rule
   exists to prevent.
9. **Resource use is reported**: peak RSS and mean CPU per arm from `docker-stats.csv`, because "resource limits are not
   normalised" (README). A throughput win that costs three times the memory is a trade, and the reader should see it.
10. **Withdrawal.** A published number later found wrong is struck through on the page with the reason and the date and
    kept, the way `benchi/METHODOLOGY.md` keeps its retraction. It is not edited in place.
11. **Not measured is stated**: Redpanda Connect, and any shape not run.

## Alternatives

### A. Publish Pass O now as a blog post (rejected)

Fastest, and the numbers are real. Lost because it would publish a 3-round result on a preview engine with an
unexplained ratio, an unmeasured Connect floor and a Kafka result at parity rather than ahead, and the project has a
retraction on file for publishing numbers before the method was sound (`benchi/METHODOLOGY.md`, #2748). A post cannot be
withdrawn the way a generated page can.

### B. Hold the public page until the v0.24 flip (recommended, open decision 1)

Safest against "shipped defaults" being wrong, and consistent with the standing rule that public numbers come only from
shipped-default runs. The v0.23 work still ships what the roadmap's "reproducible results" bar needs: the committed run
directories, `publish_check.py`, the Connect A/A twins, 5 rounds, the two-host layout, and the generated in-repo page
labelled preview. Only the public link (site, `llms.txt`, any post) is held. The cost is that the roadmap item's public
half lands one release later. It is DeVaris's decision.

### C. Run the comparison on GitHub-hosted runners and publish from CI (rejected)

Reproducible by anyone with a fork, which is attractive. Lost because the kit needs a loader ceiling, a WAL model and a
quiesced host (`benchi.yml` header: a hosted runner can produce neither and "a number from one must never be
published"), and the Connect arms need a JVM, a broker and a Postgres that a hosted runner shares with the OS.

### D. Use the external `ConduitIO/benchi` project's own reports as the publication (rejected as the whole answer)

benchi is the declared tool ("use for all performance claims", `CLAUDE.md`), and the kit runs on `benchi v0.4.1`
(`environment.txt`). Its `msg-rate-per-second` is derived from engine metrics, which is defect 1 in `METHODOLOGY.md`, so
the kit takes ground truth from the sink instead. Its reports cannot be the published artifact because they are produced
by the metric the method rejects. The kit stays on benchi for orchestration and keeps its own ground truth.

### E. Publish only the destinations where Conduit wins (rejected)

Violates `CLAUDE.md` ("report medians with variance, not best runs") and rule 5. Also unnecessary: two of four
destinations win by a wide margin without help.

### F. Third-party reproduction first, publish after (kept as a supplement)

The strongest evidence of reproducibility is someone else reproducing it. It does not replace our own controls and has
no schedule we control. The reproduction guide is written so that this is possible, and one rehearsal by a second agent
in a fresh account and a different region is in the test plan.

## Failure modes

| Failure | Effect | Mitigation |
| --- | --- | --- |
| A noisy Connect arm hides or creates a ratio | A false win or loss | Connect A/A twin, 5 rounds, "resolved" rule, steal disqualification |
| Loader co-located with the system under test | Harness is the limiter | Second host, ceiling at least 3x the fastest arm, the existing inadmissibility rule |
| Postgres-destination ratio reflects fsync cost on Connect's JDBC sink, not engine efficiency | Misattributed result | PR P5 explains it before the ratio is published; until then the pair is withheld by rule 4 |
| The only like-for-like result is parity and a demo-sink win is quoted instead | Dishonest headline | File excluded from the headline and labelled in the table; headline generated from like-for-like pairs; rule 5 |
| Preview-engine numbers read as "what you get by default" | A claim to withdraw at v0.24 | Rule 6 and the header label; the public link is held until the v0.24 re-run (decision 1) |
| Competitor version moves on | Stale comparison | Version and date on the page; staleness check; re-run per minor |
| Connect tuned by someone who knows it better than we do | A legitimate objection | Vendor-documented tuning only, cited per setting; an issue template to propose a setting; re-run if accepted |
| Reproduction disagrees | Credibility | Stated tolerance, issue template, raw results public; a disagreement beyond the floors triggers a re-run, not a defence |
| A harness bug produces a wrong number after publication | Retraction | Rule 10; the harness's own tests run in `benchi.yml`; first publication is read line by line by DeVaris |
| Cost overrun | Surprise bill | `should-destroy.sh` keeps a box that holds unread results (fail closed), which also means a left-running instance is a known outcome; `run-aws.sh` has no self-halt (no `max-minutes` or shutdown in it, checked by grep), so P3 adds a hard cap and a sweeper; per-run cost in the guide |
| Page numbers diverge from committed results | Untraceable claim | Generated page, CI regenerate-and-diff |

None of this changes the data path; the seven data-integrity invariants are untouched by these PRs. A throughput result
is a rate, not a correctness claim, and the page says so, the way `benchi/archv2-gate/results/README.md` does.

## Rollback

- Page: delete or banner it; the raw results stay committed. A wrong number is struck through (rule 10), not deleted.
- Harness: every change is additive (new arms, new check script, new flags); existing arms and `summarize.py` outputs
  keep their meaning, covered by the existing `test-summarize.py` and the `benchi.yml` self-tests.
- Infra: `terraform destroy` through `should-destroy.sh`; nothing persists beyond the results bucket or directory.
- Venue PR in `conduit-site`: revert.

## Observability

- `published.json` is a history: one entry per publication with run directories, engine label, versions, per-pair ratio,
  floors, verdict class, steal, ceiling margin. A ratio trend across releases falls out of it, so a Conduit regression
  against Connect is visible in the history and not only in a single page.
- The staleness workflow and the page header date and version.
- A `benchmarks` issue label for reproduction reports and for proposed tuning settings.
- The runbook entry (`docs/operations/benchmarks.md`): symptom (a published number is disputed, or the page is stale),
  diagnosis (re-read `environment.txt`, `runs.csv`, `NOTES.md`), remediation (re-run, strike through, or republish).

## Test plan

- `publish_check.py`: one failing fixture per rule (n of 4 rounds; a Connect arm without an A/A twin; a pair inside the
  floor reported as a win; a missing pair; an inadmissible arm with its number printed; a hand-edited number; "shipped
  defaults" with a preview engine; steal at 2%). Each fixture must fail the check and the passing fixture must pass.
- Renderer: golden-file test on Pass O's committed `summarize.py` output, with the Postgres pair withheld and the Kafka
  pair rendered as "within noise, slower" with the width stated; regenerate-and-diff in CI.
- Harness: `connect-aa` twin arms tested through the existing `test-summarize.py` pattern; steal parsing from
  `vmstat.txt` tested on a fixture with a 2% window; loader-host separation tested by the existing
  `test-run-aws-forwarding.sh` pattern (the env must reach the second host).
- One reproduction rehearsal by a second agent in a fresh AWS account and a different region, following only the guide.
  It passes if every resolved pair lies within the stated tolerance.
- **No performance number is asserted in this document.** The numbers above are quoted from committed results and cited,
  or marked UNVERIFIED.

## Effort estimate

Model: agent-days, one agent-day = 8 h. Per PR, build days (including the PR's own tests and docs) plus review. A review
round is a review-plus-fix round of **0.5 to 2 h** (point 1 h = 0.125 day). **Tier 1 PRs take 4 rounds** (point 0.5 day,
range 0.25 to 1.0) and **Tier 2 PRs take 2 rounds** (point 0.25 day, range 0.125 to 0.5). Human sign-off wait is not
counted, and neither is waiting for an AWS run. The range column is from the review model only; build uncertainty is in
the drivers.

| # | PR | Tier | Build | Review (point) | Total (point) | Range |
| --- | --- | --- | --- | --- | --- | --- |
| P1 | `publish_check.py`, `published.json` schema, rules 1-11, fixtures | 2 | 2.0 | 0.25 | 2.25 | 2.125 - 2.5 |
| P2 | `connect-aa` twins, steal parsing and disqualification, `ROUNDS` default 5 for publication, summariser changes | 2 | 2.0 | 0.25 | 2.25 | 2.125 - 2.5 |
| P3 | Loader and source database on a second host in Terraform; ceiling margin check at 3x; hard runtime cap and sweeper for `run-aws.sh` | 2 | 2.0 | 0.25 | 2.25 | 2.125 - 2.5 |
| P4 | Connect tuning arms from vendor-documented settings, each cited; paired labelling | 2 | 2.0 | 0.25 | 2.25 | 2.125 - 2.5 |
| P5 | Explain the Postgres-destination Connect drop (17.7-18.8k to 11.0k): two to four diagnostic runs, write-up | 2 | 2.5 | 0.25 | 2.75 | 2.625 - 3.0 |
| P6 | Renderer, generated `docs/benchmarks/vs-kafka-connect.md`, regenerate-and-diff CI check, `llms.txt` entry | 2 | 1.5 | 0.25 | 1.75 | 1.625 - 2.0 |
| P7 | `conduit-site` page and link (separate repo) | 2 | 1.0 | 0.25 | 1.25 | 1.125 - 1.5 |
| P8 | `REPRODUCE.md`, one-command target, tolerance statement, issue templates, rehearsal in a fresh account | 2 | 1.5 | 0.25 | 1.75 | 1.625 - 2.0 |
| P9 | Staleness workflow, `.github/` so Tier 1 by the CODEOWNERS path floor | 1 | 1.0 | 0.5 | 1.5 | 1.25 - 2.0 |
| P10 | The qualified publication run, committed results, `NOTES.md`, page generated, first publication | 2 | 1.5 | 0.25 | 1.75 | 1.625 - 2.0 |
| | **Total** | | **17.0** | **2.75** | **19.75** | **18.4 - 22.5** |

Arithmetic. Builds: 2.0 + 2.0 + 2.0 + 2.0 + 2.5 + 1.5 + 1.0 + 1.5 + 1.0 + 1.5 = 17.0. Reviews: nine Tier 2 at 2 x 0.125
= 0.25 each = 2.25, one Tier 1 at 4 x 0.125 = 0.5; total 2.75. Point 17.0 + 2.75 = 19.75. Low: nine at 2 x 0.0625 =
0.125 each = 1.125 plus 4 x 0.0625 = 0.25, so 1.375, giving 18.375. High: nine at 2 x 0.25 = 0.5 each = 4.5 plus 4 x
0.25 = 1.0, so 5.5, giving 22.5.

Order: P1, P2 first; P3 and P4 in parallel after P2 (they change what a run means, so they precede P5 and P10); P5
beside them; P6 after P1; P8 after P3; P7 after P6; P9 after P6; P10 last. Critical path P2, P3, P10 plus P6 and P8 is
2.25 + 2.25 + 1.75 + 1.75 + 1.75 = 9.75 agent-days with the others in parallel.

**Recurring**: per minor release, about 0.75 agent-day (launch, read the raw results, commit, regenerate, review) and
about $10.5 of AWS.

### AWS instance-hours and cost

Prices on-demand, from memory, **UNVERIFIED**: c6i.8xlarge about $1.36/h, c6i.4xlarge about $0.68/h, gp3 provisioned at
1192 MiB/s and 40,000 IOPS about $0.31/h on a 200 GiB volume. A publication run is 17 arms (loader ceiling plus conduit,
conduit-aa, connect, connect-aa on four destinations) x (1 warmup + 5 rounds) = 102 arm-runs x 2.38 min (Pass O: 52
arm-runs in 2.06 h) = 4.05 h, plus about 0.4 h of bootstrap = **4.45 h**. On the two-host layout (8xlarge plus 4xlarge
plus EBS) that is 4.45 x (1.36 + 0.68 + 0.31) = **$10.5**. One host (today) is 4.45 x 1.67 = $7.4.

| Item | Hours | Cost |
| --- | --- | --- |
| P2 smoke run (shortened) | 1 | about $1.7 |
| P3 validation run, two hosts | 4.45 | $10.5 |
| P4 validation run, Connect arms only | 4.45 | $10.5 |
| P5 diagnostics, four single-destination runs of 1.2 h | 4.8 | about $9 |
| P10 qualified run plus one rerun | 8.9 | $21 |
| **Total** | **about 24 h** | **about $52** |

No failed-run padding beyond P10's rerun. The passes before O include unqualified and diagnostic runs
(`NOTES.md` in passes M and N says so), so if P2 to P4 each need a second validation run, add about $10 each.

## Open decisions for DeVaris

1. **Open, DeVaris's decision. Recommendation: hold the public page until the v0.24 flip.** At v0.23 commit the run
   directories and the generated in-repo page, labelled preview, with `publish_check.py`, the Connect A/A twins, 5
   rounds and the two-host layout, and do not link it from `conduit.io` or `llms.txt` until a shipped-default run
   exists. The alternative is a public page at v0.23 labelled "arch-v2 preview": the label makes each statement true,
   but v0.23's default engine is v1, and a public number is the thing a withdrawal cannot recall. P7 (the site page) is
   held with the public link; it stays in the estimate because it is built either way.
2. **The claim: report against the goal as written, per like-for-like destination (recommended).** The goal stays "5–10%
   better than Kafka Connect/Debezium on reproducible runs"; this document does not reword it. Pass O says parity on the
   only like-for-like arm, so the honest status is "not demonstrated". Reporting against a goal moved after the numbers
   are in is the fitting the graduation-gate ADR was written to prevent.
3. **Kafka.** The result is parity (0.975, not resolved either way: Connect's floor is unmeasured) and the path to
   "better" is a model, not a measurement. Recommend reporting it as parity and not delaying publication for it. Whether
   to commit the serialized-format change that the position-encoding document says closes it is a separate Tier 1
   decision this document does not make.
4. **Instance layout: loader on a second host (recommended, adds about $3 a run), a larger single host, or a metal
   host.** Metal removes the steal question, costs about $4.28/h versus $1.67 for the single host (UNVERIFIED), and was
   used for the engine gate. Recommend the two-host layout with the steal check; move to metal if steal is ever above
   1%.
5. **Connect tuning parity: add tuned-Connect arms from vendor-documented settings (recommended), or publish defaults
   only and drop all tuned Conduit numbers.** Recommend adding them; a reader who runs Connect tuned should not find our
   page comparing against its untuned self.
6. **Venue: repo plus the Conduit docs site page, no blog until v0.24 (recommended), or a blog post at v0.23.**
   Recommend the first.
7. **Cadence: each minor on the RC SHA (recommended, about $10.5), or each nightly.** Nightly publication has no
   purpose; the scheduled engine run in the sibling document covers regressions.
8. **Redpanda Connect: "not measured, licence" row (recommended), or obtain a licence.** Recommend the row; the arm and
   config are committed and run for anyone with a licence.
9. **Withdrawal policy as in rule 10.** Recommend yes, written before the first publication.

## Related

- `20261203-archv2-gate-evidence-scheduled-run-and-migration-shapes.md`
- `20261203-profiling-as-a-ci-gate.md`
- [20261130-cdc-position-encoding-and-the-ack-path](20261130-cdc-position-encoding-and-the-ack-path.md)
- [20261006-archv2-graduation-gate](../architecture-decision-records/20261006-archv2-graduation-gate.md)
- `benchi/METHODOLOGY.md`, `benchi/v021-cdc-parity/README.md`, `benchi/v021-cdc-parity/results-arch-v2-capacity.md`
- `benchi/v021-cdc-parity/results-aws/20261203T010311-passO-v2-defaults-pg0241-pgebs-ckpt/`
- ROADMAP v0.23 "Published, reproducible benchi results vs Kafka Connect"; ROADMAP v0.24 default engine flip
- #2748 (retraction), #3448, #3467
