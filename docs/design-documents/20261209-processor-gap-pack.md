# Processor gap pack: close the processors that block `migrate kafka-connect`, and the ones Bento users miss

## Summary

**Status: Proposed (2026-12-09).** Design only. No processor code. Requested by DeVaris on 2026-12-09.

Two groups of users hit missing processors.

1. Kafka Connect users. `conduit migrate kafka-connect` refuses every SMT that has no exact processor. The v0.22 pack
   shipped the framework and nine translators. The rest of the SMTs are refused (`kc.smt_unsupported`).
2. Bento / Redpanda Connect users, who expect `jq`, `compress`, `xml`, `grok` and friends.

This document inventories what exists (it is more than the catalog inventory says), decides reuse, extend, build or
out of scope for each candidate, and specifies the in-scope processors and translators, the proof that each one matches
Kafka Connect, and the order of work. Headline findings:

- **Six of the SMTs need no new processor.** `TimestampRouter`, `ByLogicalTableRouter`, `HeaderToValue`, `DropHeaders`,
  `InsertHeader` and `HeaderFrom` compose from `field.set`, `field.exclude` and `field.rename`; `SetSchemaMetadata` may
  become one `avro.encode` parameter. The work is translators, the oracle, and one destination capability.
- **The blocker for the outbox `EventRouter` and every header SMT is not a processor.** It is that the Kafka
  destination writes no headers outside mirror mode (`conduit-connector-kafka` v0.20.1, `destination/config.go:67-77`).
  `20261110-kafka-connect-smt-pack.md` already scoped the fix as B-A. This document asks to do B-A first.
- **A jq/JMESPath processor already exists and must not be adopted as it is.** `devarispbrown/jsonquery`
  (`processor.go:116-130` at `268208e`) logs and `continue`s past a record that fails, which drops the record
  (invariant 3). It is a rebuild on that design, not a promotion.
- **Strictness is the main design tension.** Kafka Connect casts and masks permissively (narrowing wraps, a missing field
  is skipped). Where Kafka Connect would change a value silently, these processors fail the record with a coded error
  (invariant 6) and the translator says so in a report entry. "Exact" means: identical on every record Kafka Connect
  passes without loss, and a halting coded error on every record where Kafka Connect loses data.

Roadmap item: v0.23 "Rest of the Kafka Connect SMT pack" (ROADMAP.md, v0.23 section) and the "Curated processor
library" consolidation in `docs/catalog-inventory.md:424`. Risk tier: Tier 2 (docs only). The implementation PRs are
Tier 2, except the Kafka destination capability and `PartitionRouting`, which are Tier 1.

## Problem

`conduit migrate kafka-connect` stops at the first SMT it cannot translate exactly. A connector with
`transforms=outbox` (Debezium `EventRouter`), a `TimestampConverter`, a `MaskField` or a `Cast` cannot migrate; the user
keeps Kafka Connect for it, which defeats the replacement story. The same SMTs, written by hand, are possible today only
partly: the catalog inventory marks `Cast`, `MaskField`, `TimestampConverter`, `TimestampRouter`, `ReplaceField` include,
`EventRouter`, `ExtractChangedRecordState`, `PartitionRouting` and `TimezoneConverter` as partial or missing
(`docs/catalog-inventory.md:272-312`).

Users arriving from Bento hit a different list (`docs/catalog-inventory.md:333-400`): `jq`/`jmespath`, `compress` and
`decompress`, `json_schema`, `xml`, `grok`, `protobuf` encode, `log`, `parse_csv`. None of those is a connector problem;
each is a small processor.

## Constraints

