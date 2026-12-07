# A public benchmark suite against Kafka Connect and Debezium, on both engines

Roadmap: v0.23, "Published, reproducible benchi results vs Kafka Connect". Requested by DeVaris on 2026-12-07: "credible
results against KC and Debezium with arch v2 and classic engines ... something that will pass the sniff test with
developers ... public in a repo and on the website". This document is design only: no product code, no harness code,
no measurement. Risk tier of this PR: **Tier 2** (docs). Each implementation PR carries its own tier in _Work
estimate_.

## Summary

`20261203-benchi-results-vs-kafka-connect.md` already designs the publication gate (a script that refuses to render a
page that breaks the honest-reporting rules, a generated page, Connect A/A twins, a one-command reproduce). This
document does not repeat it. It adds what that document does not cover and what the request now asks for:

- **Both engines.** Conduit classic and Conduit arch-v2, side by side, each labelled with whether it is the shipped
  default. Today the default is **classic** (arch-v2 is `--preview.pipeline-arch-v2` until v0.24). That changes the
  hold-the-page recommendation in decision 1 of the earlier document, see _Decisions for DeVaris_.
- **Four workloads**, two of which the kit has never run: Postgres CDC to Kafka, **Kafka to Postgres**, **Kafka to
  S3**, and a generator-to-Kafka control.
- **Five metrics** the kit measures only partly or not at all: sustained throughput (measured, ground truth),
  end-to-end **p50/p99 latency at fixed offered load** (not measured: `scripts/lag.py` gives a standing delay and
  refuses saturated arms), **CPU and RSS per record** (partly: peak memory per arm exists), **startup and SIGKILL
  recovery time** (not measured against Connect), and **correctness by count and checksum** (not measured: the kit
  counts, it does not hash or check duplicates).
- **A fair-tuning protocol**: Connect gets the settings its own documentation recommends, Conduit's headline stays at
  shipped defaults, and a third labelled tier tunes both.
- **A three-host-plus-loader layout** so the source, the broker, the system under test and the sink do not share CPU.
- **Where Conduit loses, up front.** The only committed like-for-like result Conduit has against Connect on a
  broker-bound path is a loss (see _Inventory_). The plan reports it and does not wait for it to close.

Nothing is measured in this document. Every number below is quoted from a committed result with its path, or is
marked UNVERIFIED, or is a cost formula with its inputs shown.

## Context

### Inventory (verified against `origin/main` at `3bd923233`, 2026-12-06)

What exists and can be reused, and what is stale:

