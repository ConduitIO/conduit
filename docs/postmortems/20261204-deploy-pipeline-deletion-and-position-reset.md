# Postmortem: deploy-created pipelines deleted on restart, and apply silently resetting source positions (v0.17.0 to v0.22.0)

Blameless. Status: **draft**. Severity: **sev-0** (invariant 2: a restart must never corrupt or lose position state;
invariant 3: no path may drop a record without delivering it). Two bugs, one release range. `#N` is an issue or PR in
`ConduitIO/conduit`.

## Summary

Found 2026-12-04 by a fresh-context Tier 1 review of #3605 (a fix for a third, smaller deploy bug), which then
reproduced both bugs below on released v0.17.0 and v0.22.0.

- **Bug A. Every server restart deletes the pipelines `conduit pipelines deploy` created**, with their connectors,
  processors and stored source positions. Cause: `provisioning.Service.Init` deletes every pipeline tagged
  `ProvisionTypeConfig` that is not in the pipelines directory, and deploy creates its pipelines with that same tag.
  Fix: #3606.
- **Bug B. `deploy --apply`, `apply` and the MCP apply tool silently reset source positions.** Three causes: the CLI
  sent already-prefixed connector ids that the server prefixed again, so an unchanged file planned to delete and
  recreate every connector (fixed in #3605 at `176c42a3`); renaming (or removing, or retyping) a source connector
  deleted its position with no mention in the plan; and a CLI of one version against a server of another could do the
  first one again. Fix: #3605 at `c8ad31b9`.

Fresh-context review of the fixes (#3606 at `55939930`, #3605 at `c8ad31b9`) found two more gaps of the same classes,
both fixed in the same PRs (see "Gaps found in review of the fixes"):

- **Bug C. File reconciliation dropped positions the same way as B2.** Renaming a source connector in a `pipelines.path`
  file and restarting ran the same actions builder with no gate (#3605 `5084a3a8`).
- **Bug D. A pipeline of unknown origin was kept and then resumed.** A pipeline a pre-v0.23 release provisioned from a
  file, whose file was removed, kept consuming and writing after the restart with only a warning (#3606 `46e6a834`).

No production report is known. Anyone who deployed a pipeline with `conduit pipelines deploy` (or `apply`, or the MCP
deploy tool) on v0.17.0 to v0.22.0 and then restarted `conduit run` lost the pipeline and its positions at that restart.

**Workaround until the patch releases (verified by reading the code, not by running a pipeline).** Do not use
`deploy`/`apply` for pipelines that must survive a restart. Put the pipeline's YAML in `pipelines.path` instead:
`Init` keeps every pipeline whose id is declared there. For Bug B, keep connector ids stable in the file, stop treating
`--yes` as safe, and read the plan for `delete connector` lines on source connectors before applying.

## Timeline

All dates 2026.

| Date | Event |
| --- | --- |
| 07-08 | Design doc `20260708-cli-pipeline-deploy-apply.md` (written before v0.17.0). Its failure-mode section covers plan staleness, running pipelines and atomic apply; the document never mentions `Init`, `ProvisionedBy` or what the next start does to a deployed pipeline (searched, not only read). |
| 07-13 | v0.17.0 ships `conduit pipelines deploy` and `apply` (`cmd/conduit/internal/deploy`), with `transactionalImport` tagging pipelines `ProvisionTypeConfig`. |
| 11-25 | v0.22.0 ships with both bugs. |
| 12-04 | #3605 opened for the doubled connector id. The review (changes-needed @ `176c42a3`) reproduces Bug A on v0.17.0 and v0.22.0 and shows the head CLI resetting a position against an older server. |
| 12-04 | Fixes written: #3606 (A), #3605 `c8ad31b9` (B). This postmortem. |

## Impact

- **Bug A.** At each restart of `conduit run`, every pipeline created by deploy is removed: the pipeline, its
  connectors and processors, and each source's stored position. I reproduced it on a real v0.22.0 binary: deploy
  through the live API, 100 records delivered, SIGTERM, restart. The startup line is
  `"deleted":["deployed"]` and `pipelines ls` is empty. Records written to the source while the server was down are
  not read. Nothing is logged at warning level, so the operator is not told.
- **Can it lose data, not only duplicate it?** Yes, observed on v0.22.0 by the reviewer with real brokers (a Badger
  store, an empty `pipelines.path`, `pipelines deploy --apply --yes`, `pipelines start`, produce N, SIGTERM, produce M while
  the server is down, restart, re-deploy):
  - **Kafka 4.0.0, `builtin:kafka` source:** the restart logged `"deleted":["kpipe"]` and the pipeline list was `[]`. After
    the re-deploy the source had no position and started at the end of the topic. **110 of 160 records were delivered;
    records 101-150, all 50 produced while the server was down, were never delivered.** That is loss, not duplication
    (invariant 3). The 50 of 150 figure is the loss for the 150 records of that run.
  - **Postgres 16.16, `builtin:postgres` logical replication:** the pipeline was deleted and the replication slot went with
    it (`pg_replication_slots` empty). The re-deploy snapshotted again: 250 records delivered, 150 distinct, **100
    duplicates**, no loss. At-least-once holds, the position does not.
  - A source that starts at the beginning with no position re-reads (duplicates); one that starts at the end skips.
    Which one happens is the source's default, not something the operator chose.
- **Bug B.** `deploy --apply --yes` on an **unchanged** file deleted and recreated every connector under
  `<pipeline>:<pipeline>:<id>` (reproduced on v0.17.0, v0.20.x, v0.21.x, v0.22.0 and `main`): stored position `NQ==`
  became `null`, the connector ids changed permanently (including `conduit.source.connector.id` in records), and
  for a Postgres source the new id owns a new replication slot (a re-snapshot or re-read risk, not tested). A rename
  of a source connector did the same with only a generic `delete connector` line in the plan.
- **Bug C (observed on #3605 `c8ad31b9` with Kafka 4.0.0).** A file-provisioned Kafka pipeline delivered 10 records;
  after SIGTERM `src` was renamed to `src2` in the file, 10 more were produced, and the restart left connectors
  `[cpipe:dst, cpipe:src2]` with the new source at the end of the topic: **records 11-20 were lost**, with no warning and
  no error code. Present in every version that has the planner, so v0.17.0 to v0.22.0 and `main`, and since the original
  `Init` reconciliation, so also earlier versions (not checked). The dev watcher refused the same edit, so a restart
  bypassed it.
- **Bug D (observed on #3606 `55939930`).** A pipeline file-provisioned by v0.22.0 and running, file removed, server
  restarted on the fix: the pipeline was kept, `STATUS_RUNNING`, consumed 10 new Kafka records and wrote them to its
  destination (20 delivered), with a warning as the only signal. The operator had removed the file to stop that data flow.
- **Affected versions.** v0.17.0 through v0.22.0 inclusive, including every v0.20.x and v0.21.x patch. Checked in the
  code of v0.17.0, v0.18.0, v0.19.0, v0.20.0, v0.20.7, v0.21.0, v0.21.2, v0.22.0, `release/v0.20.x` and
  `release/v0.22.x`: `transactionalImport` imports with `ProvisionTypeConfig` and `deleteOldPipelines` deletes on
  that tag in all of them. v0.16.x has no deploy. Fixed versions: none yet.
- **Not affected by A.** Pipelines created from files in `pipelines.path`, and pipelines created through the HTTP/gRPC
  pipeline API (tagged `ProvisionTypeAPI`). Pipelines from files are affected by C (position loss on a rename).

## Root causes

### A. One tag for two origins

`pipeline.ProvisionTypeConfig` was meant to say "managed by a config file". Two writers use it:

1. `Service.provisionPipeline` (from `Init`): pipelines created from the pipelines directory.
2. `Service.transactionalImport` (from `ApplyPlan` and `ApplyPlanLive`, so from every deploy path): pipelines created
   by deploy.

`Init` ends with `deleteOldPipelines(allPls)`, which deletes every pipeline with `ProvisionedBy ==
ProvisionTypeConfig` whose id is not among the ids found in the directory. The reconciliation was written for writer
1 ("remove pipelines whose file was removed") and was never told about writer 2. A deployed pipeline has no
file there, so it is deleted at the next start. The deletion goes through `Service.Delete`, which removes the
connectors, processors and positions.

Why nothing caught it: every deploy test ran one process, so a restart was never in a test. The planner and apply
tests use mocks, and `Init` tests use hand-built `ProvisionTypeConfig` pipelines that did come from files.

### B1. The CLI enriched ids twice

`deploy.ParseSinglePipeline` returns the enriched config (`config.Enrich` prefixes connector ids with
`<pipeline id>:`). `RemoteService.pipelineDocument` sent those ids, and the server's `enrichAndValidate` runs
`Enrich` again, and `Enrich` is not idempotent. The ids became `p:p:src` and matched nothing stored. A second, smaller
cause kept an unchanged file from planning empty: the planner compared stored pipelines (nil slices and maps) with
desired ones (empty, non-nil) using `cmp.Equal`. Both fixed in #3605 at `176c42a3`.

### B2. A position drop looked like any other delete

`deleteConnectorAction` deletes the connector instance, and the position is stored on it. Removing, renaming
(delete old id, create new) or retyping a source connector therefore throws the position away. The plan showed
`provisioning.connector.delete` with effect `restart`, the same as deleting a destination, and `--yes`, `apply` and the
MCP tool carried it out. There was no refusal and no flag. #3605 at `176c42a3` had described the case as "visible in the
plan, operator's decision"; CLAUDE.md does not accept that for data loss.

### B3. CLI and server versions

The B1 fix, shipped in a CLI, made it send single-prefixed ids. A pipeline deployed earlier by the old CLI is stored
under doubled ids on any server, and an older server also cannot report or refuse a position drop. The head CLI
against such a server planned to delete and recreate every connector, and with `--yes` the position went from `NQ==`
to `null` (reproduced with the main server and the head CLI).

### C. The same planner, a path the gate did not cover

`Init` -> `provisionPipeline` -> `importPipeline` builds and runs the same actions as deploy. The B2 gate sat in
`ApplyPlan` and `ApplyPlanLive`, not in the builder, so the reconciliation of `pipelines.path` still deleted a renamed
source's position. The first fix for B2 enumerated the callers of the apply functions, not the callers of the code that
decides to delete; the review that found C did the second.

### D. Fail-open at a decision point

The first fix for A kept a pipeline whenever the store could not prove its origin, and logged a warning. Keeping was
right; resuming was not: `lifecycleService.Init` runs after provisioning and resumes every `StatusSystemStopped`
pipeline, so "kept" meant "running". CLAUDE.md names the case: where code cannot tell whether continuing is safe, stop
with a coded error, never log a warning and go on.

## Detection

Neither bug had a test, an alert or a user report. A is a missing-restart blind spot of the test suite. Both were found
by the fresh-context review that CLAUDE.md requires for Tier 1, which read the existing behavior on the touched path
(`Init`, `deleteOldPipelines`) and not only the diff, and ran the released binaries. The author session of #3605 had
run the apply path against a live server and verified positions across an apply, but not across a restart, and
had listed the older-server case as a known gap instead of a blocker. The second review round ran real Kafka 4.0.0 and
Postgres 16 and the released binary, and found C and D by exercising the paths next to the diff (a restart after a rename;
a restart after a file removal) rather than by reading it.

## Fixes

| Bug | Change | Where |
| --- | --- | --- |
| A, D | `Init` decides on proof of origin, recorded under separate store keys bound to the pipeline's `CreatedAt` (a stale record proves nothing; the last writer owns). **File proof** (`provisioning:file-origin:<id>`, written when Init creates or adopts the pipeline) deletes it when its file is gone. **Deploy proof** (`provisioning:deploy-origin:<id>`, written in the same transaction as every apply; an empty-plan apply also writes it) keeps it and lets it resume, without a warning. **No proof** (an older release, a crash between import and record, an unreadable or stale record, or both records) keeps the pipeline and its positions and does **not** resume it: it is marked stopped with `provisioning.pipeline_origin_unknown`, which says how to resume (apply its config) or delete it (file back, restart, remove, restart). The pipeline's stored format and `ProvisionType` values do not change. | #3606 (`45f89b4de`, `0bf42883e`, `46e6a834b`; `55939930c` only regenerates `llms*.txt`) |
| B1 | `pipelineDocument` removes the prefixes `Enrich` added; the planner compares with `cmpopts.EquateEmpty()`. | #3605 `176c42a3` |
| B2 | `Plan` marks every delete of a source connector that has a stored position (`Change.DropsPosition`, code `provisioning.connector.delete_drops_position`; an unreadable or unknown position is marked). `ApplyPlan` and `ApplyPlanLive` refuse such a plan with `provisioning.position_reset_refused` unless `WithPositionReset` is passed; the CLI flag is `--allow-position-reset` on `deploy` and `apply`. The plan (text and `--json`: `changes[].dropsPosition`, `summary.dropsPosition`) names the drop. The MCP `apply` tool cannot set the flag. | #3605 `c8ad31b9` |
| C | `importPipeline` takes optional vetoes that run after the stored state is read and before the first action. `provisionPipeline` passes `positionGuard`, which marks drops like `Plan` does and refuses with `provisioning.position_reset_refused`: nothing is applied, the pipeline is marked stopped with the reason so it is not resumed under its old config, and for a pure rename (same type, plugin and settings) the suggestion names the id to keep. Per-pipeline opt-in in the YAML: `allow-position-reset: true`, config version 2.3, read only by startup provisioning. | #3605 `5084a3a82` |
| B3 | The CLI detects an older server from `Diff.position_accounting` (proto field 4) in the `PlanPipeline` response, which only servers with B2 set, and refuses plan and apply with `provisioning.server_too_old` before sending `ApplyPipeline`. Not a version-string compare: nightlies and development builds break those. `GetInfo`'s version is used only in the message. | #3605 `c8ad31b9` |

### Gaps found in review of the fixes

Both are fixed, not deferred.

- **C. Position drop on file reconciliation** (#3605 `5084a3a82`). Refused at startup, pipeline left as stored and
  stopped, `allow-position-reset: true` per pipeline as the explicit opt-in, rename hint when the new connector has the
  same type, plugin and settings. The test `TestKafka_RenamedSourceInPipelinesPath_RefusedAtRestart` runs a real build
  against real Kafka and fails on `c8ad31b9`.
- **D. Orphaned legacy file pipeline resumed** (#3606 `46e6a834b`). Three-state decision above. The first-version text
  said "kept (warning)" and omitted that the pipeline kept running; that was wrong. `TestKafka_OrphanFilePipelineIsKeptButNotResumed`
  fails on `55939930c`.
- A side effect of the D fix: pipelines deployed on v0.17 to v0.22 have no record, so they come up **stopped, once**, after
  the upgrade, with `provisioning.pipeline_origin_unknown`. `conduit pipelines apply <file> --yes` claims them. This is
  the price of fail-closed and needs a line in the release notes.

Known remaining gaps, stated rather than deferred away:

- A deployed pipeline can no longer disappear on restart, and there is also no API or deploy verb that deletes a
  config-managed pipeline (`orchestrator.immutable_provisioned_by_config`). Removing one takes the file route in
  `docs/operations/pipeline-origin-unknown.md`. A first-class delete is not in these PRs.
- Pipelines already deployed by an older CLI keep their doubled connector ids. A current deploy of them is refused
  (position drop), and nothing migrates the ids. Operators choose between the CLI that deployed them and
  `--allow-position-reset`.
- Downgrade: an older binary ignores the records and deletes deployed pipelines at restart again (Bug A), and does not
  gate file renames (Bug C).
- `--allow-position-reset` crosses the wire as a request field, not as an operator-level server switch like
  `allowLiveRestartApply`. It names one reviewed plan (the hash binds it); the MCP tool never sets it.
- The empty-plan apply that claims an orphan, and an in-place live apply, are the only ways to write the deploy record
  after the pipeline exists; an in-place live apply of a legacy pipeline does not write it (an empty or restart-class
  apply does).
- `allow-position-reset` needs config version 2.3, a new schema version. That is a public config contract change; no ADR
  was written for it (CLAUDE.md asks for a design doc or ADR for config-schema changes). DeVaris to decide whether one is
  required before merge.
- The two PRs conflict with each other (`plan.go`, `service.go`, `llms*.txt`; checked with a trial merge). The resolution
  is mechanical: keep both sides (`planForApply` plus the deploy-origin call in the empty-plan branch; both sets of helpers
  in `service.go`), regenerate `llms*.txt`.

## Automated checks that prevent a repeat

| Check | What it catches | State |
| --- | --- | --- |
| `TestService_Init_KeepsPipelinesWithoutFileOrigin` (`pkg/provisioning`) | `Init` deleting a pipeline with no file-origin proof, or with a stale record. Fails with the guard removed (verified). | in #3606, runs in the `test` job |
| `TestService_Init_DeletesFileProvisionedPipelineWhenFileRemoved`, `TestService_Init_StampsFileOrigin` | The reconciliation feature (remove on file removal) stays, and the stamp is written. | in #3606 |
| `tests/deployrestart` | Real binary: deploy through the API, restart, pipeline exists and the output is exactly the input, no loss and no replay. Fails on a v0.22.0 binary (`CONDUIT_DEPLOYRESTART_BIN`). | in #3606, **not in CI** |
| `TestApplyPlan_RefusesPositionDrop`, `TestApplyPlanLive_RefusesPositionDrop`, `TestHasStoredPosition_Classification` | Both apply paths refuse a plan that drops a position; fail-closed classification. Fail with the gate removed (verified). `// guard: position-reset-refused` marks the gate. | in #3605 |
| `TestRemoteService_RefusesServerWithoutPositionAccounting`, `..._SendsPositionReset` | Older-server refusal, nothing sent to it; the flag on the wire. | in #3605 |
| `TestDeployCommand_Plan_ListsPositionDrop`, `..._Apply_RefusesPositionDropWithoutFlag` | The plan names the drop (text and `--json`, envelope-schema valid); no apply without the flag. | in #3605 |
| `TestService_Init_KeepsDeployedPipeline`, `TestService_Init_StopsPipelineWithoutOriginProof`, `..._FailedStopIsLoud`, `TestApplyPlan_EmptyPlanClaimsOrphan` | Deploy proof keeps and resumes; no proof stops with the code; a failed stop is loud; an empty apply claims. The stop fails with the veto removed (verified). | in #3606 |
| `tests/deployrestart` Kafka tests (`TestKafka_DeployedPipelineResumesAfterRestart`, `TestKafka_OrphanFilePipelineIsKeptButNotResumed`) | Real build, real Kafka 4.0.0: a deployed pipeline resumes and delivers 1..100 with nothing skipped (fails on v0.22.0); an orphan is kept, stopped, claimable and resumes from its position (fails on `55939930c`). `CONDUIT_TEST_KAFKA`, `CONDUIT_DEPLOYRESTART_OLD_BIN`. | in #3606, **not in CI** |
| `TestService_Init_RefusesPositionDrop`, `TestPositionGuard`, `TestParse_AllowPositionReset` | The Init path refuses, stops, hints; the guard table; the 2.3 field and its warning. Fails with the guard removed (verified). | in #3605 |
| `tests/deployposition` Kafka test (`TestKafka_RenamedSourceInPipelinesPath_RefusedAtRestart`) | Real build, real Kafka: rename in a `pipelines.path` file refused at restart, old connector and position kept, then allowed by the flag. Fails on `c8ad31b9`. | in #3605, **not in CI** |
| `tests/deployposition` | Real binaries: renamed source refused, position intact, then allowed with the flag; v0.22.0 server refused (`CONDUIT_DEPLOYPOSITION_OLD_BIN`). The rename test fails on `176c42a3`. | in #3605, **not in CI** |

Open actions (none done by these PRs):

1. Wire `tests/deployrestart` and `tests/deployposition` (with a Kafka service for the Kafka tests) into a workflow with
   the always-report/fail-closed detector
   (path: `pkg/provisioning`, `cmd/conduit/internal/deploy`, `pkg/http/api`), then make them required after a green
   history. Until then they are checks that exist and are run by hand.
2. Add `pkg/provisioning` to the `tools/guardmut` scope so the two new guards are killed by the mutation gate rather
   than checked by hand (`guard: deploy-origin-kept`, `guard: position-reset-refused`).
3. Add "restart" and "next reconciliation" to the design-doc template's failure-mode list for any feature that
   creates persisted entities, and a line to the Tier 1 review checklist: for each new writer of a tag, list every
   reader of the tag.
4. Treat "known gap, left to the operator" in a PR body as a blocker when the gap resets a position (already CLAUDE.md
   policy; the #3605 author session did not apply it).
5. Decide the doubled-id migration and a whole-pipeline delete verb (see the gaps above).
6. Decide (f): the fail-closed behavior for origin-unknown pipelines (stopped once after upgrade, claimed by `apply`).
7. Decide (g): the per-pipeline `allow-position-reset` YAML field and config version 2.3, including whether it needs an ADR.
8. Whenever code decides to delete something, review every caller of the code that decides, not only the entry points
   that call it (C was the gate sitting one level above the planner).

## Release and backport plan (prepared, not executed; no branch or tag was created)

`release/v0.22.x` and `release/v0.20.x` exist. `release/v0.21.x` does not exist: v0.21.0 to v0.21.2 were cut without a
branch, so a patch line needs a new branch from tag `v0.21.2`. Cherry-picks were tried on detached checkouts of the
release refs (nothing committed or pushed). Commits, from the PR branches:

- Fix A and D (#3606): `45f89b4de`, `0bf42883e`, `46e6a834b` (`55939930c` only regenerates `llms*.txt`; skip it).
- Fix B and C (#3605): `176c42a39`, `c8ad31b96`, `5084a3a82`.

| Line | Has #3241? | Result of `cherry-pick -x`, B then A (`176c42a39 c8ad31b96 5084a3a82 45f89b4de 0bf42883e 46e6a834b`) |
| --- | --- | --- |
| `release/v0.22.x` | yes | all clean except `46e6a834b`: conflicts in `plan.go` and `service.go` |
| v0.21.x (new, from `v0.21.2`) | yes | `c8ad31b96` conflicts only in `llms*.txt`; `46e6a834b` conflicts as on v0.22.x |
| `release/v0.20.x` | **no** | `c8ad31b96` (`llms*.txt`), `5084a3a82` (`import.go`) and `46e6a834b` (`plan.go`, `service.go`) conflict |

The `46e6a834b` conflict is the same one the two PRs have with each other on `main` (checked with a trial merge): both
change the stale-hash block of `ApplyPlan`/`ApplyPlanLive` (B moved it into `planForApply`; A adds the deploy-record call
in the empty-plan branch) and both append helpers to `service.go`. Keep both sides. Doing it once on `main` and
backporting the resolved commits avoids resolving it three times. Applying A first instead moves the conflict to
`c8ad31b96`.

Per branch, besides the cherry-picks:

- Regenerate `llms.txt` and `llms-full.txt` (`go run ./cmd/conduit/internal/llmsgen`) instead of picking `55939930c`
  or resolving them by hand. B's proto change is additive; its `make proto-generate` output is in the commit.
- `TestService_Init_DeletesFileProvisionedPipelineWhenFileRemoved` fails on every release branch because the release
  `Delete` does not read each processor a second time (#3370 is not there): change the two processor `Get`
  expectations from `Times(2)` to `Times(1)` (confirmed by review on `release/v0.22.x` and `release/v0.20.x`).
- **`release/v0.20.x` needs #3241 first** (`1620bb15a`, "restore the deleted instance on a failed delete rollback
  (#3137)"; merged 2026-10-20, in v0.21.0 onwards, not in v0.20.x). Without it:
  - the two connector `Get` expectations in the same test also need `Times(1)`;
  - `TestApplyPlan_PositionDrop_AllowedByOption` needs a `Create` expectation, because the rollback of a failed
    delete re-creates the connector from its config **without its position** instead of restoring the instance;
  - that second item is a position loss in its own right: an apply that is allowed to reset a position and then fails
    resets it again in the rollback. So the position gate on v0.20.x is only as good as its rollback, and #3241 should
    be backported to v0.20.x before, or with, these fixes. #3241 is large (26 files, +1357 lines); that cost is a
    reason to decide whether v0.20.x is still supported.
  With those changes the review found the provisioning, deploy, `root/pipelines`, mcp, `pkg/http/api`, `pkg/conduit/dev`
  suites and both real-binary suites green on v0.22.x and v0.20.x for the first four commits. The Init-path commits
  (`5084a3a82`, `46e6a834b`) were only checked for applying, not run on the release lines.

Whether these lines get a patch is DeVaris's call, with the data here: v0.22.x and v0.21.x ship the bug; v0.20.x ships
the bug and is not declared unsupported anywhere I could find. Suggested order: merge #3606 and #3605 to `main`
(second one resolves the conflict above), backport #3241 to `release/v0.20.x` if that line gets a patch, then backport
PRs (Tier 1, label with the original PR) to `release/v0.22.x` (v0.22.1), a new `release/v0.21.x` (v0.21.3) and
`release/v0.20.x` (v0.20.8), then an advisory with the workaround for every other affected version. The release notes
for each patch must say that deployed pipelines come up stopped once after the upgrade (fix D) and how to apply them.
Creating `release/v0.21.x` and every tag needs DeVaris.

## What went well / badly

- Well: the review ran the released binaries, not only the head, and found a separate sev-0 on the path of a small
  PR. The review's table of changed-file behavior is what exposed B2 and B3.
- Badly: a restart is the most ordinary event for a server, and no deploy test restarted one. The design doc
  predates the deletion path it collided with. The first version of #3605 named a position reset as a known gap and
  left it to the operator.
- Unproven: the workaround was checked by reading the code, not by running a pipeline. The Kafka skip and the Postgres
  duplicates are no longer unproven: the reviewer observed both on v0.22.0 (see Impact). The Postgres numbers were not
  reproduced by me; the Kafka loss on the renamed-source path (C) and the orphan path (D) was reproduced by the real-binary
  tests in the PRs.

## Related

- `20261021-data-loss-and-process-failures.md` (the "documented limitation is never a resolution" and "fail closed at
  decision points" rules this follows)
- `docs/design-documents/20260708-cli-pipeline-deploy-apply.md`
- `docs/operations/pipeline-origin-unknown.md`, `docs/operations/position-reset-refused.md` (in #3606 and #3605)
- #3605, #3606
