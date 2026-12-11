# SQL Server CDC on native change tables: a log-based source, no triggers

## Summary

**Status: Proposed (2026-12-09), revised 2026-12-09 after review at 9c3cada.** Design only. No connector code until
DeVaris decides the items still open in _Open decisions_. Decided by DeVaris on 2026-12-09 ("Stream B"): design SQL
Server CDC on SQL Server's own change tables (`sys.sp_cdc_enable_db`, `cdc.fn_cdc_get_all_changes_*`, LSNs), not
triggers.

Decided by DeVaris on 2026-12-09, after the first review (recorded again in _Open decisions_):

1. **No trigger stopgap.** The labs trigger connector is not certified, as an interim or otherwise. Native CDC targets
   **v0.25**. v0.24 has no native SQL Server connector: the only v0.24 option is the Debezium SQL Server connector on
   the Kafka Connect JAR host preview, and that preview is itself still a design (`20261203-kafka-connect-jar-host.md`).
   Say so in the docs and the roadmap; do not imply more.
2. **No per-key reordering at the snapshot handoff**, and no lock opt-in as the fix. This document adopts the key-skip
   design (below), verified on a real server.
3. **Schema drift halts by default.** Evolve or DLQ come later, through engine-wide schema contracts. The halt error
   names the table, the old and the new capture instance, and the next step.

Roadmap items touched: v0.24 "MongoDB CDC ... and SQL Server CDC (the trigger-based labs connector certified as an
interim; log-based capture later)", v0.24 "Kafka Connect connector JAR host (preview) ... the path to Debezium-grade
CDC for SQL Server", v0.25 "**Catalog:** log-based SQL Server CDC begins (v0.25 or later)". This document removes the
trigger interim (see _Alternatives_) and builds one new source connector. Risk tier of this document: Tier 2 (docs
only). Per-PR tiers are in _PR plan_.

The proposal in six lines:

1. Build a new connector, `ConduitIO/conduit-connector-sqlserver`, source only. It reads
   `cdc.fn_cdc_get_all_changes_<instance>` with `'all update old'`, merges the capture instances of all configured
   tables by `(__$start_lsn, __$seqval, __$operation)`, and emits OpenCDC records with before-images. It never writes
   to the source database.
2. Position = commit LSN + seqval + operation ordinal, plus a **recovery-fork GUID** pinned at `Open` and the identity
   of each capture instance, in a versioned JSON envelope (`"v":1`). Resume re-reads the transaction at the position
   and skips what was already delivered (at-least-once).
3. Fail closed on every external-state case we could reproduce: change data aged out by the cleanup job
   (`sqlserver.cdc_data_expired`), CDC disabled or re-enabled (`sqlserver.cdc_instance_replaced`), restore from backup
   (`sqlserver.recovery_fork_changed`), schema drift the capture instance cannot see (`sqlserver.schema_drift`), a
   stopped capture job (a stall reason, not a silent idle).
4. Snapshot without reordering and without a write: fix the view with a `SNAPSHOT` transaction, read `L0`, wait until
   capture has passed the snapshot point (observed through `sys.dm_cdc_log_scan_sessions`), read the key set `K`
   changed after `L0`, copy the snapshot **skipping `K`**, stream from `L0`. Measured on a 6,000-update burst: 609
   stale replays with a plain copy, **0** with key-skip, 0 gaps; an idle table passes the barrier in about 1.4 s.
5. `fn_cdc_get_max_lsn()` is `NULL` before capture has run (fresh enable). The connector checks the fork first and
   treats `NULL` as "capture not started": wait, then `sqlserver.capture_not_started`. Never `cdc_not_enabled`.
6. About 45 agent-days over PRs 1 to 9 (50.5 with the labs destination and an AG CI job); `migrate kafka-connect`
   gets a `debezium-sqlserver.yaml` rule file in the same train.

## Context

### Inventory (what exists, and what each piece gives us)

| Asset | State today | Verdict |
| --- | --- | --- |
| `conduitio-labs/conduit-connector-sql-server` (v0.1.1, 2026-10-08, Apache-2.0; HEAD `f44a49e` read on 2026-12-09) | Source **and** destination in one module. The source is trigger-based. Driver `denisenkom/go-mssqldb` v0.12.3 | Source: **do not reuse, do not certify**. Destination: separate evaluation (see below) |
| Debezium SQL Server connector (3.7.1.Final stable docs; 3.8.0.Alpha2 plugin published) | Reference behaviour; uses CDC change tables, direct table reads by default (`data.query.mode=direct`), a schema history store | Parity reference and migration source |
| Kafka Connect JAR host (`20261203-kafka-connect-jar-host.md`, v0.24 preview) | Designed, names Debezium SQL Server as the roadmap's first target after Postgres | Optional compatibility path, not the product |
| `conduit-connector-protocol` `Source.Lag` (`20261203-connector-observability-lag.md`) | Designed, additive, module v0.13.0 | Hook for SQL Server lag; no new protocol change from this document |
| `pkg/kcmigrate/rules/data/` | Rule files for `debezium-mysql`, `debezium-postgres`, `jdbc-source`, sinks, MirrorMaker. **No SQL Server rule file** | New `debezium-sqlserver.yaml` |
| `docs/catalog-inventory.md:428` | "SQL Server ... BUILD (log-based reader); the trigger implementation stays as a fallback" | This document narrows it: the trigger implementation stays in labs, uncertified |

What the labs source does, read from `source/iterator/iterator.go` and `queries.go` at `f44a49e`:

- `SetupCDC` runs `ALTER TABLE ... ADD` for an operation-type column, a datetime column and `BIGINT IDENTITY(1,1) NOT
  NULL
  PRIMARY KEY` on a tracking table, and creates three `AFTER INSERT/UPDATE/DELETE` triggers on the **user's table**.
  The update trigger selects from `inserted`, so an update record has no before-image. `text`, `ntext` and `image`
  columns are refused (SQL Server cannot read them inside triggers).
- One table per connector instance (`orderingColumn` is required), position is `{IteratorType, CDCID, Time}`, tracking
  rows
  are deleted after the ack.
- The triggers run inside the application's transaction, so a slow or failing tracking insert slows or fails the
  application's write. That is a write-path dependency on our connector that log-based capture does not have.

### How SQL Server native CDC works (what the design leans on)

A capture job (SQL Server Agent) scans the transaction log and writes each committed change into a **change table**
`cdc.<instance>_CT`, plus one row per transaction into `cdc.lsn_time_mapping`. A cleanup job removes rows older than the
retention and moves each instance's low endpoint (`start_lsn`) up. Consumers read through table-valued functions that
take an LSN range. Microsoft documents the validity rule: the requested range must be fully inside the capture
instance's validity interval ("If the low endpoint of the extraction interval is to the left of the low endpoint of the
validity interval ..."; [About change data
capture](https://learn.microsoft.com/en-us/sql/relational-databases/track-changes/about-change-data-capture-sql-server),
fetched 2026-12-09). There is **no consumer registration**: unlike a Postgres slot, nothing tells SQL Server that
Conduit still needs a range. Retention is time, and only time. That single fact drives the failure-mode design.

## Constraints

- **Invariants 1 to 7 of `CLAUDE.md` hold.** Specific consequences are in _Invariants_.
- **No writes to the source database in the default configuration.** Setting up CDC needs `db_owner`; reading it does
  not
  (verified, see _Permissions_). The connector's account is read-only. Anything that needs a write (a fence table, a
  heartbeat) is an opt-in, loudly named setting.
- **No new engine or protocol primitive.** The connector uses the existing source plugin interface and the optional
  `Source.Lag` hook from the observability design. No change to `conduit-connector-protocol` is proposed here.
- **Fail closed at decision points** (October 2026 rules). A missing, replaced or unverifiable external resource stops
  the
  source with a coded error. The unsafe path is an explicit opt-in.
- **Standalone plugin**, Go, driver `github.com/microsoft/go-mssqldb` (the maintained successor of `denisenkom`; license
  to be checked in PR 1, open decision 5).
