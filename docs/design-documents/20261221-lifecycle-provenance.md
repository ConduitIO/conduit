# Recording every source start, and refusing sources whose start history is unknown

Issue: [#3816](https://github.com/ConduitIO/conduit/issues/3816). Risk tier 1 (data path: what a source plugin is
told before it decides where to start reading). Follows
[`20261221-durable-last-active-config.md`](20261221-durable-last-active-config.md) (#3813, #3814).

Decision for the existing connectors: DeVaris, 2026-12-21, "Fail closed".

## Problem

A source gets the "created" lifecycle event when it has no `LastActiveConfig`. Since #3814 a source that also has
a stored position is treated as existing (its `LastActiveConfig` is backfilled, no event). A source with neither
still gets "created", even when it ran before. Connectors read "created" as "first start ever":

- Kinesis v0.3.0 with `startFromLatest: true` starts at the tip of the stream: every record written since the
  pipeline really started and never acked is skipped, without bound. Its own guard (`kinesis.start_position_lost`)
  does not fire, because the start looks like a first start. With `startFromLatest: false` it re-reads what is still
  in the stream and silently loses what expired.
- Vitess v0.2.1 asks the same question (`vitess.source.start_position_lost`): with `snapshot: false` it starts from
  the present.

A source that ran but has neither a position nor a `LastActiveConfig` exists in two ways:

1. A Conduit version without lifecycle events created and ran it, and no record was acked.
2. Its plugin answered the lifecycle call with `Unimplemented`. Conduit then wrote no `LastActiveConfig`
   (`triggerLifecycleEvent` returned "not triggered"), and no record was acked. A later plugin that implements the
   events gets "created".

Neither connector can detect it: its only state is the position, and the position is empty. The engine is the only
place that knows whether it started the connector, and it did not write that down.

The issue says the Postgres source creates its replication slot in `LifecycleOnCreated`. It does not:
`ConduitIO/conduit-connector-postgres` at `b57b2cc` (v0.28.4, checked 2026-12-21, `source.go`) implements only
`LifecycleOnDeleted`, and the slot is created in `Open` (`source/logrepl/internal/subscription.go`). Postgres is
still affected by this change in one way: as a connector built on the SDK, whose default `LifecycleOnCreated`
returns nil, a Postgres source created by an older version with no position and no recorded start is refused like
any other.

## Constraints

- Invariants 3 and 7, and the October 2026 rules: a gap that can drop records is fixed or fails closed with a coded
  error. "Document and defer" is not available.
- A new pipeline's first start must still get "created", and once: connectors set up on it.
- Stored format changes must be readable by N+1 and must survive a downgrade (N reads what N+1 wrote).
- No connector protocol change (that needs the versioning discussion).
- No steady-state cost: at most one extra write per connector, at its first start.

## Decision

### Part 1: every start is recorded, except a config change the plugin answers with `Unimplemented`

`Source.activateConfig` and `Destination.Open` make `LastActiveConfig` durable before the plugin opens whenever it
differs from the config and the plugin acknowledged the change or the start is the first one, not only when an event
was delivered:

| Before the start | Plugin answer | `LastActiveConfig` after |
| --- | --- | --- |
| none, settings present | "created" handled | config (as before) |
| none, settings present | `Unimplemented` | config (**new**; was none) |
| differs from config | "updated" handled | config (as before) |
| differs from config | `Unimplemented` | unchanged, no write (as before; #3818 recorded the config here, #3832 put it back) |
| none, no settings map | no event | config, with the config's settings set to an empty map as well (**new**; was none) |
| equal to config | no event | unchanged, no write |

An "updated" answered with `Unimplemented` is not recorded (#3832). Recording it hid the change for good: after a
plugin downgrade, a config change from A to B and the upgrade back, the upgraded plugin compared B with B and never got
"updated A to B", so whatever its handler does for that change (for example releasing a slot or publication A named)
never ran. Keeping A only matters once a start has been recorded, so it cannot bring back "created". A plugin that
never implements the events gets one `Unimplemented` "updated" per start and opens with the current config as usual
(`TestSource_NeverLifecyclePlugin_ChangedConfig_StartsEveryTime`). A delete sends "deleted" with A, the config the
plugin last acknowledged, as it does for any change made since the last start.

A nil `LastActiveConfig.Settings` therefore means "never started" for any connector this version has looked after
since it was created. A connector with no settings is recorded with an empty map, because nil is the "never
started" value, and its config's settings become the same empty map in the same write (`persistActiveConfig`): an
older Conduit that read an empty `LastActiveConfig` next to a nil config would send "deleted" at the next start
(its `triggerLifecycleEvent` reads a nil new config as a delete), which can make a plugin drop what its position
depends on. A failed write puts both back. Later starts compare equal and get no event; a later config with
settings gets "updated", not "created". If the API later sets the settings to nil, this version compares them with
the recorded empty map as equal (`eventSettings`) instead of sending "deleted" at a start, which `main` did for any
connector whose settings were removed. The write uses the same synchronous, bounded path as #3814 and is done once
per connector.

### Part 2: sources whose start history is unknown fail closed

**The evidence.** `connector.Service.Create` sets `FirstStartPending` on every connector it creates, and the start
that records `LastActiveConfig` clears it in the same write (`persistActiveConfig`; a failed write puts it back).
It is positive, per-connector evidence that this version created the connector and has not started it. A connector
created by any other version (before the upgrade, or during a downgrade) does not have it.

**The rule.** At source start, a source with settings, no `LastActiveConfig`, no stored position and no
`FirstStartPending` is refused with `connector.lifecycle_provenance_unknown` (`FailedPrecondition`, fatal, so the
pipeline degrades instead of being restarted by the error recovery). "Created" is not sent, the plugin is not
opened, and nothing is written. The message names the connector, its plugin, pipeline and creation time, and the two
remedies; `ConfigPath` is `connectors.lifecycle.confirm-first-start`.

Unchanged: a source with a stored position is backfilled (#3814); a source with no settings gets no event and is
not refused (there is no "created" to withhold); state of an unknown type is refused with
`connector.lifecycle_state_unknown`; destinations (see open questions).

**Remedy 1: recreate.** Deleting the connector and creating it again through this version sets `FirstStartPending`,
so its first start is a genuine first start and gets "created". This is what an operator does when the source system
should be read as new (for Postgres: the old slot is gone or should be).

**Remedy 2: confirm.** `connectors.lifecycle.confirm-first-start` (flag `--connectors.lifecycle.confirm-first-start`,
repeatable; `CONDUIT_CONNECTORS_LIFECYCLE_CONFIRM_FIRST_START`; `conduit.yaml`) lists connector IDs the operator
confirms have never started. Such a source gets "created" on its next start, with a warning in the log; the start is
recorded, so the entry is inert afterwards and should be removed. `Init` logs a warning for every entry: one that
applies, one that names no connector, and one that has no effect. It is modeled on `logrepl.allowWALGap`: an
explicit, loudly named, per-target opt-in to the unsafe path, off by default.

Why Conduit configuration and not an API call or a connector setting:

- A connector setting is passed to the plugin, which rejects keys it does not know, and settings in the `conduit.`
  namespace are refused by design (`connector.reserved_setting`). Changing settings also changes what "updated"
  compares.
- An API call or CLI verb needs a protobuf change (API surface, generated gateway, OpenAPI) and a running server. It
  does not work for pipelines provisioned from files, whose connectors the API does not modify.
- The configuration works for both kinds of pipeline, works with the server down, is visible in
  `conduit config --json` (the `--json` surface), and is applied at a restart, which is when the operator acts on a
  degraded pipeline anyway. The refusal itself is in `conduit pipelines describe --json` (`state.error` starts with
  the code).

**Downgrade, then upgrade again.** An older version that runs on the store must not send "created" to a source this
version created and then lose the record of it. It would: v0.23.0 sends "created" when `LastActiveConfig` is nil and
writes `LastActiveConfig` asynchronously, through the persister batch (`pkg/connector/source.go:363-385` at v0.23.0),
after the plugin opened and read. A SIGKILL before that write leaves the store as it was, and on the upgrade back the
source would get "created" a second time. Nothing that version writes before the source reads can be detected
afterwards: it writes nothing at boot, its pipeline status write races the source's Open (classic) or follows it
(arch-v2, `announceRunning`), and it writes nothing for a start that never had a record acked.

So the record is written so that an older version can neither start a pending connector nor tell it "deleted".
While `FirstStartPending` is set, `Store.encode` writes `LastActiveConfig` as the connector's settings plus one key,
`conduit-internal.firstStartPending`, whose value is a malformed environment reference (`${conduit-internal: ...}`).
v0.21 to v0.23 see a `LastActiveConfig` that differs from the config and resolve it for the event
(`pluginSettings(oldConfig, useEvent)`, `pkg/connector/source.go:1364` at v0.23.0). A malformed reference fails that
resolution whatever `env.allow` says, so:

- a start fails before the plugin opens and before any event, with `config.env_ref_malformed`. `Configure` has run by
  then (`Source.Open` calls `configure` before `triggerLifecycleEvent`, `source.go:357-363` at v0.23.0), and the
  failed open tears the plugin down. That is harmless: in SDK v0.18 `Configure` only parses the settings and calls the
  connector config's `Validate`, and the SDK acceptance suite requires `Configure` then `Teardown` to succeed without
  leaks, because Conduit does exactly that when a connector is created (`TestSource_Configure_Success`). The `Validate`
  of every bundled connector (file, generator, kafka, log, postgres, s3) only parses and checks values; the file
  connector's also `os.Stat`s its path. None writes anything outside the process. Kinesis and Vitess, the other
  connectors with lifecycle hooks, were not re-read for this; their hooks are `OnCreated`, which never runs here.
- a plain delete is refused with `connector.delete_hook_unresolvable` (`checkDeleteHook`, `delete_force.go:80-112`,
  called from `Service.Delete` at `service.go:343`, both at v0.23.0; v0.21.0 and v0.22.0 have the same check). The
  connector stays. A forced delete, `DELETE /v1/connectors/{id}?force=true` (gRPC `DeleteConnectorRequest{id, force:
  true}`; v0.23.0 has no CLI or MCP command that deletes a single connector), deletes it, skips the plugin's deletion
  hook and sends no "deleted", so a Postgres source drops no slot. A pipeline that holds such a connector is deleted
  after its connectors are force-deleted. A file-provisioned connector cannot be deleted through the API, and removing
  it from its file is refused with the same code (v0.23.0 `docs/operations/connector-delete-hook.md`); upgrade back to
  v0.24 to remove it.

The key sits outside the reserved `conduit.` namespace on purpose: those versions strip reserved keys before resolving,
which would remove the poison. This version's `Store.decode` turns the stored value back into "no `LastActiveConfig`"
when `FirstStartPending` is set or the key is present, because an older version that rewrites the record (an API
update) drops `FirstStartPending` but keeps the key, and it cannot have started the connector. This version treats the
key as reserved (`isReservedSetting`): it is stripped from lifecycle-event settings, so no plugin sees it, and refused
in user settings at create, update and configure, because a user-set key would make a started connector read as
pending. A pending source therefore gets "created" at most
once in total, from this version, which records it synchronously before the plugin opens
(`TestUpgrade_DowngradeStartKilledThenReupgrade_CreatedOnce`, `TestStore_FirstStartPending_OlderVersionRefusesStart`,
`TestStore_FirstStartPending_OlderVersionDeleteNeedsForce`,
`TestStore_FirstStartPending_FlagDroppedByOlderVersion_StillPending`, `TestPluginSettings_StripsFirstStartPendingKey`).

The cost is on the older version: a source created on this version and never started cannot be started there. The
operator upgrades again or recreates the connector on the older version. No record is skipped.

An earlier revision stored a plain copy of `Config`, so that an older version sent no event at all. A delete on the
older version then sent "deleted". The Postgres source acts on "deleted" by terminating the holder of the slot named
in its settings and dropping it. With the default name `conduitslot`, that can be another connector's slot
([`ConduitIO/conduit-connector-postgres#557`](https://github.com/ConduitIO/conduit-connector-postgres/issues/557);
the engine-side duplicate check is #3822). The malformed reference closes that path for pending connectors. It
does not change it for started ones, where it predates this change.

**Roll back only to v0.21 or later.** v0.20 and older do not resolve the previous settings for an event. They see the
stored `LastActiveConfig` as a recorded start, so a pending connector gets "updated" at its start, or "deleted" at its
delete, with the pending key in the settings. Neither sends "created". A connector that sets up on "created" then
starts without its setup, and a Postgres delete can drop a slot another connector uses. This is the residual risk of a
rollback to v0.20 or older, and the release notes say not to do it.

A source that an older version creates (during a downgrade) has no `FirstStartPending`, so it is refused like one
created before the upgrade (`TestUpgrade_DowngradeThenReupgrade_Refused`).

## Alternatives

**A. Mark every existing connector as started at upgrade (issue option a).** One migration writes
`LastActiveConfig` for every connector. Simple and needs no operator action, but a connector created and never
started would never get its first "created". A connector that sets up on "created" (a slot, a table, Kinesis's
`firstRun`, which makes a later start without a position refuse) is then broken or refuses every start with a
connector-specific error the operator has no remedy for. It swaps a silent data-loss risk for silently skipping a
setup step. Rejected; DeVaris chose fail closed.

**B. Send the plugin an "unknown provenance" signal (issue option c).** A new lifecycle call or a flag on
`LifecycleOnCreated` would let each connector decide. It is a `conduit-connector-protocol` change (versioning
discussion, every SDK), and every connector would have to implement the same fail-closed logic; a plugin built before
the change would ignore the flag and get today's behavior. The engine owns the start history, so the engine decides.
Rejected.

**C. Use other stored evidence of a run (issue option b).** The pipeline record keeps only the current status, not a
history; "stopped" is written both for a pipeline that ran and one that was created and never started, and older
versions write no per-connector start time. There is no evidence that separates the two cases. Rejected.

**D. A separate per-connector "started" field instead of `LastActiveConfig`.** A new field is dropped whenever an
older version rewrites the record, and older versions do not honor it. `LastActiveConfig` already exists in every
version and is preserved by all of them, so it stays the record of a start. `FirstStartPending` is the opposite
flag, and losing it is safe: without it the copied `LastActiveConfig` reads as a recorded start.

**F. An instance-level marker of when tracking began, plus downgrade detection (the first version of this PR).** The
first boot wrote the time it began recording starts; a source created before it was refused; every pipeline record
carried a stamp that older versions drop on rewrite, and a missing stamp moved the marker forward. Review found the
gap: an older version can start a source and be killed before it rewrites the pipeline record (its status write
follows or races the source's Open), so the stamp is still there and the source got "created" twice. A fingerprint
of the store written by each tracking boot (a "last writer" record) has the same gap: the older version writes
nothing at all before the source reads, so every fingerprint still matches. Detection after the fact cannot work
when the older version leaves no trace; the store has to stop the older version from starting the connector. Rejected
for D's flag plus the pending key in `LastActiveConfig`.

**E. Refuse at `Init` (block the whole engine) instead of at the source's start.** One unknown connector would stop
every pipeline. Rejected: the refusal is per source.

## Failure modes

| What happens | Effect | Shows up as | Test |
| --- | --- | --- | --- |
| source not created by this version, no position, no recorded start | refused, no "created", plugin not opened, nothing written; same on every boot | `connector.lifecycle_provenance_unknown`; pipeline degraded | `TestSource_Open_PreTrackingWithoutPositionOrStart_Refuses`, `TestUpgrade_PreTrackingSourceNoAck_RefusedNotCreated` |
| same, plugin answered `Unimplemented` under an older version | same | same | as above (the store is the same) |
| new source, plugin answers `Unimplemented`, killed before an ack, plugin upgraded | no "created": the start was recorded | nothing | `TestSource_Open_UnimplementedLifecycle_RecordsStart`, `TestUpgrade_UnimplementedPluginNoAck_NoSecondCreated` |
| new pipeline's first start | "created" once; not again after a SIGKILL | nothing | `TestSource_Open_PostTracking_DeliversCreated`, `TestUpgrade_PostTrackingNewSource_CreatedOnce` |
| operator recreates the refused source | "created" once | nothing | `TestService_PreTrackingSource_RecreateGetsCreated`, `TestUpgrade_PreTrackingSource_RecreateRemedy` |
| operator confirms the refused source | "created" once, warning logged; later starts get nothing, with or without the entry | warning at `Init` and at the start | `TestSource_Open_PreTrackingConfirmed_DeliversCreatedOnce`, `TestUpgrade_PreTrackingSource_ConfirmRemedy` |
| operator confirms a source that did run | "created" is sent: the operator's assertion is trusted. This is the unsafe path the name warns about | the warning lines | none (by design) |
| confirmation names another connector | still refused | the `Init` warning for the unused entry | `TestSource_Open_ConfirmationOfAnotherConnector_StillRefuses` |
| downgrade, a source created and started by the older version, upgrade again | no `FirstStartPending`: refused | the code | `TestUpgrade_DowngradeThenReupgrade_Refused` |
| downgrade, the older version (v0.21 to v0.23) starts a source this version created and never started, SIGKILL, upgrade again | the older version cannot resolve the pending key and refuses the start before any event; this version sends "created" once | `config.env_ref_malformed` on the older version | `TestUpgrade_DowngradeStartKilledThenReupgrade_CreatedOnce` (fails at `fbabda3a` with "created" 2 times), `TestStore_FirstStartPending_OlderVersionRefusesStart` |
| same, the older version rewrites the record (an API update) | `FirstStartPending` dropped, the pending key kept: still read as pending here, "created" at its first start | nothing | `TestStore_FirstStartPending_FlagDroppedByOlderVersion_StillPending` |
| the older version (v0.21 to v0.23) deletes a pending connector | a plain delete is refused and the connector stays; `?force=true` deletes it with no "deleted", so a Postgres source drops no slot; a file-provisioned one can only be removed after upgrading back | `connector.delete_hook_unresolvable`; with force, the delete warning and `conduit_connector_force_deletes_total` | `TestStore_FirstStartPending_OlderVersionDeleteNeedsForce` |
| rollback to v0.20 or older, then start or delete a pending connector | "updated" or "deleted" with the pending key in the settings, never "created"; a Postgres delete can drop another connector's same-name slot | nothing | none: unsupported rollback, stated in the release notes |
| a pending `LastActiveConfig` reaches an event on this version, or a user sets the pending key | stripped from event settings; refused in user settings | `connector.reserved_setting` | `TestPluginSettings_StripsFirstStartPendingKey`, `TestCheckReservedSettings_RefusesFirstStartPendingKey` |
| the first-start write fails for a pending connector | Open fails; `FirstStartPending` and `LastActiveConfig` are put back, so the retry is still a first start | `connector.state_persist_failed` | `TestSource_Open_PendingWriteFails_StaysPending` |
| the record write at a first start fails | as #3814: Open fails, plugin unopened, memory put back, retried | `connector.state_persist_failed` | #3814 tests |
| a source with no settings, started once, later given settings | "updated" with an empty before-config, never "created" | nothing | `TestSource_NoSettingsThenSettings_GetsUpdatedNotCreated` |
| a source with no settings | its first start now writes the record once (config and record with an empty settings map); later starts write nothing, so an in-memory position whose write failed is never committed by a start (#3814) | nothing | `TestSource_Open_NoSettingsWithPosition_RecordsStartOnce` |
| that first write fails | Open fails, memory goes back to nil settings and no record | `connector.state_persist_failed` | `TestSource_Open_NoSettings_WriteFails_PutsMemoryBack` |
| every connector's first start now needs a working store, including those with no settings (those with settings needed it since #3814) | a store that is down at a first start fails the start instead of the first ack | `connector.state_persist_failed`; the pipeline recovers when the store is back | `TestServiceLifecycle_PersistFailure_TransientRecovers` covers the ack-time failure with connectors that started before |
| a started connector's settings are removed by an update | "updated" with an empty after-config at the next start; `main` sent "deleted" here, at a start, which tells the plugin to release what its position depends on | nothing | `TestSource_Open_SettingsRemoved_NoDeletedAtStart` (fails on `main` with an unexpected `LifecycleOnDeleted`), `TestDestination_Open_SettingsRemoved_NoDeletedAtStart` |
| a connector with no settings, after its first start | the API and `conduit connectors describe --json` show `settings: {}` where they showed none | nothing | `TestSource_Open_NoSettingsWithPosition_RecordsStartOnce` |
| an instance built outside `connector.Service` | no tracking attached: the check is skipped | n/a: every production instance comes from `Service.Init` or `Create` | `TestService_AttachesLifecycleTracking` |

## Upgrade and rollback

**Upgrade.** Sources an older version created that have a position are backfilled as in #3814. Those with settings,
no position and no recorded start refuse to start until recreated or confirmed. This is a behavior change for:

- pipelines created and never started under an older version;
- sources that ran under an older version, or with a plugin that answered `Unimplemented`, and never had a record
  acked.

Sources whose plugin is built on the connector SDK and that ran under any Conduit version with lifecycle events have a
recorded start already (the SDK's default `LifecycleOnCreated` returns nil, so the start was recorded) and are not
affected.

**Store format.** Additive. The connector record gains `FirstStartPending` (omitted when false); older versions ignore
it when reading (encoding/json, no unknown-field check) and drop it when they rewrite the record, which is safe (above).
While it is set, the stored `LastActiveConfig` holds the settings plus `conduit-internal.firstStartPending`, a value
every version decodes and v0.21 to v0.23 cannot resolve. No pipeline record changes.
`TestStore_PrepareSet_WhitelistCoversAllFields` covers the field both ways.

**Rollback.** An older version reads every record this version wrote. Recorded starts stay recorded (older versions keep
`LastActiveConfig`). A connector with no settings was stored with an empty map in both its config and its
`LastActiveConfig`, which older versions compare as equal, so they send no event
(`TestSource_Open_NoSettingsWithPosition_RecordsStartOnce` checks both are stored). A pending connector cannot start on
v0.21 to v0.23 and is deleted there without "deleted" (above). Roll back only to v0.21 or later: v0.20 and older read a
pending connector as started (above). The older version keeps the gaps this change closes for the connectors it creates
while it runs.

**Re-upgrade.** Connectors the older version created have no `FirstStartPending` and are refused if they have no
position and no recorded start. Pending connectors it started are covered above.

## Observability

- The refusal: `connector.lifecycle_provenance_unknown` in the Open error, in the pipeline's status error
  (`conduit pipelines describe --json`, `state.error` starts with the code) and in the `node stopped` log line.
- `Init` logs one warning per confirmation entry saying what it does.
- The confirmed start: one warning naming the setting.
- No new metric: the refusal degrades the pipeline, which `conduit_pipeline_status` already reports, and the
  remedy is an operator action.

## Tests

- `pkg/connector/lifecycle_provenance_test.go`: the decision (pending and not pending, confirmed, confirmation of
  another connector, position backfill, no settings), `Unimplemented` "created" recorded and `Unimplemented`
  "updated" not recorded for sources and destinations, the plugin downgrade, config change and upgrade sequence of
  #3832 for both, a plugin that never implements the events starting repeatedly after a config change, the stored
  form of a pending connector as v0.21 to v0.23 resolve it (start refused with
  `config.env_ref_malformed` before "created", plain delete refused, forced delete without "deleted", with and without
  an `env.allow`), the encode/decode round trip, a record whose flag an older version dropped, the key stripped from
  event settings and refused in user settings, a failed first-start write that keeps the connector pending, the
  Service attaching the tracking and setting the flag, and the recreate remedy through the Service.
- `tests/chaos/provenance_sigkill_test.go`: one kill-and-upgrade case per scenario, over a real badger store, with
  child processes that go through `connector.Service` and a plugin that records each "created" with an fsync. Run
  against `main` (with the confirmation option stubbed out), five of the six original cases fail with "created"
  delivered; the new-source case passes on both. `TestUpgrade_DowngradeStartKilledThenReupgrade_CreatedOnce` runs
  v0.23.0's start decision (its `isEqual` and its resolution of the previous settings, on the record as its decoder
  reads it) in a child, SIGKILLed if it starts, then this version: at `fbabda3a` (the marker design) the plugin got
  "created" twice; now v0.23.0 refuses the start and this version sends "created" once.
- Guards (`// guard:`), each killed by `tools/guardmut`: `connector-source-provenance-unknown-refuses`,
  `connector-service-attaches-lifecycle-tracking`, `connector-service-create-marks-first-start-pending`,
  `connector-active-config-clears-first-start-pending`,
  `connector-store-pending-start-hides-created-from-older-versions` (the pending key's write),
  `connector-store-pending-start-reads-unstarted` (its read),
  `connector-reserved-setting-refuses-first-start-pending-key` (its strip from event settings and refusal in user
  settings), and the existing `connector-source-lifecycle-config-durable-before-open` and
  `connector-destination-lifecycle-config-durable-before-open`, whose tests now include the `Unimplemented` cases.
  #3832 adds `connector-source-unimplemented-update-keeps-active-config` and
  `connector-destination-unimplemented-update-keeps-active-config`.

`tests/upgrade/resume` builds a real older binary, but it drives standalone plugins and has no plugin that answers
`Unimplemented` or records lifecycle calls, and #3815's binary-level harness is not built yet. The chaos cases
reproduce what an older binary leaves in the store for these scenarios (it writes nothing else for a start with no
ack), and what it decides from what this version stores, which are the inputs that matter.

## Open questions

1. Destinations are not refused. Conduit stores no progress for a destination, and no destination has lifecycle
   hook logic: the 2026-12-22 review shallow-cloned all 75 non-archived `conduit-connector-*` repositories in ConduitIO
   and conduitio-labs, and every destination inherits the SDK no-op for `LifecycleOnCreated`, `OnUpdated` and
   `OnDeleted` (the only hooks with logic are on sources: Vitess and Kinesis `OnCreated`, Postgres `OnDeleted`). Part 1
   applies to destinations, so from this version on a destination's start is recorded whatever its plugin answers.
   Refusing destinations an older version created would degrade pipelines with no connector at risk.
2. The confirmation is a restart-time setting. An API or CLI verb (with `--json`) can be added later on the same
   decision function if operators need it without a restart.
3. A confirmation entry is inert once the start is recorded, but not consumed: if a connector with the same ID is
   later created by an older version (a downgrade that recreates a provisioned connector), a stale entry lets it
   through. `Init` warns about every entry; recording consumed confirmations would close it.

## Related

- `docs/design-documents/20261221-durable-last-active-config.md` (#3813, #3814).
- `docs/design-documents/20230228-connector-lifecycle-methods.md`.
- `docs/operations/connector-lifecycle-provenance-unknown.md` (runbook).
- `conduitio-labs/conduit-connector-kinesis#659` (where the gap was found, "Decision for DeVaris (D)").
