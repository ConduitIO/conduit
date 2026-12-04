# JSON Schema support in the Schema Registry integration

## Summary

Conduit reads and writes Avro, and reads Protobuf, through the Confluent wire format and a schema registry.
JSON Schema, the third type Confluent Schema Registry stores, is refused everywhere: the registry client maps
it to "unknown" (`pkg/schemaregistry/toschema/sr.go`: `case sr.TypeJSON: return 0 // not supported yet`).
Kafka topics written by Confluent's JSON Schema serializer, which is what `JsonSchemaConverter` produces, are
therefore unreadable, and so is the output of any migrated connector that used that converter.

This document adds JSON Schema as a third `schema.Type` in `conduit-commons`, with a `Serde` that **validates
before it decodes and before it encodes**, and two built-in processors, `jsonschema.decode` and
`jsonschema.encode`. It does not infer schemas from data, does not coerce values, and does not fetch anything
from the network.

I ran the premises below in two passes. **Pass 1** (Docker): a real Confluent Schema Registry 7.9.0 over REST,
Confluent's own console producer, and the validation library. **Pass 2** (revision, 2026-12-03; Docker hung, so
no containers): Confluent's own `kafka-json-schema-serializer` and `kafka-json-schema-provider` jars at **7.5.0,
7.6.0 and 7.9.0**, resolved with a scratch Maven and run on Java 17 against Jackson trees and a
`MockSchemaRegistryClient`. Pass 2 is the same `JsonSchema.validate` call and the same serializer class a real
producer uses, but it is not a registry plus Kafka. Six findings shape the design:

1. **The registry accepts any `$schema`**, including `draft-99`; it does not tell a client which draft's rules
   apply. The client must decide, and must refuse a draft it cannot honour.
2. **Confluent enforces 2019-09 and 2020-12 keywords from 7.6, not before, and its serializer lagged.** My first
   draft said Confluent validates "draft-07 at most". That was wrong: the 7.9.0 dependency set contains
   `json-sKema-0.19.0.jar` next to everit, and my `ls` only showed everit was present, not that sKema was
   absent. Pass 2 shows (table in _Context_): 7.5.0 ignores `unevaluatedProperties`, `prefixItems` and
   `dependentRequired` under every `$schema`; 7.6.0 and 7.9.0 enforce them under 2019-09 and 2020-12 and ignore
   them under draft-07 and with no `$schema`; and the **7.6.0 serializer still wrote a record that violated
   `unevaluatedProperties:false`** where 7.9.0's rejects it. So Conduit reading under the declared draft is
   what a 7.9.0 producer enforces. The narrower real consequence: a topic written by an older producer can hold
   records that violate their own 2020-12 schema. Conduit refuses them (invariant 6); `json.decode` reads them
   unvalidated.
3. **Topics can hold records that do not conform to their schema.** The serializer validates by default but
   `json.fail.invalid.schema=false` writes the record anyway, with the schema's ID in its header. Decoding
   without validating would hand those records on as if they were valid.
4. **Duplicate object keys are silently collapsed** by Go's decoder (`{"id":1,"id":2}` becomes `id: 2`). That is
   silent change of data; the decoder must refuse them.
5. **Compatibility is the registry's, and its JSON rules are strict about open content models**: adding an
   optional property to a schema that does not set `additionalProperties:false` is `BACKWARD`-incompatible. Conduit
   does not re-implement the check; it relies on the registry and on `conduit kc diff`.
6. **The validation library accepts `1.0` for a draft-04 `integer`, which draft 4 forbids** (silent coercion if
   left alone), and **Confluent's own draft 4, 6 and 7 validators reject `1.0` for `integer`** while its
   2019-09 and later validator accepts it. The design refuses draft-04 schemas that use `integer`, follows the
   specification for drafts 6 and later, and states the number rules explicitly (_Numbers_).

