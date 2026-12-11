# Pipeline degraded on a rejected record from a migrated transform chain

A pipeline that `conduit migrate kafka-connect` wrote from a Kafka Connect connector with transforms (SMTs) stopped
(`degraded`) on one record, and the status error carries one of these codes:

| Code | Raised by | Meaning |
| --- | --- | --- |
| `smt.record_rejected` | the `error` processor emitted for a link | Kafka Connect fails this record at this link too (for example `ValueToKey` on a null value, `InsertField` onto a field the record already has, a `TimestampRouter` record with no valid `opencdc.createdAt`). The message names the transform alias. |
| `flatten.key_collision` | `flatten` | Two paths of the record flatten to the same field name; one value would overwrite the other. |
| `flatten.not_structured` | `flatten` | The flattened key or payload holds raw data, so there are no field names to flatten. |
| `field.set.from_missing` | `field.set` | The field the processor copies from is absent in the record. |
| `field.set.time_missing` | `field.set` | A date function of the `value` template (`date`, `dateInZone`, `htmlDate`, ...) got a missing, empty or zero time, for example a record without `opencdc.createdAt` routed by `TimestampRouter`. |
| `field.set.side_not_structured` | `field.set` | The processor reads from or writes into a key or payload that holds raw data, or would store something other than structured data as a whole side. |

This is Kafka Connect's `errors.tolerance=none`: the task stops on the record. The migrated pipeline does the same
(#3486, A4 of `docs/design-documents/20261110-kafka-connect-smt-pack.md`). Before these codes were on the engine-fatal
list, the same record put the pipeline in `Recovering` and it read the record again without end
(see [pipeline-recovering.md](pipeline-recovering.md)).

## Symptom

- The pipeline status is `degraded`; the status error and the log carry the code and the message, for example
  `transform valueToKey: ...`.
- It happens with the default dead-letter queue (window 1, threshold 0), which accepts no nack.
- With a dead-letter queue that accepts nacks (window and threshold above zero, not exceeded) the record is in the
  DLQ and acked at the source instead, and the pipeline keeps running. `errors.tolerance=all` is not translated by
  migrate, so that is not the migrated default.

## Diagnosis

1. Read the message: it names the transform alias (`transforms.<alias>` in the Kafka Connect config) for
   `smt.record_rejected`, and the processor and field for the other codes.
2. Find the record. The source position is in the log line of the failed nack; the record was not acked, and no
   record was acked ahead of it that had not been written (on arch v2 the other records of the same source batch can
   have been written already: they are replayed, not lost).
3. Decide whether the record or the chain is wrong. Kafka Connect would have stopped on the same record: run it
   through Kafka Connect with the same chain, or read the transform's documentation for the case (a delete or a
   tombstone through `ValueToKey` is the usual one).

## Remediation

1. If the record is legitimate and Kafka Connect only coped because the connector sent no such record, route it
   explicitly: add a `condition` to the failing processor or a `filter` ahead of it, then restart the pipeline.
2. If the chain is wrong for this data, change the pipeline file (for example drop the transform) and restart. The
   position did not move past the record, so it is delivered after the fix.
3. To skip bad records instead of stopping, configure a dead-letter queue that accepts nacks. Only do this when losing
   the record from the main flow is acceptable: it is written to the DLQ, not dropped.
4. Restart the pipeline. With the record unchanged and the chain unchanged it degrades again at the same record, by
   design.

## Notes

- The `error` processor accepts a `code` setting; the only value is `smt.record_rejected`. A pipeline written by hand
  can use it to stop the same way.
- The list of codes that degrade a pipeline instead of recovering is closed and lives in
  `pkg/lifecycle/enginefatal`. Each code there carries its written argument that it recurs with no external system
  changing. A schema registry that cannot answer is not one of these codes: it keeps recovering.
