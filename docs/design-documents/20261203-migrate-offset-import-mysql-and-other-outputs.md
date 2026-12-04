# `migrate kafka-connect`: offset import for MySQL and the other outputs

## Summary

A pipeline that `conduit migrate kafka-connect` writes for Debezium MySQL re-snapshots today, because
nothing carries Debezium's binlog offset across. For a large database that is hours of load and a flood of
duplicates downstream. This document extends the Postgres offset-import design
(`20261012-migrate-debezium-postgres-offset-import.md`, connector side
`conduit-connector-postgres/docs/design-documents/20261012-debezium-offset-import.md`) to MySQL, and
sketches the same for the Kafka-based outputs (sink connectors and MirrorMaker 2).

The shape is the Postgres shape: the connector owns the semantics. A new setting
`cdc.import.debeziumOffset` carries Debezium's offset; a `source/dbzoffset` package in
`conduit-connector-mysql` parses it, proves it against the live server, and computes a resume plan in
memory; the first ack writes an ordinary connector position and the setting is ignored from then on. The CLI
reads the offset, runs the same checks as a dry run, and orchestrates the cutover.

What I verified on a real Debezium MySQL connector decides most of the design:

1. Debezium's MySQL offset does **not** point after the last delivered transaction. It points at the
   **start of the last transaction** (the `BEGIN` event, which is also the end of that transaction's GTID
   event), with `row` and `event` counters saying how much of that transaction was already emitted. So an
   import that does not interpret the counters re-delivers the whole last transaction. That is a bounded
   duplicate, never a loss, but the bound is "the size of the last transaction", not "a few records". The
   import resumes at the **GTID event** that precedes `BEGIN`, not at `BEGIN`, so that the connector reads
   the GTID event itself and every position it writes carries the full #268 anchor (finding 5).
2. An offset read from the REST API **while the connector runs can be up to 60 seconds stale**
   (`offset.flush.interval.ms`); a `stop` flushes the final offset. Import must read after the connector is
   stopped.
3. MySQL has no replication slot. Nothing stops Debezium and Conduit from reading the binlog at the same
   time, so the cutover cannot lean on a slot the way the Postgres one does; it has to refuse on a running
   connector.
4. The offset names neither a table set nor the server. Table coverage cannot be proven from it, so the
   import requires the operator to attest which tables Debezium snapshotted (or proves "none" from
   `snapshot.mode`). This is the top open decision.
5. **Resuming at `BEGIN` would leave #268's anchor without its GTID part.** At #268's head (`a554027`) the
   iterator seeds `gtid`, `gtidStart` and `gtidCommitUs` from the start position and only `OnGTID` replaces
   them, and `OnGTID` fires only for a GTID event canal reads. Starting after the GTID event means every
   position written inside the replayed transaction has `GTIDStart = 0` (so `verifyPositionAnchor` skips the
   GTID-event check, `event_anchor.go:197`) and a `GTIDSet` that is Debezium's range rather than the single
   `uuid:gno` that #268 compares. See _Anchoring the imported start_.

