# Durable LastActiveConfig before a connector plugin opens

Issue: [#3813](https://github.com/ConduitIO/conduit/issues/3813). Risk tier 1 (data path: what a source plugin is
told before it decides where to start reading).

## Problem

`Source.Open` and `Destination.Open` decide which lifecycle event to deliver from one stored field,
`Instance.LastActiveConfig`. No LastActiveConfig means the connector is new and gets "created". Different from
`Config` means "updated".

Until this change, Open delivered the event, queued the instance with the persister and opened the plugin straight
away. The persister writes on its 1 s timer (or at 10,000 queued positions), so for up to a second the plugin was
open, and reading, while the store still said "never started". A `kill -9` in that window made the next start
deliver "created" again.

Connectors read "created" as "first run ever":

- The Kinesis source (`conduitio-labs/conduit-connector-kinesis#658`, merged) sets `firstRun` in `LifecycleOnCreated`.
  With `startFromLatest: true` and no position, a first run starts at the tip of every shard; any later start with
  no position is refused. A second "created" turns the refusal off, and the restarted source starts at the tip
  again: every record read but not acked, and every record written while Conduit was down, is skipped. The loss is
  unbounded in size (invariant 3).
- Vitess (`conduitio-labs/conduit-connector-vitess#186`) asks the same first-start question.

The issue also says the Postgres source creates its replication slot in `LifecycleOnCreated`. It does not: at
`ConduitIO/conduit-connector-postgres` HEAD (checked 2026-12-21, `source.go`), the only lifecycle method it
implements is `LifecycleOnDeleted`; the slot is created in `Open`. Postgres is not affected by a repeated
"created".

A second, older gap has the same effect. A source with a stored position and no LastActiveConfig gets "created" on
its next start. That state exists today in three ways:

1. Connectors stored by Conduit before lifecycle events existed (the pre-v0.4.1 record format has no
   LastActiveConfig; `Store.migratePre041` carries the position over without one).
2. Connectors whose plugin did not implement lifecycle events: an `Unimplemented` answer is ignored for backwards
   compatibility, but Open then does not mark the config active, so LastActiveConfig stays empty for good. When
   the plugin is upgraded to one that implements "created", it gets "created" with a position behind it.
3. Sources whose position was imported (Kafka Connect migration offsets, Debezium offset import) rather than
   produced by a run.

## Constraints

- Invariants 3 and 7: a `kill -9` at any instant must not lose records. "Created" after the plugin read anything
  is a loss for any connector that treats it as a first start.
- Fail closed (October 2026 rules): where Open cannot tell whether a connector is new, it stops with a coded error.
- No change to the stored record format. `LastActiveConfig` already exists and is already written.
- No steady-state cost: the extra write happens only when a lifecycle event is delivered (create, config update) or
  a backfill is needed (once per affected connector).

## Decision

### 1. LastActiveConfig is durable before the plugin opens

When Open delivers a lifecycle event, it marks the config active, queues the instance with the persister, forces a
flush, and waits for that connector's own write outcome (`Instance.persistActiveConfig`). Only a committed write
lets Open go on to the plugin's `Open`. A failed write, Open's context ending first, or the bound passing fails
Open: the plugin is torn down without being opened. A write that failed puts the in-memory LastActiveConfig back to
what the store holds, so the next Open in the same process repeats the event and the write instead of skipping both.

Order on the path, for both sources and destinations:

```text
Configure -> lifecycle event -> LastActiveConfig committed -> plugin Open -> Run
```

A crash before the commit repeats the event on the next start, but the plugin was never opened, so it has read
nothing and the repeated "created" is still a first start. A crash after the commit cannot repeat it.

The whole write (`Persist`, the `Flush`, and the wait for this connector's commit) runs in its own goroutine, and
Open waits for it, for its context, or for `DefaultActiveConfigPersistTimeout` (30 s), whichever comes first. The
bound has to cover `Persist`, not only the commit: `Persist` takes the persister's lock, and on a hung store a
`Flush` holds that lock while it waits behind the flush that hangs, so a `Persist` called inline would block with
no bound while Open holds the instance's write lock (which Stop and the API's plugin calls also take). `main` called
`Persist` inline the same way, so this also fixes a hang that predates this change.

A write that outlives Open's bound keeps running, and memory follows the store:

- The new LastActiveConfig stays in memory while the write is in flight. It is the value the write stores if it
  lands, so the snapshot the persister takes whenever it gets its lock is never stale. Only the write itself, once it
  has failed, puts the previous value back (and only if nothing replaced it).
- While the write is in flight the connector refuses to start (a start would see LastActiveConfig already set,
  deliver no event and open the plugin with nothing durable) and to be deleted, even with force (the late write
  would put the deleted record back). Both refuse at once with `connector.state_persist_failed` and work again when
  the write ends.

The flush runs on a detached context, as `Teardown`'s does: it carries other connectors' writes, and a context that
ends would fail theirs on a store that honours it (`TestSource_Teardown_CanceledCtxDoesNotFailSharedBatch`). The
write's goroutine lives as long as the store keeps it waiting, as in `WaitPendingWritesContext`.
`LastActiveConfig` is read and set in one `dataMu` critical section.

