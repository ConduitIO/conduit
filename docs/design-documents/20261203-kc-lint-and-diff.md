# `conduit kc lint` and `conduit kc diff`: what v1 implements

## Summary

`conduit kc lint` and `conduit kc diff` were specified in `20261012-migrate-kafka-connect.md` and
`20261014-migrate-kafka-connect-mapping-and-harness.md`. This document does not redesign them. It fixes what the first
implementation does, because three rules in the earlier documents could not be built as written, and it records the
KIP-1188 verification the earlier text called for.

Roadmap item: v0.23, "`conduit kc lint` — lint Kafka Connect configs, including KIP-1188 override risks" and
"`conduit kc diff` — diff connector-config versions and check schema compatibility against the registry".

Risk tier: Tier 1 by path floor. The commands are offline analysis and write nothing, but the new code lives under
`pkg/kcmigrate/`, which CODEOWNERS lists as a Tier 1 path. Nothing here touches record flow, acks, positions, state or
the connector protocol.

## Context

The base design fixes the surface: `kc lint [flags] <input>...` and `kc diff [flags] <old> <new>`, the located-finding
shape, `kc.lint.*` and `kc.diff.*` codes, and the exit-code matrix. The mapping document adds the rule-data fields
`diff:`, `lint:` and `secret:`, which already exist in `pkg/kcmigrate/rules/data`, and specifies the KIP-1188 rule.
Parsing is `pkg/kcmigrate` (properties, JSON, REST export), shared with `migrate`.

What could not be built as written:

- The lint table lists 20 rules. Several name Debezium or JDBC keys and values that rule data does not contain
  (`offset.mismatch.strategy` values `trust_offset` and friends, `slot.seek.to.known.offset.on.start`) or connector
  classes with no rule file (JDBC). A rule that cannot be checked against the rule data would be a guess.
- `--strict` fails on "any finding". With the KIP-1188 rule emitting an info finding for every override key under the
  default policy, that makes `--strict` unusable.
- `kc.lint.migration_blocker` as a default-on rule produced 16 of 22 findings on a small test input.

## Decision

### Scope of this implementation

In: `kc lint`, `kc diff` (config diff, lint delta, subject drift, schema compatibility against a registry), `--json` on
both, `kc_lint` and `kc_diff` MCP tools, golden and table tests, fuzz targets.

Out, each a follow-up that fails with a coded error rather than being silently ignored:

- `kc diff --from-rest` and `old=git:REV:path` inputs. A `git:` argument is an unreadable file
  (`migrate.input_unreadable`). `migrate` has no `--from-rest` yet either, and the two should land together.
- `kc diff --against-pipeline`.
- Lint rules for classes with no rule data (JDBC, Elasticsearch, OpenSearch). They arrive with their rule files.

### Lint rules

All rules read the migration's parsed IR and rule data, so lint and `migrate` cannot disagree about what a key is.
Codes are `kc.lint.<rule>`; every finding has `code`, `severity`, `message`, `connector`, `configPath` (JSON pointer,
`/config/<key>` for a connector, `/<key>` for a worker), `origin` (file, line, column) and `suggestion`.

| Rule | Severity | Detects |
| --- | --- | --- |
| `plaintext_secret` | error | secret-typed key, or a value with URL userinfo or `password=`, that is not a config-provider reference |
| `unknown_key` | warning | key no rule data knows for the class (known classes only) |
| `deprecated_key` | warning | a key rule data marks `aliasOf` another |
| `duplicate_key` | warning | key set twice; the last value wins |
| `errors_all_without_dlq` | error | `errors.tolerance=all` on a sink without a DLQ topic |
| `dlq_replication` | warning | DLQ without replication factor, or without error context headers |
| `tasks_max_exceeds_source_limit` | warning | `tasks.max` above 1 on Debezium Postgres or MySQL |
| `client_override_policy` | warning | override key the worker's `None` or `Principal` policy rejects (KIP-458) |
| `kip1188_override_risk` | warning, or info | see below |
| `postgres_slot_drop_on_stop` | warning; error with `--for-cutover` | `slot.drop.on.stop=true` |
| `postgres_lsn_flush_mode` | warning; error with `--for-cutover` | `lsn.flush.mode` not `connector`, `flush.lsn.source=false` |
| `dbz_event_processing_drops` | warning | `*.failure.handling.mode` of `warn` or `skip` |
| `json_schemas_enabled` | info | `JsonConverter` with `schemas.enable=true` |
| `migration_blocker` | info, opt-in | what `migrate` would block on, with the migrate code; `--migration-blockers` |
| `migration_preview_failed` | warning | the preview behind the rule above failed |
| `class_unchecked` | info | class has no rule data, so key-level rules did not run |

