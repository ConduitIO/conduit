# Kafka Connect migration report

2 connectors, 22 keys: 17 translated, 0 approximated, 5 unsupported, 12 blocking.

## worker.properties

- Role: worker
- Pipeline: none written

9 of 13 keys translated with no remark.

| | Key | Location | Code | Reason | Fix |
| --- | --- | --- | --- | --- | --- |
| blocking | `key.converter` | worker.properties:30:1 | `kc.key_unsupported` | This converter is not translated by this version of migrate; connectors inheriting it would write a different key format. | Keep the connectors that inherit this converter on Kafka Connect until migrate translates it. |
| blocking | `value.converter` | worker.properties:31:1 | `kc.key_unsupported` | This converter is not translated by this version of migrate; connectors inheriting it would write a different value format. | Keep the connectors that inherit this converter on Kafka Connect until migrate translates it. |
| unsupported | `key.converter.schemas.enable` | worker.properties:34:1 | `kc.key_unsupported` | A converter setting; the converter itself is reported on its own key. | None beyond the converter entry. |
| unsupported | `value.converter.schemas.enable` | worker.properties:35:1 | `kc.key_unsupported` | A converter setting; the converter itself is reported on its own key. | None beyond the converter entry. |

## inventory-connector

- Class: `io.debezium.connector.postgresql.PostgresConnector`
- Role: source
- Pipeline: `pipelines/inventory-connector.yaml`, written stopped

8 of 9 keys translated with no remark.

| | Key | Location | Code | Reason | Fix |
| --- | --- | --- | --- | --- | --- |
| blocking | `schema.include.list` | connector.json#/config/schema.include.list | `kc.debezium_mode_refused` | Schema selection folds into the source's tables list only when a literal table.include.list is also set; alone it cannot be expressed. | List the tables explicitly in table.include.list (schema.table), or keep this connector on Kafka Connect. |

## Before you deploy

