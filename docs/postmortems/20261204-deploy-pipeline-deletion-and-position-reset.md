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
- **Can it lose data, not only duplicate it?** Yes. Deleting the pipeline deletes the position. Re-deploying creates
  the source with no position. A source that, with no position, starts at the end skips every record produced
  between the deletion and its first read. The repository says this in `connector.Service.Restore`: "a Kafka source
  without one starts at the end" (`pkg/connector/service.go`, the Restore comment). A source that starts at the
  beginning re-reads instead (duplicates; at-least-once holds). I verified the deletion and the missing position; I did
  not run a Kafka or Postgres source through it, so the skip is established from that comment and the connector
  semantics, not from an observed gap.
- **Bug B.** `deploy --apply --yes` on an **unchanged** file deleted and recreated every connector under
  `<pipeline>:<pipeline>:<id>` (reproduced on v0.17.0, v0.20.x, v0.21.x, v0.22.0 and `main`): stored position `NQ==`
  became `null`, the connector ids changed permanently (including `conduit.source.connector.id` in records), and
  for a Postgres source the new id owns a new replication slot (a re-snapshot or re-read risk, not tested). A rename
  of a source connector did the same with only a generic `delete connector` line in the plan.
- **Affected versions.** v0.17.0 through v0.22.0 inclusive, including every v0.20.x and v0.21.x patch. Checked in the
  code of v0.17.0, v0.18.0, v0.19.0, v0.20.0, v0.20.7, v0.21.0, v0.21.2, v0.22.0, `release/v0.20.x` and
  `release/v0.22.x`: `transactionalImport` imports with `ProvisionTypeConfig` and `deleteOldPipelines` deletes on
  that tag in all of them. v0.16.x has no deploy. Fixed versions: none yet.
- **Not affected.** Pipelines created from files in `pipelines.path`, and pipelines created through the HTTP/gRPC
  pipeline API (tagged `ProvisionTypeAPI`).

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

## Detection

Neither bug had a test, an alert or a user report. A is a missing-restart blind spot of the test suite. Both were found
by the fresh-context review that CLAUDE.md requires for Tier 1, which read the existing behavior on the touched path
(`Init`, `deleteOldPipelines`) and not only the diff, and ran the released binaries. The author session of #3605 had
run the apply path against a live server and verified positions across an apply, but not across a restart, and
had listed the older-server case as a known gap instead of a blocker.

## Fixes

| Bug | Change | Where |
| --- | --- | --- |
| A | `Init` deletes a pipeline only on proof it created it from a file: a store record `provisioning:file-origin:<id>`, written after the file import commits and bound to the pipeline's `CreatedAt`. No proof (deployed, created by an older version, unreadable record) keeps the pipeline and logs a warning with code `provisioning.pipeline_origin_unknown`. The pipeline's stored format and `ProvisionType` values do not change. | #3606 (`45f89b4de`, `0bf42883e`, regenerated `llms*.txt` in `55939930`) |
| B1 | `pipelineDocument` removes the prefixes `Enrich` added; the planner compares with `cmpopts.EquateEmpty()`. | #3605 `176c42a3` |
| B2 | `Plan` marks every delete of a source connector that has a stored position (`Change.DropsPosition`, code `provisioning.connector.delete_drops_position`; an unreadable or unknown position is marked). `ApplyPlan` and `ApplyPlanLive` refuse such a plan with `provisioning.position_reset_refused` unless `WithPositionReset` is passed; the CLI flag is `--allow-position-reset` on `deploy` and `apply`. The plan (text and `--json`: `changes[].dropsPosition`, `summary.dropsPosition`) names the drop. The MCP `apply` tool cannot set the flag. | #3605 `c8ad31b9` |
| B3 | The CLI detects an older server from `Diff.position_accounting` (proto field 4) in the `PlanPipeline` response, which only servers with B2 set, and refuses plan and apply with `provisioning.server_too_old` before sending `ApplyPipeline`. Not a version-string compare: nightlies and development builds break those. `GetInfo`'s version is used only in the message. | #3605 `c8ad31b9` |

Known remaining gaps, stated rather than deferred away:

- A deployed pipeline can no longer disappear on restart, and there is also no API or deploy verb that deletes a
  config-managed pipeline (`orchestrator.immutable_provisioned_by_config`). Removing one takes the file route in
  `docs/operations/pipeline-origin-unknown.md`. A first-class delete is not in these PRs.
- Pipelines already deployed by an older CLI keep their doubled connector ids. A current deploy of them is refused
  (position drop), and nothing migrates the ids. Operators choose between the CLI that deployed them and
  `--allow-position-reset`. Needs a decision from DeVaris whether an id migration is built.
- Pipelines that Init created from files in older versions have no origin record until the first start of a fixed
  version. If their file is removed in that same restart they are kept, with the warning, not deleted.
- Downgrade: an older binary ignores the record and deletes deployed pipelines at restart again (Bug A).
- `--allow-position-reset` crosses the wire as a request field (`ApplyPipelineRequest.allow_position_reset`), not as
  an operator-level server switch like `allowLiveRestartApply`. It names one reviewed plan (the hash binds it); the
  MCP tool never sets it. DeVaris to confirm or ask for the operator-level version.

