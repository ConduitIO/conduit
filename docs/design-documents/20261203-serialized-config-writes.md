# Serialized orchestrator config writes

Roadmap: v0.23, "Reliability follow-ups: ... serialized config writes (#2992)". Implementation risk tier: **1**
(config path, `pkg/orchestrator` is a CODEOWNERS Tier 1 path). This document is design only: no product code.

## Summary

The orchestrator's write methods do not exclude each other. `Pipelines.Delete` checks that no connector or processor
is attached, and then deletes. A `Connectors.Create` or `Processors.Create` on the same pipeline can run completely
between that check and that delete, and leaves a connector or processor whose parent no longer exists (#2992). I
reproduced it on `main` (below). The orphan cannot be removed through the API afterwards, because
`Connectors.Delete` begins by loading the missing pipeline and fails.

This document recommends one in-process, per-pipeline write lock in the orchestrator, taken **before** the
transaction is opened and before any entity is read, with every authoritative check redone under it, held until the
transaction and any rollback have finished. It is ctx-aware and bounded: a writer that cannot get the lock in 5
seconds is refused with a coded, retryable error. It needs no store change and no serialized-format change, and it
does not touch the run-admission mark from #2961. Two further parts close the loop for existing damage: a
read-only startup scan that reports orphaned records (a gauge, a coded warning, a `doctor` finding), and a change so
that the existing delete calls can remove an orphan instead of failing on the missing pipeline.

## Context

### What exists today

Every orchestrator write goes through `pkg/orchestrator` (the HTTP and gRPC handlers call
`r.Orchestrator.Pipelines|Connectors|Processors`, `pkg/conduit/runtime.go:1200-1206`). Nine methods write config:

| Entity | Methods |
| --- | --- |
| Pipeline | `Update`, `Delete`, `UpdateDLQ` (`Create` makes a new UUID and has no peer to race) |
| Connector | `Create`, `Update`, `Delete` |
| Processor | `Create`, `Update`, `Delete` (parent is a pipeline or a connector) |

Two mechanisms order them today, and neither is a writer-versus-writer lock:

- **The mutation mark** (#2961, `mutationMark` in `pkg/orchestrator/orchestrator.go`). `LifecycleService.TryLockForMutation`
  atomically checks that the pipeline has no run and makes `Start` refuse until released. It is a counter under the
  lifecycle's `publishMu`. Marks stack by design, so two writers hold one at the same time. It is implemented twice,
  once in each engine (`pkg/lifecycle/admission.go:143`, `pkg/lifecycle-poc/admission.go:143`).
- **Per-service mutexes.** `pipeline.Service`, `connector.Service` and `processor.Service` each guard their own maps.
  Each call is safe alone. A sequence of calls is not atomic.

The orchestrator reads before it marks. `Pipelines.Delete` reads `pl`, tests `pl.ConnectorIDs` and `pl.ProcessorIDs`,
then marks, then deletes; the tests read fields of the live instance, not a snapshot. `Connectors.Create` opens a
transaction, reads `pl`, validates (which may start a plugin process, so it runs before the mark), marks, and then
writes `connectors.Create` and `pipelines.AddConnector`. `Connectors.Delete` reads the connector and then the
pipeline before it marks. The checks that matter are check-then-act.

`pipeline.Service.Get` and the other `Get`s read an in-memory map (`pkg/pipeline/service.go`, `Delete` at line 376
calls `s.Get`). The store is written through, and read only at `Init`. This matters for the alternatives below.

### Reproduction

Commit `7823a228` (`origin/main`, 2026-12-03). A throwaway test in `pkg/orchestrator` (not committed; PR 3 recreates
it as the regression test) builds the real `pipeline.Service` and `connector.Service` over a real DB, with
`gomock` plugin and lifecycle services, and wraps the pipeline service so `Delete` blocks until released. Delete
passes its "no connectors attached" check and takes its mark, then blocks. `Connectors.Create` runs to completion on
the same pipeline. Delete is released.

```text
$ go test ./pkg/orchestrator/ -run TestRepro2992 -count=1 -v        # inmemory DB, then Badger v4.9.6
    Connectors.Create while Pipelines.Delete is between check and delete: err=<nil>
    Pipelines.Delete: err=<nil>
    pipeline Get after delete: err=pipeline "2079d7f2-..." not found
    Connectors.Delete(orphan): err=pipeline "2079d7f2-..." not found
    ORPHAN: connector 2bb1f57b-... points at deleted pipeline 2079d7f2-...
--- FAIL
```

Three facts from it. The orphan forms on both the in-memory and the Badger store. `Connectors.Delete` cannot remove it
(it fails at the pipeline lookup, `pkg/orchestrator/connectors.go:154`), so the only remedy today is editing the
store by hand. And the connector may own an external resource, a replication slot for example, that is now
unreachable through Conduit.

The processor shapes (`Processors.Create` against `Pipelines.Delete` or `Connectors.Delete`) and two `Update`s of one
entity have the same structure by code reading. They are **not run**; PR 3 adds a forced-interleaving test for each.

```mermaid
sequenceDiagram
    participant D as Pipelines.Delete(P)
    participant C as Connectors.Create(P)
    participant S as services
    D->>S: Get(P): ConnectorIDs == []
    D->>D: mark (granted; marks stack)
    C->>S: Get(P), validate, mark (granted)
    C->>S: connectors.Create + AddConnector(P), commit
    D->>S: pipelines.Delete(P)
    Note over S: connector.PipelineID = P, P is gone
```

## Constraints

- **No store or serialized-format change.** That keeps rollback a revert and needs no upgrade test for a format.
- **The lock cannot be a clustering primitive.** It is process-local state of the orchestrator, like `mutationMark`
  and `provisioning.pipelineLocks`. The ADR `20260704-single-node-engine.md` forbids membership and election in the
  engine, not a mutex in a service. Two Conduit processes against one store are the HA design's problem
  (`20261203-active-passive-ha-on-kubernetes.md`), not this one's.
- **Never hold the lock across an unbounded external call without a bound.** `Connectors.Delete` runs the plugin's
  delete hook, and `Validate` can start a plugin process. The hook has no timeout of its own: it runs under the
  request context (`pkg/connector/instance.go:249-271`).
- **Run admission must keep working.** `Start` is refused while a mark is held (#2961). The new lock must not make
  `Start` wait on a config writer, and must not be taken while the lifecycle is called.
- **API compatibility.** A new error code is additive. An existing call that used to succeed must not start failing
  for a reason a client cannot act on.
- **Error paths are the point** (CLAUDE.md, review conduct). The compensating writes of a failed call are config
  writes and must stay inside the lock.

## Alternatives considered

### A. A per-pipeline write lock in the orchestrator (chosen)

One keyed, reference-counted, ctx-aware mutex. Every write resolves to exactly one pipeline: a connector knows its
`PipelineID`, a processor's parent is a pipeline or a connector whose `PipelineID` is known, and none of these ever
changes after creation. The writer resolves the pipeline ID with an unlocked read, takes the lock, and re-reads
everything under it.

### B. Check again in the store (issue option 2)

Do the "no connectors attached" test and the delete inside one DB transaction, relying on the store to fail the
delete if a concurrent `AddConnector` committed.

Rejected, and the premise does not hold in this code. Reads come from memory, so a transaction that reads the
pipeline reads no store key and has nothing for the store to conflict on. Badger's conflict detection (commit fails
if a key the transaction read was written since) never fires. I ran the reproduction above on Badger v4.9.6 and
the orphan forms. Postgres does not help either: its default isolation is `read committed`
(`show default_transaction_isolation` on PostgreSQL 18.0 prints `read committed`), which does not detect a
concurrent change of a row the transaction did not write. Making B work would need a version field or compare-and-set
in the pipeline record, which is a serialized-format change with its own migration and upgrade test, and it still
would not cover two `Update`s whose rollbacks undo each other. It would also not work at all on the in-memory store.

### C. Make the lifecycle mutation mark exclusive (issue option 1, literally)

Change `TryLockForMutation` so marks exclude each other, and have writers wait or be refused.

Rejected, for three reasons. The mark is a counter under `publishMu` that exists to refuse `Start`; making it
exclusive couples run admission to config-write contention, so a slow connector delete could make a `Start` wait or
fail. It exists twice (`pkg/lifecycle` and `pkg/lifecycle-poc`), so exclusivity would be built and tested twice, and
the classic copy is on its way out (flip in v0.24, deletion in v0.25). And the mark is taken after the reads, which
is the wrong place. The mark stays as it is. The new lock sits above it in the lock order and is the orchestrator's own.

### D. One global orchestrator write lock

Rejected. One connector delete whose plugin hook hangs would stall every write to every pipeline until the request
context ends. Per pipeline bounds the damage to the pipeline that is already in trouble.

### E. Optimistic retry (read, write, detect a conflict, redo)

Rejected. It is option B in a loop and needs the same version field. It is also much harder to reason about with a
non-idempotent step in the middle, the plugin delete hook.

### F. Do nothing and document it

Not available. An orphan can hold a replication slot, and it cannot be removed through the API. CLAUDE.md does not
accept "documented limitation" for a resource-abandonment gap.

## Decision

### Lock scope

One lock per pipeline ID. The key is the ID of the pipeline the write touches.

| Write | Key |
| --- | --- |
| Pipeline `Update`, `Delete`, `UpdateDLQ` | the pipeline |
| Connector `Create` | `pipelineID` of the request |
| Connector `Update`, `Delete` | the connector's `PipelineID` |
| Processor `Create` | the pipeline, or the parent connector's `PipelineID` |
| Processor `Update`, `Delete` | the processor's parent pipeline, or its parent connector's `PipelineID` |

Reads (`Get`, `List`, `Inspect`) take no lock.

### The sequence of every write

1. **Resolve** the key with an unlocked read. If the entity or its pipeline is already gone, return the not-found
   error now.
2. **Do the slow, config-only work that needs no pipeline state**: `Validate` (which can start a plugin process),
   redacted-setting checks. These are the steps that must not run under the lock. Today `Connectors.Create` already
   runs `Validate` before its authoritative mark, so this keeps the existing shape.
3. **Acquire the lock**, ctx-aware, with a 5-second bound. On timeout return `orchestrator.pipeline_config_busy`.
4. **Open the DB transaction.** The order matters: a Badger transaction reads a snapshot taken when it begins, so
   starting one before waiting for the lock would give it a pre-wait view.
5. **Re-read everything under the lock** (the pipeline, the connector or processor, their attached lists) and redo
   every check: exists, `ProvisionedBy`, attached children, `IsActive`. The reads before the lock are hints for an
   early refusal. The reads under it are the authority.
6. Acquire the run-admission mark (`TryLockForMutation`) and write, exactly as today.
7. Commit, and run any rollback, **then release the lock last**. `defer unlock()` is declared first so it runs last,
   after `txn.Commit`, `txn.Discard` and `rollback.R`. Compensating writes stay excluded.

```go
// Shape only, not code to merge:
//   unlock := po.writes.lock(ctx, pipelineID)   // declared first, runs last
//   defer unlock()
//   var mark mutationMark; defer mark.release()
//   var r rollback.R;      defer r.MustExecute()
//   txn := db.NewTransaction(...)
```

Because every check is redone under the lock, a `Connectors.Create` that waited behind a `Pipelines.Delete` wakes to
a missing pipeline and returns `pipeline not found`. A `Pipelines.Delete` that waited behind a `Connectors.Create`
wakes to `ConnectorIDs != []` and returns `pipeline_has_connectors_attached`. Neither outcome is an orphan.

### Deadlock avoidance

One lock class, never two held at once: a write has exactly one key, and no call path moves a connector or processor
between pipelines. The full order, outermost first:

1. `orchestrator` per-pipeline write lock (new).
2. The DB transaction (opened after the lock).
3. The lifecycle's `publishMu`, as a leaf, through `TryLockForMutation` and its unlock (#2961).
4. The services' internal mutexes (`pipeline.Service.mu`, `connector.Service`, `processor.Service`), all leaves.

The rules that keep this acyclic, each checked by a test or by `go list`:

- Nothing below the orchestrator calls back into it. `pkg/lifecycle`, `pkg/lifecycle-poc`, `pkg/provisioning` and the
  services do not import `pkg/orchestrator` (checked: `git grep "orchestrator\." -- pkg/lifecycle pkg/lifecycle-poc
  pkg/provisioning` has no hits outside tests). PR 2 adds an import-boundary test so it stays true.
- The orchestrator never calls `Start`, `Stop` or `StopAndWait` while holding the lock. This is the rule the
  existing `mutationMark` comment already states for the mark.
- `provisioning` has its own per-pipeline lock (`pipelineLocks`, held for the whole of `ApplyPlan`), and takes the
  mark. It works only on pipelines with `ProvisionTypeConfig`, which the orchestrator refuses to write
  (`ErrImmutableProvisionedByConfig`, checked before any mark). The two domains are disjoint, so the two locks are
  never nested, in either order.
- The lock wait is ctx-aware and bounded, so even a cycle that slipped through ends in a coded refusal, not a hang.
- A panic in a write releases through the deferred unlock, as a panic does for the mark and `rollback.R`.

### Lock lifetime and memory

Reference-counted: the map entry is created by the first holder or waiter and removed when the last one leaves, as in
`lifecycle.lockStatus` (`pkg/lifecycle/fencing.go`). `provisioning.pipelineLocks` never removes entries and says why
(a free racing a lookup); a reference count taken under the map's mutex has no such window, and a deleted pipeline
leaves nothing behind. The lock is a `chan struct{}` of size 1 (or the `ctxMutex` pattern in
`pkg/lifecycle-poc/funnel/ctxmutex.go`), so a waiter can select on `ctx.Done()` and a timer.

### API latency

The lock is held across store writes and, for `Connectors.Delete`, the plugin delete hook. A Badger write is
microseconds to a few milliseconds; a Postgres store write is one network round trip per key. Contention exists only
between two writes to one pipeline. The cases that stay unchanged: writes to different pipelines, all reads, and
`Start` and `Stop`. The case that changes: the second of two simultaneous writes to one pipeline waits for the first.
A hung delete hook holds its pipeline's lock until the request context ends, and other writers to that pipeline are
refused after 5 seconds with a retryable code instead of piling up. Other pipelines are unaffected. I have **not
measured** any of this; PR 3 adds a benchmark of write throughput on one pipeline and the lock wait histogram below
makes it visible in production. No performance claim is made here.

### The refusal

New code `orchestrator.pipeline_config_busy`, gRPC `Aborted` (grpc-gateway maps it to HTTP 409; the mapping is to be
confirmed by a test in PR 3). Message names the pipeline and the operation holding the lock when known. Suggestion:
"another change to this pipeline is in progress; retry". The code is additive and listed in the error-code docs. A
client that does not know it sees a standard `Aborted`.

### Crash in the middle of a write

The lock is memory only, so a crash releases it. What a crash leaves is decided by the store, and every multi-key
write is already one transaction:

- `Connectors.Create`: the connector record and the pipeline's `ConnectorIDs` are written in one transaction and
  committed once (`pkg/orchestrator/connectors.go`, `txn.Commit`). A crash before commit leaves neither; after, both.
- `Connectors.Delete`: record removal and `RemoveConnector` are one transaction. The plugin hook is the one external,
  irreversible step and is outside it; that window is covered by `20261118-connector-force-delete-and-orphan-ledger.md`
  and #3137, not changed here.
- `Pipelines.Delete`: a single key (`persistDelete`).
- Processor writes: I read `pkg/orchestrator/processors.go` for the same shape and did not run it. PR 3 states the
  result per method in a table in its description.

So the lock does not need to be durable: a crash cannot produce an orphan, because the race is between two live
writers and the lock removes it. What a crash can leave is the pre-existing damage, handled next.

### Recovering existing orphans

Orphans may already exist in stores written by v0.20 through v0.22, so recovery is part of the fix.

1. **Detect, read-only, at startup.** After `initServices` has finished, which includes `ProvisionService.Init` (it
   writes, `pkg/conduit/runtime.go:1722`), and before the API serves, one pass finds connectors whose `PipelineID` has
   no pipeline, processors whose parent pipeline or connector has none, and (the reverse) pipeline or connector lists
   naming a child that does not exist. The reverse should be impossible given the single transactions above; the scan
   states it rather than assuming it. No writer is running, so the scan needs no lock and cannot misreport a record that
   is mid-create. Result: a coded warning per record (`orchestrator.orphaned_record`, with kind, ID, parent ID and
   suggestion), a gauge `conduit_orphaned_config_records{kind}`, and a finding in `conduit doctor` (which already
   supports `--json`).
2. **Remove through the existing calls.** `Connectors.Delete` and `Processors.Delete` treat "parent not found" as the
   orphan case. They skip only the parent lookup and `RemoveConnector`, which have nothing to act on. **They still run
   the run check.** `IsActive(pipelineID)` and `TryLockForMutation(pipelineID)` key on the ID alone and cost nothing, and
   "nothing can be running for a pipeline that does not exist" is an assumption, not a verified fact: a run could have
   been admitted before the pipeline record was removed, or the record could have been removed under a live run by the
   damage this document is repairing. If a run is found the delete is refused with the existing
   `pipeline.running` code (`orchestrator.pipelineRunningErr`). This is the fail-closed rule applied to the repair path.
   The rest is the normal path, including the plugin delete hook and the `force` semantics of the force-delete design.
   A hook that fails still refuses unless `force` is set, and a forced delete still writes the orphan-ledger entry. There
   is no new RPC and no new CLI verb. For a connector that never started there is no hook and the delete is a plain
   record removal.

   Lock key for an orphan. A connector orphan is keyed on its recorded `PipelineID`, the missing pipeline's ID, so the
   "one lock per pipeline ID" statement stays true. A processor orphaned under a missing connector has no pipeline ID the
   store can give us, so its key is the **connector ID**. That is a second key namespace in one map. Connector and pipeline
   IDs are both UUIDs minted by `uuid.NewString()` for API-created records, so they do not collide, and the map key carries
   a one-letter kind prefix (`p:` and `c:`) so it cannot collide even if an ID is user-chosen. If the orphaned connector
   record still exists, the delete resolves through it to the pipeline ID and uses that key; the connector-ID key is used
   only when the record is gone too.
3. **Never automatic.** The scan does not delete. A connector record can stand for a replication slot, and dropping it
   is exactly the destructive action the delete-hook design makes explicit.

Startup does not fail on an orphan. This is a deliberate reading of the fail-closed rule, which covers a point where
continuing could skip, duplicate or change records: an orphan has no pipeline, so no run ever reads it, and it cannot
touch the data path. It is reported at every start until removed. If DeVaris reads the rule more strictly, see open
decision 3.

## Failure modes

| What goes wrong | What happens | Where it shows |
| --- | --- | --- |
| Two writers to one pipeline race | The second waits, then redoes its checks under the lock. No orphan | `conduit_orchestrator_write_lock_wait_seconds` |
| Writer waits longer than 5 s | Refused with `orchestrator.pipeline_config_busy`, nothing written | `conduit_orchestrator_write_lock_refusals_total` |
| Request context cancelled while waiting | Waiter returns the context error, holds nothing | request log |
| Delete hook hangs while holding the lock | Writes to that pipeline are refused after 5 s; others unaffected; lock released when the request context ends | wait histogram tail, refusals |
| Panic inside a write | Deferred unlock, mark release and `rollback.R` run in that order | existing panic metrics |
| Write fails and rolls back | Compensating writes run before the unlock; a concurrent writer cannot see the half state | guard test |
| Process killed mid-write | Lock gone with the process; transactions are atomic, so no partial entity pair; startup scan reports old damage | gauge, `doctor` |
| Waiter's target was deleted while it waited | Returns not found (or `has_children` for a delete) from the re-read; no write | API error |
| Lock map entry leaks | Reference count removes it; a test asserts the map is empty after a stress run | test |
| Orphan delete while a run still exists for the missing pipeline's ID | Refused with the existing running code; nothing is removed | API error |
| Orphan delete races a new pipeline that reuses the ID | API-created pipelines get fresh UUIDs, so no reuse. Config-provisioned IDs are user-chosen, but the orchestrator never creates orphans for those (immutable) | none needed |
| Provisioning and orchestrator touch the same pipeline | Disjoint by `ProvisionedBy`; verified by the existing immutability check | existing error code |
| A second Conduit process uses the same store | The lock is process-local and does not help. Out of scope; fenced by the HA design | HA doc |
| Scan misreports during startup | The scan runs after `Init` and before the API listens, with no writer, so there is nothing to race | none |

Invariants. This touches config, not the record path, so invariants 1 to 4 are not at stake, and the document does not
claim to strengthen them. Invariant 5 (atomic state writes) is upheld by keeping every multi-key write in one
transaction, unchanged. Invariant 7 (graceful shutdown) is relevant only in that SIGTERM waits for in-flight
requests; a lock waiter returns on context cancel, so it cannot hold shutdown.

## Upgrade and rollback

No serialized format, protocol, config schema or store key changes. The lock is in memory. Upgrade is a restart.
Rollback is a revert. The additions are all additive: one error code, two metrics and one gauge, one `doctor` finding,
and the changed behavior of deleting an orphan (which failed before). A client that expected `Delete(orphan)` to fail
with `pipeline not found` would now see success; that is the intended repair, and it is noted in the release notes.

An upgrade test (PR 5) starts N with a store holding an orphan made by the reproduction above, upgrades to N+1, checks
the scan reports it, and checks `Connectors.Delete` removes it. Downgrade is safe: N ignores the scan, and a record
removed by N+1 stays removed.

Backport: not recommended. The fix changes orchestrator behavior and adds an error code. See open decision 5.

## Observability

- `conduit_orchestrator_write_lock_wait_seconds{op}` histogram. `op` is one of the nine methods, a fixed set.
- `conduit_orchestrator_write_lock_refusals_total{op}`. A rising count means a hung hook or a writer stuck behind one.
- `conduit_orphaned_config_records{kind}` gauge, `kind` in `connector`, `processor`, `dangling_reference`. Alert at `> 0`.
- A warning log when a write waited more than 1 second, naming the pipeline and the holder's method. Per the logging
  guideline, no log for the normal path.
- `conduit doctor` finding with `--json`, stable code `orchestrator.orphaned_record`.
- Runbook `docs/operations/orphaned-config-records.md`: symptom (gauge above zero, or a connector that exists but whose
  pipeline does not), diagnosis (`doctor`), remediation (delete through the existing call, with `force` if the hook
  cannot run).

## Test plan

Every bug fix ships with the test that would have caught it. PR 3 carries these, each verified to fail on `main`
without the fix and pass with it.

- **Forced interleaving, one per shape.** A wrapper service blocks between check and act, as in the reproduction:
  `Pipelines.Delete` against `Connectors.Create`; against `Processors.Create` on the pipeline; `Connectors.Delete`
  against `Processors.Create` on the connector; two `Connectors.Update`s of one connector with one rollback; two
  `Pipelines.Update`s. Assertions: no entity whose parent is missing, no list naming a missing child, and the loser got
  the documented error. Run on the in-memory store and on Badger.
- **Lock unit tests** (PR 2, `-race`): mutual exclusion per key, no exclusion across keys, ctx cancel while waiting,
  the 5-second bound with an injected clock, reference counting leaves an empty map, release on panic, a waiter woken
  after its key's last holder left.
- **Stress** (`-race`, repeated): N goroutines issue random writes over a few pipelines against real services; after
  quiescence the invariants "every record has its parent and every list names live children" hold and the lock map is empty.
  A `pgregory.net/rapid` model of the sequential semantics checks that each operation's outcome matches a plain map model.
- **Ordering of the lock and the transaction.** A test that holds the lock, lets a Badger transaction snapshot, and
  checks a writer that waits does not see a stale view. Fails if step 4 and step 3 swap.
- **Rollback stays inside the lock.** Failing `RemoveConnector` (the pattern already in
  `connectors_delete_rollback_test.go`) while a second writer waits: the waiter must not run until the rollback ends.
- **Guards**, marked `// guard: <name> tests=<regexp>` at the enforcement sites:
  `orchestrator-lock-before-txn`, `orchestrator-recheck-under-lock`, `orchestrator-unlock-after-rollback`. The guard
  mutation gate today covers `pkg/connector`, `pkg/lifecycle` and `pkg/lifecycle-poc`; PR 3 extends `tools/guardmut`
  to `pkg/orchestrator` and adds the three to `.github/guardmut-guards.txt` with an empty baseline.
- **Chaos** (PR 5, `tests/chaos`): a child process issues creates, deletes and updates in a loop against a real Badger
  store and is `SIGKILL`ed at random points; after restart the scan finds no orphan and every reference resolves.
- **Upgrade** (PR 5): described above.
- **Orphan removal:** a connector that never started, one that started (hook runs, with the mock plugin), a failing
  hook without and with `force`, and a processor orphaned under a missing connector.
- **Latency:** a Go benchmark of single-pipeline write throughput, before and after, committed with its config. No
  number is claimed until it exists.

## Verification of premises

Nothing here depends on an external service beyond the two stores, and both were checked rather than assumed.

| Premise | How it was checked | Result |
| --- | --- | --- |
| The race produces an orphan on the in-memory store and on Badger | Throwaway test at `7823a228`, `go test ./pkg/orchestrator -run TestRepro2992 -count=1 -v` | Orphan on both; output above |
| An orphan cannot be deleted through the API | Same test calls `orc.Connectors.Delete(orphan)` | `pipeline "..." not found` |
| Reads come from memory, so a store conflict cannot detect the race | Read `pkg/pipeline/service.go` (`Get`, `Delete`); Badger run above | Confirmed; orphan forms on Badger |
| Postgres default isolation is `read committed` | `psql -c "show default_transaction_isolation"`, PostgreSQL 18.0 | `read committed` |
| A Badger transaction reads a snapshot from when it begins | `conduit-commons@v0.14.0/database/badger/db.go:214` opens `d.db.NewTransaction(update)`; Badger's documented snapshot semantics | UNVERIFIED by a test here; the PR 3 ordering test is where it is exercised |
| gRPC `Aborted` maps to HTTP 409 in this API | grpc-gateway default mapping | UNVERIFIED; PR 3 asserts it |
| Processor writes are single-transaction like connector writes | Code reading of `pkg/orchestrator/processors.go` | UNVERIFIED by test |

## Effort estimate

Unit: agent-days. One agent-day is a focused day of author-session work including tests and local CI. A review round is
the fresh-context review plus fixes plus a CI re-run: 0.4 for Tier 1, 0.25 for Tier 2. Rounds are counted at 2 to 4 per
Tier 1 PR, with the number chosen per PR below.

| PR | Scope | Tier | Build | Rounds | Review | Total |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | This design doc, including the reproduction | 2 | 1.50 | 1 | 0.25 | 1.75 |
| 2 | `writelock` primitive, unit tests, import-boundary test | 1 | 1.00 | 3 | 1.20 | 2.20 |
| 3 | Wire into the nine writes, reorder to resolve, lock, txn, re-read; forced-interleaving tests; guards; `guardmut` scope extension; latency benchmark | 1 | 3.00 | 4 | 1.60 | 4.60 |
| 4 | Startup scan, gauge, `doctor` finding, orphan delete through existing calls | 1 | 2.00 | 3 | 1.20 | 3.20 |
| 5 | Chaos kill-mid-write and upgrade test | 1 | 1.50 | 2 | 0.80 | 2.30 |
| 6 | Runbook, error-code docs, `llms.txt`, changelog, guarantees page | 2 | 0.50 | 1 | 0.25 | 0.75 |
| | **Total** | | | | | **14.80** |

Sequence: 2 then 3 (3 depends on 2); 4 is independent of 3 except that the orphan delete path takes the lock, so it
follows 3; 5 follows 4. Target v0.23. The critical path is about 10 agent-days; PR 6 runs beside 5.

## Risk tier per PR

| PR | Tier | Why |
| --- | --- | --- |
| 1 (this) | 2 | Docs only. `docs/design-documents/` is not in the CODEOWNERS Tier 1 block, so the path floor is the default |
| 2 | 1 | New code under `pkg/orchestrator` (CODEOWNERS Tier 1 path) |
| 3 | 1 | Config write path, `pkg/orchestrator`, `tools/guardmut`, `.github/guardmut-guards.txt` |
| 4 | 1 | `pkg/orchestrator`, `pkg/connector` startup, delete of records that may own external resources |
| 5 | 1 | `tests/chaos` is a CODEOWNERS Tier 1 path |
| 6 | 2 | Docs |

## Open decisions for DeVaris

1. **Wait or refuse when the pipeline is already being written.** Recommendation, and the reviewer agrees: a bounded
   wait of 5 seconds, then refuse with `orchestrator.pipeline_config_busy`. The alternative is an immediate refusal,
   like `TryLockForMutation`. Immediate refusal is simpler and cannot hold a request, but it turns two ordinary
   near-simultaneous calls from a UI, a CLI and an agent into retry loops the caller has to write. A bounded wait costs
   a goroutine for at most 5 seconds. The 5 seconds is a constant, not a config key.
2. **Delete an orphan through the existing calls.** Recommend yes, with the run check kept (see above), hook first, and
   `force` as designed for `20261118-connector-force-delete-and-orphan-ledger.md`. The alternative is a new `repair`
   verb, which adds a surface for a case that should shrink to zero.
3. **Startup with orphans present.** Recommend warn, gauge and `doctor`, and start. The rule is fail-closed where
   continuing could skip, duplicate or change records, which an orphan cannot. If you want the stricter reading, the
   alternative is a refusal to start with a coded error, which turns an inert record into an outage, and needs the
   operator to delete by hand before Conduit starts. I do not recommend it.
4. **Release target.** Recommend v0.23, as the roadmap has it, with the order PR 2, 3, 4, 5.
5. **Backport to `release/v0.22.x`.** Recommend no. It changes orchestrator behavior and adds an error code, and the
   damage needs two writes to one pipeline within microseconds. If you want a v0.22 patch, the minimum is PR 2 and PR 3
   without PR 4.
6. **Per-pipeline or per-operation timeout for a hung delete hook.** Out of scope here (it belongs to the force-delete
   design) but it sets the worst case for a lock holder. Recommend a decision there, not a second bound here.

## Related

- #2992 (this issue), #2961 and #2991 (run admission, which this builds on and does not change), #3137 (rollback
  restores the same instance), #3058 and `20261118-connector-force-delete-and-orphan-ledger.md` (delete hook, `force`,
  ledger)
