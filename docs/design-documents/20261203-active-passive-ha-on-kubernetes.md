# Active/passive high availability on Kubernetes

Roadmap: v0.23 "Design doc: active/passive HA on Kubernetes, approved so the v0.24 build starts from it", and the v0.24
items "Active/passive HA on Kubernetes: lease, failover, resume from checkpoint, chaos-tested" and the Helm chart.
Implementation risk tier: **1** (position store, delivery under failover). This document is design only: no product code.

## Summary

Run two Conduit pods. One is the leader and runs the engine. The other is a standby and runs nothing but a small
supervisor. When the leader is lost, the standby takes over and every pipeline resumes from its last durable position.
The engine stays single-node, as `20260704-single-node-engine.md` requires. All distribution is outside it.

**The primary design allows no overlap.** The successor starts its engine only when it has confirmed that the previous
leader's engine can no longer run: its pod is gone (or in a terminal phase), or its node has been removed or tainted
out of service. A Lease alone cannot give that, and neither can a store fence: the store fence stops a stale instance
from writing **positions**, but a stale instance's writes to **destinations** do not go through the store. Letting two
engines overlap, even briefly, can leave a stale final value at a keyed upsert destination: a delayed old write of
record N after the successor wrote N+1 for the same key, and nothing later corrects it. That is a silent change of a
record (invariant 6), not a duplicate, and it is not an acceptable consequence to document. That variant is a rejected
alternative (H), kept so the reasoning is on record.

The pieces:

1. **A supervisor, `conduit-ha`**, a separate binary in its own Go module, PID 1 of the container. It holds a Kubernetes
   `Lease` to elect, and starts `conduit run` as a child only while it leads. The engine contains no Kubernetes client
   and no election code.
2. **Confirmed termination before start.** After it wins the Lease, the successor deletes the previous holder's pod
   gracefully and waits until the API server confirms that exact pod (by UID) is gone or terminal, before it bumps the
   fence and starts the engine. On node loss it blocks until the node is tainted out of service or the kubelet reports
   (never on a forced pod delete or a deleted Node object). **Availability is sacrificed for safety** here: a
   partitioned node can hold the system down until an operator or an automated out-of-service taint acts. That trade is
   open decision 1.
3. **Self-fencing of the old instance, in two layers, so it does not depend on the supervisor alone.** The supervisor
   kills the engine when it cannot renew within the renew deadline, and when the engine's `/healthz` fails it gives up
   leadership. And the engine carries a generic dead-man switch (it hard-exits if a heartbeat from its parent stops), so
   a hung supervisor does not leave an engine running. The engine also treats a refused position write from a stale
   epoch as fatal with no recovery, so a stale engine cannot loop re-delivering.
4. **A fence in the store, as defence in depth for positions.** A one-row epoch table and a trigger on every table the
   engine writes, with the epoch passed in the connection string. It guarantees that positions never regress even if a
   timing assumption above fails. It does not stop destination writes and is not presented as doing so.
5. **Closing late writes at destinations, enforced in the engine.** Even after the old engine is proven dead, a write it
   already sent can land later. Where a destination can check a fencing epoch (Postgres, verified; Kafka transactions,
   to verify) it does. An engine-level **HA policy setting** refuses, at every pipeline create, update and run start,
   including recovery restarts, whatever path created the pipeline (API, config files, dev hot reload), any pipeline
   with a keyed-upsert destination that cannot be fenced, unless an explicit, loudly named per-plugin opt-in is set. The
   supervisor also refuses to run unless the engine cannot outlive the container's reported termination (its own PID
   namespace). The check is not in the supervisor, because a supervisor that reads files cannot see pipelines created
   after start, and with the API off it cannot probe at all.
6. **Postgres as the state store** in HA mode. Badger stays the single-instance default.

What this buys and what it costs. Planned handover costs about the engine's drain time plus the termination
confirmation. A crash costs the lease duration plus the termination confirmation plus engine start and resume. **None of
the failover times is measured.** Every Kubernetes behavior this relies on (Lease compare-and-set, leader-election
timing, pod deletion and termination confirmation, eviction on node loss, StatefulSet rollout) is **UNVERIFIED**, because
my one attempt at a real cluster failed under host load. They must be verified on a real cluster **before the build
starts**, and PR 1b is that gate. No design claim below that depends on them is final until it passes.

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

```sql
create table fence(id int primary key, epoch bigint not null); insert into fence values (1, 1);
create table conduit_store (key varchar primary key, value bytea);      -- same shape as the commons store table
-- trigger conduit_fence_check() BEFORE INSERT OR UPDATE OR DELETE FOR EACH ROW:
--   mine := current_setting('conduit.epoch', true)::bigint     (raise if unset)
--   select epoch from fence where id = 1 FOR SHARE             (raise if epoch <> mine)
```

Zombie session (epoch 1) opens a transaction, upserts `pos`, sleeps 3 s, commits, then upserts again. A second session
(the new leader) runs `UPDATE fence SET epoch = 2` one second after the zombie's first write:

```text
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

```text
epoch seen by pgxpool session: 1 <nil>
write with stale epoch 1 (current 2): ERROR: conduit.fence: epoch 1 is stale, current is 2 (SQLSTATE P0001)
```

The engine already takes a connection string (`db.postgres.connection-string`), so the supervisor supplies the epoch through
the environment and nothing in the engine changes.

**3. A logical replication slot admits one consumer, which fences the source side of a Postgres CDC pipeline for free.**
`pg_create_logical_replication_slot('s1','pgoutput')`, one `pg_recvlogical -S s1 --start` running, a second started:

```text
ERROR:  replication slot "s1" is active for PID 10654
s1|t|10654            (pg_replication_slots: active = t)
-- first consumer kill -9, one second later:
s1|f|                 (active = f; the slot is free)
```

So a zombie CDC reader locks the successor out until Postgres notices the dead connection. After a process kill on the
same host that took under a second. After a network partition it depends on server-side timeouts (`wal_sender_timeout`,
TCP keepalives) and is **UNVERIFIED**: it could stretch failover by that long. The fence does not depend on it.

**4. Badger refuses a second opener of a directory on one host**, which is why Badger cannot be shared:

```text
first open err: <nil>
second open err: Cannot acquire directory lock on "...". Another process is using this Badger database. err: resource temporarily unavailable
```

This is a local `flock`. Whether it holds on a network filesystem is **UNVERIFIED** and not relied on.

**5. Kubernetes Lease compare-and-set and leader election timing are UNVERIFIED.** I created a `kind` v0.20.0 cluster
(server v1.27.3, `kubectl` v1.29.0) to measure these. The host was at a load average above 120 from other work and the
API server answered `TLS handshake timeout` on most calls. I got one observation: a `replace` carrying
`resourceVersion: 642` succeeded and moved it to 759. I could not complete the stale-`resourceVersion` conflict test,
and I ran no election. The cluster was deleted. Everything below about Lease semantics, client-go timings and pod
behavior is from documentation and memory, is labeled as such, and is what PR 5 verifies before anything is promised.

**6. A write delayed on the server lands after the successor's newer write, and a destination-side epoch check closes
it.** PostgreSQL 18.0, a keyed upsert table `dest(k primary key, v, ts)` and the same fence table and trigger shape as
fact 1, with the epoch carried by `PGOPTIONS="-c conduit.epoch=N"`. The old instance's upsert of `v=1` is delayed two
seconds before it commits (standing in for a buffered or server-side write that outlives the client); the successor
upserts `v=2` half a second in.

```text
1) no fence:                  final: k=k1 v=1        (the successor wrote v=2, the later record: a stale final value)
2) trigger, successor bumped: old: ERROR: conduit.fence: epoch 1 stale, current 2      final: k=k1 v=2
3) old write already past the check when the successor bumps:
                              bump waited 1.31 s for the in-flight old write            final: k=k1 v=2