- **SQL Server 2016 SP1 and later, Standard or Enterprise** (Debezium's stated floor; CDC on Standard from 2016 SP1).
  Tested in CI on 2022 Developer on Linux. 2019 and 2025 images are CI matrix items, not verified here.
- No performance claims. Throughput numbers need benchi (`CLAUDE.md`); this document makes none.

## Premises verified against a real server

All runs on 2026-12-09. Server: `mcr.microsoft.com/mssql/server:2022-latest`, image digest
`sha256:aa8b3d8c1fcfbc2613c30c9f47df4cdb83cca7d1af3793809be23d9268dc8aff`, reporting
`Microsoft SQL Server 2022 (RTM-CU28-GDR) (KB5133578) - 16.0.4335.5 (X64) ... Developer Edition (64-bit) on Linux
(Ubuntu 22.04.5 LTS)`,
`MSSQL_PID=Developer`, `MSSQL_AGENT_ENABLED=true` (`sys.dm_server_services` showed `SQL Server Agent (MSSQLSERVER) |
Running`).
Docker Desktop 29.6.2 on Apple Silicon, so the image ran **linux/amd64 under emulation**: timings are indicative, and
the
server exited once with code 139 during the run (see row 14). Compose project `mssqldesign-cdc`, port 56611, torn down
with `down -v` afterwards. Database `shop`, FULL recovery, table `dbo.orders(id INT PK, customer NVARCHAR(50), amount
DECIMAL(10,2))`,
enabled with `sys.sp_cdc_enable_db` and `sys.sp_cdc_enable_table @role_name=NULL, @supports_net_changes=1`.

| # | Premise | Command (abridged) | Result |
| --- | --- | --- | --- |
| 1 | CDC jobs are created with these defaults | `SELECT job_type, maxtrans, maxscans, continuous, pollinginterval, retention FROM msdb.dbo.cdc_jobs` | capture: `500, 10, 1, 5, 0`; cleanup: `0, 0, 0, 0, 4320` (3 days). The docs say "a maximum of 1000 transactions per scan cycle"; this build reports 500 |
| 2 | Order within one transaction: `(__$start_lsn, __$seqval, __$operation)`; all rows of a transaction share the commit LSN | one transaction: 3 inserts, `UPDATE ... SET amount=amount+10`, a delete; then `fn_cdc_get_all_changes_dbo_orders(min,max,'all update old')` | One `__$start_lsn` (`0x0000002B000007800023`) for the 11 rows; `__$seqval` strictly increasing `...1B`, `1C`, `1D`, `1E`, `1F`, `20`, `21`. Update gives `op 3` (before) then `op 4` (after) **with the same seqval** (`...1E`) |
| 3 | The raw change table is **not** stored in order | `SELECT ... FROM cdc.dbo_orders_CT` | Rows for id 1, 2, 3 appear grouped by key, not by LSN. Order must come from `ORDER BY`, never from scan order |
| 4 | A primary-key update is split into delete + insert | `UPDATE dbo.orders SET id=20 WHERE id=2` | `op 1` (id 2) and `op 2` (id 20) with the same `__$start_lsn` and the same `__$seqval` (`0x0000002B000007900002`), delete first |
| 5 | LSNs are binary(10), big-endian, compare with bytewise order; commit order across transactions is monotonic | the three transactions of row 2 | `0x...780023` < `0x...880003` < `0x...900004`, matching `tran_end_time` in `cdc.lsn_time_mapping` (`06:52:25.410`, `.413`, `.413`) |
| 6 | `fn_cdc_get_max_lsn()` is capture progress, not the log end | row 11 | It moves only when the capture job commits a batch |
| 7 | Capture latency | T-SQL loop: insert, poll `cdc.dbo_orders_CT` every 50 ms, 6 samples, 2.3 s apart | `pollinginterval=1`: min 688 ms, avg 780 ms, max 980 ms. `pollinginterval=5` (default): min 413 ms, avg 2326 ms, max 2753 ms. Emulated server; read as "about the polling interval plus a scan" |
| 8 | Capture job stopped means no progress and no error | `sys.sp_cdc_stop_job 'capture'` then an insert and a wait for the change row | The wait never ended (killed at 120 s). `sysjobactivity` showed `cdc.shop_capture` with a `stop_execution_date`. `fn_cdc_get_max_lsn()` stays flat. **Silent from the consumer's side** |
| 9 | Retention cleanup moves the low endpoint, and a stale `from_lsn` is an error | `sp_cdc_change_job @job_type='cleanup', @retention=1`; wait 75 s; `sp_cdc_start_job 'cleanup'`; read from the old LSN | `fn_cdc_get_min_lsn` moved from `0x0000002A00000B680040` to `0x0000002B00000CC00003`; change rows 31 to 2; `change_tables.start_lsn` equals the new min. Reading from an LSN below min: `Msg 313, Level 16, State 3 ... An insufficient number of arguments were supplied for the procedure or function cdc.fn_cdc_get_all_changes_ ...`. `fn_cdc_map_lsn_to_time(<old lsn>)` returned `NULL` |
| 10 | Cleanup keeps the newest transaction at or before the cutoff, so an idle consumer whose position is that transaction is not falsely expired | position `P = fn_cdc_get_max_lsn()` before the cleanup | after cleanup `min_lsn == P` (`0x0000002B00000CC00003`), and `lsn_time_mapping` kept `P` and the next row. `P >= min_lsn` means safe; `P < min_lsn` means something between may be gone |
| 11 | Schema change: ADD COLUMN is invisible to the existing instance | `ALTER TABLE dbo.orders ADD region NVARCHAR(10) NULL`, insert with `region='EU'` | `cdc.dbo_orders_CT` row has `id, customer, amount` only, **no error and no region**. `cdc.captured_columns` for `dbo_orders`: 3 columns. `cdc.ddl_history` recorded the DDL with `required_column_update = 0` |
| 12 | A second capture instance starts when it is created, not at the DDL; the limit is two | `sp_cdc_enable_table ... @capture_instance='dbo_orders_v2'`, then a third | v2 `start_lsn` = creation time (`create_date 06:59:01`). Third: `Msg 22962 ... A table can have at most two capture instances.` Both instances captured the same later insert (902). Changes between the DDL and v2's creation exist **only** in v1 and only with v1's column list |
| 13 | DROP COLUMN and ALTER COLUMN | `ALTER TABLE dbo.orders DROP COLUMN customer`; `ALTER COLUMN amount DECIMAL(18,4)` | After drop, v1 and v2 keep the column in the change table and write `NULL` (id 903: `customer = NULL`) with no error. After widening, both change tables took `1.2345` and the CT column became `decimal(18,4)`; v1 and v2 stayed usable |
| 14 | Server SIGKILL and a crash | `docker kill` after an insert; restart | `exit 139` once earlier during the run (emulation, not evidence about the product); after `docker kill` and restart: database ONLINE, the pre-kill row is in both the base table and the change table, capture job running again (`start_execution_date` after restart), `recovery_fork_guid` unchanged (`4984E329-6301-474D-AB9E-161CD2BB1E06`) |
| 15 | Disabling and re-enabling a **table** replaces the instance | `sp_cdc_disable_table ... 'dbo_orders_v2'`, insert 920, `sp_cdc_enable_table` again | Instance count dropped to 1; `fn_cdc_get_min_lsn('dbo_orders_v2')` returned `0x00000000000000000000` while disabled. Re-enabled instance: `object_id` changed (`1461580245` to `1845581613`), `create_date` and `start_lsn` newer, row 920 (written while disabled) **absent** from the new change table |
| 16 | Disabling and re-enabling the **database** | `EXEC sys.sp_cdc_disable_db`, then `sp_cdc_enable_db` | `is_cdc_enabled = 0`; `OBJECT_ID('cdc.change_tables')` `NULL`; `msdb.dbo.cdc_jobs` no longer existed (`Invalid object name`). After `sp_cdc_enable_db`: `fn_cdc_get_max_lsn()` `NULL`, `cdc.change_tables` with 0 rows: **all capture instances and history are gone** |
| 17 | Restore from backup: LSN goes backwards, then reuses the number space with different content | `BACKUP DATABASE shop`, insert ids 50 and 51 (`P = 0x0000003700001C780005`), `RESTORE ... WITH REPLACE, KEEP_CDC`, then new inserts ids 60 to 62 | After restore `fn_cdc_get_max_lsn() = 0x0000003700001828001C` (below `P`; ids 50, 51 gone). New writes got `0x...35400005`, `0x...35600004`, `0x...37C80003`, all **above** `P`. A consumer holding `P` would resume without any error and never learn that rows 50 and 51 do not exist. `database_guid`, `family_guid` and `sys.databases.create_date` were **unchanged** by the restore; `recovery_fork_guid` changed across the second restore (`9B37BC00-837F-48AB-8F5E-325956123107` to `4984E329-6301-474D-AB9E-161CD2BB1E06`; the value before the first restore was not recorded). The capture job showed `running` after the restore but did not capture until `sp_cdc_stop_job` + `sp_cdc_start_job` |
| 18 | Snapshot to stream, without gap | Writer inserting 400 rows at 40/s; in a `SNAPSHOT` transaction: `@L0 = fn_cdc_get_max_lsn()`, copy rows; later stream `fn_cdc_get_all_changes(increment(@L0), max)` | snapshot 105 + stream 295 = 400 rows, 0 in both, 0 in neither (capture was keeping up) |
| 19 | The same, under a burst (capture lagging) | writer inserting 20,000 rows in autocommit with no delay, snapshot opened 2 s in | snapshot 2,119, stream 18,702, **in both 821**, **in neither 0**, table 20,000. So: no gap; duplicates are exactly the commits between the capture progress at `@L0` and the snapshot point |
| 20 | Permissions | user `conduit` (login, `CHECK_POLICY=OFF`), table `dbo.gated` with `@role_name='cdc_reader'` | (A) no grants: `Msg 229 SELECT permission was denied on the object 'fn_cdc_get_all_changes_dbo_gated'`; (B) `GRANT SELECT` on the table, not in the role: still denied; (C) `GRANT SELECT` + `ALTER ROLE cdc_reader ADD MEMBER conduit`: function returns rows. Direct `SELECT FROM cdc.dbo_gated_CT` as C: `Msg 229` (needs its own grant). `sp_cdc_help_change_data_capture`, `fn_cdc_get_min_lsn`, `fn_cdc_get_max_lsn`, `fn_cdc_map_lsn_to_time` and `cdc.lsn_time_mapping` worked for C; `cdc.change_tables` needs its own grant. `sys.dm_cdc_log_scan_sessions` needs `VIEW DATABASE STATE` (worked after the grant). `sys.dm_db_log_stats` and `sys.dm_server_services` need server-level performance state (`Msg 300`). `sp_cdc_enable_table` as C: `Msg 22904 ... DBO privileges are required.` |
| 21 | Change Tracking is not enough | `ALTER DATABASE ... SET CHANGE_TRACKING = ON`, insert id 1, two updates, insert id 2, delete id 2; `CHANGETABLE(CHANGES dbo.t, 0)` | Two rows: `(version 3, I, id 1)` and `(version 5, D, id 2)`. The two updates are collapsed, id 2's insert is gone, there are no column values and no before-image |
| 22 | A fresh enable has no max LSN until capture runs, and rows older than the enable are not captured | new database `fresh`, `ALLOW_SNAPSHOT_ISOLATION ON`, table with ids 1, 2, `sp_cdc_enable_db` then `sp_cdc_enable_table`, insert id 3 | `fn_cdc_get_max_lsn()` is `NULL` right after `sp_cdc_enable_db` and right after `sp_cdc_enable_table`, while `fn_cdc_get_min_lsn('dbo_a')` is already `0x0000002A00000B600034`. One second later max LSN is `0x0000002B000004600003` and the change table holds one row (id 3; ids 1 and 2 are absent). The independent review run saw `NULL` also after a `KEEP_CDC` restore until the capture job ran; in this run's restore (row 17) the restored value was returned |
| 23 | Key-skip: no gap, no stale replay, and the barrier is what makes it exact | 2,000-row table, `ALLOW_SNAPSHOT_ISOLATION ON`, 6,000 autocommit updates to random keys (`v = v + 1`), snapshot transaction opened 1.5 s into the burst: first statement `L0 = fn_cdc_get_max_lsn()`, `Ts = SYSDATETIME()`; second connection: barrier (wait until `empty_scan_count` of the latest `sys.dm_cdc_log_scan_sessions` row grew by 2), `K = DISTINCT id` from `fn_cdc_get_all_changes(increment(L0), max, 'all')`; the snapshot copies all rows (control) and rows not in `K`; after capture quiesced, every stream event after `L0` is compared with the copies | Barrier wait 6,843 ms (capture lagging), `K` = 1,866 keys, copy skipping `K` = 134 rows, 5,272 stream events. Stale replays (event value less than or equal to the copied value): **609** against the full copy, **0** against the key-skip copy. Final value (last stream event, else copy) differs from the table for **0** keys (no gap). Control with the barrier off: `K` empty after 9 ms, **464** stale replays, 0 gaps: the barrier is necessary |
| 24 | Idle table, and the `from > to` call | the same harness with no writer; then `fn_cdc_get_all_changes(increment(L0), max, 'all')` on an idle database | Barrier completed in 1,395 ms (capture `pollinginterval=1`), `K` empty, copy 2,000 rows, 0 stale, 0 gaps; waiting for `fn_cdc_get_max_lsn()` to move would never end. With `increment(L0) > max`: `Msg 313, Level 16, State 3 ... An insufficient number of arguments were supplied for the procedure or function cdc.fn_cdc_get_all_changes_ ...`, so the reader must guard the call. The default `pollinginterval=5` run was not measured (the job change did not apply without a restart) |

**UNVERIFIED** (no local way to run it, or not run):

- The vendor documentation for `sys.dm_cdc_log_scan_sessions.empty_scan_count` does not state that an empty scan proves
  the
  log is consumed through its start; the barrier rests on rows 23 and 24 and on the exactness test, not on the docs.
  Other versions (2019, 2025) and Standard edition were not run.
- Always On availability group failover: whether `recovery_fork_guid` changes on a planned or forced failover, and
  whether the capture job moves with the AG. The docs say the capture and cleanup jobs must be created on the primary
  and
  every possible primary, and that after failover the former secondary runs them
  ([CDC and Always
  On](https://learn.microsoft.com/en-us/sql/database-engine/availability-groups/windows/replicate-track-change-data-capture-always-on-availability?view=sql-server-ver16),
  acquired 2026-06-04; [CDC and other
  features](https://learn.microsoft.com/en-us/sql/relational-databases/track-changes/change-data-capture-and-other-sql-server-features?view=sql-server-ver17),
  acquired 2026-11-21).
  The same page recommends enumerating changes on a **secondary** replica; this design reads from whatever endpoint it
  is
  given and treats a read-only secondary as an open item (UNVERIFIED: whether `sys.fn_cdc_*` run on a readable secondary
  and whether `fn_cdc_get_max_lsn()` is consistent there).
- Point-in-time restore to a new database name (`KEEP_CDC` to a different name), log shipping, Azure SQL behaviours.
- SQL Server 2019 and 2025 images, Standard edition.
- Debezium's offset string format and its exact resume semantics (no Debezium run was made; row 22 in
  _`migrate kafka-connect` mapping_ depends on it).
- `datetime` to UTC conversion of `tran_end_time` (it is `datetime` with no zone; the design stores the LSN, not the
  time,
  and sets `opencdc.createdAt` only with a configured `serverTimezone`, see _Record shape_).
- `sys.fn_cdc_get_all_changes` throughput; the number of rows `fn_cdc_get_all_changes` returns per call at `to` far
  above `from`
  (batching rule below is a design choice, not a measurement).

### Documentation cited

| Source | URL | Date |
| --- | --- | --- |
| Debezium connector for SQL Server (stable, 3.7) | <https://debezium.io/documentation/reference/stable/connectors/sqlserver.html> | fetched 2026-12-09 |
| Debezium 3.8 release series (3.8.0.Alpha2 plugin) | <https://debezium.io/releases/3.8> | acquired 2026-12-04 |
| Debezium 3.7 release notes (SQL Server fixes, e.g. dbz#2800 two instances sharing `start_lsn`) | <https://debezium.io/releases/3.7/release-notes.html> | acquired 2026-11-20 |
| About change data capture (SQL Server, Azure SQL MI) | <https://learn.microsoft.com/en-us/sql/relational-databases/track-changes/about-change-data-capture-sql-server> | fetched 2026-12-09 |
| CDC with Azure SQL Database | <https://learn.microsoft.com/en-us/azure/azure-sql/database/change-data-capture-overview> | fetched 2026-12-09 |
| Replication, Change Tracking, CDC and Always On | <https://learn.microsoft.com/en-us/sql/database-engine/availability-groups/windows/replicate-track-change-data-capture-always-on-availability?view=sql-server-ver16> | acquired 2026-06-04 |
| Track data changes (CDC vs Change Tracking) | <https://learn.microsoft.com/en-us/sql/relational-databases/track-changes/track-data-changes-sql-server> | fetched 2026-12-09 |

## Alternatives considered

### A. Trigger-based capture (the labs connector, the roadmap's interim): lost

- Write-path coupling: the trigger runs in the application's transaction (see the inventory).
- Mutates the customer's schema: `ALTER TABLE ... ADD` three columns and an IDENTITY primary key on the tracking table.
  A
  connector that can fail halfway through that sequence leaves the user's table altered.
- No before-image on updates (it selects from `inserted`), so `UPDATE` records cannot carry `before`, and Debezium
  parity
  and `migrate` output shape are out of reach.
- One table per connector; `text`/`ntext`/`image` refused; positions are `{CDCID, Time}` with no server identity.
- It is not a smaller step toward native CDC: nothing in it (positions, schema, ack handling) carries over. Certifying
  it puts a "supported" label on a mechanism we intend to replace and creates a migration (a re-snapshot, since there is
  no LSN) for
  every user who adopts it. **Decided 2026-12-09: remove "the trigger-based labs connector certified as an interim" from
  ROADMAP.** Keep the repository in labs, unchanged.

### B. Debezium SQL Server on the Kafka Connect JAR host: lost as the product, the v0.24 option

- For: exact Debezium behaviour, envelope and offsets, no new code beyond what the JAR host needs anyway.
- Against: a JVM sidecar and a Kafka-shaped schema-history store (a durable directory, a PersistentVolume on Kubernetes)
  for a source whose only extra requirement is an LSN; positions that live in Connect offset semantics rather than
  Conduit's own; the ack path goes through the wrapper's strict FIFO (revisit item in the JAR host design). It is also a
  preview in v0.24 with SQL Server second in its own order.
- Conclusion: SQL Server is the one database where Conduit can read the vendor's own change tables from a thin Go
  connector. The JAR host remains the way to run Debezium **as is** for users who need the Debezium envelope; it is not
  the answer to "SQL Server CDC in Conduit".

### C. Change Tracking: lost

Verified (row 21): it records that a row changed and its key, not the values, not the intermediate states, not a
before-image. Updates collapse. A connector would have to re-read the base table for every key, which also loses
deletes' values and misses a value that changed twice between reads. Not CDC.

### D. Read the transaction log directly (fn_dblog, a third-party log reader): lost

Undocumented, unsupported, version-fragile, and needs sysadmin. Native change tables are the supported interface.

### E. Query the change tables directly (Debezium's default `direct` mode): lost for v1

Debezium defaults to `data.query.mode=direct` and offers `function`. Direct mode needs an explicit `SELECT` grant on
every
`cdc.<instance>_CT` (verified: `Msg 229` for a user in the gating role) and is not covered by the gating role. The
function API
enforces the validity interval (the 313 error in row 9 is the **detector** we want) and the gating role. We use the
functions. Cost: one call per instance per batch. Revisit only if benchi shows the function wrapper is the bottleneck.

### F. Snapshot handoff designs: plain `L0` handoff, locks, DBLog watermarks, key-skip

The problem: a snapshot copy is the table as of a point `S`; the stream must start at a commit LSN so that nothing is
missed (no gap) and, for invariant 4, nothing already reflected in the copy is replayed after it (no per-key
reordering). Capture trails the log, so `fn_cdc_get_max_lsn()` at `S` is `L0 <= S`, and commits in `(L0, S]` are in the
copy **and** in the stream.

| Design | Gap | Reorder | Writes to the source | Verdict |
| --- | --- | --- | --- | --- |
| Plain handoff: read `L0` in the snapshot transaction, stream from `increment(L0)` (the first draft of this document, and Debezium's `snapshot` mode) | none (rows 18, 19) | **yes**: 821 duplicates of 20,000 inserts; 609 stale replays in the update burst (row 23) | none | Lost: invariant 4 |
| Table locks for the copy (Debezium `exclusive`, `repeatable_read` on a shared lock) | none | none | none, but blocks writers for the copy | Lost: DeVaris decided on 2026-12-09 that a lock is not the fix |
| DBLog-style chunk and watermark | none | none | **yes**, two watermark writes per chunk | Lost, see below |
| **Key-skip** (adopted) | none (row 23) | **none** (row 23) | none | Adopted |

**Key-skip.** Proposed in the review of the first draft; here it is stated fully and measured.

1. Open a `SNAPSHOT` transaction. Its first statement is `L0 = fn_cdc_get_max_lsn()`. That read fixes the view, and
   `cdc.lsn_time_mapping` is read at the same point as the data, so `L0` is the capture progress as of `S`.
2. Read `Ts = SYSDATETIME()` after the view is fixed (`Ts >= S`; later is only more conservative).
3. **Barrier** (on a second connection, current view): wait until capture has consumed the log through `Ts`, see below.
4. `L1 = fn_cdc_get_max_lsn()`; `K = DISTINCT key` from `fn_cdc_get_all_changes_<i>(increment(L0), L1, 'all')`, only if
   `L1 >= increment(L0)` (verified: `from > to` is `Msg 313`, row 24).
5. In the same snapshot transaction, copy the table **skipping keys in `K`** (chunked by primary key).
6. Stream from `increment(L0)`. For a key in `K` the stream carries every change after `L0` with its full after-image,
   so the downstream sees that key's whole history in commit order and never an older replay after a newer copy. For a
   key not in `K` nothing changed in `(L0, L1]` before `S`, so the copy is current and every later event is newer.

The first record for a skipped key may be an update or a delete with no create before it. Every record carries the full
row, so an upsert sink is correct; a sink that requires a create first is told in the docs (invariant 6: nothing is
altered, only the operation type of the first record for that key is not `create`).

**Resume.** `L0` stays in the position. A resumed copy opens a new snapshot transaction at `S' > S` and recomputes
`K' = keys changed in (L0, L1']` for the **remaining** key range only. Keys already copied under `S` and changed after
`S` are fine: the copy is older than every event for that key. `K` is never persisted.

**The barrier, without a write.** Hypothesis tested in row 23: a log scan of the capture job that **starts after `Ts`
and is empty** proves the log is consumed through `Ts`. `sys.dm_cdc_log_scan_sessions` exposes
`empty_scan_count` for the running session, and its counter moves on every empty scan. The first change after
reading the counter may belong to a scan that started before `Ts`; the second cannot. So: read the counter, wait until
it has grown by 2 (a different session id or a smaller value resets the wait), then `L1`. Under load the scans are not
empty and the barrier waits for capture to drain (6.8 s in the 6,000-update burst), which is also the honest answer to
"has capture passed `S`". The documented behaviour of `empty_scan_count` is thin; the guarantee comes from the
experiments below and from the exactness test in the suite, not from documentation (UNVERIFIED in the vendor docs).
It needs `VIEW DATABASE STATE` (row 20). Without that grant the snapshot refuses with
`sqlserver.snapshot_barrier_unavailable` and the GRANT statement; it does **not** fall back to a lock or to the plain
handoff.

**Idle table.** Waiting for `fn_cdc_get_max_lsn()` to pass a point cannot work on an idle table: it never moves. The
empty-scan barrier completes on an idle table (1.4 s with `pollinginterval=1`, row 24).

**A write to a Conduit-owned table** (a captured fence table whose commit LSN is the proof) is the other way to know
capture has passed `S`. It is exact and does not depend on the DMV, but it needs a captured table in the user's
database,
a write grant, and `db_owner` once to set it up. It stays out of v1 and is an option for Q8 if the DMV barrier
proves unreliable in CI on other versions. Not run here.

**DBLog watermarks (chunked).** Run the stream from the start LSN while chunks are read; around each chunk write a low
and a high watermark row, and drop from the chunk every key that the stream shows between the watermarks. For: no
long snapshot transaction, no long-lived `L0` (the stream starts at once, so retention cannot age `L0` out during a
multi-hour copy), a natural fit for incremental snapshots later. Against: two writes per chunk to a table in the user's
database (grants, a captured table, `db_owner` setup), which breaks the constraint that the default connector is
read-only; the stream and the snapshot interleave, so resume state holds a chunk cursor **and** a stream position and
needs the dedup window in memory per chunk; records for one key are interleaved with snapshot rows, which is exactly
the ordering argument we are trying to keep simple. Key-skip has a single ordered phase boundary. Its weakness is the
one DBLog avoids: a very long copy can outlive retention (`sqlserver.snapshot_lsn_expired`, E15). Recommend key-skip for
v1 and revisit DBLog if incremental snapshots are accepted (Q8).

## Decision

### Build, reuse, extend

| Piece | Decision | Why |
| --- | --- | --- |
| Source connector | **BUILD** `ConduitIO/conduit-connector-sqlserver` (new repository) | Nothing in the labs source is reusable (above). The labs module also holds the destination, so extending it drags its history and tests |
| Driver | **REUSE (upgrade)** `microsoft/go-mssqldb` | The labs connector pins `denisenkom/go-mssqldb` v0.12.3; the Microsoft fork is the maintained line |
| Destination | **EXTEND (certify) separately** | The labs destination is a different workstream (`catalog-inventory.md:320`: needs real-database CI). Not designed here |
| OpenCDC shape, key handling, SDK scaffolding | **REUSE** | `conduit-connector-sdk`, same layout as `conduit-connector-mysql` |
| Lag and stall hook | **REUSE** | `Source.Lag` / `SourceLagger` from the observability design |
| Debezium SQL Server on the JAR host | **EXTEND (as designed)** | Optional, no extra work from this document |
| `migrate kafka-connect` | **EXTEND** | One new rule file and harness cases |

### Connector configuration (sketch)

```yaml
connectors:
  - id: sqlserver-source
    type: source
    plugin: standalone:sqlserver
    settings:
      url: "sqlserver://conduit:${SQL_PW}@db.example.com:1433?database=shop&encrypt=true"
      tables: "dbo.orders,dbo.customers"        # schema-qualified, comma separated, exact names in v1
      snapshot.mode: initial                     # initial | never | initial_only
      cdc.captureStartTimeout: 60s               # wait for the first max LSN (fresh enable, restore)
      cdc.snapshotBarrierTimeout: 10m            # wait for capture to pass the snapshot point
      cdc.batchTransactions: 500                 # transactions per read range (cf. Debezium max.iteration.transactions)
      cdc.pollInterval: 500ms
      cdc.retentionHint: 72h                     # only if msdb is not readable; feeds retention_state
      schema.drift: halt                         # only value in v1; evolve and DLQ come with schema contracts
      cdc.allowRecoveryForkChange: false         # opt-in, see Failure modes
```

`tables` is exact names in v1, not regular expressions. Debezium matches `table.include.list` as anchored regexes; the
mapping tool expands or refuses (see _migrate_ below). Every user-facing error carries a stable code, the failing
setting path and a suggested fix (`CLAUDE.md`), e.g. `sqlserver.cdc_not_enabled` (database),
`sqlserver.table_not_captured`
(table, with the exact `sys.sp_cdc_enable_table` statement to run).

### Reading changes

One connector instance reads one database. At `Open` (and again after every reconnect), before any read:

1. **Fork.** Read `recovery_fork_guid` from `sys.database_recovery_status`. A position's `fork` that differs fails with
   `sqlserver.recovery_fork_changed`. For a new pipeline the value read here is **pinned** for the life of the
   process: it is the `fork` written into every position, and it is never read again when a position is written (see
   _Position format_). A reconnect re-reads it only to compare it with the pinned value.
2. **Is CDC on?** `sys.databases.is_cdc_enabled`. `0` is `sqlserver.cdc_not_enabled` (database), with the
   `sp_cdc_enable_db` statement.
3. **Is capture running?** `to = fn_cdc_get_max_lsn()`. If it is `NULL` and CDC is enabled, this is **"capture not
   started"**, not "not enabled": verified on a fresh enable (row 22) it is `NULL` until capture has processed the
   first log, which took under 1 s with the capture job running; and a restore with `KEEP_CDC` has been observed to
   leave it `NULL` until capture runs (review run; in this run it kept the restored value). The reader waits up to
   `cdc.captureStartTimeout` (default 60 s), then fails with `sqlserver.capture_not_started`, naming the capture job
   and the Agent. The fork check comes first so that a restore never reports the wrong code.

On a **fresh enable** `L0` is defined as the first non-`NULL` `fn_cdc_get_max_lsn()` after the wait above. Rows that
existed before enabling are not in any change table (row 22: ids 1 and 2 absent, id 3 captured), so a fresh enable
**requires** the snapshot, and `snapshot.mode: never` on a pipeline with no position and a `NULL` max LSN is refused
with the same wait.

Per batch (after the checks):

1. Bound the range by transactions, not rows:
   `to = min(max_lsn, the commit LSN of the Nth transaction in cdc.lsn_time_mapping after from)`. A transaction is
   never split across ranges. Never call a function with `from > to` (`Msg 313`, row 24): when `max_lsn < from`
   there is nothing to read.
2. For each captured table's active instance,
   `SELECT ... FROM cdc.fn_cdc_get_all_changes_<instance>(@from, @to, 'all update old')`.
3. Merge the per-instance streams by `(__$start_lsn, __$seqval, __$operation)` (rows 2, 4 and 5 give the ordering; the
   table scan order is not usable, row 3). Emit a record per row: `op 2` create, `op 4` update (the preceding `op 3`
   of the same seqval becomes `before`), `op 1` delete. A PK update appears as delete + insert (row 4) and is
   delivered as two records, delete first. Documented, not rewritten.
4. `from` for the next range is the last **commit LSN delivered**, not `increment()` of it, so a transaction
   interrupted by a crash is re-read whole and the skip rule removes what was delivered. `fn_cdc_increment_lsn` is used
   only when a transaction was delivered completely.

Ordering: all changes to a key come in commit order; inside a transaction in seqval order. With key-skip this also holds
across the snapshot-to-stream boundary.

Ack, invariant 1: SQL Server has no consumer position, so the connector acknowledges nothing upstream. "Ack" is the
engine persisting the position after the destination confirms; the connector holds no source-side state at all. This
removes one class of bugs (no slot to leak) and creates the retention hazard (nothing pins the data).

### Position format, versioned

```json
{
  "v": 1,
  "phase": "cdc",
  "db": "shop",
  "fork": "4984E329-6301-474D-AB9E-161CD2BB1E06",
  "lsn": "0000002B000007800023",
  "seq": "0000002B00000780001F",
  "op": 3,
  "inst": { "dbo.orders": { "name": "dbo_orders", "oid": 1285579618, "created": "2026-12-09T06:52:11.100" } },
  "tables": "sha256:<hash of the sorted table list>"
}
```

During the snapshot phase the position carries `"phase":"snapshot"`, `"l0"` (the max LSN read inside the snapshot
transaction), and per table `{"done": false, "last": [pk values]}`. `phase` flips to `cdc` with `lsn = l0` once every
table is
done.

- `lsn`, `seq`: 20 hex characters, the binary(10) values. Compared bytewise (Go `bytes.Compare`); verified ordering in
  rows 2 and 5.
- `op`: the `__$operation` value (1, 2, 3, 4). Resume skips every row with `(lsn, seq, op) <=` the position. The tuple
  `(start_lsn, seqval, operation)` identifies a row in every sample taken (a before/after pair shares a seqval and
  differs in
  op); the property test below checks it on generated transactions.
- `fork`: `sys.database_recovery_status.recovery_fork_guid`, **read once at `Open` and pinned**. Every position the
  process writes carries the pinned value; the value is never re-read to build a position. Re-reading at write time
  would
  launder the identity: a restore in the middle of a run would stamp the new fork onto positions that continue the old
  history, and the next restart would accept them. After a reconnect the server's value is only compared with the pinned
  one (mismatch is `sqlserver.recovery_fork_changed`, the process stops). It changed across the second restore in row 17
  (and on the first restore in the independent review re-run), and did **not** change on a SIGKILL and crash recovery
  (row 14). `database_guid`, `family_guid` and
  `create_date` do not change on restore (row 17), so they cannot detect it.
- `inst`: the identity of the capture instance each table is read from. `oid` and `created` come from
  `cdc.change_tables`
  (`object_id`, `create_date`). Row 15 shows both change on disable/enable. It needs `SELECT` on `cdc.change_tables`, a
  documented grant. Without that grant the connector falls back to `sp_cdc_help_change_data_capture` (`object_id`,
  `create_date` are in its result, verified for the gated user in row 20), which needs no extra grant.
- `tables`: a hash of the configured table list. A changed list on an existing position stops the pipeline
  (`sqlserver.table_set_changed`); adding tables to a running pipeline needs a new pipeline in v1 (Q8).

**Versioning and migration path (`CLAUDE.md`: "versioned migration path and an upgrade test").**

- `v` is mandatory. A reader accepts `v <= its own` and migrates in memory; unknown fields inside a known `v` are
  ignored
  (additive changes do not bump `v`); a larger `v` stops the source (`sqlserver.position_version_unsupported`), which is
  the rollback story: an older connector never guesses at a newer position.
- A position without `v` is rejected. The labs trigger connector's positions (`{"IteratorType":"c","CDCID":..}`) get a
  dedicated code, `sqlserver.position_legacy_trigger`, whose fix text says there is no import path (no LSN exists in a
  trigger tracking table) and the pipeline starts a new snapshot or `snapshot.mode: never` from "now".
- `v1 -> v2` is the first migration the format will see; the upgrade test (below) pins a committed v1 golden file and
  asserts every future reader resumes from it.
- Debezium offsets map onto this format (`commit_lsn` to `lsn`, `change_lsn` to `seq`, `event_serial_no` to `op`
  ordinals); import is a separate design, as for Postgres and MySQL (decision 9). UNVERIFIED: the exact offset text
  format.

### Snapshot and handoff

The design is key-skip, argued in _Alternatives_ F and measured in rows 23 and 24. Rules:

- Requires `ALLOW_SNAPSHOT_ISOLATION ON` (checked: `sys.databases.snapshot_isolation_state_desc`). If off the source
  stops with `sqlserver.snapshot_isolation_off` and the `ALTER DATABASE` statement as the fix. No `read_committed` or
  `read_uncommitted` mode, no lock mode: a mode that can lose or reorder a row is not offered.
- Requires `VIEW DATABASE STATE` for the barrier (`sqlserver.snapshot_barrier_unavailable` otherwise).
- Sequence (steps 1 to 6 of _Alternatives_ F): `L0` as the first statement, `Ts`, barrier, `K`, copy skipping `K`
  chunked by primary key (each chunk's last key is part of the position), stream from `increment(L0)`.
- `phase` flips from `snapshot` to `cdc` with `lsn = L0` once every table is done.
- `L0` must still be `>= fn_cdc_get_min_lsn(instance)` when streaming starts. A snapshot that outlives retention stops
  with `sqlserver.snapshot_lsn_expired`; the fix text says to raise retention first.
- The barrier depends on **undocumented** behaviour of `sys.dm_cdc_log_scan_sessions.empty_scan_count`. The exactness
  test (`TestSnapshot_KeySkipNoReorderNoGap`, E19) must stay in the connector's suite and run in CI on every supported
  SQL Server version; if it fails on a version, snapshots on that version are refused.
- Barrier timeout: `cdc.snapshotBarrierTimeout` (default 10 min). A capture job that is stopped never passes the
  barrier; the timeout is `sqlserver.snapshot_barrier_timeout` and the stall reason is `capture_not_running`.

Measured (row 23, SQL Server 2022 CU28, updates to random keys of a 2,000-row table, writer started 1.5 s before the
snapshot):

| Case | Copy skipping `K` | Stale replays after the copy | Gaps |
| --- | --- | --- | --- |
| Plain copy, no `K` | 2,000 rows | 609 events, 1,866 keys with a change in the window | 0 |
| **Key-skip, barrier on** | 134 rows (`K` = 1,866 keys) | **0** | **0** |
| Key-skip, barrier off (control) | 2,000 rows (`K` empty at 9 ms) | 464 (the barrier is necessary) | 0 |
| Idle table, barrier on | 2,000 rows (`K` empty) | 0 | 0 |

A "stale replay" is a stream event for a copied key whose value is less than or equal to the copied value, i.e. a change
the copy already reflects delivered after it.

### Schema changes

The connector never creates capture instances. Verified behaviour (rows 11 to 13): an `ADD COLUMN` is silently not
captured; a `DROP COLUMN` writes `NULL` into the captured column; a type widening is applied to the change table
(the instance stays usable). The first two silently change the record, which is invariant 6.

- Every `schema.drift` check compares `sys.columns` of the source table with `cdc.captured_columns` of the instance in
  use, once per read cycle and on every transition. A source column that is not captured, or a captured column that no
  longer exists, is **drift**.
- `schema.drift: halt` is the only mode in v1 (decided by DeVaris, 2026-12-09; evolve or DLQ arrive with the engine-wide
  schema contracts). The source stops with `sqlserver.schema_drift`. The error names the **table**, the **old capture
  instance** (the one in the position), the **new capture instance** if one already exists (or says there is none),
  the drifted columns, and the next step: create the new instance with `sys.sp_cdc_enable_table ...
  @capture_instance='<name>_v2'`, then restart the pipeline (it switches at the transaction boundary), then drop the old
  instance. Example text: `table dbo.orders: capture instance dbo_orders (oid 1285579618) lacks column region added
  by DDL; no second instance exists. Create one with sys.sp_cdc_enable_table @capture_instance='dbo_orders_v2', then
  restart.`
- When a second instance for the table appears, switch rule: read the old instance for `__$start_lsn < new.start_lsn`
  and
  the new one from `new.start_lsn` on, at a transaction boundary (the two instances share transactions, row 12: both
  captured the same insert), then the operator drops the old instance. The position's `inst` entry is rewritten at the
  switch. Debezium has the same documented "potential processing gap" between the DDL and the new instance; ours is the
  detected drift above, so the gap is a halt, not a quiet one. Debezium 3.7 fixed a bug where a table with two
  instances sharing a `start_lsn` was silently dropped (dbz#2800), which is the case our switch test must cover.
- A table with **two** instances already (the SQL Server limit, row 12) and a third needed is the operator's problem;
  the
  error from SQL Server is surfaced as `sqlserver.max_instances` in the docs, the connector does not run DDL.

### Permissions

Verified in row 20. The reader needs: `SELECT` on the captured columns, membership in each gating role (or no gating
role),
`SELECT` on `cdc.change_tables` (or fall back to `sp_cdc_help_change_data_capture`), and for liveness `VIEW DATABASE
STATE`
(`sys.dm_cdc_log_scan_sessions`). It does **not** need `db_owner`, and `db_owner` is not enough to confuse with the
setup role:
`sp_cdc_enable_table` requires `db_owner` (`Msg 22904` for anyone else), `sp_cdc_enable_db` is documented to require
`sysadmin` in SQL
Server (UNVERIFIED: the test login was `sa`, and that page was not fetched). The connector config check
(`Configure`/`Open`) lists every
missing grant at once with a ready `GRANT` script. `db_owner` is accepted but the docs recommend the minimal set.
Server-level `VIEW SERVER PERFORMANCE STATE` is **optional** (log-end LSN, Agent status); without it those metrics are
absent, not zero.

### Record shape

- Key: the capture instance's index columns (`index_column_list`, row 20: `[id]`). No key (no PK, no unique index) is
  `sqlserver.no_key` unless `key.columns` is set.
- Payload: structured, one field per captured column; before-image for updates and deletes from `op 3` and `op 1`.
- Metadata: `opencdc.collection = <schema>.<table>`, `sqlserver.lsn`, `sqlserver.seqval`, `sqlserver.database`.
  `opencdc.createdAt` is `cdc.lsn_time_mapping.tran_end_time` (a `datetime`, millisecond resolution, **no time zone**)
  and is
  set only when `serverTimezone` is configured; otherwise it is not set (UNVERIFIED conversion, see above).
- Type mapping (`decimal`, `money`, `datetimeoffset`, `uniqueidentifier`, `hierarchyid`, `geography`, `varbinary(max)`,
  ...) is a
  separate table in PR 7, designed against Debezium's mapping tables and checked with a real-server round trip per type.
  Unknown types stop the source with `sqlserver.unsupported_type` (invariant 6); no silent stringification.
  `varchar(max)`/LOB values larger than the server's `max text repl size` are a PR 7 test (Debezium has had
  `unavailable.value.placeholder` bugs here; dbz#2974).

## Invariants

| # | How this design upholds it | Enforcement site (marked `// guard:` in code) |
| --- | --- | --- |
| 1 | No upstream ack exists; the position is persisted by the engine only after the destination confirms. No batching below the engine's ack | `source.Read` has no code path that writes to the server |
| 2 | Position tuple is monotonic; the reader refuses a position greater than the server's max LSN (`restore`) and one below min (`aged out`) | `guard: position_range`, `guard: fork_identity` (pinned at Open) |
| 3 | Aged-out data, CDC re-enabled, restore, schema drift, expired snapshot LSN all stop the source with a coded error; nothing is skipped on any of them | `guard: validity_interval`, `guard: instance_identity`, `guard: schema_drift` |
| 4 | Commit-order merge by `(lsn, seqval, op)`; PK update is delete then insert; key-skip keeps the order across the snapshot boundary (row 23) | `guard: merge_order`, `guard: snapshot_barrier`, `guard: key_skip` |
| 5 | The connector writes no state of its own; the position is the engine's checkpoint | n/a (no connector-side store) |
| 6 | No silent type coercion; drift halts; drift halts, there is no continue mode in v1 | `guard: type_map_total`, `guard: schema_drift` |
| 7 | SIGTERM stops the reader after the current transaction; a killed process resumes by re-reading its last transaction | `guard: resume_skip` |

Guards use `// guard: <name> tests=<regexp>` and are added to `.github/guardmut-guards.txt` per PR; the mutation gate
lives
in the connector repository's own workflow (as for `conduit-connector-postgres#452`), and a baseline entry is never how
a gate passes.

## Failure modes: the external-state catalogue

Per the October 2026 rules: what can happen to the system behind the connector while Conduit is not looking, the
verified
behaviour, the connector's reaction, and the test. All tests live in `test/externalstate/` of the connector repository
(own compose project and ports, never the unit-test stack), each pins the refusal code it accepts; a case with no code
must deliver. Expected-failure cases stay in the suite as expected failures.

| # | What happens | Verified behaviour | Reaction | Test |
| --- | --- | --- | --- | --- |
| E1 | Retention cleanup removes data while Conduit is stopped or slow | Rows 9, 10: `min_lsn` jumps; read from an aged LSN is `Msg 313`; map-to-time `NULL` | Compare position `lsn` with `fn_cdc_get_min_lsn` for **every** instance before each read: `lsn < min` stops with `sqlserver.cdc_data_expired`. `lsn >= min` is safe (row 10). Fail closed even when the missing range might have been empty: it cannot be proven | `TestExternalState_CleanupWhileStopped`, `..._IdleBeyondRetentionIsSafe` (position equals the kept transaction, expects delivery) |
| E2 | Capture job stopped, deleted, or Agent down | Row 8: no progress, no error | Not an error for correctness (nothing is lost; it is just not there yet). Reported as a stall reason `capture_not_running` from `sys.dm_cdc_log_scan_sessions` (no scan in 3 poll intervals), absent without `VIEW DATABASE STATE`; lag grows | `TestExternalState_CaptureJobStopped` (asserts the stall reason, the retention state moves to `at_risk` as time passes) |
| E3 | Capture job stuck after a restore | Row 17: shows `running`, captures nothing | Covered by E2's scan-session check; docs tell the operator to stop and start the job after a restore | `TestExternalState_CaptureStuckAfterRestore` |
| E4 | CDC disabled on one table, then re-enabled | Row 15: new `object_id`, new `start_lsn`, changes in between absent | `inst.oid`/`created` mismatch stops with `sqlserver.cdc_instance_replaced` (loses by definition: the interval is unrecoverable; the fix text says to re-snapshot that table or accept with `cdc.acceptInstanceReplaced`, a named opt-in per table) | `TestExternalState_TableDisableEnable` (writes during the gap) |
| E5 | CDC disabled on the whole database, and re-enabled | Row 16: schema, jobs, history gone; `max_lsn` `NULL` | `fn_cdc_get_max_lsn() IS NULL` or the instance missing stops with `sqlserver.cdc_not_enabled` / `sqlserver.cdc_instance_replaced` | `TestExternalState_DatabaseDisableEnable` |
| E6 | Restore from backup, point-in-time restore | Row 17: max LSN goes backwards, then **passes** the old position; no error from the server; `recovery_fork_guid` changes; `database_guid`/`create_date` do not | Position `fork` differs from the server's: `sqlserver.recovery_fork_changed`. Position `lsn` greater than `max_lsn`: `sqlserver.position_ahead_of_server`. Unsafe opt-in `cdc.allowRecoveryForkChange` for an operator who knows the restore was lossless | `TestExternalState_RestoreBackwards`, `..._RestoreThenOvertakes` (rows 50, 51 delivered, restore, rows 60+; expects the fork code, never silent delivery) |
| E7 | Server crash or SIGKILL | Row 14: recovers, capture resumes, fork unchanged | No action; resume path | `TestChaos_ServerKill` (SIGKILL the container mid-batch) |
| E8 | Connector crash (SIGKILL mid-batch, mid-snapshot, mid-transaction) | n/a | Resume from the last persisted position, re-read the transaction, skip `<=` tuple; snapshot resumes from the last chunk key | `tests/chaos` case `sqlserver-kill-mid-txn`, `sqlserver-kill-mid-snapshot` (engine repository) with a 50,000-row transaction |
| E9 | Schema change: ADD, DROP, ALTER COLUMN | Rows 11 to 13 | Drift check, E-code `sqlserver.schema_drift` (halt) or flagged continue | `TestExternalState_SchemaAddColumn`, `..._DropColumn`, `..._WidenColumn` (the last expects delivery), `..._SecondInstanceSwitch` (including two instances sharing `start_lsn`) |
| E10 | Capture instances change under a running reader (v2 created, v1 dropped) | Row 12 | The switch rule; if the old instance disappears before the switch point is reached: `sqlserver.cdc_instance_replaced` | `TestExternalState_OldInstanceDroppedEarly` |
| E11 | Privilege revoked mid-run (gating role, `SELECT`) | Row 20: `Msg 229` | Treated as a coded, non-retried error `sqlserver.permission_denied` with the missing grant; the pipeline stops, nothing is skipped | `TestExternalState_RevokeGatingRole` |
| E12 | Connection half-open or dropped, query timeout | n/a | Context deadline on every query; reconnect re-validates the whole check set (fork, instances, min LSN) before reading, so a reconnect cannot skip a check | `TestExternalState_HalfOpenConnection` (netem-style proxy) |
| E13 | Failover (Always On, mirroring) to another replica | **UNVERIFIED** (no AG available) | Same checks run after any reconnect; fork change fails closed. A readable-secondary read is not supported in v1 | `TestExternalState_AGFailover` is **registered as an expected failure** until an AG CI job exists; GA gate (decision 6) |
| E14 | Database renamed, dropped and recreated with the same name | Not run | `database_guid`/`fork` differ: E6 code; `db` name alone is not trusted | `TestExternalState_RecreatedDatabase` |
| E15 | Very long transaction or retention shorter than a snapshot | Row 9 mechanics | `sqlserver.snapshot_lsn_expired` when `L0` aged out; a long-open transaction delays `max_lsn` (capture only sees committed) and shows as lag | `TestExternalState_SnapshotOutlivesRetention` |
| E16 | Cleanup job disabled, change tables grow without bound | Not run | Out of scope for correctness; `retention_state` stays `ok`; runbook entry on sizing (the disk fills on the source, not on Conduit) | doc only |
| E17 | Another consumer on the same instance (Debezium cutover overlap) | Reads are read-only and independent (no slot) | Overlap is safe by construction; the cutover design (`20261204-debezium-postgres-cutover-overlap-handoff.md`) pattern applies, with LSN as the handoff coordinate (follow-up) | `TestExternalState_TwoReaders` |
| E18 | Fresh enable, or restore: `fn_cdc_get_max_lsn()` is `NULL` until capture runs | Row 22 | Fork check first, then wait up to `cdc.captureStartTimeout`; `sqlserver.capture_not_started` after that, never `cdc_not_enabled` | `TestExternalState_FreshEnableNullMax`, `TestExternalState_RestoreNullMax` (fork code wins over the NULL) |
| E19 | Snapshot handoff under write load, and on an idle table | Rows 23, 24 | Key-skip; `snapshot_barrier_timeout` if capture is stopped; `snapshot_barrier_unavailable` without `VIEW DATABASE STATE` | `TestSnapshot_KeySkipNoReorderNoGap` (burst writer, asserts 0 stale replays and 0 gaps; mutation: drop the barrier, it must fail), `TestSnapshot_IdleTable`, `TestSnapshot_CaptureStoppedTimesOut`, `TestSnapshot_NoViewDatabaseState` |
| E20 | Restore in the middle of a run (fork changes under a live process) | Row 17 | The pinned fork never changes; the next position written still carries the old fork, so the restart fails with `recovery_fork_changed` | `TestExternalState_RestoreMidRun` (asserts the position's fork is the pinned one, not the live one) |

Two rows deserve a sentence each because they are where a plain design fails quietly. E6: nothing in the server errors,
the old position is simply valid again (row 17), so only an identity stored in the position catches it. E1: there is no
slot, so the only protection is to check the position against the low endpoint on every read, not at start.

### Test plan (in addition to E-cases)

- **Property tests (`rapid`)**: merge order over generated transactions (any interleaving across 1 to 5 instances yields
  `(lsn, seq, op)` strictly increasing and a PK update yields delete before insert); position round trip; the skip rule:
  for a
  generated stream and a generated crash index, delivered-then-resumed equals the stream with duplicates only inside one
  transaction.
- **Fuzz**: position parser; config parser (`tables`, URL).
- **Upgrade**: committed v1 position golden; connector N reads positions from N-1 (CI matrix with the previous tag); a
  v2
  position handed to the v1 reader must produce `position_version_unsupported`.
- **Acceptance**: the SDK acceptance suite (`Source` tests) against a real SQL Server container; no connector is marked
  supported without it passing in CI.
- **Chaos**: SIGKILL of the connector and of the server mid-snapshot, mid-batch, mid-transaction; invariants 1 to 7
  checked on recovery.
- **Soak**: 24 h with a generator writing and a cleanup job running with `retention=5` minutes (the position must keep
  ahead).

## Upgrade and rollback

- **Connector version N to N+1**: position `v` rules above. A new connector with a new field adds it additively. A
  format
  change bumps `v` and ships with a migration function plus a golden file.
- **Rollback N+1 to N**: allowed while positions are `v` known to N. A position that N does not know stops N with a
  coded
  error; the operator rolls forward or resets. No silent downgrade.
- **Engine upgrade**: no engine or protocol change in this design; the lag hook is optional and its absence is "lag
  unsupported".
- **Migrating from the labs trigger connector**: no import (`position_legacy_trigger`). The new pipeline snapshots
  again,
  or starts from now with `snapshot.mode: never` and an operator-accepted gap; the triggers and tracking tables on the
  user's tables are removed
  by the user, with a documented `DROP` script (the connector does not run it).
- **Migrating from Debezium**: cutover design follow-up (decision 9); until then a re-snapshot.
- **Source side**: enabling CDC is a one-time setup (`sp_cdc_enable_db`, `sp_cdc_enable_table`) the operator runs; the
  docs ship the
  exact script and the minimal-grant script, both verified against the same server image in CI.

## Observability

Hooks into the v0.23 observability design (`20261203-connector-observability-lag.md`), no new metric names. The
connector implements
`SourceLagger.Lag` and returns:

| Response field | Value | Needs |
| --- | --- | --- |
| `seconds` | `time(max_lsn) - time(position.lsn)`, both from `fn_cdc_map_lsn_to_time` (capture-relative: how far Conduit is behind **what has been captured**) | nothing extra |
| `records` | absent in v1 (a `COUNT(*)` over the change table range is possible and left as an option once measured) | |
| `bytes` | absent (LSN differences are not bytes) | |
| `retention.state` | `lost` if `position.lsn < min_lsn`; `at_risk` if `now - time(position.lsn)` exceeds 70% of retention; else `ok` | retention from `msdb.dbo.cdc_jobs` (`retention` minutes, row 1), or `cdc.retentionHint` |
| `retention.bytes` | absent | |
| `retention.detail` | `"retention=4320m, oldest_available=<time>"` | |

Mapping to the engine series: `conduit_source_lag_seconds`, `conduit_source_retention_state{state}`,
`conduit_source_lag_measured_timestamp_seconds`. `lag_seconds` measures **our** lag behind capture; the capture's own
lag
(source commit to change table) is the polling interval plus a scan (row 7: about 0.4 to 2.8 s default, 0.7 to 1.0 s at
1 s polling) and is reported in `detail`
(`capture_delay = now - time(max_lsn)` is only meaningful under constant write activity, so it is not a metric). Stall
reasons: `capture_not_running` (E2), `waiting_for_capture` (position equals `max_lsn`, no scan sessions). Because
retention is
time-based and nothing pins data, `at_risk` is the page and `lost` is too late, the same sentence as in the Postgres
slot runbook.
Runbooks under `docs/operations/`: `sqlserver-cdc-retention.md` (symptom: `retention_state=at_risk`; diagnosis: query
the
cleanup job; remediation: raise retention with `sys.sp_cdc_change_job @job_type='cleanup', @retention=<min>`),
`sqlserver-cdc-capture-stopped.md`,
`sqlserver-restore.md`, `sqlserver-schema-drift.md`.

## `migrate kafka-connect`: mapping from the Debezium SQL Server config

New `pkg/kcmigrate/rules/data/debezium-sqlserver.yaml`, `rulesVersion: 1`, `class:
io.debezium.connector.sqlserver.SqlServerConnector`,
`upstream: {name: debezium, version: "3.7.1.Final"}`, `emits: sqlserver source + builtin:kafka destination`. Keys from
the
Debezium SQL Server reference (stable, fetched 2026-12-09). Notes carry codes as for MySQL (`kc.output_shape_differs`).

| Debezium key | Status | Conduit | Notes |
| --- | --- | --- | --- |
| `database.hostname`, `database.port`, `database.user`, `database.password` | translated | `url` (host, port, user, password); password is a secret variable | |
| `database.names` (list) | translated for one name; **blocking note for >1** | `url` `database=` | One pipeline per database. `kc.multi_database`: the tool emits N pipelines or refuses, with the list |
| `database.instance` | translated | `url` instance | Ignored by Debezium when `database.port` is set, same here |
| `database.encrypt`, `driver.trustStore*`, `driver.*` | approximated | `url` `encrypt`, `trustServerCertificate` | Java trust stores are not translatable: `kc.key_approximated` with the fix text |
| `table.include.list` | translated if every entry is an exact name; **approximated** for regexes | `tables` | Debezium matches anchored regexes. The tool expands them against the live catalog when `--connect` is given; otherwise it refuses (`kc.key_unresolved`) |
| `table.exclude.list`, `schema.include.list`, `schema.exclude.list` | translated by expansion; same rule | `tables` | |
| `column.include.list`, `column.exclude.list`, `column.mask.*`, `column.truncate.*` | unsupported | | Processors (`field.exclude` exists). Blocking until the column-level equivalents are emitted; masking is not silently dropped (data exposure) |
| `snapshot.mode` (`initial`, `initial_only`, `no_data`/`schema_only`, `always`, `when_needed`, `recovery`, `never`) | `initial`, `initial_only`: translated; `no_data`/`never`: translated to `snapshot.mode: never`; `always`, `when_needed`, `recovery`, custom: unsupported | `snapshot.mode` | `always` re-snapshots on each start, a design item |
| `snapshot.isolation.mode` | all five values are **approximated to the same behaviour**: key-skip, which is at least as strong as `snapshot` and `exclusive` and stronger than `repeatable_read`, `read_committed`, `read_uncommitted` | none | `kc.key_approximated` with the text "stronger than requested". No lock is taken, so the `exclusive` write outage disappears |
| `snapshot.locking.mode`, `snapshot.query.mode`, `snapshot.select.statement.overrides`, `snapshot.fetch.size`, `snapshot.max.threads` | unsupported / tuning | | Tuning keys are approximated or dropped with a note, never silently |
| `max.iteration.transactions` | translated | `cdc.batchTransactions` | Debezium default 500 |
| `poll.interval.ms`, `streaming.delay.ms`, `max.batch.size`, `max.queue.size`, `streaming.fetch.size` | tuning | `cdc.pollInterval` | Queue sizes are Connect internals; noted |
| `data.query.mode` | `function`: translated; `direct`: approximated | | We always use functions (alternative E) |
| `schema.history.internal.*`, `database.history.*` | **not needed** | | The connector keeps no schema history; the capture instance is the schema. Note `kc.not_needed` (not an error) |
| `topic.prefix`, `topic.naming.strategy`, `topic.*` | translated for the Kafka destination topics | | As for MySQL |
| `decimal.handling.mode`, `time.precision.mode`, `binary.handling.mode`, `money`-related, `converter` settings | unsupported until the Debezium output mode exists | | Types differ from Debezium's envelope: blocking note `kc.output_shape_differs`, same wording as the MySQL rule file (the Debezium envelope, its schemas and change topics are not emitted by this source) |
| `heartbeat.interval.ms`, `heartbeat.action.query` | unsupported | | An opt-in heartbeat write is out of v1 |
| `signal.*`, `incremental.snapshot.*` | unsupported | | Incremental/ad hoc snapshots are not in v1 (Q8) |
| `event.processing.failure.handling.mode`, `skipped.operations`, `provide.transaction.metadata` | `fail`: translated (default); others unsupported | | |
| `tombstones.on.delete`, `message.key.columns` | translated / approximated | `key.columns` | |
| `database.query.timeout.ms`, `connect.backoff.*`, `errors.*`, `retriable.restart.connector.wait.ms` | approximated | connector retry settings | |
| `tasks.max` | translated to 1 | | One task per database is also the Debezium behaviour per database |

Offset import: **not in this design**; the pipeline written by `migrate` starts with a new snapshot and states it
(blocking
note until offset import ships, as for MySQL). When it does, the offset maps `commit_lsn`, `change_lsn`,
`event_serial_no` onto
`lsn`, `seq`, `op`, requires the Debezium connector stopped (no slot protects SQL Server from two readers, so
concurrency is
safe, but the cutover needs the final flushed offset, as for Postgres and MySQL), and carries a fresh `fork` and `inst`
read from
the live server at import time. UNVERIFIED until a real Debezium run is captured.

Harness: a corpus case per documented key class (`tests/migrate/corpus`) with a real `debezium/connect` SQL Server
config
against the same image used here; MCP parity follows the existing cases.

## PR plan

Model as in the observability and vector-family documents: agent-days, build days plus review rounds (Tier 1: 4 rounds
at
0.25 day; Tier 2: 1 round). Human sign-off wait not counted. Repository is `conduit-connector-sqlserver` unless stated.

| # | PR | Tier | Build (d) | Review (d) | Total (d) |
| --- | --- | --- | --- | --- | --- |
| 1 | Repository scaffold, driver, config, connection and permission check (`Configure`/`Open`, GRANT script, coded errors), compose + CI (SQL Server 2022 with Agent), license check | 2 | 3.0 | 0.25 | 3.25 |
| 2 | Position `v1` (parse, golden, fuzz, property), instance identity, fork identity, validity-interval checks, guards `position_range`, `fork_identity`, `validity_interval`, `instance_identity` | 1 | 5.0 | 1.0 | 6.0 |
| 3 | CDC reader: range bounding by transactions, function reads, merge, resume skip, record shape, OpenCDC, guards `merge_order`, `resume_skip`; SDK acceptance | 1 | 8.0 | 1.0 | 9.0 |
| 4 | Snapshot with `SNAPSHOT` isolation, chunked copy, `L0`, scan-session barrier, key-skip, resume with recomputed `K`, `snapshot_lsn_expired`, the exactness test | 1 | 6.5 | 1.0 | 7.5 |
| 5 | Schema drift detection, instance switch, `halt`, type map and `unsupported_type`, guards `schema_drift`, `type_map_total` | 1 | 5.0 | 1.0 | 6.0 |
| 6 | `test/externalstate` suite (E1 to E17), chaos cases in `tests/chaos` of the engine, upgrade golden, guard-mutation workflow, soak job | 1 | 5.0 | 1.0 | 6.0 |
| 7 | `Source.Lag`, stall reasons, runbooks (4), metrics doc (depends on the observability PR 1 landing) | 2 | 2.0 | 0.25 | 2.25 |
| 8 | `conduit` repo: `debezium-sqlserver.yaml`, harness corpus cases, certification entry, `docs/catalog-inventory.md` | 2 | 3.0 | 0.25 | 3.25 |
| 9 | Docs (`conduit.io` source and `llms.txt` together), ROADMAP edit, registry manifest entry | 2 | 1.5 | 0.25 | 1.75 |
| 10 | Labs destination certification (separate design) | 2 | 2.0 | 0.25 | 2.25 |
| 11 | Always On AG CI job and the real E13 test (needs an AG-capable environment) | 2 | 3.0 | 0.25 | 3.25 |
| | **Total, PRs 1 to 11** | | **44.0** | **6.5** | **50.5** |
| | **Total, PRs 1 to 9** | | **39.0** | **6.0** | **45.0** |

PRs 1 to 9 (10 and 11 are not on the critical path to a preview): 45 agent-days with review.
Everything in PRs 2 to 6 is Tier 1 with a human sign-off; PR 6 is where the "chaos plus upgrade tests" requirement is
paid.
Ordering: 1, 2, 3 can overlap docs work; 4 after 3; 5 after 3; 6 grows with each; 7 after the observability protocol PR;
8 needs a design-time
decision on offset import only for the blocking note.

Release gating: **preview** after PRs 1 to 5 plus the E-cases that exist; **GA** (the word "supported") requires PR 6
complete,
E13 either run on a real AG (PR 11) or documented as an unsupported topology, and acceptance green in CI.

## Risk tier per PR

Tier 1: 2, 3, 4, 5, 6 (position format, ack and resume, snapshot, drift: all data path). Tier 2: 1, 7, 8, 9, 10, 11.
This document: Tier 2.
No PR here changes `conduit-connector-protocol`.

## Open decisions for DeVaris

Decided by DeVaris on 2026-12-09 (after the first review; no longer open):

- **D1. Drop the trigger stopgap (decided 2026-12-09).** The v0.24 line "the trigger-based labs connector certified as
  an interim" is removed from `ROADMAP.md`. Native CDC targets v0.25. For v0.24 the only SQL Server option is the
  Debezium SQL Server connector on the Kafka Connect JAR host preview, which is itself a design today
  (`20261203-kafka-connect-jar-host.md`); v0.24 ships **no native SQL Server connector**, and the docs and roadmap say
  that plainly. The labs repository stays as it is, uncertified.
- **D2. No per-key reordering at the snapshot handoff (decided 2026-12-09).** The accepted duplicate window and the lock
  opt-in of the first draft are rejected. The key-skip design with a scan-session barrier replaces them (rows 23, 24).
- **D3. Schema drift halts by default (decided 2026-12-09).** Evolve and DLQ arrive with engine-wide schema contracts.
  The halt error names the table, the old and the new capture instance, and the next step.

Still open:

- **Q4. Restore and instance-replaced opt-ins** (`cdc.allowRecoveryForkChange`, `cdc.acceptInstanceReplaced`): ship them
  in
   v1? Recommend yes, named as above, because the alternative for a legitimate lossless restore is "re-snapshot"; both
   need a documented warning and are logged at start.
- **Q5. Driver**: `microsoft/go-mssqldb`. Check its license and the Go version floor in PR 1; recommend yes.
- **Q6. GA scope and the AG gap (E13, UNVERIFIED)**: either build the AG CI job (PR 11, 3 days) before GA, or ship GA
  with
   Always On documented as unsupported until proven. **Recommend the CI job**, because AG is the common production
   topology for SQL Server.
- **Q7. Azure SQL.** Managed Instance uses the same SQL Agent jobs as SQL Server (docs, 2026-12-09). Azure SQL Database
   replaces them with a scheduler: capture about every 20 s and cleanup hourly, requires `db_owner` to enable, vCore any
   tier, DTU tier S3 and above, and CDC is kept across PITR except to a subcore SLO
   ([docs](https://learn.microsoft.com/en-us/azure/azure-sql/database/change-data-capture-overview), 2026-12-09). Our
   reader uses the same functions on both. Differences that matter: capture latency up to about 20 s, no Agent liveness
   check (`capture_not_running` source differs), no cleanup job to read, and the barrier's DMV is **UNVERIFIED** there.
   Recommend: list MI as supported with SQL Server, Azure SQL Database as "expected to work, not in CI" until a run is
   paid for.
- **Q8. v1 scope cuts**: no regex `tables`, no incremental or ad hoc snapshots (the point where DBLog watermarks would
  be
   revisited), no adding tables to a running pipeline, no column masking in the connector, one database per pipeline,
   no fence-table barrier. Recommend these cuts; they are all fail-closed (coded error), not silent.
- **Q9. Offset import and Debezium cutover**: separate design after GA, as for MySQL. Recommend defer; the interim
  `migrate`
   output carries a blocking note and a fresh snapshot.
- **Q10. Repository home**: new `ConduitIO/conduit-connector-sqlserver` (recommended) versus a v0.2 rewrite of the labs
    repository. Recommend new, to keep the trigger code frozen and out of the supported surface.
- **Q11. Barrier on other versions.** The empty-scan barrier is verified on 2022 CU28 only. Recommend a CI matrix
    (2019, 2022, 2025) running the exactness test before the preview, and a documented refusal on any version where it
    fails.

## Related

- `docs/design-documents/20260722-debezium-compete-roadmap.md` (DBZ-8 "Native log-based SQL Server")
- `docs/design-documents/20261203-kafka-connect-jar-host.md`
- `docs/design-documents/20261203-connector-observability-lag.md`
- `docs/design-documents/20261203-migrate-offset-import-mysql-and-other-outputs.md`
- `docs/design-documents/20261204-debezium-postgres-cutover-overlap-handoff.md`
- `docs/design-documents/20261012-migrate-kafka-connect.md`
- `docs/catalog-inventory.md` (lines 320, 415, 428)