- `20260704-single-node-engine.md` (ADR: no election or membership in the engine)
- `20261203-active-passive-ha-on-kubernetes.md` (the process-local lock does not span two processes; the fence does)
- `docs/package_structure.md`, `docs/code_guidelines.md` (interfaces defined where used; wrap errors with `cerrors`)
- `pkg/orchestrator/orchestrator.go` (`mutationMark`), `pkg/provisioning/lock.go`, `pkg/lifecycle/fencing.go`
  (`lockStatus`, the reference-counted pattern)

## Implementation notes (PR 2 and 3, merged as one change)

Where the implementation differs from, or settles, what is written above.

- **Package.** The primitive is `pkg/foundation/writelock`, not under `pkg/orchestrator`, so that
  `pkg/provisioning` can take the same lock without importing the orchestrator.
- **Validated input is re-derived under the lock.** `Connectors.Update` and `Pipelines.UpdateDLQ` validate before the
  lock (a plugin process may start), using stored values a `***` setting or an omitted plugin stands for. Under the lock
  the same derivation is run again; if it differs from what was validated, the call is refused with
  `orchestrator.pipeline_config_busy` and a message that says the entity changed while the update was validated. This
  closes a lost update that a lock around only the write would have left.
- **The existing mutation mark is untouched.** The lock sits above it in the order; `Start` never waits on it.
- **Provisioning is not disjoint since the Kafka Connect REST adapter (#3567).** The statement "provisioning works only
  on pipelines with `ProvisionTypeConfig`" holds for `ApplyPlan` and startup `Init`. `ImportAPI` and `DeleteAPI` write
  API-provisioned pipelines, their connectors and their processors, in the same domain as the orchestrator, so they
  take this lock for the pipeline they write. The order is `provisioning.pipelineLocks` (held across `StopAndWait`),
  then this lock, then `StopAndWait`, then the mutation mark. The orchestrator never takes `pipelineLocks`, so the two
  cannot form a cycle. The lock is taken before anything is stopped, so a busy refusal changes nothing. Taken after
  `StopAndWait`, a refusal left a running pipeline stopped while the adapter answered "retry", and the retry restarted
  nothing (found in review). It is held across `StopAndWait`, which is safe because nothing under the lock calls into
  the orchestrator or waits on `pipelineLocks`; an orchestrator writer that meets it waits at most 5 seconds and is
  refused. It is released with the mark before the final `Start` and before the restart after a refused change.
  `runtime.go` builds one `*writelock.Locks` and passes it to `orchestrator.WithWriteLocks` and
  `provisioning.WithWriteLocks`; a test asserts the two are the same set. A busy refusal on the REST adapter is its
  retryable 409 (`conflict_retry`).
- **The restart after a refused change can lose a race, and fails closed.** After `position_reset_refused`, `ImportAPI`
  releases the mark and the lock and then restarts the pipeline. An orchestrator write queued on the pipeline may take
  the lock and its mark in that gap, and the restart is then refused (`config_changing`) and returned as
  `provisioning.refused_pipeline_not_restarted`: the pipeline stays stopped and the error says so. Holding the lock
  across `Start` would remove the race and would break the rule that the lifecycle is never called under it, so it was
  not done.
- **Not in this change:** the startup scan, the orphan removal through the existing delete calls, the chaos and upgrade
  tests (PR 4 and 5 of the plan above).
- **Found while testing, not fixed here:** on Badger a failed `txn.Commit` discards the transaction, and the rollback of
  `Connectors.Update` and `Processors.Update` writes through it, which makes `rollback.R.MustExecute` panic. The
  `Delete` rollbacks were fixed for this in #3137; the `Update` rollbacks were not. The interleaving test for two
  updates therefore runs on the in-memory store only.
