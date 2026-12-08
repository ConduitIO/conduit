# Source-side dead-letter queue

Roadmap: v0.23, "Moved from v0.22. Source-side dead-letter queue". Implementation risk tier: **1** (record flow, ack and
position logic, connector contract). This document is design only: no product code.

## Summary

The 2022 DLQ design (`20221028-dead-letter-queue.md`) covers a record that exists and is then refused: by a processor,
by a destination, or by a forced stop. It has nothing for a record that the source could not produce in the first place:
a CDC event it cannot decode, a column type it does not support, a malformed line in a file. Today the only thing a
source can do is return an error from `Read`. The SDK never calls `Read` again after an error, the run ends, the engine
treats it as a non-fatal run error, and with the default `max-retries = -1` the pipeline cycles `Running`, `Recovering`
forever on the same event. I reproduced that on both engines (below). It is the #2997 loop, entered from the source
side, and the #2997 bound does not see it.

This document proposes a **reject record**: a record with a position, the raw bytes the source could not decode in the
payload, and two reserved metadata keys that name a stable code and a reason. The source emits it in order, exactly where
the event was. The engine recognizes it once, at the source boundary, and from there treats it as a record **nacked at
the source task**. Everything after that is machinery that already exists and is already tested: the pipeline-wide DLQ
window and threshold, the synchronous DLQ write, the ack of the position only after the DLQ has the record, and a fatal
error if the DLQ write fails.

Three consequences are the point.

- **The default is to halt, once, with a code.** With the default DLQ (threshold 0) a reject degrades the pipeline with
  the
  new coded error `source.record_rejected`, which joins the closed fatal list. It does not loop, and it does not depend
  on
  the #2997 counter.
- **The skip is explicit.** A record is acked past only after the DLQ has durably taken it, and only if the operator
  configured a DLQ that tolerates rejects. Nothing is dropped, coerced or truncated.
- **No protocol change, no new config key in the engine, and the engine enforces who may use the marker.** The wire form
  is two metadata keys. This is **not a protocol change**: it is a convention on top of metadata, and a typed protocol
  field (Alternative B) is the follow-up. Because a convention can be spoofed, the engine honors the marker **only from
  built-in connectors that it lists as reject-capable**, and treats the marker on any other source as a fatal coded
  error. That is enforcement in the engine, not a rule about who emits it.

The feature runs on **both engines**, with the classic path specified in full (the nack goes in `SourceAckerNode`, where
the ack and nack handlers and the ordering semaphore are registered). Open decision 3 offers arch v2 only, refused on
classic with a coded error, as the alternative.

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

### What the engine does

One shared function in a new small package (`pkg/lifecycle/rejectmark`, with a `doc.go`) classifies a record read from a
source. It takes the record and the **registry that actually served the source connector's plugin**, never a name.

Why not the name. `plugin.FullName(name).PluginType()` only parses the configured string. An unprefixed `plugin: postgres`
parses as `any`, and `PluginService.newDispenser` (`pkg/plugin/connector/service.go`, the `PluginTypeAny` branch) tries
the
**standalone registry first** and falls back to the built-in registry only on `plugin.ErrPluginNotFound`. So a standalone
binary that registers as `postgres` in the connectors directory serves an unprefixed `postgres` pipeline, and a check that
matched on the configured name, or on the specification name the plugin reports, would honor its markers as if they came
from `builtin:postgres`. Neither string is evidence of provenance.

The rule: **provenance is recorded where the dispenser is produced.** `newDispenser` knows which registry returned the
dispenser. It wraps the result in a small provenance carrier, `Registry() plugin.PluginType`, with value `builtin` only
when `builtinReg.NewDispenser` produced it and `standalone` when `standaloneReg` did. The wrap sits outside
`DispenserWithCleanup` in `NewDispenser` so it survives it, and a test asserts that. The engine reads the carrier when
it builds the source (arch v2 and classic), stores the value on the source task, and passes it to the classifier. A
dispenser with no carrier, an `any` value, or anything but `builtin` is **untrusted**. Fail closed: a dispenser type
added later without a carrier is untrusted until it declares one. The configured name is used only to look the plugin up
on the list, after the registry is known to be built-in.

| Record carries `conduit.source.reject.code` | Source plugin | Result |
| --- | --- | --- |
| no | any | ordinary record, no change |
| yes | served by the **built-in registry** and the plugin is on the engine's closed reject-capable list (`postgres` first) | **reject**, honored |
| yes | served by the standalone registry, or by any dispenser without a built-in provenance carrier, or built-in but not on the list, or version unknown | **fatal coded error** `source.reject_marker_untrusted`, record not delivered, not acked, the run is not recovered |

