# Connector tiers and the path from labs to the registry

## Summary

**Status: Proposed (2026-12-18).** DeVaris approved the direction on 2026-12-18, and on 2026-12-18 decided the four
open questions from the first review ("yes to all four"):

1. the community support promise (section 8);
2. `tier` as an input to the install policy, which reverses the 2026-10-08 constraint (_Trust model change_);
3. evidence for the ConduitIO entries from labs-acceptance, extended to the ConduitIO org (section 6);
4. the govulncheck rule: reachable findings only, against a justified per-connector baseline (B3).

The registry lists two tiers of connector, and both are signed:

- **Certified:** maintained by ConduitIO and inside our release gates.
- **Community:** published by its own maintainers through `connector-publish-action`, admitted by an automated entry
  bar.

The bar is checked on every release and again on a schedule. A connector that falls below it is flagged, then delisted
after a grace period. A connector with an open data-loss or exposure finding is not given a grace period.

This design builds on three things that already exist and does not replace them:

- the `tier` and `license` index fields ([20261008-registry-license-and-tier.md](20261008-registry-license-and-tier.md));
- the labs acceptance matrix and its integrity gate
  ([20261203-labs-acceptance-matrix.md](20261203-labs-acceptance-matrix.md), runner in `ConduitIO/labs-acceptance`);
- the connector release gate (`.github/workflows/connector-release-gate.yml`, #3268).

What is new:

- the two-tier definitions, and the deprecation of `verified` and `adapter`;
- the community entry bar: the five checks DeVaris asked for (B1 to B5), plus the existing 2026-10-08 bar (B6);
- two additive index fields, `owner` and `standing`;
- demotion and delisting, built on the existing yank so older clients enforce it;
- tier display, and an operator policy to restrict installs by tier;
- registration as part of the gate: a registry workflow finds new labs releases, checks them against the bar and
  opens the registry PR itself, so no labs repository holds a registry credential;
- discovery: a CLI and MCP search over the signed index, install suggestions, and a site and `llms.txt` generated
  from the index;
- the wiring of the gate into publishing, and the onboarding waves for the 32 labs connectors not yet listed;
- the site changes.

Risk tier: Tier 1. It changes the signed registry format, and it makes `tier` an input to an install decision under
an operator policy, which the 2026-10-08 design ruled out. That reversal is stated and argued in _Trust model change_.

## Problem

- **Promotion is not defined.** The registry has 20 entries and labs has 39 connectors with releases. 32 of those are
  not in the registry, and nothing written says how a labs connector gets in, what keeps it in, or what happens when
  it falls behind.
- **The current admission bar is checked by hand, once.** The 2026-10-08 community admission bar is a reviewer
  checklist run when an entry is added. Nothing checks it again on later releases, or when a new advisory appears.
- **This week's sweep found three problems in released labs connectors that no gate caught:**
  - binaries that report `(devel)` as their version: box, dropbox and influxdb had no `-X` stamp
    (`conduitio-labs/conduit-connector-box#27`, `dropbox#29`, `influxdb#25`);
  - a vulnerable `conduit-commons`: v0.6.0 in most labs connectors, inside all four ranges of the 2026-10-20
    advisories;
  - SDKs from v0.3.0 to v0.14.1, against a current v0.18.2.
- **Four registered labs entries have no passing evidence.** materialize, neo4j, pulsar and sqs are in the registry as
  `community`, but the labs acceptance listing generated 2026-12-09 marks each of them `skipped` (acceptance tests
  skipped without a waiver). The entries predate the listing.
- **Users cannot see the difference.** The CLI shows no tier at all: no code outside `pkg/registry/index` reads
  `Tier`. 11 of the 20 entries carry no tier value.
- **The registry shows two classifications this design drops.** The schema enum has four values (`certified`,
  `verified`, `adapter`, `community`). DeVaris decided on two.

## Constraints

- **Signed content, N+1 readable.** Older clients verify the signature over the bytes they receive, then unmarshal into
  their own structs and ignore unknown keys (failure mode 1 of the 2026-10-08 design, checked against v0.18.0 to
  v0.20.0). Anything new is additive and optional under `schemaVersion` 1. A bumped `schemaVersion` would make every
  older client refuse the whole index (`registry.schema_too_new`), so it is ruled out.
- **Enforcement must reach older clients.** An older client ignores any field it does not know. A delisting that only
  a new field expresses would leave older clients installing the connector. So every refusal this design needs
  must also be expressed through something older clients already enforce: `yanked` or `publisher.revoked`.
- **The October rules apply.** An open data-loss or exposure finding is never handled by documentation or a grace
  period. The affected versions are yanked (install refuses them) at once.
- **Checks on third-party code run without secrets.** Community code is untrusted. Any check that builds or runs it
  happens in the labs-acceptance isolation model: an empty repository, no secrets, no write tokens.
- **The publisher's own workflow cannot be the only check.** A community repository can edit its `publish.yml`. Its
  gate is an early signal; the authoritative check runs on the registry side.
- **No speculative tiers.** Two tiers, as decided. The other two enum values stay readable but are not assigned.
- **The core freeze holds until January** unless DeVaris makes an exception. This PR is a design only.

## Decision

### 1. Two tiers

| | Certified | Community |
| --- | --- | --- |
| Who maintains it | ConduitIO; the repository is in the `ConduitIO` org | Its named `owner` (section 3); usually a `conduitio-labs` repository |
| Signed | Keyless cosign from the repository's own `publish.yml`, plus SLSA provenance | Same |
| Acceptance | The full SDK acceptance suite v2 in the repository's CI, against the real system, passing and not skipped. Plus the certification bar in [the catalog inventory](../catalog-inventory.md): integration tests, a kill -9 chaos test, a committed benchi run, docs | The community entry bar (section 2). Evidence comes from labs-acceptance, not from the publisher |
| Review | Tier 1 review (human sign-off) on every data-path change | None by ConduitIO on its code. The bar is automated |
| Release gates | The connector release gate (blocked PRs), the entry bar, and the repository's own required checks (guardmut, chaos where present) | The entry bar |
| Support | ConduitIO fixes data-loss bugs as sev-0 | Best effort, no SLA; advisories triaged within 14 days; data loss or exposure yanked at once (section 8, decided) |

Mapping to the existing enum:

- `certified` keeps its meaning.
- `community` is redefined: it means "passes the community entry bar", not "published as-is".
- `verified` and `adapter` are deprecated:
  - Index-CI refuses to assign either value to a name from the day this lands. No entry uses `verified` today, and
    `adapter` has never been assigned.
  - Clients keep parsing both, because `Tier` is a plain string type, so there is no compatibility cost.
  - The values leave the JSON Schema enum no earlier than two Conduit minor releases after this design is implemented,
    following the announce, warn, remove policy.

Acceptance v2 evidence for a community connector is not a tier. It is recorded in the existing `conformance` block
(`suite: v2`).

Initial assignment of the 13 ConduitIO entries:

- An entry gets `certified` only when its row in the
  [certification gaps doc](../catalog/v0.21-certification-gaps.md) is complete.
- Until then it is `community` with `owner: ConduitIO`. It must still pass the community bar like any other.

This design does not decide any individual certification. The certification lanes do that.

### 2. The community entry bar

A version is admitted, and a name stays listed, when every check passes for the version and for the commit it was
built from.

| # | Check | How it is verified | Where it runs |
| --- | --- | --- | --- |
| B1 | Version stamp | Download the signed linux/amd64 artifact, run its `specification` call through the plugin protocol in the sandbox, and require the reported version to equal the tag. A `(devel)` or mismatched version fails. | labs-acceptance (sandbox, no secrets, no network beyond the artifact fetch) |
| B2 | Acceptance suite | **v1 for entry until 2027-06-30, then v2.** v1 is the SDK's `AcceptanceTest` as run by labs-acceptance: ran, not skipped, real system, repeatable, no open integrity gap (the matrix's own definition of `pass`). From 2027-07-01 a new version needs `AcceptanceTestV2` at suite revision 2.0.1 or later, with the case-set hash recorded in `conformance`. B4 already requires SDK v0.16.0 (the first SDK with v2) from day one; the date gives connectors two quarters to port their acceptance tests from `AcceptanceTest` to `AcceptanceTestV2`. | labs-acceptance |
| B3 | No reachable advisory | (a) `govulncheck -format json ./...` at the tag reports no called (reachable) vulnerability outside the connector's justified baseline (see below). (b) Because the ConduitIO advisories are repository advisories, which neither `vuln.go.dev` (no `conduitio` module in its index on 2026-12-17) nor the global GitHub advisory API (404 for GHSA-2cr9-8q6v-733r) carries, a list maintained in the registry repository (`ci/conduitio-advisories.yaml`: module, GHSA, affected ranges) is checked against the resolved `go list -m all`. Any match fails. | labs-acceptance (source at the tag); re-run weekly on every non-yanked version, and on every change to the advisory list |
| B4 | SDK floor | The resolved `conduit-connector-sdk` is at or above the floor: **v0.16.0**, the first SDK with acceptance v2. Policy: the floor is two minors below the SDK the current Conduit release is built with (v0.18.2 today), raised when Conduit moves, with the grace in section 4. | labs-acceptance (`go list -m`) |
| B5 | Owner | The entry has an `owner` (section 3) whose GitHub handle can be resolved. The publish workflow cannot set it: index-CI rejects an `owner` change in a version-bump PR. | Registry index-CI |
| B6 | Existing 2026-10-08 bar | License file at the tag, `license` recorded, publish through the repository's own `publish.yml` with SLSA provenance, no spec-name collision (`check_spec_names.py`) | Registry index-CI (existing) |

