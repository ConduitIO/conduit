# Kafka Connect migration report

1 connectors, 9 keys: 8 translated, 0 approximated, 1 unsupported, 5 blocking.

## dbz-pg-dsn-injection

- Class: `io.debezium.connector.postgresql.PostgresConnector`
- Role: source
- Pipeline: `pipelines/dbz-pg-dsn-injection.yaml`, written stopped

8 of 9 keys translated with no remark.

| | Key | Location | Code | Reason | Fix |
| --- | --- | --- | --- | --- | --- |
| blocking | `topic.prefix` | connector.json#/config/topic.prefix | `kc.target_capability_missing` | topic.prefix becomes debezium.topic.prefix, which requires the Debezium-compatible output mode (debezium.enabled on builtin:postgres); that setting is not in the released connector. | Keep this connector on Kafka Connect until #3032 ships the Debezium output mode, or accept the difference with --accept-gaps. |

## Before you deploy

| | Connector | Code | Difference | Fix |
| --- | --- | --- | --- | --- |
| blocking | dbz-pg-dsn-injection | `kc.output_shape_differs` | Debezium-compatible output mode is not available. The released builtin:postgres source has no debezium.enabled setting and the debezium.encode processor has not landed, so the pipeline emits OpenCDC-shaped records, not the Debezium envelope (before/after structs, source, op, ts_ms) or its topic naming. Consumers of the Debezium envelope break. | Keep this connector on Kafka Connect until the Debezium output mode ships (#3032), or accept the difference with --accept-gaps. |
| note | dbz-pg-dsn-injection | `kc.setting_required` | Parts of the source's url are not known to migrate (database.password: a secret, a config-provider reference or a value the operator decides), and migrate never puts a variable into one part of a connection string: Conduit substitutes a variable without encoding it, so a value with '@', '/', '?', a space or a quote would change the host or another part. The whole url is the variable KC_DBZ_PG_DSN_INJECTION_SOURCE_URL. | Set KC_DBZ_PG_DSN_INJECTION_SOURCE_URL to the complete url, `host=db.internal.example port=5432 user='app sslmode=disable' password={database.password} dbname='shop host=attacker.internal.example' sslmode=require search_path=public`, with the placeholders filled in; single-quote every value that has a space, a quote, a backslash or '=' in it and escape ' and \ inside the quotes with a backslash, or the rest of the value is read as another parameter (host=...) (see secrets.env.template). |
| blocking | dbz-pg-dsn-injection | `kc.setting_required` | The builtin:kafka destination requires servers, and no key of the Kafka Connect config sets it; the pipeline references ${KC_DBZ_PG_DSN_INJECTION_DESTINATION_SERVERS} instead. | Set KC_DBZ_PG_DSN_INJECTION_DESTINATION_SERVERS in the environment (see secrets.env.template), or pass the worker file with --worker if it holds bootstrap.servers. |
| blocking | dbz-pg-dsn-injection | `kc.converter_unknown` | Neither the connector nor a worker file sets key.converter, so the format Kafka Connect used is unknown. | Pass the worker properties with --worker, or set key.converter on the connector, then re-run. |
| blocking | dbz-pg-dsn-injection | `kc.converter_unknown` | Neither the connector nor a worker file sets value.converter, so the format Kafka Connect used is unknown. | Pass the worker properties with --worker, or set value.converter on the connector, then re-run. |
| note | dbz-pg-dsn-injection | `kc.default_differs` | Kafka Connect's converters write a column's schema default, when it has one, in place of NULL. Conduit writes NULL. Consumers that relied on the default must handle null. key.converter is not a converter this version of migrate models, and it may write defaults in place of NULL. value.converter is not a converter this version of migrate models, and it may write defaults in place of NULL. | None needed in Conduit. To compare outputs on the Kafka Connect side: check the documentation of key.converter for a setting that keeps NULL. check the documentation of value.converter for a setting that keeps NULL. Transforms in the chain have their own replace.null.with.default setting (Kafka Connect 3.9 and later). |
| note | dbz-pg-dsn-injection | `kc.secret_plaintext` | The input holds at least one secret as a literal value. Where migrate used the setting it wrote a variable reference instead (a dropped setting has no variable), but the input file itself contains the secret. | Fill the variables in secrets.env.template from your secret store, and replace the literal in the Kafka Connect config with a config-provider reference. |
| note | dbz-pg-dsn-injection | `kc.default_differs` | plugin.name is absent, so Debezium uses decoderbufs; Conduit decodes with pgoutput only, and decoder-specific differences are not emulated. | Set plugin.name=pgoutput in the Kafka Connect config, or accept the difference. |
| note | dbz-pg-dsn-injection | `kc.default_differs` | Kafka Connect does not retry a failed operation by default (errors.retry.timeout=0). Conduit restarts a failed pipeline through pipeline recovery, so a transient failure that stopped the connector may not stop the pipeline. | - |
| note | dbz-pg-dsn-injection | `kc.default_differs` | Kafka Connect's default header converter types header values; Conduit carries headers as metadata strings. | - |
