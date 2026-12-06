# Integer outside the protobuf safe range (`plugin.integer_not_representable`)

A connector plugin that negotiated only connector protocol v1 or v2 receives structured data as a
protobuf `Struct`, where a number is a double. An integer outside +-(2^53-1) would be rounded on
the way (`9007199254740993` arrives as `9007199254740992`), and a rounded key deletes or
overwrites the wrong row downstream. Conduit refuses the record instead. Nothing is rounded,
dropped or acknowledged by mistake.

## What happens

Both engines (the classic engine and `--preview.pipeline-arch-v2`) behave the same way. The refusal
is made for one record: Conduit nacks it, and the pipeline's dead-letter queue (DLQ) policy decides.

| DLQ setting | What happens to the refused record | Pipeline |
| --- | --- | --- |
| DLQ enabled (`window-nack-threshold` above 0), within the threshold | Written to the DLQ and acknowledged at the source. It does **not** replay. The error is in the DLQ record's `conduit.dlq.nack.error` metadata. | Keeps running. The other records of the batch are delivered in order. |
| Default DLQ (threshold 0, nothing configured) | Not acknowledged. After a restart it is read again and refused again. | **Degraded** with this code. Records before it were delivered and acknowledged; it and the records after it were not. |
| DLQ enabled, threshold exceeded | Not acknowledged, replays on restart. | **Degraded**. |

## Symptom

Pipeline degraded: its error carries the stable code `plugin.integer_not_representable`, the field
path from the record root in the error's config path (for example `payload.after.id` or `key.id`),
and the Go type of the value. The value itself is never in the error. With a DLQ, the same message
is in `conduit.dlq.nack.error` of each DLQ record.

## Diagnosis

1. Read the field path in the error. It names the key or payload field that holds the wide
   integer.
2. Check which connector protocol the destination negotiated (the plugin's SDK version). Protocol
   v3 carries 64-bit integers exactly and never raises this error.

## Remediation

Pick one:

- Keep schema extraction on (`sdk.schema.extract.key.enabled` and
  `sdk.schema.extract.payload.enabled`, both default `true`), so the value crosses as Avro bytes.
  Not available for `uint` and `uint64` fields.
- Send the key or payload as raw JSON instead of structured data.
- Convert the field to a string upstream (`field.convert`). Safe only if the destination parses
  the string into its integer type exactly. MySQL does not.
- Upgrade the destination connector to a build with protocol v3.

A DLQ connector on protocol v1 or v2 refuses the same record, so a record routed to it fails that write and
the pipeline degrades; use a DLQ on protocol v3 or the built-in log DLQ.

Then restart a degraded pipeline. Without a DLQ it resumes from the last stored position and reads
the refused record again; nothing was lost. Records already in the DLQ stay there and must be
replayed from it, because the source position moved past them.

## Related

- [Guarantee 6](../architecture/guarantees.md)
- Design: [20261015-structured-data-integer-precision](../design-documents/20261015-structured-data-integer-precision.md)
