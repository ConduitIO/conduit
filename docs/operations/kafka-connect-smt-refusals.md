# Kafka Connect transform chains that `migrate` does not translate (`kc.smt_*`)

Design: `docs/design-documents/20261110-kafka-connect-smt-pack.md` (A2, A3, A5, A7 and A11).

## Symptom

`conduit migrate kafka-connect` exits 2, the pipeline is written `stopped`, and the report has blocking entries with one
of the codes below on `transforms`, on each `transforms.<alias>.*` key and on each `predicates.*` key it uses. The
`transforms` entry names the transform that refused the chain.

| Code | Meaning | Accepting it means |
| --- | --- | --- |
| `kc.smt_unsupported` | A transform migrate does not translate exactly. | The pipeline runs without the chain. |
| `kc.smt_class_unverified` | The connector class has no verified reference behaviour for transforms (Debezium MySQL), so every transform is refused, a `Filter` and a predicate too. | The pipeline runs without the chain. |
| `kc.smt_converter_default` | The chain translates, but a key or value converter may write a column's schema default where Conduit writes NULL. | The chain is emitted, and you accept that its values differ. |
| `kc.smt_debezium_output` | In Debezium-compatible output mode a transform that changes the key, the value or the topic would break the encoder, which works from the source's schema, or be ignored. | The pipeline runs without the chain. |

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