| Piece | State | Evidence |
| --- | --- | --- |
| `ConduitIO/benchi` (the tool) | A CLI that orchestrates compose projects and collects metrics. Last release v0.4.1, 2025-04-14. **No results, no comparison configs.** Its `msg-rate-per-second` is derived from engine metrics, which `benchi/METHODOLOGY.md` shows is not comparable across engines | `gh api repos/ConduitIO/benchi/releases`; `benchi/METHODOLOGY.md` |
| `benchi/METHODOLOGY.md` | Reusable. The rules (ground truth at the sink, 60 s windows, A/A control, alternate runs, no concurrent work) are the ones this suite inherits, plus a retraction of every earlier engine-comparison figure | file |
| `benchi/v021-cdc-parity/` (the kit) | The only Conduit-vs-Connect harness. Postgres CDC source, fixed-rate loader with a measured ceiling, arms file/Postgres/S3/Kafka for Conduit and for Debezium on Kafka Connect, `-aa` twins, 1-table and 50-table shapes, AWS runner (`run-aws.sh`, Terraform), summariser, operator-shape report. Tests run in `.github/workflows/benchi.yml` | `benchi/v021-cdc-parity/README.md` |
| Engine selection in the kit | `CONDUIT_ENGINE=classic` (default) or `v2`, which becomes `--preview.pipeline-arch-v2` | `run.sh:104-108` |
| Engine selection in Conduit | `--preview.pipeline-arch-v2`, or `CONDUIT_PREVIEW_PIPELINE_ARCH_V2`, or `preview.pipeline-arch-v2` in `conduit.yaml`. Classic is the default and logs `conduit.classic_engine_deprecated`. v0.24 flips the default and keeps a hidden fallback; v0.25 removes classic; v0.26 removes the flag | `docs/operations/classic-engine-deprecated.md`, `pkg/conduit/config.go:478` |
| Latest committed qualified AWS result | **Pass O**, 2026-12-03, `c6i.8xlarge`, arch-v2 preview, 3 rounds, one table. Kafka destination ratio 0.975 (Conduit behind), file 1.661 (against Apache's demo `FileStreamSinkConnector`), S3 1.677 (MinIO on tmpfs), Postgres 1.391 withheld (Connect fell from about 18k to 11.0k rows/s, cause unexplained) | `benchi/v021-cdc-parity/results-aws/20261203T010311-passO-v2-defaults-pg0241-pgebs-ckpt/` |
| Kafka arm with a Connect A/A twin | **5 rounds**, 2026-12-04: ratio 0.962 (per round 0.964, 0.969, 0.962, 0.939, 0.946), Connect A/A max 2.09%, Conduit A/A max 1.83%. The `connect-kafka-aa` twin the earlier document called missing exists since #3602. Direction stable, size just resolved | `results-aws/20261204T060923-kafka-aa-floor/`, `results-kafka-gap.md` |
| Classic engine results | **Stale and laptop-adjacent.** `results.md` (2026-10-19/20, `c6i.2xlarge`, 20,000 ops/s) predates the defaults audit: it set `withAvroSchema: false` and error-level logging, both of which favour Conduit. Passes J2a and J2b (2026-11-30) ran classic at defaults on AWS; I did not read them and their status is UNVERIFIED. **No classic result exists that is publishable** | `results.md` header note; `results-aws/20261130T180136-passJ2a-classic-defaults-items123/` |
| Engine A/B (not a Connect comparison) | `benchi/archv2-gate/results/20261127-metal-c7i24xl/`: arch-v2 vs classic on a bare-metal host, fake sinks, A/A floors 0.3% to 2.2%, 5 rounds. Qualified, and the strongest method evidence the repo has. It says nothing about Connect | `benchi/archv2-gate/results/README.md` |
| Merged engine-harness work | #2956 cross-engine harness, #3410 the gate run, #3413 4x4 and batch shapes, #3498 write-ahead of destination acks (merged 2026-12-06). Open: #3528 adds Postgres-destination arms for the #3498 control-vs-implementation gate. These measure engine against engine, not against Connect | `gh pr view` |
| In-process regression gate | `make bench-engine` and `.github/workflows/bench-engine.yml`, fake connectors, no Docker. A regression gate, never a published number | `CLAUDE.md`, _Process maturity_ |
| Site performance page | `src/pages/performance.mdx` in the site repository `ConduitIO/conduit-site` exists and is public. It carries a fixed-load 20,000 ops/s table (2026-10-20/21, arch-v2 preview, older build) and Pass O, with the withdrawals stated. It is hand-written, not generated, and labels everything preview-engine. Its history (#378 add, #382 unpublish, #392 qualified-only) shows two retractions already | `gh api` on that file |
| Pinned competitor versions in the kit | Debezium 3.2.4.Final on Kafka Connect 4.0.0 (`quay.io/debezium/connect:3.2`), broker `apache/kafka:4.0.0`, Confluent JDBC sink 10.9.6, Confluent S3 sink 12.1.11. **Stale**: on 2026-12-06 Maven Central lists Debezium 3.7.1.Final, `connect-runtime` 4.4.0, and `confluentinc/kafka-connect-jdbc` has tag v10.9.10. Whether Debezium 3.7.1 runs on the Connect runtime in the image, and which Confluent S3 sink is current, is UNVERIFIED | `tools/connect.Dockerfile`; Maven Central metadata; GitHub tags |
| Connect configuration in the kit | **Shipped defaults only**: one task per connector, no JVM heap setting, no producer or consumer overrides, and `batch.size` 3000 / `flush.size` 1000 on the sinks. Nothing a Connect operator would tune for throughput is tuned | `tools/compose-connect-kafka.yml`; `bench.yml` registration loops |
| Topology | **One host** runs the loader, Postgres, the broker, Connect or Conduit, and MinIO on tmpfs. The earlier document records a 2.3x loader ceiling margin against a 3x target | `README.md`; earlier document |
| Latency | `scripts/lag.py`: standing delay by Little's law, refuses saturated arms, "not a per-record percentile". `f309b6937` added a "latency instrument" whose scope I did not read; no percentile report is documented | `README.md`, "Latency, and why no run so far supports a latency claim" |
| Correctness | Counts at the sink only. No checksum, no duplicate or loss check beyond the count (grep for checksum and duplicate in `run.sh`, `loader/main.go` and `scripts/` finds none relevant). The engine chaos suite (`tests/chaos`) kills Conduit in process and has no Connect counterpart | grep; `tests/chaos` |
| Workloads missing | Kafka as a **source** (Kafka to Postgres, Kafka to S3), a generator control, any recovery measurement against Connect | `pipelines/*.yml`: every Conduit source is `builtin:postgres` |
| Cost | Pass O's 52 arm-runs took 2.06 h; the AWS runner has no hard runtime cap or self-halt | earlier document, _Failure modes_ |

Where the committed record stands, in one line each, so nobody quotes more than exists: **no classic-vs-Connect result
is publishable; arch-v2-vs-Connect is publishable only on Kafka (behind, 0.962 on 5 rounds) and as an unresolved
parity; no Kafka-source workload, latency percentile, recovery time or checksum has ever been measured against
Connect.**

### What "pass the sniff test" asks of us

The objections a developer raises on a vendor benchmark, each answered by a rule below:

1. _You tuned yours and left mine at defaults._ Tuning protocol.
2. _Everything ran on one box._ Host layout.
3. _You ran it once and picked the best number._ Five measured rounds, medians, IQR, A/A twins on both sides.
4. _Max throughput says nothing about latency._ Fixed-offered-load latency, open loop.
5. _Did it lose records?_ Count and checksum correctness on every run, plus a SIGKILL run.
6. _Your sink was a demo sink or tmpfs._ Real brokers, real S3, Confluent's production sinks.
7. _Old versions._ Pinned to the latest stable on the run date, with the date.
8. _I can't re-run it._ One command, committed configs, raw CSVs, cost per run.
9. _Show me where you lose._ The table is generated, and a loss cannot be dropped.

## Workloads

Each workload is one pair (Conduit vs Connect) in one shape, reported per engine. Every pair has the same bytes in and
the same ground truth out. Record shape for all four: key `id` (bigint) and a 256-byte payload column, a size recorded
in the environment spec (UNVERIFIED as the right size; decision 6).

| # | Workload | Conduit pipeline | Connect pipeline | Common infrastructure | Ground truth |
| --- | --- | --- | --- | --- | --- |
| W1 | Postgres CDC to Kafka | `builtin:postgres` source (`logrepl`, `snapshotMode: never`) to `builtin:kafka` destination, `acks: all` | Debezium Postgres connector (`pgoutput`, `snapshot.mode: never`) producing straight to the topic, no sink connector | Postgres, broker | Topic end offsets, plus checksum of every message (below) |
| W2 | Kafka to Postgres | `builtin:kafka` source to `builtin:postgres` destination | Confluent JDBC sink from the topic, `insert.mode: upsert` | Broker, destination Postgres | Row count and a per-row checksum aggregate on the destination |
| W3 | Kafka to S3 | `builtin:kafka` source to `builtin:s3` destination, `format: json` | Confluent S3 sink, `JsonFormat` | Broker, **real S3 bucket** in the run's region | Lines across objects, plus checksum |
| W4 | Generator to Kafka (control) | `builtin:generator` to `builtin:kafka` | Confluent `kafka-connect-datagen` to the topic, plus a **broker-ceiling arm** (`kafka-producer-perf-test` or the loader, same record size, same producer settings) | Broker | Topic end offsets |

- **W1 is the Debezium comparison.** It is the existing `conduit-kafka` and `connect-kafka` pair, kept so history is
  continuous, re-run on the new layout and versions. Debezium writes to the broker with no sink connector, which is the
  only like-for-like CDC arm.
- **W2 and W3 are the cleanest like-for-like pairs** and the ones the kit lacks: both sides read the same topic and
  neither needs a Postgres source. They are where Connect's sink tasks scale with partitions and where Conduit's
  single-source read path may lose. The topic is pre-filled for the capacity measurement and fed live for the latency
  measurement.
- **W4 is a control, not a result.** Its job is to show the broker and producer are not the limiter in W1, and to give a
  floor for every Kafka-destination number. A W4 arm that sits within 3x of the broker-ceiling arm marks W1 as
  broker-bound and the page says so.
- **Topic format is an open interface question, not an assumption.** The JDBC sink needs a schema'd record (JSON with an
  embedded schema, or Avro with a registry). Whether the Conduit Kafka source and Postgres destination consume that
  format at no processor cost, or need a `json.decode` or Avro decode step that Connect does not, decides what is
  equivalent. **Spike first** (0.5 day, G1 below): produce the topic, run both pipelines for a minute, and write the
  difference into the non-equivalence list. A processor Conduit needs and Connect does not is stated beside the table
  and is not hidden.
- **Real S3 for W3.** MinIO on tmpfs removes storage cost from both sides and was flagged "not production-shaped" in
  the earlier document. W3 runs against a bucket in the run's region through a VPC gateway endpoint. MinIO stays as a
  labelled secondary arm for anyone reproducing without an AWS account.
- **Redpanda Connect** stays "not measured: the Postgres CDC input needs an Enterprise licence", as in the earlier
  document.

Excluded on purpose: fan-out (Connect has no equivalent), the 50-table shape on the first page (kept in the repo, not
on the page, until the headline shapes are done), and the file sink as a headline (a demo sink).

## Systems

| Name | What runs | Version pinning |
| --- | --- | --- |
| `conduit-v2` | Conduit with `--preview.pipeline-arch-v2` | Release tag or RC SHA; image digest; each built-in connector version from `environment.txt` |
| `conduit-classic` | Same image, flag absent. **Shipped default today.** v0.24 and later need the hidden fallback or an older image; classic is removed in v0.25, so this arm has a hard expiry and the page says "last measured on vX.Y" | Same |
| `connect` | Apache Kafka Connect in **distributed mode** (the mode production uses, and what `quay.io/debezium/connect` runs), Debezium Postgres source, Confluent JDBC sink, Confluent S3 sink, `datagen` | Latest stable of each on the run date, by digest. The current pins are stale (see inventory) and the refresh is G11 |
| broker | One Kafka broker in KRaft mode, same image for every arm | Latest stable, digest. Replication factor, see decision 5 |

Both engines run from the **same Conduit image**; the only difference is the engine flag, as in `archv2-gate`. The
engine and whether it is the shipped default are in every table header.

## Tuning protocol (fair to Connect and Debezium)

This is where benchmarks lose developers, so the rule is fixed before any run and written into `published.json`.

**Three tiers per workload, each labelled in the table:**

1. **Defaults / defaults.** Both sides at shipped settings. Conduit overrides only what the workload requires (the
   kit's existing defaults audit). Connect is at Apache Kafka and connector defaults.
2. **Defaults / Connect tuned: the headline tier.** Conduit at shipped defaults, as `CLAUDE.md` requires for the
   Conduit headline; Connect with every setting its own documentation recommends for throughput. This tier is
   deliberately conservative against Conduit: a reader running a tuned Connect finds the page comparing against that,
   not against its untuned self.
3. **Tuned / tuned.** Each side tuned through configuration a user can set (never code), labelled TUNED, never the
   headline.

**Tunings that help Connect and Debezium, applied in tier 2.** Each cites the vendor document that recommends it, in the
config file next to the setting. UNVERIFIED until the cited document is read at build time; the list is the work item,
not a finding:

- Worker JVM heap sized to the host (the Debezium image's default is believed small, UNVERIFIED), and the GC choice.
- `tasks.max` equal to the partition count for sink connectors; Debezium Postgres is single-task by construction and
  that is stated, not tuned around.
- Debezium `max.batch.size`, `max.queue.size`, `poll.interval.ms`.
- Producer `linger.ms`, `batch.size`, `compression.type` set to the same codec the Conduit Kafka destination uses
  (the destination ships snappy per `results-kafka-gap.md`), and `acks=all` on both sides.
- Consumer `fetch.min.bytes`, `max.poll.records`, `fetch.max.wait.ms` for the sink tasks.
- JDBC sink `batch.size` and the Postgres JDBC driver's `reWriteBatchedInserts=true`, a documented large effect on
  batched inserts.
- S3 sink `flush.size`, `s3.part.size`, `rotate.interval.ms`, `rotate.schedule.interval.ms`.
- Equal broker, topic partition count and retention for both sides.

**Pre-registered tuning budget.** Tuning runs happen on a separate session from measurement, with the same bounded
effort per side (decision 7 proposes the budget), and the final settings are frozen before the measurement pass. A
setting that is proposed later by anyone (the issue template exists for it) triggers a re-run, not an argument. A
tuned arm that is slower than its untuned twin is reported as such.

**Resource normalisation.** Both sides get the **same instance type** and the same cgroup CPU and memory limits,
recorded in the environment spec. The earlier document's list of non-equivalences ("resource limits are not
normalised") closes here. Broker CPU and RSS are reported separately and added to the pipeline footprint on the paths
that need it: a Conduit Postgres-to-Postgres pipeline needs no broker, and a Debezium pipeline does, and the page shows
both "component" and "whole pipeline" figures instead of choosing the one that flatters.

## Metrics and how each is measured

| Metric | Method | Admissibility rule |
| --- | --- | --- |
| **Sustained throughput** | Delivered records per second at the sink over a 60 s window after warmup, counted at the sink (`wc -l`, `SELECT count(*)`, topic end offsets), never from engine metrics. Offered load above the slowest arm's capacity, from a loader whose measured ceiling is at least 3x the fastest arm | The ceiling rule and the A/A rule in `README.md`; inadmissible arms are listed with the reason and no number |
| **End-to-end p50 and p99 latency at fixed offered load** | **Open-loop** probe: records are scheduled at a fixed rate (several fractions of the slowest arm's measured capacity, for example 25%, 50% and 75%, chosen after the capacity pass) and each carries its **intended send time**, so a stalled pipeline cannot hide delay (coordinated omission). The observer timestamps arrival on the **same host** as the loader, so no cross-host clock error enters. Kafka: consume the output topic. Postgres: poll the destination for probe rows at a fixed short interval. S3: list and read the object, so S3 latency includes the flush interval by design. Percentiles from an HDR histogram, p50, p99, p99.9 and the max | An arm whose backlog grows across the window is reported saturated with no latency (the `lag.py` rule). The observer's polling interval is published beside every latency figure, because it sets the resolution |
| **CPU and RSS per record** | cgroup `cpu.stat` usage and `memory.peak` (or sampled RSS) per container over the window, divided by records delivered. JVM warmup is excluded by the warmup round; JIT-warm and cold-start footprints are both published | Reported for the arms at **the same delivered rate** (the fixed-load session), because a per-record figure at different rates compares different loads. `operator-shape.py`'s refusal to call an unequal-work memory ratio an efficiency claim is kept |
| **Startup time and recovery time after SIGKILL** | Startup: process start to first record delivered. Recovery: `kill -9` of the worker or Conduit process mid-stream under load, restart by the supervisor (compose restart policy, same for both), time to the first new record at the sink and to the backlog returning to its pre-kill level. Five kills per arm, spaced | The correctness check below runs on the recovered stream: recovery that loses or reorders records is a failure, not a fast result |
| **Correctness** | Every record carries a unique id and a payload checksum written by the loader. After the run a checker reads the **sink** and verifies each id appears exactly the expected number of times, with the right checksum, in per-partition order. W1: compare against the loader's change log. W2: compare the destination table's content hash with a reference computed by the loader. W3: parse every object. A run with any loss is **invalid** and shown as such. Duplicates are counted and reported: at-least-once permits them after a crash, and the page says how many each system produced | A throughput number from a run that failed correctness is withheld. Correctness is verified at the sink, not from engine counters, as with throughput |

What the checker will find is not assumed. Conduit and Connect are both at-least-once across a crash, so duplicates
after SIGKILL are expected from both; "exactly the expected number of times" means exactly once on a clean run and a
counted, bounded duplicate window after a kill.

## Method

- **Hosts, named and separate.** Source and loader on one host, the broker on one, the system under test on one, the
  sink on one. The loader host is larger than the others so that the 3x ceiling margin holds; the system under test is
  the same instance type for Conduit and Connect, run one at a time. A proposed layout is in _Cost_: one
  `c6i.8xlarge` for the loader and the source Postgres, and `c6i.4xlarge` for each of the broker, the system under
  test and the sink. Instance types are a decision (decision 4), but the **separation is not**: shared-CPU runs are what
  the earlier document identified as the first reason a developer would discount the result.
- **Placement and network.** One region and one availability zone, one cluster placement group, private addresses,
  on-demand instances (not spot). Network round trips between hosts are measured and published.
- **Clock.** The latency observer and the loader share a host. Where a sink-side timestamp is unavoidable the AWS Time
  Sync offset is measured and published, and a latency figure smaller than that offset is withheld.
- **Steal.** `vmstat` steal is recorded per window; a round above 1% is disqualified and the maximum is published
  (earlier document, rule 4). Nothing else runs on the hosts during a session.
- **Warmup and rounds.** One discarded warmup per arm, then **at least 5** measured rounds. Arms are interleaved in
  rotated order, never run as blocks (`METHODOLOGY.md`). The JVM warmup is long, so the warmup window for Connect arms
  is set by observing when its throughput stops moving, and published.
- **Reporting.** Median with min to max and the interquartile range, and every per-round value in the committed CSV.
  No best-of.
- **A/A noise floor, both sides.** Every arm has an identical twin in the same session, so each pair's floor is
  measured on the arm being compared. A pair is **resolved** only when its median delta exceeds twice the larger of the
  two floors and 2%, the rule `.github/scripts/bench_engine_compare.py` applies. Otherwise the page says "within noise"
  and states the width.
- **Versions pinned, on the date.** Image digests for the broker, Connect, each connector, Postgres, and Conduit; the
  Conduit connector versions; the kernel and Docker versions; the date. Competitor versions are the latest stable on
  the run date.
- **Raw data committed.** `runs.csv`, per-round CSVs, `vmstat`, cgroup samples, latency histograms, correctness
  reports, `environment.txt`, configs.
- **One command to reproduce** (from the earlier document, extended):

  ```text
  make bench-publish-aws AWS_PROFILE=<profile> CONDUIT_REF=<release tag or sha> RUN_LABEL=<label>
  ```

  A name for the proposal. It provisions the hosts through the committed Terraform, runs the matrix, writes the results
  directory, runs the summariser and `publish_check.py`, and does not destroy a host whose results it cannot confirm
  were collected. It prints the expected instance-hours and cost before it asks to proceed, and enforces a hard runtime
  cap.
- **Cost per run is published** on the page and in `environment.txt`.
- **Where Conduit loses.** The page is generated from the results and **a pair cannot be omitted**: a missing pair
  fails the check. Each table row reads "faster beyond noise", "within noise" or "slower beyond noise", with the width.
  A "Where Conduit loses" section is generated from the rows whose verdict is worse, and is not edited by hand. If no
  pair is a loss the section says so, which is itself checked.

## Threats to validity

| Threat | Effect | What the suite does, and what it cannot |
| --- | --- | --- |
| We wrote the Connect configs, and Connect experts know them better | A legitimate "you mis-tuned it" | Vendor-cited settings, tier 2 headline, an issue template to propose a setting, re-run on an accepted one. Cannot prove no better setting exists |
| Conduit is the only party that chose the workloads and the record shape | Workloads that suit us | Four workloads picked from the migration shapes people actually run, plus a control. 256-byte rows are one shape; a size sweep is not in this plan (decision 6) |
| The latency probe's polling interval sets its resolution | Quantised p50 on fast arms | Interval published beside every figure; observer co-located with the loader |
| Open-loop schedule and the loader itself add jitter | A floor under p99 | The loader's own scheduling error is measured with a no-pipeline arm and subtracted or reported |
| A single broker, replication 1, makes `acks=all` cheap | Kafka-bound results flatter both | Stated; a three-broker secondary run is decision 5 |
| Cloud noisy neighbours | Steal | Steal recorded and gated; `c6i` is not metal. The engine gate used `c7i.metal-24xl` for zero steal; the cost is in decision 4 |
| JVM warmup, GC and JIT make Connect numbers drift | A round that is not steady state | Warmup set by observation; both cold-start and warm footprints published; per-round values committed |
| Debezium emits schemaless JSON while Conduit's Postgres source defaults to Avro with schema registration | Favours Connect in W1 | Kept at the Conduit default (rule: shipped default is the headline) and listed as a non-equivalence; an Avro-off arm is TUNED only |
| The classic engine is deprecated and removed in v0.25 | A classic number is short-lived | Labelled with its last-measured release; no claim that classic is what users should run |
| Different payload bytes on the wire (OpenCDC JSON vs the Debezium envelope) | Bytes per record differ | Count-based ground truth, bytes per record published, as the kit already does |
| Real S3 adds variance | Wider A/A floor on W3 | The floor is measured and the "resolved" rule absorbs it; MinIO secondary arm |
| One region, one day, one instance family | Not general | Stated on the page; the reproduce command is the answer, and a second region rehearsal is in the test plan |
| Correctness checker bugs | A false pass or false failure | The checker has its own fault-injection tests (drop, duplicate, reorder, corrupt) that must fail it |
| Regression to the mean after tuning on the same session | Over-fitted tuning | Tuning and measurement are separate sessions with frozen settings |
| We compare a 2026 Conduit to whatever Connect was current on the run date | Connect moves | Versions and date on the page; staleness check; re-run per minor |

## Publishing

1. **A public results repository.** Recommendation: a new repository, `ConduitIO/benchmarks`, holding raw results,
   committed configs, the environment specs, `published.json`, the report generator and the generated Markdown. The
   committed results in this tree are already 276 MB (`benchi/v021-cdc-parity/results-aws`, mostly diagnostic passes),
   which does not belong in every engine clone. The **harness stays in `conduit/benchi/`** until the first publication
   (moving it mid-build costs more than it buys), and `run-aws.sh` writes a results directory the other repository
   ingests. Alternative: a `results/` directory in `benchi/`. See _Alternatives_.
2. **A generated page** (`vs-kafka-connect-and-debezium.md`) and `published.json` naming the run directories behind each
   table. CI regenerates the page and fails on a diff (the `validate-generated-files` pattern). A number that is not in
   committed results cannot exist on the page.
3. **The Conduit site.** The existing `src/pages/performance.mdx` in the site repository is replaced by a page built
   from the generated
   Markdown, not edited by hand. It carries both engines, the shipped-default label, the non-equivalence list in full
   under the tables, the threats, the cost per run and the reproduce command. Its withdrawn-claims history stays.
4. **`llms.txt` and `llms-full.txt`** gain an entry in the same PR that links the page (`CLAUDE.md`: docs source and
   `llms.txt` are maintained together).
5. **No announcement** until the page has been read line by line by DeVaris and the reproduction rehearsal has passed.

## Alternatives

### A. Extend the one-host kit and publish its numbers (rejected)

Cheapest, about one third of the cost. Lost because a developer's first objection is shared CPU, and the kit's own 2.3x
ceiling margin already says the loader is nearly the limiter. It also cannot host W2 and W3 honestly, since the broker
and the sink share a CPU budget with the system under test.

### B. Use `kafka-connect-datagen` and `kafka-producer-perf-test` style micro-benchmarks only (rejected)

Quick and clean, and these are the W4 control. Lost as the whole answer because they measure the broker and the
producer path, not a CDC or sink pipeline, and so say nothing about Debezium or the JDBC and S3 sinks.

### C. Publish the in-process `bench-engine` numbers (rejected)

Reproducible without AWS. Lost because fake connectors compare Conduit's engine to itself, not to Connect, and
`CLAUDE.md` makes `bench-engine` a regression gate.

### D. Ask a third party to run it first (kept as a supplement)

The strongest evidence of fairness. It has no schedule we control, so it complements and does not replace the
rehearsal in _Test plan_. The reproduce guide is written so it is possible.

### E. Results in `benchi/` (kept as the fallback)

No new repository, history stays with the harness. Lost as the recommendation only because of size and because a
separate repository can be cloned and audited without the engine. If DeVaris prefers one repository, nothing else in
this design changes.

## Failure modes

| Failure | Effect | Mitigation |
| --- | --- | --- |
| A harness bug yields a wrong number after publication | A retraction, the thing `METHODOLOGY.md` already records once | `publish_check.py` rules, the harness's own tests in `benchi.yml`, first publication read line by line, strike-through withdrawal policy |
| Correctness checker reports a loss in Conduit | A data-loss finding, sev-0 by `CLAUDE.md` | The suite does **not** suppress it. A loss on any run is escalated as a data-integrity bug and the run is reported failed, never rounded into a throughput figure |
| The checker reports duplicates in Connect | An uncomfortable result for the other side | Reported with the same prominence as Conduit's |
| Connect arm fails to start on the refreshed versions | No competitor number | Falls back to the last working pin and states why; Debezium and Connect compatibility is checked in G11 before any run |
| Spend overrun | A surprise bill | Hard runtime cap and a sweeper (G5); per-run cost printed before proceeding; DeVaris approves the cap in decision 8 |
| A run leaves hosts running | Spend, and unread results | `should-destroy.sh` fails closed on unread results, so the sweeper and the cap are the control |
| Classic and arch-v2 are compared across different Conduit images | The engine delta includes a code delta | Same image, same digest, flag only |
| A newer Debezium or Connect is released during the project | A stale comparison | The version and date are on the page; the staleness workflow from the earlier document |
| The loser pair is a destination Conduit is shipping a fix for | A result that ages quickly | The page shows the run's date and release, history is kept in `published.json`, and a fix is shown as a later row, not by rewriting the earlier one |

None of this changes the data path. The seven data-integrity invariants are untouched by these PRs. The suite's
correctness check is a read-only verifier at the sink.

## Upgrade, rollback, observability

- **Rollback.** The page is generated; delete or banner it. Raw results stay committed. A wrong number is struck
  through with the reason and date, never edited in place. Harness changes are additive (new arms, new scripts), so
  existing arms and `summarize.py` outputs keep their meaning; the existing self-tests in `benchi.yml` cover that.
- **Upgrade.** Each minor release re-runs on the release candidate SHA before the 48-hour merge freeze. v0.24 flips the
  default; the page then reads "arch-v2 (shipped default)" and the classic column is marked "deprecated, removed in
  v0.25", then dropped at v0.25.
- **Observability.** `published.json` is a history: per publication, the run directories, versions, per-pair ratio,
  floors, verdict class, steal, ceiling margin, correctness result and cost. A ratio trend across releases falls out of
  it, so a Conduit regression against Connect is visible over time. A `benchmarks` issue label collects reproduction
  reports and tuning proposals. A runbook entry under `docs/operations/benchmarks.md` covers a disputed or stale number.

## Test plan

- **Checker tests**: fault-injected sinks (a dropped record, a duplicate, a reorder, a corrupted payload) must each fail
  the checker, and a clean sink must pass.
- **Latency probe tests**: a synthetic sink with a known fixed delay must report that delay within the poll interval;
  an overloaded fake must be refused as saturated; a stalled fake must show the stall in p99 (the coordinated-omission
  test).
- **`publish_check.py` fixtures**: one failing fixture per rule (four rounds, a Connect arm with no twin, a pair inside
  the floor reported as a win, a missing pair, an inadmissible arm with its number printed, a hand-edited number, a
  tuned Connect arm without its citation, "shipped default" on a non-default engine, steal at 2%). Each fails; the clean
  fixture passes.
- **Renderer golden test** on a committed small results set, and CI regenerate-and-diff.
- **Harness tests** following the `test-run-aws-forwarding.sh` pattern: the env reaches every host; the Kafka-source
  arms are listed in `run.sh`, `bench.yml` and the README consistently (the `test-ackbytes.sh` pattern).
- **A reproduction rehearsal** by a second agent in a fresh AWS account and a different region, following only the
  guide. It passes when every resolved pair lies within the stated tolerance.
- **No performance number is asserted in this document.**

## Harness readiness and work estimate

Model: agent-days of 8 h, build plus review, as in the earlier document (a Tier 2 PR carries 0.25 day of review, a
Tier 1 PR 0.5). Estimates are mine and carry the usual error; the range is the build range, wide where the interface is
unverified. "Old" marks work already estimated in `20261203-benchi-results-vs-kafka-connect.md` (P1 to P10) and not
double-counted in the total.

| # | Missing piece | What exists now | Build days | Tier | Old |
| --- | --- | --- | --- | --- | --- |
| G1 | **Kafka-source arms for W2 and W3**: Conduit `builtin:kafka` pipelines, Connect sink-only arms, topic pre-filler, format-interop spike | Only Postgres sources | 3.5 (2.5 to 5.5) | 2 | no |
| G2 | **Generator-to-Kafka control** and the broker-ceiling arm; datagen in the Connect image | Nothing | 1.5 | 2 | no |
| G3 | **Tuned Connect configs**, each setting cited; tier labelling in the summariser | Connect at defaults | 2.0 | 2 | P4 |
| G4 | **Connect A/A twins on every arm**, steal parsing and disqualification, rounds default 5 | Twin on `connect-kafka` only; steal not read | 2.0 | 2 | P2 |
| G5 | **Four-host Terraform and runner**: loader, broker, system-under-test, sink hosts, placement group, private network, env forwarding to all hosts, hard runtime cap and sweeper, cost print | One host; no cap | 5.0 (4 to 7) | 2 | P3 (2.0) |
| G6 | **Real S3** for W3 (bucket, instance role, gateway endpoint), MinIO kept as secondary | MinIO on tmpfs | 1.5 | 2 | no |
| G7 | **Open-loop latency probe** and observers (Kafka, Postgres, S3), HDR histograms, clock-offset check, probe self-test | `lag.py` standing delay only | 4.0 (3 to 6) | 2 | no |
| G8 | **Correctness checker**: per-record id and checksum in the loader, sink verifiers for topic, table and objects, duplicate counting, fault-injection tests | Counts only | 4.0 (3 to 5) | 2 | no |
| G9 | **SIGKILL recovery timer** for Conduit and Connect, with the checker run on the recovered stream | `tests/chaos` is in-process and Conduit-only | 3.0 | 2 | no |
| G10 | **CPU and RSS per record** from cgroups at fixed rate; cgroup limits applied to both sides | Peak memory per arm from `docker-stats.csv` | 1.5 | 2 | no |
| G11 | **Version refresh** to current stable Debezium, Connect, Confluent sinks, broker; compatibility check; re-baseline the kit | Pins listed as stale in the inventory | 1.5 (1 to 3) | 2 | no |
| G12 | **Classic and arch-v2 from one image**, engine label in the environment spec and tables | `CONDUIT_ENGINE` exists | 0.5 | 2 | no |
| G13 | **`publish_check.py`**, `published.json` schema, report generator, rules, fixtures | None | 4.0 | 2 | P1, P6 (3.5) |
| G14 | **Results repository**, CI regenerate-and-diff, staleness workflow (`.github/`, so Tier 1 by the CODEOWNERS path floor) | None | 2.0 | 1 | P9 (1.0) |
| G15 | **Site performance page** from the generated Markdown, and `llms.txt` | Hand-written page | 1.0 | 2 | P7 |
| G16 | **`REPRODUCE.md`**, one command, tolerance statement, issue templates, rehearsal | `run-aws.sh` | 1.5 | 2 | P8 |
| G17 | **Explain the Postgres-destination Connect drop** (about 18k to 11.0k rows/s) before W1-adjacent Postgres numbers are published | Open | 2.5 | 2 | P5 |
| G18 | **The qualified run**: commit results, notes, generate, first publication | | 1.5 | 2 | P10 |
| | **Total build** | | **42.5** | | |

Arithmetic: 3.5 + 1.5 + 2.0 + 2.0 + 5.0 + 1.5 + 4.0 + 4.0 + 3.0 + 1.5 + 1.5 + 0.5 + 4.0 + 2.0 + 1.0 + 1.5 + 2.5 + 1.5 =
**42.5**. Review: seventeen Tier 2 PRs at 0.25 plus G14 (Tier 1) at 0.5 = 4.75, so about **47.25 agent-days**. Of
that, the old document already covers 2.0 + 2.0 + 2.0 + 3.5 + 1.0 + 1.0 + 1.5 + 2.5 + 1.5 = 17.0 build days (G3, G4,
the Terraform part of G5, G13, G14, G15, G16, G17, G18); **new work is 25.5 build days**.
Sequence: G12, G4, G11 first (they change what a run means); G5 next; G1, G2 and G6 in parallel; G7, G8 and G9 in
parallel after G5; G10 beside them; G13 early so the rules exist before the first result; G3 and G17 before any
publication run; G14 to G16 last. Critical path: G11, G5, then the longest of G1, G7 and G8, then G18, G15 and G16. I
have not scheduled it; wall clock depends on parallel agents and on AWS availability.

## Cost estimate (AWS)

Prices on-demand, **UNVERIFIED** (I could not fetch a price list in this session): `c6i.8xlarge` about $1.36/h and
`c6i.4xlarge` about $0.68/h list in us-east-1 (the earlier document uses the same figures; the kit runs in `us-west-1`,
where list prices are higher, so treat the totals as a floor), gp3 at 1192 MiB/s and 40,000 IOPS about $0.31/h as
quoted earlier. Layout: one `c6i.8xlarge` plus three `c6i.4xlarge` plus two high-throughput volumes and one small one.

- Hourly: 1.36 + 3 x 0.68 = 3.40, plus volumes 2 x 0.31 + 0.15 = 0.77, so **about $4.17 per hour**.
- Time per arm-run: **2.38 min**, from Pass O (52 arm-runs in 2.06 h, `runs.csv` timestamps), plus 25% for topic
  pre-fill, probe setup and teardown on the new workloads: 3.0 min.

| Scope | Arms | Arm-runs (x6: 1 warmup + 5) | Hours | Cost |
| --- | --- | --- | --- | --- |
| **Full publication pass**: 24 defaults arms (4 workloads x 3 systems x A/A twin), 8 Connect-tuned (4 x A/A), 16 Conduit-tuned (2 engines x 4 x A/A), 4 ceilings = 52; latency at 3 loads for 3 systems x 4 workloads = 36 arms; 60 SIGKILL runs (12 arms x 5 kills) | 52 + 36 | 52 x 6 + 36 x 6 + 60 = 588 | 588 x 3.0 min = 29.4 h | **about $123** |
| **Lean pass** (tiers 1 and 2 only: defaults plus Connect-tuned, one latency load, 30 kills) | 36 + 12 | 36 x 6 + 12 x 6 + 30 = 318 | 15.9 h | **about $66** |

Arithmetic: 588 x 3.0 min = 1,764 min = 29.4 h; 29.4 x 4.17 = 122.6. 318 x 3.0 = 954 min = 15.9 h; 15.9 x 4.17 = 66.3.

Cost to build and publish, assuming each validation run is a fraction of a pass:

| Item | Hours | Cost |
| --- | --- | --- |
| Four-host smoke run (G5) | 2 | about $8 |
| Per-workload validation, four workloads (G1, G2, G6) | 12 | about $50 |
| Latency probe and checker validation (G7, G8) | 6 | about $25 |
| Tuning sessions, Connect and Conduit, separate from measurement (G3) | 12 | about $50 |
| Postgres-destination diagnostics, one host (G17), 4.8 h at about $1.67 | 4.8 | about $8 |
| Dress rehearsal, full pass | 29.4 | about $123 |
| Qualified full pass, publication | 29.4 | about $123 |
| One re-run reserve | 29.4 | about $123 |
| S3 requests and storage (about 588 runs at a few thousand PUTs each, same-region transfer free) | n/a | under $5, UNVERIFIED |
| **Total to first publication** | about 125 h | **about $515, range about $400 to $700** |

**Recurring**: about **$123 per minor release** for the full pass, **$66** lean. The range allows for the us-west-1
price premium and for a validation run that must be repeated. Nothing in this PR launches an instance or spends money.

## Decisions for DeVaris

1. **Publish now with the default engine labelled, or hold until the v0.24 flip.** The earlier document recommends
   holding the public link until a shipped-default run exists, because "shipped defaults" then meant arch-v2 and was
   not true. Classic **is** the shipped default today, so a page that shows classic as "shipped default" and arch-v2 as
   "preview, default in v0.24" is accurate now, and today's page is already public and preview-only. Recommend:
   publish at v0.23 with both columns and the labels, because the request is to make it public and each statement is
   true. Counter-risk: classic numbers may be poor (the October pre-audit run had classic at 0.30x on Postgres and
   Kafka destinations with batching unset, **stale and unmeasured at defaults on current code**), and a public page of
   classic losses is what the page then shows. That is the honest outcome and is not a reason to hold.
2. **Headline tier.** Recommend tier 2 (Conduit at shipped defaults against Connect tuned by its own documentation),
   because it is the hardest comparison that still follows the "shipped defaults are the Conduit headline" rule.
3. **Results repository.** `ConduitIO/benchmarks` (recommended) or `benchi/results/`. Needs a decision before G14.
4. **Instance layout and type.** Recommend the four-host layout in _Cost_ and a move to a metal host only if steal ever
   exceeds 1%. A metal run is about $4.28/h on the engine-gate host (UNVERIFIED), roughly the whole-layout price, but
   a single metal host fails the "separate hosts" rule on its own.
5. **Broker durability.** One broker with replication 1 (cheaper, flatters both sides) or three brokers with
   replication 3 (what many users run; roughly three times the broker cost). Recommend one broker for the headline and
   a three-broker secondary run on W1 and W4 only.
6. **Record shape.** 256-byte rows as the headline, or a size sweep (adds about a third to arm count). Recommend the
   single shape now and a sweep as a follow-up, stated as a limit.
7. **Tuning budget.** Proposal: the same fixed number of tuning hours per side, on a separate session. The number is
   DeVaris's.
8. **Spend.** Approve a cap. Recommended cap for build through first publication: **$700**, with the lean pass as the
   fallback if the cap binds. No spend happens until this is approved.
9. **Redpanda Connect** stays a "not measured" row. **Withdrawal policy** is as in the earlier document, rule 10.
10. **Versions.** Move the kit to the current stable of every competitor component (G11) before any run, accepting that
    Pass O and the Kafka A/A runs become non-comparable history.

## Related

- `20261203-benchi-results-vs-kafka-connect.md` (the publication gate; this document extends it and changes its
  decision 1 only as set out above)
- `20261203-archv2-default-flip-plan.md`
- `20261203-archv2-gate-evidence-scheduled-run-and-migration-shapes.md`
- `20261130-cdc-position-encoding-and-the-ack-path.md`
- `docs/operations/classic-engine-deprecated.md`
- `benchi/METHODOLOGY.md`, `benchi/v021-cdc-parity/README.md`, `benchi/v021-cdc-parity/results-kafka-gap.md`
- `benchi/archv2-gate/results/README.md`
- ROADMAP v0.23 "Published, reproducible benchi results vs Kafka Connect"; ROADMAP v0.24 default engine flip
