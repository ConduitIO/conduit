# The shape an operator runs: Conduit vs Kafka Connect + Debezium

What it costs to _operate_ each CDC system for the same job, measured on the same box in the
same session as the throughput pass. `scripts/summarize.py` answers "how fast was it";
`scripts/operator-shape.py` answers "what did you have to run to get it".

Regenerate every table below with:

```console
python3 scripts/operator-shape.py results-aws/phase1-shipped-defaults
```

## Read this before the numbers

**This is not a throughput document.** The run these measurements come from has **no
`loader-ceiling` arm**, so `summarize.py` reports every rate in it as `UNQUALIFIED` and none of
them is a capacity result. Rates appear below for exactly one purpose: to say whether the two
arms of a pair moved comparable amounts of data, because a memory ratio between arms that did
different amounts of work is not an efficiency claim. That distinction is enforced by the tool
(oracle O6), not left to the reader.

**What does not depend on the ceiling rule.** How many containers a stack needs, and how much
memory they use at peak, are not capacity measurements. They are facts about a deployment that
was live and delivering records — which oracle O2 requires before printing anything.

## Provenance

| | |
| --- | --- |
| run | `results-aws/phase1-shipped-defaults` |
| Conduit | `9f11b4668` (`v0.21.0-nightly.20261020-1-g9f11b466`) |
| connectors | postgres v0.17.2, s3 v0.11.1, kafka v0.14.1, file v0.10.10, SDK v0.17.0 |
| Kafka Connect | `connect-runtime-4.0.0.jar`, Debezium Postgres `3.2.4.Final`, JDBC sink `10.9.6`, S3 sink `12.1.11` |
| broker | `apache/kafka:4.0.0`, single-node KRaft |
| box | AWS `c6i.2xlarge`, 8 vCPU, 16 GB, Postgres 17.11 on tmpfs |
| rounds | 5 measured per arm, 9 arms, 45/45 delivered records |
| offered load | 20,000 rec/s, one loader, identical for every arm |
| engine | Conduit classic (the shipped default), no `--preview.pipeline-arch-v2` |

Both JVMs run at their image defaults: no compose file in this harness sets a heap size,
`JAVA_OPTS` or a memory limit. That is the shipped-default comparison, which is the one worth
publishing.

**Caveat carried from `results.md`:** this run set `logrepl.withAvroSchema: "false"` and ran
Conduit at `--log.level error`, both of which differ from shipped defaults and both of which
favour Conduit. Neither plausibly moves a container count, and Conduit's measured footprint is
135-159 MiB against a 2 GiB JVM, so the shape conclusions do not turn on them — but they are
unmeasured at true defaults, like the rates.

## Why Kafka Connect cannot run broker-free

This is the load-bearing claim, so it is verified against the real image rather than taken from
documentation. Kafka Connect **standalone** mode is the configuration with no internal
config/offset/status topics — offsets go to a local file — and it still refuses to start without
a Kafka cluster:

```console
$ docker run --rm --network none \
    -v "$PWD/scripts/testdata/connect-nobroker:/probe:ro" \
    --entrypoint /bin/bash connect-debezium:3.2 -c \
    '/kafka/bin/connect-standalone.sh /probe/worker-nobroker.properties \
     /probe/source-pg.properties'

ERROR org.apache.kafka.connect.cli.AbstractConnectCli - Stopping due to error
org.apache.kafka.common.KafkaException: Failed to create new KafkaAdminClient
    at org.apache.kafka.connect.runtime.WorkerConfig.lookupKafkaClusterId(WorkerConfig.java:275)
Caused by: org.apache.kafka.common.config.ConfigException:
    You must set either bootstrap.servers or bootstrap.controllers
```

`WorkerConfig.lookupKafkaClusterId` runs before a single connector is loaded, so the broker is
not an artefact of distributed mode or of the connectors chosen. A Kafka Connect worker does not
boot without a cluster. The worker and connector configs are committed in
[`scripts/testdata/connect-nobroker/`](scripts/testdata/connect-nobroker/), with the image tag and
date the output was observed, so the claim is re-runnable rather than quoted. Conduit's
Postgres-to-Postgres and Postgres-to-S3 arms run one container and no broker at all.

The three coordination topics are named explicitly in `tools/compose-connect-pg.yml`:
`CONFIG_STORAGE_TOPIC`, `OFFSET_STORAGE_TOPIC`, `STATUS_STORAGE_TOPIC`. Conduit's equivalents are
rows in its own embedded store, in the one container.

## Deployment shape

Measured from `docker-stats.csv`, sampled every 5 s for the whole of every round. Shared
infrastructure, identical in every arm: `cdcparity-counter`, `cdcparity-loader`, `cdcparity-minio`,
`cdcparity-postgres`. The counts and sizes below are the TOOL stack only — what an operator runs to
get the CDC job done.

| arm | destination | containers | peak | of which coordination |
| --- | --- | --- | --- | --- |
| `conduit` | file | 1 | 158 MiB — `conduit` 158 | none |
| `conduit-aa` | file | 1 | 159 MiB — `conduit-aa` 159 | none |
| `conduit-kafka` | kafka | 2 | 1115 MiB — `conduit-kafka` 135 + `kafka` 980 | none |
| `conduit-pg` | postgres | 1 | 136 MiB — `conduit-pg` 136 | none |
| `conduit-s3` | s3 | 1 | 141 MiB — `conduit-s3` 141 | none |
| `connect` | file | 2 | 2366 MiB — `connect` 1414 + `kafka` 952 | 952 MiB (`kafka`) |
| `connect-kafka` | kafka | 2 | 3037 MiB — `connect-kafka` 2057 + `kafka` 980 | none |
| `connect-pg` | postgres | 2 | 3034 MiB — `connect-pg` 2094 + `kafka` 940 | 940 MiB (`kafka`) |
| `connect-s3` | s3 | 2 | 3004 MiB — `connect-s3` 2051 + `kafka` 953 | 953 MiB (`kafka`) |

