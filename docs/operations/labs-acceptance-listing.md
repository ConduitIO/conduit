# Labs acceptance listing is red, stale or lost a connector

The nightly `labs-acceptance-publish` workflow regenerates [the listing](../catalog/labs-acceptance.md) from the
runs of [ConduitIO/labs-acceptance](https://github.com/ConduitIO/labs-acceptance). Design:
[labs acceptance matrix](../design-documents/20261203-labs-acceptance-matrix.md).

## Symptom: the publish workflow is red

Diagnosis: open the failed step. `gaps` failing means `catalog/integrity-gaps.yaml` is malformed. `check` failing means
the generated JSON and page disagree or a listed row breaks a rule. `ratchet` failing twice means a listed count fell
without a de-listing record, which the job itself writes, so it is a bug.

Remediation: fix the register or the tool in a normal PR. Do not edit `docs/catalog/labs-acceptance.*` by hand: tests in
the required `test` job fail on a hand edit (`TestCommittedListingIsConsistent` on an inconsistent file,
`TestListingRatchetAgainstBase` on a PR that unlists a connector unless it was opened by `github-actions[bot]` with the
label `delist-bot`).

The nightly reads no stored state. It rebuilds the observations from the last runs of each entry as the Actions API
returns them, each bound to its own entry workflow, so unmerged bot pull requests neither stall the count of three
nights nor delay an integrity de-listing, and nothing a writer can push (a branch, an artifact) can list a connector.
The previous listing it continues from is the file on `main`.

A de-listing pull request must come from `github-actions[bot]` on the branch `bot/labs-acceptance`, carry `delist-bot`
and change only `docs/catalog/labs-acceptance.json` and `.md`; the `test` job fails it otherwise.

## Symptom: a row says "run not bound" or "no run was fetched"

Diagnosis: the entry's own workflow has no completed scheduled or manual run on `main` of labs-acceptance, or its run
is not one the consumer accepts (a pull request run, another entry's workflow, a manifest pin that moved, a manual run
whose commit is not on `main`). The Blockers column names which.

Remediation: run the entry's workflow on `main` (`gh workflow run entry-<name>.yml -R ConduitIO/labs-acceptance`), then
re-run the publish workflow. A connector with a stale result keeps its previous standing and is flagged after 72 hours;
a lasting outage is not a de-listing reason.

## Symptom: a connector disappeared from the list

Diagnosis: the page's De-listed section says why. `data-integrity-open` means a row of `catalog/integrity-gaps.yaml`
is open for it. `three-consecutive-non-pass` means three bound runs in a row were not `pass`.
`manifest-pin-moved` means the manifest pin changed and no scheduled run at the new pin has passed yet.

Remediation: for a gap, fix the connector and close the row with the fix's pull request and the regression test that
would have caught it; never delete the row or change its class (`labscatalog gaps -base` and the `test` job refuse).
For a regression, fix the connector or its test; the next passing scheduled run lists it again.
