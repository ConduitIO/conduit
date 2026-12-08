# Does Kafka Connect need a broker?

The operator-shape comparison claims Kafka Connect cannot run a Postgres-to-S3
or Postgres-to-Postgres CDC job without a Kafka cluster, while Conduit can.
CLAUDE.md requires a premise about an external system to be verified against a
real server and cited, not taken from documentation, so this is the probe.

Standalone mode is the strongest counter-argument: it keeps offsets in a local
file and creates none of the three internal config/offset/status topics. The
worker still refuses to start without a cluster.

```console
$ cd benchi/v021-cdc-parity
$ docker build -q -t connect-debezium:3.2 -f tools/connect.Dockerfile tools/
$ docker run --rm --network none \
    -v "$PWD/scripts/testdata/connect-nobroker:/probe:ro" \
    --entrypoint /bin/bash connect-debezium:3.2 -c \
    '/kafka/bin/connect-standalone.sh /probe/worker-nobroker.properties \
     /probe/source-pg.properties'
```

Observed 2026-11-29 against `connect-debezium:3.2`
(`quay.io/debezium/connect:3.2`, `connect-runtime-4.0.0.jar`):

```console
ERROR org.apache.kafka.connect.cli.AbstractConnectCli - Stopping due to error
org.apache.kafka.common.KafkaException: Failed to create new KafkaAdminClient
    at org.apache.kafka.clients.admin.KafkaAdminClient.createInternal(KafkaAdminClient.java:569)
    at org.apache.kafka.connect.runtime.WorkerConfig.lookupKafkaClusterId(WorkerConfig.java:275)
    at org.apache.kafka.connect.cli.AbstractConnectCli.startConnect(AbstractConnectCli.java:124)
    at org.apache.kafka.connect.cli.ConnectStandalone.main(ConnectStandalone.java:182)
Caused by: org.apache.kafka.common.config.ConfigException:
    You must set either bootstrap.servers or bootstrap.controllers
```

`lookupKafkaClusterId` runs from `startConnect`, before any connector is
loaded, so the failure does not depend on which connectors the worker was
given. `--network none` is what makes the result unambiguous: there is no
cluster to find, and the worker does not reach the point of looking.

Not automated. It needs Docker and a built image, and the benchi CI jobs that
could run it are the ones that must not grow a dependency on a Debezium image
build; the claim it supports is in `../../results-operator-shape.md`, which
names this directory.
