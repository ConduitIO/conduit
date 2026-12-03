# Registry web UI deployment: where it lives, how it stays honest, how download stats work

## Summary

The roadmap carries "Registry web UI deployed, with search, verified badges and download stats (built in v0.21)" as a
v0.23 item. Checking the live system shows the item is stated wrongly, and the gap is bigger than "deploy it":

- `registry.conduitdata.io` **is** serving a web UI today, but it is the **old copy**, built from `web/` inside
  `ConduitIO/conduit-connector-registry`. It does not verify the index's root signature (the build step is a stub that
  returns `verified: false`), has no `/verify` page (404), no processors pages (404), and its download section reads
  "Download stats unavailable".
- The maintained UI is `ConduitIO/conduit-registry-ui`, split out in 2026-08 precisely so a UI failure cannot block a
  security yank. It has the real Go verifier, per-version signature verdicts, a `/verify` page and processors. It has
  **no deploy workflow** and its README says so ("until S6"). S6 is this document.
- There is no real download-stats source. The Scarf plumbing in both copies targets an endpoint that was never
  provisioned.

This document specifies the cutover: deploy `conduit-registry-ui` on its own GitHub Pages site and hostname, leave the
signed index exactly where released binaries expect it, replace Scarf with release download counts read from GitHub,
and write the rollback and the privacy statement. Hosting, the hostname and DNS are DeVaris's decisions; the options and
one recommendation are below.

Roadmap item: v0.23, "Registry web UI deployed, with search, verified badges and download stats (built in v0.21)"
(carried from v0.22).

Risk tier: **Tier 2 overall; one Tier 1 PR.** The UI reads the index and decides nothing about installs. The PR that
changes what `registry.conduitdata.io` serves touches the path every `conduit connectors install` fetches, so it is
Tier 1. Per-PR tiers are in _Effort estimate_.

## Context

### What is deployed, what is not

All rows were checked on 2026-12-03.

| Fact | How it was checked | Result |
| --- | --- | --- |
| `registry.conduitdata.io` is GitHub Pages from `ConduitIO/conduit-connector-registry`, custom domain, HTTPS enforced | `gh api repos/ConduitIO/conduit-connector-registry/pages` | `build_type: workflow`, `cname: registry.conduitdata.io`, `https_enforced: true`, certificate `approved`, expires 2027-02-17 |
| The site root serves an Astro page, `index.json` serves the signed index | `curl -sI` and `curl` | `200`, `server: GitHub.com`, `via: 1.1 varnish`, `cache-control: max-age=600`, `access-control-allow-origin: *`; index `version 23`, timestamp `2026-12-01T23:38:51Z`, 18 connectors |
| The live UI is the old copy, not `conduit-registry-ui` | `curl` of `/verify/` and `/processors/`; the live page text | both `404`; text reads "Download stats unavailable" |
| `conduit-registry-ui` has the pages the live site lacks and no deploy | `gh api` on `src/pages` and `.github/workflows` | `verify.astro`, `processors`; workflows are `ci.yml` and `go-ci.yml` only; its Pages API returns `404` |
| The old copy's root-signature check is a stub | `web/src/lib/verifyIndex.ts` (conduit-connector-registry) | `verifyRootSignature` "returns `verified: false` unconditionally" |
| `conduit-registry-ui`'s verifier accepts the live index | built `cmd/registry-verify` from the repo at `main` (`go build -ldflags='-s -w'`), then `registry-verify --require-root --state <copy of verify/state.json> --out <file>` | exit `0`; the verified bytes were byte-identical to `curl https://registry.conduitdata.io/index.json` (`cmp`); state `version 23` matched the live index |
| The index URL is compiled into released binaries | `git grep 'DefaultIndexURL = '` at tags | `https://registry.conduitdata.io/index.json` at **v0.20.0, v0.21.0 and v0.22.0** |
| The conduit.io and conduitdata.io zones are at different registrars | `dig +short NS` | `conduit.io`: Gandi; `conduitdata.io`: Namecheap; `registry.conduitdata.io` is a `CNAME` to `conduitio.github.io` |
| `registry.conduit.io` does not resolve | `curl` | connection failed (`000`) |
| Pages domain verification is not enabled for this site | same Pages API call | `protected_domain_state: null`, `pending_domain_unverified_at: null` |
| Artifact URLs in the index are GitHub release assets | read of `index/index.json` | all 324 artifact URLs across 81 releases match `github.com/<repo>/releases/download/<tag>/<asset>` |
| Release asset download counts exist per asset and are readable through the API | `gh api repos/ConduitIO/conduit-connector-postgres/releases` | each asset carries `download_count` (for example `postgres_v0.24.1_linux_amd64.tar.gz`: 1) |
| Counting the registry's listed artifacts takes one call per release | scripted read of all 81 `releases/tags/<tag>` | 81 calls; 954 downloads across the 312 listed artifacts that still exist |
| **Three listed releases point at artifacts that no longer exist** | `curl -sIL` and the same scripted read | `postgres v0.17.1`, `kafka v0.14.1` and `s3 v0.11.1`: 12 listed artifacts are absent from their release; the two URLs tried return `404` |
| The old site's deploy takes 2 to 9 minutes | `gh run list --workflow deploy.yml` | 2m29s, 8m24s, 8m53s |
| GitHub Pages limits | `github/docs`, `github-pages-limits.md` | published site at most 1 GB; deployments time out after 10 minutes; soft bandwidth limit of 100 GB per month; the 10-builds-per-hour limit does not apply to a custom Actions workflow |

