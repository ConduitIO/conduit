# Secrets at rest

> Drift status (2026-12-03): major — see "Drift check (2026-12-03)" at the end.

## Summary

Stop persisting the expanded value of a `${VAR}` reference. Conduit keeps the
reference itself (`${VAR}`) in the stored pipeline config and resolves it from
the environment each time the pipeline is provisioned. Nothing secret is ever
written to badger, SQLite, Postgres, or their backups. API redaction of secret
values (v0.20.1) is unchanged.

## Context

Pipeline config authors write secrets as environment references:

```yaml
settings:
  aws.secret: ${TEST_PARSER_AWS_SECRET}
```

Today the YAML parser expands every scalar with `os.ExpandEnv`
(`pkg/provisioning/config/yaml/hooks.go`), so the _expanded_ secret is what the
provisioner persists. A database backup therefore contains the secret in
plaintext, and anyone with read access to the store sees it.

The v0.20.1 redaction work redacts secret _values_ over the API (`"***"`), but
that is presentation-only: the plaintext is still on disk.

External secret stores (Vault, KMS, Kubernetes) are explicitly out of scope for
v0.21 and are the natural v0.22 continuation — the reference stored here is
exactly what a later store resolves.

## Constraints

- **No behaviour change for `${VAR}` users.** A config that references an env
  var must keep working, and the resolved value must be what reaches the
  connector.
- **Stored-format change.** Existing databases hold the expanded value. There
  must be a migration or a documented re-provision path.
- **API redaction is preserved.** `"***"` behaviour from v0.20.1 must not
  regress.
- **Downgrade.** A binary from before this change must have a defined, non-catastrophic
  view of the new stored form.
- **No key management.** Encryption would introduce a key, its storage, rotation
  and recovery — a large security surface. The design should avoid it unless it
  is genuinely required.

## Alternatives

### A. Store the reference, resolve at runtime (chosen)

Persist `${VAR}` unexpanded. The provisioner resolves it against the process
environment when the pipeline is loaded, and stores _only_ the reference.

- A connector never sees `${VAR}`; it sees the resolved value.
- No key, no encryption, no rotation.
- The reference is the exact input a future external-store resolver consumes.

Loses: a value that is set in the environment at _creation_ time but not at
_restart_ time now fails at restart (it previously "worked" by accident because
the expanded value was persisted). This is correct — a secret that is no longer
present should fail loudly, not silently reuse a stale copy.

### B. Store encrypted with a local key

Encrypt the expanded value with a key Conduit manages (a per-install key, or a
key from the environment).

- The secret survives an env var disappearing, at the cost of key management.
- Introduces: key generation, storage, rotation, loss recovery, and a
  compromise path. Every one of those is a new failure mode with no v0.21 use
  case that needs it.

Rejected: it adds the full key-management surface to avoid the (correct) "secret
rotated away" failure, and it is superseded by external secret stores in v0.22.

### C. Keep expanding, mark values sensitive

Keep persisting the expanded value but tag it, and redact everywhere.

Rejected: the plaintext is still on disk and in backups — this does not solve
the problem the lane exists to solve, it only hides it better.

## Decision

Persist the raw `${VAR}` reference. Resolution happens at provision time against
the current environment. A pipeline whose referenced variable is missing fails
to provision with a stable error naming the variable and the config path, and
nothing is written to the store.

## Failure modes

- **Missing env var at start.** Provisioning fails with a new stable code
  (`config.env_var_missing`), naming the variable and the connector/DLQ path.
  The pipeline stays in its previous state; the error is machine-actionable.
- **Rotated secret.** The next provision reads the new value from the
  environment. No restart of anything beyond the provision cycle is needed;
  a long-running pipeline keeps the value it resolved at its last provision
  until it is re-provisioned (documented).
- **Downgrade.** A pre-change binary reads `${VAR}` literally and passes it to
  the connector. This is caught by a stored-format version: the pipeline config
  carries the new version marker, and an older binary refuses to load it with a
  "config written by a newer Conduit" error rather than sending `${VAR}` to a
  connector. The classic engine already has this version gate; the design
  reuses it.
