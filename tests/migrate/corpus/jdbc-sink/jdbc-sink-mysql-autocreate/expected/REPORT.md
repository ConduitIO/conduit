# Kafka Connect migration report

1 connectors, 7 keys: 5 translated, 1 approximated, 1 unsupported, 6 blocking.

## sink-jdbc-mysql-00

- Class: `io.confluent.connect.jdbc.JdbcSinkConnector`
- Role: sink
- Pipeline: `pipelines/sink-jdbc-mysql-00.yaml`, written stopped

5 of 7 keys translated with no remark.

| | Key | Location | Code | Reason | Fix |
| --- | --- | --- | --- | --- | --- |
| approximated | `tasks.max` | sink-jdbc-mysql-00.json#/tasks.max | `kc.key_approximated` | A Conduit pipeline reads its source with one reader; Kafka Connect ran several tasks. Parallel readers arrive with partition claims (v0.24). | For sinks, raise sdk.batch.size on the destination if throughput falls short. |
| blocking | `auto.create` | sink-jdbc-mysql-00.json#/auto.create | `kc.key_unsupported` | Conduit's destinations do not create or alter the table, and a column type Kafka Connect would have chosen is not the one a table created by hand has (invariant 6). | Create the table ahead of time, or keep this connector on Kafka Connect. |

## Before you deploy

| | Connector | Code | Difference | Fix |
| --- | --- | --- | --- | --- |
| note | sink-jdbc-mysql-00 | `kc.default_differs` | Kafka Connect reads a sink's topics in the consumer group connect-&lt;name>, and the Kafka source defaults to a new random group. groupID is set to connect-sink-jdbc-mysql-00, so the pipeline resumes from the offsets the Kafka Connect sink committed to that group. | - |
| note | sink-jdbc-mysql-00 | `kc.default_differs` | Kafka Connect's consumer defaults auto.offset.reset to earliest, and the Kafka source defaults to the end of each partition. readFromBeginning is set to true: a partition the group has no committed offset for is read from its first record, as Kafka Connect does, and a partition with a committed offset resumes from it. | - |
| note | sink-jdbc-mysql-00 | `kc.consumer_group_shared` | The pipeline's Kafka source reads in the consumer group connect-sink-jdbc-mysql-00, the group the Kafka Connect sink commits its offsets to, and resumes from them. While the Kafka Connect connector is still running, both consumers are in the group and Kafka splits the partitions between them, so neither sees every record. Records the sink processed after its last committed offset are read again, so they can reach the destination twice. | Stop the Kafka Connect connector (PUT /connectors/&lt;name>/stop, or delete it; pausing keeps its group membership) and wait until kafka-consumer-groups --describe --group connect-sink-jdbc-mysql-00 lists no members, then start the pipeline. |
| blocking | sink-jdbc-mysql-00 | `kc.default_differs` | delete.enabled is false or not set, so Kafka Connect deletes no row: a tombstone fails its task (Confluent JDBC sink docs, fetched 2026-12-03). Conduit's destinations apply a delete operation to the table, and migrate does not know which operations the topics' records turn into once an SMT or a later pipeline processor has run. With the Kafka source alone a tombstone is a create with an empty payload, which the postgres destination rejects, so the pipeline stops where Kafka Connect stopped (read from `conduit-connector-postgres v0.24.1`, not run; the mysql destination is not verified). The mysql destination refuses a delete on a table with no primary key (mysql.destination.delete_without_primary_key), which is a fail-closed outcome Kafka Connect does not have. | Check that no processor in the pipeline sets the operation to delete, then accept with --accept-gaps --accept-gap-code kc.default_differs. To keep deletes out of the destination regardless, add a filter processor that drops delete operations. |
| blocking | sink-jdbc-mysql-00 | `kc.default_differs` | pk.mode is none (set, or Kafka Connect's default when the key is absent), so Kafka Connect appends every record as a new row with a plain INSERT and never matches an existing row. Conduit's destinations write a record that carries a key as an upsert on that key, so a later record with the same key overwrites the row Kafka Connect would have kept next to it. Rows differ silently (invariant 6). | Set pk.mode=record_key and pk.fields (with insert.mode=upsert) in the Kafka Connect connector before migrating, so both systems upsert on the key, or accept the overwrite with --accept-gaps --accept-gap-code kc.default_differs after checking that no record key repeats on purpose. |
| blocking | sink-jdbc-mysql-00 | `kc.setting_required` | The builtin:kafka source requires servers, and no key of the Kafka Connect config sets it; the pipeline references ${KC_SINK_JDBC_MYSQL_00_SOURCE_SERVERS} instead. | Set KC_SINK_JDBC_MYSQL_00_SOURCE_SERVERS in the environment (see secrets.env.template), or pass the worker file with --worker if it holds bootstrap.servers. |
| blocking | sink-jdbc-mysql-00 | `kc.converter_unknown` | Neither the connector nor a worker file sets key.converter, so the format Kafka Connect used is unknown. | Pass the worker properties with --worker, or set key.converter on the connector, then re-run. |
| blocking | sink-jdbc-mysql-00 | `kc.converter_unknown` | Neither the connector nor a worker file sets value.converter, so the format Kafka Connect used is unknown. | Pass the worker properties with --worker, or set value.converter on the connector, then re-run. |
| note | sink-jdbc-mysql-00 | `kc.secret_plaintext` | The input holds at least one secret as a literal value. Where migrate used the setting it wrote a variable reference instead (a dropped setting has no variable), but the input file itself contains the secret. | Fill the variables in secrets.env.template from your secret store, and replace the literal in the Kafka Connect config with a config-provider reference. |
| note | sink-jdbc-mysql-00 | `kc.default_differs` | insert.mode is absent, so Kafka Connect uses insert: a record that is delivered twice (a replay after a failure) fails on the duplicate key. Conduit's destinations write a record that carries a key as an upsert, so the replay succeeds. | None needed if rows are keyed; set insert.mode=upsert in Kafka Connect first if you want both systems to behave the same. |
| note | sink-jdbc-mysql-00 | `kc.default_differs` | Kafka Connect does not retry a failed operation by default (errors.retry.timeout=0). Conduit restarts a failed pipeline through pipeline recovery, so a transient failure that stopped the connector may not stop the pipeline. | - |
| note | sink-jdbc-mysql-00 | `kc.default_differs` | Kafka Connect's default header converter types header values; Conduit carries headers as metadata strings. | - |
