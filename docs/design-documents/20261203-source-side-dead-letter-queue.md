# Source-side dead-letter queue

Roadmap: v0.23, "Moved from v0.22. Source-side dead-letter queue". Implementation risk tier: **1** (record flow, ack and
position logic, connector contract). This document is design only: no product code.

## Summary

The 2022 DLQ design (`20221028-dead-letter-queue.md`) covers a record that exists and is then refused: by a processor, by
a destination, or by a forced stop. It has nothing for a record that the source could not produce in the first place: a
CDC event it cannot decode, a column type it does not support, a malformed line in a file. Today the only thing a source
can do is return an error from `Read`. The SDK never calls `Read` again after an error, the run ends, the engine treats
it as a non-fatal run error, and with the default `max-retries = -1` the pipeline cycles `Running`, `Recovering` forever on
the same event. I reproduced that on both engines (below). It is the #2997 loop, entered from the source side, and the
#2997 bound does not see it.

This document proposes a **reject record**: a record with a position, the raw bytes the source could not decode in the
payload, and two reserved metadata keys that name a stable code and a reason. The source emits it in order, exactly where
the event was. The engine recognizes it once, at the source boundary, and from there treats it as a record **nacked at
the source task**. Everything after that is machinery that already exists and is already tested: the pipeline-wide DLQ
window and threshold, the synchronous DLQ write, the ack of the position only after the DLQ has the record, and a fatal
error if the DLQ write fails.

Three consequences are the point.

- **The default is to halt, once, with a code.** With the default DLQ (threshold 0) a reject degrades the pipeline with the
  new coded error `source.record_rejected`, which joins the closed fatal list. It does not loop, and it does not depend on
  the #2997 counter.
- **The skip is explicit.** A record is acked past only after the DLQ has durably taken it, and only if the operator
  configured a DLQ that tolerates rejects. Nothing is dropped, coerced or truncated.
- **No protocol change, no new config key in the engine.** The wire form is two metadata keys. That is also the main
  risk, and it is why the first adopter must be a built-in connector (see _Compatibility_ and open decision 1).

## Context

### What a source can do today

`connector.Source` and the SDK give a source one way to report a problem with an event: an error. SDK
`conduit-connector-sdk@v0.18.1/source.go:81-82` documents it: "After Read returns an error the function won't be called
again (except if the error is `ErrBackoffRetry`)", and the run loop at lines 330-341 handles only `ErrBackoffRetry` by
waiting and retrying. The v3 protocol cannot carry a per-record problem either: `Source.Run.Response` has one field,
`repeated opencdc.v2.Record records` (`conduit-connector-protocol@v0.12.1/proto/connector/v3/source.proto:93-97`).

The built-in Postgres connector shows what that means in practice. In `conduit-connector-postgres@v0.24.1`
`source/logrepl/handler.go`, a decode failure returns `fmt.Errorf("failed to decode new values: %w", err)` (lines 599, 647),
`failed to decode old values` (665, 761), and so on. Every one of them ends the run.

The same connector has the precedent for this document. Its schema-drift policy emits a **marker record** whose position
carries the new schema state, checkpoints before it, and then halts once the marker is acked
(`source/logrepl/drift_policy.go`). Its `dlq` value is reserved and rejected at config validation with
`ErrorCodeSchemaDriftPolicyUnsupported`: "reserved for a future version (route drifted records to a DLQ instead of
halting)". This document is that future version, for decode failures first.

### What the engine does with such an error

`SourceTask.Do` (arch v2, `pkg/lifecycle-poc/funnel/source.go`) wraps a read error as `failed to read from source: %w`;
the classic `SourceNode` (`pkg/lifecycle/stream/source.go:88-90`) wraps it as `error reading from source: %w`. Neither
marks it fatal, so the run is recovered with backoff (`pkg/lifecycle/service.go`, `pkg/lifecycle-poc/service.go`).

Reproduction. Commit `7823a228` (`origin/main`, 2026-12-03). Throwaway copy of the #3484 test
`TestPoisonRecord_DefaultDLQ_RecoversForever` in each engine's package, with the source plugin mock changed to fail its
stream with `decode failed: unsupported column type` and the destination left healthy (not committed):

