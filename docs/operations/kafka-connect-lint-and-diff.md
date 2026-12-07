# Lint and diff Kafka Connect configs (`conduit kc lint`, `conduit kc diff`)

Both commands are offline and read-only. They need no Conduit server and no Kafka Connect cluster, and they are useful
whether or not you migrate to Conduit. Design:
`docs/design-documents/20261203-kc-lint-and-diff.md`. The three Postgres cutover rules share their predicates with
the cutover preflight (`docs/operations/kafka-connect-cutover-preflight.md`).

Inputs are the ones `conduit migrate kafka-connect` reads: files, directories (their `.json` and `.properties` files) or
`-` for standard input, as a `.properties` file, a connector as the Connect REST API takes or returns it, a bare config
map, or `curl localhost:8083/connectors?expand=info`. Every command supports `--json`; the result is in the envelope's
`result`, the verdict in `ok`.

## Lint

```bash
conduit kc lint connectors/
conduit kc lint --worker connect-distributed.properties connectors/orders.json
conduit kc lint --strict --for-cutover connectors/orders-cdc.json
```

Each finding has a rule code, a severity, the connector, the config path (`/config/<key>`, or `/<key>` in a worker file),
the file and line, a message and a suggested fix. Exit 0 when there is no `error` finding (and, with `--strict`, no
`warning`); exit 2 otherwise or on bad input.

| Rule | Severity | Symptom and fix |
| --- | --- | --- |
| `kc.lint.plaintext_secret` | error | A secret sits in the config as a literal. Use a `${file:...}` or `${env:...}` reference and rotate it. |
| `kc.lint.errors_all_without_dlq` | error | `errors.tolerance=all` on a sink with no DLQ drops failed records. Set `errors.deadletterqueue.topic.name`. |
| `kc.lint.unknown_key` | warning | A key the rule data does not know, usually a typo. |
| `kc.lint.deprecated_key` | warning | A legacy key name. Rename it. |
| `kc.lint.duplicate_key` | warning | A key set twice; the last value wins. |
| `kc.lint.dlq_replication` | warning | DLQ without a replication factor (default 3) or without error context headers. |
| `kc.lint.tasks_max_exceeds_source_limit` | warning | Debezium Postgres and MySQL run one task. |
| `kc.lint.client_override_policy` | warning | The worker's `None` or `Principal` policy rejects this `*.override.*` key. |
| `kc.lint.kip1188_override_risk` | warning, info | See below. |
| `kc.lint.postgres_slot_drop_on_stop` | warning, error with `--for-cutover` | Debezium drops its slot on stop. |
| `kc.lint.postgres_lsn_flush_mode` | warning, error with `--for-cutover` | The connector does not own the confirmed LSN. |
| `kc.lint.postgres_slot_advance_on_start` | warning, error with `--for-cutover` | `offset.mismatch.strategy` `trust_*` or `slot.seek.to.known.offset.on.start=true`: Debezium advances its slot on start. |
| `kc.lint.dbz_event_processing_drops` | warning | `warn` or `skip` drops events that fail processing. |
| `kc.lint.json_schemas_enabled` | info | `JsonConverter` with `schemas.enable=true`. |
| `kc.lint.class_unchecked` | info | The class has no rule data; key-level rules did not run. |
| `kc.lint.migration_blocker` | info | With `--migration-blockers`: what `migrate` would block on. |
| `kc.lint.migration_preview_failed` | warning | The preview behind the rule above failed. |

`--rule CODE` runs only that rule and `--ignore CODE` skips it; both repeat. An unknown code is `kc.lint.rule_unknown`.

### KIP-1188 client override risk

