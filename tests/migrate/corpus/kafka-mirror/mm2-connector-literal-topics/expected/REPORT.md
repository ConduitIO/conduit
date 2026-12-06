# Kafka Connect migration report

1 connectors, 12 keys: 10 translated, 0 approximated, 2 unsupported, 2 blocking.

## mm2-basicuserdata

- Class: `org.apache.kafka.connect.mirror.MirrorSourceConnector`
- Role: source
- Pipeline: `pipelines/mm2-basicuserdata.yaml`, written stopped

10 of 12 keys translated with no remark.

| | Key | Location | Code | Reason | Fix |
| --- | --- | --- | --- | --- | --- |
| unsupported | `replication.factor` | connector.json#/config/replication.factor | `kc.key_unsupported` | MirrorMaker creates remote topics with this replication factor; Conduit's Kafka destination creates topics with the broker's defaults. | Create the destination topics ahead of time with the replication factor you need. |
| unsupported | `offset-syncs.topic.replication.factor` | connector.json#/config/offset-syncs.topic.replication.factor | `kc.key_unsupported` | Offset syncs are not written. | None needed. |

## Before you deploy

| | Connector | Code | Difference | Fix |
| --- | --- | --- | --- | --- |
| note | mm2-basicuserdata | `kc.mirror_requirements` | The pipeline writes the Kafka mirror settings (emitMirrorMetadata on the source, mirror on the destination), so records keep their partition, headers and timestamp. Mirror mode has requirements that no Kafka Connect key can carry: (1) the destination topic must already exist with at least as many partitions as the source (it is never created); (2) Conduit's own configuration pipelines.error-recovery.max-same-record-retries must be 1 or more, or the destination refuses to open (KAFKA_MIRROR_RECOVERY_UNBOUNDED); (3) the destination topic's retention.ms must exceed the age of the records you copy, its message.timestamp.type must be CreateTime, and the connector must be allowed to describe its configuration, or records are refused (KAFKA_TIMESTAMP_OLDER_THAN_RETENTION, KAFKA_TIMESTAMP_TYPE_LOG_APPEND, KAFKA_TOPIC_CONFIG_UNREADABLE); (4) keep the default dead-letter queue (window-size 1, window-nack-threshold 0). The destination also does not sync topic configuration, ACLs or consumer offsets, as migrate already reports for MirrorMaker. Minimum Conduit version: (devel), the release this migration ran on, whose built-in Kafka connector is v0.20.0. Both plugin references are pinned to builtin:kafka@v0.20.0: a Conduit whose built-in Kafka connector is any other version refuses the file with a plugin-not-found error, because an older connector (v0.14 to v0.18.0) would run mirror mode without the protections. To run the file on a newer Conduit, run migrate again with that Conduit, or check that its built-in Kafka connector is v0.20.0 or newer and change the version after @. | Create the destination topic, set pipelines.error-recovery.max-same-record-retries (10 is a reasonable start) in Conduit's configuration, and check the destination topic's retention and timestamp type. See docs/operations/kafka-mirror.md in the `conduit-connector-kafka` repository. |
| blocking | mm2-basicuserdata | `kc.offsets_not_migrated` | MirrorMaker resumes every partition from the offsets Kafka Connect stored for it, and reads a partition with none from the beginning unless auto.offset.reset says otherwise. migrate does not carry the stored offsets over. The pipeline reads every partition from the beginning (readFromBeginning: true), so the records MirrorMaker already copied are copied again. | Stop the MirrorMaker connector before starting the pipeline, and accept the re-copied or skipped records with --accept-gaps, which records kc.offsets_not_migrated in acceptedGaps. |
| note | mm2-basicuserdata | `kc.default_differs` | refresh.topics.enabled is absent (true), so MirrorMaker discovers new topics; the pipeline reads a fixed topic list. | - |
| blocking | mm2-basicuserdata | `kc.default_differs` | sync.topic.configs.enabled is absent (true), so MirrorMaker syncs topic configs to the destination; the pipeline does not. | Create the destination topics ahead of time with the source topics' configs, or set sync.topic.configs.enabled=false if they already match. |
| note | mm2-basicuserdata | `kc.default_differs` | emit.offset-syncs.enabled is absent (true), so MirrorMaker writes offset syncs for checkpointing; the pipeline does not, and consumer offsets cannot be translated for this flow. | - |
| note | mm2-basicuserdata | `kc.default_differs` | heartbeats.replication.enabled is absent (true), so MirrorMaker replicates heartbeat topics; the pipeline reads only the listed topics. | - |
| note | mm2-basicuserdata | `kc.default_differs` | Kafka Connect does not retry a failed operation by default (errors.retry.timeout=0). Conduit restarts a failed pipeline through pipeline recovery, so a transient failure that stopped the connector may not stop the pipeline. | - |
