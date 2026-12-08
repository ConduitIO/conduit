# v0.21 close-out: Conduit vs Kafka Connect (Debezium) vs Redpanda Connect on Postgres CDC

A reproducible, ground-truth comparison of CDC pipelines on one equivalent
workload: one or more Postgres tables (`TABLES`, default 1) receiving a steady,
fixed-rate stream of INSERT/UPDATE/DELETE, captured by each system and delivered
to a sink whose accumulated count is the measured quantity. Four destination
kinds are measured:

- **file sink** (`conduit`, `conduit-aa`, `connect`, `redpanda-connect`): one
  sink file per table, whose summed line count (`wc -l`) is the metric.
- **Postgres destination** (`conduit-pg`, `connect-pg`): one destination table
  (`bench_dest_i`) per source table, whose summed row count (`SELECT count(*)`)
  is the metric.
- **S3 destination** (`conduit-s3`, `connect-s3`): CDC events written as JSON
  objects to a local MinIO bucket, whose summed line count (`wc -l` across every
  object) is the metric.
- **Kafka destination** (`conduit-kafka`, `connect-kafka`): one Kafka message
  per CDC event into one topic per table, whose summed latest offset is the
  metric.

The method follows `benchi/METHODOLOGY.md`: the metric is **ground truth**
(what the sink actually wrote), the **A/A control** (`conduit-aa`, file arm
only) establishes the noise floor, and results are **medians with variance**,
never a single best run.

## The pipelines

All arms capture the SAME set of tables (`bench_source_0` ..
`bench_source_{TABLES-1}`, each `(id bigint PRIMARY KEY, payload text)`,
`REPLICA IDENTITY DEFAULT`) over the SAME pgoutput logical-replication wire
protocol, with the snapshot disabled so only the loader's steady-state stream
is captured.

| arm | pipeline | config |
| --- | --- | --- |
| `conduit` | `TABLES` pipelines, each a `builtin:postgres` source (`cdcMode: logrepl`, `snapshotMode: never`, `withAvroSchema` left at its shipped default unless `CONDUIT_AVRO` is set, `sdk.batch.size: CONDUIT_BATCH_SIZE`, only when set) → `builtin:file` sink | `pipelines/conduit.yml` (generated), `tools/compose-conduit.yml` |
| `conduit-aa` | byte-for-byte the same as `conduit` (the A/A control; only the container name differs) | `tools/compose-conduit-aa.yml` |
| `connect` | `TABLES` Debezium Postgres source connectors (`plugin.name: pgoutput`, `snapshot.mode: never`, `tombstones.on.delete: false`) → Kafka broker → `TABLES` `FileStreamSinkConnector`s | `tools/compose-connect.yml`, `tools/connect.Dockerfile`, registration loop in `bench.yml` |
| `redpanda-connect` | `postgres_cdc` input (`stream_snapshot: false`) → `file` output (`codec: lines`); single-table, blocked by licensing | `config/redpanda.yaml`, `tools/compose-redpanda.yml` |
| `conduit-pg` | `TABLES` pipelines, each a `builtin:postgres` source (same config as `conduit`) → `builtin:postgres` destination (`table: bench_dest_i`; shipped-default exec mode and batching unless `PG_DEST_URL_EXTRA` / `CONDUIT_BATCH_SIZE` are set) | `pipelines/conduit-pg.yml` (generated), `tools/compose-conduit-pg.yml` |
| `connect-pg` | `TABLES` Debezium Postgres source connectors (`pgoutput`, `snapshot.mode: never`, `unwrap` transform) → Kafka broker → `TABLES` Confluent JDBC sink connectors (`insert.mode: upsert`, `pk.mode: record_key`, `delete.enabled`) writing `bench_dest_i` | `tools/compose-connect-pg.yml`, `tools/connect.Dockerfile`, registration loop in `bench.yml` |
| `conduit-s3` | `TABLES` pipelines, each a `builtin:postgres` source (same config as `conduit`) → `builtin:s3` destination (`format: json`, `aws.endpoint`/`aws.pathStyle` pointing at the local MinIO; shipped-default batching unless `CONDUIT_BATCH_SIZE` is set) | `pipelines/conduit-s3.yml` (generated), `tools/compose-conduit-s3.yml` |
| `connect-s3` | `TABLES` Debezium Postgres source connectors (byte-for-byte the `connect` source, `pgoutput`, `snapshot.mode: never`, no unwrap) → Kafka broker → `TABLES` Confluent S3 sink connectors (`format.class: JsonFormat`, `flush.size: 1000`, `store.url`/`path.style.access.enabled` pointing at the local MinIO) writing the bucket `bench` | `tools/compose-connect-s3.yml`, `tools/connect.Dockerfile`, registration loop in `bench.yml` |
| `conduit-kafka` | `TABLES` pipelines, each a `builtin:postgres` source (same config as `conduit`) → `builtin:kafka` destination (`acks: all`, one topic `cdcparitykafka.public.bench_source_i`; shipped-default batching unless `CONDUIT_BATCH_SIZE` is set) | `pipelines/conduit-kafka.yml` (generated), `tools/compose-conduit-kafka.yml` |
| `connect-kafka` | `TABLES` Debezium Postgres source connectors (`pgoutput`, `snapshot.mode: never`, no unwrap) producing straight to Kafka → one topic `cdcparitykafka.public.bench_source_i` (no sink connector) | `tools/compose-connect-kafka.yml`, `tools/connect.Dockerfile`, registration loop in `bench.yml` |
| `connect-kafka-aa` | The A/A twin of `connect-kafka`: byte-identical stack under a second arm name, so Connect has its own noise floor | `tools/compose-connect-kafka-aa.yml` |
| `conduit-50t` | ONE pipeline, ONE `builtin:postgres` source (same settings as `conduit`) capturing all 50 tables over one slot → ONE `builtin:file` sink (`/sink/out_0.txt`). `TABLES=50` required | `pipelines/conduit-multitable.yml` (generated), `tools/compose-conduit-50t.yml` |
| `conduit-50t-aa` | byte-for-byte `conduit-50t` (A/A control) | `tools/compose-conduit-50t-aa.yml` |
| `connect-50t` | ONE Debezium Postgres source connector (`table.include.list` = all 50 tables, one slot) → Kafka broker (one topic per table) → ONE `FileStreamSinkConnector` subscribed to the 50 topics, writing `/sink/out_0.txt` | `tools/compose-connect.yml`, `register-connect-50t-connectors` in `bench.yml` |
| `conduit-kafka-50t` | ONE pipeline, ONE `builtin:postgres` source over all 50 tables → `builtin:kafka` destination, one topic per table (`cdcparitykafka.public.<table>`, routed on `opencdc.collection`) | `pipelines/conduit-kafka-multitable.yml` (generated), `tools/compose-conduit-kafka-50t.yml` |
| `conduit-kafka-50t-aa` | byte-for-byte `conduit-kafka-50t` (A/A control) | `tools/compose-conduit-kafka-50t-aa.yml` |
| `connect-kafka-50t` | ONE Debezium Postgres source connector over all 50 tables, producing straight to Kafka (one topic per table, no sink connector) | `tools/compose-connect-kafka.yml`, `register-connect-kafka-50t-connectors` in `bench.yml` |

