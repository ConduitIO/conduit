# Kafka Connect migration report

1 connectors, 11 keys: 7 translated, 1 approximated, 3 unsupported, 8 blocking.

## inventory-connector

- Class: `io.debezium.connector.mysql.MySqlConnector`
- Role: source
- Pipeline: `pipelines/inventory-connector.yaml`, written stopped

7 of 11 keys translated with no remark.

| | Key | Location | Code | Reason | Fix |
| --- | --- | --- | --- | --- | --- |
| unsupported | `database.server.id` | connector.json#/config/database.server.id | `kc.key_unsupported` | The mysql source does not expose its replication server id. Two replicas with one id disconnect each other, so make sure the pipeline does not reuse this id while the Kafka Connect connector still runs. | Stop the Kafka Connect connector before the pipeline starts, as for any cutover. |
| blocking | `topic.prefix` | connector.json#/config/topic.prefix | `kc.key_approximated` | Becomes the destination topic &lt;prefix>.&lt;database>.&lt;table>, which reproduces Debezium's topic names. The records on them are not Debezium records (see kc.output_shape_differs), so a consumer that reads the topic by name still breaks. | Accept the difference with --accept-gaps after checking the consumers. |
| unsupported | `schema.history.internal.kafka.bootstrap.servers` | connector.json#/config/schema.history.internal.kafka.bootstrap.servers | `kc.key_unsupported` | The schema history topic is not used: the mysql source reads the live schema, so a DDL change replayed across the cutover window is untested. | Do not run DDL on the captured tables between stopping Kafka Connect and the pipeline's snapshot. |
| unsupported | `schema.history.internal.kafka.topic` | connector.json#/config/schema.history.internal.kafka.topic | `kc.key_unsupported` | The schema history topic is not used: the mysql source reads the live schema, so a DDL change replayed across the cutover window is untested. | Do not run DDL on the captured tables between stopping Kafka Connect and the pipeline's snapshot. |

## Before you deploy

| | Connector | Code | Difference | Fix |
| --- | --- | --- | --- | --- |
| blocking | inventory-connector | `kc.output_shape_differs` | Debezium-compatible output mode for MySQL is not available. The mysql source emits OpenCDC records, not the Debezium envelope (before/after structs, source, op, ts_ms), its schemas or its change topics, so consumers of the Debezium envelope break. The values differ too, as the connector v0.6.0 writes them: a NULL column becomes the zero value of its type (0, an empty string, false) instead of null, DECIMAL and NUMERIC become double (precision is lost beyond about 15 significant digits), DATE, TIME, DATETIME and TIMESTAMP become strings, BIT becomes a fixed[8], and a BIGINT UNSIGNED above 9223372036854775807 stops the source. The key is encoded differently and the Kafka destination partitions by a hash of it, so a key can move to another partition across the cutover (invariant 4: per-partition order). The pipeline starts with a new snapshot: no Debezium offset is imported for MySQL, so every row is delivered again. | Keep this connector on Kafka Connect until the Debezium output mode and strict types ship for MySQL (#3032, #3040), or accept the differences with --accept-gaps after checking that no consumer depends on null, decimal or the envelope. |
| blocking | inventory-connector | `kc.setting_required` | The builtin:kafka destination requires servers, and no key of the Kafka Connect config sets it; the pipeline references ${KC_INVENTORY_CONNECTOR_DESTINATION_SERVERS} instead. | Set KC_INVENTORY_CONNECTOR_DESTINATION_SERVERS in the environment (see secrets.env.template), or pass the worker file with --worker if it holds bootstrap.servers. |
| blocking | inventory-connector | `kc.converter_unknown` | Neither the connector nor a worker file sets key.converter, so the format Kafka Connect used is unknown. | Pass the worker properties with --worker, or set key.converter on the connector, then re-run. |
| blocking | inventory-connector | `kc.converter_unknown` | Neither the connector nor a worker file sets value.converter, so the format Kafka Connect used is unknown. | Pass the worker properties with --worker, or set value.converter on the connector, then re-run. |
| note | inventory-connector | `kc.secret_plaintext` | The input holds at least one secret as a literal value. Where migrate used the setting it wrote a variable reference instead (a dropped setting has no variable), but the input file itself contains the secret. | Fill the variables in secrets.env.template from your secret store, and replace the literal in the Kafka Connect config with a config-provider reference. |
| blocking | inventory-connector | `kc.default_differs` | database.ssl.mode is absent, so Debezium uses preferred and encrypts the connection when the server offers TLS. migrate does not write a source dsn without a TLS decision: the default dsn is plaintext, which would be a TLS downgrade. The tls parameter of the dsn is a variable. | Set database.ssl.mode=disabled to accept a plaintext connection, or set the tls variable of the pipeline (see secrets.env.template) to true, skip-verify, preferred or false and check that the connection is encrypted. |
| blocking | inventory-connector | `kc.default_differs` | table.include.list is absent, so Debezium reads every table of the selected databases, and a table created later is captured. The mysql source resolves tables once when the pipeline starts, so a table created afterwards is not read until the pipeline restarts. migrate writes tables: "*" for the one database it knows. | List the tables to read in table.include.list (database.table), or accept the difference with --accept-gaps and restart the pipeline after creating a table. |
| blocking | inventory-connector | `kc.default_differs` | include.schema.changes is absent, so Debezium writes schema change events to the topic named by topic.prefix; Conduit does not. | Set include.schema.changes=false after checking that no consumer reads that topic, or accept the difference with --accept-gaps. |
| note | inventory-connector | `kc.default_differs` | Kafka Connect does not retry a failed operation by default (errors.retry.timeout=0). Conduit restarts a failed pipeline through pipeline recovery, so a transient failure that stopped the connector may not stop the pipeline. | - |
| note | inventory-connector | `kc.default_differs` | Kafka Connect's default header converter types header values; Conduit carries headers as metadata strings. | - |
