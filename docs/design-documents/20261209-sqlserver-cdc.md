# SQL Server CDC on native change tables: a log-based source, no triggers

## Summary

**Status: Proposed (2026-12-09).** Design only. No connector code until DeVaris decides the items in _Open decisions_.
Decided by DeVaris on 2026-12-09 ("Stream B"): design SQL Server CDC on SQL Server's own change tables
(`sys.sp_cdc_enable_db`, `cdc.fn_cdc_get_all_changes_*`, LSNs), not triggers.

Roadmap items touched: v0.24 "MongoDB CDC ... and SQL Server CDC (the trigger-based labs connector certified as an
interim; log-based capture later)", v0.24 "Kafka Connect connector JAR host (preview) ... the path to Debezium-grade CDC
for SQL Server", v0.25 "**Catalog:** log-based SQL Server CDC begins (v0.25 or later)". This document recommends
removing the trigger interim (see _Alternatives_) and building one new source connector.
Risk tier of this document: Tier 2 (docs only). Per-PR tiers are in _PR plan_.

The proposal in six lines:

1. Build a new connector, `ConduitIO/conduit-connector-sqlserver`, source only. It reads `cdc.fn_cdc_get_all_changes_<instance>`
   with `'all update old'`, merges the capture instances of all configured tables by `(__$start_lsn, __$seqval,
   __$operation)`, and emits OpenCDC records with before-images. It never writes to the source database.
2. Position = commit LSN + seqval + operation ordinal, plus a **recovery-fork GUID** and the identity of each capture
   instance, in a versioned JSON envelope (`"v":1`). Resume re-reads the transaction at the position and skips what was
   already delivered (at-least-once).
3. Fail closed on every external-state case we could reproduce: change data aged out by the cleanup job
   (`sqlserver.cdc_data_expired`), CDC disabled or re-enabled (`sqlserver.cdc_instance_replaced`), restore from backup
   (`sqlserver.recovery_fork_changed`), schema drift the capture instance cannot see (`sqlserver.schema_drift`), a stopped
   capture job (reported as a stall reason, not a silent idle).
4. Snapshot with `SNAPSHOT` isolation; read `fn_cdc_get_max_lsn()` as the first statement of the same transaction; stream from
   it. Verified: no gap, and a duplicate window bounded by capture lag (821 of 20,000 rows under a burst). That window is
   an ordering question for invariant 4 and needs DeVaris's sign-off (open decision 2).
5. The labs trigger connector is not certified, as an interim or otherwise. It adds columns, an IDENTITY primary key and
   three triggers to the user's table. The interim, if one is wanted, is Debezium SQL Server on the JAR host.
6. About 42 agent-days over PRs 1 to 9 (47.5 with the labs destination and an AG CI job); `migrate kafka-connect` gets a `debezium-sqlserver.yaml` rule file in the same train.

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

- `SetupCDC` runs `ALTER TABLE ... ADD` for an operation-type column, a datetime column and `BIGINT IDENTITY(1,1) NOT NULL
  PRIMARY KEY` on a tracking table, and creates three `AFTER INSERT/UPDATE/DELETE` triggers on the **user's table**.
  The update trigger selects from `inserted`, so an update record has no before-image. `text`, `ntext` and `image`
  columns are refused (SQL Server cannot read them inside triggers).
- One table per connector instance (`orderingColumn` is required), position is `{IteratorType, CDCID, Time}`, tracking rows
  are deleted after the ack.
- The triggers run inside the application's transaction, so a slow or failing tracking insert slows or fails the
  application's write. That is a write-path dependency on our connector that log-based capture does not have.

### How SQL Server native CDC works (what the design leans on)

A capture job (SQL Server Agent) scans the transaction log and writes each committed change into a **change table**
`cdc.<instance>_CT`, plus one row per transaction into `cdc.lsn_time_mapping`. A cleanup job removes rows older than the
retention and moves each instance's low endpoint (`start_lsn`) up. Consumers read through table-valued functions that
take an LSN range. Microsoft documents the validity rule: the requested range must be fully inside the capture
instance's validity interval ("If the low endpoint of the extraction interval is to the left of the low endpoint of the
validity interval ..."; [About change data capture](https://learn.microsoft.com/en-us/sql/relational-databases/track-changes/about-change-data-capture-sql-server),
fetched 2026-12-09). There is **no consumer registration**: unlike a Postgres slot, nothing tells SQL Server that
Conduit still needs a range. Retention is time, and only time. That single fact drives the failure-mode design.

## Constraints

- **Invariants 1 to 7 of `CLAUDE.md` hold.** Specific consequences are in _Invariants_.
- **No writes to the source database in the default configuration.** Setting up CDC needs `db_owner`; reading it does not
  (verified, see _Permissions_). The connector's account is read-only. Anything that needs a write (a fence table, a
  heartbeat) is an opt-in, loudly named setting.
- **No new engine or protocol primitive.** The connector uses the existing source plugin interface and the optional
  `Source.Lag` hook from the observability design. No change to `conduit-connector-protocol` is proposed here.