The workload generator (`loader/`) is the SAME container for every arm: a Go
program writing a 70/20/10 INSERT/UPDATE/DELETE mix at a fixed `-rate` (default
20 000 ops/s) through `pgx.Batch`, split round-robin across `TABLES` tables
(total rate unchanged), so it is never the bottleneck. It writes only the
source tables; the destination tables are populated by the pipeline under test.

## What is equivalent (by construction)

- **Source tables + row shape**: `bench_source_0` .. `bench_source_{TABLES-1}`,
  each `(id bigint PRIMARY KEY, payload text)`, fixed 64-byte payload, same for
  every arm. The destination tables `bench_dest_0` .. `bench_dest_{TABLES-1}`
  have the same shape (`id PRIMARY KEY` included, so both sinks can upsert on
  the key).
- **Rate**: the same loader, same `-rate`, same 70/20/10 mix, split round-robin
  across the tables, for every arm. Total offered load is identical regardless
  of `TABLES`; only the parallelism differs.
- **N-way split**: for a given `TABLES`, the Conduit arms run `TABLES`
  independent pipelines and the Connect arms run `TABLES` sources + `TABLES`
  sinks (one per table → topic → sink), so both systems are measured at the
  same fan-out.
- **Wire protocol**: all arms use Postgres `pgoutput` logical replication.
- **Snapshot**: disabled in all arms (`snapshotMode: never` /
  `snapshot.mode: never` / `stream_snapshot: false`), so the number reflects
  steady-state CDC, not a one-time table dump.
- **Postgres-destination write semantics**: `conduit-pg` and `connect-pg` both
  mirror the source's LIVE rows — the builtin:postgres destination upserts on
  the record key and deletes on delete events; the JDBC sink is configured the
  same way (`insert.mode: upsert`, `pk.mode: record_key`, `delete.enabled`).
  So both destination tables converge to the same row count for the same
  captured stream.
- **S3-destination write semantics**: `conduit-s3` and `connect-s3` both write
  one JSON line per CDC event — the builtin:s3 `format: json` writes one
  OpenCDC-shaped object per line, the S3 sink's `JsonFormat` writes one
  bare-value Debezium envelope per line — so the line count across the bucket
  is the event count for both. The Connect side batches into objects
  (`flush.size`); Conduit batches only if `sdk.batch.*` is set (a tuned run).
  At shipped defaults both S3 arms saturate near 18k events/s, so the S3
  sink is compared at saturation (see `results.md`).
- **Kafka-destination write semantics**: `conduit-kafka` and `connect-kafka`
  both produce exactly one Kafka message per CDC event (INSERT/UPDATE/DELETE)
  into the same topic per table (`cdcparitykafka.public.bench_source_i`). The
  builtin:kafka destination writes the OpenCDC record (one message per record);
  Debezium's source writes one message per event with `tombstones.on.delete:
  false`, so deletes are real messages, not tombstones. Both use `acks: all`
  and one partition per topic, so the topic's latest offset equals the event
  count.

## What is NOT equivalent

- **Kafka arms require a broker.** The `connect`, `connect-pg`, `connect-s3`
  and `connect-kafka` arms have an extra hop (Postgres → Debezium → Kafka →
  sink) and a JVM Connect worker; `conduit-kafka` also needs a broker, because
  its destination is Kafka. The file/Postgres Conduit arms and Redpanda Connect
  are broker-neutral single processes. The extra hop is part of what "Kafka
  Connect + Debezium" is, so it is measured, but a reader should not attribute
  the whole difference to CDC capture efficiency. For the Kafka-destination
  parity pair, both arms write to the same broker, so the broker is common
  infrastructure, not a differentiator.
- **The ground-truth metric differs between destination kinds.** The file-sink
  arms count every CDC event (one line per INSERT/UPDATE/DELETE). The
  Postgres-destination arms count **live rows**, not events: the destination
  upserts on the key, so INSERTs add a row, UPDATEs rewrite in place, and
  DELETEs remove a row. `rows_delta` for a Postgres-destination arm is
  therefore the _net_ rows captured (≈ inserts − deletes, ~60% of the raw event
  count at the default 70/20/10 mix) — a LOWER number than the file arms'
  event count, and **not directly comparable to it**. The two Postgres-
  destination arms are comparable to _each other_; the two file-sink arms to
  _each other_; and the S3- and Kafka-destination arms (both event counts) to
  _each other_ and to the file-sink arms' event count, though the S3/Kafka arms
  wait for their source's slot before writing and the file arms do not.
- **S3 objects differ in layout and line content.** The Conduit `format: json`
  writes one OpenCDC-shaped object per line to flat keys
  (`<UnixNano>.json`); the Connect `JsonFormat` writes the bare Debezium
  envelope to `topics/<topic>/partition=0/<name>.json`. The metrics are line
  counts, which are insensitive to both, but a consumer of the exact object
  keys or line shape would see a difference.
- **Postgres sinks write differently under the hood.** The builtin:postgres
  destination builds per-record `INSERT … ON CONFLICT (id) DO UPDATE` /
  `DELETE` statements. At shipped defaults (`sdk.batch.size` unset) it writes one
  record per round trip, and that destination write IS the bottleneck
  (0.30x of Connect in `results.md`); with `sdk.batch.size` set it batches. The
  Confluent JDBC sink batches inserts (`batch.size: 3000`) and issues its own
  upsert/delete SQL.
- **Record encoding differs on the Connect Postgres arm.** The JDBC sink needs
  the record key schema to extract the primary key (`pk.mode: record_key`), so
  `connect-pg` runs `key.converter`/`value.converter` with
  `schemas.enable: true` and flattens the Debezium envelope with
  `ExtractNewRecordState` (`unwrap`). That embeds a JSON schema per Kafka
  message — overhead Conduit's structured record path doesn't carry. It is a
  write-path/serialization difference, not a source-capture difference.
- **Batching defaults differ.** The benchmark runs Conduit with NO `sdk.batch.*`
  settings (the shipped defaults: `CONDUIT_BATCH_SIZE=default`); Debezium's
  `max.batch.size` defaults to 2048 and the JDBC sink's `batch.size` to 3000.
  This is a shipped-default difference, not a workload difference, and it is the
  cause of the Postgres- and Kafka-destination gaps in `results.md`. Setting
  `CONDUIT_BATCH_SIZE=1000` (plus `sdk.batch.delay`) is a TUNED run and must be
  labelled as such, as must `PG_DEST_URL_EXTRA` (for example
  `&default_query_exec_mode=cache_statement`).
- **Record bytes differ.** Conduit writes the OpenCDC record, Debezium the
  Debezium envelope, Redpanda its message. On the Kafka arms the two producers
  therefore emit different payloads (OpenCDC JSON vs the Debezium envelope) —
  but both emit exactly one message per event, and the metric (latest offset) is
  insensitive to byte size, so this is not a count difference.
- **Delivery semantics differ.** Conduit is at-least-once with end-to-end ack
  propagation; Debezium/Kafka Connect and Redpanda have their own at-least-once
  paths and (in the case of Kafka) an acknowledged broker write between capture
  and sink. This benchmark measures throughput, not delivery guarantees or
  crash recovery.
- **Resource limits are not normalized.** Each system gets the machine's
  resources with its own defaults (JVM heap for Connect, GOMAXPROCS for
  Conduit/Redpanda). No cgroup limits are applied.

## What "shipped defaults" means here (defaults audit)

A run is labelled shipped-defaults only if the Conduit side overrides nothing
except what the workload requires:

- `snapshotMode: never` is a **workload choice** (steady-state CDC only, no
  initial table dump), not a default; Debezium `snapshot.mode: never` matches it.
  It is the only source setting the kit changes at the default phase.
- `logrepl.withAvroSchema` is NOT overridden: it ships `true`, so the default
  phase includes the SDK Avro encode/decode and schema-registration cost every
  default user pays. Debezium runs with schemaless JSON, so this is a
  documented non-equivalence that favours Connect; `CONDUIT_AVRO=false`
  removes it and is a labelled TUNED run.
- Logging is NOT overridden: Conduit runs at its default info level
  (`CONDUIT_LOG_ARGS` empty). `CONDUIT_LOG_ARGS="--log.level error --log.format
  json"` is TUNED.
