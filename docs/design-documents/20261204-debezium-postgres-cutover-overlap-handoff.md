# Debezium to Conduit Postgres cutover: overlap handoff

> Status: accepted, partly implemented. The slot and journal half (#3584) and row 5a, the Debezium side through the
> stop and the scope check (#3616), are merged in `pkg/kcmigrate/cutover`. Rows 5b to 9 (pipeline write and start, re-run
> rules, `--check-rollback`, the harness, the runbook) are not merged as of 2026-12-06. Direction approved by DeVaris
> on 2026-12-04 ("go overlap"). Supersedes the cutover steps after
> `slot_created` in `20261012-migrate-debezium-postgres-offset-import.md` ("Decision", `--cutover` steps 3 to 5;
> "Crash-safe cutover (S9)" from `waiting` on; "`--cutover` starts the pipeline"), and the sections #3591 added to it
> ("What Debezium captures, checked again at the stop", the closed-by-refusal
> entries and the accepted residuals of rounds 7 to 11). Everything up to and including `slot_created` (#3584,
> merged) is unchanged.

## Summary

The cutover no longer tries to start Conduit exactly where Debezium stopped. It now:

1. creates Conduit's publication and logical slot, as today (#3584). The slot's consistent point is C. From then on,
   Conduit's slot holds every change committed at or after C to the tables in Conduit's publication, whatever
   Debezium does;
2. waits until Debezium's committed offset has `lsn_commit` at or past C, and Debezium's slot's
   `confirmed_flush_lsn` is at or past C too. Every change Debezium captured that committed before C is then in
   Kafka;
3. lets Debezium be stopped at any time after that, by the CLI (`--stop-connector`) or by hand, and starts Conduit's
   pipeline from C, with no offset import and no skip rule, once Debezium is STOPPED with no task.

Changes committed between C and Debezium's last write arrive twice: once from Debezium and once from Conduit. That is
at-least-once, the floor (invariant 3). No change can be lost through anything Debezium does after C, so the cutover
no longer has to watch Debezium. Ten Tier 1 verdicts on #3591 (rounds 2 to 11 in its body) each added a state
check to close a window in which an operator could change Debezium. In this design those windows produce
duplicates, not loss.

The proof needs Debezium configured not to skip records: `errors.tolerance=none` and
`event.processing.failure.handling.mode=fail`, both the defaults, and a producer that reports a record as sent only
once Kafka has it (`acks=all`, Kafka Connect's default). The cutover refuses a connector-level setting that breaks
this at preflight, at the pass and after the stop. A worker-level `producer.acks` cannot be read over Kafka Connect
REST, so the cutover requires the connector override `producer.override.acks=all` (Decision 5, decided: (a)).

Measured on PG 16.16, Kafka 4.0.0 and Debezium 3.2.4.Final, at about 9 commits/s: 16 to 21 duplicates with a 1 s
offset flush interval, and 386 to 488 with Kafka's default of 60 s. The window is the offset flush interval plus the
stop, about 1 s.

## Context

The current design ("no overlap") creates Conduit's slot at C, waits for Debezium's `lsn_commit` (Lc) to pass C,
stops Debezium, reads its final offset, and starts Conduit with `logrepl.import.debeziumOffset`, so that the
connector skips everything up to Lc. That is exactly-once at the seam only if Debezium really delivered everything up
to Lc. An operator can change Debezium at any moment between C and the stop. Examples are narrowing the include list
and putting it back, pausing the connector, or stopping and resuming it by hand. Any of these makes Debezium skip
changes in (C, Lc], and the import then skips them too. That is loss (invariant 3).

PR #3591 closed these windows one by one, each a fail-closed check found by a Tier 1 review round:

- the publication re-checked before and after the stop (round 7);
- the live config compared with the saved one (round 8);
- the walsender pid recorded at Prepare (round 9);
- a STOPPED connector refused unless this run's own stop was seen in memory (round 10);
- a stop wait that polls every 100 ms and refuses anything but the measured sequence of its own stop (round 11).

Round 11 still left a measured residual: a resume, a change and change back and a manual stop, all inside one poll.
The pattern does not converge, because the guarantee depends on the state of a system the cutover does not
control, sampled at intervals. #3591 is paused with `do-not-merge`; this document replaces its approach.

## Decision

### The handoff

```text
 Debezium  ──────────── delivers everything it captures ─────────────┤ stopped (any time after W)
                                                                     │
 WAL   ─────────────────────[C]──────────[W: Debezium's offset ≥ C]──┼──────────────────────────▶
                             │                                       │
 Conduit's slot              └─ holds every commit ≥ C ──────────────┴─ pipeline starts at C ───▶
                                 (C, Debezium's last write]  = duplicates
```

Steps, journalled (format 1, unreleased, so the fields can change freely):

| Step | What happens | Journal |
| --- | --- | --- |
| `preflight` … `slot_created` | Unchanged (#3584): lock, table resolution against Debezium's filters and publication, Conduit's publication, slot creation and adoption. Before the lock, Debezium's walsender identity, then the config, then the identity again (see "A setting changed and reverted before the pass"). | as today, plus the redacted Debezium config and the walsender identity `(pid, backend_start)` read at Prepare (moved from `config_saved` and `createSlot`) |
| `waiting` | Poll Debezium's committed offset and Debezium's slot until both are at or past C. Optionally emit cutover markers (below). | `waiting` |
| `waited` | The pass is a fact about the past: once seen, it cannot be undone by anything Debezium does later. | the offset and slot flush seen, and when |
| `handing_off` | With `--stop-connector`, `PUT /connectors/<n>/stop`. Without it, wait for the operator to stop it. Either way wait for STOPPED with no task and Debezium's slot inactive, then run the scope check. | `handing_off` |
| `handed_off` | Record Debezium's final offset O and its slot's position. | O (`lsn`, `lsn_commit`, `txId`), F_stop |
| `pipeline_written` … `complete` | Write the pipeline with no import setting, start it, wait for the durable signal (Conduit's slot past C). | as today |

**The wait condition** (kept from #3591, guard `cutover-wait-passes-c`): Debezium's committed `lsn_commit` ≥ C
**and** Debezium's slot's `confirmed_flush_lsn` ≥ C. The first proves delivery to Kafka (premise b). The second proves
that the offset belongs to a stream from this server: Debezium confirms a position to Postgres only after the offset
commit. A connector that is stopped or paused before the pass makes the wait run until `cutover_timeout`. Nothing is
lost meanwhile, and the fix is to resume it.

The first leg proves delivery **only when Debezium cannot skip a record and still move its offset**. Under
`errors.tolerance=all`, Kafka Connect acks a record whose send, conversion or transform failed, and the offset moves
past it (KIP-298, KIP-779). Debezium's `event.processing.failure.handling.mode=warn|skip` does the same inside the
connector. Either way the wait passes over a row committed before C that is in neither Kafka nor Conduit's slot.
The review of def34727 reproduced the first case (premise b). The producer's `acks` is the same case one layer down:
under `acks=0` the producer calls the send callback as soon as the record is on the wire, so Kafka Connect acks it and
the offset moves whether or not the broker kept it. The review of 14aa40ae reproduced that with `errors.tolerance=none`
(premise b). Hence these preflight refusals.

**Preflight refusals** (before the lock, the publication or the slot, so nothing changes):

| Setting | Why | Code |
| --- | --- | --- |
| `errors.tolerance` other than `none` (the default) | a failed produce, conversion or SMT is acked and skipped; the wait passes over it | `migrate.kafka_connect.failure_skips_records` (new) |
| `event.processing.failure.handling.mode` other than `fail` (the default), and its legacy name `event.deserialization.failure.handling.mode` | Debezium skips the event and advances the offset | `migrate.kafka_connect.failure_skips_records` |
| `producer.override.acks` other than `all` or `-1` (`0`, `1`) | the producer reports a record sent before Kafka has it durably, so the offset moves past a record the broker may not have; reproduced for `0` in the review of 14aa40ae | `migrate.kafka_connect.failure_skips_records` |
| no `producer.override.acks` in the connector config | the worker's `producer.acks` applies, and Kafka Connect REST does not expose it; see "Producer settings" below and Decision 5 | `failure_skips_records` (Decision 5 (a): the override is required) |
| `flush.lsn.source=false`, `lsn.flush.mode=manual` or `connector_and_driver` | Debezium's slot never moves (or moves on keepalives), so the second leg never passes or proves nothing; refused with a name instead of a `cutover_timeout` whose fix would be "wait longer" | `lsn_flush_mode_unsupported` (parent doc, row 3) |
| `--emit-cutover-marker` with the marker prefix excluded and `heartbeat.interval.ms=0`, or with `decoderbufs` | markers cannot end the wait | `cutover_marker_unsupported` |

These replace the `lossy_source_config` **warning** for the first two settings (parent doc, "Other review fixes on
the CLI side", which #3562 implements as a warning): for a cutover they are refusals. The fix text names the default
value and says a cutover proves nothing about records Debezium has been allowed to skip. No opt-in. The same rule
runs again at the pass and in the scope check after the stop, on the live config, so a setting changed after Prepare
and left in place is refused with this code rather than only as `connector_changed`.

**Producer settings.** Kafka Connect 4.0.0 builds the source task's producer in `Worker.baseProducerConfigs`: its
defaults are `acks=all`, `enable.idempotence=false`, `max.in.flight.requests.per.connection=1`,
`delivery.timeout.ms=Integer.MAX_VALUE` and `max.block.ms=Long.MAX_VALUE`; then the worker's `producer.*` settings
are applied over them, then the connector's `producer.override.*` (subject to
`connector.client.config.override.policy`, default `All`). In `AbstractWorkerSourceTask.sendRecords`, the send
callback acks the record for the offset on success. On an error it acks it only under `errors.tolerance=all`;
under `none`, `producerSendFailed` fails the task. A synchronous `KafkaException` from `send` goes the same way. So
with `errors.tolerance=none`, a producer setting can lose a record silently only if it makes the producer report
**success** for a record the broker does not durably hold. Each candidate, with its verdict:

| Setting | What it does under `errors.tolerance=none` | Verdict |
| --- | --- | --- |
| `acks=0` | success on send, before any broker reply; the record can be dropped by the broker with nothing logged (reproduced) | refuse (`failure_skips_records`) |
| `acks=1` | success once the leader has it; lost if the leader fails before a follower copies it (not run) | refuse: it does not prove durability |
| `retries=0`, any `max.in.flight.requests.per.connection` | a retriable error reaches the callback as an error, the task fails, the offset stays behind the record; with more than one in flight, a later record can be written while the failed one is not, but `SubmittedRecords` commits only the acked prefix | allowed: fails closed |
| `delivery.timeout.ms` or `request.timeout.ms` lowered | an expired batch is an error in the callback; the task fails | allowed: fails closed |
| `max.block.ms` lowered | `KafkaProducer.doSend` catches the `TimeoutException` (an `ApiException`) and passes it to the send callback (4.0.0, L1029-1035), so it is an error in the callback and the task fails; a retriable exception thrown synchronously from `send` would be retried by `sendRecords`, not skipped | allowed: fails closed |
| `enable.idempotence=false` with `retries` > 0 (Kafka Connect's own default is `false`) | a retried batch can be written twice; with more than one in flight, a retry can be reordered behind a later batch | allowed: duplicates and pre-existing reordering in Debezium's topic, not loss. Reordering is Debezium's own behaviour before the cutover; the cutover does not change it |
| `transactional.id`, `exactly.once.source.support` | the exactly-once source path; its offsets are committed in the producer transaction | allowed; not in the measured premises, so the harness runs one case with it |

A worker-level `producer.acks=0` or `1` is the same loss as the override, and Kafka Connect REST cannot show it: `GET
/connectors/<n>/config` returns only the connector's own keys, and there is no endpoint for the worker config (the
reason the offset flush interval is documented rather than enforced, (g)). That premise is stated here and is
Decision 5. Broker and topic durability (`min.insync.replicas=1`, replication factor 1,
`unclean.leader.election.enable=true`) make `acks=all` as weak as `acks=1`. On a 4.0.0 broker a topic with
`min.insync.replicas=2` and replication factor 1 accepted `acks=all` writes, so the effective minimum ISR is capped at
the replication factor (review of 325d2825). These settings are readable with the Kafka admin API but not through
Connect REST; under Decision 5 (a) they stay a stated premise about the operator's Kafka.

**A setting changed and reverted before the pass** is closed at the pass. While such a setting was in place, Debezium
could have skipped rows committed before C, and those rows would be in neither stream. The rows that matter are the
ones Debezium processes between Prepare and the pass: by the pass, every row committed before C has been processed.
Anything earlier is Debezium's own history from before the cutover began. Kafka Connect restarts a task on every
config update, and each task start opens a new replication connection, so a new walsender holds Debezium's slot.

The review of 14aa40ae checked this on Kafka 4.0.0 and Debezium 3.2.4: `active_pid` of the `debezium` slot was 179;
after a `PUT` of `errors.tolerance=all` followed straight away by a revert `PUT`, it was 202; with `all` held for 6 s,
217; after the revert, 232. Every config change, the immediate revert included, changed the walsender.

The walsender's identity is `(pid, backend_start)` from `pg_stat_replication` (or `pg_stat_activity`) joined on the
slot's `active_pid`. `backend_start` makes it unique across OS pid reuse: a reused pid belongs to a backend that
started later. The reads are ordered so that no change can fall between them:

1. **At Prepare, before the lock:** read the identity (I1), then the redacted config and the preflight refusals on
   it, then the identity again (I2). I1 ≠ I2 is `connector_changed` (the task restarted while the config was being
   read: start over). No active walsender on Debezium's slot at either read is `connector_not_streaming` (new): a
   FAILED or PAUSED task, or one between restarts, has no identity to compare, and the fix is to resume it and
   re-run.
2. **At the pass**, after the wait condition holds: read the identity (I3), then the live config, then the identity
   again (I4). The pass is accepted only if I1 = I3 = I4, the config equals Prepare's and passes the preflight
   refusals. Anything else is `connector_changed`; no active walsender is `connector_not_streaming`.

A config that was changed and reverted between the two config reads at Prepare and the pass restarted the task, so
I3 or I4 differs from I1. A change applied between the identity read and the config read in the same step is caught
by the second identity read of that step. Kafka Connect's task restart is what makes this an interval check, not a
sample: the identity proves the backend ran without a break from I1 to I4.

A restart for any other reason (a rebalance, a network blip) is refused too: fail closed, and the fix is to start the
cutover over. Debezium is untouched at that point. A guard (`cutover-no-restart-before-pass`) and harness cases
enforce this: set tolerance to `all`, send an oversized row before C, revert, and expect a refusal; and the same
sequence run between the first identity read and the config read at Prepare, through a test hook.

**The start condition.** Conduit's pipeline starts only after Debezium is STOPPED with no task and Debezium's slot has
no walsender. The overlap is safe only if the two writers do not interleave. If they did, a consumer could read
Conduit's v3 of a key and then Debezium's late v2, and finish at v2. Once Debezium's task is gone, Kafka Connect has
closed its producer, so it writes nothing more. In the premise (e) run, Debezium's last record had the final offset's
`lsn` and `txId`. A record whose send failed at that close is simply not written, which removes a duplicate and loses
nothing: it is after C. Conduit's copies then follow Debezium's records. A consumer sees an ordinary replay: a key can
step back to an older value during the duplicate window, then converges. This is the same as any at-least-once restart,
and per-key order within each writer is kept (invariant 4). A PAUSED connector is not stopped: its task still exists and
can resume. The check that refuses two writers (`connector_running`, guard `cutover-no-two-writers`) runs right before
the pipeline start and on every re-run.

**The scope check.** It runs once, after Debezium is observed stopped, and before `handed_off`:

- the live connector config (Kafka Connect serves it for a STOPPED connector; checked on 4.0.0 in #3591 round 8),
  redacted, equals the config redacted at Prepare (`changedConfigKeys`);
- Debezium's publication still holds exactly the journalled tables (`CheckCapturedTables`).

A difference is refused with `connector_changed` or `tables_not_captured`, and the pipeline is not written. Nothing
is lost when it fails: Conduit's slot holds everything after C, and Debezium's slot holds everything after O. The
fix is to resume Debezium, reset (drop Conduit's slot and publication and the journal), and run the cutover again.

This check is about scope. It does not guard against loss. A permanent change between Prepare and the stop means the
pipeline Conduit would run was translated from a stale config. A table added to Debezium would stop being captured
at the handoff. A table removed from Debezium would be exported by Conduit, which is an exposure. A change that is
reverted before the stop passes this check, and that is correct: premise (e) shows such a change costs duplicates
only. It no longer needs the publication identity of Debezium's publication or a check before the stop. The
walsender identity is still recorded at Prepare, but it is compared once, at the pass (above), not across the stop.

**Cutover markers** (`--emit-cutover-marker`, opt-in as before). While waiting, the CLI runs
`SELECT pg_logical_emit_message(true, 'conduit.migrate.cutover', <journal id>)` once per poll until the wait passes.
The prefix is the parent doc's (Q3, "Pipelines the CLI writes"), so the exclude-list guidance and Conduit's own
pipeline use one name. In Debezium's `message.prefix.exclude.list`, which is a list of regular expressions, write it
as `conduit\.migrate\.cutover`. The message is transactional (`true`), not the parent doc's `false`, because `true`
is what premise (c) measured; the parent doc's Q3 is amended to match. `pg_logical_emit_message` is executable by
PUBLIC on PG 16.16 (`proacl` NULL; a plain `LOGIN` role ran it in the review of def34727). A managed provider may
revoke it, so a failed marker call is the coded error `cutover_marker_failed`, never a timeout. Premise (c) shows
what it takes:

- **Debezium has `heartbeat.interval.ms` > 0:** one marker is enough. If the prefix is in Debezium's
  `message.prefix.exclude.list`, nothing shows up in Kafka. Otherwise each marker is one record in
  `<topic.prefix>.message`, and the CLI's report counts them.
- **No heartbeat:** two markers are needed, and the prefix must not be excluded. Debezium's `lsn_commit` only
  appears in the offset of the record after a commit.
- **Excluded prefix and no heartbeat:** markers cannot end the wait. The flag is refused before anything changes,
  with `cutover_marker_unsupported`.

`decoderbufs` has no logical messages and gets the same refusal. Conduit's own pipeline skips the prefix, as in
"Pipelines the CLI writes". Without the flag, an idle database ends in `cutover_timeout` with Debezium untouched, as
today. The fix text names the flag, `heartbeat.action.query` on a captured table, and two separate transactions on a
captured table.

**What the report says about duplicates.** The journal and `--json` report record C, O (`lsn`, `lsn_commit`,
`txId`) and the commit LSN of transaction `O.txId` as Conduit's stream delivers it. Every duplicate has a commit LSN in
`[C, commit of O.txId]`. A Conduit record outside that range is not a duplicate. Inside it, a record is a duplicate
only if Debezium wrote the same **event**. The identity of an event is (topic, `source.lsn`, record key, `op`).
`source.lsn` and `txId` alone are not enough. An UPDATE that changes the primary key gives a delete and a create with
the same `source.lsn` and `txId` (review of def34727: key 5 `op d` and key 1005 `op c`, both at lsn 31974736 in
txId 918). A rule on `(source.lsn, txId)` keeps the delete and drops the create, so the row is gone. A multi-table
TRUNCATE is one WAL record, and Debezium emits one `op t` event per table when truncates are captured, so the topic is
part of the identity. Debezium's default `skipped.operations` is `t`: by default it emits no truncate events at all
(review of 14aa40ae: no `op t` on either topic after `truncate orders, other`, and a later insert was delivered). The
harness TRUNCATE case therefore sets `skipped.operations=none`, or it tests nothing. Without the `op`,
this is `20261012-debezium-compatible-output.md`'s `(source.lsn, key)` (its "Position compatibility" and "Rollback of
a cutover" paragraphs). With the `op` and the topic it is per event.

- **Tombstones.** A tombstone has a key and no value, so no `source` block. It belongs to the delete immediately
  before it with the same topic and key, and it is a duplicate exactly when that delete is. A consumer keeps or drops
  the pair together, never a tombstone on its own.
- **Plain OpenCDC output** (the Debezium-compatible mode off) carries no `source.lsn`, so its records cannot be
  matched with Debezium's. Its consumers need an idempotent apply: upsert and delete by key. That converges because
  Conduit's copies come after Debezium's last record (the start condition). The alternative is to run the cutover
  pipeline in Debezium-compatible mode, which a consumer of Debezium's topics needs anyway so that the format stays
  the same at the handoff.

**An LSN threshold alone is not a safe dedupe rule.** In the premise (e) run, 55 of the 137 Conduit records with a
commit LSN at or below O's `lsn_commit` were not in Kafka, because Debezium had skipped them while its include list was
narrowed. A consumer that dropped everything at or below O would have lost all 55. Dropping at O's `lsn_commit` also
misses duplicates: Debezium's last record (transaction `O.txId`) commits after O's `lsn_commit`. The CLI therefore
reports the range and the rule, and never filters or flags records itself (see Alternatives).

### What changes against the current design

| Area | Current design (#3591 head 534d20ef) | Overlap |
| --- | --- | --- |
| Start position | Debezium's Lc via `logrepl.import.debeziumOffset`; skip ≤ Lc | C; no import setting, no skip rule (what `--without-import` did) |
| Delivery at the seam | exactly once, if Debezium delivered all of (C, Lc] | at least once; duplicates in (C, Debezium's last write] |
| Debezium after C | must be watched until the stop: config, pid, state, slot, publication identity | irrelevant to loss after the pass; one restart check at the pass, one scope check after the stop |
| Who stops Debezium | only this run's own `PUT /stop` (`connector_unchecked` otherwise) | the CLI or the operator, any time after the wait |
| Stop wait | `stopWatch`, 100 ms polls, 10 guards | STOPPED with no task and slot inactive, then the scope check |
| `--without-import` | fallback after `identity_mismatch` | removed: it is the only mode |
| `identity_ahead` (F_stop > Lc) | warning; rollback waits for Conduit to pass F_stop | gone: nothing is skipped, so there is no F_stop to pass |
| Rollback to Debezium | needs Conduit's durable progress ≥ F_stop (R5) | stop Conduit, resume Debezium; it re-delivers from O (duplicates only) |
| Accepted residuals for DeVaris | two (a change-and-back before the PUT; a sequence between two polls) | none for loss; the duplicate window is the accepted cost; the worker-level `producer.acks` is closed by Decision 5 (a): the connector override is required; broker-side durability stays a stated premise |

## Premises, verified on a real stack

Stack: compose project `ovl-dbz`, ports bound to random loopback ports, torn down at the end. Images:
`quay.io/debezium/postgres:16` (`PostgreSQL 16.16 (Debian 16.16-1.pgdg12+1) on aarch64-unknown-linux-gnu`),
`apache/kafka:4.0.0`, `quay.io/debezium/connect:3.2.4.Final` (`GET /` →
`{"version":"4.0.0","commit":"985bc99521dd22bb"}`, `GET /connector-plugins` →
`io.debezium.connector.postgresql.PostgresConnector` `3.2.4.Final`). Connector: `plugin.name=pgoutput`,
`publication.autocreate.mode=filtered`, `table.include.list=public.orders,public.other`, `snapshot.mode=no_data`. Offset
flush 1 s unless stated. Commands were run with `psql` inside the Postgres container and `curl` against the worker. The
LSNs below are from those runs.

### (a) Which transactions the new slot gets: verified

Postgres decodes a transaction at its commit record. A slot skips every transaction whose commit record starts before
the slot's start point (`SnapBuildXactNeedsSkip`, `src/backend/replication/logical/snapbuild.c` in PG 16; the
header comment of that file describes the BUILDING → FULL_SNAPSHOT → CONSISTENT states). The protocol docs define
`consistent_point` as "the WAL location at which the slot became consistent. This is the earliest location from
which streaming can start on this replication slot" (PG 16, "Streaming Replication Protocol",
`CREATE_REPLICATION_SLOT`). Slot creation waits for every transaction that holds an xid while it builds its snapshot,
including one that took its xid after creation started (Y below). A transaction that takes its first xid later is
decoded in full. So C never splits a transaction: one that commits before C is not in the slot at all, and one that
commits at or after C is in it with every change.

Test: a `test_decoding` reference slot was created first, to see every commit. Three transactions ran on `orders`
(in `ovl_a_pub`):

- X, which inserted (and so had an xid) before creation started and committed 4 s later;
- Y, which took its xid 1 s after creation started and committed at about 7 s;
- Z, which ran `BEGIN; SELECT 1` before creation, slept 8 s, then inserted and committed.

Then `SELECT lsn FROM pg_create_logical_replication_slot('ovl_a','pgoutput')`:

```text
create start 04:10:50.482305
C=0/1A4A320
create end   04:10:57.748181          -- waited for X and for Y
reference: X COMMIT 737 at 0/1A4A280, Y COMMIT 738 at 0/1A4A2E8, Z insert at 0/1A4A320, Z COMMIT 739 at 0/1A4A3E0
new slot (pg_logical_slot_peek_binary_changes, pgoutput): B/R/I(Z)/C at 0/1A4A320..0/1A4A3E0, then 'after-all'
```

X and Y (committed before C) are absent. Z, which opened its transaction before creation but took its first xid
after C, is decoded in full, and so is everything after. C is the end of Y's commit record. `snapshot` semantics do not
matter here: the cutover uses no exported snapshot, because Debezium already covers everything before C.
Prepared transactions also hold an xid, so they block creation too (`slot_create_blocked`, #3584).

The review of def34727 confirmed this on the same images with `max_prepared_transactions=10` and
`logical_decoding_work_mem=64kB`. Creation (8.6 s) waited for three transactions, all committed before
C = 0/1B79DA0, and none of them is in the slot:

- a subtransaction that took its xid inside a `SAVEPOINT` (xid 753);
- a prepared transaction committed with `COMMIT PREPARED` 9 s later (xid 752);
- a 3000-row transaction spilled to disk (xid 755).

A 3000-row transaction that began before creation and took its first xid after C (C = 0/1D76A70) was decoded in full:
`B 1, R 1, I 3000, C 1`, from 0/1D76E28 to 0/1E71848.

**Neither side streams in-progress transactions.** This matters: with streaming, a slot sends chunks of in-progress
and later-aborted transactions, and the two slots would no longer see the same committed transactions in the same
order. Debezium 3.2.4's walsender runs `START_REPLICATION SLOT … LOGICAL … ("proto_version" '1',
"publication_names" …, "messages" 'true')`. Under the 64 kB work memory, `pg_stat_replication_slots` showed
`spill_txns 4, stream_txns 0` for Debezium's slot. Conduit's connector also sends `proto_version '1'` with no
`streaming` option (`conduit-connector-postgres` `source/logrepl/internal/subscription.go:821`). Both slots therefore
decode a large transaction at its commit. Row 8 adds a test that fails if Conduit ever requests `proto_version` ≥ 2
with `streaming`, and a preflight that refuses a Debezium configured to stream, if a later Debezium version can.

### (b) Debezium's offset proves delivery before C: verified

**What the fields mean** (observed): after one transaction t1, the committed offset was
`{lsn_proc: 0/1A8CCE8, lsn: 0/1A8CCE8, txId: 755}`, with no `lsn_commit`. After t2, it was
`{lsn_commit: 0/1A8CD98, lsn: 0/1A8CD98, txId: 756}`, where 0/1A8CD98 was `pg_current_wal_lsn()` right after t1
committed. So `lsn_commit` in a committed offset is the end of the last transaction whose COMMIT Debezium processed
before the record that carries the offset, and `lsn` is that record's change LSN.

**Why `lsn_commit` ≥ C is the right test.** C is a record boundary. A transaction that committed before C therefore
has a commit end ≤ C. Debezium handles transactions in commit order. An offset with `lsn_commit` ≥ C belongs to a
record that came after a transaction ending at or past C, so every transaction that committed before C came earlier.
Kafka Connect commits a source offset only when that record, and every record before it in the same source
partition, has been acknowledged by the producer: `SubmittedRecords`, KAFKA-12226, Kafka 3.0. Debezium Postgres has
one source partition, `{"server": <topic.prefix>}`. `lsn` is not the right test: it can pass C in the middle of a
transaction. `lsn_proc` is not either, because it moves with `lsn`. Heartbeat records carry the current offset too:
they can move `lsn_commit` to a COMMIT already processed (seen in (c), `messageType: COMMIT`), never past one.

**Marker test.** `MARKER-b` was inserted into `orders` and committed (`pg_current_wal_lsn()` 0/1A8D950). Then
Conduit's slot was created, with C = 0/1A8D9C0. Debezium's `lsn_commit` was still 0/1A8CD98. Two more transactions
followed, and `lsn_commit` reached 0/1A8DA78 ≥ C after 3 s. The topic `ovl.public.orders` then held
`{"id":8,"v":"MARKER-b"}`. The offsets topic (`dbz_e2e_offsets`, `kafka-console-consumer.sh --property
print.key=true`) held the same value as `GET /connectors/dbz/offsets`:
`["dbz",{"server":"ovl"}] {"lsn_proc":27843192,"lsn_commit":27843192,"lsn":27843192,"txId":760,...}`
(27843192 = 0x1A8DA78).

**Negative test: the offset does not pass a record that was not flushed.** The topic `ovl.public.other` was created
with `max.message.bytes=300`. A 2 kB row went into `other` (commit at 0/1A93D90), then three rows into `orders`.
Results:

- The task FAILED: `Unrecoverable exception from producer send callback … RecordTooLargeException`.
- Two of the later `orders` rows were in Kafka.
- The committed offset stayed at `lsn_commit` 0/1A8DA78, before the failed record.

After the topic limit was raised and the task restarted, Debezium re-sent from that offset. `behind-blocked-1` and
`-2` are in the topic twice. A wait on a C between those positions would have timed out, not passed.

**The proof holds only under the defaults** `errors.tolerance=none` and
`event.processing.failure.handling.mode=fail`. The review of def34727 re-ran the oversized-record test with
`errors.tolerance=all` (plus `errors.log.enable=true` and `errors.deadletterqueue.topic.name=rr_dlq`):

- the 2 kB row went into `other` (commit 0/1E71A20), then C = 0/1E71A58, then three commits to `orders`;
- the worker logged `failed to send record to ovl.public.other: RecordTooLargeException`, and the task stayed
  RUNNING;
- `lsn_commit` 0x1E71BC8 ≥ C, and Debezium's slot `confirmed_flush_lsn` 0/1E71BC8 ≥ C;
- `ovl.public.other:0:0`, so the row is not in Kafka, and there was no `rr_dlq` topic: Kafka Connect's DLQ applies to
  sink connectors only.

Both legs passed and the row is in neither stream. `event.processing.failure.handling.mode=warn|skip` is the same
case by Debezium's documented behaviour (the event is skipped and the offset advances). **That case was reasoned, not
run.** The harness row runs both and expects the preflight refusal. The refusals are under "Preflight refusals".

**The proof also needs `acks=all`** (`-1`) on Debezium's producer. "Acknowledged by the producer" above means the send
callback ran without an error, and under `acks=0` it runs as soon as the record is sent. The review of 14aa40ae ran
the oversized-record test again with `producer.override.acks=0` and no `errors.*` keys (`errors.tolerance = none` in
the worker log; the log also showed `producer.override.acks = 0` and `acks = 0`):

- `ovl.public.other` created with `max.message.bytes=300`; the connector started with the override;
- a 2 kB row into `other` (`pg_current_wal_lsn()` 0/15FD830), then C = 0/15FE1C8, then four commits to `orders`;
- offset `{"lsn_proc":23330400,"lsn_commit":23330400,"lsn":23330400,"txId":750}` (0x163FE60 ≥ C), and Debezium's slot
  `confirmed_flush_lsn` 0/163FE60 ≥ C;
- the connector and task RUNNING, nothing logged for the dropped record, and `ovl.public.other:0:0`.

Both legs passed and the row is in neither stream, under the default `errors.tolerance`. The other producer settings
are covered under "Producer settings".

**Flush interval against records.** Offsets are committed every `offset.flush.interval.ms`, not per record. The
wait took 1.3 to 2.0 s at 1 s and 40.9 to 50.9 s at 60 s (g). A heartbeat record is an ordinary record whose offset
follows the same rule.

### (c) The wait terminates: verified, with a requirement

Each case created a fresh slot `ovl_c` and polled the offset for 20 to 25 s:

| Case | Debezium config | Action after C | Result | Kafka |
| --- | --- | --- | --- | --- |
| A | `heartbeat.interval.ms=1000` | 20 commits to an unpublished table | timeout; `lsn_commit` stayed at the last captured commit 0/1A93FD0 < C 0/1A94058 | — |
| B | heartbeat 1000 | one `pg_logical_emit_message(true,'conduit-cutover','m1')` | passed in 2 s (`lsn_commit` 0/1A95038) | 1 record in `ovl.message` |
| C | heartbeat 1000, `message.prefix.exclude.list=conduit-cutover` | one message | passed in 2 s | no record (count stayed 1) |
| D1 | no heartbeat | one message | timeout (`lsn_commit` 0/1A95120 < C 0/1A95240) | 1 record |
| D2 | no heartbeat | two messages | passed in 1 s | 2 records |

Case A also shows that heartbeats never move `lsn_commit` past a commit Debezium has not processed. PG 15+ skips
empty transactions, so a busy but uncaptured database does not move it either. `pg_logical_emit_message` can be
executed by a non-superuser `LOGIN REPLICATION` role on PG 16.16
(`has_function_privilege('repl','pg_logical_emit_message(boolean,text,text)','execute')` → `t`). The requirement is
the marker rule in "Cutover markers" above. Without markers, the operator needs two captured transactions after C,
or one and a heartbeat.

### (d) Table-set checks from rounds 1 to 7

These are about which tables, not when. They all stay:

- `ResolveTables` and the Debezium filter model: Java trim (round 4), case-insensitive matching, the refusal of
  character-class syntax (round 3), list-set-without-pattern (round 5), partitioned tables (round 5), dotted names
  keyed by `(schema, name)` (round 7);
- `CheckCapturedTables` against Debezium's publication in every mode (round 6);
- Conduit's publication identity, checked by the connector at `Open` (#3584). A DROP and re-add on **Conduit's**
  publication between C and `Open` would hide those changes from Conduit's slot (historic catalog), and nothing else
  would deliver them;
- `connectrest.CheckName` (round 2).

They are what makes Conduit's publication cover exactly Debezium's tables. Without them, a table could be missing
from Conduit's slot, which is loss whatever the handoff.

Changed: round 7's re-check of what Debezium captures, before and after the stop. It becomes the single scope check
after the stop, and it drops the identity of **Debezium's** publication. A DROP and re-add there after C is now
harmless, because Conduit's slot has the changes.

Reduced to one comparison at the pass: round 8's live config and round 9's walsender pid, now the identity
`(pid, backend_start)` read around each config read (above). Deleted with no
replacement: the rest of rounds 8 to 11 (the live config compared before the stop, `connector_unchecked`,
`stopRequested`, the stop watch).

Changes to Debezium **before** C stay out of scope, as round 7 said for "a drop and re-add before Prepare". A gap that
Debezium makes before C would exist without the migration, and the overlap neither causes nor hides it.

### (e) Debezium changes after C cause duplicates only: verified

Run: a writer committed one row to `orders` every 100 ms. Then:

1. Conduit's slot was created: C = 0/1A9B558.
2. The wait passed after 2.02 s.
3. `table.include.list` was narrowed to `public.other`. Debezium's filtered publication became `other` only.
4. `MARKER-e` was inserted into `orders`.
5. After 3 s the include list was put back (publication `orders,other`).
6. `PUT /stop`: STOPPED with no task 0.49 s later, 14.6 s after C. Final offset `lsn_commit` 0/1AA64F8, `txId` 1040.

Conduit's slot (`pg_logical_slot_peek_binary_changes`, pgoutput, `conduit_pub`) was then compared with the topic
and the table:

```text
db rows 254 | kafka (Debezium) distinct 192 | conduit slot rows 146
LOST (in neither): 0
duplicates (in both): 83
MARKER-e in kafka: False | in conduit slot: True
rows committed before C (not in conduit slot): 108 | missing from kafka: 0
conduit rows with commit end <= O.lsn_commit: 137 | of those NOT in kafka: 55
conduit rows with commit end > O.lsn_commit: 9 | of those in kafka: 1   (w-245, txId 1040, lsn = O.lsn)
```

Under the current design this sequence loses `MARKER-e` and the 54 other rows: the import skips them all, because
they are at or below Lc. Under overlap, Conduit delivers them. What a change to Debezium after C can still cause:

- **More or fewer duplicates.** Changes Debezium skipped are delivered once, by Conduit only, after Debezium's later
  records. A consumer of Debezium's topic sees them late, never missing.
- **Duplicates somewhere else.** A changed `topic.prefix`, routing transform or converter sends Debezium's copies of
  (C, stop] to other topics or in another shape.
- **A burst of snapshot reads.** For example, `snapshot.mode=always` and a restart make Debezium re-read whole
  tables. These are duplicates, as with any re-snapshot.
- **A refused handoff.** A change still in place at the stop fails the scope check. Nothing is lost; see above.
- **No way back.** If Debezium's slot is dropped, or `slot.drop.on.stop` is set by hand, rollback is impossible.
  Forward is not affected. `--check-rollback` reports `rollback_check_slot_lost`.

### (f) Crash safety on Conduit's side

Reasoned, and carried from the merged #3584 tests (`TestPrepare_KillMinus9_DuringSlotCreate`,
`TestJournal_KillMidWrite`, the adoption table tests). It was not re-run for this document.

| Crash point | Re-run |
| --- | --- |
| before or during `CREATE_REPLICATION_SLOT` | adoption at `creating_slot` (#3584): create, adopt, or `slot_create_blocked`; never terminates a walsender |
| after creation, before C is journalled | adopt: C is the slot's `confirmed_flush_lsn`, which nothing has consumed (guard `cutover-slot-must-be-at-c`) |
| `waiting` | poll again; F_c = C required |
| after the pass, before `waited` | poll again. Offsets do not go backwards unless an operator resets them (Kafka 3.6+ `DELETE/PATCH .../offsets` on a stopped connector). A reset turns the re-run into `cutover_timeout`: fail closed |
| `handing_off` (PUT sent or not) | any STOPPED with no task is accepted, whoever stopped it: the stop is no longer evidence of anything. RUNNING: stop it again with `--stop-connector`, or wait. PAUSED or FAILED: wait, then `stop_timeout` |
| after `handed_off` | as today's rows for `stopped` and later, minus the Lc rules: position empty means F_c = C; non-empty means the pipeline has delivered |

**Required crash tests, release-blocking.** The reasoning above is not enough, because #3584 named
`TestPrepare_KillMinus9_DuringSlotCreate` for its crash point. Each crash point below gets a named `kill -9` test, in
addition to the random-instant test. Each test passes the **union check**: no committed row is missing from both
Debezium's topic and Conduit's output, every row before C is in the topic, Conduit's output holds every row after C,
and the dedupe rule from "What the report says about duplicates" drops 0 rows that are not in the topic. Rows 5a, 5b
and 6 do not merge without the tests for their steps:

| Test | Crash point | Row |
| --- | --- | --- |
| `TestCutover_KillMinus9_AfterSlotCreatedBeforeCJournalled` | `CREATE_REPLICATION_SLOT` returned, C not journalled: adopt, slot unconsumed | 5a |
| `TestCutover_KillMinus9_AfterPassBeforeWaited` | the wait passed, `waited` not journalled | 5a |
| `TestCutover_KillMinus9_HandingOffBeforeStop` | `handing_off` journalled, `PUT /stop` not sent | 5a |
| `TestCutover_KillMinus9_HandingOffAfterStop` | `PUT /stop` sent, STOPPED not yet observed | 5a |
| `TestCutover_KillMinus9_AfterHandedOffBeforePipelineWritten` | `handed_off` journalled, no pipeline | 5b |
| `TestCutover_KillMinus9_AfterPipelineWrittenBeforeStart` | pipeline written, not started | 5b |
| `TestCutover_KillMinus9_AfterStartBeforeFirstAck` | started, position empty: F_c = C | 6 |
| `TestCutover_KillMinus9_ConnectWorkerBetweenPassAndStop` | the Kafka Connect worker is killed between the pass and the stop: duplicates only, and Conduit still starts only after STOPPED with no task | 5a |

**Slot leaks.** A cutover abandoned before the pipeline starts leaves Conduit's slot holding WAL from C. This is the
same as today. The leak is visible (below), it is never silently recreated (`slot_unowned` without a journal), and it
is removed with the manual reset in the runbook. A Conduit slot dropped by someone after C, before the pipeline
starts, is `slot_missing` at the start. Debezium's slot still holds everything from O, so the fix is to resume
Debezium and start over.

**The journal shrinks.** These fields go: `debezium.stopMethod`, `stopRequested`, Debezium's
`publicationIdentity`, `flushAtWait`, and the `stopped` observation with F_stop and R_stop. These stay or are added:
the redacted config and Debezium's walsender identity `(pid, backend_start)` (both from Prepare, compared at the
pass), `waited` (offset and
slot flush seen), `handedOff` (O, F_stop for the
rollback check), and the duplicate range. The format is still 1, because no journal has been released.

### (g) The duplicate window: measured

A writer committed about 9 transactions/s (`pg_sleep(0.1)` between commits). Each run created a slot, waited, sent
`PUT /stop` as soon as the wait passed, and counted the rows in both the topic and Conduit's slot:

| Offset flush | Run | C to wait passed | PUT to STOPPED, no task | Duplicates | Lost |
| --- | --- | --- | --- | --- | --- |
| 1 s | a1 / a2 / a3 | 1.31 / 1.99 / 2.03 s | 0.94 / 0.68 / 0.71 s | 16 / 20 / 21 | 0 |
| 60 s (Kafka default) | b1 / b2 / b3 | 40.89 / 50.88 / 50.88 s | 0.42 / 1.09 / 1.00 s | 386 / 487 / 488 | 0 |

The window is about `offset.flush.interval.ms + poll + stop`, at most about 62 s with Kafka's defaults. Duplicates
scale with the commit rate in that window. The cutover cannot shorten it: Kafka Connect has no "commit offsets now"
call. Stopping Debezium later only widens it. The interval is documented, not required. It is a worker setting that
Kafka Connect REST does not expose, so the CLI can neither read nor enforce it, and duplicates are not loss. The
runbook's cutover step says to lower it before a cutover to shrink the window. `--dry-run` and the report state the
expected window from the measured wait.

The window can be bounded and reported (above), but not flagged safely by LSN alone (e). The report gives the range
`[C, commit of O.txId]` and the per-event rule. A consumer that wants no duplicates dedupes inside that range on
(topic, `source.lsn`, key, `op`), with tombstones following their delete.

### The same exposure elsewhere

The `errors.tolerance=all` gap (B1 of the review of def34727) and the `acks=0` gap (B3 of the review of 14aa40ae) are
not new with the overlap:

- **The no-overlap design and #3591 (unmerged)** used the same two wait legs and had no check of
  `errors.tolerance` or the failure mode. The parent doc only warns, with `lossy_source_config`. So they had the same
  gap, and a wider one: their import also skipped every row in (C, Lc] that Debezium had skipped after C.
- **#3584 (merged)** creates the publication and the slot and makes no delivery claim. It is not exposed. No CLI
  surface reaches it yet.
- **The shipped connector setting `logrepl.import.debeziumOffset`** (`conduit-connector-postgres`, since v0.15.0,
  pinned v0.24.1) is exposed. It skips everything at or below the imported offset and sees only the offset, never
  the Kafka Connect config. An offset taken while `errors.tolerance=all` or a skipping failure mode was in effect
  turns a row Debezium skipped into a permanent gap: a re-snapshot would have recovered it, the import does not. No
  CLI path writes the setting today, but a user can set it by hand. Tracked in `ConduitIO/conduit-connector-postgres#501`:
  at minimum the connector docs and the `--dry-run` path must refuse or flag it, because the connector cannot check it
  itself. The `acks=0` case (premise b) applies to that setting too and is to be added to #501.

## Alternatives considered

1. **No overlap: start at Lc with the offset import (the current design, #3591).** Exactly once at the seam. It
   lost because its correctness depends on Debezium's state between C and the stop. After ten Tier 1 verdicts
   and about 5.1k lines, it still had a measured residual for DeVaris (#3591 round 11). Every new Debezium or Kafka
   Connect
   behaviour (a rebalance, a REST call between two polls, a new connector state) can reopen it. Overlap removes that
   dependency and pays for it with a duplicate window that has already been measured.
2. **Overlap, with Conduit flagging or dropping duplicates itself.** The connector would mark records whose commit LSN
   is at or below O. Rejected: (e) shows that an LSN threshold drops changes Debezium skipped, which is loss, and
   misses Debezium's last transaction. A correct filter needs Debezium's topic contents, which turns the cutover into
   a Kafka consumer. It can be revisited as an opt-in processor once someone asks. The reported range and rule give
   consumers what they need now.
3. **Overlap with an exported snapshot (`CREATE_REPLICATION_SLOT … EXPORT_SNAPSHOT`) to backfill before C.** Not
   needed. Debezium already delivered everything before C, and a snapshot would add a large duplicate set.
4. **Pause Debezium instead of stopping it.** Rejected: a PAUSED task can resume at any moment and interleave with
   Conduit's writes.

## Failure modes

| Failure | Effect | Detection | Response |
| --- | --- | --- | --- |
| Idle database, no markers | wait never passes | `cutover_timeout`, Debezium untouched | the fix text: markers, heartbeat query, or two commits |
| Debezium stopped or paused before the pass | wait never passes | `cutover_timeout` | resume Debezium; nothing lost |
| Producer cannot write a record, `errors.tolerance=none` (b, negative test) | offset stops before it | `cutover_timeout`; the connector FAILED | fix Debezium; the wait resumes |
| Producer, converter or SMT failure under `errors.tolerance=all` (reproduced in the review of def34727) | the record is skipped and the offset passes it; a pre-C row is in neither stream | prevented: `failure_skips_records` at preflight and in the scope check | set `errors.tolerance=none` |
| Debezium `event.processing.failure.handling.mode=warn\|skip` (reasoned, not run) | the event is skipped and the offset advances | prevented: `failure_skips_records` at preflight and in the scope check | set `fail` |
| `producer.override.acks=0` or `1` (reproduced for `0` in the review of 14aa40ae, with `errors.tolerance=none`) | the producer reports a record sent that the broker dropped or may lose; the offset passes it; a pre-C row is in neither stream, nothing logged | prevented: `failure_skips_records` at preflight, at the pass and in the scope check | set `producer.override.acks=all` |
| Worker-level `producer.acks=0` or `1`, no connector override | same as above | not visible over Connect REST, so a connector without `producer.override.acks=all` is refused with `failure_skips_records` (Decision 5 (a)) | add `producer.override.acks=all` |
| A skipping setting (any of the above) changed and reverted between Prepare and the pass | pre-C rows skipped in that interval are in neither stream | at the pass: config equal to Prepare's and the walsender identity `(pid, backend_start)` unchanged across both reads at Prepare and both at the pass, otherwise `connector_changed` | start over |
| Debezium's slot has no active walsender at Prepare or at the pass (task FAILED, PAUSED or restarting) | no identity to compare | `connector_not_streaming` | resume Debezium and re-run |
| `flush.lsn.source=false` or a non-default `lsn.flush.mode` | the second leg never passes or proves nothing | `lsn_flush_mode_unsupported` at preflight | use the default |
| Marker call denied (managed provider revoked `pg_logical_emit_message`) | no marker | `cutover_marker_failed` | grant it, or commit two captured transactions |
| Debezium narrowed, widened or reverted after C | duplicates only (e) | — | none needed |
| Debezium's scope permanently changed by the stop | stale translation, or a table dropped or exposed | scope check: `connector_changed` / `tables_not_captured` | resume Debezium, reset, re-run |
| Debezium resumed after `handed_off` | two writers, interleaving | `connector_running` before the start and on every re-run | stop it; the cutover continues |
| Debezium resumed after Conduit started | two writers | not prevented, as today; `--check-rollback` reports `two_writers` | operator error; the runbook says to stop Conduit first |
| Offsets reset by hand after the pass | none: the pass is in the past | — | — |
| Conduit's slot dropped before the start | gap after C | `slot_missing` at `Open`; pipeline not started | resume Debezium (its slot holds from O); start over |
| Conduit's publication DROP and re-add after C | changes hidden from Conduit's slot | publication identity at `Open` (#3584) | reset and start over while Debezium runs |
| Debezium's slot dropped after the pass | rollback impossible; forward fine | `--check-rollback`: `slot_lost` | go forward |
| CLI killed anywhere | see (f) | journal step | re-run |
| WAL retention: two slots hold WAL for the window | disk | slot lag (below) | the window is about a minute; an abandoned cutover is reset by the runbook |

## Upgrade and rollback

- **Upgrade.** None: neither the CLI cutover nor the journal has been released. Journal format 1 changes shape
  before its first release.
- **Connector.** No change. The connector keeps `logrepl.import.debeziumOffset` (shipped since v0.15.0). The
  cutover stops writing it. Whether `--import-offset` stays a CLI mode outside `--cutover` is a scope question for
  DeVaris (below). Removing the connector setting would follow the two-minor deprecation policy.
- **Rolling this design back** means going back to #3591, which stays open with `do-not-merge` for reference.
- **Going back to Debezium after a cutover** gets simpler. Stop Conduit's pipeline and wait for STOPPED, then resume
  Debezium. It re-delivers from O; everything after O that Conduit delivered arrives again (duplicates). R5
  (Conduit's progress ≥ F_stop) and `rollback_check_conduit_behind` go away, because nothing was skipped. The checks
  on Debezium's slot (lost, moved), two writers, and the connector state stay.

## Observability

- `--json` progress events per step: `waiting` (with C, Debezium's `lsn_commit` and slot flush, markers sent),
  `waited`, `handing_off` (who stopped Debezium: `cli` or `operator`), `handed_off` (O), `started`.
- The final report: C, O, the duplicate range `[C, commit of O.txId]`, the dedupe rule, the wait and stop durations,
  and the number of markers written to `<topic.prefix>.message`.
- Slot lag for both slots while the cutover runs (`pg_wal_lsn_diff(pg_current_wal_lsn(), confirmed_flush_lsn)`), in
  progress events and in the `cutover_timeout` text.
- The runbook gains a "duplicates after a cutover" entry: symptom (records repeated after the cutover), diagnosis (the
  range in the report), remediation (dedupe on (topic, `source.lsn`, key, `op`) with tombstones following their
  delete, or apply by key, or
accept the replay).

## What happens to #3591

Do not continue that branch. Its body carries ten rounds of findings that no longer apply. Open a new PR from
`main` that cherry-picks the kept parts, and close #3591 when it opens. None of #3591's guards are on `main`, so no
`guardmut-removed:` lines are needed. The ten `cutover-*` guards from #3584 all stay.

**Keep (move into the new PR):**

- `pkg/kcmigrate/connectrest`: `New`, `CheckName` (guard `cutover-connector-name-one-segment`), `Version`, `Status`,
  `Config`, `Stop`. `WaitStopped`, cut down to STOPPED with no task, with any other state ignored until the timeout.
  `Delete` stays for test cleanup only. Tests: `TestClient_RefusesUnsafeConnectorNames`, `TestConnectrest_RealWorker`.
- `debezium.go`:
  - `passed` and `waitForDebezium`, guard `cutover-wait-passes-c`;
  - `currentLc`, `cutoverTimeout` (new fix text with the marker rule), `identityMismatch` for the wait;
  - `checkStopSupported`, guard `cutover-stop-supported`. The CLI's stop still needs Kafka 3.5+;
  - `redactConfig` and `isReference`, guard `cutover-redact-unless-reference`;
  - `changedConfigKeys`, `connectorChanged` (at the pass and after the stop);
  - the walsender pid read in `createSlot` (`debezium.walsenderPid`) and the pid branch of `decideConnectorUnchanged`,
    moved to Prepare before the lock (identity, config, identity), widened to `(pid, backend_start)`, and compared
    once at the pass around the live config read, guard renamed `cutover-no-restart-before-pass`;
  - `checkNoTwoWriters` and `refuseRunning`, guard `cutover-no-two-writers`.

  Tests: `TestPassed`, `TestCheckNoTwoWriters`, `TestCheckStopSupported`, `TestRedactConfig*`,
  `TestCutoverTimeoutMessage_NamesWhatToDo`, `TestPrepare_RefusesAWorkerThatCannotStop`, `TestChangedConfigKeys`.
- The real-Debezium table tests: `TestResolveTables_AgreesWithARealDebezium`,
  `TestCheckCapturedTables_AgreesWithARealDebeziumInEveryMode`, `TestResolveTables_PartitionsAgainstARealDebezium`,
  `TestResolveTables_RefusesWhatDebeziumReadsDifferently`, `TestResolveTables_AcceptedSyntaxAgreesWithARealDebezium`,
  `TestCheckCapturedTables_DottedNamesAgainstARealDebezium`.
- The compose stack, the `cutover-debezium` CI job, and the codes `cutover_timeout`, `identity_mismatch`,
  `stop_timeout`, `stop_unsupported`, `connector_changed`.

**Keep the sequence, flip the assertion.** These #3591 tests drive the operator sequences that lose rows under the
no-overlap design. Under overlap each one must complete, or be refused only by the scope check when the change is
left in place. Each must then pass the **union check** from (f), the dedupe-rule part included.

- `TestContinue_ConnectorConfigChangedAndBack_*`;
- `TestContinue_ConfigChangedAndBack_ThenStoppedByHand_*` (now accepted);
- `..._BetweenPrepareAndResume_*`;
- `TestContinue_ResumedChangedAndStoppedByHandDuringItsOwnStop_*` (both the slow and the burst variant);
- `TestContinue_KilledAfterStopRequested_*` and `..._KilledAfterItsOwnStop_*`;
- `TestContinue_PublicationChanged*` (drop and re-add: accepted; drop left in place: refused after the stop);
- `TestContinue_KillMinus9_AtRandomInstants`, with the union check added to every round.

`..._ThenPaused_*` stays a wait that ends in `stop_timeout`. `TestContinue_Flow`,
`TestContinue_IdleTimeout_ThenResumes` (plus marker variants for cases B, C and D2) and
`TestContinue_RestartedAfterStop_Refused` stay as they are.

**Delete:**

- `stopWatch`, `waitOwnStop`, `newStopWatch`, `nextConnector` and `nextSlot`, with their 10 `cutover-stop-wait-*`
  guards and `TestStopWatch`;
- `decideStopAction` and `stoppedNotSeen`, guards `cutover-stopped-only-seen-by-this-run` and
  `cutover-check-only-running`; `TestDecideStopAction`, `TestStopDebezium_RefusesAConnectorItCannotCheck`;
- `connectorUnchecked`, `uncheckedAfterStop`, `uncheckedWith`, `sqlLiteral`, `pidText` and the code
  `connector_unchecked`; `TestConnectorUnchecked_QuotesTheRecoverySQL`;
- the check before the stop in `recheckCaptured` (guard `cutover-recheck-before-stop`), the pid comparison during
  the stop, and the Debezium publication identity in
  `decideCapturedUnchanged` (guard `cutover-debezium-publication-unchanged`).
  `TestStopDebezium_RechecksWhatDebeziumCaptures` goes;
  `TestObserveStopped_RechecksWhatDebeziumCaptured` becomes the scope-check test;
- `checkStopped` and the `identity_ahead` warning (guard `cutover-identity-recheck`), and the code
  `offset_not_importable`; `TestCheckStopped_Table`;
- `checkStopSupportedJournal` and `debezium.stopMethod` (guard `cutover-stop-method-is-stop`),
  `TestStopDebezium_RefusesAJournalledDelete`, `TestContinue_ResumedAtStopping_JournalledDeleteRefused`;
- the `observeStopped` re-poll (guard `cutover-observe-still-stopped`) and
  `TestObserveStopped_RefusesWhatRanAfterTheWait`;
- `testHookAfterStopIssued`, which is kept only if a flipped test still needs it.

Roughly 2.3k of #3591's 5.1k lines go: about 600 of `debezium.go`'s 1160, about 1000 of the 1919-line integration
file, about 600 of `recheck_test.go`'s 687 (`TestStopWatch`, `TestDecideStopAction` and the stop-time recheck tests),
and the `stopMethod`, `stopRequested` and `stopped` fields with their handling in `journal.go`.

## Revised estimate

Same model as the 2026-12-03 estimate: 0.25 agent-day per review round. Tier 1 is at 3 rounds at point for the
overlap rows, 2 to 4 as the range, and the connector row stays at 4. Tier 2 is at 1 round (1 to 2). Merged work (row
4, #3584) and this document are not counted.

| Row | Scope | Tier | Build | Rounds (low/point/high) | Point | Range |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | pg#498 `logrepl.requireExistingSlot` (open; unchanged) | 1 | 0.25 | 2/4/4 | 1.25 | 0.75-1.25 |
| 2 | offset readers, `--dry-run` (now prints the expected duplicate window), codes, `--json` | 2 | 0.75 | 1/1/2 | 1.0 | 1.0-1.25 |
| 3 | Debezium-settings preflight (#3562, in review), minus `config_masked`; `errors.tolerance` and the failure mode become refusals for `--cutover` | 2 | 0.5 | 1/1/2 | 0.75 | 0.75-1.0 |
| 5a | #3591 reworked: the wait, the restart check at the pass, failure-mode refusals, markers, the stop by anyone, the scope check, `handed_off`, the flipped tests, the named `kill -9` tests | 1 | 1.0 | 2/3/4 | 1.75 | 1.5-2.0 |
| 5b | pipeline write and start with no import, durable signal, `start_failed`, `--cutover` wiring | 1 | 0.75 | 2/3/4 | 1.5 | 1.25-1.75 |
| 6 | re-run rules without the Lc rows, `rollback_in_progress`, abandon table | 1 | 0.5 | 2/3/4 | 1.25 | 1.0-1.5 |
| 7 | `--check-rollback` without R5 and `conduit_behind` | 1 | 0.75 | 2/3/4 | 1.5 | 1.25-1.75 |
| 8 | harness: the union-check property test (random changes, stops and kills; a PK-changing update and a multi-table TRUNCATE with `skipped.operations=none` in the window), `errors.tolerance=all`, `event.processing.failure.handling.mode=skip` and `producer.override.acks=0` (oversized pre-C row) refusals including change-and-revert at Prepare and at the pass, no active walsender, the no-streaming test, PG 14-18, markers on and off | 2 | 2.25 | 1/1/2 | 2.5 | 2.5-2.75 |
| 9 | runbook (with the duplicates entry), `conduit.io` docs, `llms.txt`, release notes | 2 | 0.5 | 1/1/2 | 0.75 | 0.75-1.0 |
| | **Total** | | **7.25** | | **12.25** | **10.75-14.25** |

Arithmetic:

- Build: 0.25 + 0.75 + 0.5 + 1.0 + 0.75 + 0.5 + 0.75 + 2.25 + 0.5 = 7.25.
- Review at point: row 1 at 4 × 0.25 = 1.0; rows 5a, 5b, 6 and 7 at 4 × 3 × 0.25 = 3.0; rows 2, 3, 8 and 9 at
  4 × 1 × 0.25 = 1.0. That is 5.0, and 7.25 + 5.0 = 12.25.
- Low: 7.25 + 5 × 2 × 0.25 + 4 × 1 × 0.25 = 7.25 + 2.5 + 1.0 = 10.75.
- High: 7.25 + 5 × 4 × 0.25 + 4 × 2 × 0.25 = 7.25 + 5.0 + 2.0 = 14.25.

**Point estimate: 12.25 agent-days (range 10.75-14.25)**, up 0.5 from def34727 for the failure-mode refusals, the
restart check at the pass and the named crash tests (rows 5a and 8). For comparison, the same rows under the no-overlap
design were 12.5 at point, and that assumed 4 rounds for row 5. Row 5's first half alone has used 10 rounds without
converging. The saving is mostly the open-ended risk: the overlap rows have no window left to close, so a round is more
likely to find bugs in the code than holes in the protocol.

The main uncertainties:

- The harness on PG 14, 15, 17 and 18 and on managed Postgres. Premises (a) and (c) were run on 16.16 only.
  `pg_logical_emit_message` grants and empty-transaction skipping (15+) differ on 14.
- Whether pg#498 lands as specified (row 1 blocks 5b).
- No Kafka older than 3.5 was available, so `stop_unsupported` stays.

## Decisions for DeVaris

1. **Accept duplicates in `[C, commit of O.txId]` as the cost** (measured: about a minute of changes with Kafka's
   default flush interval). This is the direction approved on 2026-12-04, made concrete.
2. **Keep `--import-offset` (the skip rule) as a CLI mode outside `--cutover`, or drop it from the first release.**
   Recommended: drop it. Without a slot created before Debezium stops, it has the same loss windows as the old
   cutover. The connector setting stays.
3. **Markers stay opt-in** (`--emit-cutover-marker`), because without exclusion they write records to
   `<topic.prefix>.message`. Alternative: on by default when Debezium excludes the prefix and has a heartbeat,
   since nothing then reaches Kafka.
4. **The `logrepl.import.debeziumOffset` exposure** ("The same exposure elsewhere"). The shipped setting is open to
   the `errors.tolerance=all` and `acks=0` gaps (`ConduitIO/conduit-connector-postgres#501`), and needs a fail-closed
   interim.
5. **How to close a worker-level `producer.acks` fail-closed.** Premise: Kafka Connect REST exposes the connector's
   config, not the worker's (no endpoint returns worker `producer.*`), so the CLI cannot see `producer.acks=0` or `1`
   set in the worker properties, and the wait would pass over a dropped record exactly as in premise (b). A sentence
   telling the operator to check is not a resolution. Options:
   - **(a) Require `producer.override.acks=all` in the connector config** (chosen, cheapest). The connector
     override is applied after the worker's settings, so it wins, and REST shows it. A connector without it is
     refused with `failure_skips_records`; the fix text gives the exact `PUT /connectors/<n>/config` change. A
     worker whose `connector.client.config.override.policy` does not allow `acks` (`None`, and `Principal`, which
     allows only `sasl.jaas.config`, `sasl.mechanism` and `security.protocol`) rejects the key at config validation,
     and that is also a refusal, with the policy named. Cost: the operator changes Debezium's config before the
     cutover, which restarts the task (harmless before Prepare) and is a change they must keep or revert after.
     Covers the producer only, not broker durability.
   - **(b) A required acknowledgement flag**, for example `--worker-producer-acks-all`, naming the worker setting;
     refused without it unless the connector has the override from (a). Cheapest to build, changes nothing on
     Debezium, but it is the operator's word, not a check: a wrong answer still loses rows silently.
   - **(c) Read the worker's properties file** (path given by the operator, or from the container). Checks the real
     value, but the CLI often has no access to the worker host, distributed workers can differ, and `producer.*` can
     also come from environment-driven config providers. Fails closed when the file cannot be read, so in practice it
     degrades to (a) or (b).
   - **(d) End-to-end Kafka read-back.** Emit a marker (or use the last pre-C record), and before accepting the pass
     consume Debezium's topics up to the offset's position to confirm the pre-C records are there. Checks the outcome
     rather than a setting, and also covers `min.insync.replicas=1`, replication factor 1 and unclean leader
     election. Costs a Kafka client, credentials and topic ACLs in the CLI, and with `acks=0` a missing record is
     only detectable if the CLI knows what it should find, which means enumerating pre-C commits: close to
     Alternative 2's "the cutover becomes a Kafka consumer". Largest build, roughly 1.5 to 2 agent-days more on row 5a.

   **Decided (DeVaris, 2026-12-05): (a).** The cutover requires `producer.override.acks=all` (or `-1`) in the
   connector config and refuses any connector without it with `failure_skips_records`. There is no escape for workers
   whose override policy rejects `acks`: (b) is not adopted, because a wrong answer loses rows silently, so such a
   worker is refused with the policy named. Broker-side durability (`min.insync.replicas`, replication factor,
   unclean leader election) stays a stated premise about the operator's Kafka; (d) is the only check for it and can
   follow later as its own change.

## Related

- `docs/design-documents/20261012-migrate-debezium-postgres-offset-import.md`, the design this one supersedes in
  part.
- `ConduitIO/conduit-connector-postgres` `docs/design-documents/20261012-debezium-offset-import.md` (#341): S9, S12,
  S13.
- #3584 (merged): cutover part 1, the lock, the journal, Conduit's publication and slot.
- #3591 (paused, `do-not-merge`): cutover part 2 under the no-overlap design, review rounds 1 to 11.
- pg#498: `logrepl.requireExistingSlot`.
- `ConduitIO/conduit-connector-postgres#501`: the shipped `logrepl.import.debeziumOffset` exposure.
- `docs/design-documents/20261012-debezium-compatible-output.md`: `source.lsn` and `source.txId` in Conduit's output.
