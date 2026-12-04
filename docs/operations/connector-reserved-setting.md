# Connector refused: `connector.reserved_setting`

## Symptom

Creating or updating a connector (API, CLI or a pipeline file) fails with the error code
`connector.reserved_setting` (gRPC `InvalidArgument`), or a pipeline fails to start with it. The
message lists the settings and the config path names the first one, for example
`/settings/conduit.pipeline.maxSameRecordRetries`.

## Diagnosis

Connector settings whose key starts with `conduit.` belong to Conduit. Conduit sets them itself
when it configures a connector; pipeline configuration cannot. The one in use today is
`conduit.pipeline.maxSameRecordRetries`: the effective
`pipelines.error-recovery.max-same-record-retries`, passed to a destination that declares it. The
Kafka connector's `mirror` mode reads it and refuses to open while it is below 1, because under the
default error policy a produce error makes the pipeline re-read and re-produce the same batch
without end. If a pipeline file could set the key, the refusal could be made to pass while recovery
stayed unbounded.

A pipeline that hits the error at start was stored by a Conduit version that did not refuse the
namespace.

## Remediation

Remove the `conduit.`-prefixed key from the connector's settings:

- Connector created through the API or CLI: `PUT /v1/connectors/{id}` with the connector's settings
  minus the reserved key. The update is accepted even though the stored settings still contain the
  key, and the pipeline starts afterwards. Keeping the key in the update is refused.
- Connector provisioned from a pipeline file: delete the key from the file and restart Conduit.

 To bound recovery for a mirror
pipeline, set `pipelines.error-recovery.max-same-record-retries` to 1 or more (10 is a reasonable
start) in Conduit's own configuration (`conduit.yaml`, the flag
`--pipelines.error-recovery.max-same-record-retries`, or the matching environment variable).
Conduit passes it to the connector.
