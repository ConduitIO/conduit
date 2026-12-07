# Named gap acceptance for the Kafka Connect REST shim

## Summary

`POST /connectors` and `PUT /connectors/{name}/config` accept the gaps that `conduit migrate kafka-connect` accepts by
name (`--accept-gap-code`), through one request header, `Conduit-Accept-Gap-Codes: code1,code2`. Only the named codes
are accepted: REST has no blanket accept. The decision is made by `migrate.Run`, the function the CLI calls, so the two
surfaces cannot disagree. DeVaris approved the header approach on 2026-12-07.

## Context

The REST shim (`pkg/kcrest`, #3567, design `20261203-kafka-connect-rest-api-compatibility.md`) translates a connector
config with the rules of `migrate` and refuses the request when the translation has a blocking finding. Every real
class has one today, so `POST /connectors` creates nothing with a real class (#3687 pins it).

`migrate` lets an operator accept a blocking finding in two ways. `--accept-gaps` accepts every blocking finding except
the ones in `NamedAcceptanceCodes` and `NamedAcceptanceRules` (see `pkg/kcmigrate/migrate/run.go`), the findings that
say stored data silently differs or that a transform chain was dropped. Those need `--accept-gap-code <code>`, one per
code, because a blanket flag would wave them through together with harmless gaps (the October 2026 rule: no silent
acceptance of data-changing gaps).

Over REST there is nobody to type a flag. A client such as Strimzi or the Terraform provider cannot add a flag, but a
person using `curl` or a custom client can add a header.

## Problem

1. A gap that the CLI accepts by name cannot be accepted over REST, so a connector whose only gaps are named ones
   (the JDBC sink with `kc.default_differs`) cannot be created through the Kafka Connect API at all.
2. The obvious fix, passing `AcceptGaps: true` through REST, reintroduces the blanket accept the named-code rule exists
   to prevent: the accepted set would include `kc.setting_required`, `kc.key_unsupported` and every other finding
   that `--accept-gaps` waves through, with nobody having read them.
3. REST must not grow its own decision. CLAUDE.md: no divergent logic.

## Constraints

- A stock Kafka Connect client must not be able to accept a gap by accident (no new JSON field, no config key).
- Invariants 3 and 6: no record dropped or silently changed because a gap was accepted without being named.
- An accepted gap is audited: who/what accepted which codes is findable from the pipeline and the logs.
- A request without the header behaves exactly as before.
- No new serialized-state version: the record of a connector is additive.

## Decision

**Header.** `Conduit-Accept-Gap-Codes`, a comma-separated list, repeated header lines joined. Read on `POST
/connectors` and `PUT /connectors/{name}/config` (a `PUT` of an unknown name is a create). Each code must be one of
`migrate.AcceptableCodes()`: `NamedAcceptanceCodes` plus the codes of the notes in `NamedAcceptanceRules`
(`NamedAcceptanceRuleCodes`, held to the rule list by a test). An unknown code, an empty item, an empty header or a
header over 1 KiB is `400 kc.rest.accept_gap_code_invalid`. Case matters. A known code the config does not need is
ignored.

**Same decision, narrowed.** `translate` calls `migrate.Run` with `AcceptGaps: true`, `AcceptCodes: <header codes>` and
the new `AcceptNamedOnly: true`. In that mode a blocking entry or note is accepted exactly when it needs a named
acceptance (`NeedsNamedAcceptance*`) and its code is in `AcceptCodes`. Everything else stays blocking. `verdict`,
`acceptedGaps` and `pipelineStatus` all use the same predicate (`entryNeedsMoreAcceptance`,
`noteNeedsMoreAcceptance`), so the report, the pipeline status and the verdict cannot disagree. A note with a named
code but a rule that is not named (the JDBC table-name note, `kc.default_differs`) is not accepted by naming the
code: that is stricter than the CLI under `--accept-gaps`, where it is accepted as a plain gap.

**Answers.** `migrate.UnacceptedGaps` lists the findings the request did not accept, each flagged `Acceptable`.

- Every finding left is acceptable by name: `400 kc.rest.gap_acceptance_required`. `report` lists each finding with
  `acceptable: true` and `accept_header` (the exact header for that finding); the body's `accept_header` is the one
  header that accepts them all, including the codes already named, so it can be resent as it is.
- Some finding left is not acceptable by any code: `400 kc.rest.translation_blocked`, as before, with
  `unacceptable_codes` and each finding flagged. The acceptable ones are still flagged so the caller sees what the
  header covers once the config is fixed. No header makes this create succeed, so its code is `kc.rest.translation_blocked`,
  not `kc.rest.gap_acceptance_required`.
- Partial acceptance (some of the needed codes named) is therefore a 400 `kc.rest.gap_acceptance_required` listing
  what is left, or the `kc.rest.translation_blocked` above.

**Audit.** An accepted create or update logs `WARN ... accepted_gap_codes=[...]`, appends `Gaps accepted over REST by
Conduit-Accept-Gap-Codes: <codes>.` to the pipeline description (the pipeline config has no metadata field), keeps the
codes in the connector record (`acceptedGapCodes`), lists the gaps in `acceptedGaps` of `GET
/conduit/connectors/{name}/report`, and answers with `Warning: 199 conduit "kc.gaps_accepted"`.

**The acceptance belongs to the config.** A client that sends the same config again without the header (Strimzi and
Terraform do, on every reconcile) gets the stored codes applied, so the request stays a no-op, but only to the
findings the caller saw: the record stores a fingerprint of each accepted finding (code, config path, reason;
`AcceptedGapSet`, versioned), and a finding the stored set does not cover is refused with `400
kc.rest.gap_reacceptance_required`, so a rule upgrade that adds a finding sharing an accepted code is never accepted
unread. A record that holds only codes (written before findings were stored) is re-accepted the same way. A changed
config, or the same config with a different code list, is decided on its own request: it must name its codes, and a
changed list is a new generation. Startup reconcile and a revive after a soft delete apply the stored codes.

**Fail closed.** A finding that drops a data-protection setting (`kc.debezium_mode_refused`: a column exclusion, a
mask) is its own code; naming `kc.resume_unavailable` does not accept it. A finding with no named code
(`kc.setting_required`, `kc.key_unsupported`) is never accepted over REST. The guards are marked `// guard:` and the
guard mutation gate kills each: `kc-rest-no-blanket-accept`, `kc-rest-accept-codes-known`,
`kc-rest-gap-code-only-when-header-suffices`, `kc-accept-codes-carry-over`, `kc-rest-carry-over-old-format`, `kc-rest-carry-over-new-finding`.

## Alternatives

1. **Pass `AcceptGaps: true` and the header codes to `migrate.Run` unchanged** (the CLI's exact request). It is the
   smallest change and the most literal reading of "the same path". It lost: `--accept-gaps` accepts every finding
   that is not a named one, so a request that names `kc.resume_unavailable` would also run past a dropped
   `kc.setting_required`. The blanket accept is the thing the named-code rule keeps out of the CLI; adding it to a
   network surface that a script drives would defeat it. `AcceptNamedOnly` keeps the same function and removes the
   blanket.
2. **A body field, `"conduit.accept.gap.codes"` in `config`, or a query parameter.** It works for clients that cannot
   set headers (some Terraform providers). It lost: the config is stored and returned by `GET .../config`, so a
   stock client that round-trips a config would carry an acceptance it never made, and a query parameter is logged by
   proxies as a URL. A header is not part of the connector, cannot be round-tripped by a stock client, and a client
   that can send a header can send this one. Terraform and Strimzi cannot send it, and cannot create a gap-accepting
   connector through REST; that is deliberate while the acceptance is a human decision.
3. **No REST path: keep refusing and tell the operator to run `migrate` and provision.** It is today's behavior. It
   lost because the JDBC sink, whose only gaps are named, has no REST path at all, and an operator who has read the
   gaps and decided has to leave the Kafka Connect API for no reason the API can state.
4. **A persistent per-class allowlist in Conduit's config (`api.kafka-connect.accept-gaps=...`).** Acceptance by
   operator policy, not per request. It lost: it accepts for every connector of the class, including the one nobody
   read, and the audit says "the server was configured", not "this request accepted this".
5. **`409` for the refusal the header can resolve.** First proposed: a distinct status tells a script the difference
   between "fix the config" and "name these codes". It lost (DeVaris, 2026-12-07): Strimzi and the Terraform client
   retry `409`, this refusal is deterministic, and they would retry it without end. The two are told apart by the
   code, `kc.rest.gap_acceptance_required` against `kc.rest.translation_blocked`. `409` stays for real conflicts only:
   Connect's "already exists" and `kc.rest.conflict_retry`.

## Failure modes

| What happens | Result |
| --- | --- |
| Header absent | Identical to before: every blocking finding blocks. The 400 body gains `acceptable` and `unacceptable_codes`. |
| Typo, unknown or empty code | `400 kc.rest.accept_gap_code_invalid`, nothing created. Never read as "accept nothing" or as another code. |
| Header names a code the config does not need | Ignored. Not recorded as accepted: the record and the description hold the codes of the gaps `Run` accepted (`acceptedGaps`), not the header. |
| Header names a data-changing code and another named gap is left | `400 kc.rest.gap_acceptance_required` listing the rest; nothing created. |
| A finding that no code accepts is present | `400 kc.rest.translation_blocked` whatever the header says. |
| `Run` says not OK and `UnacceptedGaps` finds nothing | `500` internal. Never an accept. |
| Client retries the `400` unchanged | Same `400` every time. A `400` is not retryable and Strimzi and the Terraform client do not retry it. A client that cannot send the header cannot get past it. |
| Crash between the pipeline write and the record write | As before: the next create finishes it. The pipeline description carries the audit text, and the retry translates with the header it sends. |
| Crash between the record write and the pipeline write of an update | Reconcile re-translates the stored config with the stored `acceptedGapCodes`. If rules changed so that a named gap now needs another code, translation refuses, Reconcile logs `no longer translates` and leaves the pipeline on its old config. Nothing runs past a gap that is no longer accepted. |
| Concurrent requests for one name | The existing name lock answers `409 kc.rest.conflict_retry`. |
| The same config is sent again without the header | Stored codes applied, no-op `200`. Without this, every Strimzi reconcile of an accepted connector would be refused. |
| Rules change between versions so a different code is needed, or a new finding shares an accepted code | The stored acceptance does not cover it: the next request refuses with `kc.rest.gap_reacceptance_required` and lists the new findings; a reconcile logs and leaves the pipeline as it is. |
| Secret in a config sent with the header | The literal-secret refusal runs before translation and is unchanged. |

## Compatibility, upgrade and rollback

- **Wire.** Additive. A request without the header is answered as before, except: a create blocked only by named gaps
  is `400 kc.rest.gap_acceptance_required` instead of `400 kc.rest.translation_blocked` (same status, new code;
  the JDBC sink's best config today). `report` entries gain `acceptable` and `accept_header`. #3687's pinned test
  expects `400` `kc.rest.translation_blocked` for that class and needs the new code.
- **Store.** `Record.acceptedGapCodes` is optional (`omitempty`); `storeVersion` stays 1. A record written by this
  version and read by an older one loses nothing it uses; the older Reconcile re-translates without the codes, finds
  the config blocked and leaves the pipeline as it is (logged). A record written before the header has no codes and
  accepted nothing.
- **Rollback.** Downgrading leaves accepted connectors running. Their next request without the codes is refused by
  the older version as `400 kc.rest.translation_blocked`; nothing is deleted.
- **CLI.** Unchanged. `AcceptNamedOnly` is a new `migrate.Request` field the CLI and MCP never set.

## Observability

A `WARN` log per accepted create or update with `accepted_gap_codes`; the pipeline description; `acceptedGaps` in the
report endpoint; the `Warning` response header; `conduit_kcrest_translation_blocked_total{code=
"kc.rest.gap_acceptance_required"}` counts the refusals, by class. The runbook has entries for
`kc.rest.gap_acceptance_required` and `kc.rest.accept_gap_code_invalid`.

## Tests

- `pkg/kcmigrate/migrate`: `TestAcceptNamedOnly` (verdict, `acceptedGaps`, `pipelineStatus` and `UnacceptedGaps`
  agree; a plain finding is never accepted; a named code does not accept a note of that code whose rule is not named;
  partial acceptance), `TestNamedAcceptanceRuleCodes`.
- `pkg/kcrest`: `TestParseAcceptCodes`, `TestCreate_GapAcceptanceByClass` (every real class),
  `TestCreate_MissingHeaderListsTheCodes_NamingThemCreates`, `TestCreate_PartialAcceptanceIsRefused`,
  `TestCreate_UnknownCodeIs400`, `TestCreate_NamingOneCodeDoesNotAcceptAnother`,
  `TestPut_AcceptanceBelongsToTheConfig`, `TestReconcile_AppliesTheStoredAcceptedCodes`,
  `TestRecreateAfterSoftDelete_KeepsAcceptedCodes`.
- `tests/migrate`: `TestKCRESTAgreesWithTheCLI` runs the real CLI and the real REST handler on every one-connector
  corpus case and requires the same decision; `TestKCRESTAgreesWithTheCLI_NamedGapsOnly` does the same for JDBC sink
  configs whose only gaps are named, which no corpus case has, so the accepting side is exercised.

## Related

- `20261203-kafka-connect-rest-api-compatibility.md`
- `docs/operations/kafka-connect-rest-api.md`
- #3567 (REST shim), #3686 (named codes for Debezium-mode refusals), #3687 (pins which classes a create accepts)