```
$ go test ./pkg/lifecycle/ -run TestReproSourceReadError -count=1 -v          # classic
    runs=8 statuses=[Running Recovering Running Recovering ... Running]
$ go test ./pkg/lifecycle-poc/ -run TestReproSourceReadError -count=1 -v      # arch v2
    runs=8 statuses=[Running Recovering Running Recovering ... Recovering]
```

Eight runs in 0.06 s, never `Degraded`, on both engines. With the production backoff it is the same loop slowed to the
10-minute `max-delay`. A CDC source that hits one undecodable event blocks every later change behind it and never tells
the operator why in the status.

The #2997 counter does not bound it. PR #3521 counts a run only when it "ends in a nack" with no progress ack; its own
description says "other causes neither count nor reset". A source read failure is an "other".

### The DLQ path a reject would join

- **Arch v2.** `Worker.Nack` calls `DLQ.Nack` and then acks to the source only the positions the DLQ took
  (`pkg/lifecycle-poc/funnel/worker.go:1330`, `dlq.go:150`). `DLQ.Nack` applies the pipeline-wide window, takes `writeMu`,
  writes synchronously (`sendToDLQ`), and returns a fatal error if the write fails, because "recovering could lead to an
  endless loop of restarts". With threshold 0 it takes nothing and returns the record's error, **except** that an error
  carrying a code on the closed list is made fatal (`enginefatal.Classify`, `pkg/lifecycle/enginefatal/enginefatal.go`).
- **Classic.** `DLQHandlerNode.Nack` (`pkg/lifecycle/stream/dlq.go:135`) does the same on the message path, and a node that
  creates a message can nack it directly: `SourceNode.Run` already does `msg.Nack(err, n.ID())` when a send fails (line 168).
