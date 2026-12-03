# Active/passive high availability on Kubernetes

Roadmap: v0.23 "Design doc: active/passive HA on Kubernetes, approved so the v0.24 build starts from it", and the v0.24
items "Active/passive HA on Kubernetes: lease, failover, resume from checkpoint, chaos-tested" and the Helm chart.
Implementation risk tier: **1** (position store, delivery under failover). This document is design only: no product code.

## Summary

Run two Conduit pods. One is the leader and runs the engine. The other is a standby and runs nothing but a small
supervisor. When the leader dies, the standby takes over and every pipeline resumes from its last durable position.
The engine stays single-node, as `20260704-single-node-engine.md` requires. All distribution is outside it, in three
parts:

1. **A supervisor, `conduit-ha`**, a separate binary in its own Go module, which is PID 1 of the container. It holds a
   Kubernetes `Lease` and starts `conduit run` as a child only while it is the leader. It kills the child itself when
   it can no longer prove it is the leader. The engine contains no Kubernetes client and no election code.
2. **A fence in the store.** Leadership is not enough, because a paused process can wake up after its lease expired.
   The Postgres store gets a one-row epoch table and a trigger on the store table. Each leader bumps the epoch before it
   starts the engine and passes it in the connection string. The database then refuses every write from an older
   epoch. This needs no engine change: it is a trigger plus a libpq `options` parameter, both of which I ran.
3. **Postgres as the state store** in HA mode. The Badger default stays for a single instance. HA on a shared volume is
   not offered (see _State store location_).

Planned handover (a rolling update, a drain) takes about the engine's drain time. A crash takes about the lease
duration plus engine start plus resume. **None of the failover times is measured yet.** The model is below, the
suite that measures it is PR 5, and no number is promised until it has run.

One thing this design does not claim: that the two engines can never overlap at all. A frozen process can run for a
moment after its lease is gone. What the design guarantees is that its position writes are refused, so positions never
regress, and that its overlap is bounded. During that overlap it can still deliver to destinations, which at-least-once
allows, but which can reorder records at the destination across the failover. That is a question for invariant 4 and
it is open decision 1.

## Context

### What exists

- **A single-node engine by ADR.** "No membership, no leader election, no gossip, no consensus in the engine.
  ... High availability = active/passive, resume-from-checkpoint. An instance dies, the scheduler reassigns its
  pipelines, and each pipeline resumes from its last checkpoint. ... No consensus and no warm standbys in v1."
  (`20260704-single-node-engine.md`.) ROADMAP principle 8 says the same, and CLAUDE.md lists it under things to never do.
- **A position store with three backends**: Badger (default), Postgres and SQLite (`pkg/conduit/config.go`,
  `DBType*`). The Postgres backend is a table `(key varchar primary key, value bytea)` written with
  `INSERT ... ON CONFLICT (key) DO UPDATE` and `DELETE` (`conduit-commons@v0.14.0/database/postgres/db.go:96-170`).
  Connectors acknowledge to the upstream only after the position write is durable (`Source.onPersistFlushed`,
  `docs/architecture/guarantees.md`, Guarantee 1), so a position the store refused is a position the plugin was never told
  about.
- **No guard against two processes on one store.** The Badger backend takes a directory lock (below), but that is local
  to one filesystem. The Postgres backend has none: `git grep -i "advisory\|flock"` over `pkg`, `cmd` and the commons
  `database` package finds no lock. Two `conduit run` processes pointed at one Postgres store both run today, and both
  write positions. I did not start two engines to watch it; the claim is from the absence of any guard in the code and is
  marked UNVERIFIED by a run. It is the reason the fence cannot be only a convention.
- **A deploy story without HA.** `deploy/` holds examples (Compose, systemd, ECS, Nomad) and states the stop timeout
  rule: SIGTERM drains and checkpoints, the runtime gives up after 30 s, so the orchestrator's kill timeout is 45 s
  (`deploy/README.md`; Guarantee 4). The Helm chart and the operator are both v0.24 items and neither exists.
  `/healthz` and `/readyz` exist (`pkg/conduit/readyz.go`).
- **The partition-claims RFC** (`20260723-partition-claims-protocol.md`, accepted, protocol ships in v0.24) reserves wire
  vocabulary for running one pipeline's source across several instances (Level 2). It builds no scheduler, claim store,
  lease or fencing. It lists "per-unit checkpoint store" and "fencing implementation" as deferred forward dependencies it
  creates. This document is not that.

### Which level of scale-out this is

| Level | What | Where | Status |
| --- | --- | --- | --- |
| HA (this document) | One instance's pipelines survive the loss of that instance | supervisor plus store fence | design |
| 1, fleet sharding | Pipelines bin-packed over instances | operator, v0.24 | roadmap |
| 2, hot-pipeline parallelism | One pipeline's source split over instances by claims | scheduler, after the RFC's protocol | RFC accepted, no scheduler |

