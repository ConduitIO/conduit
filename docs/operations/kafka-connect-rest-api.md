# Kafka Connect REST API compatibility

Conduit can serve the part of the Kafka Connect REST API that the Kafka Connect Terraform provider and Kafka UI
call, so those tools keep working when the runtime behind them is Conduit. The design is
[`20261203-kafka-connect-rest-api-compatibility.md`](../design-documents/20261203-kafka-connect-rest-api-compatibility.md).

This page covers what is served in this release and what to do when a call is refused. The endpoints Conduit does
not serve are listed under _Not served_.

Strimzi `KafkaConnector` resources are **not** supported yet. Strimzi reconciles a `KafkaConnector` only against a
`KafkaConnect` cluster it deploys itself, which needs a container image that is a later part of this feature.

## Turn it on

The listener is off by default. It never shares the HTTP API's port.

```sh
conduit run --api.kafka-connect.address 127.0.0.1:8083
```

| Setting | Meaning |
| --- | --- |
| `api.kafka-connect.address` | Where the listener serves. Empty (the default) serves nothing. `8083` is the port Strimzi and most tools expect. |
| `api.kafka-connect.delete-mode` | `refuse` (default) or `soft`; see _Deleting a connector_. |
| `api.token`, `api.token-file` | The same token as the other APIs. A non-loopback address needs one. |

Credentials are `Authorization: Bearer <token>`, or HTTP Basic with any user name and the token as the password
(the Terraform client library and Kafka UI send Basic). `GET /` and `GET /health` need no credentials, because a
pod probe cannot send a token. With no token configured, the listener accepts any client, which is only allowed on a
loopback address.

The listener applies the HTTP API's Host and Origin checks: on a loopback bind a request whose `Host` is not a
loopback name (DNS rebinding) or that carries a browser `Origin` is refused with `403` and `api.host_forbidden` or
`api.origin_forbidden`, before any credential is considered. Use `api.http.allowed-hosts` to allow another host name
behind a local proxy. The HTTP API's `Content-Type` rule is not applied, because Strimzi sends pause, resume and
restart with no body.

Secrets are not returned. A config value under a secret key (a name ending in `password`, `secret`, `token`, `key`
and the like, the same list `conduit kc lint` and `kc diff` use) or holding a credential (a URL with `user:password@`)
is shown as `[hidden]` in `GET /connectors/{name}`, `/config`, `/tasks` and `expand=info`. A config-provider
reference such as `${file:/secrets/db:password}` is a pointer, not a secret, and is returned as it was sent.

## Served in this release

`GET /`, `GET /health`, `GET /connector-plugins` (the connector classes `conduit migrate kafka-connect` has rules
for; a class that is listed is not a class a create accepts, see "Creating and changing a connector"), `GET /connectors`
(with `expand=status` and `expand=info`), and for one connector `GET /connectors/{name}`, `/config`, `/status`,
`/tasks`, `/tasks/{id}/status` and `/topics`.

Errors use Kafka Connect's body, `{"error_code": 404, "message": "..."}`. Refusals made by Conduit add
`conduit_code`, `config_path` and `suggestion` beside them.

A connector has exactly one task: Conduit runs one source or one destination per pipeline.

## Creating and changing a connector

`POST /connectors` and `PUT /connectors/{name}/config` translate the connector config with the rules of
`conduit migrate kafka-connect` and, only when the translation has no blocking finding, create or update one pipeline,
`kc-<name>` (the name lowercased, runs of other characters as one dash). No real connector class translates without
one today; see below. The response shapes and status codes are Kafka Connect's: `201` with a `Location` header for
a create (a `PUT` of an unknown name creates), `200` for an update, `409` for a `POST` of a name that exists.
`GET .../config` returns the config exactly as it was sent, plus `name`.

A request is **refused, never accepted and run as something else**:

- the class is not one `GET /connector-plugins` lists: `400`, `kc.connector_class_unsupported` (Kafka Connect answers
  `500`; `400` is deliberate, since a `500` tells a client to retry);
- the translation has a blocking finding that no header accepts: `400`, `kc.rest.translation_blocked`. The first three
  findings are in the error `message` itself (Terraform and Kafka UI show only that), and every finding (code, config
  path, reason, fix, and whether a header accepts it) is in `report`. There is no blanket accept through REST; run
  `conduit migrate kafka-connect --accept-gaps` and provision the result for a finding no header accepts;
