# Kafka Connect migration report

1 connectors, 19 keys: 8 translated, 0 approximated, 11 unsupported, 9 blocking.

## orders-cdc

- Class: `io.debezium.connector.postgresql.PostgresConnector`
- Role: source
- Pipeline: `pipelines/orders-cdc.yaml`, written stopped

8 of 19 keys translated with no remark.

| | Key | Location | Code | Reason | Fix |
| --- | --- | --- | --- | --- | --- |
| blocking | `topic.prefix` | connector.json#/config/topic.prefix | `kc.target_capability_missing` | topic.prefix needs the Debezium-compatible output mode, which this connector cannot use: it sets single message transforms, which run on OpenCDC records, and the encoder writes the final bytes from the source's schema descriptor. migrate writes the OpenCDC pipeline and does not translate this key. | Remove the transforms to get the Debezium-mode pipeline, or keep this connector on Kafka Connect. |
| blocking | `key.converter` | connector.json#/config/key.converter | `kc.key_unsupported` | This converter is not translated by this version of migrate; the wire format of keys would differ. | Keep this connector on Kafka Connect until migrate translates the converter. |
| unsupported | `key.converter.schemas.enable` | connector.json#/config/key.converter.schemas.enable | `kc.key_unsupported` | A converter setting; the converter itself is reported on key.converter. | None beyond the key.converter entry. |
| unsupported | `key.converter.replace.null.with.default` | connector.json#/config/key.converter.replace.null.with.default | `kc.key_unsupported` | A converter setting; the converter itself is reported on key.converter. | None beyond the key.converter entry. |
| blocking | `value.converter` | connector.json#/config/value.converter | `kc.key_unsupported` | This converter is not translated by this version of migrate; the wire format of values would differ. | Keep this connector on Kafka Connect until migrate translates the converter. |
| unsupported | `value.converter.schemas.enable` | connector.json#/config/value.converter.schemas.enable | `kc.key_unsupported` | A converter setting; the converter itself is reported on value.converter. | None beyond the value.converter entry. |
| unsupported | `value.converter.replace.null.with.default` | connector.json#/config/value.converter.replace.null.with.default | `kc.key_unsupported` | A converter setting; the converter itself is reported on value.converter. | None beyond the value.converter entry. |
| blocking | `transforms` | connector.json#/config/transforms | `kc.smt_unsupported` | The transform chain is not translated, so no processor of it is written: transform unwrap: delete.tombstone.handling.mode=rewrite is mapped in v0.23 (only the default, tombstone, translates). | Make every transform of the chain translatable (see the entries of each), or keep this connector on Kafka Connect. With --accept-gaps the pipeline runs without any of the chain's transforms. |
| blocking | `transforms.unwrap.type` | connector.json#/config/transforms.unwrap.type | `kc.smt_unsupported` | Part of the transform unwrap (io.debezium.transforms.ExtractNewRecordState), which is not translated. delete.tombstone.handling.mode=rewrite is mapped in v0.23 (only the default, tombstone, translates). | Keep this connector on Kafka Connect until v0.23, or use tombstone. |
| blocking | `transforms.unwrap.replace.null.with.default` | connector.json#/config/transforms.unwrap.replace.null.with.default | `kc.smt_unsupported` | Part of the transform unwrap (io.debezium.transforms.ExtractNewRecordState), which is not translated. delete.tombstone.handling.mode=rewrite is mapped in v0.23 (only the default, tombstone, translates). | Keep this connector on Kafka Connect until v0.23, or use tombstone. |
| blocking | `transforms.unwrap.delete.tombstone.handling.mode` | connector.json#/config/transforms.unwrap.delete.tombstone.handling.mode | `kc.smt_unsupported` | delete.tombstone.handling.mode=rewrite is mapped in v0.23 (only the default, tombstone, translates). | Keep this connector on Kafka Connect until v0.23, or use tombstone. |

## Before you deploy

| | Connector | Code | Difference | Fix |
| --- | --- | --- | --- | --- |
| note | orders-cdc | `kc.setting_required` | Parts of the source's url are not known to migrate (database.password: a secret, a config-provider reference or a value the operator decides), and migrate never puts a variable into one part of a connection string: Conduit substitutes a variable without encoding it, so a value with '@', '/', '?', a space or a quote would change the host or another part. The whole url is the variable KC_ORDERS_CDC_SOURCE_URL. | Set KC_ORDERS_CDC_SOURCE_URL to the complete url, `host=postgres.internal.example port=5432 user=postgres password={database.password} dbname=orders search_path=public`, with the placeholders filled in; single-quote every value that has a space, a quote, a backslash or '=' in it and escape ' and \ inside the quotes with a backslash, or the rest of the value is read as another parameter (host=...) (see secrets.env.template). |
| blocking | orders-cdc | `kc.output_shape_differs` | This connector sets single message transforms, which migrate translates to processors that run on OpenCDC records. Debezium-compatible output (debezium.enabled on builtin:postgres and the debezium.encode processor) writes the final bytes from the source's schema descriptor and cannot apply them, so the pipeline emits OpenCDC-shaped records, not the Debezium envelope (before/after structs, source, op, ts_ms) or its topic naming. Consumers of the Debezium envelope break, and the transforms' own result (an unwrapped row, a renamed field) is not the Debezium envelope either. | Remove the transforms from the Kafka Connect config to get the Debezium-mode pipeline, keep this connector on Kafka Connect, or accept the difference with --accept-gaps. |
| blocking | orders-cdc | `kc.setting_required` | The builtin:kafka destination requires servers, and no key of the Kafka Connect config sets it; the pipeline references ${KC_ORDERS_CDC_DESTINATION_SERVERS} instead. | Set KC_ORDERS_CDC_DESTINATION_SERVERS in the environment (see secrets.env.template), or pass the worker file with --worker if it holds bootstrap.servers. |
| note | orders-cdc | `kc.secret_plaintext` | The input holds at least one secret as a literal value. Where migrate used the setting it wrote a variable reference instead (a dropped setting has no variable), but the input file itself contains the secret. | Fill the variables in secrets.env.template from your secret store, and replace the literal in the Kafka Connect config with a config-provider reference. |
| note | orders-cdc | `kc.default_differs` | plugin.name is absent, so Debezium uses decoderbufs; Conduit decodes with pgoutput only, and decoder-specific differences are not emulated. | Set plugin.name=pgoutput in the Kafka Connect config, or accept the difference. |
| note | orders-cdc | `kc.default_differs` | Kafka Connect does not retry a failed operation by default (errors.retry.timeout=0). Conduit restarts a failed pipeline through pipeline recovery, so a transient failure that stopped the connector may not stop the pipeline. | - |
| note | orders-cdc | `kc.default_differs` | Kafka Connect's default header converter types header values; Conduit carries headers as metadata strings. | - |
