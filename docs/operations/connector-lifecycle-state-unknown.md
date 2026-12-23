# Source refuses to start: `connector.lifecycle_state_unknown`

Issue: [#3813](https://github.com/ConduitIO/conduit/issues/3813). Design:
[`20261221-durable-last-active-config.md`](../design-documents/20261221-durable-last-active-config.md).

## Symptom

Starting a pipeline fails with the error code `connector.lifecycle_state_unknown` (gRPC
`FailedPrecondition`). The message names the source connector, its plugin and pipeline, and the type of the stored
state.

## Diagnosis

Before a source's plugin opens, Conduit decides whether the connector is new, because a new connector's plugin gets
the "created" lifecycle event and some connectors start differently on it (a Kinesis source with `startFromLatest`
starts at the tip of the stream). A source that has never recorded a last active config is new unless its stored
state holds a position.

This source has no last active config, and its stored state is not a source position that Conduit can read, so
Conduit cannot tell whether the connector already ran. Delivering "created" to a connector that already ran can skip
records, so it refuses instead.

Conduit itself only ever stores a source position here. Other state means the record was written by something else:
a different Conduit build, a store restored from another installation, or a manual edit.

## Remediation

1. Do not delete the connector yet: its record is the only evidence of where it was.
2. Check that the Conduit version matches the one that wrote the store (a downgrade across a state format change
   shows up this way) and that the store was not restored from elsewhere.
3. If the record is from the right installation and you know where the connector should resume, recreate the
   connector and set its position through provisioning, or recreate it with no position and let it start the way its
   settings say (check them first, for example Kinesis `startFromLatest` or Kafka `readFromBeginning`).

There is no override flag: the decision needs a human.