Recommended scope: decode and encode with a pre-registered schema, drafts 4 (without `integer`), 6, 7, 2019-09
and 2020-12 honoured by `$schema` (draft 7 when absent), everything else a coded refusal. Estimate: 14.5
agent-days over seven PRs (the #3529 model; see _PR plan_); decode alone (JS-1 to JS-3) is 7.75.

Roadmap: v0.23 "Drop-in", "JSON Schema support in the Schema Registry integration" (moved from v0.22).

## Context

### What exists

Read at `conduit` `origin/main` (go.mod: `conduit-commons` v0.14.0, which is `origin/main` of that repository,
`a274dea`; `conduit-schema-registry` v0.2.7; `franz-go/pkg/sr` v1.8.0).

- **`conduit-commons/schema`**: `Type` has `TypeAvro` and `TypeProtobuf`; the wire enum (`schema.proto`) has
  `TYPE_AVRO = 1` and `TYPE_PROTOBUF = 2`. `KnownSerdeFactories` maps each to a `SerdeFactory{Parse,
  SerdeForType}`; a type with no entry fails with `ErrUnsupportedType`. The comment on `SerdeFactory` says
  both fields must be non-nil, because callers index the map and call either function directly. Protobuf
  references go through a `Resolver` (`Schema.References`). The Protobuf design
  (`20260823-protobuf-schema-support.md`) said JSON Schema "needs its own design doc for its own mapping
  questions"; this is that doc.
- **Registry client** (`pkg/schemaregistry`): `toschema.SrSchemaType` maps `sr.TypeAvro` and `sr.TypeProtobuf`;
  `sr.TypeJSON` and anything else map to `0`. `fromschema.SrSchemaType` maps `TypeAvro` to `sr.TypeAvro` and every
  other type, Protobuf included, to `sr.SchemaType(-1)`, so Conduit cannot register a Protobuf schema either;
  decode only. franz-go's `sr.TypeJSON` is the third constant (`TypeAvro`, `TypeProtobuf`, `TypeJSON`).
  `Client.CreateSchema` sets compatibility to `NONE` on a newly created subject and warns if it cannot; it does
  nothing for compatibility otherwise.
- **Built-in registry** (`conduit-schema-registry` v0.2.7, used when `schema.registry.type` is `builtin`, the
  default): stores `sr.Schema` as given, **type-agnostic**: `digestSchema` hashes the type, references and
  text; `CreateSchema` does not parse the text, check compatibility or validate the type. `GET /schemas/types`
  answers 501. So JSON Schema would be stored and served by it today if the layers above allowed the type.
- **Decode processors**: `avro.decode` calls `internal.Decoder.Decode`, which reads the Confluent header
  (`sr.ConfluentHeader.DecodeID`), fetches the schema by ID, converts it with `toschema.SrSchema` and calls
  `Schema.Unmarshal`. **It does not check that the schema's type is Avro**; it dispatches on whatever type the
  registry reports. Today a JSON Schema ID fails with `ErrUnsupportedType`; once `TypeJSON` has a factory, the
  same call would silently decode a JSON Schema record inside `avro.decode`. I did not read `protobuf.decode`'s
  path for the same check; JS-3 does.
- **`json.decode` / `json.encode`** exist and use no schema. `json.decode` keeps integers exact (`int64`, then
  `uint64`, else `float64`).
- **Encode**: `avro.encode` has the strategies `preRegistered`, `autoRegister` (infers a schema from values) and
  `fromRecord`. `autoRegister` is documented as development only and lossy.
- **`migrate`**: `kc.diff` (`20261203-kc-lint-and-diff.md`) already plans a registry compatibility check for
  Avro, Protobuf and JSON Schema subjects through `POST /compatibility/subjects/{s}/versions/latest?verbose=true`.
  No translation rule for `io.confluent.connect.json.JsonSchemaConverter` exists in
  `pkg/kcmigrate/rules/data` (searched: no match for `JsonSchemaConverter` or `jsonschema`).
- **Dependencies**: `github.com/santhosh-tekuri/jsonschema/v6 v6.0.3` is already a direct dependency of
  `conduit` (used in `pkg/kcmigrate/schema` and the registry index tests). `conduit-commons` has no JSON Schema
  library today.

### What the real registry does

Captured on 2026-12-03. Registry: `confluentinc/cp-schema-registry:7.9.0` (`GET /v1/metadata/version` →
`{"version":"7.9.0","commitId":"52f833498a83c686d8c1d00cd68628ef075c53bd"}`), Kafka-backed against `apache/kafka:4.2.0`,
on my own Docker network, `GET /schemas/types` → `["JSON","PROTOBUF","AVRO"]`, default `GET /config` →
`{"compatibilityLevel":"BACKWARD"}`. The image ships `everit-json-schema-1.14.3.jar` and
`kafka-json-schema-provider-7.9.0.jar` (`ls /usr/share/java/schema-registry`; **that listing did not mean everit is the
only validator**, see pass 2). Requests with `curl -i`; `Date`, `Server`, `Content-Length` dropped.

#### Registration and lookup

```text
> POST /subjects/orders-value/versions
> {"schemaType":"JSON","schema":"{\"$schema\":\"http://json-schema.org/draft-07/schema#\",\"type\":\"object\",\"properties\":{\"id\":{\"type\":\"integer\"}},\"required\":[\"id\"]}"}
200  {"id":1}

> GET /schemas/ids/1
200  {"schemaType":"JSON","schema":"{\"$schema\":...}"}
> GET /schemas/ids/2          (an Avro schema)
200  {"schema":"\"string\""}                                  <- no schemaType field for Avro
> GET /subjects/orders-value/versions/1
200  {"subject":"orders-value","version":1,"id":1,"schemaType":"JSON","schema":"..."}
> GET /subjects/orders-value/versions/latest/schema
200  {"$schema":"http://json-schema.org/draft-07/schema#","type":"object",...}      <- the raw schema document
> POST /subjects/orders-value   (same text again)
200  {"subject":"orders-value","version":1,"id":1,"schemaType":"JSON","schema":"..."}    <- lookup by content
> GET /config/orders-value
404  {"error_code":40408,"message":"Subject 'orders-value' does not have subject-level compatibility configured"}
```

The absent `schemaType` for Avro and `"JSON"` for JSON is what `toschema` has to read; franz-go's `sr.Schema`
carries it as `Type`.

**Drafts.** The same schema text with each `$schema` was registered under its own subject:

| `$schema` | Result |
| --- | --- |
| `http://json-schema.org/draft-04/schema#` | 200, id 3 |
| `http://json-schema.org/draft-06/schema#` | 200, id 4 |
| `http://json-schema.org/draft-07/schema#` | 200, id 5 |
| `https://json-schema.org/draft/2019-09/schema` | 200, id 6 |
| `https://json-schema.org/draft/2020-12/schema` | 200, id 7 |
| `http://json-schema.org/draft-99/schema#` | **200, id 8** |
| none | 200, id 9 |
| malformed JSON | 422, `42201`, `details: Invalid JSON {not json` |
| `{"type":"objekt"}` | 422, `42201`, `details: Invalid JSON Schema` |
| `{"$schema":".../2020-12/schema","prefixItems":"x"}` | 422, `42201`, `Invalid JSON Schema` |
| `{"$schema":".../draft-07/schema#","properties":"x"}` | 422, `42201`, `Invalid JSON Schema` |
| unknown keyword (`x-foo`) and `unevaluatedProperties` without a `$schema` | 200, id 11 |

So the registry validates the structure of the schema it understands, never constrains the declared draft, and
accepts unknown keywords. A 2020-12 schema with `$defs` and `$ref: "#/$defs/x"` was accepted (id 10).

**References.** `POST /subjects/cust-value/versions` with
`"references":[{"name":"address.json","subject":"address","version":1}]` and `{"$ref":"address.json"}` returned
`{"id":14}`; `GET /schemas/ids/14` returned the schema with `"references":[{"name":"address.json","subject":"address","version":1}]`;
`GET /subjects/address/versions/1/referencedby` returned `[14]`; `DELETE /subjects/address/versions/1` returned
`422 {"error_code":42206,"message":"One or more references exist to the schema ..."}`. The `references` array
is the same shape as Protobuf's, and `schema.Reference{Name, Subject, Version}` already models it.

**Compatibility** (`PUT /config/orders-value {"compatibility":"BACKWARD"}`, v1 =
`{type:object, properties:{id:integer}, required:[id]}`, draft-07, open content model; `POST
/compatibility/subjects/orders-value/versions/latest?verbose=true`):

| Candidate v2 | Level | `is_compatible` | Reason from the registry |
| --- | --- | --- | --- |
| adds optional `name: string`, still open | BACKWARD | **false** | `PROPERTY_ADDED_TO_OPEN_CONTENT_MODEL` |
| adds optional `name`, `additionalProperties:false` | BACKWARD | false | the same, plus `ADDITIONAL_PROPERTIES_REMOVED` (the keyword is new in v2) |
| `id`: `integer` to `number` | BACKWARD | true | |
| `id`: `integer` to `string` | BACKWARD | false | `TYPE_CHANGED` at `#/properties/id` |
| adds required `name` | BACKWARD | false | `PROPERTY_ADDED_TO_OPEN_CONTENT_MODEL` |
| adds optional `name`, open | **FORWARD** | **true** | |

`POST /subjects/orders-value/versions` with the narrowing `id: string` under BACKWARD returned
`409 {"error_code":409,"message":"Schema being registered is incompatible with an earlier schema for subject ...
details: [{errorType:\"TYPE_CHANGED\", ...}]"}`, and an Avro schema posted to the JSON subject returned 409
`Incompatible because of different schema type`.

**The wire format and producer validation**, from Confluent's own `kafka-json-schema-console-producer` (bytes
read back with `kafka-console-consumer ... | od -c`):

