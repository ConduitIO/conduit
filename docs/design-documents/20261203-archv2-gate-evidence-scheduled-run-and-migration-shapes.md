# arch-v2 gate evidence, the rest of it: a scheduled cross-engine run, migration-shaped benchmarks, and the #2978 verdict

Roadmap: v0.23, "arch-v2 gate evidence, the rest of it". The v0.24 default-engine flip depends on it
([20261203-archv2-default-flip-plan](20261203-archv2-default-flip-plan.md), gap list (a), the last three rows). This
document is design only: no product code. Risk tier of this PR: **Tier 2** (docs). Each implementation PR carries its
own tier in _Effort estimate_; two of them are Tier 1: the scheduled workflow by the CODEOWNERS path floor (`.github/`),
and the AWS trust and policy bootstrap by judgment.

## Summary

The throughput criterion of the [graduation gate](../architecture-decision-records/20261006-archv2-graduation-gate.md)
is met (`benchi/archv2-gate/results/20261127-metal-c7i24xl/`). Three pieces of evidence the flip plan marks **Unmet**
remain:

1. **A scheduled cross-engine run**, so a regression is caught between releases, not at the next flip attempt. Proposal:
   a weekly (plus pre-release) job that launches the existing archv2-gate AWS harness from a GitHub Actions workflow
   through OIDC, runs 1x1 and 2x2 with v1, arch-v2 at `main`, and arch-v2 at the last green baseline SHA in one session,
   and opens or updates a `perf-regression` issue when a delta exceeds twice that session's A/A floor. About 1.3 h on a
   metal host plus about 2.1 h on a c6i.8xlarge per week, roughly **$10 a week** (prices UNVERIFIED, see _Cost_).
2. **Migration-shaped benchmarks.** The pipelines people migrate are Postgres/MySQL Debezium capture to Kafka, a sink
   (JDBC, S3, Elasticsearch) and Kafka-to-Kafka mirroring, not a generator writing to a file. The v0.21 CDC parity kit
   already carries four Postgres-CDC destinations and a 50-table shape, but it selects **one engine per invocation**
   (`benchi/v021-cdc-parity/run.sh:104-107`), so nothing compares the two engines on those shapes in one session.
   Proposal: add paired-engine arms to that kit rather than build a second harness, then add shapes in two waves; wave 2
   is gated on migrate rules that have not landed.
