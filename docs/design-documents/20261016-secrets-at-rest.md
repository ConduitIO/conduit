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

Checked against `origin/main` at `160fdf6f` (`conduit`). Re-checked against `7823a228` (after #3521 merged, 2026-12-03
22:08 UTC); the cited lines in `pkg/connector/source.go` were re-read at that SHA. Method: `git grep`/`git show` on that
SHA and on the tags `v0.20.2`, `v0.20.7`, plus `gh` reads of the PRs and issues cited. Nothing was executed against a
running Conduit, database or external system. This doc has no external-system premise (no KMS, keyring, file-mode or
server claim), so there was nothing of that kind to run; every verdict below is from code and PR text, and the items I
could not run are listed under UNVERIFIED.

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

   REQUIRED AMENDMENT (PR F becomes unconditional and Tier 1). PR F must leave no plaintext at rest in any
   live stored record, whether or not the pipeline ever starts again. A start refusal does nothing for a
   stopped pipeline, so the earlier "refuse to start that pipeline" text is withdrawn and replaced by scrub
   plus warning.

   Scope. On upgrade, before any pipeline starts, a store migration covers every stored config in the
   store, for stopped, degraded, running, never-started and API-created pipelines alike:
   - every connector record: `Config.Settings` and `LastActiveConfig.Settings` (`connector.Instance` at
     `pkg/connector/instance.go`, persisted whole by `pkg/connector/store.go:165`);
   - every processor record: `Config.Settings` (`pkg/processor/instance.go`, `Config` is the only settings
     field on that record);
   - every pipeline record's DLQ settings (`pipeline.Instance.DLQ.Settings`, `pkg/pipeline/instance.go:79-81`),
     and any connector record the shared DLQ (#3508) creates through `connectors.Create`.
   What I checked, at origin/main `7823a228`: `LastActiveConfig` is read for the lifecycle-event diff
   (`pkg/connector/source.go:360`, `destination.go:157`) and for OnDelete and force delete
   (`source.go:1252,1262`, `destination.go:370,380`, `pkg/connector/delete_force.go:82`), and written at
   `source.go:367` and `destination.go:164`. I did not enumerate other stored fields; coverage is claimed
   only for the records and fields listed above, and PR F must start by grepping the three stores' encoders
   for any other `map[string]string` settings field and add it to the scan.

   Rule, applied in EVERY branch (no branch skips the scrub). For each connector record and each key where
   `Config.Settings[key]` holds a reference (`env.IsReference` grammar) and `LastActiveConfig.Settings[key]`
   holds a different, non-reference value, write the reference. Processor and DLQ records have no
   `LastActiveConfig`; for them the same rule applies to `Config.Settings`: where the provisioned pipeline
   file now yields a reference for a key whose stored value is a non-reference, the stored value is replaced
   by the reference (see "API-created values" below for a key with no reference at all). Steps:
   - Write the reference text into `LastActiveConfig.Settings[key]`, and into any other stored field that
     holds the same plaintext, whether or not the reference resolves to a value equal to the stored
     plaintext.
   - Resolution through `env.ResolveSettings` (respecting `env.allow`) is used only to classify, never to
     decide whether to scrub:
     - resolves and equals the stored plaintext: scrub, nothing else;
     - resolves to a different value (rotated secret), or is unresolvable (unset, not allowed, malformed):
       scrub, and mark the instance so that its next start fires the update lifecycle event. The mark is a
       new additive stored field on the connector record (for example `PendingUpdateEvent`), written in
       the same transaction as the scrub, not the in-memory mark `Restore` uses (`service.go:307`, lost on
       restart). On the next start `triggerLifecycleEvent` runs with the "before" settings being
       `LastActiveConfig.Settings` minus the scrubbed keys, so the diff sees those keys as changed and the
       plugin gets its update event with the current resolved values; the mark is cleared in the
       transaction that writes `LastActiveConfig = Config` after the event succeeds (`source.go:367`).
       The old plaintext is gone after the scrub, so the event cannot carry the old value; whether every
       built-in and standalone connector's update hook tolerates a key arriving as new is UNVERIFIED and
       PR F must check the built-ins.
   - Report `store.plaintext_secret_unmigrated` as a coded WARNING on the pipeline status at engine start,
     once per affected connector and key, naming connector id, setting path and a suggested fix (for example
     "VAR is unset: set VAR to the current value or add VAR to env.allow, then restart; the stored copy of
     the old value has been removed"). The warning does not refuse the start. It reports that the stored
     plaintext was replaced by a reference that cannot currently be resolved (the pipeline will degrade with
     `config.env_var_missing` or `config.env_var_not_allowed` as item 2 describes, which is the existing
     behaviour and not a new refusal).
   - A start refusal remains only as an additional guard when the migration itself could not complete (a
     store error on any record, transaction failure, or marker write failure): engine start then refuses
     fail closed with a coded error (proposed `store.secrets_migration_incomplete`, naming the record id
     and store error) until the migration marker is written. The guard keys on the absence of the marker,
     so a completed migration never refuses a start unless the final verification below finds plaintext.
   - Plaintext never survives a completed migration in a live record: after the marker is written, a scan
     of the decoded records in the scope above finds no value that equals a stored plaintext for which a
     reference exists.

   API-created values. A value entered through the API (connector or processor created over the API with a
   literal secret, no `${VAR}` ever stored) has no reference at all. The migration does not touch it and
   must not invent one: there is no variable to point at, and substituting one would change what the
   connector is configured with. Those values predate this design and are not a new gap introduced by it
   (as stated under item 6 above); their plaintext in `Config`, and the copy in `LastActiveConfig` that
   a start made, is the existing behaviour of API-entered settings. PR F therefore guarantees "no plaintext
   survives for a key that has a reference", not "no secret-looking value is stored anywhere"; the doc must
   say that in the release notes (PR E) in those words. Physical residue (old badger value-log bytes until
   compaction, pre-upgrade backups) is DeVaris's written 1014 D6 decision and nothing broader.

   Crash safety, unchanged. One store transaction per record via the store's transactional API (no
   write-then-rename on a single record); idempotent (a scrubbed record has nothing left to rewrite);
   the migration-complete marker is written in the same transaction as the last record. A SIGKILL at any
   instant leaves each record either fully old or fully new, and the next start resumes. Invariant 5.

   Ordering against provisioning (required). On a direct v0.20 to new upgrade the stored `Config` of every
   provisioned entity is still the expanded plaintext until reconcile has run: v0.20 expanded `${VAR}` at
   parse time (verified: `v0.20.7:pkg/provisioning/config/yaml/hooks.go:25`, `node.SetString(os.ExpandEnv(node.Value))`)
   and stored the result, and the new parser stores the file text (`hooks.go:21-30` is a no-op).
   The reference text the migration writes into `LastActiveConfig` exists only in `Config` after reconcile
   has rewritten it, or in the file template. A migration that runs before provisioning therefore finds no
   reference, scrubs nothing, writes its completion marker, and reconcile then rewrites `Config` while
   `LastActiveConfig` stays plaintext behind a marker that says done.

   The order "`ProvisionService.Init`, then the migration, then `lifecycleService.Init`" is not enough on
   its own. `ProvisionService.Init` starts every pipeline whose file says `status: running` before it
   returns (`provisionPipeline` calls `lifecycleService.Start` at `pkg/provisioning/service.go:276-277`,
   origin/main `7823a228`), so a refusal after it cannot guarantee that nothing has started, and a started
   pipeline has already read `LastActiveConfig`, fired its lifecycle event and written the instance back.
   Required design (preferred): split provisioning into a store-write phase and a start phase.
   `provisionPipeline` keeps its import transaction and its `StatusStopped` handling, and returns the list
   of pipeline ids that must be started instead of calling `lifecycleService.Start`. Run order in
   `initServices` (`pkg/conduit/runtime.go:1722` and `:1743`): (1) provisioning store-write phase,
   (2) the migration, (3) the final verification scan, (4) the start phase: `lifecycleService.Start` for the
   provisioned `running` pipelines, then `lifecycleService.Init` (auto-resume). Nothing starts before step
   4. A refusal at step 2 or 3 leaves every pipeline not running; the API listeners start later in
   `initServices` and so are not an issue. Alternative, if the split is judged too invasive: provisioning
   keeps its shape but its auto-start is deferred (it records the ids and `Init` returns them) and the
   runtime starts them after the verification. The two differ only in who owns the id list; both satisfy
   the property, which is what the test below pins. Embedders that call `ProvisionService.Init` directly
   (the embed API, `InitProvisioningOnly` at `runtime.go:1633`, `cmd/conduit/internal/deploy`) must get the
   same ordering: the start phase is a separate call, and `Init` alone never starts a pipeline.

   The ordering above is a convention; the guard is at the choke point. Every start path ends in the
   lifecycle service's `Start`: `pkg/lifecycle/service.go:358` and `pkg/lifecycle-poc/service.go:525`, called by
   the orchestrator and API start, by provisioning's start phase, by auto-resume (`Init` calls `s.Start` at
   `pkg/lifecycle/service.go:340` and `pkg/lifecycle-poc/service.go:507`), and by the embed API: `Engine.StartPipeline`
   (`conduit.go:760`) calls `rt.Orchestrator.Pipelines.Start` after `ensureRuntime` (`conduit.go:313`), which opens
   the store lazily and so can run before `Run`, skipping steps 1 to 3 entirely. Required: the lifecycle service
   holds a `secretsVerified` gate, closed by default and opened only by the verification pass (step 3, and only
   when it found nothing and the marker is written). While it is closed, `Start` in both engines returns
   `store.secrets_migration_incomplete` (message: the secrets migration and verification have not completed;
   fields: the first unverified record id if known, else "verification not yet run"; suggested fix: run
   `Run`, or the embed verification call, and fix the reported record) without touching the pipeline, its
   connectors or its stored instance. Recovery restarts of an already-running pipeline (`StartWithBackoff`) do
   not need the gate: a pipeline can only be running if `Start` passed it. The gate is in-memory per runtime
   and re-evaluated at each process start, so it cannot be left open by a crash. `ensureRuntime` does not open
   it. An embedder that never calls `Run` has no way to open it except an explicit verification call that runs
   steps 2 and 3 against the store it opened; the exact embed API (a method on `Engine`, or `ensureRuntime`
   running the verification when it opens the store lazily) is a decision for the PR F design, but the choice
   cannot weaken the property: `StartPipeline` before verification refuses, it never starts. The refusal is
   the same code as the store-error and scan-hit refusals, so one runbook entry covers all three. Guard
   `// guard: secrets-start-gate tests=TestSecretsMigration_EmbedStartPipelineBeforeRunRefuses`, marked at
   the gate check in both engines. The alternative, that provisioning never writes an
   expanded value, is already true under the shipped parser (provisioning stores the file text, references
   as written) and is kept as a tested property, not as the mechanism: it does not reach the stale
   pre-upgrade copies, which are the gap. When provisioning is disabled (`Disabled`, `runtime.go:1715-1721`)
   or returns an error for a pipeline whose file carries references (`ProvisioningErr`, `runtime.go:1724-1729`;
   today the runtime logs it and continues), the migration cannot know that pipeline's references: the
   verification below refuses, naming the pipeline, rather than treating an unreconciled record as clean.

   Final verification (required, every start, independent of the marker). After the migration, and again
   as a tripwire after `lifecycleService.Init` returns and before the runtime reports ready, a read-only
   scan of the decoded records in every store in the scope above (connector, processor, pipeline DLQ;
   badger, SQLite or Postgres, whichever backs the runtime) looks for any stored value at a key whose
   reference is known (the record's `Config` value, or the provisioned file template, is a reference) while
   another stored copy of that key (`LastActiveConfig`, DLQ settings, the `Config` of a provisioned entity
   that differs from its template) is not that reference. Any hit refuses with `store.secrets_migration_incomplete`
   naming record id, setting path and a suggested fix. The refusal is the same code used for a store error
   during the migration, so the guard fires on the marker being absent or the scan finding a hit; a marker
   alone never clears it. The pre-lifecycle scan means a refusal starts nothing. Values with no reference
   anywhere (API-created literals, entities whose file is gone) are out of the scan by definition, as stated
   under API-created values above.

   Guards are marked `// guard: <name> tests=<regexp>` per CLAUDE.md, with these as the named tests. They
   must fail without the migration:
   - `TestSecretsMigration_StoppedPipelineLastActiveConfigScrubbed`: seed a STOPPED pipeline and a
     NEVER-STARTED pipeline, each with a plaintext canary in `Config` and in `LastActiveConfig` (store
     populated as a v0.20.x would), upgrade, and assert the canary is absent. What it scans, precisely: the
     decoded stored records read back through the store API (connector, processor and pipeline DLQ records)
     on badger, SQLite and Postgres. Positive control: the identical scan finds the canary before the
     migration runs. It does NOT scan raw badger value-log bytes: old bytes persist there until
     compaction, which is the residue DeVaris accepted in 1014 D6 (physical residue and pre-upgrade
     backups only, nothing broader). A scan of raw bytes would fail for a reason the decision accepts, so
     it is not the gate.
   - `TestSecretsMigration_SIGKILLMidRewrite` (in `tests/chaos`, `kill -9` between and within record
     rewrites on badger, SQLite and Postgres; after restart each record is fully old or fully new and the
     migration completes).
   - `TestSecretsMigration_UnresolvableScrubbedAndWarned`: a reference that is unset, not allowed, or
     resolves to a different value; assert the record is scrubbed, `store.plaintext_secret_unmigrated` is
     posted as a warning on the pipeline status, the start is not refused by it, and the next start fires
     the update lifecycle event (and does not fire it a second time).
   - `TestSecretsMigration_StoreErrorRefusesStart`: inject a store error on a record, then on the marker
     write; assert engine start refuses with the coded error until the migration completes, and that a
     retry after the fault completes it.
   - `TestSecretsMigration_DirectV020UpgradeProvisionedPlaintext` (upgrade suite, a real v0.20.x binary
     against the new one): run v0.20.x with `pipelines.path` holding pipeline files whose connector and
     processor settings are `${DB_PASSWORD}`-style references and the variables set, so the store holds the
     expanded canary in `Config` and `LastActiveConfig`; cover a running, a stopped and a never-started
     pipeline; stop it; start the new binary on the same store with the same files mounted and the variables
     in `env.allow`. Assert on the decoded records, on badger, SQLite and Postgres: no canary in `Config` or
     `LastActiveConfig` of any connector, processor or DLQ record; the stored value is the reference text
     (so provisioning wrote the file text, not an expanded value); positive control, the same scan finds the
     canary before the new binary starts. Guard `// guard: secrets-migration-after-provisioning
     tests=TestSecretsMigration_DirectV020UpgradeProvisionedPlaintext`: moving the migration ahead of
     `ProvisionService.Init` must turn this test red.
   - `TestSecretsMigration_FinalVerificationRefusesOnPlaintext`: after a clean migration, write a plaintext
     copy at a key that has a reference through the store API, start, and assert the refusal
     `store.secrets_migration_incomplete` with record id and setting path, that no pipeline started, and
     that a clean store does not refuse (a completed marker alone does not clear it). Guard `// guard:
     secrets-final-verification tests=TestSecretsMigration_FinalVerificationRefusesOnPlaintext`.
   - `TestSecretsMigration_EmbedStartPipelineBeforeRunRefuses`: embed API, store seeded with a pipeline that
     holds a plaintext canary in `LastActiveConfig` (and a second, clean one); construct the `Engine`, call
     `StartPipeline` for each BEFORE `Run`, on both engines; assert each call returns
     `store.secrets_migration_incomplete`, the pipelines are not running, a counting fake plugin sees zero
     `Open` and `Configure` calls, and the stored instances are byte-identical afterwards. Then call `Run`
     (verification passes after the migration) and assert `StartPipeline` succeeds and the canary is gone.
     Negative control: with the gate removed the first call starts the pipeline, so the test fails; this is
     what the guard marker names. A second case covers `Engine.Import` followed by `StartPipeline` before
     `Run`.
   - `TestSecretsMigration_NoPipelineRunningWhenRefusalFires`: store holds plaintext for a pipeline whose
     file says `status: running` (and a second `running` pipeline whose connector config is clean), the
     migration or the final scan is made to refuse (a store error injected on a record, and separately a
     hit seeded at a key that has a reference); assert engine start fails with
     `store.secrets_migration_incomplete`, and at that instant no pipeline is `StatusRunning`, no connector
     `Open` or lifecycle event ran (a counting fake plugin sees zero `Open` calls and zero `Configure`
     calls), and the stored instances were not written back by a start. Guard `// guard:
     secrets-start-after-verification tests=TestSecretsMigration_NoPipelineRunningWhenRefusalFires`:
     restoring the `lifecycleService.Start` call inside `provisionPipeline` must turn it red.
   - `TestSecretsMigration_ProvisioningErrorRefuses`: make provisioning fail for a pipeline whose file carries
     references (and a run with provisioning disabled over a store that still holds that pipeline's
     plaintext); assert the same refusal naming the pipeline and no pipeline started.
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

Checked, no impact: arch-v2 shared DLQ (#3508; still `connectors.Create` with `DLQ.Settings`, same resolver), durable
state commits (#3485), source ack byte cap (#3471), bounded processor teardown (#3483), recovery bound (#3521, merged as
`7823a228`: `pkg/lifecycle/recoverytrack/tracker.go`, key `pipelines.error-recovery.max-same-record-retries`, default
-1 = off, refused values 0 and below -1 at `pkg/conduit/config.go:799-800`; it degrades a pipeline with
`pipeline.record_recovery_exhausted` and touches no stored config, so no effect here), engine-fatal closed list
(#3486; #3487, `processor.timeout`, is still open and also unrelated), kcmigrate `--accept-gaps` (#3506; the migrator
emits `${VAR}` references via `pkg/kcmigrate/emit/kinds.go:409`, which depend on the allowlist, not on this doc),
protocol v2 deprecation (#3505), classic-engine schedule. The classic-engine deletion (v0.25) means `pkg/lifecycle` and
`pkg/lifecycle-poc` both carry the guard today and the marker work must cover both until then. The ambient-credentials
and standalone-plugin-env designs shipped: 1014's "plugins inherit the host environment, tracked separately" is stale
(`docs/operations/standalone-plugin-environment.md`), and the `CONDUIT_SECRET_*` resolver is unrelated. Shipped since:
connector delete with unresolvable settings is refused with `connector.delete_hook_unresolvable` plus a `force` option
(`pkg/connector/delete_force.go:67`; #3058 closed 2026-11-19), which replaces 1014's strict-mode delete preflight.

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

The core decision holds and shipped: keep the reference, no encryption, no key management, redaction unchanged. The doc
as written does not describe the system: resolution point, failure behaviour, allowlist and migration need amendment
(items 1-4, 6). The downgrade section must be redesigned (item 5): its premise is false, the shipped guard is inert, and
it covers only v0.20.2 and later. Item 6 is a deterministic exposure gap, not a contingent one: plaintext stays in
`LastActiveConfig` of every stopped or degraded pipeline after the upgrade, and the doc's "re-provision once" does not
fix it (a start refusal would not either, for a pipeline that never starts). It is closed by the required amendment (a
store migration that scrubs every stored connector, processor and DLQ record in every branch, warns with
`store.plaintext_secret_unmigrated` where the reference cannot be resolved, and refuses start only if the migration
itself could not complete or the final verification scan finds plaintext, with provisioning split into a store-write
phase and a start phase, the migration and scan run between them, and `Start` in both lifecycle engines refuses with
that code until both pass (the guard, which also covers the embed `StartPipeline` called before `Run`), so a direct
v0.20 upgrade cannot write plaintext back behind a completed marker; PR F, Tier 1), not by deferral. API-created literal
values have no reference, are not touched and predate this design. Only the `$name`-inside-old-plaintext case (item 7)
stays contingent. No external-secret-store claim is made, so v0.22 scope is unaffected. No SettingRefs decision should
be taken from 1014 without a superseding ADR, since 1014 and the code disagree.

### UNVERIFIED

- Behaviour of v0.20.x/v0.20.7 reading stored `${VAR}` (code read, no binary run, no failed-reconcile case).
- Whether `$name` inside pre-upgrade plaintext fails after upgrade (item 7).
- That no path persists a resolved value (no canary scan exists to cite; I did not run one).
- Whether `pipelines deploy|apply` now sends references unexpanded.
- Nothing about the stopped-pipeline `LastActiveConfig` plaintext is unverified as a code fact (item 6, read
  at `7823a228`); only that no canary scan has been run on a real store to show the bytes.
- `conduit-commons`/protocol sensitive-marker status at current versions.
- Whether every connector's update lifecycle hook accepts a scrubbed key arriving as new (item 6, PR F).
- Whether any other stored settings field exists beyond connector `Config`/`LastActiveConfig`, processor
  `Config` and pipeline DLQ settings; I read the instance structs, not the three stores' encoders.
- What a real v0.20.x binary leaves in each store after a run (plaintext in `Config` and `LastActiveConfig`, for
  running, stopped and never-started pipelines, on badger, SQLite and Postgres). Build-time verification
  requirement for PR F: see the merge gate in the estimate. (The expand-at-parse half is a verified code fact,
  next to this list under item 6: `v0.20.7:pkg/provisioning/config/yaml/hooks.go:25` reads
  `node.SetString(os.ExpandEnv(node.Value))`, confirmed with `git show v0.20.7:pkg/provisioning/config/yaml/hooks.go`.)

## Effort estimate (2026-12-03)

Model: build days per PR plus review rounds at 0.25 day per round (a review-plus-fix round measured 0.5 to
2 h of agent time on 2026-12-03; #3521 took 5 verdicts in about 2.7 h). Tier 1 PRs: 4 rounds (point), range
2 to 4. Tier 2/3 PRs: 1 round (point), range 1 to 2. Human sign-off wait is not counted. Unit is agent-days.

Build days are small because observed throughput is high (#3471 Tier 1 open-to-merge 18 h; #3521 3 h; #3183 +2.9k lines
6 h; pg#341 +3.1k 6 h; kafka#330 minutes). Each test is owned by one PR.

| PR | Scope | Tier | Build days | Rounds (low/point/high) | Review days (point) | Total point | Range |
| --- | --- | --- | --- | --- | --- | --- | --- |
| A | ADR superseding 1014 and amending 1016; roadmap line, #3128 reference, stale parser comment | 3 | 0.2 | 1 / 1 / 2 | 1 x 0.25 = 0.25 | 0.2 + 0.25 = 0.45 | 0.45-0.70 |
| B | `SettingRefs` field (connector, processor, pipeline DLQ), `PrepareSet` copy, key pin, v0.20.2 cross-version fixtures | 1 | 0.5 | 2 / 4 / 4 | 4 x 0.25 = 1.0 | 0.5 + 1.0 = 1.5 | 1.0-1.5 |
| C | Populate `SettingRefs` from `Settings`, both engines; downgrade tests on real v0.20.x binaries (success, failed reconcile, missing path, optional credential) | 1 | 1.0 | 2 / 4 / 4 | 4 x 0.25 = 1.0 | 1.0 + 1.0 = 2.0 | 1.5-2.0 |
| D | Canary scan merge gate on badger, SQLite, Postgres (positive control, restart, update, DLQ); N to N+1 upgrade test | 1 | 1.2 | 2 / 4 / 4 | 4 x 0.25 = 1.0 | 1.2 + 1.0 = 2.2 | 1.7-2.2 |
| E | Runbook, release notes (downgrade floor v0.20.2, residue per D6, API-created values), `conduit.io` source and `llms.txt` together | 2 | 0.3 | 1 / 1 / 2 | 1 x 0.25 = 0.25 | 0.3 + 0.25 = 0.55 | 0.55-0.80 |
| F | Unconditional store migration (item 6 amendment): scrub every stored connector (`Config`, `LastActiveConfig`), processor and DLQ record in every branch, persisted update-event mark, `store.plaintext_secret_unmigrated` warning, incomplete-migration start refusal, completion marker, provisioning split into store-write and start phases (no pipeline starts before verification), run order, final verification scan (pre-lifecycle and tripwire), both engines; owns the nine `TestSecretsMigration_*` tests including SIGKILL on three backends and the direct v0.20 upgrade | 1 | 1.75 | 2 / 4 / 4 | 4 x 0.25 = 1.0 | 1.75 + 1.0 = 2.75 | 2.25-2.75 |
| Total (A-F) | 4 Tier 1 (B, C, D, F), 2 Tier 2/3 (A, E) | | 4.95 | | 4 x (4 x 0.25) + 2 x (1 x 0.25) = 4.0 + 0.5 = 4.5 | 4.95 + 4.5 = 9.45 | 7.45-9.95 |

Range arithmetic: low = 0.45 + 1.0 + 1.5 + 1.7 + 0.55 + 2.25 = 7.45; high = 0.70 + 1.5 + 2.0 + 2.2 + 0.80 + 2.75 = 9.95.
Merge gate for PR F: `TestSecretsMigration_DirectV020UpgradeProvisionedPlaintext` must pass in CI against a real
v0.20.x binary (not a store fixture synthesised from the structs) before the build PR merges, and before it is
trusted the PR must first record what that binary leaves in each store (plaintext in `Config` and
`LastActiveConfig` for running, stopped and never-started pipelines, on badger, SQLite and Postgres). A red or
skipped run blocks the merge; it is not waived by the ratchet.
There is no "without F" total: F is required. Order: D's scan exists before C merges; F before any release that
carries the reference form to stopped pipelines.

Optional, priced separately and outside the 9.45 total:

| PR | Scope | Tier | Build days | Rounds (low/point/high) | Review days (point) | Total point | Range |
| --- | --- | --- | --- | --- | --- | --- | --- |
| G | Contingent on the item 7 repro: `$name` inside pre-upgrade plaintext (coded refusal or rewrite); 0.5 build includes the repro | 1 | 0.5 | 2 / 4 / 4 | 4 x 0.25 = 1.0 | 0.5 + 1.0 = 1.5 | 1.0-1.5 |

### Reconciliation with the review figure

Reviewer final total: 8.7 agent-days (4 Tier 1 PRs, 2 Tier 2/3 PRs, build 4.2). Mine: 4.95 build + 4.5 review
= 9.45, a difference of +0.75. The tiering is the reviewer's (B, C, D, F Tier 1; A, E Tier 2/3). The 0.75 is three
required changes since that figure, all on PR F: the run order and the final verification scan (pre-lifecycle and
tripwire, 0.25 build day), and the split of provisioning into a store-write phase and a start phase so nothing
starts before verification (0.25 build day), and the verification gate at lifecycle `Start` in both engines with
the embed `StartPipeline` case (0.25 build day), with five more tests. The review rounds do not change.

Main uncertainty drivers:

- Postgres and `tests/chaos` infrastructure in D and F; a flaky backend harness can add a day. D is also a
  merge gate for C ordering.
- Two engines (`pkg/lifecycle`, `pkg/lifecycle-poc`) until the v0.25 classic deletion; C, D and F each touch both.
- Downgrade tests need built v0.20.x binaries; build and CI time not estimated.
- Tier 1 rounds: the history (#3128 needed review fix `716c7abb`) argues for the high end, 4 rounds, which is
  the point estimate.
- Whether item 7 reproduces (G exists only if it does; 1.5 days).
- How many real stores hold a reference whose resolved value differs from the plaintext (rotated secret) or
  cannot be resolved: each now gets a scrub plus a `store.plaintext_secret_unmigrated` warning and a
  degraded pipeline, so the warning text and runbook (E) carry real weight.
- Whether connectors' update hooks tolerate a scrubbed key arriving as new; a failure there would add a
  fix per connector to F.
- Decision latency: B, C and F need DeVaris's decision before A is final.

Flag for CLAUDE.md compliance: the doc's original "re-provision once" step tolerated plaintext at rest and is
replaced by the unconditional migration (PR F), which scrubs in every branch and fails closed only when the
migration cannot complete. API-created literal values have no reference, are not touched and predate this
design; physical residue in old store bytes and pre-upgrade backups is covered by DeVaris's written 1014 D6
decision (no scrub tooling, rotate secrets) and nothing broader.