```text
topic jt2, record {"id":1,"price":1.50}, schema registered as id 12:
0000000  \0  \0  \0  \0  \f  {  "  i  d  "  :  1  ,  "  p  r  i  c  e  "  :  1  .  5  0  }  \n
```

That is the magic byte `0`, the 4-byte big-endian schema ID (12 = `\f`), then the **JSON text exactly as given**
(`1.50` kept) with no message-index. Producing `{"id":"abc"}` against `id: integer` with the default
properties failed in `org.everit.json.schema.Schema.validate` (stack trace through
`AbstractKafkaJsonSchemaSerializer.validateJson`). With `--property json.fail.invalid.schema=false` the record
**was written**: `\0 \0 \0 \0 \f { " i d " : " a b c " }`.

**Pass 2: Confluent's own validators, by version.** `kafka-json-schema-serializer` and `-provider` at 7.5.0 (everit
1.14.2, no sKema), 7.6.0 (`json-sKema-0.10.0`) and 7.9.0 (`json-sKema-0.19.0`, everit 1.14.3), Java 17,
`JsonSchema.validate(JsonNode)` (the call `AbstractKafkaJsonSchemaSerializer.validateJson` makes) and
`KafkaJsonSchemaSerializer` with a mock registry and the default `json.fail.invalid.schema=true`:

| Check | 7.5.0 | 7.6.0 | 7.9.0 |
| --- | --- | --- | --- |
| `unevaluatedProperties:false`, extra property, `$schema` 2020-12 and 2019-09 | valid | **rejected** | **rejected** |
| the same, `$schema` draft-07, or no `$schema` | valid | valid | valid |
| the same record through the **serializer** | wrote it | **wrote it** | rejected |
| `prefixItems:[integer]` with `["a"]`, 2020-12 | valid | rejected | rejected |
| `dependentRequired:{a:[b]}` with `{"a":1}`, 2020-12 | valid | rejected | rejected |
| `type:integer` with `1.0`: draft-04, 06, 07, no `$schema` | rejected | rejected | rejected (`expected type: Integer, found: Double`) |
| `type:integer` with `1.0`, 2020-12 | rejected | **valid** | **valid** |
| `type:integer` with `1.5` and `1e2`, draft-07 | rejected | rejected | rejected |
| `format: email` / `date-time` / `date` violated, draft-07 | rejected | rejected | rejected |
| the same, 2020-12 | rejected | **valid** | **valid** (annotation only) |
| serializer, `id:"abc"` against `integer`, default | not run | fails | fails `#/id: expected type: Integer, found: String` |
| serializer, same, `json.fail.invalid.schema=false` | not run | writes it | writes `\0\0\0\0\1{"id":"abc"}` |
| serializer, `{"p":1.50}` against `number` (a Jackson tree) | not run | not run | writes `{"p":1.5}` |

Read together with pass 1's console producer, which wrote `1.50` unchanged, **the text of a number is not
stable across Confluent producers** (a Jackson `DoubleNode` normalises it), so nothing here may depend on it.

**Validation library** (`santhosh-tekuri/jsonschema/v6` v6.0.3, a scratch module outside the repo, Go 1.25):

| Case | Result |
| --- | --- |
| draft-07 `type:integer`, `{"id":1.0}` | valid |
| draft-04 `type:integer`, `{"id":1.0}` | **valid** (the draft-04 specification says 1.0 is not an integer) |
| `{"id":"abc"}` | invalid |
| `{"id":9007199254740993}` | valid; `UnmarshalJSON` keeps the exact digits |
| `{"id":1e400}` against `integer` | valid |
| `unevaluatedProperties:false`, extra property | invalid under `$schema` 2020-12, **valid** under draft-07 (the same split Confluent 7.6+ shows) |
| `$schema` `draft-99` | compile error: `failing loading ".../draft-99/schema": invalid file url` |
| `pattern: "^(?=x)"` (lookahead) | compile error (not valid against the metaschema) |
| `$ref` to `https://example.invalid/x.json`, default loader | load error, no network access (`invalid file url`) |
| `{"id":1,"id":2}` through `encoding/json` and `jsonschema.UnmarshalJSON` | both give `id: 2`, **no error** |