- **One DLQ per pipeline on arch v2** (#3508): window and threshold are pipeline-wide, DLQ writes go through one connector
  one at a time (`writeMu`), open and close are reference counted, and the DLQ holds no positions, so a worker acks only
  its own source.
- **The DLQ record.** `dlqRecord` builds `Position`, `Operation = create`, `After = StructuredData(r.Map())` with the whole
  failed record inside, plus `conduit.dlq.nack.error` and `conduit.dlq.nack.node.id` (the task or node ID) in metadata
  (`dlq.go:257`, keys defined in `conduit-commons@v0.14.0/opencdc/metadata.go:103-106`). Processor input isolation (#3190) keeps
  that record faithful to what reached the processor.
- **Ack after durable position.** The source plugin is told about an ack only after the position write has flushed
  (`Source.onPersistFlushed`, `docs/architecture/guarantees.md`, Guarantee 1). Acks are released in order and the backlog is
  bounded (#3446).
- **The recovery bound** (#3481 design, merged; #3521 implementation, open) counts nack-driven recoveries per source that made
  no progress, and treats a DLQ-taken ack as a progress ack.

## Constraints

- **Invariant 1.** A reject's position is acked upstream only after the DLQ has durably taken the record. No component
  acks it early to keep up.
- **Invariants 2 and 3.** Positions stay monotonic. A reject is never dropped without delivery or a DLQ write, in the
  error, shutdown and rebalance paths too. A DLQ write that fails halts and acks nothing past the previous position.
- **Invariant 4.** Ordering per source partition. A reject occupies its place in the position order. Acks are released in
  that order.
- **Invariant 6.** No silent coercion. The connector never substitutes a null, a default or a lossy value for what it
  could not decode, and never truncates the raw bytes. The engine never parses them.
- **Fail closed** (October 2026 rules). Where the engine cannot tell whether continuing is safe, it stops with a coded
  error. A skip is a loudly named opt-in, here the operator's DLQ configuration.
- **"Documented limitation" is not available** for data loss. Anything in this design that could drop a record is fixed
  or fails closed.
- **The connector protocol is breaking-change territory.** This design adds no protocol field.
- **The fatal list is closed on purpose** (`enginefatal.go`): a code joins only if it recurs for the same record and
  configuration independent of any external system, and the engine must mint it, not take it from connector text.
- **No new config key in the engine, no DSL.** The DLQ's existing window and threshold are the policy.
- **Backward compatibility.** Pipeline configs, DLQ configs and the DLQ record shape are readable by N+1 unchanged.
- **Official SDKs are Go, Python, TypeScript and Rust.** A wire form that is two metadata keys needs no SDK release to be
  correct. A helper in each SDK is convenience.

## Alternatives considered

### A. A reject record, recognized at the source boundary and nacked there (chosen)

The source emits a record in the event's place with the raw bytes and the two metadata keys. The engine turns it into a
nack at the source task. Wire form: metadata, additive, no protocol version.

### B. A typed field in the protocol

A `rejection` message on `opencdc.v2.Record` (in `conduit-commons`) or a side list on `Source.Run.Response`, plus capability
negotiation through the protocol version.

Not now, and probably the end state. A side list loses the order between records and rejects, so it has to be a field of
the record, which means changing `opencdc.v2.Record`: the one contract every SDK, the Kafka Connect wrapper and the engine
share. It needs the protocol versioning discussion CLAUDE.md requires and parity across the full-tier SDKs. What it buys is
real: a typed contract, and a handshake that makes an older engine refuse the newer plugin. Option A is designed so that
moving to B changes the carrier and nothing else: the semantics, the codes and the DLQ shape are the same.

### C. Each connector skips or dead-letters on its own

A per-connector option such as `onDecodeError: skip | dlq` where the connector writes its own DLQ.

Rejected. It bypasses the engine's window and threshold, the pipeline's DLQ target, the shared-DLQ write lock and the
ordering of acks. Each connector would reinvent those, and `skip` is a silent drop, which is invariant 3. An opt-in flag
that is off by default is also the shape CLAUDE.md names as not a resolution.

### D. A "skip this record" error in the SDK

`sdk.ErrSkipRecord`, handled in the SDK's run loop.

Rejected. The SDK has no DLQ and no way to hand the bytes to one, so the only thing it can do with a skip is drop it.

### E. Only bound the loop (the #2997 counter) and let the operator fix the data

This is complementary, and it is what an unmarked source error keeps. It is not enough alone. For CDC, one poison event
blocks every later change until a human edits the source. Some pipelines want the poison event set aside and the stream to
continue. The explicit DLQ is how they say so.

## Decision

### The reject record

A record is a **reject record** when its metadata contains a non-empty `conduit.source.reject.code`. The contract:

| Field | Requirement |
| --- | --- |
| `Metadata["conduit.source.reject.code"]` | The connector's stable code, matching `^[a-z0-9_.]{1,64}$`, such as `postgres.decode_failed`. Never a secret, never record data |
| `Metadata["conduit.source.reject.reason"]` | Human text, at most 1 KiB, no record data |
| `Metadata["conduit.source.reject.version"]` | `"1"`. The engine honors only a version it knows |
| `Position` | Non-empty. "Resume after this event": acking it moves the source past the event |
| `Operation` | `create` |
| `Payload.After` | `RawData` holding **exactly** the bytes the connector received and could not decode. No decoding, no re-encoding, no truncation |
| `Key` | Optional. Only if the connector could read it without decoding the failed part |

Obligations on the connector, and the acceptance suite checks them (`SRC-REJ-*`, PR 4):

1. **Deterministic only.** Emit a reject only for a failure that recurs for the same bytes and configuration: malformed
   input, an unsupported type. A transient failure (network, authentication, a registry timeout) stays an error and recovers,
   as today. A connector that rejects a transient failure turns a retryable fault into a skipped record.
2. **Reproducible.** After a restart from the previous position the source produces the same reject for the same event, so
   a replayed DLQ copy is identical and can be de-duplicated by position and code.
3. **No truncation.** If the bytes cannot be carried whole, the connector halts with an error instead.
4. **Opt-in.** The connector exposes a setting (its own name; for Postgres, the reserved `dlq` value of
   `logrepl.schemaDrift.policy` is a model, but decode failures need their own setting) whose default is the current
   behavior, an error. Nothing changes for an existing pipeline.

### What the engine does

At one place, right after `Read` returns and before any processor or destination sees a record, the engine checks each
record for `conduit.source.reject.code`. A reject record is marked **nacked at the source task** with an error that carries
the engine-minted code `source.record_rejected`, with the connector's code and reason as detail text. The check runs once. A
processor that later sets the key has no effect, and a reject record never reaches a processor or a destination.

From there it is the existing nack:

- **Arch v2.** The record's status is set to nack in `SourceTask.Do`'s batch, so later tasks skip it and `Worker.Nack` hands
  it to `DLQ.Nack` with the source connector's ID as the task ID. The window, the write lock, the fatal-on-write-failure
  rule and the ack of only what the DLQ took all apply unchanged.
- **Classic.** `SourceNode.Run` calls `msg.Nack(rejectErr, n.ID())` for a reject record, instead of `Send`, as it already
  does for a failed send. `DLQHandlerNode.Nack` does the rest.

Both engines, or arch v2 only? Classic is still the default engine until the flip in v0.24 and is deleted in v0.25, so a
feature in v0.23 that works on only one engine is a footgun. Classic support is small (one check, one `Nack`), so I plan
both (open decision 3).

### The three outcomes

| DLQ configuration | A reject record |
| --- | --- |
| Default: `builtin:log`, window 1, threshold 0 | The DLQ takes nothing. `source.record_rejected` is on the closed fatal list, so the pipeline degrades **once**, with the code, the connector, the position hash and the fix. The record stays unacked and replays on restart. No loop |
| Threshold above 0 | The record counts as one nack in the window. Written to the DLQ synchronously, then its position is acked, in order. If the window is exceeded: fatal, record not written, not acked |
| Window 0 (disabled) | Written to the DLQ, acked. Never stops the pipeline. The operator chose that, as for any nack |

`source.record_rejected` meets the entry rule for the closed list: the engine mints it from the marker (a plugin cannot make
any other code fatal), and for a deterministic reject it recurs for the same bytes whatever the external systems do.
Obligation 1 above is what keeps a transient failure from being dressed up as one.

### Acks, positions and ordering

Take a batch `[r1, x2, r3]` where `x2` is a reject. `r1` and `r3` go through processors to the destination. `x2` goes to the
DLQ. They finish in any order. Positions are released to the source **in position order**: `p1`, then `p2` after the DLQ
write of `x2` has been acknowledged by the DLQ connector, then `p3`. If the DLQ write is slow, `p3` waits, and the wait is
bounded by the ack backlog bound (#3446). If it fails, the run is fatal, `p1` is acked, `p2` and `p3` are not, and on restart
the source resumes after `p1`, produces `x2` and `r3` again, and `r3` is delivered twice: at-least-once, invariant 3.

- A crash after the DLQ write and before the ack replays `x2`, so the DLQ holds the same record twice, with the same position
  and code. That is the same duplicate semantics every DLQ write has.
- The source plugin hears about `p2` only after Conduit's own position write has flushed (Guarantee 1). A Postgres slot does not
  advance past a reject until then.
- The reject's own position must be non-empty. An empty one is already refused as fatal by `validateAckPositions` in
  `Worker.Nack` (guard `funnel-nack-rejects-empty-position`), so a connector that emits a reject without a position halts
  the pipeline instead of wiping the stored position.
- Ordering (invariant 4) holds for what is delivered: records after a reject keep their order among themselves. What the
  destination lacks is the rejected event itself. For CDC that means a destination can miss one intermediate change to a key
  while receiving later ones. That is the nature of any DLQ and is why the default is to halt. The DLQ copy has the bytes for
  a replay once the replay verbs exist.

### Invariant 6, and the DLQ record

The DLQ record is the existing shape: `Position`, `Operation = create`, `After` holding the whole record as a map, plus
`conduit.dlq.nack.error` (`source.record_rejected: <connector code>: <reason>`) and `conduit.dlq.nack.node.id` (the source
connector's ID). The raw bytes ride inside the record map unchanged, and the connector's `conduit.source.reject.*` keys are
inside it too. There is no new DLQ envelope field. The engine does not parse the payload, and the connector may not alter
it. If the DLQ cannot take the record (a limit on its write size, a plugin error), that is the existing fatal "failed to
write records to the DLQ", and nothing is acked.

What goes to logs and the status: the code and the position hash, never the raw position or the bytes, as in #3521. The
reason text is capped and must not carry record data (an obligation on the connector, checked by the acceptance cases).

### Interaction with the #2997 recovery bound

- A reject **never reaches the counter**. With the default DLQ it is fatal, which skips recovery. With a DLQ that tolerates
  it, the record is acked: a DLQ-taken ack is a progress ack in #3521, so the run is not counted as no-progress.
- A window overflow is fatal on both engines, as for any nack.
- An **unmarked** source read failure remains the loop above, and #3521 counts it as `other`, which is unbounded. I
  recommend a follow-up in the #2997 work: count a source read failure that recurs at the same position as a no-progress
  recovery with its own cause, `source_read_error`, so the `max-same-record-retries` bound applies to it too. That changes a
  design that is already signed off and an open PR, so it is open decision 4, not part of this document's build.

### Interaction with the shared arch-v2 DLQ (#3508)

A reject enters through `DLQ.Nack`, so it uses the pipeline-wide window and the one `writeMu`. In an N-source pipeline each
`Worker` nacks its own source's rejects and acks only its own source. The nack from the source task is not made inside the
shared destination's `sharedMu`, so the documented order `sharedMu` then `writeMu` is unchanged, and `writeMu` is still never
held while taking another lock. That is a claim from code reading of `doTask` and `DLQ.Nack`, not a run; PR 2 tests it with
several sources, a shared destination and concurrent rejects and destination nacks.

### Compatibility, and the hazard in it

The metadata form is additive and every existing pipeline is unchanged. There is one real hazard: **an older engine does not
know the marker and would deliver a reject record to the destination as an ordinary record**, raw undecodable bytes in the
payload, silently. That is a data-change gap, and it cannot be documented away.

How it is closed, and where it is not yet:

- **Old connector, new engine.** Fine. An old connector has no setting to enable rejects, and the commons config validation
  rejects an unrecognized parameter at `Configure` (`conduit-commons@v0.14.0/config/config.go:89-112`), so a pipeline that sets
  it fails to start. That is fail closed.
- **New built-in connector, old engine.** Impossible. A built-in connector ships inside the engine, so they move together; a
  downgrade of the engine downgrades the connector, and the pipeline's new setting is then unrecognized and the pipeline refuses
  to start.
- **New standalone connector, old engine.** **Not closed.** The standalone binary of the same connector, dropped into an older
  engine with the option enabled, would emit rejects that the engine delivers as data. No protocol-free handshake exists:
  the engine cannot inject a capability key into a connector's config, because the same validation would reject the key.
  So the interim is a rule, not a hope: **the first release exposes rejects only in built-in connectors**, the standalone build
  of the connector does not declare the setting, and the SDK helper is not published as supported API. Standalone adoption waits
  for option B's protocol negotiation, which gives the handshake. This is a constraint I am asking to confirm, not a deferral
  of a fix. If it is not acceptable, the alternative is to wait for B before shipping anything (open decision 1).

## Failure modes

| What goes wrong | What happens | Where it shows |
| --- | --- | --- |
| Crash before the DLQ write | Nothing acked, the reject replays | none; replay |
| Crash after the DLQ write, before the ack | Replays; the DLQ holds a duplicate with the same position and code | duplicate DLQ rows |
| DLQ write fails or is cancelled | Fatal, nothing acked past the previous position, `r3` and others replay | `Degraded`, existing DLQ error |
| DLQ target is not safe for concurrent writers | One writer at a time through `writeMu` (#3508) | existing guards |
| Every record rejects (wrong schema or version) | Default halts at the first; with a threshold, fatal after K | `Degraded`, reject counter |
| Reject record has an empty position | Fatal, stored position untouched | existing guard |
| Connector rejects a transient failure | The record is quarantined and acked: a connector bug. The acceptance case that injects a transient fault must see an error, not a reject. The DLQ copy allows a replay | SRC-REJ-1 |
| Reject payload larger than the DLQ can take | DLQ write fails: fatal, nothing acked. The connector may not truncate | `Degraded` |
| A record from data carries `conduit.source.reject.code` (foreign headers copied into metadata) | The engine treats it as a reject: it goes to the DLQ or halts. That fails in the closed direction: more records set aside, none passed silently. Whether the built-in Kafka source copies headers into metadata is UNVERIFIED | reject counter |
| A processor sets the key | Ignored. The check runs once, at the source boundary | test |
| Unknown `version` value | Not honored as a reject; the connector's contract is wrong, so the engine fails the run with a coded error rather than passing the record on | coded error |
| Mixed batch `[r, x, r]` on arch v2 | Ack order `p1, p2, p3` preserved; `x` skips every task after the source | ordering test |
| N sources, shared DLQ, concurrent rejects and nacks | Pipeline-wide window, serialized writes, each worker acks its own source | PR 2 test |
| Shutdown while a reject's DLQ write is in flight | SIGTERM drains it like any nack; `kill -9` replays it | chaos test |
| Old engine with a new standalone connector | Reject delivered as data: the hazard above | blocked by the built-in-only rule |
| Cardinality of the `code` label | Codes matching the pattern only, at most 32 distinct per source, the rest `other` | metric |
| Destination misses an intermediate change to a key | The nature of a DLQ; why the default halts | docs |

### External-state catalogue, for the first adopter (Postgres CDC)

What can be undecodable, and what the connector does with it. Code references are to `conduit-connector-postgres@v0.24.1`.
Whether each case actually occurs end to end is UNVERIFIED; PR 5 builds each against a real server.

| Case | Today | With rejects enabled | Test |
| --- | --- | --- | --- |
| A column type the connector cannot decode | Error from the handler (`handler.go:599, 647`): loop | Reject carrying the raw tuple, code `postgres.decode_failed` | PR 5, real Postgres |
| An old-values tuple that does not decode (`handler.go:665, 761`) | Error: loop | Reject | PR 5 |
| A schema change mid-stream | The drift policy halts with a marker | Unchanged. Drift is separate, and `dlq` for drift stays reserved | existing drift tests |
| A relation message the connector cannot resolve (`handler.go:591`) | Error: loop | Not a reject: it recurs only if the connector's own state is wrong. Stays an error | PR 5, as an expected failure |
| Slot dropped, recreated or invalidated | Fails closed under the existing external-state suite | Unchanged | `test/externalstate` |
| A reject followed by a restart | Resumes after the previous position, produces the same reject | Replayed DLQ copy is identical | PR 5 |

The Postgres decode paths above return errors for causes that may be transient or deterministic; PR 5 classifies each before
any is turned into a reject, because obligation 1 is the connector's to meet.

## Upgrade and rollback

- No serialized format changes. Metadata keys are additive, the DLQ record shape is unchanged, no state or position
  encoding moves. The new error code is additive and joins the public error-code list.
- Nothing changes for an existing pipeline until a connector's opt-in setting is enabled, and no connector has one until PR 5.
- Upgrade test: N runs a pipeline with a DLQ and state, upgrade to N+1, the pipeline resumes; then enable the setting, produce
  a reject, kill the process mid-DLQ-write, and verify replay.
- Rollback with the setting enabled: downgrading the engine downgrades the built-in connector, which then refuses the unknown
  setting at start (fail closed). The release notes say: remove the setting before a downgrade if you want the pipeline to start
  on the older engine, and halting instead of rejecting is the older behavior. A DLQ that already holds rejected records keeps
  them, in the existing record shape.
- Rolling back only this feature's engine code with the connector setting unset is a revert and changes nothing for the data path.

## Observability

- `conduit_source_rejected_records_total{pipeline, connector, code}`. Cardinality rule above.
- The existing `conduit_dlq_records_total` and `conduit_dlq_errors_total` already cover the DLQ write.
- The pipeline's degrade message carries `source.record_rejected`, the connector ID, the code, the position hash (not the
  position), the config path `/pipelines/<id>/dead-letter-queue` and the suggestion: "set `window-nack-threshold` above 0 with
  a DLQ plugin to set rejected records aside, or fix the source data or connector settings".
- `conduit pipelines inspect` shows the last reject (code, hash, time), with `--json`.
- Runbook `docs/operations/source-record-rejected.md`: symptom (pipeline `Degraded` with the code, or the reject counter
  rising), diagnosis (the DLQ record's `conduit.source.reject.*` metadata and the raw bytes), remediation (fix the source data or
  setting and restart, or configure a DLQ and restart).
- An alert on any increase of the reject counter, and a second on the reject rate against the window.

## Test plan

Every test below is verified to fail without the change and pass with it where that applies; tests on both engines run with `-race`.

- **Ack order and the DLQ.** `[r1, x2, r3]` with the DLQ write of `x2` delayed: `p3` is not released before `p2`. A DLQ write that
  fails: `p1` only is acked. Fault injection with the existing mock plugins (`DestinationPluginWithRejectAll`-style for the DLQ).
- **Default DLQ.** A reject degrades the pipeline once with `source.record_rejected` and the pipeline does not enter `Recovering`.
  Run on both engines and compared with the reproduction above, which loops.
- **Threshold above 0 and window 0.** Counted, written, acked; window overflow is fatal; position hash in the error, never the
  raw position (`NoRawPositionLeaks`-style test as in #3521).
- **Shared DLQ.** N sources with concurrent rejects and destination nacks: window is pipeline-wide, writes never overlap
  (`TestDLQ_ConcurrentNacksNeverOverlapWrites`'s pattern), each source acks only itself.
- **#2997 interplay.** A DLQ-taken reject counts as progress in the #3521 tracker; an unmarked read failure is unchanged.
- **Property** (`pgregory.net/rapid`): random sequences of records and rejects with random acks and crashes: no reject is
  ever acked before its DLQ write, positions are monotonic, every position is either delivered or DLQ'd by the end, order of the
  delivered records is preserved.
- **Chaos** (`tests/chaos`): `SIGKILL` mid-batch containing a reject, mid-DLQ-write, and between the DLQ write and the ack, on
  a real position store; verify invariants 1 to 7 on recovery and that the DLQ holds every reject at least once.
- **Upgrade and downgrade.** As above, including the downgrade refusal.
- **Fuzz**: the reject contract parser (code pattern, version, sizes) with a seed corpus, in the repo's native Go fuzzing, short in
  CI and long on the nightly. The raw bytes are never parsed, so there is no payload fuzz target.
- **Acceptance** (`SRC-REJ-*` in suite v2): a deterministic bad event produces a reject at the right position; a transient
  fault produces an error, not a reject; replay after restart gives the same reject; no truncation; no record data in the reason.
- **Guards**, marked `// guard: <name> tests=<regexp>`: `source-reject-checked-before-processors`,
  `source-reject-acked-after-dlq`, `source-reject-code-is-fatal-under-default-dlq`. The guard mutation gate must kill each.
- **First adopter** (PR 5): each case in the catalogue against a real Postgres, including the expected-failure rows.

## Verification of premises

| Premise | How checked | Result |
| --- | --- | --- |
| The SDK never calls `Read` again after an error | Read `conduit-connector-sdk@v0.18.1/source.go:81-82, 330-341` | Confirmed by code reading |
| The protocol has no per-record error channel | Read `connector/v3/source.proto:93-97` in `conduit-connector-protocol@v0.12.1` | `Run.Response` has only `records` |
| A source read error loops `Running, Recovering` forever on both engines | Throwaway tests at `7823a228`, output above | Confirmed: 8 runs, never `Degraded`, both engines |
| #3521 does not bound it | Read the PR description: other causes "neither count nor reset" | Confirmed by reading; not run, the PR is open |
| Postgres connector decode paths return errors; `dlq` drift policy is reserved | Read `conduit-connector-postgres@v0.24.1/source/logrepl/handler.go, drift_policy.go` | Confirmed by reading; a real decode failure was not produced: UNVERIFIED end to end |
| Config validation rejects an unrecognized parameter | Read `conduit-commons@v0.14.0/config/config.go:89-112` | Confirmed by reading; not run against a connector |
| The nack from the source task is outside the shared destination's lock | Read `funnel/worker.go` and `dlq.go` as of `origin/main` | Code reading only: UNVERIFIED by test |
| Ack order across a reject on arch v2 | Roadmap states acks are released in order; `Worker.Nack` acks a prefix | UNVERIFIED by test for a reject in the middle of a batch; PR 2 |
| The built-in Kafka source copies record headers into metadata | Not checked | UNVERIFIED |
| An engine without this feature delivers a reject record as data | By construction (metadata is opaque to it) | Not run |

## Effort estimate

Unit: agent-days. One agent-day is a focused day of author-session work with tests and local CI. A review round is a
fresh-context review, fixes and a CI re-run: 0.4 for Tier 1, 0.25 for Tier 2. Rounds are counted per PR within the 2 to 4 range
for Tier 1.

| PR | Scope | Tier | Build | Rounds | Review | Total |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | This design doc, with the two reproductions | 2 | 1.50 | 1 | 0.25 | 1.75 |
| 2 | Shared contract, `source.record_rejected` on the closed fatal list, arch v2 path, ordering, shared-DLQ and #2997 tests, guards | 1 | 3.50 | 4 | 1.60 | 5.10 |
| 3 | Classic engine path | 1 | 2.00 | 3 | 1.20 | 3.20 |
| 4 | Acceptance cases `SRC-REJ-*` in suite v2, and an internal (unpublished) SDK helper | 1 | 2.00 | 3 | 1.20 | 3.20 |
| 5 | Postgres connector as first adopter: classify each decode path, opt-in setting, built-in-only gating, real-server tests | 1 | 3.00 | 4 | 1.60 | 4.60 |
| 6 | Chaos, upgrade, downgrade and property tests | 1 | 2.00 | 3 | 1.20 | 3.20 |
| 7 | Runbook, error code docs, `llms.txt`, `conduit.io` docs, changelog, guarantees page | 2 | 1.00 | 1 | 0.25 | 1.25 |
| | **Total** | | | | | **22.30** |

Sequence: 2 first; 3 and 4 in parallel after it; 5 after 2 and 4; 6 after 5; 7 beside 6. About 15 agent-days on the critical
path (2, 4, 5, 6, 7). Target v0.23 for PR 2 and 3 only if the open decisions are settled in the first days of the cycle;
the first adopter (PR 5) is realistically v0.24.

## Risk tier per PR

| PR | Tier | Why |
| --- | --- | --- |
| 1 (this) | 2 | Docs only. `docs/design-documents/` is not in the CODEOWNERS Tier 1 block |
| 2 | 1 | Record flow, ack and position logic, `pkg/lifecycle-poc`, `pkg/lifecycle` (CODEOWNERS) |
| 3 | 1 | Same, classic engine |
| 4 | 1 | The connector contract and certification suite |
| 5 | 1 | A connector's read path and what it acks past |
| 6 | 1 | `tests/chaos` and `tests/upgrade` are CODEOWNERS Tier 1 paths |
| 7 | 2 | Docs |

## Open decisions for DeVaris

1. **Metadata convention now, built-in connectors only, or wait for a typed protocol field.** Recommend the metadata
   convention, with the first release exposing rejects only in built-in connectors, because it needs no protocol change,
   ships in v0.23 and v0.24, and moves unchanged to a typed field later. The cost is that standalone connectors cannot use it
   until a handshake exists, because an older engine would deliver a reject as data and nothing protocol-free can prevent that.
   If you will not accept that interim, the alternative is to hold the whole feature for the protocol discussion.
2. **Do rejects count in the same DLQ window as nacks.** Recommend yes: one pipeline-wide window, so "25 bad of the last 30"
   means 25 bad records, whatever stage refused them. A separate window would be a second knob and a second config key.
3. **Both engines.** Recommend yes. Classic is the default until the flip and the support is one check and one `Nack`. The
   alternative is arch v2 only, which makes the feature disappear for anyone who has not set the preview flag.
4. **Extend the #2997 counter to unmarked source read failures.** Recommend yes, as a follow-up to #3521 with its own cause
   `source_read_error`, because the loop reproduced above is the same defect from the other side and stays unbounded
   otherwise. It changes a signed-off design and an open PR, so I am not folding it in.
5. **Add `source.record_rejected` to the closed fatal list.** Recommend yes. It meets the entry rule: the engine mints it from
   the marker, and for a deterministic failure it recurs. The alternative is to leave the default DLQ looping on it, which is
   the bug.
6. **First adopter and order.** Recommend Postgres CDC first, because it has the marker precedent and the reserved `dlq`
   policy, then MySQL, then the file and S3 sources for malformed lines. The Kafka source passes bytes through and decodes
   nothing, so decode failures there are processor nacks and the existing DLQ already covers them.
7. **Does drift get a `dlq` policy.** Out of scope here. The drift marker halts today and `dlq` stays reserved. It has its own
   questions (a schema change is not one bad record), and the roadmap's "engine-wide schema contracts and drift policy" item
   in v0.24 is where it belongs.

## Related

- `20221028-dead-letter-queue.md` (destination and processor DLQ, which this extends to the source)
- `20261202-poison-record-recovery-bound.md` and #3521 (the recovery bound; a DLQ-taken ack is progress), #2997
- #3508 and `20260801-archv2-multiconnector-nsource.md` (one shared DLQ per pipeline on arch v2)
- `20261202-engine-fatal-dlq-codes.md` and `pkg/lifecycle/enginefatal/enginefatal.go` (the closed fatal list and its entry rule)
- `20261015-processor-input-isolation-for-dlq.md` (DLQ records stay faithful)
- `20261130-bounded-source-ack-backlog.md` (the bound on acks waiting for a slow DLQ write)
- `docs/architecture/guarantees.md` (Guarantees 1 and 4), `20261013-acceptance-suite-v2.md` (the `SRC-*` contract)
- `conduit-connector-postgres` `source/logrepl/drift_policy.go` (marker record and reserved `dlq` policy)
- `20260723-partition-claims-protocol.md` (protocol versioning discipline that option B must follow)