The list is a closed slice in the engine's code, like `enginefatal.fatalCodes`, and a connector joins it in a PR that
states its position granularity and the transient-versus-deterministic argument. A standalone plugin can never join it,
whatever it emits. The check runs once, at the source boundary, before any processor or destination sees the record. A
processor that later sets the key has no effect, and a reject record never reaches a processor or a destination. The
check is one map lookup of one key per record on the hot path, which the benchi gate covers; no performance claim is
made until PR 2 has measured it.

A reject is turned into a nack carrying the engine-minted code `source.record_rejected`, with the connector's code and
reason as detail text. From there it is the existing nack. The two engines reach it differently.

- **Arch v2.** The record's status is set to nack inside `SourceTask.Do`'s batch, so later tasks skip it and
  `Worker.Nack` hands it to `DLQ.Nack` with the source connector's ID as the task ID. The window, the write lock, the
  fatal-on-write-failure rule and the ack of only what the DLQ took all apply unchanged.
- **Classic.** The nack **cannot** be made in `SourceNode.Run`. The ack and nack handlers, the DLQ forward and the
  ordered semaphore ticket are registered downstream in `SourceAckerNode.Run`
  (`pkg/lifecycle/stream/source_acker.go:73-77`), and `Message.Nack` with no nack handler becomes
  `no nack handler on message ...` (`message.go:231-233`), a run error and so the recovery loop again, with ack order
  lost. The classic handler is specified as follows:
  1. `SourceNode` does not classify. It sends every record on, as today.
  2. In `SourceAckerNode.Run`, after `sem.Enqueue()`, `DLQHandlerNode.Add(1)`, `registerAckHandler` and
     `registerNackHandler` (lines 73-77) and **instead of** `base.Send`, a record classified as a reject is nacked with
     `msg.Nack(rejectErr, n.ID())`. The nack handler takes the semaphore in ticket order, calls `DLQHandlerNode.Nack`
     (window, synchronous DLQ write, fatal on failure), and on success forwards the ack of that position to the source,
     exactly as for any nack that arrives from downstream.
  3. The untrusted-marker case returns the fatal coded error from the same place, after the handlers are registered so the
     message is accounted for, and ends the run without recovery.
  4. The reject never enters the node chain after `SourceAckerNode`, so no processor or destination sees it.

  Because the ticket was taken before the nack, ack order across a reject is preserved by the existing semaphore, which
  is
  what the ordering test (PR 3) asserts: `[r1, x2, r3]` acks `p1, p2, p3` in order even when the DLQ write of `x2` is delayed.

### The three outcomes

| DLQ configuration | A reject record |
| --- | --- |
| Default: `builtin:log`, window 1, threshold 0 | The DLQ takes nothing. `source.record_rejected` is on the closed fatal list, so the pipeline degrades **once**, with the code, the connector, the position hash and the fix. The record stays unacked and replays on restart. No loop |
| Threshold above 0 | The record counts as one nack in the window. Written to the DLQ synchronously, then its position is acked, in order. If the window is exceeded: fatal, record not written, not acked |
| Window 0 (disabled) | Written to the DLQ, acked. Never stops the pipeline. The operator chose that, as for any nack |

`source.record_rejected` meets the entry rule for the closed list: the engine mints it from the marker (a plugin cannot
make
any other code fatal), and for a deterministic reject it recurs for the same bytes whatever the external systems do.
Obligation 1 above is what keeps a transient failure from being dressed up as one.

### Acks, positions and ordering