**Not run, so UNVERIFIED:** which release between 7.6.0 and 7.9.0 made the serializer enforce 2019-09 and 2020-12 (only
the three versions above were run); the 7.5.0 serializer rows for `id:"abc"`; a registry **REST** run at 7.6 and 7.9
beyond pass 1's single 7.9.0 run; how the Java deserializer treats a record that fails validation on read (it validates
only when `json.fail.invalid.schema` is set on the consumer, per Confluent's documentation, not observed); behaviour of
the registry for `$dynamicRef`, `$anchor` and cross-subject `$ref` with a URL-form `name`; any JSON Schema registry
other than Confluent's (Apicurio, Redpanda, Karapace); and `JsonSchemaConverter`'s on-the-wire difference from the
serializer (it uses the same serializer class; not run).

Cleanup: pass 1's registry, broker and network were mine and were removed, and so was the registry image I
pulled (2.67 GB); `apache/kafka:4.2.0` was already on the machine and was left. Pass 2 created no containers; its
scratch Maven repositories live in the session scratchpad. A second pull of the registry image during the
revision was started and the Docker daemon then hung; a background job removes any `dsg2-` container, network
and that image once the daemon answers (see the PR comment for the outcome).

## Constraints

- **Invariant 6, schema handling never silently mangles data.** No coercion, truncation, rounding or silent
  last-key-wins. A value that does not fit the schema is an error, handled by the record's DLQ policy.
- **No network from the codec.** A `$ref` or `$schema` is never resolved over HTTP, DNS or the file system.
  References come from the registry through the `Resolver`, and the metaschemas are embedded.
- **Bounded cost.** Schema size, `$ref` depth, reference count, instance depth and instance size have limits
  with coded errors; a compile has a timeout and a failure is not cached (the Protobuf lesson).
- **Wire compatibility.** `TYPE_JSON = 3` is a public enum addition across repositories. An older reader must
  round-trip it unharmed and fail loudly, never mis-parse.
- **No speculative generality.** A strategy or option earns its place by a client in hand. `autoRegister` for
  JSON Schema has none.
- **Errors are API:** stable code, config path, suggested fix. `--json` on any new CLI surface (none planned).
- **Backward compatibility:** `avro.decode` must not start decoding other types by accident.

## Decision

### Types, wire enum, library

- `conduit-commons`: `TypeJSON` (the next `iota`), wire `TYPE_JSON = 3` in `schema.proto`, a
  `KnownSerdeFactories[TypeJSON]` entry, package `schema/jsonschema`. The PB-1 backward-compatibility proof is
  repeated: an old-vintage reader round-trips `TYPE_JSON = 3` unharmed (proto3 keeps the unknown value) and its
  `Schema.Serde()` fails with `ErrUnsupportedType`. It is a test in the PR, not prose.
- **Library: `santhosh-tekuri/jsonschema/v6`.** It supports drafts 4, 6, 7, 2019-09 and 2020-12 (the
  last two shown above), is Apache-2.0, had a push on 2026-11-18, and is **already a direct dependency of
  `conduit`**, so `conduit` adds nothing and `conduit-commons` adds one module. Not chosen:
  `xeipuuv/gojsonschema` (last release 2019-10, drafts up to 7); `google/jsonschema-go` (v0.4.3, an indirect
  dependency of `conduit` today, newer, aimed at 2020-12 for tool schemas; no draft choice that I verified);
  `kaptinlin/jsonschema` (v0.9.9, 229 stars, pre-1.0).
- `SerdeForType` returns a coded "JSON Schema inference is not supported" error (never nil), as the Protobuf
  entry does.

### Drafts

The `$schema` keyword picks the draft:

| `$schema` | Handling |
| --- | --- |
| absent | draft 7. Verified by behaviour: with no `$schema` Confluent 7.5.0, 7.6.0 and 7.9.0 do not enforce `unevaluatedProperties`, `prefixItems` or `dependentRequired`, exactly as under draft-07. (The serializer's `json.schema.spec.version=draft_7` default is for schemas it **derives from objects**, not for registered ones, so it is not the evidence.) |
| draft-04, 06, 07, 2019-09, 2020-12, from this exact list (with or without trailing `#`, `http` or `https` as published) | that draft; **draft-04 only without `integer`** (below) |
| anything else, including a custom metaschema or vocabulary URI | `processor.jsonschema_*.draft_unsupported`, naming the URI; nothing is attempted, because the registry accepted it and the library would try to load it |

There is **no `schema.draft` override**. The first draft had one so a user could read a 2020-12 schema "the way
Confluent's validators did"; pass 2 shows a 7.6+ producer enforces 2020-12, so that override would make Conduit
laxer than the producer, and its only remaining client is topics written by pre-7.9 producers, for whom
`json.decode` already exists. It returns only if a user with such a topic needs validation with a fixed draft
(open decision 1).

**Draft 4 and integers.** `santhosh-tekuri/jsonschema/v6` accepts `1.0` for `type: integer` under draft 4
(measured above); the draft-04 specification does not. "Honour `$schema`" would then accept what the schema
forbids, so the `Serde` **refuses a draft-04 schema that uses `integer` anywhere** with
`processor.jsonschema_*.draft04_integer_unsupported`: a static walk over the schema and every resolved
reference for a `type` equal to, or an array containing, `"integer"` (including under `properties`, `items`,
`definitions`, `allOf`/`anyOf`/`oneOf`/`not` and `$ref`). A draft-04 schema with only `number` types is
accepted. I did not choose a different library: none I looked at has a per-draft integer rule, and a schema walk
cannot make the library strict at the places `integer` applies, so refusing is the only fail-closed shape that
does not depend on the library. Tests: `TestDraft04IntegerSchemaRefused` (every nesting form and the array form
of `type`), `TestDraft04NumberOnlyAccepted`, a JSON-Schema-Test-Suite run including
`optional/zeroTerminatedFloats.json` (the required-only suite does not contain it; for draft 4 the test asserts
the schema is **refused**, and for drafts 6, 7, 2019-09 and 2020-12 that `1.0` validates against `integer`), and a
canary, `TestLibraryDraft04IntegerStillLax`, that documents the library's behaviour and fails the day the library
fixes it, which is the signal to remove the refusal.

For drafts 6 and later the specification counts `1.0` as an integer and so does the library. Confluent's
draft 4, 6 and 7 validator rejects it (table above), so for those drafts Conduit is laxer than the producer's
validator on one input; that is the specification's reading, it cannot make a record already on a topic wrong
(a producer with that validator would not have written it), and Conduit's own encode writes an integral float
as `1` (below), which every Confluent validator accepts.

Metaschemas are embedded in the binary; the compiler is given a loader that serves only those and the
registry's references, so there is no network or file access. A `$ref` that is not a registry reference and not
a local pointer fails with `schema_compile`. Patterns the library cannot compile (ECMA-262 lookahead, for
example) fail the same way, with the pattern's path; they are not weakened. `format` follows the draft (open
decision 4).

