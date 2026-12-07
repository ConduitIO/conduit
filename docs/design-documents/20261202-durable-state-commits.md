# Durable state commits: no upstream ack before the position is on stable storage

## Summary

The persister's commit is the point after which a source's upstream ack is released. On badger and SQLite, the two
stores Conduit runs on by default and in single-node deployments, that commit returns before the write is on stable
storage. A power loss, kernel panic or hypervisor reset after the upstream ack therefore restores a position older
than the ack: the records between the two are never delivered by a source that cannot replay below its acked point.
Issue #3470. Tier 1 (positions and checkpoint path, invariants 1, 2, 3 and 5).

Reproduced on a real Linux kernel with a simulated power cut (below), 4 runs per case: badger with Conduit's
settings lost acked positions in 4 of 4 runs (the whole store in the short case), SQLite `synchronous=NORMAL` lost the
tail of the acked positions in 4 of 4, and the durable settings lost none in 4 of 4 (badger `SyncWrites: true`, badger
`db.Sync()` after commit, SQLite `synchronous=FULL`), including cases that create new files. Postgres is already
durable.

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
root filesystem and fsyncs that (the stand-in for the upstream, which keeps the ack across our crash). After 3 s
(short case) or 10 s (big case) the writer is frozen, the table is switched to the `error` target (writeback can no
longer reach the medium) and the writer is killed with SIGKILL. Then the old mount, dm device and loop device are
torn down, the kernel caches are dropped, and the store is reopened through a new loop and dm device over the same
medium (ext4 journal replay) and compared with the ack log. `dm-flakey` is not in this kernel; the `error` target
gives the same property for this purpose: what was fsynced is on the medium, what was only in the page cache is gone.

The script fails the run unless, in every case, all of these hold before the remount: plain `umount` succeeded (no
`-f`, no `-l`, no `|| true`) and the mountpoint is gone from `/proc/mounts`; `dmsetup remove` of the store's dm device
and the loop detach succeeded and neither is listed any more; and `/proc/sys/vm/drop_caches` was written. **The proof
that the store's own page cache did not survive is that teardown plus the remount through a new dm and loop device**:
the old block device that held the dirty pages no longer exists, so the reopened store can only see what reached the
medium. A first version used `umount -f -l ... || true` and reused the loop device; the review was right that it could
not show that, and the assertions above replace it.

A second, quiet filesystem goes through the same cut and teardown with a canary: content written after the cut, never
synced, into a pre-created empty file. If it is present after the remount the run fails ("the cache drop is not
real"). It does **not** prove anything about the store's filesystem; it shows only that the cut works, i.e. that an
unsynced write on a device behind the `error` target does not reach the medium. It is a separate filesystem because
the writer's own cannot host it: its in-flight I/O hits the error target and ext4 goes read-only. All 40 cases below
passed these assertions.

"Big" differs from "short" so that new files are created, where a missing directory fsync would lose data. Badger:
256 KB memtables (new `.sst` files each flush: 2 to 6 present at the cut), 1 MB value-log files with a 100 KB
value every tenth commit (35 to 222 `.vlog` files present at the cut, i.e. rotation), 8 KB filler writes.
SQLite: 16 KB filler rows and a forced `PRAGMA wal_checkpoint(TRUNCATE)` every 200 commits
(22 to 125 checkpoints before the cut). 4 runs of each case:

| Store and setting | Short (3 s) | Big (10 s, new files and checkpoints) |
| --- | --- | --- |
| badger default (Conduit today) | LOST 4/4: restored 0 each, acked 3880 to 11981 | LOST 4/4: 4 to 25 acked positions behind (restored 8266 to 24299) |
| badger `SyncWrites: true` | OK 4/4 | OK 4/4 |
| badger default + `db.Sync()` after commit | OK 4/4 | OK 4/4 |
| SQLite WAL `synchronous=NORMAL` (Conduit today) | LOST 4/4: 448 to 869 behind | LOST 4/4: 8 to 172 behind |
| SQLite WAL `synchronous=FULL` | OK 4/4 | OK 4/4 |

OK means restored is at or above the last acked position: restored one ahead of the ack (for example 3362 against
3361) is correct, the commit was durable and the process died before the ack. **No run lost anything under the new
defaults, including the cases that rotate memtables and value-log files and checkpoint the WAL.** On badger default
"restored 0" in the short case is the whole store: badger kept the commits only in its memory-mapped files. In the big
case the loss is smaller only because a memtable flush to an `.sst` happens to have been synced by then; the
acked-but-not-restored tail is still lost.

What this does not show: a physical drive's volatile write cache (the "medium" is a loop file in the Docker VM, whose
own page cache and the host's are below it), a real power rail, and filesystems other than ext4 (XFS and others
differ in directory-entry durability; badger and SQLite fsync the directory themselves when they create files, which
the big case exercises on ext4 only). To close the rest, the maintainer session should run the AWS reproduction
below.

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