KIP-1188 (<https://cwiki.apache.org/confluence/x/2IkvFg>) adds the `Allowlist` value of
`connector.client.config.override.policy` and its `connector.client.config.override.allowlist` list, proposes making
`Allowlist` the default from Kafka 5.0, and deprecates `Principal`. Give `kc lint` the worker file with `--worker` and it
checks every `producer.override.*`, `consumer.override.*` and `admin.override.*` key against the worker's policy:

- `Allowlist` and the key is not listed: the connector fails validation. The suggestion has the allowlist the connectors
  in the run need.
- `None` or `Principal`: the override is rejected (`kc.lint.client_override_policy`).
- `All` or no worker file: valid today; it fails validation once the default changes unless it is allowlisted (info), or
  it is a security-sensitive override (`sasl.jaas.config`, `security.protocol`, `sasl.mechanism`), which is a warning.
- `Principal` on the worker: deprecated; the equivalent allowlist is
  `sasl.jaas.config,sasl.mechanism,security.protocol`.

Kafka 5.0 has not shipped; the messages state what KIP-1188 says, not what 5.0 does. After `conduit migrate
kafka-connect` the overrides are translated and the risk is gone.

## Diff

```bash
conduit kc diff old/orders.json new/orders.json
conduit kc diff --fail-on identity old/ new/
conduit kc diff --registry-url http://registry:8081 --registry-auth '${REGISTRY_AUTH}' \
    --schema orders-value=schemas/orders.avsc old/ new/
```

The comparison is semantic: key order and `.properties` against JSON do not count, and the last occurrence of a key is the
value compared. Connectors are paired by name (one unmatched pair is a rename). Each change has a class:

- `identity` changes where state or data lives: `name`, `topic.prefix`, `slot.name`, converters. A new slot, consumer
  group, topic or subject restarts from scratch or orphans consumers.
- `behavior` changes what the connector does to records. A key no rule knows is classified here.
- `tuning` has no data effect.
- `secret` is a credential: reported as changed, never printed, not even a digest.

`kc diff` prints a value only for an exact-name allowlist of keys, and only when the value has that key's own shape:
a fixed set for enums (`snapshot.mode`, `errors.tolerance`), digits for counts (`tasks.max`), `true` or `false`, a class
the migration rules know for `connector.class`, and a short lowercase identifier for names (`slot.name`,
`topic.prefix`, `table.include.list`). A token (`sk_live_...`, `ghp_...`, `AKIA...`, a JWT), a URL or a header fails
every shape. Every other key is reported as added, removed or changed with no value, including keys the migration rule
data knows: a prefix such as `transforms.` or `producer.override.` covers keys that hold credentials. The full list is
in the design doc.

Unknown key names are never printed, in `kc lint` or `kc diff`, text, `--json` and MCP. A key name is shown only when
it is, by exact name, a setting the migration rule data knows for the connector's class (or the worker or shared rules),
or an override of a standard Kafka client config such as `producer.override.linger.ms`. Any other key is shown as
`<unknown key #n>` with its file and line; the unknown-key finding still says an unknown key exists there. This covers a
typo, a private key pasted without `\` continuation lines, and a password on a continuation line, which are
indistinguishable by shape. Keys known only through a prefix rule (`transforms.*`, `value.converter.*`) show as
`<unknown key #n>` too. Connector names and classes that would echo input and parser errors are replaced the same way.
Output is the same in `--fail-on` runs.

`--fail-on identity|behavior|any` makes the command a CI check (exit 2); without it a diff is a report and exits 0. The
result also lists the lint findings the change introduced, resolved or left alone.

### Schema compatibility

With `--registry-url`, `kc diff` derives the subjects each version writes (`TopicNameStrategy` only, from literal topic
lists; it says when it cannot), reports subjects that appear or disappear, and checks each `--schema SUBJECT=FILE`
against the subject's latest registered version at the level the registry holds. `.proto` files are Protobuf,
`.schema.json` JSON Schema, anything else Avro.

| Code | Meaning | Fix |
| --- | --- | --- |
| `kc.diff.schema_incompatible` | The registry rejects the schema at the subject's level. | Change the schema, or move to a new subject deliberately. |
| `kc.diff.compatibility_none` | Level `NONE`: nothing is ever rejected, the check proves nothing. | Set a level. |
| `kc.diff.subject_not_registered` | No version to be compatible with. | Set the level before the first registration. |
| `kc.diff.subject_added`, `kc.diff.subject_orphaned` | A subject only the new or only the old version uses. | Move consumers, or keep the topic names. |
| `kc.diff.subjects_underivable` | The config does not determine the subjects, so drift was not assessed. | Name topics literally. |
| `kc.diff.registry_unreachable` | No usable answer (exit 3). Never reported as compatible. | Check the URL and network. |
| `kc.diff.registry_rejected` | 401, 403 or another refusal (exit 3). | Check `--registry-auth` and its permissions. |
| `kc.diff.registry_auth_invalid` | `--registry-auth` is not a `${VAR}` reference to a set variable. | Export the credential and pass its name. |

Only read-only requests are made: `GET` of a subject and its config, and the compatibility evaluation, which registers
nothing. The credential is read from the environment variable named by `--registry-auth` as `user:password` or
`Bearer <token>`. This path has been tested against a stand-in for the registry API, not yet against a live registry.

## MCP

`kc_lint` and `kc_diff` take the same inputs by content. `kc_diff` is config diff only: no registry, no credential.
