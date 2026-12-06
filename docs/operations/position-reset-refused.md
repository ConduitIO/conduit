# Runbook: `provisioning.position_reset_refused` and `provisioning.server_too_old`

## Symptom

`conduit pipelines deploy --apply`, `conduit pipelines apply` or the MCP `apply` tool fails with:

- `provisioning.position_reset_refused`: the plan deletes the stored position of a source
  connector. The plan (`conduit pipelines deploy <file>`, or `--json`) lists each such change as
  `provisioning.connector.delete_drops_position` with `dropsPosition: true`, and the summary's
  `dropsPosition` array names the connector ids.
- `provisioning.server_too_old`: the CLI is newer than the Conduit server it talks to.

## Diagnosis

A source connector's position is stored under its id. A plan deletes it when a source connector is
removed, renamed (the old id is deleted, a new id created) or recreated because its type changed.
The replacement starts with no position: it re-reads the source (duplicates) or, for a source that
starts at the end without one (for example Kafka without `readFromBeginning`), skips records.

A pipeline deployed by a v0.22.1 or older CLI (or a v0.23 nightly built before the fix) stores
connector ids with the pipeline prefix twice (`<pipeline>:<pipeline>:<id>`). The planner treats
that exact shape as the same connector as the file's `<id>` (same type and plugin) and keeps the
stored id, so an unchanged file plans no changes and keeps its position. Only a plan that really
removes, renames or retypes a source is refused.

`server_too_old`: the server's plan does not carry `position_accounting` (it predates this
check), so it cannot report position drops and does not enforce the refusal. The CLI will not plan
against it.

## Remediation

- Unintended drop: undo the rename or type change in the file. An unchanged connector id keeps its
  position.
- Intended drop (the source should start over, or you accept the duplicates or the gap): re-run
  with `--allow-position-reset`. The flag deletes the stored position: the new connector re-reads
  from the start (duplicates) or, for a source that starts at the end (Kafka without
  `readFromBeginning`), skips every record produced since. Never use it just to get past the
  refusal. The flag applies to the plan you reviewed; the plan hash binds it.
  The MCP tool cannot set it: run the CLI.
- Pipelines deployed by an older CLI: no migration is needed; deploy the unchanged file. If the
  refused plan still lists such a pipeline, the file differs from what was deployed: restore it,
  apply, and make the change in a separate apply. A pipeline that is stopped with
  `provisioning.pipeline_origin_unknown` is resumed with `conduit pipelines apply <file> --yes`
  (see [pipeline-origin-unknown](pipeline-origin-unknown.md)).
- `server_too_old`: upgrade the server to the CLI's version, or use the CLI that matches the server.

## Restart with a changed `pipelines.path` file

The same refusal applies when Conduit starts. If a pipeline file removed a source connector, or
renamed one (a delete of the old id and a create of the new one), applying it would delete the old
connector's stored position, and the new connector would start with none (with Kafka, at the end of
the topic: every record produced while Conduit was down is skipped). Conduit refuses instead:

- the stored pipeline and its connectors are left as they were (nothing is applied);
- the pipeline is **not started**: it is marked stopped with `provisioning.position_reset_refused`
  (see `conduit pipelines describe <id>` and the startup log);
- when the new connector has the same type, plugin and settings as the removed one, the error says
  it looks like a rename and which id to keep.

To fix it, keep the connector id unchanged in the file and restart. If the reset is intended, name
the pipeline in the operator-level server flag for that one start, then remove it:

```shell
conduit run --pipelines.allow-position-reset=orders
```

- `--pipelines.allow-position-reset=<id1,id2>` takes pipeline ids (comma-separated or repeated).
  The same setting is the config-file key `pipelines.allow-position-reset` (a list) and the
  environment variable `CONDUIT_PIPELINES_ALLOW_POSITION_RESET` (comma-separated).
- It applies only to startup provisioning of the pipelines in `pipelines.path`, and only to the ids
  listed. A start that lists `orders` does not unlock `billing`. Conduit logs a warning naming the
  connectors whose positions it deletes, and a warning for a listed id that is not in the directory
  (a typo).
- It is an opt-in for one start, not a setting to leave on: while the id stays in the flag, every
  later rename or removal of a source in that pipeline's file resets its position without a
  refusal. Remove the id after the start that needed it.
- It changes no file format: the pipeline config version is unchanged, and the flag works the same
  on every release that has it, including patch releases.
- `conduit pipelines deploy`, `apply` and the API never read it. Their opt-in is the
  `--allow-position-reset` CLI flag, which applies to the one plan you reviewed (the plan hash
  binds it). The two do not interact: the server flag covers restarts, the CLI flag covers
  applies.

There is no way to carry a position over to a new connector id.