- the translation is blocked only by findings that can be accepted by naming their code, and the request did not name
  them all: `400`, `kc.rest.gap_acceptance_required`. See _Accepting named gaps_ below;
- the `Conduit-Accept-Gap-Codes` header holds a code that accepts nothing, an empty code, or a value that is too long:
  `400`, `kc.rest.accept_gap_code_invalid`;
- a secret key holds a plain value: `400`, `kc.rest.literal_secret`.

**No real connector class is accepted without naming its gaps.** A create succeeds only when migrate translates the
config with no blocking finding left that the request does not accept, and every class `GET /connector-plugins` lists
carries one. Without the `Conduit-Accept-Gap-Codes` header each is refused, with `kc.rest.translation_blocked` or, for
a class whose gaps can all be accepted by name, `kc.rest.gap_acceptance_required` (a config with a plain secret meets
`kc.rest.literal_secret` first). With the header, only the JDBC sink can be created today, by naming
`kc.default_differs` (and `kc.delivery_semantics_differ` for an upsert); every other class carries a finding no code
accepts:

| Class | Blocked by, whatever the config says |
| --- | --- |
| `io.debezium.connector.postgresql.PostgresConnector` | the findings of its migration: the output it writes, where the pipeline starts, the Debezium version |
| `io.debezium.connector.mysql.MySqlConnector` | `kc.output_shape_differs`: NULL and DECIMAL values are coerced |
| `io.confluent.connect.jdbc.JdbcSourceConnector` | `kc.output_shape_differs`: the pipeline writes OpenCDC records, not the connector's flat rows |
| `io.confluent.connect.jdbc.JdbcSinkConnector` | `kc.default_differs`, `kc.delivery_semantics_differ`: how a tombstone, a key change and `pk.mode=none` are written; every combination of its modes is refused |
| `io.confluent.connect.elasticsearch.ElasticsearchSinkConnector` | `kc.setting_required`: the cluster version, which no Kafka Connect key states |
| `io.confluent.connect.s3.S3SinkConnector` | `kc.output_shape_differs`: object names and layout |
| `org.apache.kafka.connect.mirror.MirrorSourceConnector` | `kc.offsets_not_migrated`, `kc.output_shape_differs` |

`TestCreate_NoRealClassIsAcceptedToday` pins the answer without the header and `TestCreate_GapAcceptanceByClass`
with it; when a class changes, the tests and this table change together. Run `conduit migrate kafka-connect` on the
same config to see the same findings as a report, and `--accept-gaps` to write the pipeline.

### Accepting named gaps

Some blocking findings are gaps an operator can decide to live with: the pipeline runs, and one stated thing differs
from Kafka Connect (the JDBC sink's `kc.default_differs`, a Debezium Postgres pipeline that starts at its own
replication slot, `kc.resume_unavailable`). `conduit migrate kafka-connect` accepts such a finding with
`--accept-gaps --accept-gap-code <code>`. Over REST the same decision is made by one request header:

```text
Conduit-Accept-Gap-Codes: kc.default_differs,kc.delivery_semantics_differ
```

- It applies to `POST /connectors` and `PUT /connectors/{name}/config`. A stock Kafka Connect client does not send it.
- Only the codes it names are accepted. A finding that no code accepts (`kc.setting_required`, `kc.key_unsupported`
  and most others) still refuses the request with `kc.rest.translation_blocked`, whatever the header says: there is
  no blanket accept over REST. Naming a code accepts only the findings that need that named acceptance, not another
  finding that happens to share the code.
- The codes are the ones `--accept-gap-code` takes and that `--accept-gaps` alone does not accept:
  `kc.smt_unsupported`, `kc.smt_class_unverified`, `kc.smt_converter_default`, `kc.smt_debezium_output`,
  `kc.debezium_mode_refused`, `kc.publication_unverified`, `kc.output_shape_differs`, `kc.resume_unavailable`,
  `kc.offsets_not_migrated`, `kc.default_differs`, `kc.delivery_semantics_differ`, `kc.write_method_differs` and
  `kc.document_id_differs`. Naming a code the config does not need is ignored; naming one that is not in this list is
  `400` `kc.rest.accept_gap_code_invalid`.
