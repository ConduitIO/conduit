# arch-v2 default flip and classic engine deletion: what is left

## Summary

This plan lists the product work still needed before arch-v2 (`pkg/lifecycle-poc`) becomes the default engine and the
classic engine (`pkg/lifecycle`) is deleted. It covers the two v0.23 ROADMAP items "Default engine flip and v1 engine
deletion" and "arch-v2 gate evidence, the rest of it". Every gap below was checked against the code on `origin/main` at
`01021bbb` (2026-12-03), not only against the docs.

The short version:

- The throughput criterion is met. The remaining gate criteria are not: recovery parity, Tier 1 sign-off, and parts of
  multi-source parity.
- Two parity gaps in N-source pipelines are data-integrity class and are not tracked anywhere. arch-v2 gives every
  source its own DLQ window, so a nack threshold the operator set on classic stops holding at flip. It also opens one
  DLQ connector per source against the same target, which corrupts or fails a file DLQ. Under the October 2026
  postmortem rules neither can ship as a documented limitation.
- arch-v2 silently ignores processor `workers`, refuses DLQ `sdk.batch.*`, and refuses non-literal `sdk.batch.*`. On
  classic, all three work today. At flip they change behaviour or stop pipelines that start today.
- The upgrade test never crosses engines. `tests/upgrade/resume` runs classic to classic and arch-v2 to arch-v2, so the
  actual flip upgrade (a classic-written position resumed by arch-v2) is untested.
- No release has announced the classic engine's removal. Under "announce, warn, remove, minimum two minor versions" the
  earliest clean deletion is v0.25.