The Lease here covers a whole instance, not one pipeline: the leader runs every pipeline its configuration provisions.
Per-pipeline or per-claim ownership is Levels 1 and 2 and the operator's job.

### Verified against real software

Premises about external systems, each with the command and its output. Environment: macOS, PostgreSQL 18.0
(`/opt/homebrew/opt/postgresql@18`), `psql` and `pg_recvlogical` 18.0, Go with `pgx/v5 v5.11.0` and
`github.com/dgraph-io/badger/v4 v4.9.6` as pinned in this repo's `go.mod`. A local cluster, not a Kubernetes one.

**1. An epoch trigger fences a zombie writer, and a new leader's bump waits for the zombie's in-flight transaction.**

```
create table fence(id int primary key, epoch bigint not null); insert into fence values (1, 1);
create table conduit_store (key varchar primary key, value bytea);      -- same shape as the commons store table
-- trigger conduit_fence_check() BEFORE INSERT OR UPDATE OR DELETE FOR EACH ROW:
--   mine := current_setting('conduit.epoch', true)::bigint     (raise if unset)
--   select epoch from fence where id = 1 FOR SHARE             (raise if epoch <> mine)
```

Zombie session (epoch 1) opens a transaction, upserts `pos`, sleeps 3 s, commits, then upserts again. A second session
(the new leader) runs `UPDATE fence SET epoch = 2` one second after the zombie's first write:

```
Z: INSERT ... ON CONFLICT (key) DO UPDATE ...      INSERT 0 1        (inside the 3 s transaction)
N: bump_start 14:20:33.624539
Z: COMMIT
N: UPDATE 1 ; bump_done 14:20:35.349508                               (waited 1.72 s, until Z committed)
Z: INSERT ... ON CONFLICT (key) DO UPDATE ...      ERROR:  conduit.fence: epoch 1 is stale, current is 2
```

A session with no epoch is refused (`ERROR: conduit.fence: no epoch on this session`). A session with epoch 2 writes
and deletes. A `DELETE` that matches no row does not fire a row trigger and is not refused (`DELETE 0`), which is
harmless because it changes nothing. A separate run with a plain `UPDATE ... WHERE epoch = 1` row-lock check (no
trigger) showed the same wait and refusal. Isolation was `read committed` (`show default_transaction_isolation`).

**2. The epoch reaches every pooled connection through the connection string, with this repo's driver.**
A throwaway program in the repo module, `pgxpool.New(ctx, "postgres://...?options=-c%20conduit.epoch%3D1")`:

```
epoch seen by pgxpool session: 1 <nil>
write with stale epoch 1 (current 2): ERROR: conduit.fence: epoch 1 is stale, current is 2 (SQLSTATE P0001)
```

The engine already takes a connection string (`db.postgres.connection-string`), so the supervisor supplies the epoch through
the environment and nothing in the engine changes.

**3. A logical replication slot admits one consumer, which fences the source side of a Postgres CDC pipeline for free.**
`pg_create_logical_replication_slot('s1','pgoutput')`, one `pg_recvlogical -S s1 --start` running, a second started:

```
ERROR:  replication slot "s1" is active for PID 10654
s1|t|10654            (pg_replication_slots: active = t)
-- first consumer kill -9, one second later:
s1|f|                 (active = f; the slot is free)
```

So a zombie CDC reader locks the successor out until Postgres notices the dead connection. After a process kill on the
same host that took under a second. After a network partition it depends on server-side timeouts (`wal_sender_timeout`,
TCP keepalives) and is **UNVERIFIED**: it could stretch failover by that long. The fence does not depend on it.

**4. Badger refuses a second opener of a directory on one host**, which is why Badger cannot be shared:

```
first open err: <nil>
second open err: Cannot acquire directory lock on "...". Another process is using this Badger database. err: resource temporarily unavailable
```

This is a local `flock`. Whether it holds on a network filesystem is **UNVERIFIED** and not relied on.

**5. Kubernetes Lease compare-and-set and leader election timing are UNVERIFIED.** I created a `kind` v0.20.0 cluster
(server v1.27.3, `kubectl` v1.29.0) to measure these. The host was at a load average above 120 from other work and the
API server answered `TLS handshake timeout` on most calls. I got one observation: a `replace` carrying
`resourceVersion: 642` succeeded and moved it to 759. I could not complete the stale-`resourceVersion` conflict test, and I
ran no election. The cluster was deleted. Everything below about Lease semantics, client-go timings and pod behavior is
from documentation and memory, is labeled as such, and is what PR 5 verifies before anything is promised.

## Constraints

- **No clustering primitive in the engine.** The engine must not import a Kubernetes client or an election library. PR 4
  adds an import-boundary test: nothing under `pkg/` or `cmd/conduit` may import `ha/` or `k8s.io/...`.
- **Invariants 1 to 7 hold across a failover.** Positions never regress (2). A record is never skipped (3). A record is
  never acked upstream before it is durably handled (1). Ordering is per source partition (4): see open decision 1.
  State and checkpoint writes stay atomic (5). Schema handling is not touched (6). SIGTERM drains and `kill -9` is
  recoverable (7).
