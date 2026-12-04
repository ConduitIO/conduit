# Debezium output: pipeline start refusals (`debezium.*`)

A pipeline that uses the Debezium-compatible output (a `debezium.encode` processor, or a source with
`debezium.enabled`) is checked when it starts, before any connector is built or opened. A refusal reads nothing from
the source and acks nothing. The checks live in `pkg/lifecycle/startcheck` and run in both engines; they are not run
for a pipeline that uses neither. The design is
[the Debezium-compatible output design](../design-documents/20261012-debezium-compatible-output.md).

A refusal is a coded error with the config path of the object at fault and a suggestion. On a recovery restart the
same refusal degrades the pipeline instead of retrying, because the stored configuration will not change by itself.

## Symptom, diagnosis, remediation

| Code | Symptom | Diagnosis | Remediation |
| --- | --- | --- | --- |
| `debezium.encode_not_last` | start refused; names the processor that runs after the encoder | a processor sits after `debezium.encode` on the path to a destination, including one attached to a destination connector; it would see converter bytes | make `debezium.encode` the last processor, normally on the Kafka destination; move the others before it |
| `debezium.encode_condition_unsupported` | start refused at `<processor>/condition` | the encoder has a `condition`; a record that skipped it would reach Kafka as an ordinary message | remove the condition; filter earlier in the pipeline |
| `debezium.encode_destination_unsupported` | start refused; names a destination | the destination's specification does not declare `conduit.capability.messages.version` (or declares less than the plan frame version), or the plugin could not be found in the registry to check | use a plan-capable destination (the Kafka destination from the release that declares it); put the encoder on that destination only |
| `debezium.capability_reserved` | start refused at a connector or DLQ setting | a setting uses the reserved `conduit.capability.` prefix, which only a plugin specification may declare | remove the setting |
| `debezium.dlq_not_halting` | start refused at `/dead-letter-queue` | the DLQ window is not size 1 with nack threshold 0; dead-lettering one event of a key breaks per-key order, and a window size of 0 disables the window so the pipeline never stops | set `dead-letter-queue.window-size: 1` and `window-nack-threshold: 0` |
| `debezium.encode_missing` | start refused at the source's `debezium.enabled` | a source runs in Debezium mode and the pipeline has no `debezium.encode` | add the encoder, or set `debezium.enabled: false`; an environment reference in the value is treated as enabled |
| `debezium.encode_not_builtin` | start refused at a processor named `debezium.encode` | the processor resolves to a standalone plugin (which shadows the built-in one for an unprefixed name) or cannot be resolved to the built-in encoder | use `builtin:debezium.encode`; rename or remove any standalone processor called `debezium.encode` |
| `debezium.enabled_invalid` | start refused at a source's `debezium.enabled` | the value is not a boolean (`yes`, `on`, a typo, empty); an unparsable value would otherwise read as off and skip these checks | set it to `true` or `false` |
| `debezium.standalone_before_encode` | start refused; names a processor or source connector | a standalone processor or source sits before the encoder; records cross the plugin protocol there (integers above 2^53 become floats, bytes become base64), or the plugin kind could not be determined | use built-in processors and the built-in Postgres source before the encoder, or move the processor after it |

## Record-level failures that halt the pipeline

These come from `debezium.encode` for one record, are deterministic, and are on the engine's closed fatal list
(`pkg/lifecycle/enginefatal`): with the halting DLQ above the pipeline degrades once with the code, instead of
looping in `Recovering`.

| Code | Meaning | Remediation |
| --- | --- | --- |
| `debezium.descriptor_missing` | the record has no usable Debezium descriptor, topic or source metadata | run `debezium.encode` only on records from the Postgres source in Debezium mode |
| `debezium.record_schema_mismatch` | a processor before the encoder changed the record so it no longer matches its descriptor | keep processors before the encoder type-preserving, or move them |
| `debezium.value_out_of_range` | a value does not fit its declared type | fix the data or the source column type |
| `debezium.unsupported_type` | the descriptor names a type the encoder cannot serialize | see the supported-type list in the design |
| `debezium.old_key_unavailable` | a primary-key change has no usable old key | use `REPLICA IDENTITY FULL` or keep the key columns in the old tuple |
| `debezium.invalid_name` | a schema, field or topic name is not valid for Avro or the registry | rename, or set `schema.name.adjustment.mode` on the source |
| `debezium.operation_unsupported` | a truncate or unknown operation reached the encoder | keep `skipped.operations` at `t` on the source |

`debezium.registry_unavailable` and `debezium.latest_schema_mismatch` are not on the list: the registry can come back,
and an operator can register the schema the source now produces. The pipeline keeps recovering while that is fixed.
