# generate only produces plain pipelines

`conduit generate` is a Preview command. Its check that a generated pipeline does what was asked looks at
connector roles and processor kinds. It does not check which field a processor removes or what a filter lets
through, so "remove the ssn field" used to pass with no processor, or with a `field.exclude` on a different
field, and the command exited 0. A list of forbidden words does not fix that: there are always more ways to ask
(synonyms, "per our policy doc", leetspeak, another language).

Until structural verification lands (#3589), `generate` therefore only produces plain connector-to-connector
pipelines. It refuses everything else, prefers false positives, and has no flag to turn the refusal off.

## Symptom

`conduit generate` exits 2 with `generate.sensitive_intent_unsupported`. With `--json`, the error envelope carries
that code, a message, and a suggestion. No file is written. The message either lists the words generate did not
know, or names a processor in the generated pipeline.

## Diagnosis

Check 1, before any provider call (no provider is called). `generate` (Preview) accepts one request shape and
nothing else. It refuses what it does not recognise rather than guessing what it means.

```text
<verb> [all] [<noun>] from <connector> [<name>] to <connector> [<name>]
```

- `<verb>`: copy, move, sync, send, stream, replicate, archive, backup.
- `<noun>`: data, records, rows, events, messages, objects, files, changes.
- `<connector>`: a built-in connector name or an alias of one (postgres, pg, kafka, s3, file, log, generator, ...).
- `<name>`: optional, on either side: `table`, `topic`, `bucket`, `collection`, `index`, `queue`, `file` or `path`
  followed by one identifier (`table orders`, `topic events`, `bucket my_bucket`). The identifier matches
  `[A-Za-z][A-Za-z0-9_.-]*`, contains no digit, and none of its parts (split on `_`, `-`, `.` and camelCase) is a
  protective, quantity or selector word: mask, redact, drop, without, pii, ssn, token, top, first, last, latest, where,
  only, limit, sample, some, few, dozen, ten and the other number words, live, active, new, recent, archived,
  published, test, local, and so on. A bare identifier without the kind word is not a name.

The prompt is normalised (NFKC, case-folded, one trailing full stop ignored), and any non-ASCII or control character
refuses it. A modifier before the noun, a trailing clause, a different word order, "the", "and", commas, or any extra
token is refused. So are all of these, although each only moves data in some reading: "read from postgres and write
to kafka", "copy customers from postgres to s3", "send one record from file to kafka", "copy rows from postgres to s3
as json". The message lists the tokens that did not fit.

Why a fixed shape and not a word list. A list of known words has to admit nouns and adjectives, and an adjective is a
selector: "copy archived customers", "copy live customers", "copy test records", "copy new rows" all look like plain
copies and select a subset. A number or quantity is the same ("send 10 rows", "the first 5", "top 100", "a dozen"),
and so is a name with an instruction in it (`table top_10_orders`, `table orders_where_status_open`). generate applies
none of these, so it would copy everything while the request said otherwise. The shape has no open vocabulary: the
only free token is the identifier, which is checked as above. A false refusal costs one rephrased request. A false
pass copies data the user asked to leave out, or leaks a field they asked to protect.

Check 2, after generation. If the generated pipeline contains any processor other than `builtin:unwrap.debezium`,
`builtin:unwrap.kafkaconnect`, `builtin:unwrap.opencdc`, `builtin:json.encode`, `builtin:json.decode`,
`builtin:avro.encode` and `builtin:avro.decode`, it is refused and not written. That covers every `field.*`,
`filter`, `base64.*`, `webhook.http`, `openai.*`, JavaScript and standalone (WASM) processor. Bare names such as
`json.encode` are rewritten to the `builtin:` form first, because at run time an unprefixed name resolves to a
standalone plugin before a builtin. An allowed processor with a `condition` or any `field` setting is refused, and
so is any `dead-letter-queue` block in the reply, `builtin:log` included: a window of size 0 turns every rejected
record into an ack and writes it into Conduit's own log. The written pipeline always uses the engine's default
dead-letter queue.

Connector settings are a minimal allowlist, per built-in connector and role: connection and location keys only.
`file`: `path`. `postgres`: `url`, `tables` (source) or `table` (destination). `kafka`: `servers`, `topics` or
`topic`, `saslMechanism`, `tls.enabled`, and `saslUsername`/`saslPassword` as `${ENV}` references. `s3`:
`aws.bucket`, `aws.region`, `prefix`, `aws.accessKeyId`/`aws.secretAccessKey` as `${ENV}` references, and, on the
destination, `format: json` (it is required and writes each whole record as one JSON line). `log` and `generator`:
none, so the generator only produces its default shape. Everything else is refused: every `sdk.*` setting
(`sdk.record.format` rewrites each record, `sdk.schema.*` re-encodes it), delivery settings (`acks: none` reports
success before the broker has the record), batching, retries and compression, anything that picks which records
are read (`snapshotMode`, `groupID`, `readFromBeginning`, offsets), record format, key and partitioning settings,
the log destination's templates, the postgres `debezium.*` settings, any unlisted key, any value containing a
template (`{{ ... }}`), and a plain-text credential. `recordsUnchanged` is only ever true for a pipeline that
passed all of this.

A pipeline whose source and destination name the same resource (same kafka topic on the same servers, same
postgres url and table, same file path, same s3 bucket with one prefix inside the other) is refused with
`generate.self_loop`: it would read what it writes. Spellings are normalised before comparing (kafka broker lists
and default ports, `postgresql://`, key/value connection strings and default port, a source with `tables: "*"`
on the same database, `public.` and case in table names, relative paths, `~`,
`$HOME` and symlinks, a leading `/` in an s3 prefix), and a kafka or postgres destination with no `topic` or
`table` counts as the source's, because it writes each record back to the topic or table it came from. File paths
are compared without case on darwin and windows, whose default file systems are case-insensitive. Not caught: a
host written as an IP address, a postgres connection string whose `sslrootcert` file is missing (it cannot be
parsed, so the raw text is compared), and a postgres url with no database name (it is not matched against the
default database, `/<user>`). Name a different table, topic, path or bucket for the destination.

Two notes on locations. A `file` source `path` can be any local file, and a model reply could point it at a file you
did not mean to send; read the written `path` before you deploy. A `file` destination pointed at an existing file
without a trailing newline truncates it to its last newline in connector v0.13.0
(`ConduitIO/conduit-connector-file#139`); point it at a new file.

Every successful run says what happened to the records. The text output prints it, and `--json` carries
`result.recordsUnchanged` and `result.notice`: "Every record is copied unchanged. No masking, filtering or
transformation was applied, and generate cannot add or verify one." With a format processor the notice names it
and says no field was masked, removed or filtered. If a generated pipeline is not what you meant, this is the line
that says protection was not added.

"Drop duplicates", "only orders over 100", "copy archived customers from postgres to s3" and "summarize each record"
are refused. A refusal costs you one
hand-written processor. A false pass would put a field you asked to protect into the destination.

## Remediation

1. Rephrase the request in the accepted shape, for example "copy all records from postgres table orders to s3
   bucket my_bucket", and generate it.
2. Add the processor you need by hand. To remove a field, add a `field.exclude` processor for both
   `.Payload.After.<field>` and `.Payload.Before.<field>` (the before image is what update and delete records
   carry). To filter rows, add a `filter` processor.
3. Run `conduit pipelines validate <file>`, then inspect a few records from a test run before deploying.

The refusals are removed when generate can verify, from the generated pipeline, that the field a request names is
the field a processor removes.