Take a batch `[r1, x2, r3]` where `x2` is a reject. `r1` and `r3` go through processors to the destination. `x2` goes to
the DLQ. They finish in any order. Positions are released to the source **in position order**: `p1`, then `p2` after the
DLQ write of `x2` has been acknowledged by the DLQ connector, then `p3`. If the DLQ write is slow, `p3` waits, and the
wait is bounded by the ack backlog bound (#3446). If it fails, the run is fatal, `p1` is acked, `p2` and `p3` are not,
and on restart the source resumes after `p1`, produces `x2` and `r3` again, and `r3` is delivered twice: at-least-once,
invariant 3.

- A crash after the DLQ write and before the ack replays `x2`, so the DLQ holds the same record twice, with the same position
  and code. That is the same duplicate semantics every DLQ write has.
- The source plugin hears about `p2` only after Conduit's own position write has flushed (Guarantee 1). A Postgres slot
  does not advance past a reject until then.
- The reject's own position must be non-empty. An empty one is already refused as fatal by `validateAckPositions` in
  `Worker.Nack` (guard `funnel-nack-rejects-empty-position`), so a connector that emits a reject without a position halts
  the pipeline instead of wiping the stored position.
- Ordering (invariant 4) holds for what is delivered: records after a reject keep their order among themselves. What the
  destination lacks is the rejected event itself. For CDC that means a destination can miss one intermediate change to a
  key while receiving later ones. That is the nature of any DLQ and is why the default is to halt. The DLQ copy has the
  bytes for a replay once the replay verbs exist.

### Invariant 6, and the DLQ record

The DLQ record is the existing shape: `Position`, `Operation = create`, `After` holding the whole record as a map, plus
`conduit.dlq.nack.error` (`source.record_rejected: <connector code>: <reason>`) and `conduit.dlq.nack.node.id` (the source
connector's ID). The raw bytes ride inside the record map unchanged, and the connector's `conduit.source.reject.*` keys
are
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
  recovery with its own cause, `source_read_error`, so the `max-same-record-retries` bound applies to it too. That
  changes a design that is already signed off and an open PR, so it is open decision 4, not part of this document's
  build.

### Interaction with the shared arch-v2 DLQ (#3508)

A reject enters through `DLQ.Nack`, so it uses the pipeline-wide window and the one `writeMu`. In an N-source pipeline each
`Worker` nacks its own source's rejects and acks only its own source. The nack from the source task is not made inside the
shared destination's `sharedMu`, so the documented order `sharedMu` then `writeMu` is unchanged, and `writeMu` is still
never
held while taking another lock. That is a claim from code reading of `doTask` and `DLQ.Nack`, not a run; PR 2 tests it with
several sources, a shared destination and concurrent rejects and destination nacks.

### Compatibility, and what the engine enforces

The metadata form is additive and every existing pipeline is unchanged. **This is not a protocol change.** It is a
convention in opaque metadata, and nothing about `conduit-connector-protocol`, `opencdc.v2.Record` or the SDKs is
altered, so the "never change the protocol without a versioning discussion" rule is not triggered by this document. Its
limit is real: a convention is not a contract. The follow-up is Alternative B, a typed field on the record with
negotiation through the protocol version, which gives a real handshake, lets standalone connectors use rejects, and
replaces the engine's allowlist. That is a separate design and a separate versioning discussion.

The hazards of a convention, and how each is closed:

- **Spoofing.** The engine does not trust the key from a source because the key is present. Only a connector served by
  the built-in registry and on the closed reject-capable list can produce a reject, and the same key from any other
  source stops the run with `source.reject_marker_untrusted`. Metadata derived from data (Kafka headers, tags) therefore
  cannot divert a valid record to the DLQ and ack it past the destination. The built-in Kafka connector is not on the
  list. By its own documentation (`conduit-connector-kafka@v0.18.0/connector.yaml:18-21`, read, not run) a header is
  emitted as `kafka.header.<key>`, so a header named `conduit.source.reject.code` becomes
  `kafka.header.conduit.source.reject.code`, not the marker. Both layers apply independently: the prefix, and the
  allowlist.
- **A standalone plugin that takes a built-in's name.** A standalone binary registered as `postgres` serves an
  unprefixed `postgres` pipeline because the standalone registry is tried first. It is untrusted because trust keys on
  the registry that produced the dispenser, not on the name, so its marker ends the run with
  `source.reject_marker_untrusted`. The same applies to a standalone plugin that reports a built-in's specification
  name.
- **Capable connector relaying data.** A listed connector must strip reserved keys from data-derived metadata
  (obligation 5), and the acceptance suite checks it.
- **Standalone connector on an older engine.** An older engine does not know the marker and would deliver the record as
  data. Standalone connectors are not allowed to emit rejects, the SDK helper is not published as supported API, and a
  standalone build of a listed connector does not declare the setting, so the setting is refused at `Configure` by
  commons' unrecognized- parameter validation (`conduit-commons@v0.14.0/config/config.go:89-112`, read, not run). A
  third party that emits the key anyway is not protected on an old engine; on a new engine it is stopped. This residual
  is outside what an engine-side check can close, and it is why standalone adoption waits for B.
- **New built-in connector on an old engine.** Impossible: built-in connectors ship in the engine, so they move
  together, and a downgrade makes the setting unrecognized, so the pipeline refuses to start (fail closed).
- **A producer halting a pipeline.** Where a non-listed source copies a data-derived key onto the reserved name (not the
  case for Kafka per above), the fatal error makes it possible for an upstream producer to halt the pipeline. That is
  the safe direction (nothing is diverted or skipped) and is the deliberate trade, listed in the failure modes.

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
| Marker on a record from a standalone or unlisted source | Fatal `source.reject_marker_untrusted`, not delivered, not acked, no recovery. A spoof cannot divert a record to the DLQ and ack it | coded error, `Degraded` |
| Upstream data produces the reserved key through a listed connector | The connector strips it (obligation 5); the acceptance case injects it on every metadata path | SRC-REJ-5 |
| Upstream producer makes an unlisted source emit the key | Halts the pipeline, the safe direction; the built-in Kafka source prefixes headers (`kafka.header.`), so it is not exposed by reading its documentation | coded error |
| Classic: marker nacked before the handlers exist | Not possible by construction: classification and nack are in `SourceAckerNode` after `registerNackHandler` | PR 3 test, guard |
| Reject with a position coarser than one event | Would let an ack skip undelivered records. Prevented by the contract and the per-connector acceptance case, and the connector halts instead when it cannot give a fine position | SRC-REJ-2 |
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
- Nothing changes for an existing pipeline until a connector's opt-in setting is enabled, and no connector has one until
  PR 5.
- Upgrade test: N runs a pipeline with a DLQ and state, upgrade to N+1, the pipeline resumes; then enable the setting, produce
  a reject, kill the process mid-DLQ-write, and verify replay.
- Rollback with the setting enabled: downgrading the engine downgrades the built-in connector, which then refuses the
  unknown setting at start (fail closed). The release notes say: remove the setting before a downgrade if you want the
  pipeline to start on the older engine, and halting instead of rejecting is the older behavior. A DLQ that already
  holds rejected records keeps them, in the existing record shape.
- Rolling back only this feature's engine code with the connector setting unset is a revert and changes nothing for the
  data path.

## Observability

- `conduit_source_rejected_records_total{pipeline, connector, code}`. Cardinality rule above.
- The existing `conduit_dlq_records_total` and `conduit_dlq_errors_total` already cover the DLQ write.
- The pipeline's degrade message carries `source.record_rejected`, the connector ID, the code, the position hash (not
  the position), the config path `/pipelines/<id>/dead-letter-queue` and the suggestion: "set `window-nack-threshold`
  above 0 with a DLQ plugin to set rejected records aside, or fix the source data or connector settings".
- `conduit pipelines inspect` shows the last reject (code, hash, time), with `--json`.
- Runbook `docs/operations/source-record-rejected.md`: symptom (pipeline `Degraded` with the code, or the reject counter
  rising), diagnosis (the DLQ record's `conduit.source.reject.*` metadata and the raw bytes), remediation (fix the
  source data or setting and restart, or configure a DLQ and restart).
- An alert on any increase of the reject counter, and a second on the reject rate against the window.

## Test plan

Every test below is verified to fail without the change and pass with it where that applies; tests on both engines run
with `-race`.

- **Ack order and the DLQ.** `[r1, x2, r3]` with the DLQ write of `x2` delayed: `p3` is not released before `p2`. A DLQ
  write that fails: `p1` only is acked. Fault injection with the existing mock plugins
  (`DestinationPluginWithRejectAll`-style for the DLQ).
- **Default DLQ.** A reject degrades the pipeline once with `source.record_rejected` and the pipeline does not enter `Recovering`.
  Run on both engines and compared with the reproduction above, which loops.
- **Threshold above 0 and window 0.** Counted, written, acked; window overflow is fatal; position hash in the error,
  never the raw position (`NoRawPositionLeaks`-style test as in #3521).
- **Shared DLQ.** N sources with concurrent rejects and destination nacks: window is pipeline-wide, writes never overlap
  (`TestDLQ_ConcurrentNacksNeverOverlapWrites`'s pattern), each source acks only itself.
- **#2997 interplay.** A DLQ-taken reject counts as progress in the #3521 tracker; an unmarked read failure is unchanged.
- **Property** (`pgregory.net/rapid`): random sequences of records and rejects with random acks and crashes: no reject
  is ever acked before its DLQ write, positions are monotonic, every position is either delivered or DLQ'd by the end,
  order of the delivered records is preserved.
- **Chaos** (`tests/chaos`): `SIGKILL` mid-batch containing a reject, mid-DLQ-write, and between the DLQ write and the
  ack, on a real position store; verify invariants 1 to 7 on recovery and that the DLQ holds every reject at least once.
- **Upgrade and downgrade.** As above, including the downgrade refusal.
- **Fuzz**: the reject contract parser (code pattern, version, sizes) with a seed corpus, in the repo's native Go
  fuzzing, short in CI and long on the nightly. The raw bytes are never parsed, so there is no payload fuzz target.
- **Name collision, both engines (`TestRejectMarker_StandalonePluginNamedPostgres_IsUntrusted`).** A real
  standalone-registry plugin registered as `postgres`, a pipeline configured with the unprefixed `plugin: postgres`, the
  plugin emits a record with the marker: the run ends with `source.reject_marker_untrusted`, nothing delivered, nothing
  acked, no `Recovering`. Variants: the prefixed `standalone:postgres`; a standalone plugin whose reported specification
  name is `builtin:postgres`; and the same pipeline with the standalone plugin removed, where the built-in serves it and
  the marker is honored. The provenance carrier survives `DispenserWithCleanup`
  (`TestDispenser_ProvenanceSurvivesCleanupWrap`). Guard `reject-trust-keyed-on-serving-registry`, killed by a mutant
  that matches on the name.
- **Trust enforcement, both engines.** The marker from a standalone source, from a built-in source not on the list, and
  with an unknown version: each ends the run with `source.reject_marker_untrusted`, nothing delivered, nothing acked, no
  `Recovering`. The marker from the listed source is honored. A processor that sets the key changes nothing. Guard
  `reject-marker-trusted-only-from-listed-builtin`.
- **Classic handler.** `[r1, x2, r3]` through the real `SourceAckerNode` with the DLQ write of `x2` delayed: acks arrive
  `p1, p2, p3`; a DLQ write failure acks `p1` only; the same test fails if the nack is moved back into `SourceNode` (it
  hits `no nack handler`). Guard `classic-reject-nacked-in-source-acker`.
- **Acceptance** (`SRC-REJ-*` in suite v2): a deterministic bad event produces a reject at the right position
  (SRC-REJ-2: strictly between its neighbours, resume yields the next undelivered event; SRC-REJ-5: reserved keys
  injected through every data-derived metadata path never reach the engine as a marker); a transient fault produces an
  error, not a reject; replay after restart gives the same reject; no truncation; no record data in the reason.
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
| Kafka source emits headers as `kafka.header.<key>` | Read `conduit-connector-kafka@v0.18.0/connector.yaml:18-21`, the version pinned in `go.mod` | Documented behavior, read not run: UNVERIFIED by execution; PR 2 runs it against a real broker before relying on it |
| Classic nack in `SourceNode` hits no handler | Read `source_acker.go:73-77` and `message.go:231-233` at `origin/main`, per the review | Confirmed by reading; the PR 3 test is the run |
| An engine without this feature delivers a reject record as data | By construction (metadata is opaque to it) | Not run |

## Effort estimate

Unit: agent-days, on the #3529 model so it compares with the other designs: 0.25 days per review round, 4 rounds for
Tier 1 and 1 for Tier 2, build time separate. This replaces the earlier 0.4-per-round pricing and the earlier total of
25.05.

| PR | Scope | Tier | Build | Review | Total |
| --- | --- | --- | --- | --- | --- |
| 1 | This design doc (already written; counted for comparison) | 2 | 2.00 | 0.25 | 2.25 |
| 2 | `rejectmark` package and trust table, registry provenance carrier in `newDispenser` and its wiring on both engines, codes (`source.record_rejected` on the closed fatal list, `source.reject_marker_untrusted`), arch v2 path, ordering, shared-DLQ, trust, name-collision and #2997 tests, Kafka-header run on a real broker, guards, hot-path measurement | 1 | 5.00 | 1.00 | 6.00 |
| 3 | Classic engine: classification and nack in `SourceAckerNode` after the handlers, ordering and failure tests, guard | 1 | 2.50 | 1.00 | 3.50 |
| 4 | Acceptance cases `SRC-REJ-*` including position granularity and reserved-key stripping, and an internal (unpublished) SDK helper | 1 | 2.50 | 1.00 | 3.50 |
| 5 | Postgres connector as first adopter: classify each decode path, position granularity, key stripping, opt-in setting, reject-capable list entry, real-server tests | 1 | 3.00 | 1.00 | 4.00 |
| 6 | Chaos, upgrade, downgrade and property tests | 1 | 2.00 | 1.00 | 3.00 |
| 7 | Runbook, error code docs, `llms.txt`, `conduit.io` docs, changelog, guarantees page | 2 | 1.00 | 0.25 | 1.25 |
| | **Total** | | | | **23.50** |

Build 18.00, Tier 1 review 5 x 4 x 0.25 = 5.00, Tier 2 review 2 x 0.25 = 0.50. **Without PR 1 (done): 21.25.**

Sequence: 2 first; 3 and 4 in parallel after it; 5 after 2 and 4; 6 after 5; 7 beside 6. About 16.5 agent-days on the
critical path (2, 4, 5, 6: 6.00 + 3.50 + 4.00 + 3.00; 7 runs beside 6). Target v0.23 for PR 2 and 3 only if the open
decisions are settled in the first days of the cycle; the first adopter (PR 5) is realistically v0.24.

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

1. **Metadata convention now, with engine-enforced built-in-only trust, or wait for a typed protocol field.** Recommend
   the metadata convention with enforcement: the engine honors the marker only from built-in connectors on a closed list
   and treats it as a fatal coded error anywhere else. It is not a protocol change, it ships in v0.23 and v0.24, and it
   moves to a typed field later without changing semantics. A typed field is the follow-up and the only way standalone
   connectors can use rejects. Waiting for it leaves the source-side poison loop open for another cycle with nothing in
   return.
2. **Do rejects count in the same DLQ window as nacks.** Recommend yes: one pipeline-wide window, so "25 bad of the last
   30" means 25 bad records, whatever stage refused them. A separate window would be a second knob and a second config
   key.
3. **Both engines, or arch v2 only.** Recommend both, with the classic handler specified above (classification and nack
   in `SourceAckerNode`, after the handlers). Classic is the default until the flip in v0.24. The alternative is arch v2
   only, with the feature **refused on classic with a coded error** (`source.reject_unsupported_engine`) at pipeline
   start when a connector's reject setting is on, saving about 3.7 agent-days (PR 3) and leaving classic users with the
   loop. If you prefer that, say so and PR 3 becomes a small refusal.
4. **Extend the #2997 counter to unmarked source read failures.** Recommend yes, as a follow-up to #3521 with its own cause
   `source_read_error`, because the loop reproduced above is the same defect from the other side and stays unbounded
   otherwise. It changes a signed-off design and an open PR, so I am not folding it in.
5. **Add `source.record_rejected` to the closed fatal list.** Recommend yes. It meets the entry rule: the engine mints
   it from the marker, and for a deterministic failure it recurs. The alternative is to leave the default DLQ looping on
   it, which is the bug.
6. **A producer can halt an unlisted source that copies data onto the reserved key.** Recommend accept (safe direction,
   and not the case for Kafka by its documentation). The alternative is to strip the reserved keys in the engine for
   non-listed sources, which silently edits records and is not recommended.
7. **First adopter and order.** Recommend Postgres CDC first, because it has the marker precedent and the reserved `dlq`
   policy, then MySQL, then the file and S3 sources for malformed lines. The Kafka source passes bytes through and decodes
   nothing, so decode failures there are processor nacks and the existing DLQ already covers them.
8. **Does drift get a `dlq` policy.** Out of scope here. The drift marker halts today and `dlq` stays reserved. It has
   its own questions (a schema change is not one bad record), and the roadmap's "engine-wide schema contracts and drift
   policy" item in v0.24 is where it belongs.

## Related

- `20221028-dead-letter-queue.md` (destination and processor DLQ, which this extends to the source)
- `20261202-poison-record-recovery-bound.md` and #3521 (the recovery bound; a DLQ-taken ack is progress), #2997
- #3508 and `20260801-archv2-multiconnector-nsource.md` (one shared DLQ per pipeline on arch v2)
- `20261202-engine-fatal-dlq-codes.md` and `pkg/lifecycle/enginefatal/enginefatal.go` (the closed fatal list and its
  entry rule)
- `20261015-processor-input-isolation-for-dlq.md` (DLQ records stay faithful)
- `20261130-bounded-source-ack-backlog.md` (the bound on acks waiting for a slow DLQ write)
- `docs/architecture/guarantees.md` (Guarantees 1 and 4), `20261013-acceptance-suite-v2.md` (the `SRC-*` contract)
- `conduit-connector-postgres` `source/logrepl/drift_policy.go` (marker record and reserved `dlq` policy)
- `20260723-partition-claims-protocol.md` (protocol versioning discipline that option B must follow)