The "three listed releases" row is a separate finding that this document does not fix but must not hide: `conduit connectors
install postgres@0.17.1` would fail its download today, and the old UI would still show those versions. See _Open
decisions_, item 6.

The following are **UNVERIFIED**:

- **UNVERIFIED:** Scarf's API, pricing, and whether it can count downloads that never pass through a Scarf gateway. It
  cannot count these ones, whatever its API is, because the index's URLs go straight to GitHub (row above).
- **UNVERIFIED:** Cloudflare Pages' free-plan limits and behaviour. Not read; named as an alternative only.
- **UNVERIFIED:** who controls DNS for `conduit.io`. The nameservers are Gandi's; no record was read or written.
- **UNVERIFIED:** that `actions/upload-pages-artifact` accepts `retention-days` at the version the repo pins. PR 1
  verifies it or uses another retention mechanism.
- **UNVERIFIED:** the registrar cost of `conduitdata.io`. It is paid already and is not a new cost of this change.
- **UNVERIFIED:** the current `conduit-registry-ui` build on `main`. Its verifier was built and run (above); `npm ci`,
  `npm test` and the Astro build were not, because the machine had under 1 GB free. PR 1 runs them in CI before anything
  deploys.

### Trust model, stated plainly

`conduit connectors install` is the authority. It verifies the root signature against anchors compiled into the binary,
refuses an index older than seven days, refuses rollback against its persisted high-water hash, and checks each
artifact's sha256, cosign signature and SLSA provenance. The web UI is a convenience for humans choosing a connector.
It must never be the place a user learns something the CLI would contradict. Three consequences:

1. **The UI does not serve a second copy of the index.** One canonical URL, `registry.conduitdata.io/index.json`, stays
   the only place a client is told to fetch from. A second URL invites `--index-url` pointing at a host that has no
   yank path.
2. **The UI never shows "verified" for something it did not verify.** `conduit-registry-ui` verifies the live index with
   the same verifier code as the CLI (`pkg/registry/index`, compiled-in anchors, `--require-root`), and renders a
   three-state per-version verdict (verified, failed, not attempted) from bundles it fetched. A bundle it cannot fetch
   is "not attempted", never "verified". This is what the old copy cannot do.
3. **A stale or invalid index freezes the site, it does not publish a lie.** The UI build fails closed on any verifier
   error, including the CLI's seven-day staleness window, so the previously deployed pages stay up with their
   "verified at" time. A frozen UI is the correct failure; the freshness alarm
   (`index-staleness-alarm.yml`) is what tells a human to re-sign.

The compiled-in anchors in `conduit-registry-ui` come from the conduit module it pins (currently
`v0.20.0-nightly.20260730`). A root-key rotation in conduit must bump that pin, or the UI would refuse the new index. That
is fail-closed, so safe, but it is a coupling the runbook must name.

