# Runbook: `provisioning.pipeline_origin_unknown`

## Symptom

After a restart a pipeline is stopped, with the error `provisioning.pipeline_origin_unknown` in
`conduit pipelines describe <id>` and in the startup log (level error, with the `pipeline_id`).

## Diagnosis

Conduit reconciles the pipelines directory on every start. A pipeline that is not in the directory
is one of three things, and Conduit acts on what the store can prove:

- **Created from a file there, file since removed** (record `provisioning:file-origin:<id>`):
  the pipeline is deleted, with its connectors and stored positions.
- **Created by `conduit pipelines deploy` / `apply` / the MCP deploy tool** (record
  `provisioning:deploy-origin:<id>`): kept, and resumed normally. Nothing is logged at warning level.
- **No proof either way** (a pipeline created by a version older than v0.23, which recorded
  neither; a crash between the import and the record; an unreadable record): kept with its
  connectors and positions, and **not started**. Deleting it could drop the positions of a deployed
  pipeline; resuming it could keep data flowing that someone removed the file to stop.

This error is the third case. The pipeline is stopped and nothing is lost. It stays stopped across
restarts until you resolve it.

## Remediation

- **Resume it** (it was deployed, or you want it back): run `conduit pipelines apply <file> --yes`
  with its config. Even an empty plan records the pipeline as deployed. Then
  `conduit pipelines start <id>`; it continues from its stored position.
  Or put its file back in the pipelines directory and restart.
- **Delete it** (its file was removed on purpose): put a file declaring the pipeline back in the
  pipelines directory and restart once, which records the origin. Remove the file and restart
  again: the pipeline is deleted on that restart, with its connectors and positions. There is no
  other delete for a config-managed pipeline (`orchestrator.immutable_provisioned_by_config`).
- Pipelines deployed on v0.17 to v0.22 and still in the store when you upgrade come up in this
  state once, because they have no record. Apply them as above.
