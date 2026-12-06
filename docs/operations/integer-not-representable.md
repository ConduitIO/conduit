# Integer outside the protobuf safe range (`plugin.integer_not_representable`)

A connector plugin that negotiated only connector protocol v2 receives structured data as a
protobuf `Struct`, where a number is a double. An integer outside +-(2^53-1) would be rounded on
the way (`9007199254740993` arrives as `9007199254740992`), and a rounded key deletes or
overwrites the wrong row downstream. Conduit refuses the write instead. Nothing is rounded,
dropped or acknowledged.

## Symptom

The pipeline is **degraded**. Its error carries the stable code
`plugin.integer_not_representable`, the field path from the record root in the error's config
path (for example `payload.after.id` or `key.id`), and the Go type of the value. The value itself
is never in the error. The refusal is pipeline-level: the DLQ policy is not consulted, and the
pipeline does not retry, because the same record would be refused again.

## Diagnosis

1. Read the field path in the error. It names the key or payload field that holds the wide
   integer.
2. Check which connector protocol the destination negotiated (`conduit connectors ...`, or the
   plugin's SDK version). Protocol v3 carries 64-bit integers exactly and never raises this error.

## Remediation

Pick one:

- Keep schema extraction on (`sdk.schema.extract.key.enabled` and
  `sdk.schema.extract.payload.enabled`, both default `true`), so the value crosses as Avro bytes.
  Not available for `uint` and `uint64` fields.
- Send the key or payload as raw JSON instead of structured data.
- Convert the field to a string upstream (`field.convert`). Safe only if the destination parses
  the string into its integer type exactly. MySQL does not.
- Upgrade the destination connector to a build with protocol v3.

Then restart the pipeline. It resumes from the last stored position and re-reads the refused
record. Nothing was lost.

## Related

- [Guarantee 6](../architecture/guarantees.md)
- Design: [20261015-structured-data-integer-precision](../design-documents/20261015-structured-data-integer-precision.md)