### Decode: validate, then decode

`jsonschema.decode` mirrors `avro.decode`: `field` (default `.Payload.After`), the Confluent header, schema by
ID. The `Serde`'s `Unmarshal`:

1. **Parse the JSON with a tokenizer that rejects duplicate keys** at any depth
   (`processor.jsonschema_decode.duplicate_key`, naming the path) and keeps numbers as text.
2. **Validate the instance against the compiled schema.** Any failure is
   `processor.jsonschema_decode.validation_failed`, with up to 5 instance paths and the failing keyword (not
   the values: they may be sensitive). There is no "decode anyway" mode; that is what `json.decode` is for.
3. **Convert to `opencdc.StructuredData`** by the rule in _Numbers_ below. `1e400` against `integer` passes
   validation (shown above) and is refused here, so it never reaches a destination. Text, booleans, null, arrays
   and objects map as in `json.decode`.
4. **Unknown properties follow the schema.** A schema without `additionalProperties:false` accepts them and
   they are kept, unchanged. A schema that forbids them rejects the record. A parameter
   `additionalProperties: schema|reject` (default `schema`) rejects records carrying properties the schema does
   not declare, for users who want drift to stop the pipeline. The default differs from `protobuf.decode`'s
   reject-by-default because a JSON payload has no field that decoding drops: nothing is lost by keeping it.

A record that is raw bytes with no Confluent header, or a header whose ID is unknown to the registry, is an
error with a stable code, exactly like the Avro decoder. A schema whose type is not JSON is
`processor.jsonschema_decode.schema_type_mismatch`.

### Numbers

The tokenizer keeps every number as its literal text, and conversion decides from the literal.

- **An integer literal** (no `.`, no exponent): fits `int64` gives `int64`; else fits `uint64` gives `uint64`;
  else `processor.jsonschema_decode.number_not_representable`. Never a `float64`.
- **Any other literal** (a fraction or an exponent): let `f = strconv.ParseFloat(literal, 64)`. Accept only if `f`
  is finite **and the decimal value of `strconv.FormatFloat(f, 'g', -1, 64)` equals the decimal value of the
  literal**, compared as numbers (sign, significant digits with trailing zeros removed, exponent), not as text.
  So `1.50` is accepted (it is `1.5`), `19.99` and `0.1` are accepted, `0.30000000000000004` is accepted,
  and `9007199254740993.5`, `1.00000000000000001` and `1e400` are refused, because their shortest `float64`
  rendering is a different number or infinity. This is the comparison the first draft's "exact to the shortest
  round trip" meant. It is deliberately **not** "the binary value equals the literal", which would refuse
  `0.1` and every price.
- **The Go type follows the literal, never the schema.** `1.0` and `1e2` against `type: integer` (valid in
  drafts 6 and later) become `float64(1)` and `float64(100)`: the value is unchanged and integral, but a
  destination that wants an integer receives a `float64`. Retyping by schema would make the validator's walk a
  type decision for the data; v1 does not do it (open decision 10).
- **Encode** writes `int64` and `uint64` as integers and `float64` with the shortest round-trip form, so an
  integral `float64(1)` is written as `1`. The original text of a number (`1.50`) is not preserved by decode and
  encode, and Confluent producers do not agree on number text either (pass 2).

Tests: `TestNumberConversionDecimalEquality` (the accepted and refused literals above),
`TestIntegralLiteralAgainstIntegerBecomesFloat64`, `TestNoNumberConvertedToFloatWhenIntegerLiteral`, and the fuzz
and `rapid` properties in the test plan.

### Type checks in the other decoders

JS-3 adds the same type check to `avro.decode` (and to `protobuf.decode` if the read shows it lacks one): a
schema whose type is not the processor's is `schema_type_mismatch`, a coded refusal. Without it, adding
`TypeJSON` would make `avro.decode` decode JSON Schema records, which hides a mis-wired pipeline. This is a
behaviour change only for configurations that were already failing.

### Encode: pre-registered only

`jsonschema.encode`: `field`, and `schema.subject` and `schema.version` (default `latest`), the
`preRegistered` strategy of `avro.encode`. For each record it **validates the structured value against the
schema first** and fails the record on any violation (no coercion: `int64` 1 against `integer` is fine,
`"1"` is not; a float with a fraction against `integer` is not). It then serializes the value to JSON and
writes the Confluent header (`0`, ID) in front. There is no `autoRegister` and no `fromRecord`: inferring a
JSON Schema from Go values cannot tell an integer from a number reliably, cannot express optionality, and has no
client in hand. Output text for numbers: `int64` and `uint64` as integers, `float64` with the shortest
round-trip form (`1.5`, not `1.50`); the original text of a number is not preserved by decode and encode, and
that is stated in the docs.

Encode needs `fromschema.SrSchemaType(TypeJSON) = sr.TypeJSON` (JS-2); registering a schema from Conduit is
not a goal, so nothing calls `CreateSchema` with a JSON schema in v1.

### Compatibility rules

