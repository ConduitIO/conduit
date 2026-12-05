# Kafka Connect migration report

1 connectors, 12 keys: 6 translated, 1 approximated, 5 unsupported, 7 blocking.

## es-ssl

- Class: `io.confluent.connect.elasticsearch.ElasticsearchSinkConnector`
- Role: sink
- Pipeline: `pipelines/es-ssl.yaml`, written stopped

6 of 12 keys translated with no remark.

| | Key | Location | Code | Reason | Fix |
| --- | --- | --- | --- | --- | --- |
| blocking | `key.converter` | connector.json#/config/key.converter | `kc.key_unsupported` | This converter is not translated by this version of migrate; the wire format of keys would differ. | Keep this connector on Kafka Connect until migrate translates the converter. |
| blocking | `value.converter` | connector.json#/config/value.converter | `kc.key_unsupported` | This converter is not translated by this version of migrate; the wire format of values would differ. | Keep this connector on Kafka Connect until migrate translates the converter. |
| unsupported | `value.converter.schemas.enable` | connector.json#/config/value.converter.schemas.enable | `kc.key_unsupported` | A converter setting; the converter itself is reported on value.converter. | None beyond the value.converter entry. |
| approximated | `elastic.security.protocol` | connector.json#/config/elastic.security.protocol | `kc.key_approximated` | Kafka Connect uses TLS whatever the URL scheme; the destination uses TLS only for an https host, so connection.url must be https (migrate refuses an http URL together with SSL). Trust and keystore settings are reported on their own keys. | - |
| blocking | `elastic.https.ssl.truststore.location` | connector.json#/config/elastic.https.ssl.truststore.location | `kc.key_unsupported` | A TLS trust, key store or protocol setting of the Confluent client. The destination takes a certificate fingerprint only (certificateFingerprint), which migrate cannot derive from a trust store. | Use an https URL with a certificate the system trusts, or set certificateFingerprint on the destination by hand, or keep this connector on Kafka Connect. |
| blocking | `elastic.https.ssl.truststore.password` | connector.json#/config/elastic.https.ssl.truststore.password | `kc.key_unsupported` | A TLS trust, key store or protocol setting of the Confluent client. The destination takes a certificate fingerprint only (certificateFingerprint), which migrate cannot derive from a trust store. | Use an https URL with a certificate the system trusts, or set certificateFingerprint on the destination by hand, or keep this connector on Kafka Connect. |

## Before you deploy

| | Connector | Code | Difference | Fix |
| --- | --- | --- | --- | --- |
| note | es-ssl | `kc.delivery_semantics_differ` | The elasticsearch destination does not retry a failed bulk request (its retries setting is never read, connector#155), so a transient Elasticsearch error stops the pipeline until it is restarted, where Kafka Connect retries max.retries times first. A bulk item Elasticsearch rejects stops the pipeline too: the destination nacks that record and every record after it in the batch, including ones Elasticsearch stored, and the default dead letter queue has threshold 0. Nothing is acked before Elasticsearch has answered, so no record is dropped. | None needed; restart the pipeline after a transient failure, and see pipelines.error-recovery.max-same-record-retries for a bound on replays. |
| blocking | es-ssl | `kc.setting_required` | The elasticsearch destination requires version (5, 6, 7 or 8), and no Kafka Connect key says it: the Confluent connector asks the cluster. migrate never connects to the cluster, so the pipeline references ${KC_ES_SSL_ES_VERSION}. | Set KC_ES_SSL_ES_VERSION to the major version of the Elasticsearch cluster (see secrets.env.template). |
| note | es-ssl | `kc.default_differs` | Kafka Connect reads a sink's topics in the consumer group connect-&lt;name>, and the Kafka source defaults to a new random group. groupID is set to connect-es-ssl, so the pipeline resumes from the offsets the Kafka Connect sink committed to that group. | - |
| note | es-ssl | `kc.default_differs` | Kafka Connect's consumer defaults auto.offset.reset to earliest, and the Kafka source defaults to the end of each partition. readFromBeginning is set to true: a partition the group has no committed offset for is read from its first record, as Kafka Connect does, and a partition with a committed offset resumes from it. | - |
| note | es-ssl | `kc.consumer_group_shared` | The pipeline's Kafka source reads in the consumer group connect-es-ssl, the group the Kafka Connect sink commits its offsets to, and resumes from them. While the Kafka Connect connector is still running, both consumers are in the group and Kafka splits the partitions between them, so neither sees every record. Records the sink processed after its last committed offset are read again, so they can reach the destination twice. | Stop the Kafka Connect connector (PUT /connectors/&lt;name>/stop, or delete it; pausing keeps its group membership) and wait until kafka-consumer-groups --describe --group connect-es-ssl lists no members, then start the pipeline. |
| blocking | es-ssl | `kc.setting_required` | The builtin:kafka source requires servers, and no key of the Kafka Connect config sets it; the pipeline references ${KC_ES_SSL_SOURCE_SERVERS} instead. | Set KC_ES_SSL_SOURCE_SERVERS in the environment (see secrets.env.template), or pass the worker file with --worker if it holds bootstrap.servers. |
| blocking | es-ssl | `kc.default_differs` | behavior.on.null.values is absent, so Kafka Connect fails the task at a tombstone (a record with a key and a null value). The destination writes a tombstone as an upsert with an empty payload under its key and continues; it never deletes. | Set behavior.on.null.values and read the entry it produces, or accept that tombstones are written as empty-payload upserts with --accept-gaps. |
| note | es-ssl | `kc.default_differs` | batch.size is absent, so Kafka Connect sends bulk requests of 2000 records. The destination batches by default at sdk.batch.size 1000 (one _bulk request per batch). | None needed; set batch.size to carry a value over. |
| note | es-ssl | `kc.default_differs` | linger.ms is absent, so Kafka Connect waits at most 1 ms for a pending batch to fill. The destination's sdk.batch.delay is 1s, so a record can wait up to a second under light load. | None needed; set linger.ms to carry a value over. |
| note | es-ssl | `kc.default_differs` | Kafka Connect does not retry a failed operation by default (errors.retry.timeout=0). Conduit restarts a failed pipeline through pipeline recovery, so a transient failure that stopped the connector may not stop the pipeline. | - |
| note | es-ssl | `kc.default_differs` | Kafka Connect's default header converter types header values; Conduit carries headers as metadata strings. | - |
