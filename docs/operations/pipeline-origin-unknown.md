# Runbook: `provisioning.pipeline_origin_unknown`

## Symptom

At startup Conduit logs a warning with `code=provisioning.pipeline_origin_unknown` and a
`pipeline_id`, saying it is keeping a pipeline that is not in the pipelines directory.

## Diagnosis

Conduit reconciles the pipelines directory on every start: a pipeline it created from a file
there is deleted when the file is removed. It deletes only on proof of that origin, recorded
under the store key `provisioning:file-origin:<pipeline id>`. A pipeline without that proof is
kept, because it may have been created by `conduit pipelines deploy` / `apply` (which has no
file in the directory) or by a version older than v0.23 that did not record the origin.
Deleting it would drop its connectors and its stored source positions.

The warning repeats at every start for as long as the pipeline stays.

## Remediation

- The pipeline was created by `deploy`: nothing to do, this is the intended behavior. Keep
  changing it with `conduit pipelines deploy`.
- You want it gone: the API refuses to delete config-managed pipelines
  (`orchestrator.immutable_provisioned_by_config`), and there is no `deploy` verb that deletes a
  whole pipeline yet. Put a file declaring the pipeline into the pipelines directory and restart
  Conduit once, which records the origin. Then remove the file and restart again: the pipeline
  is deleted on that restart, with its connectors and positions.