Every check fails closed: a check that cannot run (artifact missing, runner timeout, `govulncheck` error) is a failure,
not a pass.

B3 rules (decided 2026-12-18):

- **Reachable only.** Only called findings count, as in `conduit`'s own govulncheck gate. A vulnerable module that the
  call graph does not reach is not a finding.
- **Justified baseline per connector.** The registry repository holds `ci/govulncheck-baseline/<name>.txt`: one line per
  accepted finding, with a written justification beside it, in the same shape as `conduit`'s
  `.github/govulncheck-allowlist.txt`. A finding in the baseline does not fail B3. Only a reviewed, root-signed registry
  PR changes a baseline, never a publisher's workflow. The weekly re-check reports baseline entries that are fixed, so
  the baseline shrinks like a ratchet.
- **Classification.** Each finding is either data-changing (it can lose, change or expose data) or not. A finding
  nobody has classified counts as **data-changing** until a reviewer marks it otherwise in the advisory list or the
  baseline. So an unknown finding is never given a grace period by default.
- **Data-changing findings are never given a grace period.** The versions in the affected range are yanked in the same
  PR that flags them, for every listed version the finding reaches, not only the newest.
- All four `conduit-commons` advisories of 2026-10-20 fall in this class. GHSA-fhm8 is rated low, but it writes a value
  as its union wrapper.
- **Worked example: pulsar (decided by DeVaris, 2026-12-20).** govulncheck reports GO-2026-5046, -5047 and -5048 as
  called in `conduit-connector-pulsar`, through `pulsar-client-go` and `hamba/avro/v2`. None is reachable from
  untrusted input:
  - the connector sets no Pulsar `Schema` and never calls `GetSchemaValue`, the paths that decode with hamba;
  - the "called" traces are hamba's package `init` and a `sync.Pool` edge from `json.Marshal` that govulncheck
    over-approximates; neither decodes attacker-controlled bytes with hamba;
  - no fix exists upstream: `pulsar-client-go` v0.21.0 pins `hamba/avro/v2` v2.29.0, and a `replace` with
    `iskorotkov/avro` does not build.

  So the three are classified not data-changing and baselined, and v0.1.2 is not yanked. The tracking issue is
  `conduitio-labs/conduit-connector-pulsar#95`. Each line of `ci/govulncheck-baseline/pulsar.txt` carries the
  justification and the trigger that ends it, in this shape:

  ```text
  # Unreachable from untrusted input: no Pulsar Schema is set and GetSchemaValue is never called; the called
  # traces are hamba's init and a sync.Pool edge from json.Marshal. No upstream fix (pulsar-client-go v0.21.0
  # pins hamba v2.29.0). Re-assess when the connector starts using Pulsar schemas or TableView.
  # Tracking: conduitio-labs/conduit-connector-pulsar#95
  # expires-when: \bSchema\s*[:=], GetSchemaValue, TableView
  GO-2026-5046
  GO-2026-5047
  GO-2026-5048
  ```

  The baseline expires on its own trigger. Each baseline entry may carry an `expires-when:` line, a list of
  patterns (regular expressions) that must not match the connector's Go source. The weekly re-check (section 6,
  item 4) checks out the newest listed tag, and if any pattern matches outside test files, it fails B3 for that
  version and opens a `registry-gate` issue naming the entry. For pulsar the line is
  `expires-when: \bSchema\s*[:=], GetSchemaValue, TableView`. The first pattern matches a struct-literal field
  (`Schema: x`) and an assignment (`opts.Schema = x`). So adding schema or TableView use turns B3 red at the next weekly
  run, without relying on a reviewer to remember, until upstream ships a fix or the entry is re-justified in a reviewed
  registry PR.

Secrets:

- Connectors whose suite needs credentials (`needs-secrets` in the matrix) cannot meet B2 centrally.
- They stay labs-only until DeVaris decides the secrets question in the labs-acceptance design (its open decisions).
  This design does not add a way around that.

### 3. Index format: `owner` and `standing`

Two optional, additive fields on `connector` (and `processor`), both inside the signed payload, both `omitempty`:

```json
"owner": {
  "github": "octocat",
  "name": "Example Org",
  "contact": "https://github.com/conduitio-labs/conduit-connector-example/issues"
},
"standing": {
  "state": "flagged",
  "reason": "conduit-connector-sdk v0.12.0 is below the floor v0.16.0 (B4)",
  "checks": ["B4"],
  "flaggedAt": "2026-12-18T00:00:00Z",
  "delistAfter": "2027-01-17T00:00:00Z",
  "issue": "https://github.com/conduitio-labs/conduit-connector-example/issues/1"
}
```

- `owner.github` is required when `owner` is present. Pattern: a GitHub login or `ConduitIO`. `name` and `contact` are
  optional. Display only.
- `standing.state` is an enum: `flagged` or `delisted`. An entry in good standing has no `standing` key, so the bytes of
  every entry in good standing are unchanged.
  - `reason` and `checks` are required.
  - `delistAfter` is required for `flagged`.
  - `delistedAt` is required for `delisted`.
- Neither field is a trust input on its own.
  - Enforcement of delisting goes through `yanked` (section 4).
  - The only install decision that reads either field is the operator tier policy (section 5). It reads `tier`, not
    `standing`.
- Both fields sit in the content subtree that `HashContentSubtree` covers, like `tier`. The 2026-10-08 failure mode 7
  (content hash drift across client versions on a freshness-only re-sign) applies the same way. It does not happen
  today, because every published index is root-signed.

No change to `tier` itself, beyond the deprecations in section 1.

### 4. Demotion and delisting

States: listed (no `standing`), then `flagged`, then `delisted`. Re-listing goes back to no `standing`.

- **Trigger.** Any of B1 to B6 fails:
  - on a new release, where the version-bump PR is refused and the name is not flagged, because the old versions
    still pass;
  - on the weekly re-check of **every non-yanked version** (B3 against new advisories; B4 against a raised floor, which
    flags the name when its newest version falls below it);
  - on any change to the ConduitIO advisory list, which triggers the B3 re-check at once instead of waiting for the
    week;
  - after 3 consecutive nightly labs-acceptance runs that are not `pass` (B2), the matrix's existing de-listing rule.
- **Flag.** The `delist-bot` opens a PR to the registry that sets `standing.state: flagged` with the failing checks and
  `delistAfter`. It also opens an issue on the connector's repository, assigned to `owner.github`.
  - The grace period is **30 days**. It is **0 days** for a data-loss or exposure finding: B3 in the data-changing
    class, or a `data-integrity-open` row in `catalog/integrity-gaps.yaml`. Those PRs yank the affected versions at
    once (constraint 3).
  - The flag PR is a Tier 1 registry change, pre-approved in kind by DeVaris (the same policy approval the matrix's
    de-listing uses). It is not approved one by one.
