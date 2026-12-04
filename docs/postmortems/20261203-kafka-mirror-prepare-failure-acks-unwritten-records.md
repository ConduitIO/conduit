# Postmortem: Kafka mirror destination acks records it never wrote (v0.14.0 to v0.18.0)

Blameless. Status: **draft**. Severity: **sev-0** (invariant 1, a record acked upstream before it was durably
handled downstream). `kafka#N` is an issue or PR in `ConduitIO/conduit-connector-kafka`.

## Summary

With `mirror: true`, the Kafka destination's `produceMirror` returned `(i, err)` when preparing record `i` failed.
The SDK acks `batch[:n]` for a returned `n`, so `records[:i]` were acked without being produced. Found 2026-12-03
while building kafka#355. Fix: kafka#356 (return 0). Issue: kafka#357. No production report is known.

## Impact

- **Connector:** `mirror=true` destination, v0.14.0, v0.14.1, v0.14.2, v0.15.0, v0.16.0, v0.17.0, v0.18.0, with a
  batch of more than one record and a prepare failure on any record after the first. Prepare fails on missing or
  invalid mirror metadata, lossy headers without `allowLossyHeaders`, an unresolvable topic template, partition out
  of range or count mismatch, and a failed metadata lookup. `mirror=false` is not affected: its batch path produces
  the records before the failing one and counts them from delivery results.
- **Conduit** (from each tag's `go.mod`): v0.21.0, v0.21.1, v0.21.2 bundle kafka v0.16.0; v0.22.0 bundles v0.17.0;
  `main` and the `v0.23.0` nightlies from 20261201 bundle v0.18.0. Nightlies from `v0.21.0-nightly.20261020`
  (v0.14.1) on are affected except `v0.21.0-nightly.20261014` to `20261017` (v0.13.0, no mirror mode).
  The v0.20.x line (kafka v0.12.x) is **not** affected. `release/v0.22.x` pins v0.17.0.
- **Data:** up to batch size minus one records per occurrence are lost silently; the pipeline reports an error only
  for the record that failed to prepare.

## Cause and how it shipped

kafka#330 (first in v0.14.0) added `produceMirror` by copying the non-mirror batch loop's convention, "return the
index of the failing record". In the non-mirror loop that is correct: records before the failing one were already
handed to the client and their results are checked first. `produceMirror` instead prepares all records before
producing any, so at a prepare failure nothing has been produced and the index is wrong. The invariant comment on
the non-mirror loop ("n means records[:n] are durably written") was not carried over, and no test failed a prepare
mid-batch in mirror mode: the existing partial-failure test injects a broker failure, and the acceptance suite does
not fail the Nth record. The count semantics are defined by the SDK (`Write` returns "the number of records written
from r"; the SDK acks `batch[:n]`), and a connector that returns a wrong `n` is trusted, except for range checks.

## What went well / badly

Found by a reviewer-driven rewrite of the function (#355), not by a gate. Seven releases carried it.

## Actions

| Action | Owner | Status |
| --- | --- | --- |
| Return 0 on prepare failure, regression test (fails without the fix) | kafka#356 | open |
| Patch release v0.18.1 and Conduit bump (below) | DeVaris to approve tag | not started |
| Advisory for v0.14.0 to v0.18.0 mirror users | DeVaris | not started |
| Automated checks (below) | | not started |

## Automated checks that prevent a repeat

1. **Count-contract oracle test in the kafka repo** (per-connector, blocking in `test`). Wrap the producer so a
   test double records which records were handed to the client and confirmed. A table drives every error-return
   site of `Produce` in both modes (prepare failure at position 0, N/2, N-1; broker failure at each position;
   timeout; context cancel) and asserts `returned n <= confirmed prefix`. A new return site without a case fails
   review by construction: the test enumerates the sites via the `// guard:` markers.
2. **SDK acceptance case** (`conduit-connector-sdk`, the compatibility contract): `AcceptanceTestDestinationWriteCountContract`.
   The connector supplies a `PoisonRecord` factory (a record its destination rejects). The case writes
   `[ok, ok, poison, ok]`, records the `(n, err)` and the acks/nacks, then reads the destination back and asserts
   exactly `records[:n]` exist and exactly `records[:n]` were acked. Fails any connector whose `n` over-reports.
   Connectors without a factory are marked "count contract unverified" in the acceptance report, so "supported"
   cannot be claimed (CLAUDE.md: never mark a connector supported without acceptance tests).
3. **Guard mutation:** mark the return with `// guard: mirror-prepare-failure-acks-nothing tests=...` (done in
   kafka#356) and adopt `tools/guardmut` in the kafka repo so removing it fails CI.
4. **Connector design-doc catalogue:** the failure-mode list for a destination must include "failure before the
   first produce, partway, and after the last".

Process-maturity table: none of these are live today; add rows when they land.

## Release and backport plan (prepared, not executed)

1. Merge kafka#356 on green (Tier 1: DeVaris sign-off and verdict at head SHA required first).
2. Kafka `v0.18.1`: PR `chore(release): v0.18.1` bumping `connector.yaml` (the v0.18.0 release PR, kafka#352,
   touched only that file). **Tag only with DeVaris's approval.**
3. Conduit `main`: bump `conduit-connector-kafka` to v0.18.1, then `make check` (llms-full.txt embeds connector
   versions; run the `go.mod` downgrade-module tidy).
4. Conduit `release/v0.22.x`: `git cherry-pick -x` the bump (pin v0.17.0 to v0.18.1 after confirming v0.18.0's
   other changes are acceptable on that line; otherwise cut kafka `v0.17.1` from the v0.17.0 tag with the
   one-line fix). Tier 1, label `backport: #<bump PR>`, then a Conduit v0.22.x patch release with hand-written notes.
5. v0.21.x (kafka v0.16.0): decide whether v0.21 still gets patches; if so, kafka `v0.16.1` and the same cherry-pick.
6. Release notes and advisory state the workaround (`sdk.batch.size: 1` on mirror destinations).

## Related

- `20261021-data-loss-and-process-failures.md`
