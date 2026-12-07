# Kafka Connect migration report

1 connectors, 31 keys: 30 translated, 1 approximated, 0 unsupported, 4 blocking.

## shop-options

- Class: `io.debezium.connector.postgresql.PostgresConnector`
- Role: source
- Pipeline: `pipelines/shop-options.yaml`, written stopped

30 of 31 keys translated with no remark.

| | Key | Location | Code | Reason | Fix |
| --- | --- | --- | --- | --- | --- |
| approximated | `skipped.operations` | connector.json#/config/skipped.operations | `kc.key_approximated` | Debezium skips a TRUNCATE of a captured table. The migrated source does not: debezium.skipped.operations=t only means no truncate events are written, and the source stops at the first TRUNCATE with postgres.source.truncate_refused (from builtin:postgres v0.25.2), because a skipped TRUNCATE leaves the rows it removed in the destination. migrate does not set logrepl.allowTruncateSkip. | Repair the destination and restart, or set logrepl.allowTruncateSkip: true on the source to get Debezium's behaviour (every TRUNCATE is skipped with a warning, and the rows it removed stay downstream). Do that only if the destination can tolerate it. |

## Before you deploy

| | Connector | Code | Difference | Fix |
| --- | --- | --- | --- | --- |
| note | shop-options | `kc.setting_required` | Parts of the source's url are not known to migrate (database.password: a secret, a config-provider reference or a value the operator decides), and migrate never puts a variable into one part of a connection string: Conduit substitutes a variable without encoding it, so a value with '@', '/', '?', a space or a quote would change the host or another part. The whole url is the variable KC_SHOP_OPTIONS_SOURCE_URL. | Set KC_SHOP_OPTIONS_SOURCE_URL to the complete url, `host=postgres.internal.example port=5432 user=postgres password={database.password} dbname=shop search_path=public`, with the placeholders filled in; single-quote every value that has a space, a quote, a backslash or '=' in it and escape ' and \ inside the quotes with a backslash, or the rest of the value is read as another parameter (host=...) (see secrets.env.template). |
| blocking | shop-options | `kc.setting_required` | The Kafka Connect config does not say which Debezium version wrote the topics, and the Debezium output differs between versions (the source block of every event). The pipeline sets debezium.compat to ${KC_SHOP_OPTIONS_DEBEZIUM_COMPAT} on the source and on debezium.encode instead of guessing. | Set KC_SHOP_OPTIONS_DEBEZIUM_COMPAT to 2.6 for Debezium 2.6 up to 3.4, or 3.5 for Debezium 3.5 and later (see the Debezium-compatible output guide), in the environment (see secrets.env.template) and list it in --env.allow. |
| blocking | shop-options | `kc.publication_unverified` | Debezium streams the publication dbz_publication, which may restrict columns (a column list) or rows (a row filter) since Postgres 15, and pgoutput applies that before Conduit sees a row. The pipeline gets its own publication over whole tables, which would not restrict them, so it could publish columns or rows Debezium never wrote. migrate reads no database, so it cannot tell. | Run the cutover, which reads the publication and refuses a column list or a row filter (migrate.kafka_connect.debezium_publication_restricted), or check pg_publication_tables (attnames, rowfilter) yourself and name this code with --accept-gap-code kc.publication_unverified. |
| blocking | shop-options | `kc.resume_unavailable` | Debezium mode has no snapshot, and migrate does not write a pipeline that resumes from Debezium's committed offset, so the pipeline starts at the consistent point of its own new replication slot. Changes committed between the last event Debezium delivered and that point are in neither topic if Debezium is stopped before the pipeline has started. | Start the pipeline while the Kafka Connect connector still runs, wait until Debezium's committed offset has passed the new slot's consistent point, then stop the connector (the overlap handoff, docs/design-documents/20261204-debezium-postgres-cutover-overlap-handoff.md); changes committed in the overlap reach the topics twice. Or keep this connector on Kafka Connect. |
| blocking | shop-options | `kc.setting_required` | The builtin:kafka destination requires servers, and no key of the Kafka Connect config sets it; the pipeline references ${KC_SHOP_OPTIONS_DESTINATION_SERVERS} instead. | Set KC_SHOP_OPTIONS_DESTINATION_SERVERS in the environment (see secrets.env.template), or pass the worker file with --worker if it holds bootstrap.servers. |
| note | shop-options | `kc.secret_plaintext` | The input holds at least one secret as a literal value. Where migrate used the setting it wrote a variable reference instead (a dropped setting has no variable), but the input file itself contains the secret. | Fill the variables in secrets.env.template from your secret store, and replace the literal in the Kafka Connect config with a config-provider reference. |
| note | shop-options | `kc.default_differs` | Kafka Connect does not retry a failed operation by default (errors.retry.timeout=0). Conduit restarts a failed pipeline through pipeline recovery, so a transient failure that stopped the connector may not stop the pipeline. | - |
