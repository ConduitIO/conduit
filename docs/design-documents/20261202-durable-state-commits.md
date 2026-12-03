# Durable state commits: no upstream ack before the position is on stable storage

## Summary

The persister's commit is the point after which a source's upstream ack is released. On badger and SQLite, the two
stores Conduit runs on by default and in single-node deployments, that commit returns before the write is on stable
storage. A power loss, kernel panic or hypervisor reset after the upstream ack therefore restores a position older
than the ack: the records between the two are never delivered by a source that cannot replay below its acked point.
Issue #3470. Tier 1 (positions and checkpoint path, invariants 1, 2, 3 and 5).

Reproduced on a real Linux kernel with a simulated power cut (below): badger with Conduit's settings lost every
acked position in 3 of 3 runs, SQLite `synchronous=NORMAL` lost the tail of the acked positions in 3 of 3, and the
candidate settings lost none in 3 of 3 (badger `SyncWrites: true`, badger `db.Sync()` after commit, SQLite
`synchronous=FULL`). Postgres is already durable.

**The fix belongs in `conduit-commons`, not here.** Neither the `database.DB` interface nor the badger and SQLite
constructors in v0.13.1 give Conduit a way to ask for a durable commit, and Conduit cannot reach the badger handle or
the SQLite DSN. This document carries the design, the measurements and the reproduction; it ships no engine change.
It is not a "document and defer": the proposed `conduit-commons` change, its cost and its tests are specified, and
the interim decision that only the maintainer can make is called out under _Interim_.

## Context

### Ack ordering, traced

1. `Source.Ack` queues the positions in `pendingAcks` (`pkg/connector/source.go:719`) and calls
   `persister.Persist(..., func(err){ s.onPersistFlushed(seq, err) })` (`source.go:725`). The ack is not sent.
2. `Persister.Persist` (`pkg/connector/persister.go:179`) batches the connector's state; the flush fires on 10,000
   positions or after the 1 s timer (`persister.go:32`, `persister.go:353` `triggerFlush`).
3. `flushNow` (`persister.go:413`) runs `writeBatch`, which for each attempt calls `writeAttempt` and
   `tx.Commit()` (`persister.go:597`). Only after the whole batch is written does `flushNow` start every callback
   (`persister.go:433`).
4. `onPersistFlushed` (`source.go:756`) moves the durable prefix of `pendingAcks` to `deferredAckQueue`
   (`source.go:791`); `deliverOneAck` sends it with `s.stream.Send(... AckPositions ...)` (`source.go:941`). That send
   is the upstream ack that lets a Postgres slot advance `confirmed_flush_lsn` or a Kafka consumer commit an offset.

The invariant the code states at `persister.go`'s `writeBatch` comment is "a callback gets nil only for a recorded
commit". That holds for a process crash. It does not hold for a machine crash, because "commit returned" is not
"commit durable" on two of the four stores. The chaos suite kills with SIGKILL, which leaves the OS page cache intact,
so it cannot see this.

### What each store gives today (`conduit-commons` v0.13.1, selected in `pkg/conduit/runtime.go:528-535`)