- **No warm standby of the engine** (ADR). The standby holds no pipeline state and reads no source.
- **Fail closed at decision points.** A supervisor that cannot tell whether it is still the leader must stop the engine,
  not log a warning and continue. The unsafe choice, running without a lease, is an explicit, loudly named opt-in.
- **Catalogue the external-state failures** of everything the engine depends on (below).
- **Backward compatibility.** The store format is unchanged for a non-HA install. HA adds a table and a trigger and
  removing them returns the store to what it was. A store written under HA must be readable by the engine without HA.
- **Open source.** The supervisor, the chart and the fence are Apache-2.0. Nothing is gated (ROADMAP principle 9).
- **No new dependency in the engine module.** `k8s.io/client-go` is large. It lives in a separate module (`ha/go.mod`).
- **Every CLI command supports `--json`**, and every user-facing error has a stable code, the failing config path and a fix.

## Alternatives considered

### A. Supervisor, Lease and a store fence (chosen)

Described above. Election is Kubernetes' own `Lease`, the fence is the database's own transaction ordering, and the
engine is untouched.

### B. Leader election inside the engine

Embed client-go `leaderelection` in `pkg/conduit` and start pipelines only when elected.

Rejected. It is the thing the ADR forbids ("well-meaning clustering PRs are rejected and pointed at this ADR"), it
puts `k8s.io/client-go` in the embeddable library, and it fixes the deployment target into a library that people embed
in programs that are not on Kubernetes. It also protects nothing the fence does not: an in-process elector shares the
fate of the process it is trying to stop.

### C. One replica and Kubernetes' own rescheduling, no lease

A StatefulSet or Deployment with `replicas: 1`; when the node dies, Kubernetes starts the pod elsewhere.

Rejected as HA. Detection waits on the node controller and pod eviction, whose default for an unreachable node is a
`tolerationSeconds` of 300 (documented Kubernetes default, **UNVERIFIED** here), so recovery from a node loss is minutes.
A StatefulSet also keeps its at-most-one promise only while the node's state is unknown or confirmed; a force delete
breaks it. There is no fence at all. This stays as the documented non-HA topology that the existing Helm item
("static pipeline-to-instance assignment") gives.

### D. Election through the database instead of Kubernetes

A Postgres advisory lock held on a session by the supervisor, with no Kubernetes API access needed.

Not chosen for v0.24, because failure detection then rides on TCP and server timeouts, not on a lease duration the
operator sets and can reason about, and a Kubernetes install already has the Lease API with RBAC. It has a real upside:
it works on ECS and Nomad too, and the ADR allows "Postgres- or Kubernetes-lease-backed" state for the scheduler.
The supervisor's election step is small enough to take a second backend. I do not define an interface for it now: an
interface needs two implementations to earn its place. Revisit when a non-Kubernetes HA target is asked for.

### E. Active/active through partition claims

Not HA. The RFC defines claims for scale, not failover, and builds no scheduler. Claims also need per-unit checkpoint
stores and fencing, which this design does not provide (see _Fit_).

### F. Warm standby engine

Rejected by the ADR. A standby that reads a source holds a replication slot, consumes a consumer-group seat or reads
files, and doubles the external-state surface for a second or two of faster failover.

### G. Fence on a storage volume

A ReadWriteOncePod PVC with Badger, so the storage layer admits one pod.

Not offered. A volume gives pod-level exclusivity only if the CSI driver enforces it, detach after a node loss is slow
and driver-dependent, and a frozen process can still hold a mount that the driver considers released. Nothing on the
write path checks it, so it is a hope, not a fence. See _State store location_.

## Decision

### Topology

- A `StatefulSet` of 2 replicas, stable names `conduit-0` and `conduit-1`, one `Lease` named after the release. The
  Lease identity is the pod name. Using the pod name makes a restarted pod's identity the same, which is why the epoch
  is **not** taken from the Lease (below).