Recommendation: announce in v0.23 and land the parity fixes there, flip in v0.24 with a hidden fallback, delete classic
in v0.25, and remove the ignored flag in v0.26. Flipping in v0.23 is possible only if every P0 item below lands before
the v0.23 Tier 1 freeze. That is unlikely: the processor model PR (#3184) has been a draft since 2026-10-17.

Risk tier of this document: Tier 2 (docs). Every implementing item it lists is Tier 1 unless marked otherwise.

## Context

### Which gate governs

Two documents define the bar, and they disagree on status:

- [20261006-archv2-graduation-gate](../architecture-decision-records/20261006-archv2-graduation-gate.md) is the gate
  `ROADMAP.md` cites. It requires: throughput at 1x1 and 2x2 within the A/A floor, recovery parity, a green chaos suite,
  Tier 1 sign-off, and every remaining criterion of
  [20260704-pipeline-architecture-v2](../architecture-decision-records/20260704-pipeline-architecture-v2.md).
- [20261009-single-pipeline-engine](../architecture-decision-records/20261009-single-pipeline-engine.md) says it
  supersedes both, but its own status line reads "proposed, held". Its 12-point bar is in
  [20261009-staged-batch-engine](20261009-staged-batch-engine.md), "Rollout and graduation bar". That bar assumes the
  funnel is replaced by a staged engine in v0.21. That did not happen. The funnel was evolved in place instead: shared
  fan-out batches, engine-owned destination batching (#3321), read-ahead pipelining for single-destination pipelines
  (20261019), write coalescing, and now write-ahead acks (#3498). The staged prototype (#2978) is still a draft.

The flip PR cannot be signed off against two bars, one of which is held and describes an engine that was never built.
Item 0 of the plan settles this with a new ADR.

### What is already done

- Throughput (20261006 decision 3, first bullet): `benchi/archv2-gate/results/20261127-metal-c7i24xl/`, c7i.metal-24xl,
  arch-v2 median +97.4% at 1x1 (A/A floor 2.2%) and +42.6% at 2x2 (floor 1.6%). Only `1x1-*` and `2x2-*` sessions are
  committed.
- Fan-out cost fix (decision 2): `BenchmarkEngineFanOut` at 1.0x / 2.04x / 2.59x for 1, 2 and 4 destinations.
- benchi regression gate: live and blocking (`.github/workflows/bench-engine.yml`), PR-triggered and path-filtered.
- Chaos: `tests/chaos (race, x3)` is required, and the nightly is green on main from 2026-11-29 to 2026-12-03.
- Persister errors are read on arch-v2 (#2929, closed). Error-recovery backoff and `max-retries` are ported
  (`pkg/lifecycle-poc/service.go:2692`, `:2734`). The DLQ window gives the same result as classic for a single source
  (`pkg/lifecycle/dlqparity`).
- SIGTERM is bounded on arch-v2 (#3482, decision 1 of
  [20261202-archv2-withheld-acks-and-bounded-shutdown](20261202-archv2-withheld-acks-and-bounded-shutdown.md)).
- The guard mutation gate covers `pkg/lifecycle-poc` (17 guards, empty baseline).

## Gap list

Classes: **(a)** a gate criterion; **(b)** a behaviour parity gap; **(c)** a deletion task; **(d)** a migration or
upgrade concern. **P0** blocks the flip, **P1** blocks deletion, and **P2** is cleanup.

### (a) Gate criteria

| Criterion | Source | Status | Evidence |
| --- | --- | --- | --- |
| 1x1 and 2x2 throughput within the A/A floor | 20261006 d3 | **Met** | metal 20261127 results, above |
| Superlinear fan-out fixed first | 20261006 d2 | **Met** | ROADMAP v0.23, `BenchmarkEngineFanOut` |
| Recovery parity with v1 | 20261006 d3, 20260704 | **Unmet** | Single-source DLQ parity holds. N-source DLQ window semantics differ (b1). #2997, the poison-record loop on both engines, is open with #3481, #3484 and #3486 in flight. No test compares recovery across engines beyond the DLQ window |
| Chaos suite green | 20261006 d3 | **Met as worded** | Required and green nightly. But the v2 liveness pin is still skipped (`pkg/internal/enginetest/engines/invariants_test.go:501`) until #3498 lands, and kills with several flushes in flight under write-ahead have no chaos case yet |
| Multi-source / multi-destination parity | 20260704 | **Partly met** | `service_nxm_test.go` and the N-source chaos suites pass. The N-source DLQ gaps b1 and b2 are open |
| Committed end-to-end benchi comparison | 20260704 | **Met** | metal 20261127 |
| Tier 1 human sign-off | all | **Unmet** | No flip PR exists |
| Scheduled cross-engine run | ROADMAP v0.23 | **Unmet** | `benchi.yml` nightly runs only the harness unit tests. The gate run is manual |
| Migration-shaped benchmarks | ROADMAP v0.23 | **Unmet** | Only 1x1 and 2x2 shapes exist in `benchi/archv2-gate/shapes` |
| Confirm or kill the stop-and-wait diagnosis (#2978), sign off on 20261009-staged-batch-engine | ROADMAP v0.23 | **Unmet** | #2978 is a draft. The design's latency row (arch-v2 −99.1% at 100 µs ack latency) predates #3498 and read-ahead pipelining. Read-ahead is scoped to single-destination pipelines, so 2x2 under ack latency has not been re-measured |

If ADR 20261009's bar governs, these are also unmet: 4x4, batched and latency-injected shapes on AWS (item 1); RSS and
allocations per record measured end to end (2); the differential test, upgrade and downgrade against real binaries in
both directions, and the metrics parity test (3); the position golden test (4); the processor model (6); a 24 h soak (7).
Met: the benchi gate is live (12) and guard mutation covers `pkg/lifecycle-poc` (10). Not verified in this survey: the
acceptance-suite pipelined-write test on the certified connector set (5).

### (b) Behaviour parity gaps

| # | Gap | Classic | arch-v2 | Priority |
| --- | --- | --- | --- | --- |
| b1 | DLQ nack window is per source | One window per pipeline: `pkg/lifecycle/service.go:1130` builds one DLQ node | One `funnel.NewDLQ` per source with its own `WindowNackThreshold` (`pkg/lifecycle-poc/service.go:1907`). A threshold of 5 tolerates 5 x N nacks. `20260801-archv2-multiconnector-nsource.md` (M1) records this as "documented, not redesigned". At flip, a policy the operator relied on loosens silently, which `pkg/lifecycle/dlqparity`'s own package doc calls invariant-3-adjacent | **P0** |
| b2 | N DLQ connectors on one target | One DLQ connector, `pl.ID+"-dlq"` (`pkg/lifecycle/service.go:1132`) | One connector per source, `buildDLQName` (`pkg/lifecycle-poc/service.go:1796`, `:1872`), all with the same `pl.DLQ.Settings`. A file DLQ gets independent concurrent writers: interleaved records, or an `Open` failure (nsource design, M2, "documented not redesigned"). Fix it or fail closed; the postmortem rule rules out documenting it | **P0** |
| b3 | Processor `workers` | `workers > 1` builds a `ParallelNode` (`pkg/lifecycle/service.go:1018`) | `buildProcessorTasks` (`pkg/lifecycle-poc/service.go:1742`) never reads `Workers`, and nothing warns. Latency-bound processors (HTTP, embeddings) lose their parallelism silently. ADR 20261009 d6 gates the flip on the ordered worker pool plus the `stateless` declaration (#3016, #3184, draft) | **P0** |
| b4 | DLQ `sdk.batch.size > 1` or `sdk.batch.delay > 0` | Runs | Refused at start with `pipeline.archv2_destination_batching_unsupported` (`pkg/lifecycle-poc/batching_guard.go:81`, `service.go:568-573`). A pipeline that starts today stops starting at flip | **P0** (fix, or announce and warn on classic first) |
| b5 | Non-literal `sdk.batch.*` (env reference) on a destination or DLQ | Runs | Refused with `pipeline.archv2_destination_batching_not_literal` (`batching_guard.go:179`) | **P0** (same as b4) |
| b6 | Live processor reconfigure | In place, `stream.ProcessorNode.Reconfigure` (`pkg/lifecycle/stream/processor.go:283`, `pkg/lifecycle/reconfigure.go:50`) | Always refuses (`pkg/lifecycle-poc/service.go:1298`); `provisioning` falls back to `StopAndWait` + `Start` (`pkg/provisioning/plan.go:702`). Accepted by ADR 20261009. Needs a release-note entry and a classic-side warning | P1 (announce) |
| b7 | One-to-many processors (`split`, `clone`, `ai.chunk`) | Refused, `pipeline.fanout_requires_arch_v2` (`pkg/lifecycle/stream/processor.go:225`) | Supported | Gain. The code becomes fallback-only |
| b8 | Connector metric semantics | `conduit_connector_execution_duration_seconds` is observed only for destinations, per record, from write to ack (`pkg/lifecycle/stream/destination.go:128`). No `conduit_connector_records_total`, `conduit_connector_errors_total`, `conduit_dlq_records_total` or `conduit_dlq_errors_total` | Observed for sources and destinations as batch duration divided by records (`pkg/lifecycle-poc/funnel/connector_metrics.go:135`), and emits the four counters. `docs/metrics.md:30-34` lists the counters without saying classic never emits them | P0 (docs and parity test), values accepted |
| b9 | Batch-shape contract checks | Tolerates duplicate or empty positions within a batch | Fails with `pipeline.duplicate_source_position` / `pipeline.empty_source_position` (`funnel/codes.go:43`, `:69`; `worker.go:1104`, `:1316`) | P0: audit the certified connectors |
| b10 | Oversized records | The gRPC stream closes on a record above `max-receive-record-size` | Nacked before the Write, with `pipeline.record_exceeds_max_receive_size` (`funnel/destination.go:270`); the DLQ policy decides | Gain. Release note |
| b11 | Validate, lint, dry-run, doctor, MCP | Engine checks run only with `--preview.pipeline-arch-v2` / MCP `arch_v2` (`cmd/conduit/internal/validate/engine.go:248`, `cmd/conduit/root/doctor/doctorcheck/doctorcheck.go:139`, `cmd/conduit/internal/mcp/tools_offline.go:39`) | Must be on by default at flip. #3235: the tooling still flags destination `sdk.batch.size > 1`, which the runtime accepts | P0 |
| b12 | Shutdown | `StopAll(ctx, reason)` then `Wait(exitTimeout)` (`pkg/conduit/runtime.go`, `registerCleanupV1`) | `Shutdown(ctx, exitTimeout, …)`, bounded (#3482). #3492 follow-ups are open: the graceful `StopAll` goroutine is not joined, and a forced exit returns code 0 | P0 (#3492 items 1 and 3) |
| b13 | Engine-selection branches | | `pkg/conduit/runtime.go:707` (service), `:1042` (cleanup), `:1674` (exit-on-degraded); `pkg/conduit/config.go:423-424`. The interface comment at `runtime.go:358-360` still says arch-v2's `StopAndWait` always refuses, which is no longer true | Flip PR |
| b14 | Embedders | Root package `Options` has no engine selector, so embedders run classic | They move silently at flip | Release note plus an `Example` |
| b15 | `--preview.pipeline-arch-v2-disable-metrics` | n/a | v2-only knob with no successor named | Decision (Q3) |

`pkg/lifecycle` and `pkg/lifecycle-poc` match on status transitions (both write Running, Recovering, Degraded,
SystemStopped and UserStopped, and force-stop wraps `ErrForceStop` fatal on both: `pkg/lifecycle-poc/service.go:940`).
They also match on the inspector, which lives in `pkg/connector` and `pkg/processor` and is shared, and on the
hash-only DLQ refusal (GHSA-m3mw-fpw8-w765), present on both.

### (c) Deletion tasks

1. **Move what arch-v2 borrows from `pkg/lifecycle` before deleting it:** `ErrRecoveryCfg`,
   `InfiniteRetriesErrRecovery`, `ErrProcessorNotLiveReconfigurable`, `ConnectorService`, `FailureEvent`
   (`pkg/lifecycle-poc/service.go:31`, `:72`, `:1285`, `:2740`), and `pkg/lifecycle/enginefatal`
   (`pkg/lifecycle-poc/funnel/dlq.go:25`). `pkg/conduit/config.go:34` and `pkg/provisioning/plan.go:53` import
   `pkg/lifecycle` too. The reverse import, `pkg/lifecycle/stream/destination_acker.go:27` importing `funnel`, goes away
   with the deletion.
2. **Delete** `pkg/lifecycle` (about 20.7k lines with tests), `pkg/internal/enginetest/engines/v1.go`,
   `tests/upgrade/harness_v1.go`, `tests/upgrade/tasks_v1.go`, `tests/upgrade/shapes_v1_test.go`, the classic cases in
   `tests/upgrade/resume`, and the classic variants in `tests/chaos` (`batched_source_test.go`,
   `fanout_deepclone_sigkill_test.go`, `recovery_child.go` `lcEngineV1`).
3. **Keep the parity oracles.** `pkg/lifecycle/dlqparity` and the v1 arm of `pkg/internal/enginetest` are the only
   cross-engine oracles. Turn them into reference-model tests before deleting the v1 code, or the flip loses its
   regression net.
4. **CI and process files:** path filters in `chaos.yml` (line 127), `bench-engine.yml`, `guardmut.yml` and
   `value-correctness.yml`; the `pkg/lifecycle` entries in `.github/coverage-baseline.txt`; CODEOWNERS;
   `.github/guardmut-guards.txt` (each removed guard needs a `guardmut-removed:` line in the PR body).
5. **The flag.** `--preview.pipeline-arch-v2` stays accepted and ignored, and warns on every start, from the flip
   release until at least two minors later. It is mirrored in `run`, `dev`, `mcp`, `doctor` and `deploy`
   (`flags.SetDefault`), and is a flag on `pipelines validate`, `lint` and `dry-run`, and an MCP input (`arch_v2`). All
   of these are public CLI and MCP surfaces under the same schedule.
6. **Error codes are public contracts.** Keep `pipeline.archv2_destination_batching_unsupported`,
   `pipeline.archv2_destination_batching_not_literal`, `pipeline.archv2_destination_batch_unbounded_wait`,
   `lifecycle_v2.partial_graceful_stop_escalated` and `lifecycle_v2.stop_and_wait_timeout` registered and emitted under
   their current names. Renaming them is a breaking change and buys nothing. `pipeline.fanout_requires_arch_v2` stays
   registered through the deprecation window, emitted only by the fallback.
7. **Docs:** the flag's usage text (`pkg/conduit/config.go:423`), the `split` and `clone` processor docs
   (`pkg/plugin/processor/builtin/impl/split.go:69`, `clone.go:57`) and their generated specs, the template gallery
   (`cmd/conduit/root/pipelines/template_gallery.go:246`) and the RAG template README, `docs/operations` runbooks, the
   `docs/architecture` pages, `llms.txt`, `llms-full.txt`, and the `conduit-site` architecture and pipeline-semantics
   pages.
8. **Package name.** After deletion, `pkg/lifecycle-poc` is the only engine. Renaming it is optional and mechanical.
   Do it in its own PR, separate from any behaviour change, because guard names (`lifecycle-poc-*`), path filters and
   the coverage baseline all key on the path.
9. **Stale issues to verify and close:** #2580 (force-stop now wraps fatal, `service.go:940`), #2547
   (`TestServiceLifecycle_PipelineError` is no longer skipped), #2563 (force-stop is tested,
   `service_test.go:692`, `:1049`), #2273 and #2306 (2025 epics superseded by this plan).

**Does `preview` to default need a deprecation notice first?** For flag users, no: the flag keeps working as a no-op.
For everyone on the default engine, yes. The flip removes behaviour they rely on (b3 to b6), and deleting classic
removes the engine itself. No release note has announced either: v0.21.0 says only "arch-v2 grows toward the single
engine". The announcement therefore goes out in the v0.23 notes. Classic starts warning, per affected pipeline, in
v0.23. Classic is removed no earlier than v0.25.

### (d) Migration and upgrade concerns

1. **Position format.** By design it is unchanged. Both engines persist through `pkg/connector` `Source.Ack`, which
   writes the last position of the slice it is given (`tests/upgrade/doc.go`). Nothing proves the bytes match. Needed:
   the golden test from 20261009-staged-batch-engine ("Position and state format"), which compares persisted connector
   state after a clean drain on both engines.
2. **Cross-engine resume is untested.** `tests/upgrade/resume/resume_test.go:55-58` runs `classic` and `arch-v2` as
   separate arms, and each arm uses the same engine on both binaries. Needed:
   - a v0.22.x classic base resumed by an arch-v2 head;
   - an arch-v2 head resumed by the classic fallback (rollback);
   - SIGTERM and SIGKILL variants for both.

   It is skipped unless `CONDUIT_UPGRADE_BASE_REF` is set, and it is not a CI job (`tests/upgrade/resume/doc.go:31-33`).
   It has to run in CI before the flip.
3. **DLQ identity.** DLQ connectors are never persisted (`connector.ProvisionTypeDLQ`), so there is no store migration.
   The DLQ component ID in metrics labels and logs does change, from `<pipeline>-dlq` to `<pipeline>-dlq-<hash>` per
   source. Dashboards that key on it break. Release note.
4. **Duplicate window after a crash.** It grows from one record in flight to bounded batches. The bound is the ack
   backlog (#3448 count, #3471 bytes) plus the write-ahead window from #3498. The contract stays at-least-once; the
   release note states the bound.
5. **Rollback.** v0.24: the hidden fallback, per process, with state compatible both ways (proven by d2). After
   deletion: downgrade the binary. A pipeline that uses one-to-many processors cannot roll back to classic at any point.

## In-flight PRs on this path

| PR | What | Gap it closes |
| --- | --- | --- |
| #3498 | arch-v2 writes ahead of destination acks, bounded, with `pipeline.destination_withheld_acks` | #2990 decision 2. Lifts the v2 skip on `TestLiveness_DestinationBatchingBehindSingleRecordReads`, and is the precondition for re-measuring the latency shapes (a, stop-and-wait row) |
| #3471 | Byte bound for the source ack backlog | Bounded memory and the crash duplicate window (d4). Engine-shared |
| #3484 | `Recovering` status carries the cause, plus `conduit_pipeline_recoveries_total{cause}` | Recovery parity (a), step 1 of #2997. Both engines, no behaviour change |
| #3481 | Design: bound consecutive no-progress recoveries, `pipeline.record_recovery_exhausted` | Recovery parity (a): the #2997 bound. Design only; off by default for two minors per its decision 2 |
| #3487 | Bound standalone WASM `Process`, `processor.timeout` | Shared hardening on both engines. Not a parity gap, but it doubles the work while classic exists |
| #3483 | Bound processor `Teardown` (#3479) | Shutdown (b12) on both engines |
| #3184 (draft) | `ProcessBatch` and the `stateless` declaration | Prerequisite for b3 |
| #2978 (draft) | Staged engine prototype | The ROADMAP's confirm-or-kill item; see Q1 |

## Plan: ordered work

0. **ADR: the flip bar** (Tier 1 decision, DeVaris). Supersede 20261006 and replace the held 20261009 bar with the one
   that applies to the evolved funnel. Keep 20261009's principles: one engine, no user choice, a hidden fallback for one
   release, the ledger, bounded memory. State that the staged engine is not a flip prerequisite, or that it is. Close or
   park #2978 accordingly. Everything below is sized against this ADR.
1. **Land in flight:** #3498, #3471, #3484, #3483, #3487; then the #3481 bound; then #3492 items 1 and 3 (join the
   graceful stop, non-zero exit on a forced stop).
2. **b1 and b2, N-source DLQ:** a shared window across a pipeline's sources (or one shared DLQ sink), and a refusal of
   exclusive-target DLQs with more than one source until it ships. P0, Tier 1.
3. **b4 and b5:** route the DLQ through the engine's destination batching path so DLQ `sdk.batch.*` stops being refused.
   Fall back to announce-and-warn only if that path cannot land in time. Make classic warn now about non-literal
   `sdk.batch.*`.
4. **b3:** the processor model (#3016, #3184, audited built-ins, ordered worker pool). In the meantime, arch-v2 warns
   with a code when it ignores `workers`.
5. **Announce and warn (v0.23):** classic warns at start, with codes, for every config that changes at flip (b3 to b6,
   b1). Add a `conduit doctor` check that runs with no flag. Release notes name the flip and deletion versions.
6. **Tooling (b11):** fix #3235. Engine checks in validate, lint, dry-run, doctor and MCP become unconditional at flip.
7. **Evidence:** the cross-engine resume test in CI (d2); the position golden test (d1); a nightly differential test,
   classic against arch-v2, in the always-report/fail-closed pattern; the metrics parity test and `docs/metrics.md`
   (b8); the connector batch-shape audit (b9).
8. **Gate run:** the scheduled cross-engine run, plus 4x4, latency-injected (after #3498), batched and migration-shaped
   shapes on metal, with A/A controls. Then one 24 h soak.
9. **Flip PR (v0.24):** arch-v2 becomes the default. Add the hidden `--preview.classic-engine` fallback, which warns
   on every start. `--preview.pipeline-arch-v2` is accepted, ignored and warns. Clean up the branches at
   `runtime.go:707`, `:1042` and `:1674`. Fix the stale comment at `runtime.go:358`. Docs, `llms.txt` and release notes
   go in the same PR. Tier 1 sign-off from a fresh-context session.
10. **Deletion (v0.25):** steps c1 to c4 and c7, in that order. The c8 rename comes after, in its own PR.
11. **Flag removal (v0.26):** remove `--preview.pipeline-arch-v2` and its CLI and MCP mirrors.

## Alternatives

- **Flip and delete together in v0.23, as ROADMAP.md says.** Rejected. It skips the announce and warn stages for
  default-engine users and leaves no fallback. It ships b1 and b2 unless they are fixed first, and it would flip with
  `workers` silently ignored.
- **Flip in v0.23 with the fallback, and delete in v0.24.** Possible only if steps 0 to 8 land before the v0.23 Tier 1
  freeze. Even then, deleting in v0.24 is one minor after the announcement, which breaks the two-minor rule. Not
  recommended.
- **Auto-select arch-v2 only for fan-out pipelines (20261006 decision 5).** Rejected. It keeps two engines alive
  indefinitely, which ADR 20261009 rules out.

## Failure modes this plan guards against

- A classic-written position misread by arch-v2: d1 and d2, the golden and cross-engine resume tests, with SIGKILL.
- A loosened DLQ policy or a corrupted DLQ: b1 and b2 are fixed or fail closed, never documented.
- Pipelines that stop starting at flip (b4, b5, b9): warned a release ahead, and shown by `doctor` before the upgrade.
- A silent throughput loss for `workers` users (b3): the flip waits for the pool, or ships a coded warning that DeVaris
  has explicitly accepted.
- A regression found after deletion with no oracle left: c3 keeps the parity tests as reference models.
- Rollback: the fallback for one release, with state compatible in both directions. Detection: the coded warnings,
  `conduit_pipeline_recoveries_total`, and `pipeline.destination_withheld_acks`.

## Issues to file

Not filed. Titles and bodies, ready to paste.

1. **ADR: arch-v2 default flip bar (supersedes 20261006; resolves held 20261009)**. The flip has two bars. 20261006
   is cited by the ROADMAP; 20261009 says it supersedes 20261006 but is "proposed, held", and its bar assumes a staged
   engine that was never built (#2978 is a draft). Decide the bar for the evolved funnel, whether the staged engine is
   in scope, and what happens to #2978. Tier 1. Blocks the flip.
2. **arch-v2: N-source pipelines get one DLQ nack window per source**. `pkg/lifecycle-poc/service.go:1907` builds a
   `funnel.DLQ` per source, each with `WindowNackThreshold`; classic has one per pipeline. At flip, a threshold of K
   tolerates K x N nacks. This is invariant-3-adjacent and was recorded as "documented, not redesigned"
   (nsource design, M1). Fix: a shared window, or fail closed for N > 1 with a non-zero threshold. Regression test:
   N-source pipeline, threshold K, K+1 nacks spread across sources, which must halt as on classic. Tier 1, P0.
3. **arch-v2: N-source pipelines open N DLQ connectors on one target**. `buildDLQName`
   (`pkg/lifecycle-poc/service.go:1796`) gives each source its own DLQ connector with the same settings. A file DLQ
   then has concurrent independent writers (nsource design, M2). Fix: one shared DLQ sink, or refuse exclusive-target
   DLQ plugins when there is more than one source, with a coded error. Test: a two-source pipeline with a file DLQ and
   nacks from both sources, every DLQ record intact. Tier 1, P0.
4. **arch-v2: route the DLQ through engine batching so DLQ `sdk.batch.*` is not refused**. Today
   `pipeline.archv2_destination_batching_unsupported` (`batching_guard.go:81`) refuses DLQ `sdk.batch.size > 1` or
   `sdk.batch.delay > 0`, which classic runs. At flip these pipelines stop starting. Tier 1, P0.
5. **arch-v2 ignores processor `workers` without a word**. `buildProcessorTasks` (`service.go:1742`) never reads
   `Workers`; classic builds a `ParallelNode`. Ship a coded start warning now. Gate the flip on the ordered worker pool
   (#3016, #3184), or on an explicit decision to flip without it. Tier 1, P0.
6. **classic: start-time warnings for configs that change at the default flip**. Coded warnings plus a `conduit
   doctor` check with no flag required, for: `workers > 1`, DLQ `sdk.batch.*`, non-literal `sdk.batch.*`, reliance on
   live processor reconfigure, and N-source pipelines with a DLQ. This is the "warn" stage of the deprecation. Tier 2.
7. **tests/upgrade/resume: cross-engine resume, in CI**. Add classic base to arch-v2 head, and arch-v2 head to the
   classic fallback, with SIGTERM and SIGKILL, against v0.22.x. Run it as an always-report CI job. Today each arm uses
   the same engine on both binaries (`resume_test.go:55-58`) and the test is skipped without
   `CONDUIT_UPGRADE_BASE_REF`. Tier 1, P0.
8. **Position golden test across engines**. After a clean drain of the same input, persisted connector state is
   byte-equal on classic and arch-v2. Covers file, generator and postgres sources. Tier 1, P0.
9. **tests/differential: classic against arch-v2, nightly**. Same generated scenarios on both engines. Equal delivered
   sets, per-source order per destination, final positions and DLQ contents. Then promote it to required with the
   always-report/fail-closed pattern before the flip. Tier 1, P0.
10. **Metrics parity across engines**. `conduit_connector_execution_duration_seconds` means different things on each
    engine (`stream/destination.go:128` vs `funnel/connector_metrics.go:135`). Classic does not emit
    `conduit_connector_records_total`, `conduit_connector_errors_total` or `conduit_dlq_*_total`. Add a parity test and
    say so in `docs/metrics.md`. Tier 2, P0.
11. **Certified connectors: audit batch-shape contracts arch-v2 enforces**. Duplicate and empty positions within a
    batch fail on arch-v2 (`pipeline.duplicate_source_position`, `pipeline.empty_source_position`) and pass on
    classic. Pipelined writes also need checking. Run the audit on the certified set and the Python SDK. Tier 2, P0.
12. **Scheduled cross-engine gate run, with 4x4, latency, batched and migration shapes**. Monthly and before each
    release, on metal with A/A controls, results committed. Re-measure the latency shapes after #3498. Tier 2, P0.
13. **Flip: arch-v2 default, hidden classic fallback, `--preview.pipeline-arch-v2` ignored with a warning**. Covers
    runtime branches, tooling defaults (#3235), MCP `arch_v2`, docs, `llms.txt`, release notes and an embedder
    `Example`. Tier 1.
14. **Decide `--preview.pipeline-arch-v2-disable-metrics`**. Pick a successor name or retire the knob. It follows the
    flag's deprecation schedule. Tier 2.
15. **Delete the classic engine**. Move shared types and `enginefatal` out of `pkg/lifecycle`. Convert `dlqparity` and
    the enginetest v1 arm to reference models. Delete the package, the harnesses and the classic test arms. Update path
    filters, the coverage baseline, CODEOWNERS and guardmut. Tier 1, P1.
16. **Close stale arch-v2 issues #2580, #2547, #2563, #2273, #2306** after re-checking each against main. Tier 3.

## Recommended release sequence

| Release | Content |
| --- | --- |
| v0.23 | Plan steps 0 to 8 as far as they land. **Announce** in the release notes that the default flips in v0.24 and classic is removed in v0.25. Classic **warns** per affected pipeline (issue 6). No default change |
| v0.24 | **Flip**, if the ADR's bar is met. Hidden `--preview.classic-engine` fallback, warning on every start. `--preview.pipeline-arch-v2` accepted, ignored, warning. Kafka Connect comparisons may start from this release |
| v0.25 | **Delete** classic, the fallback and `pkg/lifecycle`. Package rename optional, in its own PR |
| v0.26 | Remove `--preview.pipeline-arch-v2` and its CLI and MCP mirrors |

The ROADMAP's v0.23 entry moves accordingly. Until v0.24 ships, any "Conduit at shipped defaults" number measures
classic.

## Open questions

- Q1: Is the staged engine (#2978) still the plan, or does the evolved funnel graduate? This decides item 0.
- Q2: Does the flip wait for the ordered worker pool (b3), or ship with a coded warning?
- Q3: `--preview.pipeline-arch-v2-disable-metrics`: a successor name, or retirement?

## Related

- [20260704-pipeline-architecture-v2](../architecture-decision-records/20260704-pipeline-architecture-v2.md),
  [20261006-archv2-graduation-gate](../architecture-decision-records/20261006-archv2-graduation-gate.md),
  [20261009-single-pipeline-engine](../architecture-decision-records/20261009-single-pipeline-engine.md)
- [20261009-staged-batch-engine](20261009-staged-batch-engine.md),
  [20260801-archv2-multiconnector-nsource](20260801-archv2-multiconnector-nsource.md),
  [20261202-archv2-withheld-acks-and-bounded-shutdown](20261202-archv2-withheld-acks-and-bounded-shutdown.md)
- #3015, #3016, #2997, #2990, #3235, #3492; PRs #3498, #3471, #3484, #3481, #3487, #3483, #3184, #2978
- `docs/postmortems/20261021-data-loss-and-process-failures.md` (no document-and-defer for data-loss gaps)
