# Registry index freshness without an unattended root key

Status: **Proposed for v0.24 (revised 2026-12-07).** The 2026-10-08 approval targeted v0.21. Nothing
shipped in v0.21 or v0.22, and the original D2 could not work as written (see
[Revision 2026-12-07](#revision-2026-12-07)).

## Summary

The hosted registry index (`https://registry.conduitdata.io/index.json`) goes stale every 7 days
unless a human dispatches a root re-sign and approves the `registry-signing` Environment gate. That
has caused three install outages since August. This doc decides how to keep the index fresh without
ever using the root key unattended.

**Recommendation:** leave `index.json` exactly as it is, always root-signed. Add a small, separate
**liveness document** that the existing daily `deploy.yml` signs **keylessly with Sigstore**, in its
own small job, using the workflow's GitHub OIDC identity, and ships inside the Pages artifact. Nothing
is committed to `main`. The document names the exact root-signed index payload by its digest. A
v0.24+ client that finds the root timestamp older than `install.max-staleness` (7 days)
accepts the index anyway if a liveness document for that exact payload was logged in Rekor within
the last 7 days. A hard ceiling (`install.max-root-age`, default 30 days) caps how old the root
signature itself may get.

A liveness document cannot authorize content. It only vouches that an index the root key already
signed is still current, and only up to the ceiling. Released clients (v0.18.0 through v0.23.x)
never fetch the liveness document. They behave exactly as they do today, so this design neither
helps nor breaks them.

Risk tier: **Tier 1** review depth (registry signing and trust). This PR is the design only; no
code changes.

## Problem

`pkg/registry.TrustedVerifier.VerifyIndex` runs `index.Verify` and then `index.CheckStaleness`,
which refuses (`registry.index_stale`) any index whose `payload.index.timestamp` is older than
`install.max-staleness`. The default is `index.DefaultMaxStaleness`, 168h. The timestamp sits inside
the signed payload, so only a new signature can move it. Today the only signature that works is a
`role: "root"` signature, made by `index-sign.yml`. That workflow runs on `workflow_dispatch` only,
inside the `registry-signing` Environment, which requires the maintainer's approval.

The result is a 7-day cliff that one maintainer has to beat by hand, forever:

| Incident | What happened |
| --- | --- |
| 2026-08-21 | The index aged past 7 days without anyone noticing for 18 days. A scheduled `role=freshness` re-sign was tried by hand to clear it. Signing succeeded, the site deploy failed (`ERR_INDEX_INTEGRITY: index has no structurally valid root-role signature entry`), and the CDN kept serving the old index. Re-signing with `role=root` fixed it. |
| ~2026-09-12 to 2026-10-07 | The version 12 index (timestamp 2026-09-05T21:08:35Z) went stale around 09-12. `index-staleness-alarm.yml` opened `ConduitIO/conduit-connector-registry#33` and kept commenting on it daily (29 comments in all). Installs failed for every user for about 25 days, until a root re-sign on 2026-10-07. |

The alarm worked and the outage happened anyway. A reminder that fires every 3 days is a chore, and
chores slip. When this design was first written (2026-10-07), the served index was version 13,
timestamp `2026-10-07T05:30:44Z`, due to go stale at 2026-10-14T05:30:44Z. On 2026-12-07 the served
index is version 26, root-signed `2026-12-07T22:21:16Z`, and `/liveness.json` returns 404: every
version since October has been a hand root re-sign.

### Why the existing freshness role cannot fix this

The trust model (`20260714-connector-registry-index-schema.md`, OQ3) already defines a
`freshness` key meant for exactly this job. `index.Verify` accepts a payload if a root signature
verifies, **or** if a freshness signature verifies **and** the payload's content subtree hashes to
the caller's persisted `State.LastVerifiedContentHash`. Read against the code, that has two problems
for the published index:

1. **Both roles sign the same canonical payload.** The timestamp is in the payload, so a heartbeat
   that moves the timestamp invalidates the old root signature. Keeping the old root entry "next
   to" a new freshness entry doesn't help. `ed25519.Verify` fails on the root entry, the loop
   `continue`s, and `rootVerified` stays false.
2. **A freshness-only index can never be the first index a client accepts.** The freshness path
   requires `lastVerifiedContentHash != ""`. That hash lives in
   `<connectors.path>/.registry/index-state.json`. Every new install, every CI runner and every
   container without a persisted connectors dir starts without one. Those clients get
   `registry.index_integrity` ("the index may be tampered or corrupted"): a false tamper alarm,
   which is worse than a stale error. `verify.go` documents this gap on purpose.

The site build's `verifyIndex.ts` requirement of a root entry is the visible symptom of the August
breakage, but fixing the site doesn't fix point 2. The client is what matters.

There is also a custody problem that has nothing to do with signature roles. `FRESHNESS_SIGNING_KEY`
lives in the same `registry-signing` Environment as the root key. GitHub applies Environment
protection rules to every job that references the Environment, whatever triggered it. So a
scheduled freshness job would park for approval every night.

## Constraints

- **The root key is never used unattended.** It authorizes content (connectors, publishers,
  versions, yanks, revocations). This is the core of OQ3 and does not change here.
- **Nothing that is not root-signed can change what a client installs.** Liveness may extend how
  long a root-signed index counts as fresh, and nothing else.
- **Trust anchors are fixed at build time** (OQ1/OQ2). No runtime-fetched key or identity updates.
- **Old clients must not regress.** v0.18.0 through v0.23.x are in users' hands with today's
  `Verify`. Whatever is published must leave them exactly as well off as today.
- **No serialized-state change.** `index.State` / `index-state.json` keeps its format, so there is
  nothing to migrate and nothing to roll back.
- **Anti-freeze must stay meaningful.** The staleness check exists so that an attacker who controls
  distribution (CDN, DNS, a mirror) cannot freeze clients on an old index to hide a yank. Any design
  that weakens that bound has to say by how much, and under what compromise.
- **Solo maintainer.** The design has to cut human touches, not move them around.

## Decision

### D1. A detached, keyless-signed liveness document

The registry publishes two new static files next to `index.json`:

- `liveness.json`, the statement:

  ```json
  {
    "type": "conduit-registry-liveness",
    "version": 1,
    "index": {
      "version": 13,
      "payloadDigest": "sha256:<hex of SHA-256 over the JCS-canonical index payload>"
    },
    "issuedAt": "2026-10-08T03:10:00Z"
  }
  ```

- `liveness.json.sigstore.json`, a Sigstore bundle over the exact bytes of `liveness.json`: a Fulcio
  certificate, the signature, and a Rekor inclusion proof. This is the bundle shape
  `pkg/registry/trust` already verifies offline for every connector artifact.

`payloadDigest` is computed with `index.Canonicalize`, the same JCS function `index.Verify` signs
and verifies over. It covers the whole payload: content, `index.version` and `index.timestamp`. A
liveness document therefore vouches for exactly one root-signed index and for nothing else.

### D2. Who signs it: the deploy workflow's identity, not a key

The registry's existing `deploy.yml` signs the statement at deploy time and ships it in the Pages
artifact. `deploy.yml` already runs daily (`cron: '17 6 * * *'`), on push to `main` and on
dispatch. **Nothing is committed to `main`**, and no ruleset, Environment or key changes. This
replaces the original D2, which had a new workflow commit the files to `main`. That cannot work:
registry ruleset 25118147 requires pull requests on `main`, and its only bypass actor is the deploy
key held in the gated `registry-signing` Environment (read from the rulesets API, 2026-12-06).

`deploy.yml` gains one job, `liveness`, that runs before `build`:

1. Check out the same commit `build` will build (`github.sha`). Set up Go only. No Node, no `npm ci`,
   and no third-party action beyond the pinned `actions/checkout` and `actions/setup-go` that
   `index-sign.yml` already uses, plus a pinned cosign installer.
2. Run a small verifier (`cmd/index-liveness` in the registry repo, built against the same Conduit
   module pin `cmd/index-sign` uses). It runs `index.Verify` on `index/index.json` against copies of
   the production root anchors and refuses to vouch for an index that does not root-verify.
3. Refuse to vouch if the root timestamp is already older than the ceiling. A statement for it would
   be useless, and the alarm should be the thing that speaks.
4. Write `liveness.json` and sign it with keyless cosign, using the version and flags fixed under
   [Premise checks before build](#premise-checks-before-build). Fulcio issues a short-lived
   certificate whose SAN is the workflow identity
   `https://github.com/ConduitIO/conduit-connector-registry/.github/workflows/deploy.yml@refs/heads/main`.
5. Upload both files as a workflow artifact. `build` downloads them into `web/dist/` before
   `upload-pages-artifact`, so they deploy atomically with the `index.json` they name.

Permissions are already job-level, and stay that way. On registry `main` at
`38c7dc63f72bd08ebdbdf706e22e43f7b65956fb`, `.github/workflows/deploy.yml` sets `permissions:
contents: read` at workflow level and grants `pages: write` and `id-token: write` only to the
`deploy` job; its header comment says `build` and `smoke` "run npm and the site build and get
neither" (introduced by `04086c66`, "ci: least-privilege tokens on the index site's deploy and CI
(#127)"). The only permission change this design makes is to grant `id-token: write` to the new
`liveness` job. `build`, which runs `npm ci`, and `smoke` keep no `id-token` permission, so a
compromised npm dependency cannot mint a liveness signature. A test in the registry repo should
assert this shape, so a later workflow-level grant fails CI instead of silently widening who can
sign.

The smoke job byte-compares the live `/liveness.json` and `/liveness.json.sigstore.json` with the
files this run produced, as it already does for `/index.json`.

Conduit compiles in the pinned identity: issuer `https://token.actions.githubusercontent.com` and an
anchored SAN pattern for that one workflow file on `refs/heads/main`, checked by
`trust.ValidateIdentityPattern`. This is the same identity-pinning mechanism the client already uses
for artifacts. A `workflow_dispatch` of `deploy.yml` from any other ref gets a different SAN and is
refused by the anchored pattern.

### D3. Client verification (v0.24+)

`TrustedVerifier.VerifyIndex` keeps its current order and adds one branch:

1. `index.Verify`, unchanged: root signature required for first-time clients, as today.
2. `index.CheckRollback`, unchanged.
3. `index.CheckStaleness` on the root timestamp. **If it passes, stop here.** No liveness fetch,
   no added latency, and the behavior is identical to today.
4. If it fails with `registry.index_stale`, and the index came from `--index-url` (not
   `--index-file`, not `--bundle`), fetch `liveness.json` and its bundle from the same directory as
   the index URL. Use `boundedfetch` with a small cap (64 KiB each) and the existing timeouts.
5. Accept the index only if **all** of these hold:
   - The bundle verifies over the raw `liveness.json` bytes against the embedded Sigstore trusted
     root, with the pinned identity (`trust.VerifyArtifactSignature`'s machinery, using a SHA-256
     of the received bytes).
   - `liveness.json` passes `index.CheckNoDuplicateKeys`, has `type ==
     "conduit-registry-liveness"` and `version == 1`. A higher version is treated as absent, with a
     hint to upgrade.
   - `index.version` equals the fetched index's version, and `index.payloadDigest` equals SHA-256
     over the fetched index's canonical payload.
   - The liveness time **T is the Rekor-observed time** from the verified bundle
     (`VerifiedTimestamps`), not the self-reported `issuedAt`. The signer cannot backdate or
     future-date T. `issuedAt` is informational and must lie within 1h before T.
   - `now − T ≤ install.max-staleness` (the same 7-day knob as today).
   - `T ≥ index.timestamp − 5m`. A statement logged before the index existed is nonsense.
   - `now − index.timestamp ≤ install.max-root-age` (new, default 30 days).
6. Only after all checks pass, persist `State` exactly as today. The rollback high-water mark moves
   only on acceptance. `LastVerifiedContentHash` updates because the index _is_ root-verified.

Any liveness failure falls back to today's refusal. The client never accepts anything it would have
refused before, except a root-verified index whose freshness is now proven by a fresh liveness
statement.

### D4. Error codes and config (public contract, additive only)

| Code | When | Suggested fix |
| --- | --- | --- |
| `registry.index_stale` (existing, unchanged meaning) | Root timestamp older than `max-staleness` and no usable liveness statement (absent, unreachable, logged too long ago, or for a different index). The message names which. | The registry has not been refreshed. Retry later, or raise `--install.max-staleness` knowingly. |
| `registry.liveness_invalid` (new, `DataLoss`) | A liveness statement is present but its bundle, identity, shape or digest fails verification. | Treat like `registry.index_integrity`: possible tampering. Report it. Don't override. |
| `registry.index_root_too_old` (new, `FailedPrecondition`) | Liveness is valid but the root signature is older than `max-root-age`. | The registry operator owes a root re-sign. Wait, or raise `--install.max-root-age` knowingly. |

New config: `install.max-root-age` (`--install.max-root-age`, config file `install: max-root-age:`).
Setting it equal to `max-staleness` turns liveness off, which gives an operator who wants today's
strict 7-day bound an exact opt-out without another flag.

`install --json` and `audit --json` gain `index.freshness: {source: "root" | "liveness",
rootTimestamp, livenessLoggedAt}`.

### D5. What happens to the in-band `freshness` role

Nothing in v0.24. The compiled-in freshness anchor and `Verify`'s freshness path stay, unused by the
published index, because removing them is a public behavior change with its own deprecation clock.
Retiring them (announce, warn, remove, at least two minors) is a follow-up decision, not part of this
design. `FRESHNESS_SIGNING_KEY` stays where it is, in the gated Environment, unused.

## Security analysis

The question for any unattended signer: **what can someone who controls it do?** With keyless
signing there is no key to steal. The equivalent capability is "can get an OIDC token for
`deploy.yml` on `refs/heads/main` of the registry repo", which means merging a change to `main`, a
compromise of a step inside a job that holds `id-token: write` (`liveness` or `deploy`), or a
compromise of GitHub Actions or Fulcio. The analysis below assumes that attacker, and in the worst case one who _also_
controls distribution (the CDN or the Pages deploy).

**Cannot:**

- **Substitute or add content.** Every byte a client installs from comes from a payload that passed
  root verification. The liveness statement carries a digest, not content. A statement naming a
  digest that no root signature covers matches nothing a client will accept.
- **Affect first-time-client trust bootstrapping.** First-time clients still need a root signature.
  Liveness never substitutes for one.
- **Roll back returning clients.** `CheckRollback` runs before liveness is consulted and is
  unchanged. A returning client never accepts a version below its high-water mark.
- **Extend freshness past the ceiling.** `max-root-age` is checked against the root-signed
  timestamp, which the liveness signer cannot change.
- **Forge the liveness time.** T comes from Rekor's log, not from the document.
- **Affect v0.18.0 through v0.23.x clients.** They never fetch the document.
- **Do it quietly.** Every keyless signature lands in the public Rekor log under the pinned
  identity, so a monitor on that identity sees any signature made outside a `deploy.yml` run.

**Can:**

- **Freeze clients on an older root-signed index for up to `max-root-age` (30 days) instead of 7.**
  If the attacker also controls distribution, they can serve an older root-signed index plus a
  fresh liveness statement for it. That hides a yank or revocation published after that index:
  - from first-time clients, for any root-signed index younger than the ceiling;
  - from returning clients, only by holding back newer versions, because rollback protection
    still applies.

  This is the full cost of the design, and it applies only while the liveness path is compromised.
  Without that compromise, a distribution-only attacker is still bounded by 7 days, because they
  can't produce a fresh statement.
- **Deny service.** Publishing garbage liveness statements makes stale indexes fail with
  `registry.liveness_invalid` instead of `registry.index_stale`. Fresh root-signed indexes are
  unaffected, since liveness is never consulted for them.

**Response to compromise:** remove the `liveness` job (or disable `deploy.yml`) and fix repo access.
Clients fall back to the 7-day root bound within one `max-staleness` window, because no new
statements get logged. Then root re-sign. The ceiling bounds the residual exposure even if nobody
notices. No Conduit release is needed, because there is no key to rotate. Changing the pinned
identity (for example, renaming `deploy.yml`) does need a release, so the workflow path is frozen
once v0.24 ships.

This is TUF's timestamp role without the rest of TUF. A short-lived statement from a low-privilege
signer vouches for a long-lived one from a high-privilege signer, and the long-lived one carries its
own expiry (the ceiling).

## Alternatives considered

### (a1) The same detached document, signed by a low-privilege ed25519 key in an ungated Environment

This was the plan of record in `index-sign.yml`'s header: a new `registry-liveness` Environment
with branch policy `main` and no required reviewers, a `LIVENESS_SIGNING_KEY` secret, a new
compiled-in liveness anchor, and verification through the same ed25519/JCS code as `index.Verify`.

**Why it lost to keyless (D2):** it has the same trust domain with worse failure properties.
Anyone who can push to `main` can edit the workflow to print the secret. After that the key forges
statements **offline, forever, with no log**, until a Conduit release removes its anchor. That
release is weeks away, and old builds keep the anchor. It also needs a key-generation ceremony and a
custody decision for an ungated secret. Keyless has no exportable secret, every signature is
publicly logged, and response is "fix repo access". What a1 does better: signing doesn't depend on
Sigstore being up. That is cheap to give up, because a Sigstore outage shorter than the 7-day window
costs nothing, and every artifact install already depends on Sigstore verification.

### (b) A freshness signature added alongside the root signature on `index.json`

**Not achievable as stated.** Checked against `index.Verify`: refreshing the timestamp changes the
canonical payload, so the existing root entry fails `ed25519.Verify` and is skipped. "Alongside"
only holds if the root key also re-signs the new payload, which is just an unattended root key with
extra steps. Fixing the site build to accept freshness-only would make the deploy go green and leave
every first-time client with a false `registry.index_integrity`. It does help returning v0.18 to
v0.20 clients, whose persisted hash would match. But it trades away new users, CI and containers, the
population that matters most, so it loses.

### (c) A longer default staleness window plus a reminder

Raise `DefaultMaxStaleness` to around 30 days in a new release and keep the alarm. This is the cheapest
option and it cuts touches to monthly. **Why it lost:** it moves the anti-freeze bound from 7 to 30
days for every client on that release, against any attacker who controls distribution, with no compromise of
our signing path needed. D1 keeps that bound at 7 days unless the liveness signer is compromised.
D1 also lets us lengthen the ceiling later without touching the freeze bound. (c) can't. (c) still
needs a release, so it isn't faster to land either.

### (d) Future-dated root timestamps

Root-sign with `index.timestamp = now + N days`. `CheckStaleness` only checks `now − timestamp >
max`, so a future timestamp passes. This is the **only lever that reaches v0.18 to v0.20 clients**.
**Why it lost as a routine practice:** it is (c) applied to every client including old ones. It
makes the timestamp field a lie, and the staleness alarm already flags a future timestamp as
`MALFORMED`. It stays on the table only as an explicit, one-off break-glass. See the decision for
DeVaris below.

### (e) An unattended root key with a "timestamp-only" guard in the job

Use role=root on a schedule, and have the job refuse to sign if content changed. **Rejected:** the
guard runs in the same job, on the same runner, in the same trust domain as the root key. An
attacker who controls the job skips the guard. It defends against operator error, not adversaries,
and it gives the root key the widest blast radius of any option. It also needs the Environment gate
removed for the root key.

### (f) Adopt TUF properly (go-tuf: timestamp, snapshot, targets roles)

**Rejected for now:** it replaces the frozen R-1 trust model, adds a dependency, and forces every
client through a migration. D1 is the one TUF property we actually need, added without breaking R-1.

### (g) A separate `index-liveness.yml` that commits the files (the original D2)

The 2026-10-08 version of D2. **Not achievable without a ruleset change:** registry `main` requires
pull requests, and the only bypass actor is the deploy key in the gated `registry-signing`
Environment. Giving the liveness job that key puts it behind the approval gate, the problem this
design exists to remove. Adding a second, ungated bypass actor widens who can push to `main` without
review. Publishing from an unprotected side branch works but adds a branch whose integrity nobody
checks. Signing inside `deploy.yml` needs none of that, and it ties the statement to the exact bytes
being deployed.

## Client compatibility

| Client | Root ≤ 7 days old | Root 7–30 days old, valid liveness | Root > 30 days old | Liveness missing/broken |
| --- | --- | --- | --- | --- |
| ≤ v0.17.x | no registry install support | n/a | n/a | n/a |
| v0.18.0, v0.19.0 (`Verify` with connectors-only freshness hash) | accepts | `registry.index_stale` (today's behavior) | `registry.index_stale` | unaffected (never fetched) |
| v0.20.x to v0.23.x (`Verify` with content-subtree hash; released before this work) | accepts | `registry.index_stale` (today's behavior) | `registry.index_stale` | unaffected |
| v0.24+ (this design) | accepts, no liveness fetch | accepts, `freshness.source: "liveness"` | `registry.index_root_too_old` | falls back to `registry.index_stale` at 7 days |

**What changes for whom:**

- **Released clients never fetch liveness.** v0.18 through v0.23 accept and refuse exactly what they
  do today. Nothing published under this design changes their behavior, so there is no breaking
  change for them and nothing to migrate.
- **New clients accept more, never less.** A v0.24+ client accepts a root-signed index that is 7 to
  30 days old only when a fresh liveness statement (Rekor-logged within `max-staleness`) names that
  exact payload. Every index it accepts today it still accepts, and with the same checks.
- **Opt-out:** `install.max-root-age` equal to `install.max-staleness` turns liveness off and restores
  today's strict 7-day bound.
- **The trade-off:** if the liveness path is compromised (see Security analysis), the freeze bound
  for v0.24+ clients widens from 7 days to `max-root-age`, 30 days by default. Without that
  compromise it stays at 7 days. Content substitution is not possible in either case.

Every version from v0.18 on honors `--install.max-staleness`. Checked in the v0.18.0 and v0.19.0
sources, where `InstallFlags` embeds `conduit.Config` and passes `Install.MaxStaleness` to the
verifier, and on `main` the flag is listed in `conduit connectors install --help`. That is the
operator override for old clients.

### Weekly root re-sign until the oldest supported client reads liveness

Liveness removes the human only for clients that read it. **The root is re-signed at least every 7
days until the oldest supported Conduit minor reads liveness.** If liveness ships in v0.24, then
under the deprecation policy (announce, warn, remove, at least two minor versions) v0.24 becomes the
oldest supported minor with v0.26.0. The weekly cadence therefore holds until v0.26.0 ships. After
that, the root cadence relaxes to the 30-day ceiling, and v0.23-and-older clients get
`registry.index_stale` between day 7 and the next root re-sign. The fix for them is to upgrade. The
v0.24 and v0.25 release notes announce this. If liveness slips to a later minor, the end of the
weekly cadence moves with it, always two minors after the release that ships liveness.

The cadence needs a check that fails, not only an issue that opens. The registry repo adds one
scheduled, secret-free workflow:

```yaml
# .github/workflows/index-root-age.yml (ConduitIO/conduit-connector-registry)
name: index-root-age
on:
  schedule:
    - cron: '45 * * * *'   # hourly
  workflow_dispatch: {}
permissions:
  contents: read
concurrency:
  group: index-root-age
  cancel-in-progress: true
jobs:
  root-age:
    runs-on: ubuntu-latest
    timeout-minutes: 5
    steps:
      - name: Fail when the served root signature is more than 6 days old
        env:
          MAX_AGE_HOURS: '144'   # 6 days: one day of margin before the 7-day client refusal
          INDEX_URL: https://registry.conduitdata.io/index.json
        run: |
          set -euo pipefail
          # Fetch failures, a missing root entry or an unparsable timestamp fail the job too:
          # a check that cannot read the index has not shown it is fresh.
          curl --fail --silent --show-error --max-time 30 --retry 3 "$INDEX_URL" -o index.json
          python3 - <<'PY'
          import datetime as dt, json, os, sys
          d = json.load(open("index.json"))
          if not any(s.get("role") == "root" for s in d.get("signatures", [])):
              sys.exit("served index has no root-role signature entry")
          ts = dt.datetime.strptime(d["payload"]["index"]["timestamp"], "%Y-%m-%dT%H:%M:%SZ")
          ts = ts.replace(tzinfo=dt.timezone.utc)
          age = dt.datetime.now(dt.timezone.utc) - ts
          limit = dt.timedelta(hours=int(os.environ["MAX_AGE_HOURS"]))
          print(f"root timestamp {ts.isoformat()}, age {age}, limit {limit}")
          if age > limit:
              sys.exit(f"root signature is {age} old (> {limit}): dispatch index-sign.yml now")
          if age < -dt.timedelta(minutes=5):
              sys.exit("root timestamp is in the future")
          PY
```

Notes on the check:

- It reads the **served** index, the bytes clients get, not `index/index.json` on `main`. A re-sign
  that committed but did not deploy still fails it.
- It fails red, and GitHub mails the failure of a scheduled run to the person who last changed the
  workflow's cron. That is a second channel next to `index-staleness-alarm.yml`'s issue and
  `@`-mentions, which stay as they are.
- Its own runs do not count as repository activity. Root re-sign commits (at least weekly)
  keep the repo inside GitHub's 60-day inactivity window, which would otherwise disable it.
- When the weekly cadence ends (v0.26.0), `MAX_AGE_HOURS` moves to the ceiling minus 7 days, and the
  change is recorded in this doc's successor or the registry repo's README.

## Failure modes

| # | Failure | Effect | Detection | Handling |
| --- | --- | --- | --- | --- |
| 1 | Liveness job stops running (`deploy.yml` disabled, the 60-day inactivity rule, Actions outage) | v0.24+ clients fall back to the 7-day root bound | Alarm: served liveness `T` older than 48h | Re-enable/dispatch `deploy.yml`. Liveness commits nothing, so it does not keep the repo active. Root re-sign commits do: weekly until v0.26.0, then at least every 30 days, both inside the 60-day window. |
| 1a | Site build, a11y scan or Pages deploy fails while signing works | The fresh statement is never served. The previous one stays valid for up to 7 days. | `deploy.yml` red. Alarm at 48h. | Fix the site build. This couples liveness to the site build on purpose, so a statement is only ever served next to the index bytes it names. |
| 2 | Sigstore (Fulcio/Rekor) down at sign time | That day's statement is missing. The previous one is still valid for up to 7 days. | Job fails red. Alarm fires at 48h. | Next run retries. Only a Sigstore outage over 5 days reaches users. |
| 3 | CDN serves new `index.json` with old `liveness.json`, or the reverse | Digest mismatch. The statement is ignored. | Smoke check byte-compares both files. | Harmless: a just-re-signed index is fresh on its own. A stale index with a mismatched statement refuses as today. |
| 4 | Root re-sign lands while a `deploy.yml` run is in flight | That run signs and deploys the older index's statement. | Smoke check | No race on `main`: liveness commits nothing. `liveness` and `build` check out the same `github.sha`, so a statement always names the index it ships with. `deploy.yml`'s `pages-deploy` concurrency group queues the run the re-sign push triggers, which then deploys the new index with its own statement. |
| 5 | Liveness job vouches for an index the CDN isn't serving | Statement useless, not harmful (digest binding) | Smoke check | Fix the deploy. This is today's "repo ahead of served" case. |
| 6 | Root age passes the ceiling | v0.24+ get `registry.index_root_too_old` | Alarm: root age > ceiling − 7d → reminder issue | Root re-sign (human, gated), now roughly monthly instead of every 3 days. |
| 7 | Client clock skew | Same exposure as today's staleness check. T comes from Rekor, but `now` is local. | — | Unchanged. The `T ≥ index.timestamp − 5m` check tolerates signer-side skew. |
| 8 | Liveness document from a future schema version | Treated as absent → `registry.index_stale`, with an upgrade hint | — | Additive versioning. Never guess at an unknown shape (Invariant 6's spirit). |
| 9 | Malformed or huge liveness document or bundle | Bounded fetch refuses. Duplicate keys refuse. `registry.liveness_invalid`. | Fuzz targets on the parser (implementation requirement) | Fail closed. |
| 10 | Mirror or custom `--index-url` with no liveness files | Clients behave as today | — | By design. Mirrors can copy both files. |
| 11 | Pinned identity changes (`deploy.yml` renamed or moved) | Every v0.24+ client rejects new statements until upgraded | CI test pinning the identity string against the registry workflow path | Freeze the workflow path. A change follows OQ2-style overlap: compile in both identities for the retention window. |
| 12 | Crash between fetch and `SaveState` | Nothing persisted, same as today | — | Unchanged. `SaveState` is atomic (Invariant 5) and runs only after acceptance. |

## Upgrade and rollback

- **Order of rollout:** the registry side ships first. Publishing `liveness.json` is invisible to
  v0.18 to v0.23 clients, which never request it. The site build ignores it. The smoke check gains a
  byte-compare. Then Conduit v0.24 ships the client branch.
- **Client upgrade:** no state migration. `index-state.json` is unchanged in format and meaning.
- **Client downgrade (v0.24 → v0.23):** the client loses liveness and gets today's 7-day behavior.
  The state file stays readable.
- **Server rollback:** stop publishing liveness (remove the `liveness` job from `deploy.yml`).
  v0.24+ clients get today's behavior within one `max-staleness` window. No client breaks.
- **Opt-out for operators:** `install.max-root-age` equal to `install.max-staleness`.

## Observability and runbook

- **Client:** an info-level line whenever liveness is used (`index version 13 root-signed
  2026-10-07T05:30:44Z, fresh by liveness statement logged 2026-10-11T03:10:02Z, rekor entry …`).
  `--json` carries `index.freshness`. The three error codes above are distinct, so "stale",
  "tampered statement" and "operator owes a re-sign" can't be confused.
- **Registry, `index-staleness-alarm.yml` reworked:**
  - **Anomaly (actionable):** the served liveness statement's T is older than 48h, or its digest
    doesn't match the served index.
  - **Reminder (periodic, roughly monthly):** root age is past `max-root-age − 7d`.
  - **Old-client cliff:** keep the current 72h root-age alarm, and add the failing
    `index-root-age.yml` check at 6 days, until v0.26.0 ships and the weekly root cadence ends (see
    [Weekly root re-sign](#weekly-root-re-sign-until-the-oldest-supported-client-reads-liveness)).
- **Optional follow-up:** a Rekor search on the pinned identity that flags any entry outside the
  scheduled window.
- **Runbook:** `docs/operations/registry-index-freshness.md` (added in this PR) covers today's
  symptom → diagnosis → remediation. The implementation PRs add the `liveness_invalid` and
  `index_root_too_old` entries.

## Immediate stopgap for the 2026-10-14T05:30:44Z expiry

Kept for the record. Items 1, 2 and 4 happened in October. The current stopgap is the weekly root
re-sign plus the `index-root-age.yml` check above. None of this needs the root key unattended.

1. **Root re-sign no later than 2026-10-12T05:30Z**, which leaves 48h of margin. Dispatch
   `index-sign.yml` (role `root`), approve at `registry-signing`, then confirm the served
   `index.json` shows version 14 and a new timestamp. The alarm will open its issue on the
   2026-10-10 12:30 UTC run (about 79h old). Don't wait for it.
2. **Make the alarm reach a person, not a timeline** (decided 2026-10-08, implemented in the
   registry repo). Issue #33 collected daily alarm comments for
   about 25 days while installs were broken. A comment on an issue the maintainer is subscribed to evidently doesn't get
   read. A small, secret-free registry-repo change:
   - put the absolute expiry time (`stale at 2026-10-14T05:30:44Z`) in the issue title;
   - assign the issue and `@`-mention the maintainer when it opens;
   - post a second `@`-mention when age reaches 120h (48h before the cliff);
   - post a third at 168h ("installs are failing now").

   Assignment and mentions trigger email and mobile notifications. Plain comments don't.
3. **An out-of-GitHub reminder:** a recurring 5-day calendar entry for the root re-sign until
   liveness ships. It's crude, but it doesn't depend on reading GitHub notifications.
4. **User workaround (documented in the runbook):** `--install.max-staleness=336h` lets an
   operator knowingly accept an index up to 14 days old during an outage.

## Premise checks before build

These are claims about external systems. Per CLAUDE.md they are run against a real server and the
results are cited here before implementation starts.

| # | Premise | Status | How to verify |
| --- | --- | --- | --- |
| P1 | Registry `main` accepts pushes only through PRs or the gated deploy key, so liveness cannot be committed | **Verified 2026-12-06** | `gh api repos/ConduitIO/conduit-connector-registry/rulesets/25118147`: rules `deletion, non_fast_forward, pull_request, required_status_checks`, one bypass actor `DeployKey` (`always`) |
| P2 | `github-pages` Environment has a branch policy and no required reviewers, so `deploy.yml` never parks for approval | **Verified 2026-12-06** | `gh api repos/ConduitIO/conduit-connector-registry/environments`: `github-pages rules=branch_policy`; `registry-signing rules=required_reviewers,branch_policy` |
| P1b | `deploy.yml` grants `id-token: write` only to the `deploy` job; the workflow default is `contents: read` | **Verified 2026-12-07** | `gh api 'repos/ConduitIO/conduit-connector-registry/contents/.github/workflows/deploy.yml?ref=38c7dc63f72bd08ebdbdf706e22e43f7b65956fb'`: top-level `permissions: contents: read`; `jobs.deploy.permissions: pages: write, id-token: write`; `build` and `smoke` declare none |
| P3 | The embedded Sigstore trusted root (`pkg/registry/trust/trustroot/sigstore-trusted-root.json`) lists only the Rekor v1 log (`https://rekor.sigstore.dev`) | **Verified 2026-12-06** (read from the file on `main`) | `jq '.tlogs[].baseUrl' pkg/registry/trust/trustroot/sigstore-trusted-root.json` |
| P4 | A pinned cosign version and flags, run keylessly in GitHub Actions, produce a protobuf Sigstore bundle with a **Rekor v1 tlog entry carrying a non-zero `integratedTime`**, and that bundle verifies against the embedded trusted root with the pinned identity | **UNVERIFIED** | See below |
| P5 | sigstore-go (the version in `go.mod`) reports that integrated time in `VerificationResult.VerifiedTimestamps` when the verifier is built with `WithTransparencyLog(1), WithObserverTimestamps(1)`, as `newSigstoreVerifier` does | **UNVERIFIED** | Unit test in the implementation PR against the P4 bundle, committed as test data |

P4 matters because cosign v3 can default to Rekor v2 through a signing config. A Rekor v2 entry has
no integrated time, and the embedded root has no Rekor v2 key. Such a bundle would fail
verification, or verify with no usable T. Run this in a throwaway workflow on a branch of the
registry repo, with `permissions: id-token: write` (the SAN will name that branch, which is fine
for this check):

```bash
# cosign v2.6.x: protobuf bundle, Rekor v1, keyless via the Actions OIDC token.
cosign version
echo '{"type":"conduit-registry-liveness","version":1}' > liveness.json
cosign sign-blob --yes --new-bundle-format \
  --bundle liveness.json.sigstore.json liveness.json

# The tlog entry must be Rekor v1 with a non-zero integrated time.
jq '.verificationMaterial.tlogEntries[0] | {logIndex, integratedTime, kindVersion}' \
  liveness.json.sigstore.json

# It must verify against Conduit's embedded trusted root, not cosign's TUF copy.
curl -fsSLo trusted-root.json \
  https://raw.githubusercontent.com/ConduitIO/conduit/main/pkg/registry/trust/trustroot/sigstore-trusted-root.json
cosign verify-blob --new-bundle-format --bundle liveness.json.sigstore.json \
  --trusted-root trusted-root.json \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp '^https://github\.com/ConduitIO/conduit-connector-registry/\.github/workflows/[^@]+@refs/heads/.+$' \
  liveness.json
```

Pass: `integratedTime` is a Unix time within a minute of the run, and `verify-blob` prints
`Verified OK`. Record the cosign version, the command output and the run URL in this table, and pin
that cosign version in `deploy.yml`. If it fails with cosign v2.6.x, the alternatives are, in order:
cosign v3 with an explicit Rekor v1 signing config; adding the Rekor v2 log and a timestamp
authority to the embedded root, which is a trust-root change and needs its own review. Implementation
does not start while P4 is UNVERIFIED.

## Implementation plan and estimate

Target: **v0.24.** Registry side first, then the client.

| Repo | Change | Tier | Estimate |
| --- | --- | --- | --- |
| `conduit-connector-registry` | P4 premise run, results recorded here | — | 0.25d |
| `conduit-connector-registry` | `cmd/index-liveness` verifier/writer, tests | per its CODEOWNERS | 0.5d |
| `conduit-connector-registry` | `deploy.yml`: `liveness` job with its own `id-token: write`, artifact into `dist/`, smoke byte-compare | per its CODEOWNERS | 0.5d |
| `conduit-connector-registry` | `index-root-age.yml` (6-day failing check), alarm rework (liveness `T` > 48h, root age > ceiling − 7d), CI test pinning `deploy.yml`'s path to the identity in Conduit | per its CODEOWNERS | 0.5d |
| `conduit` | `pkg/registry/index/liveness.go`: parse, `CheckNoDuplicateKeys`, type/version, digest and version binding; fuzz target | Tier 1 | 0.5d |
| `conduit` | `trust`: verify a blob with the pinned identity and return the Rekor-observed time; the compiled-in identity, checked by `ValidateIdentityPattern` | Tier 1 | 0.5d |
| `conduit` | `TrustedVerifier.VerifyIndex` branch, a liveness fetcher (bounded, same directory as `--index-url`), `registry.liveness_invalid`, `registry.index_root_too_old`, `install.max-root-age`, wiring in `connectors install`, `processor-plugins install`, `connectors audit`, `connectors bundle`, and `index.freshness` in `--json` | Tier 1 | 1.5d |
| `conduit` | Tests: every D3 check (wrong digest, wrong version, wrong identity, PR-ref identity, T too old, T before index timestamp, root past ceiling, oversized document, duplicate keys, schema too new); expiry and rollover (root re-sign mid-window, liveness for the previous index ignored); a stale index with absent, unreachable or invalid liveness refused fail-closed; e2e on `VirtualSigstore` | Tier 1 | 1.0d |
| `conduit` | Docs: runbook entries, `llms.txt`/`llms-full.txt`, `conduit.io` docs, changelog | Tier 1 (same PR) | 0.5d |
| | **Total, before review rounds** | | **~5.75d** |

Tier 1 review with fresh-context sessions has taken two to three rounds on comparable registry trust
changes, so plan on roughly 7 to 8 working days end to end. That is why this is not in v0.23.

**Later:** decide on retiring the in-band freshness role (D5).

## Revision 2026-12-07

Approved by DeVaris on 2026-12-07 ("2921 go"), as a revision of the design, not as a build. The
2026-10-08 decision targeted v0.21, and nothing was built. A 2026-12-06 scope check found:

- **The original D2 could not work.** It committed the liveness files to registry `main` from an
  ungated workflow, but `main` accepts only PRs and the gated deploy key (P1). D2 now signs inside
  `deploy.yml` and ships in the Pages artifact. No commit, and no ruleset, Environment or key change.
- **The Sigstore bundle shape was assumed, not checked.** The embedded root knows only Rekor v1
  (P3). The cosign version and flags must be fixed by a real run before build (P4, UNVERIFIED).
- **The weekly cadence end had passed.** "Until v0.22.0" assumed v0.21 clients read liveness. They
  do not. The cadence now holds until the oldest supported minor reads liveness: v0.26.0 if liveness
  ships in v0.24. A failing check at 6 days (`index-root-age.yml`) backs it.
- **Estimate:** about 5.75 days of work before review rounds, so v0.24, not v0.23.
- **Permissions (corrected in review, 2026-12-07).** An earlier draft of this revision said
  `deploy.yml` grants `id-token: write` to every job. It does not: the grant is already job-level, on
  `deploy` only (P1b). The design adds the grant to `liveness` and changes nothing else.

Unchanged: D1, D3 to D5, the 30-day `max-root-age` default, no future-dated root timestamps.

## Decision (DeVaris, 2026-10-08)

Superseded in part by [Revision 2026-12-07](#revision-2026-12-07). Three items below no longer
hold: the ungated scheduled liveness workflow (the original D2, replaced by a `liveness` job inside
`deploy.yml`), the v0.21 client target (now v0.24), and the end of the weekly root re-sign at
v0.22.0 (now v0.26.0, if liveness ships in v0.24). They are kept as the record of what was approved
on 2026-10-08, not as current decisions.

- **Approved:** the keyless `liveness.json` design as recommended (D1–D5), including the ungated,
  secret-free scheduled liveness workflow (_superseded: see D2_). The client change targets **v0.21**
(_superseded: v0.24_).
- **`install.max-root-age` default: 30 days.**
- **No future-dated root timestamps**, not even as a break-glass.
- _Superseded: weekly root re-sign now holds until v0.26.0, see the revision._ **Weekly human root
  re-sign continues until v0.22.0 ships**, for v0.18 to v0.20 clients. The
  v0.21 release notes announce that. After v0.22.0 the root cadence relaxes to the 30-day ceiling.
  From then on, v0.18 to v0.20 clients get `registry.index_stale` between day 7 and the next root
  re-sign, and the fix is to upgrade to v0.21 or later.
- **Alarm fix now**, in `ConduitIO/conduit-connector-registry`. The staleness alarm assigns and
  `@`-mentions the maintainer, puts the absolute expiry time in the issue title, and escalates at
  120h and 168h since the last root signature.

The open questions below are kept for the record. They are resolved as stated above.

## Decisions that were needed from DeVaris

1. **Approve an ungated, scheduled workflow that can extend liveness.** This is the custody decision
   `index-sign.yml`'s header defers. With keyless signing it holds no secret, and its worst case is
   the bounded freeze described above.
2. **`install.max-root-age` default: 30 days?** Shorter means less exposure under compromise and
   more root re-signs. 30 days matches the site build's existing staleness limit. 90 days would mean
   four re-signs a year.
3. **How long to keep the weekly root cadence for v0.18 to v0.20 clients after v0.21 ships.**
   Recommendation was v0.23.0 (two minors). **Decided: until v0.22.0.** After that, old
   clients get `registry.index_stale` between day 7 and the next monthly re-sign, and the fix is to
   upgrade.
4. **Allow future-dated root timestamps as a break-glass?** For example, before a planned absence:
   at most +7 days, a recorded decision each time, and the alarm taught to accept it. Recommendation:
   no, unless an absence actually makes the weekly re-sign impossible.

## Related

- `docs/design-documents/20260714-connector-registry-index-schema.md`: R-1 trust model, OQ1/OQ2/OQ3.
- `docs/design-documents/20260727-registry-processor-artifacts.md`: D4, the content subtree hash.
- `docs/design-documents/20260713-connector-registry-mvp.md`
- `pkg/registry/index/verify.go`, `pkg/registry/trustverifier.go`, `pkg/registry/trust/sigstore.go`
- `ConduitIO/conduit-connector-registry`: `index-sign.yml` (header), `index-staleness-alarm.yml`,
  `deploy.yml`, `web/src/lib/verifyIndex.ts`, issue #33, PR #28.