The write goes through the persister, not around it: the persister serializes flushes (`triggerFlush` waits for the
running one), so an older snapshot of this instance can never land after the new one. The flush uses a detached
context, as `Teardown` does, because it carries other connectors' writes too.

"Updated" follows the same path, so a crash cannot deliver the same update twice either.

### 2. A source with a stored position is not new

When a source has no LastActiveConfig, Open looks at its stored state before delivering anything
(`sourceHasStoredProgress`):

| Stored state | Decision | Why |
| --- | --- | --- |
| none | new: deliver "created" | the plugin opens with no position, which is what a first start is |
| `SourceState` with an empty position | new: deliver "created" | same: the plugin opens with no position |
| `SourceState` with a non-empty position | existing: no event, backfill LastActiveConfig with the current config | the plugin opens at that position, so it is not a first start |
| anything else | refuse with `connector.lifecycle_state_unknown` | cannot tell; never guess |

A source whose Config has no settings map gets no lifecycle event at all (both configs are nil), so there is no event
to replace and nothing is backfilled or written for it. Its stored state is still checked: an unknown type refuses the
start whatever the settings are. The plugin is also opened only at a position read from a `SourceState`; reading the
position no longer asserts the type (which panicked the engine on any other type) and refuses with the same code.

The rule is "the plugin will open with a position" because that is the question a connector's first-start logic
asks, and the engine knows the answer exactly. It is the same test provisioning uses to decide whether a plan
drops a position (`hasStoredPosition`).

The backfill is written with the same synchronous path, before the plugin opens, and logs one info line. The
connector's `LifecycleOnDeleted` now runs on delete (it used to be skipped for these connectors, because delete
reads LastActiveConfig and found none), so for example a Postgres source with `logrepl.autoCleanup` drops its slot
on delete as it would for any other source.

Destinations are not backfilled: Conduit stores no progress for a destination (`DestinationState` is never
written by a running destination), so there is no evidence to decide on. A destination with no LastActiveConfig
gets "created" as before. See open questions.

## Alternatives

**A. Write LastActiveConfig before delivering the event.** Simpler ordering, but a crash between the write and the
event means "created" is never delivered. Connectors that set up in "created" would skip it, and Kinesis would refuse
every start (no "created", no position). That trades a data-loss bug for a permanent start refusal that needs an
operator. Rejected.

**B. A two-phase marker (`created: pending` / `created: done`) in the stored record.** Lets the engine tell "event
delivered, plugin never opened" from "plugin opened". It changes the stored format (migration, upgrade and
downgrade tests), and buys nothing over the chosen order: before the plugin opens, a repeated event is harmless.
Rejected.

**C. Write the record directly with `Store.Set`, bypassing the persister.** Avoids waiting for a shared flush, but a
pending persister write of the same instance from an earlier run (for example after a `Teardown` whose flush wait
timed out) could land after it with an older snapshot. Going through the persister keeps one writer per instance.
Rejected.

**D. Fix it in each connector (make "created" idempotent).** Every connector that asks the first-start question
would need its own marker outside Conduit; the engine owns the lifecycle contract, so the engine fixes it once.
Rejected.

## Failure modes