### Paired

`containers` and `peak memory` are absolute: what an operator has to provision, which does not
depend on how fast either side ran. `memory ratio` is an efficiency claim, so O6 prints one only
when the two arms delivered rates within 5% of each other; otherwise it names the work gap instead,
because a footprint ratio between arms that moved different amounts of data is not an efficiency
result.

| destination | Conduit | Kafka Connect | containers | memory ratio |
| --- | --- | --- | --- | --- |
| file | 1 container, 158 MiB | 2 containers, 2366 MiB | +1 | **15.0x** at equal work |
| kafka | 2 containers, 1115 MiB | 2 containers, 3037 MiB | +0 | 2.7x, NOT an efficiency claim — Connect delivered 3.3x the work (5,943 vs 19,728/s) |
| postgres | 1 container, 136 MiB | 2 containers, 3034 MiB | +1 | 22.3x, NOT an efficiency claim — Connect delivered 3.3x the work (3,570 vs 11,834/s) |
| s3 | 1 container, 141 MiB | 2 containers, 3004 MiB | +1 | **21.4x** at equal work |

The Kafka-destination row is the control: there the broker is the job's own endpoint, so both sides
must run one and the container counts match. Every other row is a shape where Conduit needs no
broker and Kafka Connect does.

O6 withheld an efficiency claim for: kafka, postgres. The container counts and absolute footprints
in those rows still stand; the ratio between them does not.

## What survives, and what does not

**Two rows are efficiency claims.** On the file and S3 destinations the two arms delivered rates
within 2% of each other, so the footprint ratio compares two systems doing the same work:

- **S3 destination** — Conduit 1 container / 141 MiB, Connect 2 containers / 3,004 MiB. **21.4x**
  at 17,964 vs 17,604 rec/s delivered.
- **file destination** — Conduit 1 container / 158 MiB, Connect 2 containers / 2,366 MiB.
  **15.0x** at 19,766 vs 19,844 rec/s delivered.

**Two rows are not.** On the Postgres and Kafka destinations Kafka Connect delivered 3.3x the
records Conduit did in the same window, so the 22.3x and 2.7x memory ratios are _not_ efficiency
results and the tool refuses to present them as such. Conduit's absolute footprint in those rows
(136 MiB and 135 MiB for its own container) still stands, and so does the container count — but
the honest reading of the Postgres row is that Conduit used far less memory **and** moved far
less data. The throughput side of that gap is the destination-batching work tracked separately;
it is not a shape problem and this document does not dress it up as one.

**The control.** On the Kafka destination both sides run two containers, because there the broker
is the job's own endpoint rather than coordination infrastructure. That row is what makes the
others mean something: the difference is not "Conduit uses fewer containers", it is "Conduit
needs no broker when the job needs no broker".

## Limits

- One box, one run, 5 rounds, one offered load. Peak memory is `docker stats` MemUsage, which is
  container memory including page cache, not process RSS.
- `TABLES=1`: one source table, one pipeline per arm. A wide fan-out may move Connect's
  per-connector overhead and Conduit's per-pipeline overhead differently, and is unmeasured.
- Neither JVM is tuned. A Connect worker and broker squeezed with `-Xmx` would use less; so would
  a Conduit binary with a smaller `GOMEMLIMIT`. The comparison is of what each ships with.
- Startup cost is not measured here. Registering 2N connectors over the Connect REST API and
  waiting for `RUNNING` happens in a `post-tool` hook, deliberately outside the measured window,
  so the operator-visible time-to-first-record is a separate measurement this document does not
  make.
- The pgvector destination shape named in the operator-experience plan is **not** measured: this
  harness has no embedding step, and an arm whose rate depends on a third-party embedding API is
  not a benchmark. The S3 row is the broker-free shape that is measurable today.

## Oracles

Every number above is gated. A shape claim fails the same way a throughput claim does — an arm
whose tool crashed on boot still has containers in `docker-stats.csv`, and "1 container" would be
the honest reading of that wreckage. `scripts/operator-shape.py` refuses rather than reports:

| oracle | what it refuses |
| --- | --- |
| O1 compose agreement | a round whose tool containers are not exactly its compose file's `container_name`s — one missing means something did not start, one extra means the arm is not the shape its file describes |
| O2 liveness | an arm with any round at `rows_delta` 0 or NA |
| O3 infra invariance | a comparison whose arms did not run against an identical shared-infrastructure set |
| O4 round agreement | an arm whose tool container set differs between rounds |
| O5 endpoint attribution | an arm the destination map does not know, rather than guessing whether a broker in its stack is the destination or overhead |
| O6 work equivalence | a memory _ratio_ between arms that moved different amounts of work. It downgrades that one claim and still prints the absolute footprints, which do not depend on either rate |

`scripts/test-operator-shape.py` builds a synthetic harness and breaks each oracle in turn,
requiring the tool to refuse. Each oracle was also mutation-tested: neutering any one of the six
turns that test red.