| | Connector | Code | Difference | Fix |
| --- | --- | --- | --- | --- |
| note | inventory-connector | `kc.setting_required` | Parts of the source's url are not known to migrate (database.password: a secret, a config-provider reference or a value the operator decides), and migrate never puts a variable into one part of a connection string: Conduit substitutes a variable without encoding it, so a value with '@', '/', '?', a space or a quote would change the host or another part. The whole url is the variable KC_INVENTORY_CONNECTOR_SOURCE_URL. | Set KC_INVENTORY_CONNECTOR_SOURCE_URL to the complete url, `host=postgres.internal.example port=5432 user=postgres password={database.password} dbname=postgres`, with the placeholders filled in; single-quote every value that has a space, a quote, a backslash or '=' in it and escape ' and \ inside the quotes with a backslash, or the rest of the value is read as another parameter (host=...) (see secrets.env.template). |
| blocking | inventory-connector | `kc.setting_required` | The Kafka Connect config does not say which Debezium version wrote the topics, and the Debezium output differs between versions (the source block of every event). The pipeline sets debezium.compat to ${KC_INVENTORY_CONNECTOR_DEBEZIUM_COMPAT} on the source and on debezium.encode instead of guessing. | Set KC_INVENTORY_CONNECTOR_DEBEZIUM_COMPAT to 2.6 for Debezium 2.6 up to 3.4, or 3.5 for Debezium 3.5 and later (see the Debezium-compatible output guide), in the environment (see secrets.env.template) and list it in --env.allow. |
| blocking | inventory-connector | `kc.setting_required` | The config does not set extended.headers.enabled, whose default depends on the Debezium version (true from 3.3, false before), and the encoder writes the four __debezium.context.* headers only when it is true. The encoder sets debezium.extended.headers.enabled to ${KC_INVENTORY_CONNECTOR_DEBEZIUM_EXTENDED_HEADERS} instead of guessing. | Set KC_INVENTORY_CONNECTOR_DEBEZIUM_EXTENDED_HEADERS to true if the Debezium that wrote the topics is 3.3 or later, otherwise false, in the environment (see secrets.env.template) and list it in --env.allow. |
| blocking | inventory-connector | `kc.setting_required` | The connector does not set key.converter, so Kafka Connect used the worker's or its own default, which migrate cannot see. debezium.encode writes the Confluent AvroConverter's bytes unless told otherwise, so the encoder sets key.converter to ${KC_INVENTORY_CONNECTOR_KEY_CONVERTER} instead of leaving that default. | Set KC_INVENTORY_CONNECTOR_KEY_CONVERTER to json for the JsonConverter or avro for the Confluent AvroConverter (avro needs `--schema-registry.type confluent` when you run Conduit), in the environment (see secrets.env.template) and list it in --env.allow, or pass the worker file with --worker. |
| blocking | inventory-connector | `kc.publication_unverified` | Debezium streams the publication dbz_publication, which may restrict columns (a column list) or rows (a row filter) since Postgres 15, and pgoutput applies that before Conduit sees a row. The pipeline gets its own publication over whole tables, which would not restrict them, so it could publish columns or rows Debezium never wrote. migrate reads no database, so it cannot tell. | Run the cutover, which reads the publication and refuses a column list or a row filter (migrate.kafka_connect.debezium_publication_restricted), or check pg_publication_tables (attnames, rowfilter) yourself and name this code with --accept-gap-code kc.publication_unverified. |
| blocking | inventory-connector | `kc.resume_unavailable` | Debezium mode has no snapshot, and migrate does not write a pipeline that resumes from Debezium's committed offset, so the pipeline starts at the consistent point of its own new replication slot. Changes committed between the last event Debezium delivered and that point are in neither topic if Debezium is stopped before the pipeline has started. | Start the pipeline while the Kafka Connect connector still runs, wait until Debezium's committed offset has passed the new slot's consistent point, then stop the connector (the overlap handoff, docs/design-documents/20261204-debezium-postgres-cutover-overlap-handoff.md); changes committed in the overlap reach the topics twice. Or keep this connector on Kafka Connect. |
| blocking | inventory-connector | `kc.setting_required` | The connector does not set value.converter, so Kafka Connect used the worker's or its own default, which migrate cannot see. debezium.encode writes the Confluent AvroConverter's bytes unless told otherwise, so the encoder sets value.converter to ${KC_INVENTORY_CONNECTOR_VALUE_CONVERTER} instead of leaving that default. | Set KC_INVENTORY_CONNECTOR_VALUE_CONVERTER to json for the JsonConverter or avro for the Confluent AvroConverter (avro needs `--schema-registry.type confluent` when you run Conduit), in the environment (see secrets.env.template) and list it in --env.allow, or pass the worker file with --worker. |
| blocking | inventory-connector | `kc.setting_required` | The builtin:postgres source requires tables, and no key of the Kafka Connect config sets it; the pipeline references ${KC_INVENTORY_CONNECTOR_SOURCE_TABLES} instead. | Set KC_INVENTORY_CONNECTOR_SOURCE_TABLES in the environment (see secrets.env.template). |
| note | inventory-connector | `kc.secret_plaintext` | The input holds at least one secret as a literal value. Where migrate used the setting it wrote a variable reference instead (a dropped setting has no variable), but the input file itself contains the secret. | Fill the variables in secrets.env.template from your secret store, and replace the literal in the Kafka Connect config with a config-provider reference. |
| blocking | inventory-connector | `kc.default_differs` | plugin.name is absent, so Debezium uses decoderbufs. The Debezium-compatible output is verified against Debezium reading pgoutput; decoderbufs delivers some values differently (unchanged TOAST columns, some types), so the bytes are not shown to match. | Set plugin.name=pgoutput on the Kafka Connect connector and compare its output first, or keep this connector on Kafka Connect. |
| blocking | inventory-connector | `kc.default_differs` | table.include.list is absent, so Debezium reads every table of every non-system schema (or of the schemas a schema.include.list or schema.exclude.list selects). The builtin:postgres source has no equivalent: its tables "*" reads only the public schema's tables. migrate does not write tables. | Set table.include.list to the tables to read, as schema.table entries in one schema (one Kafka Connect connector per schema), then re-run. |
| note | inventory-connector | `kc.default_differs` | Kafka Connect does not retry a failed operation by default (errors.retry.timeout=0). Conduit restarts a failed pipeline through pipeline recovery, so a transient failure that stopped the connector may not stop the pipeline. | - |