Not implemented, and why: `errors_all_debezium_output` (the migrate report already carries it as an entry),
`postgres_slot_advance_on_start` (its values are not in the rule data and were not verified against Debezium),
`postgres_no_heartbeat` and `postgres_snapshot_never_without_slot` (no rule-data support), `converter_mismatch` (the
"differs in a way that matters" test is not specified), the JDBC and S3 rules (no JDBC rule data; the S3 note is
already a migrate note).

Deviations from the base document: `migration_blocker` is opt-in; `--strict` counts warnings and errors, never info;
`duplicate_key`, `class_unchecked` and `migration_preview_failed` are new. Selecting a rule that does not exist
(`--rule`, `--ignore`) is `kc.lint.rule_unknown`, exit 2, because a typo would otherwise silence nothing and pass.

### KIP-1188

Source: KIP-1188, "New ConnectorClientConfigOverridePolicy with allowlist of configurations",
<https://cwiki.apache.org/confluence/x/2IkvFg>, read on 2026-12-03, page last updated 2025-10-24, JIRA KAFKA-19824.
What the page states, and what the rule uses:

- A new policy `Allowlist` with one setting, `connector.client.config.override.allowlist` (a list, default empty; empty
  means no override is allowed). Set with `connector.client.config.override.policy=Allowlist`.
- It is proposed as the default from the next major release, Kafka 5.0, so connectors that override client configs
  must then set the allowlist.
- `Principal` is deprecated for removal in 5.0; its exact equivalent is the allowlist
  `sasl.jaas.config,sasl.mechanism,security.protocol`.
- Motivation: CVE-2023-25194, CVE-2024-31141, CVE-2025-27818 and CVE-2025-27819, all reached through client overrides.
  `All` and `Principal` are called unsafe; `None` is too restrictive. Before 3.0.0 the default was `None`.

The earlier mapping document also states a release in a Kafka 4.x version. That is not on the KIP page, so neither the
rule nor its messages cite a Kafka release for `Allowlist`; they cite the KIP.

Not verified: Kafka 5.0 has not shipped, so "Allowlist becomes the default" is the KIP's statement, not observed
behavior. Messages say "KIP-1188 makes Allowlist the default from Kafka 5.0", never "Kafka 5.0 does".

`kip1188_override_risk` emits at most one finding per override key (`producer.override.*`, `consumer.override.*`,
`admin.override.*`), chosen by the worker's policy. A worker file is optional; without one the policy is unknown and is
treated as Apache's default, `All`.

| Worker policy | Override key | Finding |
| --- | --- | --- |
| `None` | any | `client_override_policy` warning: rejected at validation |
| `Principal` | not one of the three Principal keys | `client_override_policy` warning: rejected |
| `Principal` | one of the three | `kip1188_override_risk` warning: security-sensitive |
| `Allowlist` | not in the allowlist | `kip1188_override_risk` warning: rejected; suggestion carries the sorted union of the allowlist and every override key in the run |
| `Allowlist` | in the allowlist, one of the three sensitive keys | warning: security-sensitive |
| `All`, or no worker file | one of the three sensitive keys | warning: security-sensitive, and `All` is not the default from 5.0 |
| `All`, or no worker file | any other | info: valid today, fails validation under the Kafka 5.0 default unless allowlisted |
| custom class | any | nothing: a custom policy decides for itself |