## Automated checks that prevent a repeat

| Check | What it catches | State |
| --- | --- | --- |
| `TestService_Init_KeepsPipelinesWithoutFileOrigin` (`pkg/provisioning`) | `Init` deleting a pipeline with no file-origin proof, or with a stale record. Fails with the guard removed (verified). | in #3606, runs in the `test` job |
| `TestService_Init_DeletesFileProvisionedPipelineWhenFileRemoved`, `TestService_Init_StampsFileOrigin` | The reconciliation feature (remove on file removal) stays, and the stamp is written. | in #3606 |
| `tests/deployrestart` | Real binary: deploy through the API, restart, pipeline exists and the output is exactly the input, no loss and no replay. Fails on a v0.22.0 binary (`CONDUIT_DEPLOYRESTART_BIN`). | in #3606, **not in CI** |
| `TestApplyPlan_RefusesPositionDrop`, `TestApplyPlanLive_RefusesPositionDrop`, `TestHasStoredPosition_Classification` | Both apply paths refuse a plan that drops a position; fail-closed classification. Fail with the gate removed (verified). `// guard: position-reset-refused` marks the gate. | in #3605 |
| `TestRemoteService_RefusesServerWithoutPositionAccounting`, `..._SendsPositionReset` | Older-server refusal, nothing sent to it; the flag on the wire. | in #3605 |
| `TestDeployCommand_Plan_ListsPositionDrop`, `..._Apply_RefusesPositionDropWithoutFlag` | The plan names the drop (text and `--json`, envelope-schema valid); no apply without the flag. | in #3605 |
| `tests/deployposition` | Real binaries: renamed source refused, position intact, then allowed with the flag; v0.22.0 server refused (`CONDUIT_DEPLOYPOSITION_OLD_BIN`). The rename test fails on `176c42a3`. | in #3605, **not in CI** |

Open actions (none done by these PRs):

1. Wire `tests/deployrestart` and `tests/deployposition` into a workflow with the always-report/fail-closed detector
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

## Release and backport plan (prepared, not executed; no branch or tag was created)

`release/v0.22.x` and `release/v0.20.x` exist. `release/v0.21.x` does not exist: v0.21.0 to v0.21.2 were cut without a
branch, so a patch line needs a new branch from tag `v0.21.2`. Each cherry-pick below was tried locally on a detached
checkout of the release ref (not committed or pushed).

| Fix | Commits (from the PR branches) | `release/v0.22.x` | `release/v0.20.x` | v0.21.x (new, from `v0.21.2`) |
| --- | --- | --- | --- | --- |
| A | `45f89b4de`, `0bf42883e` | clean | clean | clean |
| B | `176c42a39`, then `c8ad31b96` | clean; `c8ad31b96` conflicts only in `llms.txt` and `llms-full.txt` | same | same |

Per branch the cherry-pick needs, besides `git cherry-pick -x`:

- A: `TestService_Init_DeletesFileProvisionedPipelineWhenFileRemoved` fails on every release branch because the
  release `Delete` does not read each processor a second time (#3370 is not there); change the two processor `Get`
  expectations from `Times(2)` to `Times(1)`. Regenerate `llms.txt` and `llms-full.txt` (`go run
  ./cmd/conduit/internal/llmsgen`) instead of picking `55939930c`, which conflicts.
- B: regenerate `llms*.txt` the same way. The proto change is additive, and `make proto-generate` output is in the
  commit.

Whether these lines get a patch is DeVaris's call, with the data here: v0.22.x and v0.21.x ship the bug; v0.20.x ships
the bug and is not declared unsupported anywhere I could find. Suggested order: merge #3606 and #3605 to `main`, then
backport PRs (Tier 1, label with the original PR) to `release/v0.22.x` (v0.22.1), a new `release/v0.21.x` (v0.21.3),
and `release/v0.20.x` (v0.20.8), then an advisory with the workaround above for every other affected version.
Creating `release/v0.21.x` and every tag needs DeVaris.

## What went well / badly

- Well: the review ran the released binaries, not only the head, and found a separate sev-0 on the path of a small
  PR. The review's table of changed-file behavior is what exposed B2 and B3.
- Badly: a restart is the most ordinary event for a server, and no deploy test restarted one. The design doc
  predates the deletion path it collided with. The first version of #3605 named a position reset as a known gap and
  left it to the operator.
- Unproven: the Kafka skip described under Impact, the Postgres re-snapshot risk, and the workaround were not run
  against real Kafka or Postgres sources.

## Related

- `20261021-data-loss-and-process-failures.md` (the "documented limitation is never a resolution" and "fail closed at
  decision points" rules this follows)
- `docs/design-documents/20260708-cli-pipeline-deploy-apply.md`
- `docs/operations/pipeline-origin-unknown.md`, `docs/operations/position-reset-refused.md` (in #3606 and #3605)
- #3605, #3606