- `sdk.batch.*` and the postgres destination exec mode are not set
  (`CONDUIT_BATCH_SIZE=default`, `PG_DEST_URL_EXTRA` empty).
- Note on tuned `sdk.batch.size=1000`: it also shrinks the postgres source
  snapshot `FETCH` from 50000 rows to 1000 (`snapshot.fetchSize` is dead
  config). It does not affect this CDC-only workload (snapshot disabled).

Phases for a rerun, each its own `run.sh` invocation with a `RUN_LABEL`, every
arm on both engines, and an `-aa` twin of every Conduit arm so each comparison
has its own noise floor:

1. classic engine at shipped defaults (`CONDUIT_ENGINE=classic`);
2. arch-v2 at its own defaults (`CONDUIT_ENGINE=v2`, i.e.
   `--preview.pipeline-arch-v2`);
3. tuned, each tuning labelled (batch size, `cache_statement`, `CONDUIT_AVRO`,
   `CONDUIT_LOG_ARGS`).

The runs published in `results.md` predate this audit; see the note there.

## The A/A floor rule

`conduit-aa` is the same image, pipeline and compose as `conduit`, built the
same way. Any measured difference between them is run-to-run noise — the
harness's floor. **A Conduit-vs-competitor delta smaller than the A/A spread
means nothing.** The A/A control runs interleaved with the file-sink arms (rotated order), not
as a separate block. The published run has it **only on the file arm**; the kit now
also has `conduit-pg-aa`, `conduit-s3-aa` and `conduit-kafka-aa`, so a rerun
carries a noise floor on every pair. Connect's Kafka arm has one too,
`connect-kafka-aa`, because a published comparison needs the Connect floor
as well as Conduit's.

## The ceiling rule

The A/A floor says how small a difference can mean anything. The ceiling rule
says how large a number can mean anything.

**A result where any arm is within 5% of the measured loader ceiling or of the
measured WAL ceiling is inadmissible, because the harness was the limiter.**
The arm's own capacity is then unmeasured and unknown — the number says what the
loader or the source database could produce, not what the CDC system could
capture. `scripts/summarize.py` applies the rule and prints the verdict.

Two ceilings bound what this kit can measure:

- **The loader ceiling** — the maximum offered load the loader and the source
  database can produce on this box. Measured by the `loader-ceiling` arm: the
  same loader against the same Postgres with **no CDC arm attached**, flat out
  (`-unbounded`). Its ground truth is the source-side event counter, the same
  instrument every other arm records as `SRC_EVENTS`, so the ceiling and the
  arms are measured with the same instrument and the same ~1 s
  statistics-flush uncertainty.
- **The WAL ceiling** — the source database's WAL generation (and its logical
  decoding) at that offered load, in bytes/s. Measured by
  `scripts/sample-wal.sh` from `pg_current_wal_lsn()` deltas during every run,
  alongside per-slot walsender CPU and replication-slot flush lag.

The WAL ceiling matters because the pipeline's limiter may be neither CDC
system. **If both engines of a pair sit at the WAL ceiling, no "N% faster"
claim is possible in that regime, and the harness says so rather than reporting
a tie:** `summarize.py` suppresses the ratio and names the ceiling. Two systems
pinned to the same external ceiling look equal whatever their real capacities
are, so a 1.00 ratio there is an artifact, not a finding.

The ceiling is a property of `(LOADER_WRITERS, -batch, -payload, TABLES, box)`.
A ceiling measured with 8 writers qualifies nothing about a run made with 1.
**Measure it in the same session, on the same box, with the same
`LOADER_WRITERS` as the arms it qualifies, and publish it beside every result.**
With no `loader-ceiling` run in the session, `summarize.py` reports
**UNQUALIFIED** — not admissible, because nobody knows where the ceiling was.

### Target: at least 3x the fastest arm

The loader has `LOADER_WRITERS` writer goroutines on that many connections,
sharing one aggregate token bucket (so `LOADER_RATE` is still the total offered
rate, never multiplied), each owning a **disjoint id range per table** — writer
_w_ of _W_ owns exactly the ids congruent to _w_ modulo _W_ — so `UPDATE` and
`DELETE` targeting stays deterministic and the union of the writers' initial
fills is exactly the id set `[0, -window)` for any _W_. `loader/loader_test.go`
asserts all of that, including that `LOADER_WRITERS=1` reproduces the
single-connection loader's statement sequence exactly.

`LOADER_WRITERS=1` is the default and is what every committed result was
measured with. One connection means one pipelined round trip at a time, which
caps the loader near **39.1k ops/s** — below the capacity of the file and Kafka
arms it was used to measure. Aim for a measured ceiling of **at least 3x the
fastest arm**; raise `LOADER_WRITERS` until the ceiling clears that bar, then
re-measure. The loader also logs `UNDERRUN` whenever it cannot deliver the
offered rate, which means the same thing from the other direction.

```bash
# Measure the ceiling, then the arms, in ONE session with the SAME writer count.
LOADER_WRITERS=8 RUN_LABEL=ceiling-w8 ./run.sh 3 loader-ceiling
LOADER_WRITERS=8 LOADER_RATE=200000 RUN_LABEL=saturation-w8 ./run.sh 5 conduit connect conduit-kafka connect-kafka

# Summarise both together so the verdict has a ceiling to work from.
python3 scripts/summarize.py results/<ceiling-run> results/<saturation-run>
```

## The Postgres-destination arms are a parity check

The two Postgres-destination arms exist to measure the real "CDC→Postgres"
workload people index on: Conduit `builtin:postgres → builtin:postgres` vs
Debezium Postgres → Kafka Connect JDBC sink. Both sources read the same pgoutput
stream. The JDBC sink batches (`batch.size: 3000`); the Conduit destination
batches only when `sdk.batch.size` is set. At shipped defaults it does not, so
the destination write is the limiter and the arm measures the sink, not the
source: the result is 0.30x of Connect (`results.md`). With batching set
(a tuned run) the pair reaches parity.