Separately, a worker with `Principal` gets one warning on the worker's policy key, with the equivalent allowlist.

### Diff semantics

Inputs are two sides, each a file, directory or `-`. Connectors are paired by name; exactly one unmatched connector on
each side is read as a rename (an identity change of `name`); any other unmatched connector is `added` or `removed`.
A side with no connector is `kc.diff.side_empty`.

The comparison is on the effective config: the last occurrence of a key wins, as in Kafka Connect, and a REST-form
connector's top-level `name` counts as the `name` key, so a `.properties` file and the same connector as JSON are equal.

Each differing key is classified from the rule's `diff:` field: `identity`, `behavior`, `tuning` or `secret`. A key with
no rule is `behavior`, never `tuning`, so a missing classification can only over-report. A key is `secret` when its rule,
its name or either value says so (`lint.IsSecret`, `lint.LooksSecret`). A secret change is reported as changed, with no
value and no digest; an unchanged secret is not listed. Values are printed by allowlist only (see _Printable values_);
every other key is reported as added, removed or changed with no value.

### Printable values

Everything from the input that output could echo is shape-checked, and the default is to print nothing.

Values. `kc diff` prints a value only when the key is on an allowlist matched by exact name and the value matches
that key's own shape (`pkg/kcmigrate/diff/printable.go`): enums are fixed sets (`snapshot.mode`, `errors.tolerance`,
`lsn.flush.mode`, `insert.mode`, ...), counts are `^\d{1,9}$`, booleans are `true` or `false`, `connector.class` is a
class the rule data has a file for, converters are a fixed list, and names (`name`, `slot.name`, `topic.prefix`,
`topics`, `table.include.list`, ...) are lowercase identifiers: words of at most 24 characters joined by `.`, `_` or
`-`, starting with a letter, at most 3 digits per word, at most 100 characters. That grammar excludes `sk_live_...`,
`ghp_...`, `AKIA...`, JWTs, hex digests and base64, and a test asserts it for every entry and a list of tokens. Rule
data, prefix rules, regexes and "the rule data knows this key" never make a value printable: prefixes such as
`transforms.`, `producer.override.` and `driver.` cover keys that hold credentials. A key whose values cannot be given a
shape that excludes tokens is not on the list. Nothing redacts inside a URL; a URL matches no shape. Every other key is
reported as added, removed or changed with no value. Adding a key is a code change with its shape and a test, never a
data change.

Key names. Unknown key names are never printed. A key name is printed only when it is, by exact name, a key the rule
data lists for the connector's class, or for the worker or shared rules (`rules.Engine.ExactKey`,
`ExactWorkerKey`), or an override (`producer.override.`, `consumer.override.`, `admin.override.`) of a standard Kafka
client config from a fixed list (`pkg/kcmigrate/lint/clientconfigs.go`). Prefix and regex rules never count: a name that
only a prefix rule claims is not exact. A name in the rule data came from the rule data, not from the input. There is no
shape heuristic: a private key pasted without `\` continuations turns each base64 line into a key name, and a short
password on a continuation line (`hunter2`) looks like any setting name, and no shape test tells them apart. Every other
key is `<unknown key #n>`, with its file and line (numbers), in findings, `configPath`, messages, suggestions,
`--migration-blockers`, diff changes, `--json` and MCP. The unknown-key finding still says that an unknown key exists at
a file and line. A JSON pointer in an origin keeps only the structural member names (`config`, `info`, `name`, ...) and
a known key; every other segment is `<not shown>`. Parser errors quote member names and values from the input;
`lint.ScrubError` replaces every quoted string and pointer segment that is not a structural member name, and keeps the
code. The migration report's reason and fix texts name the connector and its keys, so for a connector with a
non-printable name or an unknown key they are withheld. Transform aliases are never printed.