```

Case 1 is the lost update, reproduced: nothing later corrects it. Cases 2 and 3 are the closure: a late write is
refused, and a write that had already passed the check commits before the bump returns, so it is ordered before the
successor's. This is the same mechanism as fact 1 applied to a destination table, so it needs no drain bound. That the
Postgres **connector** accepts the `options` parameter in its URL and uses a connection pool that applies it to every
connection is **UNVERIFIED** (fact 2 shows it for `pgx/v5` in the engine's own store, not for the connector); PR 1b
checks it.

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
- **Every CLI command supports `--json`**, and every user-facing error has a stable code, the failing config path and a
  fix.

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

### H. Lease plus store fence, with the overlap tolerated (the previous version of this document)

Elect with the Lease, fence positions in the store, kill a stale engine within a retry period, and accept that a
frozen or partitioned old leader may keep delivering to destinations for a short, bounded time.

Rejected as the primary design, for four reasons found in review.

- **The overlap can silently change data.** At a keyed upsert destination (the Postgres destination, vector sinks, any
  `PUT` by key), a zombie that writes record N after the successor wrote N+1 for the same key leaves the final value
  stale, and nothing later corrects it. For CDC into an upsert sink the stale write can also resurrect a row that the
  successor already deleted. That is a lost update, invariant 6, and "documented limitation" is not an acceptable
  resolution for it.
- **The store fence does not cover it.** The fence refuses a stale writer's **position** writes. A zombie's writes to the
  destination never touch the store, so they are neither seen nor refused.
- **The bound assumed the supervisor runs.** The engine treats a refused persist as an ordinary run error, and with
  `pipelines.error-recovery.max-retries = -1` and `max-same-record-retries` off it restarts the pipeline, re-reads from
  the
  stored position and re-delivers, without end, until someone kills it. If only the supervisor hangs, nothing does.
- **The reverse gap.** A frozen engine under a healthy supervisor renews the Lease forever, so no failover happens.

The first two cannot be fixed without destination cooperation (a Kafka transactional producer's epoch, an epoch check
inside the Postgres destination's transaction), and Conduit cannot require that of every destination. The last two are
fixed in the primary design regardless (self-fencing, liveness probing). Destination fencing tokens remain a good
addition where a sink supports them, as a later mode, and they would make a shorter failover safe. They are not needed
for correctness of the primary design and I do not build them speculatively.

## Decision

### Topology

- A `StatefulSet` of 2 replicas, stable names `conduit-0` and `conduit-1`, one `Lease` named after the release. The
  Lease identity is the pod name. Using the pod name makes a restarted pod's identity the same, which is why the epoch
  is **not** taken from the Lease (below).
- `podManagementPolicy: Parallel`, a `PodDisruptionBudget` of `minAvailable: 1`, `terminationGracePeriodSeconds: 60` (the
  engine's drain is bounded by 30 s, the example deployments use 45 s kill timeouts), and anti-affinity across nodes.
- RBAC in the release namespace: `leases` `get`, `create`, `update` (`create` cannot be limited by name; `get` and
  `update` can, to the one Lease), and `pods` `get`, `list`, `watch`, `patch` and `delete`. `patch` (the role label) and
  `delete` (termination, below) are limited by `resourceNames` to the two pod names. Cluster-scope `nodes` `get` is
  needed to read a lost node's state; it is a ClusterRole with `get` only and is optional (without it the successor
  waits on pod state alone, which is the safe direction).
- **The standby is Ready; only the leader is routed to.** If readiness meant "is leader", a StatefulSet rolling update,
  which waits for each pod to be Ready, would stall on the standby. (Documented behavior of rolling updates,
  **UNVERIFIED** by a run here.) So `/readyz` of the supervisor means "the supervisor is healthy". The supervisor sets
  the pod label `conduit.io/role=leader` while it leads and removes it when it stops, and the chart's Service selects on
  that label. A stale label is a routing error, not a data error: the standby listens on the supervisor's probe port
  only, so a request routed to it is refused.

### The no-overlap rule

The successor's engine starts only after step 3 below succeeds. The rule is stated in terms of what is observed, not
of elapsed time, because time alone cannot rule out a paused process.

**Takeover rule.** The successor starts its engine only when it holds one of two kinds of proof. Two signals that looked
like proof in the previous revision are **not** accepted, and the reason is on record below.

Let `H` be the previous holder in the Lease. The holder string is `<pod>/<pod-uid>/<container-id>`, written by the supervisor
from its own pod status when it acquires.

_A. Positive evidence that the old process is dead._ A1 and A2 are valid only under the **PID namespace requirement**
below. Either:

- **A1, the kubelet reported the container terminated.** Observed through a watch the successor opens at the moment it
  wins the Lease: the pod with `H`'s UID shows `containerStatuses[].state.terminated` or `lastState.terminated` for
  container ID `H.container-id`, or its phase is `Succeeded` or `Failed`. Only the kubelet writes these. A pod object
  that merely **disappears** is not evidence, because a graceful removal (kubelet-confirmed) and a
  `--force --grace-period=0` removal both end with the object gone and cannot be told apart afterwards. (**UNVERIFIED**
  on a real cluster; PR 1b.)
- **A2, the node is fenced out of service.** The pod's node carries the `node.kubernetes.io/out-of-service` taint, which
  by documented procedure an operator applies only after confirming the node is shut down or isolated from the network
  and storage. (**UNVERIFIED**.) The taint is an operator's assertion, and this document says so rather than treating it
  as a measurement.

_B. The old engine's self-fence deadline has passed (opt-in, `takeover: self-fence-deadline`, off by default)._ Defined
exactly:

```text
Old side, by construction:
  the supervisor writes the engine's heartbeat file only after a Lease renew has succeeded, never on a timer;
  R  = the supervisor's renew request timeout (5 s default)       -> heartbeat is at most R after the renew was written
  D  = the engine's dead-man timeout (10 s default, = RenewDeadline)
  W  = the engine watchdog's check period plus its scheduling slack (2 s default)
  => the old engine has stopped processing by  T_renew + R + D + W   on the old process's clock, if the process is scheduled.

Successor side:
  t_o = the successor's monotonic-clock time at which it last observed the Lease record change
        (observation happens after the write, so t_o >= T_renew in real time; a late observation only makes the wait longer)
  e   = clock-rate skew margin, 5 % (rate, not offset; wall clocks are never compared between nodes)
  m   = fixed margin, 2 s
  takeover is allowed when   monotonic_now - t_o  >=  (R + D + W) * (1 + e) + m          = 17 s * 1.05 + 2 s = 19.85 s -> 20 s
