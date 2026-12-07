# Splitting an oversized persister batch across transactions

## Summary

`Persister.writeBatch` writes a flush in one transaction. When the connectors together exceed the store's
transaction limit (badger: `ErrTxnTooBig`), the write that crosses the limit fails and, since #2950, only that
connector is failed and the rest commit. The failed ones are always the last by connector ID, and if every flush is
oversized the same connectors fail on every flush while the others progress (#2953). This change splits the flush:
when a write fails after other connectors were written in the same transaction, the earlier connectors commit in their own
transaction and the failed one starts the next. A connector is failed only when its write fails alone in a fresh
transaction. Tier 1 (positions and checkpoint path, invariants 1, 2, 3 and 5). This is a full design doc, not a
waiver: it changes how many transactions a flush makes and which connectors a callback fails.

## Context

`writeBatch` (see `20261008-persister-failed-write-isolation.md`) discards a failed transaction, records the error for
the connector whose write failed, and rewrites the rest in one fresh transaction. For a size failure that blames the
wrong connector: connector X failed because A, B and C had already used the limit, not because X is large. X alone
would fit. With ID order fixed, X is the same connector every flush.

Each connector's state is one `Set` of one value, so a connector's write is atomic inside any transaction. Nothing
requires different connectors to share a transaction: positions are per connector, and a source's callback releases
that source's ack only.

Premise about badger, checked on the real store (`conduit-commons` v0.13.1 badger, `TestPersister_Badger_OversizedBatchIsSplit`):
16 connectors with 600 KB of state each overflow one transaction (`Txn is too big to fit into one request`); after the
change all 16 commit and a reopened store holds all 16. Values above badger's value threshold go to the value log and
do not count toward the transaction size, so one connector cannot overflow badger's limit by itself in practice; the
fail-closed path below is for stores with a hard per-transaction limit and for a limit this code cannot see.

## Constraints

- A callback gets nil only for a committed write (invariant 1).
- A stored position is never ahead of what the connector acked, and an older state is never written over a newer one
  (invariant 2). All transactions of a flush run inside that flush, which `triggerFlush` serializes against the next.
- No write is dropped without an error reaching its connector's callback (invariant 3).
- A torn write on crash is impossible (invariant 5): one connector per `Set`, one `Set` per transaction slot.
- Works on every store with no store-specific error detection (badger keeps a failed transaction usable, Postgres does
  not).

## Decision

On a failed write at index `i > 0` of an attempt, discard the transaction, write `ids[:i]` again in a new transaction
and commit it, then continue with the rest starting at the failed connector. On a failed write at index 0 (the
connector failed alone in a fresh transaction) fail only that connector with its coded
`CodeConnectorStatePersistFailed` error and continue with the rest. Callbacks still run after the whole batch is
written, so no ack is released before the flush finished.

Termination: every attempt commits at least one connector or removes the first one, so a flush makes at most two
transactions per connector. In the common healthy case it is still one transaction.

### Alternatives

1. **Detect the size error and split by size.** Needs the store's error type (badger's `ErrTxnTooBig`), does not work
   for Postgres or SQLite, and still needs the generic path for other failures. Lost: store coupling for no gain, since
   the generic retry reaches the same result.
2. **Pre-size the batch and cap each transaction by a byte budget.** Needs a limit the persister cannot read from
   badger (it derives from memtable size and options), would duplicate store internals, and goes stale when the store
   changes. Lost: a guess that fails in the unlucky case anyway.
