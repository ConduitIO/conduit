# Kafka Connect migration report

1 connectors, 18 keys: 12 translated, 3 approximated, 3 unsupported, 7 blocking.

## shop-cdc

- Class: `io.debezium.connector.mysql.MySqlConnector`
- Role: source
- Pipeline: `pipelines/shop-cdc.yaml`, written stopped

12 of 18 keys translated with no remark.

| | Key | Location | Code | Reason | Fix |
| --- | --- | --- | --- | --- | --- |
| unsupported | `database.server.id` | connector.json#/config/database.server.id | `kc.key_unsupported` | The mysql source does not expose its replication server id. Two replicas with one id disconnect each other, so make sure the pipeline does not reuse this id while the Kafka Connect connector still runs. | Stop the Kafka Connect connector before the pipeline starts, as for any cutover. |
| blocking | `topic.prefix` | connector.json#/config/topic.prefix | `kc.key_approximated` | Becomes the destination topic &lt;prefix>.&lt;database>.&lt;table>, which reproduces Debezium's topic names. The records on them are not Debezium records (see kc.output_shape_differs), so a consumer that reads the topic by name still breaks. | Accept the difference with --accept-gaps after checking the consumers. |
| approximated | `connect.timeout.ms` | connector.json#/config/connect.timeout.ms | `kc.key_approximated` | Becomes the timeout parameter of the dsn, which bounds opening a connection. | - |
| approximated | `max.batch.size` | connector.json#/config/max.batch.size | `kc.key_approximated` | Becomes the source's sdk.batch.size; batching is by Conduit, not by Debezium's queue. | - |
| blocking | `key.converter` | connector.json#/config/key.converter | `kc.key_unsupported` | This converter is not translated by this version of migrate; the wire format of keys would differ. | Keep this connector on Kafka Connect until migrate translates the converter. |
| blocking | `value.converter` | connector.json#/config/value.converter | `kc.key_unsupported` | This converter is not translated by this version of migrate; the wire format of values would differ. | Keep this connector on Kafka Connect until migrate translates the converter. |

## Before you deploy

| | Connector | Code | Difference | Fix |
| --- | --- | --- | --- | --- |
| blocking | shop-cdc | `kc.output_shape_differs` | Debezium-compatible output mode for MySQL is not available. The mysql source emits OpenCDC records, not the Debezium envelope (before/after structs, source, op, ts_ms), its schemas or its change topics, so consumers of the Debezium envelope break. The values differ too, as the connector v0.6.0 writes them: a NULL column becomes the zero value of its type (0, an empty string, false) instead of null, DECIMAL and NUMERIC become double (precision is lost beyond about 15 significant digits), DATE, TIME, DATETIME and TIMESTAMP become strings, BIT becomes a fixed[8], and a BIGINT UNSIGNED above 9223372036854775807 stops the source. The key is encoded differently and the Kafka destination partitions by a hash of it, so a key can move to another partition across the cutover (invariant 4: per-partition order). The pipeline starts with a new snapshot: no Debezium offset is imported for MySQL, so every row is delivered again. | Keep this connector on Kafka Connect until the Debezium output mode and strict types ship for MySQL (#3032, #3040; the silent NULL and DECIMAL coercion is issue 191 of the Conduit MySQL connector repository). Or accept it explicitly with --accept-gaps --accept-gap-code kc.output_shape_differs after checking that no consumer depends on null, decimal or the envelope. --accept-gaps alone does not accept this note. |
| blocking | shop-cdc | `kc.key_approximated` | The database shop becomes the database of the source's dsn, which names it exactly. Debezium matches database names case-insensitively, so on a case-sensitive server (lower_case_table_names=0) that has both shop and a case variant of it (for example Shop), Debezium reads both and the pipeline reads only shop. The mysql source does not refuse that setup. If only the variant exists, the source fails at start with an unknown database. | Check the server: SELECT schema_name FROM information_schema.schemata WHERE LOWER(schema_name) = 'shop' must return exactly one row, named shop. Then accept with --accept-gaps, or keep this connector on Kafka Connect. |
| blocking | shop-cdc | `kc.setting_required` | The builtin:kafka destination requires servers, and no key of the Kafka Connect config sets it; the pipeline references ${KC_SHOP_CDC_DESTINATION_SERVERS} instead. | Set KC_SHOP_CDC_DESTINATION_SERVERS in the environment (see secrets.env.template), or pass the worker file with --worker if it holds bootstrap.servers. |
| note | shop-cdc | `kc.secret_plaintext` | The input holds at least one secret as a literal value. Where migrate used the setting it wrote a variable reference instead (a dropped setting has no variable), but the input file itself contains the secret. | Fill the variables in secrets.env.template from your secret store, and replace the literal in the Kafka Connect config with a config-provider reference. |
| blocking | shop-cdc | `kc.default_differs` | table.include.list is absent, so Debezium reads every table of the selected databases, and a table created later is captured. The mysql source resolves tables once when the pipeline starts, so a table created afterwards is not read until the pipeline restarts. migrate writes tables: "*" for the one database it knows. | List the tables to read in table.include.list (database.table), or accept the difference with --accept-gaps and restart the pipeline after creating a table. |
| note | shop-cdc | `kc.default_differs` | Kafka Connect does not retry a failed operation by default (errors.retry.timeout=0). Conduit restarts a failed pipeline through pipeline recovery, so a transient failure that stopped the connector may not stop the pipeline. | - |
| note | shop-cdc | `kc.default_differs` | Kafka Connect's default header converter types header values; Conduit carries headers as metadata strings. | - |