- **A value that is itself the literal `${VAR}`.** An author who wants the
  literal string escapes it (documented escape sequence, e.g. `$${VAR}`), so a
  stored `${VAR}` is unambiguously a reference.
- **Reference in a non-secret field.** Expansion currently applies to every
  scalar. Keeping that behaviour means a reference can appear anywhere; that is
  acceptable because it is a reference, not a secret, and is resolved the same
  way.

## Upgrade / rollback

- **Upgrade.** Existing stored configs hold the expanded value. The migration
  cannot recover the original reference from an expanded value (the expansion
  is one-way), so the migration is: on upgrade, existing pipelines keep working
  from their already-expanded config, and newly provisioned (or re-provisioned)
  pipelines store references. Operators with existing secrets are directed to
  re-provision once (re-run the config with the `${VAR}` form) so the plaintext
  leaves the store; the release note and docs carry this step.
- **Rollback.** Because the stored-format version is bumped, rolling back to the
  previous binary refuses to load the new format (fail-closed), matching the
  existing version-gate behaviour. Re-provisioning with the old binary is the
  documented downgrade path.

## Observability

- The provision error names the missing variable and the config path, with a
  stable code — no guessing, no partial writes.
- Debug log at provision time records _that_ a reference was resolved (subject
  path), never the resolved value.

## Related

- #2988 (the issue), #3018 (the lane). v0.20.1 redaction: #2926.
- External secret stores (Vault/KMS/Kubernetes): v0.22, out of scope here.

## Drift check (2026-12-03)

Status: major

Checked against `origin/main` at `160fdf6f` (conduit). Re-checked against `7823a228` (after #3521 merged,
2026-12-03 22:08 UTC); the cited lines in `pkg/connector/source.go` were re-read at that SHA. Method: `git grep`/`git show` on that SHA and on the
tags `v0.20.2`, `v0.20.7`, plus `gh` reads of the PRs and issues cited. Nothing was executed against a
running Conduit, database or external system. This doc has no external-system premise (no KMS, keyring,
file-mode or server claim), so there was nothing of that kind to run; every verdict below is from code and
PR text, and the items I could not run are listed under UNVERIFIED.

### Relationship to `20261014-secrets-at-rest.md`