- No bespoke transformation DSL (`docs/architecture-decision-records/20260704-no-bespoke-dsl.md`, "settled and not
  relitigated"). jq and JMESPath are allowed as processor parameters (`ROADMAP.md:39-41`); they never become a pipeline
  language. SMTs map 1:1 to processors.
- Invariant 6: no silent coercion, truncation or drop. Every failure is a coded error (`conduiterr.Register`, as in
  `impl/field/set_codes.go:28`) that never quotes a record value (`tplerr`, `errsafe`).
- Invariant 3: a processor never drops a record except by a configured, documented filter semantic.
- Invariant 4: a processor that rewrites the key or the topic changes per-partition ordering; each such processor states
  what it does to the key.
- Emit-if-exact (`20261110-kafka-connect-smt-pack.md`, decision 3): a translator writes processors only for a
  configuration inside the proven subset. Everything else is a blocking refusal naming the construct. A translator
  ships only with committed Kafka Connect oracle output that its processors diff clean against
  (`pkg/kcmigrate/smt/doc.go`, "Core types"; decision 21).
- Fail closed: a processor that cannot tell whether continuing is safe stops with a coded error. Opt-ins that weaken this
  are loudly named parameters, off by default, and never emitted by `migrate`.
- Never change `conduit-connector-protocol`. Nothing here needs it.
- A dependency needs a written justification in the PR (Definition of done).
- Processors that fail records must not merge before the engine-fatal/halting work (A-4 in the 20261110 drift check),
  because the default DLQ otherwise retries a poison record without end.

## Inventory

All entries were read on `main` at `43a2e8559` on 2026-12-09 unless marked.

### Built-in processors (`pkg/plugin/processor/builtin/registry.go:50-78`)

| Processor | Parameters | Notes |
| --- | --- | --- |
| `avro.decode`, `avro.encode` | `field`; encode: `schema.strategy`, `schema.preRegistered.subject/version`, `schema.autoRegister.subject`, `schema.fromRecord.subject` | `impl/avro/*_paramgen.go` |
| `base64.encode`, `base64.decode` | `field` | |
| `clone` | `count` | |
| `cohere.command`, `cohere.embed`, `cohere.rerank`, `openai.embed`, `openai.textgen`, `ollama.request` | provider specific | AI, out of this document |
| `custom.javascript` | `script`, `script.path` | |
| `debezium.encode` | converter, schema registry and `debezium.compat` options (17) | `impl/debezium/config_paramgen.go` |
| `error` | `code`, `message` | |
| `filter` | none (uses `condition`) | |
| `field.convert` | `field`, `type` (`string`, `int`, `float`, `bool`, `time`) | `impl/field/convert.go:52` |
| `field.exclude` | `fields` | any reference the SDK resolver accepts, `.Metadata.<k>` included; `exclude.go:78-86` |
| `field.hoist` | `field`, `name` | |
| `field.rename` | `mapping` | docs state `.Metadata` is a valid target (`rename.go:59`) |
| `field.set` | `field`, `value` (Go template with sprig), `from`, `type` | `.Metadata` and `.Metadata.<k>` are settable (`set.go:60-61, 191`); schema keys of a rewritten side are dropped (`set.go:359`, `431-442`) |
| `flatten` | `field`, `delimiter` | |
| `json.decode`, `json.encode` | `field` | |
| `protobuf.decode` | `field` | Confluent wire format, schema from the registry (`impl/protobuf/decode.go:38-44`) |
| `split` | `field` | |
| `unwrap.debezium`, `unwrap.kafkaconnect`, `unwrap.opencdc` | `field` | |
| `webhook.http` | request, response and `backoffRetry.*` options | |

Answers to the specific questions:

- **`condition`.** Every processor instance has a `Condition` (`pkg/processor/instance.go:57-60`). It is a Go template
  with sprig, evaluated against the `opencdc.Record`, and must print a boolean
  (`pkg/processor/processor_condition.go:41, 53`). It runs before the processor decodes the record, so a condition that
  reads a field of a schema-carrying side sees encoded bytes. That is issue #1937 (open), and the translator works around
  it by removing schema keys first (`NeedsDecoded`, `pkg/kcmigrate/smt/chain.go:1006`).
- **`.Metadata` (headers).** `field.set` and `field.rename` can target `.Metadata` and `.Metadata.<key>`.
  `field.exclude` goes through the SDK `ReferenceResolver`; I did not read the SDK's `.Metadata` delete path, so exclude
  of a metadata key is **UNVERIFIED** (the catalog inventory marks `DropHeaders` Full on the same assumption,
  `docs/catalog-inventory.md:281`). PR-0 verifies it. A key containing dots (`kafka.header.x`) needs the
  `.Metadata["k"]` form; whether `from`/`field` accept it is **UNVERIFIED**.
- **Time functions in the `field.set` template.** Yes. `field.set` parses with `sprig.FuncMap()` (`set.go:173`, sprig
  v3.3.0 in `go.mod:7`), which has `date`, `dateInZone`, `now`, `toDate`, `unixEpoch`. I ran this against `main`:
  `{{ index .Metadata "opencdc.collection" }}-{{ dateInZone "20060102" (div (int64 (index .Metadata "opencdc.createdAt")) 1000000000) "UTC" }}`
  with `opencdc.createdAt=1765324800123456789` printed `orders-20251210`. So a `TimestampRouter` is a `field.set` on
  `opencdc.collection`. The catalog inventory's "no record-timestamp formatting helper" is wrong as a processor gap; what
  is missing is the SimpleDateFormat-to-Go-layout translation and a proof that `opencdc.createdAt` is the timestamp Kafka
  Connect's `record.timestamp()` holds on each source (**UNVERIFIED**, oracle).

### Standalone processors

| Repo | State | Verdict |
| --- | --- | --- |
| `ConduitIO/conduit-processor-ai` | `chunk`, `embed` (OpenAI, Voyage, Ollama, Cohere); last push 2026-12-09 | out of scope (AI) |
| `ConduitIO/conduit-processor-example`, `conduit-processor-template` | templates | not a source of processors |
| `conduit-processor-sdk` | no `examples/` directory on `main` (404 on the contents API) | n/a |
| `conduitio-labs/conduit-processor-hl7` | FHIR to HL7 conversion, 2026-10-08 | out of scope |
| `conduitio-labs/conduit-processor-textgen` | archived stub | n/a |
| `devarispbrown/jsonquery` (`json.query`) | public, Apache-2.0, `type` = `jq` or `jmespath`, `query`; gojq v0.12.14 and go-jmespath v0.4.0 | **rebuild**, see below |
| `devarispbrown/conduit-processor-aggregate` | windowed aggregation, in memory, public | out of scope (state layer, v0.27) |
| `devarispbrown/conduit-processor-sql` | in-memory SQL filter, public | out of scope (`filter` + `condition`; catalog inventory says do not adopt) |

I read the three personal repos from local clones at `268208e`, `440bec1` and `922329c` (2025-06-03). All three show
`continue` in their `Process` loop (`jsonquery/processor.go:127`; `sql/processor.go:183,197`;
`aggregate/processor.go:271-289`). I read `jsonquery` fully; for `sql` and `aggregate` I did not trace whether the
`continue`s drop records, so that is **UNVERIFIED** (it does not change the verdict, both are out of scope).
`jsonquery` also reads only `.Payload.After`, requires it to be non-nil, takes the first jq output and errors on none,
so it has no field targeting and no filter-on-empty semantics.

### What already exists for `migrate kafka-connect`

- Framework and translators: `pkg/kcmigrate/smt` (`doc.go`). Translators registered at `builtin.go`: `Filter`,
  `RegexRouter`, `ReplaceField` (exclude, rename), `ExtractNewRecordState` (default mode), `ExtractField` (`after`),
  `HoistField`, `InsertField` (static, topic), `ValueToKey`, and the predicates `TopicNameMatches`, `HasHeaderKey`,
  `RecordIsTombstone` (which refuses). `Flatten` was removed from the cut (drift item A1). The translator never emits
  for a class it has no oracle diff for (`tests/migrate/smt-oracle/replay/translators_test.go`).
- Capability table, one row per plugin and role (`pkg/kcmigrate/smt/data.go:85-98`). Fields `MetadataToHeaders`,
  `ExplicitPartition` and `HeaderPrefix` exist and are unset for every destination, so every header or partition SMT is
  refused. Rules data: `pkg/kcmigrate/rules/data/` (11 files, Debezium Postgres and MySQL, JDBC, Elasticsearch, S3,
  MirrorMaker, worker).
- Oracle: `tests/migrate/smt-oracle` (Kafka Connect 4.2, Debezium 3.7.0.Final, committed goldens, 17 case files). **The
  nightly re-capture fails today (#3355, open).** `20261110-kafka-connect-smt-pack.md` drift item A6 makes a working
  capture the precondition for any translator. Nothing in this document can merge a translator until #3355 is green.
- The existing plan for the rest of the SMTs is Part B of `20261110-kafka-connect-smt-pack.md` (B-A to B-I, 24.0
  agent-days). **This document refines Part B; it does not replace it.** Where they overlap I say so; where this
  document differs, the difference is called out and listed in _Open decisions_.
- Kafka destination v0.20.1 (`go.mod:16`): writes headers and an explicit partition only with `mirror=true`
  (`destination/config.go:67-77`, `mirror.go`). v0.20.0 added a "message plan" path (`destination/plan.go:40-80`): a record
  whose metadata has `kafka.messages.version=1` and whose payload is a JSON frame of up to 64 messages, each with
  `topic`, `key`, `value` and `headers`, is produced as given. It has no partition field and is tied to
  `debezium.encode` today. Kafka source v0.20.1 marks a null value (`kafka.value.null`) only with
  `emitMirrorMetadata` (`source/config.go:48`).

### Kafka Connect SMT list and where each stands

Apache Kafka 4.2 user guide (https://kafka.apache.org/42/kafka-connect/user-guide/, published 2026-09-29, fetched
2026-12-09): `Cast`, `DropHeaders`, `ExtractField`, `Filter`, `Flatten`, `HeaderFrom`, `HoistField`, `InsertField`,
`InsertHeader`, `MaskField`, `RegexRouter`, `ReplaceField`, `SetSchemaMetadata`, `TimestampConverter`,
`TimestampRouter`, `ValueToKey`; predicates `TopicNameMatches`, `HasHeaderKey`, `RecordIsTombstone`. Debezium stable
transformations index (https://debezium.io/documentation/reference/stable/transformations/index.html, fetched
2026-12-09): topic routing (`ByLogicalTableRouter`), content-based routing, new record state extraction (including
`ExtractChangedRecordState`), outbox event router, message filtering, `HeaderToValue`, `PartitionRouting`,
`TimezoneConverter`, geometry format transformer, decode logical decoding message content, enforce record size, and
connector-specific ones (MongoDB, Neo4j, TimescaleDB, Vitess).
`SchemaChangeEventFilter` is not on that index page. Its options and behaviour are **UNVERIFIED**.

### Bento processor catalog (https://warpstreamlabs.github.io/bento/docs/components/processors/*, fetched live 2026-12-09)

| Bento | Fields (as published) | Failure behaviour (as published) |
| --- | --- | --- |
| `jq` | `query`, `raw`, `output_raw`; gojq; `$metadata`; emits nothing means the message is filtered, several values mean an array | message unchanged, flagged failed |
| `jmespath` | `query` | not stated |
| `compress` | `algorithm` (flate, gzip, lz4, pgzip, snappy, zlib), `level` default -1 | not stated |
| `decompress` | `algorithm` (bzip2, flate, gzip, lz4, pgzip, snappy, zlib) | not stated |
| `json_schema` | `schema`, `schema_path`; payload unchanged | error-handling path |
| `xml` | `operator` (`to_json`), `cast` | not stated |
| `grok` | `expressions`, `pattern_definitions`, `pattern_paths`, `named_captures_only`, `use_default_patterns`, `remove_empty_values`; RE2 | not stated |
| `protobuf` | `operator` (`to_json`, `from_json`), `message`, `discard_unknown`, `use_proto_names`, `emit_unpopulated`, `import_paths`, `bsr[]` | not stated |
| `log` | `level`, `fields_mapping`, `message`; message unchanged | n/a |
| `parse_log` | `format` (syslog 5424/3164), `best_effort`, `default_year`, `default_timezone` | partial result when `best_effort` |
| `parse_csv` | a Bloblang method, not a processor (the methods page lists it) | n/a |

Bento's own error model: a failed message is flagged and **sent onwards** unless `error_handling.strategy: reject` is
set (https://warpstreamlabs.github.io/bento/docs/components/processors/about, fetched 2026-12-09). That is the opposite
of our default and is the reason hosting Bento processors loses (see _Alternatives_).

Dependencies already in `go.mod`: `github.com/klauspost/compress v1.20.3` (line 45, direct),
`github.com/santhosh-tekuri/jsonschema/v6 v6.0.3` (line 56), `google.golang.org/protobuf v1.36.12`, `pierrec/lz4/v4` and
`golang/snappy` (indirect). `gojq` and `go-jmespath` are not in `go.mod`.

## Verdicts

| Candidate | Verdict | Reason |
| --- | --- | --- |
| `EventRouter` (outbox) | **build** `outbox.route`; destination header capability first | no processor composes it: key, value, per-record topic, headers, JSON expansion, op filter in one atomic step |
| `TimestampConverter` | **build** `timestamp.convert` | `field.convert time` has no format string or unix precision (`catalog-inventory.md:293`) |
| `TimezoneConverter` | **build** `timezone.convert`, last of its wave | depends on column type knowledge; least bounded item |
| `Cast` | **build** `field.cast` | per-field type map with lossless-or-fail rules; `field.convert` is one field and loses width |
| `MaskField` | **build** `field.mask` | type-aware null value per type; `field.set` with a constant changes the type |
| `ReplaceField` include | **build** `field.include` | no select processor exists (`impl/field/`); B-6 of the 20261110 drift check |
| `TimestampRouter` | **reuse** `field.set` | verified above |
| `ByLogicalTableRouter` | **reuse** `field.set` + the existing regex translator | topic by `regexReplaceAll`; key augmentation by `field.set` on `.Key` |
| `DropHeaders`, `InsertHeader`, `HeaderFrom`, `HeaderToValue` | **reuse** `field.exclude`, `field.set`, `field.rename`; **extend** the Kafka destination | processors suffice; the destination does not write headers (B-A) |
| `ExtractChangedRecordState` | **build** `cdc.changed_fields`, behind the header capability | needs before/after compare and a header carrier |
| `SetSchemaMetadata` | **extend** `avro.encode` only if the SDK check passes; otherwise refuse permanently | Avro-sink-only, low demand, **UNVERIFIED** |
| `PartitionRouting` | **out of this document**; Part B C1 to C3 of the 20261110 plan, Tier 1 | explicit partition in the destination |
| `SchemaChangeEventFilter` | **translator only**, constant (no processor) | Conduit's native sources emit no schema-change records; **UNVERIFIED** |
| `RecordIsTombstone` | **extend** the Kafka source marker (or `emitMirrorMetadata`), then a condition | translator refuses it today |
| `ExtractNewRecordState` options | already B-H of the 20261110 plan | not repeated |
| `json.query` (`jq`, `jmespath`) | **build** `json.query`, reusing the shape of the personal repo, not its code path | silent drop (invariant 3); needs sandbox flags |
| `compress`, `decompress` | **build** | `klauspost/compress` already a dependency |
| `json.validate` | **extend** the `jsonschema.*` work (`20261203-json-schema-registry-support.md`) | `santhosh-tekuri/jsonschema/v6` is already in `go.mod` |
| `xml` | **build** `xml.decode` (XML to structured) | no composition covers it |
| `csv` | **build** `csv.decode` | Bento exposes it as a Bloblang method only; users need a processor |
| `protobuf.encode` | **build**, Confluent wire format only | symmetrical to `protobuf.decode` |
| `grok` | **build** `grok.parse`, RE2 | no composition covers it |
| `log` | **build** `log` (message unchanged) | one hour of work, real debugging value |
| `parse_log` | out of scope | demand not evidenced |
| bloblang `mapping`, `mutation` | **out of scope**, ADR | bespoke DSL |
| `awk` | out of scope | bespoke scripting language |
| `command` (run a process) | **out of scope** | arbitrary process execution breaks the sandbox model; `custom.javascript`, WASM, and `webhook.http` cover the cases |
| `dedupe`, `cache`, `group_by`, windowed aggregates | **out of scope** | state layer, ADR `20261008-state-layer-scope-windows-and-bounded-lateness.md` |
| `branch`, `switch`, `workflow`, `rate_limit` | **out of scope** | engine items, not processors |

## Design

### Shared rules (every processor below)

1. **Names.** Built-ins use the existing dotted names. Option names that mirror an SMT keep the SMT's option name
   verbatim (for example `table.field.event.key`), so the translator is a direct map and a Kafka Connect user can find
   the parameter. Processors that are not SMTs use Conduit style (`field`, `fields`).
2. **Record semantics.** Every processor states four cases:
   - *structured*: the normal case.
   - *raw*: a processor that needs structure fails with `<processor>.not_structured`. It never decodes raw bytes
     implicitly. The user places `json.decode` first.
   - *nil side* (delete's after-image, a Kafka tombstone): defined per processor, never an empty row.
   - *error record* (already an `sdk.ErrorRecord`): passed through untouched by the engine; processors do not see it.
   Per-processor tables below list only deviations.
3. **Errors.** A failure returns `sdk.ErrorRecord` with a registered `conduiterr` code, the config path, and a fix, and
   quotes no record value. The record then follows the pipeline's DLQ policy (route to the DLQ or halt). No processor
   logs and continues. A configured filter semantic (outbox delete, `jq` with no output under `on.empty: filter`) returns
   a filtered record, counted in a metric, never silently.
4. **Schema.** A processor that changes a side's type or shape drops that side's schema subject and version keys, as
   `field.set` and `flatten` do (`set.go:359`). It never registers a schema under the source's subject. A side that
   carries a schema is refused (`<processor>.schema_side_unsupported`) unless the processor documents how its output
   schema is derived. This matches decision 8 of the 20261110 doc.
5. **Types.** Structured data from JSON sources has `float64` numbers; data from Postgres and MySQL has the connector's
   Go types. A processor never guesses between them. It checks the runtime type against what the config declares and
   fails with `<processor>.type_mismatch` on a surprise.
6. **Translator rule.** One translator per SMT in `pkg/kcmigrate/smt`, registered by class, emitting only inside the
   proven subset. Every refusal uses a code in `RefusalCodes` and names the construct and the fix. Added codes are
   `kc.smt_*` as the existing ones. A behavioural difference that is fail-closed (the processor halts where Kafka
   Connect would have lost data) is a non-blocking report entry with its own code, not a silent difference.
7. **Parity proof.** For each SMT: an oracle suite under `tests/migrate/smt-oracle/cases/` with input records covering
   the null, missing, type-edge and tombstone cases; Kafka Connect 4.2 and Debezium 3.7.0.Final output committed under
   `goldens/`; a Go test in the required `test` job that feeds the committed inputs through the emitted processor chain
   and diffs against the goldens with the existing `compare.go` helper. No Docker in that test. The Docker capture stays
   in the nightly oracle workflow. A case where Conduit intentionally differs (strictness) is recorded as an expected
   difference with the code that reports it. **Every Kafka Connect behaviour I describe below is from the public docs
   or from memory of the Kafka source and is UNVERIFIED until its oracle case is committed.** The oracle is the
   authority, not this document.
8. **Properties.** `pgregory.net/rapid` properties use the generators in
   `impl/internal/recordgen`. Each processor lists its properties. Fuzz targets are added for every parser a processor
   introduces (SimpleDateFormat translator, `xml`, `csv`, `grok`, `jq` query parse).
9. **Docs.** Each processor gets its generated reference page (the `z_examples_exporter_test.go` pattern), an entry in
   `llms.txt` and `llms-full.txt` (`make check` catches drift), and a recipe for the ROADMAP "Processor cookbook"
   item (`ROADMAP.md:764`; no cookbook directory exists yet, so the recipe is a docs-source page, path **UNVERIFIED**).
   Each recipe is a runnable pipeline YAML with the equivalent Kafka Connect config shown above it.

### Wave 1: SMT parity

#### 1. `outbox.route` (Debezium `EventRouter`), the priority

Parameters (Debezium names, `table.` prefix kept): `table.field.event.id` (`id`), `table.field.event.key`
(`aggregateid`), `table.field.event.timestamp`, `table.field.event.payload` (`payload`), `table.field.event.schema.version`,
`table.expand.json.payload` (false), `table.json.payload.null.behavior` (`ignore`), `table.json.payload.empty.array.behavior`
(`ignore`), `table.fields.additional.placement`, `table.field.additional.missing` (`error`), `table.op.invalid.behavior`,
`route.by.field` (`aggregatetype`), `route.topic.regex` (`(?<routedByValue>.*)`), `route.topic.replacement`
(`outbox.event.${routedByValue}`), `route.tombstone.on.empty.payload` (false). Defaults from
https://debezium.io/documentation/reference/stable/transformations/outbox-event-router.html (fetched 2026-12-09). The
`tracing.*` options are refused in v1.

Semantics. On a `create` or `snapshot` record with a structured `.Payload.After` row:

- the event key (`table.field.event.key`) becomes `.Key`; the payload field becomes `.Payload.After`; the route field plus
  the regex and replacement set `opencdc.collection`, which the Kafka destination's `topic` template reads (capability
  row `TopicSetting: "topic"`, `data.go:85-98`);
- the event id goes to a `kafka.header.id` metadata entry, and each additional field with placement `header` to
  `kafka.header.<name>`, `envelope` into the value envelope (Debezium `payload`/`<name>` wrapping), `partition` is
  refused (needs PartitionRouting's destination work). That header behaviour is **UNVERIFIED** and is the first oracle
  case.

Records:

| Case | Behaviour |
| --- | --- |
| delete | filtered (Debezium filters deletes); counted in `conduit_processor_filtered_total{reason="outbox_delete"}` |
| update | `table.op.invalid.behavior`: `fail` (processor default, coded error `outbox.update_unsupported`), `skip` (drop and count). Debezium's default is `warn` (skip with a log). **Decision D4.** The translator always writes the explicit value, so a migrated pipeline behaves like the source configuration |
| raw or nil `.Payload.After` | `outbox.not_structured` |
| missing event key, route or payload field | `outbox.field_missing`, naming the field path |
| payload empty or null | emitted as is, or a tombstone when `route.tombstone.on.empty.payload` (the output record is a delete with a nil value; Kafka destination v0.20.1's handling of that is **UNVERIFIED**) |
| `expand.json.payload` with a string that is not JSON | kept as the original string, as Debezium keeps it ("content kept as is on parse error" in the page). The decoder uses `json.Number`, so int64 ids do not lose precision |

Key, ordering. The key becomes the aggregate id. Per-partition ordering across an aggregate holds only if the
destination partitions by the new key (the non-mirror Kafka destination hashes the key; see the capability comment in `data.go`). A pipeline
on a source with several partitions upstream is unaffected because the outbox table is one table, but the design doc
for the PR must state this under invariant 4. Key serialization differs by converter: JsonConverter writes a string key
with quotes, StringConverter without. The translator reads the effective key converter (the `Chain` already carries it)
and refuses an unknown one. The exact bytes are an oracle case (**UNVERIFIED**).

Schema. The Postgres source attaches a schema; the translator refuses a schema-carrying value converter in v1 (Avro
outbox is common, so this is the first follow-up, and uses the `avro.encode` preRegistered path, not inference).

Translator. `io.debezium.transforms.outbox.EventRouter` on a Debezium Postgres source chain with the Kafka sink or
mirror destination. Emits `outbox.route` after the unwrap point rules, with a `filter` for deletes folded into the
processor (not a separate processor). Refused: `tracing.*`, `partition` placement, an unknown converter, a destination
without the header capability when any header is emitted (`kc.target_capability_missing`, existing code).

Tests. Unit cases over raw, structured, delete, update, empty payload, int64 and decimal payload fields, unicode
topic names, regex with `routedByValue` group. Properties: the output key equals the input id field; the route
topic is a pure function of the route field value; the record count equals input count minus deletes (and minus updates
under `skip`); expansion never changes a non-JSON string; decode of the output payload equals the parsed input. Fuzz:
the route regex and replacement go through the existing `translatePattern`/`translateReplacement` fuzz targets.
Oracle: new suite `outbox.json` (create, delete, update under each behaviour, expand on and off, additional placements
header and envelope, json null, empty array, tombstone on empty).

Cookbook: "Outbox pattern from Postgres to Kafka topics per aggregate type".

#### 2. `timestamp.convert` (`TimestampConverter`) and `timezone.convert` (`TimezoneConverter`)

`timestamp.convert` parameters: `field` (a field path; empty means the whole value, as Kafka Connect), `target.type`
(`string`, `unix`, `Date`, `Time`, `Timestamp`), `format` (SimpleDateFormat), `unix.precision` (`milliseconds` default,
`seconds`, `microseconds`, `nanoseconds`), and a required `source.type` (`string`, `unix`, `time`) that has no Kafka
Connect counterpart. The extra parameter is the runtime type gate from decision 11: Kafka Connect infers the input from
the Connect schema or the Java value class; Conduit does not know the column type offline, so the processor checks that
the value has the declared Go kind and fails with `timestamp.type_mismatch` otherwise. The translator sets `source.type`
from the source connector's known column type or refuses (`kc.smt_type_unknown`).

- *Format.* A SimpleDateFormat pattern translates to a Go layout only for the proven subset (`yyyy MM dd HH mm ss SSS`
  with literals, `XXX`, `Z`), same approach as the regex translator in `pkg/kcmigrate/smt/regex.go`: anything else is
  refused with the construct named. Kafka Connect's SimpleDateFormat time zone is UTC (**UNVERIFIED**); the oracle case
  pins it. A string that does not parse fails the record (`timestamp.parse_failed`); there is no lenient mode.
- *Nil and missing.* A nil value stays nil (**UNVERIFIED**; `replace.null.with.default` interacts, and the existing
  decision 13 applies, so Debezium chains translate only with it explicitly `false`). A missing field fails with
  `timestamp.field_missing` (Kafka Connect in schemaless mode puts a null; **UNVERIFIED**, difference reported if it holds).
- *Precision.* A unix value at lower precision than the target keeps its value exactly; a conversion that would drop
  sub-unit precision (nanoseconds to milliseconds) fails with `timestamp.precision_loss` instead of truncating, which is
  stricter than Kafka Connect (**UNVERIFIED** whether it truncates). The translator reports `kc.smt_stricter` (new,
  non-blocking).
- *Schema.* Refused on a schema-carrying side in v1.

`timezone.convert` (Debezium `TimezoneConverter`): parameters `converted.timezone`, `include.list`, `exclude.list`
(options per https://debezium.io/documentation/reference/stable/transformations/timezone-converter.html, fetched
2026-12-09; defaults not stated there). It acts on Debezium's zoned types, which exist only through Debezium's logical
type names; a Conduit Postgres source does not carry them, so the processor takes `fields` and `source.type` explicitly
and the translator emits only when the column type is known. Nothing beyond that is claimed. If the column-type facts
cannot be established offline (the 20261110 drift check B-1 says they are **UNVERIFIED** at the pinned version), the
translator stays refusing and the processor still ships for hand-written pipelines.

Properties: round trip `unix(ms) -> Timestamp -> unix(ms)` is identity for the representable range; `string` formatted
with `format` then parsed with the same `format` returns the same instant; conversion never changes a field other than
the target. Fuzz: the SimpleDateFormat translator against an independent reference over generated patterns (the same
two-reference approach as `FuzzTranslatePattern`).

#### 3. `field.cast` (`Cast`)

Parameters: `spec` (list of `field:type`, and a bare `type` for the whole value as Kafka Connect allows), types `int8`,
`int16`, `int32`, `int64`, `float32`, `float64`, `boolean`, `string` (the Kafka 4.2 page lists `spec` and
`replace.null.with.default`, https://kafka.apache.org/42/kafka-connect/user-guide/; whether `bytes` exists in 4.2 is
**UNVERIFIED**), `schema.subject` (required on a schema-carrying side).

Rules, strict by default: an integer cast fails when the value is out of range (`cast.out_of_range`) or fractional
(`cast.fraction_lost`); a float to float32 fails on overflow; `string` to a number fails on a parse error or trailing
characters; a bool accepts only `true`/`false` or 0/1 numerics as Kafka Connect does (**UNVERIFIED**). Kafka Connect uses
Java narrowing (wrapping) for numeric narrowing (**UNVERIFIED**); where it does, the translator reports `kc.smt_stricter`
and Conduit halts. A nil value stays nil; a missing field fails (`cast.field_missing`). Nested paths are refused in v1, as
Kafka Connect's `Cast` handles top-level fields only (**UNVERIFIED**).

Schema derivation, the hard part. The type-preserving `extend` strategy (processor-sdk v0.10.x, `go.mod:22` is v0.10.2)
keeps surviving fields and infers new ones; it cannot express "this field is now an `int` not a `long`"
(`20261110-kafka-connect-smt-pack.md`, B-8). So:

- v1 (PR-6a): schemaless and schema-less-JSON sides only; a side that carries a schema is refused.
- v2 (PR-6b): the processor reads the input schema through the registry (`schemaregistry`, the same service
  `avro.encode` uses), replaces the cast fields' types, and registers the result under the required `schema.subject`
  with the registry's compatibility check. It refuses (`cast.schema_incompatible`) when the new version is not
  compatible, and it never writes under the source's subject. Whether the SDK middleware can hand the processor the
  decoded schema and accept an explicit output schema is **UNVERIFIED**; PR-6b starts with a spike to settle it
  (`pkg/plugin/processor/builtin/middleware.go`, `schema_scope.go`). If the SDK cannot, the fallback is documented use of
  `field.cast` followed by `avro.encode` with `schema.preRegistered`, which already validates data against a given schema
  without coercion, and the translator emits that pair only when the user supplies the output subject.

Properties: `cast(x, T)` followed by `cast(., original)` is identity whenever the first cast succeeds and `T` can hold
the original; an in-range integer cast never changes the numeric value; a failing cast never mutates the record.

#### 4. `field.mask` (`MaskField`)

Parameters: `fields` (list), `replacement` (optional; numeric and string fields only). With no replacement the field
becomes the type's null value: 0 for numbers, `false`, empty string, empty bytes, empty map, empty list, epoch for
time (Kafka docs: "a valid null value for the field type (i.e. 0, false, empty string, and so on)",
https://kafka.apache.org/42/kafka-connect/user-guide/, fetched 2026-12-09).

Records: a value of type bool, bytes or a container with a `replacement` set fails `mask.replacement_type`. A missing
field is **not** an error and **not** created, as in Kafka Connect's schemaless mode (**UNVERIFIED**), because masking
something absent leaks nothing; a counter `conduit_processor_mask_field_absent_total` makes drift visible. A nil value
stays nil (**UNVERIFIED**). The type of the result equals the type of the input, which is the property `field.set` with
a constant cannot give. Schema-carrying sides: allowed, because the output type equals the input type, so the schema is
unchanged and the schema keys are kept; this is the one wave-1 processor that does. Because a mask protects data, the
processor refuses a `fields` entry that contains a wildcard or an empty string at configure time.

Properties: output type equals input type for every field; non-masked fields are byte-identical; masking is idempotent.

Cookbook: "Redact PII fields with the type kept". This is also the groundwork for the v0.26 "PII redaction GA" item.

#### 5. `field.include` (`ReplaceField` include) and the rest of `ReplaceField`

`field.include`: parameter `fields`. Keeps only the listed fields of a side and drops the rest, with the same nil,
schema-key and before/after rules as `field.exclude`. A listed field that is absent fails (`include.field_missing`)
rather than producing a row that quietly lacks it. The translator emits it for `include` on After and Before, with the
existing nil-guard for Before (decision 17). `include` combined with `exclude` or `renames` follows Kafka Connect's
order (filter, then rename); the oracle case pins it.

#### 6. Header SMTs: `DropHeaders`, `InsertHeader`, `HeaderFrom`, `HeaderToValue`

No new processor. `DropHeaders` is `field.exclude` on `.Metadata["kafka.header.<n>"]`; `InsertHeader` is `field.set`;
`HeaderFrom` is `field.set` with `from` plus an exclude for `move`; `HeaderToValue` is `field.set` from the metadata key
plus an exclude for `move`. PR-0 verifies the three reference forms against the SDK resolver (`.Metadata["k"]` with a dot
in the key, delete of a metadata key, `from` of a metadata key). The blocker is the destination: header writing outside
mirror mode (decision D1). The translator needs the capability row `MetadataToHeaders: true` for the destination and
tests that pin it (`TestCapabilities_ResolveAgainstPluginSpecs`), then it emits. Until then these SMTs stay blocking as
decision 10 says.

Header values are UTF-8 strings in `kafka.header.<n>` (the source's non-UTF-8 handling,
`source_headers.go:35-45`, omits headers that are not valid UTF-8). `InsertHeader` of a non-string `value.literal` is a
string in Kafka Connect too (**UNVERIFIED**).

#### 7. `cdc.changed_fields` (`ExtractChangedRecordState`)

Parameters `header.changed.name`, `header.unchanged.name` (defaults empty,
https://debezium.io/documentation/reference/stable/transformations/event-changes.html, fetched 2026-12-09). On an update
with both images it writes the sorted lists of changed and unchanged field names into two metadata entries; for insert,
read or delete it writes the empty lists, as Debezium does. Needs `.Payload.Before`, so a source that does not send before
images (Postgres without `REPLICA IDENTITY FULL`) fails the record with `cdc.before_missing` instead of reporting every
field changed. The list's header encoding (a header whose value is an array of strings in Debezium) is **UNVERIFIED**; the
oracle case decides it. Depends on D1. Last in the SMT wave: its value is low next to the others.

#### 8. `TimestampRouter`, `ByLogicalTableRouter`, `SetSchemaMetadata`, `PartitionRouting`, `SchemaChangeEventFilter`, `RecordIsTombstone`

- `TimestampRouter` (`topic.format`, `timestamp.format`): translator only. It emits `field.set` on `opencdc.collection`
  with the verified sprig expression. Preconditions: the source's record timestamp is `opencdc.createdAt` (oracle case
  per source), the destination has a topic setting (existing `TopicSetting` guard), and the SimpleDateFormat translates
  (shared with item 2). A record without `opencdc.createdAt` fails with a coded error (`field.set.from_missing`
  analogue).
- `ByLogicalTableRouter` (`topic.regex`, `topic.replacement`, `key.enforce.uniqueness`, `key.field.name`,
  `key.field.regex`, `key.field.replacement`): translator only, composing the existing regex translator with a
  `field.set` that adds the key field. Valid only on a structured key. The oracle decides key shape.
- `SetSchemaMetadata` (`schema.name`, `schema.version`): decided after the SDK spike in PR-6b. If `avro.encode` can take a
  record name and namespace, it is an `avro.encode` parameter; if not, it stays refused with a permanent reason. Not
  scheduled.
- `PartitionRouting`: not in this document. See Part B C1 to C3 of the 20261110 plan; it stays Tier 1.
- `SchemaChangeEventFilter`: Conduit's native Postgres and MySQL sources emit row records, not schema-change records, so
  the SMT would filter nothing. The translator emits no processor and an informational entry, following the pattern of
  `RecordIsTombstone` before an unwrap point. **UNVERIFIED**: the SMT's behaviour and whether the Conduit MySQL source
  emits any DDL records. If it does, this becomes a `filter` with a condition.
- `RecordIsTombstone` in sink chains: the Kafka source marks a null value only with `emitMirrorMetadata`
  (`source/config.go:48`). Options: (a) the translator emits the condition and requires `emitMirrorMetadata=true` on the
  source, accepting the extra metadata; (b) a connector change adds a cheap `kafka.value.null` marker in non-mirror mode.
  Recommended (b), a Tier 2 connector PR. **Decision D6.**

### Wave 2: Bento gaps

All are Tier 2, processors with no migrate translator. They are stateless and deterministic.

#### `json.query` (jq and JMESPath)

Parameters: `type` (`jq`, `jmespath`), `query`, `field` (default `.Payload.After`, so a user can target `.Key` or a nested
field), `target` (default the same as `field`), `on.empty` (`error` default, `filter`, `null`), `on.multiple` (`error`
default, `array`, `first`), `timeout` (default 1s).

This is a processor parameter in a standard query language, which the ADR and ROADMAP allow. It is not a pipeline DSL, and
the translator never uses it.

Differences from the personal repo, each a correction:

- A failing record is an `ErrorRecord` with `json.query.failed` (no value in the message), never `continue`
  (`jsonquery/processor.go:116-130`).
- No output is `on.empty`, not an unconditional error. Bento's `jq` filters the message on empty output; we make it
  explicit and default to failing, so a typo in the query cannot silently drop a stream.
- First-result-only is replaced by `on.multiple`, default `error`.
- Numbers: the input is decoded with `json.Number` and gojq's integer handling is checked, so an int64 id never becomes
  a float. A property test pins it.
- Sandboxing, because jq is a language with I/O hooks: `env` and `$ENV` return empty (gojq `WithEnvironLoader`, gojq
  version and API **UNVERIFIED** until the dependency is chosen), no module loader (`import`, `include` fail), `input` and
  `inputs` fail, `halt` and `debug`/`stderr` output are disabled, the program runs under `RunWithContext` with `timeout`
  and an output-count cap. A query that reads the process environment would otherwise expose connector secrets.
  `$metadata` is provided read-only as in Bento.

New dependencies: `github.com/itchyny/gojq` (MIT, pure Go, WASM-safe) and `github.com/jmespath-community/go-jmespath`
or `github.com/jmespath/go-jmespath` (Apache-2.0; the community fork is maintained, the original last tagged v0.4.0).
**Decision D5** (licence and maintenance check in the PR). Properties: `jq '.'` is identity on any JSON; `jq '.a'`
equals the structured field read; a failing query never mutates the record. Fuzz: the query text parse (both engines).

#### `compress`, `decompress`

Parameters: `field` (default `.Payload.After`), `algorithm` (`gzip`, `zlib`, `flate`, `snappy`, `lz4`, `zstd`; decompress
adds `bzip2`), `level`. Operates on raw data only; structured data fails `compress.not_raw` (the user runs `json.encode`
first). A decompress has a **required output size cap** (`max.size`, default 64 MiB) enforced while reading, so a
decompression bomb fails with `decompress.limit_exceeded` and cannot exhaust memory (the avro decoder has the same
class of guard, `impl/avro/decode_alloc_cap_test.go`). A corrupt stream fails the record; there is no partial output.
Properties: `decompress(compress(x)) == x` for every algorithm and level; compress is deterministic for a fixed level.
`pgzip` is not offered (same format as gzip). Dependencies: `klauspost/compress` (already direct), `pierrec/lz4/v4` and
`golang/snappy` move from indirect to direct.

#### `json.validate`

A thin processor over the JSON Schema `Serde` of `20261203-json-schema-registry-support.md`: parameters `schema`
(inline) or `schema.path`, and the registry options from that doc, `field`. It never changes the payload. A record that
does not validate is an `ErrorRecord` (`json.validate.failed`, listing the JSON pointer of the violation, no value). The
draft policy, the refusal of unknown drafts and the `integer` coercion trap (finding 6 of that doc) are inherited, not
re-decided. It is blocked on that doc's implementation, so it is scheduled after it.

#### `xml.decode`, `csv.decode`, `grok.parse`

- `xml.decode` (`field`, `attribute.prefix` default `-`, `cast` default false): XML to structured, matching Bento's
  documented mapping (attributes prefixed with a hyphen, repeated elements as arrays) so Bento users get the same shape.
  `cast` is off by default and, when on, only converts values that parse exactly (a value like `007` stays a string).
  Hard limits: nesting depth, element count and total size (XML entity expansion is disabled; `encoding/xml` does not
  fetch external entities, and the processor does not set a `Strict` fallback). Properties: element count is preserved;
  no input produces output nested deeper than the limit.
- `csv.decode` (`field`, `delimiter`, `header` (`first_row`, `columns: [..]`), `quote`, `comment`): a raw record that
  holds one CSV document becomes a structured record whose rows are in a list, or, with `split` semantics via the
  existing `split` processor, one record per row. Every cell is a string; no type inference (invariant 6). A short or
  long row fails with `csv.row_width`. A line-per-record CSV from a file connector is the common case, and `field` there
  is one line.
- `grok.parse` (`expressions`, `pattern.definitions`, `pattern.paths`, `named.captures.only` true, `defaults` true,
  `remove.empty` true, `field`, `target`): RE2-based as in Bento. **No match is an error (`grok.no_match`), not a pass
  through**. Pattern files are read at configure time only, under the same file-access restrictions as
  `custom.javascript` (`custom/open_unix.go`). Library choice **UNVERIFIED**; a hand-rolled expansion over RE2 is the
  fallback and is small. Fuzz: expression expansion. Typed captures (`%{NUMBER:n:int}`) convert exactly or fail.

#### `protobuf.encode`

Symmetrical to `protobuf.decode`: Confluent wire format with the schema from the registry, structured to raw. Parameters:
`field`, `schema.subject`, `schema.version` (pre-registered only). No inference from data: a Protobuf schema cannot be
inferred without losing field numbers. A field that does not fit the message fails `protobuf.encode.field_mismatch`; an
unknown field is an error, not dropped. A raw `.proto`-file mode (Bento's `import_paths`) is out of scope until someone
asks for it, because it needs a second descriptor source. Property: `decode(encode(x)) == x` over the generated message
set that `protobuf.decode`'s fixtures already use.

#### `log`

Parameters: `level` (default `info`), `message` (a Go template, same engine as `field.set`), `fields` (list of field
references to include). The record always passes unchanged. The template runs with the same error rule as `condition`
(`tplerr`), a value is logged only when listed in `fields`, and the log line is rate-limited (a default of 100 per second
per instance, counted in a metric) so a debug processor cannot take the pipeline down. A `log` processor can expose
data by design, so the docs say so and `fields` is an explicit allow-list.

### Out of scope, with reasons

| Item | Reason |
| --- | --- |
| Bloblang `mapping`, `mutation`, `awk` | bespoke DSL, ADR 20260704, not relitigated |
| `command` | arbitrary process execution defeats the WASM/gRPC sandbox and egress policy |
| `dedupe`, `cache`, `group_by`, aggregates, `rate_limit` | state layer (v0.25 and later) per ADR 20261008; `aggregate` stays a prototype |
| `branch`, `switch`, `workflow`, `retry` | engine behaviour, not processors; `condition` + `clone` + several destinations is today's answer |
| `parse_log` | no evidenced demand; add on request |
| `aws_lambda`, `sql_*`, `redis`, `http` processors | `webhook.http` and connectors cover them; processors with side effects need their own ack story |
| Debezium geometry, MongoDB, Neo4j, TimescaleDB, Vitess SMTs | not on a path any current migration class reaches |

## Alternatives

1. **Host Bento processors through the Bento adapter.** Rejected. The adapter design hosts inputs and outputs only and
   rejects processors and Bloblang fields from component configs (`20261203-bento-redpanda-connect-adapter.md`,
   "No Bloblang", rule 3 and alternative 5). Bento processors would also bring Bento's error model, which sends a failed
   message onwards (https://warpstreamlabs.github.io/bento/docs/components/processors/about, fetched 2026-12-09), the
   reverse of fail-closed, and its batch semantics (`parts`) have no Conduit equivalent. Embedding the whole library
   to get `compress` and `grok` also grows the dependency tree for functions that are a few hundred lines each.
2. **WASM-only standalone processors for all of it.** Rejected for wave 1, accepted for none of wave 2. SMT processors
   must run in the `migrate` oracle without Docker and with the engine's schema middleware, schema service and condition
   machinery; the existing translators and `debezium.encode` are built-ins for that reason. A standalone WASM processor
   cannot be named from a translator without the registry install step, and every standalone processor is recompiled on
   boot (~4 s each, #2862). Wave 2 processors could be standalone, but `jq`, `compress` and `json.validate` want native
   libraries and the schema service, and one built-in set keeps the docs and error codes uniform. Revisit `grok`, `xml`
   and `csv` as standalone only if the built-in binary size matters (**UNVERIFIED** impact; each is small).
3. **Adopt the personal `devarispbrown/*` processors as they are.** Rejected: silent drop (`continue` on failure),
   `.Payload.After` only, no limits, single-result jq. Their code is a starting point for `json.query` only.
4. **One generic `smt` processor that interprets Kafka Connect configs.** Rejected. It is an SMT-expression interpreter,
   which is the DSL the ADR forbids, and it hides exactness behind one big switch. 1:1 processors keep each translator
   provable.
5. **Run the real SMTs through the Kafka Connect JAR host (v0.23).** Not an alternative to this work: it is the escape
   hatch for the long tail (`20261203-kafka-connect-jar-host.md`), but it carries a JVM and per-record JNI-style
   crossing for a transform that is a few lines of Go. The processors here are the native path; the JAR host remains the
   answer for custom SMT classes.
6. **Make `field.set` do all of it with templates.** Rejected for Cast, Mask and Timestamp: the output of a template is a
   string, the typed `from`/`type` modes are partial, and a template cannot carry a per-type null or a type gate. Where a
   template does suffice (`TimestampRouter`, header moves) this document reuses it.

## Failure modes

Per `CLAUDE.md`: what happens on crash, partition, duplicates, reorder, malformed input, disk full.

| Failure | Behaviour |
| --- | --- |
| Crash mid-batch | processors are pure over a record; the engine replays unacked records (at-least-once, invariant 3). None of these processors keeps state, so a duplicate delivery gives the same output. `outbox.route` and the header SMTs are deterministic, with no clock reads. `field.set` with `now` is not used by any emitted template |
| Duplicate delivery | idempotent; the outbox `id` header lets a consumer dedupe |
| Reordering | no processor reorders; `outbox.route` changes the key and so the partition (invariant 4, above) |
| Malformed input | coded `ErrorRecord`, DLQ policy; never a panic. Panic recovery for built-ins is designed in `20261202-processor-panic-recovery.md`; I did not check that it has shipped, and new processors must not rely on it |
| Poison record under the default DLQ | retried without end until the engine-fatal work (A-4) lands. These processors must not merge before A-4 |
| Type surprise (a column became `numeric` upstream) | `*.type_mismatch` or `*.out_of_range`, coded; the pipeline halts or DLQs, it never writes a coerced value |
| Decompression bomb, XML entity expansion, jq infinite loop, grok catastrophic regex | size caps, depth caps, timeout; RE2 for grok and the translators, so no backtracking |
| jq reads the environment | disabled (see `json.query`) |
| `log` leaks a field | only listed fields are logged; documented; rate limited |
| Schema-carrying side | refused with a coded error; never an inferred or widened schema under the source subject |
| Headers not written by the destination | the translator refuses (`kc.target_capability_missing`); a hand-written pipeline that sets `kafka.header.*` against a destination without the capability gets the destination's error, and PR-1 adds a test that unknown metadata is never silently written as headers when the capability is off |
| Oracle disagrees with this document | the oracle wins; the processor changes or the translator refuses. This document's Kafka Connect statements are all **UNVERIFIED** |
| `kc.smt_stricter` ignored by a user | the entry is non-blocking but listed in the report summary with the exact condition (for example "values above 2^31-1 halt the pipeline here; Kafka Connect wrapped them") |
| External-state catalogue | not applicable: no processor here talks to an external system, so the connector-design catalogue of dropped or recreated resources does not apply. `protobuf.encode` and `json.validate` read the schema registry; a deleted subject is `*.schema_not_found`, never a fallback to inference |

## Upgrade and rollback

- All processors are new names. Nothing existing changes behaviour. `field.set`, `field.exclude` and the source and
  destination connectors keep their parameters; the Kafka destination's header writing is opt-in by metadata prefix and
  gated by a connector setting that defaults off, so an existing pipeline is byte-identical (an upgrade test pins it).
- Parameter names are public contracts. They follow the deprecation rule (announce, warn, remove across two minor
  versions). Debezium-named options on `outbox.route` mean Debezium option changes do not force a rename here.
- Processor versions start at `v0.1.0`; the spec version is bumped on any parameter change. The standalone-processor
  rebuild rule (processor-sdk bumps need a rebuild, `20261110`, B-8) applies only to standalone processors, none here.
- Rollback: downgrading Conduit below the first release with a processor fails pipeline start for any pipeline that uses
  it, with the existing unknown-processor error; the migrate report records which processor version each pipeline needs.
  A pipeline file written by `migrate` against N is readable by N+1.
- `migrate` output is regenerated, not patched: re-running with a newer version produces the new translation, and
  `conduit kc diff` shows what changed.

## Observability

- Every new failure code is registered and listed in the processor's docs page (symptom, diagnosis, fix). Runbooks go in
  `docs/operations/` for the three that are likely to page: `outbox.update_unsupported`, `*.type_mismatch`,
  `decompress.limit_exceeded`.
- Counters, labelled by processor id, no record content: `conduit_processor_filtered_total{reason}` (outbox delete, jq
  empty), `conduit_processor_mask_field_absent_total`, `conduit_processor_log_dropped_total` (rate limit). Failures
  already surface through the DLQ and `conduit inspect` stall reasons.
- `migrate` report entries: `kc.smt_stricter` (new, non-blocking), `kc.smt_type_unknown` (new, blocking),
  `kc.target_capability_missing` (existing). Added codes go in `RefusalCodes` and `migrate.NamedAcceptanceCodes`, and a
  test checks the two agree.
- `--json` is unchanged: no new CLI surface. MCP `kc_migrate` returns the same entries.

## Tests

- Per processor: unit tests over raw, structured, nil-side and error-record cases; examples run by `go test`; paramgen and
  docs regenerated (`make generate`, `make check`).
- Per SMT: the oracle case file, committed goldens, the offline replay test in the required `test` job, and a chain case
  with the processor behind a `Filter` predicate.
- Properties, per item above, with `RAPID_CHECKS=100` in `test` and 20000 nightly (the `*Property*` naming rule).
- Fuzz targets for each new parser, seed corpora in the `test` job, two minutes each in the nightly.
- Guard marks (`// guard: <name> tests=<regexp>`) are not needed for these Tier 2 processors, except in the Kafka
  destination header PR (Tier 1), which marks the capability gate and the prefix check.
- Chaos: none for pure processors. The Kafka destination PR adds a SIGKILL-mid-batch case for headers, as in B-A.

## PR plan

Estimates follow the model of `20261110-kafka-connect-smt-pack.md` (Effort estimate): build days plus review rounds at
0.125 agent-day per round (Tier 1 four rounds, Tier 2 and 3 two rounds). Human sign-off wait is not counted. These are
planning figures, not measurements.

| PR | Scope | Tier | Build | Rounds | Total | Depends on |
| --- | --- | --- | --- | --- | --- | --- |
| PR-0 | Spike and tests: `.Metadata["k"]` forms against the SDK resolver; `field.exclude` of a metadata key; `from` of a metadata key; sprig timestamp expression pinned in a test | 3 | 0.5 | 2 | 0.75 | none |
| PR-1 | Kafka destination: write `kafka.header.*` metadata as headers outside mirror mode, capability row, SIGKILL case (connector repo, B-A; or the plan-frame variant, D1) | 1 | 1.5 | 4 | 2.0 | D1, PR-0 |
| PR-2 | `outbox.route` processor | 2 | 2.0 | 2 | 2.25 | none |
| PR-3 | Oracle suite `outbox.json` and the `EventRouter` translator, `kc.target_capability_missing` use | 2 | 2.5 | 2 | 2.75 | PR-1, PR-2, #3355, A-4 |
| PR-4 | `timestamp.convert` and the SimpleDateFormat translator with fuzz | 2 | 2.0 | 2 | 2.25 | none |
| PR-5 | Oracle suites for `TimestampConverter` and `TimestampRouter`; both translators (`kc.smt_type_unknown`, `kc.smt_stricter`) | 2 | 2.25 | 2 | 2.5 | PR-4, #3355, A-4 |
| PR-6 | `field.mask` and its translator and suite | 2 | 2.0 | 2 | 2.25 | #3355, A-4 |
| PR-7a | `field.cast` (schemaless) and its translator and suite | 2 | 2.25 | 2 | 2.5 | #3355, A-4 |
| PR-7b | `field.cast` schema derivation: spike, then implementation or the `preRegistered` fallback | 2 | 2.0 | 2 | 2.25 | PR-7a, D3 |
| PR-8 | `field.include` and `ReplaceField` include translator (replaces B-F) | 2 | 1.25 | 2 | 1.5 | #3355 |
| PR-9 | Header SMT translators (`DropHeaders`, `InsertHeader`, `HeaderFrom`, `HeaderToValue`) and `ByLogicalTableRouter`, `SchemaChangeEventFilter` (replaces B-B's translators) | 2 | 2.5 | 2 | 2.75 | PR-1, PR-0 |
| PR-10 | `cdc.changed_fields` and `ExtractChangedRecordState` translator | 2 | 1.5 | 2 | 1.75 | PR-1 |
| PR-11 | `timezone.convert` and `TimezoneConverter` translator (or processor only) | 2 | 1.75 | 2 | 2.0 | PR-4, PR-5 |
| PR-12 | `RecordIsTombstone` sink-chain condition via the Kafka source marker (connector repo) and translator update | 2 | 1.0 | 2 | 1.25 | D6 |
| PR-13 | `json.query` | 2 | 2.0 | 2 | 2.25 | D5 |
| PR-14 | `compress`, `decompress` | 2 | 1.25 | 2 | 1.5 | none |
| PR-15 | `xml.decode`, `csv.decode` | 2 | 2.0 | 2 | 2.25 | none |
| PR-16 | `grok.parse` | 2 | 1.25 | 2 | 1.5 | none |
| PR-17 | `protobuf.encode` | 2 | 1.5 | 2 | 1.75 | none |
| PR-18 | `json.validate` | 2 | 1.0 | 2 | 1.25 | the `jsonschema.*` implementation |
| PR-19 | `log` | 3 | 0.5 | 2 | 0.75 | none |
| PR-20 | Cross-cutting docs: SMT matrix, `llms.txt`, cookbook recipes, catalog inventory rows, ROADMAP lines | 3 | 1.5 | 2 | 1.75 | per wave |
| Total | 22 PRs (1 Tier 1, 18 Tier 2, 3 Tier 3) | | 36.0 | | 41.75 | |

Order. **Outbox first, then the timestamp pair, mask and Cast**, as requested:

1. PR-0, PR-1 and PR-2 in parallel (PR-2 needs nothing). PR-3 when PR-1, PR-2, #3355 and A-4 are in.
2. PR-4, PR-5 (timestamp), PR-6 (mask), PR-7a (cast). PR-4 and PR-6 can start before #3355 is green; their
   translators cannot merge until it is.
3. PR-8, PR-9, PR-10, then PR-7b, PR-11, PR-12.
4. Wave 2 (PR-13 to PR-19) is independent and can interleave; `json.query` first because it is the Bento question
   the catalog inventory has open ("Needs a decision", `catalog-inventory.md:374`).

The total overlaps Part B of the 20261110 plan. This plan replaces B-B (header translators), B-D1 to B-D3 (timestamp and
cast), B-E (`EventRouter`) and B-F (`include`), whose estimates were 2.75, 1.25, 2.25, 2.25, 2.25 and 1.5 (12.25); the
equivalent here is PR-2, 3, 4, 5, 7a, 7b, 8, 9, 10, 11 (22.5, mask excluded), because it adds the processors those
entries assumed existed and the timezone and header-SMT work they scoped more narrowly. B-A, B-C1 to B-C3, B-G, B-H and B-I are unchanged and not counted
here except through PR-1. If DeVaris wants this inside v0.23, the cut is PR-0 to PR-9; everything after moves to
v0.24 per the ROADMAP rule that an item that misses a release moves on with a note.

## Open decisions for DeVaris

| # | Decision | Recommendation |
| --- | --- | --- |
| D1 | How processors deliver headers to the Kafka destination: (a) the destination writes `kafka.header.*` metadata as headers outside mirror mode (B-A of the 20261110 plan); (b) processors emit the existing plan frame (`destination/plan.go`); (c) mirror mode only | (a). The plan frame carries no partition, is a JSON blob in the payload that would hide the record from the next processor, and is tied to `debezium.encode` ("a protocol field replaces it later", `plan.go:45`). (c) cannot serve Postgres CDC. (a) is Tier 1 and needs your sign-off |
| D2 | Strictness of `Cast`, `TimestampConverter` and `MaskField`: halt where Kafka Connect would lose data silently, reported as `kc.smt_stricter`; or add a loudly named `allowLossy*` opt-in | Strict only, no opt-in in v1. A user who wants the lossy behaviour can say so when they hit it. `migrate` never emits an opt-in |
| D3 | `Cast` on schema-carrying sides: registry derivation under a required new subject (PR-7b), or only the `preRegistered` fallback | Start with the spike and take the fallback if the SDK cannot accept an output schema. Avro-sink users are the minority of first migrations |
| D4 | `outbox.route` update behaviour default: `fail` (this doc) or Debezium's `warn` (skip and log) | `fail` for the processor; the translator writes the explicit value so a migrated pipeline matches its Debezium config. A skip is a drop, and the rules say a drop needs an explicit, named opt-in |
| D5 | jq and JMESPath dependencies: add `itchyny/gojq` and a JMESPath library to the engine binary | Yes for jq. For JMESPath, ship only if you want parity with the personal repo; Bento lists both but JMESPath adds a second sandbox surface for little. Default recommendation: jq now, JMESPath on request |
| D6 | `RecordIsTombstone` in Kafka sink chains: translator requires `emitMirrorMetadata`, or a connector PR adds a non-mirror marker | The connector marker (PR-12) |
| D7 | Rebuild `json.query` inside this repo, or adopt the personal repo as a labs processor with the fixes | In this repo as a built-in. The three personal processors are not registry-published and silent-drop today; moving them means owning the fixes anyway |
| D8 | Release cut: PR-0 to PR-9 in v0.23, rest in v0.24 | Yes; the outbox pattern is the migration most likely to be blocked, and the rest are additive |

## UNVERIFIED, collected

- Every Kafka Connect and Debezium behaviour stated for null, missing, narrowing, timezone, header encoding and key
  serialization. The oracle is the authority; none of it was run for this document. I ran only: the sprig expression
  (above), the file and line reads cited, and the web fetches cited with dates.
- `field.exclude` of a `.Metadata` key and the dotted-key reference forms (PR-0).
- `SchemaChangeEventFilter` options and behaviour; whether Conduit's MySQL source emits DDL records.
- Whether processor-sdk v0.10.2 lets a built-in processor read the decoded schema and supply an output schema (PR-7b spike).
- gojq's current sandboxing API and the JMESPath library choice and licence.
- Whether the oracle capture works at all at the pinned versions (#3355 is open).
- The Kafka destination's behaviour on a delete record with a nil value for the outbox tombstone option.
- `sql` and `aggregate` personal processors: whether their `continue` paths drop records.
- Where the cookbook docs source lives.
- Agent-day estimates are inherited from the 20261110 model and have not been re-measured.

## Related

- `docs/design-documents/20261110-kafka-connect-smt-pack.md` (framework, decisions 1 to 21, Part B)
- `docs/design-documents/20261012-migrate-kafka-connect.md`, `20261014-migrate-kafka-connect-mapping-and-harness.md`
- `docs/design-documents/20261203-bento-redpanda-connect-adapter.md`
- `docs/design-documents/20261203-json-schema-registry-support.md`
- `docs/design-documents/20261203-kafka-connect-jar-host.md`
- `docs/architecture-decision-records/20260704-no-bespoke-dsl.md`, `20261008-state-layer-scope-windows-and-bounded-lateness.md`
- `docs/catalog-inventory.md` (lines 272-312, 333-400, 424)
- Issues: #2960, #3355, #1937, #2862