| Store | Setting | Commit durable on return? | Evidence |
| --- | --- | --- | --- |
| badger (default) | `badger.DefaultOptions(path)` (`database/badger/db.go:100`), so `SyncWrites: false` (`badger/v4@v4.9.6/options.go:143`) | No | Badger's own doc: with `SyncWrites` false, "all writes can survive process crashes ... When set to true, Badger would call an additional msync after writes to flush mmap buffer over to disk to survive hard reboots" (`options.go:370-378`). Reproduced below. |
| SQLite | `journal_mode(WAL)`, `synchronous(NORMAL)` (`database/sqlite/db.go:220-221`) | No | SQLite: in WAL mode with `synchronous=NORMAL` the WAL is synced at checkpoints, not at commit, so a commit "might be rolled back following a power loss or system crash" (<https://www.sqlite.org/pragma.html#pragma_synchronous>). The file stays consistent; the newest commits are lost. Reproduced below. |
| Postgres | sets no `synchronous_commit` (`database/postgres/db.go:59`) | Yes, by server default | postgres:17.12 (aarch64, Docker): `synchronous_commit=on`, `fsync=on`, `wal_sync_method=fdatasync`. A server configured with `synchronous_commit=off` or `fsync=off` loses this; Conduit does not check. |
| in-memory | none | Never (by design) | Warned at startup (`runtime.go:533`). Out of scope. |

## Real-system evidence

Run with `tests/durablebench/crash/crash.sh` in a disposable privileged `alpine` container on Docker Desktop
(kernel `6.12.76-linuxkit`, aarch64), never on the host. An ext4 filesystem on a loop device sits behind a
device-mapper table. `crash write` commits an increasing position, then appends it to an ack log on the container's
root filesystem and fsyncs that (the stand-in for the upstream, which keeps the ack across our crash). After 3 s the
table is switched to the `error` target (writeback can no longer reach the medium), the writer is killed with
SIGKILL, the filesystem is force-unmounted, the table is switched back, the filesystem is remounted (journal replay)
and `crash verify` reopens the store and compares. `dm-flakey` is not in this kernel; the `error` target gives the
same property for this purpose: what was fsynced is on the medium, what was only in the page cache is gone.

| Store and setting | Run 1 | Run 2 | Run 3 |
| --- | --- | --- | --- |
| badger default (Conduit today) | LOST restored 0, acked 6450 | LOST restored 0, acked 10061 | LOST restored 0, acked 12078 |
| badger `SyncWrites: true` | OK 2857 = 2857 | OK 4643 = 4643 | OK 5561 = 5561 |
| badger default + `db.Sync()` after commit | OK 4113 = 4113 | OK 3528 = 3528 | OK 5542 = 5542 |
| SQLite WAL `synchronous=NORMAL` (Conduit today) | LOST 9996 < 10987 | LOST 4996 < 5432 | LOST 10996 < 11123 |
| SQLite WAL `synchronous=FULL` | OK 3362 vs 3361 | OK 4865 = 4865 | OK 1906 = 1906 |

"restored 0" is the whole store: badger kept the commits only in its memory-mapped files, so nothing reached the
medium in 3 s. A restored position ahead of the ack (3362 vs 3361) is correct: the commit was durable and the process
died before the ack.

What this does not show: a physical drive's volatile write cache (the "medium" is a loop file in the Docker VM, whose
own page cache and the host's are below it), and a real power rail. The Linux kernel's behavior on `fsync` is what is
verified. To close the rest, the maintainer session should run the AWS reproduction below.

**Proposed AWS reproduction (not run).** One disposable EC2 instance with a gp3 data volume, Postgres source
(logical slot) and Conduit with badger on the data volume, a generator-to-log pipeline. Let it run 30 s, then
`aws ec2 reboot-instances` is not a power cut (clean kernel shutdown path); use `echo b > /proc/sysrq-trigger`, which
resets without syncing, or `aws ec2 stop-instances --force`. After boot read `confirmed_flush_lsn` from the source
and the position in badger. Failure is a stored position below the slot LSN. Run it with and without the fix; the
fsync latency on EBS (0.5-3 ms is the usual range) is the number this Mac cannot give.

## Constraints

- A source ack is released only after the position it covers is on stable storage (invariants 1, 3).
- A stored position is never older than the last released upstream ack, across a power loss, not only a process
  crash (invariants 2, 3).
- State writes stay atomic; adding a sync must not weaken crash atomicity (invariant 5).
- No store-specific logic in the persister: it works on `database.DB`.
- The persister keeps the split-on-oversize behavior of #3469: a healthy flush is one transaction.
- Cost stays bounded by the flush rate, not the record rate.

## Decision (proposed; needs a `conduit-commons` change)

Make a committed transaction durable on return, as a store option that defaults to durable, set by
`conduit-commons` at the store level:

- `badger.New` takes `SyncWrites` (default **true**) and sets `opt.SyncWrites`.
- `sqlite.New` takes `Synchronous` (default **FULL**; accepted `NORMAL|FULL|EXTRA`) in its DSN.
- Postgres: no change; add a startup check that `SHOW synchronous_commit` is `on` or `remote_write`/`remote_apply`/`local` and fail with a coded error if `off`, because Conduit's contract does not hold on it.
- `database.AcceptanceTest` gains a durability case: an optional `Crasher` interface that a store test fake or the
  real store (badger and SQLite via a child process killed after a simulated unsynced state) implements, asserting
  that a committed key survives.

Conduit then needs no persister change: `Transaction.Commit` returning is the durability point, which is what
`writeBatch`'s invariant comment already claims. Conduit's change after the commons release is the version bump, a
`db.<store>.sync` config key (default on, loud name for the unsafe opt-out, per the "fail closed at decision points"
rule) and the guards and tests below.

### Alternatives

1. **`db.Sync()` after the persister's commit, before callbacks.** Measured the same as `SyncWrites: true` per flush
   (below), and it would cost one fsync per flush even when a flush splits into several transactions, where
   `SyncWrites` costs one per transaction. Lost because it needs a new method on `database.DB` (every implementation,
   the mock, and an optional-interface branch in the persister), only badger has the method, SQLite would need a
   separate `PRAGMA wal_checkpoint` or FULL anyway, and it leaves every other writer on the same store (pipeline,
   connector-config and lifecycle writes outside the persister) unsynced. The split case is rare (an oversize
   batch); the healthy flush is one transaction either way. Kept as the fallback if the commons maintainers do not
   want a durable default: it is the smaller API surface for a Conduit-only opt-in.
2. **SQLite `synchronous=FULL` only (and leave badger).** Fixes one of two. Not a resolution.
3. **Sync badger's files from outside** (open the directory's `.mem`, `.vlog` files from Conduit and `fsync` them
   after commit). Works on Linux in principle, depends on badger's file layout and on mmap writeback semantics per
   OS, and is a hidden coupling nobody would find. Lost.