Two designs for one lane (#3018, #2988), written two days apart, and they conflict. 1016 does not mention
1014 and 1014 was never marked superseded. No doc or ADR links 1014; the only things tied to it are PR #3055
(its merge), the v0.20.2 downgrade guard (#3062) and the open PR #3128 (`SettingRefs` field plus
`pkg/secretref`, inert, last updated 2026-11-25).

| Point | 1014 (#3055) | 1016 (#3178) | Shipped on main |
| --- | --- | --- | --- |
| Stored form | new `SettingRefs` map beside `Settings` | `${VAR}` kept as text | `${VAR}` text in `Settings`; no `SettingRefs` anywhere in `pkg/` |
| Resolve point | at point of use, in `pkg/secretref` | "at provision time" | at connector/processor configure, `pkg/foundation/env` |
| Unset variable | warn in v0.21, strict in v0.23, `secretref.env_unset` | fail, `config.env_var_missing`, nothing stored | error `config.env_var_missing` at configure (`env.go:61`); pipeline degrades; record is already stored |
| Existing databases | automatic reconcile, `LastActiveConfig` rewritten | keep working, operator re-provisions | reconcile rewrites `Config` on start; see item 5 |
| Downgrade | no marker; v0.20.2 guard on `SettingRefs` (D9, approved) | "stored-format version, classic engine already has this gate" | guard exists in v0.20.2+ but keys on `SettingRefs`, which nothing writes |

Which governs: 1016, de facto. PR #3180 (merged 2026-10-16, "Implements ... `20261016-secrets-at-rest.md`")
is what v0.21.0 shipped, and ADR `20261021-deny-by-default-settings-and-outbound-access.md` and
`20261118-unified-connector-force-delete-semantics.md` cite 1016, not 1014. But 1016 is itself overtaken by
the ADR of 2026-10-21, which added the `env.allow` allowlist the doc does not mention. 1016 does not depend
on any 1014 decision. 1014 is orphaned: its design (field, `Resolve`, `KeepSettingRefs`, strict flag) was
not built, and only its downgrade guard shipped. Recommend marking 1014 "superseded by 1016 and ADR
20261021" in a separate change; I did not edit it.

### Changed premises

1. **Premise: the parser expands every scalar with `os.ExpandEnv` (`hooks.go`). Changed.**
   `envDecoderHook` is now a no-op (`pkg/provisioning/config/yaml/hooks.go:21-30`), after #3180 and
   f3e76d7c; `os.ExpandEnv`/`os.Expand` appear nowhere in non-test code. The comment at `parser.go:268`
   ("replace environment variables with their values") is stale. Consequence: nothing is expanded at parse
   time, including `id`, `plugin` and other structural fields, which 1014 said keep expanding. Verdict: needs
   amendment. Text: "The parser never expands. A `${VAR}` or `$VAR` anywhere is stored as written and
   expanded only by `env.ResolveSettings` when a connector or processor is configured; in structural fields
   it is a literal."

2. **Decision: resolve at provision time; missing variable fails provisioning and writes nothing. Changed.**
   Resolution moved to configure/open (`pkg/connector/source.go:1313`, `destination.go:416`,
   `pkg/processor/runnable_processor.go:62`, lifecycle events through `resolveEventSettings`,
   `pkg/connector/settings.go:110-116`). A missing variable degrades the pipeline at start; the record is
   stored regardless. A rotated secret is read at the next connector open, not at the next provision. DLQ
   goes through the same path (`pkg/lifecycle/service.go:1134`, `pkg/lifecycle-poc/service.go:1821`);
   the shared DLQ (#3508) kept it. Verdict: needs amendment of Decision, Failure modes and Observability.
   Text: "Settings keep the reference. The engine resolves it when the plugin is configured. An unset allowed
   variable is `config.env_var_missing` at that point and the pipeline degrades; the stored record is
   unchanged. A long-running pipeline keeps the value it resolved at its last start."

3. **Not in the doc: the `env.allow` allowlist. Added by ADR 20261021.** Only names in `env.allow` expand
   (default none); other references are `config.env_var_not_allowed`, malformed ones
   `config.env_ref_malformed` (`pkg/foundation/env/env.go`, `docs/operations/env-allowlist.md`). This is why
   the API can carry references safely, which 1014 solved by banning them. It also changes "no behaviour
   change for `${VAR}` users" (Constraints): upgrading requires listing every variable. Verdict: needs
   amendment; add the allowlist to Constraints and Decision.

4. **Premise: escape is `$${VAR}`. Holds in effect, mechanism changed.** `$$` is collapsed once at resolve time
   (`env.CollapseEscapes`), not by the YAML hook (f3e76d7c, #3305). Verdict: holds; reword.

5. **Premise: downgrade is caught by a stored-format version marker and "the classic engine already has this
   version gate". False, and it was never true.** No such marker exists (grep for format/version gates finds
   only the registry bundle at `pkg/registry/bundle.go:482`), and 1014 states "There is no format marker in
   the database". What shipped is the v0.20.2 guard (`v0.20.2:pkg/lifecycle/settingrefs.go`,
   `CheckSettingRefs`), which refuses a pipeline only when a stored record carries a non-empty `SettingRefs`.
   Main never writes `SettingRefs`, so the guard never fires on v0.21+ data. A v0.20.x binary reads
   `${DB_PASSWORD}` as a literal value; the heal depends on its reconcile succeeding and `pipelines.path`
   being mounted, otherwise the connector is configured with the literal text, or, for an optional
   credential, falls back to the default chain (the failure 1014 documented for D9). `docs/releases/v0.21.0.md`
   has no downgrade entry (grep for "downgrade" finds none). Verdict: must be redesigned for this section.
   This is a fail-open at a decision point (CLAUDE.md, "Fail closed at decision points"), not a
   documentation matter. Proposed amendment: write a downgrade marker the existing guard already
   understands. Revive PR #3128 reduced to the `SettingRefs` field and the `connector.Store.PrepareSet` copy
   (the whitelist copy drops the field silently without it), drop its `pkg/secretref` resolver as superseded,
   and have the connector, processor and pipeline services populate `SettingRefs` as a function of
   `Settings` (key to template, for every value `env.IsReference`-style grammar treats as a reference),
   leaving `Settings` as the resolved source. v0.20.2+ then refuses those records with its coded cause.
   Key name stays frozen per #3062.
   Coverage limit, stated in the amendment and the release notes: the `SettingRefs` marker protects only
   downgrades to v0.20.2 or later. `git ls-tree -r v0.20.0` and `v0.20.1` contain no `settingrefs` file and
   `git grep SettingRefs` finds nothing under `pkg/` at either tag, while `v0.20.2` has the guard, so v0.20.0
   and v0.20.1 have no guard (tags present, checked 2026-12-03). The release notes must name v0.20.2 as the
   minimum safe downgrade target.

6. **Upgrade: "operators re-provision once so the plaintext leaves the store". Wrong, and the gap is
   deterministic.** Reconcile on every start re-parses the file; the file now yields `${VAR}`, the stored
   value is the old plaintext, the diff emits an update, and `Config` is rewritten. `LastActiveConfig` is
   copied from `Config` only when a lifecycle event fires at start (`pkg/connector/source.go:360-367` at
   origin/main `7823a228`: `triggerLifecycleEvent` at 360, `if lifecycleEventTriggered` at 365,
   `LastActiveConfig = Config` at 367). A pipeline that is stopped or degraded after the upgrade never reaches
   those lines, so its `LastActiveConfig` keeps the old plaintext indefinitely. This follows from the code
   and does not depend on the item 7 repro. Verdict: needs amendment, and it is a fix-or-fail-closed item,
   not a deferral. API-created values predate this design and are not a new gap introduced by it. The
   physical residue in old store bytes and in pre-upgrade backups is covered by DeVaris's written 1014 D6
   decision (no scrub tooling, rotate secrets); cite it as that and nothing broader, it does not cover live
   `LastActiveConfig` records.

   REQUIRED AMENDMENT (PR F becomes unconditional and Tier 1). On upgrade, before any pipeline starts, a
   store migration rewrites each connector record whose `Config` holds an allowed `${VAR}` reference while
   `LastActiveConfig` holds a non-reference for the same key:
   - If the reference resolves (through the same `env.ResolveSettings` path, respecting `env.allow`) to a
     value equal to the stored plaintext, set `LastActiveConfig.Settings[key]` to the reference text.
   - If it does not equal the stored plaintext, or the reference cannot be resolved (unset, not allowed,
     malformed), the migration does not guess. It refuses to start that pipeline with a coded error,
     proposed `store.plaintext_secret_unmigrated`, naming connector id, setting path and a suggested fix
     (for example "set VAR to the current value, or add VAR to env.allow, then restart"). No pipeline that
     has an unmigrated connector starts (fail closed).
   - Crash safety: one store transaction per connector record via the store's transactional API (no
     write-then-rename on a single record); idempotent; a migration-complete marker is written in the same
     transaction as the last record. A kill at any instant leaves each record either fully old or fully new,
     and the next start resumes. Invariant 5.
   - Guards are marked `// guard: <name> tests=<regexp>` per CLAUDE.md, with the tests below as the named
     tests. Tests that must fail without the migration:
     `TestSecretsMigration_StoppedPipelineLastActiveConfigScrubbed` (upgrade test: store populated as a
     v0.20.x would, with a canary plaintext, pipeline stopped, upgrade, byte-scan the store for the canary in
     `LastActiveConfig`, with a positive control that the scan finds it before migration),
     `TestSecretsMigration_SIGKILLMidRewrite` (in `tests/chaos`, `kill -9` between and within record
     rewrites on badger, SQLite and Postgres) and `TestSecretsMigration_UnresolvableRefusesStart`.
   - Both engines (`pkg/lifecycle`, `pkg/lifecycle-poc`) run the migration on their startup path.

7. **Not in the doc: pre-upgrade plaintext meets the new resolver.** A stored expanded secret that contains `$`
   (for example `pa$word`) is now run through `env.ResolveSettings` in lifecycle events and `Open`, where
   `$word` is refused as `config.env_var_not_allowed`. `env-allowlist.md` says isolated or trailing `$`
   keeps working; it does not cover `$name` inside an old plaintext. UNVERIFIED (not run). If confirmed, a
   pipeline whose secret contained `$name` fails to start after upgrade until reconcile rewrites it.

8. **Premise: API redaction `"***"` unchanged (#2926). Holds.** `pkg/http/api/toproto/connector.go:62`
   redacts every value. The stored `${VAR}` text is never returned.

9. **Test claims.** 1016 names none; 1014's merge gates (canary scan per backend, upgrade/downgrade against
   v0.20.x binaries, SIGKILL mid-migration) do not exist on main (no store-byte scan found; the only
   `tests/` hits for `${...}` are migrate and debezium fixtures). The #3180 body lists them as "Not yet
   done" and #3018 was closed 2026-11-17 as complete, "verified against merged PRs and the code on main".
   That closure is not supported for these items. "Nothing secret is ever written to badger, SQLite,
   Postgres" (Summary) is therefore asserted, not proven.

### Changes that do not affect this doc

Checked, no impact: arch-v2 shared DLQ (#3508; still `connectors.Create` with `DLQ.Settings`, same
resolver), durable state commits (#3485), source ack byte cap (#3471), bounded processor teardown (#3483),
recovery bound (#3521, merged as `7823a228`: `pkg/lifecycle/recoverytrack/tracker.go`, key
`pipelines.error-recovery.max-same-record-retries`, default -1 = off, refused values 0 and below -1 at
`pkg/conduit/config.go:799-800`; it degrades a pipeline with `pipeline.record_recovery_exhausted` and touches
no stored config, so no effect here), engine-fatal closed list (#3486; #3487, `processor.timeout`, is still open and also unrelated), kcmigrate `--accept-gaps`
(#3506; the migrator emits `${VAR}` references via `pkg/kcmigrate/emit/kinds.go:409`, which depend on the
allowlist, not on this doc), protocol v2 deprecation (#3505), classic-engine schedule. The classic-engine
deletion (v0.25) means `pkg/lifecycle` and `pkg/lifecycle-poc` both carry the guard today and the marker work
must cover both until then. The ambient-credentials and standalone-plugin-env designs shipped: 1014's
"plugins inherit the host environment, tracked separately" is stale
(`docs/operations/standalone-plugin-environment.md`), and the `CONDUIT_SECRET_*` resolver is unrelated.
Shipped since: connector delete with unresolvable settings is refused with
`connector.delete_hook_unresolvable` plus a `force` option (`pkg/connector/delete_force.go:67`; #3058 closed
2026-11-19), which replaces 1014's strict-mode delete preflight.

### 1014 premises that drifted (list only, 1014 not edited)

- Parser expands everything and ids/plugin keep expansion: no expansion anywhere now.
- `KeepSettingRefs`, `SettingRefs`, `pkg/secretref`: not built (only inert PR #3128).
- Unset variable warns in v0.21, strict in v0.23, `secretref.env_unset`: shipped as an error,
  `config.env_var_missing`; no `--secrets.strict-env`.
- "References never travel over the API": allowlisted references are accepted from the API.
- "Plugin environment restriction is separate": shipped.
- Strict delete preflight and #3058: replaced by `connector.delete_hook_unresolvable` and force delete.
- `conduit-commons` v0.8.0 / protocol v0.10.0 have no `sensitive` marker: stale versions (commons is v0.14.0);
  #2566 is still open, so the conclusion likely holds. Not rechecked against the module sources.
- `pipelines deploy|apply` expand client-side: the parser no longer expands, so the CLI most likely sends
  references to the engine now. UNVERIFIED.
- The v0.20.2 guard (D9) is dead against the shipped form (item 5).

### Overall verdict

The core decision holds and shipped: keep the reference, no encryption, no key management, redaction
unchanged. The doc as written does not describe the system: resolution point, failure behaviour, allowlist and
migration need amendment (items 1-4, 6). The downgrade section must be redesigned (item 5): its premise is
false, the shipped guard is inert, and it covers only v0.20.2 and later. Item 6 is a deterministic exposure
gap, not a contingent one: plaintext stays in `LastActiveConfig` of every stopped or degraded pipeline after
the upgrade, and the doc's "re-provision once" does not fix it. It is closed by the required amendment (the
fail-closed store migration, PR F, Tier 1), not by deferral. Only the `$name`-inside-old-plaintext case
(item 7) stays contingent. No external-secret-store claim is made, so v0.22 scope is unaffected. No
SettingRefs decision should be taken from 1014 without a superseding ADR, since 1014 and the code disagree.

### UNVERIFIED

- Behaviour of v0.20.x/v0.20.7 reading stored `${VAR}` (code read, no binary run, no failed-reconcile case).
- Whether `$name` inside pre-upgrade plaintext fails after upgrade (item 7).
- That no path persists a resolved value (no canary scan exists to cite; I did not run one).
- Whether `pipelines deploy|apply` now sends references unexpanded.
- Nothing about the stopped-pipeline `LastActiveConfig` plaintext is unverified as a code fact (item 6, read
  at `7823a228`); only that no canary scan has been run on a real store to show the bytes.
- `conduit-commons`/protocol sensitive-marker status at current versions.

## Effort estimate (2026-12-03)

Model: X days of build per PR plus 0.5 day per review round; 2-4 rounds for Tier 1, 1-2 for Tier 2/3. The point estimate uses 3 rounds for Tier 1 and 1 round for Tier 2/3; the range uses 2 and 4 (Tier 1) and 1 and 2 (Tier 2/3). Human sign-off wait is not counted.

Unit is agent-days. Build days are small because observed throughput is high (#3471 Tier 1 open-to-merge 18 h;
#3521 3 h; #3183 +2.9k lines 6 h; pg#341 +3.1k 6 h; kafka#330 minutes). Each test is owned by one PR.

| PR | Scope | Tier | Build days | Rounds (low/point/high) | Review days (point) | Total point | Range |
| --- | --- | --- | --- | --- | --- | --- | --- |
| A | ADR superseding 1014 and amending 1016; roadmap line, #3128 reference, stale parser comment | 3 | 0.2 | 1 / 1 / 2 | 1 x 0.5 = 0.5 | 0.2 + 0.5 = 0.7 | 0.7-1.2 |
| B | `SettingRefs` field (connector, processor, pipeline DLQ), `PrepareSet` copy, key pin, v0.20.2 cross-version fixtures | 1 | 0.5 | 2 / 3 / 4 | 3 x 0.5 = 1.5 | 0.5 + 1.5 = 2.0 | 1.5-2.5 |
| C | Populate `SettingRefs` from `Settings`, both engines; downgrade tests on real v0.20.x binaries (success, failed reconcile, missing path, optional credential) | 1 | 1.0 | 2 / 3 / 4 | 3 x 0.5 = 1.5 | 1.0 + 1.5 = 2.5 | 2.0-3.0 |
| D | Canary scan merge gate on badger, SQLite, Postgres (positive control, restart, update, DLQ); N to N+1 upgrade test | 1 | 1.2 | 2 / 3 / 4 | 3 x 0.5 = 1.5 | 1.2 + 1.5 = 2.7 | 2.2-3.2 |
| E | Runbook, release notes (downgrade floor v0.20.2, residue per D6), `conduit.io` source and `llms.txt` together | 2 | 0.3 | 1 / 1 / 2 | 1 x 0.5 = 0.5 | 0.3 + 0.5 = 0.8 | 0.8-1.3 |
| F | Unconditional fail-closed store migration (item 6 amendment), both engines' startup path, `store.plaintext_secret_unmigrated`, completion marker; owns the three `TestSecretsMigration_*` tests including SIGKILL on three backends | 1 | 1.0 | 2 / 3 / 4 | 3 x 0.5 = 1.5 | 1.0 + 1.5 = 2.5 | 2.0-3.0 |
| Total (A-F) | | | 4.2 | | 7.0 | 4.2 + 7.0 = 11.2 | 9.2-14.2 |

Range arithmetic: low = 0.7 + 1.5 + 2.0 + 2.2 + 0.8 + 2.0 = 9.2; high = 1.2 + 2.5 + 3.0 + 3.2 + 1.3 + 3.0 = 14.2.
There is no "without F" total: F is required. Order: D's scan exists before C merges; F before any release that
carries the reference form to stopped pipelines.

Optional, priced separately:

| PR | Scope | Tier | Build days | Rounds (low/point/high) | Review days (point) | Total point | Range |
| --- | --- | --- | --- | --- | --- | --- | --- |
| G | Contingent on the item 7 repro: `$name` inside pre-upgrade plaintext (coded refusal or rewrite); 0.5 build includes the repro | 1 | 0.5 | 2 / 3 / 4 | 3 x 0.5 = 1.5 | 0.5 + 1.5 = 2.0 | 1.5-2.5 |

### Reconciliation with the review figure

Reviewer: 5 agent-days (range 4-7), itemised as ADR 0.2, `SettingRefs` field 0.5, populate plus downgrade
tests 1.0, canary scan plus SIGKILL 1.5, docs 0.3, unconditional `LastActiveConfig` fix 0.5, contingent
`$name` 0.5. Mine: 11.2 days required (9.2-14.2), plus 2.0 for the optional G.

- Build days: mine sum to 4.2 against the reviewer's 4.0 for the same required items. Differences are
  D (1.2 vs 1.5) and F (1.0 vs 0.5). D is lower because the SIGKILL-mid-rewrite test moved into F, which owns
  it. F is higher: the reviewer's 0.5 prices the rewrite; I price the whole migration, the completion marker,
  the coded refusal, startup wiring in both engines and chaos tests on three backends. That is a substantive
  difference of 0.5 day.
- Everything else (ADR, field, populate, docs) matches the reviewer's build figure.
- Review rounds: 7.0 days at the 0.5 per round model (3 rounds on four Tier 1 PRs, 1 on two others). The
  reviewer's 5 days is build 4.0 plus about 1.0 of review, so review is the whole remaining gap: 11.2 - 5.0 =
  6.2, of which 0.2 is build (D -0.3, F +0.5) and 6.0 is review. The 0.5/round model makes review cost more
  than the reviewer assumed; that, not the amount of work, is the difference.
- I do not disagree on substance with any reviewer line item, except that the fix is a store migration with a
  marker and a refusal path (F), not a field rewrite.

Main uncertainty drivers:

- Postgres and `tests/chaos` infrastructure in D and F; a flaky backend harness can add a day. D is also a
  merge gate for C ordering.
- Two engines (`pkg/lifecycle`, `pkg/lifecycle-poc`) until the v0.25 classic deletion; C, D and F each touch both.
- Downgrade tests need built v0.20.x binaries; build and CI time not estimated.
- Tier 1 rounds: the history (#3128 needed review fix `716c7abb`) argues for the high end, 4 rounds.
- Whether item 7 reproduces (G exists only if it does; 2.0 days).
- How many real stores hold a reference whose resolved value differs from the plaintext (rotated secret):
  each becomes a refused start under F, so the operator-facing error text and runbook (E) carry real weight.
- Decision latency: B, C and F need DeVaris's decision before A is final.

Flag for CLAUDE.md compliance: the doc's original "re-provision once" step tolerated plaintext at rest and is
replaced by the unconditional fail-closed migration (PR F). API-created values predate this design and are not
a new gap; physical residue in old store bytes and pre-upgrade backups is covered by DeVaris's written 1014 D6
decision (no scrub tooling, rotate secrets) and nothing broader.
