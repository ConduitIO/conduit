# The single-goroutine ack ceiling, and what to do about it

Risk tier: **1** (ack path, position handling). Engine measured: **arch-v2**
(`--preview.pipeline-arch-v2`); the classic engine is still the shipping default
and is unmeasured here.

## Summary

On arch-v2, a Postgres CDC pipeline cannot exceed roughly **115,000–119,000
records/s at any core count**, because the connector SDK delivers acks on one
goroutine (`conduit-connector-sdk@v0.18.1/source.go:380`, `runAck`) that spends
**8.0–8.9 µs of CPU per record**. Of that, 74% is `encoding/json.Unmarshal` of a
position the source serialized moments earlier and a further 20% is hex LSN
parsing through `fmt.Sscanf` — **94% is position decoding**. One goroutine
cannot exceed one core, so this is a ceiling, not a tuning parameter.

Debezium's Kafka arm measured **158,017 records/s** on the same box in the same
session — above that ceiling.

This document proposes, in order:

1. **Raise the default destination batch size.** Measured **+52% on the file arm
   and +25% on the Kafka arm** with no code change. Tier 2, no format change.
   It is also what drives `runAck` to 96% occupancy, so it is a prerequisite for
   measuring anything else.
2. **Cut the SDK schema middleware's per-record cost.** 11% of CPU and 10.3% of
   allocation, with no schema-bearing goroutine near a core limit. Tier 2.
3. **Delete the ack-position memo.** It has a 0% hit rate at saturation and
   costs 3.0% of CPU and **4.77% of all allocation** — the single largest
   allocator on the ack path — to return nothing.
4. Re-measure, then decide on a compact position encoding.

