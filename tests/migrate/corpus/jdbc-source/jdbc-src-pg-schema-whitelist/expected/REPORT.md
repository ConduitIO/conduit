# Kafka Connect migration report

1 connectors, 10 keys: 7 translated, 2 approximated, 1 unsupported, 5 blocking.

## jdbc-src-pg-schema-whitelist

- Class: `io.confluent.connect.jdbc.JdbcSourceConnector`
- Role: source
- Pipeline: `pipelines/jdbc-src-pg-schema-whitelist.yaml`, written stopped

7 of 10 keys translated with no remark.

| | Key | Location | Code | Reason | Fix |
| --- | --- | --- | --- | --- | --- |
| blocking | `mode` | connector.json#/config/mode | `kc.key_approximated` | The connector detects new rows (incrementing), or new and modified rows (timestamp) by polling a column and never sees a delete. Conduit takes a snapshot and then streams every change, so it also delivers updates (incrementing) and deletes, and a row the connector would have missed (committed late with an older timestamp or id) is delivered. Change capture needs wal_level=logical (Postgres) or binlog access (MySQL), and the pipeline's first start re-snapshots: no offset import for JDBC offsets. | Check that every consumer can take updates and delete records, that the database has logical replication or the binlog enabled for the user, then accept with --accept-gaps, or keep this connector on Kafka Connect. |
| unsupported | `incrementing.column.name` | connector.json#/config/incrementing.column.name | `kc.key_unsupported` | Subsumed by mode: change capture needs no tracking column. A row committed late with a lower id is delivered, which the connector would have skipped. | None needed. |
| approximated | `batch.max.rows` | connector.json#/config/batch.max.rows | `kc.key_approximated` | Becomes the source's snapshot.fetchSize, the rows read per fetch of the initial snapshot. The connector's batch size bounds every poll, and the sources' change capture batches by its own settings (sdk.batch.size). The connector's default is 1000 (master; the documentation says 100). | - |

## Before you deploy

| | Connector | Code | Difference | Fix |
| --- | --- | --- | --- | --- |
| blocking | jdbc-src-pg-schema-whitelist | `kc.output_shape_differs` | The pipeline publishes OpenCDC records, not the flat rows the Confluent JDBC source writes, and no recipe reproduces the original topic's value format yet. A row is delivered as a change record (a payload with before and after, an operation, metadata), the value types follow the Conduit source (not the connector's Connect schema: numeric.mapping, timestamp.granularity and db.timezone have no counterpart), the key is encoded differently, and the Kafka destination partitions by a hash of the key, so a key can move to another partition across the cutover (invariant 4: per-partition order). Consumers of the connector's topics break. The pipeline starts with a new snapshot: no JDBC offset is imported, so every row is delivered again. | Keep this connector on Kafka Connect until a recipe reproduces its value format, or accept it explicitly with --accept-gaps after checking that no consumer depends on the flat row format or on the original key encoding. |
| note | jdbc-src-pg-schema-whitelist | `kc.setting_required` | Parts of the source's url are not known to migrate (connection.password: a secret, a config-provider reference or a value the operator decides), and migrate never puts a variable into one part of a connection string: Conduit substitutes a variable without encoding it, so a value with '@', '/', '?', a space or a quote would change the host or another part. The whole url is the variable KC_JDBC_SRC_PG_SCHEMA_WHITELIST_SOURCE_URL. | Set KC_JDBC_SRC_PG_SCHEMA_WHITELIST_SOURCE_URL to the complete url, `postgres://conduit:{connection.password}@pg.internal.example:5432/shop?search_path=public&sslmode=require`, with the placeholders filled in; percent-encode the user and the password (every character except letters, digits and -._~), or a '@', ':', '/', '?' or '#' in them changes the host, the port or the database (see secrets.env.template). |
| blocking | jdbc-src-pg-schema-whitelist | `kc.setting_required` | The builtin:kafka destination requires servers, and no key of the Kafka Connect config sets it; the pipeline references ${KC_JDBC_SRC_PG_SCHEMA_WHITELIST_DESTINATION_SERVERS} instead. | Set KC_JDBC_SRC_PG_SCHEMA_WHITELIST_DESTINATION_SERVERS in the environment (see secrets.env.template), or pass the worker file with --worker if it holds bootstrap.servers. |
| blocking | jdbc-src-pg-schema-whitelist | `kc.converter_unknown` | Neither the connector nor a worker file sets key.converter, so the format Kafka Connect used is unknown. | Pass the worker properties with --worker, or set key.converter on the connector, then re-run. |
| blocking | jdbc-src-pg-schema-whitelist | `kc.converter_unknown` | Neither the connector nor a worker file sets value.converter, so the format Kafka Connect used is unknown. | Pass the worker properties with --worker, or set value.converter on the connector, then re-run. |
| note | jdbc-src-pg-schema-whitelist | `kc.secret_plaintext` | The input holds at least one secret as a literal value. Where migrate used the setting it wrote a variable reference instead (a dropped setting has no variable), but the input file itself contains the secret. | Fill the variables in secrets.env.template from your secret store, and replace the literal in the Kafka Connect config with a config-provider reference. |
| note | jdbc-src-pg-schema-whitelist | `kc.default_differs` | Kafka Connect does not retry a failed operation by default (errors.retry.timeout=0). Conduit restarts a failed pipeline through pipeline recovery, so a transient failure that stopped the connector may not stop the pipeline. | - |
| note | jdbc-src-pg-schema-whitelist | `kc.default_differs` | Kafka Connect's default header converter types header values; Conduit carries headers as metadata strings. | - |
