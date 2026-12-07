# v0.21 arch-v2 capacity: Conduit vs Kafka Connect + Debezium, AWS c6i.8xlarge

Run date 2026-11-28 (UTC). Data in `results-aws/20261128T194642-rerun-w8-v2-175k`
and `results-aws/20261128T162935-ceiling-w8`. Regenerate every table in this
document with:

```sh
python3 scripts/summarize.py \
  results-aws/20261128T162935-ceiling-w8 \
  results-aws/20261128T194642-rerun-w8-v2-175k
```

Both directories must be passed. The ceiling run is what makes the arms
admissible; `summarize.py` reports **UNQUALIFIED** for the arms alone, by
design — see [`README.md`](README.md), "The ceiling rule".

**This is the project's first harness-qualified capacity measurement of all four
destinations.** Every earlier run either sat below the loader's own ceiling
(measuring "sustains the offered load", which is a different claim) or was
pinned to it (measuring the harness). [`results-arch-v2.md`](results-arch-v2.md)
remains the reference for the shipped-defaults, sustains-the-offered-load
phase; its withdrawn 40k file and Kafka rows are **replaced** by the numbers
here.

> **Superseded, 2026-12-03: the 2026-11-28 verdict below (file 0.63, Kafka
> 0.40, Postgres 0.81, S3 1.02) is not comparable with current runs. Read
> [Pass O](#pass-o-2026-12-03-postgres-on-ebs) first.** That run, and every run
> before 2026-12-03, had Postgres on tmpfs (no fsync cost) or at default
> checkpointing, and every run before 2026-12-02 had the gp3 volume at its
> 125 MiB/s floor, which Conduit's file arm sat on (README, "The disk limit").
> The same applies to the pass ratios published in PR descriptions for passes
> G-M, including the file **1.530** and S3 **1.534** of pass L (#3459), file 1.351
> and S3 1.461 of pass K (#3450), and file 1.304/1.365 and S3 1.454/1.542 of
> passes G-J (#3440): all disk-capped and on tmpfs, all superseded by pass O.
> The sections after Pass O are kept as the record of what was measured then.

## Pass O, 2026-12-03: Postgres on EBS

Data in
[`results-aws/20261203T010311-passO-v2-defaults-pg0241-pgebs-ckpt`](results-aws/20261203T010311-passO-v2-defaults-pg0241-pgebs-ckpt)
(loader ceiling measured in the same session, so one directory qualifies
itself). Regenerate every number here with:

```sh
python3 -I scripts/summarize.py results-aws/20261203T010311-passO-v2-defaults-pg0241-pgebs-ckpt
```

**This is the only qualified pass with Postgres paying for real fsyncs. Runs
before 2026-12-03 are not comparable with it**: Postgres on tmpfs or at
default checkpointing, and the disk capped at 125 MiB/s before 2026-12-02.

### Environment

- `c6i.8xlarge` (32 vCPU), gp3 root volume at **1192 MiB/s / 40000 IOPS** (the
  instance's sustained EBS limit), 200 GiB.
- Postgres 17.12 with its data on that EBS volume, **`max_wal_size=32GB`,
  `checkpoint_timeout=30min`, `wal_init_zero=off`** (#3467). MinIO still on
  tmpfs.
- Conduit at harness commit `936a472c` (clean tree, image built from the same
  ref), **`CONDUIT_ENGINE=v2`** (`--preview.pipeline-arch-v2`), **shipped
  defaults**, Postgres connector **v0.24.1**, file v0.13.0, kafka v0.18.0, s3
  v0.13.0, sdk v0.18.1.
- Connect side as in the 2026-11-28 pass below: Debezium 3.2.4.Final on Kafka
  Connect 4.0.0.
- **`LOADER_WRITERS=8`, `LOADER_RATE=175000`**, 3 measured rounds after a
  discarded warmup, rotated order, an `-aa` twin of every Conduit arm.

### Liveness and admissibility

- **Liveness: clean.** Every arm delivered rows in every round, the loader met
  its 175,000 ops/s target in all 39 rounds, no round took a WAL- or
  time-triggered checkpoint, and no disk filled.
- **Loader ceiling: 360,924 ops/s** (360,897 - 362,294), WAL ceiling 70.1
  MB/s. Lower than the 537,136 of 2026-11-28 because Postgres now fsyncs.
- Every arm is admissible under the 5% rule (fastest arm, `connect-kafka`, is
  43% of the ceiling; highest WAL, `conduit-pg`, 40.2 MB/s, is 57% of the WAL
  ceiling). **The ceiling is 2.3x the fastest arm, under the README's 3x
  target.** It clears the rule, not the target.
- Every arm's lag grows from window start to end, so each number is a
  capacity, not a sustained rate.

### Arms

| arm | n | median rate/s | min-max rate/s | spread |
| --- | --- | --- | --- | --- |
| `conduit` (file) | 3 | 143,437 | 142,796 - 143,566 | 0.5% |
| `conduit-aa` | 3 | 142,747 | 139,855 - 142,827 | 2.1% |
| `connect` (file) | 3 | 86,425 | 84,989 - 90,879 | **6.8%** |
| `conduit-kafka` | 3 | 148,067 | 147,801 - 152,070 | 2.9% |
| `conduit-kafka-aa` | 3 | 151,625 | 148,143 - 151,992 | 2.5% |
| `connect-kafka` | 3 | 155,287 | 151,646 - 158,301 | 4.3% |
| `conduit-pg` | 3 | 15,285 | 15,273 - 15,358 | 0.6% |
| `conduit-pg-aa` | 3 | 15,534 | 15,140 - 15,539 | 2.6% |
| `connect-pg` | 3 | 11,013 | 10,866 - 11,042 | 1.6% |
| `conduit-s3` | 3 | 60,295 | 59,469 - 60,588 | 1.9% |
| `conduit-s3-aa` | 3 | 59,872 | 59,727 - 60,553 | 1.4% |
| `connect-s3` | 3 | 35,724 | 35,162 - 36,119 | 2.7% |
| `loader-ceiling` | 3 | 360,924 | 360,897 - 362,294 | 0.4% |

Postgres-destination arms count net live rows; every other arm counts events.

### Ratios against the A/A floor

| pair | median ratio | per-round ratios | `-aa` twin's ratio | A/A floor (median / max) |
| --- | --- | --- | --- | --- |
| file | 1.661 | 1.571, 1.688, 1.661 | 1.652 | 0.57% / 2.10% |
| Kafka | 0.975 | 0.979, 0.935, 0.975 | 0.979 | 0.05% / 2.52% |
| Postgres | 1.391 **(not for publication)** | 1.406, 1.388, 1.391 | 1.407 | 1.13% / 1.64% |
| S3 | 1.677 | 1.677, 1.665, 1.715 | 1.672 | 0.43% / 1.20% |

What this does and does not say:

- **Kafka: 0.975. Conduit is still behind Connect.** Every `conduit-kafka`
  round is below 1.0. The 2.5% gap is about the A/A pair's maximum spread
  (2.52%) and the twin has one round at 1.000, so the size of the gap is not
  resolved; the direction has not changed since 2026-11-28 (0.40 then).
- **Postgres destination: 1.391, not for publication until explained.**
  Connect fell from 17.7-18.8k net rows/s on the tmpfs passes (K 17,729, L
  17,788, M 18,774) to 11,013 here, about 40%, while Conduit went from
  16.9-17.0k (K 16,862, L and M 17,031) to 15,285, about 10%. The ratio flipped
  because Connect fell, not because Conduit rose. **The cause is not
  established.** Moving Postgres to fsyncing storage is the change between
  those passes, but nothing here shows why it costs the JDBC sink four times
  what it costs Conduit's destination. Until that is measured, quote no
  Postgres-destination ratio from this pass.
- **File: 1.661, with Connect's file arm spread at 6.8%** (84,989 - 90,879).
  The lowest per-round ratio is 1.571, so the direction does not depend on the
  spread, but the size carries it. Conduit's file arm went from 55k
  (2026-11-28) to 143k events/s here because the disk cap is gone, which is
  why the old 0.63 is superseded rather than revised.
- **S3: 1.677.** MinIO is still on tmpfs.
- **One instance, one day, one table, 3 rounds.** Medians with min-max, not
  best runs.

### Runs from the same investigation (not results)

Committed with a `NOTES.md` each stating its status and `summarize.py`
verdict:

- `20261202T212605-passN-v2-defaults-pg0241-pgebs`: **unqualified.** Postgres
  on EBS at default checkpointing; the loader underran in all 36 arm rounds.
- `20261202T235423-diagC-walcfg`, `20261202T235425-diagD-walcfg`:
  **diagnostic** (`HARNESS_MISMATCH_OK=1`, compose edited). C ran
  `wal_init_zero=off` alone and still underran; D added `max_wal_size=16GB`
  and did not. They chose pass O's settings.
- `20261202T173317-passM-v2-defaults-pg0240-disk1000`,
  `20261202T195532-passM-file-200g-pg0240`: **unqualified.** Postgres on tmpfs
  filled it, PANICked and restarted mid-window.

## Verdict (2026-11-28, superseded by Pass O)

At saturation, with every arm's number known to be its own capacity:

| destination | Conduit | Connect + Debezium | ratio | reading |
| --- | --- | --- | --- | --- |
| file | 54,963 ev/s | 87,339 ev/s | **0.63** | Connect 1.59x faster |
| Kafka | 64,195 ev/s | 158,772 ev/s | **0.40** | Connect 2.47x faster |
| Postgres | 14,333 net rows/s | 17,673 net rows/s | **0.81** | Connect 1.23x faster |
| S3 | 36,791 ev/s | 35,936 ev/s | **1.02** | parity |

Conduit is slower than Debezium on three of the four destinations, and the
Kafka gap is the largest effect in the matrix. This is new information, not a
regression: the earlier "parity" on file and Kafka was measured where **both**
systems were pinned to the single-connection loader's 39.1k ops/s ceiling, and
was withdrawn as inadmissible for exactly this reason. Two systems pinned to
the same external ceiling look equal whatever their real capacities are. The
gap was always there; the harness could not see it.

**Neither system is CPU-bound, and Conduit is the one leaving the machine
idle.** On 32 vCPU the instance is 84-85% idle during Conduit's arms and 71%
idle during Connect's. Conduit delivers less throughput _and_ uses less CPU to
do it, so the limiter is serialisation or round trips, not compute. The
v0.23 engine work is therefore a concurrency question, not an
instructions-per-record question.

## Admissibility

| | measured |
| --- | --- |
| loader ceiling, 8 writers, no CDC arm attached, flat out | **537,136 ops/s** (3 rounds: 543,160 / 537,136 / 531,824, spread 2.1%) |
| WAL ceiling at that load | **885.7 MB/s** |
| inadmissibility bar (ceiling - 5%) | 510,279 ops/s |
| highest arm | `connect-kafka`, 158,772/s — **30%** of the ceiling |
| highest arm WAL | `connect`, 233.6 MB/s — **26%** of the WAL ceiling |

Every arm is admissible with a wide margin: the ceiling is 3.4x the fastest arm
and 9.8x the slowest, against the rule's target of 3x. The ceiling was measured
in the same session, on the same instance, with the same `LOADER_WRITERS=8`,
the same payload, the same single table.

Offered load was raised to 175,000 ops/s for this pass precisely so that
`connect-kafka` would not be pinned to the offered rate: at 120k it delivered
119,725/s, which is the offered load and therefore not a capacity. At 175k it
delivers 158,772/s with lag growing, so it is now measuring itself.

**Every arm fell behind the offered load** (lag grows from the window start to
its end in all twelve), which is what makes each number a capacity rather than
a sustained rate.

### The loader-side check

benchi records the loader's own view of each round, prefixed with its container
name, in `<round>/<pipeline>/infra_postgres.log` — the loader is a service of
the compose project `bench.yml` registers as the `postgres` infrastructure
entry, so benchi files it under that entry's name. At 175,000 ops/s offered it
reports delivering the offered rate with no `UNDERRUN`:

```text
cdcparity-loader | loader: offered=175000 ops/s writers=8 tables=1 payload=64 bytes batch=1000/writer
cdcparity-loader | loader: 174800 ops/s (target 175000), total 874000
cdcparity-loader | loader: 175000 ops/s (target 175000), total 1749000
```

So the arms were offered what this document says they were offered, which is
the second of the two independent checks the ceiling rule asks for: the first
is the ceiling arm, the second is the loader stating it was not itself the
limiter.

The ceiling arm's own lines are worth reading directly, because the ceiling is
not flat:

```text
cdcparity-loader | loader: 732002 ops/s (unbounded), total 3660000
cdcparity-loader | loader: 665800 ops/s (unbounded), total 6989000
cdcparity-loader | loader: 604400 ops/s (unbounded), total 10011000
cdcparity-loader | loader: 566800 ops/s (unbounded), total 12845000
```

Flat out, the loader starts near 732k ops/s and decays toward the 537,136 ops/s
median reported above as the table fills and the WAL backs up. The median over
the measured window is therefore a conservative ceiling, not a peak: the
headroom above every arm is at least what the table states.

The `loader.log` files in these directories are empty. They are the output of a
`docker logs` capture in `run.sh` that duplicated what benchi already wrote and
never worked; it has been removed. No data is missing — it is in
`infra_postgres.log`.

## Arms

| arm | n | median rate/s | min-max | spread | lag start -> end (events) | WAL MB/s | walsender CPU% |
| --- | --- | --- | --- | --- | --- | --- | --- |
| `conduit` (file) | 5 | 54,963 | 53,732 - 55,758 | 3.7% | 2,503,509 -> 12,626,495 | 208.1 | 14 |
| `conduit-aa` | 5 | 54,519 | 54,240 - 55,076 | 1.5% | 2,461,962 -> 12,582,193 | 207.0 | 14 |
| `connect` | 5 | 87,339 | 80,805 - 91,519 | 12.3% | 3,833,067 -> 10,790,856 | 233.6 | 44 |
| `conduit-kafka` | 5 | 64,195 | 63,768 - 65,918 | 3.3% | 1,964,109 -> 8,909,214 | 175.4 | 17 |
| `conduit-kafka-aa` | 5 | 65,806 | 64,129 - 66,526 | 3.6% | 1,939,195 -> 8,807,104 | 176.1 | 18 |
| `connect-kafka` | 5 | 158,772 | 155,396 - 160,200 | 3.0% | 635,986 -> 1,692,386 | 173.3 | 45 |
| `conduit-pg` | 5 | 14,333 | 14,275 - 14,461 | 1.3% | 1,344,120 -> 6,916,174 | 214.6 | 7 |
| `conduit-pg-aa` | 5 | 14,393 | 14,325 - 14,525 | 1.4% | 1,361,210 -> 6,874,664 | 214.7 | 7 |
| `connect-pg` | 5 | 17,673 | 16,645 - 17,841 | 6.8% | 1,331,882 -> 6,710,470 | 229.8 | 56 |
| `conduit-s3` | 5 | 36,791 | 36,426 - 37,443 | 2.8% | 2,992,772 -> 15,741,948 | 215.8 | 13 |
| `conduit-s3-aa` | 5 | 36,710 | 36,564 - 37,414 | 2.3% | 2,901,262 -> 15,746,517 | 215.2 | 13 |
| `connect-s3` | 5 | 35,936 | 34,517 - 37,019 | 7.0% | 2,900,000 -> 14,684,000 | 204.4 | 44 |
| `loader-ceiling` | 3 | 537,136 | 531,824 - 543,160 | 2.1% | 74,000 -> 0 | 885.7 | n/a |

Postgres-destination arms count net live rows (about 60% of events); every
other arm counts events.

## Ratios against the A/A floor

Each Conduit arm ran with its own `-aa` twin — the identical arm, same image,
same config — in the same rotation. The twin pair's per-round spread is the
noise floor: an effect inside it is not a difference.

| pair | median ratio | per-round ratios | A/A floor (median / max) | outside the floor? |
| --- | --- | --- | --- | --- |
| file | 0.631 | 0.631, 0.612, 0.648, 0.665, 0.601 | 1.15% / 2.22% | yes, by 17x |
| Kafka | 0.404 | 0.412, 0.404, 0.422, 0.402, 0.401 | 1.97% / 3.91% | yes, by 15x |
| Postgres | 0.811 | 0.832, 0.811, 0.803, 0.860, 0.808 | 0.13% / 1.32% | yes, by 14x |
| S3 | 1.022 | 1.008, 1.001, 1.085, 1.022, 1.048 | 0.93% / 2.00% | **no** — call it parity |

The `-aa` twin of each arm reproduces its own ratio (0.624, 0.415, 0.822,
1.041), so none of the four verdicts rests on a single arm.

S3's 2.2% edge to Conduit sits at the twin pair's own maximum spread. It is
parity, not a win.

## CPU: Conduit is not using the machine

Median container CPU as a percentage of one core, on 32 vCPU (3200% available),
with instance idle from `vmstat`:

| arm | tool container | postgres | broker | instance idle | events/s per CPU% |
| --- | --- | --- | --- | --- | --- |
| `conduit` (file) | 194 | 207 | - | 84.5% | 283 |
| `connect` (file) | 442 | 249 | 69 | 71.0% | 198 |
| `conduit-kafka` | 240 | 202 | 227 | 81.0% | 267 |
| `connect-kafka` | 279 | 228 | 172 | 78.0% | 569 |
| `conduit-pg` | 86 | 273 | - | 87.0% | 167 |
| `connect-pg` | 353 | 309 | 69 | 71.5% | 50 |
| `conduit-s3` | 204 | 213 | - | 84.0% | 180 |
| `connect-s3` | 456 | 245 | 66 | 71.5% | 79 |

Read the last column as efficiency and the one before it as how much of the box
is unused:

- **On file, Postgres and S3 Conduit is the more efficient system** — 1.4x,
  3.3x and 2.3x the throughput per CPU percent — and still the slower one. It
  is not spending CPU badly; it is not spending CPU at all. 194% of 3200% is 6%
  of the instance.
- **Kafka is the exception**: Connect gets 2.1x Conduit's events per CPU percent
  there, at 1.16x the CPU. The Kafka destination is the one place Conduit is
  both slower and less efficient, which makes it the first thing to profile.
- **The Postgres arm barely runs**: 86% CPU — under one core of 32 — while the
  Postgres container is at 273%. That matches the round-trip-bound diagnosis in
  [`results-arch-v2.md`](results-arch-v2.md) (the destination's default pgx
  `describe_exec` mode costs a Parse/Describe round trip per statement), now
  reproduced on a box four times the size: 0.769 there, 0.811 here.
- **The source is not the shared limiter.** WAL generation peaks at 233.6 MB/s
  against a measured 885.7 MB/s ceiling, the Postgres container never passes
  309% of 3200%, and Conduit's walsender uses a _third_ of the CPU Connect's
  does (14% vs 44% on the file arm) — Conduit reads the replication slot more
  slowly, rather than being held up by it.

## What was run

- **Instance:** one dedicated `c6i.8xlarge` (32 vCPU, 63 GiB), us-west-1,
  Ubuntu, kernel 7.0.0-1018-aws, Docker 29.10.1, benchi v0.4.1. Note the
  **box differs** from [`results-arch-v2.md`](results-arch-v2.md)'s
  `c6i.2xlarge`, so numbers are not directly comparable across the two
  documents; ratios within a document are.
- **Conduit:** `ConduitIO/conduit` main at `e8a478d8`
  (v0.23.0-nightly.20261128-3), built from its `Dockerfile`, **arch-v2**
  (`--preview.pipeline-arch-v2`). Bundled connectors: file v0.13.0, kafka
  v0.17.0, postgres v0.21.1, s3 v0.13.0, sdk v0.18.1. These are **much newer
  than the October run's** (postgres v0.17.2, file v0.10.10, kafka v0.14.2, s3
  v0.11.1, sdk v0.17.2), a second reason not to compare absolute numbers across
  the two documents.
- **Shipped defaults, nothing overridden:** default info logging, Avro on
  (`logrepl.withAvroSchema` not set), no `sdk.batch.*`, default Postgres
  destination exec mode (`describe_exec`). `snapshotMode: never` is a workload
  choice (steady-state CDC only), not a default.
- **Destination batching came from each connector's own spec default, not from this harness.**
  "No `sdk.batch.*`" above means the _pipeline_ set neither key.
  `resolveDestinationBatching` (`pkg/lifecycle-poc/destination_batching.go:91`) resolves each key
  from the pipeline settings first and then **from the connector spec's default**, and the engine
  neutralises the plugin's own batcher for any key it takes over, so the two layers never stack.
  Among the connectors in this run: **file (1000/100 ms) and s3 (1000/1 s) default batching ON**;
  the **postgres and kafka destinations declare no batch defaults, so those two arms ran the
  synchronous `DestinationTask`** with the connector SDK's one-`Write`-per-record
  `writeStrategySingle`. That is visible in `results-aws/arch-v2-diag-saturation-40k`'s
  `cpu.pprof` for `conduit-pg`: `writeStrategySingle.Write` at 16.11% cumulative, and no
  `DestinationTask`/`flushPending`/`writeChunk` frame anywhere in its `block.pprof`.

  Two consequences for reading the table below. First, **the pg and kafka arms — the two where
  Conduit trails worst — were not batching at all**, so their numbers are one destination round
  trip per record. Second, no arm ran a flush threshold _above_ its source's read size, which is
  the regime `20261129-funnel-flush-on-idle-and-the-ack-floor.md` measures a 3.9x loss in: the
  file and s3 arms used a 1000-row threshold against reads of about the same size. That
  document's cliff is therefore not present in any number here, and closing it would not move
  this table. `environment.txt` now records `destination_batching harness-unset|harness-set`
  instead of a `conduit_batch_delay` value that was never applied — see
  `scripts/batching-provenance.sh`.

- **Connect side:** `quay.io/debezium/connect:3.2` — Debezium Postgres
  connector 3.2.4.Final on Kafka Connect runtime 4.0.0, `apache/kafka:4.0.0`
  broker, JDBC sink 10.9.6, Confluent S3 sink 12.1.11, FileStreamSink. Digests
  in `environment.txt`. Debezium runs schemaless JSON while Conduit encodes Avro
  and registers schemas at defaults: a non-equivalence that costs Conduit work
  Connect does not do, and it favours Connect.
- **Method:** ground-truth destination counts (`wc -l`, `SELECT count(*)`, MinIO
  object lines, Kafka end offsets), 60 s window after a 15 s startup warmup, 1
  discarded warmup round, **5 measured rounds**, rotated order, an `-aa` twin of
  every Conduit arm in the same rotation, medians with min-max. Rates divide by
  the measured window, not a nominal 60 s.
- **Workload:** committed loader, 70/20/10 INSERT/UPDATE/DELETE, one table,
  64-byte payload, **8 writers**, 175,000 ops/s offered.
- **Harness fixes this run depended on:** #3414 (the loader capped itself at
  39.1k), #3416 (the AWS runner dropped `LOADER_WRITERS` and three other
  tunables, so an AWS rerun would have reproduced that cap), and #3417 (every
  Conduit arm refused to start on `code: api.token_required`, and the harness
  reported it as `exited 1`). Without all three this measurement was not
  possible.

## Caveats

- **One instance, one region, one day, one table, one payload size.** A
  destination's ratio is a property of `(destination, batch shape, payload,
  box)`; these are four points, not a curve.
- **Capacity, not the shipped-defaults claim.** This is a saturation phase.
  "Conduit sustains 20,000 ops/s on all four destinations at parity" from
  [`results-arch-v2.md`](results-arch-v2.md) is a different and still-valid
  statement; 175k is far above any load either system sustains.
- **`connect`'s file arm is the noisiest at 12.3% spread** (80.8k - 91.5k). The
  file ratio is 0.63 with Connect's own worst round, so the direction does not
  depend on it, but its median carries that uncertainty.
- **No classic-engine arm on this box.** The shipped default today is still the
  classic engine, so the "what users get" comparison needs a classic pass on
  this instance with this loader. Until then this document says nothing about
  the shipped default.
- **No tuned phase.** The `cache_statement` lever that lifted the Postgres arm
  past Connect in October was not applied here, so `conduit-pg`'s 0.811 is the
  default's number and the lever's current size is unmeasured on this box.
- **Lag is approximate** (`pg_stat_user_tables` flushes about once a second):
  read it for direction, which is all it is used for here.
- **CPU is `docker stats` medians**, a sampled diagnostic, not a profile. The
  efficiency column is a ratio of two medians and should be read as an order of
  magnitude, not a measurement.