3. **One transaction per connector.** Atomic, simple, and failures are isolated by construction. What a commit costs
   depends on the store, so here is what each does today (`conduit-commons` v0.13.1):
   - badger: `badger.DefaultOptions(path)` (`database/badger/db.go:100`), and badger v4.9.6 defaults to
     `SyncWrites: false` (`options.go:143`), so a commit does not fsync. The cost is a write-pipeline round trip and a
     separate WAL append per connector. A throwaway benchmark (not committed; 100 connectors of 200-byte positions,
     local disk, 30 iterations) gave 0.48 ms for one transaction and 1.07 ms for 100, about 2.2x, or roughly
     6 microseconds per connector per flush.
   - SQLite: `journal_mode(WAL)` and `synchronous(NORMAL)` (`database/sqlite/db.go:220-221`). In WAL mode with
     `synchronous=NORMAL` a commit does not fsync; the WAL is synced at checkpoints
     (<https://www.sqlite.org/pragma.html#pragma_synchronous>). Also not durable per commit.
   - Postgres: the store sets no `synchronous_commit` (`database/postgres/db.go:59`), and a real postgres:16.15 server
     reports `synchronous_commit=on` and `fsync=on`, so each commit waits for the WAL flush. This is the one store
     where one commit per connector costs a flush per connector today.

   On the default store the cost is small, so the cost argument alone does not reject this alternative. The decision
   rests on the trade-off with #3470, which is about badger `SyncWrites: false`: if #3470 enables
   `SyncWrites: true`, one transaction per connector becomes one fsync per connector on badger on every healthy flush,
   while the split costs nothing when a flush fits. That is why the split is kept. If #3470 is rejected, this
   alternative gets closer and should be looked at again.

## Failure modes

| Failure | Behaviour |
| --- | --- |
| Crash between two transactions of a split flush | Committed connectors hold their new whole state, the others their previous whole state. No callback ran, so no ack was released; the previous position replays at-least-once. Test: `TestPersister_SplitCrashBetweenTransactions` (reopens state after an injected stop between commits). |
| Connector state larger than the limit on its own | Fails alone in a fresh transaction: its callback gets a coded `CodeConnectorStatePersistFailed` error carrying the store's error, nothing of it is stored, its previous state stays. The others commit. Never a silent drop. Test: `TestPersister_SingleOversizedWriteFailsClosed`. |
| Failure unrelated to size (Postgres aborted txn, other store error) | Costs one extra transaction for the prefix, then the connector fails alone and is blamed correctly. Bounded at two transactions per connector. Existing isolation tests updated for the count. |
| `NewTransaction` or `Commit` fails | Unchanged: not attributable to one connector, every connector in that attempt gets the error and none of them is written again. If the attempt was a prefix, the connectors after it (including the one whose write had failed) were not in it, and the loop carries on with them in a new transaction. Connectors committed by an earlier transaction of the same flush keep nil. |
| Prefix write fails on retry | The same rules apply to the prefix (it shrinks or fails its first connector); the loop terminates. |
| Slow split flush | Callbacks, and so ack release, wait for every transaction of the flush. This is the same wait as one slow transaction, k times. See the bounded source ack backlog design (byte-bound amendment): a waiter blocked on bytes asks for a flush, and a split flush releases it after the last transaction; a flush that fails a connector still releases nothing for it (its position stays in `pendingAcks`). |
| Power loss (not process crash) | Out of scope here and unchanged by this PR: with badger `SyncWrites: false`, a power loss can restore a position older than the upstream ack. Tracked in issue #3470. |
| Duplicate delivery | A restart after a partial split flush replays records whose connector state had not landed. At-least-once, as before. |

## Upgrade and rollback

No serialized format, key, protocol or config changes. Rollback is a revert: the persister returns to failing the last
connectors of an oversized batch (data stays correct, availability is worse).

## Observability

The split logs at debug level (connector ID, number committed first, attempt). A connector that fails alone logs at
error level and its callback error reaches the source's error channel and the pipeline status, as before, with the
existing `CodeConnectorStatePersistFailed` code and suggestion. A flush that now succeeds where it used to fail shows
up as fewer persist-failure errors; the signal for rollback is their return.

## Related

- `20261008-persister-failed-write-isolation.md` (#2930, #2950)
- `20261130-bounded-source-ack-backlog.md`, amendment "a byte bound"
- Issue #2953