Conduit does not evaluate compatibility. Confluent Schema Registry does, with the rules in the table above;
the built-in registry does none. Concretely:

- No change to `Client.CreateSchema` (it is not called for JSON). The `NONE`-on-first-register behaviour stays
  Avro-`autoRegister`-only.
- `conduit kc diff` already asks the registry for a verdict on a JSON Schema file
  (`kc.diff.schema_incompatible`). JS-5 adds a real-registry golden for a JSON subject so that the verdict and
  its messages are tested against Confluent 7.9.0.
- The runbook gives the verified rules and the one that surprises people: under `BACKWARD`, adding an
  optional property to an open schema fails; set `additionalProperties:false` from the first version, or use
  `FORWARD`/`FULL_TRANSITIVE` consciously.

### Migrate

JS-5 adds the `migrate` translation for `io.confluent.connect.json.JsonSchemaConverter` on a connector's key or
value: a source's output becomes `jsonschema.encode` with `schema.subject` from the subject name strategy and
`schema.version: latest`; a sink's input becomes `jsonschema.decode`. Settings that have no equivalent
(`json.fail.invalid.schema` on the converter, `use.latest.version`, `auto.register.schemas=true`) get blocking
or approximated notes with codes and fixes; none is dropped silently. Until JS-5 the existing "unsupported
converter" outcome stands.

### Error codes

`processor.jsonschema_decode.{validation_failed, duplicate_key, number_not_representable, schema_compile,
reference_resolve, draft_unsupported, schema_type_mismatch, limit_exceeded}` and the same set for
`processor.jsonschema_encode.*`. Each is registered with `conduiterr.Register`, has a config path or an
instance path, a suggested fix, and an entry in `llms.txt` and the docs.

## Alternatives considered

- **Decode without validation (a schema-aware `json.decode`).** Cheapest, and the Java consumer does about this
  by default. Lost: finding 3 shows non-conforming records exist; handing them on as validated is the silent
  mangling the invariant forbids. `json.decode` stays for users who want that.
- **Validate as draft-07 always (Confluent parity).** Never rejects what an old producer accepted. Lost: it
  silently ignores `unevaluatedProperties`, `prefixItems` and the rest of the keywords a 2020-12 author wrote on
  purpose, and a 7.6+ producer enforces them, so it would be laxer than the producer. No override either (see
  _Drafts_).
- **Swap the validation library to get a strict draft 4.** Lost: no candidate checked has a per-draft integer
  rule, and a different library would bring its own gaps to the suite.
- **Infer and auto-register schemas on encode.** Matches `avro.encode`'s `autoRegister`. Lost: no client needs
  it, the inference is lossy, and it registers into a registry whose compatibility Conduit would then have to
  manage.
- **Build the validator in `conduit` and keep `conduit-commons` unchanged.** No new dependency in commons.
  Lost: the connector SDK and processor SDK also use `Schema.Serde()`; a type that only works in the engine
  would fail in standalone plugins, and the seam in `KnownSerdeFactories` exists for this.
- **Resolve `$ref` over the network.** What the library does if given a loader. Lost: SSRF from a payload
  field, and it would make schema meaning depend on a server that can change.
- **Re-implement the registry's compatibility rules in Conduit.** Lost: two implementations of one rule set
  drift; the registry is the authority and is reachable from `kc diff`.

## Failure-mode analysis

