# Kafka arm: Conduit arch-v2 vs Connect, profile and findings (2026-12-04)

Status: **diagnostic, not for publication.** Three rounds or five, one instance per run, one table. The
published-benchmark design's rules apply: no number below is a claim about Conduit being faster or slower than
Connect beyond what the A/A floors resolve.

Setup (all runs): c6i.8xlarge us-west-1, gp3 1192 MiB/s / 40000 IOPS, `CONDUIT_ENGINE=v2`, shipped defaults,
`LOADER_WRITERS=8`, `LOADER_RATE=175000`, Pass O Postgres settings (harness `run-aws.sh`, this tree's
`summarize.py` output saved as `summarize.txt` in each run directory). Kafka destination connector v0.18.0 unless noted.
In the three rate runs (`kafka-aa-floor`, `ab-control`, `ab-patched`) every arm was admissible, at 39-44% of the
measured loader ceiling (the patched run's Conduit arms are the 39% and 40% ones), and every arm delivered in every
round. The two profile runs have no `loader-ceiling` arm, so their `summarize.txt` says UNQUALIFIED: they are
diagnostic only and no rate from them is used.

## 1. Reproduction and the Connect A/A floor

`results-aws/20261204T060923-kafka-aa-floor`, 5 rounds (new `connect-kafka-aa` twin arm, #3602):

| arm | median rate/s | min-max | spread |
| --- | --- | --- | --- |
| `conduit-kafka` | 152,708 | 149,830 - 153,080 | 2.1% |
| `conduit-kafka-aa` | 152,616 | 152,159 - 152,713 | 0.4% |
| connect-kafka | 158,777 | 157,962 - 161,898 | 2.5% |
| connect-kafka-aa | 160,372 | 157,955 - 161,300 | 2.1% |
| loader-ceiling | 365,125 | 364,050 - 367,512 | 0.9% |

Median ratio `conduit-kafka` / `connect-kafka` **0.962** (per round 0.964, 0.969, 0.962, 0.939, 0.946). Pass O said
0.975 (3 rounds). A/A floors, per-round |delta|: **Connect median 1.78%, max 2.09%**; Conduit median 0.36%,
max 1.83%. The 3.8% gap is about 1.8x the Connect floor, and direction is stable (5 of 5 rounds). Those per-round A/A
deltas are not the resolution statistic. Under the floor definition in
`docs/design-documents/20261207-public-benchmark-suite-vs-kafka-connect-and-debezium.md` (the one
`bench_engine_compare.py` uses, extended to take the larger of the two arms), the floors are Conduit 1.06% and Connect
1.24%, the threshold is max(2 x 1.24%, 2%) = 2.48%, and the 3.82% gap is **resolved**, at about 1.5 times the threshold.

Control run for the experiment in section 3 (`...ab-control-kafka-v0.18.1`, 3 rounds, kafka connector v0.18.1):
0.945, Connect A/A median 0.96% / max 1.63%.

## 2. Profile (`...profile-cpu-kafka`, `...profile-blockmutex-kafka`)

One round of `conduit-kafka` with `--dev.cpuprofile`, `--dev.memprofile`; the second run adds `--dev.blockprofile`
and `--dev.mutexprofile` (new, #3601). The profile covers the process lifetime (82.8 s), which is a little longer
than the measured window, so shares are of the profile, not of the window alone. Total samples 222.2 s.

| stage | cum CPU | share | where |
| --- | --- | --- | --- |
| destination `Write` (one goroutine) | 59.5 s | 26.8% | `writeStrategySingle.Write` |
| of which Kafka `Produce` | 33.9 s | 15.3% | `prepareRecord` 29.4 s, of which `Record.Bytes` (JSON marshal, goccy/go-json) 24.4 s |
| of which Avro decode (schema extraction) | 21.2 s | 9.6% | `destinationWithSchemaExtraction.decode` |
| source encode (Avro) | 24.0 s | 10.8% | `sourceWithEncoding.ReadN` |
| source WAL read and handle | 56.2 s | 25.3% | `Subscription.listen` (one goroutine) |
| schema lookup per record | 10.3 s | 4.6% | `scopedSchemaService.GetSchema` (cache hit path, `pluginSchemaCache` 8.2 s) |
| GC mark workers | 28.7 s | 12.9% | |
| position parse on ack | 10.9 s | 4.9% | `ParseAckPosition` |

- franz-go produce itself is small: what is left of `Produce` after `prepareRecord` is about 4.5 s (2%). Compression,
  acks and batch settings are not where the time goes; the destination already ships `sdk.batch.size=1000`,
  `delay=100ms`, `acks=all`, snappy, one batched request per Write.
- The JSON encoding suspicion in earlier notes is right in kind: encoding the record to the Kafka value is the single
  largest destination cost (24.4 s) and it runs on the one goroutine that writes. The destination also decodes the
  Avro the source just encoded (21.2 s): the engine round-trips every record through Avro to hand a built-in
  destination structured data.
- The destination goroutine is busy for 59.5 s of an 82.8 s profile; the source `listen` goroutine for 56.2 s.
  **Both serial stages are close to saturated, so speeding up only one is not expected to move the rate much.**
- Block profile: 99% of blocked time is idle `select`/channel waits (worker loops waiting for work), not contention.
  Mutex profile: 3.98 s total, of which 3.31 s (83%) is the Postgres connector's `CDCHandler.flush` mutex,
  about 4.8% of the 82.8 s profile.
  Neither is a lead.

## 3. Experiment: encode the batch on 4 goroutines (negative result)

`conduit-connector-kafka` branch `perf/parallel-prepare-record` (`aa99dc6`): `prepareBatch` prepares batches of 64+
records on up to 4 goroutines; produce order is unchanged. In-process, `BenchmarkPrepareBatch` (1000 records)
507 us serial to 245 us. Full connector suite, with a real broker, passes.

On AWS, control (kafka connector v0.18.1, `...ab-control-kafka-v0.18.1`) vs patched
(`...ab-patched-kafka-parallel-prepare`, harness refs `bench/kafka-control`, `bench/kafka-parallel-prepare`), 3 rounds each:

| run | `conduit-kafka` | `connect-kafka` | ratio (per round) | Connect A/A median / max |
| --- | --- | --- | --- | --- |
| control | 150,790 | 159,048 | 0.945 (0.945, 0.943, 0.952) | 0.96% / 1.63% |
| patched | 141,187 | 152,010 | 0.928 (0.928, 0.909, 0.930) | 1.36% / 2.05% |

The patched instance ran slower for every arm, Connect included (152,010 vs 159,048, -4.4%), so absolute rates do
not compare across the two instances; the ratio is the comparison. It is **not better**: 0.928 vs 0.945, and Conduit
fell 6.4% against Connect's 4.4%. The difference (1.7 points) is inside the Connect A/A max (2.05%), so this
does not show the change is harmful either. What it does show is that it is not a win on this box, consistent with
section 2: with the source goroutine also near saturation, taking encode off the destination goroutine does not lift the
pipeline. **No PR is opened for it** and the branch is not proposed for merge. It is kept because the two run directories
cite it.

## What would move the number (not done)

All of these are data-path (Tier 1) and live outside what a small PR here can prove:

1. Stop the Avro round trip between a built-in source and a built-in destination: roughly 10.8% (encode) + 9.6%
   (decode) + part of the 4.6% schema lookup + the GC they feed. It needs a design doc, since invariant 6
   (no silent schema mangling) is what the round trip protects.
2. Source side: the single `listen` goroutine (25%) and the ack path's position parse (4.9%,
   `docs/design-documents/20261130-cdc-position-encoding-and-the-ack-path.md`).
3. Both 1 and 2 have to move: a faster destination alone did not (section 3).

## Reproduce

The `connect-kafka-aa` arm needs #3602.

```bash
export TF_VAR_instance_type=c6i.8xlarge CONDUIT_ENGINE=v2 LOADER_RATE=175000 LOADER_WRITERS=8
CONDUIT_REF=<sha> RUN_LABEL=kafka-aa-floor ./run-aws.sh 5 loader-ceiling conduit-kafka conduit-kafka-aa connect-kafka connect-kafka-aa
PROFILE=1 PROFILE_EXTRA_ARGS="--dev.blockprofile /prof/block.pprof --dev.mutexprofile /prof/mutex.pprof" ./run-aws.sh 1 conduit-kafka
```
