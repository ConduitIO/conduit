# Kafka Connect migration report

1 connectors, 15 keys: 8 translated, 2 approximated, 5 unsupported, 9 blocking.

## orders-sink

- Class: `io.confluent.connect.s3.S3SinkConnector`
- Role: sink
- Pipeline: `pipelines/orders-sink.yaml`, written stopped

8 of 15 keys translated with no remark.

| | Key | Location | Code | Reason | Fix |
| --- | --- | --- | --- | --- | --- |
| approximated | `flush.size` | connector.json#/config/flush.size | `kc.key_approximated` | Kafka Connect rotates a file after flush.size records; Conduit writes one object per batch, so sdk.batch.size bounds the records per object instead. | - |
| blocking | `format.class` | connector.json#/config/format.class | `kc.key_approximated` | Conduit's json format writes one OpenCDC-shaped object per line (Operation, Position, Payload, Key, Metadata); Kafka Connect's JsonFormat writes the bare record value. | Keep this connector on Kafka Connect if consumers read the bare-value JSON lines, or accept the difference with --accept-gaps. |
| blocking | `transforms` | connector.json#/config/transforms | `kc.smt_unsupported` | The transform chain is not translated, so no processor of it is written: transform dropTombstones: Its predicate "isTombstone" is not translated. The Kafka source writes a null Kafka value and an empty one alike, so a tombstone cannot be told from an empty record. | Make every transform of the chain translatable (see the entries of each), or keep this connector on Kafka Connect. With --accept-gaps the pipeline runs without any of the chain's transforms. |
| blocking | `transforms.dropTombstones.type` | connector.json#/config/transforms.dropTombstones.type | `kc.smt_unsupported` | Part of the transform dropTombstones (org.apache.kafka.connect.transforms.Filter), which is not translated. Its predicate "isTombstone" is not translated. The Kafka source writes a null Kafka value and an empty one alike, so a tombstone cannot be told from an empty record. | Keep this connector on Kafka Connect, or replace the transform by hand with processors and remove it from the Kafka Connect config. |
| blocking | `transforms.dropTombstones.predicate` | connector.json#/config/transforms.dropTombstones.predicate | `kc.smt_unsupported` | Its predicate "isTombstone" is not translated. The Kafka source writes a null Kafka value and an empty one alike, so a tombstone cannot be told from an empty record. | Keep this connector on Kafka Connect, or replace the transform by hand with processors and remove it from the Kafka Connect config. |
| blocking | `predicates` | connector.json#/config/predicates | `kc.smt_unsupported` | The predicates are used by transforms of a chain that is not translated; the transforms entry says why. | Make every transform of the chain translatable (see the entries of each), or keep this connector on Kafka Connect. With --accept-gaps the pipeline runs without any of the chain's transforms. |
| blocking | `predicates.isTombstone.type` | connector.json#/config/predicates.isTombstone.type | `kc.target_capability_missing` | The Kafka source writes a null Kafka value and an empty one alike, so a tombstone cannot be told from an empty record. | Keep this connector on Kafka Connect, or replace the transform by hand with processors and remove it from the Kafka Connect config. |

## Before you deploy

| | Connector | Code | Difference | Fix |
| --- | --- | --- | --- | --- |
| blocking | orders-sink | `kc.output_shape_differs` | Conduit writes one object per batch as &lt;prefix>/&lt;UnixNano>.&lt;ext>; the Kafka Connect S3 sink names and lays out objects by its partitioner, and its JsonFormat writes the bare record value where Conduit's json format writes one OpenCDC-shaped object per line. Consumers of the exact object keys or line shape break. | Keep this connector on Kafka Connect if consumers read the object keys or the bare-value JSON lines, or accept the difference with --accept-gaps. |
| note | orders-sink | `kc.delivery_semantics_differ` | Object names are not deterministic, so a batch that is retried after a failure or a restart is written again as a new object. A reader can see a record twice, never zero times; Kafka Connect's deterministic naming gives exactly-once object keys. | None needed; consumers should tolerate duplicate objects. |
| note | orders-sink | `kc.default_differs` | Kafka Connect reads a sink's topics in the consumer group connect-&lt;name>, and the Kafka source defaults to a new random group. groupID is set to connect-orders-sink, so the pipeline resumes from the offsets the Kafka Connect sink committed to that group. | - |
| note | orders-sink | `kc.default_differs` | Kafka Connect's consumer defaults auto.offset.reset to earliest, and the Kafka source defaults to the end of each partition. readFromBeginning is set to true: a partition the group has no committed offset for is read from its first record, as Kafka Connect does, and a partition with a committed offset resumes from it. | - |
| note | orders-sink | `kc.consumer_group_shared` | The pipeline's Kafka source reads in the consumer group connect-orders-sink, the group the Kafka Connect sink commits its offsets to, and resumes from them. While the Kafka Connect connector is still running, both consumers are in the group and Kafka splits the partitions between them, so neither sees every record. Records the sink processed after its last committed offset are read again, so they can reach the destination twice. | Stop the Kafka Connect connector (PUT /connectors/&lt;name>/stop, or delete it; pausing keeps its group membership) and wait until kafka-consumer-groups --describe --group connect-orders-sink lists no members, then start the pipeline. |
| blocking | orders-sink | `kc.setting_required` | The builtin:kafka source requires servers, and no key of the Kafka Connect config sets it; the pipeline references ${KC_ORDERS_SINK_SOURCE_SERVERS} instead. | Set KC_ORDERS_SINK_SOURCE_SERVERS in the environment (see secrets.env.template), or pass the worker file with --worker if it holds bootstrap.servers. |
| blocking | orders-sink | `kc.setting_required` | The builtin:s3 destination requires format, and no key of the Kafka Connect config sets it; the pipeline references ${KC_ORDERS_SINK_DESTINATION_FORMAT} instead. | Set KC_ORDERS_SINK_DESTINATION_FORMAT in the environment (see secrets.env.template). |
| note | orders-sink | `kc.default_differs` | Kafka Connect does not retry a failed operation by default (errors.retry.timeout=0). Conduit restarts a failed pipeline through pipeline recovery, so a transient failure that stopped the connector may not stop the pipeline. | - |
| note | orders-sink | `kc.default_differs` | Kafka Connect's default header converter types header values; Conduit carries headers as metadata strings. | - |
