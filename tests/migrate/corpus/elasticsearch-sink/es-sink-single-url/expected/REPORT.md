# Kafka Connect migration report

1 connectors, 12 keys: 7 translated, 2 approximated, 3 unsupported, 5 blocking.

## es-single-url

- Class: `io.confluent.connect.elasticsearch.ElasticsearchSinkConnector`
- Role: sink
- Pipeline: `pipelines/es-single-url.yaml`, written stopped

7 of 12 keys translated with no remark.

| | Key | Location | Code | Reason | Fix |
| --- | --- | --- | --- | --- | --- |
| blocking | `key.converter` | connector.json#/config/key.converter | `kc.key_unsupported` | This converter is not translated by this version of migrate; the wire format of keys would differ. | Keep this connector on Kafka Connect until migrate translates the converter. |
| blocking | `value.converter` | connector.json#/config/value.converter | `kc.key_unsupported` | This converter is not translated by this version of migrate; the wire format of values would differ. | Keep this connector on Kafka Connect until migrate translates the converter. |
| unsupported | `value.converter.schemas.enable` | connector.json#/config/value.converter.schemas.enable | `kc.key_unsupported` | A converter setting; the converter itself is reported on value.converter. | None beyond the value.converter entry. |
| approximated | `batch.size` | connector.json#/config/batch.size | `kc.key_approximated` | Kafka Connect sends a bulk request of batch.size records (default 2000); the destination's sdk.batch.size bounds the records of one _bulk request instead. bulkSize is not used: it is a deprecated alias that the connector applies only when set (connector#155). | - |
| approximated | `linger.ms` | connector.json#/config/linger.ms | `kc.key_approximated` | Kafka Connect waits up to linger.ms for a pending bulk batch to fill (default 1); the destination's sdk.batch.delay is the longest a partial batch waits before it is written. | - |

## Before you deploy

| | Connector | Code | Difference | Fix |
| --- | --- | --- | --- | --- |
| note | es-single-url | `kc.delivery_semantics_differ` | The elasticsearch destination does not retry a failed bulk request (its retries setting is never read, connector#155), so a transient Elasticsearch error stops the pipeline until it is restarted, where Kafka Connect retries max.retries times first. A bulk item Elasticsearch rejects stops the pipeline too: the destination nacks that record and every record after it in the batch, including ones Elasticsearch stored, and the default dead letter queue has threshold 0. Nothing is acked before Elasticsearch has answered, so no record is dropped. | None needed; restart the pipeline after a transient failure, and see pipelines.error-recovery.max-same-record-retries for a bound on replays. |
| blocking | es-single-url | `kc.setting_required` | The elasticsearch destination requires version (5, 6, 7 or 8), and no Kafka Connect key says it: the Confluent connector asks the cluster. migrate never connects to the cluster, so the pipeline references ${KC_ES_SINGLE_URL_ES_VERSION}. | Set KC_ES_SINGLE_URL_ES_VERSION to the major version of the Elasticsearch cluster (see secrets.env.template). |
| note | es-single-url | `kc.default_differs` | Kafka Connect reads a sink's topics in the consumer group connect-&lt;name>, and the Kafka source defaults to a new random group. groupID is set to connect-es-single-url, so the pipeline resumes from the offsets the Kafka Connect sink committed to that group. | - |
| note | es-single-url | `kc.default_differs` | Kafka Connect's consumer defaults auto.offset.reset to earliest, and the Kafka source defaults to the end of each partition. readFromBeginning is set to true: a partition the group has no committed offset for is read from its first record, as Kafka Connect does, and a partition with a committed offset resumes from it. | - |
| note | es-single-url | `kc.consumer_group_shared` | The pipeline's Kafka source reads in the consumer group connect-es-single-url, the group the Kafka Connect sink commits its offsets to, and resumes from them. While the Kafka Connect connector is still running, both consumers are in the group and Kafka splits the partitions between them, so neither sees every record. Records the sink processed after its last committed offset are read again, so they can reach the destination twice. | Stop the Kafka Connect connector (PUT /connectors/&lt;name>/stop, or delete it; pausing keeps its group membership) and wait until kafka-consumer-groups --describe --group connect-es-single-url lists no members, then start the pipeline. |
| blocking | es-single-url | `kc.setting_required` | The builtin:kafka source requires servers, and no key of the Kafka Connect config sets it; the pipeline references ${KC_ES_SINGLE_URL_SOURCE_SERVERS} instead. | Set KC_ES_SINGLE_URL_SOURCE_SERVERS in the environment (see secrets.env.template), or pass the worker file with --worker if it holds bootstrap.servers. |
| blocking | es-single-url | `kc.default_differs` | behavior.on.null.values is absent, so Kafka Connect fails the task at a tombstone (a record with a key and a null value). The destination writes a tombstone as an upsert with an empty payload under its key and continues; it never deletes. | Set behavior.on.null.values and read the entry it produces, or accept that tombstones are written as empty-payload upserts with --accept-gaps. |
| note | es-single-url | `kc.default_differs` | Kafka Connect does not retry a failed operation by default (errors.retry.timeout=0). Conduit restarts a failed pipeline through pipeline recovery, so a transient failure that stopped the connector may not stop the pipeline. | - |
| note | es-single-url | `kc.default_differs` | Kafka Connect's default header converter types header values; Conduit carries headers as metadata strings. | - |