## Constraints

1. `registry.conduitdata.io/index.json` does not move. Three released engine versions compile it in; moving it breaks
   every installed client on `install` and `list`.
2. A UI build or deploy failure must not be able to delay, block or alter the index, in particular a yank.
3. No backend. Static output, generated at build time from the verified index (the repo's own rule).
4. No personal data collected by the site or by the stats path. No cookies, no third-party requests, no analytics beacon.
5. Open source in full. Nothing about the UI, the verified badge, the stats or the hosting is gated, now or later.
6. The decision on hosting, hostname and DNS is DeVaris's; this document recommends, it does not assume.

## Decision

### Topology: two sites, one trust chain

| Site | Repo | Hostname | Serves |
| --- | --- | --- | --- |
| Index | `ConduitIO/conduit-connector-registry` | `registry.conduitdata.io` (unchanged) | `index.json`, a redirect page at `/` that links to the UI. Nothing else |
| UI | `ConduitIO/conduit-registry-ui` | a new hostname (see _Hostname_) | the catalogue, `/verify`, processors, search manifest |

The UI workflow runs on a schedule (every 6 hours) and on manual dispatch. It does not run on index commits and holds no
credential for the index repo, so it cannot be a path to the signing environment. An index change reaches the UI within
six hours; a yank reaches clients at once, from the index site. That asymmetry is deliberate and is the reason for the
split.

Why not one site: GitHub Pages serves one site per hostname. A single combined site would force the index repo's deploy
to pull in and build the UI (the situation the split was made to end) or the UI repo to publish `index.json` (which makes
a yank depend on the UI's build health and on a cross-repo token). Both lose to two sites on two hostnames.

### Hostname

| Option | Cost | Notes |
| --- | --- | --- |
| **A. `connectors.conduitdata.io` (recommended)** | $0 | The zone's DNS is demonstrably in use for this project: `registry.conduitdata.io` is a live `CNAME` to `conduitio.github.io` with an approved certificate. A second `CNAME` is the whole DNS change |
| B. `registry.conduit.io` | $0 | The nicer name, and the one some older plan text assumed. It does not resolve today and control of the `conduit.io` zone is UNVERIFIED. If it is DeVaris's, it is the same one `CNAME` |
| C. Same host, path-based (`registry.conduitdata.io/ui/`) | $0 | Not possible with two Pages sites; would force the single-site topology rejected above |

The UI hostname is reversible and is not compiled into any binary, so option A now does not preclude B later: add the
second `CNAME`, point links at it, and keep A as an alias. The index hostname is the only irreversible one.

### Hosting

| Option | Incremental cost | Why it won or lost |
| --- | --- | --- |
| **A. GitHub Pages from a custom Actions workflow (recommended)** | $0 (public repo) | Already runs the index site and serves it with a `via: 1.1 varnish` edge. Limits (1 GB site, 10 min deploy, 100 GB per month soft bandwidth) are far above a catalogue of this size. A 6-hourly workflow is not subject to the 10 builds-per-hour limit |
| B. Cloudflare Pages | UNVERIFIED, likely $0 | Instant rollback and custom headers (a real CSP header). Costs a second platform, a second account, and a DNS move or delegation. Revisit if Pages' lack of custom headers or rollback becomes a problem |
| C. Object storage plus CDN (S3 and CloudFront or similar) | UNVERIFIED, a few dollars a month | Full control of headers and logs. Everything A and B give for free is now ours to run |
| D. The registry backend | not applicable | There is none, by design. Adding one to serve static pages is the wrong trade |

Recommended: **A, at $0 incremental.** The domain is already paid for and the repo is public. The costs that exist are
agent-days, below.

Limits to watch, with a number: `index.json` is 252,223 bytes today. At the 100 GB per month soft limit the index site
alone reaches it at about 396,000 fetches a month (100,000,000,000 / 252,223). The UI does not serve the index, so UI
traffic does not count against that. If install volume ever approaches that, the move is option B for the index site,
which is a DNS change and a client-side non-event because the URL is a hostname.

### Edge and caching

Pages sets `cache-control: max-age=600` and cannot be told otherwise; there are no custom response headers. For the UI that
is fine. For a security-relevant statement it is not enough to rely on headers that cannot be set, so the UI layout
carries a `<meta http-equiv="Content-Security-Policy">` restricting every source to `'self'`, and a test fails the build
if any built page references an origin other than its own. The index site's staleness window (clients cache for up to
10 minutes at the edge) is already absorbed in the seven-day client window.

### Download stats

| Option | Privacy | Granularity | Cost | Verdict |
| --- | --- | --- | --- | --- |
| **A. GitHub release `download_count` for the artifacts the index lists (recommended)** | We store totals only. GitHub's own request logs are GitHub's | per asset, so per version, per platform | $0, 81 API calls per build today | **Chosen.** Verified to exist and be readable (above) |
| B. Scarf gateway | IP addresses reach a third party | per package | UNVERIFIED | Cannot count these downloads without rewriting every artifact URL in the signed index to a gateway URL, and then every install depends on a third party being up. Rejected |
| C. A redirect we run (Worker or function) | we would see IPs unless we are careful | per version | a backend we do not have | Same URL-rewrite problem as B plus a service to run. Rejected |
| D. Telemetry from the `conduit` binary | would be PII-adjacent | exact | $0 | Rejected. Conduit sends none today and a registry stat is not a reason to start |

What option A counts, and what it must say. The number is "release downloads from GitHub of the artifact the registry
lists". It includes CI jobs, mirrors, a user downloading by hand and every re-download, and it excludes a package manager
mirror or an air-gapped bundle. It is not installs and not users. The page therefore says "Release downloads", shows the
build time ("as of"), and never says "installs" or "users". A connector with no data shows "unavailable", never `0`, so a
failed read cannot look like a connector nobody uses.

Mechanics (specified here, built in PR 2): the build reads each listed artifact's release once
(`releases/tags/<tag>`, using the workflow's own `github.token`), sums `download_count` over the asset names the index
lists (so the goreleaser tarballs that are not in the index do not inflate a connector), and writes per-version and
per-connector totals into the render model. On any read failure for a release, that release's versions render
"unavailable". If the whole read fails, the last good snapshot from the Actions cache is used with its own older "as of"
and the page says so. A missing asset (see the three 404 releases) is reported in the build log and excluded, never
counted as zero.

The existing Scarf plumbing (`scripts/fetchScarfStats.ts`, `src/lib/scarfStats.ts`) is deleted in PR 2. Dead code that
claims to be a stats source is a worse state than none.

### Verified badge

The badge keeps its definition in `conduit-registry-ui`: index root signature verified by the shared verifier, and for each
version a signature and SLSA reference whose bundles verify against the pinned publisher identity. The three states are
the ones in the repo. This document changes nothing in that logic. It adds one rule to the build: a version whose artifact
URL does not return a success status at build time shows "artifact unavailable" next to its verdict, from a `HEAD` request.
That would have surfaced the three 404 releases above. It never changes the verdict, which is about signatures; it says
the thing is not downloadable.

### Privacy statement

The site publishes a short page, linked from the footer, saying exactly this and nothing more: the site sets no cookies,
runs no analytics and loads nothing from another origin; download numbers are totals read from GitHub's public release
counters at build time; the site cannot see who downloaded what. A test enforces the first and third claims (no
`Set-Cookie` is possible on static hosting; the CSP and the no-foreign-origin test cover the rest). GitHub Pages itself
logs requests under GitHub's policy, which the page states in one sentence rather than ignoring.

### Rollback

- **UI bad deploy:** re-run the deploy job of the last good run, or dispatch the workflow with a `ref` input naming a
  previous commit. The Pages artifact must outlive the default one day; PR 1 sets a longer retention (UNVERIFIED that the
  pinned action version takes `retention-days`; if not, redeploying a ref is the fallback). Expected time is the old
  workflow's measured 2 to 9 minutes.
- **Index bad content:** unchanged. Revert the `index/index.json` commit, re-sign (`index-sign.yml`, gated on DeVaris's
  approval), the index site redeploys. The UI is not involved and catches up on its next run.
- **Rollback floor:** the UI's committed `verify/state.json` ratchets forward only. A UI redeployed from an older commit
  still verifies the live index and still refuses an older index, so rolling the UI back cannot roll the displayed
  catalogue back.
- **Cutover itself:** the index site keeps serving the old UI until PR 4 lands. PR 4 is the only step that removes
  anything, and it is the last step.

## Invariants

This change touches no engine code, no data path, no position, no acknowledgement. The invariants that apply are about
the registry's trust chain:

- The index is served from exactly one origin, unchanged by this work until PR 4, and after PR 4 only by removal of the
  UI pages from it, never by a change to `index.json` or its signing.
- The UI renders "verified" only from the verifier's exit status and bundle verdicts. A guard in the UI build fails the
  build if the model contains `verified: true` without a verifier-produced report for the same index hash
  (`ERR_ARTIFACTS_REPORT_MISMATCH` exists for this; PR 1 adds a test that mutates it away and expects failure).
- Stats are presentation only. No install or verification decision reads them.

## Alternatives considered

1. **Single combined site, UI repo publishes the index too.** Rejected: ties a yank to the UI build and to a cross-repo
   token (see _Topology_).
2. **Single combined site, index repo builds the UI.** Rejected: it is the arrangement that was split in 2026-08, and it
   leaves Node dependencies (Astro, React and a Node lockfile of several hundred KB) in the repository that holds the signing environment.
3. **Leave the old copy deployed and port the fixes into it.** Rejected: the two copies have already drifted (the live
   one has no verifier, no verdicts, no processors). One UI codebase.
4. **Move the index to a new hostname with the UI.** Rejected: three released binaries compile in the current URL.
5. **Scarf or a first-party redirect for stats.** Rejected, above: both require rewriting signed URLs.

## Failure modes

| Case | Behaviour |
| --- | --- |
| Live index fails verification (bad signature, rollback, stale beyond seven days) | UI build exits non-zero, nothing deploys, the last deployed pages stay up; the freshness alarm and a failing scheduled run are the signals |
| `conduit` anchors rotate | verifier refuses the new index, build fails closed; runbook says bump the pinned conduit module in `conduit-registry-ui` |
| GitHub API rate limited or down during the stats read | per-release "unavailable", or the cached snapshot with an older "as of"; the build does not fail on stats |
| A listed asset is missing (the three 404 releases today) | excluded from the sum, named in the build log, the version shows "artifact unavailable" |
| Bundle fetch fails for a version | verdict "not attempted"; never "verified" |
| Pages deploy exceeds 10 minutes | workflow fails, previous site stays; the old workflow ran 2 to 9 minutes, so this needs a watch on the trend |
| UI hostname `CNAME` dangling after a repo rename or Pages disable | subdomain takeover risk while `protected_domain_state` is null; mitigated by org-level domain verification (_Open decisions_, item 5) |
| `verify/state.json` ratchet commit fails | the build still serves; the ratchet job fails loudly; the next run retries. A stuck ratchet weakens rollback protection, never serves unverified bytes |
| Two UI runs overlap | one deploy group with `cancel-in-progress: false`, as the old workflow had |
| Old UI and new UI both reachable during cutover | intended for the cutover window only; the old one is removed in PR 4 and the redirect page replaces it |
| An index entry lists a release whose assets were deleted | UI says so (above); the index fix is PR 6 and is a decision |
| Search manifest grows | build-time size check against a budget in the build (the Pages limit is 1 GB; current `dist` is under 1 MB) |

## Upgrade and rollback of the change set

Order matters and each step is independently reversible until PR 4.

1. DeVaris creates the hostname's `CNAME` and enables Pages on `conduit-registry-ui` with that custom domain. This is the
   decision-dependent step and the only one that is not a PR.
2. PRs 1 to 3 land in the UI repo. The first deploy goes to the new hostname only.
3. Smoke check on the new hostname: byte-for-byte nothing from the index (the UI serves none), the verified index hash on
   the page equals the live index's, `/verify` returns `200`, no foreign-origin references.
4. PR 4 changes the index site to index-only plus the redirect page. Before it merges, the new hostname has been live
   for at least one full 6-hour cycle and a rollback drill (redeploy a previous ref) has been run once.
5. PR 5 updates docs and the roadmap.

Rollback of step 4 is a revert of one workflow file; the old UI source is still in git history.

## Observability

This is a static site, so most of it is the workflow:

- the scheduled run's status is the liveness signal; a red run is a bug to fix (these workflows are not merge-blocking);
- the deploy workflow ends with a smoke job that fetches the deployed UI, checks the verified-index hash line against a
  fresh `registry-verify` run, and fails on any foreign origin;
- the existing `index-staleness-alarm.yml` remains the alarm for the index; this document adds none to it;
- the runbook `docs/operations/registry-site.md` covers: UI frozen, UI stale-looking, stats missing, `/verify` shows
  "not attempted" for everything, hostname certificate, and "I yanked a version and the UI still lists it" (it will,
  for up to six hours; the CLI will not install it).

## Test plan

PRs 1 to 3 and 5 are Tier 2: acceptance and integration green, docs in the same PR. PR 4 and PR 6 are Tier 1 and add the
failure-mode analysis to the PR description.

1. **UI deploy workflow (PR 1):** the existing unit, a11y (axe, zero critical or serious), lint and typecheck gates run
   before deploy; a test where `registry-verify` is fed a tampered index (flipped byte), a rolled-back index
   (`version` below `verify/state.json`) and a stale index, and the build exits non-zero each time with no `dist/`; the
   mutation test for the `verified` guard; the post-deploy smoke job run against a preview deployment; the rollback drill
   (redeploy a previous ref) run once and recorded in the PR.
2. **Stats (PR 2):** unit tests with the GitHub client faked: success, one release 404, rate limit, total outage with and
   without a cache, a missing asset, an asset present on the release but not in the index (not counted), a connector with
   no releases ("unavailable", not `0`). A property test (`rapid`) that the per-connector total equals the sum of its
   per-version totals for any assignment of counts. A fixture test that the page never contains the strings "installs" or
   "users" next to a number. A run against the live index in CI, expected to report the three 404 releases.
3. **CSP and privacy (PR 3):** build-time scan of every generated page for a URL whose origin is not the site's own; a CSP
   meta present on every page; the privacy page exists and is linked; the only scripts are the two island bundles.
4. **Index site (PR 4):** the existing byte-for-byte smoke (deployed `index.json` equals the verified build output) stays
   and still gates; a test that the redirect page contains no script and links to the UI hostname; a test that the old
   UI paths now serve the redirect page, not a `404`; the index deploy job, run from a branch, produces a site containing
   exactly `index.json`, `index.html` and `404.html`. Chaos and upgrade suites are not applicable (no engine code); that is
   stated in the PR, not assumed.
5. **Docs (PR 5):** the runbook's commands are run once against the live system by the author and their output pasted;
   `llms.txt` and the `conduit.io` source updated together (CLAUDE.md); the roadmap line reworded to say what shipped.
6. **Index CI reachability check (PR 6, if accepted):** a `HEAD` for every artifact URL and bundle URL in a PR's changed
   entries, failing on a non-success status, run against the current index to prove it reports exactly the 12 known
   artifacts, and a regression test that fails without the check.

No performance claim is made. The only quantities quoted are measured above (bytes, counts, durations).

## Effort estimate

Unit: agent-days. A review round is 0.4 days. Tier 1 PRs are counted at 3 rounds, range 2 to 4. Tier 2 UI PRs are counted
at 2 rounds, range 1 to 3; the docs PRs at 1.

| # | PR (repo) | Tier | Build | Review rounds | Total (range) |
| --- | --- | --- | --- | --- | --- |
| 1 | Deploy workflow: verify, build, a11y gate, Pages deploy, smoke, scheduled run, rollback input, state ratchet adjustments (`conduit-registry-ui`) | Tier 2 | 2.0 | 2 = 0.8 | 2.8 (2.4 to 3.2) |
| 2 | GitHub release download stats, delete Scarf plumbing, labelling, cache, artifact-availability note (`conduit-registry-ui`) | Tier 2 | 1.5 | 2 = 0.8 | 2.3 (1.9 to 2.7) |
| 3 | CSP meta, no-foreign-origin test, privacy page (`conduit-registry-ui`) | Tier 2 | 0.8 | 1 = 0.4 | 1.2 (0.8 to 1.6) |
| 4 | Index site becomes index-only with a redirect page; remove `web/` and its workflows (`conduit-connector-registry`) | Tier 1 (the path every `install` fetches) | 1.5 | 3 = 1.2 | 2.7 (2.3 to 3.1) |
| 5 | `docs/operations/registry-site.md`, `llms.txt`, `conduit.io` source, roadmap wording (`conduit`) | Tier 2 | 1.0 | 1 = 0.4 | 1.4 (1.4 to 1.8) |
| 6 | Index CI: artifact and bundle URL reachability, plus the fix or yank for the 3 releases (`conduit-connector-registry`) | Tier 1 (index content integrity) | 1.5 | 3 = 1.2 | 2.7 (2.3 to 3.1) |
| 7 | Cutover verification: DNS, TLS and Pages checks, rollback drill, domain verification check, record results (agent time; DeVaris performs the DNS and Pages steps) | Tier 2 | 0.5 | 0 | 0.5 |
| | **Total** | | | | **13.6 (12.0 to 15.2)** |
| | Without PR 6 | | | | 10.9 |

Critical path: DeVaris's DNS and Pages step, then 1, 2, 3 (can overlap), 7, then 4, then 5. Agent time on that path is
2.8 + 2.3 + 0.5 + 2.7 + 1.4 = 9.7 days, with PR 3 and PR 6 running beside it. Tier 1 sign-off waits (PR 4, PR 6) and the
DNS step are DeVaris's time and are not counted.

## Open decisions for DeVaris

1. **Where the UI lives: hostname and DNS.** Recommend **`connectors.conduitdata.io`**, a `CNAME` to `conduitio.github.io`,
   $0, with the index staying untouched at `registry.conduitdata.io`. The alternative is `registry.conduit.io`, which reads
   better but whose zone control I could not verify. Either is one `CNAME`, and the UI hostname can change later without
   touching any client.
2. **Hosting.** Recommend **GitHub Pages from a custom workflow**, $0 incremental. Revisit Cloudflare Pages only if the lack
   of response headers or of instant rollback bites.
3. **Stats source.** Recommend **GitHub release `download_count`**, labelled "Release downloads", because it is the only
   one that counts what the registry actually serves, needs no third party and collects nothing. Say no to Scarf and to a
   first-party redirect unless you want the signed index's URLs rewritten.
4. **Split into two sites.** Recommend yes. It keeps a yank independent of the UI and removes Node dependencies from the
   repo that holds the signing environment. The cost is a six-hour lag between an index change and the catalogue.
5. **Verify `conduitdata.io` as an organisation-owned domain on GitHub.** Recommend yes before adding the second `CNAME`.
   `protected_domain_state` is `null` today, which leaves the existing record open to takeover if the Pages site is ever
   unpublished. It is a TXT record at your registrar.
6. **The 3 releases whose artifacts 404** (`postgres v0.17.1`, `kafka v0.14.1`, `s3 v0.11.1`; 12 artifacts). Recommend
   yank them in the index (a re-sign, so your Environment approval) and ship the reachability check (PR 6). Alternative:
   republish the assets, which needs the connector repos' release workflows re-run and cannot reproduce the signed bytes
   exactly, so the index hashes would have to change. I would not.
7. **Delete `web/` from `conduit-connector-registry` on cutover (PR 4)** rather than leave it. Recommend delete; the history
   keeps it, and a second copy of the UI is how this drift happened.

## Related

- `ConduitIO/conduit-registry-ui` README ("Relocation", "Trust model", "What's not here yet")
- `ConduitIO/conduit-connector-registry` `README.md`, `web/README.md`, `.github/workflows/deploy.yml`,
  `index-sign.yml`, `index-staleness-alarm.yml`
- `docs/design-documents/20260714-connector-registry-index-schema.md`
- `docs/design-documents/20261203-v023-catalog-plan.md`
- `pkg/registry/install.go` (`DefaultIndexURL`), `pkg/registry/index` (the shared verifier)
