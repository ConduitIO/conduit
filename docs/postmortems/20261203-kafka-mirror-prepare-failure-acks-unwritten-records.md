# Postmortem: Kafka mirror destination acks records it never wrote (v0.14.0 to v0.18.0)

Blameless. Status: **draft**. Severity: **sev-0** (invariant 1: a record acked upstream before it was durably
handled downstream). `kafka#N` is an issue or PR in `ConduitIO/conduit-connector-kafka`, `sdk#N` one in
`ConduitIO/conduit-connector-sdk`.

## Summary

With `mirror: true`, the Kafka destination's `produceMirror` returned `(i, err)` when preparing record `i` failed.
The SDK acks `batch[:n]` for a returned `n`, so `records[:i]` were acked without being produced. Found 2026-12-03
while building kafka#355. Fix: kafka#356 (return 0), approved, not merged. Issue: kafka#357. Standalone Kafka users
and Conduit users on the releases below are exposed until the patch releases are cut. No production report is known.

**Workaround (corrected, verified by reading code, not yet by running a pipeline).** The first workaround posted
on kafka#357, `sdk.batch.size: 1` alone, did not work and was replaced. Mirror pipelines must have no multi-record
`Write`:

- Classic engine (the default): on the mirror destination set `sdk.batch.size: 0` **and** `sdk.batch.delay: 0`
  (both explicit). Kafka v0.18.0 defaults `sdk.batch.delay` to 100ms (`destination.go:60-61`), and the SDK raises a
  size of 1 or less to 1000 when the delay is above 0 (`conduit-connector-sdk` `destination.go:197-203`, v0.18.1).
- arch-v2 (`--preview.pipeline-arch-v2`): the destination settings do not control it. The funnel writes the whole
  batch the source read in one `Write` (`pkg/lifecycle-poc/funnel/destination.go:387-436`), and buffers up to 3000
  when `batchDelay > 0` (`funnel/destination_batch.go:101-114`). Set the destination settings above **and** the
  paired Kafka source's `sdk.batch.size: 1`.
- Or do not use mirror mode, or pin kafka v0.13.x (no mirror mode).

Defaults: v0.14.x to v0.17.x do not enable destination batching by default (the SDK default is 0), v0.18.0 does
(1000 records, 100ms), so v0.18.0 is exposed on defaults.

## Timeline

Dates are the commit or tag times in Pacific time, from `git log`. Items not yet done are marked.

