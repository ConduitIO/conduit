# Kafka Connect migration report

1 connectors, 19 keys: 16 translated, 2 approximated, 1 unsupported, 5 blocking.

## shop-cdc

- Class: `io.debezium.connector.postgresql.PostgresConnector`
- Role: source
- Pipeline: `pipelines/shop-cdc.yaml`, written stopped

16 of 19 keys translated with no remark.

| | Key | Location | Code | Reason | Fix |
| --- | --- | --- | --- | --- | --- |
| approximated | `slot.name` | connector.json#/config/slot.name | `kc.key_approximated` | The pipeline gets its own replication slot, logrepl.slotName `conduit_&lt;connector name>_&lt;hash>` (never Debezium's, and never one another migrated pipeline uses), so rollback stays possible and the overlap handoff has two slots; Debezium's slot is not reused. | - |
| approximated | `publication.name` | connector.json#/config/publication.name | `kc.key_approximated` | The pipeline gets its own publication, logrepl.publicationName `conduit_&lt;connector name>_&lt;hash>` (never one another migrated pipeline uses); Debezium's publication is not reused. | - |
| blocking | `publication.autocreate.mode` | connector.json#/config/publication.autocreate.mode | `kc.debezium_mode_refused` | Debezium streams the publication named by publication.name, and uses it as it finds it when it exists (always with disabled). Since Postgres 15 such a publication can carry a column list or a row filter, which pgoutput applies before Conduit sees a row. The pipeline gets its own publication over the whole tables, so it would publish columns and rows the connector's publication left out, and migrate cannot read the publication offline. | Check the publication Debezium uses (pg_publication_tables, pg_publication_rel) for column lists and row filters. If it has none, name this code with --accept-gap-code. Otherwise keep this connector on Kafka Connect. |

## Before you deploy

| | Connector | Code | Difference | Fix |
| --- | --- | --- | --- | --- |
| note | shop-cdc | `kc.setting_required` | Parts of the source's url are not known to migrate (database.password: a secret, a config-provider reference or a value the operator decides), and migrate never puts a variable into one part of a connection string: Conduit substitutes a variable without encoding it, so a value with '@', '/', '?', a space or a quote would change the host or another part. The whole url is the variable KC_SHOP_CDC_SOURCE_URL. | Set KC_SHOP_CDC_SOURCE_URL to the complete url, `host=postgres.internal.example port=5432 user=postgres password={database.password} dbname=shop search_path=public`, with the placeholders filled in; single-quote every value that has a space, a quote, a backslash or '=' in it and escape ' and \ inside the quotes with a backslash, or the rest of the value is read as another parameter (host=...) (see secrets.env.template). |
| blocking | shop-cdc | `kc.setting_required` | The Kafka Connect config does not say which Debezium version wrote the topics, and the Debezium output differs between versions (the source block of every event). The pipeline sets debezium.compat to ${KC_SHOP_CDC_DEBEZIUM_COMPAT} on the source and on debezium.encode instead of guessing. | Set KC_SHOP_CDC_DEBEZIUM_COMPAT to 2.6 for Debezium 2.6 up to 3.4, or 3.5 for Debezium 3.5 and later (see the Debezium-compatible output guide), in the environment (see secrets.env.template) and list it in --env.allow. |
| blocking | shop-cdc | `kc.setting_required` | The config does not set extended.headers.enabled, whose default depends on the Debezium version (true from 3.3, false before), and the encoder writes the four __debezium.context.* headers only when it is true. The encoder sets debezium.extended.headers.enabled to ${KC_SHOP_CDC_DEBEZIUM_EXTENDED_HEADERS} instead of guessing. | Set KC_SHOP_CDC_DEBEZIUM_EXTENDED_HEADERS to true if the Debezium that wrote the topics is 3.3 or later, otherwise false, in the environment (see secrets.env.template) and list it in --env.allow. |
| blocking | shop-cdc | `kc.resume_unavailable` | Debezium mode has no snapshot, and migrate does not write a pipeline that resumes from Debezium's committed offset, so the pipeline starts at the consistent point of its own new replication slot. Changes committed between the last event Debezium delivered and that point are in neither topic if Debezium is stopped before the pipeline has started. | Start the pipeline while the Kafka Connect connector still runs, wait until Debezium's committed offset has passed the new slot's consistent point, then stop the connector (the overlap handoff, docs/design-documents/20261204-debezium-postgres-cutover-overlap-handoff.md); changes committed in the overlap reach the topics twice. Or keep this connector on Kafka Connect. |
| blocking | shop-cdc | `kc.setting_required` | The builtin:kafka destination requires servers, and no key of the Kafka Connect config sets it; the pipeline references ${KC_SHOP_CDC_DESTINATION_SERVERS} instead. | Set KC_SHOP_CDC_DESTINATION_SERVERS in the environment (see secrets.env.template), or pass the worker file with --worker if it holds bootstrap.servers. |
| note | shop-cdc | `kc.secret_plaintext` | The input holds at least one secret as a literal value. Where migrate used the setting it wrote a variable reference instead (a dropped setting has no variable), but the input file itself contains the secret. | Fill the variables in secrets.env.template from your secret store, and replace the literal in the Kafka Connect config with a config-provider reference. |
| note | shop-cdc | `kc.default_differs` | Kafka Connect does not retry a failed operation by default (errors.retry.timeout=0). Conduit restarts a failed pipeline through pipeline recovery, so a transient failure that stopped the connector may not stop the pipeline. | - |