- **Delist.** At `delistAfter`, if the failing checks still fail on the newest version, the bot's PR:
  - yanks every version of the name, with the reason as the yank reason;
  - sets `standing.state: delisted`;
  - sets `tier` to nothing (removes it).

  The name stays in the index. It is not removed:
  - Every released client refuses every version. A pinned `install name@version` fails with `registry.version_yanked`
    and shows the yank reason.
  - **An unpinned `install name` or `bundle name` on a released client does not show the reason.** Its resolver
    (`resolveNewestCompatible`, `pkg/registry/resolve.go`, the same in v0.20.7, v0.21.2 and v0.22.4) skips yanked
    versions and returns `registry.incompatible_version` ("no version of %q is compatible with the running Conduit",
    suggesting an upgrade). The install is still refused, so enforcement holds; the message is misleading.
  - **Fix, in the client that ships section 5:** when every version of a name is yanked, the resolver returns
    `registry.version_yanked` with the newest version's yank reason, for unpinned `install` and `bundle` alike.
    Failure mode 1's test covers it.
  - A newer client also says the connector is delisted and why (`standing`).
  - Removing the name would leave `conduit connectors audit` with a bare `DELISTED` warning and no reason.
- **Users who have it installed.** Nothing is stopped remotely. Conduit has no kill switch, and this design does not
  add one. An installed binary keeps running, and pipelines that use it keep working. They see the change in three
  places:
  - `conduit connectors audit` reports `YANKED_VERSION` (Fail) for the installed version, with the reason.
  - A new `install` or `bundle` of the name is refused.
  - From the client version that implements section 5, `conduit connectors list --installed` shows the standing next to
    the tier.

  Uninstalling is the user's decision. For a data-loss or exposure yank, the yank reason names what to do: upgrade,
  move to another connector, or stop the pipeline.
- **Re-listing.** Two PRs, so the version-bump rule stays absolute (index-CI rejects any `tier` or `standing` change in
  a version-bump PR):
  1. The new version that passes every check is admitted by an ordinary version-bump PR. The name stays delisted.
  2. A separate re-listing PR clears `standing` and sets `tier`. It is human-reviewed and root-signed, like a first
     registration, and it may change the tier (for example, a connector that returns as `community` after it was
     `certified`). It cites the passing evidence for the new version.

  Yanked versions stay yanked.

### 5. Tier in the CLI, and whether community needs a flag

**Proposed:**

- `install`, `list --installed`, `describe`, `audit` and `bundle` show the tier and the standing. This covers the
  table output and `--json` (`"tier"`, `"standing"`).
- `install` of a community connector prints one line after the signature check:
  `community connector, maintained by <owner>; ConduitIO does not review its code (see <support URL>)`.
- No flag is needed to install a community connector.
- Operators who want to restrict installs set a policy: `install.allowed-tiers` in the config, or
  `CONDUIT_INSTALL_ALLOWED_TIERS`.
  - **Unset (the default), the policy performs no tier check.** Entries without a tier install as today. This is what
    keeps the upgrade from changing any install outcome, and self-hosted indexes without tiers keep working.
  - **Set explicitly**, for example to `certified`: a community install is refused with `registry.tier_not_allowed`,
    and an entry without a tier is refused too, because an explicit policy fails closed on a missing value.
  - An unknown value in the list (a typo such as `certifed`) is a coded configuration error at load
    (`config.install_allowed_tiers_invalid`), naming the value. It never becomes a policy that silently refuses
    everything.
  - The policy also applies to `bundle`.
- A missing `tier` displays as `unclassified`. All 20 entries get a tier before the release that ships this, so
  `unclassified` should only appear against a self-hosted index.

**Alternatives:**

- **A required flag (`--community`) for every community install.** Lost:
  - It adds no security. Both tiers are signed and identity-pinned, and the tier is in the signed payload, so the flag
    protects against nothing the signature does not.
  - It breaks every script and bundle that installs a community connector today, including the 7 already listed.
  - It trains users to pass it without reading.
  - An operator who wants the restriction gets it from the policy, without imposing it on everyone.
- **Show the tier, enforce nothing.** Lost:
  - It keeps the 2026-10-08 constraint ("tier is never a trust input") intact.
  - But it leaves an operator who must run only ConduitIO-maintained code with no control short of reading every
    install.

### Trust model change

**Decided by DeVaris, 2026-12-18:** `tier` feeds the install policy. The superseding ADR lands with the
implementation.

The 2026-10-08 design made tier display-only, so that a tampered tier could not relabel a connector, and no code would
treat tier as proof of anything. This design keeps the first property and narrows the second:

- Tier is inside the signed payload and set only by root-signed registry PRs that the registry's ruleset makes
  human-reviewed (see _Registry repository protection_ in section 6). Index-CI rejects a tier
  change in a version-bump PR, and `connector-publish-action` never writes it. A mirror or CDN cannot change it.
- Tier never makes an install more permissive. Signature, identity pinning and provenance are still checked first and
  decide alone whether an artifact is trustworthy. The tier policy can only refuse more.
- What a compromised registry reviewer could now do: mark a connector `community` so that `certified`-only operators
  are refused it (denial), or mark a community connector `certified` so that it passes their policy. The second case
  is the same power the reviewer already has over `publisher` and `versions`, so it adds no new capability.

This reversal needs an ADR alongside the implementation, superseding the "tier is not a trust input" constraint for
the operator policy only.

### 6. The gate on every release