3. **Confirm or kill the stop-and-wait diagnosis behind #2978.** The staged-batch design's evidence predates read-ahead
   (#3210, merged 2026-10-19), and write-ahead acks (#3498) are still open. Proposal: re-measure on current `main` with
   a decision rule fixed before measuring, then ask DeVaris to sign off a **disposition** (confirmed, narrowed or
   killed) instead of signing the staged-batch document as an implementation plan.

Effort: **15.0 agent-days** for what the flip needs, **17.75** with the recommended first-wave Kafka mirror shape,
**23.25** with the two gated shapes. Range 21.75 to 26.25 for the full set. AWS spend to build it is about $36 if
nothing fails and $70 budgeted; steady state about $53 a month.

## Context

### What exists (verified 2026-12-03 on `origin/main` at `2fe12b8c`)

- **The gate run.** c7i.metal-24xl, CPU steal 0, arch-v2 +97.4% at 1x1 against an A/A floor of 2.2% and +42.6% at 2x2
  against 1.6% (`benchi/archv2-gate/results/README.md`). Only `1x1-*` and `2x2-*` sessions are committed
  (`benchi/archv2-gate/results/20261127-metal-c7i24xl/`).
- **The harness cannot be driven from CI today.** `benchi/archv2-gate/aws/main.go` creates, per run, a bucket (`:586`),
  an IAM role (`:391`), an instance profile (`:414`), a security group (`:434`) and one on-demand instance in
  `us-west-1` (`:218`). A CI role that may call `iam:CreateRole` can mint itself arbitrary permissions, so the launcher
  cannot be handed to a workflow as it is.
- **No workflow has AWS access.** The only workflow with `id-token: write` is `release.yml` (cosign keyless signing,
  `.github/workflows/release.yml:14-16,52,127`). There is no `aws-actions/configure-aws-credentials` anywhere in
  `.github/workflows/`.
- **No scheduled throughput job.** `benchi.yml` runs on a `30 6 * * *` schedule but only the harness unit tests; its own
  header says a GitHub runner "can produce neither" a dedicated box nor a loader ceiling, so a number from one "must
  never be published" (`.github/workflows/benchi.yml`, header). `bench-engine.yml` is PR-triggered and path-filtered,
  and not a required context (`CLAUDE.md`, Process maturity row).
- **Engine selection in the CDC kit is per invocation.** `export CONDUIT_ENGINE=${CONDUIT_ENGINE:-classic}`, with
  `v2` mapping to `--preview.pipeline-arch-v2` (`benchi/v021-cdc-parity/run.sh:104-107`). The committed classic passes
  (`results-aws/20261130T180136-passJ2a-classic-defaults-items123`, `...passJ2b-classic-defaults-main`) have no
  `NOTES.md`, and `results-arch-v2-capacity.md:388` says "No classic-engine arm on this box". A classic result and a
  v2 result from different runs are not comparable (`benchi/archv2-gate/README.md`, "Reading the summary").
- **What the kit already covers.** Postgres CDC to file, Postgres, S3 and Kafka destinations, each with an `-aa` twin
  for Conduit and a Debezium arm, plus 50-table arms (`benchi/v021-cdc-parity/README.md`, arm table).
- **The migrate corpus classes** (the pipelines `conduit migrate kafka-connect` is built to translate):
  `tests/migrate/corpus/{debezium-postgres,debezium-mysql,jdbc-sink,elasticsearch-sink,kafka-mirror,s3-sink}`
  and rule data in `pkg/kcmigrate/rules/data/` (`debezium-postgres`, `debezium-mysql`, `mirror-*`, `s3-sink`,
  `shared`, `worker`). ROADMAP v0.23 says JDBC source/sink and Elasticsearch/OpenSearch sink rules have not landed, the
  MySQL Debezium output mode has not shipped, and `Registry.Transforms` is empty so every SMT falls through to the
  placeholder outcome.
- **The in-process engine benchmark** (`pkg/internal/enginetest/engines/bench_test.go:54-107`) runs each shape on each
  engine with fake connectors and counts acked records. It has one latency shape, `1x1-acklatency100us` (`:64`), and no
  2x2 latency shape.

### The stop-and-wait claim, against the current code

The staged-batch design's diagnosis cites `worker.go:287`, `:445`, `:615-620`, `:890-894` and `:922`. Those line numbers
are stale. Current `main`:

| Claim | Where it is now | Still true? |
| --- | --- | --- |
| One pass at a time per source | `Worker.Do` loops one `doTask` per iteration (`pkg/lifecycle-poc/funnel/worker.go:472-490`) | Yes |
| The destination write blocks until every record is acked | `writeChunk` calls `Write`, then loops `Ack` until `ackCount == len(positions)` (`funnel/destination.go:436-470`) | Yes, on the synchronous path |
| N sources serialise on a shared tail | `taskNode.sharedMu.Lock()` held across the whole pass (`worker.go:631-632`, comment `:618-630`) | Yes for shared roots |
| Source ack happens only after the pass | `Worker.Source.Ack` (`worker.go:1292`) | Yes |
| **A single destination has no overlap** | `SetPipelined` gives a destination a flusher goroutine, only when it is not part of a destination fan-out (`funnel/destination.go:280-292`, wired at `pkg/lifecycle-poc/service.go:1722`) | **No, for 1xM with M = 1.** Read-ahead exists since #3210 |

So the diagnosis is already narrowed by code that landed after the design was written: it cannot hold for a
single-destination pipeline, and it can still hold for destination fan-out and for N sources into one shared
destination. Whether it limits anything at the latencies real destinations have is the open measurement. Whether Nx1 is
pipelined is UNVERIFIED (the `SetPipelined` comment excludes fan-out, and `sharedMu` is taken by the shared root; I did
not trace `service.go:1722` for N sources).

The staged design's own results cut both ways: ack latency of 100 us collapsed arch-v2 by 99.1% (937 vs 100,796 rec/s),
yet the prototype did **not** win at 1x1 default (`20261009-staged-batch-engine.md`, "Prototype results"), and the metal
gate run later put arch-v2 at +97.4% on that shape. Both can be true: the default shapes have zero ack latency, a
production Kafka `acks=all` or Postgres destination does not.

## Part A: the scheduled cross-engine run

### What it must answer

Between releases, "did a merged change move arch-v2 throughput by more than this session can resolve?" The gate ADR's
rules carry over unchanged: ground-truth sink counts, 60 s windows after a discarded warmup, alternated single runs, an
A/A control in the session, medians with spread, and **an unresolvable session is not a pass**.

### Design

- **Arms in one session** per shape: `v1@main`, `v2@main`, `v2@baseline`, where `baseline` is the last SHA whose
  scheduled run was green. Each round runs `v1, v2, v2-base, v1` so the two `v1` runs are the A/A control, as today
  (`benchi/archv2-gate/README.md`, "Single runs, alternated"). The harness already supports a second arm on a different
  SHA for a PR (`-fanout-pr`/`-fanout-sha`, `aws/main.go:228-229`); the baseline arm generalises that to a SHA.
- **Rates are never compared across sessions.** The baseline is stored as a SHA, not as numbers
  (`benchi/archv2-gate/README.md`: "Rates from different sessions are not comparable"). The baseline SHA is rebuilt in
  the new session every time. That costs one more image build (about 5 minutes, UNVERIFIED: the README gives about 20
  minutes of bootstrap and image builds for two images) and removes the drift problem.
- **After the v1 deletion (v0.25), the `v1` arm disappears and `v2@baseline` becomes the comparison.** The A/A control
  becomes two `v2@main` runs. The session shape is the same, which is why the baseline arm is built first and not as a
  v1 special case.
- **Shapes.** 1x1 and 2x2 at default config (the gate's shapes) on `c7i.metal-24xl`. The migration shapes (Part B) run
  on the CDC kit on a `c6i.8xlarge`, in a second job of the same workflow.
- **Cadence.** Weekly (Sunday 03:00 UTC, off-peak and clear of the cron slots listed in `benchi.yml`), plus
  `workflow_dispatch` with an optional SHA, plus a manual run inside each release's 48 h merge freeze.
- **Verdict, per shape.** `fail` when `v2@main` is below `v2@baseline` by more than 10% **and** by more than twice the
  session's A/A floor. This is the bench-engine rule (`.github/scripts/bench_engine_compare.py:56-60,172-173`) applied
  to a quiesced host, where the floor was 0.3 to 2.2% (`results/README.md`) so the rule resolves a 10% change. Also
  `fail` when `v2@main` is below `v1@main` by more than twice the floor, since the gate ADR's criterion is "not lower
  than v1 by more than the A/A floor".
- **`cannot-resolve`** (floor at or above 5%, a base that does not build, a `vmstat` steal above 0, a metal host not
  offered) is **not green**: the workflow fails, and the issue says why. This differs from `bench-engine.yml`, which
  reports "cannot resolve" without failing. That is right for a PR gate (no comparison is not a regression) and wrong
  for a scheduled evidence job (no comparison is no evidence). Two consecutive `cannot-resolve` runs open a
  `perf-harness` issue instead of a `perf-regression` one.
- **Where the verdict goes.** A job summary, an artifact (`summary.md`, `runs.csv`, `env.json`, `verdict.json`; a few
  hundred KB), and one open issue per class with a comment per run. A red scheduled run is a bug to fix, not a merge
  block: it is not in branch protection, the same standing as the nightly property and chaos-nightly jobs.
- **Evidence is committed when it is quoted.** `results/README.md` says any quoted result commits its whole directory.
  The scheduled run keeps raw results in S3 and the artifact. A human or agent commits a session's directory only when a
  release note, ADR or doc cites it.

### Credentials and the launcher

The workflow runs on `schedule` and `workflow_dispatch` only, never on `pull_request`. That is necessary and not
sufficient: a fork PR's head is fetchable through `refs/pull/*`, so a dispatch pointed at that SHA would run unreviewed
code on an instance with egress and an instance role. Recommended shape:

- **Dispatch is restricted to `main`.** The workflow's first step, before the AWS role is assumed, checks out full
  history and runs `git merge-base --is-ancestor <sha> origin/main`, failing otherwise. The default SHA is the tip of
  `main`. The workflow does not accept `-fanout-pr` or `-harness-pr` (`aws/main.go:228-231`); the harness and both
  engines are built from one `main` ancestor SHA. The job also refuses to run when `github.ref` is not
  `refs/heads/main`.
- **Trust policy, stated exactly.** A job that declares `environment: aws-perf` receives an OIDC token whose `sub` is
  `repo:ConduitIO/conduit:environment:aws-perf`, not a `ref:` subject, so a trust that required both would match
  nothing. The role trusts `token.actions.githubusercontent.com` with `aud = sts.amazonaws.com` and `sub =
  repo:ConduitIO/conduit:environment:aws-perf`. The `ref` restriction moves to where it can be enforced: the `aws-perf`
  environment's deployment-branch rule allows `main` only (GitHub settings, applied by DeVaris), and the ancestry check
  above covers the SHA. An alternative, a customised OIDC `sub` template that includes `ref`, is a repository-wide
  setting that changes every other workflow's subject and is not recommended.
- **Permission policy, derived from the launcher's calls and not from prose.** The A2 PR derives it by enumerating the
  API calls `-reuse-infra` mode makes and the tests record them. The classes it must contain, each scoped:
  `ec2:RunInstances` on the instance resource with conditions on `aws:RequestTag/perf-run`, `ec2:InstanceType` (the two
  types), and `aws:RequestedRegion`, plus the subnet, security-group, volume, network-interface and image resources it
  touches; `ec2:CreateTags` conditioned on `ec2:CreateAction = RunInstances`; `ec2:DescribeInstances` and the other
  describe calls (unscoped by nature); `ec2:TerminateInstances` and `ec2:StopInstances` on instances tagged `perf-run`;
  `ssm:GetParameter` for the AMI lookup (`aws/main.go:369`); and `s3:PutObject`, `GetObject`, `ListBucket` on the one
  bucket. **`iam:PassRole` is required**, because `RunInstances` with an instance profile needs it. It is allowed on the
  one instance-role ARN only, with `iam:PassedToService = ec2.amazonaws.com`, and on nothing else. The role has no
  `iam:Create*`, `Attach*`, `Put*` or `Update*`, so it cannot widen itself. Whether the launcher's current calls need
  anything beyond this list is UNVERIFIED until A2 enumerates them.
- **The instance role's own scope** is today SSM core plus `PutObject` on the run's prefix (`aws/main.go` package doc).
  Reuse mode keeps that: no `iam`, no broader S3, and the bucket has all public access blocked.
- The IAM role, instance profile, security group and bucket are created once by a documented, reviewed bootstrap, and
  the launcher gains a `-reuse-infra` mode that uses them. The current launcher creates all four per run
  (`aws/main.go:391-434,586`).
- **Cost guards.** The metal job's instance halts itself at `-max-minutes` (`aws/main.go:225`); the workflow sets 150.
  **The CDC kit has no such cap**: `benchi/v021-cdc-parity/run-aws.sh` has no `max-minutes` or shutdown (checked by
  grep) and destroys through a `terraform destroy` trap (`:221`), and `scripts/should-destroy.sh` deliberately keeps a
  box whose results it cannot confirm were collected. So the CDC job needs a hard cap (a `shutdown -h` scheduled on the
  instance at launch, with terminate-on-shutdown) added in B1. The workflow declares a `concurrency` group so two runs
  never overlap, and the launcher refuses to start when an instance tagged `perf-run` already exists. A2 creates an
  **AWS Budgets** alarm on the account with a monthly threshold of twice the stated steady state, notifying DeVaris.
- **The orphan sweeper is its own workflow on its own schedule** (hourly), not a step of the weekly job, because a
  sweeper that runs only inside the weekly job leaves an orphaned metal host running for up to a week, about $720 at the
  assumed $4.28 an hour (UNVERIFIED rate). It terminates `perf-run` instances older than 4 h. An instance tagged
  `results-unread` is **stopped, not terminated, after 12 h** and raises an alert: a stopped instance costs only its EBS
  volume, and the results are not lost. `terminate` for unread boxes is a manual step.
- A repository variable `PERF_SCHEDULE_ENABLED` is the kill switch for both workflows.

`.github/workflows/` is a CODEOWNERS Tier 1 path, so the workflow PRs (A3, and the sweeper inside it) are Tier 1 by the
path floor. `workflow_permissions_test.go` allowlists `statuses`/`checks: write` and rejects `write-all` (`CLAUDE.md`,
`go.mod` downgrade guard row); the scheduled workflow needs `id-token: write` and `issues: write` and no more; the
sweeper needs `id-token: write` only, and the test's allowlist must be read before the PR, not assumed (UNVERIFIED
whether it constrains `id-token`).

### Cost

All prices are on-demand, US regions, from memory, **UNVERIFIED**: confirm with the AWS price list before DeVaris
approves spend.

| Job | Instance | Time per run | Rate | Per run |
| --- | --- | --- | --- | --- |
| Gate shapes: 1x1 and 2x2, 4 runs per round (v1, v2, v2-base, v1), 5 rounds, about 90 s each, about 30 min per shape | c7i.metal-24xl | 1.0 h measured + 0.33 h bootstrap = 1.33 h | about $4.28/h | about $5.7 |
| CDC kit, paired engines, 2 destinations (file, Kafka): loader-ceiling plus 3 arms x 2 destinations = 7 arms x (1 warmup + 5 rounds) = 42 arm-runs at 2.38 min (Pass O: 52 arm-runs in 2.06 h) = 1.67 h, plus 0.4 h bootstrap | c6i.8xlarge + 200 GiB gp3 at 1192 MiB/s, 40,000 IOPS | 2.1 h | about $1.36/h plus EBS | about $4 |
| **Weekly total** | | | | **about $10** |

Monthly: 4.3 weekly runs plus one pre-release run is about **$53**. Nightly would be seven times that
(about $300 a month) and is rejected below. Building and debugging it is costed under _Effort estimate_.

## Part B: migration-shaped benchmarks

### Principle

Measure the pipelines the migration work claims to support, **in the engine comparison**, with the same method. Conduit
against Kafka Connect on the same shapes is a different question and lives in
`20261203-benchi-results-vs-kafka-connect.md`; the two share the shapes, and
the shape PRs are counted here once.

### Reuse the CDC kit, do not build a second harness

The kit already has what a migration shape needs and the archv2-gate harness lacks: a real Postgres with a measured
loader ceiling, a WAL ceiling, ground truth at four destinations, an A/A twin per Conduit arm, a disk model and a
disqualification rule (`benchi/v021-cdc-parity/README.md`, "The ceiling rule", "The disk limit"). The archv2-gate
harness is a generator-to-file engine comparison by design. Adding Postgres to it would copy the kit. The change is
smaller the other way round: make the kit able to run the two engines in one session.

### Shapes

| Wave | Shape | Why it is a migration shape | Status |
| --- | --- | --- | --- |
| 1 | Postgres CDC to Kafka, to Postgres (JDBC-sink equivalent), to S3, to file; 1 and 50 tables | `debezium-postgres` plus `jdbc-sink` and `s3-sink` corpus classes | Arms exist; need engine pairing (B1) |
| 1 | Kafka to Kafka (mirror) | `kafka-mirror` corpus class, `pkg/kcmigrate/rules/data/mirror-*.yaml` | Needs a Kafka-to-Kafka arm (B2). Partition, header and timestamp preservation is a v0.23 item; the shape must run with the preserving settings or it measures a pipeline `migrate` will not emit |
| 2 | MySQL CDC to Kafka | `debezium-mysql`; the largest Debezium family after Postgres | Gated: the MySQL Debezium output mode is not shipped, and MySQL is a standalone plugin, not built in |
| 2 | Postgres CDC to Kafka through an SMT chain (unwrap, route, drop) | The shape most Debezium deployments actually carry | Gated: `Registry.Transforms` is empty (ROADMAP v0.23, B4/B5) |
| not built | JDBC source (poll) and Elasticsearch/OpenSearch sink | Corpus classes exist | No Conduit counterpart for the JDBC source is verified; the ES rule has not landed. UNVERIFIED whether a built-in or labs Elasticsearch destination passes acceptance |

"Shapes people actually migrate" is a claim this document cannot back with data: I have no telemetry or survey in the
repo. The wave ordering follows the corpus classes and the v0.23 migrate work, which is the only evidence of demand
available. If DeVaris has migration demand data, it should reorder wave 2.

### The rules the kit already enforces stay

Ceiling rule (an arm within 5% of the loader or WAL ceiling is inadmissible), the A/A floor beside every delta, shipped
defaults labelled and any override labelled TUNED, `summarize.py` disqualifying checkpoint and disk-full rounds
(`benchi/v021-cdc-parity/README.md`). New: an engine pair that cannot be separated by the floor reports `unresolved`, as
in the gate ADR.

## Part C: confirm or kill the stop-and-wait diagnosis, and the sign-off

### What is being decided

Two separate things have been bundled:

1. **Is the diagnosis true on current code, and where?** A measurement.
2. **What happens to `20261009-staged-batch-engine.md` and `20261009-single-pipeline-engine.md`?** A decision. The ADR
   says it supersedes 20260704 and the 20261006 gate but is "proposed, held". The flip plan notes the funnel was evolved
   in place instead (shared fan-out batches, engine-owned destination batching, read-ahead, write-ahead acks) and that
   the staged prototype (#2978) is still a draft (`20261203-archv2-default-flip-plan.md`, "Which gate governs"). A
   reader cannot tell which bar governs.

### The measurement, with its rule fixed first

Run on current `main`, and again on #3498's head (it changes the ack path, so the verdict must name the SHA; if #3498's
head moves before it merges, the verdict is for the SHA measured and is re-run, not carried over, and the disposition
ADR states the SHA), in the in-process harness, both engines, same session, A/A floor reported, on a dedicated instance,
n = 6 per cell, as the staged document did (`c5.xlarge` there; `c7i.4xlarge` is enough here):

- ack latency 0, 100 us, 1 ms, 10 ms, at 1x1 and 2x2 (new shapes: `1x1-acklatency1ms`, `1x1-acklatency10ms`,
  `2x2-acklatency100us`, `2x2-acklatency1ms`; the first latency shape exists, `bench_test.go:64`);
- the block profile at 1x1 and 2x2 for each latency (`go test -c` binary with `-test.blockprofile`), reporting
  **per-goroutine occupancy** (time the worker goroutine is blocked in the ack loop or on `sharedMu`, divided by wall
  time), not a share of total blocked time: at rate 1 the total was 35 times wall in the position-encoding
  investigation, almost all parked supervisors, and a share against that denominator is meaningless
  (`20261130-cdc-position-encoding-and-the-ack-path.md:120-135`);
- one real-latency check that the fake connectors cannot give: the CDC kit's Kafka `acks=all` destination, classic vs
  arch-v2, from the paired arms (B1).

**Rule, written before the run** (proposals; DeVaris may move them before measuring):

- **Confirmed at a shape** if, at some L of 1 ms or less, arch-v2's median is below v1's by more than twice the
  session's A/A floor, **and** the worker goroutine's measured occupancy shows it blocked in the ack loop or on
  `sharedMu` for at least half of wall time.
- **Killed** if, at every L and at both shapes, arch-v2's median is within the floor of v1's or above it, and the real
  Kafka arm shows no ack-bound signature, defined as: the engine process's mean CPU is above 50% of one core's worth of
  its pinned allotment at the knee, or the source-to-destination queue depth stays below 10% of its credit at the knee,
  with throughput flat across the latency range within the floor (thresholds proposed; DeVaris may move them before
  the run).
- **Narrowed** otherwise: the diagnosis holds on the listed shapes only, which is the expected outcome given the code
  table above.

A floor too wide to separate the arms is `unresolved` and not a kill.

### The disposition, and the recommendation

The flip does not need the staged engine unless the measurement confirms a limit at a shape DeVaris cares about at
flip. Recommendation:

- **Do not sign off `20261009-staged-batch-engine.md` as an implementation plan.** Its architecture section describes
  an engine that was not built, its line references are stale, and its 12-point bar overlaps the flip plan's.
- **Sign off a disposition** from the measurement: on _killed_ or _narrowed_, a new ADR supersedes
  `20261009-single-pipeline-engine` (it is immutable; I did not verify that it has merged, its status line reads
  "proposed, held"), records that the engine evolved in place, and keeps the staged document as reference with a
  banner. On _confirmed_, the ADR names the shape and the latency at which the limit appears and schedules the staged
  engine or a narrower fix after the flip, with the flip itself unchanged if the default shapes still pass.
- The flip plan's item 0 ADR (the bar for the flip) is where the disposition is recorded, so there is one ADR, not two.

The sign-off is a Tier 1 human decision and needs a separate-session review of the measurement before DeVaris signs
(`CLAUDE.md`, Tier 1).

## Alternatives

### A1. Run the scheduled job on GitHub-hosted runners (rejected)

Free and trivial to wire up. Lost because the gate ADR requires quiesced hardware, and `benchi.yml`'s header already
says a hosted runner cannot produce a publishable number. The only in-repo noise data from a shared machine is the
laptop A/A session where one floor reached 104.6% (`results/README.md`). The A/A floor of `ubuntu-latest` for the
_in-process_ benchmark is not recorded anywhere I could find (UNVERIFIED), and that is what `bench-engine` already runs
per PR. A hosted-runner Docker run adds a network and a VM the metal run removed.

### A2. A permanent self-hosted runner on dedicated hardware (rejected)

Removes the OIDC and launch machinery and gives instant runs. Lost on cost and on risk: a c7i.metal-24xl left on is
about $3,100 a month (730 h at the assumed $4.28), a c6i.8xlarge about $990, against about $53 for ephemeral. A
persistent host that runs repository workflows also holds long-lived state for any workflow to find. Ephemeral instances
with no ingress and a hard halt are what the existing launcher was written for.

### A3. Nightly instead of weekly (rejected for now)

Catches a regression within a day instead of a week, at about seven times the cost. A regression introduced on a Monday
is found on Sunday under weekly, which bisects across about a week of merges. bench-engine already gates engine PRs on
every change. Nightly is the upgrade if a regression is found late twice; the workflow takes the cron as a variable.

### A4. Keep it manual, run before each release (rejected)

Zero build cost, about $10 a release. This is the status quo, and it is why the flip plan lists the item as Unmet: the
check exists only at the next flip attempt, which is the failure the roadmap item names.

### B1. A second harness for migration shapes inside archv2-gate (rejected)

Would put a Postgres, a loader, a WAL model and four destinations into a harness designed to need none of them. That is
the CDC kit rewritten, with its disqualification rules forgotten. See _Reuse the CDC kit_.

### B2. Gate-style in-process shapes only (rejected as the whole answer)

Cheap and low noise. Lost because the claim is about migrated pipelines and the in-process harness uses fake connectors;
the staged design itself says its numbers are "engine-cost numbers, not end-to-end connector throughput". Kept as the
cheap complement (C1).

### C1. Build the staged engine to settle it (rejected)

Settles it by construction and costs weeks of Tier 1 work, to answer a question the existing benchmark shapes plus two
latency variants can answer in about four agent-days.

### C2. Kill the diagnosis on the existing 2026-10 data (rejected)

The data is real but predates #3210 and #3498, and the code table above shows one of its premises no longer holds.
Killing on stale data repeats the retraction history in `benchi/METHODOLOGY.md`.

## Failure modes

| Failure | Effect | Mitigation |
| --- | --- | --- |
| OIDC role over-scoped | Anyone able to run a `main` workflow can launch instances | Trust pinned to the `aws-perf` environment (`sub` and `aud`) whose deployment rule allows `main` only; dispatch SHA must be an ancestor of `main`; `iam:PassRole` on the one role ARN only, no other `iam` write; tag-conditioned `RunInstances`; instance type allowlist; no `pull_request` trigger |
| Instance not terminated | Metal at $4.28/h left running | Self-halt at `-max-minutes`, `InstanceInitiatedShutdownBehavior=terminate` (`aws/main.go` package doc), `cleanup` with `if: always()`, an hourly sweeper workflow that terminates `perf-run` instances older than 4 h, and stops (not terminates) `results-unread` ones after 12 h with an alert, plus a Budgets alarm and a `concurrency` group. The CDC job has no self-halt today (B1 adds one) |
| Metal host not offered in the region | No evidence that week | Fails the run as `cannot-run`; the default is no fallback to shared hardware (`aws/main.go:221`) |
| Floor wider than the effect | False pass | `cannot-resolve` fails the workflow, never green |
| Baseline drifts (a slow regression accepted as the new baseline) | Gradual decay | The baseline SHA moves only on a green run and only forward by one release; `perf-regression` issues name the delta against the last **release** baseline too |
| Harness defect produces a wrong number | A false alarm, or worse a false green | The `benchi.yml` self-tests run on every change to the harness; first three scheduled runs are labelled `shakedown` and gate nothing; no scheduled number is quoted until a human has read the raw `runs.csv` |
| Disk full or checkpoint in a CDC round | Bad round | `summarize.py` already disqualifies those rounds (`benchi/v021-cdc-parity/README.md`, "The disk limit") |
| Paired-engine arm drifts from the single-engine arm | Two sets of arm definitions | The pair is one arm with a parameter; the old arms stay byte-identical (checked by `test-summarize.py`-style golden) |
| A result is read as a correctness claim | Throughput is a rate | Said in the summary: the harness counts records, the chaos suite checks they are the right ones (`results/README.md`, "What this does and does not settle") |
| Scheduled job costs more than stated | Surprise bill | `-max-minutes`, a monthly spend line in the runbook, and prices marked UNVERIFIED until confirmed |

None of this touches the data path, so none of the seven data-integrity invariants is at risk from these PRs. The
**flip** is Tier 1 and is not part of this document.

## Rollback

- Scheduled workflow: set `PERF_SCHEDULE_ENABLED=false`, or delete the workflow file. No product state is touched.
- AWS side: terminate tagged instances, delete the role, bucket and profile created by the bootstrap. The bootstrap PR
  ships a `teardown` that does exactly that.
- Harness changes are additive (a new `-baseline-sha` flag and `-reuse-infra` mode, a new paired-engine arm); the
  existing arms and commands keep their behaviour and are covered by the existing `benchi.yml` tests.
- Disposition ADR: immutable once merged, superseded by a later ADR, as every ADR is.

## Observability

- Per run: `verdict.json` (shape, arms, medians, spread, A/A floor, per-round deltas, verdict, reason), `summary.md`,
  `runs.csv`, `env.json`, `vmstat.log` with steal. These already exist in the harness except `verdict.json`.
- Alerting: a `perf-regression` issue with the delta and the floor next to it; `perf-harness` for unresolved or infra
  failures; a workflow failure email through the repository's existing notification settings.
- A trend table in the runbook (`docs/operations/perf-regression.md`): last 12 runs, median delta against baseline and
  against v1, floor. Rates are never plotted across sessions; only within-session deltas are, because that is all that
  is comparable.
- The runbook follows `CLAUDE.md`: symptom, diagnosis, remediation.

## Test plan

- Comparer: unit tests for the third-arm verdict, including a floor above 5%, a missing arm, a steal above 0, a metal
  host not offered, and an injected 12% slowdown that must fail and an injected 8% that must not. The existing harness
  tests (`benchi/archv2-gate/stats_test.go`, `main_test.go`, `aws/main_test.go`) keep passing, and `benchi.yml` runs
  them.
- Launcher: the `-reuse-infra` path tested against a fake EC2 client the way `aws/main_test.go` already does (UNVERIFIED
  how much of `main_test.go` is client-faking; check before estimating beyond the stated 3.0 days).
- Workflow: a `workflow_dispatch` dry run with `-max-minutes 20` and a one-round, one-shape session before the first
  scheduled run; the three shakedown runs described above.
- Paired-engine arms: the existing `test-*.sh` and `test-summarize.py` suites extended with a paired fixture; an A/A of
  the pair (v2 against v2) that must report a floor, and a deliberately slowed arm that must be detected.
- Latency shapes: each new shape must run on both engines in `make bench-engine` and produce a finite rate.
- The measurement for Part C is itself the test: its rule is committed in the PR before the run is launched, and the PR
  commits the raw output beside the verdict.
- No performance claim is made by this document. Every number quoted above is from a committed result or marked
  UNVERIFIED.

## Effort estimate

Model: agent-days, one agent-day = 8 h. Per PR, build days (including the PR's own tests and docs) plus review. A review
round is a review-plus-fix round of **0.5 to 2 h** (point 1 h = 0.125 day). **Tier 1 PRs take 4 rounds** (point 0.5 day,
range 0.25 to 1.0) and **Tier 2 PRs take 2 rounds** (point 0.25 day, range 0.125 to 0.5). Human sign-off wait is not
counted, and neither is waiting for a CI or AWS run to finish. The range column comes from the review model only; build
uncertainty is in the drivers below.

| # | PR | Tier | Build | Review (point) | Total (point) | Range |
| --- | --- | --- | --- | --- | --- | --- |
| A1 | Harness: `-baseline-sha` third arm, `verdict.json`, `cannot-resolve` classes; launcher `-reuse-infra` | 2 | 3.0 | 0.25 | 3.25 | 3.125 - 3.5 |
| A2 | One-time AWS bootstrap and teardown (OIDC role and trust, scoped permission policy with `iam:PassRole`, Budgets alarm, bucket, profile, SG); IAM trust and policy, Tier 1 by judgment; needs DeVaris to apply | 1 | 1.5 | 0.5 | 2.0 | 1.75 - 2.5 |
| A3 | `bench-scheduled.yml` and the hourly sweeper workflow: OIDC, two jobs, ancestry check, concurrency, issue open/update, kill switch (`.github/`, Tier 1 by path floor) | 1 | 2.0 | 0.5 | 2.5 | 2.25 - 3.0 |
| A4 | Runbook, `CLAUDE.md` Process-maturity row, ROADMAP tick | 2 | 0.75 | 0.25 | 1.0 | 0.875 - 1.25 |
| B1 | CDC kit: paired-engine arms in one session, summariser support, Postgres CDC wave-1 shapes, hard runtime cap | 2 | 2.0 | 0.25 | 2.25 | 2.125 - 2.5 |
| C1 | In-process latency shapes (1 ms, 10 ms; 2x2 variants) and block-profile capture | 2 | 1.5 | 0.25 | 1.75 | 1.625 - 2.0 |
| C2 | The measurement session, write-up in the staged document, the disposition ADR draft | 2 | 2.0 | 0.25 | 2.25 | 2.125 - 2.5 |
| | **Subtotal, what the flip needs** | | **12.75** | **2.25** | **15.0** | **13.875 - 17.25** |
| B2 | Kafka-to-Kafka mirror shape (wave 1, recommended) | 2 | 2.5 | 0.25 | 2.75 | 2.625 - 3.0 |
| | **Subtotal with B2** | | **15.25** | **2.5** | **17.75** | **16.5 - 20.25** |
| B3 | MySQL CDC to Kafka shape (wave 2, gated on the MySQL output mode) | 2 | 3.0 | 0.25 | 3.25 | 3.125 - 3.5 |
| B4 | SMT-chain shape (wave 2, gated on the B4/B5 translators) | 2 | 2.0 | 0.25 | 2.25 | 2.125 - 2.5 |
| | **Total** | | **20.25** | **3.0** | **23.25** | **21.75 - 26.25** |

Arithmetic. Reviews: two Tier 1 PRs (A2, A3) at 4 x 0.125 = 0.5 each = 1.0; eight Tier 2 PRs at 2 x 0.125 = 0.25 each =
2.0; total 3.0. Low: two at 4 x 0.0625 = 0.25 each = 0.5 and eight at 2 x 0.0625 = 0.125 each = 1.0, so 1.5; high: two
at 4 x 0.25 = 1.0 each = 2.0 and eight at 2 x 0.25 = 0.5 each = 4.0, so 6.0. Builds sum to 20.25. Totals: 20.25 + 3.0 =
23.25; low 20.25 + 1.5 = 21.75; high 20.25 + 6.0 = 26.25. The flip-needed subtotal is the row sums: builds 12.75,
reviews 1.0 (A2, A3) + 1.25 (A1, A4, B1, C1, C2) = 2.25, total 15.0; low is the sum of the row lows, 3.125, 1.75, 2.25,
0.875, 2.125, 1.625 and 2.125, which sum to 13.875; and the row highs sum to 17.25. With B2 (2.75, range
2.625 to 3.0): 17.75, low 16.5, high 20.25.

Order and critical path: A1 and C1 first, in parallel. A2 needs DeVaris (his apply, and the environment branch rule) and
runs beside A1. A3 follows A1 and A2, A4 follows A3. B1 runs beside the A track. C2 follows C1 and B1 (it uses the
paired Kafka arm). Critical path A1, A3, A4 is 3.25 + 2.5 + 1.0 = 6.75 agent-days; C2 is gated by C1 and B1 at 1.75 +
2.25 + 2.25 = 6.25. Two tracks, so the flip-needed subtotal is about 7 calendar agent-days with two agents, not 15.0.

**AWS instance-hours and cost to build**, per the _Cost_ table (prices UNVERIFIED): A1 and A3 shakedown, 3 clean metal
runs of 1.33 h = 4.0 h, about $17; B1 and B2, 4 CDC runs of 2.1 h = 8.4 h on a c6i.8xlarge, about $11 plus about $3 of
EBS; C2, one `c7i.4xlarge` session of about 6 h at $0.714, about $4. In total 4.0 metal-hours, 8.4 c6i-hours and 6
c7i-hours, about $36 if nothing fails. Budget twice that for failed runs, about $70. Steady state is about $53 a month.

Uncertainty drivers: (1) A2 depends on AWS account access I do not have; if DeVaris applies it, add his waiting time,
not mine. (2) A first scheduled run that shows a real regression will start an investigation that is not in this
estimate. (3) B3 and B4 depend on work not landed; their builds assume the MySQL output mode and translators exist and
are stable. (4) B1 assumes the kit's compose files can host two Conduit services per arm without port clashes
(UNVERIFIED; the A/A twin already does this for two services). (5) C2 could be `unresolved` and need a larger instance
or more rounds, which adds one session (about $5, 0.5 day).

## Open decisions for DeVaris

1. **AWS access for CI: scoped OIDC role and one-time bootstrap (recommended), or keep launches manual.** The first
   gives a real scheduled run; the second means this item stays Unmet. It needs you to create or approve the AWS account
   trust, which a session cannot do. Recommend the OIDC role, with the policy above and `main`-only trust.
2. **Cadence and spend: weekly plus pre-release, about $53 a month (recommended), nightly about $300, or per-release
   only about $10.** Recommend weekly. Move to nightly after two late-found regressions.
3. **Verdict on `cannot-resolve`: fail the scheduled run (recommended) or report and pass.** Recommend fail; it is the
   gate ADR's "not a pass" rule, and a scheduled job that can go green with no evidence has no purpose.
4. **Baseline policy: last green SHA, advanced only by a release (recommended), or advanced every green run.** The
   second lets a slow decay through. Recommend per-release advance with the weekly delta reported against both.
5. **Migration shapes: wave 1 plus the Kafka mirror now (recommended), wave 2 when its prerequisites land, JDBC source
   and Elasticsearch sink not at all until Conduit counterparts exist.** If you have migration demand data, reorder wave
   2.
6. **#2978 disposition: measure first with the rule above, then sign the disposition (recommended), or sign the staged
   document as is, or close it now.** Recommend measure first; it costs about 6 agent-days and one session, and the code
   already shows one premise has changed. Please confirm or move the thresholds in _The measurement, with its rule fixed
   first_ before the run, not after.
7. **Do the two `20261009` documents get superseded in the flip plan's item 0 ADR (recommended) or in a separate ADR.**
   Recommend one ADR so there is one bar.

## Related

- [20261006-archv2-graduation-gate](../architecture-decision-records/20261006-archv2-graduation-gate.md)
- [20261009-staged-batch-engine](20261009-staged-batch-engine.md)
- [20261009-single-pipeline-engine](../architecture-decision-records/20261009-single-pipeline-engine.md)
- [20261203-archv2-default-flip-plan](20261203-archv2-default-flip-plan.md)
- [20261019-funnel-read-ahead-pipelining](20261019-funnel-read-ahead-pipelining.md)
- `20261203-benchi-results-vs-kafka-connect.md`
- `20261203-profiling-as-a-ci-gate.md`
- `benchi/METHODOLOGY.md`, `benchi/archv2-gate/README.md`, `benchi/v021-cdc-parity/README.md`
- #2978 (staged prototype, draft), #3184, #3498, #3210, #2956, #3067, #3499
