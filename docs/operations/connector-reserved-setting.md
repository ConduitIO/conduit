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

## Migration note (upgrading to the release that introduces this)

Starting with this release, a connector whose settings contain any key that starts with `conduit.`
is refused at create and update, and a stored one makes the pipeline refuse to start. Before
upgrading, search your pipeline files and stored connector settings for keys starting with
`conduit.`; no built-in connector uses one. If you find one, remove it as above. You can also do it
after the upgrade: the pipeline then fails to start with `connector.reserved_setting`, and nothing
else breaks. Removal always works, whatever is stored: an update that drops the key is accepted, a
connector that still holds the key can be deleted (the delete hook runs without it), and the
settings sent to the plugin in lifecycle events never contain it. Keeping the key in an update is
still refused.