- `podManagementPolicy: Parallel`, a `PodDisruptionBudget` of `minAvailable: 1`, `terminationGracePeriodSeconds: 60` (the
  engine's drain is bounded by 30 s, the example deployments use 45 s kill timeouts), and anti-affinity across nodes.
- RBAC in the release namespace: `leases` `get`, `create`, `update` (`create` cannot be limited by name; `get` and `update`
  can, to the one Lease), and `pods` `patch` limited by `resourceNames` to the two pod names, for the role label.
- **The standby is Ready; only the leader is routed to.** If readiness meant "is leader", a StatefulSet rolling update, which
  waits for each pod to be Ready, would stall on the standby. (Documented behavior of rolling updates, **UNVERIFIED** by a
  run here.) So `/readyz` of the supervisor means "the supervisor is healthy". The supervisor sets the pod label
  `conduit.io/role=leader` while it leads and removes it when it stops, and the chart's Service selects on that label.
  A stale label is a routing error, not a data error: the standby listens on the supervisor's probe port only, so a
  request routed to it is refused.

### The supervisor

A small program, `conduit-ha run -- conduit run ...`, with `fence install|status|bump`, each with `--json`. It starts as
a candidate and loops:

1. **Acquire** the Lease with client-go `leaderelection` (documented parameters: `LeaseDuration` 15 s, `RenewDeadline`
   10 s, `RetryPeriod` 2 s, the values `kube-controller-manager` uses, with `ReleaseOnCancel` on; client-go requires
   lease duration greater than renew deadline greater than `1.2 x` retry period). **UNVERIFIED** here.
2. **Fence.** Verify that the trigger is installed on the store table (`pg_trigger` lookup; absent means do not start,
   code `ha.fence_missing`), then `UPDATE conduit_fence SET epoch = epoch + 1 RETURNING epoch`. The epoch comes from
   the table that enforces it, so it does not depend on any Lease field, and it survives a human editing the Lease. The
   statement waits for the previous leader's in-flight store transactions (observed 1.72 s against a 3 s transaction). It
   has a 30-second timeout; on timeout the supervisor releases the Lease and reports `ha.fence_timeout`.
3. **Start the child** with the epoch added to the connection string as `options=-c conduit.epoch=<n>`, passed through
   `CONDUIT_DB_POSTGRES_CONNECTION_STRING`. The engine sees an ordinary connection string.
4. **Mark the leader** once the child's `/readyz` is ready: label the pod.
5. **Stay leader**, renewing every retry period. The supervisor keeps two independent reasons to kill the child:
   - **Lease:** it fails to renew for `RenewDeadline`, or sees another holder. It sends SIGKILL, not SIGTERM: it can
     no longer prove it may write, so it does not wait for a drain that would write.
   - **Fence watch:** every second it reads `conduit_fence`. An epoch that is not its own means a successor exists: SIGKILL.
     This covers a supervisor and engine that were frozen together and wake with stale timers.
6. **On SIGTERM** (planned handover): forward SIGTERM to the child, wait for the drain, release the Lease, exit. The standby
   acquires on its next retry. A drain that overruns the grace period is killed by the kubelet and recovers like a crash
   (invariant 7).
7. If the child exits by itself, the supervisor drops the label, releases the Lease and exits non-zero, so the other pod
   becomes leader and this one restarts as a candidate.

Because `RenewDeadline` is shorter than `LeaseDuration`, a leader that stops being able to renew stops its engine before a
standby is allowed to take the Lease, as long as the supervisor's own clock runs. The standby judges expiry by time it has
itself observed since it last saw the Lease change, not by comparing wall clocks between nodes (documented client-go
behavior, **UNVERIFIED** here), so node clock offset does not matter. Clock rate drift does, and is small against 15 s.

### The fence

Two objects, created by `conduit-ha fence install` from the same configuration the engine reads (so the table name matches
`db.postgres.table`):

```sql
-- Shape only; the PR carries and tests the real DDL.
CREATE TABLE conduit_fence (id int PRIMARY KEY CHECK (id = 1), epoch bigint NOT NULL);
-- trigger function: read current_setting('conduit.epoch', true), take
--   SELECT epoch FROM conduit_fence WHERE id = 1 FOR SHARE, raise if unset or different.
-- trigger on the store table: BEFORE INSERT OR UPDATE OR DELETE FOR EACH ROW.
```

Why this ordering is sound. The trigger takes a shared lock on the fence row, held to the end of the writer's
transaction. The bump takes an exclusive lock, so it waits for every in-flight store transaction of the old epoch to
finish and then changes the epoch. Any transaction of the old epoch that starts afterward reads the new epoch and raises.
So every write the old leader ever committed happened before the bump, and the new leader's engine, started after the
bump, reads all of them when it initializes. Positions therefore never regress, with no dependence on the old process
being dead. Shared locks do not conflict with each other, so concurrent writers of the live epoch do not serialize on
the fence row. The cost of the extra lookup per write is **unmeasured**; PR 2 benchmarks position persists with and
without the trigger and publishes the result before claiming anything.

Failure of the fence itself fails closed. No epoch on the session: refused. Trigger missing: the supervisor will not start
the child. Fence table missing: same. A second Conduit pointed at the store by hand, with no epoch, gets refused writes
instead of silently interleaving positions.

Reads are not fenced. A zombie can read; reading changes nothing.

### State store location

HA mode requires the Postgres store. The Badger default stays for single instances, and `conduit-ha` refuses to start in
HA mode on any other `db.type` (code `ha.unsupported_store`). Reasons:

- The fence is a property of a shared, transactional store. Badger's directory lock (fact 4) is local to one host and one
  filesystem, and it does not stop a process that holds an old file handle on a different host.
- A volume that moves between nodes brings detach delay on node loss, driver-specific semantics, and no check on the
  write path.
- SQLite has the same shape as Badger for this purpose.

HA is then as available as Postgres. If the store is down, no engine can commit, the Lease is unaffected, and a failover
does not help. Make Postgres highly available separately (managed multi-AZ, CloudNativePG). The runbook says so.

### Failover time

A model, with its terms, not a measurement:

```
crash:    detect + fence + start + resume
detect  = at most LeaseDuration + RetryPeriod (15 s + 2 s at the defaults above)
fence   = the longest in-flight store transaction of the old epoch (seen: 1.72 s against a 3 s one; usually milliseconds)
start   = process start + connector open
resume  = replay from the last durable position at the connector's rate (Postgres CDC: the slot has not advanced past it)

planned:  drain (SIGTERM, bounded by 30 s) + acquire (RetryPeriod, 2 s) + fence + start + resume
```

The detect term is set by configuration, so it is bounded by what the operator chooses. The rest is unmeasured. For a
Postgres CDC pipeline, fact 3 adds an unmeasured term if the old reader's connection lingers. PR 5 runs the failure
matrix on a real cluster, records detect, fence, start and resume separately for each scenario over at least 20 runs,
commits the configs, and reports median and spread, not the best run. Until it does, no failover number goes in public docs.

Tuning has a cost. A shorter lease detects sooner and turns a slow API server into a failover. A longer one is calmer
and slower.

### Split brain

| Scenario | What happens | Overlap |
| --- | --- | --- |
| Leader cannot reach the API server, standby can | Leader kills its engine at `RenewDeadline` (10 s); the standby acquires after `LeaseDuration` (15 s) | none, if the supervisor's clock runs |
| Neither can reach the API server | No leader after the current one's `RenewDeadline` | none; availability is lost |
| Whole control-plane outage | Same: the leader stops its engine. Fail closed | none; see open decision 2 |
| Leader killed (SIGKILL, OOM, node loss) | Lease expires, standby acquires, bumps, starts | none |
| Leader process frozen past the lease (SIGSTOP, VM pause), then resumes | Its position writes are refused from the bump on; it is killed by the Lease check or the fence watch within one retry period or one second | **bounded, see below** |
| Standby acquires but cannot reach Postgres | It cannot bump, so it does not start the engine; it keeps the Lease and retries (it must not release it and flap) | none |
| A human edits the Lease so two pods think they lead | The two bumps serialize in Postgres; the later epoch wins and the other's writes are refused; its fence watch kills it | at most one fence-watch interval |
| Engine started by hand against the store with no epoch | Every position write is refused | none |

The bound on the frozen-leader overlap. A frozen leader's engine can keep reading and delivering after it wakes, until
its first refused position write or until the supervisor kills it. Its position writes are batched by the persister, with
a default delay of 1 s (`DefaultPersisterDelayThreshold`, `pkg/connector/persister.go:31`), and its un-flushed acks are
bounded by the ack backlog bound (#3446). So the overlap is on the order of the persister delay plus one in-flight batch,
plus the supervisor's one-second fence watch. During that time it can deliver records that the successor delivers again:
duplicates, which invariant 3 allows, and possibly out of order against the successor's deliveries at the same
destination, which is the part open decision 1 is about. Its source plugin is never told about the acks it could not
persist, so for a Postgres CDC pipeline the slot does not advance for them either.

### External-state catalogue

What can happen to the systems behind a pipeline while HA is moving the engine around, and what covers it:

| System | Case | Covered by | Status |
| --- | --- | --- | --- |
| Position store | Zombie writes after a successor started | Epoch fence | Verified on PostgreSQL 18.0 (fact 1, 2) |
| Position store | Postgres down during failover | Standby cannot bump, keeps the Lease, no engine starts | Test in PR 5 |
| Position store | Fence trigger dropped or never installed | Supervisor refuses to start the child | Test in PR 2 |
| Postgres CDC source | Old reader still holds the slot | Slot admits one consumer; successor retries open | Verified locally (fact 3); partition case UNVERIFIED |
| Postgres CDC source | Zombie acks LSN beyond Conduit's position | Plugin acks only after the position flush, which the fence refuses | Code reading of Guarantee 1; PR 5 asserts it |
| Kafka consumer-group source | Old member still in the group during failover | Group rebalance after session timeout; two members briefly split partitions, duplicates possible | UNVERIFIED; PR 5 on a real broker |
| Kafka consumer-group source | Group offsets and Conduit position disagree | Per the RFC, Kafka assigns partitions itself (`MODE_EXTERNALLY_MANAGED`) | UNVERIFIED |
| File and S3 sources | Position in the Conduit store, no upstream state | Fence on the store | Covered by fact 1 |
| Destinations | Zombie writes after the successor started | At-least-once duplicates; destination idempotence is its own | Accepted; open decision 1 |
| Kubernetes API | Lease modified, deleted or unreachable | Fence is independent of the Lease; unreachable means the leader stops | Fence verified; Lease behavior UNVERIFIED |
| Kubernetes API | Pod label patch fails | Routing error only | Test in PR 5 |

A case that cannot be fixed yet stays in the PR 5 suite as an expected failure with the reason.

### Fit with the partition-claims RFC, the operator and the Helm chart

- **Partition claims.** This design does not implement any of the RFC and does not make it harder. It is the first
  concrete instance of what the RFC lists as a deferred dependency, "a fencing implementation": an epoch checked by the
  store. Claims will need an epoch per claim unit, written with that unit's checkpoint. The single-row fence here is not
  that, and I do not generalize it ahead of the claims design. When claims are designed, this fence is a reference for the
  mechanism, not a schema to extend.
- **Operator (v0.24).** The operator is the scheduling brain. When it exists it can replace step 1: instead of electing
  through a Lease, `conduit-ha` runs in an operator-directed mode where the operator says which pod leads and the
  supervisor still bumps the fence and still kills the child on its own timers. The fence and the supervisor's child
  management carry over. The Lease election is the part the operator replaces. This is a direction, not part of this
  design's build.
- **Helm chart (v0.24).** The chart's "static pipeline-to-instance assignment" is replicas 1 with no supervisor. HA mode is
  a values switch on the same chart: two replicas, the supervisor as the container command, the RBAC above, the
  Service selector on the role label, and the Postgres connection string as a required value. The chart item and PR 6
  here are sequenced together; PR 6 does not start before the chart has a first release.

## Failure modes

The split-brain table and the external-state catalogue cover the dangerous ones. The rest:

| What goes wrong | What happens | Where it shows |
| --- | --- | --- |
| Both pods Pending or unschedulable | No leader | `conduit_ha_is_leader` sums to 0; alert |
| Leader and standby flap | Each failover costs a restart; a slow API server turns into repeated elections | `conduit_ha_lease_transitions_total` rate |
| Fence bump times out | Lease released, `ha.fence_timeout`, the other pod tries | log, code, metric |
| Fence trigger cost under load | Unmeasured; PR 2 benchmark | benchmark |
| Supervisor crashes while the engine runs | The child dies with the container (same cgroup), the Lease expires, the standby takes over | pod restart count |
| Engine crashes, supervisor alive | Supervisor releases the Lease and exits; failover at the next retry | child exit metric |
| Rolling upgrade | Upgrade the standby, SIGTERM the leader (drain), the upgraded standby leads; this is the base of the operator's checkpoint-aware upgrade | PR 5 scenario |
| Downgrade of the engine under HA | Store written by N+1 must be readable by N under the existing compatibility rules; the fence is unrelated to the record formats | upgrade test |
| Chart value `ha.enabled` turned off | The trigger stays installed and would refuse an engine with no epoch. `conduit-ha fence uninstall` is the documented step, and the engine's refusal is coded `store.fence_epoch_missing` with that fix in its text | runbook |
| Clock rate skew between nodes | Lease judged on locally observed time; skew of rate, not offset, matters | none needed at 15 s |
| Postgres failover (promotion) | Connections reset; engine run fails and recovers; fence row and trigger replicate with the table | PR 5 scenario |
| Time-based reasoning wrong (VM freeze, no monotonic time across suspend) | Fence watch and the store fence are the backstop | split-brain table |

The fence-trigger error text must reach the operator as a stable code. The engine's persist path logs the Postgres error;
PR 2 checks the text and maps the `conduit.fence:` prefix to the code `store.fence_stale_epoch` in the supervisor's log
reading, without engine changes. If that proves fragile, the alternative is to give the trigger a dedicated SQLSTATE and
have the engine classify it, which is a small engine change that needs DeVaris's decision (open decision 6).

## Upgrade and rollback

- **No change to the store for a non-HA install.** The fence table and trigger are created only by `conduit-ha fence install`.
- **Enable HA:** install the fence (one transaction), deploy two replicas. The engine binary is unchanged.
- **Disable HA:** `conduit-ha fence uninstall` drops the trigger and the table; the store is then exactly what it was.
  A forgotten trigger fails closed (the engine's writes are refused with a coded, actionable message), which is loud and safe.
- **Rollback of the engine version under HA:** the existing N+1 compatibility rules apply; the fence adds no record format.
- **Rollback of the supervisor:** the image tag changes the supervisor binary only. The fence DDL is versioned by a
  comment on the table and read by `fence status`; a supervisor refuses a fence version it does not know.
- A new serialized object, the fence table, is covered by an upgrade test (PR 7): a store from N, install, run, fail over,
  uninstall, and N runs it.

## Observability

Supervisor metrics on their own port, names fixed:

- `conduit_ha_is_leader` (0 or 1), `conduit_ha_epoch`, `conduit_ha_lease_transitions_total`,
  `conduit_ha_renew_failures_total`, `conduit_ha_fence_bump_seconds` (histogram), `conduit_ha_fence_watch_kills_total`,
  `conduit_ha_child_restarts_total`, `conduit_ha_failover_seconds` (the standby's observed time from the last Lease change it
  saw to the child being ready).
- Kubernetes Events on acquire, loss, and fence failure; structured logs with stable codes `ha.fence_missing`,
  `ha.fence_timeout`, `ha.unsupported_store`, `ha.lease_lost`.
- Alerts: no leader for more than two lease durations; lease transitions above N per hour (flapping); a fence bump over 10 s;
  any `fence_watch_kills`; the pod label out of agreement with the Lease holder.
- Runbooks under `docs/operations/` (symptom, diagnosis, remediation): no leader, flapping, fence refused writes, how to
  turn HA off, Postgres down during failover.
- The engine's existing `/readyz` and `conduit_pipeline_*` metrics are unchanged and still describe the leader.

## Test plan

The suite is the design's evidence. Each item names where it runs.

- **Unit** (`ha/`, fake clientset): acquire, renew, loss, release on SIGTERM, label handling, the 30-second bump timeout, the
  decision order (fence before start, kill before release), `-race`.
- **Property** (`pgregory.net/rapid`): a model of N supervisors with arbitrary pauses against a fake Lease and a fake fence:
  the committed epoch sequence is monotonic, no write with a stale epoch commits, and a bump never returns while an old-epoch
  transaction is open.
- **Fence integration** (real Postgres, `integration` tag, own compose project): concurrent bump and writes, the zombie
  transaction ordering from fact 1, `kill -9` of a writer mid-transaction, trigger missing, no epoch, uninstall and reinstall,
  a replicated Postgres promotion if the CI can run one, and the benchmark of position persists with and without the trigger
  (benchi discipline: committed configs, median and spread).
- **Chaos on a real cluster** (`tests/ha`, kind in CI, nightly plus on PRs that touch `ha/`): kill the leader pod with a zero
  grace period; SIGKILL the supervisor; SIGSTOP the leader for longer than the lease and then SIGCONT; partition the leader from
  the API server and from Postgres with a NetworkPolicy; stop the API server; restart Postgres; rolling update; node drain; kill
  both pods. After every scenario the checks are: the destination holds every source record at least once and the source
  sequence has no gap; the persisted position never decreased (an audit of the store's write history); duplicates are counted
  and bounded; the per-destination order violations, if any, are counted and reported; failover phases are recorded.
  Scenarios that need an unverified premise (Kafka group overlap, slot release after partition) run as expected failures
  until measured, with the reason.
- **Upgrade and downgrade** (`tests/upgrade`): described above.
- **Guards**, marked `// guard: <name> tests=<regexp>`: `ha-fence-before-start`, `ha-kill-before-release`,
  `ha-trigger-present-before-start`. The guard mutation gate is extended to `ha/` in PR 3.
- **Soak:** a 24-hour run with a leader kill every 10 minutes, memory and goroutine leak checks on the supervisor.
- **Fuzz:** the supervisor parses no untrusted wire format. The fence status output is parsed by a tested function with a seed
  corpus; no scheduled fuzz target is needed.

## Verification summary

| Premise | Status |
| --- | --- |
| Epoch trigger refuses a stale writer; bump waits for in-flight transactions | Verified, PostgreSQL 18.0 (fact 1) |
| `options=-c conduit.epoch=N` reaches every pgxpool connection | Verified, `pgx/v5 v5.11.0` (fact 2) |
| A logical slot admits one consumer, freed after a local `kill -9` | Verified locally (fact 3) |
| Slot release after a network partition | UNVERIFIED |
| Badger directory lock on one host | Verified (fact 4); not relied on across hosts |
| No guard stops two engines on one Postgres store | Code reading and a `git grep`; not run: UNVERIFIED by a run |
| Lease update with a stale `resourceVersion` is rejected | UNVERIFIED (fact 5) |
| client-go `leaderelection` parameters, expiry judged by observed time, release on cancel | UNVERIFIED, documentation |
| Default node-loss eviction takes about 5 minutes | UNVERIFIED, documentation |
| StatefulSet rolling update waits for Ready | UNVERIFIED, documentation |
| Kafka consumer-group overlap behavior | UNVERIFIED |
| Failover times | Not measured |

## Effort estimate

Unit: agent-days. One agent-day is a focused day of author-session work with tests and local CI. A review round is a
fresh-context review, fixes and a CI re-run: 0.4 for Tier 1, 0.25 for Tier 2. Rounds are counted per PR within the 2 to 4
range for Tier 1.

| PR | Scope | Tier | Build | Rounds | Review | Total |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | This design doc and its verification | 2 | 2.00 | 1 | 0.25 | 2.25 |
| 2 | Fence: DDL, `conduit-ha fence install, status, bump, uninstall` with `--json`, real-Postgres integration tests, trigger benchmark, CODEOWNERS entry for `ha/` | 1 | 2.00 | 3 | 1.20 | 3.20 |
| 3 | Supervisor: Lease election, child management, signals, both kill paths, label, metrics, probes, unit and property tests, `guardmut` scope | 1 | 4.00 | 4 | 1.60 | 5.60 |
| 4 | Module boundary: `ha/go.mod`, import-boundary test, second binary in the image, release signing path | 1 | 1.50 | 2 | 0.80 | 2.30 |
| 5 | `tests/ha` kind chaos suite, nightly workflow, failover-phase measurements, published results | 1 | 4.00 | 3 | 1.20 | 5.20 |
| 6 | Helm HA mode (after the chart's first release) | 2 | 1.50 | 2 | 0.50 | 2.00 |
| 7 | Upgrade, downgrade and disable-HA tests | 1 | 1.00 | 2 | 0.80 | 1.80 |
| 8 | Runbooks, guarantees page, error codes, `llms.txt`, changelog | 2 | 1.00 | 1 | 0.25 | 1.25 |
| | **Total** | | | | | **23.60** |

Sequence: 2 and 4 in parallel, then 3, then 5 and 7, then 6 and 8. About 17 agent-days on the critical path (2, 3, 5,
8). Build starts after this document is approved. The v0.24 target is realistic only if PR 5 starts by the middle of the
cycle, because it is the one that finds out whether the failover numbers are acceptable.

## Risk tier per PR

| PR | Tier | Why |
| --- | --- | --- |
| 1 (this) | 2 | Docs only; `docs/design-documents/` is not in the CODEOWNERS Tier 1 block |
| 2 | 1 | Position store write path, new serialized object, delivery under failover |
| 3 | 1 | Decides whether an engine may run; the data-integrity argument rests on it |
| 4 | 1 | `.github/` and the image and release path are CODEOWNERS Tier 1; self-certified by author is acceptable for CI and packaging, with the stamp |
| 5 | 1 | New chaos suite for invariants 1 to 4 |
| 6 | 2 | Chart |
| 7 | 1 | `tests/upgrade` is a CODEOWNERS Tier 1 path |
| 8 | 2 | Docs |

## Open decisions for DeVaris

1. **Accept a bounded overlap that can reorder at the destination across a failover.** The store fence keeps positions
   from regressing, but a frozen leader can still deliver for about the persister delay plus a batch before it is killed.
   That can order records differently from the successor's deliveries at one destination, which touches invariant 4, and
   CLAUDE.md requires your explicit sign-off for that. Recommend accept, documented in the guarantees page with the bound
   and the metric that counts it, because no lease-based design can remove it without destination cooperation, and the
   alternative (no HA) is minutes of downtime on every node loss. If you will not accept it, the options are a much
   shorter fence-watch interval (narrows, does not close) or restricting HA mode to idempotent destinations, which Conduit
   cannot verify.
2. **Control-plane outage: stop or continue.** The design stops the engine when the leader cannot renew, so a kube-apiserver
   outage longer than `RenewDeadline` stops every pipeline. That is the fail-closed reading. An explicit opt-in
   (`--allow-data-plane-without-lease`) could keep a sole leader running through an outage, at the price that nothing
   then prevents a second leader after the outage. Recommend stop by default and no opt-in in v0.24, with the renew
   deadline as the documented knob. Managed control planes do blip.
3. **Postgres only for HA.** Recommend yes for v0.24: Badger on a volume and SQLite have no fence. The alternative is to
   offer volume-based HA with a documented weaker guarantee; that is a "document and defer" on a loss class and I do not
   recommend it.
4. **Where the supervisor lives.** Recommend a separate Go module under `ha/` in this repository, so `client-go` never enters
   the engine's `go.mod`, with the import-boundary test. The alternative is a separate repository, which costs a second
   release train and a second CODEOWNERS and Tier 1 setup for little isolation gain.
5. **Leader routing by pod label, not by readiness.** Recommend the label, because readiness-as-leader stalls a StatefulSet
   rolling update. It costs `pods patch` RBAC limited to two names. If you prefer no pod write access, the alternative is a
   headless Service and client-side retry to the leader, which pushes the problem to every client and every agent.
6. **Trigger errors as a stable engine code.** Recommend leaving the engine alone and mapping the text in the supervisor
   first. If that is fragile in PR 2, a dedicated SQLSTATE that the engine classifies is a small engine change in the
   persist path; I will bring it back to you rather than assume it.
7. **Does `ReleaseOnCancel` ship in v0.24?** Recommend yes, it is what makes planned handover about the drain time. If any
   part of the release path shows it can release a lease while the child still writes, drop it and accept the 15 to 17
   second wait for planned handover too.

## Related

- `20260704-single-node-engine.md` (ADR, the rule this design stays inside); `20260723-partition-claims-protocol.md` (RFC, Level 2)
- `ROADMAP.md`: v0.23 design item, v0.24 "Active/passive HA on Kubernetes", Helm chart, Kubernetes operator
- `docs/architecture/guarantees.md` (Guarantees 1 and 4, the ack-after-durable-position rule), `deploy/README.md` (stop timeout)
- `20261130-bounded-source-ack-backlog.md` (bounds the un-flushed acks of a zombie), `20261202-durable-state-commits.md`
- `20261203-serialized-config-writes.md` (the orchestrator write lock is process-local; this design fences two processes)
- `pkg/connector/persister.go` (delay threshold), `pkg/conduit/readyz.go`, `pkg/conduit/config.go` (store backends)
