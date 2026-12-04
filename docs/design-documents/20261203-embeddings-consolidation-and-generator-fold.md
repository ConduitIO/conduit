# Embeddings consolidation on `ai.embed` and the generator fold

> Drift status (2026-12-03): new design; no earlier design existed for #2957 or #2959. See "Drift check
> (2026-12-03)" at the end.

## Summary

Two catalog overlaps from the catalog inventory (#2951) have issues (#2957, #2959) but no design. This doc
supplies it.

1. **Embeddings.** Make `ai.embed` (`ConduitIO/conduit-processor-ai`) the one documented embedding processor and
   deprecate the built-ins `openai.embed` and `cohere.embed` on the announce, warn, remove policy: announce v0.23,
   warn v0.24, remove v0.25 (ROADMAP.md lines 432, 590, 645; the issue's v0.21/v0.22/v0.23 dates are superseded).
   The built-ins are **not** configuration-compatible with `ai.embed`: the record shape differs, `dimensions` has
   no equivalent today, and `ai.embed` needs egress and secret grants the built-ins do not. So there is no
   automatic translation: every built-in configuration either maps exactly, or is refused with a coded
   explanation and a recipe. Nothing is converted silently.
2. **Generator.** Add a seeded, deterministic mode and more field types to the built-in `generator` connector,
   additively. Do not carry over FHIR/HL7, LLM generation or schema-driven generation. Fix two defects found while
   checking the premises.

Roadmap item: v0.23 "Consolidate embeddings on `ai.embed` ... and fold `enhanced-generator` and the labs
`textgen` intent into the built-in `generator`" (ROADMAP.md lines 432-435). This PR is the design only (Tier 3).
The implementation PRs are Tier 2 (processors, connectors, CLI) or Tier 3 (docs). Nothing here touches the
engine data path; no PR in this plan changes ack, position or checkpoint logic.

## Context

Checked against `origin/main` (`2fe12b8c`), the `ConduitIO/conduit-processor-ai`, `conduit-connector-generator`
and `conduitio-labs` repositories (fetched 2026-12-03).

- **Built-in embedding processors.** `openai.embed` is registered under that name (`registry.go:69`); its
  specification says `openai.embeddings` (`impl/openai/embeddings.go`). `cohere.embed` is `impl/cohere/embed.go`.
  - `openai.embed` parameters: `field` (default `.Payload.After`), `api_key` (required), `model` (required),
    `dimensions`, `encoding_format`, `user`, and `max_retries`, `initial_backoff` (ms), `max_backoff` (ms),
    `backoff_factor`. It sends one request per record and **overwrites `field`** with the vector as JSON text
    in `opencdc.RawData`, so the source text is gone. If the response has no data it writes `null`
    (`embeddings.go`, the `len(resp.Data) > 0` branch, then `json.Marshal` of a nil slice): a silent
    corruption of the record, UNVERIFIED by a run, read in code.
  - `cohere.embed` parameters: `model` (default `embed-english-v2.0`), `apiKey`, `inputType` (required for v3
    models), `inputField`, `outputField` (both default `.Payload.After`), `maxTextsPerRequest` (96),
    `backoffRetry.count` (default **0**, no retries), `.factor`, `.min`, `.max`. It writes the vector as
    **zstd-compressed JSON bytes**, and sets metadata `cohere.embed.model`.
  - Both return a short result at the first error (`append(out, sdk.ErrorRecord{...})`), which the engine retries
    for the missing records (`20261016-processor-batch-api.md`, drift item 3).
- **`ai.embed`.** `embed/config.go` in `conduit-processor-ai` at `6224a5e8`. Providers `openai`, `voyage`,
  `cohere`, `ollama`. `inputField` default `.Payload.After.text`, `outputField` default `.Payload.After.vector`,
  written as a **native array** (not bytes: `embed/processor.go`, `attachEmbedding`, explains why bytes corrupt
  across the protobuf boundary), with `ai.embedding.provider`, `.model`, `.dimension`, `.tokensUsed` metadata.
  The OpenAI request body carries `input` and `model` only (`embed/openai.go:138`): **no `dimensions`,
  `encoding_format` or `user`**. Credentials are `openai.authSecretRef` and the like, host-injected; the pipeline
  needs `sdk.egress.allow` and `sdk.egress.secretRefs`, and the operator needs `processors.egress.enabled`,
  `processors.egress.allow` and `processors.egress.secret-refs` (`pkg/conduit/config.go:312-336`), plus
  `CONDUIT_SECRET_<name>="Bearer <key>"` in the environment (`templates/postgres-pgvector-rag/pipeline.yaml`).
  The egress ceiling is **deny-all by default** (`config.go:312-322`). With it closed every call fails with
  "egress is not enabled for this processor" (`pkg/plugin/processor/egress/service.go:298`). A per-record
  failure that never clears is a livelock under the default DLQ (#2997, bounded only when
  `max-same-record-retries` is set, #3521).
  - Released as v0.1.0 (2026-08-02) and installable with `conduit processor-plugins install ai.embed`
    (`cmd/conduit/root/processorplugins/install.go`). `main` is two commits ahead (SDK v0.8.0, archived Avro codec
    dropped), and Conduit pins processor-sdk v0.10.1. A standalone processor must be rebuilt to pick up SDK
    changes (processor-sdk v0.10.0 notes).
- **Deprecation precedent.** `connector.protocol_deprecated` is a logged warning with a stable code and a gauge,
  once per plugin per process (`pkg/plugin/connector/standalone/protocol_deprecation.go`), with a runbook
  (`docs/operations/plugin-protocol-deprecated.md`). `pipelines lint` surfaces advisory findings with a stable
  code (`config.lint_warning`, `cmd/conduit/internal/validate/engine.go:156-163`). There is no runtime `--json`
  surface for pipeline warnings.
- **`generator`.** Built-in, `conduit-connector-generator` v0.11.0 (`go.mod:15`), SDK v0.18.1. Types `int`,
  `string`, `time`, `bool`, `duration`. No acceptance test (`docs/catalog-inventory.md:31`). Used by 56 files
  outside the design docs, among them every `benchi` shape. Facts that matter for a seeded mode, all read in
  `config.go`, `source.go`, `internal/generator.go`, `internal/combined.go`:
  - Randomness is the global `math/rand`; `randomStructuredData` ranges over a **map**, so even with a fixed seed
    the draw order per field would change on every run.
  - `Combine` picks the collection with `rand.Intn`, and the collection order comes from ranging over
    `GetCollectionConfigs()`, a map: the index `i` in a position `i:count` is not stable across runs.
  - `Source.Open` ignores its position argument; the counter and `recordCount` restart at 0 on every start, so a
    finite `recordCount` is produced again in full after a restart. That is replay (at-least-once), not loss.
  - **A defect.** `FormatConfig.knownType` compares case-insensitively (`config.go`), but the generators switch on
    the exact string and call `panic` in the default case. `format.options.id: INT` passes validation and panics
    at the first `Read`. UNVERIFIED by a run, read in code.
- **`enhanced-generator`** (`conduitio-labs`, not archived, pushed 2026-10-08, Apache-2.0): realistic string types
  via `github.com/brianvoe/gofakeit/v6` v6.28.0 (MIT), FHIR/HL7 formats, an unwired obfuscator. **`textgen`**
  (`conduitio-labs/conduit-processor-textgen`) is archived (verified 2026-12-03).

## Constraints

- **No default changes.** Every existing `generator` configuration produces the same records, with the same
  positions, keys and metadata, as v0.11.0. `ai.embed` and the built-ins keep working until v0.25.
- **Fail closed in migration.** A built-in configuration that has no exact `ai.embed` equivalent is reported and
  refused, never converted approximately (invariant 6: a different vector shape changes data).
- **Deprecation policy.** Announce, warn, remove, at least two minor versions (CLAUDE.md).
- **No new dependency without justification.** And no privileged vendor path (CLAUDE.md, "Things to never do").
- **Errors are API.** New refusals carry a stable code, the config path and a fix.
- **Performance.** The unseeded generator path must not slow down; `benchi` shapes use it.

## Decision

### Embeddings

1. **`ai.embed` is the documented path.** Docs, `llms.txt`, the processor list, `catalog-inventory.md`, the RAG
   templates and the generate capability table point at it. The built-ins are listed as deprecated with the
   replacement.
2. **Parity first, then announce.** Before v0.23 announces, `ai.embed` gains the one missing capability that
   changes data: `openai.dimensions`. It is sent as `dimensions` in the request. `encoding_format: base64`
   and `user` are not added: `base64` is not a vector the downstream expects, and `user` only labels requests at
   the provider (dropped with a non-blocking note). A new `ai.embed` release (v0.2.0) is built on processor-sdk
   v0.10.1 and published to the signed registry.
3. **Exact mapping or a refusal.** `conduit pipelines lint` reports `config.processor_deprecated` for
   either built-in, with a recipe. It names an `ai.embed` configuration only when one is exact:

   | Built-in parameter | `ai.embed` | Exact? |
   | --- | --- | --- |
   | `openai.embed` `model`, `field` (as input) | `model`, `inputField` | yes |
   | `openai.embed` `dimensions` | `openai.dimensions` (new, point 2) | yes after v0.2.0 |
   | `openai.embed` `api_key` | `openai.authSecretRef` + engine secret grant + environment secret | a move, not a rename: reported as an operator action |
   | `openai.embed` `max_retries`, `initial_backoff`, `max_backoff`, `backoff_factor` | `maxRetries`, `retryBackoff.min/max/factor` | no: the built-in retries every error, `ai.embed` only 429 and 5xx; reported |
   | `openai.embed` `encoding_format` = `base64` | none | refused |
   | `openai.embed` `user` | none | dropped, note |
   | `cohere.embed` `model`, `inputType`, `inputField`, `maxTextsPerRequest` | `model`, `cohere.inputType`, `inputField`, `maxTextsPerBatch` | yes for the v3 models; `inputType: image` refused; a v2 model with no `inputType` is refused because `ai.embed` always sends one (whether Cohere accepts that for v2 is UNVERIFIED) |
   | `cohere.embed` `backoffRetry.count` (default 0) | `maxRetries` (default 5) | no: the default changes from no retry to five; the recipe writes it explicitly |
   | any `outputField` / `field` that is a whole side (the default `.Payload.After`) | none | **refused**: `ai.embed` writes a native array into a field of a structured payload and keeps the text; the built-ins replace the whole side with JSON text (openai) or zstd bytes (cohere) |
   | metadata `cohere.embed.model` | `ai.embedding.model` | renamed key: reported |

   The refusal text gives the recipe (an `ai.embed` block with an explicit `outputField`, and a note that a
   consumer which decompressed the cohere bytes or parsed the JSON text must read a native array instead).
   #2957's acceptance test ("runs both on the same input and compares output shape") is replaced: the output
   shapes differ by design, so the test pins the differences in the table above against recorded provider
   responses and fails if either side changes.
4. **Announce (v0.23):** changelog, docs, specification descriptions ("Deprecated: use `ai.embed`"), the lint
   rule. **Warn (v0.24):** a log warning with code `processor.deprecated` once per processor instance per
   process start, naming the replacement and `removal_release`, a gauge `conduit_processor_deprecated{plugin}`
   (as `conduit_plugin_protocol_deprecated`), and a runbook entry `docs/operations/processor-deprecated.md`.
   **Remove (v0.25):** the registrations are removed. A stored pipeline that still names one fails to start with
   the coded error `processor.removed` naming `ai.embed` and the recipe, not a generic "plugin not found"; the
   pipeline degrades and nothing is rewritten.
5. **Egress is a prerequisite, and it fails closed at the lint step.** Moving to `ai.embed` needs the operator to
   open the engine ceiling. The recipe says so, and the lint rule warns when a pipeline requests
   `sdk.egress.*`. Detecting a closed ceiling at pipeline start (so the failure is one coded error and not one
   per record) is the engine's job for every standalone processor and is out of scope here; it is listed as a
   dependency of the v0.25 removal because without it the migration's likeliest mistake is a livelock.
   A second prerequisite is the process timeout (#3487, merged 2026-12-04, `3161e55c`): a standalone processor's
   `Process` runs under `sdk.process.timeout`, default 5m, host-reserved and never forwarded to the guest. On expiry
   the guest is terminated, `processor.timeout` is returned per record and both engines degrade the pipeline (the
   code is on the engine-fatal list). `ai.embed` can reach that: one sub-batch can spend 6 attempts x 30s
   `requestTimeout` plus about 15.5s of backoff, about 195s at the defaults, and a `Process` call holding more
   than 96 records runs sub-batches one after another, so two slow sub-batches pass 5m. The built-ins are not WASM
   and have no such bound. The recipe therefore sets `sdk.process.timeout` explicitly from `maxTexts` per call and
   `requestTimeout` x `maxRetries`, and the lint rule warns when the product exceeds the timeout in force.
   Degrading is fail closed (the batch is unacked and replays), but a pipeline that degraded on a slow provider
   was working before the migration. Computed from the configuration and the PR text, not run (UNVERIFIED).
6. **Bug fix before announce.** `openai.embed` returns a coded error (`processor.embedding_empty`) instead of
   writing `null` when the response has no data. It ships with its regression test. It is fixed, not documented,
   because the deprecation period is two minor versions long.

### Generator

1. **Defect fix first.** Normalize the type to lower case when the generator is built, so every value that
   validation accepts generates. An unknown type is a configure-time error with the stable code
   `GENERATOR_UNKNOWN_FIELD_TYPE` (precedent: the Kafka connector's `KAFKA_*` codes), never a `panic`. Test:
   `INT` and `Int` generate; an unknown type fails `Open`.
2. **`seed` (optional, int64).** Unset means today's behaviour exactly. Set, record `n` of collection `c` is a
   pure function of `(seed, c, n, config)`:
   - a PCG stream per record, seeded from `(seed ^ hash(c), n)`, so nothing depends on how many records came
     before, on the order of other collections, or on map iteration; fields are drawn in sorted key order;
   - collections are ordered by name, so the index in a position (`i:count`) is stable;
   - the operation and the collection choice are drawn from the same per-record stream;
   - `time` and `duration` fields derive from a fixed epoch and `n`, not from the wall clock. The metadata
     `opencdc.createdAt` stays wall-clock and is **excluded** from the reproducibility contract (stated in the
     README and in the property test);
   - positions stay `strconv.Itoa(count)`, so there is no serialized-format change. A restart replays from
     record 1 as today (at-least-once). Resuming from the position is not built: with several collections the
     combined position names only the last generator, so it would need a new position format, and nothing needs
     it.
   - The values for a given `(seed, config)` are stable across patch releases. Changing the algorithm is a
     breaking change with a release note.
3. **New field types**, all deterministic under a seed: `uuid`, `float`, `name`, `email`, `employeeid`,
   `ordernumber`, `ssn`, `creditcard`. They are implemented in-tree over the embedded word list
   (`internal/words.txt`); `gofakeit` is not added (see Alternatives). `ssn` draws only from ranges that are never
   issued (area 000, 666 and 900 to 999), and `creditcard` produces Luhn-valid numbers under a documented test
   prefix, so generated data cannot be a real person's identifier or card. `ordernumber` is `ORD-<uuid>`.
4. **Not carried over:** FHIR, HL7 v2/v3 (use the `file` format with fixtures), the structured key `{"id": ...}`
   (a `field.set` on `.Key` does it), the unwired obfuscator, the `collection` metadata key (the generator already
   writes `opencdc.collection`), and the committed binary.
5. **Not built here: schema-driven generation and LLM-assisted generation.** Schema-driven generation needs a
   mapping from Avro and JSON Schema types, logical types and unions to generated values, a decision about
   registry access from a built-in connector, and determinism rules for each; it is its own design if there is
   demand. LLM generation is networked and non-deterministic and the generator's default is deterministic; a
   pipeline that wants it composes `generator` with `openai.textgen` or `ollama.request`, which exist.
6. **Housekeeping.** An SDK acceptance test for the generator (`sdk.AcceptanceTest`), docs, connector README and
   `llms.txt`/`llms-full.txt` (which embed connector versions: `make check` after the `go.mod` bump), and a README
   pointer plus archive for `enhanced-generator`. `textgen` is already archived.

## Alternatives considered

**Embeddings: keep both built-ins and `ai.embed` indefinitely.** Lost because it splits docs, bugs and fixes three
ways, which is what #2957 was opened to stop, and because two of the three paths cannot be bounded by the host
egress policy the way `ai.embed` is.

**Embeddings: translate built-in configs to `ai.embed` automatically.** Lost because the record shape differs
(whole-side JSON or zstd bytes against a native array in a named field), `dimensions` has no equivalent, and the
secret moves out of the pipeline file. An automatic rewrite would change what downstream receives (invariant 6).
The refusal with a recipe is the exact-or-nothing rule `migrate` already follows.

**Embeddings: make `ai.embed` write the built-in shapes for compatibility.** Lost because the native-array shape
was chosen to survive the protobuf boundary, and a `[]byte` in a nested field corrupts (`processor.go`,
`attachEmbedding`). It would also re-import the zstd framing into a new processor.

**Embeddings: keep the built-ins and only mark them deprecated, no runtime warning.** Lost because the policy is
announce, warn, remove, and a silent removal breaks stored pipelines.

**Generator: adopt `gofakeit`.** Lost because it is a new dependency of a built-in connector and the binary, and
because "same seed, same records" across upgrades needs us to own the algorithm; a vendor library may change its
output between minor versions. Per-instance seeding (`gofakeit.New(seed)`) would make a single run reproducible,
not a release.

**Generator: one `rand.Rand` per generator, seeded once, and a skip-ahead on resume.** Lost because the stream
position depends on every earlier draw, so collection order, operation choice and map order all leak into it;
and resume would still need a new position format. A per-record stream is O(1) and has no such dependency.

**Generator: fold the labs fork as a whole.** Lost because it carries a `panic` on an unknown type, writes
`collection` instead of `opencdc.collection`, commits a binary, and its extra formats serve one domain.

## Failure modes

| Failure | Effect | Prevention or detection |
| --- | --- | --- |
| A user switches to `ai.embed` and drops the output shape change | Downstream reads an array where it expected JSON text or zstd bytes | The lint rule refuses whole-side outputs and states the shape change; the recipe names the consumer change |
| Process timeout shorter than the provider calls | `processor.timeout`, guest terminated, pipeline degraded (fatal, unacked records replay) | Recipe sets `sdk.process.timeout`; lint compares it with `requestTimeout` x `maxRetries` x sub-batches (UNVERIFIED by a run) |
| Egress ceiling closed | Every embed call fails; the default DLQ livelocks on the first record | The recipe and the lint warning; engine-level fail-fast at start is a dependency of v0.25 (UNVERIFIED that no such check exists beyond `egress/service.go:298`) |
| `dimensions` silently dropped | Vector size differs from a pgvector `dimension` | `openai.dimensions` is added first; `dimensions` set on a config that cannot map is refused |
| Built-in `openai.embed` writes `null` on an empty response | A record with no vector, ack'd | `processor.embedding_empty` and a regression test (decision, Embeddings point 6) |
| `ai.embed` registry artifact older than the host SDK | Behaviour differs from the tested one | v0.2.0 built on processor-sdk v0.10.1 before announce |
| Removal breaks a stored pipeline | Pipeline will not start | `processor.removed` with the recipe; no rewrite of stored config |
| Seeded records differ between runs | Test data not reproducible | Per-record stream, sorted keys, sorted collections, no wall clock; property test over records 1..N; `opencdc.createdAt` excluded and stated |
| `ssn` or `creditcard` produce a real identifier | Test data contains a real person's data | Never-issued SSN ranges, documented test card prefix, a test that asserts both |
| The unseeded path slows down | `benchi` shapes regress | Seed machinery only when `seed` is set; a `benchi` run on the existing shapes in the PR (performance claims need benchi) |
| Uppercase type panics at `Read` | A source crashes on a config validation accepted | Fixed first, with a regression test |

## Upgrade, rollback and compatibility

- **Generator.** Additive keys. A pipeline written for v0.11.0 behaves the same. A pipeline using `seed` or a new
  type fails validation on an older generator with an unknown-parameter error, so it never runs differently.
  Rollback means removing the keys.
- **Embeddings.** v0.23 changes no behaviour except the `openai.embed` empty-response fix (a release note: a
  response that used to write `null` now fails the record). v0.24 adds a warning. v0.25 removes the built-ins; a
  pipeline that names one fails at start. Rollback to v0.24 restores them. There is no stored-format change.
- **Registry.** `ai.embed` v0.2.0 needs a rebuild and signing with the registry deploy key
  (`registry-resign-depends-on-write-deploy-key`); a missing key shows up as an SSH push denial, so check
  `/keys` first.

## Observability

- The lint finding `config.processor_deprecated` and the runtime warning `processor.deprecated` carry
  `plugin`, `replacement` and `removal_release`. The gauge `conduit_processor_deprecated{plugin}` is 1 while a
  deprecated processor is configured. A runbook entry covers symptom, diagnosis and the recipe.
- `processor.removed` and `processor.embedding_empty` are stable error codes; `GENERATOR_UNKNOWN_FIELD_TYPE` is
  the connector's.
- The generator reports the seed it ran with in a start-up log line, so a run can be reproduced.

## Tests

- **Equivalence pins:** both built-ins and `ai.embed` over recorded provider responses; the mapping table above is
  the expected diff (parameter, shape, metadata).
- **Lint:** every row of the mapping table, including each refusal.
- **Generator:** property test, same `(seed, config)` gives the same key, operation, payload, collection and
  position for records 1..N (rapid), including with several collections and map-order shuffles; existing
  configurations byte-identical to v0.11.0 records (frozen reference); uppercase types; unknown type;
  `ssn` and `creditcard` ranges; the SDK acceptance test; a `benchi` run on an existing generator shape.

## PR breakdown

| PR | Content | Repo | Tier | Release |
| --- | --- | --- | --- | --- |
| E-0 | `openai.embed` empty response error and regression test | `conduit` | 2 | v0.23 |
| E-1 | `ai.embed` `openai.dimensions`, SDK v0.10.1 rebuild, v0.2.0 release and registry publish | `conduit-processor-ai` | 2 | v0.23 |
| E-2 | Announce: docs, `llms.txt`, descriptions, `catalog-inventory.md`, ROADMAP, generate capability table | `conduit` | 3 | v0.23 |
| E-3 | Mapping, lint rule and recipe, equivalence pins | `conduit` | 2 | v0.23 |
| E-4 | Warn: runtime warning, gauge, runbook | `conduit` | 2 | v0.24 |
| E-5 | Remove: registrations, `processor.removed`, dependency cleanup | `conduit` | 2 | v0.25 |
| F-1 | Generator: case fix, coded error for unknown types | `conduit-connector-generator` | 2 | v0.23 |
| F-2 | `seed` and the deterministic engine, property test, benchi run | `conduit-connector-generator` | 2 | v0.23 |
| F-3 | New field types, acceptance test, README | `conduit-connector-generator` | 2 | v0.23 |
| F-4 | `go.mod` bump, `make check`, docs and `llms.txt`, `enhanced-generator` pointer and archive | `conduit`, `conduitio-labs` | 3 | v0.23 |

## Open questions

1. Where does a closed egress ceiling get detected at start (engine, for every standalone processor)? It gates
   E-5, not E-1 to E-4. Needs DeVaris's decision on scope.
2. Whether the `processor.removed` error should also be returned by `pipelines validate` for stored configs
   (offline) at v0.24. Default in this doc: lint only.
3. Whether schema-driven generation is wanted at all (it is not scheduled).

## Related

- #2957, #2959, catalog inventory #2951 (`docs/catalog-inventory.md`, "Overlaps inside Conduit").
- `docs/design-documents/20260724-ai-pipeline-components.md` (Decision 2, "Reconciliation": it kept the built-ins
  and explicitly deferred their deprecation; this doc takes that decision).
- `docs/design-documents/20260726-wasm-host-egress-capability.md`, `docs/operations/outbound-http-egress.md`.
- `docs/design-documents/20261016-processor-batch-api.md` (short-result handling of the built-ins).
- `docs/design-documents/20261203-v023-catalog-plan.md`.

## Drift check (2026-12-03)

Status: new design, premises of the issues checked. Verdict on the two issues: **amend** (#2957: schedule,
acceptance test and warning surface; #2959: textgen done, a defect and two determinism traps found).

Checked against `origin/main` at `2fe12b8c` and the repositories named in Context, with `git grep`, `git show`
and `gh api` reads of files, releases and repository state. Nothing was executed against a provider, the
registry or a running Conduit.

| Premise (issue) | Result |
| --- | --- |
| #2957: `ai.embed` v0.1.0 is in the registry and acceptance-tested | Release v0.1.0 exists (2026-08-02) and `embed/acceptance_test.go` is in the repository. That the signed registry index lists it is stated in `templates/postgres-pgvector-rag/README.md` and `catalog-inventory.md:24`; not re-checked (UNVERIFIED). `main` is two commits ahead of the release. |
| #2957: announce v0.21, warn v0.22, remove v0.23 | Superseded: ROADMAP.md moves it to announce v0.23, warn v0.24, remove v0.25. The two-minor rule still holds. |
| #2957: built-ins named `openai.embed` and `cohere.embed` | The registered names. The OpenAI specification name is `openai.embeddings`. |
| #2957: `ai.embed` "bundled or installable with one command" | `conduit processor-plugins install ai.embed` exists (`install.go`); not run. It is not bundled. |
| #2957: a config mapping "verified by running both on the same input and comparing output shape" | Cannot hold: the shapes differ by design (JSON text, zstd bytes, native array). Replaced by a pinned diff. |
| #2957: the warning "appears in `--json` output where pipeline warnings surface" | There is no runtime `--json` warning surface. The advisory surface is `pipelines lint` (`config.lint_warning`); runtime warnings are logs with a code and a gauge. |
| #2957: `ai.embed` is a drop-in subset-superset of the built-ins | False for `dimensions`, `encoding_format`, `user`, the retry model and the output shape. |
| #2959: `textgen` "is being archived" | Done: archived (verified). |
| #2959: `enhanced-generator` to be archived with a pointer | Not done: not archived, last push 2026-10-08. |
| #2959: seeded runs reproducible via a `seed` parameter | Not as stated: map iteration and the global RNG, in both the field draws and the collection order, would make a fixed seed insufficient. Decision point 2 fixes it. |
| #2959: invalid field types fail at configure time with a code, not a panic | Partly: unknown types do fail validation, but without a stable code, and a case difference passes validation and panics at `Read` (read in code, not run). |
| #2959: LLM-assisted generation "behind the same egress capability as `ai.embed`" | The host egress capability is for standalone WASM processors; a built-in connector is not one. Whether `connector-egress.md` covers it was not examined (UNVERIFIED). Cut regardless. |
| #2959: "existing `generator` configs behave unchanged" | Holds as a constraint; the `benchi` shapes depend on it (56 files use `builtin:generator`). |

Engine changes since November (`debezium.encode` #3183, per-code `--accept-gaps` #3506 and #3527, kc lint/diff #3507,
the recovery bound #3521, the processor timeout #3487, the engine-fatal list, the shared DLQ #3508):
only #3487 changes a premise here. #3521's bound is off by default, which is why the egress livelock is a failure
mode and why the lint step carries the warning. #3487 merged 2026-12-04 and **does** change a premise: `ai.embed` is a
standalone WASM processor, so `sdk.process.timeout` (default 5m) now bounds its whole `Process` call, which the
retry settings can exceed (Decision, Embeddings point 5). The built-ins are Go and unaffected.

UNVERIFIED:

- The registry index entry for `ai.embed` v0.1.0 and a clean `conduit processor-plugins install ai.embed`.
- That Cohere rejects or accepts `input_type` for the v2 models (the mapping refuses the case either way).
- That `openai.embed` writes `null` on an empty response and that an uppercase generator type panics: both
  read in code, neither run.
- That no engine check fails fast on a closed egress ceiling beyond the per-call error.

## Effort estimate (2026-12-03)

Model: build days per PR plus review rounds. A Tier 1 PR takes 4 review rounds and a Tier 2 or Tier 3 PR takes 2
(Tier 3 is counted as Tier 2). A round is 0.5 to 2 h of agent time (0.0625 to 0.25 day; 1 h, 0.125 day, is the
point; 8 h per agent-day). Human sign-off wait and release-signing latency are not counted. Unit is agent-days.
No PR here is Tier 1.

| PR | Scope | Tier | Build days | Rounds | Review days (point) | Total point |
| --- | --- | --- | --- | --- | --- | --- |
| E-0 | `openai.embed` empty-response error, regression test | 2 | 0.25 | 2 | 0.25 | 0.5 |
| E-1 | `ai.embed` `openai.dimensions`, SDK rebuild, v0.2.0, registry publish | 2 | 1.5 | 2 | 0.25 | 1.75 |
| E-2 | Announce: docs, `llms.txt`, descriptions, inventory, ROADMAP, capability table | 3 | 0.75 | 2 | 0.25 | 1.0 |
| E-3 | Mapping table, lint rule and recipe, equivalence pins | 2 | 1.5 | 2 | 0.25 | 1.75 |
| E-4 | Warn: runtime warning, gauge, runbook | 2 | 1.0 | 2 | 0.25 | 1.25 |
| E-5 | Remove: registrations, `processor.removed`, dependency cleanup | 2 | 1.5 | 2 | 0.25 | 1.75 |
| F-1 | Generator case fix, coded unknown-type error, regression test | 2 | 0.5 | 2 | 0.25 | 0.75 |
| F-2 | `seed`, per-record stream, property test, `benchi` run | 2 | 1.5 | 2 | 0.25 | 1.75 |
| F-3 | New field types, acceptance test, README | 2 | 2.0 | 2 | 0.25 | 2.25 |
| F-4 | `go.mod` bump, `make check`, docs and `llms.txt`, `enhanced-generator` pointer and archive | 3 | 0.5 | 2 | 0.25 | 0.75 |
| Total | 10 PRs, all Tier 2/3 (20 rounds) | | 11.0 | 20 | 2.5 | 13.5 |

Range: 20 rounds at 0.0625 to 0.25 day, 1.25 to 5.0 review days, so 12.25 to 16.0. Embeddings alone (E-0 to E-5):
6.5 build + 1.5 review = 8.0 (7.25 to 9.5 at the range ends); generator alone (F-1 to F-4): 4.5 + 1.0 = 5.5.
The 13.5 total is the review figure of this PR, adopted (E-1, E-3, E-4, F-2 and F-3 lowered).

Priced separately and not in the total: schema-driven generation (own design 0.75 build, Tier 3, 1.0 total; then
about 4.0 build, Tier 2, 4.25 total), not scheduled.

Uncertainty drivers:

- **#3487's default (5m) against `ai.embed`'s retry budget** is computed, not measured; if a provider's real
  latency makes the lint rule noisy, E-3 grows by about 0.5 day.
- **E-1 depends on the registry signing key and a rebuild of the WASM artifact.** A missing deploy key blocks
  publish; the cost of getting access is not counted.
- **E-5 depends on the egress fail-fast decision** (open question 1). If the engine work is added to this plan it
  is a Tier 1 PR (+1.5 to 2.5 days with 4 rounds).
- **F-3's realism.** In-tree generators over a word list are less realistic than `gofakeit`; if reviewers want
  more, the dependency question reopens.
- **F-2's `benchi` evidence** needs a quiet runner; a noisy run adds a rerun (A/A control, see the engine
  benchmark gate).
- **Doc-only repeat of the schedule.** ROADMAP.md states the dates three times (lines 432, 590, 645); E-2 changes
  all three or none.