4. **A fork or an in-repo copy of the commons badger and SQLite stores with the options set.** Gives the fix today,
   and forks the stores that belong in commons (shared types, one place to fix).
   Lost; the cost is a commons release.
5. **Periodic sync (`SyncWrites: false` plus a 100 ms `db.Sync()` ticker).** Bounds the loss window instead of
   removing it, and the loss is the upstream's ack, which does not come back. A bounded data-loss window is still
   data loss under the October 2026 rules. Lost.
6. **Hold the upstream ack longer instead of syncing** (ack only after a later flush). The state is still not
   durable at any point; this only makes the gap smaller. Lost for the same reason.

## Cost

`tests/durablebench` (its own Go module, run `go test -run '^$' -bench . -benchtime 300x -count 3 .`) measures one
persister flush: one transaction, `n` keys of 512 bytes, each state different (SQLite skips a write that stores the
bytes already in the row, so a constant payload would measure commits that write nothing). Medians of 3 runs, in
microseconds per flush, Linux (Docker Desktop VM, `6.12.76-linuxkit`, ext4 on the VM disk). The same benchmark on the
Mac (APFS, Apple M3 Max) is lower and not representative of Linux: on darwin an `fsync` does not flush the drive
cache (`F_FULLFSYNC` is a separate call), so the Mac figures are a floor.

| Store and setting | 1 key | 16 keys |
| --- | --- | --- |
| badger default (shipped) | 20 | 34 |
| badger `SyncWrites: true` | 198 | 786 |
| badger default + `db.Sync()` | 191 | 760 |
| SQLite `synchronous=NORMAL` (shipped) | 18 | 91 |
| SQLite `synchronous=FULL` | 629 | 791 |
| Mac, badger default / `SyncWrites` / SQLite NORMAL / FULL (1 key) | 64 / 97 / 24 / 59 | |

Per flush the cost is about 0.2 ms (one connector) to 0.8 ms (16) on badger and 0.6-0.8 ms on SQLite, on this VM
disk. In fsyncs per second: a flush fires on 10,000 positions or the 1 s timer, and flushes are serialized
(`triggerFlush` waits for the previous `writeDone`, `persister.go:367`). So the rate is `min(throughput / 10,000,
1 / commit latency)` plus timer flushes: an idle or slow pipeline does 1 per second; a pipeline at 100,000
positions/s does 10 per second (about 2 to 8 ms of fsync a second, 0.2 to 0.8 % of the flush goroutine); at 1 M
positions/s 100 per second (2 to 8 %). The ceiling is 1 / 0.8 ms, roughly 1,250 flushes a second, which is 12 M
positions/s at the count threshold; the persister is not the bottleneck at any rate the engine reaches today. The
ack for a position is delayed by the flush's commit time (about 0.2 to 0.8 ms), against a 1 s timer.

On EBS gp3 the fsync is 0.5-3 ms, not 0.2: the same arithmetic gives up to 30 % of one goroutine at 1 M positions/s
and a ceiling around 330 flushes a second (3.3 M positions/s). Unmeasured; the AWS run above gives it. The benchi gate
(`make bench-engine`) uses fake connectors and an in-memory store, so it does not exercise this path and cannot
show the cost; a benchi pass on a real store is part of the follow-up (the persister interaction with the ack
backlog bound, `20261130-bounded-source-ack-backlog.md`: a waiter blocked on bytes asks for a flush, and that flush
is now 0.2-3 ms longer, still far under the 1 s timer it replaces).