Because the destination mirrors the source's LIVE rows, the loader must not
write before the `snapshotMode: never` source has created its replication slot:
a row written before the slot exists would never be captured, and updates to
those phantom rows would upsert-INSERT extra rows (while deletes of them would
be no-ops), inflating `rows_delta` by however long the tool took to start.
Instead of a blind delay, `run.sh` gives the loader the arm's replication slot
name(s) and the loader polls `pg_replication_slots` until they exist, bounded
by `LOADER_SLOT_TIMEOUT` (default `600s`). The file-sink arms count events, not
net rows, have no slot to wait for, and write immediately.

## The S3-destination arms are a parity check

The two S3-destination arms measure the "CDC→object storage" workload: Conduit
`builtin:postgres → builtin:s3` vs Debezium Postgres → Kafka Connect S3 sink.
Both sources read the same pgoutput stream. Both arms saturate near 18k
events/s at the 20k offered load, so the comparison is at saturation; read any
gap against the within-arm spread, since the A/A control is on the file arm
only.

The S3-destination arms also wait for their source's replication slot before
the loader writes, but for a different reason than the Postgres-destination
arms: they count _events_, so a pre-slot write cannot create a phantom-row
artifact — it is simply never captured. The wait is applied anyway for
methodological consistency with the other parity arms, so the loader's initial
fill happens _after_ the slot exists (a captured, clean steady-state stream)
and both `conduit-s3` and `connect-s3` start their measured window from the
same point. This is a documented non-equivalence only against the file-sink
arms, which write immediately; it does not affect the `conduit-s3` vs
`connect-s3` parity (they both wait for their slot).

## The Kafka-destination arms are a parity check

The two Kafka-destination arms (`conduit-kafka` vs `connect-kafka`) measure the
"CDC → Kafka" workload: Conduit `builtin:postgres → builtin:kafka` vs Debezium
Postgres producing straight to Kafka (Debezium's native producer via Kafka
Connect, with no sink connector). Debezium's producer batches. The
builtin:kafka destination produces one record per request at shipped defaults
(`sdk.batch.size` unset), which makes the destination the limiter (0.30x of
Connect, `results.md`); with `sdk.batch.*` set (a tuned run) it reaches parity.
Both emit exactly one message per event into the same topic.

The slot-aware wait is still applied to these arms, but for a different reason
than the Postgres-destination arms. A Kafka arm's ground truth is an **event
count** (one message per event), not a net-row count, so the phantom-insert
artifact that inflates `conduit-pg`/`connect-pg` cannot inflate it: events
written before the slot exists are simply never captured, and the pre-test
warmup (wait for the first record, then 15 s) keeps startup out of the window.
The wait is kept for symmetry and so the loader's initial 10 000-row `fill`
lands after the `snapshotMode: never` source has created its slot — without it,
that fill is silently dropped on the floor and the first records the warmup sees
arrive only during steady state. Either way the measured window is clean; the
wait just makes the loader's first writes captured rather than wasted.

## Multi-table arms (`-50t`)