```

It is never shorter than `LeaseDuration`. If the Lease record changes while the successor waits, `t_o` resets. The
guarantee is conditional, and the condition is stated rather than hidden: the old process must be **scheduled** and its
clock rate within `e`. A process frozen across the deadline (SIGSTOP, a VM pause) is not self-fencing while frozen and
resumes with stale timers, so B cannot guarantee it, and its first milliseconds after waking can reach a destination
before the watchdog runs. That is why B is opt-in and A is the default (open decision 9). Positions are fenced
regardless.

**What does not count as confirmation, and why.**

- **A forced pod delete** (`kubectl delete --force`, `--grace-period=0`) removes the API object without the kubelet
  confirming anything. A GET then returns not found, and a recreated pod of the same name has a new UID, so "not found
  or a different UID" passed while the old container could still run on a partitioned node. Removed as a signal. The
  successor's own deletes are graceful, never forced.
- **Deletion of the Node object** does not stop the machine. A human, the cluster autoscaler or a cloud node controller
  can
  delete it while the node still runs and still reaches its destination. Removed as a signal. A node that has been unreachable
  contributes only through B's elapsed-time rule or through A2's taint.

If neither A nor (when enabled) B holds, the successor sends a **graceful** delete for `H`'s pod (so a healthy node's
kubelet sends SIGTERM and then SIGKILL, also killing a hung PID 1, after which A1 holds) and waits. It never
force-deletes and never starts on a timer other than B's. While it waits, the pipelines are down,
`conduit_ha_waiting_for_termination` is 1, and a Kubernetes Event names the pod and node.

The cases: a crashed or OOM-killed engine on a healthy node resolves through A1 in seconds; a hung engine on a healthy
node resolves after the graceful delete and the grace period; a node loss or partition **blocks** until A2 or the node
returns and the kubelet reports (or, with B on, until the deadline). That is the cost, and open decision 1.

**PID namespace requirement.** A1 reports what the kubelet knows: that the container's main process exited. It is proof
the engine stopped only if the engine cannot outlive that process. With `shareProcessNamespace: true` the container's
main process is not the init of the namespace, so when it exits its children are re-parented and keep running while the
container is reported terminated; with `hostPID: true` the same holds against the host's init. In either case A1 would
be false evidence, and a late engine could keep writing to destinations after the successor started.

So the supervisor **refuses to run** unless all of these hold, checked at startup before it touches the Lease:

1. it is PID 1 (`getpid() == 1`), so the container has its own PID namespace whose init is the supervisor, and the
   kernel kills every process in that namespace when PID 1 exits;
2. `/proc/self/status` shows a single `NSpid` entry (no nested or shared namespace is visible), and `/proc/1/cmdline` is
   its own;
3. its own pod spec, read through the API, has neither `hostPID` nor `shareProcessNamespace`;
4. it starts the engine as its direct child with the parent-death signal set (`PR_SET_PDEATHSIG` with SIGKILL), so an
   engine whose supervisor dies is killed by the kernel even if the namespace check were wrong.

Failure ends startup with the coded error `ha.pid_namespace_unsafe`, naming which check failed and the fix (remove the
pod-spec field, run the supervisor as the container's entrypoint), with `--json`. The chart sets neither field and a
chart test asserts it. The engine is not itself PID 1, because the supervisor must be: the property required is that
**nothing in the namespace outlives its init**, and the engine is a child of that init. If DeVaris wants the engine
literally as PID 1 the alternative is a supervisor in a sidecar, which loses the namespace-wide kill and is not
recommended (open decision 12).

Tests: `TestSupervisor_RefusesSharedOrHostPIDNamespace` (unit; fake `/proc` and pod spec; each of the four checks
failing, each ending in `ha.pid_namespace_unsafe`, none touching the Lease), and in `tests/ha` a pod with
`shareProcessNamespace: true`, which must be refused, plus a demonstration pod where the supervisor's check is disabled
by a test-only switch showing the engine outliving the container's reported termination, so the test proves it can fail.
Linux kernel behavior (children die with PID 1 of the namespace, `NSpid` semantics) is documented and **UNVERIFIED**
here; PR 1b checks it on a kind node.

**Self-fencing of the old instance.** The old instance must stop on its own, because the successor may never be able to
reach its node. Two independent layers:

- _Supervisor:_ it renews the Lease every `RetryPeriod`. If it cannot renew within `RenewDeadline` it SIGKILLs the child
  (not SIGTERM: it can no longer prove it may write, so it does not wait for a drain that would write). Because
  `RenewDeadline < LeaseDuration`, the child is dead before a successor is even allowed to acquire, when the supervisor's
  clock is running. It also probes the child's `/healthz` every second; on failure it kills the child, releases nothing
  until the child is dead, and then releases the Lease so the other pod leads. A frozen engine under a healthy supervisor
  therefore no longer holds the Lease forever.
- _Engine dead-man switch:_ a generic, Kubernetes-free option, `--parent-heartbeat <path>` with
  `--parent-heartbeat-timeout <duration>` (the supervisor sets the timeout to `RenewDeadline`, 10 s). The engine watches
  the file's modification time, written by the supervisor after each successful renew, and on a stale heartbeat it
  **exits immediately with no drain**, equivalent to `kill -9`, which invariant 7 already requires to be recoverable. A
  hung or dead PID 1 therefore cannot leave an engine running past the lease duration. This is not a clustering
  primitive: it knows no peers, elects nothing, and has no notion of a lease. It is a process-liveness check, like a
  systemd watchdog. It is a small engine change (PR 3b), and it is the first of two **required** engine changes.
- _Stale epoch is fatal._ The second required engine change: a position write refused by the fence is classified fatal
  with no recovery, so the engine stops and does not restart the pipeline in a loop. The fence trigger raises a
  dedicated SQLSTATE (`CF001`, a class-reserved custom code) so the engine classifies on the code, not on message text.
  This closes the unbounded re-delivery loop found in review.

A caveat that stays: the dead-man switch and the supervisor kill both rely on the process being scheduled. A process
frozen for longer than the lease (SIGSTOP, VM pause) resumes with stale timers, and for a few milliseconds its other
goroutines can still run. That residual window is the reason for the confirmed-termination rule, not instead of it: the
successor does not start while that pod may still exist, so there is no second engine to overlap with. A frozen process
on a live node is killed by the successor's graceful delete. On a partitioned node it is the case that blocks.

### Late writes after takeover

A1, A2 and B establish that the old **engine** stopped. They do not establish that its **writes** stopped arriving. A
destination may still be holding data the dead engine sent: a client-side buffer flushed by the kernel, a request
already in the network, a server-side queue, an asynchronous API that applies a request after it returns. At a keyed
upsert destination such a write, landing after the successor's write for the same key, leaves a stale final value, which
is a silent change of a record (invariant 6), reproduced in fact 6. It is not stated as a residual. It is closed where a
mechanism exists, and every destination without one is listed.

**Mechanism 1: a fencing epoch in each write (closes it completely, no timing assumption).**

- _Postgres destination._ The destination table gets the same trigger as the store, checking a fence row the successor
  bumps. The engine's pipeline config puts the epoch in the destination URL through the supervisor's environment
  (`...?options=-c%20conduit.epoch%3D${CONDUIT_HA_EPOCH}`; env references in pipeline config exist). Fact 6 shows the
  whole chain: a late write is refused, and a write already past the check commits before the bump returns.
  `conduit-ha fence install --destination <url>` creates it. The trigger's **presence** is verified by the destination
  connector itself when it opens (a small connector change, PR 10: a setting that makes `Open` fail with a coded error
  unless the table carries the fence trigger), because `Open` runs on every start of every pipeline, which no
  supervisor-side probe can promise.
- _Kafka destination._ A transactional producer with a stable `transactional.id` per pipeline and destination: a new
  producer that initializes the same id bumps the producer epoch and the broker fences the old one (documented behavior
  of Kafka transactions, KIP-98, **UNVERIFIED** here). Idempotence alone does not fence, because a new session gets a
  new producer id; only the transactional id does. This needs the Kafka destination connector to produce inside
  transactions, which is a connector change (PR 9) and a throughput question. Not verified; PR 1b runs it on a real
  broker.
- _Candidates, UNVERIFIED and not scheduled:_ Elasticsearch and OpenSearch external versioning (`version_type=external`,
  with a version derived from epoch and position), MongoDB conditional update on an epoch field, S3 conditional put.
  Each needs a connector change and a verified premise before it moves to the closed table.

**Mechanism 2: a drain bound enforced by the destination (closes it only if the bound is enforced server-side).** After
A1 or A2 the successor waits the destination's drain bound before it bumps the fence and starts. The bound is meaningful
only where the **server** limits how long a write from a dead client can still take: a Postgres `statement_timeout` set
in the URL options is such a limit. A client-side request timeout is not: the server may apply the request after the
client gave up. So the drain bound is accepted for a destination only when it names a server-enforced limit, and it is
the sum of that limit and a network allowance, configured per destination as `ha.drainBound`. The default is 0, which
means "no drain bound claimed", never "no wait needed".

**Classification of the destinations that exist today** (`go.mod` pins `file`, `generator`, `kafka`, `log`, `postgres`,
`s3`; `generator` is a source). Every row is a claim from reading the connector or its documentation unless marked
verified, and PR 1b and PR 3c turn each into a run.

| Destination | Class | Why | Status |
| --- | --- | --- | --- |
| Postgres | **F: fenced** | Trigger plus epoch in the URL; in-flight write ordered before the bump; the connector verifies the trigger at `Open` (PR 10) | Mechanism verified (fact 6); connector accepts `options` and the PR 10 check: UNVERIFIED |
| Kafka, with transactional producer | **F: fenced** | Producer epoch fencing | Needs PR 9; UNVERIFIED |
| Kafka, today (non-transactional) | **U** | Append on an uncompacted topic (a late record is a duplicate or out of order), but keyed upsert on a **compacted** one, where a stale last value is possible. The engine cannot read `cleanup.policy`, and the supervisor cannot be relied on to, so it fails closed: U until PR 9 makes it F | By reading; stricter than the previous revision, which classified it C or U by a check the engine cannot make |
| File (`O_APPEND`) | **C: append-only** | A late write is an out-of-order or duplicate line; no final value to corrupt | By reading |
| Log | **C** | Same | By reading |
| S3 | **U unless the key is unique per write** | An overwrite of the same object key after the successor wrote it leaves the stale object; unique keys per batch make it append-only | UNVERIFIED which key schemes the connector produces |
| MySQL | **U** | `max_execution_time` limits only `SELECT`, so there is no server-enforced write bound; no epoch mechanism identified | UNVERIFIED |
| MongoDB, Elasticsearch, OpenSearch | **U, with a candidate** | See candidates above | UNVERIFIED |
| Vector databases, search and warehouse destinations, SaaS and REST APIs, Iceberg | **U** | Writes can be applied asynchronously after the client is gone; no fencing token in the protocol, and no server-enforced bound Conduit can set | By reading; per connector in PR 3c |
| Any standalone destination | **U** | Conduit knows nothing about its semantics | By construction |

Classes. **F** (fenced): closed. **C** (append-only): no final-value corruption, but a late write can be ordered after
the successor's and a duplicate can appear; that is an invariant 4 exception and needs sign-off. **U** (unfenced keyed
upsert): the stale-final-value case stays open. **U is the list that goes to DeVaris**, with decisions 10 and 11.

**Policy, enforced in the engine.** HA mode **fails closed on U**, and the check lives in the engine, not the
supervisor. Three paths add or change destinations after the supervisor has looked: pipelines created through the API
after start, hot reload under `dev.enabled` (which applies new and changed pipeline files to a running engine), and the
recovery restart, which re-enters the engine without going through `Start`; and with `api.enabled=false` there is
nothing for a supervisor to probe. A supervisor-side file check cannot be fail-closed, so it is demoted to early,
friendly feedback at boot and is not the authority.

_The setting._ Two engine configuration keys, set by the supervisor on the child and settable by hand:

- `ha.enabled` (default false). It is a **destination-safety policy**, not a clustering primitive: it knows no peers,
  elects nothing and holds no lease, so it stays inside `20260704-single-node-engine.md`. With it off, nothing in the
  engine changes.
- `ha.acknowledge-unfenced-plugins`: a list of `{plugin, reason, acknowledged-by}`. The opt-in is per **plugin**, not
  per connector ID, because connector IDs of API-created pipelines are generated and cannot be declared in advance.
  **Each entry names the registry as well as the plugin: `builtin:postgres` and `standalone:postgres` are different
  entries**, and an entry without a prefix is refused at configuration validation with `ha.acknowledge_entry_invalid`,
  so there is no spelling that matches both. An entry matches a connector only when **the registry that served that
  connector's dispenser** (the provenance carrier of the source-DLQ design, set in `newDispenser`) equals the entry's
  registry **and** the plugin name equals the entry's name. The configured string a pipeline uses (`postgres`, which
  resolves standalone-first) is never what is compared. So acknowledging `builtin:s3` does not cover a standalone binary
  named `s3`, and acknowledging `standalone:acme` does not cover a built-in. It is the loudly named unsafe path: logged
  at every start with the registry and name, exported as `conduit_ha_acknowledged_unfenced_plugins{registry,plugin}`,
  and listed by `conduit doctor`.

_The check._ One function in a new engine package, `pkg/hapolicy` (with a `doc.go`), takes a pipeline's destination
connectors **and its DLQ plugin** (a DLQ is a destination) and returns `ha.destination_unfenced`, with the connector,
its class, the config path (`/pipelines/<id>/connectors/<cid>/plugin`), and the fix, or nil. Classification is a closed
slice in the engine's code, like `enginefatal.fatalCodes`: **F** and **C** entries are listed with the argument for
each, and everything else is **U**. A fenced plugin (F) must also have its fencing setting present in its config (for
Postgres, the setting from PR 10 that makes `Open` verify the trigger); F without it is U. Provenance is taken from
**the registry that served the plugin**, the same carrier that the source-DLQ design adds to `newDispenser`
(`20261203-source-side-dead-letter-queue.md`), never from the configured name: an unprefixed `postgres` can resolve to a
standalone binary, which is U. A dispenser without the carrier is U. HA PR 3c therefore depends on the carrier landing
first.

_Where it runs._ At every point where a destination can be introduced or a run admitted:

| Point | Why it is covered | Behavior on refusal |
| --- | --- | --- |
| **`startRun`, both engines** (`pkg/lifecycle/service.go`, `pkg/lifecycle-poc/service.go`), **immediately after `buildRunnablePipeline` returns and before the run is registered or opened** | **The authority.** `startRun` is the one function every run goes through. `Start` calls it, and so does the recovery restart, which does **not** go through `Start`: on `origin/main` it calls `startRun` directly (`pkg/lifecycle/service.go:509`, `pkg/lifecycle-poc/service.go:2781`, while `Start` calls it at `:362` and `:529`). A check in `Start` would miss every recovery. Placing it after the dispensers are built is what makes registry provenance available, since the carrier is on the dispenser | Returns the coded error as a **fatal** error, so the recovery arm does not retry it in a loop; the admission reservation is released as on any build failure; nothing is opened, no record is read. A provisioned pipeline ends `Degraded` with the code while other pipelines keep running |
| `ConnectorOrchestrator.Create`, `Update`; `PipelineOrchestrator.UpdateDLQ` | Early, friendly refusal for API callers, under the per-pipeline write lock of `20261203-serialized-config-writes.md` | The write is refused before anything is stored |
| Provisioning import and `ApplyPlanLive`, before the stop | Config files and hot reload: a refused change is rejected on the **desired** config before the running pipeline is drained, so a refused edit leaves the running pipeline untouched and never persists the refused config | The apply reports the error; with `--json` the event carries the code |
| Engine start with `ha.enabled` | Pipelines already in the store when HA is switched on are checked when they start | As for `startRun` |

Because `startRun` is the authority, a path that forgets the earlier points still cannot run an unfenced destination,
and neither can a recovery restart of a pipeline that was admitted before the policy, the plugin or the acknowledgement
changed. The earlier orchestrator and provisioning checks are kept as **early rejections**: they give the API caller or
the author of a pipeline file an immediate error and keep a refused configuration from being stored, but nothing relies
on them. A test enumerates the callers of `startRun` and fails when a new one appears that does not pass through the
guarded function, and the guard `ha-startrun-checks-destinations` is killed by a mutant that removes the check.

_What stays advisory._ The supervisor's boot-time look at config files, kept only so an operator sees the refusal in the
supervisor's log immediately.

### The supervisor

A small program, `conduit-ha run -- conduit run ...`, with `fence install|status|bump|uninstall`, each with `--json`. It
starts as a candidate and loops:

1. **Acquire** the Lease with client-go `leaderelection` (documented parameters: `LeaseDuration` 15 s, `RenewDeadline`
   10 s, `RetryPeriod` 2 s, the values `kube-controller-manager` uses; client-go requires lease duration greater than renew
   deadline greater than `1.2 x` retry period). The holder string is `<pod>/<uid>`. **UNVERIFIED**; PR 1b measures it.
2. **Check the fence is complete.** Resolve the engine's effective configuration (flags, environment and file, the same
   way
   the engine does, not the file alone) and refuse unless the store is Postgres (`ha.unsupported_store`). Then verify that
   **every table the engine writes** carries the trigger: `db.postgres.table`, and any table that other designs (for example
   `20261202-durable-state-commits.md`) or a future state layer adds. `fence status` lists the tables it found and the
   tables the engine reports writing; a difference is `ha.fence_incomplete` and the supervisor does not start the child.
   An engine that reports no table list is refused rather than assumed (fail closed).
3. **Apply the takeover rule** (A1, A2, or B if enabled). Timeout: none; the wait is the point. It is visible.
4. **Bump the fence:** `UPDATE conduit_fence SET epoch = epoch + 1 RETURNING epoch`. The epoch comes from the table that
   enforces it, not from a Lease field. The statement waits for any in-flight store transaction of the old epoch (1.72 s
   observed against a 3 s transaction). Timeout 30 s, then `ha.fence_timeout`, Lease released.
5. **Start the child** with the epoch in the connection string (`options=-c conduit.epoch=<n>`) through
   `CONDUIT_DB_POSTGRES_CONNECTION_STRING`, and with the heartbeat option set.
6. **Mark the leader** once the child's `/readyz` is ready: label the pod.
7. **Stay leader:** renew; write the heartbeat after each successful renew, never on a timer (the takeover bound depends
   on it); probe `/healthz` every second; watch `conduit_fence` every second (an epoch that is not its own means a
   successor exists: SIGKILL). On any failure kill the child first, drop the label, and only then release the Lease.
8. **On SIGTERM** (planned handover): forward SIGTERM, wait for the drain, release the Lease, exit. The standby then
   runs steps 2 to 6; confirmation (A1) follows as soon as the kubelet reports the old container terminated, which a
   terminating pod does. A drain that overruns the grace period is killed by the kubelet and recovers like a crash
   (invariant 7).
9. If the child exits by itself, the supervisor drops the label, releases the Lease and exits non-zero.

`ReleaseOnCancel` stays on, but with the confirmation rule it no longer carries safety: a released Lease only lets the
successor start the confirmation, it does not let it start the engine.

### The fence

Two objects, created by `conduit-ha fence install` from the same configuration the engine reads (so the table name matches
`db.postgres.table`):

```sql
-- Shape only; the PR carries and tests the real DDL.
CREATE TABLE conduit_fence (id int PRIMARY KEY CHECK (id = 1), epoch bigint NOT NULL);
-- trigger function: read current_setting('conduit.epoch', true), take
--   SELECT epoch FROM conduit_fence WHERE id = 1 FOR SHARE, raise (SQLSTATE 'CF001') if unset or different.
-- one trigger per table the engine writes: BEFORE INSERT OR UPDATE OR DELETE FOR EACH ROW.
```

What the fence is for, and not for. It guarantees that a stale instance can never commit a position, so positions never
regress, whatever happens to timing. It says nothing about destinations. The no-overlap rule is what protects them. Why
this ordering is sound. The trigger takes a shared lock on the fence row, held to the end of the writer's transaction.
The bump takes an exclusive lock, so it waits for every in-flight store transaction of the old epoch to finish and then
changes the epoch. Any transaction of the old epoch that starts afterward reads the new epoch and raises. So every write
the old leader ever committed happened before the bump, and the new leader's engine, started after the bump, reads all
of them when it initializes. Positions therefore never regress, with no dependence on the old process being dead. Shared
locks do not conflict with each other, so concurrent writers of the live epoch do not serialize on the fence row. The
cost of the extra lookup per write is **unmeasured**; PR 2 benchmarks position persists with and without the trigger and
publishes the result before claiming anything.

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

```text
crash, healthy node:  detect + confirm + fence + start + resume
detect   = at most LeaseDuration + RetryPeriod (15 s + 2 s at the defaults above)
confirm  = until the API server reports the old pod gone, terminal or replaced: seconds on a healthy node
           (a hung engine: up to the pod's termination grace period, 60 s, after the graceful delete)
fence    = the longest in-flight store transaction of the old epoch (seen: 1.72 s against a 3 s one; usually milliseconds)
start    = process start + connector open
resume   = replay from the last durable position at the connector's rate

node loss or partition:  unbounded until the node is tainted out of service (A2), or returns and the kubelet reports (A1); with takeover B on, the 20 s bound
planned:  drain (SIGTERM, bounded by 30 s) + acquire (RetryPeriod, 2 s) + confirm (immediate) + fence + start + resume
```

The detect and grace terms are set by configuration. The node-loss case is deliberately unbounded and **is the price of
the
no-overlap rule**: without an operator or an automated out-of-service step, a lost node holds the pipelines down. The
chart documents the taint procedure and the runbook says when it is safe (only after the node is confirmed shut down or
isolated). PR 5 measures every term except node loss over at least 20 runs, with committed configs and median and spread,
not the best run; node loss is reported as a function of when the taint is applied. Until then no failover number goes in
public docs.

### Split brain

| Scenario | What happens | Overlap |
| --- | --- | --- |
| Leader cannot reach the API server, standby can | Leader kills its engine at `RenewDeadline` (10 s), the dead-man switch is the second layer; the standby acquires after `LeaseDuration` (15 s) and then confirms the old pod is gone | none |
| Neither can reach the API server | No leader after the current one's `RenewDeadline` | none; availability lost |
| Whole control-plane outage | The leader stops its engine. Fail closed | none; open decision 2 |
| Leader killed (SIGKILL, OOM) on a healthy node | Lease expires, standby acquires, confirms the pod is gone or replaced, bumps, starts | none |
| **Only the supervisor hangs** (PID 1 stuck, engine running) | The engine's dead-man switch fires within the lease duration and it hard-exits with no drain. If it does not (engine also stuck), the successor's graceful delete kills the container. Positions are fenced regardless. A stale-epoch write is fatal, so the engine cannot loop | none, given the confirmation rule |
| **Only the engine freezes** (supervisor healthy) | `/healthz` probe fails, supervisor kills the child, drops the label, releases the Lease | none |
| Leader process frozen past the lease, then resumes | Killed by the supervisor, the heartbeat check or the fence watch. The successor does not start until the pod is confirmed gone or replaced, so there is no second engine | none by the confirmation rule; the frozen process's first milliseconds after waking are the residual |
| Node lost or partitioned from the API server, no taint | The old pod may be running and cannot be reached. The successor **waits**: no A1, no A2, and B is off by default. With B on it starts after the 20 s bound, which holds only if the old process is scheduled | none by default; availability lost until A2 or the node returns |
| **A human force-deletes the pod** (`--force --grace-period=0`) while the node is partitioned | The object vanishes with no kubelet report. A1 does **not** hold (no terminal status observed), so the default successor keeps waiting. With B on, takeover happens after the deadline; the old engine has self-fenced by then unless it is frozen | none by default; with B, only an old process that is not self-fencing (frozen, or with a wrong clock) defeats it, the same class as the Lease-edit row below |
| **The Node object is deleted** (a human, the autoscaler or a cloud controller) while the machine still runs | Not a signal. The successor keeps waiting. The still-running node's supervisor and engine self-fence on their own timers if they can reach neither the API server nor Postgres | none by default; same residual as above with B |
| Standby acquires but cannot reach Postgres | Cannot bump, does not start the engine; keeps the Lease and retries | none |
| A human edits the Lease so two pods think they lead | Both run confirmation against each other's pod; each tries to delete the other, and the fence bumps serialize; the later epoch wins and the other's writes are fatal | at most one fence-watch interval of a second engine, since neither pod was confirmed gone: **this is the one case where a human defeats the rule**; RBAC limits who can edit the Lease, and the same RBAC note covers pod and node deletion: grant `leases update`, `pods delete` and `nodes delete` only to the identities that must have them, and never to routine user roles |
| Engine started by hand with no epoch | Every position write is refused, fatal | none |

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
| Destinations, keyed upsert | Delayed write from a stale instance overwrites a newer value | **Confirmed-termination rule**; the store fence does not cover this | Premise UNVERIFIED on a cluster (PR 1b); lost-update test in PR 5 |
| Destinations, append-only | Duplicates from replay | At-least-once; no overlap by the rule | PR 5 |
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
- **Helm chart (v0.24).** The chart's "static pipeline-to-instance assignment" is replicas 1 with no supervisor. HA mode
  is a values switch on the same chart: two replicas, the supervisor as the container command, the RBAC above, the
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
| Successor waits for a node that never returns | Pipelines stay down by design until A1 or A2 (B opt-in); no other timer starts the engine | `conduit_ha_waiting_for_termination`, Event, alert |
| Fence missing on a table the engine added later | `fence status` finds the difference and the supervisor refuses to start the child | `ha.fence_incomplete` |
| Supervisor crashes while the engine runs | The child dies with the container (same cgroup), the Lease expires, the standby takes over | pod restart count |
| Engine crashes, supervisor alive | Supervisor releases the Lease and exits; failover at the next retry | child exit metric |
| Rolling upgrade | Upgrade the standby, SIGTERM the leader (drain), the upgraded standby leads; this is the base of the operator's checkpoint-aware upgrade | PR 5 scenario |
| Downgrade of the engine under HA | Store written by N+1 must be readable by N under the existing compatibility rules; the fence is unrelated to the record formats | upgrade test |
| Chart value `ha.enabled` turned off | The trigger stays installed and would refuse an engine with no epoch. `conduit-ha fence uninstall` is the documented step, and the engine's refusal is coded `store.fence_epoch_missing` with that fix in its text | runbook |
| Clock rate skew between nodes | Lease judged on locally observed time; skew of rate, not offset, matters | none needed at 15 s |
| Postgres failover (promotion) | Connections reset; engine run fails and recovers; fence row and trigger replicate with the table | PR 5 scenario |
| Time-based reasoning wrong (VM freeze, no monotonic time across suspend) | Fence watch and the store fence are the backstop | split-brain table |

A stale-epoch refusal reaches the engine as SQLSTATE `CF001` and is classified fatal with no recovery (PR 3b), so the
engine stops instead of looping, and the supervisor reports `store.fence_stale_epoch`. The earlier idea of matching the
error text in the supervisor was dropped: it cannot stop the engine's own recovery loop.

## Upgrade and rollback

- **No change to the store for a non-HA install.** The fence table and trigger are created only by `conduit-ha fence install`.
- **Enable HA:** install the fence (one transaction), deploy two replicas. The engine binary is unchanged.
- **Disable HA:** `conduit-ha fence uninstall` drops the trigger and the table; the store is then exactly what it was. A
  forgotten trigger fails closed (the engine's writes are refused with a coded, actionable message), which is loud and
  safe.
- **Rollback of the engine version under HA:** the existing N+1 compatibility rules apply; the fence adds no record format.
- **Rollback of the supervisor:** the image tag changes the supervisor binary only. The fence DDL is versioned by a
  comment on the table and read by `fence status`; a supervisor refuses a fence version it does not know.
- A new serialized object, the fence table, is covered by an upgrade test (PR 7): a store from N, install, run, fail over,
  uninstall, and N runs it.

## Observability

Supervisor metrics on their own port, names fixed:

- `conduit_ha_is_leader` (0 or 1), `conduit_ha_epoch`, `conduit_ha_lease_transitions_total`,
  `conduit_ha_renew_failures_total`, `conduit_ha_fence_bump_seconds` (histogram), `conduit_ha_fence_watch_kills_total`,
  `conduit_ha_child_restarts_total`, `conduit_ha_failover_seconds` (the standby's observed time from the last Lease
  change it saw to the child being ready).
- Kubernetes Events on acquire, loss, and fence failure; structured logs with stable codes `ha.fence_missing`,
  `ha.fence_timeout`, `ha.unsupported_store`, `ha.lease_lost`.
- Also: `conduit_ha_waiting_for_termination` (0 or 1) with an alert after 5 minutes, and `conduit_ha_child_unhealthy_kills_total`.
- Alerts: no leader for more than two lease durations; lease transitions above N per hour (flapping); a fence bump over
  10 s; any `fence_watch_kills`; the pod label out of agreement with the Lease holder.
- Runbooks under `docs/operations/` (symptom, diagnosis, remediation), including **never force-delete a Conduit HA pod
  and never delete its Node object to speed a failover**: no leader, flapping, fence refused writes, how to turn HA off,
  Postgres down during failover.
- The engine's existing `/readyz` and `conduit_pipeline_*` metrics are unchanged and still describe the leader.

## Test plan

The suite is the design's evidence. Each item names where it runs.

- **Unit** (`ha/`, fake clientset): acquire, renew, loss, release on SIGTERM, label handling, the 30-second bump
  timeout, the decision order (fence before start, kill before release), `-race`.
- **Property** (`pgregory.net/rapid`): a model of N supervisors with arbitrary pauses against a fake Lease and a fake fence:
  the committed epoch sequence is monotonic, no write with a stale epoch commits, and a bump never returns while an old-epoch
  transaction is open.
- **Fence integration** (real Postgres, `integration` tag, own compose project): concurrent bump and writes, the zombie
  transaction ordering from fact 1, `kill -9` of a writer mid-transaction, trigger missing, no epoch, uninstall and reinstall,
  a replicated Postgres promotion if the CI can run one, and the benchmark of position persists with and without the trigger
  (benchi discipline: committed configs, median and spread).
- **Chaos on a real cluster** (`tests/ha`, kind in CI, nightly plus on PRs that touch `ha/`): kill the leader pod with a
  zero grace period; SIGKILL the supervisor; SIGSTOP the leader for longer than the lease and then SIGCONT; partition
  the leader from the API server and from Postgres with a NetworkPolicy; stop the API server; restart Postgres; rolling
  update; node drain; kill both pods. After every scenario the checks are: the destination holds every source record at
  least once and the source sequence has no gap; the persisted position never decreased (an audit of the store's write
  history); duplicates are counted and bounded; the per-destination order violations, if any, are counted and reported;
  failover phases are recorded. Scenarios that need an unverified premise (Kafka group overlap, slot release after
  partition) run as expected failures until measured, with the reason.
- **The review's cases, each a named scenario in `tests/ha`:** only the supervisor hangs (SIGSTOP PID 1, engine runs):
  the engine hard-exits within the lease duration and the successor starts only after confirmation; only the engine
  freezes: probe kills it and leadership moves; **lost update at an upsert destination**: a keyed destination with a
  writer paused mid-write across a failover, asserting the final value per key equals the last write of the last record,
  and that the same scenario with the rule disabled (a test-only switch) does lose an update, so the test proves it can
  fail; node partition with the pod still running: the successor waits and the lost-update test still passes;
  stale-epoch write is fatal and the pipeline is not restarted; two engines against one Postgres store without a fence
  both write (the premise the fence rests on).
- **Takeover-rule tests.** Unit (fake clientset): `TestTakeover_ForcedPodDelete_DoesNotConfirm` (the pod disappears with
  grace 0 and no terminal status was observed: the successor stays waiting, in both modes' A path);
  `TestTakeover_NodeObjectDeleted_DoesNotConfirm`; `TestTakeover_ContainerTerminatedStatus_Confirms` (A1, matching
  container ID, and not a different container ID); `TestTakeover_OutOfServiceTaint_Confirms` (A2);
  `TestTakeover_DeadlineBound` (B: the bound arithmetic, reset when the Lease changes, never below `LeaseDuration`,
  monotonic clock only). Chaos (`tests/ha`): `forced-delete-on-partitioned-node` and
  `node-object-delete-on-running-node`, each asserting the successor does not start the engine in the default mode and
  the lost-update test passes; with B on, a frozen-then-thawed old engine is an **expected failure** documenting the
  residual, with the reason. Guard `ha-takeover-requires-evidence`, killed by a mutant that accepts "pod not found".
- **Engine-enforced policy tests** (`pkg/conduit` and `pkg/hapolicy`, `-race`, both engines):
  `TestHAPolicy_APICreateAfterStart_Refused` (runtime started with `ha.enabled`; the API creates a pipeline and an S3 or
  MySQL destination after start: `Connectors.Create` is refused with `ha.destination_unfenced`, and a variant that
  bypasses the orchestrator by writing the connector through the service is still refused at `Start`, with the
  destination fake seeing zero writes); `TestHAPolicy_DevEnabled_HotReloadAddsUnfencedDestination_Refused`
  (`dev.enabled` plus `ha.enabled`, a watched pipelines directory: a new file with an unfenced destination never runs,
  and an edit that swaps a fenced destination for an unfenced one is rejected on the desired config before the drain, so
  the running pipeline keeps running and writing; the `--json` apply event carries the code);
  `TestHAPolicy_APIDisabled_ConfigProvisionedUnfenced_RefusedAtStart` (`api.enabled=false`, so nothing external can
  probe); `TestHAPolicy_DLQPluginCounts`; `TestHAPolicy_StandalonePluginNamedPostgres_IsUnfenced` (name collision, as in
  the source-DLQ design); **`TestHAPolicy_AckNamedBuiltinPostgres_DoesNotCoverStandalonePostgres`** (the impersonation
  test: `ha.acknowledge-unfenced-plugins` holds `builtin:postgres`, a real standalone-registry plugin registered as
  `postgres` serves an unprefixed `plugin: postgres` pipeline, and the pipeline is refused with
  `ha.destination_unfenced`; the mirror case acknowledges `standalone:postgres` and the built-in is still judged on its
  own class; an unprefixed entry fails config validation with `ha.acknowledge_entry_invalid`; the match uses the
  dispenser's provenance carrier, so a standalone plugin that reports a built-in's specification name is also refused);
  **`TestHAPolicy_RecoveryRestart_Refused`** (both engines: a pipeline with a fenced destination runs; the
  acknowledgement is removed and the policy reloaded or the destination is swapped to an unfenced plugin in the store,
  then the run is failed so that the recovery arm calls `startRun` directly without `Start`: the restart is refused with
  a fatal `ha.destination_unfenced`, the pipeline ends `Degraded` and is **not** retried in a loop, the destination fake
  sees no writes after the swap, and the reservation is released; the same test with the check moved to `Start` fails,
  which is what justifies the placement); `TestHAPolicy_FencedPluginWithoutFencingSetting_IsUnfenced`;
  `TestHAPolicy_AcknowledgedPluginStartsAndIsLogged`; `TestHAPolicy_EveryStartRunCallerIsGuarded` (enumerates callers of
  `startRun`). With `ha.enabled` off all of these pass with no behavior change. Guards
  `ha-startrun-checks-destinations`, `ha-ack-matches-serving-registry`, `ha-provisioning-checks-desired-config`.
- **Late-write tests** (`tests/ha`): a keyed upsert Postgres destination with a write delayed server-side across a
  failover: with the destination fence, the final value per key equals the last record's and the old write is refused
  (fact 6 as an automated case); the same case with the fence removed loses an update and is asserted to, so the test
  can fail. A U-class destination: the engine refuses it (tests above), and runs with the explicit acknowledgement. An
  unclassified or standalone destination is U, and so is Kafka until PR 9. A drain bound is accepted only with a named
  server-enforced limit (`TestDrainBound_RequiresServerEnforcedLimit`). Guards `ha-fence-present-at-destination` (in the
  Postgres connector, PR 10).
- **Engine unit and chaos tests** (PR 3b): the heartbeat watchdog exits within the timeout under a stale and a missing
  file; a stale-epoch error is fatal and never reaches the recovery arm on both engines (classic and arch v2); `kill -9`
  equivalence preserves invariants 1 to 7 on a real position store.
- **Upgrade and downgrade** (`tests/upgrade`): described above.
- **Guards**, marked `// guard: <name> tests=<regexp>`: `ha-fence-before-start`, `ha-kill-before-release`,
  `ha-trigger-present-before-start`, `ha-confirm-termination-before-start`, `ha-all-tables-fenced`; in the engine
  `engine-heartbeat-stale-exits` and `engine-stale-epoch-fatal`. The guard mutation gate is extended to `ha/` in PR 3.
- **Soak:** a 24-hour run with a leader kill every 10 minutes, memory and goroutine leak checks on the supervisor.
- **Fuzz:** the supervisor parses no untrusted wire format. The fence status output is parsed by a tested function with
  a seed corpus; no scheduled fuzz target is needed.

## Verification summary

| Premise | Status |
| --- | --- |
| Epoch trigger refuses a stale writer; bump waits for in-flight transactions | Verified, PostgreSQL 18.0 (fact 1) |
| `options=-c conduit.epoch=N` reaches every pgxpool connection | Verified, `pgx/v5 v5.11.0` (fact 2) |
| A logical slot admits one consumer, freed after a local `kill -9` | Verified locally (fact 3) |
| Slot release after a network partition | UNVERIFIED |
| Badger directory lock on one host | Verified (fact 4); not relied on across hosts |
| No guard stops two engines on one Postgres store | Code reading and a `git grep`; not run: UNVERIFIED by a run |
| Lease update with a stale `resourceVersion` is rejected | UNVERIFIED (fact 5); gate before build |
| client-go `leaderelection` parameters, expiry judged by observed time, release on cancel | UNVERIFIED, documentation |
| Default node-loss eviction takes about 5 minutes | UNVERIFIED, documentation |
| StatefulSet rolling update waits for Ready | UNVERIFIED, documentation |
| Kafka consumer-group overlap behavior | UNVERIFIED |
| Pod deletion and termination confirmation semantics (UID check, terminal phase, graceful delete kills a hung PID 1) | UNVERIFIED; **gate before build** (PR 1b) |
| Out-of-service taint behavior | UNVERIFIED; gate before build |
| Two engines on one Postgres store both write | UNVERIFIED by a run; gate before build |
| Zombie lost update at an upsert destination | Argued from the write path; UNVERIFIED by a test; PR 5 |
| PID 1 and `shareProcessNamespace` semantics | UNVERIFIED; gate before build |
| A delayed write lands after the successor's and leaves a stale final value | Verified, PostgreSQL 18.0 (fact 6, case 1) |
| Destination epoch trigger refuses it, and orders an in-flight write before the bump | Verified, PostgreSQL 18.0 (fact 6, cases 2 and 3) |
| Kafka transactional fencing; ES external versioning; S3 conditional put | UNVERIFIED |
| Failover times | Not measured |

## Pre-build gate

PR 1b runs on a real cluster, on an unloaded machine or in CI, before any implementation PR starts, and its results are
committed
under `docs/design-documents/` with the commands and outputs. It must show, each with the Kubernetes version:

1. a Lease update with a stale `resourceVersion` is rejected, and exactly one of two competing candidates wins;
2. client-go `leaderelection` timing: the observed time from the leader's last renew to a successor's acquire, for a
   crash and for `ReleaseOnCancel`, and that expiry is judged by observed time;
3. a StatefulSet rolling update waits for Ready, so a Ready standby does not stall it;
4. pod deletion and termination confirmation, including **forced pod delete** (`--force --grace-period=0`) and
   **deletion of the Node object while the node runs**: record what the API shows afterwards and that neither produces a
   terminal container status; a graceful delete of a pod with a hung PID 1 ends with the container killed after the
   grace period and the API object gone; a restarted pod has a new UID; a terminal phase after the containers stop;
5. the default eviction time on node loss, and the out-of-service taint's effect (on a `kind` multi-node cluster, by
   stopping a worker's container);
6. slot release after a network partition (`wal_sender_timeout`), and Kafka consumer-group overlap on a real broker;
7. two engines on one Postgres store both write positions (the premise that the fence is needed).

8. the A1 evidence itself: after a container is killed, `state.terminated` / `lastState.terminated` with the matching
   container ID appears in the pod status, and how long it takes; and the 20 s bound of rule B against the observed gap
   between a supervisor's last renew and its engine's exit, for a stopped renew and a stopped API server.
9. the PID namespace claims on a Linux node: children die with PID 1 of the namespace; `shareProcessNamespace: true`
   lets a child outlive the container's reported termination (the case A1 must not trust); `NSpid` and
   `PR_SET_PDEATHSIG` behave as the check assumes.
10. destination fencing: the Postgres connector accepts `options` in its URL and applies it to every pooled connection;
    Kafka transactional-id fencing on a real broker, with its throughput cost measured; S3 key schemes; that the
    Postgres connector can verify the fence trigger at `Open` and fail with a coded error.

A result that contradicts a premise changes this document before anything is built.

## Effort estimate

Unit: agent-days, on the #3529 model so it compares with the other designs: 0.25 days per review round, 4 rounds for
Tier 1 and 1 for Tier 2, build time separate. This replaces the earlier pricing (0.4 per round and 2 to 3 rounds) and
the earlier total of 34.30.

| PR | Scope | Tier | Build | Review | Total |
| --- | --- | --- | --- | --- | --- |
| 1 | This design doc, including its revisions (already written; counted for comparison) | 2 | 3.75 | 0.25 | 4.00 |
| 1b | Pre-build gate: real-cluster and Linux-node verification (Lease, termination evidence, forced delete, Node-object deletion, PID namespace, destination fencing on the Postgres connector and Kafka), scripts, committed results | 2 | 3.00 | 0.25 | 3.25 |
| 2 | Fence: DDL for every engine table, SQLSTATE `CF001`, `conduit-ha fence install, status, bump, uninstall` with `--json`, resolved-config and all-tables check, real-Postgres tests, trigger benchmark, CODEOWNERS entry for `ha/` | 1 | 2.50 | 1.00 | 3.50 |
| 3 | Supervisor: Lease election, takeover rule A1, A2 and opt-in B, PID namespace refusal (`ha.pid_namespace_unsafe`), child management with parent-death signal, probe, renew-tied heartbeat, kill paths, label, metrics, `fence install --destination`, advisory boot-time config look, unit and property tests, `guardmut` scope | 1 | 6.50 | 1.00 | 7.50 |
| 3b | Engine: parent-heartbeat dead-man switch and stale-epoch fatal on both engines, guards, chaos tests | 1 | 2.50 | 1.00 | 3.50 |
| 3c | **Engine HA policy**: `ha.enabled`, `ha.acknowledge-unfenced-plugins`, `pkg/hapolicy` with the closed F, C classification, registry provenance and registry-qualified acknowledgements, the check in `startRun` on both engines (after the dispensers are built), in the orchestrator and in provisioning and live apply, doctor and metric, the policy tests above, guards. Depends on the provenance carrier from the source-DLQ design | 1 | 4.75 | 1.00 | 5.75 |
| 4 | Module boundary: `ha/go.mod`, import-boundary test, second binary in the image, release signing path | 1 | 1.50 | 1.00 | 2.50 |
| 5 | `tests/ha` kind chaos suite with the review scenarios (forced delete, Node-object delete, supervisor hang, engine freeze, shared PID namespace, late write at an upsert destination with and without the fence, API create after start, `dev.enabled`), nightly workflow, failover-phase measurements, published results | 1 | 6.00 | 1.00 | 7.00 |
| 6 | Helm HA mode (after the chart's first release), including the taint procedure, RBAC guidance, and a test that no `hostPID` or `shareProcessNamespace` is set | 2 | 1.50 | 0.25 | 1.75 |
| 7 | Upgrade, downgrade and disable-HA tests | 1 | 1.00 | 1.00 | 2.00 |
| 8 | Runbooks (including "never force-delete a Conduit HA pod" and the unfenced-plugin acknowledgement), guarantees page, error codes, `llms.txt`, changelog | 2 | 1.00 | 0.25 | 1.25 |
| 9 | Kafka destination transactional-id fencing (`conduit-connector-kafka`), with a throughput measurement | 1 | 3.00 | 1.00 | 4.00 |
| 10 | Postgres destination: fence-trigger check at `Open` with a coded error (`conduit-connector-postgres`), real-server tests, guard | 1 | 2.00 | 1.00 | 3.00 |
| | **Total** | | | | **49.00** |

Build 39.00, Tier 1 review 9 x 4 x 0.25 = 9.00, Tier 2 review 4 x 0.25 = 1.00. **Without PR 1 (done): 45.00.** The
previous 48.75 grew by 0.25 for the `startRun` placement and registry-qualified opt-ins in PR 3c. The previous 43.25
grew by the engine-level policy (PR 3c +1.0 build), the Postgres connector check (PR 10), more chaos scenarios (PR 5
+0.5), supervisor work moved from 3c (PR 3 +0.5) and this document's revision (+0.5), on the same #3529 pricing.

Sequence: 1b first (gate); then 2, 3b and 4 in parallel; 3 after 2; 5 and 7 after 3 and 3b; then 6 and 8. About 29
agent-days on the critical path (1b, 2, 3, 3c, 5, 8, with the provenance carrier ahead of 3c) (1b, 2, 3, 5, 8). The
v0.24 target is at risk: build cannot start until the gate passes, and PR 5 is the long pole.

## Risk tier per PR

| PR | Tier | Why |
| --- | --- | --- |
| 1, 1b (this and the gate) | 2 | Docs and verification results; `docs/design-documents/` is not in the CODEOWNERS Tier 1 block |
| 2 | 1 | Position store write path, new serialized object, delivery under failover |
| 3 | 1 | Decides whether an engine may run; the data-integrity argument rests on it |
| 3b | 1 | Engine process lifecycle and the persist error path (`pkg/conduit`, `pkg/connector`, `pkg/lifecycle*`) |
| 3c | 1 | Engine change in `startRun`, orchestrator and provisioning (CODEOWNERS Tier 1 paths); decides which destinations may run under HA, and the late-write closure rests on it |
| 4 | 1 | `.github/` and the image and release path are CODEOWNERS Tier 1; self-certified by author is acceptable for CI and packaging, with the stamp |
| 5 | 1 | New chaos suite for invariants 1 to 4 and 6 |
| 6 | 2 | Chart |
| 7 | 1 | `tests/upgrade` is a CODEOWNERS Tier 1 path |
| 8 | 2 | Docs |
| 9 | 1 | Connector write path and delivery semantics (`conduit-connector-kafka`) |
| 10 | 1 | Connector open path and a fail-closed refusal (`conduit-connector-postgres`) |

## Open decisions for DeVaris

1. **Availability versus no-overlap on node loss.** The primary design never starts a second engine until the old one is
   confirmed gone. On a lost or partitioned node that means the pipelines stay down until the node is tainted out of
   service or the kubelet reports. That can be minutes to hours without automation. Recommend accept, because the
   alternative is a window in which two engines deliver and a stale write can overwrite a newer value at an upsert
   destination, which is a silent data change we cannot document away. Offer, as later work, an opt-in
   `overlap: bounded` mode (Alternative H) for deployments whose destinations are append-only or token-fenced, with the
   lost-update consequence in its name and its docs; I do not recommend building it in v0.24.
2. **Control-plane outage: stop or continue.** The leader stops its engine when it cannot renew, so an API-server outage
   longer than `RenewDeadline` stops every pipeline. Recommend stop, with no opt-in in v0.24, and the renew deadline as
   the documented knob.
3. **Postgres only for HA.** Recommend yes for v0.24: Badger on a volume and SQLite have no fence.
4. **Two required engine changes (PR 3b):** the parent-heartbeat dead-man switch and the stale-epoch fatal
   classification on a dedicated SQLSTATE. Both are small and Kubernetes-free, and neither is a clustering primitive:
   the switch knows no peers and no lease. Recommend approve. Without them a hung supervisor cannot be contained by the
   engine itself. If you reject the engine change, the fallback is to rely on the successor's graceful delete to kill
   the container, which only works while the node is reachable.
5. **Where the supervisor lives.** Recommend a separate Go module under `ha/` in this repository so `client-go` never
   enters the engine's `go.mod`.
6. **Leader routing by pod label, not by readiness.** Recommend the label (readiness-as-leader stalls a StatefulSet rolling
   update, **UNVERIFIED** until PR 1b), at the price of `pods patch` RBAC limited to two names.
7. **Out-of-service taint: automate or document.** Recommend document in v0.24 (an operator action after the node is
   confirmed shut down), and let the operator in the same release train automate it. Automating a force step inside the
   supervisor would put a guess about node state into the safety argument.
8. **Do not start the build until PR 1b passes.** Recommend yes. The verification list above is the set of premises the
   design
   rests on and none of them has been run.

9. **Default takeover mode.** Recommend `takeover: positive-evidence` (A1 or A2 only) as the default and the only mode
   in v0.24 GA; `self-fence-deadline` (B) ships opt-in, documented with its frozen-process residual, because B's
   guarantee depends on the old process being scheduled and its clock being right, which nothing in the engine can
   prove. The alternative is B on by default, which restores availability on partition at the cost of that residual.

10. **The late-write residual: unfenced keyed-upsert destinations (class U).** Written decision needed. Today's U list,
    precisely: S3 unless object keys are unique per write; MySQL; MongoDB; Elasticsearch and OpenSearch; vector
    databases, search and warehouse destinations; SaaS and REST APIs; Iceberg; every standalone destination; and Kafka
    until PR 9 (the engine cannot tell whether a topic is compacted, so it fails closed). For these a write the dead
    engine already sent can land after the successor's and leave a stale final value, a silent change of a record
    (invariant 6), and the design has no mechanism that closes it. Recommend: **HA refuses to run them, in the engine,
    on every path** (`ha.destination_unfenced`) unless an explicit per-plugin opt-in, `ha.acknowledge-unfenced-plugins`,
    is set with a reason and a name, logged at every start and exported as a metric. This is fail-closed with a loudly
    named unsafe path, and the opt-in is DeVaris's to allow or to forbid outright. If you forbid it, those destinations
    cannot run in HA mode at all until a fencing mechanism exists for them.
11. **Class C: append-only destinations (file, log, uncompacted Kafka, S3 with unique keys).** A late write is
    duplicated or ordered after the successor's; there is no final value to corrupt. This is an invariant 4 exception
    and CLAUDE.md requires your sign-off. Recommend allow by default, documented on the guarantees page with the metric
    that counts failovers; the alternative is to treat C like U, which would make most current built-in destinations
    refuse HA.
12. **PID 1 shape.** The supervisor is PID 1 and the engine its child with a parent-death signal, which satisfies
    "nothing in the namespace outlives its init". Recommend this over the engine literally as PID 1 with the supervisor
    in a sidecar, which loses the namespace-wide kill. The check refuses `hostPID`, `shareProcessNamespace` and any
    non-PID-1 supervisor with `ha.pid_namespace_unsafe`.
13. **Kafka destination under HA (PR 9).** Recommend building transactional-id fencing before v0.24 GA of HA, because
    Kafka is the most likely destination and otherwise it is U under the engine gate. It carries a throughput cost to be
    measured in PR 1b and reported before the connector is changed; if the cost is high, HA ships with Kafka as U
    (refused unless acknowledged) and PR 9 moves later.

14. **The engine-level HA policy setting (PR 3c).** An engine change, so it needs your approval. Recommend approve:
    `ha.enabled` is a destination-safety policy that knows no peers and holds no lease, so it is not a clustering
    primitive under the ADR, and it is the only place a check can be fail-closed for pipelines created through the API,
    hot reload or recovery. The alternative, a supervisor-side check, was shown not to be fail-closed (it cannot see
    pipelines created after start, and cannot probe with the API off). If you reject the engine change, HA cannot offer
    a guarantee about destinations, and the late-write case moves back to a documented residual, which the October rules
    do not allow.
15. **Opt-in granularity.** Recommend per plugin, qualified by registry (`builtin:x` or `standalone:x`, matched on the
    registry that served the dispenser), because connector IDs of API-created pipelines do not exist in advance; the
    cost is that one acknowledgement covers every pipeline using that plugin. The alternative, per connector ID, cannot
    be declared for API-created pipelines and would force HA to run config-provisioned pipelines only.

## Related

- `20260704-single-node-engine.md` (ADR, the rule this design stays inside); `20260723-partition-claims-protocol.md`
  (RFC, Level 2)
- `ROADMAP.md`: v0.23 design item, v0.24 "Active/passive HA on Kubernetes", Helm chart, Kubernetes operator
- `docs/architecture/guarantees.md` (Guarantees 1 and 4, the ack-after-durable-position rule), `deploy/README.md` (stop
  timeout)
- `20261130-bounded-source-ack-backlog.md` (bounds the un-flushed acks of a zombie), `20261202-durable-state-commits.md`
- `20261203-serialized-config-writes.md` (the orchestrator write lock is process-local; this design fences two processes)
- `pkg/connector/persister.go` (delay threshold), `pkg/conduit/readyz.go`, `pkg/conduit/config.go` (store backends)
