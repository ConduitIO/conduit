# Ending the recovery loop of a record that can never be delivered

## Summary

With the default DLQ (`builtin:log`, window 1, threshold 0) and the default `pipelines.error-recovery.max-retries = -1`,
a record that is nacked every time sends the pipeline around the recovery loop without end (#2997). Nothing is acked
or lost (invariants 1 and 3 hold), but the pipeline makes no progress, is never `Degraded`, and tells the operator
nothing in its status. This document recommends bounding the number of consecutive recoveries
per source that fail with no ack progress,
and degrading with a stable code that names the position and the connector. The
recommendation adds a config key and changes what the default does after a long outage, so it is a change of public
contract. **This PR is design-only and carries the reproduction tests.** The maintainer has decided option A, the bound
off by default (`-1`) for two minor versions and then on, K = 10, and the status message and metric first as a separate
PR, and A2 (closed list, today `processor.panic` only) ships before the counter as its own small PR (see
Decisions). Implementation follows in separate PRs.
Tier 1 (record flow, ack/position logic, error-recovery default).

## Context

### What happens today

Observed by running the tests added in #3484 (`TestPoisonRecord_DefaultDLQ_RecoversForever` in
`pkg/lifecycle` and `pkg/lifecycle-poc`): a source that emits one record, a destination plugin that answers it with an
ack error, the DLQ defaults, the default infinite retries, backoff shortened to milliseconds so the loop is visible.

| | Classic (v1, `pkg/lifecycle`) | Arch v2 (`pkg/lifecycle-poc`) |
| --- | --- | --- |
| Status transitions over 8 runs | `Running, Recovering` repeated 8 times | the same |
| Terminal status | none, no end observed | none |
| Source dispenses | one per run, each re-reads the same record | the same |
| Retry count | unbounded (`recoveryAttempts` is checked only when `MaxRetries` is finite) | unbounded |
| Backoff in production | 1s, 2s, 4s ... capped at `max-delay` (10m) | the same |
| Status error text while `Recovering` | empty (`writeStatus(..., StatusRecovering, "")`) | empty |

The operator sees `Recovering`, the cause only in the log of each failed run (`pipeline stopped`), and no counter. The
record is not routed anywhere: the default DLQ with threshold 0 returns the original error non-fatal
(`funnel.DLQ.Nack`, `stream.DLQHandlerNode.Nack`), the run ends with a non-fatal error, and `recoverPipeline` restarts
it. The source position did not advance, so the same record is read again.

Scope, from reading the code (**unverified by test**: only the destination-nack case is run, on both engines; the
processor-nack claims below are code reading, and no service-level test covers either): arch v2 loops on every nack
type (processor error
records and destination ack errors); the classic engine loops on destination-side ack errors only, because a classic
processor nack is returned as `FatalError` (`stream/processor.go`) and degrades. The processor panic design
(`20261202-processor-panic-recovery.md`) deliberately stops the pipeline after a recovered panic on both engines; its
"DLQ accepts nothing" failure mode is this loop, and this document is the answer it points at.

Existing behaviour on the touched path:

- (Unverified, code reading only.) `recoveryAttempts` is shared across restarts and bounded by `MaxRetries`, but each
  attempt is decremented by a
  `time.AfterFunc` after `backoff + max-retries-window`. With `max-delay` 10m and a 5m window a fast early attempt is
  forgotten before the loop reaches its cap, so a finite `max-retries` of N may never be reached by a loop that backs off
  long enough. Not measured here; no test covers it. It matters because it would make that counter the wrong tool.
- A fatal error (`cerrors.IsFatalError`) already skips recovery and degrades on both engines. The DLQ treats its own
  write failure that way for the same reason ("recovering could lead to an endless loop of restarts",
  `funnel.DLQ.Nack`), and `Worker.Nack` does for an empty position.
- When the DLQ accepts nacks (threshold > 0) the record is written and acked; when its window overflows the error is
  fatal. Only threshold 0 (the default) loops.
- Nothing in the loop calls `connector.Source.Ack` for the failing record, so the persisted position does not move.

## Constraints

- A failing record is never acked and never dropped; at-least-once is the floor. Anything that ends the loop must leave
  the position where it is so the record is redelivered after the operator fixes the cause.
- No silent behaviour change on a data path: a pipeline that today survives a destination outage must either keep
  doing so or be told, loudly, why it does not.
