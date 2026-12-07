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
  broker-bound path is the Kafka arm, and under this document's noise-floor definition it is a **resolved loss**:
  Conduit's median is 3.82% below Connect's (ratio 0.962), against a resolution threshold of 2.48%, in 5 of 5 rounds
  (see _Inventory_ and _Method_). It is about 1.5 times the threshold, so it is resolved, though not by a wide
  margin, and the direction is not in doubt. The plan reports it and does not wait for it to close.
- **Setup first, runs later.** DeVaris asked for the setup to be documented and vetted now. This document is that; it
  also lists every unverified premise with the step that verifies it (_UNVERIFIED register_), and no run is made
  until the spend is approved.

Nothing is measured in this document. Every number below is quoted from a committed result with its path, or is in
the _UNVERIFIED register_, or is a cost formula with its inputs shown.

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
| Kafka arm with a Connect A/A twin | **5 rounds**, 2026-12-04: median 152,708/s (Conduit) against 158,777/s (Connect), ratio 0.962, delta 3.82% (per-round ratios 0.964, 0.969, 0.962, 0.939, 0.946). Under the floor definition in _Method_ (the one `bench_engine_compare.py` uses): Conduit floor 1.06%, Connect floor 1.24% (A/A median offset 1.00%, half-range 1.24%), pair threshold max(2 x 1.24%, 2%) = 2.48%. **Resolved loss**, at about 1.5 times the threshold; Conduit is below Connect in 5 of 5 rounds. The earlier "A/A max 2.09%" is a different statistic (largest per-round delta between twins) and is not used here. The `connect-kafka-aa` twin the earlier document called missing exists since #3602 | `results-aws/20261204T060923-kafka-aa-floor/`, `results-kafka-gap.md` |
| Classic engine results | **Stale and laptop-adjacent.** `results.md` (2026-10-19/20, `c6i.2xlarge`, 20,000 ops/s) predates the defaults audit: it set `withAvroSchema: false` and error-level logging, both of which favour Conduit. Passes J2a and J2b (2026-11-30) ran classic at defaults on `c6i.8xlarge`, 3 rounds, with the loader-ceiling arm and the Conduit plain, `-pg`, `-s3` and `-kafka` arms with their `-aa` twins, but **have no Connect arms** and no NOTES.md, so they cannot give a classic-vs-Connect ratio. **No classic result exists that is publishable** | `results.md` header note; `results-aws/20261130T180136-passJ2a-classic-defaults-items123/` |
| Engine A/B (not a Connect comparison) | `benchi/archv2-gate/results/20261127-metal-c7i24xl/`: arch-v2 vs classic on a bare-metal host, fake sinks, A/A floors 0.3% to 2.2%, 5 rounds. Qualified, and the strongest method evidence the repo has. It says nothing about Connect | `benchi/archv2-gate/results/README.md` |
| Merged engine-harness work | #2956 cross-engine harness, #3410 the gate run, #3413 4x4 and batch shapes, #3498 write-ahead of destination acks (merged 2026-12-06). Open: #3528 adds Postgres-destination arms for the #3498 control-vs-implementation gate. These measure engine against engine, not against Connect | `gh pr view` |
| In-process regression gate | `make bench-engine` and `.github/workflows/bench-engine.yml`, fake connectors, no Docker. A regression gate, never a published number | `CLAUDE.md`, _Process maturity_ |
| Site performance page | `src/pages/performance.mdx` in the site repository `ConduitIO/conduit-site` exists and is public. It carries a fixed-load 20,000 ops/s table (2026-10-20/21, arch-v2 preview, older build) and Pass O, with the withdrawals stated. It is hand-written, not generated, and labels everything preview-engine. Its history (#378 add, #382 unpublish, #392 qualified-only) shows two retractions already | `gh api` on that file |
| Pinned competitor versions in the kit | Debezium 3.2.4.Final on Kafka Connect 4.0.0 (`quay.io/debezium/connect:3.2`), broker `apache/kafka:4.0.0`, Confluent JDBC sink 10.9.6, Confluent S3 sink 12.1.11. **Partly stale**: on 2026-12-06 Maven Central lists Debezium 3.7.1.Final, and the JDBC sink 10.9.10 is on Confluent's Maven. The S3 sink pin, 12.1.11, **is current** (newest 12.x on Confluent's Maven). The Connect runtime is **not pinned independently**: the Debezium image brings its own (3.2 brings 4.0.0; the 3.7 image's Dockerfile has `KAFKA_VERSION=4.3.1`), so the refresh is to the Debezium 3.7 image with its bundled 4.3.1, not to the newest `connect-runtime` on Maven (4.4.0). Compatibility of the 3.7 image with the kit's sink plugins is in the _UNVERIFIED register_ | `tools/connect.Dockerfile`; Maven Central metadata; GitHub tags |
| Connect configuration in the kit | **Defaults, except what a sink needs to run**: one task per connector, no `HEAP_OPTS`, no producer or consumer overrides. Set beyond defaults in `bench.yml`: `flush.size` 1000 (required, no default), S3 `rotate.interval.ms` 1000, JDBC `max.retries` 10 and `retry.backoff.ms` 3000 (JDBC `batch.size` 3000 is the default). Nothing a Connect operator would tune for throughput is tuned | `tools/compose-connect-kafka.yml`; `bench.yml` registration loops |
| Topology | **One host** runs the loader, Postgres, the broker, Connect or Conduit, and MinIO on tmpfs. The earlier document records a 2.3x loader ceiling margin against a 3x target | `README.md`; earlier document |
| Latency | `scripts/lag.py` (added with `scripts/test-lag.py` by `f309b6937`, #3431): standing delay by Little's law, refuses saturated arms, "not a per-record percentile". No percentile report exists | `README.md`, "Latency, and why no run so far supports a latency claim" |
| Correctness | Counts at the sink only. No checksum, no duplicate or loss check beyond the count (grep for checksum and duplicate in `run.sh`, `loader/main.go` and `scripts/` finds none relevant). The engine chaos suite (`tests/chaos`) kills Conduit in process and has no Connect counterpart | grep; `tests/chaos` |
| Workloads missing | Kafka as a **source** (Kafka to Postgres, Kafka to S3), a generator control, any recovery measurement against Connect | `pipelines/*.yml`: every Conduit source is `builtin:postgres` |
| Cost | Pass O's 52 arm-runs took 2.06 h; the AWS runner has no hard runtime cap or self-halt | earlier document, _Failure modes_ |

Where the committed record stands, in one line each, so nobody quotes more than exists: **no classic-vs-Connect result
is publishable; arch-v2-vs-Connect is publishable only on Kafka (a resolved loss, 0.962 on 5 rounds, under the
_Method_ floor definition); no Kafka-source workload, latency percentile, recovery time or checksum has ever been
measured against Connect.**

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
in the environment spec (the size is in the _UNVERIFIED register_; decision 6).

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
- **Partitions, parallelism and offsets are pre-registered, not left at the kit's default.** The kit creates topics with
  `KAFKA_NUM_PARTITIONS=1`, which would make `tasks.max` a no-op and remove Connect's main scaling lever. Proposed: W1
  topic one partition per source table (Debezium is single-task per connector, stated, not tuned around); W2 and W3
  input topics **12 partitions** (a number DeVaris can change in decision 6, frozen before any run). Conduit's shipped
  shape is one pipeline with one Kafka source (one consumer in a group); Connect's shipped shape is `tasks.max=1`.
  Tier 1: both at one. Tier 2: Connect `tasks.max=12` (its documented way to scale) and Conduit unchanged, which is
  deliberately hard on Conduit. Tier 3: Conduit runs N pipelines in one consumer group with N equal to Connect's
  `tasks.max`, so parallelism matches. Starting offset for the pre-filled drain: Conduit Kafka source
  `readFromBeginning: true` and Connect consumer `auto.offset.reset=earliest` (via the worker's
  `consumer.override.*`), both with a fresh consumer group per run; the exact setting names are checked against the
  connector specs in G1.
- **W4 is a control, not a result.** Its job is to show the broker and producer are not the limiter in W1, and to give a
  floor for every Kafka-destination number. The rule, pre-registered: let C be the broker-ceiling arm's rate (same
  record
  size, partitions, `acks=all`, compression and producer count, on the same broker host). A workload's Kafka-destination
  arm that delivers **at least 80% of C** is labelled "broker-bound: this number measures the broker"; between 50% and
  80% "near the broker limit"; below 50% no label. The 80% and 50% cut-offs are judgment, calibrated against the
  measured C in G2 and then frozen **before any W1 run**, so the cut-offs cannot be chosen after seeing the Kafka-
  destination results.
  The reasoning: 80% is the point past which a further 25% of broker headroom would be needed to see a difference; 50%
  is
  the point below which a broker at half its ceiling is unlikely to be the limiter. Calibration uses C and the W4 arms
  only (does the control reproduce C within its own A/A floor); it never looks at a W1 rate. Today's W1 numbers
  (Conduit about 152,700/s on a Kafka
  arm at 39% to 44% of a loader ceiling, not of a broker ceiling) cannot be placed on this scale: no broker ceiling has
  been measured.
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
| `connect` | Apache Kafka Connect in **distributed mode** (the mode production uses, and what `quay.io/debezium/connect` runs), Debezium Postgres source, Confluent JDBC sink, Confluent S3 sink, `datagen` | Latest stable of each on the run date, by digest. The Connect runtime is the one **bundled in the Debezium image** (4.3.1 for Debezium 3.7), not pinned separately; the broker image is the same Kafka version. The refresh is G11 |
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
   headline, and always inside the durability floor below.

**Durability floor, every tier, both sides, enforced by `publish_check.py`.** No tier may lower a delivery or
durability guarantee to gain speed, on either side. Concretely: Kafka producers keep `acks=all` and
`enable.idempotence=true` (and `min.insync.replicas` as the broker's shipped value); the destination Postgres keeps
`synchronous_commit=on`, `fsync=on` and `full_page_writes=on` at their shipped values, and the source Postgres keeps its
shipped durability settings (the kit's `max_wal_size` and `checkpoint_timeout` settings are capacity settings, recorded,
and apply to both sides); sink commit/ack happens only after the destination write is durable, so no offset commit,
flush or Conduit ack before it, no `linger`-style change that acknowledges early, and no `sdk.batch.*` or Connect
`offset.flush.interval.ms` value that lets a record be acknowledged upstream before it is written downstream
(`CLAUDE.md`, invariant 1). **Where each setting is read from**, captured by the harness into the run directory and
read by `publish_check.py`:

| Side and setting | Source the harness captures |
| --- | --- |
| Connect producer and consumer (`acks`, idempotence, offsets) | The worker's `ProducerConfig values` and `ConsumerConfig values` log dumps, plus `GET /connectors/<name>/config` for each connector |
| Debezium and sink connector settings | `GET /connectors/<name>/config` and `GET /connector-plugins` for the version |
| Source and destination Postgres (`synchronous_commit`, `fsync`, `full_page_writes`) | `SHOW ALL` on each instance at the start of each session |
| Broker (`min.insync.replicas`, topic configs) | `kafka-configs --describe --all` for the broker and each topic |
| Conduit (Kafka destination `acks`, batching, Postgres and S3 settings) | The pipeline YAML as run, plus each connector's specification defaults at the pinned version |

**A setting the check cannot read fails the publication closed**, never passes by omission. The clause "no ack before
the
write is durable" is **not a configuration check**: it is an engine property (invariant 1) and cannot be proved from
settings. It is enforced by the **correctness checker on the SIGKILL sessions**, where an acknowledged-then-lost record
shows as a loss. The config fixtures cover the settings in the table; the kill sessions cover the property. Batch size
and delay may change, because they trade latency for
throughput without lowering the guarantee; that is stated beside any tuned number.

**Tunings that help Connect and Debezium, applied in tier 2.** Each cites the vendor document that recommends it, in the
config file next to the setting. The citations are read at build time (G3, see the _UNVERIFIED register_); the list is
the work item, not a finding:

- Worker JVM heap sized to the host (what the default heap is, is in the register), and the GC choice.
- `tasks.max` equal to the partition count for sink connectors; Debezium Postgres is single-task by construction and
  that is stated, not tuned around.
- Debezium `max.batch.size`, `max.queue.size`, `poll.interval.ms`.
- Producer `linger.ms`, `batch.size`, `compression.type` set to the same codec the Conduit Kafka destination uses
  (the destination ships snappy per `results-kafka-gap.md`), and `acks=all` on both sides.
- Consumer `fetch.min.bytes`, `max.poll.records`, `fetch.max.wait.ms` for the sink tasks.
- JDBC sink `batch.size` and the Postgres JDBC driver's `reWriteBatchedInserts=true`, a documented large effect on
  batched inserts.
- S3 sink `flush.size`, `s3.part.size`, `rotate.interval.ms`, `rotate.schedule.interval.ms`.
- Equal broker, topic partition count (pre-registered above) and retention for both sides.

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
| **Sustained throughput** | Delivered records per second at the sink over a 60 s window after warmup (justified in _Method_, with a 10-minute confirmation window on the headline pairs), counted at the sink (`wc -l`, `SELECT count(*)`, topic end offsets), never from engine metrics. Offered load **above the fastest arm's capacity** (otherwise a fast arm reports the offered load, not its capacity), from a loader whose measured ceiling is at least 3x the fastest arm | The ceiling rule and the A/A rule in `README.md`; inadmissible arms are listed with the reason and no number |
| **End-to-end p50 and p99 latency at fixed offered load** | **Open-loop** probe: records are scheduled at a fixed rate and each carries its **intended send time**, so a stalled pipeline cannot hide delay (coordinated omission). The observer timestamps arrival on the **same host** as the loader, so no cross-host clock error enters. Kafka: consume the output topic. Postgres: poll the destination for probe rows at a fixed short interval. S3: list and read the object, so S3 latency includes the flush interval by design. Percentiles from an HDR histogram, p50, p99, p99.9 and the max. **Loads are set per pair, after the capacity pass:** for each Conduit-engine-vs-Connect pair, 60% of that pair's slower arm's measured capacity (plus 80% for the headline engine pair), so both arms of a pair run at the same offered rate and neither sits at low utilisation because a slower engine exists elsewhere. **Every latency arm has an A/A twin** in the same session, and a latency pair is resolved by the same rule as throughput | An arm whose backlog grows across the window is reported saturated with no latency (the `lag.py` rule). The observer's polling interval is published beside every latency figure, because it sets the resolution |
| **CPU and RSS per record** | cgroup `cpu.stat` usage and `memory.peak` (or sampled RSS) per container over the window, divided by records delivered. JVM warmup is excluded by the warmup round; JIT-warm and cold-start footprints are both published | Reported for the arms at **the same delivered rate** (the fixed-load session), because a per-record figure at different rates compares different loads. `operator-shape.py`'s refusal to call an unequal-work memory ratio an efficiency claim is kept |
| **Startup time and recovery time after SIGKILL** | Startup: process start to first record delivered. Recovery: `kill -9` of the worker or Conduit process mid-stream under load, restart by the supervisor (compose restart policy, same for both), time to the first new record at the sink and to the backlog returning to its pre-kill level. Five kills per arm, spaced. **Recovery is decomposed** (process up, group or slot re-attached, first record, backlog drained) so a timeout shows as its own segment. **Every boundary is timed from outside the engines**, never from engine logs, which differ between the two sides: process up from the container runtime, slot re-attach from `pg_replication_slots.active` and `active_pid` polled on the source Postgres, group re-join from `kafka-consumer-groups --describe` member assignment, first record and drain from sink arrival, and the timeouts in force are published beside the number (see _Recovery timeouts_ below) | The correctness check below runs on the recovered stream: recovery that loses or reorders records is a failure, not a fast result |
| **Correctness** | Every record carries a unique id and a payload checksum written by the loader. After the run a checker reads the **sink** and verifies each id appears exactly the expected number of times, with the right checksum, in per-partition order. W1: compare against the loader's change log. W2: compare the destination table's content hash with a reference computed by the loader, **and count applied writes through an append-only audit**: an upsert table collapses a redelivered record into one row, and a table cannot show order, so the correctness session installs one identical row-level `AFTER INSERT OR UPDATE` trigger on the destination table that appends (id, loader sequence, audit serial) to an audit table. A redelivered upsert fires the trigger again, so duplicates are countable, and the audit serial shows order per key. The trigger adds write cost on both sides equally, so the throughput rounds run **without** it. **The correctness session and every W2 SIGKILL session run with it**, because duplicates occur at the crash. The audit counts **applied writes, not deliveries**, so two cases must be accounted for rather than assumed. (1) Conduit's Postgres destination emits `ON CONFLICT ("id") DO UPDATE` for an id-plus-payload table, which fires the UPDATE trigger, but emits `DO NOTHING` when every column is a key, which fires nothing: **the W2 table keeps a non-key payload column** (the 256-byte shape), and the checker refuses a table where every column is a key. (2) A sink that collapses duplicate keys inside one batch before the database (Conduit's batching, or the JDBC driver with `reWriteBatchedInserts`) would undercount: the loader therefore never sends the same key twice within one source batch in the clean run, and the **replay test below** measures what each real sink does with a duplicate inside a batch and across batches, and the page states the result as a limit of the method. W3: parse every object. A run with any loss is **invalid** and shown as such. Duplicates are counted and reported: at-least-once permits them after a crash, and the page says how many each system produced | A throughput number from a run that failed correctness is withheld. Correctness is verified at the sink, not from engine counters, as with throughput |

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
- **Windows.** Throughput is a 60 s window per round. Justification: `METHODOLOGY.md` measured the A/A floor falling
  from
  about 13% at 30 s to about 3% at 60 s on a laptop, and 60 s is the length the kit's committed AWS floors (0.4% to
  2.5%)
  were measured at, so the floor definition below is calibrated for it. 60 s is short for a "sustained" claim with JVM
  GC and S3 object rotation in the path, so every **headline pair** (tier 2, each workload, each engine) also gets one
  **10-minute confirmation window**: long enough to span many GC cycles and several hundred S3 rotations, short enough
  to afford (about 3 h of the full pass, see _Cost_). The confirmation rate must agree with the 5-round median within
  the pair's floor; if it drifts further the page shows the 10-minute figure and says the 60 s rounds overstated or
  understated it. A 24-hour soak is the roadmap's separate gate, not this suite.