Names and classes. A connector name, a class and a transform alias are shape-checked the same way (`lint.DisplayName`,
`lint.ShownClass`, `lint.ShownAlias`): a name outside the shape is shown as `connector in <file>`, a class as `<class not
shown>`. Pairing, renames and the lint delta use the real connector name and real key, held in fields that are never
serialized (`ConnectorKey`, `KeyID`), and sanitise only when rendering, so two connectors that share a display name stay
two connectors. `kc lint` prints no input value.

The result also carries `lint.introduced`, `lint.resolved` and `lint.unchanged`: kc lint run on both sides without the
migration preview, matched on rule, connector and key (a renamed connector's old findings match under its new name).

"Check schema" means three things, all behind `--registry-url`; without it no registry section exists and nothing is
contacted:

1. Subject derivation. For each side, the subjects the connector reads or writes, only when the config determines them:
   sink `topics` (a literal list), or Debezium Postgres or MySQL `topic.prefix` (or legacy
   `database.server.name`) with a literal `schema.table` list in `table.include.list`; a Confluent registry converter
   (Avro, Protobuf or JSON Schema) on the key or value, from the connector or the `--worker` file; and
   `TopicNameStrategy` (`<topic>-key`, `<topic>-value`). Everything else (a regex topic list, a pattern in
   `table.include.list`, a routing transform on a source, a record-name strategy, an unset converter, an unknown
   source class) is `kc.diff.subjects_underivable`, and drift is not asserted for that connector. A routing transform
   does not matter on a sink: it runs after the converter.
2. Drift: `kc.diff.subject_added` and `kc.diff.subject_orphaned`, both warnings.
3. Compatibility. For each `--schema SUBJECT=FILE` (the schema the new version will register; `.proto` is Protobuf,
   `.schema.json` JSON Schema, anything else Avro), the registry is asked whether it is compatible with the subject's
   latest version at the level the registry holds (the subject's, else the global). Incompatible is
   `kc.diff.schema_incompatible` (error, fails the run), with the level and the registry's own messages. Level `NONE` is
   `kc.diff.compatibility_none` (warning) and no verdict is requested, since it cannot fail. A subject with no versions
   is `kc.diff.subject_not_registered` (info). The result lists each subject's registered version and level.

Registry requests are exactly `GET /subjects/{s}/versions/latest`, `GET /config/{s}?defaultToGlobal=true` and `POST
/compatibility/subjects/{s}/versions/latest?verbose=true`, which evaluates and registers nothing. Timeout 10 s, response
capped at 1 MiB, redirects not followed, http and https only, no credentials in the URL. The credential is
`--registry-auth '${VAR}'` naming an environment variable holding `user:password` or `Bearer <token>`; a literal value is
`kc.diff.registry_auth_invalid`, so a credential never sits on a command line. A registry that cannot be reached
(`kc.diff.registry_unreachable`: transport error, timeout, 5xx, redirect) or refuses the credential
(`kc.diff.registry_rejected`: 401, 403, other 4xx) fails the run with exit 3. It is never a pass.

### Output and exit codes

Every command supports `--json`: the family A envelope, `result` being `{lintVersion, summary, findings[], rules[]}` for
lint and `{diffVersion, old, new, failOn, summary, connectors[], lint{introduced,resolved,unchanged}, registry?}` for
diff, `summary` the same counts. Human output uses the shared located-finding layout, `--quiet` and `--no-color`.

| Condition | `kc lint` | `kc diff` |
| --- | --- | --- |
| Success | 0: no error finding (and no warning under `--strict`) | 0: nothing at or above `--fail-on`, no incompatible schema |
| Domain failure | 2 | 2 |
| Bad input or flags | 2 | 2 |
| Dependency unreachable | not applicable | 3: registry unreachable or refusing the credential |
| Internal error | 1 | 1 |

MCP: `kc_lint` takes every CLI flag content-in. `kc_diff` is config diff only, as the mapping document decided: no registry
flags, so the server makes no network request and holds no credential. Both are registered in the catalog, so `llms.txt`
lists them.

### Alternatives

1. Textual diff of the two files (or `git diff`). Simplest, no parsing. Rejected: it reports key order, comments and
   formatting as changes, cannot tell a properties file from the same connector as JSON, cannot classify a change, and
   cannot keep a secret out of the output. The point of `kc diff` is the classification.
2. Fold lint into `migrate kafka-connect` and give it a `--lint-only` flag. One command, no new surface. Rejected: lint
   must work for classes `migrate` does not support and for teams that never migrate, and its findings are about the Kafka
   Connect deployment (override policy, DLQ), not the translation. The two share parsing and rule data instead.
3. Derive subjects by asking the registry for all subjects and matching by topic name. No derivation code. Rejected: it
   needs the registry for drift (the offline case is lost), and matching by name guesses; an unmatched subject would read
   as "orphaned" when the topic list is merely a regex.
4. Make `migration_blocker` default-on, as specified. Rejected after seeing it: it dominates the output for any
   connector, and it only matters to a team that is migrating.

### Failure modes

- Secret in output: `kc diff` fails closed on an exact-name allowlist with a shape per key; key names print only when
  the rule data knows them by exact name; connector names, classes and parser errors are shape-checked (_Printable
  values_); everything else prints no value or a placeholder, in text, `--json`, `--fail-on` output and MCP. Tests plant
  credentials under unknown keys, under keys covered by prefix rules, as key names (a PEM without continuations, a
  short lowercase password such as `hunter2`), as connector names and as token-shaped values of allowlisted keys, and
  assert none reaches any output; the fuzzers plant canaries in the same places, including short lowercase key names.
- Open: a connector name is printed when it is a plain identifier, because a diff must say which connector changed. A
  password used as a connector name would print.
- Malformed or hostile input: parsing is the migration's parser and its input limits (1 MiB, 64 inputs, JSON depth);
  `FuzzLint` and `FuzzDiff` run the whole path.
- Unknown class or key: lint says so (`class_unchecked`, `unknown_key`); diff classifies as `behavior`.
- Registry down, slow, redirecting, answering with a huge or non-API body: coded error, exit 3, no registry section.
- A derivation that is wrong would report false drift or false silence. Derivation answers only for the narrow cases
  above and reports `subjects_underivable` otherwise.
- Rule data wrong (a `diff:` class): a diff is mis-classified, which `--fail-on` could miss. Mitigated by the default and
  by rule-data tests; it is the same data `migrate` is reviewed against.
- Premise not verified against a live server: the Schema Registry request and response shapes are from the Confluent API
  reference and are exercised only against a test server that implements them. They have not been run against Confluent,
  Redpanda or Apicurio. Until they are, the registry check is documented as unverified against a live registry.

### Upgrade, rollback, observability

New commands and tools only; nothing existing changes except an exported `rules.Engine.KeyInfo`/`KnownClass` (read-only),
`migrate.ReadInputs` and `migrate.Preview` (wrappers). Rolling back is removing them. `lintVersion` and `diffVersion` are
1; additive fields keep them, as the mapping document specifies. The commands log nothing and have no metrics: they are
one-shot and offline apart from the registry client, whose failures are coded errors.

## Consequences

- Teams on Kafka Connect get a CI check (`kc lint --strict`, `kc diff --fail-on identity`) with no Conduit runtime.
- The set of lint rules grows with rule data; each connector family's rule file can add `lint:` references and rules.
- The registry check is unverified against a live registry until someone runs it against one.
- `kc diff` cannot yet read a live connector (`--from-rest`) or a git revision.

## Related

- `docs/design-documents/20261012-migrate-kafka-connect.md`, `20261014-migrate-kafka-connect-mapping-and-harness.md`
- `docs/design-documents/20260707-cli-output-conventions.md`, `20260708-mcp-server.md`
- KIP-1188: <https://cwiki.apache.org/confluence/x/2IkvFg>
- Confluent Schema Registry API reference, `/subjects`, `/config`, `/compatibility`