Interaction with #3469 (split): with `SyncWrites` each of a split flush's `k` transactions fsyncs, so a flush of
`k` transactions costs `k` fsyncs. This is the reason that PR keeps one transaction per healthy flush and not one per
connector (alternative 3 there); it stays correct and costs nothing extra on a flush that fits.

## Failure modes

| Failure | Behaviour with the fix |
| --- | --- |
| Power loss after commit returned | The commit is on stable storage; restored position is the committed one or newer (verified above). |
| Power loss during commit | Atomic: badger's write is one WAL entry with a checksum, SQLite's WAL frame is checksummed; recovery drops the torn entry. Previous position replays (at-least-once). Invariant 5 unchanged; the kill-mid-write recovery tests keep covering it. |
| `fsync` returns an error | `Commit` returns it; the persister fails the connector with `CodeConnectorStatePersistFailed`, no callback gets nil, no ack is released (invariant 1, 3). After a failed fsync the page state is undefined on Linux (the "fsyncgate" problem), so the store must not be retried on the same handle; badger and SQLite both return the error and the pipeline fails, which is the safe outcome. |
| Disk full | Same as any failed commit: coded error, no ack. |
| Slow disk (fsync stall) | Flush latency rises; `WaitPendingWritesContext` already bounds shutdown (`persister.go`). Backlog is bounded by the ack-backlog design. |
| Storage lies about flush (volatile cache, `nobarrier`, virtualization that acks flush early) | Not detectable from inside. Documented as an operator requirement in the operations runbook; this is outside what the code can assert. |
| Postgres with `synchronous_commit=off` | Fails startup with a coded error and the setting to change. |
| Operator opts out (`sync: off`) | Explicit, loudly named, logged at warn on every start. Not the default. |
| In-memory store | Not durable by design; unchanged. |

## Upgrade and rollback

No serialized format changes: `SyncWrites` and `synchronous` change when data is flushed, not its layout. A store
written with the old settings opens with the new ones and the reverse. Behavior change on upgrade: every flush costs
an fsync (see _Cost_). Rollback is the opt-out key or a revert of the commons bump; neither touches data.

## Observability

- A histogram of the persister's store commit duration (`conduit_persister_commit_seconds`) so an fsync stall is
  visible, plus the existing flush log line which already carries the duration.
- Startup logs the store's effective durability (`badger: sync_writes=true`,
  `sqlite: synchronous=FULL`, `postgres: synchronous_commit=on`).
- Alert on the commit-duration p99 above 1 s (a disk problem that now also delays acks).

## Interim

Until the commons change ships, `main` and the next release carry this gap. CLAUDE.md's October 2026 rules do not
let a session defer it, and they do not let a session pick availability over safety here: the choices are the
commons release before the cut, a fail-closed default (refuse to start on badger or SQLite without an explicit
`db.allowUnsyncedCommits`), or blocking the release. Refusing to start would break every existing install on
upgrade, so this document recommends the first and flags the decision to the maintainer; it does not make it.

## Tests and guards (land with the fix)

1. Persister test with a store wrapper that implements `database.DB` over a map and, on a simulated crash, drops every
   write whose transaction was not made durable, and a fake source that records each upstream ack. After the crash the
   test checks that every acked position is at or below the restored one. It fails against a store that is not
   durable on commit and passes against one that is. It needs the commons durability case to exist first.
2. `// guard: persister-no-ack-before-durable-commit tests=^TestPersister_AckedPositionsSurviveCrash$` at the commit in
   `writeAttempt`, added to `.github/guardmut-guards.txt`; the guardmut gate removes the durable wait and requires
   that test to fail.
3. `// guard: runtime-store-durable-by-default tests=^TestRuntime_StoreOpensDurable$` at the store construction in
   `runtime.go`, asserting the opened store reports the durable settings.
4. The `tests/durablebench/crash` reproduction run in the nightly chaos workflow on Linux (needs `--privileged`
   container), so a regression in either store's defaults, including from a commons or badger bump, fails.

## Related

- Issue #3470.
- `20261202-persister-split-oversized-batch.md` (one transaction per healthy flush).
- `20261130-bounded-source-ack-backlog.md` (flush and ack release; waiter-driven flush).
- `docs/postmortems/20261021-data-loss-and-process-failures.md` (no document-and-defer, fail closed).
- `tests/durablebench` (benchmark and reproduction).
