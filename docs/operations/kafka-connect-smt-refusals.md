# Kafka Connect transform chains that `migrate` does not translate (`kc.smt_unsupported`)

Design: `docs/design-documents/20261110-kafka-connect-smt-pack.md` (A5 and A11).

## Symptom

`conduit migrate kafka-connect` exits 2, the pipeline is written `stopped`, and the report has blocking entries with the
code `kc.smt_unsupported` on `transforms`, on each `transforms.<alias>.*` key and on each `predicates.*` key it uses. The
`transforms` entry names the transform that refused the chain.

## Diagnosis

A chain is translated all or nothing. One transform that migrate cannot translate exactly refuses the whole chain, and
no processor of it is written. Read the entry of the refused transform: its reason and fix say why, and which release
translates it. The other entries of the chain say "could be translated on its own, but ... no processor of the chain is
written".

## Remediation

Keep the connector on Kafka Connect until the transform is translated, or replace it by hand with the equivalent
processor and remove it from the Kafka Connect config.

`--accept-gaps` alone does **not** accept this code. Running the pipeline without the chain changes what it delivers: a
dropped `ReplaceField` exclude delivers a column Kafka Connect removed (exposure), a dropped `Filter` delivers records
Kafka Connect dropped, a dropped `RegexRouter` writes another topic. If that is what you want, say so by name:

```bash
conduit migrate kafka-connect connectors/ --accept-gaps --accept-gap-code kc.smt_unsupported
```

The report then lists the chain in `acceptedGaps` with its code, and the pipeline is written `running` with none of the
chain's processors. `--accept-gap-code` is repeatable and has no effect without `--accept-gaps`.

The `kc_migrate` MCP tool exposes neither flag, so an agent cannot turn a refused chain into a running pipeline.

`--accept-gaps` alone still accepts the other blocking entries, such as `kc.target_capability_missing`, and the notes of
the families the design does not name. `kc.output_shape_differs` of Debezium MySQL also needs its code
(`--accept-gap-code kc.output_shape_differs`).
