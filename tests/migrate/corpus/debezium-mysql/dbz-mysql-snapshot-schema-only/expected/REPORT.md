# Kafka Connect migration report

1 connectors, 13 keys: 7 translated, 1 approximated, 5 unsupported, 9 blocking.

## shop-cdc

- Class: `io.debezium.connector.mysql.MySqlConnector`
- Role: source
- Pipeline: `pipelines/shop-cdc.yaml`, written stopped

7 of 13 keys translated with no remark.

| | Key | Location | Code | Reason | Fix |
| --- | --- | --- | --- | --- | --- |
| unsupported | `database.server.id` | connector.json#/config/database.server.id | `kc.key_unsupported` | The mysql source does not expose its replication server id. Two replicas with one id disconnect each other, so make sure the pipeline does not reuse this id while the Kafka Connect connector still runs. | Stop the Kafka Connect connector before the pipeline starts, as for any cutover. |
| blocking | `topic.prefix` | connector.json#/config/topic.prefix | `kc.key_approximated` | Becomes the destination topic &lt;prefix>.&lt;database>.&lt;table>, which reproduces Debezium's topic names. The records on them are not Debezium records (see kc.output_shape_differs), so a consumer that reads the topic by name still breaks. | Accept the difference with --accept-gaps after checking the consumers. |
| blocking | `database.ssl.mode` | connector.json#/config/database.ssl.mode | `kc.key_unsupported` | Debezium encrypts the connection (preferred: when the server offers TLS). The mysql source takes TLS from the tls parameter of its dsn, and no value of it is verified here to match this mode (certificate and host name checks differ), so migrate does not choose one. The tls parameter of the dsn is a variable, because a dsn written without it would be plaintext. | Set the tls variable of the pipeline (see secrets.env.template) to true, skip-verify, preferred or false, the values the go-sql-driver documents for its tls parameter, and check that the connection is encrypted. |
| blocking | `snapshot.mode` | connector.json#/config/snapshot.mode | `kc.resume_unavailable` | Debezium would start at the current binlog position after its stored offset. migrate does not import the Debezium offset for MySQL, and the pipeline's first start would either re-snapshot or miss every change between Debezium's last position and the pipeline's first start (invariant 3), so snapshot.enabled is not written. | Keep this connector on Kafka Connect until the offset import for MySQL ships, or run the pipeline with a snapshot and accept the re-read. |
| blocking | `key.converter` | connector.json#/config/key.converter | `kc.key_unsupported` | This converter is not translated by this version of migrate; the wire format of keys would differ. | Keep this connector on Kafka Connect until migrate translates the converter. |
| blocking | `value.converter` | connector.json#/config/value.converter | `kc.key_unsupported` | This converter is not translated by this version of migrate; the wire format of values would differ. | Keep this connector on Kafka Connect until migrate translates the converter. |

## Before you deploy

| | Connector | Code | Difference | Fix |
| --- | --- | --- | --- | --- |
| blocking | shop-cdc | `kc.output_shape_differs` | Debezium-compatible output mode for MySQL is not available. The mysql source emits OpenCDC records, not the Debezium envelope (before/after structs, source, op, ts_ms), its schemas or its change topics, so consumers of the Debezium envelope break. The values differ too, as the connector v0.6.0 writes them: a NULL column becomes the zero value of its type (0, an empty string, false) instead of null, DECIMAL and NUMERIC become double (precision is lost beyond about 15 significant digits), DATE, TIME, DATETIME and TIMESTAMP become strings, BIT becomes a fixed[8], and a BIGINT UNSIGNED above 9223372036854775807 stops the source. The key is encoded differently and the Kafka destination partitions by a hash of it, so a key can move to another partition across the cutover (invariant 4: per-partition order). The pipeline starts with a new snapshot: no Debezium offset is imported for MySQL, so every row is delivered again. | Keep this connector on Kafka Connect until the Debezium output mode and strict types ship for MySQL (#3032, #3040), or accept the differences with --accept-gaps after checking that no consumer depends on null, decimal or the envelope. |
| blocking | shop-cdc | `kc.setting_required` | The builtin:kafka destination requires servers, and no key of the Kafka Connect config sets it; the pipeline references ${KC_SHOP_CDC_DESTINATION_SERVERS} instead. | Set KC_SHOP_CDC_DESTINATION_SERVERS in the environment (see secrets.env.template), or pass the worker file with --worker if it holds bootstrap.servers. |
| note | shop-cdc | `kc.secret_plaintext` | The input holds at least one secret as a literal value. Where migrate used the setting it wrote a variable reference instead (a dropped setting has no variable), but the input file itself contains the secret. | Fill the variables in secrets.env.template from your secret store, and replace the literal in the Kafka Connect config with a config-provider reference. |
| blocking | shop-cdc | `kc.default_differs` | table.include.list is absent, so Debezium reads every table of the selected databases, and a table created later is captured. The mysql source resolves tables once when the pipeline starts, so a table created afterwards is not read until the pipeline restarts. migrate writes tables: "*" for the one database it knows. | List the tables to read in table.include.list (database.table), or accept the difference with --accept-gaps and restart the pipeline after creating a table. |
| blocking | shop-cdc | `kc.default_differs` | include.schema.changes is absent, so Debezium writes schema change events to the topic named by topic.prefix; Conduit does not. | Set include.schema.changes=false after checking that no consumer reads that topic, or accept the difference with --accept-gaps. |
| note | shop-cdc | `kc.default_differs` | Kafka Connect does not retry a failed operation by default (errors.retry.timeout=0). Conduit restarts a failed pipeline through pipeline recovery, so a transient failure that stopped the connector may not stop the pipeline. | - |
| note | shop-cdc | `kc.default_differs` | Kafka Connect's default header converter types header values; Conduit carries headers as metadata strings. | - |