| What happens | Behaviour | Test |
| --- | --- | --- |
| Record does not conform to its schema | `validation_failed`; DLQ policy applies; never decoded | write with `json.fail.invalid.schema=false`, read |
| Duplicate keys `{"id":1,"id":2}` | `duplicate_key`; never last-wins | unit and fuzz |
| Integer above int64/uint64, `1e400`, NaN-like text | `number_not_representable` | unit |
| `$schema` unknown (`draft-99`) | `draft_unsupported`; no load attempted | real registry registers it, Conduit refuses |
| `$ref` to a URL or file | `schema_compile`; zero requests to a test server | HTTP server must see no request |
| Reference cycle, depth bomb, huge schema, regex the library cannot compile | coded refusal within the limit and the timeout; a failure is not cached | adversarial fixtures |
| Registry unreachable, ID unknown, subject deleted | the existing client errors; the record fails, not guessed | registry stopped mid-run |
| Registry returns `schemaType` Avro or Protobuf to a JSON processor | `schema_type_mismatch` | mixed topic |
| Record written by an older producer (7.5.0, 7.6.0 serializer) that violates its own 2020-12 schema | `validation_failed` naming the keyword; read it unvalidated with `json.decode` if that is what you want | fixture written by the 7.6.0 serializer |
| Draft-04 schema that uses `integer` | `draft04_integer_unsupported` at schema parse; nothing decoded or encoded | `TestDraft04IntegerSchemaRefused` |
| `1.0` or `1e2` against `integer` (drafts 6+) | valid; becomes `float64`; value unchanged | `TestIntegralLiteralAgainstIntegerBecomesFloat64` |
| `format` violated under draft 7 or earlier | `validation_failed` (asserted, as Confluent's validators do); under 2019-09 and 2020-12 annotation only | `TestFormatMatrixAgainstConfluentFixtures` |
| Older Conduit sees `TYPE_JSON = 3` on the wire | `ErrUnsupportedType`, loud | old-vintage reader test |
| Concurrent first use of one schema | one compile (the commons serde cache), the others join | race detector |
| Pathological instance (depth, size, many properties) | bounded; `limit_exceeded` | fuzz |
| Encode value does not fit the schema | record fails, no output | unit |
| `avro.decode` given a JSON Schema ID | `schema_type_mismatch` | unit |
| Built-in registry, JSON subject | stored and served as is; no compatibility check, as for Avro | acceptance test on both registries |

Existing behaviour on the touched path: the commons serde cache and its transient-error rule (a failed parse is
not kept), the Avro limit machinery (`schema.avro.max-elements`, `avro.limit_exceeded`), and the
`Resolver` contract; `jsonschema` follows the same limit-and-code pattern and adds its own settings rather than
reusing the Avro one.

## Upgrade and rollback

- Additive. No existing pipeline changes behaviour, except a configuration in which `avro.decode` (or
  `protobuf.decode`) was reading a schema of another type, which now gets a coded error instead of whatever the
  other type's codec did.
- Wire: `TYPE_JSON = 3`. Old readers fail loudly (tested). New readers read old data unchanged.
- Rollback: remove the processors from the pipelines; nothing is stored by them. The registry content is
  untouched, since v1 never registers.
- Standalone plugins built with an older commons see the new type as unsupported until rebuilt; JS-6a bumps the
  SDKs and sweeps `ConduitIO/*` for direct `SerdeFactory` or `schema.Type` casts (the PB-6 check).
- New dependency in `conduit-commons`: `santhosh-tekuri/jsonschema/v6`, justified above; no new dependency in
  `conduit`.

## Observability

- Metrics: `conduit_jsonschema_validation_failed_total{processor,keyword}`, `..._compile_seconds`,
  `..._schema_cache_hits_total`, `..._number_not_representable_total`, with the schema subject and version as
  labels only when the cardinality is bounded by configuration.
- Log lines carry the code, the schema ID, subject and version, the instance path and the failing keyword, never
  a value.
- `pipelines validate` checks that a configured `schema.subject` exists and parses, when a registry is
  reachable.
- Runbook `docs/operations/jsonschema.md`: each code as symptom, diagnosis and remediation, with the draft
  divergence and the compatibility table.

## Test plan

1. **Real registry e2e (nightly, then required once green):** Confluent SR 7.9.0 and Kafka in compose, records
   from Confluent's `kafka-json-schema-console-producer` (valid; invalid with `json.fail.invalid.schema=false`),
   read through `jsonschema.decode`; and `jsonschema.encode` output read back by Confluent's
   `kafka-json-schema-console-consumer`. Goldens for the bytes above (`0`, ID, text).
2. **Draft matrix:** the tables of results in this document as fixtures for every draft, including `draft-99`,
   no `$schema`, the 2020-12 vs draft-07 `unevaluatedProperties` split, and the by-version Confluent rows.
   The fixtures (records and expected verdicts) are produced by a small Java program that runs Confluent's own
   validators, committed beside them with its Maven coordinates, and re-run by hand when a Confluent release
   changes behaviour.
3. **The JSON-Schema-Test-Suite** (the official suite) **including the `optional/` files**
   (`zeroTerminatedFloats.json`, `format`, `bignum`) for drafts 4, 6, 7, 2019-09 and 2020-12, through the
   `Serde`, with the draft-04 integer cases asserting refusal (see _Drafts_), so that a library upgrade that
   changes behaviour fails here.
4. **Invariant 6 tests:** duplicate keys; big integers; `1e400`; `-0`; strings that look like numbers; a float
   against `integer`; `additionalProperties:reject`; encode of a non-conforming value; the number-conversion
   tests named in _Numbers_; `TestDraft04IntegerSchemaRefused`. Each refusal must fail the record or the schema
   without output.
5. **Network test:** an HTTP server and a file in the test; every `$ref` form pointing at them; the server sees
   zero requests and the file is never read.
6. **Fuzz** `Parse` (schema), the JSON tokenizer and `Unmarshal`; seeds from the table; `rapid` property that
   `decode(encode(x)) == x` for integers and exactly representable floats over generated schema-conforming
   values, and that encode never emits bytes the same schema rejects.
7. **Compatibility of the enum:** an old-vintage `schema.proto` reader round-trips `TYPE_JSON = 3`.
8. **Registries:** the acceptance suite on the built-in registry and on Confluent, both with a JSON subject and
   a reference.
9. **Type checks:** `avro.decode`, `protobuf.decode` and `jsonschema.decode` each refuse the other two types.
10. **Guards:** the validate-before-decode and duplicate-key checks are marked
    `// guard: <name> tests=<regexp>`; the guard mutation gate must kill their removal. The gate runs in
    `conduit`, not yet in `conduit-commons`; JS-1 asks to add it there, or the guards live in `conduit`'s
    processor and the commons `Serde` is covered by its own mutation test.

## PR plan, risk tier and effort

Tiers use the CODEOWNERS floor, which includes `/pkg/schemaregistry/`, `/pkg/kcmigrate/` and `/.github/`
as Tier 1; the Protobuf design called the commons enum change Tier 2 with one Tier 1 condition and asked
DeVaris to confirm, and I declare JS-1 Tier 1 because decode validation is invariant 6 and the enum is a
cross-repository contract.

Effort model: the one used in #3529, in agent-days. Build days plus review rounds at 0.25 d per round, with 4
rounds for each Tier 1 PR and 1 for each Tier 2 or 3 PR. My first draft (23.0 build days, 34.75 total) used 0.5
to 0.75 d per round and 2 to 3 rounds, and build days sized by elapsed-day intuition. The library does most of
the validation work, so build days are mostly glue, refusals and tests. I adopt the reviewer's build figures,
each checked below.

| PR | Repo | Scope | Tier | Build | Rounds | Review | Total | Why this build figure |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| JS-1 | `conduit-commons` | `TYPE_JSON = 3`, `schema/jsonschema` Serde: parse, drafts, embedded metaschemas, no-network loader, references through `Resolver`, duplicate-key tokenizer, validate then decode, the number rules, draft-04 integer refusal, per-draft `format`, limits, fuzz, property and suite tests, enum-compat test | 1 | 3.0 | 4 | 1.0 | 4.0 | about 2.5k lines with tests over a library that validates; the suite run and the Confluent fixtures are the bulk. 4.0 if the suite exposes library gaps |
| JS-2 | `conduit` | `toschema`/`fromschema` for JSON, wiring to the built-in and Confluent registries, acceptance on both | 1 (floor: `pkg/schemaregistry`) | 1.0 | 4 | 1.0 | 2.0 | two small mapping functions and an acceptance case |
| JS-3 | `conduit` | `jsonschema.decode`, codes, `schema_type_mismatch` in `avro.decode` and (if needed) `protobuf.decode`, docs in the spec text | 2 | 1.5 | 1 | 0.25 | 1.75 | the processor mirrors `avro.decode`; 2.5 if `protobuf.decode` has no type check and needs its own tests |
| JS-4 | `conduit` | `jsonschema.encode`, pre-registered, validate-before-encode | 2 | 1.0 | 1 | 0.25 | 1.25 | mirrors `avro.encode`'s `preRegistered` |
| JS-5 | `conduit` | `migrate` rule for `JsonSchemaConverter`, `kc diff` JSON compatibility golden against the real registry | 1 (floor: `pkg/kcmigrate`) | 1.5 | 4 | 1.0 | 2.5 | one rule file plus its harness cases |
| JS-6a | `conduit-processor-sdk`, `conduit-connector-sdk`, `conduit` | SDK bumps, repo-wide sweep for direct `SerdeFactory` and `schema.Type` casts, `llms.txt`, `conduit.io` docs, runbook | 3 | 1.0 | 1 | 0.25 | 1.25 | the PB-6 sweep and docs |
| JS-6b | `conduit` | Real-registry e2e CI job (nightly), then promoted to required | 1 (floor: `.github`) | 0.75 | 4 | 1.0 | 1.75 | a compose file and a job; promotion is a settings change |
| | | | | **9.75** | | **4.75** | **14.5** | |

Decode (JS-1 to JS-3, the unblocker for reading existing topics) is **7.75 agent-days**; encode and migrate
follow. Dropping the `schema.draft` override saved no line item. The `format` per-draft handling and the
draft-04 refusal are inside JS-1's 3.0.

## Open decisions for DeVaris

1. **Default draft and strictness.** Options: honour `$schema`, draft 7 when absent, refuse unknown
   (recommended); always validate as draft 7 to match old Confluent producers; validate leniently and log.
   **Recommendation: honour `$schema`.** It is what a 7.6+ producer enforces (pass 2), and with the draft-04
   integer refusal it never accepts what the schema forbids. The cost is narrower than the first draft said: a
   topic written by a pre-7.9 producer can hold records that violate their own 2019-09 or 2020-12 schema
   (7.5.0 enforced none of those keywords; the 7.6.0 serializer wrote a violating record). Conduit refuses
   them with an error naming the keyword, and `json.decode` reads them unvalidated. I dropped the
   `schema.draft` override because it has no client in hand (speculative generality); **if you know of such a
   topic you need validated, say so and it returns, scoped to pre-7.9 producers.**
2. **Duplicate keys.** Refuse (recommended) or accept last-wins with a warning. **Recommendation: refuse.**
   `{"id":1,"id":2}` changing a value is the silent change the invariant forbids. Check the existing
   `json.decode` for the same: not examined here, and if it collapses, that is its own fix.
3. **Unknown properties default.** `schema` (recommended; the schema decides, nothing dropped) or `reject`.
4. **`format` keyword.** Pass 2 settled what Confluent does: its validators **assert** `format` (`email`,
   `date-time`, `date`) under draft 7 and earlier in 7.5.0, 7.6.0 and 7.9.0, and treat it as an annotation under
   2019-09 and 2020-12 from 7.6 (matching those drafts' default). Options: follow that per draft (recommended);
   annotation only everywhere; assert everywhere. **Recommendation: assert for drafts 4, 6, 7 and absent
   `$schema`, annotation for 2019-09 and 2020-12.** It never accepts what the producer's own validator
   rejected. The risk runs the other way: the library's format checkers differ from everit's (for example
   `date-time` strictness), so Conduit could reject a value Confluent accepted; `TestFormatMatrixAgainstConfluentFixtures`
   measures that before JS-1 merges, and if the difference is material the fallback is annotation only with the
   gap documented in the runbook.
5. **Encode inference (`autoRegister`).** No (recommended). Revisit only with a user who cannot pre-register.
6. **Type checks in `avro.decode` and `protobuf.decode`.** Add them in JS-3 (recommended). It is a coded
   refusal where today another codec would run; the alternative is to ship `TypeJSON` with `avro.decode`
   silently decoding JSON Schema records.
7. **Tier for JS-1.** Tier 1 (declared) or Tier 2 as in the Protobuf design. **Recommendation: Tier 1.** The
   enum is a public contract and the validator is where invariant 6 is enforced; the three extra rounds
   (0.75 agent-day) are cheap against a decoder that is wrong.
8. **Other registries** (Apicurio, Redpanda, Karapace): out of scope; the design uses only the Confluent API
   and the compatibility claims are Confluent's. Say so in the docs.
9. **Draft-04 schemas that use `integer`.** Refuse them with `draft04_integer_unsupported` (recommended), accept
   them with the library's lax `1.0`, or implement a strict draft 4 in the `Serde`. **Recommendation: refuse.** It
   is the only option that holds invariant 6 without trusting the library; it excludes some old schemas, and
   the canary test tells us when the library makes the refusal unnecessary.
10. **Type of an integral literal against `integer`.** `float64` (recommended: the Go type follows the literal;
    the value is unchanged) or `int64` by schema walk. **Recommendation: `float64` in v1.** A destination
    that needs an integer gets a whole-valued float; retyping by schema is a larger design with its own failure
    modes and has no client yet.

## Related

- `20260823-protobuf-schema-support.md`: the seam, the enum compatibility argument and the PB-6 sweep this
  repeats; it deferred this document.
- `20261015-structured-data-integer-precision.md`: why a number is never rounded into a `float64`.
- `20261203-kc-lint-and-diff.md`: the registry compatibility check this reuses.
- `20261014-runtime-scoped-builtin-schema-services.md`: how built-in plugins reach the registry.
- `docs/operations/avro-limit-exceeded.md`: the limit-and-code pattern the new processors follow.
- `ROADMAP.md`, v0.23 "Drop-in": "JSON Schema support in the Schema Registry integration".