| What happens | Effect | Shows up as |
| --- | --- | --- |
| `kill -9` before the event returns | next start delivers the event again; nothing was read | nothing; expected |
| `kill -9` after the event, before the commit | same: event repeated, plugin never opened | nothing; expected. Tested by `TestSIGKILL_AfterOpen_OnCreatedNotRedelivered` (kills after the first read; fails on `main`) |
| `kill -9` after the commit | event not repeated | `TestSIGKILL_AfterOpen_OnCreatedNotRedelivered` |
| the write fails | Open fails with `connector.state_persist_failed`; plugin torn down unopened; memory put back; pipeline error recovery retries, delivering the event again before Open | pipeline `recovering`; runbook `connector-state-write-failures.md` |
| Open's context ends while waiting | as for the bound below | the start error |
| the store is slow | Open waits for one commit (and any flush already running) | start latency; `conduit_persister_commit_seconds` |
| the store hangs, including behind an earlier hung flush that holds the persister's lock | Open waits at most `DefaultActiveConfigPersistTimeout` (30 s), or until its context ends, then fails with `connector.state_persist_failed` without opening the plugin. The bound covers `Persist` too (`TestSource_Open_ActiveConfigWaitBoundedBehindHungFlush`: three Opens behind one hung flush, each returns in its bound; before, the third hung) | the start error; the stalled persister |
| a start or delete while the write is still in flight | refused at once with `connector.state_persist_failed`, a forced delete included (force skips the plugin's hook, never this check; `Service.Delete` returns the refusal before its force branch, `TestService_Delete_ForcedWhileActiveConfigWritePending_Refused`); works again once the write ends. Refusing rather than waiting keeps the API call short; the write is bounded by the store, so a retry succeeds once it ends | the error; `TestSource_Open_RefusedWhileActiveConfigWritePending`, `TestInstance_Close_RefusedWhileActiveConfigWritePending` |
| the write lands after the bound | memory already holds that value: the next start delivers no event and opens the plugin; a delete delivers "deleted" (the plugin got "created", so its cleanup runs) | `TestSource_Open_RefusedWhileActiveConfigWritePending`, `TestInstance_Close_RefusedWhileActiveConfigWritePending` |
| the write fails after the bound | the write puts the previous value back; the next start delivers the event again before the plugin opens | `TestSource_Open_LateWriteFailurePutsMemoryBack` |
| a start between the delete's check (`Instance.Close`) and the record's removal | refused with `connector.deleting`: Close marks the instance as deleting in the same critical section that checks for an in-flight write, so no write can start after the check and bring the record (and its settings) back. A failed delete clears the mark; a rolled-back delete (`Service.Restore`) clears it | the error; `TestInstance_Close_ThenOpen_RefusedAndNothingStored`, `TestService_Delete_FailedOrRolledBackLeavesConnectorStartable` |
| the store never recovers | the connector stays refused (start and delete) until Conduit restarts; it never opens without a durable record | the refusals |
| a connector update through the API while the write is in flight | the late write stores the instance as it is when the persister takes its snapshot; an update written in between can be overwritten by that snapshot. This is the same exposure every asynchronous persister write already has (Ack, and the lifecycle write on `main`) and is not changed here | none |
| other connectors queued in the same batch | flushed earlier than their timer | nothing; earlier durability only |
| stored state of unknown type with no LastActiveConfig | Open refuses | `connector.lifecycle_state_unknown`, runbook `connector-lifecycle-state-unknown.md` |
| backfilled source whose config changed since its position was written | no "updated" event: there is no previous config to send | the info log line at the backfill |
| a plugin that answers `Unimplemented` | unchanged: no write, LastActiveConfig stays empty; once it has a position, the next start backfills | none |

A repeated "created" before the plugin opens was already possible (a failed Open retried by error recovery), so
connectors must tolerate it; this change makes it the only kind of repeat.

## Upgrade and rollback

No stored format changes. The first start on this version:

- writes LastActiveConfig for connectors that get an event, as before, but synchronously;
- backfills LastActiveConfig for sources that have a position and none, without an event.

Rolling back to an older version reads the same records. A backfilled source then looks like any source that has
run before (LastActiveConfig equals Config), so the older version delivers no event either. The upgrade test is
`TestSource_Open_Pre041ConnectorWithPosition_Backfills`: a pre-v0.4.1 record with a position goes through the store
migration, starts without "created" at its position, stores LastActiveConfig, and starts again after a reload with
no event.

## Observability

- Open fails with a coded error (`connector.state_persist_failed` wrapped as "could not durably record the
  connector's active config before opening the plugin", or `connector.lifecycle_state_unknown`).
- One info log line per backfill.
- The extra commit is visible in `conduit_persister_commit_seconds`.

No new metric: a backfill happens once per connector, and a failure already stops the start with a coded error.

## Tests

- `tests/chaos`: `TestSIGKILL_AfterOpen_OnCreatedNotRedelivered` (fails on `main`: "created" delivered twice).
- `pkg/connector/lifecycle_config_test.go`: durable before plugin Open (source "created" and "updated",
  destination "created"), write failure retried on the next Open, the bound on a hung store (behind a hung flush),
  refusals while a write is in flight, a late write failure, a concurrent writer under `-race`, backfill, empty
  position, unknown state type, the decision table, and the pre-v0.4.1 upgrade path (a binary-level run is #3815).
- Guards (`// guard:`), each killed by `tools/guardmut`: `connector-source-lifecycle-config-durable-before-open`,
  `connector-destination-lifecycle-config-durable-before-open`, `connector-source-lifecycle-backfill-skips-created`,
  `connector-source-lifecycle-unknown-state-fails-closed`, `connector-active-config-restored-on-failure`,
  `connector-active-config-wait-bounded`, `connector-source-open-refuses-unknown-state`,
  `connector-source-refuses-pending-active-config`, `connector-destination-refuses-pending-active-config`,
  `connector-close-refuses-pending-active-config`, `connector-active-config-refused-while-deleting`,
  `connector-delete-force-does-not-skip-pending-write`.

## Open questions

1. Destinations have no stored progress, so a destination created before lifecycle events (or by a plugin without
   them) still gets "created" when its plugin gains the hook. A destination whose "created" is destructive (drop
   and recreate a table) would lose data. None of the ConduitIO or conduitio-labs destinations is known to do that;
   an engine-side "has this destination ever written" marker would need a format change.
2. Kinesis refuses a start with no "created" and no position. If Open's context ends after the write was queued
   and the write lands, the next start refuses, and the operator has to reset the connector. This was already true
   when "created" was delivered and the plugin's Open then failed.

## Related

- `docs/design-documents/20230228-connector-lifecycle-methods.md` (the lifecycle events and LastActiveConfig).
- `docs/design-documents/20261202-durable-state-commits.md` (what a committed persister write guarantees).
- `conduitio-labs/conduit-connector-kinesis#658` (where the gap was found).