## Decision (implemented in `conduit-commons` PR 372, not yet released)

Make a committed transaction durable on return, by default, in the `conduit-commons` stores. This is what PR 372
(<https://github.com/ConduitIO/conduit-commons/pull/372>) ships; it adds no `SyncWrites` or `Synchronous` parameter:

- `badger.New(l, path, opts ...Option)` opens with `SyncWrites: true`. `badger.AllowUnsyncedCommits()` is the one
  option; it sets `SyncWrites: false`. A failed sync is returned by `Commit`.
- `sqlite.New(ctx, l, path, table, opts ...Option)` runs WAL with `synchronous=FULL` plus `fullfsync(1)` and
  `checkpoint_fullfsync(1)` (the last two matter on macOS). `sqlite.AllowUnsyncedCommits()` restores `NORMAL`.
- On darwin the badger store also flushes after each commit; see _macOS_.
- Postgres: no store change. Add a startup check, in the Conduit bump PR, that refuses to start with a coded error
  naming the setting when `SHOW fsync` is `off`, or when `SHOW synchronous_commit` is `off`. `on`, `local`,
  `remote_write` and `remote_apply` pass: each flushes the local WAL before the commit returns (`remote_write` and
  `remote_apply` add a standby wait on top, and Conduit's contract is about local stable storage). `fsync=off`
  breaks the contract regardless of `synchronous_commit` (the WAL is never flushed), which is why both are read.
  The check runs on the pool's connection at startup; a role or database default is visible there, a per-session
  `SET` made later by other code is not, and Conduit does not issue one.

The opt-out has one name everywhere: `AllowUnsyncedCommits` in `conduit-commons` (both stores), and the Conduit
config key `db.allowUnsyncedCommits` that passes it. It is off by default, loudly named, and logged at warn on every
start, per the "fail closed at decision points" rule.

PR 372 does not add a durability case to `database.AcceptanceTest`. A cross-store crash case in the acceptance suite
(an optional interface that a store implements to simulate losing unsynced state) is **future work**, not part of this
decision, and nothing below depends on it.

Conduit then needs no persister change: `Transaction.Commit` returning is the durability point, which is what
`writeBatch`'s invariant comment already claims. Conduit's change after the commons release is the version bump, the
`db.allowUnsyncedCommits` key, the Postgres check and the guards and tests below.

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

## macOS

Decision (DeVaris): fix it in `conduit-commons`, in the same change as #372.

`SyncWrites: true` is not power-loss durable on darwin. Badger's mmap code is ristretto's, and it syncs with
`msync(MS_SYNC)` (`z/mmap_darwin.go:47`), which on macOS does not flush the drive's cache; only `fcntl(F_FULLFSYNC)`
does. So the badger setting in the Decision section is correct on Linux and incomplete on darwin. PR 372 adds, on
darwin only, an `F_FULLFSYNC` on **the badger directory itself** (a handle held open for the life of the store),
issued after every successful commit, with concurrent commits coalesced onto one flush. Its reasoning that one call
on the directory covers the WAL and value-log pages (F_FULLFSYNC asks the drive to flush its whole write cache) is the
PR's, and is not verified here. A failure of that call fails the commit, so the persister fails the connector and
releases no ack. `AllowUnsyncedCommits` skips it, as it skips `SyncWrites` on every platform. An issue will be filed
upstream in ristretto for `msync` on darwin; the commons call is the fix until a ristretto release is adopted.

**The unsupported-volume case fails closed.** `F_FULLFSYNC` is not available on every volume (for example SMB), and a
plain `fsync` on macOS is not power-loss durable, so the store must never fall back to it. As approved at
`7f821cec`, PR 372 probes `F_FULLFSYNC` once when the store opens: on a volume that does not support it, `badger.New`
refuses to open and returns `ErrDurabilityUnsupported` (code `BADGER_DURABILITY_UNSUPPORTED`; the remedy is to move
the data directory to a local volume), unless `AllowUnsyncedCommits()` was passed. A flush error after a commit fails
that commit. The `fsync` fallback is gone.

Known test issue, not a durability gap: `conduit-commons` issue 373 tracks a flaky handoff test,
`TestDB_Set_HandoffReportsEachOutcomeOnce`. It depends on a narrow race right after commit, and synced writes are
slower than unsynced ones, which moves that race. It flakes on `main` under `-race -count=50`, so it is not a macOS
problem only. PR 372 opens that test with `AllowUnsyncedCommits()`. It affects the commons test suite; it does not
change what `Commit` guarantees.

SQLite on darwin gets `PRAGMA fullfsync(1)` and `PRAGMA checkpoint_fullfsync(1)` alongside `synchronous=FULL`, so
SQLite's own syncs use `F_FULLFSYNC` there.

**There is no power-cut test for macOS.** The reproduction in this document is Linux only, and nothing here shows that
the darwin path survives a power loss. The Mac benchmark numbers below are not evidence of durability. What exists is
the reasoning above and the commons implementation; a test needs a Mac that can be hard-powered off while a writer
runs, and is listed as unverified in the PR. Until one exists, macOS is a development platform for Conduit state
durability, and the release notes must not claim otherwise.

## Cost

`tests/durablebench` (its own Go module, run `go test -run '^$' -bench . -benchtime 300x -count 3 .`) measures one
persister flush: one transaction, `n` keys of 512 bytes, each state different (SQLite skips a write that stores the
bytes already in the row, so a constant payload would measure commits that write nothing). Medians of 3 runs, in
microseconds per flush, Linux (Docker Desktop VM, `6.12.76-linuxkit`, ext4 on the VM disk). The same benchmark on the
Mac (APFS, Apple M3 Max) is lower and not representative of Linux: on darwin an `fsync` does not flush the drive
cache (`F_FULLFSYNC` is a separate call), so the Mac figures are a floor, and they measure `SyncWrites` as
badger ships it, which is not power-loss durable on darwin (see _macOS_). With the darwin fix above each commit also
pays an `F_FULLFSYNC`, which costs milliseconds on Apple SSDs; it has not been measured.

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
| Storage lies about flush (volatile cache, `nobarrier`, virtualization that acks flush early) | Not detectable from inside. Documented as an operator requirement in the runbook [`docs/operations/durable-state-commits.md`](../operations/durable-state-commits.md); this is outside what the code can assert. |
| Postgres with `fsync=off` or `synchronous_commit=off` | Fails startup with a coded error naming the setting to change. |
| Operator opts out (`db.allowUnsyncedCommits`, which passes `AllowUnsyncedCommits`) | Explicit, loudly named, logged at warn on every start. Not the default. |
| `F_FULLFSYNC` unsupported on darwin (for example SMB) | `badger.New` refuses to open and returns `ErrDurabilityUnsupported` (code `BADGER_DURABILITY_UNSUPPORTED`) unless `AllowUnsyncedCommits()` was passed; there is no fallback to `fsync` (see _macOS_). A flush error after a commit fails that commit. Runbook: [`docs/operations/durable-state-commits.md`](../operations/durable-state-commits.md). |
| In-memory store | Not durable by design; unchanged. |

## Upgrade and rollback

No serialized format changes: `SyncWrites` and `synchronous` change when data is flushed, not its layout. A store
written with the old settings opens with the new ones and the reverse. Behavior change on upgrade: every flush costs
an fsync (see _Cost_). Rollback is `db.allowUnsyncedCommits` or a revert of the commons bump; neither touches data.

## Observability

- A histogram of the persister's store commit duration (`conduit_persister_commit_seconds`) so an fsync stall is
  visible, plus the existing flush log line which already carries the duration.
- Startup logs the store's effective durability (`badger: sync_writes=true`,
  `sqlite: synchronous=FULL`, `postgres: synchronous_commit=on`).
- Alert on the commit-duration p99 above 1 s (a disk problem that now also delays acks).

## Interim

The fix is in review as `conduit-commons` PR 372 ("badger and sqlite commit durably by default"):
<https://github.com/ConduitIO/conduit-commons/pull/372>.

**Default if it misses the cut: the v0.23 release is blocked.** v0.23 does not ship unless the commons release
carrying #372 has been published and the Conduit bump to it (version bump, the `db.*` config keys, the Postgres
`fsync` / `synchronous_commit` startup check, the persister test and guards below) has merged. The October 2026
rules do not let a session defer this, and do not let a session choose availability over safety here. The only
other way a release goes out with the gap is a fail-closed interim (refuse to start on badger or SQLite without an
explicit `db.allowUnsyncedCommits`) that DeVaris accepts in writing on this PR; refusing to start breaks every
existing install on upgrade, so it is not proposed.

