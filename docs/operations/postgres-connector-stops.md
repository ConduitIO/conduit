# Postgres connector stops added in v0.24.0 (connector v0.26.0 to v0.28.5)

Conduit v0.24.0 bundles the Postgres connector v0.28.5. v0.23.0 bundled v0.26.0. The newer connector has fourteen
error codes that v0.26.0 never returned: nine from v0.28.4 and five from v0.28.5. The list comes from the `ErrorCode*`
constants in the non-test Go files at the three tags. Each code stops a pipeline that v0.23.0 would have kept running.
Every one is fail-closed: continuing would drop a record, apply it to the wrong row, change a value, or consume or
destroy another source's replication slot. This page gives symptom, diagnosis and remediation for each code. The
connector's README (v0.28.5) and its
[v0.28.5 release notes](https://github.com/ConduitIO/conduit-connector-postgres/blob/v0.28.5/docs/releases/v0.28.5.md)
have the full SQL; the sections below link to them.

| Code | Side | Stops |
| --- | --- | --- |
| [`postgres.source.key_change_unsupported`](#postgressourcekey_change_unsupported) | source | on every restart until the change is skipped by hand |
| [`postgres.source.primary_key_changed`](#postgressourceprimary_key_changed) | source | on every restart until the table is re-snapshotted |
| [`postgres.source.key_change_resume_mismatch`](#postgressourcekey_change_resume_mismatch) | source | on every restart until the position or slot is fixed |
| [`postgres.snapshot.composite_key_type_unsupported`](#postgressnapshotcomposite_key_type_unsupported) | source | at start while a snapshot would run |
| [`postgres.destination.old_key_invalid`](#postgresdestinationold_key_invalid-old_key_mismatch-old_key_type_mismatch) | destination | the record (nack) |
| [`postgres.destination.old_key_mismatch`](#postgresdestinationold_key_invalid-old_key_mismatch-old_key_type_mismatch) | destination | the record (nack) |
| [`postgres.destination.old_key_type_mismatch`](#postgresdestinationold_key_invalid-old_key_mismatch-old_key_type_mismatch) | destination | the record (nack) |
| [`postgres.destination.numeric_column_type`](#postgresdestinationnumeric_column_type) | destination | the batch (nack) |
| [`postgres.destination.drift_marker_modified`](#postgresdestinationdrift_marker_modified) | destination | the batch (nack) |
| [`postgres.source.slot_owned_elsewhere`](#postgressourceslot_owned_elsewhere) | source | at start until the slot is the source's own (v0.28.5) |
| [`postgres.source.start_position_lost`](#postgressourcestart_position_lost) | source | at every start; recreate the connector (v0.28.5) |
| [`postgres.source.publication_mismatch`](#postgressourcepublication_mismatch-publication_filtered) | source | at start until the publication is fixed (v0.28.5) |
| [`postgres.source.publication_filtered`](#postgressourcepublication_mismatch-publication_filtered) | source | at start until the filter is removed or accepted (v0.28.5) |
| [`postgres.source.slot_lost`](#postgressourceslot_lost) | source | the run; the next start is refused (v0.28.5) |

v0.28.5 also stops in more places with two codes v0.28.4 already had: `postgres.source.slot_replaced` (the slot was
dropped and created again under the same name, at start or while the source streams) and
`postgres.source.slot_identity_check_failed` (the first start on v0.28.5 can time out reading a slot's retained WAL; see
[below](#postgressourceslot_identity_check_failed-on-the-first-start-after-the-upgrade)).

## How these stops show up

- **Status.** With the default `pipelines.error-recovery.max-retries` (no limit), a source stop puts the pipeline in
  `STATUS_RECOVERING`. Conduit retries the run with backoff, and the source stops again at the same change. The status
  error reads `recovering after a failed run (cause: other): ...`, and the connector's code appears inside the text.
  A destination refusal is a nack: the cause is `nack` or `nack_no_progress`, and the dead-letter queue policy
  applies (see [pipeline-recovering.md](pipeline-recovering.md)).
- **Metric.** `conduit_pipeline_recoveries_total{pipeline_name="<p>",cause="other"}` rises on every retry of a source
  stop, and `{cause="nack_no_progress"}` on every retry of a destination refusal. `conduit_pipeline_status` shows the
  pipeline's status.
- **Full message.** The status error is cut at 512 bytes (#3820). The server log has the whole connector message,
  including its fix: read the `error` field of the `node stopped` line.
- **The slot holds WAL.** While a source stops at a change, the replication slot does not advance. Postgres keeps
  all WAL from the slot's `restart_lsn` on, and the source database's disk use grows until an operator acts. This
  holds for every source code above, and it is the consequence to alert on.
- **Rolling back is not a fix.** Going back to v0.23.0, or to a build with Postgres connector v0.28.4, brings back
  [`#557`](https://github.com/ConduitIO/conduit-connector-postgres/issues/557) (a second source on a slot takes it
  over, and deleting a source can drop another source's slot) and
  [`#511`](https://github.com/ConduitIO/conduit-connector-postgres/issues/511) (a table in `tables` that the
  publication does not publish reads nothing, with no error). A source refused with `start_position_lost` after its
  slot was really lost is started by the older connector on a new slot at the current WAL, and the changes in between
  are skipped with no error. Follow the entry for the code below instead.

### Watching slot WAL retention

Alert on the WAL a slot retains, on the source database:

```sql
SELECT slot_name, active,
       pg_size_pretty(pg_wal_lsn_diff(pg_current_wal_lsn(), restart_lsn)) AS retained_wal,
       wal_status, safe_wal_size
FROM pg_replication_slots
WHERE slot_type = 'logical';
```

Two levels are worth alerting on: retained WAL above a size you choose, and `wal_status` other than `reserved`
(`wal_status` and `safe_wal_size` exist from Postgres 13; drop them from the query on older servers). Alert
together with `conduit_pipeline_recoveries_total{cause="other"}`: a slot whose retained WAL grows while its pipeline
keeps recovering is a stuck source, not just a slow one.

`max_slot_wal_keep_size` (Postgres 13 and later) caps retention, so the disk does not fill. Past the cap, Postgres
invalidates the slot. On the next start the connector refuses with `postgres.source.slot_wal_gap` and does not resume
over the missing changes: you then re-snapshot. Choose the cap as the point where you prefer a re-snapshot to a full
disk.

## `postgres.source.key_change_unsupported`

### Symptom

The pipeline keeps recovering. The log error reads `postgres.source.key_change_unsupported: an update on table "<t>"
(WAL LSN <a>, in the transaction that commits at LSN <b>) changed a column of its primary key ..., and its old key
cannot be carried: <reason>`. The slot's retained WAL grows.

### Diagnosis

An `UPDATE` changed a primary-key column. From connector v0.28.4 a key change is delivered as a `delete` of the old key
followed by a `create` of the new key. v0.26.0 delivered one `update` keyed by the new key, which left the old row in
every destination except Postgres. The source stops only where it cannot carry the old key, and `<reason>` says which
case applies:

- the primary key is `DEFERRABLE`;
- a key column is a float or an array (the supported key types are integers, `numeric`, text, `uuid`, `bool`,
  `bytea`, date, time, timestamp, `interval`, enums and domains over them);
- the new row lacks an unchanged TOASTed column (large `text`, `jsonb` or `bytea` values). Postgres sends such a column
  in full only under `REPLICA IDENTITY FULL`, so this case applies to tables under `DEFAULT` or `USING INDEX`
  ([connector issue #530](https://github.com/ConduitIO/conduit-connector-postgres/issues/530)).

The change is in the WAL, so every restart replays it and the source stops again. Restarting alone never clears the
stop.

### Remediation

The full procedure is in the connector README, section
["Update That Changes a Primary Key"](https://github.com/ConduitIO/conduit-connector-postgres/blob/v0.28.4/README.md#update-that-changes-a-primary-key).
In short:

1. Stop the pipeline. Postgres does not let you read or advance a slot that a connection is using.
2. Read the stuck transaction from the slot (README, "Delete With a Missing Key", step 3). The commit LSN `<b>` plus
   one is printed in the error as `<c>`.
3. In the destination, delete the row under the old key and upsert the row under the new key.
4. Reconcile the rest of that transaction. Skipping it skips all of its changes.
5. Skip it: `SELECT pg_replication_slot_advance('<slot>', '<c>');`. Then confirm `confirmed_flush_lsn = '<c>'`.
6. Start once with `logrepl.allowWALGap: true`. The advance moved the slot past the saved position, and without the
   setting the connector refuses with `postgres.source.slot_replaced`. Remove the setting as soon as the first record
   is acked: while it is on, it accepts other gaps too.

To prevent the cases: under `REPLICA IDENTITY FULL` the TOAST case cannot occur
(`ALTER TABLE <t> REPLICA IDENTITY FULL`). A `DEFERRABLE` key, a float key or an array key needs the application not to
update key columns, or the table left out of `tables`.

## `postgres.source.primary_key_changed`

### Symptom

The pipeline keeps recovering, at start or while running. The error names the table and the key the position
expects.

### Diagnosis

The table's primary key is not the one the saved position was written with. Possible causes:

- columns were added, dropped or reordered;
- a single-column key became composite, or the reverse;
- the key was dropped and added again, which counts even with the same columns.

Check the current key with `SELECT conname, pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid =
'<t>'::regclass AND contype = 'p'`. Positions record key columns and the key constraint from connector v0.27.0 on.

**On upgrade from v0.23.0**, this code can appear once at the first start for a table with a composite primary key.
The saved position (version 6, written by v0.26.0) carries no key columns, so it cannot show whether the table was
single-column when that position was written.

### Remediation

Re-snapshot the table: start a new pipeline, or reset the position. The destination upserts, so re-delivery is
idempotent. If the key's shape changed, rebuild the destination table for the new key first.

For the one-time upgrade case: if the table is new to the pipeline, or its destination was already built for the
composite key, you can instead remove it from `tables` for one start and add it back. On a CDC position this does
**not** re-snapshot the table. README:
["Primary Key Changed"](https://github.com/ConduitIO/conduit-connector-postgres/blob/v0.28.4/README.md#primary-key-changed).

## `postgres.source.key_change_resume_mismatch`

### Symptom

The pipeline keeps recovering right after a restart. The error names the expected change key, the change delivered
instead, and its WAL LSN.

### Diagnosis

The pipeline restarted from the position of a key change's `delete`, so that change's `create` is still owed. But the
first change the slot delivered was a different change. The slot does not carry the stream the position came from.
Either the pipeline points at another database or slot, or the slot was dropped and recreated. The slot identity and
transaction checks normally refuse this earlier.

### Remediation

Check that the pipeline's `url` and `logrepl.slotName` are the database and slot it was started on, and fix them if
they are not. If the slot was replaced, re-snapshot the table: start a new pipeline or reset the position.

## `postgres.snapshot.composite_key_type_unsupported`

### Symptom

The pipeline fails at start while a snapshot would run, on a table with a composite primary key.

### Diagnosis

The snapshot of a composite key pages by the key. It supports `smallint`, `integer` and `bigint` key columns only.
v0.26.0 refused composite tables in the default mode altogether.

### Remediation

Set `snapshotMode: never` on the source to run CDC only, which works for any key type. Otherwise leave the table out
of `tables`.

## `postgres.destination.old_key_invalid`, `old_key_mismatch`, `old_key_type_mismatch`

### Symptom

A record is nacked by the Postgres destination with one of these codes. The pipeline recovers with `cause: nack` or
`nack_no_progress`, unless the dead-letter queue takes the record.

### Diagnosis

These apply only to `update` records that carry the metadata `postgres.key.old`. Postgres sources v0.27.0 to v0.28.3
wrote that metadata for a key change. The built-in source in v0.24.0 (v0.28.4) never writes it, and v0.23.0 (v0.26.0)
never did. So an upgraded pipeline hits these codes only when such records reach the destination from elsewhere: a
standalone Postgres connector v0.27.0 to v0.28.3, another Conduit through Kafka, or a dead-letter queue replay.

- `old_key_invalid`: the `postgres.key.old` metadata cannot be read.
- `old_key_mismatch`: the old key is not bound to the record's current `Key`. Usually a processor changed the key.
- `old_key_type_mismatch`: the destination's key columns have other types than the source's, so the old key could
  match the wrong row.

The record is not written: an upsert alone would leave the stale row, and the delete could hit an unrelated row.

### Remediation

Upgrade the producing source to v0.28.4, which emits a `delete` and a `create` instead. Do not change the key with a
processor on such records. For `old_key_type_mismatch`, give the destination's key columns the source's types.
Records already refused can be applied by hand (delete the old key, upsert the new row) and then dropped from the
dead-letter queue.

## `postgres.destination.numeric_column_type`

### Symptom

A batch is nacked. The error names a column and its type.

### Diagnosis

A decimal value was written to a column that does not store a number as a number (`boolean`, `date`, timestamps,
`interval`, `bytea`, `money`, `json`, `jsonb`, `xml`, `bit`, `inet`, enums), or to a column whose type cannot be
resolved. v0.26.0 stored such values silently: `1` became `true`, `20261012` became a date.

### Remediation

Change the column to `numeric`, an integer type, `real` or `double precision`, or convert the field before the
destination with a processor.

## `postgres.destination.drift_marker_modified`

### Symptom

A batch is nacked. The error names the fields a processor added to a schema-drift marker.

### Diagnosis

The source wrote a schema-drift marker (metadata `postgres.schema.drift=true`), and a processor added a key or a
payload to it. Skipping the marker would drop what the processor produced. Writing it would insert a wrong row.

### Remediation

Give the processor a condition that skips markers:
`condition: '{{ ne (index .Metadata "postgres.schema.drift") "true" }}'`. If the marker was meant to become a row, fix
the processor.

## `postgres.source.slot_owned_elsewhere`

### Symptom

A source without a saved position, or one whose `logrepl.slotName` was changed, stays `recovering`. The error names
the slot and the reason.

### Diagnosis

The source has no saved position and its slot exists but carries no owner tag of its own: another connection streams
from it, another source owns it, it was created by hand or by a connector before v0.28.5 that has not run since, it is
in another database, or the server cannot carry owner tags (Postgres 13, a standby). After the upgrade, the usual
causes are a pipeline that had not acknowledged a record yet (its slot was created by v0.26.0 or v0.28.4, with no owner
mark), and a second source on the same database with the default slot name `conduitslot`. A source with a saved
position gets it only if its slot carries another connector's mark.

```sql
SELECT slot_name, database, active, active_pid FROM pg_replication_slots WHERE slot_type = 'logical';
```

### Remediation

- Two sources on one slot: give the refused one its own `logrepl.slotName` and `logrepl.publicationName`.
- A pipeline upgraded before its first acknowledgement, whose slot nothing else uses: start it once with
  `logrepl.allowSlotTakeover: true` (logged as `postgres.source.slot_takeover_accepted`), then remove the setting. Do
  not drop the slot instead: the next start would be refused with `postgres.source.start_position_lost`.
- A slot left over from a deleted connector: drop it, `SELECT pg_drop_replication_slot('<slot>')`.

Taking over a slot another source or client still uses is data loss for that one: it loses the changes this source
consumes.

## `postgres.source.start_position_lost`

### Symptom

A source with no saved position stays `recovering` on every start. Nothing is delivered.

### Diagnosis

The source creates its slot only on the start Conduit announces as the connector's first (the "created" lifecycle
event, delivered once). Any other start with no position whose slot does not exist is refused, because the changes the
earlier run read but never got acknowledged, and every change made while no slot existed, would be skipped. Two cases:

- **The first start failed before it created the slot** (a connection error, `publication_mismatch`, a refused
  setting). Conduit recorded that start, so the retry gets no "created", also after the cause is fixed. Nothing was
  read. Look in the server log for the first start's error.
- **The slot was dropped after a start that created it, before the first acknowledgement.** Changes may be missing.

### Remediation

Delete the connector (or the pipeline) and create it again; its first start then gets "created". In the second case,
re-snapshot (`snapshotMode: initial`, the default), and check the destination for rows deleted while the slot was
missing: a snapshot does not bring their deletes. The structural fix, creating the slot on "created" so a failed first
start can be retried, is tracked in
[`conduit-connector-postgres#560`](https://github.com/ConduitIO/conduit-connector-postgres/issues/560).

## `postgres.source.publication_mismatch`, `publication_filtered`

### Symptom

A source stays `recovering` at start; the error names the publication and the tables or operations it misses, or the
tables it filters. This includes pipelines that resume from a saved position.

### Diagnosis

`publication_mismatch`: the publication named by `logrepl.publicationName` exists, but does not publish every
configured table, or does not publish INSERT, UPDATE and DELETE. Before v0.28.5 the source started and read nothing of
the missing tables
([`conduit-connector-postgres#511`](https://github.com/ConduitIO/conduit-connector-postgres/issues/511)). The usual
trigger is a table added to `tables` without adding it to the publication. `publication_filtered`: the publication
carries a row filter (`FOR TABLE t WHERE ...`) or a column list (`FOR TABLE t (a, b)`) on a configured table, or on a
partition or partition root of one (Postgres 15 and later), so Postgres leaves out rows or columns before the source
sees them.

```sql
SELECT * FROM pg_publication_tables WHERE pubname = '<publication>';
SELECT pubinsert, pubupdate, pubdelete FROM pg_publication WHERE pubname = '<publication>';
```

### Remediation

`ALTER PUBLICATION <name> ADD TABLE <table>`, or `ALTER PUBLICATION <name> SET (publish = 'insert, update, delete')`.
For filters on purpose, set `logrepl.allowPublicationFilters: true`; every start then logs
`postgres.source.publication_filters_accepted`. The changes the source missed before the fix are not in the slot:
re-snapshot the affected tables if the destination needs them. On a new source refused at its first start, recreate it
after the fix (see `start_position_lost` above).

## `postgres.source.slot_lost`

### Symptom

A running source stops; the error names the slot. Before v0.28.5 it stopped with the server's
`terminating connection due to administrator command`.

### Diagnosis

The slot was dropped while the source streamed from it, or during the snapshot, by hand or by another source's delete
on an earlier connector version. The changes the slot held that were not delivered are gone. A slot dropped and created
again under the same name stops the source with `postgres.source.slot_replaced` instead.

### Remediation

The next start is refused too: the source does not resume over the missing changes. Find what dropped the slot, then
re-snapshot: recreate the connector, with a slot name nothing else uses.

## `postgres.source.slot_identity_check_failed` on the first start after the upgrade

### Symptom

The first start on v0.24.0 of a source whose slot retains a lot of WAL is refused; the message says the check timed
out reading the retained WAL.

### Diagnosis

A slot last used by v0.28.4 or earlier carries no owner mark, so the first v0.28.5 start reads all the WAL it retains,
bounded by `logrepl.slotIdentity.checkTimeout` (default `10m`). Measured on Postgres 17.5: about 1 GB in 15 seconds.
Use the query under [Watching slot WAL retention](#watching-slot-wal-retention) to see how much each slot retains.

### Remediation

Raise `logrepl.slotIdentity.checkTimeout` for that start (for example `1h`) and set it back once the source runs. The
run marks the slot, and later starts stop at the mark.

## Deleting a source keeps a slot or publication

Not a stop, but it holds WAL. From v0.28.5 a delete drops the slot only if its last owner tag is the deleted
connector's, never terminates the connection streaming from a slot (a slot still in use after 10 seconds is kept), and
drops the publication only if the connector created it and no logical replication slot remains in the database. A
slot last used by an earlier connector version, and any slot on Postgres 13 or a standby, is kept. Each kept one is
logged as `postgres.cleanup.slot_kept` or `postgres.cleanup.publication_kept`, with the reason and the statement that
drops it. The delete succeeds. After deleting a source, look for these warnings in the server log and drop the slot
once nothing uses it; until then, it shows up in [Watching slot WAL retention](#watching-slot-wal-retention).