- Fail closed: where the engine cannot tell whether a failure is permanent, the safe state is stopped and visible, not
  looping, but stopping a pipeline that would have recovered is a cost and must be bounded and configurable.
- Coded error with the failing config path and a suggested fix; no new transformation or routing DSL.
- Same behaviour on both engines; one shared decision, not two.

## Alternatives

### A. Bound consecutive no-progress recoveries per source (recommended)

The recovery arm keeps, per pipeline and across restarts, a map
`sourceID -> {count, lastPosition, ackedPositions}`. The key is the
source connector ID and nothing else.

- **Progress ack.** An end-to-end ack from S of a position that S has not acked before in this process. "End-to-end"
  means `connector.Source.Ack` was called for the record, which happens only after every destination acked it (or the
  DLQ took it and acked it); a per-destination ack does not count, so in a two-destination pipeline a healthy
  destination cannot reset the counter while the other rejects everything. "Not acked before" is checked against
  `ackedPositions`, the set of positions acked for S in any earlier run of this process (bounded: the last N=1024
  positions, oldest dropped). A dropped position that is replayed again counts as progress, so a replay window longer
  than 1024 positions prevents the degrade entirely; that fails open, nothing is lost (see the failure mode "A source
  that replays several already-acked records"). A replayed record is acked but is not a progress ack. A record the DLQ took
  (routed and
  acked at the source) **is** a progress ack: it was durably handled, and the pipeline moved past it.
- **Where each engine sees it.** Arch v2 has two ack sites: `Worker.Ack` (`funnel/worker.go`), which has
  `originalBatch.positions` in hand, and `Worker.Nack`'s `Source.Ack` for DLQ-taken records (`worker.go:1377`). Classic:
  `SourceAckerNode` (`stream/source_acker.go`), including the acks it issues for records the DLQ took. All of them
  already have the positions at the call; the observer is passed into each run by the recovery arm, seeded with
  the source's `ackedPositions`, and writes back the positions acked during the run. No ack or position logic changes.
- **Cost on the hot path.** Each end-to-end ack does a set lookup and insert on `ackedPositions` (a map keyed by the
  position bytes plus a ring for eviction, under a per-source mutex): O(1) per acked record and up to 1024 retained
  positions per source in memory. Acks are already batched on arch v2. **Tracking is always on, whatever the key's
  value**: only the degrade is gated on K. Release N's warning at count 10, the `Recovering` status count and the
  replay backstop all need the tracker, so it cannot wait for the key to be set. The tracker therefore first lands in
  the release-N PR (the observe-only one, Decision 4), and that PR carries the benchi gate for the per-ack lookup cost.
  The `bench-engine` workflow path-filters `pkg/lifecycle*`, so it runs on that PR, and a regression over its
  threshold blocks it. The later PR that gates the degrade on K adds no per-ack work.
- **Count.** A recovery increments `count` for source S when the run ended because a record from S was nacked (the
  nack error that the DLQ returned non-fatal) **and S had zero progress acks during that run**. Two poison sources, or
  a destination that fails whichever record arrives first, each keep their own entry, and a changing position cannot
  hide the loop.
- **Reset.** Only a progress ack of S resets S's entry. The saved (persisted) position is not consulted: the classic
  persister flushes late (1s or 3 records), and some sources give several records the same position bytes, so a saved
  position can stay put while records are acked, or move without progress. `lastPosition` is for the report only.
- **A source that replays its last acked record on restart** (inclusive resume). That record is acked every run but is
  not a progress ack, so the run is counted and the bound fires. The design does not rely on the SDK's resume
  contract. The opposite misfire, a source whose real progress repeats position bytes it already acked, is counted as no
  progress and can cause an early degrade with a coded error, never a loss. (Not verified against any real connector;
  the implementing PR tests both.)
- **Other causes are not counted and do not reset.** A recovery that ended for any other reason (connection error,
  a failed `Open`, a rebalance) leaves every entry as it is. Resetting on them would let a destination whose connect
  step fails now and then keep a poison loop alive forever.
- **Limit.** When `count` reaches K, the recovery arm returns a fatal coded error and the pipeline goes `Degraded`.
- New code `pipeline.record_recovery_exhausted`: names the connector ID, the last position, K and the last nack error;
  suggestion: fix or remove the record, raise `pipelines.error-recovery.max-same-record-retries`, or configure a DLQ
  that stores records.
- New config key `pipelines.error-recovery.max-same-record-retries`, default `-1` (bound off, today's
  behaviour) in release N and 10 from release N+2 (see Upgrade).
  With the default backoff ten consecutive recoveries cost about 17 minutes (1+2+4+...+512s).
- The error is raised in the shared recovery arm of both services, fed by a small value both engines' nack paths attach
  to the error they already return (source ID, last nacked position, and the progress-ack signal of the
  run). No change to ack or position handling.

Why it wins: it ends exactly the loop in the issue (a source whose records are nacked and never acked) without
dropping or acking anything and without a new routing path. It is a bounded, visible stop with a coded cause,
consistent with how the panic design and the DLQ already degrade. It cannot tell a poison record from a destination
that rejects everything (see Failure modes); that cost is accepted and made explicit.

### A2. A closed list of engine codes degrades immediately (complement)

With threshold 0 a listed code should not wait K attempts: the nack path returns it as `FatalError`, which already
degrades on both engines. This is alternative D restricted to a **closed list, today exactly one code,
`processor.panic`**. It is not "every engine-owned code": `processor.avro_encode.registry_unavailable`
(`pkg/plugin/processor/builtin/impl/avro/internal/codes.go`, gRPC `Unavailable`) is engine-owned and transient, and a
schema-registry blip must keep recovering as it does today.

- `processor.panic` (#3474, #3478): justified as policy inherited from #3478, not as determinism. After a panic the
  processor's state is unknown, so the engine fails closed and stops (`panicguard` says a panic is a bug in the
  processor, not a bad record). A panic on an external response is not deterministic, and the policy still applies.
- `schema.avro.limit_exceeded` (#2931) is **future work, not on the list**. Every site that produces the code gets it
  from the same `ClassifyDecodeError` text match (markers `Config.MaxSliceAllocSize`, `Config.MaxMapAllocSize`),
  including the destination path (`connector/destination.go:336`) where it is guessed from a plugin's ack text.
  Nothing marks where an error came from, so a rule "fatal only when engine-raised" cannot be built. Until then a
  `limit_exceeded` nack behaves as it does today (non-fatal, recovers) and the counter bound (A) covers it once that
  is on.

  Sketch of what would let it join: a typed wrapper, say `conduiterr.EngineRaised`, that the engine's own decode sites
  (`decode.go:150`, `middleware.go:79`) put around the classified error and that the destination-ack path does not. The
  nack path would test `errors.As` for the wrapper plus the code in the list, never the message. Then the determinism
  argument holds for those sites (the same bytes under the same schema and cap always fail), and the plugin-text
  classification stays non-fatal. That is its own change and needs its own review.

Adding a code to the list needs a written determinism argument in the PR: for the same record and the same configuration
the error recurs on every attempt, independent of the state of any external system (or, like `processor.panic`, an
explicit fail-closed policy decision recorded in an ADR or design doc), and the nack path can tell that the engine
raised it. A code with gRPC status `Unavailable`, `DeadlineExceeded` or `Aborted`, or any code whose cause is a remote
system, does not qualify on determinism. The list is a Go slice in one file (next to the nack path) with this rule in
its comment.

Required test (guarded): `schema.avro` `registry_unavailable`, and a synthetic coded error with status `Unavailable`,
nacked with the default DLQ, stay non-fatal on both engines (the run recovers), and so does
`schema.avro.limit_exceeded` from any site. `processor.panic` becomes fatal. The guard marks the list lookup, and the
test must fail if the list is replaced by "any engine code".

Ownership: #3478 makes a recovered panic degrade on classic (record nacked, node returns `FatalError`) and on arch v2
at the next batch (the task returns the coded error as `FatalError`). That is the degrade for panics, and #3478 owns
it. On arch v2 with the default DLQ the panicked batch is nacked first, and `Worker.Nack` returns the non-fatal DLQ
error, so the error that ends the run may be the non-fatal one and enter this loop before the next batch. This design
owns closing that gap: the list rule lives in `funnel.DLQ.Nack` and `stream.DLQHandlerNode.Nack`, not in the panic
helper. Unverified (code reading only): whether the non-fatal error wins on arch v2. The implementing PR must add a
service-level test with the default DLQ and a panicking processor, and #3478's tests should be checked for one.

### B. A finite default `max-retries`

Change `pipelines.error-recovery.max-retries` from -1 to a number. Smallest diff. Lost: it bounds every recovery
cause, not just the loop in the issue. A source that loses its database for an hour, a rebalance, a rolling destination
restart would all start degrading, and the pipeline goes `Degraded` where the operator now relies on it coming back
by itself. Also weak on its own terms, because of the window decay described above. It is a global default change with
the widest blast radius for the narrowest problem.

### C. Change the default DLQ so poison records are routed

Default to threshold > 0 so the record is written to the DLQ and acked. Lost: the default DLQ is `builtin:log` without
`payload: true`, which keeps the position and the error but not the record (`DLQ.LogsWithoutPayload`). Acking after
that write is silent loss of the record's content, exactly what "documented limitation" rules out. Making the default
store the payload means logging customer data by default, an exposure. A different default DLQ connector needs
storage the user has not configured. It is the better end state only with a storing default, which is its own design.

### D. Classify deterministic errors as fatal on the nack path

Treat coded errors such as `schema.avro.limit_exceeded` (or gRPC `InvalidArgument`/`ResourceExhausted`) as fatal.
Lost as the fix: third-party connectors return untyped strings in the ack error (the protocol carries a string), so the
engine cannot classify most real poison records, and a wrong classification degrades a pipeline over a transient
failure with no way back. It is adopted only for the closed list (A2); no change to the connector protocol.

## Decision

Decided (maintainer): A, with A2 as a complement. Failure modes below are the reason for A's shape.

## Failure modes

- **A destination outage looks exactly like a poison record.** In the Go connector SDK, `conduit-connector-sdk` v0.18.1
  (the version in `go.mod`), `destination.go`, `writeStrategySingle.Write`: when the connector's `Write` returns an
  error, every record from the first unwritten one onward is answered with that error (`w.ackFn(batch[n:], err,
  w.stream)`), and the engine sees per-record rejections. A destination that drops its connection after `Open`, a
  read-only destination, an exhausted quota, or revoked permissions therefore all produce the same signal as a poison
  record: nacks, zero acks, same source. "No ack progress" is true in both cases and the engine cannot tell them apart
  from the ack alone (the protocol carries an error string). Connection errors must not be assumed to reset or skip the
  counter; for most connectors they arrive as nacks. (Read from the SDK source at that version, not run.)
- **What the operator sees when an outage degrades a pipeline.** After K recoveries (about 17 minutes at default
  backoff) the pipeline is `Degraded` with `pipeline.record_recovery_exhausted`: connector ID, last position, K and the
  last nack error, which for an outage is the destination's own error text (connection refused, read-only, quota). The
  position is unchanged and nothing was acked, so nothing is lost. **Recovery:** fix the destination, then start the
  pipeline again (it resumes at the saved position with a fresh budget of K). To ride out outages longer than the
  budget, raise `max-same-record-retries` or set it to `-1`; the error's suggestion says both. Compared with today
  this turns "recovers by itself after any outage" into "needs an operator after an outage longer than the budget",
  which is the real cost of A and the reason for the staged default below.
- **Crash or `kill -9` between recoveries.** The map lives in memory with the run state, like `recoveryAttempts`, so the
  bound is per process lifetime. A `Degraded` pipeline stays `Degraded` across a process restart; one that was
  `Recovering` gets a fresh K. No data effect: positions are unchanged. Persisting the counter would add a state
  format; not proposed.
- **Interleaved sources.** Each source has its own entry. A healthy source acking does not reset a poison source's
  entry.
- **A source that replays several already-acked records.** Examples: it resumes from an earlier checkpoint than its
  last ack, or commits offsets asynchronously. Each replayed record is acked but none is a progress ack (all positions
  are in `ackedPositions`), so the run is counted and the bound fires. If such a source also emits genuinely new
  records, those are progress acks and reset it, as they should. If its replay window outruns `ackedPositions`
  (more than 1024 positions), replays count as progress, the bound does not fire, and the loop continues as it does
  today: fails open, nothing is lost, and the `Recovering` status message and metric are the backstop.
- **Unstable positions.** A position that embeds a read time, or a push source, cannot defeat the bound: the position
  is neither the key nor the reset rule.
- **Intermittent failures of other causes.** Not counted and not resetting, so they cannot keep a poison loop alive. A
  source that is poisoned only some of the time is reset by its acks and is never degraded by this bound.
- **DLQ configured (threshold > 0).** Not affected: the record is routed and acked before the recovery arm sees it.
- **Degraded pipeline restarted by the operator.** The map starts empty on a manual start, so the operator gets another
  K attempts. Correct: they may have fixed the cause.
- **Race with a concurrent stop or takeover.** The decision runs inside the recovery arm that already holds the fencing
  rules (`stopRequested`, superseded runs); a stop still wins over a degrade.
- **Wrong position reported.** Batch nacks carry the first nacked record's position. A wrong position misleads the log,
  not the data path; the implementing PR's test asserts it.

## Upgrade and rollback

This changes the effect of a default on pipelines that currently loop: after the default flips they `Degrade` after K
no-progress recoveries instead of waiting. Compatibility plan, per the deprecation policy (announce, warn, remove,
minimum two minor
versions):

1. Release N: the key exists with default `-1` (no bound). The per-source tracker runs (always on), the recovery arm
   logs a warning and sets the `Recovering` status message with the position and the count whenever a count reaches 10
   (the future default of K, whatever the configured value), and the metric is emitted. Operators see the loop and
   the key; nothing changes behaviour.
2. Release N+2 at the earliest: default changes to 10 after the release notes announce it in N and N+1.
3. A pipeline or config that sets the key explicitly is never changed. `-1` keeps today's behaviour for anyone who
   wants it.

No serialized state, protocol or pipeline-config format changes; the key is a Conduit config option only. Rollback is
setting the key to `-1` or reverting.

The maintainer decided this staging (and that A2 ships first): `-1` for two minor versions, then K = 10 by default.

## Observability

- Code: `pipeline.record_recovery_exhausted` on the terminal `Degraded` status and the failure event, with the
  connector ID, position and K in the message.
- The `Recovering` status carries a message today of `""`; it should carry the last nack error and the no-progress count
  (this makes the loop visible and ships independently of the degrade; it needs the always-on tracker, with its
  benchmark gate).
- Log at warn on every recovery counted against a source: fields `connector_id`, position hash, count, last error.
- Metric: a counter of recoveries by cause (`nack_no_progress`, `other`) on the existing pipeline metrics; an alert
  on a rising no-progress count is what an operator wants before the pipeline degrades.
- Runbook entry in `docs/operations/` (symptom: `Recovering` without end; diagnosis: the position and error in the
  status; remediation: fix or skip the record, or give the pipeline a DLQ that stores payloads).

## Tests this design requires (not in this PR)

- Both engines: the reproduction in this PR flips to "reaches `Degraded` after K runs with the code and position".
- Counter: resets only on a progress ack from the same source in a run; two poison sources and a destination failing
  whichever record arrives first still fire; a non-nack recovery cause neither counts nor resets; a changing
  position and a
  late-flushing persister do not matter.
- Outage: a destination whose `Write` errors after `Open` degrades after K with the destination's error text.
- A2: `processor.panic` degrades at once on both engines with the default DLQ (service-level); `registry_unavailable`,
  a synthetic `Unavailable` code and `limit_exceeded` stay non-fatal (guarded).
- A source replaying its last acked record on restart, a source replaying several already-acked records, and a
  two-destination pipeline with one rejecting destination still fire the bound.
- A source whose replay window exceeds `ackedPositions` does not fire the bound, loops as today, and loses nothing
  (asserted: no record is dropped, the position never moves backward).
- A DLQ-taken record counts as a progress ack (both engines).
- Service-level tests for the two unverified processor-nack claims (classic degrades, arch v2 loops).
- Stop wins over degrade; manual restart gets a fresh budget.
- Guard marked `// guard: poison-record-recovery-bound tests=<regexp>` and killed by guardmut.
- Chaos: SIGKILL between recoveries leaves the position unchanged and the record redelivered.

## Decisions

Decided by the maintainer (all five):

1. Option A, per-source no-progress recoveries.
2. Off by default (`-1`) for two minor versions, then on by default.
3. K = 10 (about 17 minutes at default backoff).
4. The `Recovering` status message, the warning and the metric ship first, as their own no-behaviour-change PR (in
   progress separately). That PR carries the always-on per-source tracker and its benchi gate; the degrade is added
   later.
5. A2 (the closed list, narrowed to `processor.panic` after review; `limit_exceeded` is future work) ships before A,
   as its own small PR. It needs no new key and changes no default, it closes
   the arch-v2 gap #3478 leaves for panics, and it is independent of K; tying it to A would put a fix that is wanted
   now behind A's two-minor rollout.

## Related

- #2997 (this issue), #3474 (processor panic recovery), #2931 and `docs/operations/avro-limit-exceeded.md`.
- `20261202-processor-panic-recovery.md`.