Recommended scope: MySQL first (MO-1 to MO-3), then the Kafka source fix (KF-1), Kafka sink consumer groups
(MO-4), then MirrorMaker 2 (MO-5). Estimate: 19.0 agent-days over seven PRs (the #3529 model; see _PR plan_).

Roadmap: v0.23 "Drop-in", "Offset import for the other `migrate` outputs (MySQL and the rest), from
Debezium offsets and `connect-offsets`".

## Context

### What exists

- **Postgres connector side: merged.** `source/dbzoffset` (parse, validate, plan; #411), the
  `logrepl.import.debeziumOffset` setting (#413), and an end-to-end test against real Debezium (#414), in
  `conduit-connector-postgres`. Its model: the plan lives in memory, is recomputed on every start that has no
  position, the first ack writes an ordinary position, and the setting is ignored afterwards.
- **CLI side: designed (#3029), not merged.** `--import-offset`, `--offsets-from rest|topic|file`,
  `--dry-run [--peek]`, `--cutover`, `--check-rollback`, and the `migrate.kafka_connect.*` error codes.
  `grep` for `import-offset`, `offsets-from` and `dbzoffset` in `conduit` at `origin/main` finds nothing.
  This document assumes that surface lands first (lane #3004); if it has not, MO-3 grows (see Effort).
- **MySQL rules: landed, blocking.** `pkg/kcmigrate/rules/data/debezium-mysql.yaml` classifies every key
  and attaches the blocking `kc.output_shape_differs` note until the MySQL output mode ships. Offset import is
  independent of that note but a migration still carries it.
- **MySQL connector positions.** `common/position.go` in `conduit-connector-mysql` (read at `origin/main`,
  at PR #268's head `d337cb5` and PR #265's head `80dee33`, both fetched 2026-12-03):
  - envelope version history: **1** CDC positions, **2** snapshot keys type-exact (#206), **3** ENUM, SET and
    BIT keys as numbers (#263, merged), **4** the type stamp under `types.mode=strict` (#265, open; it is
    `StrictPositionVersion`, `CurrentPositionVersion` becomes 4). Newer readers refuse a higher version with
    `ErrPositionVersionUnsupported`;
  - a CDC position is `{name, pos, idx, prev, replay_from, compressed, table_coverage, server_uuid,
    gtid_set, anchor}`, the last four additive and the position version not bumped;
  - since #262 (merged) a position that names no server is refused unless `cdc.allowUnverifiedServer`; #268
    (open, Tier 1) adds `anchor`, the start offset, timestamp, type and `server_id` of the rows event the
    position ends at and, with GTIDs, the GTID event's offset and commit time, verified on every `Open` with
    a one-event binlog dump. Without an anchor the position is refused with `mysql.cdc.position_unanchored`
    unless the opt-in is set. MySQL before 8.0.1 is refused and MariaDB is refused by default;
  - `planResume` (`cdc_iterator.go`): a position with no `prev` is a fresh start, "no record was delivered
    from here yet", and canal reads from `{name, pos}`, which must be a point canal itself would resume from,
    "a transaction boundary, a BEGIN, a rotation, or the start of a transaction after its GTID event".
- **Table coverage** (`20261012-cdc-snapshotted-tables.md`, #218, #221 open): `table_coverage` has
  `snapshotted`, `unverified` and `cdc_only` sets. `unverified` is "assumed, never claimed" and warns on
  every start.
- **The Kafka source** (`conduit-connector-kafka`): resume is by consumer group; `groupID` can be chosen;
  if the group's committed offsets are gone and `readFromBeginning` is false, the source starts at the end
  and **skips the records written meanwhile** (stated in its own `connector.yaml`). That behaviour matters
  for MO-4 and is an October-rules gap in itself; see Open decisions.

### What the real Debezium MySQL connector does

Captured on 2026-12-03. Worker: `connect-debezium:3.2` (Kafka Connect **4.0.0**, Debezium MySQL connector
**3.2.4.Final**), distributed mode, own Docker network, restricted plugin path (the full set was OOM-killed
on this 8 GB VM). Broker `apache/kafka:4.2.0`. Databases: `mysql:8.0` (**8.0.46**), one with
`--gtid-mode=ON --server-id=223344`, one with `--gtid-mode=OFF --server-id=556677`, both `ROW` binlog. Debezium
connector config: `snapshot.mode=initial`, `table.include.list=inventory.customers`, `topic.prefix`
`dbserver1` / `dbserver2`, Kafka schema history. The worker's default `offset.flush.interval.ms` (60 s) was
left alone on purpose.

**The offset in `connect-offsets`** (`kafka-console-consumer ... --topic dsg_offsets --property print.key=true`):

```text
key   ["dbz-mysql",{"server":"dbserver1"}]
value {"ts_sec":1796336954,"file":"binlog.000002","pos":1527,"gtids":"c8382552-ef65-11f1-b9b8-96e241197b76:1-11"}
value {"ts_sec":1796336971,"file":"binlog.000002","pos":1906,"gtids":"c8382552-ef65-11f1-b9b8-96e241197b76:1-12","row":1,"server_id":223344,"event":2}
value {"ts_sec":1796337059,"file":"binlog.000002","pos":2206,"gtids":"c8382552-ef65-11f1-b9b8-96e241197b76:1-13","row":3,"server_id":223344,"event":2}
```

The key is `[<connector name>, {"server": <topic.prefix>}]`. The same JSON came back from
`GET /connectors/dbz-mysql/offsets` as
`{"offsets":[{"partition":{"server":"dbserver1"},"offset":{...}}]}`. With `gtid_mode=OFF` the `gtids` key is
absent: `{"ts_sec":1796337412,"file":"binlog.000002","pos":2107,"row":1,"server_id":556677,"event":2}`.

**What the numbers mean**, from `SHOW BINLOG EVENTS` on the same server and the change records
(`source.pos`, `source.row`, `source.gtid`) in the topic:

| Offset | Binlog at that point | Reading |
| --- | --- | --- |
| `pos 1527`, `gtids 1-11`, no `row`/`event` | Next event at 1527 is `Gtid` (txn 12). The snapshot records carry `source.pos 1527`. | End of snapshot: the position the snapshot started from. No event ends at 1527; it is where the next one begins. |
| `pos 1906`, `gtids 1-12`, `row 1`, `event 2` | txn 12 is `Gtid` 1527, `BEGIN` 1606, `Table_map` 1686, `Write_rows` 1754, `Xid` 1796-1827. txn 13 is `Gtid` 1827, **`BEGIN` at 1906**. | `pos` is the `BEGIN` of the transaction the last emitted record belongs to (txn 13 here, one row). `gtids` is everything executed **before** that transaction. `event 2` is `Table_map` plus `Write_rows`; `row 1` is the one row emitted. |
| `pos 2206`, `gtids 1-13`, `row 3`, `event 2` | txn 14: `Gtid` 2127, **`BEGIN` 2206**, `Table_map` 2286, one `Write_rows` of 3 rows, `Xid` 2410-2441. | The same, three rows in one event. The offset was written after the whole transaction was emitted and **still names its start**. |
| non-GTID `pos 1682`, `row 1`, `event 4` | `Anonymous_Gtid` 1603, **`BEGIN` 1682**, `Table_map`, `Write_rows` (2 rows), `Table_map`, `Update_rows` (1 row), `Xid`. | `event 4` is two `Table_map`/rows pairs; `row 1` is the one row of the last event. |
| non-GTID after `stop`: `pos 2107`, `row 1`, `event 2` | a one-row insert: `Anonymous_Gtid` 2028, **`BEGIN` 2107**. | same |

Consistent with the four offsets above that carry counters, though only inferred (not read from Debezium source):
`event` counts the binlog events after `BEGIN` that were processed (each `Table_map` and each rows event), `row` counts
the rows of the last rows event. It was not checked for DDL, multi-statement transactions, rows events split by size,
compressed transactions or XA; those are **UNVERIFIED** and the design does not depend on them.

**Other behaviour that decides the design:**

- **REST reads lag.** After inserting rows, `GET .../offsets` kept returning the old offset
  (`pos 1527`, then `pos 1682`) until the 60 s flush. After `PUT /connectors/dbz-mysql2/stop`
  (`204`), the next `GET .../offsets` returned the new offset (`pos 2107`) and status was `STOPPED` with `tasks: []`.
  So: read after stop, never from a running connector.
- **A paused connector still has a position** and a `PUT .../pause` leaves tasks `RUNNING` for a moment;
  only `STOPPED` with no tasks is quiescent.
- **Server identity is not in the offset.** `server_id` (here 223344, equal to `@@server_id`) is the event's
  server id, present only once streaming; `gtids` names the server UUID inside the set. With `gtid_mode=OFF`
  nothing names the server except `server_id`.
- **The snapshot flag:** Debezium sets `snapshot` in the offset during a snapshot. The in-progress offset was
  **not captured** (a 3-row snapshot finishes inside one flush interval), so its exact shape is UNVERIFIED.
  The design refuses on any key it does not know, which covers it.
- Debezium reported record `source.snapshot` values `first`, `true`, `last` for the three snapshot rows and
  `false` for streamed ones.

**Not run, so UNVERIFIED:** DDL offsets, offsets across a binlog rotation, `snapshot` in an offset,
`transaction_id` (`provide.transaction.metadata`), heartbeat-driven offsets, Debezium on MariaDB or a
replica, whether `ts_sec` equals the header timestamp of the event at `pos` (no `mysqlbinlog` in the image;
`ts_sec` did equal `floor(source.ts_ms / 1000)` of the transaction's rows), the group name Kafka Connect uses
for a sink (`connect-<connector>` is documented, not inspected here), and everything about the
MirrorMaker 2 offsets below beyond Apache Kafka 4.0.0's `MirrorUtils` source.

Cleanup: all containers, the network and the Confluent Schema Registry image used for the sibling doc were
mine and were removed. The images `apache/kafka:4.2.0`, `connect-debezium:3.2` and `mysql:8.0` were already on
the machine and were left.

## Constraints

- Invariant 3 is the one that decides this: every record the import skips needs a proof that Debezium
  delivered it; everything unproven is delivered again. Never a skip on a guess.
- Fail closed (October rules): an offset that cannot be proven to belong to this server, this binlog and this
  table set is refused with a coded error. The unsafe path is a loudly named opt-in, never a default, and
  "documented limitation" is never the resolution.
- Positions and serialized state: the import writes no position of its own (as in Postgres). The first ack
  writes an ordinary position, so no envelope version is added and the downgrade story is the connector's
  existing one.
- The import and the Debezium connector must not read at once: no slot protects MySQL, so the CLI and the
  connector both refuse a running Debezium connector.
- External-state failures are catalogued with a test each (below). Cases that cannot be fixed yet stay as
  expected failures.
- One privilege model: the user that runs the import needs what the connector already needs
  (`REPLICATION SLAVE`, `REPLICATION CLIENT`, `SELECT`); no new grant.
- The offset reader, the flags and the cutover flow belong to the CLI design already approved; this document
  adds MySQL behaviour to them and does not redefine them.

## Decision

### The connector setting and package (MO-1, MO-2)

`cdc.import.debeziumOffset` (string, JSON: the offset map plus the Debezium settings the checks need).
`source/dbzoffset` in `conduit-connector-mysql`, no I/O in its parse and plan functions, with the same
layout as Postgres: `Setting`, `Offset`, `Plan`, `Error` with stable `mysql.import.*` codes, config path and
suggested fix. The CLI and the connector call the same package, so `--dry-run` predicts exactly what `Open` does.

The setting is honoured only when the pipeline has no position. With a position it is ignored and logged once.
A crash before the first ack recomputes the same plan, so the import is idempotent.

**Never an older connector silently ignoring it.** A build without import support that quietly ignored the
setting would, with `snapshot.enabled=false` and no position, start at the server's current binlog position
and skip everything between Debezium's offset and now. Two guards, one preferred:

1. _The SDK refuses unknown parameters (preferred)._ `config.Config.Validate` fails with
   `ErrUnrecognizedParameter` for a key that the connector's parameters neither list nor match with a `*`
   pattern (`conduit-commons/config/config.go:89-109`), and `sdk.Util.ParseConfig` calls it
   (`conduit-connector-sdk/util.go:86`). An `origin/main` MySQL build has no `cdc.import.debeziumOffset`, so it
   should refuse the pipeline. **Not run:** an attempt to call `Source.Configure` on an `origin/main` extract in
   a scratch module failed on the local Go toolchain (the module needs Go 1.26.11 and the local SDK directory
   is incomplete), and I did not read whether the MySQL source's `Configure` path reaches that validation. MO-2
   owns the test: an `origin/main` build must refuse a config carrying the key.
2. _A version pin, only if the test in 1 fails._ `builtin.Registry.NewDispenser` refuses a version it does not
   have with `CodeConnectorPluginNotFound` (`pkg/plugin/connector/builtin/registry.go:229-241`, read at
   `origin/main`; this replaces the earlier "not verified"). The match is exact, so a pin that stays would make
   **every Conduit upgrade that bumps the built-in MySQL connector refuse to start every migrated pipeline**. So
   the pin is released: `--cutover` writes the pipeline pinned (`plugin: builtin:mysql@vX.Y.Z`), and once the
   position is non-empty the CLI's `--finish-import <pipeline>` (run by `--cutover` itself when it can
   observe the first ack, otherwise by the operator) stops the pipeline, rewrites `plugin` without a version
   and starts it again, which resumes from the stored position. `inspect` shows `import_pending` while the
   setting is unconsumed. This is MO-3 work and is built only if guard 1 fails its test.

### The checks, in order (`dbzoffset` plus `Open`)

Every failure is a coded refusal. The live checks run on the connector's own dialed connection (the host
dialer), never on the Debezium connector's.

1. **Shape.** Known keys only: `ts_sec`, `file`, `pos`, `gtids`, `row`, `event`, `server_id`. Any other key,
   including `snapshot`, is refused (`mysql.import.offset_unrecognized`; for `snapshot`,
   `mysql.import.snapshot_in_progress`, the equivalent of Postgres D7). `file` and `pos` are required and
   `pos` must be at least 4. `row` and `event` are both present or both absent.
2. **Server identity.** With `gtids`: the set's UUIDs must include `@@server_uuid`
   (`mysql.import.other_server`) and `GTID_SUBSET(gtids, @@gtid_executed)` must be 1
   (`mysql.import.not_in_server_history`; this catches a restore from a backup older than the offset). Without
   `gtids`: `server_id`, when present, must equal the `server_id` in the header of the GTID event found in
   step 4; a non-GTID offset with no `server_id` (an end-of-snapshot offset on a non-GTID server was not captured)
   is **UNVERIFIED** and refused (`mysql.import.server_unprovable`).
3. **The file exists and is not purged.** `SHOW BINARY LOGS` lists `file` and `pos` is at most its size
   (`mysql.import.binlog_purged`). A refusal here is the existing "start position unavailable" case; the
   fix text says Debezium's data cannot be reached any more and a re-snapshot is the only way
   (`--allow-resnapshot`).
4. **Find the GTID event and prove the boundary, by what the binlog says, not by the counters.** One-event
   binlog dumps (the mechanism #268's `verifyPositionAnchor` uses), classified by the event at `pos`:
   - **The offset of a streamed transaction** (every captured offset with `row` and `event`). The event at `pos`
     is `Query` with statement `BEGIN`, and the transaction's GTID event **ends** at `pos`. Find it with a dump at
     `pos - 79` and accept only if the event there is `Gtid` or `Anonymous_Gtid` and its end offset (`LogPos`)
     equals `pos`. If not, scan the file from offset 4 until the event that ends at `pos` (cost bounded by the
     file size, once; the same "read the file from its start" `planResume` already does for old positions). All
     four GTID events captured on 8.0.46 were 79 bytes (1527-1606, 1827-1906, 2127-2206, and the anonymous
     1603-1682), but the size is not fixed, so 79 is a hint and the end offset and type are the proof. The next
     event after it must be the `Query BEGIN` at `pos`.
   - **The offset at the end of a snapshot** (no counters). The event at `pos` is itself `Gtid` or
     `Anonymous_Gtid` and **starts** at `pos`.
   - Anything else, a failed read, end-of-file with no event, or a compressed transaction's `Transaction_payload`
     event where `BEGIN` should be (not observed; refused until T4 observes it) is refused
     (`mysql.import.position_not_boundary`, naming the event type seen).

   The **resume point** is the start of that GTID event, in both cases. With GTIDs the event's own GTID
   (`uuid:gno`) must also satisfy two checks against Debezium's `gtids`: it is **not** in the set
   (`mysql.import.gtid_already_delivered`) and its `gno` is the end of that UUID's last interval plus one
   (`mysql.import.gtid_not_next`). The captures agree: transaction 13 follows `gtids 1-12`, 14 follows `1-13`,
   12 follows `1-11`. A set with gaps or another source UUID that does not fit is refused, not guessed at.
5. **Quiescent source connector** (CLI, and the connector when it can see it): the Debezium connector's
   status is `STOPPED` (or the connector is deleted) and has no tasks. A running or paused connector is
   `migrate.kafka_connect.connector_running`, which already exists in the Postgres code list.
6. **Timestamp.** `ts_sec` against the event header time at `pos`. Whether they are equal is UNVERIFIED,
   so v1 logs both and does not gate. When test T3 below establishes the relation, this becomes a gate and
   closes the same-UUID-restore residual for non-GTID servers; until then that residual (a restored server
   that keeps the UUID, the file name and an offset on a boundary) is the same one DeVaris is accepting in
   writing on #268, and the import window for it is from the import to the first ack.
7. **Table coverage** (next section).

### The resume plan

For an offset that passes: `from` is the start of the GTID event found in step 4, `PrevPosition` nil.
`planResume` treats that as "a fresh start, no record was delivered from here yet" and reads from `from`,
which is the boundary between two transactions. Canal reads the GTID event first, so `OnGTID` runs and sets the
transaction's `gtid`, `gtidStart` and `gtidCommitUs`. No change to `planResume` is needed; that a start at a GTID
event start (not the end of one, which `OnGTID` makes the replay point) works through canal is an assumption T1
tests, with a restart in the middle of the replay.

The result is the whole last transaction delivered again. Debezium never moves `pos` past the last
transaction until the next one starts (the table above), so this happens on every import, not only after a
crash. The duplicate bound is the row count of that transaction; a single-row insert is one duplicate, a
bulk load can be millions. Per-key order is kept (the same transaction in the same order, so invariant 4
holds). `--dry-run --peek` reads the binlog from the GTID event to the transaction's `Xid` and prints the count
and the tables (the Postgres `--peek` does the same). The compatibility report and `--json` say
"transaction `<gtid or offset>`, N rows in M tables will be delivered again".

**Exact skip is not in v1.** Every observation fits `target = the event-th event after BEGIN`,
`skipRows = row`, which `resumePlan` could consume to avoid the duplicates. It rests on an inference about
`event` that was seen on four transactions and not on Debezium's source, so it is an option to build behind a
test matrix (DDL, split rows events, multi-statement, compressed, XA) and only when the dry run lands on a rows
event with at least `row` rows. About 1 more agent-day on the build; see Open decisions.

### Anchoring the imported start (fail closed)

The first ack writes an ordinary CDC position, and #268 verifies every ordinary position on every `Open` by
re-reading its anchor event. The import must not create a window in which positions are weaker than that.

- **The problem, at #268's head `a554027`.** `cdcIterator.start` sets `eventHandler.gtid` from
  `startPosition.GTIDSet` and `gtidStart` and `gtidCommitUs` from `startPosition.Anchor`; `OnGTID` overwrites
  them when it sees a GTID event; `verifyPositionAnchor` checks the transaction's GTID event only when
  `a.GTIDStart != 0` (`event_anchor.go:197`). An import has no anchor. Resumed at `BEGIN`, `OnGTID` would never
  fire for the replayed transaction, so for the whole replay (a bulk load: millions of rows) every position
  saved would have `GTIDStart = 0` and the check would be skipped. They would also carry a `GTIDSet` copied
  from the plan, and Debezium's `gtids` is a range of the history before the transaction, while #268 compares
  one `uuid:gno` against the GTID event.
- **Rule 1: resume at the GTID event** (above). `OnGTID` then sets the three fields from the event itself, and
  from the first record every saved position has `GTIDStart`, `GTIDCommitUs` and the single GTID, exactly as a
  position written by a pipeline that was never imported. This works for `Anonymous_Gtid` too (`gtid_mode=OFF`
  writes one before every transaction, captured at 1603-1682), where the anchor is the offset and commit time
  with no GTID, as in #268.
- **Rule 2: Debezium's `gtids` is a check input and never state.** It is used by steps 2 and 4 and is never
  copied into `eventHandler.gtid` or any position. The import plan seeds `from` and nothing else. Test:
  `TestImportNeverSeedsGTIDSetFromDebezium`.
- **Rule 3: a guard that cannot be bypassed.** Before the iterator builds the first position of an imported
  start, it requires the handler to hold a GTID event's anchor (`gtidStart != 0`). If it does not, the source
  stops with `mysql.import.anchor_missing` instead of writing a weaker position.
  `// guard: import-first-position-anchored tests=TestImportStartWithoutGTIDEventIsRefused`.
- **Verification on first open.** Before the first ack nothing is saved, so "the first open" is the import's own
  checks: steps 2 to 4 re-read the exact event (type, end offset, GTID, header `server_id`), and when streaming
  starts the handler compares the GTID event it reads with the one the plan found (offset and commit time);
  a mismatch is `mysql.import.position_event_mismatch`. After the first ack the ordinary #268 verification
  applies to every restart, including one in the middle of the replayed transaction.
- **Fails closed when it cannot:** a server whose binlog has no GTID or anonymous GTID event at the boundary
  (MariaDB is refused as in #268), a GTID event not found, one that is not the next GNO, or an anchor that is
  missing at the first position. Each is a coded refusal; none falls back to resuming at `BEGIN`.
- **Dependency.** MO-2 needs #268 merged and is written to its `EventAnchor` fields; if #268 changes shape, this
  section is re-read against the merged code.

### Table coverage

The offset says nothing about which tables Debezium snapshotted. `table.include.list` today does not prove
what it was at snapshot time: with `snapshot.mode=initial`, a table added to the list later was **not**
snapshotted by Debezium either, and Conduit's `table_coverage` exists to stop exactly that being claimed as
covered (#218). If the import wrote "every configured table is `snapshotted`", it would assert something it
cannot prove. If it wrote `unverified` for all, the connector only warns on every start, which is the legacy
path, not a refusal.

So:

- `snapshot.mode` that never snapshots rows (`never`, `no_data`, `schema_only`, `recovery` families; **only
  `initial` was run, the rest are UNVERIFIED names**, the rule file is the source for the list): coverage is
  `snapshotted: []`, proven by config alone, and the connector does not snapshot.
- `snapshot.mode=initial` or `when_needed`: **prove it when the topic can**. For each table the CLI reads
  Debezium's change topic (`<topic.prefix>.<db>.<table>`) from the beginning and looks for a record whose
  `source.snapshot` is `first`, `true` or `last` (the values captured above); a table with one was snapshotted
  and is written as `snapshotted` without asking. This needs the topic to still hold its first records (topic
  retention can have removed them), and the CLI reports which tables it proved and which it could not.
  For the rest the CLI requires `--attest-snapshotted-tables <list>`, an assertion by the operator that
  Debezium snapshotted exactly these tables. It checks each exists and writes `snapshotted` for them and
  `cdc_only` for the rest of the include list. Without the flag the run refuses with
  `migrate.kafka_connect.table_coverage_unproven`, naming the unproven tables and the flag. `--dry-run`
  prints the include list and the proved set so the operator can attest the remainder.
- Why an attestation is a fail-closed interim and not a deferral: it decides only labels. With
  `snapshot.enabled=false` Conduit delivers and skips exactly the same records whatever is attested, so an
  over-attestation mislabels a gap Debezium already had; it does not introduce a loss. The refusal without it
  is the default, and the attestation is recorded in the report and in the position.
- The attestation and the proof are recorded in the compatibility report (what was proved, what was passed), and the
  position carries the sets, so a later table added to `tables` is detected by the existing check
  (`mysql.snapshot.tables_added_after_cdc`).

### Reading offsets

As in the CLI design: `--offsets-from rest` (default), `topic`, `file`. For MySQL:

- REST: `GET /connectors/{name}/offsets`, after the connector is `STOPPED`. The CLI can stop it
  (`--stop-connector`, as in Postgres) and then reads; it waits for `tasks: []`.
- Topic: key `[<connector name>, {"server": <topic.prefix>}]`; the last value per key wins and a tombstone
  means none; a `read_committed` read to the high watermark. More than one key for the same `server`
  with different connector names is `migrate.kafka_connect.ambiguous_partition`.
- The `server` value must equal the config's `topic.prefix` (`database.server.name` on old configs), else
  `migrate.kafka_connect.offset_not_found`.

### Cutover for MySQL

There is no slot, so the flow is shorter and has no fresh-slot wait:

1. Preflight: every offset-independent check (privileges, binlog format `ROW`, `binlog_row_image`, MySQL at
   least 8.0.1, server reachable, `gtid_mode` reported).
2. `PUT /connectors/{name}/stop`; wait for `STOPPED` and `tasks: []`; read the offset.
3. Run the checks above; write the pipeline (plugin pinned, `snapshot.enabled=false`,
   `cdc.import.debeziumOffset`, coverage settings); start it.
4. The journal and crash-safety of the CLI side follow the Postgres design (S9): a crash after the stop and
   before the pipeline starts leaves a stopped Debezium and no pipeline; re-running resumes from the journal and
   re-reads the (now final) offset.

**Going back to Debezium** is simpler than on Postgres and safer in one way and riskier in another. Debezium
keeps its own offset in `connect-offsets`, so restarting it resumes from where it stopped and re-delivers
whatever Conduit delivered meanwhile; nothing is lost while the binlog is retained. The risk is retention: if
the pipeline ran longer than `binlog_expire_logs_seconds` (default 30 days on MySQL 8.0, **not read from the
server here**), Debezium's offset points at a purged file. `--check-rollback` for MySQL reports the file's
availability and the days of margin.

### The other outputs

Scope is stated per rule file in `pkg/kcmigrate/rules/data`. Only rows with a shipped importer are claimed.

| Output | Where the position is | Resume mechanism | Verification state | PR |
| --- | --- | --- | --- | --- |
| Debezium Postgres | `connect-offsets`, key `[name, {"server": prefix}]` | `logrepl.import.debeziumOffset`, merged | real Debezium end-to-end test (#414) | done; CLI pending |
| Debezium MySQL | same key shape (verified above) | `cdc.import.debeziumOffset`, this document | real Debezium 3.2.4, MySQL 8.0.46, GTID on and off | MO-1 to MO-3 |
| Sink connectors (S3 sink now; Elasticsearch and JDBC sink when their rules land) | the sink task's **consumer group**, `connect-<connector name>` by default | the Conduit Kafka source with `groupID: connect-<name>` resumes from the group's committed offsets | UNVERIFIED: group name and commit timing not inspected here; Kafka's group semantics are the basis | MO-4 |
| `MirrorSourceConnector` | `connect-offsets`, key `[name, {"cluster": alias, "topic": t, "partition": p}]`, value `{"offset": N}` | The CLI commits `N+1` for each partition to a new consumer group, then the Conduit Kafka source reads with that `groupID` | from Apache Kafka 4.0.0 `MirrorUtils` and `MirrorSourceTask` source, **not run** | MO-5 |
| `MirrorHeartbeatConnector`, `MirrorCheckpointConnector` | internal topics; no data position worth importing | none | not examined; report says "no import needed" | with MO-5 |
| JDBC source, Elasticsearch and OpenSearch sink, JDBC sink | not studied; rules not landed (v0.23) | none | n/a | `kc.offset_import_unsupported`, re-snapshot only with `--allow-resnapshot` |

For sinks the proof of delivery is Kafka Connect's own: it commits a consumer-group offset only after the
sink's `preCommit`/`flush` has made the records durable downstream, so resuming at the committed offset repeats
at most what was in flight. The importer's checks (MO-4) are: the group exists and has a committed offset for
**every partition of every topic the migrated pipeline reads** (otherwise
`kafka.import.offsets_missing`), and the group has **no active members** (otherwise
`kafka.import.group_active`: the Connect task is still consuming and the two would rebalance against each
other). The Kafka source's behaviour of starting at the end when committed offsets are missing is why the first
check must be made by the importer and, as the real fix, by the connector itself (KF-1 below), because the
importer's check cannot cover a group that loses its offsets after the check. An imported Kafka pipeline has
**no saved position**, so the connector-side guard must work from the group's committed offsets alone.

For MirrorMaker 2 the offset is the last upstream offset replicated, so resume is `N+1`
(`MirrorSourceTask` adds one when it computes `nextOffsetToCommittedOffset`). The CLI mutating a consumer
group is a write to an external system, so MO-5 is Tier 1 and takes the group to be new (it refuses an existing
group with offsets: `kafka.import.group_exists`).

### KF-1: the Kafka source guard

Today (`conduit-connector-kafka` `connector.yaml`, "Resume uses the consumer group"): the position holds only the
group ID, and "if the group's committed offsets are gone ... the source starts where `readFromBeginning` says",
which with the default `false` is the end of the topic, **skipping the records written while the pipeline was
stopped**. An imported pipeline (MO-4 sinks, MO-5 MirrorMaker 2) has no position at all, so it is in that state
at its first `Open`. KF-1 makes the connector establish where it starts from the group's committed offsets, and
refuse when it cannot.

At `Open` the source lists the topics' partitions and reads the group's committed offsets for all of them with
the broker admin API, before the consumer fetches anything. Three guarded cases:

| Case | Condition | Result |
| --- | --- | --- |
| A. saved position | the position names the group and the broker has **no** committed offset for a partition | refuse `kafka.source.committed_offsets_missing`, naming the partitions |
| B. imported pipeline | no position, and `import.requireCommittedOffsets` is `true` (written by the CLI on every imported Kafka pipeline), and **any** partition has no committed offset | the same refusal; `readFromBeginning` is **not consulted** |
| C. group in use, no position | no position, no import setting, the group has committed offsets for **some** partitions but not all | refuse `kafka.source.committed_offsets_incomplete`, naming the partitions (the group is in use, so a gap is not a new group) |

Also: if the committed offsets **cannot be read** (broker error, authorization, timeout) the source refuses with
`kafka.source.committed_offsets_unreadable`; it never defaults. Where all partitions are committed, the source
resumes from them and logs the offsets at INFO.

**Never a silent fall-back.** In none of A, B or C does the source choose earliest or latest on its own. The one
way past a refusal is explicit: a setting `startOnMissingOffsets` with values `fail` (the default), `earliest`
and `latest`, which the user sets knowingly, applies only where a refusal would otherwise fire, and is logged at
WARN on every start it is used. (A partition added to a topic after the group was last committed legitimately
has no offset; under A and C the source refuses and names it, and `earliest` is the usual answer. The refusal is
the cost of not guessing.) The CLI never writes `startOnMissingOffsets`.

**Not guarded, and stated:** a brand-new group (no position, no import setting, **no** committed offsets at all)
keeps the documented `readFromBeginning` behaviour, now logged at INFO as "new consumer group". That is an
explicit configured start for a group that has never consumed, not a fallback, but with the default it still
starts at the end; whether to require a choice there is open decision 4's second question.

The setting names (`import.requireCommittedOffsets`, `startOnMissingOffsets`) are proposals for KF-1's review.
An older Kafka source given them is refused by the SDK's unrecognized-parameter validation
(`config.Validate`, `conduit-commons/config/config.go:89-109`), the same mechanism and the same unproven-here
caveat as the MySQL setting; KF-1 owns the test. Upgrade: A changes behaviour for existing pipelines that have a
position and lost offsets (today silent skip, then a coded refusal), so the release note says so and names
`startOnMissingOffsets`.

Guards, each `// guard: <name> tests=<regexp>`:

- `kafka-committed-offsets-known` (cases A and C) `tests=TestSource_Open_RefusesWhenCommittedOffsetsMissingOrIncomplete`
- `kafka-import-requires-committed-offsets` (case B) `tests=TestSource_Open_ImportRefusesWithoutCommittedOffsets`
- `kafka-offsets-unreadable-fail-closed` `tests=TestSource_Open_RefusesWhenCommittedOffsetsUnreadable`

Tests (real Kafka broker, the connector's integration suite): the three above; `TestSource_Open_NoPositionNewGroupHonoursReadFromBeginning`
(the unguarded case still works and is logged); `TestSource_Open_StartOnMissingOffsetsIsExplicitAndLogged`;
and the race the review asked for, `TestSource_Open_ImportRefusesWhenOneOffsetDeletedAfterPreflight`: commit
offsets for every partition of a topic in the group, run the importer's preflight (passes), **delete one
partition's offset** (`kafka-consumer-groups --delete-offsets`), then start the imported pipeline and require
`kafka.source.committed_offsets_missing` with that partition named and **no record delivered**.

### Error codes

`mysql.import.*` from the connector: `offset_unrecognized`, `snapshot_in_progress`, `other_server`,
`not_in_server_history`, `server_unprovable`, `binlog_purged`, `position_not_boundary`, `setting_invalid`,
`coverage_unproven`. `kafka.import.*`: `offsets_missing`, `group_active`, `group_exists`. `kafka.source.*` (KF-1):
`committed_offsets_missing`, `committed_offsets_incomplete`, `committed_offsets_unreadable`. `migrate.kafka_connect.*`
from the CLI: the existing list plus `table_coverage_unproven`, `offset_import_unsupported`. Each carries the config
path and a fix, passes through the CLI unchanged, and is listed in `llms.txt` and the docs. Exit codes follow
`20260706-deterministic-cli-exit-codes.md`. Every mode supports `--json`.

## Alternatives considered

- **The CLI writes the Conduit position directly into the pipeline's state.** One fewer connector change.
  Lost: it puts the connector's serialized format in a second program, bypasses the connector's own refusals,
  and makes the CLI responsible for envelope versions. The Postgres design rejected it for the same reasons.
- **Import with `cdc.allowUnverifiedServer`.** No new proof logic. Lost: that opt-in states "a server restored
  from a backup older than the position can make the source skip events silently"; using it as the import path
  would make the unsafe path the default one.
- **Translate Debezium's GTID set into a GTID-based start.** It would survive failover to a replica.
  Lost: the connector's canal reads by file and offset, so it needs a GTID-start mode first, which is a
  position-format change on its own; a replica's file names also differ. Failover is refused
  (`other_server`) and named as unsupported.
- **Apply Debezium's `row` and `event` counters exactly.** No duplicates. Lost for v1: the meaning of `event`
  is inferred from four transactions; a wrong skip is a loss, a re-delivery is not. Offered as an option.
- **Always re-snapshot.** What happens today. Lost: it is the cost this item exists to remove.
- **Reuse the Postgres design's `--slot-strategy`.** Lost: MySQL has no slot; adding a fake strategy would
  promise a protection that does not exist.

## Failure-mode analysis

External state, catalogued as the October rules require. Each row names its test; `expected failure` means it
stays in the suite and fails by design until fixed.

| What happens to the system behind it | Result | Test |
| --- | --- | --- |
| Binlog file purged between the offset and the import | `binlog_purged`, nothing written | purge with `PURGE BINARY LOGS`, import |
| Server replaced by a different one (new UUID) | `other_server` (GTID) or `position_not_boundary`/`server_unprovable` (no GTID) | start a second server, same file names |
| Server restored from an older backup, UUID kept, GTIDs on | `not_in_server_history` until the numbers are executed again; then caught after the first ack by #268's anchor, not by the import | restore model from #268, import; **expected failure** for the window where the GNO is re-executed |
| The same, GTIDs off | caught only if the timestamp gate (T3) is proven; otherwise **the #268 residual** | **expected failure** until T3 |
| Failover to a replica | `other_server` | two-server setup |
| Debezium still running | `connector_running` from the CLI; if bypassed (`--offsets-from file`), the connector cannot see it and two readers run: duplicates, no loss | CLI test; documented as the reason `file` import is for stopped connectors |
| Debezium offset read from a running connector | refused; and, if forced by a saved file, the offset can be 60 s old: more duplicates, never a loss (older means earlier) | file import of a stale offset delivers a superset |
| Privilege revoked after the dry run | `Open` fails; no position written | revoke and start |
| Connection half-open during the boundary read | the read has a deadline; `Open` fails | proxy that stalls |
| A pooler or proxy answers the identity query from different servers | the checks run on one connection and the dump on the same; a flip shows as `other_server` or a mismatch | proxy test as in #262 |
| Crash before the first ack | the plan is recomputed from the setting; same result | SIGKILL before ack, restart, compare delivered records |
| Crash after the first ack | an ordinary position exists; the setting is ignored | SIGKILL after ack |
| DDL between the offset and now | existing resume-across-DDL behaviour of the connector (`cdc_resume_ddl_integration_test.go` in the connector) applies, since the import is a resume from a boundary | reuse that test with an imported start |
| `table.include.list` changed since the snapshot | not detectable from the offset; requires the attestation, else refused | `table_coverage_unproven` |
| Last transaction is very large | not an error; the dry run reports the row count so the operator can plan for the duplicates | `--peek` on a 1M-row transaction |
| An older connector build gets the setting | refused by `ErrUnrecognizedParameter` (preferred, MO-2 test); else the pinned version is missing and `CodeConnectorPluginNotFound` refuses to start, and `--finish-import` later releases the pin | `origin/main` build given the key; pinned missing version |
| Restart in the middle of the replayed transaction, after the first ack | the saved position carries the full anchor (GTID offset, commit time, single GTID); `verifyPositionAnchor` passes; resume continues | T1b: SIGKILL after a first ack inside a bulk transaction, restart |
| GTID event at the boundary is not the next GNO after Debezium's `gtids`, or is in the set | `gtid_not_next` / `gtid_already_delivered`; nothing written | forged `gtids` ranges |
| The offset's `pos` is the end of a GTID event but the dump at `pos - 79` is another event | scan from the file start finds the event ending at `pos`; if none, `position_not_boundary` | server whose GTID events are not 79 bytes |
| Imported start reaches the first position without a GTID anchor | `anchor_missing`, source stops, nothing written | `TestImportStartWithoutGTIDEventIsRefused` |
| Kafka source's committed offsets lost after the pipeline has run | KF-1 case A: `kafka.source.committed_offsets_missing`; nothing delivered | delete group offsets after a first run |
| **Imported Kafka pipeline (no position), one partition's group offset deleted after the preflight** | KF-1 case B: `committed_offsets_missing`, partition named, `readFromBeginning` not consulted, nothing delivered | `TestSource_Open_ImportRefusesWhenOneOffsetDeletedAfterPreflight` |
| Imported pipeline, group offsets expired during a delay between `--dry-run` and cutover, or a `--offsets-from file` flow | the same refusal | the same test with the whole group's offsets deleted |
| No position, group partly committed | KF-1 case C: `committed_offsets_incomplete` | `TestSource_Open_RefusesWhenCommittedOffsetsMissingOrIncomplete` |
| Broker unreachable or unauthorized when reading the group's offsets | `committed_offsets_unreadable`; no default | `TestSource_Open_RefusesWhenCommittedOffsetsUnreadable` |
| Offset has a key this design does not know | refused | fuzz and golden |
| Position at the end of the log, GTID off | `position_not_boundary`: nothing proves the boundary | test on a quiet server |
| Kafka sink group still has members | `group_active` | start the Connect sink, import |
| Kafka sink group has no committed offset for a partition | `offsets_missing`; the Kafka source would start at the end | delete group offsets for one partition |

Existing behaviour on the touched path, to read with the diff: `Open` already runs the server identity, GTID
subset and anchor checks on the _saved_ position and refuses an unanchored one; the import path must not reach
those checks with an imported position that is unanchored, so it is the import plan, not a position, that
`Open` passes through, and the first ack writes the anchored one (this is the part most worth a review: a
second reader of `plan.cdcPosition` would otherwise see an unanchored position and either refuse or, with the
opt-in, accept). `planResume`'s fresh-start branch is used as is. The callers of `cdcIterator.start`'s seeding
of `gtid`, `gtidStart` and `gtidCommitUs` and the fail-open branch `if a.GTIDStart != 0` in
`verifyPositionAnchor` are the existing code the _Anchoring_ section constrains.

## Upgrade and rollback

- The setting is additive. A connector with it and no setting behaves exactly as before. An older connector
  given the setting is refused by the SDK's unrecognized-parameter validation (to be proven by MO-2's test), or,
  if it is not, by the version pin and its release step described above.
- No serialized format changes: positions are written by the existing code after the first ack. Positions
  written before this feature resume as before; imported pipelines write v1 (v4 under strict types).
- Downgrade after the first ack: the position is ordinary and the older connector reads it. Downgrade before
  the first ack: the older connector would ignore the setting; the version pin is the guard.
- Rollback of the migration (back to Debezium) is the `--check-rollback` flow above; the retention margin is
  the one number the operator needs.
- The CLI flags follow the Postgres design's deprecation rules. New error codes are public contracts.

## Observability

- Connector metrics and log lines: `mysql_import_started_total`, `mysql_import_refused_total{code}`,
  `mysql_import_redelivered_records` (records of the replayed transaction, counted until its end), and an INFO
  line with the plan (`from`, `gtids`, the Debezium `row` and `event`, the dry-run's row count) on every start
  that uses it. Logs never contain the DSN or any value.
- The compatibility report records the offset, its source (REST, topic, file), the checks run with their
  results, the attestation, and the duplicate bound.
- `inspect` shows a pipeline with an unconsumed import setting as `import_pending`, as in Postgres.
- Runbook `docs/operations/mysql-debezium-offset-import.md`: each code as symptom, diagnosis and remediation,
  plus the manual back-to-Debezium steps.

## Test plan

1. **T1, real Debezium end to end** (`conduit-connector-mysql/test/debezium`, the shape of the Postgres #414
   test): run Debezium on a MySQL with GTIDs on and off, write rows, stop the connector, import, assert the
   records Conduit delivers are exactly the transaction at the offset and everything after it, and that
   nothing Debezium delivered before it is repeated. Includes a bulk transaction.
   **T1b:** restart the pipeline after a first ack **inside** the replayed bulk transaction, with GTIDs on and
   off, and require that the restarted `Open` passes `verifyPositionAnchor` with a position whose anchor has
   `GTIDStart` and `GTIDCommitUs` set and whose `GTIDSet` is the single transaction's GTID, never Debezium's
   range.
2. **T2, golden offsets:** the offsets in this document, committed as fixtures with the Debezium and MySQL
   versions in the header; the parse and plan are asserted on each. Plus fuzz targets on `ParseSetting` and
   `ParseOffset`, and a `rapid` property that any offset that parses and passes the offline checks yields a
   plan whose `from` is the offset's own `{file, pos}` and never later.
3. **T3, the timestamp relation:** read the header timestamp of the event at `pos` for every offset in T1 and
   state whether `ts_sec` equals it. This test decides whether step 6 becomes a gate and whether the GTID-off
   restore residual closes.
4. **T4, the unverified Debezium shapes:** an in-progress snapshot offset (slow snapshot, flush interval set
   short through the worker), a DDL offset, a rotation offset, `provide.transaction.metadata`. Each either
   becomes a fixture and a handled shape, or stays refused with `offset_unrecognized` and a test that says so.
5. **Chaos:** SIGKILL before and after the first ack, mid-transaction replay, during the boundary dump.
   Verifies invariants 1 to 3 and 7 on recovery. Lives in `tests/chaos` and the connector's chaos tag.
6. **External-state suite** (the Postgres `test/externalstate` pattern): purge, replace, restore with and
   without GTIDs, failover, privilege revoke, half-open connection. The restore-without-proof cases are expected
   failures with the runner requiring the failure.
7. **Guards:** each check in the list is a `// guard: <name> tests=<regexp>` in the connector, and the guard
   mutation gate for `conduit-connector-mysql` must kill the removal of every one. The gate
   exists for `conduit` and `conduit-connector-postgres`, not for `conduit-connector-mysql`; MO-2 adds the
   same tool to the MySQL repository for `source/dbzoffset` and the new `Open` path.
8. **Upgrade:** N creates a pipeline with an imported start and runs past the first ack; N+1 resumes. And the
   reverse for the version-pin refusal.
9. **CLI:** `--json` golden for every mode, the harness (`tests/migrate`) cases for the MySQL family move from
   pending to required when their goldens exist; the harness uses the same real Debezium for the import goldens.
10. **Sinks and MM2:** real Kafka Connect S3 sink or file sink: stop, import, assert resume at the committed
    offset; a group with members is refused. MM2: a real `MirrorSourceConnector`, read its `connect-offsets`
    record and assert the key and value shape this document takes from the source.

## PR plan, risk tier and effort

Tiers follow the CODEOWNERS floor (`pkg/kcmigrate` is Tier 1; the connector repositories treat position
handling and serialization as Tier 1) and `CLAUDE.md` ("positions", "state", "serialization formats").

Effort model: the one used in #3529, in agent-days. Build days plus review rounds at 0.25 d per round, with 4
rounds for each Tier 1 PR and 1 for each Tier 2 or 3 PR. My first draft (28.0 build days, 41.75 total) used 0.5
to 0.75 d per round, 3 to 4 rounds, and build days sized by elapsed-day intuition. Throughput is the better
basis: the Postgres connector side of this feature, `pg#341`, was about +3.1k lines in 6 hours, so a PR of 1.5
to 3k lines with tests is 1.5 to 3 build days. I adopt the reviewer's build figures, each checked below.

| PR | Repo | Scope | Tier | Build | Rounds | Review | Total | Why this build figure |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| MO-1 | `conduit-connector-mysql` | `source/dbzoffset`: parse, shape and offline checks, GTID-set arithmetic, plan, errors, golden and fuzz and property tests. No I/O. Written to #268's types | 1 | 1.5 | 4 | 1.0 | 2.5 | about 1.5k lines, the shape of `pg#411` |
| MO-2 | `conduit-connector-mysql` | `cdc.import.debeziumOffset` in `Open`, live checks (identity, GTID subset, purge, GTID-event find with scan fallback, `gtid_not_next`), the anchoring rules and guard, table coverage, SDK-refusal test, chaos and external-state tests, real-Debezium e2e incl. T1b. Needs #268 merged | 1 | 3.5 | 4 | 1.0 | 4.5 | the largest: wiring, the anchor work and three test suites; the tests dominate. 4.5 if T4 forces a handled snapshot-offset shape |
| MO-3 | `conduit` | CLI for MySQL: stop, read, dry run (`--peek` row count), proof from the change topic and `--attest-snapshotted-tables`, cutover, `--check-rollback`, report fields, harness goldens; `--finish-import` and the pin only if MO-2's SDK-refusal test fails. Needs the CLI design's shared surface (#3004) | 1 | 2.5 | 4 | 1.0 | 3.5 | glue over MO-1's package and the Postgres CLI's journal and offset readers. +2.0 build if #3004 has not landed |
| KF-1 | `conduit-connector-kafka` | **Kafka source never starts from an unestablished position** (design below, _KF-1: the Kafka source guard_): saved-position case, no-position case with an incomplete group, and the explicit `import.requireCommittedOffsets` setting the CLI writes on every imported Kafka pipeline. Coded errors, guards, chaos and upgrade tests, runbook | 1 | 1.5 | 4 | 1.0 | 2.5 | the logic is one committed-offsets read and three branches; the tests (six cases, a deleted-offset race, upgrade) are the bulk. 2.0 if the broker admin client needs wiring the source does not have |
| MO-4 | `conduit` | Sink group import: CLI preflight (`offsets_missing`, `group_active`), and writes `groupID` and `import.requireCommittedOffsets: true` on the pipeline. Needs KF-1 | 1 | 1.5 | 4 | 1.0 | 2.5 | a preflight over the Kafka admin client the CLI already uses for the topic reader, plus two settings in the emitted pipeline |
| MO-5 | `conduit` | MirrorMaker 2: read `connect-offsets`, commit `N+1` to a new group, refuse an existing one; writes `groupID` and `import.requireCommittedOffsets: true` on the pipeline. Needs KF-1 | 1 | 1.5 | 4 | 1.0 | 2.5 | one reader, one group commit, refusals |
| MO-6 | `conduit` | Runbooks, `llms.txt`, `conduit.io` docs, `--json` goldens, harness promotion, release notes text | 2 | 0.75 | 1 | 0.25 | 1.0 | docs and goldens |
| | | | | **12.75** | | **6.25** | **19.0** | |

Ranges and assumptions: MO-3 is 3.5 only if the shared CLI surface (#3004) has merged; add 2.0 build if its
flags, offset readers and journal are still to be written. The exact-skip option adds about 1 build day to MO-2
and is not counted. KF-1 is independent of MO-1 to MO-3 and can run in parallel; MO-4 and MO-5 wait for KF-1.
MySQL resumes without a re-snapshot after MO-3 (10.5 agent-days of this plan in sequence: MO-1, MO-2, MO-3),
sinks after KF-1 and MO-4.

## Open decisions for DeVaris

1. **Table coverage when `snapshot.mode=initial`.** Options: require an operator attestation and refuse
   without it (recommended), assume the current include list and mark it `unverified` (the legacy warning
   path), or refuse always. **Recommendation: attestation.** The assumption path asserts what the offset
   cannot prove and the existing `unverified` handling only warns; the October rules say not to continue on a
   state that cannot be evaluated. The cost is one required flag on the commonest case.
2. **In-flight transaction: re-deliver or skip exactly.** Options: re-deliver the whole last transaction
   (recommended for v1), or interpret `row` and `event` for an exact resume. **Recommendation: re-deliver.**
   Zero loss risk, no change to `planResume`; the duplicate bound is reported. Exact skip is about 3 days more
   and depends on a semantic inferred from four transactions. Revisit after T4 widens the evidence.
3. **GTID-off servers and the restore residual.** This import **follows your decision on #268**: it inherits
   that residual for GTID-off servers (a restored server that keeps the UUID, the file name and an offset on a
   boundary, same microsecond). If you accept the residual in writing on #268, GTID-off imports proceed and state
   it in the report. **If #268's residual is not accepted in writing, GTID-off imports refuse
   (`mysql.import.server_unprovable`) until T3 settles whether `ts_sec` can gate it** (the earlier option two).
   **Recommendation: decide it once, on #268.** The window here ends at the first ack.
4. **Kafka source skips when committed offsets are missing.** An existing data-loss path of
   `conduit-connector-kafka`, and, unlike what the first revision said, **not only for pipelines that have a
   saved position**: an imported sink or MM2 pipeline starts with none. It is a row in the plan, **KF-1 (Tier 1,
   2.5 agent-days)**, to land before MO-4 and MO-5, with a connector-side guard for the no-position case. Options:
   fix it (recommended), or rely on the importer's preflight, which cannot cover a group that loses its offsets
   between the preflight and `Open`. Under the October rules the gap stays open until KF-1 merges. **Second
   question:** should a brand-new group with no commits and a default `readFromBeginning` also refuse until the
   user chooses? That is a breaking change for every new Kafka pipeline and is **not** in KF-1; I recommend a
   separate decision.
5. **Order of work.** Options: MySQL, sinks, MM2 (recommended), or sinks first. **Recommendation: MySQL
   first,** because it is what the roadmap item names and its design is verified; sinks next, because they are
   most of the installed base but their semantics are UNVERIFIED here and want their own real-Connect run.
6. **Support statement.** Failover to a replica and MariaDB are refused. **Recommendation: say so in the
   docs and the report**, with the re-snapshot path as the documented way, never a silent fallback.

## Related

- `20261012-migrate-debezium-postgres-offset-import.md` and the connector design it points to: the model
  this follows.
- `20261012-migrate-kafka-connect.md`, `20261014-migrate-kafka-connect-mapping-and-harness.md`: the command,
  the rules and the harness.
- `conduit-connector-mysql`: PR #262 (merged) and #268 (open) for server identity and the anchor, #265 (open)
  for envelope version 4, `docs/design-documents/20261012-cdc-snapshotted-tables.md` for coverage.
- `20261203-kafka-connect-rest-api-compatibility.md`: the REST adapter defers `offsets` to this work.
- `docs/postmortems/20261021-data-loss-and-process-failures.md`: the rules this design is written against.
- `ROADMAP.md`, v0.23 "Drop-in": "Offset import for the other `migrate` outputs".