Every arm above gives each table its own source, so each source's positions
describe one table. That hides a cost that grows with the table count. A
Postgres CDC position carries an entry for every table the source captures:
up to connector v0.23.x the full `SchemaHistory`, about 216 B per position at
1 table and about 7.5 KB at 50; from v0.24.0 (position version 6,
`ConduitIO/conduit-connector-postgres#482`) one short hash per table, about
137 B at 1 table and 3.6 KB at 50. The bounded source ack
backlog (#3446, PR #3448) bounds the number of positions held, not their bytes,
and every ack parses one. So a source over many tables holds and parses much
more per in-flight record than any one-table arm shows.

The `-50t` arms measure that. `conduit-50t`, `connect-50t`,
`conduit-kafka-50t` and `connect-kafka-50t` each run ONE source over 50 tables
(`TABLES=50`): one Conduit pipeline with `tables: bench_source_0,...,bench_source_49`
on the Conduit side, and one Debezium connector with the same 50 tables in
`table.include.list` on the Connect side. The schema is identical in every
table and never changes, so each table has exactly one schema version: the
growth measured is the table count alone. The loader spreads its fixed rate
round-robin over the 50 tables, as for any `TABLES`. Ground truth, the hooks
and the rest of the config are those of `conduit`/`connect` (file sink) and
`conduit-kafka`/`connect-kafka` (Kafka, one topic per table on both sides).
`conduit-50t-aa` and `conduit-kafka-50t-aa` are the A/A twins.

What to read: throughput, and the Conduit container's peak memory
(`docker-stats.csv`, `scripts/operator-shape.py`), at `main` against #3448 and
later against the #482 fix. The `-50t` and one-table arms cannot share a run,
because `TABLES` is one value per run. `run.sh` refuses a `-<N>t` arm unless
`TABLES=N`. These arms are not in the default arm list, so name them.

```bash
# local
TABLES=50 ./run.sh 3 conduit-50t conduit-50t-aa connect-50t
TABLES=50 ./run.sh 3 conduit-kafka-50t conduit-kafka-50t-aa connect-kafka-50t

# AWS: run the same command twice, once with CONDUIT_REF=<main sha> and once
# with CONDUIT_REF=<#3448 head sha>, and give each run its own RUN_LABEL.
# CONDUIT_REF pins only the Conduit image; the harness is rsynced from this
# tree. Until both refs contain these arms, run-aws.sh refuses the mismatch:
# set HARNESS_MISMATCH_OK=1 (recorded in environment.txt) and launch both runs
# from the SAME harness commit, so only the image differs.
TABLES=50 LOADER_RATE=20000 SSH_KEY=/path/outside/repo.pem CONDUIT_REF=<sha> \
  RUN_LABEL=multitable-50t-<ref> ./run-aws.sh 5 \
  conduit-50t conduit-50t-aa connect-50t conduit-kafka-50t conduit-kafka-50t-aa connect-kafka-50t
```

## Byte-cap arms (`ackbytes-*`)

These are the arms of the byte bound on the source ack backlog (#3446, PR #3471),
as `docs/design-documents/20261130-bounded-source-ack-backlog.md` specifies them
in "Benchmark plan and gate". Each runs the multi-table pipeline of
`conduit-<N>t` (file) or `conduit-kafka-<N>t` (Kafka) on its own image, and
`scripts/ackbytes-arms.sh` is the list:

| arm | doc | tables | image built from | gauges must read |
| --- | --- | --- | --- | --- |
| `ackbytes-[kafka-]a-50t`, `-aa` | A | 50 | `ACKBYTES_CONTROL_REF` | exempt (`main` has no such series) |
| `ackbytes-[kafka-]b-50t` | B | 50 | `ACKBYTES_IMPL_REF` | 128 MiB, flush-on-wait on |
| `ackbytes-[kafka-]c-200t`, `-aa` | C | 200 | `ACKBYTES_CONTROL_REF` | exempt |
| `ackbytes-[kafka-]d-200t` | D | 200 | `ACKBYTES_IMPL_REF` | 128 MiB, on |
| `ackbytes-[kafka-]e64-200t`, `e256`, `e512` | E | 200 | `ACKBYTES_IMPL_REF` + `patches/e<cap>.patch` | that cap, on |
| `ackbytes-[kafka-]f-200t` | F | 200 | `ACKBYTES_IMPL_REF` + `patches/f.patch` | 128 MiB, off |

**Builds.** Both refs must be full 40-hex SHAs; the instance fetches a PR head
by SHA. For each image `run.sh` clones `../..` into a fresh scratch directory,
checks out the ref, runs `git apply --check` and then `git apply` for the arm's
patch, and builds `conduit-bench:ackbytes-<arm>` with that ref's own
`Dockerfile`. The working tree, the `Dockerfile`, the `Makefile` and the release
path are never touched, and a patched build's version string ends in `-dirty`.
A patch that does not apply, or a ref that cannot be fetched, stops the run.
So does a control and implementation pair whose `go.mod` pins two different
Postgres connector versions: the design first named `main` 78fbaf7f (connector
v0.24.0) as the control, but #3471 is on v0.24.1, so the control is #3471's
merge base, 936a472c, and the design now says so.
Each patch changes one line of `pkg/connector/source.go` from #3471: the
`DefaultSourceAckBacklogBytes` constant (E) or the `ackFlushOnWait` accessor
(F). 128 MiB has no patch, because it is arm D. `environment.txt` records each
image's ref, patch, patch sha256 and image id. Published numbers come only from
unpatched builds.

**Gauge check (fail closed).** After the tool is up and before any load,
bench.yml's `ackbytes-gauge-check` hook scrapes `/metrics` inside the Conduit
container until every source exposes `conduit_source_ack_backlog_bytes_cap` and
`conduit_source_ack_flush_on_wait` (up to 180 s), then
`scripts/ackbytes-gauge-check.sh` applies the design's rules 1-4: a missing
series, more than one distinct value, or any source whose value is not what the
arm requested fails the arm. The `main` controls (A, C) are exempt and are not
on that hook. `ackbytes-wait-pipeline` runs first, from the counter container:
it waits up to 180 s for an active logical slot, which only the arm's running
Conduit source holds. benchi does not wait for the Kafka shape's Conduit
container (compose holds it in `created` until Kafka is healthy, and benchi
reads a created container as a finished init container), so without the wait
the gauge check's `docker exec` raced the container's start and voided 3 of 4
`ackbytes-kafka-b-50t` rounds on 2026-12-03. Load is held back by a gate: every byte-cap arm's loader waits for
a slot named `ackbytes_load_gate`, which `ackbytes-release-load` creates only
after the check passes. A failed check therefore writes no records, and the
round is NA. `ackbytes-gauge.csv` records each round's verdict.

**Gate.** `scripts/ackbytes-gate.py <run dir>...` compares B with A and D with C
for each shape. An arm fails when its median throughput is more than 10% below
its control's and that loss is more than twice the A/A floor, the control
against its `-aa` twin, measured as bench-engine measures it. Fewer than three
measured rounds, a missing twin, an implementation round without a passing
gauge check, a run whose `environment.txt` does not record `loader_rate 60000`,
a compared round the loader starved (UNDERRUN or below target), whose disk
filled, that took an in-round checkpoint or that has no readable loader log,
or a loss over 10% that is within twice the floor is "cannot resolve", and the
script exits 2 rather than passing. The round checks are `summarize.py`'s
liveness checks, read per round with its own functions.

No `loader-ceiling` arm is needed for the gate. The ceiling rule exists so that
a capacity number pinned to the harness is not published as the arm's own; the
gate publishes no capacity number, it asks whether the implementation keeps up
with its control at the same offered load in the same session, and a tie at
60,000/s is the answer the design expects for B. What it does need is the load
to have been offered, which is what the round checks establish. `summarize.py`
marks the byte-cap arms "relative only (ackbytes-gate.py)" instead of
UNQUALIFIED when no ceiling arm is present; their rates are not capacity and
are not quoted as such.
E and F are reported against C and not gated. It exits 0 on pass, 1 on a
regression and 2 when it cannot resolve.

`TABLES` is one value per run, so A/B and C-F are separate runs.
`CONDUIT_ENGINE=v2`, `LOADER_RATE=60000` (the design's offered load) and a
`TABLES` that matches the arm names are required, and `run-aws.sh` refuses
anything else before it provisions. 60,000 records/s needs more than one loader
writer.

```bash
# AWS, c6i.8xlarge. CONDUIT_REF must match this harness (it pins nothing the
# byte-cap arms build); the two ACKBYTES refs pin what they build.
export TF_VAR_instance_type=c6i.8xlarge CONDUIT_ENGINE=v2 LOADER_RATE=60000 LOADER_WRITERS=8 \
  ACKBYTES_CONTROL_REF=<#3471 merge base> ACKBYTES_IMPL_REF=<#3471 head> CONDUIT_REF=<this harness's sha>
TABLES=50 RUN_LABEL=ackbytes-50t ./run-aws.sh 3 \
  ackbytes-a-50t ackbytes-a-50t-aa ackbytes-b-50t \
  ackbytes-kafka-a-50t ackbytes-kafka-a-50t-aa ackbytes-kafka-b-50t
TABLES=200 RUN_LABEL=ackbytes-200t ./run-aws.sh 3 \
  ackbytes-c-200t ackbytes-c-200t-aa ackbytes-d-200t \
  ackbytes-e64-200t ackbytes-e256-200t ackbytes-e512-200t ackbytes-f-200t \
  ackbytes-kafka-c-200t ackbytes-kafka-c-200t-aa ackbytes-kafka-d-200t \
  ackbytes-kafka-e64-200t ackbytes-kafka-e256-200t ackbytes-kafka-e512-200t ackbytes-kafka-f-200t
python3 scripts/ackbytes-gate.py results-aws/<50t run> results-aws/<200t run>
```

**Postgres destination (`ackbytes-pg-*`, #2990).** The concurrent destination
acks of #3498 are a destination change, so its AWS merge condition needs a real
Postgres destination beside the file and Kafka ones. The shape is the
`conduit-pg` arm (`pipelines/conduit-pg.yml`: `builtin:postgres` source to
`builtin:postgres` destination, ground truth the net rows of `bench_dest_*`) on
the same images and the same hooks, at **one table** only: that arm opens one
source per table, so 50 tables would be 50 pipelines with 50 slots each decoding
the whole WAL, which measures the source. The arms are `ackbytes-pg-a-1t` and
`ackbytes-pg-a-1t-aa` (control and its A/A twin) and `ackbytes-pg-b-1t`
(implementation, 128 MiB, flush-on-wait on), gated by the same rule as B against
A. Offered load is still 60,000 records/s, so a destination that cannot take
that rate is saturated and the comparison is of capacity; `lag.py` reports it.
The control is exempt from the gauge check even when its ref carries the byte cap
(a merge base after #3471 does): the check proves the implementation arm runs the
build it names, and the A/A twin shows the control's own noise.

```bash
# #3498's merge condition: control = the PR's merge base, implementation = its head.
export TF_VAR_instance_type=c6i.8xlarge CONDUIT_ENGINE=v2 LOADER_RATE=60000 LOADER_WRITERS=8 \
  ACKBYTES_CONTROL_REF=<merge base> ACKBYTES_IMPL_REF=<PR head> CONDUIT_REF=<this harness's sha>
TABLES=1  RUN_LABEL=ackbytes-pg ./run-aws.sh 3 ackbytes-pg-a-1t ackbytes-pg-a-1t-aa ackbytes-pg-b-1t
TABLES=50 RUN_LABEL=ackbytes-50t ./run-aws.sh 3 ackbytes-a-50t ackbytes-a-50t-aa ackbytes-b-50t \
  ackbytes-kafka-a-50t ackbytes-kafka-a-50t-aa ackbytes-kafka-b-50t
TABLES=200 RUN_LABEL=ackbytes-200t ./run-aws.sh 3 ackbytes-c-200t ackbytes-c-200t-aa ackbytes-d-200t \
  ackbytes-kafka-c-200t ackbytes-kafka-c-200t-aa ackbytes-kafka-d-200t
python3 scripts/ackbytes-gate.py results-aws/<pg run> results-aws/<50t run> results-aws/<200t run>
```

**Arm G is not here.** The design's G runs two pipelines in one process, one
throttled at 200 tables and one small and unthrottled, and measures the
neighbour's throughput. This harness cannot express that without choices the
design does not make. The loader spreads one rate evenly over `bench_source_*`,
so a one-table neighbour would be offered 1/201 of the load (about 300
records/s at 60,000). It would keep up whether or not `Flush` costs it anything,
so its throughput says nothing. Every ground truth (sink lines, topic offsets,
the source-side counters behind lag) also sums across all tables and sinks, so
the neighbour's throughput cannot be read apart from the throttled pipeline's.
G needs the neighbour's offered load and its own ground truth decided first.

## Redpanda Connect: blocked by licensing (honest status)

`redpanda-connect` is a real arm with a complete, committed config — but it
cannot run on the free edition. `postgres_cdc` is a Redpanda Connect
**Enterprise** component; at startup the stock image fails with:

```text
failed to init input <no label> path root.input: this feature requires a valid
Redpanda Enterprise Edition license that includes the Connect product.
```

The only free Postgres inputs are `sql_select` (a snapshot SELECT) and
`sql_raw` (a query) — neither is CDC, so using either would break the
equivalence rule. The config is kept so anyone with an Enterprise license can
run the arm; on the free edition it is documented as blocked, not faked.

## The disk limit

Every arm writes to the instance's one gp3 root volume: the file
destinations, MinIO for the S3 arms, Postgres and Kafka. Until 2026-12-02 the
volume was provisioned at the gp3 floor, 125 MiB/s and 3000 IOPS, and the file
arms reached it. Conduit's file arm sat at 124-126 MB/s for its whole measured
window at 1 table and at 50 (`iostat.txt` in the pass L and 50-table capacity
runs). A file-arm ratio from those runs compares bytes per record against the
disk, not engine throughput, and S3-arm ratios may be affected the same way.
Do not quote the file or S3 ratios from runs before that date.

The volume now takes the instance type's sustained EBS limit, capped at the
gp3 maximum (2000 MiB/s and 80000 IOPS since September 2025, and at most 500
IOPS per GiB of volume). gp3 throughput is in MiB/s and the instance limit in
decimal MB/s, so the limit is converted: `c6i.8xlarge` (sustained 1250 MB/s,
40000 IOPS) gets 1192 MiB/s and 40000 IOPS on the 200 GiB volume;
`c6i.2xlarge` (sustained 312.5 MB/s, 12000 IOPS, burst 1250 MB/s for 30
minutes a day) gets 298 MiB/s and 12000 IOPS. It is never set above the
sustained figure: a volume the instance can feed only in a burst gives a limit
that drops partway through a run. `TF_VAR_disk_throughput_mibps` and
`TF_VAR_disk_iops` override it, and terraform refuses a value above the
instance's sustained limit. The `disk` line in `environment.txt` records what
was provisioned. An arm whose `iostat.txt` write rate sits at that throughput
is disk-bound, whatever the ratio says.

The volume is 200 GiB, and the source Postgres keeps its data on it (the
`cdcparity-pgdata` Docker volume). Before 2026-12-02 Postgres used tmpfs, RAM
capped at half the instance's memory. Pass M's Conduit file rounds filled that
tmpfs, not the EBS volume: an arm that reads slower than the offered load
leaves WAL unconfirmed, Postgres must keep it, and Conduit confirms only after
its destination wrote (invariant 1), so its backlog stays in Postgres. Postgres
logged `No space left on device`, PANICked and restarted mid-window. An earlier
note here blamed the 50 GiB EBS volume; that was wrong, and the rerun on 200
GiB failed the same way. Connect's slot lag also peaked near 12 GB in that run, but it fell back
each time Debezium flushed its offsets and its slot was active for a shorter
part of the run, so it never reached the limit. With Postgres on disk neither
arm's backlog is bounded by RAM. Postgres also now pays for real WAL fsyncs, so runs
from before and after this change are not comparable; the loader ceiling is
measured again in every pass. MinIO (the S3 arms) still uses tmpfs.

Postgres runs with `max_wal_size=32GB`, `checkpoint_timeout=30min` and
`wal_init_zero=off` (from 2026-12-03). At the 1 GB default, the loader's WAL
forced a checkpoint every 3.5 seconds (median), and full-page writes after each
checkpoint inflated WAL. On EBS the loader then underran in every round of pass
N. The disk was not the limit: diagnostic C (`wal_init_zero=off` alone)
underran in 8 of 8 arm rounds with the disk never above 701 MB/s of 1250.
Diagnostic D (`max_wal_size=16GB` and `wal_init_zero=off`, otherwise identical
to C) underran in 0 of 8 arm rounds, the arms' WAL fell from 147-197 to 34 MB/s
at a similar row rate, and the loader ceiling rose from 238k to 362k ops/s.
Postgres starts a WAL-triggered checkpoint at about `max_wal_size / (1 +
checkpoint_completion_target)`, 8.4 GiB at 16GB, and D's Conduit file rounds
wrote 7.8-8.0 GB, so the committed value is 32GB (about 16.8 GiB), and the
timeout is raised past the roughly 4-minute rounds. `scripts/summarize.py`
disqualifies any round whose Postgres log shows a `wal` or `time` checkpoint,
because that round alone paid for full-page writes. The WAL MB/s column is not
comparable with runs before that date. The `postgres_config` line in
`environment.txt` records the settings.
`scripts/summarize.py` disqualifies any round whose captured logs contain `No
space left on device`, whatever filled.

Re-create a kept instance (`--keep`) from before this change rather than
re-applying onto it: terraform then modifies the volume in place, it runs at an
intermediate speed until the modification finishes, and the `disk` line
records the target, not what the volume delivered.

## Metric

Ground truth is what the sink wrote, not any system's metrics. Per destination
kind:

- **file-sink arms**: `ROWS_BEFORE` / `ROWS_AFTER` are the SUM of complete
  lines across `/sink/out*.txt` — the total CDC events delivered — counted
  inside each file's size at one instant (`scripts/sink-count.sh`). The
  snapshot hook runs just before `mark-before`/`mark-after` and the count just
  after, so the count belongs to the marked instant however long it takes.
  The count used to be `cat | wc -l` on the live files: it chased the writer,
  and at 60,000 records/s it never caught it (the 2026-12-03 byte-cap run read
  for twelve minutes until the disk filled and Postgres crashed). A missing
  snapshot or a file that lost bytes prints no number, so the round is NA.
- **Postgres-destination arms**: `ROWS_BEFORE` / `ROWS_AFTER` are the SUM of
  `SELECT count(*)` across `bench_dest_0` .. `bench_dest_{TABLES-1}` — the live
  rows the destination holds, i.e. the _net_ rows captured.
- **S3-destination arms**: `ROWS_BEFORE` / `ROWS_AFTER` are the SUM of `wc -l`
  across every object in the MinIO bucket `bench` (the counter container
  downloads the bucket with `aws s3 cp --recursive` and cats the objects) — the
  total CDC events delivered.
- **Kafka-destination arms**: `ROWS_BEFORE` / `ROWS_AFTER` are the SUM of the
  latest offsets across `cdcparitykafka.public.bench_source_0` ..
  `cdcparitykafka.public.bench_source_{TABLES-1}` (GetOffsetShell, one partition
  per topic) — the total CDC events delivered to the broker.
- **`loader-ceiling`** (the harness measuring itself, no CDC arm attached):
  `ROWS_BEFORE` / `ROWS_AFTER` are the source tables' cumulative tuple counters
  (`sum(n_tup_ins + n_tup_upd + n_tup_del)` over `bench_source_%`) — the
  maximum offered load this box produced. Not an arm, never published as a
  throughput number; see "The ceiling rule".

```text
throughput = (ROWS_AFTER - ROWS_BEFORE) / test_duration
```

`bench.yml` runs a 60 s steady-state window per arm. The `pre-test` hook waits
for the sink to start accumulating (pipeline startup falls outside the window),
warms up 15 s, then records `ROWS_BEFORE`; the `post-test` hook records
`ROWS_AFTER`. `run.sh` computes the per-run rate and reports medians with
variance over the rounds. The file, Postgres and S3 count hooks run in the
`cdcparity-counter` container (`psql` and the AWS CLI are installed there),
against the same Postgres / MinIO the arm writes; the Kafka count hooks run in
the `cdcparity-kafka` broker container, which has `kafka-get-offsets.sh` on its
classpath.

Alongside every run, `scripts/sample-wal.sh` samples WAL pressure on the source
database once a second into `<run>/<arm>/wal.csv`: the WAL insert position (WAL
bytes/s between samples), each replication slot's walsender pid and
confirmed-flush lag, and per-process CPU ticks from `/proc` inside the Postgres
container, so per-slot walsender CPU can be attributed. Timestamps come from
the Postgres clock — the same clock as `TS_BEFORE_MS` / `TS_AFTER_MS` — so
`summarize.py` restricts the samples to exactly the measured window. The loader's
own log (its achieved aggregate rate every 5 s, and any `UNDERRUN` line) is
captured to `<run>/<arm>/loader.log`. None of this is the comparison number; it
is what decides whether the comparison number is admissible.

## Latency, and why no run so far supports a latency claim

Every number published from this harness is throughput. Latency is the axis an
operator feels — how stale the data at the far end is — and `scripts/lag.py`
reads it out of the `runs.csv` the harness already writes, so it also applies
to runs already on disk.

`runs.csv` records the destination count and the source count at both ends of
the window, so the records in flight are `backlog = src - rows`. By Little's
law a queue of L items draining at rate lambda holds each item for L/lambda, so

```text
seconds_of_lag = backlog_after / (rows_delta / elapsed)
```

is the pipeline's **standing delay**: what a record produced at the end of the
window waits before the destination has it. It is not a per-record percentile,
and `lag.py` never calls it one.

The oracle is the point. These runs deliberately offer far more load than most
arms can take — Pass A offered 175k/s to arms delivering 16k–91k — and in that
regime the backlog grows for as long as the loader runs, so a lag figure
measures the overload and gets worse the longer you run it. `lag.py` therefore
refuses: an arm whose backlog grew across the window is reported `SATURATED`
with no number, a `loader-ceiling` arm is `EXCLUDED` because its `ROWS_*` hooks
read the source counter (`run.sh:333`), a missing counter is `NO DATA`, and a
backlog below the sampling floor is reported as a bound rather than a value.
Run it against any saturation run on disk and it withholds every arm, which is
the correct answer, not a bug.

A latency measurement needs `LOADER_RATE` below the slowest arm's throughput.
That is a separate pass, and its throughput numbers are meaningless by
construction, because every arm then delivers exactly the offered rate.

## Reproducing

```bash
# local
cd benchi/v021-cdc-parity
./run.sh 3 conduit conduit-aa connect                    # 3 rounds, A/A + file arms
./run.sh 3 conduit-pg connect-pg                         # 3 rounds, Postgres-destination parity pair
./run.sh 3 conduit-s3 connect-s3                         # 3 rounds, S3-destination parity pair
./run.sh 3 conduit-kafka connect-kafka                   # 3 rounds, Kafka-destination parity pair
./run.sh 3 conduit conduit-aa connect conduit-pg connect-pg conduit-s3 connect-s3 conduit-kafka connect-kafka   # all destination kinds

# N-way (2 tables): 2 sources + 2 sinks per arm, summed ground truth
TABLES=2 ./run.sh 3 conduit-pg connect-pg

# TUNED (not defaults): set sdk.batch.* on every Conduit source and destination
CONDUIT_BATCH_SIZE=1000 RUN_LABEL=TUNED-batch1000 ./run.sh 5 conduit-pg connect-pg
# TUNED: postgres destination cache_statement exec mode
PG_DEST_URL_EXTRA='&default_query_exec_mode=cache_statement' RUN_LABEL=TUNED-cache_statement ./run.sh 5 conduit-pg connect-pg
# diagnostic only: write Conduit CPU/heap profiles to <run>/<arm>/prof/
PROFILE=1 ./run.sh 0 conduit-pg
# TUNED: Go GC pacing on the Conduit containers only. scripts/go-env.sh REFUSES
# a value the Go runtime would silently ignore (a typo'd GOGC falls back to 100,
# which would publish a tuned label over default numbers), and writes the
# conduit_go_env line in environment.txt.
CONDUIT_GOGC=400 CONDUIT_GOMEMLIMIT=4GiB RUN_LABEL=TUNED-gogc400 ./run.sh 5 conduit connect

# LATENCY, not throughput. Offered load must sit BELOW the slowest arm's
# throughput: offer an arm more than it can take and its backlog grows for as
# long as the loader runs, so "seconds of lag" measures the overload.
# scripts/lag.py refuses to report latency for a saturated arm, which is every
# arm in every saturation run published so far.
LOADER_RATE=12000 RUN_LABEL=latency-unsaturated ./run.sh 3 conduit connect conduit-pg connect-pg
python3 scripts/lag.py results/<latency-run>

# QUALIFICATION: measure the loader's own ceiling (no CDC arm, flat out), then
# the arms, in one session with the SAME writer count. Required before any
# saturation claim — see "The ceiling rule".
LOADER_WRITERS=8 RUN_LABEL=ceiling-w8 ./run.sh 3 loader-ceiling
LOADER_WRITERS=8 LOADER_RATE=200000 RUN_LABEL=saturation-w8 ./run.sh 5 conduit connect
python3 scripts/summarize.py results/<ceiling-run> results/<saturation-run>

# dedicated AWS instance (see run-aws.sh)
LOADER_RATE=20000 SSH_KEY=/path/outside/repo.pem CONDUIT_REF=<sha> TABLES=1 ./run-aws.sh 5 conduit conduit-aa connect conduit-pg connect-pg conduit-s3 connect-s3 conduit-kafka connect-kafka
```

`TABLES` (default 1; sweep 1, 2, 4; 50 for the `-50t` arms, see "Multi-table arms"),
`CONDUIT_BATCH_SIZE` (default `default` = unset),
`CONDUIT_BATCH_DELAY` (default 100ms), `LOADER_WRITERS` (default 1 — the loader's
writer goroutines/connections, which set its CEILING, not the offered load; see
"The ceiling rule"), `LOADER_SLOT_TIMEOUT` (default 600s,
how long the loader waits for an arm's replication slot(s) before failing) and
`CONDUIT_GOGC`/`CONDUIT_GOMEMLIMIT` (both default empty, meaning the variables
are **not set** in the Conduit containers at all — which is what a default
Conduit runs with, and a different statement from a value that happens to equal
the default) are read by `run.sh`, which runs `scripts/generate.sh` to regenerate
`pipelines/conduit.yml`, `pipelines/conduit-pg.yml`, `pipelines/conduit-s3.yml`,
`pipelines/conduit-kafka.yml`, `pipelines/conduit-multitable.yml`,
`pipelines/conduit-kafka-multitable.yml` and `infra/init.sql` for the given `TABLES`, then
exports `TABLES` to docker compose (the loader's `--tables` flag, and the
counter container's env for the connect registration loops in `bench.yml`).

Prerequisites: Docker, `go` (for the loader), `benchi` (v0.4.1+), and the
images `postgres:17`, `alpine:3.20`, `apache/kafka:4.0.0`,
`quay.io/debezium/connect:3.2`,
`docker.redpanda.com/redpandadata/connect` (pinned by digest in
`tools/compose-redpanda.yml`; that arm is blocked and was not run), and the MinIO build
`pgsty/minio:RELEASE.2026-08-04T00-00-00Z@sha256:b6bfe7239bfc83fb90d31612d9704d86039dd714f7904b3f1ad68f211e602372`
(the S3-destination arms' object store; `minio/minio` was removed from Docker
Hub, and `pgsty/minio` is the maintained community build the rest of the
ecosystem pins). `run.sh` builds the Conduit image from the working tree and the
Connect image from `tools/connect.Dockerfile` (which also downloads the Confluent
JDBC sink connector + Postgres driver and the Confluent S3 sink connector from
Confluent).

## What benchi writes, and where

Read this before adding any capture to `run.sh`. Everything below is benchi's
own output, written per round under `<run>/<round>/`; two hand-rolled
`docker logs` captures have been written and deleted in this directory because
their authors did not know these files existed, and the second one's empty
output was read as missing data and published that way.

| file | what it holds |
| --- | --- |
| `benchi.log` | benchi's log for the round: the `ROWS_*`/`TS_*` ground-truth markers `run.sh` parses, and why a round failed |
| `<pipeline>/infra_<entry>.log` | one file per `infrastructure:` entry in `bench.yml`, carrying EVERY container of that compose project, each line prefixed with its container name. `infra_postgres.log` therefore holds postgres, **the loader**, MinIO and the counter — the loader's achieved rate and any `UNDERRUN` line live here |
| `<pipeline>/tool_<tool>.log` | the tool container's stdout and stderr, where a start-time refusal prints its coded reason (`code: api.token_required`) |
| `aggregated-results.csv` | benchi's own metric collection for the round |

Written by `run.sh` itself, because benchi does not collect them:
`docker-stats.csv` (per-container CPU/memory samples), `wal.csv` (WAL bytes/s
and walsender state), `vmstat.txt`, `iostat.txt`, `load-{before,after}.txt`,
and, for a non-default `WINDOW`, the rewritten `bench-window-<window>.yml`.

`scripts/test-output-contract.py` enforces the division: the harness may not run
`docker logs` for a container benchi already records, and this table must stay
in step with what the harness reads.

## Results

Two arch-v2 documents, answering two different questions. Do not quote one for
the other's claim:

- **Capacity** — what each system's ceiling actually is:
  [`results-arch-v2-capacity.md`](results-arch-v2-capacity.md) (c6i.8xlarge, 8
  writers, 175,000 ops/s offered). Its "Pass O" section (2026-12-03, Postgres
  on EBS, 360,924 ops/s loader ceiling) is the current qualified pass; its
  2026-11-28 pass (537,136 ops/s ceiling, Postgres on tmpfs, disk capped) is
  superseded.
- **Shipped defaults** — whether each system sustains a fixed offered load:
  [`results-arch-v2.md`](results-arch-v2.md) (c6i.2xlarge, 20,000 ops/s). Its
  40k saturation rows are withdrawn and replaced by the capacity document.

A third document answers a question neither of those does — not how fast, but
what an operator has to run:
[`results-operator-shape.md`](results-operator-shape.md), generated by
`python3 scripts/operator-shape.py results-aws/<run dir>`. It reports container
count and peak memory per arm from the `docker-stats.csv` the driver already
samples, separates a broker that is the job's own endpoint from one that is
coordination overhead, and refuses to call a memory ratio an efficiency claim
unless the two arms delivered comparable work. Container counts and absolute
footprints are not capacity measurements, so they are not gated by the ceiling
rule; the rates it prints exist only to decide work equivalence and are never a
throughput result.

Earlier classic-engine run (pre-audit): see [`results.md`](results.md) for the
verdict, tables (median, min-max, A/A spread), bottleneck analysis and caveats.
Raw data (runs.csv, environment.txt, per-run CSVs, logs gzipped, CPU profiles)
is in `results-aws/`; regenerate any table with
`python3 scripts/summarize.py results-aws/<run dir>` — a capacity table needs
the `loader-ceiling` run's directory passed alongside the arms', or the verdict
is UNQUALIFIED.

Headline, capacity (AWS c6i.8xlarge, arch-v2, shipped defaults, saturated,
pass O, 2026-12-03, Postgres on EBS): Kafka 0.975, so Conduit is still behind
Kafka Connect + Debezium there; file 1.661 (Connect's file arm spread 6.8%); S3
1.677. The Postgres-destination ratio (1.391) is not for publication: Connect
fell from about 18k to 11.0k net rows/s once Postgres fsyncs, and the cause is
not established. See
[`results-arch-v2-capacity.md`](results-arch-v2-capacity.md), "Pass O".

> **Superseded 2026-12-03:** the earlier capacity headline here ("S3 at parity
> (1.02), file at 0.63, Postgres at 0.81, Kafka at 0.40", 2026-11-28; neither
> system CPU-bound) came from a run with Postgres on tmpfs and the disk at
> 125 MiB/s. Runs before 2026-12-03 are not comparable with pass O, and no
> file or S3 ratio from them (including the 1.53 of pass L) should be quoted.

Headline, shipped defaults at a fixed load (AWS c6i.2xlarge, 20,000 ops/s):
both systems sustain the offered load on all four destinations. The classic
engine does not: its Postgres and Kafka destinations run at 0.30x because they
write one record per round trip until `sdk.batch.size` is set. Tuned
configurations are reported separately and labelled in `results.md` and
`results-arch-v2.md`; they are not defaults.