- Without the header, or with some of the codes, a blocked create answers `400` `kc.rest.gap_acceptance_required` when
  the named codes would be enough. `report` lists each finding that is left with `acceptable` and the exact header for
  it (`accept_header`); the body's `accept_header` is the one header that accepts them all. Read each reason first:
  accepting a code means the pipeline does what the reason says. When any finding left cannot be accepted by name the
  answer is `400` `kc.rest.translation_blocked`, `unacceptable_codes` lists those codes, and the config has to change.
- A `400` `kc.rest.gap_acceptance_required` is not retryable: the same request gets the same answer. Resend with the
  header, or change the config. `409` is kept for real conflicts: Connect's "already exists" and `kc.rest.conflict_retry`.
- An accepted create is audited three ways: a `WARN` log line with the connector, pipeline and `accepted_gap_codes`; the
  pipeline's description ends with `Gaps accepted over REST by Conduit-Accept-Gap-Codes: <codes>.`; and `GET
  /conduit/connectors/{name}/report` lists the gaps in `acceptedGaps`. The response carries `Warning: 199 conduit
  "kc.gaps_accepted"`.
- The acceptance belongs to the config it was given with, and to the findings it was given for. The same config sent
  again with no header (what Strimzi and Terraform do on every reconcile) keeps the stored acceptance and changes
  nothing, but only while the translation holds no finding the stored acceptance does not cover: the record stores each
  accepted finding's fingerprint (code, config path, reason), not just its code. After a rule upgrade that adds a
  finding sharing an accepted code, or for a record written before findings were stored (codes only), the request is
  refused with `400` `kc.rest.gap_reacceptance_required`, listing the findings to read and the header that accepts them.
  A changed config has to name its codes again, and a different list of codes for the same config is a new generation
  of the connector. At start, a stored acceptance that does not cover its translation is logged and the pipeline is
  not updated.

An update of a running connector is one atomic change: the pipeline is stopped and waited for (in-flight records
drained, positions durably checkpointed), the new config is imported in one store transaction while the lifecycle
refuses every start of that pipeline, and the pipeline is started again. A start from the HTTP API or the CLI during
the change is refused, so no run is ever built from a half-applied config. An update of a stopped connector leaves it
stopped. An update the translation refuses touches nothing.

`GET .../config` shows a secret as `[hidden]`, and a `PUT` that sends `[hidden]` back means "leave it as it is": the
stored value is kept. A write is refused when it carries a value a read would hide (`kc.rest.literal_secret`), so a
read followed by a write can never store the placeholder. A `[hidden]` with nothing stored to keep is refused with
`kc.rest.hidden_value`.

`GET /conduit/connectors/{name}/report` serves the compatibility report stored with the connector. A request that is
accepted with approximated entries carries a `Warning: 199 conduit "kc.translation_approximated"` header, and
`tasks.max` above 1 carries `kc.tasks_max_reduced` (a connector runs one task).

## Pause, resume, stop, restart

`PUT .../pause` and `.../stop` stop the pipeline gracefully and wait for it: when they answer, in-flight records are
drained and the positions are durably checkpointed.
Conduit has one graceful stop, so the two differ only in what the status reports (`PAUSED` or `STOPPED`; a stopped
connector lists no tasks). In Kafka Connect, pause keeps tasks assigned and stop releases them. `PUT .../resume`
starts the pipeline from its stored position. `POST .../restart` and `.../tasks/0/restart` stop and start it again;
with `includeTasks` or `onlyFailed` in the query it answers `202` with the status, otherwise `204`. A connector that
was paused or stopped is not started by a restart. Restarting a pipeline in recovery backoff answers `409`
`kc.rest.conflict_retry`: its own recovery proceeds. State changes are reported from the pipeline, so a pipeline
stopped from the web UI shows as `STOPPED`.

## Deleting a connector

Kafka Connect keeps the offsets of a deleted connector, so a connector created again under the same name resumes.
Deleting a Conduit pipeline deletes its position, so a connector created again would read its source from the start
and deliver every row again, with no error. Nothing here does that unless the caller says so.

`--api.kafka-connect.delete-mode` picks what `DELETE /connectors/{name}` does to a connector whose pipeline holds a
position. A connector that never ran is deleted normally (`204`) in both modes. A connector whose pipeline is running
counts as holding a position, because a young connector can show none and hold one a moment later; and a position
that appears between that check and the delete is found after the pipeline has stopped, while every start of it is
refused (the lifecycle's mutation mark is held from that last look through the delete of every connector, in one store
transaction), and keeps the delete from happening.

| Mode | `DELETE` of a connector that has run |
| --- | --- |
| `refuse` (default) | `409` `kc.rest.delete_discards_offsets`. Nothing is stopped or deleted; the pipeline keeps running. |
| `soft` | Stops the pipeline gracefully, keeps the pipeline and its position, hides the connector (`404` on every read), answers `204`. |

Either mode takes the header `X-Conduit-Discard-Offsets: true`, which deletes the pipeline and its position (the
answer carries `Warning: 299 conduit "offsets discarded"`).

**Strimzi and Terraform cannot delete a connector that has run in `refuse` mode**, because neither can send the
header. For Strimzi it is worse than a failed call: a `KafkaConnector` has no finalizer, so deleting the resource
removes it from Kubernetes at once, the operator's reconcile keeps sending `DELETE` and getting `409`, and the
pipeline keeps running and delivering with no resource describing it. No data is lost or duplicated, but the intent
(stop it) is not carried out, which is why the refusal is loud: an ERROR log line per refused call,
`conduit_kcrest_delete_refused_total`, and `GET /conduit/connectors?state=orphaned`. Use `soft` for these tools.

In `soft` mode, creating the connector again (`POST` or `PUT .../config`) with an identical config un-deletes it and
starts it from the retained position. A different config answers `409` `kc.rest.retained_offsets_mismatch`, naming
the keys that differ, and starts nothing; send the original config, or `X-Conduit-Discard-Offsets: true`, or
`DELETE /conduit/connectors/{name}/retained`, which discards the old pipeline and position and logs it. A
soft-deleted pipeline is still a pipeline: a Postgres source keeps its replication slot (and, with
`logrepl.autoCleanup` off, retains WAL), a Kafka source keeps its consumer-group seat. Check
`conduit_kcrest_soft_deleted_connectors` and `GET /conduit/connectors?state=deleted`. A soft-deleted connector is
never reaped automatically, and retained offsets never expire, so nothing starts fresh on its own at any age.

## Not served

These exist in Kafka Connect and are deliberately deferred. They answer `501` with `kc.rest.not_implemented`:

- `GET`, `PATCH` and `DELETE /connectors/{name}/offsets`
- `PUT /connector-plugins/{class}/config/validate`
- `GET` and `PUT /admin/loggers` (the Strimzi 1.3.1 operator does not call it)
- `PUT /connectors/{name}/topics/reset`

## Errors

### `kc.rest.connector_class_missing`, `kc.rest.name_invalid`: HTTP 400 or 409

**Symptom.** A create is refused with one of these codes: `400`, or `409` with `kc.rest.name_invalid` when the
pipeline the name maps to already exists.

**Diagnosis.** The config has no `connector.class`; or the name is empty, longer than 100 characters, has no letter
or digit, or maps to a pipeline that belongs to another connector (`A_b` and `a-b` both become `kc-a-b`). The `409`
is the last case: a pipeline `kc-<name>` exists that this connector did not create.

**Remediation.** Set `connector.class` to a class `GET /connector-plugins` lists, or choose a name that differs from
the other connector's by more than case and punctuation.

### `kc.connector_class_unsupported`, `kc.rest.translation_blocked`: HTTP 400

**Symptom.** A create or update is refused and no pipeline was created or changed.

**Diagnosis.** The class has no mapping, or the translation has a blocking finding that no header accepts. The body's
`report` lists each finding with its code, config path, reason, fix and `acceptable`; `unacceptable_codes` lists the
codes no header accepts. The same findings come from `conduit migrate kafka-connect`.

**Remediation.** Fix the config path the finding names, or keep the connector on Kafka Connect.

### `kc.rest.gap_acceptance_required`: HTTP 400

**Symptom.** A create or update is refused with `400` and a `report` whose findings are all `acceptable: true`. No
pipeline was created or changed.

**Diagnosis.** The config translates, with gaps that can be accepted by naming their code, and the
`Conduit-Accept-Gap-Codes` header did not name them all (or was not sent). Each finding says what would differ.

**Remediation.** Read each finding. If the difference is acceptable for this connector, resend the request with the
`accept_header` the body gives. If it is not, change the config or keep the connector on Kafka Connect. A `400` is not
retryable: the same request gets the same answer.

### `kc.rest.gap_reacceptance_required`: HTTP 400

**Symptom.** A `PUT` or `POST` without the `Conduit-Accept-Gap-Codes` header of a config that was accepted before is
refused with `400` and a `report` of findings, each with its `accept_header`. Nothing was created or changed.

**Diagnosis.** The connector's stored acceptance does not cover what the translation holds now: a Conduit upgrade
changed a rule so a finding that shares an accepted code is new, or the record was written before accepted findings
were stored and holds only codes. Applying the stored codes would accept a gap nobody read.

**Remediation.** Read each finding. If the difference is acceptable, resend with the `accept_header` the body gives; the
record then stores the findings. If not, change the config or keep the connector on Kafka Connect.

### `kc.rest.accept_gap_code_invalid`: HTTP 400

**Symptom.** A create or update is refused naming `header Conduit-Accept-Gap-Codes`.

**Diagnosis.** The header holds a code that is not one a request can accept (a typo, or a finding no code accepts), an
empty item (`a,,b`), no code, or a value longer than 1 KiB. A header is never read as "accept nothing" or "accept something
else".

**Remediation.** Use codes from the list in the error's `suggestion`, separated by commas.

### `kc.rest.literal_secret`: HTTP 400

**Symptom.** A create is refused, naming a key such as `config.database.password`.

**Diagnosis.** A secret key holds the secret itself. Conduit does not write it into a pipeline or its database.

**Remediation.** Use a config-provider reference, for example `${file:/path/to/secrets.properties:password}`, and
mount that file where Conduit runs.

### `kc.rest.hidden_value`: HTTP 400

**Symptom.** A create, or an update that adds a key, is refused naming a key such as `config.database.password`.

**Diagnosis.** The value is `[hidden]`, the placeholder a read returns in place of a secret, and no stored value exists
to keep. On an update of an existing key `[hidden]` is accepted and keeps the stored value.

**Remediation.** Send the real value as a config-provider reference, for example
`${file:/path/to/secrets.properties:password}`.

### `kc.rest.delete_discards_offsets`: HTTP 409

**Symptom.** `DELETE` answers `409`; a Terraform `destroy` fails with "timeout on deleting connector sync", or a
deleted Strimzi `KafkaConnector` leaves a pipeline that keeps running.

**Diagnosis.** The connector has run, so its pipeline holds a position, and the listener is in `refuse` mode.
`GET /conduit/connectors?state=orphaned` lists the connectors whose last request was a refused delete.

**Remediation.** To keep the offsets (what Kafka Connect does), start Conduit with
`--api.kafka-connect.delete-mode=soft`. To delete and discard them, repeat the `DELETE` with
`X-Conduit-Discard-Offsets: true`. To stop an orphaned pipeline without deleting it, `PUT .../stop` or
`conduit pipelines stop`.

### `kc.rest.retained_offsets_mismatch`: HTTP 409

**Symptom.** A create is refused after the connector was deleted in `soft` mode; a Strimzi resource shows
`NotReady` with this message.

**Diagnosis.** The retained position belongs to the old config, and this one differs in the keys the message names.

**Remediation.** Send the original config to resume. To start over, `DELETE /conduit/connectors/{name}/retained`
(logged), then create it.

### `kc.rest.conflict_retry`: HTTP 409

**Symptom.** A write is refused with `409` and this code.

**Diagnosis.** Another request for the connector is in progress, or its pipeline is starting or recovering, or a
change of the same pipeline through the HTTP or gRPC API held the pipeline's write lock for more than 5 seconds
(`orchestrator.pipeline_config_busy` on that API; see [orchestrator-write-lock](orchestrator-write-lock.md)).
Nothing was changed by this request.

**Remediation.** Retry; Strimzi and the Terraform client do. If it persists, check `GET /connectors/{name}/status`
and the pipeline's recovery runbook.

### `409` with no `conduit_code`: the connector exists

**Symptom.** `POST /connectors` answers `409` with Kafka Connect's message `Connector <name> already exists`.

**Diagnosis.** A connector of that name exists. This is Kafka Connect's own answer, so it carries no `conduit_code`.

**Remediation.** Use `PUT /connectors/{name}/config` to change it, or pick another name.

### `provisioning.position_reset_refused`: HTTP 409

**Symptom.** A `PUT /connectors/{name}/config` is refused with `409` and this code.

**Diagnosis.** The new config would delete a source connector that holds a stored position (a different source id
or role). The replacement would start with no position and either re-read the source (duplicates) or skip the
records produced since. Nothing was changed: the connector keeps running on its old config, and its position is
intact. There is no opt-in on this path.

**Remediation.** Send a config that keeps the source. To deliberately start over, `DELETE` the connector with the
discard-offsets header (see _Deleting a connector_), then create it. See also
[position-reset-refused](position-reset-refused.md).

### `provisioning.refused_pipeline_not_restarted`: HTTP 503

**Symptom.** A `PUT /connectors/{name}/config` returns `503` with this code, and `GET /connectors/{name}/status`
shows the connector stopped although it was running.

**Diagnosis.** A position appeared after the pre-check (a running source persisted its first ack), so the change was
refused after the connector had been stopped for it, and starting it again on its old config failed. Nothing was
changed and the position is intact. The stored config is one generation ahead of what the connector runs: a `GET`
of the config shows the refused config until the next successful `PUT`.

**Remediation.** `PUT /connectors/{name}/resume` (or `POST .../restart`): it starts from the stored position on its
old config. Then send a config that keeps the source, which replaces the stored one. If the resume fails, the
engine's error is in the Conduit log; fix that first.

### `provisioning.pipeline_stop_failed`: HTTP 409

**Symptom.** A `PUT /connectors/{name}/config` returns `409` with this code and the message "nothing was changed".

**Diagnosis.** The running pipeline could not be stopped for the change, usually because its source had just failed
(for example a broker that cannot be reached). Nothing was imported. Conduit started the pipeline again on its old
config, and the stored config was not advanced, so `GET /connectors/{name}/config` still shows what runs. If starting
it again failed too, the answer is `provisioning.refused_pipeline_not_restarted` (503), above.

**Remediation.** Read the pipeline error from `GET /connectors/{name}/status` or the Conduit log, fix the cause
(a source that cannot connect is often what the new config is meant to fix: `DELETE` and create the connector with it
if the old config can never run), then send the `PUT` again.

### `kc.rest.insecure_bind`: Conduit exits at startup

```text
code: kc.rest.insecure_bind
config path: api.kafka-connect.address
```

**Symptom.** Conduit refuses to start. `api.kafka-connect.address` is `:8083`, `0.0.0.0:8083` or a LAN address, and no
API token is configured.

**Diagnosis.** The listener would serve every connector's config, secrets included, to the network without a
credential.

**Remediation.** Set `api.token-file` (or `CONDUIT_API_TOKEN_FILE`), or bind the listener to `127.0.0.1:8083`. In
Kubernetes, bind to the pod address and restrict the Service with a NetworkPolicy.

### `kc.rest.not_implemented`: HTTP 501

**Symptom.** A tool's call returns `501` with `conduit_code: kc.rest.not_implemented`.

**Diagnosis.** The endpoint exists in Kafka Connect and is not served by this version (see _Not served_).

**Remediation.** Use the Conduit API or CLI for that operation. If the tool cannot work without the endpoint, it
is not supported against Conduit yet; the response names the path.

### `kc.rest.store_unavailable`: HTTP 503

**Symptom.** A read returns `503` with `conduit_code: kc.rest.store_unavailable`.

**Diagnosis.** The Conduit database (the one `db.type` selects) cannot be read. The listener keeps no state outside
it, so nothing is half-written.

**Remediation.** Fix the database; retry. `GET /health` stays `200` because it does not read the database.

### `kc.rest.store_version_unsupported`: HTTP 409

**Symptom.** One connector answers `409` with `conduit_code: kc.rest.store_version_unsupported`; the others work.

**Diagnosis.** That connector's record was written by a newer Conduit than the one running (a rollback after an
upgrade). It is not served rather than guessed at.

**Remediation.** Run the Conduit version that wrote it. The connector's pipeline is an ordinary pipeline and keeps
running either way.

### `api.host_forbidden` and `api.origin_forbidden`: HTTP 403

**Symptom.** A call returns `403` although the token is right.

**Diagnosis.** The request's `Host` header is not a loopback name on a loopback bind, or it carries a browser
`Origin`. A tool reaching Conduit through a name such as `conduit.internal` or a tunnel sends such a `Host`.

**Remediation.** Add the name to `api.http.allowed-hosts`, or bind the listener to a non-loopback address with an API
token, where the token is the protection.

### `api.unauthenticated`: HTTP 401

**Symptom.** Every call except `GET /` and `GET /health` returns `401`.

**Remediation.** Send the API token as a Bearer token, or as the HTTP Basic password with any user name.