**Shipped releases already carry the gap.** v0.22.x and earlier open badger and SQLite non-durably. Proposed, and
**needing DeVaris's decision**: backport the bumped commons and the Conduit change to `release/v0.22.x` as a
`cherry-pick -x` of the merged `main` commits, with the same tests, as a patch release, since the change alters no
serialized format and rolls back with the opt-out key (see _Upgrade and rollback_). If he declines, the supported
release branch stays exposed and the release notes of the next patch must say so in the first line.

Both engines take the persister path above: classic uses `connector.Source` directly, and arch-v2 wraps it
(`pkg/lifecycle-poc/service.go:1566` casts to `*connector.Source`, and `funnel.Source.Ack` is that method), so
neither is exempt.

## Tests and guards (land with the fix)

1. Persister test with a store wrapper that implements `database.DB` over a map and models the crash itself, with no
   dependency on `conduit-commons` internals: a transaction's writes become visible to the "restored" state only when
   its `Commit` returns nil. A fake source records each upstream ack. Case A: the crash is injected while a `Commit`
   is blocked; after it, every acked position must be at or below the restored one, so no ack was released before
   `Commit` returned. Case B: `Commit` returns an fsync-style error; the connector's callback gets that error and no
   ack is released. It fails on a persister that releases the ack before `Commit` returns, and passes on the current
   one. It tests the persister's half of the contract (the ack follows `Commit`); the store's half (`Commit` is
   durable) is covered by the commons tests and by items 3 and 4.
2. `// guard: persister-no-ack-before-durable-commit tests=^TestPersister_AckedPositionsSurviveCrash$` at the commit in
   `writeAttempt`, added to `.github/guardmut-guards.txt`; the guardmut gate removes the durable wait and requires
   that test to fail.
3. `// guard: runtime-store-durable-by-default tests=^TestRuntime_StoreOpensDurable$` at the store construction in
   `runtime.go`, asserting that the store the runtime opens is durable by default (no `AllowUnsyncedCommits`) and that
   `db.allowUnsyncedCommits` is the only way to get the other behavior.
4. The `tests/durablebench/crash` reproduction run in the nightly chaos workflow on Linux (needs `--privileged`
   container), so a regression in either store's defaults, including from a commons or badger bump, fails.

## Related

- Issue #3470.
- `20261202-persister-split-oversized-batch.md` (one transaction per healthy flush).
- `20261130-bounded-source-ack-backlog.md` (flush and ack release; waiter-driven flush).
- `docs/postmortems/20261021-data-loss-and-process-failures.md` (no document-and-defer, fail closed).
- `tests/durablebench` (benchmark and reproduction).
