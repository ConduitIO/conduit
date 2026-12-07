# Kafka Connect transform chains that `migrate` does not translate (`kc.smt_*`)

Design: `docs/design-documents/20261110-kafka-connect-smt-pack.md` (A2, A3, A5, A7 and A11).

## What is translated

Only transforms that `migrate` can reproduce exactly are translated, and only on the connector classes whose Kafka
Connect behaviour is verified (the Debezium Postgres source, the Kafka sink and the Kafka mirror source). Each one ships
with a Kafka Connect oracle case that it diffs clean against.

| Transform | Becomes | Where | Refused when |
| --- | --- | --- | --- |
| `Filter` | a `filter` processor, with the predicate as its condition | every verified class | it has a `$Key` or `$Value` suffix (Kafka Connect has no such class) |
| `TopicNameMatches` | a condition that matches the whole topic | Debezium Postgres (topic `<topic.prefix>.<schema>.<table>`), S3 sink (the Kafka topic) | the pattern uses a construct Java and Go read differently (lookaround, backreferences, possessive quantifiers, `\p{...}`, non-ASCII), or the topic is unknown |
| `HasHeaderKey` | a condition on the `kafka.header.<name>` metadata the Kafka source writes | S3 sink | a source chain, mirror mode, a header name that is not printable ASCII |
| `RegexRouter` | the Kafka destination's `topic` template | Debezium Postgres | the regex or replacement is outside the Java/Go subset, the topic is unknown, or the destination has no topic setting (the S3 destination has none) |
| `ReplaceField` (`exclude`, `renames`) | `field.exclude` of each field on `.Payload.After` (skipping a delete) and on `.Payload.Before` (only when there is one), and one `field.rename` per mapping on each image. A record that already has a rename target fails, as Kafka Connect fails it | Debezium Postgres, after an unwrap | `include` (v0.23), `ReplaceField$Key`, renames that swap, chain, repeat or rename a field to itself, a name that is also in `exclude`, a name with a dot or a space, `replace.null.with.default` unset or `true`, a schema-carrying value converter, or no unwrap before it (the value would be the Debezium envelope) |
| `HoistField$Value` | `field.hoist` on `.Payload.After` (a delete's nil after-image is wrapped, as Kafka Connect wraps a null) and on `.Payload.Before` (only when there is one). Cannot fail a record | Debezium Postgres, after an unwrap | `HoistField$Key`, a field name that is not letters, digits and underscores, a schema-carrying value converter, a sink or mirror chain (the value is bytes), or no unwrap before it |
| `InsertField$Value` (`static.field` with `static.value`, or `topic.field`) | a string `field.set` on `.Payload.After` (skipping a delete) and on `.Payload.Before` (only an existing image that lacks the field), after an `error` processor that fails a record that already has the field, as Kafka Connect throws on the duplicate. **Can fail a record** (see below) | Debezium Postgres, after an unwrap | `replace.null.with.default` unset or `true`, `partition.field`, `offset.field`, `timestamp.field` (v0.23), `static.field` with `topic.field` in one transform, an empty `static.value`, `InsertField$Key`, a name that is not letters, digits and underscores, an undefined topic, a schema-carrying value converter, or no unwrap before it |
| `ValueToKey` | an `error` processor on a nil after-image, `field.exclude` of `.Key`, then one `field.set` with `from` per field. **Can fail a record, deletes included** (see below) | Debezium Postgres, after an unwrap | `replace.null.with.default` unset or `true`, a field listed twice, a name that is not letters, digits and underscores, a schema-carrying key or value converter, or no unwrap before it |
| `ExtractNewRecordState` | nothing: the Conduit Postgres source already emits the row, and a delete's after-image is nil as Kafka Connect's value is null | Debezium Postgres | `replace.null.with.default` unset or `true`, any `delete.tombstone.handling.mode` but `tombstone`, `add.fields`, `add.headers`, `route.by.field`, `drop.fields.*`, a predicate on it, a schema-carrying value converter, a sink chain (the value is bytes) |
| `ExtractField$Value` (`field=after`) | nothing, for the same reason | Debezium Postgres, as the first unwrap | every other field (a column is a scalar), `replace.null.with.default` unset or `true`, `ExtractField$Key`, a second unwrap point |
| `Flatten` | nothing | none | always: on a Debezium source Kafka Connect writes a column's default where Conduit writes NULL, and on a sink chain the value is bytes |
| `RecordIsTombstone` | nothing yet | none | always: its handling after an unwrap has no oracle diff yet, and a Kafka source cannot tell a null value from an empty one |

The Debezium Postgres topic is known only when `table.include.list` lists tables of one schema, `topic.prefix` is a plain
name, and `topic.delimiter` and `topic.naming.strategy` are not set. A chain that reads the topic then starts with an
error processor, `smt-topic-guard`.

### Translations that can fail a record

`InsertField` (a record that already has the field), `ValueToKey` (a null value, which every delete is after the
unwrap; a record that lacks a listed field) and the topic guard fail the record, as Kafka Connect fails it (its task
stops). Nothing is lost and nothing is written downstream (invariants 1 and 3). Until the engine treats these errors as
fatal (drift check A4), the default dead-letter queue (window 1, threshold 0) retries the same record without end, so
the pipeline stalls on it instead of halting with the error. Set `pipelines.error-recovery.max-same-record-retries` to
bound the retries, or keep the chain on Kafka Connect if the table has deletes (`ValueToKey`) or a column of the same
name (`InsertField`).

### `smt-topic-guard` fails a record

Symptom: the pipeline stops or retries a record with the error "The record's opencdc.collection is not the bare name of
a
table in the tables setting". Diagnosis: the record's `opencdc.collection` is `<schema>.<table>`. The Postgres source
writes that for a table outside the `tables` setting that a wider publication streams (a publication of the same name that
already existed), or for a table renamed while the pipeline ran. Kafka Connect would not have captured the table, and the
topic it would have written is unknown, so the record is not written anywhere. Remediation: narrow the publication to the
listed tables (or set `logrepl.publicationName` to a new name so Conduit creates its own), or finish the rename and
restart the pipeline.

## Symptom

`conduit migrate kafka-connect` exits 2, the pipeline is written `stopped`, and the report has blocking entries with one
of the codes below on `transforms`, on each `transforms.<alias>.*` key and on each `predicates.*` key it uses. The
`transforms` entry names the transform that refused the chain.

| Code | Meaning | Accepting it means |
| --- | --- | --- |
| `kc.smt_unsupported` | A transform migrate does not translate exactly. | The pipeline runs without the chain. |
| `kc.smt_class_unverified` | The connector class has no verified reference behaviour for transforms (Debezium MySQL), so every transform is refused, a `Filter` and a predicate too. | The pipeline runs without the chain. |
| `kc.smt_converter_default` | The chain translates, but a key or value converter may write a column's schema default where Conduit writes NULL. | The chain is emitted, and you accept that its values differ. |
| `kc.smt_debezium_output` | In Debezium-compatible output mode a transform that changes the key, the value or the topic would break the encoder, which works from the source's schema, or be ignored. | The pipeline runs without the chain. Today a Debezium Postgres connector with `transforms` is not written in Debezium mode (its pipeline is the OpenCDC one, with the blocking `kc.output_shape_differs` note), so no migration raises this refusal today; it stays for a class that writes Debezium mode and has transforms. |

## Diagnosis

A chain is translated all or nothing. One transform that migrate cannot translate exactly refuses the whole chain, and
no processor of it is written. Read the entry of the refused transform: its reason and fix say why, and which release
translates it. The other entries of the chain say "could be translated on its own, but ... no processor of the chain is
written".

## Remediation

Keep the connector on Kafka Connect until the transform is translated, or replace it by hand with the equivalent
processor and remove it from the Kafka Connect config. For `kc.smt_converter_default`, set the converter setting named in
the entry's fix (`replace.null.with.default=false` for `JsonConverter`, `ignore.default.for.nullables=true` for the
Confluent converters) on the Kafka Connect side, so that both sides write NULL, and re-run. A chain refused for two
reasons needs both codes named.

`--accept-gaps` alone does **not** accept any of these codes. Running the pipeline without the chain changes what it
delivers: a dropped `ReplaceField` exclude delivers a column Kafka Connect removed (exposure), a dropped `Filter`
delivers records Kafka Connect dropped, a dropped `RegexRouter` writes another topic. If that is what you want, say so
by name:

```bash
conduit migrate kafka-connect connectors/ --accept-gaps --accept-gap-code kc.smt_unsupported
```

The report then lists the chain in `acceptedGaps` with its code. For every code except `kc.smt_converter_default` the
pipeline is written `running` with none of the chain's processors. `--accept-gap-code` is repeatable and has no effect
without `--accept-gaps`.

The `kc_migrate` MCP tool exposes neither flag, so an agent cannot turn a refused chain into a running pipeline.

`--accept-gaps` alone still accepts the other blocking entries, such as `kc.target_capability_missing`, and the notes of
the families the design does not name. `kc.output_shape_differs` of Debezium MySQL also needs its code
(`--accept-gap-code kc.output_shape_differs`).
