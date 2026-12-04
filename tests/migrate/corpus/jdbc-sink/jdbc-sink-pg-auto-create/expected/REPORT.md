# Kafka Connect migration report

1 connectors, 11 keys: 7 translated, 2 approximated, 2 unsupported, 6 blocking.

## sink-autocreate

- Class: `io.confluent.connect.jdbc.JdbcSinkConnector`
- Role: sink
- Pipeline: `pipelines/sink-autocreate.yaml`, written stopped

7 of 11 keys translated with no remark.

| | Key | Location | Code | Reason | Fix |
| --- | --- | --- | --- | --- | --- |
| approximated | `insert.mode` | connector.json#/insert.mode | `kc.key_approximated` | Kafka Connect inserts, and a record that is delivered twice fails on the duplicate key. Conduit's destinations write a record that carries a key as an upsert, so a replay succeeds instead of failing. | - |
| approximated | `delete.enabled` | connector.json#/delete.enabled | `kc.key_approximated` | Kafka Connect deletes no row. See the blocking note jdbc-sink/delete-not-enabled. | - |
| blocking | `auto.create` | connector.json#/auto.create | `kc.key_unsupported` | Conduit's destinations do not create or alter the table, and a column type Kafka Connect would have chosen is not the one a table created by hand has (invariant 6). | Create the table ahead of time, or keep this connector on Kafka Connect. |
| blocking | `auto.evolve` | connector.json#/auto.evolve | `kc.key_unsupported` | Conduit's destinations do not create or alter the table, and a column type Kafka Connect would have chosen is not the one a table created by hand has (invariant 6). | Create the table ahead of time, or keep this connector on Kafka Connect. |

## Before you deploy

| | Connector | Code | Difference | Fix |
| --- | --- | --- | --- | --- |
| note | sink-autocreate | `kc.default_differs` | Kafka Connect reads a sink's topics in the consumer group connect-&lt;name>, and the Kafka source defaults to a new random group. groupID is set to connect-sink-autocreate, so the pipeline resumes from the offsets the Kafka Connect sink committed to that group. | - |
| note | sink-autocreate | `kc.default_differs` | Kafka Connect's consumer defaults auto.offset.reset to earliest, and the Kafka source defaults to the end of each partition. readFromBeginning is set to true: a partition the group has no committed offset for is read from its first record, as Kafka Connect does, and a partition with a committed offset resumes from it. | - |
| note | sink-autocreate | `kc.consumer_group_shared` | The pipeline's Kafka source reads in the consumer group connect-sink-autocreate, the group the Kafka Connect sink commits its offsets to, and resumes from them. While the Kafka Connect connector is still running, both consumers are in the group and Kafka splits the partitions between them, so neither sees every record. Records the sink processed after its last committed offset are read again, so they can reach the destination twice. | Stop the Kafka Connect connector (PUT /connectors/&lt;name>/stop, or delete it; pausing keeps its group membership) and wait until kafka-consumer-groups --describe --group connect-sink-autocreate lists no members, then start the pipeline. |
| note | sink-autocreate | `kc.setting_required` | Parts of the destination's url are not known to migrate (connection.password: a secret, a config-provider reference or a value the operator decides), and migrate never puts a variable into one part of a connection string: Conduit substitutes a variable without encoding it, so a value with '@', '/', '?', a space or a quote would change the host or another part. The whole url is the variable KC_SINK_AUTOCREATE_DESTINATION_URL. | Set KC_SINK_AUTOCREATE_DESTINATION_URL to the complete url, `postgres://app:{connection.password}@postgres.internal.example:5432/shop`, with the placeholders filled in; percent-encode the user and the password (every character except letters, digits and -._~), or a '@', ':', '/', '?' or '#' in them changes the host, the port or the database (see secrets.env.template). |
| blocking | sink-autocreate | `kc.default_differs` | delete.enabled is false or not set, so Kafka Connect deletes no row: a tombstone fails its task (Confluent JDBC sink docs, fetched 2026-12-03). Conduit's destinations apply a delete operation to the table, and migrate does not know which operations the topics' records turn into once an SMT or a later pipeline processor has run. With the Kafka source alone a tombstone is a create with an empty payload, which the postgres destination rejects, so the pipeline stops where Kafka Connect stopped (read from `conduit-connector-postgres v0.24.1`, not run; the mysql destination is not verified). | Check that no processor in the pipeline sets the operation to delete, then accept with --accept-gaps --accept-gap-code kc.default_differs. To keep deletes out of the destination regardless, add a filter processor that drops delete operations. |
| blocking | sink-autocreate | `kc.setting_required` | The builtin:kafka source requires servers, and no key of the Kafka Connect config sets it; the pipeline references ${KC_SINK_AUTOCREATE_SOURCE_SERVERS} instead. | Set KC_SINK_AUTOCREATE_SOURCE_SERVERS in the environment (see secrets.env.template), or pass the worker file with --worker if it holds bootstrap.servers. |
| blocking | sink-autocreate | `kc.converter_unknown` | Neither the connector nor a worker file sets key.converter, so the format Kafka Connect used is unknown. | Pass the worker properties with --worker, or set key.converter on the connector, then re-run. |
| blocking | sink-autocreate | `kc.converter_unknown` | Neither the connector nor a worker file sets value.converter, so the format Kafka Connect used is unknown. | Pass the worker properties with --worker, or set value.converter on the connector, then re-run. |
| note | sink-autocreate | `kc.secret_plaintext` | The input holds at least one secret as a literal value. Where migrate used the setting it wrote a variable reference instead (a dropped setting has no variable), but the input file itself contains the secret. | Fill the variables in secrets.env.template from your secret store, and replace the literal in the Kafka Connect config with a config-provider reference. |
| note | sink-autocreate | `kc.default_differs` | Kafka Connect does not retry a failed operation by default (errors.retry.timeout=0). Conduit restarts a failed pipeline through pipeline recovery, so a transient failure that stopped the connector may not stop the pipeline. | - |
| note | sink-autocreate | `kc.default_differs` | Kafka Connect's default header converter types header values; Conduit carries headers as metadata strings. | - |