| When | Event |
| --- | --- |
| 2026-10-16 21:54 | kafka#330 merges (`3083bfa`), adding `produceMirror` with `return i` on a prepare failure. **Introduced.** |
| 2026-10-17 03:50 | kafka v0.14.0 tagged, the first release with mirror mode. **Shipped.** Window opens. |
| 2026-10-18, 10-20, 10-21, 10-24, 10-28 | kafka v0.14.1, v0.14.2, v0.15.0, v0.16.0, v0.17.0 carry the same code |
| 2026-11-29 10:26 | kafka v0.18.0 tagged; makes batching the default, so mirror pipelines on defaults write batches |
| 2026-12-03 17:57 | kafka#355 opened; reading `produceMirror` there shows the bug. **Found.** |
| 2026-12-03 18:18 | kafka#356 (fix) and kafka#357 (issue) opened |
| 2026-12-03 | kafka#356 approved at `9335f18`; postmortem (this PR) and sdk#445 (the new check) opened; workaround on kafka#357 corrected |
| not yet | kafka#356 merged |
| not yet | kafka v0.18.1, v0.17.1, v0.16.1 tagged (DeVaris's approval) |
| not yet | Conduit v0.22.1 and v0.21.3 tagged; `main` bumped |
| not yet | Advisory published (after the workaround is verified against a running pipeline) |

Conduit releases that bundle an affected connector (from each tag's `go.mod`), with their dates in the repo's tags:
v0.21.0, v0.21.1, v0.21.2 (kafka v0.16.0), v0.22.0 (kafka v0.17.0), and nightlies from `v0.21.0-nightly.20261020`
(v0.14.1) on, except `20261014` to `20261017` (v0.13.0). `main` and the v0.23.0 nightlies from 20261201 bundle
v0.18.0. v0.20.x (kafka v0.12.x) is not affected. Exposure window in the connector: 47 days at the time of
discovery.

## Impact

- **Connector:** `mirror=true` destination, v0.14.0 through v0.18.0, a `Write` of more than one record, and a
  prepare failure on any record after the first. Prepare fails on missing or invalid mirror metadata, lossy headers
  without `allowLossyHeaders`, an unresolvable topic template, partition out of range or count mismatch, and a
  failed metadata lookup. `mirror=false` is not affected: its batch path produces the records before the failing
  one and counts them from delivery results.
- **Conduit:** the releases above. The v0.20.x line is not affected.
- **Data:** up to the `Write` batch size minus one records are lost silently per occurrence, and the pipeline
  reports an error only for the record that failed to prepare. The batch size is `sdk.batch.size` on the classic
  engine; on arch-v2 it is the source's read batch or the engine's cap of 3000, not only `sdk.batch.size`.
- **Related, not this bug:** the non-mirror path with the opt-in `acks: none` can also ack before the broker has the
  record (the producer does not wait). It is opt-in and documented as unsafe in kafka#358, but it is the same
  invariant and belongs in the advisory.

## Cause and how it shipped

kafka#330 (first in v0.14.0) added `produceMirror` by copying the non-mirror batch loop's convention, "return the
index of the failing record". In the non-mirror loop that is correct: records before the failing one were already
handed to the client and their results are checked first. `produceMirror` instead prepares all records before
producing any, so at a prepare failure nothing has been produced and the index is wrong. The invariant comment on
the non-mirror loop ("n means records[:n] are durably written") was not carried over, and no test failed a prepare
mid-batch in mirror mode: the existing partial-failure test injects a broker failure, and the acceptance suite does
not fail the Nth record. The count semantics are defined by the SDK (`Write` returns "the number of records written
from r"; it acks `batch[:n]`, `destination.go:535`), and the SDK only range-checks `n`, so a connector that returns
a wrong `n` is trusted.

## What went well / badly

Found by reading `produceMirror` during a rewrite (kafka#355), not by a gate. Seven connector releases carried it,
and v0.18.0 widened the exposure by turning batching on by default. The first workaround we posted was wrong,
because it was written from the connector's `sdk.batch.size` alone without tracing the SDK and engine paths; a
workaround is a claim about behavior and needs the same code citations as a fix.

## Actions

| Action | Owner | Status |
| --- | --- | --- |
| Return 0 on prepare failure, regression test (fails without the fix, verified at the pre-fix code) | kafka#356 | approved, not merged |
| Document `acks: none` as unsafe | kafka#358 | open |
| SDK acceptance case DST-12 `write_count_contract` (poison record at position N; no ack past the last stored record), reference mutant `dest_acks_unwritten_on_reject` | sdk#445 | open |
| Kafka driver implements `GeneratePoisonRecord` so DST-12 runs for the connector | DeVaris/Claude, after sdk#445 releases | not started |
| Kafka count-contract oracle test over every `Produce` return site, both modes | kafka, follow-up issue to file after #356 merges | not started |
| Adopt `tools/guardmut` in the kafka repo and mark the guard (`// guard:` is in #356) | kafka follow-up | not started |
| Patch releases and Conduit bumps (below) | DeVaris approves each tag | not started |
| Verify each workaround combination against a running pipeline, then publish the advisory | DeVaris/Claude (needs Docker or CI) | not started |

## Automated checks that prevent a repeat

1. **SDK acceptance case DST-12 `write_count_contract` (sdk#445).** The compatibility contract gains a case that
   fails the first, a middle and the last record of a batch with a driver-supplied poison record and asserts the
   poison record is not acked and every acked record is stored. It fails any connector whose `n` over-reports.
   A driver without `AcceptancePoisonRecordGenerator` is reported as skipped with the reason that the write-count
   contract is unverified, so "supported" cannot be claimed on the strength of a skip. The reference mutant makes
   the SDK's own tests fail if the case ever stops catching this class.
2. **Per-connector oracle test in kafka.** A test double records which records reached the client and were
   confirmed; a table drives every error-return site of `Produce` in both modes (prepare failure at 0, N/2, N-1;
   broker failure at each position; timeout; context cancel) and asserts `returned n <= confirmed prefix`.
3. **Guard mutation:** `// guard: mirror-prepare-failure-acks-nothing tests=...` is in kafka#356; adopting
   `tools/guardmut` in the kafka repo makes removing it fail CI.
4. **Connector design-doc catalogue:** a destination's failure-mode list must include failure before the first
   produce, partway, and after the last.

Process-maturity table: none of these is live today; move rows when they land.

## Release and backport plan (prepared, not executed; nothing is tagged)

Each patch carries only the one-line fix and its test; the cherry-pick of kafka#356 was applied locally to
v0.14.2, v0.15.0, v0.16.0 and v0.17.0 with no conflicts and the regression test passes on each.
It deliberately does not pull v0.18.0 into older lines: v0.18.0 turns batching on by default.

| Repo | Branch | Base | Change | Version |
| --- | --- | --- | --- | --- |
| kafka | `main` | v0.18.0 plus kafka#353 | merge kafka#356, then `chore(release): v0.18.1` (the v0.18.0 release PR, kafka#352, changed only `connector.yaml`) | **v0.18.1** |
| kafka | `release/v0.17.x` (new) | tag v0.17.0 | `git cherry-pick -x` the kafka#356 commit, release PR | **v0.17.1** |
| kafka | `release/v0.16.x` (new) | tag v0.16.0 | same | **v0.16.1** |
| Conduit | `main` | | bump `conduit-connector-kafka` to v0.18.1; `make check` (llms-full.txt embeds connector versions; tidy the downgrade module) | next v0.23.0 nightly, in v0.23.0 |
| Conduit | `release/v0.22.x` | existing | pin-bump PR: kafka v0.17.0 to **v0.17.1**; `cherry-pick -x` of the `main` bump is not possible (different version), so the PR says so; Tier 1, label `backport: #<main bump PR>`, hand-written release notes | **v0.22.1** |
| Conduit | `release/v0.21.x` (new, from tag v0.21.2) | tag v0.21.2 | pin-bump PR: kafka v0.16.0 to **v0.16.1**; same rules | **v0.21.3** |

Decisions recorded here, not deferred: v0.21.x gets this patch (it bundles an affected connector and nothing
declares it unsupported), and the older kafka lines get the fix-only patch, not v0.18.1. The one thing that needs
DeVaris: creating `release/v0.21.x` and `release/v0.17.x`/`release/v0.16.x` in their repos, and every tag. If he
rules v0.21 unsupported, replace the v0.21.3 row with an advisory line telling v0.21.x users to move to v0.22.1.

Order: kafka#356 merge, then v0.18.1/v0.17.1/v0.16.1 tags, then the three Conduit PRs, then Conduit v0.22.1 and
v0.21.3, then the advisory. Release notes and the advisory state the verified workaround and the `acks: none` note.

## Related

- `20261021-data-loss-and-process-failures.md`