An earlier revision of this document proposed repairing the memo (making its
entry type-safe, and deriving its bound from the engine's threshold) and then
changing the position encoding. All three were withdrawn after review; see
_Alternatives_ for each, and _Review provenance_ for what changed and why.

## Context and problem

### What was measured

Thirteen arms on a c6i.8xlarge (32 vCPU), `CONDUIT_ENGINE=v2`, offered load
175,000 rows/s, 3 rounds, interleaved, A/A controls, measured loader ceiling
538,152 rows/s. Committed under `benchi/v021-cdc-parity/results-aws/`:

| directory | what |
| --- | --- |
| `20261129T235039-remeasure-defaults-box1`, `...-box2` | baseline, both boxes |
| `20261130T030104-remeasure-avro-off` | `logrepl.withAvroSchema=false`, Conduit arms only |
| `20261130T030331-profile-defaults-saturated` | CPU + heap pprof, 4 Conduit arms |
| `20261130T032422-ackmemo-batch256`, `...T033240-ackmemo-batch8192` | CPU pprof at `sdk.batch.size` 256 and 8192 |
| `20261130T043920-blockprof-defaults-saturated` | block profile at rate 1 |

Every arm was saturated with a growing backlog, so each delivered rate is that
arm's capacity, and every arm was admissible under the ceiling rule
(`benchi/v021-cdc-parity/README.md`). Per-round A/A deltas ranged 0.05%–1.16%.
Box-to-box agreement on a duplicated baseline was within 0.75% on every Conduit
arm (`connect-s3` differed 3.5%).

Baseline, box 1 medians with box 2 in parentheses:

| arm | Conduit | Kafka Connect / Debezium | ratio |
| --- | --- | --- | --- |
| file | 73,137 (72,790) | 80,946 | 0.904 (0.900) |
| postgres | 16,237 (16,179) | 17,249 | 0.939 (0.911) |
| s3 | 43,960 (43,964) | 36,182 | 1.215 (1.254) |
| kafka | 91,954 (92,638) | 158,017 | **0.577 (0.578)** |

### Where the CPU goes

Cumulative CPU share, identical across all four Conduit arms — they share a
source and differ only in destination, so the cost is in the shared part:

| | `conduit` | `conduit-pg` | `conduit-s3` | `conduit-kafka` |
| --- | --- | --- | --- | --- |
| `Source.Ack` | 28.3% | 26.8% | 24.2% | 26.7% |
| ↳ `position.ParseSDKPosition` | 21.6% | 20.7% | 18.5% | 20.1% |
| `destinationWithSchemaExtraction.Write` | 18.8% | 19.9% | 24.7% | 18.9% |
| `schema.Get` | 11.5% | 12.0% | 9.9% | 11.1% |
| `runtime.mallocgc` | 14.5% | 16.6% | 14.3% | 14.8% |
| `funnel.Worker.Do` + `runAckNacker` | 0.78% | 0.78% | 0.78% | 0.73% |

The arch-v2 funnel is under 1%. The engine is not the problem.

### Why that is a ceiling

**`runAck` is one goroutine, and this is provable rather than asserted.**
Summing its CPU and its block delay against wall clock accounts for a single
goroutine's entire existence (blockprof run, Kafka arm):

| stage | CPU/wall | block/wall | sum | goroutines |
| --- | --- | --- | --- | --- |
| `sourcePluginAdapter.runAck` | 77.9% | 21.2% | **99.1%** | 1 |
| `Subscription.listen` | 68.2% | 30.5% | 98.7% | 1 |
| `sourcePluginAdapter.runRead` | 30.3% | 69.2% | 99.5% | 1 |
| `destinationPluginAdapter.Run` | 54.3% | 143.1% | 197.4% | **2** |

The ceiling is `rate ÷ occupancy`, both directly measured. Across a **3.4×
throughput range** produced by varying `sdk.batch.size`:

| `sdk.batch.size` | arm | rate/s | `runAck` occupancy | implied ceiling | µs/rec |
| --- | --- | --- | --- | --- | --- |
| 256 | kafka | 85,118 | 72.8% | 116,867 | 8.9 |
| default | kafka | 91,736 | 77.6% | 118,268 | 8.6 |
| 8192 | kafka | **114,479** | **96.4%** | 118,713 | 8.8 |
| 256 | file | 33,627 | 27.4% | 122,758 | 8.0 |
| default | file | 72,649 | 61.3% | 118,535 | 8.6 |
| 8192 | file | **110,513** | **95.7%** | 115,473 | 8.7 |

The per-record cost is **throughput-invariant** across that range, which is the
assumption "ceiling at any core count" requires. At `sdk.batch.size=8192` the
ack goroutine is pinned at 96% of one core and delivery stops within 3% of the
ceiling derived independently at defaults. Quote the ceiling as a range;
profiling overhead is 0.24% (profiled Kafka arm 91,736/s vs unprofiled median
91,954/s), and the block profile cost 0.8%.

**At shipped defaults only the Kafka arm is near the ceiling.** Occupancy at
defaults: pg 21.6%, s3 55.2%, file 61.3%, kafka 77.6%.

**What the block profile does and does not show.** It was taken at rate 1, which
records every parked goroutine: total recorded delay is 2,866s over 80.8s of
wall, **35× wall**, almost entirely supervisors parked for the run
(`runtime.selectgo` 71.9% flat, badger compaction 11.2%). Any "share of total"
computed against that denominator is meaningless and an earlier revision of this
document used one. The usable results are per-goroutine occupancy (above) and
two negatives:

- **Zero lock contention anywhere.** The block profile contains no
  `mutex`, `semacquire`, `RWMutex`, `ackMu`, `SchemaRegistry` or `connutils`
  frames at all.
- **`runAck` runs 3.7× longer than it waits, and what it waits on is upstream
  arrival** — 99.56% of its block delay is `inMemoryStreamServer.Recv`, a
  channel receive from its peer, not a lock and not a downstream hand-off.

The `enqueueFlush` blocking (96.6% of wall, entirely in a select whose only send
is `t.flushCh <- pending`, channel capacity `maxInFlightFlushes = 2`,
`funnel/destination_batch.go:46`) is back-pressure from the flusher. The
profile cannot distinguish "destination starved by its source" from "flush
channel full", so this document claims neither.

### The memo returns nothing

`conduit-connector-postgres@v0.22.0/source/logrepl/ackpos.go` (#473) exists to
avoid this parse. **Its hit rate is 0% at saturation, deductively:**

```text
ackPositionCacheEntries              = 4096    source/logrepl/ackpos.go:74
DefaultPersisterBundleCountThreshold = 10000   conduit pkg/connector/persister.go:32
```

`pkg/connector/source.go:659` registers the persist call with `len(p)`, so the
threshold bounds **positions, not calls**, and acks reach the plugin only once
that state write flushes. Eviction is oldest-first (`evictLocked`,
`ackpos.go:146`) and acks arrive in emission order, so every steady-state ack
targets an entry evicted ~5,900 emissions earlier. The profiles corroborate to
their ~2% resolution: `take`'s children are `mapaccess2` and the mutex with no
`runtime.mapdelete` (and `mapdelete` does appear elsewhere, 69.9% from
`evictLocked`), and flat `alloc_objects` for `ToSDKPosition` and
`ParseSDKPosition` are call-equivalent at 160 B each.

**This is rate-dependent, not unconditional.** `DefaultPersisterDelayThreshold`
is one second, so below roughly 4,100 records/s the window falls under 4096 and
the memo hits — approaching 100% at 1,000 records/s. The hit path therefore runs
in production today, in every low-throughput deployment, with no assertion on it
anywhere.

Cost of a memo that returns nothing: `put` 2.23% + `take` 0.74% = **3.0% of
CPU**, and `put` allocates **4,987.92 MB, 4.77% of all bytes** — more than
`ToSDKPosition` itself (1,108 MB flat), making it the largest single allocator
on the ack path.

The emit side is also expensive: `ToSDKPosition` marshals **553 bytes of JSON
per record** to carry three scalars, 23.1% of `Subscription.listen`'s CPU.

## Invariants, and what no change here may do

- **The plugin ack is a release signal, not a durability signal.** The engine
  defers it until the persister confirms the state write
  (`pkg/connector/source.go:606-660`), so the position is already durable when
  `Source.Ack` reaches the connector. A dropped or delayed plugin ack costs
  upstream WAL retention, never a record.
- **`CDCIterator.Ack` is a fail-closed validation site.** It rejects
  `pos.Type != position.TypeCDC` (`cdc.go:833`) and `lsn == 0` (`cdc.go:843`).
  `CombinedIterator.Ack` dispatches on `c.active()` (`combined.go:281-283`) —
  the current iterator, **never** the position's type — so that type check is
  the only thing catching a snapshot position after the CDC handoff. **No change
  may reduce the set of positions those checks run on.**
- **The monotonic quantity is `ChangeKey{TxCommitLSN, Seq}`, not `LastLSN`.**
  With interleaved transactions a change emitted earlier can carry a higher LSN
  (`handler.go:1526-1545`), and
  `TestInterleavedTx_AckOfHigherLSNDoesNotKillSubscription`
  (`interleaved_tx_test.go:193`) exists because acking in LSN order drove
  `walFlushed > walWritten` and killed the subscription.
- **`samePosition` reads `SchemaHistory`** (`handler.go:1592`, `:1595` —
  `len()` and `reflect.DeepEqual`). It is the fifth field the ack path reads and
  the only reference-typed one. It is load-bearing: the marker's position
  carries the change key one below the deciding change, so an ack's key cannot
  distinguish the marker's own ack from its predecessor's, and the history
  content comparison is the only thing that can (#338, `handler.go:1550-1559`).
  Losing it is a silent stall holding the replication slot. **Any work on this
  path must keep that comparison intact.**
- **Ack ordering is guaranteed on arch-v2 and must not be relied on for
  correctness.** Enforced at `funnel/destination_batch.go:355` (a marked guard),
  `funnel/worker.go:1945`, `pkg/connector/source.go:645`. Nothing in the SDK or
  `conduit-connector-protocol` documents it, so a connector depending on it
  depends on an engine implementation detail across a repository boundary. A
  _performance_ dependency is acceptable; a _correctness_ dependency is not.

## Constraints

- `conduit-connector-protocol` must not change. `SourceRunRequest.AckPositions`
  is already `[]opencdc.Position` in every released version.
- `conduit-connector-postgres` must not import `conduit`. Verified: the
  connector has **zero** dependency on the engine module, and the engine imports
  the connector (`pkg/plugin/connector/builtin/registry.go:27`). The dependency
  is one-directional and must stay so.
- The classic engine acks one position per call
  (`pkg/lifecycle/stream/source_acker.go:114`) and is the shipping default.
  Any claim about default performance must name the engine it was measured on.
- Position encoding is a serialized format: a change needs a versioned migration
  path and an upgrade test. The format's existing contract
  (`source/position/position.go:60-75`) is additive-only with unknown-key
  tolerance, and an older reader must keep working.
- Postgres premises must be verified against a real server and cited.
  **Outstanding:** the claim that a plugin ack's only upstream consequence is
  `confirmed_flush_lsn` is taken from code and comments and has not been run
  against a server. It gates nothing below, but it must be cited before any
  published claim leans on it.

## Alternatives considered

### A. Raise `ackPositionCacheEntries` (rejected)

The obvious one-line fix, and the first thing proposed. Wrong twice over.

**Its safety argument is inverted.** "A memo miss is always correct, so raising
the bound cannot violate an invariant" — raising the bound does not create
misses, it creates **hits**, and the hit path is the only correctness-bearing
path the memo has: it hands `Ack` a `position.Position` never parsed from the
bytes being acked, with `SchemaHistory` nil'd. `ackpos.go:112-116` records that
`TestAckPositions_MemoMatchesParse` already found one latent divergence this way.

**The size cannot be derived from inside the connector, and the obvious value is
wrong anyway.** The emit-to-ack distance is the funnel's in-flight credit
(`(maxInFlightFlushes+2) × effectiveBatchSize` = 12,000 at defaults,
`funnel/destination_batch.go:37,46`) **plus** the persister's pending count
(≤10,000) ≈ up to **22,000**, scaling with `sdk.batch.size`. A bound derived
from `DefaultPersisterBundleCountThreshold` alone would be 10,000 — still 0% at
defaults. It would ship, change nothing measurable, and look fixed.

### B. Replace the map with a FIFO ring (rejected, measured)

Benchmarked (`scratchpad/ackbench`, darwin/arm64, go1.25.5, 350-byte position,
one `put` + one `take` per record; relative figures only — the real box parses a
553-byte position at 6.3 µs):

| design | 1 goroutine | 2 goroutines | B/op |
| --- | --- | --- | --- |
| current map + order | 178 ns | 254 ns | 410 |
| ring + map fallback | 129 ns | 217 ns | 352 |
| ring only | 25 ns | 128 ns | 0 |
| `json.Unmarshal` — what a miss costs | **2206 ns** | | 512 |

- **The mutex is not the cost**: 10.7 ns uncontended, 45 ns cross-core, and the
  block profile shows zero contention frames for it.
- **A head-compare ring strands permanently**: measured, after one position is
  emitted and never acked its hit rate is **0.00002%** for the rest of the run,
  against the map's 100%. Positions are emitted and never acked on real paths —
  `pkg/connector/source.go:874-900` drops a whole ack call on teardown, on
  `io.EOF` and on retry exhaustion.
- It would also make ack ordering a correctness dependency.

### C. Make the memo entry type-safe (withdrawn)

Store the scalars `Ack` reads instead of a whole `position.Position`, so a
reference-typed field added to `Position` later cannot alias handler state
(`SchemaHistory` is mutated on the subscription goroutine at `handler.go:1284`,
`:1326`, `:1438`).

The hazard is real — `TestAckPositions_PropertyMemoMatchesParse` compares with
`cmp.Diff`, which compares _contents_, so an aliased field added later would
pass while racing. But the guard proposed to prevent it does not work: once the
entry holds only scalars it has no reference-typed fields **by construction**,
so "assert no reference-typed fields" is a tautology that passes forever — a
`// guard:` whose removal no test can notice, which is what the October
postmortem forbids. And `reflect` sees types, not reachability: it cannot tell
whether a field added to `position.Position` now reaches a different struct
nobody edited.

Withdrawn because alternative E removes the entry entirely. If the memo is ever
kept, the workable guard is a **field-set canary** — enumerate
`reflect.VisibleFields(reflect.TypeOf(position.Position{}))` against a committed
`{name, type}` list so a new field fails with "re-review `ackpos.go`". That
works precisely because it forces a human to look instead of inferring
reachability.

### D. Add `AckN` to the SDK (deferred)

`runAck` receives `batch.AckPositions` as one protocol message and fans it out.
An optional `AckN(ctx, []opencdc.Position) (int, error)` would take one lock and
one standby update per batch. No protocol change; the `Source` interface is
sealed via `mustEmbedUnimplementedSource()` so a default lands for free, and
every source middleware embeds the interface and forwards automatically.

Deferred on measurement: decomposing `runAck`'s 62.72s gives ~1.7s of genuinely
per-call work, so `AckN` alone moves 118k to ~121k. It becomes worth doing once
the per-position residue is small.

Two things it must not do. **Never parse only the last position** — that
conflates emission order with LSN order and silently removes the `TypeCDC` and
`lsn == 0` checks for every other position in the batch; with
`CombinedIterator.Ack` dispatching on `c.active()`, a `[snapshot, snapshot, CDC]`
batch after a handoff would advance the slot instead of failing loudly. And it
must return `ErrUnimplemented` **only before any side effect**, because
`runAck` tolerates that error per position today (`source.go:392-394`) and a
partially-acked batch cannot be retried position-by-position without
double-acking.

### E. Delete the memo (chosen, item 3)

Recovers 3.0% of CPU and 4.77% of all allocation today, with no new code and no
new hit path to get right. It is strictly better than repairing it: the bound
cannot be derived from inside the connector (A), the hit path's guard cannot be
made mechanical while the entry is a struct of scalars (C), and a compact
encoding would make the memo pointless anyway.

The cost: below ~4,100 records/s the memo currently hits, so deleting it adds
~2.2 µs/record there. At those rates the ack goroutine is at 21.6% occupancy
(the pg arm's measured figure), so the headroom exists.

Also fix, while deleting: `ackpos.go:69-73`'s comment ("sized well above any
batch size") is the defect in prose — it reasons about batch size when the
governing quantity is the persister threshold plus the funnel's in-flight
credit. Whatever replaces it must not invite the next person to pick a number.

### F. Compact versioned position encoding (not authorized)

The durable fix: make the position cheap to write and parse, removing the 6.3 µs
parse, the 553-byte marshal and the `fmt.Sscanf` LSN handling. It is the only
option that moves both `runAck` and `Subscription.listen`.

**Not authorized now**, for two reasons. It is a serialized-format change whose
worst failure mode — a position written by N+1 that N cannot read — is caught by
the upgrade/downgrade gate, which the _Process maturity_ table marks "by Phase
2", i.e. not live. And its value should be measured against the residual gap
after items 1–3, not against today's baseline.

What its ADR must settle, in Go terms:

- **The encoding must be self-describing.** `position.go:60-75` requires
  additive-only fields and unknown-key tolerance. A packed fixed-layout form
  (`encoding/binary`, a positional cast) cannot satisfy that and breaks the
  downgrade rule. Tag-length-value or varint-keyed, with unknown tags skipped by
  length. Reject `encoding/gob` (reflection, Go-only, in a project whose thesis
  is any-language plugins).
- **LSN formatting is byte-sensitive.** `pglogrepl.LSN.String()` is
  `fmt.Sprintf("%X/%X", …)` — **uppercase**; `strconv.FormatUint(x, 16)` is
  lowercase. `samePosition` compares `LastLSN` as a **string**
  (`handler.go:1589`), so a hand-rolled formatter that gets case wrong changes
  every serialized position and silently breaks drift-marker arming across a
  mixed-build boundary. Property-test the **formatter** over the full `uint64`
  space, not only the parser.
- **There is no version handshake and the ADR must not assume one.** The
  connector's position is written by this build and read, after a restart, by
  whatever build is installed — possibly older. There is no peer and the
  protocol is frozen. The honest mechanisms are: ship the reader one or two
  minors before the writer, and gate the writer on connector config defaulting
  to the old form. **Never** choose the write format from the resumed position's
  version — that says what wrote it, not what will read the next one.
- **`opencdc.Position` is `[]byte`**, so the reader must dispatch on a first
  byte that can never be `{` (0x7B), and that dispatch must be fuzzed. And the
  bytes handed to `impl.Ack` on the builtin path are the source's own slice with
  no copy, so a fast reader must not build strings with `unsafe.String` over
  them — those strings get stored in the memo, in `basePosition` and in
  `driftMarkerPos`, and compared.
- **Five golden files, not one**: `source/logrepl/testdata/{v0.14.2-cdc.json,
  v0.14.2-snapshot.json, v0.14.x-hotfix-cdc.json, dbz3-v1-cdc.json,
  v0.17.3-cdc.json}`.
- `source/position` is an **exported package** of a published module, so
  changing `Position`'s shape is a public API change needing a versioning plan.

## Decision

| order | work | tier | repo | evidence |
| --- | --- | --- | --- | --- |
| 0 | fix the s3 ground-truth counter; qualified batch-size rerun | 3 / 2 | `conduit` | see below |
| 1 | raise the default destination batch size | 2 | `conduit` | +52% file, +25% kafka, measured |
| 2 | cut the schema middleware's per-record cost | 2 | `sdk`, `conduit` | 11% CPU, 10.3% allocation |
| 3 | delete the ack-position memo | 1 | `postgres` | 3.0% CPU, 4.77% allocation, 0% hit at saturation |
| 4 | re-measure; decide on F | — | — | — |

**Item 0 first, because one of the instruments is unsound.** The s3 arm's ground
truth is `aws s3 cp --recursive … 2>/dev/null || true` followed by a line count
(`bench.yml:477`, `:608`). The `|| true` discards the copy's exit status, so a
partial download reports as ground truth with no signal. It did not fire in
these runs — the s3 counts are consistent to 0.2% across rounds, scale correctly
with the Avro change, and the bucket is reset per round — but the instrument can
produce a plausible wrong number and must be fixed before any s3 figure is
published. Capture the exit status and cross-check against
`aws s3 ls --recursive --summarize`.

The batch-size result is one round with no A/A arm, and `CONDUIT_BATCH_SIZE`
sets `sdk.batch.delay=100ms` as well as the size (`scripts/generate.sh:6`), so
defaults-vs-8192 is confounded by the delay and only 256-vs-8192 is a clean size
comparison. The effect is 20–180× the A/A floor, so it is not noise, but it
needs a 3-round qualified rerun with A/A and loader-ceiling arms, plus a latency
statement — a 100 ms delay is a trade, and
`20261129-funnel-flush-on-idle-and-the-ack-floor.md` is where that belongs.

## What the three-item program is worth, and what it is not

After item 3 the ack goroutine still parses: removing the memo leaves the parse,
it does not remove it. Item F is what removes it, and then the next
provably-single-goroutine wall is `Subscription.listen` at **~172,000/s** —
derived by subtracting the 23.1% of `listen` that is `ToSDKPosition` (7.56 µs →
5.81 µs/record).

An earlier revision put this at 165,000/s, derived from
`destinationPluginAdapter.Run`. That stage is **two** goroutines at 197.4% of
wall, so `1/6.05 µs` was not a single-core ceiling and the figure had no
mechanism behind it.

**~172,000/s is about 9% above Debezium's measured 158,017.** That is the whole
of the 5–10% target, reached only after a serialized-format change, on the
preview engine. It is a model, not a measurement, and it assumes the other
stages are unchanged — conservative in one respect, since position handling is
17.2% of all allocation and removing it cuts GC work for every goroutine, but
the post-fix system has a different GC regime than the one being extrapolated
from.

Three of four destination families already beat or match Kafka Connect:
s3 at 1.215–1.471, file at 0.904 today and **1.365 at `sdk.batch.size=8192`**,
pg at 0.939. Kafka is the lone holdout, and the honest statement is that reaching
5–10% better **on the Kafka arm** needs more than this document contains.

One lead this document does not pursue: `franz-go`'s `kbin.AppendVarintBytes` is
**16.37% of all allocation**, the largest single allocator in the process, on the
arm with the worst ratio. That deserves its own look before concluding the Kafka
gap is entirely the ack path.

## Failure modes

| failure | consequence | mitigation |
| --- | --- | --- |
| memo deleted, low-throughput deployment regresses | ~2.2 µs/record added below ~4,100 rec/s | ack goroutine is at 21.6% occupancy there; benchi run at a low offered rate before merge |
| batch-size default raised, latency regresses | a partial batch waits out `sdk.batch.delay` | the flush-on-idle design doc's territory; publish a latency figure from an unsaturated run, not a saturated one |
| batch-size default raised, memory grows | buffered-but-unacked is `(maxInFlightFlushes+2) × effectiveBatchSize` | measure `inuse_space`; today the whole process is 25.9 MB, so there is room, but the bound scales linearly |
| schema middleware cached per process instead of per runtime | a schema leaks across runtimes — invariant 6 | cache the per-runtime `connutils.SchemaService`, never the process-wide router (#3088) |
| s3 counter silently undercounts | an s3 ratio published as measurement when it is a floor | item 0 |

## Acceptance criteria

- **Item 0 before anything else.** The s3 counter fix, and the batch-size rerun
  at 3 rounds with A/A and loader-ceiling arms.
- **Item 3**: a test that the memo's deletion changes no ack behaviour — the
  `sub.Ack` call sequence must be identical with and without it, as a `rapid`
  property over arbitrary emit/ack interleavings including out-of-order and
  repeated acks. The `TypeCDC` and `lsn == 0` checks at `cdc.go:833`, `:843`
  must be marked `// guard:` and killed by the `conduit-connector-postgres`
  guardmut gate, because they are what alternative D's permanent rejection turns
  on and nothing mechanically protects them today.
- Chaos coverage lives in **`test/externalstate`** in
  `conduit-connector-postgres` with its own workflow, not `tests/chaos` in this
  repo. Name the suite that will actually run.
- Before/after benchi `v021-cdc-parity` on **arch-v2, stated as such**, with the
  loader-ceiling arm present and the A/A floor reported, taken at the **proposed
  batch-size default** rather than today's.
- **For item F only**: a microbenchmark of the proposed encoding against
  `json.Unmarshal` on a real 553-byte position. `scratchpad/ackbench` already
  has the baseline. If the encoding is not ≲1 µs/record the ~172,000 target is
  unreachable and the ADR is premature. That gates the expensive item for a
  day's work.

An earlier revision gated everything on building a memo hit/miss metric. That
was misallocated: the hit rate is 0% from two constants and an eviction policy,
a metric would confirm arithmetic, and item 3 deletes the thing it measures.
`ackPositions.len()` already exists (`ackpos.go`, "tests only") and _is_ the
emit-to-ack distance, so one test or one `Debug` line at `Teardown` settles the
question without committing to an observability surface.

## Observability

- Position-encoding version belongs in `environment.txt` alongside the existing
  `conduit_go_env` provenance line, so a published benchmark names the format it
  measured.
- No metric is proposed. If the memo is ever kept rather than deleted, a
  hit/miss/eviction counter becomes the regression guard for its bound.

## Upgrade, rollback and compatibility

Items 0–3 change no serialized bytes and no public contract. Item 1 changes a
default, which is a behaviour change needing a changelog entry and a latency
note. Item 3 is a deletion in one module. All roll back by revert.

Item F needs the full matrix and does not ship without it.

## What this does not establish

- **Nothing here is measured on the classic engine**, which acks one position per
  call and is still the default.
- **Nothing here is measured out of process.** These are `builtin` connectors;
  in standalone mode the position crosses gRPC where record serialization
  dominates and the ack parse's share is smaller.
- **Multi-pipeline contention is unmeasured.** Zero schema-registry lock
  contention appears at one pipeline. The `TABLES=4` arm that would exercise it
  fails every hook; that harness bug is tracked separately.
- **No latency claim.** Every arm in every run here is saturated and
  `scripts/lag.py` refuses a latency figure for all of them.
- **The Avro ratios are cross-session.** The avro-off run carries no Connect
  arms, so 0.980 / 1.471 / 0.645 borrow denominators from the baseline three
  hours earlier. Same box, same connector versions, but not interleaved, which
  is the discipline the ceiling rule exists to enforce. The same-box deltas are
  the sound figures: file +8.85%, kafka +11.09%, s3 +18.74%, and **pg no change
  above its own A/A floor** (+0.82% against a 1.00% floor).
- **`logrepl.withAvroSchema=false` changes what consumers receive.** It is a
  non-equivalence against Debezium, not an optimization, so the Avro numbers
  bound the schema path's cost rather than proposing a default change.
- **~172,000/s is a model**, not a measured post-fix throughput.

## Review provenance

This document was reviewed in three independent passes — architecture, Go, and
performance — against the committed profiles. They withdrew the previous
revision's first two items, reversed its reading of the batch-size runs from
"failed experiment" to central corroboration, and corrected the ceiling figure,
the 94% attribution, the memo's cost, the block-profile normalization, the
165,000 projection, the pg Avro delta, and the position size. The alternatives
above record what was proposed and why each lost, so the rejected ideas are not
re-proposed from the same evidence.

## Related

- `docs/design-documents/20261129-funnel-flush-on-idle-and-the-ack-floor.md`
- `docs/postmortems/20261021-data-loss-and-process-failures.md`
- `benchi/v021-cdc-parity/README.md`
- `conduit-connector-postgres` #473 (the memo), #338 (the drift-marker key)
