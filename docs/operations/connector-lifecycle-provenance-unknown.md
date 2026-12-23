# Source refuses to start: `connector.lifecycle_provenance_unknown`

Issue: [#3816](https://github.com/ConduitIO/conduit/issues/3816). Design:
[`20261221-lifecycle-provenance.md`](../design-documents/20261221-lifecycle-provenance.md).

## Symptom

A pipeline stops in `degraded` with the error code `connector.lifecycle_provenance_unknown` (gRPC
`FailedPrecondition`). `conduit pipelines describe <id> --json` shows it at the start of `state.error`. The message
names the source connector, its plugin and pipeline, and when the connector was created. The error's `configPath`
is `connectors.lifecycle.confirm-first-start`.

## Diagnosis

A source plugin gets the "created" lifecycle event on its first start, and connectors start differently on it: a
Kinesis source with `startFromLatest: true` starts at the tip of the stream, a Vitess source without a snapshot starts
from the present. On any later start, "created" makes them skip records.

From this version on, Conduit records every source start before the plugin opens (except a config change the plugin
answers with `Unimplemented`), and marks every connector it
creates as not started yet. This source was not created by this version (it was created by an older one, before the
upgrade or during a downgrade), and it has no stored position and no recorded start. Either it never started, or an
older Conduit started it without recording it (an older version without lifecycle events, or a plugin that answered
the lifecycle call with `Unimplemented`) and no record was acknowledged. Conduit cannot tell the two apart, so it
refuses to send "created".

The same refusal applies after a downgrade and an upgrade back to sources the older version created. Sources this
version created and never started cannot start on v0.21 to v0.23 (they fail there with `config.env_ref_malformed`),
so they are still pending after the upgrade back and get "created" at their first start here. Deleting one there needs
force, `DELETE /v1/connectors/{id}?force=true`; a plain delete is refused with `connector.delete_hook_unresolvable`.
Roll back only to v0.21 or later; see the v0.24.0 release notes.

Sources with a stored position are not affected, and neither are sources with no settings, destinations, or sources
created by this version.

## Remediation

Decide whether the source has ever run. Check the pipeline's history (logs, metrics, who created it and when), and
the source system (for Kinesis: consumer activity on the stream; for Postgres: whether its replication slot exists
and has advanced).

1. **It may have run, or you do not know: recreate it.** Delete the connector and create it again with the same
   settings (through the API or CLI, or by changing its ID in the pipeline file). Its first start is then a genuine
   first start and it gets "created". Choose its settings for that first start deliberately: with Kinesis
   `startFromLatest: true` it starts at the tip and does not read what was written before; with
   `startFromLatest: false` it reads from the oldest record still in the stream. The delete does not send the
   plugin "deleted" (Conduit has no recorded start to send it for), so clean up what an earlier run may have left
   on the other side yourself, for example a Postgres replication slot that still retains WAL.
2. **It has never started: confirm it.** Add its ID to `connectors.lifecycle.confirm-first-start` and restart
   Conduit:

   ```yaml
   # conduit.yaml
   connectors:
     lifecycle:
       confirm-first-start:
         - my-pipeline:my-source
   ```

   or `--connectors.lifecycle.confirm-first-start=my-pipeline:my-source` (repeatable), or
   `CONDUIT_CONNECTORS_LIFECYCLE_CONFIRM_FIRST_START=my-pipeline:my-source,other:source` (comma-separated; spaces do
   not separate entries). `conduit config --json` shows the effective value. The boot
   logs a warning for the entry, the start logs another, and the source gets "created". The start is recorded, so
   remove the entry once the pipeline runs; the boot warns about entries that no longer do anything.

   Confirming a source that did run sends "created" to it, which is the record loss this refusal exists to prevent.
   When in doubt, recreate.

There is no setting that turns the check off for every connector.

## Related

- [`connector-lifecycle-state-unknown.md`](connector-lifecycle-state-unknown.md): the refusal for stored state that
  is not a source position.
- [`connector-state-write-failures.md`](connector-state-write-failures.md): a start whose record could not be
  written.
