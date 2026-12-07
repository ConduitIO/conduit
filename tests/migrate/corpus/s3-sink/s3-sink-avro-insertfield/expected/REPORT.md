# Kafka Connect migration report

1 connectors, 16 keys: 6 translated, 2 approximated, 8 unsupported, 13 blocking.

## sink-s3-voluble

- Class: `io.confluent.connect.s3.S3SinkConnector`
- Role: sink
- Pipeline: `pipelines/sink-s3-voluble.yaml`, written stopped

6 of 16 keys translated with no remark.

| | Key | Location | Code | Reason | Fix |
| --- | --- | --- | --- | --- | --- |
| blocking | `key.converter` | sink-s3-voluble.json#/key.converter | `kc.key_unsupported` | This converter is not translated by this version of migrate; the wire format of keys would differ. | Keep this connector on Kafka Connect until migrate translates the converter. |
| approximated | `flush.size` | sink-s3-voluble.json#/flush.size | `kc.key_approximated` | Kafka Connect rotates a file after flush.size records; Conduit writes one object per batch, so sdk.batch.size bounds the records per object instead. | - |
| blocking | `format.class` | sink-s3-voluble.json#/format.class | `kc.key_unsupported` | Conduit has no Avro object format; AvroFormat stores an Avro container file. | Use JsonFormat or ParquetFormat, or keep this connector on Kafka Connect. |
| blocking | `schema.generator.class` | sink-s3-voluble.json#/schema.generator.class | `kc.key_unsupported` | The Hive schema generator names the object schema; Conduit has no schema generator. | Keep this connector on Kafka Connect if a Hive metastore reads the schema, or accept the difference with --accept-gaps. |
| blocking | `schema.compatibility` | sink-s3-voluble.json#/schema.compatibility | `kc.key_unsupported` | Conduit has no schema compatibility mode. | Keep this connector on Kafka Connect if a schema registry or Hive metastore enforces compatibility. |
| blocking | `partitioner.class` | sink-s3-voluble.json#/partitioner.class | `kc.key_approximated` | Kafka Connect writes objects under topics/&lt;topic>/partition=&lt;n>/; Conduit writes them under &lt;prefix>/&lt;UnixNano>.&lt;ext>, so the object layout differs. | Keep this connector on Kafka Connect if consumers read the partitioned object keys, or accept the difference with --accept-gaps. |
| blocking | `transforms` | sink-s3-voluble.json#/transforms | `kc.smt_unsupported` | The transform chain is not translated, so no processor of it is written: transform AddMetadata: A schema-carrying converter needs a type-preserving schema for the reshaped data; Conduit would register one with widened types, so this is refused until v0.23. | Make every transform of the chain translatable (see the entries of each), or keep this connector on Kafka Connect. With --accept-gaps the pipeline runs without any of the chain's transforms. |
| blocking | `transforms.AddMetadata.type` | sink-s3-voluble.json#/transforms.AddMetadata.type | `kc.smt_unsupported` | A schema-carrying converter needs a type-preserving schema for the reshaped data; Conduit would register one with widened types, so this is refused until v0.23. | Keep this connector on Kafka Connect until v0.23. |
| blocking | `transforms.AddMetadata.offset.field` | sink-s3-voluble.json#/transforms.AddMetadata.offset.field | `kc.smt_unsupported` | Part of the transform AddMetadata (org.apache.kafka.connect.transforms.InsertField$Value), which is not translated. A schema-carrying converter needs a type-preserving schema for the reshaped data; Conduit would register one with widened types, so this is refused until v0.23. | Keep this connector on Kafka Connect until v0.23. |
| blocking | `transforms.AddMetadata.partition.field` | sink-s3-voluble.json#/transforms.AddMetadata.partition.field | `kc.smt_unsupported` | Part of the transform AddMetadata (org.apache.kafka.connect.transforms.InsertField$Value), which is not translated. A schema-carrying converter needs a type-preserving schema for the reshaped data; Conduit would register one with widened types, so this is refused until v0.23. | Keep this connector on Kafka Connect until v0.23. |

## Before you deploy

| | Connector | Code | Difference | Fix |
| --- | --- | --- | --- | --- |
| blocking | sink-s3-voluble | `kc.output_shape_differs` | Conduit writes one object per batch as &lt;prefix>/&lt;UnixNano>.&lt;ext>; the Kafka Connect S3 sink names and lays out objects by its partitioner, and its JsonFormat writes the bare record value where Conduit's json format writes one OpenCDC-shaped object per line. Consumers of the exact object keys or line shape break. | Keep this connector on Kafka Connect if consumers read the object keys or the bare-value JSON lines, or accept the difference with --accept-gaps. |
| note | sink-s3-voluble | `kc.delivery_semantics_differ` | Object names are not deterministic, so a batch that is retried after a failure or a restart is written again as a new object. A reader can see a record twice, never zero times; Kafka Connect's deterministic naming gives exactly-once object keys. | None needed; consumers should tolerate duplicate objects. |
| note | sink-s3-voluble | `kc.default_differs` | Kafka Connect reads a sink's topics in the consumer group connect-&lt;name>, and the Kafka source defaults to a new random group. groupID is set to connect-sink-s3-voluble, so the pipeline resumes from the offsets the Kafka Connect sink committed to that group. | - |
| note | sink-s3-voluble | `kc.default_differs` | Kafka Connect's consumer defaults auto.offset.reset to earliest, and the Kafka source defaults to the end of each partition. readFromBeginning is set to true: a partition the group has no committed offset for is read from its first record, as Kafka Connect does, and a partition with a committed offset resumes from it. | - |
| note | sink-s3-voluble | `kc.consumer_group_shared` | The pipeline's Kafka source reads in the consumer group connect-sink-s3-voluble, the group the Kafka Connect sink commits its offsets to, and resumes from them. While the Kafka Connect connector is still running, both consumers are in the group and Kafka splits the partitions between them, so neither sees every record. Records the sink processed after its last committed offset are read again, so they can reach the destination twice. | Stop the Kafka Connect connector (PUT /connectors/&lt;name>/stop, or delete it; pausing keeps its group membership) and wait until kafka-consumer-groups --describe --group connect-sink-s3-voluble lists no members, then start the pipeline. |
| blocking | sink-s3-voluble | `kc.setting_required` | The builtin:kafka source requires servers, and no key of the Kafka Connect config sets it; the pipeline references ${KC_SINK_S3_VOLUBLE_SOURCE_SERVERS} instead. | Set KC_SINK_S3_VOLUBLE_SOURCE_SERVERS in the environment (see secrets.env.template), or pass the worker file with --worker if it holds bootstrap.servers. |
| blocking | sink-s3-voluble | `kc.setting_required` | The builtin:s3 destination requires format, and no key of the Kafka Connect config sets it; the pipeline references ${KC_SINK_S3_VOLUBLE_DESTINATION_FORMAT} instead. | Set KC_SINK_S3_VOLUBLE_DESTINATION_FORMAT in the environment (see secrets.env.template). |
| blocking | sink-s3-voluble | `kc.converter_unknown` | Neither the connector nor a worker file sets value.converter, so the format Kafka Connect used is unknown. | Pass the worker properties with --worker, or set value.converter on the connector, then re-run. |
| note | sink-s3-voluble | `kc.default_differs` | Kafka Connect does not retry a failed operation by default (errors.retry.timeout=0). Conduit restarts a failed pipeline through pipeline recovery, so a transient failure that stopped the connector may not stop the pipeline. | - |
| note | sink-s3-voluble | `kc.default_differs` | Kafka Connect's default header converter types header values; Conduit carries headers as metadata strings. | - |
