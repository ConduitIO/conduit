# Debezium settings the cutover refuses (`migrate.kafka_connect.*` preflight)

`conduit migrate kafka-connect --import-offset --dry-run` reads a Debezium Postgres connector's config and reports the
settings under which a cutover from Debezium to Conduit, or going back to Debezium afterwards, can skip changes. The
checks need only the config: no Postgres, no Kafka Connect. `conduit kc lint --for-cutover` reads the same predicates
(`pkg/kcmigrate/preflight`), so for those three settings a config that lint passes is a config the preflight passes (`config_masked` has no lint rule). Design:
`docs/design-documents/20261012-migrate-debezium-postgres-offset-import.md`, section "Preflight before the stop".

A refusal is a blocking note with `rule: dbzpreflight` and a `migrate.kafka_connect.*` code. It names the setting's key
and never its value. **Nothing accepts a refusal**: `--accept-gaps` and `--accept-gap-code <code>` leave the run failed
(exit 2) and the note out of `acceptedGaps`, because the note is a data-loss condition of the cutover, not a gap in the
translation. Change the setting on Debezium, restart the connector so it is in effect, and run the command again.
`--json` carries the notes in `result.connectors[].notes[]` with `code`, `blocking`, `reason` and `fix`.

## Refusals

| Code | Setting | Symptom | Fix |
| --- | --- | --- | --- |
| `migrate.kafka_connect.slot_drop_on_stop` | `slot.drop.on.stop=true` | Stopping Debezium drops its slot, the only slot that would still hold the WAL if the cutover has to be undone. | Set `slot.drop.on.stop=false`, restart the connector, re-run. |
| `migrate.kafka_connect.lsn_flush_mode_unsupported` | `lsn.flush.mode` `manual` or `connector_and_driver` (or the 1.x `false`), `flush.lsn.source=false` | The driver flushes keepalive LSNs and moves Debezium's slot past its committed offset; a restarted Debezium resumes there and skips changes. | Set `lsn.flush.mode=connector`, remove `flush.lsn.source=false`, re-run. |
| `migrate.kafka_connect.slot_advance_on_start_unsupported` | `offset.mismatch.strategy` `trust_offset`, `trust_greater_lsn` or `trust_slot`; `slot.seek.to.known.offset.on.start=true` | Debezium advances its slot, or moves its offset forward to the slot, on every start. Going back to Debezium would skip the changes between its offset and the slot. | Set `offset.mismatch.strategy=no_validation` (or remove it) and `slot.seek.to.known.offset.on.start=false`, re-run. |
| `migrate.kafka_connect.config_masked` | a value that is `[hidden]` or only asterisks | The config holds a mask where a secret belongs, as one copied from a worker log or a masking tool does. The cutover saves Debezium's config so it can be restored, and a mask cannot restore the secret. | Take the config from `GET /connectors/<name>/config` or the worker's own file, or replace the value with a `${file:...}` or `${env:...}` reference, then re-run. |

An unset `offset.mismatch.strategy` is not refused: Debezium 3.4.0.Final defaults it to `no_validation`
(`PostgresConnectorConfig.OFFSET_SLOT_MISMATCH_STRATEGY`, and a connector on a 3.4.0 worker without the key logs "Using offset mismatch strategy 'no_validation'", observed in the #3562 review). The `lsn.flush.mode` reason is Debezium's own description of the driver mode; the slot moving past the offset was not reproduced.
The effective value of a key is its last occurrence, as Kafka Connect resolves it.

`kc lint` reports the first three as `kc.lint.postgres_slot_drop_on_stop`, `kc.lint.postgres_lsn_flush_mode` and
`kc.lint.postgres_slot_advance_on_start` (warning, error with `--for-cutover`). `config_masked` has no lint rule, so lint passing does not imply it: it
is about a mask in a config that was copied from a log or a masking tool.

## Warning: `migrate.kafka_connect.lossy_source_config`

Not a refusal, and it never fails the run. Debezium's own configuration drops or filters changes, so the no-loss
guarantee of the offset import covers what Debezium processed, not every change in the database. The note names the key:

| Key | Why |
| --- | --- |
| `errors.tolerance=all` | Kafka Connect skips records that fail conversion. |
| `skipped.operations` | Set to anything other than `none`, or not set at all: the default is `t`, so truncates are not emitted (Debezium 2.7.4 and 3.4.0). |
| `column.exclude.list` | Removes columns from every event. |
| a `Filter` transform | Drops records. |

Changes Debezium dropped this way are not in Kafka, and the import does not recover them. Correct the setting before the
cutover if the loss is not intended.

## What is not checked here

The publication, the resolved tables, `cdcMode` and an existing pipeline need the Conduit API and Postgres, and belong
to the cutover. The config is checked again at the cutover's `config_saved` step.