- **Recovery timeouts.** A `kill -9` restart is dominated by timeouts unless they are pinned. In scope and pre-
  registered
  after the G9 spike: Postgres `wal_sender_timeout` and the TCP keepalive settings (a killed client's walsender keeps
  the
  slot active until they fire; this bounds both W1 arms and is the same Postgres on both sides), Connect
  `scheduled.rebalance.max.delay.ms` (300 s default) and the consumer `session.timeout.ms` and `heartbeat.interval.ms`,
  Debezium's restart backoff, and Conduit's pipeline restart backoff. Tier 2 sets the Connect ones to the lowest values
  its documentation supports, so the headline recovery number is Connect at its best and not its defaults, and the
  decomposed segments show what each timeout contributed. The spike (G9) decides the values; until it runs they are
  not claimed.
- **Warmup and rounds.** One discarded warmup per arm, then **at least 5** measured rounds. Arms are interleaved in
  rotated order, never run as blocks (`METHODOLOGY.md`). The JVM warmup is long, so the warmup window for Connect arms
  is set by observing when its throughput stops moving, and published.
- **Reporting.** Median with min to max and the interquartile range, and every per-round value in the committed CSV.
  No best-of.
- **A/A noise floor, both sides.** Every arm has an identical twin in the same session, so each pair's floor is
  measured on the arm being compared. **One definition, which extends the one
  `.github/scripts/bench_engine_compare.py` uses.** An
  arm's floor is the larger of (a) how far its A/A twin's median is from its own median, and (b) the half-range of its
  own round samples, each as a fraction of its median. A pair's floor is the larger of the two arms' floors. The
  script computes only the reference arm's floor; taking the
  larger of both is the extension, it is more conservative, and it changes nothing on the committed Kafka run. A pair is
  **resolved** only when its median delta exceeds `max(2 x pair floor, 2%)`; otherwise the page says "within noise" and
  states the width. Recomputed on the committed Kafka run: Conduit floor 1.06%, Connect floor 1.24%, threshold 2.48%,
  delta 3.82%, so resolved. The half-range of five samples is itself noisy, which is a threat, not a licence to use a
  more favourable statistic. The earlier document's wording ("twice the larger of the two floors and 2%") is the same
  rule; its quoted "A/A max" is a different statistic and is not used to decide resolution.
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
| G1 | **Kafka-source arms for W2 and W3**: Conduit `builtin:kafka` pipelines, Connect sink-only arms, topic pre-filler, format-interop spike, partition and offset settings, audit-trigger option for W2 | Only Postgres sources | 4.5 (3.5 to 7.0) | 2 | no |
| G2 | **Generator-to-Kafka control** and the broker-ceiling arm; datagen in the Connect image; calibrate the W4 cut-offs | Nothing | 1.5 | 2 | no |
| G3 | **Tuned Connect configs**, each setting cited; tier labelling in the summariser | Connect at defaults | 2.0 | 2 | P4 |
| G4 | **Connect A/A twins on every arm**, steal parsing and disqualification, rounds default 5 | Twin on `connect-kafka` only; steal not read | 2.0 | 2 | P2 |
| G5 | **Four-host Terraform and runner**: loader, broker, system-under-test, sink hosts, placement group, private network, env forwarding to all hosts, hard runtime cap and sweeper, cost print. Raised from 5.0: `run-aws.sh` has needed a long series of fixes (#3414, #3416, #3417, #3428, #3430, #3464, #3466) and four hosts multiply the surface | One host; no cap | 8.0 (6.0 to 11.0) | 2 | P3 (2.0) |
| G6 | **Real S3** for W3 (bucket, instance role, gateway endpoint), MinIO kept as secondary | MinIO on tmpfs | 1.5 | 2 | no |
| G7 | **Open-loop latency probe** and observers (Kafka, Postgres, S3), HDR histograms, per-pair loads, A/A twin arms, probe self-test | `lag.py` standing delay only | 4.5 (3.5 to 6.5) | 2 | no |
| G8 | **Correctness checker**: per-record id and checksum in the loader, sink verifiers for topic, table and objects, audit-trigger duplicate counting, fault-injection tests | Counts only | 4.0 (3 to 5) | 2 | no |
| G9 | **SIGKILL recovery timer** for Conduit and Connect, segment decomposition, timeouts pinned from the spike, checker on the recovered stream | `tests/chaos` is in-process and Conduit-only | 4.0 | 2 | no |
| G10 | **CPU and RSS per record** from cgroups at fixed rate; cgroup limits applied to both sides | Peak memory per arm from `docker-stats.csv` | 1.5 | 2 | no |
| G11 | **Version refresh** to the Debezium 3.7 image and its bundled runtime, JDBC 10.9.10, S3 sink 12.1.11 (kept), broker at the same Kafka version; compatibility check; re-baseline the kit | Pins in the inventory | 1.5 (1 to 3) | 2 | no |
| G12 | **Classic and arch-v2 from one image**, engine label in the environment spec and tables | `CONDUIT_ENGINE` exists | 0.5 | 2 | no |
| G13 | **`publish_check.py`**, `published.json` schema, report generator, rules including the durability floor and its fixtures | None | 4.5 | 2 | P1, P6 (3.5) |
| G14 | **Results repository**, CI regenerate-and-diff, staleness workflow (`.github/`, so Tier 1 by the CODEOWNERS path floor) | None | 2.0 | 1 | P9 (1.0) |
| G15 | **Site performance page** from the generated Markdown, and `llms.txt` | Hand-written page | 1.0 | 2 | P7 |
| G16 | **`REPRODUCE.md`**, one command, tolerance statement, issue templates, rehearsal | `run-aws.sh` | 1.5 | 2 | P8 |
| G17 | **Explain the Postgres-destination Connect drop** (about 18k to 11.0k rows/s) before W1-adjacent Postgres numbers are published | Open | 2.5 | 2 | P5 |
| G18 | **The qualified run**: commit results, notes, generate, first publication, including the 10-minute confirmation windows | | 2.0 | 2 | P10 |
| G19 | **Loader scheduling-error arm**: loader to observer with no pipeline, to bound the jitter floor under every latency figure | Nothing | 1.0 | 2 | no |
| G20 | **Network round trip and Time Sync offset measurement**, published in the environment spec | Nothing | 1.0 | 2 | no |
| G21 | **Runbook** `docs/operations/benchmarks.md` (symptom, diagnosis, remediation for a disputed or stale number) | None | 0.5 | 3 | no |
| G22 | **Intended-send-time Kafka producer** for the live W2 and W3 latency feed (open loop; stamps each record with its scheduled time) | Nothing | 1.5 | 2 | no |
| G23 | **G9 timeout spike**: enumerate and measure `wal_sender_timeout`, keepalives, rebalance delay, session timeout and Conduit restart backoff; write the pinned values | Nothing | 2.0 | 2 | no |
| | **Total build** | | **55.0 (45 to 70)** | | |

Arithmetic: 4.5 + 1.5 + 2.0 + 2.0 + 8.0 + 1.5 + 4.5 + 4.0 + 4.0 + 1.5 + 1.5 + 0.5 + 4.5 + 2.0 + 1.0 + 1.5 + 2.5 + 2.0 +
1.0 + 1.0 + 0.5 + 1.5 + 2.0 = **55.0**. Review: twenty-one Tier 2 PRs at 0.25 = 5.25, one Tier 3 (G21) at 0.125, and G14
(Tier 1) at 0.5, so 5.875, about **6.0**, giving about **61 agent-days** point. The range is the sum of the per-item
ranges where given and 15% either side elsewhere, so about **51 to 76 including review**; it is a judgment, not a
statistic. The earlier document estimated 17.0 build days for the items marked Old, so **about 38 build days are new**
(some Old items grew: G5 from 2.0 to 8.0, G13 and G14 slightly). The earlier estimate of 25.5 new days omitted the
loader-jitter arm, network and clock measurement, the runbook, the intended-timestamp producer, the G9 spike, the
durability-floor fixtures, the audit sink and the per-pair latency twins, which are added here.

Sequence: G12, G4, G11 first (they change what a run means); G23 and G5 next, because the spike and the layout decide
the recovery values; G1, G2 and G6 in parallel; G7, G8, G9, G19, G20 and G22 in parallel after G5; G10 beside them;
G13 early so the rules exist before the first result; G3 and G17 before any publication run; G14 to G16 last. Critical
path: G11, G5, then the longest of G1, G7 and G8, then G18, G15 and G16. I have not scheduled it; wall clock depends on
parallel agents and on AWS availability.

## Cost estimate (AWS)

Prices on-demand and **UNVERIFIED** (no price list was fetched; `aws pricing get-products` for `us-west-1` is the
verification, in the register, and must run before decision 8): `c6i.8xlarge` about $1.36/h and `c6i.4xlarge` about
$0.68/h list in us-east-1 (the earlier document uses the same figures; the kit runs in `us-west-1`, where list prices
are higher, so treat the totals as a floor), gp3 at 1192 MiB/s and 40,000 IOPS about $0.31/h as quoted earlier. Layout:
one `c6i.8xlarge` plus three `c6i.4xlarge` plus two high-throughput volumes and one small one.

- Hourly: 1.36 + 3 x 0.68 = 3.40, plus volumes 2 x 0.31 + 0.15 = 0.77, so **about $4.17 per hour**.
- Time per throughput or latency arm-run: **2.38 min**, from Pass O (52 arm-runs in 2.06 h, `runs.csv` timestamps), plus
  25% for topic pre-fill, probe setup and teardown on the new workloads: 3.0 min. That figure is for rate arms only.
- A **kill session** is longer: warm up, five kills spaced two minutes apart with recovery between, then the checker.
  Taken as 25 min per arm (an estimate, to be replaced by the G9 spike's measurement).
- A **confirmation window** run is 10 minutes plus 5 minutes of setup: 15 min.

| Scope | Composition | Hours | Cost |
| --- | --- | --- | --- |
| **Throughput** | 24 defaults arms (4 workloads x 3 systems x A/A twin), 8 Connect-tuned, 16 Conduit-tuned (2 engines x 4 x twin), 4 ceilings = 52 arms x 6 runs = 312 runs x 3.0 min | 15.6 | $65 |
| **Latency, with A/A twins** | per workload two pairs (v2 vs Connect, classic vs Connect) x 4 arms each (twin included) at one load = 8, plus the headline pair at a second load = 4 more per workload, 12 arm-loads x 4 workloads = 48 x 6 runs = 288 runs x 3.0 min | 14.4 | $60 |
| **SIGKILL sessions** | 12 arms (3 systems x 4 workloads) x 25 min | 5.0 | $21 |
| **Confirmation windows** | 12 headline arms (3 systems x 4 workloads) x 15 min | 3.0 | $13 |
| **Full publication pass** | | **38.0** | **about $158** |
| **Lean pass** (tiers 1 and 2 only, the headline engine pair only, one latency load, 6 kill sessions): 36 arms x 6 + 16 arm-loads x 6 = 312 runs x 3.0 min = 15.6 h, plus 2.5 h of kills | | 18.1 | **about $75** |

Arithmetic: 15.6 + 14.4 + 5.0 + 3.0 = 38.0; 38.0 x 4.17 = 158.5. Lean: 15.6 + 2.5 = 18.1; 18.1 x 4.17 = 75.5. The 16
latency arm-loads are the headline pair with twins (4 arms) at one load, times 4 workloads.

Cost to build and publish:

| Item | Hours | Cost |
| --- | --- | --- |
| Four-host smoke run and Terraform iterations (G5; `run-aws.sh` has needed many) | 6 | about $25 |
| Per-workload validation, four workloads (G1, G2, G6) | 12 | about $50 |
| Latency probe, loader-jitter arm, checker and network/clock validation (G7, G8, G19, G20, G22) | 8 | about $33 |
| G9 timeout spike (kills, one workload, a few timeout settings) | 6 | about $25 |
| Tuning sessions, Connect and Conduit, separate from measurement (G3) | 12 | about $50 |
| Postgres-destination diagnostics, one host (G17), 4.8 h at about $1.67 | 4.8 | about $8 |
| Dress rehearsal, full pass | 38.0 | about $158 |
| Qualified full pass, publication | 38.0 | about $158 |
| One re-run reserve, full pass | 38.0 | about $158 |
| S3 requests and storage (the PUT count is measured in G6; verification in the register) | n/a | under $5, UNVERIFIED |
| **Total to first publication** | about 163 h | **about $670 point, range about $550 to $850** |

Sum: 25 + 50 + 33 + 25 + 50 + 8 + 158 + 158 + 158 + 5 = 670. **The $700 cap check:** the point estimate fits under $700
with $30 of headroom and with the full reserve counted. It does **not** hold at the top of the range: a repeated
validation run or a second full re-run goes past it. Two ways to keep inside $700 are to make the reserve a lean pass
(point $587) or to hold the cap and stop at the lean pass if it binds. This is decision 8; the cap is DeVaris's number.

**Recurring**: about **$158 per minor release** for the full pass, **$75** lean. The range allows for the `us-west-1`
price premium and for validation runs that must be repeated. Nothing in this PR launches an instance or spends money.

## UNVERIFIED register

Every premise this document does not establish, the step that establishes it, and the work item that carries the step.
No item here is relied on for a number; each is resolved before the measurement it affects.

| Item | Verification method | Work item |
| --- | --- | --- |
| AWS on-demand prices (`c6i.8xlarge`, `c6i.4xlarge`, gp3 IOPS and throughput) in `us-west-1` | `aws pricing get-products` for the region, recorded in the environment spec; rerun the cost table | G5, before decision 8 |
| Metal host price (about $4.28/h in decision 4) | `aws pricing get-products` for the metal type | G5, before decision 4 |
| S3 request and storage cost | Count PUTs per run from the first W3 validation run; multiply by the published request price | G6 |
| The cited tuning settings are recommended by the vendor and help | Read each cited document at build time, record URL and date next to the setting; the tuning sessions measure the effect, and a setting that does not help is dropped | G3 |
| 256-byte record size is representative | Compare against the row sizes of the migration shapes the kit and the migrate harness use; run W1 once at 1 KiB to bound the sensitivity | G1, decision 6 |
| Debezium 3.7 works with the kit: image starts, bundled Connect runtime is 4.3.1, sink plugins load, and `snapshot.mode: never` is still accepted | Build the image, `ls /kafka/libs`, register each connector, run a one-minute W1 | G11 |
| Connect default heap | The kit sets no `HEAP_OPTS`; the Debezium entrypoint exports `KAFKA_HEAP_OPTS` only when `HEAP_OPTS` is set, so Apache's `connect-distributed.sh` default applies. Confirm with `ps` inside the container | G3, G11 |
| Conduit Kafka source and Postgres destination consume the JDBC-sink topic format at no extra processor cost; names of `readFromBeginning` and the Connect `auto.offset.reset` override | Spike: produce the topic, run both pipelines, write the difference into the non-equivalence list; read both connector specs | G1 |
| Recovery is not dominated by `scheduled.rebalance.max.delay.ms`, `session.timeout.ms` or `wal_sender_timeout` (and what the Conduit pipeline restart backoff is) | Spike: kill and restart with defaults and with lowered timeouts, decompose the recovery segments, choose the pinned values | G9 spike (G23) |
| The audit-table trigger counts a redelivered upsert and shows order, through each **real** sink | Replay a known duplicate set (in one batch and across batches) through the Conduit Postgres destination and through the JDBC sink with the trigger installed, and expect the audit rows; a fake sink alone is not enough | G8 |
| Broker-bound cut-offs (80% and 50% of the broker ceiling) | Measure C and the W4 arms only, confirm the control reproduces C within its A/A floor, and freeze the cut-offs before any W1 run; never tuned to W1 rates | G2 |
| Kill-session length (25 min) and the per-run overhead (3.0 min) | Replace with measured values from the validation runs and recompute the cost tables | G5, G9 |
| Network round trip and Time Sync clock offset on the chosen layout | Measure on the smoke run and publish; withhold any latency figure below the offset | G20 |
| Loader scheduling error is small against the latencies reported | No-pipeline arm: loader to observer directly; subtract or report | G19 |
| Whether the Kafka-destination arms are broker-bound | Resolved by the W4 rule above once the ceiling is measured | G2 |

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
   single shape now and a sweep as a follow-up, stated as a limit. The 12-partition W2 and W3 topics are decided here
   too.
7. **Tuning budget.** Proposal: the same fixed number of tuning hours per side, on a separate session. The number is
   DeVaris's.
8. **Spend.** Approve a cap. Recommended cap for build through first publication: **$700**. The point estimate is about
   $670 with a full re-run reserve, so it fits with little headroom, and the range tops out near $850. If the cap
   binds, stop at the lean pass (about $75). Say if you prefer $850 for one full re-run. No spend happens until this
   is approved.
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