- **Fail closed at decision points** (October 2026 rules). A missing, replaced or unverifiable external resource stops the
  source with a coded error. The unsafe path is an explicit opt-in.
- **Standalone plugin**, Go, driver `github.com/microsoft/go-mssqldb` (the maintained successor of `denisenkom`; license
  to be checked in PR 1, open decision 5).
- **SQL Server 2016 SP1 and later, Standard or Enterprise** (Debezium's stated floor; CDC on Standard from 2016 SP1).
  Tested in CI on 2022 Developer on Linux. 2019 and 2025 images are CI matrix items, not verified here.
- No performance claims. Throughput numbers need benchi (`CLAUDE.md`); this document makes none.

## Premises verified against a real server

All runs on 2026-12-09. Server: `mcr.microsoft.com/mssql/server:2022-latest`, image digest
`sha256:aa8b3d8c1fcfbc2613c30c9f47df4cdb83cca7d1af3793809be23d9268dc8aff`, reporting
`Microsoft SQL Server 2022 (RTM-CU28-GDR) (KB5133578) - 16.0.4335.5 (X64) ... Developer Edition (64-bit) on Linux (Ubuntu 22.04.5 LTS)`,
`MSSQL_PID=Developer`, `MSSQL_AGENT_ENABLED=true` (`sys.dm_server_services` showed `SQL Server Agent (MSSQLSERVER) | Running`).
Docker Desktop 29.6.2 on Apple Silicon, so the image ran **linux/amd64 under emulation**: timings are indicative, and the
server exited once with code 139 during the run (see row 14). Compose project `mssqldesign-cdc`, port 56611, torn down
with `down -v` afterwards. Database `shop`, FULL recovery, table `dbo.orders(id INT PK, customer NVARCHAR(50), amount DECIMAL(10,2))`,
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

**UNVERIFIED** (no local way to run it, or not run):

- Always On availability group failover: whether `recovery_fork_guid` changes on a planned or forced failover, and
  whether the capture job moves with the AG. The docs say the capture and cleanup jobs must be created on the primary and
  every possible primary, and that after failover the former secondary runs them
  ([CDC and Always On](https://learn.microsoft.com/en-us/sql/database-engine/availability-groups/windows/replicate-track-change-data-capture-always-on-availability?view=sql-server-ver16),
  acquired 2026-06-04; [CDC and other features](https://learn.microsoft.com/en-us/sql/relational-databases/track-changes/change-data-capture-and-other-sql-server-features?view=sql-server-ver17), acquired 2026-11-21).
  The same page recommends enumerating changes on a **secondary** replica; this design reads from whatever endpoint it is
  given and treats a read-only secondary as an open item (UNVERIFIED: whether `sys.fn_cdc_*` run on a readable secondary
  and whether `fn_cdc_get_max_lsn()` is consistent there).
- Point-in-time restore to a new database name (`KEEP_CDC` to a different name), log shipping, Azure SQL behaviours.
- SQL Server 2019 and 2025 images, Standard edition.
- Debezium's offset string format and its exact resume semantics (no Debezium run was made; row 22 in
  _`migrate kafka-connect` mapping_ depends on it).
- `datetime` to UTC conversion of `tran_end_time` (it is `datetime` with no zone; the design stores the LSN, not the time,
  and sets `opencdc.createdAt` only with a configured `serverTimezone`, see _Record shape_).
- `sys.fn_cdc_get_all_changes` throughput; the number of rows `fn_cdc_get_all_changes` returns per call at `to` far above `from`
  (batching rule below is a design choice, not a measurement).

### Documentation cited

| Source | URL | Date |
| --- | --- | --- |
| Debezium connector for SQL Server (stable, 3.7) | https://debezium.io/documentation/reference/stable/connectors/sqlserver.html | fetched 2026-12-09 |
| Debezium 3.8 release series (3.8.0.Alpha2 plugin) | https://debezium.io/releases/3.8 | acquired 2026-12-04 |
| Debezium 3.7 release notes (SQL Server fixes, e.g. dbz#2800 two instances sharing `start_lsn`) | https://debezium.io/releases/3.7/release-notes.html | acquired 2026-11-20 |
| About change data capture (SQL Server, Azure SQL MI) | https://learn.microsoft.com/en-us/sql/relational-databases/track-changes/about-change-data-capture-sql-server | fetched 2026-12-09 |
| CDC with Azure SQL Database | https://learn.microsoft.com/en-us/azure/azure-sql/database/change-data-capture-overview | fetched 2026-12-09 |
| Replication, Change Tracking, CDC and Always On | https://learn.microsoft.com/en-us/sql/database-engine/availability-groups/windows/replicate-track-change-data-capture-always-on-availability?view=sql-server-ver16 | acquired 2026-06-04 |
| Track data changes (CDC vs Change Tracking) | https://learn.microsoft.com/en-us/sql/relational-databases/track-changes/track-data-changes-sql-server | fetched 2026-12-09 |

## Alternatives considered

### A. Trigger-based capture (the labs connector, the roadmap's interim). Lost.

- Write-path coupling: the trigger runs in the application's transaction (see the inventory).
- Mutates the customer's schema: `ALTER TABLE ... ADD` three columns and an IDENTITY primary key on the tracking table. A
  connector that can fail halfway through that sequence leaves the user's table altered.
- No before-image on updates (it selects from `inserted`), so `UPDATE` records cannot carry `before`, and Debezium parity
  and `migrate` output shape are out of reach.
- One table per connector; `text`/`ntext`/`image` refused; positions are `{CDCID, Time}` with no server identity.
- It is not a smaller step toward native CDC: nothing in it (positions, schema, ack handling) carries over. Certifying
  it puts a "supported" label on a mechanism we intend to replace and creates a migration (a re-snapshot, since there is no LSN) for
  every user who adopts it. **Recommendation: remove "the trigger-based labs connector certified as an interim" from
  ROADMAP.** Keep the repository in labs, unchanged.

### B. Debezium SQL Server on the Kafka Connect JAR host. Lost as the product, kept as an optional path.

- For: exact Debezium behaviour, envelope and offsets, no new code beyond what the JAR host needs anyway.
- Against: a JVM sidecar and a Kafka-shaped schema-history store (a durable directory, a PersistentVolume on Kubernetes)
  for a source whose only extra requirement is an LSN; positions that live in Connect offset semantics rather than
  Conduit's own; the ack path goes through the wrapper's strict FIFO (revisit item in the JAR host design). It is also a
  preview in v0.24 with SQL Server second in its own order.
- Conclusion: SQL Server is the one database where Conduit can read the vendor's own change tables from a thin Go
  connector. The JAR host remains the way to run Debezium **as is** for users who need the Debezium envelope; it is not
  the answer to "SQL Server CDC in Conduit".

### C. Change Tracking. Lost.

Verified (row 21): it records that a row changed and its key, not the values, not the intermediate states, not a
before-image. Updates collapse. A connector would have to re-read the base table for every key, which also loses
deletes' values and misses a value that changed twice between reads. Not CDC.

### D. Read the transaction log directly (fn_dblog, LSN scanning, a third-party log reader). Lost.

Undocumented, unsupported, version-fragile, and needs sysadmin. Native change tables are the supported interface.

### E. Query the change tables directly (Debezium's default `direct` mode) instead of the functions. Lost for v1.

Debezium defaults to `data.query.mode=direct` and offers `function`. Direct mode needs an explicit `SELECT` grant on every
`cdc.<instance>_CT` (verified: `Msg 229` for a user in the gating role) and is not covered by the gating role. The function API
enforces the validity interval (the 313 error in row 9 is the **detector** we want) and the gating role. We use the
functions. Cost: one call per instance per batch. Revisit only if benchi shows the function wrapper is the bottleneck.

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
      snapshot.isolation: snapshot               # snapshot | exclusive; no read_committed (see Snapshot)
      cdc.batchTransactions: 500                 # transactions per read range (cf. Debezium max.iteration.transactions)
      cdc.pollInterval: 500ms
      cdc.retentionHint: 72h                     # only if msdb is not readable; feeds retention_state
      schema.drift: halt                         # halt | continue_captured (loudly named opt-in)
      cdc.allowRecoveryForkChange: false         # opt-in, see Failure modes
```

`tables` is exact names in v1, not regular expressions. Debezium matches `table.include.list` as anchored regexes; the
mapping tool expands or refuses (see _migrate_ below). Every user-facing error carries a stable code, the failing
setting path and a suggested fix (`CLAUDE.md`), e.g. `sqlserver.cdc_not_enabled` (database), `sqlserver.table_not_captured`
(table, with the exact `sys.sp_cdc_enable_table` statement to run).

### Reading changes

One connector instance reads one database. Per batch:

1. `to = fn_cdc_get_max_lsn()`. If it is `NULL`, CDC is disabled or the database has never captured: `sqlserver.cdc_not_enabled`
   (row 16: after disable/enable the value is `NULL`).
2. Bound the range by transactions, not rows: `to = min(max_lsn, the commit LSN of the Nth transaction in cdc.lsn_time_mapping after from)`.
   A transaction is never split across ranges.
3. For each captured table's active instance, `SELECT ... FROM cdc.fn_cdc_get_all_changes_<instance>(@from, @to, 'all update old')`.
4. Merge the per-instance streams by `(__$start_lsn, __$seqval, __$operation)` (rows 2, 4 and 5 give the ordering; the table
   scan order is not usable, row 3). Emit a record per row: `op 2` create, `op 4` update (the preceding `op 3` of
   the same seqval becomes `before`), `op 1` delete. A PK update appears as delete + insert (row 4) and is delivered as
   two records, delete first. Documented, not rewritten.
5. `from` for the next range is the last **commit LSN delivered**, not `increment()` of it, so a transaction interrupted by a
   crash is re-read whole and the skip rule below removes what was delivered. `fn_cdc_increment_lsn` is used only when a
   transaction was delivered completely.

Ordering: all changes to a key come in commit order; inside a transaction in seqval order. That satisfies invariant 4 for
the CDC phase. The snapshot-to-stream window is the exception and is decision 2.

Ack, invariant 1: SQL Server has no consumer position, so the connector acknowledges nothing upstream. "Ack" is the engine
persisting the position after the destination confirms; the connector holds no source-side state at all. This removes
one class of bugs (no slot to leak) and creates the retention hazard (nothing pins the data).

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
transaction), and per table `{"done": false, "last": [pk values]}`. `phase` flips to `cdc` with `lsn = l0` once every table is
done.

- `lsn`, `seq`: 20 hex characters, the binary(10) values. Compared bytewise (Go `bytes.Compare`); verified ordering in
  rows 2 and 5.
- `op`: the `__$operation` value (1, 2, 3, 4). Resume skips every row with `(lsn, seq, op) <=` the position. The tuple
  `(start_lsn, seqval, operation)` identifies a row in every sample taken (a before/after pair shares a seqval and differs in
  op); the property test below checks it on generated transactions.
- `fork`: `sys.database_recovery_status.recovery_fork_guid` at the time the position was written. It changed across
  the second restore in row 17 and did **not** change on a SIGKILL and crash recovery (row 14). `database_guid`, `family_guid` and
  `create_date` do not change on restore (row 17), so they cannot detect it.
- `inst`: the identity of the capture instance each table is read from. `oid` and `created` come from `cdc.change_tables`
  (`object_id`, `create_date`). Row 15 shows both change on disable/enable. It needs `SELECT` on `cdc.change_tables`, a
  documented grant. Without that grant the connector falls back to `sp_cdc_help_change_data_capture` (`object_id`,
  `create_date` are in its result, verified for the gated user in row 20), which needs no extra grant.
- `tables`: a hash of the configured table list. A changed list on an existing position stops the pipeline
  (`sqlserver.table_set_changed`); adding tables to a running pipeline needs a new pipeline in v1 (decision 8).

**Versioning and migration path (`CLAUDE.md`: "versioned migration path and an upgrade test").**

- `v` is mandatory. A reader accepts `v <= its own` and migrates in memory; unknown fields inside a known `v` are ignored
  (additive changes do not bump `v`); a larger `v` stops the source (`sqlserver.position_version_unsupported`), which is
  the rollback story: an older connector never guesses at a newer position.
- A position without `v` is rejected. The labs trigger connector's positions (`{"IteratorType":"c","CDCID":..}`) get a
  dedicated code, `sqlserver.position_legacy_trigger`, whose fix text says there is no import path (no LSN exists in a
  trigger tracking table) and the pipeline starts a new snapshot or `snapshot.mode: never` from "now".
- `v1 -> v2` is the first migration the format will see; the upgrade test (below) pins a committed v1 golden file and
  asserts every future reader resumes from it.
- Debezium offsets map onto this format (`commit_lsn` to `lsn`, `change_lsn` to `seq`, `event_serial_no` to `op`
  ordinals); import is a separate design, as for Postgres and MySQL (decision 9). UNVERIFIED: the exact offset text format.

### Snapshot and handoff

Rules:

- Requires `ALLOW_SNAPSHOT_ISOLATION ON` (checked: `sys.databases.snapshot_isolation_state_desc`). If off the source stops with
  `sqlserver.snapshot_isolation_off` and the `ALTER DATABASE` statement as the fix. **No `read_committed` or
  `read_uncommitted` mode.** Debezium documents both and notes that a record "might appear twice"; with read committed
  a row moved by a concurrent key update can also be skipped by an index scan, which is a gap. We do not ship a mode that can lose
  a row. UNVERIFIED on this server: the skip case was not reproduced (we are not offering the mode, so it is not needed).
- `snapshot.isolation: exclusive` takes a shared table lock for the copy (a brief write outage) and gives a linear
  history with no duplicate window. Opt-in only.
- First statement of the snapshot transaction is `SELECT sys.fn_cdc_get_max_lsn()` = `L0`, then the table copy in that
  same transaction, chunked by primary key (`WHERE pk > @last ORDER BY pk`); each chunk's last key is part of the position,
  so a crash resumes the copy. A resumed copy opens a **new** snapshot transaction and keeps the original `L0`: rows are newer than `L0`, which
  is the same class as the duplicate window, never a gap.
- Handoff: stream from `L0` (not `increment(L0)`: re-reading the transaction at `L0` is harmless and safe).
- `L0` must still be `>= fn_cdc_get_min_lsn(instance)` when streaming starts. A snapshot that outlives the retention
  (`L0` aged out while copying) stops with `sqlserver.snapshot_lsn_expired`; the fix text says to raise retention first.

Measured (rows 18 and 19): no gap in either run. Duplicates are 0 when capture keeps up and 821 of 20,000 under a burst.
They are the commits that happened between the capture progress at `L0` and the snapshot point. For a key changed in that
window the downstream sees: the snapshot row (state after the last change), then replayed older events (insert, update),
ending at the correct state. A key deleted in the window appears briefly (replayed insert) and is then deleted. That is
convergent, at-least-once, and **transiently out of order for that key**. Invariant 4 says such a change "requires a design
doc and explicit sign-off". This document is the design doc; the sign-off is open decision 2. The exact alternatives are
`exclusive` (above) or a fence-table watermark (DBLog-style, needs a write, deferred).

### Schema changes

The connector never creates capture instances. Verified behaviour (rows 11 to 13): an `ADD COLUMN` is silently not
captured; a `DROP COLUMN` writes `NULL` into the captured column; a type widening is applied to the change table
(the instance stays usable). The first two silently change the record, which is invariant 6.

- Every `schema.drift` check compares `sys.columns` of the source table with `cdc.captured_columns` of the instance in
  use, once per read cycle and on every transition. A source column that is not captured, or a captured column that no
  longer exists, is **drift**.
- `schema.drift: halt` (default): stop with `sqlserver.schema_drift`, naming the table, the columns and the statement the operator should run
  (`sp_cdc_enable_table ... @capture_instance='<name>_v2'`). `continue_captured`: keep delivering the captured columns, put a
  record-level metadata flag `sqlserver.schema_drift=true` and a counter on it. It is a named opt-in, not a default.
- When a second instance for the table appears, switch rule: read the old instance for `__$start_lsn < new.start_lsn` and
  the new one from `new.start_lsn` on, at a transaction boundary (the two instances share transactions, row 12: both
  captured the same insert), then the operator drops the old instance. The position's `inst` entry is rewritten at the
  switch. Debezium has the same documented "potential processing gap" between the DDL and the new instance; ours is the
  detected drift above, so the gap is a halt, not a quiet one. Debezium 3.7 fixed a bug where a table with two instances sharing a `start_lsn` was
  silently dropped (dbz#2800), which is the case our switch test must cover.
- A table with **two** instances already (the SQL Server limit, row 12) and a third needed is the operator's problem; the
  error from SQL Server is surfaced as `sqlserver.max_instances` in the docs, the connector does not run DDL.

### Permissions

Verified in row 20. The reader needs: `SELECT` on the captured columns, membership in each gating role (or no gating role),
`SELECT` on `cdc.change_tables` (or fall back to `sp_cdc_help_change_data_capture`), and for liveness `VIEW DATABASE STATE`
(`sys.dm_cdc_log_scan_sessions`). It does **not** need `db_owner`, and `db_owner` is not enough to confuse with the setup role:
`sp_cdc_enable_table` requires `db_owner` (`Msg 22904` for anyone else), `sp_cdc_enable_db` is documented to require `sysadmin` in SQL
Server (UNVERIFIED: the test login was `sa`, and that page was not fetched). The connector config check (`Configure`/`Open`) lists every
missing grant at once with a ready `GRANT` script. `db_owner` is accepted but the docs recommend the minimal set.
Server-level `VIEW SERVER PERFORMANCE STATE` is **optional** (log-end LSN, Agent status); without it those metrics are
absent, not zero.

### Record shape

- Key: the capture instance's index columns (`index_column_list`, row 20: `[id]`). No key (no PK, no unique index) is
  `sqlserver.no_key` unless `key.columns` is set.
- Payload: structured, one field per captured column; before-image for updates and deletes from `op 3` and `op 1`.
- Metadata: `opencdc.collection = <schema>.<table>`, `sqlserver.lsn`, `sqlserver.seqval`, `sqlserver.database`.
  `opencdc.createdAt` is `cdc.lsn_time_mapping.tran_end_time` (a `datetime`, millisecond resolution, **no time zone**) and is
  set only when `serverTimezone` is configured; otherwise it is not set (UNVERIFIED conversion, see above).
- Type mapping (`decimal`, `money`, `datetimeoffset`, `uniqueidentifier`, `hierarchyid`, `geography`, `varbinary(max)`, ...) is a
  separate table in PR 7, designed against Debezium's mapping tables and checked with a real-server round trip per type.
  Unknown types stop the source with `sqlserver.unsupported_type` (invariant 6); no silent stringification.
  `varchar(max)`/LOB values larger than the server's `max text repl size` are a PR 7 test (Debezium has had
  `unavailable.value.placeholder` bugs here; dbz#2974).

## Invariants

| # | How this design upholds it | Enforcement site (marked `// guard:` in code) |
| --- | --- | --- |
| 1 | No upstream ack exists; the position is persisted by the engine only after the destination confirms. No batching below the engine's ack | `source.Read` has no code path that writes to the server |
| 2 | Position tuple is monotonic; the reader refuses a position greater than the server's max LSN (`restore`) and one below min (`aged out`) | `guard: position_range`, `guard: fork_identity` |
| 3 | Aged-out data, CDC re-enabled, restore, schema drift, expired snapshot LSN all stop the source with a coded error; nothing is skipped on any of them | `guard: validity_interval`, `guard: instance_identity`, `guard: schema_drift` |
| 4 | Commit-order merge by `(lsn, seqval, op)`; PK update is delete then insert; the one exception (snapshot window) is decision 2 | `guard: merge_order` |
| 5 | The connector writes no state of its own; the position is the engine's checkpoint | n/a (no connector-side store) |
| 6 | No silent type coercion; drift halts; `schema.drift: continue_captured` flags records | `guard: type_map_total`, `guard: schema_drift` |
| 7 | SIGTERM stops the reader after the current transaction; a killed process resumes by re-reading its last transaction | `guard: resume_skip` |

Guards use `// guard: <name> tests=<regexp>` and are added to `.github/guardmut-guards.txt` per PR; the mutation gate lives
in the connector repository's own workflow (as for `conduit-connector-postgres#452`), and a baseline entry is never how
a gate passes.

## Failure modes: the external-state catalogue

Per the October 2026 rules: what can happen to the system behind the connector while Conduit is not looking, the verified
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

Two rows deserve a sentence each because they are where a plain design fails quietly. E6: nothing in the server errors,
the old position is simply valid again (row 17), so only an identity stored in the position catches it. E1: there is no
slot, so the only protection is to check the position against the low endpoint on every read, not at start.

### Test plan (in addition to E-cases)

- **Property tests (`rapid`)**: merge order over generated transactions (any interleaving across 1 to 5 instances yields
  `(lsn, seq, op)` strictly increasing and a PK update yields delete before insert); position round trip; the skip rule: for a
  generated stream and a generated crash index, delivered-then-resumed equals the stream with duplicates only inside one
  transaction.
- **Fuzz**: position parser; config parser (`tables`, URL).
- **Upgrade**: committed v1 position golden; connector N reads positions from N-1 (CI matrix with the previous tag); a v2
  position handed to the v1 reader must produce `position_version_unsupported`.
- **Acceptance**: the SDK acceptance suite (`Source` tests) against a real SQL Server container; no connector is marked
  supported without it passing in CI.
- **Chaos**: SIGKILL of the connector and of the server mid-snapshot, mid-batch, mid-transaction; invariants 1 to 7 checked on recovery.
- **Soak**: 24 h with a generator writing and a cleanup job running with `retention=5` minutes (the position must keep ahead).

## Upgrade and rollback

- **Connector version N to N+1**: position `v` rules above. A new connector with a new field adds it additively. A format
  change bumps `v` and ships with a migration function plus a golden file.
- **Rollback N+1 to N**: allowed while positions are `v` known to N. A position that N does not know stops N with a coded
  error; the operator rolls forward or resets. No silent downgrade.
- **Engine upgrade**: no engine or protocol change in this design; the lag hook is optional and its absence is "lag unsupported".
- **Migrating from the labs trigger connector**: no import (`position_legacy_trigger`). The new pipeline snapshots again,
  or starts from now with `snapshot.mode: never` and an operator-accepted gap; the triggers and tracking tables on the user's tables are removed
  by the user, with a documented `DROP` script (the connector does not run it).
- **Migrating from Debezium**: cutover design follow-up (decision 9); until then a re-snapshot.
- **Source side**: enabling CDC is a one-time setup (`sp_cdc_enable_db`, `sp_cdc_enable_table`) the operator runs; the docs ship the
  exact script and the minimal-grant script, both verified against the same server image in CI.

## Observability

Hooks into the v0.23 observability design (`20261203-connector-observability-lag.md`), no new metric names. The connector implements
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
`conduit_source_lag_measured_timestamp_seconds`. `lag_seconds` measures **our** lag behind capture; the capture's own lag
(source commit to change table) is the polling interval plus a scan (row 7: about 0.4 to 2.8 s default, 0.7 to 1.0 s at 1 s polling) and is reported in `detail`
(`capture_delay = now - time(max_lsn)` is only meaningful under constant write activity, so it is not a metric). Stall
reasons: `capture_not_running` (E2), `waiting_for_capture` (position equals `max_lsn`, no scan sessions). Because retention is
time-based and nothing pins data, `at_risk` is the page and `lost` is too late, the same sentence as in the Postgres slot runbook.
Runbooks under `docs/operations/`: `sqlserver-cdc-retention.md` (symptom: `retention_state=at_risk`; diagnosis: query the
cleanup job; remediation: raise retention with `sys.sp_cdc_change_job @job_type='cleanup', @retention=<min>`), `sqlserver-cdc-capture-stopped.md`,
`sqlserver-restore.md`, `sqlserver-schema-drift.md`.

## `migrate kafka-connect`: mapping from the Debezium SQL Server config

New `pkg/kcmigrate/rules/data/debezium-sqlserver.yaml`, `rulesVersion: 1`, `class: io.debezium.connector.sqlserver.SqlServerConnector`,
`upstream: {name: debezium, version: "3.7.1.Final"}`, `emits: sqlserver source + builtin:kafka destination`. Keys from the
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
| `snapshot.isolation.mode` | `snapshot`, `exclusive`: translated; `read_committed`, `read_uncommitted`, `repeatable_read`: **blocking** (`kc.isolation_unsafe`) | `snapshot.isolation` | We refuse the modes that can lose or corrupt rows |
| `snapshot.locking.mode`, `snapshot.query.mode`, `snapshot.select.statement.overrides`, `snapshot.fetch.size`, `snapshot.max.threads` | unsupported / tuning | | Tuning keys are approximated or dropped with a note, never silently |
| `max.iteration.transactions` | translated | `cdc.batchTransactions` | Debezium default 500 |
| `poll.interval.ms`, `streaming.delay.ms`, `max.batch.size`, `max.queue.size`, `streaming.fetch.size` | tuning | `cdc.pollInterval` | Queue sizes are Connect internals; noted |
| `data.query.mode` | `function`: translated; `direct`: approximated | | We always use functions (alternative E) |
| `schema.history.internal.*`, `database.history.*` | **not needed** | | The connector keeps no schema history; the capture instance is the schema. Note `kc.not_needed` (not an error) |
| `topic.prefix`, `topic.naming.strategy`, `topic.*` | translated for the Kafka destination topics | | As for MySQL |
| `decimal.handling.mode`, `time.precision.mode`, `binary.handling.mode`, `money`-related, `converter` settings | unsupported until the Debezium output mode exists | | Types differ from Debezium's envelope: blocking note `kc.output_shape_differs`, same wording as the MySQL rule file (the Debezium envelope, its schemas and change topics are not emitted by this source) |
| `heartbeat.interval.ms`, `heartbeat.action.query` | unsupported | | An opt-in heartbeat write is out of v1 |
| `signal.*`, `incremental.snapshot.*` | unsupported | | Incremental/ad hoc snapshots are not in v1 (decision 8) |
| `event.processing.failure.handling.mode`, `skipped.operations`, `provide.transaction.metadata` | `fail`: translated (default); others unsupported | | |
| `tombstones.on.delete`, `message.key.columns` | translated / approximated | `key.columns` | |
| `database.query.timeout.ms`, `connect.backoff.*`, `errors.*`, `retriable.restart.connector.wait.ms` | approximated | connector retry settings | |
| `tasks.max` | translated to 1 | | One task per database is also the Debezium behaviour per database |

Offset import: **not in this design**; the pipeline written by `migrate` starts with a new snapshot and states it (blocking
note until offset import ships, as for MySQL). When it does, the offset maps `commit_lsn`, `change_lsn`, `event_serial_no` onto
`lsn`, `seq`, `op`, requires the Debezium connector stopped (no slot protects SQL Server from two readers, so concurrency is
safe, but the cutover needs the final flushed offset, as for Postgres and MySQL), and carries a fresh `fork` and `inst` read from
the live server at import time. UNVERIFIED until a real Debezium run is captured.

Harness: a corpus case per documented key class (`tests/migrate/corpus`) with a real `debezium/connect` SQL Server config
against the same image used here; MCP parity follows the existing cases.

## PR plan

Model as in the observability and vector-family documents: agent-days, build days plus review rounds (Tier 1: 4 rounds at
0.25 day; Tier 2: 1 round). Human sign-off wait not counted. Repository is `conduit-connector-sqlserver` unless stated.

| # | PR | Tier | Build (d) | Review (d) | Total (d) |
| --- | --- | --- | --- | --- | --- |
| 1 | Repository scaffold, driver, config, connection and permission check (`Configure`/`Open`, GRANT script, coded errors), compose + CI (SQL Server 2022 with Agent), license check | 2 | 3.0 | 0.25 | 3.25 |
| 2 | Position `v1` (parse, golden, fuzz, property), instance identity, fork identity, validity-interval checks, guards `position_range`, `fork_identity`, `validity_interval`, `instance_identity` | 1 | 5.0 | 1.0 | 6.0 |
| 3 | CDC reader: range bounding by transactions, function reads, merge, resume skip, record shape, OpenCDC, guards `merge_order`, `resume_skip`; SDK acceptance | 1 | 7.0 | 1.0 | 8.0 |
| 4 | Snapshot with `SNAPSHOT` isolation, chunked copy, `L0` handoff, `exclusive` mode, `snapshot_lsn_expired`, resume | 1 | 5.0 | 1.0 | 6.0 |
| 5 | Schema drift detection, instance switch, `halt`/`continue_captured`, type map and `unsupported_type`, guards `schema_drift`, `type_map_total` | 1 | 4.5 | 1.0 | 5.5 |
| 6 | `test/externalstate` suite (E1 to E17), chaos cases in `tests/chaos` of the engine, upgrade golden, guard-mutation workflow, soak job | 1 | 5.0 | 1.0 | 6.0 |
| 7 | `Source.Lag`, stall reasons, runbooks (4), metrics doc (depends on the observability PR 1 landing) | 2 | 2.0 | 0.25 | 2.25 |
| 8 | `conduit` repo: `debezium-sqlserver.yaml`, harness corpus cases, certification entry, `docs/catalog-inventory.md` | 2 | 3.0 | 0.25 | 3.25 |
| 9 | Docs (`conduit.io` source and `llms.txt` together), ROADMAP edit, registry manifest entry | 2 | 1.5 | 0.25 | 1.75 |
| 10 | Labs destination certification (separate design) | 2 | 2.0 | 0.25 | 2.25 |
| 11 | Always On AG CI job and the real E13 test (needs an AG-capable environment) | 2 | 3.0 | 0.25 | 3.25 |
| | **Total, PRs 1 to 11** | | **41.0** | **6.5** | **47.5** |
| | **Total, PRs 1 to 9** | | **36.0** | **6.0** | **42.0** |

PRs 1 to 9 (10 and 11 are not on the critical path to a preview): 42 agent-days with review.
Everything in PRs 2 to 6 is Tier 1 with a human sign-off; PR 6 is where the "chaos plus upgrade tests" requirement is paid.
Ordering: 1, 2, 3 can overlap docs work; 4 after 3; 5 after 3; 6 grows with each; 7 after the observability protocol PR; 8 needs a design-time
decision on offset import only for the blocking note.

Release gating: **preview** after PRs 1 to 5 plus the E-cases that exist; **GA** (the word "supported") requires PR 6 complete,
E13 either run on a real AG (PR 11) or documented as an unsupported topology, and acceptance green in CI.

## Risk tier per PR

Tier 1: 2, 3, 4, 5, 6 (position format, ack and resume, snapshot, drift: all data path). Tier 2: 1, 7, 8, 9, 10, 11. This document: Tier 2.
No PR here changes `conduit-connector-protocol`.

## Open decisions for DeVaris

1. **Retarget the roadmap.** The trigger-based "interim" line (v0.24) is replaced; the native connector is built in
   `ConduitIO/conduit-connector-sqlserver`. Recommend: delete the interim, keep "log-based SQL Server CDC begins" at v0.25 and
   add "preview in v0.25, GA after the AG test" with the v0.24 JAR host preview (Debezium SQL Server) as the only interim.
   If a v0.24 SQL Server story is a must, ship Debezium on the JAR host, not the labs connector.
2. **Snapshot handoff: accept the bounded duplicate window?** Measured 821 of 20,000 rows duplicated under a burst, zero
   missing, transiently out of order **per key** for keys changed in the window (invariant 4 sign-off). Options:
   (a) accept by default, `exclusive` opt-in for a linear history; (b) default `exclusive` (a brief write outage on
   the table); (c) a fence-table watermark (exact, needs a write grant, v1.1). **Recommend (a).** It matches Debezium's
   `snapshot` mode behaviour, is gap-free, and the window is bounded by capture lag.
3. **Schema drift default**: `halt` or `continue_captured`. Debezium continues silently. **Recommend `halt`**: an `ADD COLUMN`
   silently dropping a column's values is exactly invariant 6.
4. **Retention-expiry and restore opt-ins** (`cdc.allowRecoveryForkChange`, `cdc.acceptInstanceReplaced`): do we ship
   them at all in v1? Recommend yes, named as above, because the alternative for a legitimate lossless restore is
   "re-snapshot"; both need a documented warning and are logged at start.
5. **Driver**: `microsoft/go-mssqldb`. Check its license and the Go version floor in PR 1; recommend yes.
6. **GA scope and the AG gap (E13 / UNVERIFIED)**: either build the AG CI job (PR 11, 3 days) before GA, or ship GA with
   Always On documented as unsupported until proven. **Recommend the CI job**, because AG is the common production topology for SQL Server.
7. **Azure SQL.** Managed Instance uses the same SQL Agent jobs as SQL Server (docs, 2026-12-09). Azure SQL Database
   replaces them with a scheduler: capture about every 20 s and cleanup hourly, requires `db_owner` to enable, vCore any tier,
   DTU tier S3 and above, and CDC is kept across PITR except to a subcore SLO ([docs](https://learn.microsoft.com/en-us/azure/azure-sql/database/change-data-capture-overview), 2026-12-09).
   Our reader uses the same functions on both. Differences that matter: capture latency up to about 20 s, no Agent liveness
   check (`capture_not_running` source differs), no cleanup job to read. **UNVERIFIED** here (no Azure account used).
   Recommend: list MI as supported with SQL Server, Azure SQL Database as "expected to work, not in CI" until a run is paid for.
8. **v1 scope cuts**: no regex `tables`, no incremental or ad hoc snapshots, no adding tables to a running pipeline, no
   column masking in the connector, one database per pipeline. Recommend these cuts; they are all `fail closed` (coded
   error), not silent.
9. **Offset import and Debezium cutover**: separate design after GA, as for MySQL. Recommend defer; the interim
   `migrate` output carries a blocking note and a fresh snapshot.
10. **Repository home**: new `ConduitIO/conduit-connector-sqlserver` (recommended) versus a v0.2 rewrite of the labs repository. Recommend new,
    to keep the trigger code frozen and out of the supported surface.

## Related

- `docs/design-documents/20260722-debezium-compete-roadmap.md` (DBZ-8 "Native log-based SQL Server")
- `docs/design-documents/20261203-kafka-connect-jar-host.md`
- `docs/design-documents/20261203-connector-observability-lag.md`
- `docs/design-documents/20261203-migrate-offset-import-mysql-and-other-outputs.md`
- `docs/design-documents/20261204-debezium-postgres-cutover-overlap-handoff.md`
- `docs/design-documents/20261012-migrate-kafka-connect.md`
- `docs/catalog-inventory.md` (lines 320, 415, 428)