**What the connector release gate (#3268) covers today:**

- It fails a tag when a PR merged since the previous stable tag carries `do-not-merge`, or an unanswered
  `Review: changes-needed`.
- It fails closed when the previous tag or the PR list cannot be resolved.
- It is a reusable workflow in `ConduitIO/conduit`, and no connector repository calls it yet.
- It checks none of B1 to B6.

**What this design adds:**

1. **A second reusable workflow, `connector-entry-gate.yml`, in `ConduitIO/conduit`.** It runs B3 (govulncheck, and the
   ConduitIO advisory list, fetched from the registry repository at a pinned commit) and B4 on the tag's source. It
   runs B1 on the artifact the build job produced, by running the plugin's `specification` call.
   - It is fail-closed, like the release gate.
   - It is a separate workflow so that community repositories can call it without inheriting the review-verdict rules,
     which assume ConduitIO's review ritual.
2. **Wiring.**
   - `connector-publish-action`'s `docs/reference-publish-workflow.yml` gains `gate` jobs that call both reusable
     workflows, pinned by SHA. The `build` job `needs` the release gate, and the `register` job `needs` the entry gate.
   - Every ConduitIO connector's `publish.yml` gets the same jobs in one PR per repository. That PR is Tier 3, and it
     is a precondition for `certified`.
   - Labs connectors get them in their onboarding PR (section 7).
3. **The authoritative re-check is on the registry side.**
   - **Labs-acceptance covers both orgs (decided 2026-12-18).** Its manifest is extended to
     `ConduitIO/conduit-connector-*`, in the same no-secrets model. That is how the 13 ConduitIO entries get the evidence
     index-CI requires, whether they are `community` or `certified`; their own CI keeps the certified extras (chaos,
     benchi, guardmut). A ConduitIO connector whose suite needs secrets has the same status as a labs one: no registry
     version bump until the secrets decision, so the extension lands before this check is enforced.
   - A publisher can delete the gate jobs from its own workflow. So the registry's index-CI refuses a version-bump PR
     unless a labs-acceptance run at that tag's commit reports B1 to B4 passing.
   - That run is bound to its workflow and manifest digest, as `labscatalog.Bind` does today.
   - A labs-acceptance workflow, `entry-gate.yml`, adds B1, B3 and B4 to the acceptance run. The registry's intake
     workflow (item 5) triggers it for each new release it finds, and it also runs nightly. No connector repository
     triggers it, because none holds a credential that could.
   - **`entry-gate.yml` validates its inputs before it does anything else.** It accepts a repository only if it is
     listed in the labs-acceptance manifest, and a commit only if it is exactly 40 lowercase hex characters and is
     reachable from a release tag of that repository. Anything else fails the run before any checkout, with a coded
     error that names the input and not its value. Inputs reach steps through `env:`, never by interpolation. A leaked
     intake key can therefore dispatch the gate only for listed repositories and real release commits.
   - The intake workflow waits for its result before it marks the registry PR ready.
4. **The weekly re-check.** A scheduled workflow in the registry repository runs B3 against every non-yanked version of
   every listed name, and B4 against the newest, and hands failures to the `delist-bot` (section 4). A merged change to
   `ci/conduitio-advisories.yaml` triggers the same run at once.

5. **Registration is part of the gate, run from the registry side (decided by DeVaris, 2026-12-20).** Today every
   labs `publish.yml` runs the register step with `dry-run: 'true'`. That holds for all 20 labs repositories that have a
   `publish.yml`, read 2026-12-18: 7 pin the action at v1.0.8 by SHA, and 13 use the moving `@v1` tag. So every labs
   release needs a hand-built registry PR; registry #161 was built that way for six releases. In this design the
   registry opens those PRs itself:
   - **Flow.** A registry workflow, `labs-intake.yml`, runs on a schedule (every 30 minutes) and on
     `workflow_dispatch`. It reads `ci/labs-intake.yaml`, the list of repositories admitted to onboarding, which only a
     reviewed registry PR changes. For each new release tag of a listed repository it:
     1. downloads the release assets and verifies their signatures and provenance against the identity pinned for
        that repository, the same checks `install` runs;
     2. dispatches `entry-gate.yml` (item 3) in labs-acceptance at the tag's commit, and reads its result through
        `labscatalog.Bind`, which binds it to that workflow file, a run on `main` and the manifest digest;
     3. if both pass, opens a version-bump PR for a listed name, or a first-registration PR for a new one, as a draft
        that it marks ready once the evidence is attached. Index-CI re-checks it, and a human approves and merges.
   - **The intake App (decided by DeVaris, 2026-12-20, option A).** The registry's `GITHUB_TOKEN` cannot do two things
     intake needs. A PR it opens starts no workflow runs, so the required `validate` check would never report. And it
     cannot dispatch a workflow in another repository. So intake authenticates as a GitHub App, `conduit-registry-intake`:
     - **Installed on two repositories only:** `ConduitIO/conduit-connector-registry` and `ConduitIO/labs-acceptance`.
       Labs repositories hold no credential, and the App is not installed on any of them.
     - **Permissions, each with its reason:**
       - registry `contents: write`: push the intake PR's branch (`intake/<name>-<tag>`). The ruleset on `main` does not
         list the App as a bypass actor, so it cannot push to `main`.
       - registry `pull_requests: write`: open the PR, update its body with evidence, and mark it ready.
       - labs-acceptance `actions: write`: dispatch `entry-gate.yml` (`workflow_dispatch`).
       - `metadata: read` on both, which GitHub grants to every App.
       - Nothing else: no `issues`, no `checks`, no `statuses`, no `workflows`, no organization permissions. The
         `registry-gate` issue is written with the intake workflow's own `GITHUB_TOKEN` (`issues: write`).
     - **Where the key lives.** The App's private key is a secret of a `registry-intake` environment in the registry
       repository only. The environment's deployment rule allows only the `main` branch, and only `labs-intake.yml`
       declares that environment, so no other workflow and no PR branch can read the key. A required-reviewer rule on
       the environment would stop the scheduled runs from proceeding unattended, so the branch restriction is the
       control. Approval happens on the PRs instead (below).
     - **Short-lived tokens, one per step.** Each run mints two installation tokens (`actions/create-github-app-token`,
       pinned by SHA), each with `repositories:` and `permission-*` inputs: a registry-only token with `contents` and
       `pull_requests` for the PR steps, and a labs-acceptance-only token with `actions` for the dispatch. No step holds
       a token that reaches both repositories. Each token expires after one hour. Nothing is stored between runs.
     - **CI runs, and a human still merges.** A PR opened by an App installation token triggers `pull_request` workflows
       normally, so index-CI runs and the required `validate` check reports on the PR head. The ruleset requires one
       approving review, from a code owner (DeVaris, for `/index/`), approving the most recent push. The App is not a
       code owner, it is the author of every intake PR (an author's approval does not count), and it made the last push,
       so it cannot approve its own PRs. The App is not a bypass actor, so it cannot merge one either. Every intake PR
       therefore needs DeVaris to approve and merge it, or a member of `registry-maintainers` to merge it after reading
       it. Implementation check: before the first wave, open a test intake PR, have the App submit an approving review,
       and confirm the ruleset still reports the PR as unmergeable. Repeat it for a PR authored by another identity that
       touches only `ci/`, so the check covers the `*` CODEOWNERS line and not only `/index/`. Record both results in
       the implementation PR.
     - **Key rotation.** Rotate quarterly, and at once on suspicion. In the App settings, generate a new key, replace
       the environment secret, run `labs-intake.yml` once by `workflow_dispatch` to confirm it, then delete the old key.
       GitHub allows several active keys, so there is no gap.
     - **If the key leaks.** The holder can do what the permissions allow and no more:
       - open and update registry PRs, and push non-`main` branches of the registry;
       - dispatch, re-run or cancel labs-acceptance workflow runs. `actions: write` also allows disabling
         labs-acceptance workflows and deleting its runs, logs, artifacts and caches, so a leaked key could silence
         the matrix and the entry gate. The weekly re-check detects that (failure mode 13): a listed name with no
         bound `entry-gate.yml` result newer than 3 days, or with `entry-gate.yml` or the nightly workflow disabled,
         fails the re-check.

       A leaked key can open PRs but cannot approve or merge them. The control behind that is the registry's
       CODEOWNERS catch-all, `*  @devarismeroxa` (registry #167, f1adeb1): it makes DeVaris the owner of every path, so
       a PR that touches only `ci/` (a manifest or a govulncheck baseline) needs his review as well as one that touches
       `/index/`. Dropping that line would let such a PR merge without him, so the doc names it. The App is also not
       a code owner or a bypass actor, it cannot give the last-push approval on a branch it pushed, and any push it
       makes after a human approval dismisses that approval. It cannot push `main`, and cannot
       change what installs: clients verify the index against the root keys, which neither the App nor any workflow
       holds. Response: delete the key in the App settings (it stops working at once), suspend the installation if
       needed, close the PRs and branches it opened, and check labs-acceptance results bound during the window (a
       cancelled or re-run gate shows in the run history, and `labscatalog.Bind` only accepts runs of the pinned
       workflow on `main`).
   - **Labs repositories hold no credential.** A labs repository's `publish.yml` keeps the register step in `dry-run`,
     which still validates the manifest at release time. Polling public releases needs only read access.
   - **Data that labs writers control is treated as hostile input.** Intake holds `contents: write` and reads tag
     names, release names and bodies, and asset names, which any writer of a labs repository controls. So:
     - none of it is interpolated into a `run:` script with `${{ }}`. It is passed through `env:` and quoted;
     - the tag must match `^v[0-9]+\.[0-9]+\.[0-9]+$` before it is used for anything (branch name, file path, PR
       title). Anything else is reported in the `registry-gate` issue and skipped;
     - asset names are matched against the exact names the manifest expects, never used as paths;
     - the release name and body are never copied into the PR. The PR body is built from the verified manifest and
       the bound gate result only;
     - downloaded assets are only verified (cosign, slsa-verifier) and hashed, never executed in this job. B1 runs
       the plugin in the labs-acceptance sandbox, which holds no secrets.
   - **Known limit: a compromised labs writer passes signature checks.** The pinned identity accepts any `publish.yml`
     run on a `v*` tag of the listed repository, and the `publish.yml` that runs is the one at the tag, which a
     repository writer controls. So a release built and signed by a compromised writer, or from a malicious commit,
     passes signature and provenance checks by design: they prove where an artifact was built, not that its code is
     benign. The controls for that case are the entry bar (B1 to B4 on the tag's source, in the no-secrets runner),
     the human review of the intake PR, which shows the diff from the previous listed tag's commit, and the yank path
     (section 4) once something is found. The mitigation this design adds: an intake PR whose tag commit changes
     `publish.yml` or the release workflow since the previous listed tag is labelled `workflow-changed`, and its body
     says so first, so the reviewer reads that diff before approving.
   - **Why polling, not an event.** A labs release cannot notify the registry without a credential in the labs
     repository, and an org webhook would need a hosted receiver, which the registry does not have (it is a static
     signed document). A release waits at most one polling interval for its PR, which is acceptable for a registry
     where a human merges anyway.
   - **ConduitIO repositories.** They register through the existing `REGISTRY_INDEX_PR_TOKEN` path today. Once
     `labs-intake.yml` has a green history, `ci/labs-intake.yaml` admits ConduitIO repositories too, and that token is
     removed, so there is one path to maintain. Publishers outside both orgs can be admitted the same way: intake needs
     nothing from them but public releases.
   - **Registry repository protection** (tightened with DeVaris's approval on 2026-12-20; this is the premise the flow
     relies on). Read from the API on 2026-12-20 (`gh api repos/ConduitIO/conduit-connector-registry/rulesets/25118147`
     and `.github/CODEOWNERS` at registry #167, f1adeb1, which extends #166, 39a3c5e):
     - the ruleset `main: require pull requests` (active, on the default branch) requires a pull request with
       **one approving review**, **review from a code owner**, **approval of the most recent push** by someone other
       than its pusher, and **dismissal of stale approvals** when new commits are pushed; it also blocks deletion and
       non-fast-forward pushes and requires the status checks;
     - `.github/CODEOWNERS` makes `@devarismeroxa` the owner of every path (`*`), with explicit lines for `/index/`,
       `/.github/` and `/cmd/`, so every intake PR needs DeVaris's review, including one that touches only `ci/`. The
       `*` line is the control that makes that true, and the pre-wave check covers it;
     - its bypass actors are the deploy key that `index-sign` uses to push the signed index (`registry-sign-deploy`)
       and the team `ConduitIO/registry-maintainers` (id 21268224; privacy `closed`; its only member is
       `devarismeroxa`; it has admin on the repository). This is the solo-maintainer merge path. Before 2026-12-20 the
       bypass was the whole repository admin role (RepositoryRole 5), so anyone made an admin could bypass the ruleset;
       it was replaced (option A) so that bypass follows a named list of people. The team is `closed` because GitHub
       refused a `secret` team as a bypass actor (`Actor registry-maintainers team must be part of the ruleset source
       or owner organization`) and accepted a closed one. A closed team is visible to every organization member. Its
       membership is the list of who can bypass, so a new member is a security decision, taken with DeVaris's
       approval. The rules did not change: the ruleset was read before and after and differs only in the bypass actors;
     - default workflow permissions are `read`, and GitHub Actions cannot approve pull requests;
     - every registry workflow declares explicit `permissions:`.

     So the intake App can open and update PRs, but it cannot approve or merge one: it is not a code owner, its own
     approval of a PR it authored does not count, the last push to an intake branch is always the App's so an approval
     must come from someone else after it, a push after an approval dismisses that approval, and the App is not a
     bypass actor. A PR it opens reaches `main` only through DeVaris's code-owner review or a bypass by a
     `registry-maintainers` member. The deploy key is one path to `main` without a review, and it is not the only one
     (next bullet). It is held only by `index-sign`, and `index-sign` pushes only the signed index it builds from an
     already-merged `main`. `index-sign`'s deploy-key push was checked after the ruleset change and still works.
   - **Other paths to `main` without a review, and a risk DeVaris accepted (2026-12-20).** The org owners of
     `ConduitIO` are admins of every repository, the registry included. That is the default for org owners. They are
     not repository collaborators, so the `registry-maintainers` change does not touch them. Any owner can edit or
     disable ruleset 25118147, add a bypass actor, or change the Actions settings, and then push to `main`. These are
     audited settings changes, not silent bypasses, but they are a path to `main` with no review. Besides DeVaris
     (`devarismeroxa`) the owners are:
     - `simonl2002`, whose latest ConduitIO commit is from May 2025;
     - `ahmeroxa`, whose latest ConduitIO commit is from September 2023. It is a second account of Ali Hamidi;
     - `ahamidi`, with no ConduitIO commit.

     DeVaris decided on 2026-12-20 to keep all three as org owners and accepted the risk. It is not mitigated by
     prevention. It is covered by detection (the weekly ruleset-drift check, implementation step 11): a change to the
     ruleset, or a new admin or owner, turns a scheduled job red within a week, and the org audit log and the ruleset
     history record who made it.
   - **Open observations, not decisions.** Two org settings were read on 2026-12-20 and no decision has been made on
     either. Two-factor authentication is not required for the organization. The default repository permission for
     members is `write`. Both widen who could act on the registry if an account were taken over. They are listed so
     that a later decision is taken knowingly.
   - **When the bar fails.** No registry PR is opened. The intake run writes a job summary listing each check with its
     evidence, and it opens or updates one issue in the registry repository, labelled `registry-gate`, naming the
     connector, tag and failing checks. The connector's own `gate` job (item 2) reports the same result on the
     connector repository with that repository's own token. The release itself (assets, signatures, provenance) is not
     undone: only registration is held. A later release that passes is picked up by the next intake run.
   - **Migrating the labs repositories.** One PR per repository, Tier 3, in wave order:
     1. pin `connector-publish-action` to the current release by SHA (the 13 on `@v1`);
     2. add the `gate` job;
     3. keep the register step in `dry-run`.

     Then one registry PR per wave adds the wave's repositories to `ci/labs-intake.yaml`. The 7 registered labs
     connectors are admitted first (wave 0), so their next release bumps the registry without a hand-built PR.
     Unregistered repositories are admitted when their wave starts, and none gets a first-registration PR before it
     passes the bar.

Certified connectors run the same entry gate. Their extra bar (chaos, benchi, Tier 1 review, guardmut) stays in their
own repositories' required checks, as today.

### 7. Onboarding the 32 in waves

- **Wave 0, the 7 registered labs entries.** They are held to the bar on the day the weekly re-check first runs. Per
  the 2026-12-09 listing:
  - activemq-artemis, kinesis and rabbitmq pass B2.
  - materialize, neo4j, pulsar and sqs are `skipped` and will be flagged.
  - All 7 have commons fix PRs open (`fix/commons-advisories`). Their SDKs are below the B4 floor (v0.12.0 in
    materialize and neo4j, v0.14.1 in the other five on `main`), so all 7 would be flagged on B4 without the
    phase-in in failure mode 7.
- **Waves 1 to 3, the 32 unlisted.** Run the entry gate over each one.
  - A passing connector gets its first-registration PR.
  - A failing connector gets one issue on its repository with the fix list (checks failed, with the evidence), and
    stays labs-only.
  - A connector whose suite needs secrets stays labs-only until the secrets decision.

First-pass expectation, from static reads only. **UNVERIFIED: none of this has been run through the gate.**

- SDK, commons, Go and `publish.yml` come from the latest release tag, read through the GitHub API on 2026-12-17.
- "Stamp" means a `-X` flag in `.goreleaser.yml` or `publish.yml`.
- "Acc. file" means an `acceptance*_test.go` file in the tree. It misses tests named otherwise.
- "Matrix" is the 2026-12-09 labs-acceptance outcome.

| Connector | Tag | SDK | commons | Go | publish.yml | Stamp | Acc. file | Matrix | Expected | Main blockers |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| algolia | v0.3.0 | v0.3.0 | none | 1.18 | no | yes | no | not in matrix | fail | SDK, no acceptance, no publish |
| azure-storage | v0.4.2 | v0.12.0 | v0.6.0 | 1.24.2 | yes | yes | yes | skipped | wave 1 | SDK, commons, skipped tests |
| bigquery | v0.3.1 | v0.12.0 | v0.6.0 | 1.24.2 | yes | yes | yes | needs-secrets | labs-only | secrets, SDK, commons |
| box | v0.1.1 | v0.14.0 | v0.5.4 | 1.24.2 | no | no (fix: box#27) | no | not in matrix | wave 3 | SDK, no acceptance, no publish |
| cassandra | v0.1.1 | v0.10.1 | v0.3.0 | 1.22.5 | no | yes | no | not in matrix | wave 3 | SDK, commons, no acceptance |
| chaos | v0.2.0 | v0.13.1 | v0.5.0 | 1.23.2 | no | yes | no | not in matrix | not proposed | a test connector |
| databricks | v0.1.1 | v0.12.0 | v0.5.1 | 1.23.2 | no | yes | no | not in matrix | wave 3 | SDK, no acceptance, no publish |
| dropbox | v0.1.1 | v0.14.0 | v0.5.4 | 1.24.2 | no | no (fix: dropbox#29) | no | not in matrix | wave 3 | SDK, no acceptance, no publish |
| dynamodb | v0.4.3 | v0.14.1 | v0.6.0 | 1.24.2 | no | yes | no | not in matrix | wave 2 | SDK, no acceptance, no publish; commons fix in dynamodb#431 |
| enhanced-generator | v0.9.7 | v0.12.0 | v0.5.1 | 1.23.2 | no | yes | no | not in matrix | wave 3 | SDK, no acceptance, no publish |
| google-cloudstorage | v0.3.1 | v0.12.0 | v0.5.0 | 1.24.2 | yes | yes | yes | needs-secrets | labs-only | secrets |
| google-drive | v0.1.0 | v0.13.3 | v0.5.2 | 1.24.2 | no | no | no | not in matrix | wave 3 | stamp, SDK, no acceptance |
| google-sheets | v0.3.1 | v0.12.0 | v0.6.0 | 1.24.2 | yes | yes | yes | needs-secrets | labs-only | secrets |
| grpc-client | v0.1.0 | v0.6.0 | none | 1.20 | no | yes | no | not in matrix | fail | SDK v0.6.0, no acceptance |
| grpc-server | v0.1.0 | v0.6.0 | none | 1.20 | no | yes | no | not in matrix | fail | SDK v0.6.0, no acceptance |
| hubspot | v0.1.1 | v0.12.0 | v0.6.0 | 1.24.2 | yes | yes | yes | needs-secrets | labs-only | secrets |
| influxdb | v0.1.0 | v0.13.4 | v0.5.4 | 1.24.2 | no | no (fix: influxdb#25) | no | not in matrix | wave 2 | SDK, no acceptance, no publish |
| marketo | v0.3.1 | v0.12.0 | v0.5.0 | 1.23.2 | yes | yes | yes | needs-secrets | labs-only | secrets |
| nats-pubsub | v0.5.0 | v0.12.0 | v0.6.0 | 1.24.2 | yes | yes | yes | at-most-once | wave 1, after fix | at-most-once delivery must fail closed behind a named opt-in before listing; SDK, commons |
| notion | v0.4.0 | v0.5.0 | none | 1.19 | no | yes | no | not in matrix | fail | SDK v0.5.0, no acceptance |
| openai-vectorstore | v0.1.0 | v0.12.0 | v0.5.0 | 1.23.2 | no | yes | no | not in matrix | wave 3 | SDK, no acceptance, no publish |
| pinecone | v0.2.0 | v0.10.1 | v0.3.0 | 1.23.1 | no | yes | no | not in matrix | wave 3 | SDK, commons, no acceptance |
| salesforce | v0.5.4 | v0.12.0 | v0.5.0 | 1.23.2 | no | yes | no | not in matrix | labs-only | needs credentials, no acceptance |
| sap-hana | v0.1.1 | v0.12.0 | v0.6.0 | 1.24.2 | yes | yes | yes | needs-secrets | labs-only | secrets |
| sftp | v0.1.0 | v0.12.0 | v0.5.0 | 1.23.2 | no | yes | yes | no-test | wave 2 | no acceptance case ran, no publish |
| snowflake | v0.4.1 | v0.14.1 | v0.6.0 | 1.24.2 | yes | yes | yes | data-integrity-open | blocked | open LOSS-class gaps (integrity register) |
| sql-server | v0.1.1 | v0.12.0 | v0.6.0 | 1.24.2 | yes | yes | yes | needs-secrets | labs-only | secrets |
| stripe | v0.3.1 | v0.12.0 | v0.6.0 | 1.24.2 | yes | yes | yes | needs-secrets | labs-only | secrets |
| vitess | v0.1.1 | v0.12.0 | v0.6.0 | 1.24.2 | yes | yes | yes | fail | wave 2 | failing suite, SDK, commons |
| weather | v0.1.0 | v0.5.0 | none | 1.19 | no | yes | no | not in matrix | fail | SDK v0.5.0, no acceptance |
| weaviate | v0.1.0 | v0.10.1 | v0.3.0 | 1.23.1 | no | yes | no | not in matrix | wave 3 | SDK, commons, no acceptance |
| zendesk | v0.3.1 | v0.12.0 | v0.6.0 | 1.24.2 | yes | yes | yes | needs-secrets | labs-only | secrets |

Reading of the table:

- **No connector passes the bar today.** Every one is below the B4 floor (v0.16.0), and every one with a commons
  dependency is on a version inside the 2026-10-20 ranges.
- **The waves are ordered by distance to the bar:**
  - Wave 1 has a publish workflow, an acceptance suite and no secrets, and needs the SDK and commons sweep plus a
    connector-specific fix.
  - Wave 2 is missing one of those.
  - Wave 3 has no acceptance suite.
- **"fail" means the SDK is old enough (v0.3.0 to v0.6.0)** that a port costs about what a rewrite does. Those stay
  labs-only unless an owner asks.
- **Expected result:** roughly 2 to 4 new listings from waves 1 and 2 in Q1 2027. That is far below the roadmap's
  "roughly 30", and the labs acceptance design reached the same conclusion. The 9 `needs-secrets` connectors are
  the largest block (10 labs-only rows with salesforce, which needs credentials and has no acceptance test), and they
  depend on the secrets decision, not on this design.

### 8. Support promise for community connectors

**Decided by DeVaris, 2026-12-18:**

- **Best effort, no SLA.** ConduitIO does not fix bugs in community connectors. The `owner` does.
- **Advisories are triaged within 14 days.** When an advisory or data-integrity finding lands on a community connector:
  - ConduitIO opens the issue, assigns `owner.github`, and states what is affected within 14 days.
  - Data-loss and exposure findings are yanked at once regardless (section 4). The 14 days are for the owner's fix, not
    for the yank.
- **Delisting is the backstop.** A connector whose owner does not fix a failing check within the 30-day grace is
  delisted (section 4).
- The site and the CLI line in section 5 link one page that says this in plain words.

Alternatives that were not chosen:

- **No triage promise at all.** Cheaper, but users of a community connector would learn of an advisory only from the
  weekly re-check's yank. It could also leave a data-loss finding unannounced for a week.
- **A shorter triage window (7 days).** Fits the advisory cadence of 2026, but it is a commitment for the one-person
  maintainer reality and the 30-plus repositories it would cover.

### 9. Site

- Every connector page and every row of the connector list shows a tier badge: `Certified`, `Community`, or `Not in
  registry`.
- The list filters by tier.
- Labs connectors outside the registry are listed with the `Not in registry` badge, a link to the repository and to
  their labs-acceptance outcome, and **no install instructions**. Their pages lose the `conduit connectors install`
  snippet.
- A flagged connector's page shows the standing (failing checks, delist date). A delisted connector's page says it was
  delisted, why and when, and has no install instructions.
- Source of truth: the site's `connectors.json` is generated from the signed index plus `docs/catalog/labs-acceptance.json`,
  never hand-edited, so the site cannot disagree with the registry.

### 10. Discovery

Approved by DeVaris on 2026-12-18 as part of this design.

**Today discovery is website-only and undifferentiated:**

- The site's `static/connectors.json` (`conduit-site`, generated by `src/connectorgen`) lists 71 repositories from GitHub:
  50 `conduitio-labs`, 18 `ConduitIO`, and 3 others. It shows no registry status, tier or signing.
- The CLI cannot browse the registry. `conduit connectors install` needs the exact name (`registry.connector_not_found`
  otherwise), and `list --installed` covers only local artifacts.
- `llms.txt` lists only the built-in connectors (`cmd/conduit/internal/llmsgen/connectors.go`). The MCP catalog has no
  registry tool. No registry connector appears in either.

**Design:**

1. **`conduit connectors search [query] [--tier certified|community] [--all] [--json]`.**
   - It reads the signed index through the same fetch-and-verify path as `install`, including `--index-url`,
     `--index-file` and `--max-staleness`. Nothing is shown from an index that did not verify.
   - Each result shows name, tier, latest installable version, description and the exact install command
     (`conduit connectors install <name>`). Flagged entries show their standing.
   - An empty query lists every listed name.
   - Matching is on name and description, ranked by `pkg/foundation/fuzzymatch`. An exact name match ranks first,
     then a name prefix match, then other name matches, then description matches. A description match never ranks
     above a name match, which limits description stuffing.
   - `--all` also lists delisted names (every version yanked), as delisted, with the reason and no install command.
   - **Error codes:** the existing index codes are reused (`registry.index_unreachable`, `registry.index_integrity`,
     `registry.trust_anchor_expired`, `registry.index_stale`, `registry.index_rollback`), and an unknown `--tier`
     value is `cli.invalid_flag_value`. No match is not an error: exit 0, an empty list, and `"results": []` with
     `--json`.
   - **MCP.** The tool `connector_search` calls the same function and returns the same JSON, per the rule that MCP
     tools mirror CLI verbs. It is registered in the MCP catalog, so `llms.txt` lists it.
2. **Install "did you mean".** Install stays exact-name only. On `registry.connector_not_found`, `install` and `bundle`
   print up to three close names from the verified index, ranked by `fuzzymatch`, and stop. They never install a
   suggestion: not when there is one match, not with `--yes`, and there is no flag that installs the closest name. The
   operator re-runs the command with the exact name. This is the typosquatting protection: a name registered to look
   like a popular one (`postgress`, `kafka-connect`) can appear in a suggestion list, but nothing installs it unless
   someone types it. The code stays `registry.connector_not_found`, and the suggestions go in the error's
   `suggestions` field (`--json`) and its fix text. A delisted name is never suggested. A test asserts that a
   not-found install with exactly one close match exits non-zero and writes nothing to the plugin directory.
3. **Website generated from the index.** `src/connectorgen` in `conduit-site` reads the signed index as well as GitHub.
   It verifies the index with the same anchors, using the Go module's verify function, and fails the build if
   verification fails.
   - A registry entry shows its tier badge, its standing if flagged, and the exact install command.
   - A labs repository outside the registry is marked "Not in registry", with no install command and a link to the
     promotion criteria (this design's section 2, published as a site page).
   - A delisted entry shows the delisting and no install command.
   - `static/connectors.json` gains `registry: {listed, tier, latestVersion, standing}` per entry. The connector pages
     and the list filter read it (section 9).
4. **`llms.txt`.** `llmsgen` gains a "Registry connectors" section: name, tier, latest version, one-line description
   and install command per listed entry.
   - **Source: a committed index snapshot, not the network.** `llms.txt` is produced by `go generate` (`make
     generate`), and the required `validate-generated-files` check regenerates it and fails on any diff. If `llmsgen`
     fetched the live index, every registry merge would make `llms.txt` stale on `main`, and the required check would
     fail on every PR that did not touch the registry; a fetch in CI would also make the check depend on the network.
     So `llmsgen` reads `cmd/conduit/internal/llmsgen/registry-index.json`, a copy of a signed index, and verifies it
     offline with the embedded trust anchors. Generation is deterministic, and the drift test keeps working as it does
     today.
   - **Refreshed at release time.** The release-prep PR for every Conduit release (`docs/releases.md` checklist)
     copies the current signed index into the snapshot and regenerates `llms.txt`, so each release's `llms.txt` lists
     the registry as of that release. Between releases the section can lag the live index. It names the snapshot's
     index version and date, and points to `conduit connectors search` as the current list.
   - **Root-key rotation.** The snapshot is verified with the embedded trust anchors, so a root-key rotation must
     refresh the snapshot in the same PR that changes the anchors, or `make generate` fails verification.
   - **The site is live.** The `conduit.io` connector pages come from the live index (item 3), so the web view does
     not lag.
5. **Automatic.** A registry PR that lists, flags or delists a name changes the signed index, and nothing else is
   needed.
   - The CLI and MCP see the change on their next fetch.
   - The site's connectorgen workflow runs on a schedule and on the registry's index-sign event.
   - `llms.txt` picks the change up at the next release's snapshot refresh (item 4). There is no nightly job for it.
   - Each onboarding wave appears in search and on the site with no manual step, and in `llms.txt` at the next release.

**Where it lands.** Items 1, 2 and 4 are Conduit-core work and land after the core freeze unless DeVaris says
otherwise. Item 3 is `conduit-site` work and can land when section 9 does.

**Alternatives:**

- **A hosted registry browse page instead of a CLI search.** It was not chosen as the only surface. The registry web
  UI exists and stays, but it does not serve agents or scripts, and it cannot run against a self-hosted or offline
  index. The CLI search reads the same verified index the install uses, so what it shows is what will install.
- **Search the site's `connectors.json` from the CLI.** Lost: that file is unsigned, and it lists repositories that are
  not installable. Showing an install command from it would bypass the trust model.
- **A server-side search API on the registry.** Lost: the registry is a static signed document with no hosted service
  (trust-model doc), and an API would be a new unsigned surface to defend.

**Failure modes:**

- **Stale or unsigned index.** Search refuses with the same codes as install. It never lists from an unverified index,
  and it never falls back to a cache older than `--max-staleness`.
- **Offline.** `--index-file` works as for install: an operator with a bundled or mirrored index can search it.
  Without one, search fails with `registry.index_unreachable`, as install does.
- **Yanked or delisted entries.** A name whose every version is yanked is not listed by default. With `--all` it is
  listed as delisted, with the reason and no install command. A flagged name is listed with its standing.
- **A typo suggestion leads to the wrong connector.** Suggestions are only shown, never auto-installed, and each one
  is a signed index entry.
- **The site build cannot verify the index.** The build fails, and the previous deployment stays up. A site that shows
  unverified install commands is not published.

**N+1.** Older CLIs simply lack `search` and the suggestions, and their install behaviour is unchanged. The index format
gains nothing for discovery: everything search shows is already in the index (name, description, tier, versions,
`standing` from section 3).

## Alternatives considered

1. **Keep four tiers and promote through `verified`.** The 2026-10-08 enum already has `verified`, meaning acceptance
   v2 in CI plus signed publish.
   - Lost: DeVaris decided on two. Four classifications blur exactly where users ask the question: is ConduitIO behind
     this or not?
   - v2 evidence is still recorded. It goes in `conformance`, which says what was tested without implying who
     maintains it.
2. **Admission by human review only, as today.** Keep the 2026-10-08 checklist and add the new checks to it.
   - Lost: the sweep showed that a check run once by a person at admission does not stay true. Stamps were missing,
     advisories landed after release, and SDKs aged.
   - Only a gate that runs on every release, plus a scheduled re-check, catches the second and third.
   - It also does not scale to 32 onboarding candidates with one maintainer.
3. **Run the bar only in the publisher's own `publish.yml`.** Make the gate jobs mandatory in the reference workflow,
   and trust the result.
   - Lost: the publisher controls that workflow and can remove the jobs, or make them pass. Its result is
     self-reported.
   - The registry-side re-run in the no-secrets runner is the check that cannot be edited by the publisher. The
     publish-side gate stays as early feedback.
4. **Delist by removing the name from the index.**
   - Lost: older and newer clients alike then lose the reason. `audit` shows a bare `DELISTED`.
   - A later re-listing would also look like a first registration, which goes through a different review path. Yanking
     every version keeps the reason and is enforced by every client released so far.
5. **A `schemaVersion` 2 that makes `tier` and `owner` required.** Lost: every older client refuses the whole index
   (`registry.schema_too_new`). The 2026-10-08 design rejected this for the same reason.

## Failure modes

1. **An older client receives an index with `owner` and `standing`.** It verifies the signed bytes and ignores the
   keys. Delisting still reaches it through `yanked`.
   - Test: extend `TestVerify_ForwardCompat_OlderClientIgnoresLicenseAndTier` with the two fields.
   - Check v0.20.7, v0.21.2 and v0.22.4 built from their tags against a test-signed index, as was done for tier, with
     a pinned `install name@version`, an unpinned `install name` and `bundle name` of a delisted name. Every one must
     refuse. The released clients answer the unpinned forms with `registry.incompatible_version` (section 4); the new
     client must answer them with `registry.version_yanked` and the reason.
2. **The publisher removes the gate from its workflow.** The version-bump PR is refused by index-CI without a bound
   labs-acceptance result. The publish-side gate was only early feedback.
3. **The labs-acceptance runner is compromised, or reports a false pass.** The runner holds no secrets and no write
   tokens. Its results are untrusted input that `labscatalog.Bind` binds to a workflow file, a run on `main` and a
   manifest digest. A false pass still needs a human-merged, root-signed registry PR to list anything.
4. **The ConduitIO advisory list goes stale.** A new repository advisory is published, but nobody adds it to
   `ci/conduitio-advisories.yaml`.
   - Prevention: a registry CI job compares the list with the repository advisories of every `ConduitIO` module,
     through the GitHub API, and fails on any advisory missing from the list.
   - It is fail-closed: an API error fails the job.
5. **B1 runs untrusted code.** Calling `specification` runs the binary. It runs in the labs-acceptance sandbox, with
   no secrets, no network after the download, and a timeout. A binary that hangs or crashes fails B1.
6. **A floor raise flags many connectors at once.** Raising B4 when Conduit moves to a new SDK minor would flag every
   community entry on the old floor on the same day.
   - Mitigation: a raise is announced one Conduit minor ahead, and enforced with the 30-day grace from the release
     that raises it.
   - Raising the floor is a registry PR that DeVaris approves. It is never automatic.
7. **The first weekly run after adoption flags all 7 registered labs entries.** Their SDKs are below v0.16.0 (wave 0).
   - Decision: phase B4 in for existing entries with a 90-day grace on first enforcement only. New entries meet it from
     day one. B3 gets no phase-in: the commons advisories are in the data-changing class.
8. **The owner is unreachable.** The issue gets no answer, the grace expires, and the bot delists. That is the intended
   backstop, not a failure.
9. **A false flag delists a good connector.** For example a runner outage turns three nightlies non-pass.
   - Infrastructure errors (`build-failed` caused by the runner, `timeout`) do not count toward the 3-run rule. Only
     outcomes attributable to the connector do.
   - The delist PR shows its evidence, and a reviewer can close it. Closing is logged, and the next run re-flags if the
     failure is real.
10. **Tier mislabelled.** Covered by the trust model change: only root-signed reviewed PRs set it, and index-CI rejects
    a tier change in a version bump.
11. **A self-hosted index without tiers, under `allowed-tiers: certified`.** Every install is refused. That is the
    intended fail-closed outcome. The error names the policy and the missing tier.
12. **The bot's PR is not merged.** A yank or a flag needs a human-merged, root-signed index, so "at once" is as fast as
    a reviewer. Until it merges, the affected versions stay installable.
    - Latency: the bot opens the PR within minutes of the finding; the merge waits on DeVaris.
    - Alert: the registry's existing staleness alarm workflow also fires when a `data-integrity-open` or data-changing
      B3 yank PR has been open more than 12 hours, and again every 12 hours until it is merged or closed with a reason.
    - The flag issue on the connector's repository is opened at once, independent of the merge, so users who watch the
      repository see it.

13. **The intake workflow fails, is disabled or misses a release.** No registry PR is opened, so nothing unchecked is
    listed: the failure is a delay, not an admission. Intake is idempotent per tag. Each run compares every listed
    repository's releases with the index and the open intake PRs, so a release missed by one run is picked up by the
    next. A release older than 7 days with no PR and no `registry-gate` issue fails the weekly re-check, so a broken
    intake cannot stay silent. The same re-check fails when `entry-gate.yml` or its nightly run in labs-acceptance is
    disabled, or when a listed name has no bound result newer than 3 days.
14. **Intake opens a PR for a forged or replaced release.** Intake verifies signatures and provenance against the
    identity pinned for that repository before it opens anything. A release that fails is reported in a
    `registry-gate` issue and gets no PR. A PR that is opened still needs a human review to merge.
15. **A typosquatted name.** `install` installs exact names only and only prints suggestions, so a look-alike name
    installs only if someone types it.

16. **An intake PR has no index-CI result.** It is not mergeable: `validate` is required. It is never merged by bypass,
    because index-CI is the authoritative re-check. Intake re-runs index-CI by pushing an empty commit to the PR branch
    on its next run, and the `registry-gate` issue lists PRs that have waited more than a day.
17. **The App is uninstalled, its key is deleted or rotated away, or the token cannot be minted.** The intake run fails
    at its first step, so no PR is opened and nothing is admitted. The failed scheduled run is the alert (workflow
    failure notifications go to the registry admins), and the run's `GITHUB_TOKEN` opens or updates a
    `registry-intake-down` issue. The next scheduled run retries; nothing is lost, because intake is idempotent per tag
    (failure mode 13).
18. **The `entry-gate.yml` dispatch fails, or its run does not finish.** Intake records the release as pending in the
    run summary and opens no PR. The next run dispatches again. A release pending for more than a day is listed in the
    `registry-gate` issue, and one with no result after 7 days fails the weekly re-check (failure mode 13).
19. **A labs writer puts hostile text in a tag, release or asset name.** It is passed through `env:`, never
    interpolated into a script; a tag that does not match the version pattern is skipped and reported; release text is
    never copied into the PR (section 6.5).

## Upgrade and rollback

- **Index.** `owner`, `standing` and the `verified`/`adapter` deprecation are additive.
  - The registry repository updates its copy of `index-schema.json` and its web types before any entry uses them.
  - Index-CI validates them.
  - Rollback: remove the fields and re-sign. Yanks from a delisting stay. Un-yanking is an explicit, reviewed PR,
    because the append-only rule allows it only for `yanked`.
- **Clients.** The CLI display and the `install.allowed-tiers` policy arrive in one Conduit minor.
  - Clients before it ignore tier, owner and standing, and still enforce delisting through yanks.
  - Downgrading a client loses the display and the policy, and nothing else.
  - `allowed-tiers` is unset by default, and an unset policy checks no tier, so the upgrade changes no install outcome
    unless an operator sets it.
- **Gates.** Each connector repository adopts the gate jobs in its own PR. Removing them is a one-line revert, and the
  registry-side check keeps the bar.
- **Deprecation of `verified` and `adapter`.**
  - Announce: this design.
  - Warn: index-CI refuses new assignments from the day of implementation.
  - Remove: from the JSON Schema enum no earlier than two Conduit minors later.
  - Go clients never reject unknown tier values, so removal breaks no client.

## Observability

- **Gate runs.** Every gate run writes a job summary listing each check, pass or fail, with its evidence: the
  stamped version read back, the govulncheck IDs, the matched GHSA and range, and the resolved SDK.
  `registry-pr` copies the summary into the registry PR body.
- **Standing in the CLI.** `conduit connectors list --installed --json` and `audit --json` carry `tier`, `standing`,
  and `owner.github`. An operator can alert on any `standing` without parsing text.
- **Registry page.** The registry web UI lists flagged connectors, with their `delistAfter`, on one page.
- **Weekly summary.** The weekly re-check posts counts (listed, flagged, delisted, by check) to its job summary and
  appends them to `docs/catalog/labs-acceptance.json`.
- **Notifications.** Each flag and delisting opens an issue on the connector repository, so the owner is notified
  through GitHub.

## Implementation plan (not in this PR)

1. Registry schema (Tier 1): `owner`, `standing`, the deprecations, and index-CI rules for B5 and the version-bump
   restrictions. `ConduitIO/conduit-connector-registry`, plus `pkg/registry/index` structs and forward-compat tests.
2. `ci/conduitio-advisories.yaml` with a data-changing classification per entry, its staleness check (failure mode 4),
   and the per-connector govulncheck baselines `ci/govulncheck-baseline/<name>.txt`.
3. The `conduit-registry-intake` App (installed on the registry and labs-acceptance only), the `registry-intake`
   environment, the registry's `labs-intake.yml` workflow and `ci/labs-intake.yaml`; the per-repository `publish.yml` migrations
   (pin, `gate` job, register kept in `dry-run`; section 6.5), in wave order.
4. labs-acceptance: extend the manifest to `ConduitIO/conduit-connector-*`; add `entry-gate.yml` (B1, B3, B4),
   dispatched by the intake App and run nightly.
5. `connector-entry-gate.yml` in `ConduitIO/conduit`, and the reference workflow update in `connector-publish-action`.
6. The `delist-bot` flag and delist PRs, and the weekly re-check.
7. CLI display, `install.allowed-tiers` with its load-time validation, and the resolver returning
   `registry.version_yanked` with the reason when every version of a name is yanked (Tier 2), with docs and `llms.txt`.
   The superseding ADR for tier as a policy input lands here.
8. Site badges and filters, and connectorgen reading the verified index (Tier 2, `conduit-site`).
9. Discovery in core (after the freeze): `conduit connectors search` and the MCP tool `connector_search`, install
   suggestions (never an install), and the `llms.txt` registry section from a committed, verified index snapshot
   refreshed in each release-prep PR (Tier 2).
10. Wave 0, then waves 1 to 3.
11. The weekly ruleset-drift check (Tier 1, registry; section 6.5). A scheduled workflow in the registry repository
    diffs ruleset 25118147 against the values section 6.5 states: the bypass actors, the rules, and the required check
    `validate`. It also diffs the repository admin list and the `ConduitIO` owner list against an allowlist
    committed in the repository, so a change to the allowlist is a reviewed PR. The job goes red on any difference and
    names it. It needs a read-only credential that can read ruleset bypass actors and the org owner list: a
    fine-grained token or an App scoped to repository administration read and organization members read, held as a
    secret of its own environment, used by this workflow only. It lands after the freeze.

Each step lands after the core freeze unless DeVaris makes an exception.

## Related

- [20261008-registry-license-and-tier.md](20261008-registry-license-and-tier.md): `tier` and `license`, the
  community admission bar this extends.
- [20261203-labs-acceptance-matrix.md](20261203-labs-acceptance-matrix.md): the runner, the integrity gate, the
  `conformance` block, and the de-listing rule this reuses.
- [20260714-connector-registry-index-schema.md](20260714-connector-registry-index-schema.md): the signed index, and
  yanks and revocations.
- `.github/workflows/connector-release-gate.yml` (#3268).
- `ConduitIO/connector-publish-action`, `docs/reference-publish-workflow.yml`.
- Site: `docs/1-using/5-connectors/3-registry-cli.mdx`, `5-trust-model.mdx`, `6-registry-index-schema.mdx`.
