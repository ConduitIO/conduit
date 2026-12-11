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
`TestListingRatchetAgainstBase` on a PR that unlists a connector unless it was opened by `conduit-catalog-bot[bot]`
with the label `delist-bot`).

The nightly reads no stored state. It rebuilds the observations from the last runs of each entry as the Actions API
returns them, each bound to its own entry workflow, so unmerged bot pull requests neither stall the count of three
nights nor delay an integrity de-listing, and nothing a writer can push (a branch, an artifact) can list a connector.
The previous listing it continues from is the file on `main`.

Only the bot changes `docs/catalog/labs-acceptance.json`: a pull request that edits it must come from
`conduit-catalog-bot[bot]` (the GitHub App) on the branch `bot/labs-acceptance` and change only the two generated
files, or the `test` job fails it. One that lowers the listed count must also carry `delist-bot`. Every night a
connector is listed only if a bound pass at its current pin is in the window; the previous file is used only to notice
a de-listing, never as evidence.

Only scheduled runs count toward "three consecutive non-pass": the window is the last four scheduled runs of each entry
plus the latest manual one, and a manual run (anyone who can dispatch the workflow can start one) can show a pass but
can neither add a failing night nor push one out of the count.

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

## Symptom: the publish workflow fails at its first step "Require the App credentials"

Diagnosis: the repository secret `CATALOG_APP_ID` or `CATALOG_APP_PRIVATE_KEY` is missing or empty. The workflow pushes
and opens its pull request as the GitHub App `conduit-catalog-bot` (contents and pull-requests write, installed on this
repository only) and never falls back to `GITHUB_TOKEN`, which has no write scope in that job. The repository setting that
lets Actions create pull requests stays off.

Remediation: add both secrets from the App's settings (app id; a generated private key), then re-run the workflow. If
the later step "Mint the App token" fails, the App is not installed on this repository or the key was revoked.
