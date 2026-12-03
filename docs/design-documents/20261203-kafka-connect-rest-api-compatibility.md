# Kafka Connect REST API compatibility

## Summary

Add an opt-in listener that speaks the subset of the Kafka Connect REST API that Strimzi
`KafkaConnector` resources, the Kafka Connect Terraform provider and Kafka UI call, so those tools
keep working when the runtime behind them is Conduit. The listener is a control-plane adapter. It
translates a Connect request into calls on the existing orchestrator and lifecycle, and translates the
connector config into a pipeline with the `conduit migrate kafka-connect` rules. It adds nothing to
the data path and changes no ack, position or checkpoint code.

The design is bounded by one rule from `CLAUDE.md`: `migrate` never silently drops config it cannot
translate. A request whose translation has a blocking finding is refused with a coded error that
carries the compatibility report; it is never accepted and run as something else.

Two findings from the real-software check change the scope:

1. **Strimzi needs an image, not only an API.** The operator starts the Connect pod with
   `/opt/kafka/kafka_connect_run.sh` and probes `GET /health` on port 8083. A REST listener alone does
   not make `KafkaConnector` work; a Conduit image with that script does (KR-4).
2. **`DELETE /connectors/{name}` does not mean the same thing.** Kafka Connect keeps the offsets of a
   deleted connector, so a connector re-created under the same name resumes. Deleting a Conduit
   pipeline deletes its position, so a re-created connector would re-snapshot and silently duplicate.
   That is a duplicate gap under the October rules, so v1 fails closed on `DELETE` until offsets are
   retained (KR-5).

Recommended MVP: 19 method-and-path pairs (list below), off by default, loopback by default, on a separate port.
Roadmap: v0.23 "Drop-in", "Kafka Connect REST API compatibility". Estimate: 36.5 agent-days over six
PRs; the MVP (KR-1 to KR-3) is 18.0.

## Context

### What exists

- `conduit migrate kafka-connect` (`pkg/kcmigrate`) already accepts a REST create body as input
  (`--format rest-export`, `migrate.Request.Inputs`), classifies the connector class
  (`rules.Engine.Classify`), and reports an unsupported class as `kc.connector_class_unsupported`
  (`pkg/kcmigrate/codes.go`). `migrate.Run` returns pipeline YAML and a report, and never writes outside
  its `Result`. The REST adapter can call it as a library.
- The orchestrator exposes `Create`, `Update`, `Start`, `Stop` and `Delete`
  (`pkg/orchestrator/pipelines.go`). `Update` is refused while a run is starting, live or in recovery
  backoff (`pipeline.ErrPipelineRunning`, under the lifecycle admission lock), and refused for pipelines
  not provisioned by the API (`orchestrator.immutable_provisioned_by_config`).
- The Conduit HTTP API listens on `127.0.0.1:8080` and the gRPC API on `127.0.0.1:8084`. A non-loopback
  bind requires `api.token` or `api.token-file`; the token is a Bearer token
  (`docs/operations/api-hardening.md`). The API enforces Origin, Host and `Content-Type` rules that were
  written for browsers.
- Pipeline statuses are `running`, `system_stopped`, `user_stopped`, `degraded` and `recovering`
  (`pkg/pipeline/instance.go`).

### What the three clients call

All of this was read from source at the stated version, not from memory.

| Client | Version read | Calls |
| --- | --- | --- |
| Strimzi operator (`KafkaConnectApiImpl`, `AbstractConnectOperator`, `KafkaConnectCluster`) | 1.3.1 | `POST /connectors` (body `{"name","config","initial_state"}`), `PUT /connectors/{n}/config`, `GET /connectors/{n}`, `GET /connectors/{n}/config`, `GET /connectors/{n}/status`, `PUT /connectors/{n}/pause`, `PUT .../resume`, `PUT .../stop`, `POST .../restart?includeTasks=&onlyFailed=`, `POST .../tasks/{i}/restart`, `GET .../topics`, `GET .../offsets`, `PATCH .../offsets`, `DELETE .../offsets`, `DELETE /connectors/{n}`, `GET /connectors`, `GET /connector-plugins`, `GET /admin/loggers`, `PUT /admin/loggers/{l}?scope=cluster`. Pod: command `/opt/kafka/kafka_connect_run.sh`, port 8083, liveness and readiness `GET /health`, config at `/opt/kafka/custom-config/kafka-connect.properties`. Plain `http://`, no auth header. |
| Kafka Connect Terraform provider (`Mongey/terraform-provider-kafka-connect`, through `ricardo-ch/go-kafka-connect/v3`) | master, pushed 2026-11-18 | `POST /connectors`, `PUT /connectors/{n}/config`, `DELETE /connectors/{n}`, `GET /connectors/{n}`, `GET .../config`, `GET .../status`, `POST .../restart`, `PUT .../pause`, `PUT .../resume`, `GET .../tasks`, `GET .../tasks/{i}/status`, `POST .../tasks/{i}/restart`. With `sync=true` it polls `GET /connectors/{n}` until 200 (create, update) or 404 (delete), and polls status for `PAUSED`. Basic auth is supported by the client library. |
| Kafka UI (`provectus/kafka-ui`, `kafka-connect-api.yaml`; `kafbat/kafka-ui` is the maintained fork, pushed 2026-12-01) | master (provectus last pushed 2024-07-26) | `GET /connectors`, `POST /connectors`, `GET/DELETE /connectors/{n}`, `GET/PUT .../config`, `GET .../status`, `POST .../restart`, `PUT .../pause`, `PUT .../resume`, `GET .../tasks`, `GET .../topics`, `GET .../tasks/{i}/status`, `POST .../tasks/{i}/restart`, `GET /connector-plugins`, plugin config validate. |

One property decides the response design. Strimzi builds the desired config (`tasks.max`,
`connector.class`, the user's keys) and compares it with `GET /connectors/{n}/config`
(`AbstractConnectOperator`, around line 456: "the actual which comes from Connect API includes
`tasks.max`, `connector.class`, `connector.plugin.version` (if set) and `name`"). A config that comes
back different from what was sent makes the operator PUT again on every reconcile. So **the adapter must
return the config it was given, verbatim, plus `name`.** The translated pipeline is a separate thing.

### Real request and response pairs

Captured on 2026-12-03 from a real Kafka Connect, and kept here because they are the contract the
adapter is tested against (KR-1 turns them into committed goldens).

Environment: Docker network of my own; `apache/kafka:4.2.0` broker (KRaft); worker image
`connect-debezium:3.2` (Kafka Connect **4.0.0**, `GET /` returned
`{"version":"4.0.0","commit":"985bc99521dd22bb","kafka_cluster_id":"..."}`, Debezium **3.2.4.Final**),
distributed mode; MySQL 8.0.46. Command: `docker run -d --name dsg-connect --network dsg-net -p 127.0.0.1::8083 ... connect-debezium:3.2`
with `CONNECT_PLUGIN_PATH` restricted to the MySQL and file plugins (the full plugin set was OOM-killed on
this 8 GB Docker VM). Requests were sent with `curl -i`; `Date` and `Server` headers are dropped below.

```text
> POST /connectors   {"name":"dbz-mysql","config":{"connector.class":"io.debezium.connector.mysql.MySqlConnector","tasks.max":"1", ... }}
HTTP/1.1 201 Created
Location: http://localhost:60843/connectors/dbz-mysql
{"name":"dbz-mysql","config":{ ...the keys sent..., "name":"dbz-mysql"},"tasks":[],"type":"source"}

> POST /connectors   (same name again)
HTTP/1.1 409 Conflict
{"error_code":409,"message":"Connector dbz-mysql already exists"}

> GET /connectors/dbz-mysql
200  {"name":"dbz-mysql","config":{...},"tasks":[{"connector":"dbz-mysql","task":0}],"type":"source"}

> GET /connectors/dbz-mysql/status
200  {"name":"dbz-mysql","connector":{"state":"RUNNING","worker_id":"192.168.16.4:8083"},
      "tasks":[{"id":0,"state":"RUNNING","worker_id":"192.168.16.4:8083"}],"type":"source"}

> GET /connectors/dbz-mysql/config        200  the config map, flat, with "name" added; passwords in clear
> GET /connectors/dbz-mysql/tasks         200  [{"id":{"connector":"dbz-mysql","task":0},"config":{... "task.class":...}}]
> GET /connectors/dbz-mysql/topics        200  {"dbz-mysql":{"topics":["dbserver1","dbserver1.inventory.customers"]}}
> GET /connectors?expand=status           200  {"dbz-mysql":{"status":{"name":...,"connector":{...},"tasks":[],"type":"source"}}}

> PUT /connectors/dbz-mysql/pause         202 Accepted, empty body
> GET /connectors/dbz-mysql/status        connector.state PAUSED, tasks[0].state still RUNNING (eventually consistent)
> PUT /connectors/dbz-mysql/resume        202 Accepted, empty body
> POST /connectors/dbz-mysql/restart?includeTasks=true&onlyFailed=false
HTTP/1.1 202 Accepted
{"name":"dbz-mysql","connector":{"state":"RESTARTING","worker_id":"..."},"tasks":[{"id":0,"state":"RESTARTING",...}],"type":"source"}
> POST /connectors/dbz-mysql/restart      204 No Content (no includeTasks: connector only)
> POST /connectors/dbz-mysql/tasks/0/restart   204 No Content

> PUT /connectors/file-sink/config  {...}   201 Created, Location header, body as POST   (name not seen before)
> PUT /connectors/file-sink/config  {...}   200 OK, same body shape                       (name exists; also on a changed tasks.max)
> PUT /connectors/file-sink/stop            204 No Content
> GET /connectors/file-sink/status          connector.state STOPPED, tasks still listed RUNNING right after
> DELETE /connectors/file-sink              204 No Content
> DELETE /connectors/file-sink              404  {"error_code":404,"message":"Connector file-sink not found"}
> GET /connectors/nope/status               404  {"error_code":404,"message":"No status found for connector nope"}
> PUT /connectors/zzz/pause                 404  {"error_code":404,"message":"Unknown connector zzz"}

> POST /connectors  {"name":"bad","config":{}}
HTTP/1.1 400   {"error_code":400,"message":"Connector config {name=bad} contains no connector type"}
> POST /connectors  {"name":"bad","config":{"connector.class":"io.debezium.connector.mysql.MySqlConnector"}}
HTTP/1.1 400   {"error_code":400,"message":"Connector configuration is invalid and contains the following 4 error(s):\nThe 'topic.prefix' value is invalid: A value is required\n...\nYou can also find the above list of errors at the endpoint `/connector-plugins/{connectorType}/config/validate`"}
> POST /connectors  {"name":"dbz-mysql","config":{"connector.class":"x"}}
HTTP/1.1 500   {"error_code":500,"message":"Failed to find any class that implements Connector and which name matches x, available connectors are: PluginDesc{...}, ..."}
```

What the pairs establish, each seen on the real worker:

- Responses use the envelope `{"error_code": <http status>, "message": "..."}`. An unknown class is a
  **500**, not a 4xx, and the class check runs **before** the duplicate-name check (the same name with a
  bad class gave 500, not 409).
- `POST` returns 201, `PUT .../config` returns 201 on create and 200 on update; pause and resume return
  202; stop and delete return 204; `restart` returns 202 with a body only when `includeTasks` or
  `onlyFailed` is in the query, otherwise 204.
- State changes are eventually consistent: after `pause` the connector reports `PAUSED` while its task
  still reports `RUNNING`. Clients (Strimzi, the Terraform provider) poll and retry for this reason, and
  Strimzi retries `409` with backoff (`withBackoff`, `BackOff(200, 2, 10)`).
- `GET .../config` returns secrets in clear. A config that uses a config provider
  (`${file:...}`) comes back unresolved.
- A connector name with a space and a slash (`in valid/name`) was accepted with 201.
- `Content-Type: application/json` is what clients send; the worker returns it too.

Not run, so **UNVERIFIED** against a live worker: the `GET /health` response body (taken from Strimzi's
probe at `KafkaConnectCluster.java:572`, which needs only a 2xx), `GET/PATCH/DELETE .../offsets` on a
stopped connector (Strimzi 1.3.1 calls them; `GET .../offsets` was run, see the offset-import design),
`GET /admin/loggers` response shape past its first entries, the plugin-config-validate shape past its
first lines, and whether Kafka UI's generated client tolerates extra fields in an error body (the
generated models were not run).

## Constraints

- Control plane only. No change to ack, position, checkpoint, state or shutdown code; invariants 1 to 5
  and 7 are untouched. Invariant 3 is engaged by `DELETE` (below).
- Never a privileged integration for one broker vendor; the adapter serves whatever the `migrate` rules
  can translate, and no more.
- Errors are API: every refusal has a stable code, the failing config path and a suggested fix. The
  Connect envelope has only `error_code` and `message`, so the extra fields ride beside them.
- `--json` for every new CLI surface: the only CLI surface is a flag pair on `conduit run`.
- No clustering primitives: no membership, no leader election, no worker rebalance emulation. The
  adapter reports itself as a single worker.
- No speculative generality: no endpoint is added because Connect has it. Each one in the MVP is called
  by a client in the table above.
- The `/connectors` path layout, the status states and the response shapes are the compatibility
  contract; changing one after release is a breaking change with the usual deprecation window.

## Decision

### Where the API lives

A second HTTP listener, off by default: `--api.kafka-connect.address` (for example `:8083`). It is a new
package, `pkg/kcrest`, wired from `pkg/conduit` next to the existing API servers. It does not share the
main API port.

- It is **not** mounted under the main API. The main API's Origin, Host and content-type rules were
  written for browsers, the paths would sit beside Conduit's own `/v1/pipelines`, and one auth policy
  would have to serve two kinds of client.
- Default bind is loopback. A non-loopback address requires `api.token` or `api.token-file`, the same
  startup refusal as the main API (coded `kc.rest.insecure_bind`).
- Auth accepts `Authorization: Bearer <token>` and HTTP Basic with any user name and the token as the
  password. Basic exists because the Terraform client library and Kafka UI send it (Kafka UI's connect
  cluster config takes a user name and password). Strimzi sends neither; its in-cluster call is
  unauthenticated. For Strimzi the supported protection is the one Strimzi documents for its own Connect
  pods, a NetworkPolicy, plus loopback or pod-local binding. This is stated in the runbook, not hidden.
- The listener serves `GET /health` and `GET /` without auth (the pod probe cannot send a token),
  exactly like `/healthz` on the main API. `/` returns
  `{"version":"<conduit version>","commit":"<sha>","kafka_cluster_id":"conduit"}`.

### Mapping

| Connect | Conduit | Notes |
| --- | --- | --- |
| connector | one pipeline, ID `kc-<slug of name>`, created through the orchestrator as `ProvisionTypeAPI` | The deterministic ID makes create idempotent across a crash (see failure modes). |
| `config` | translated by `migrate.Run` (`rest-export` input) into a source or destination connector plus processors | Blocking finding: refused (below). Approximated entry: accepted and reported. |
| `tasks.max` | echoed verbatim; Conduit runs one source or one destination per pipeline, so `tasks` has **one** entry | If `tasks.max` > 1 the report carries the `kc.tasks_max_reduced` note and the response has a `Warning: 199 conduit "kc.tasks_max_reduced"` header. |
| `connector.state` | pipeline status: `running` to `RUNNING`; `recovering` to `RESTARTING`; `degraded` and `system_stopped` to `FAILED` with the error as `trace`; `user_stopped` to `PAUSED` or `STOPPED` as last requested | The adapter records which of pause or stop was requested, because Conduit has one graceful stop. |
| `PUT pause` / `stop` | `orchestrator.Stop(id, force=false)` | Graceful: drains in-flight records and checkpoints (invariant 7). Differs from Connect, where `pause` keeps tasks assigned and `stop` releases them. |
| `PUT resume` | `orchestrator.Start(id)` | Resumes from the stored position. |
| `POST restart` | `Stop` then `Start` under one admission step; `onlyFailed` restarts only when status is `FAILED` | `includeTasks=false` restarts the same single unit; the 202 body is returned when either query flag is present. |
| `PUT .../config` on an existing connector | `Update` of a stopped pipeline | If the pipeline is running the adapter stops it, updates, and starts it again only if it was running; `pipeline.ErrPipelineRunning` while a run is starting or in recovery becomes `409`, which Strimzi retries. |
| `GET /connector-plugins` | the built-in connector specifications | Lists only classes `migrate` can translate, so that "listed" means "accepted". |
| `GET /connectors/{n}/topics` | the topics the translated pipeline reads or writes | Derived from the translated config. |
| `DELETE` | pipeline delete | Refused in v1; see below. |
| `offsets` (GET, PATCH, DELETE) | not in the MVP | `501`, code `kc.rest.not_implemented`. Offset read and write are the offset-import design (`20261203-migrate-offset-import-mysql-and-other-outputs.md`). |

The adapter keeps one record per connector in the Conduit database under the prefix `kcrest/v1/`: the
config exactly as received, the pipeline ID, the requested state, and the creation time. It is the source
of truth for `GET .../config` and the desired state, and for nothing the engine reads.

### Unsupported classes and blocked translations

`POST /connectors` and `PUT .../config` run `rules.Engine.Classify` first.

- Class not supported: **400**, `{"error_code":400,"message":"Failed to find any class that implements Connector and which name matches <class>, available connectors are: ...", "conduit_code":"kc.connector_class_unsupported","config_path":"connector.class","suggestion":"..."}`.
  The message keeps Connect's wording so a script that matches on it still works; the status is 400,
  not Connect's 500, because 500 tells a client to retry. This is a deliberate divergence.
- Class supported but the report has a blocking finding: **400**, `conduit_code`
  `kc.rest.translation_blocked`, with the blocking notes (code, config path, suggested fix) in a
  `report` field. No pipeline is created. There is no accept-gaps path through REST in v1 (see Open
  decisions); a user who wants to accept a gap runs `conduit migrate kafka-connect --accept-gaps` and
  provisions the result.
- Approximated entries: **201 or 200**; the report is stored and served at
  `GET /conduit/connectors/{name}/report` (outside the Connect path space), and the response carries a
  `Warning: 199 conduit "kc.translation_approximated"` header.
- A literal secret (a password, key or token as a plain value rather than a config-provider reference):
  **400**, `kc.rest.literal_secret`, unless `--api.kafka-connect.allow-literal-secrets` is set, in which
  case the record is stored encrypted (see `20261016-secrets-at-rest.md`) and `GET .../config` returns it
  as Connect does. The refusal names the key and the config-provider form to use instead.
- Name Conduit cannot use as a pipeline name: `kc.rest.name_invalid`, 400.

### `DELETE`

Kafka Connect leaves the offsets of a deleted connector in `connect-offsets`; a connector re-created
under the same name resumes. A Conduit pipeline delete removes the connector's position and, for Postgres
with `logrepl.autoCleanup`, its slot. A Terraform `destroy` followed by `apply`, or a Strimzi CR deleted and
re-applied, would therefore re-snapshot and deliver every row again with no error.

v1 fails closed. `DELETE /connectors/{name}` on a connector whose pipeline holds a position returns
**409**, `kc.rest.delete_discards_offsets`, naming the connector, with the suggested fix
`retry with X-Conduit-Discard-Offsets: true, or enable retained offsets`. A connector that never ran (no
position) is deleted normally with 204. With the header, the delete proceeds and the response carries a
`Warning` header. This is not a "documented limitation": the unsafe path is a loudly named opt-in, and
the default stops. The consequence is stated plainly: **Strimzi and Terraform cannot delete a connector
that has run, in v1**, because neither can send the header.

KR-5 removes the limitation. `DELETE` then stops the pipeline, moves its position to a retained-offsets
record keyed by connector name and by a fingerprint of the source identity (for Postgres the database
and slot name, for MySQL the server UUID), and deletes the pipeline. A later create with the same name
and the same source identity restores the position; the same name with a different identity is refused
with `kc.rest.retained_offsets_mismatch` until the record is removed with
`DELETE /conduit/retained-offsets/{name}`. Retention has a configured limit (default 14 days), the same
shape as Kafka's `offsets.retention.minutes`; an expired record is deleted and reported once at startup.

### MVP endpoint subset

Each endpoint below is called by at least one client in the table above.

1. `GET /`, `GET /health`
2. `GET /connector-plugins`
3. `GET /connectors`, `GET /connectors?expand=status`, `GET /connectors?expand=info`
4. `POST /connectors`
5. `GET /connectors/{n}`, `GET .../config`, `PUT .../config`
6. `GET .../status`
7. `GET .../tasks`, `GET .../tasks/{i}/status`
8. `GET .../topics`
9. `PUT .../pause`, `PUT .../resume`, `PUT .../stop`
10. `POST .../restart`, `POST .../tasks/{i}/restart`
11. `DELETE /connectors/{n}` (guarded as above)
12. `GET /admin/loggers` returns `{}` with 200. Strimzi calls it when it reconciles logging; what it
    does with an empty map is UNVERIFIED, so KR-4's Strimzi test settles it.

Deferred, each with a coded `501`: `offsets` (GET, PATCH, DELETE), `PUT /connector-plugins/{class}/config/validate`,
`PUT /admin/loggers/{l}`, `PUT .../topics/reset`. Kafka UI's create form
uses `validate`; it is the first thing after the MVP (KR-6), because it can run the same classification
without creating a pipeline.

### Error codes (`kc.rest.*`)

`insecure_bind`, `not_implemented`, `name_invalid`, `translation_blocked`, `literal_secret`,
`delete_discards_offsets`, `retained_offsets_mismatch`, `conflict_retry` (409 while a run is starting or
recovering), `store_unavailable`. `kc.connector_class_unsupported` is reused unchanged. Each is
registered with `conduiterr.Register`, listed in `llms.txt` and the generated docs, and mapped to a
gRPC code the way the other `migrate.*` codes are.

## Alternatives considered

- **Conduit's own API only; the clients get adapters.** Terraform and Kafka UI are not ours, and Strimzi
  has no extension point for a different REST dialect. Lost: the point of the item is that nobody changes
  their tooling.
- **Mount the Connect paths on the main API port.** One listener, no new flag. Lost: the main API's
  browser-oriented Origin, Host and content-type enforcement would have to be bypassed per path, `/health`
  and `/` would need an unauthenticated exemption that the main API deliberately does not give most
  paths, and a bug in the compat surface would sit on the port that can create arbitrary pipelines.
- **Emulate a Connect worker fully: distributed mode, internal topics, rebalance, `connect-offsets`.**
  Maximum fidelity. Lost: it needs membership and leader-election primitives the project has ruled out
  ("distribution lives in the scheduling layer"), and it would store position in Kafka for a runtime
  whose positions live in its own database.
- **Run a real Kafka Connect worker and proxy to it.** Zero translation risk. Lost: it is Kafka Connect,
  with the JVM, the license surface and the broker coupling this project exists to remove.
- **Accept any class and run what it can.** Lost: it is the silent drop `CLAUDE.md` forbids.

## Failure-mode analysis

| What happens | Behaviour | Test |
| --- | --- | --- |
| Crash between creating the pipeline and writing the `kcrest` record | The pipeline ID is deterministic. On the next `POST` or `PUT .../config` for that name the adapter sees a pipeline with no record and finishes the create. At startup, a `kc-` pipeline with no record is logged and left alone. | kill -9 between the two steps; re-issue the create; one pipeline, one record |
| Crash between writing the record and updating the pipeline (config change) | The record carries a `generation`; the pipeline carries the generation it was built from (in the description field). A mismatch at startup re-applies the update. | kill -9 injected in `PUT .../config` |
| Duplicate `POST` | `409` as Connect does; Strimzi retries with backoff and then reads the connector. | differential test against the captured pair |
| Two writers (`PUT .../config` and `pause`) | The orchestrator admission lock serialises; the loser gets `409 kc.rest.conflict_retry`. | concurrent test, race detector |
| Config differs from what was sent on read | Cannot happen: `GET .../config` serves the stored original. | golden |
| Pause reported while the pipeline is still draining | Same eventual consistency Connect shows; status is `PAUSED` only after the pipeline is `user_stopped`. | golden: poll to `PAUSED` |
| `restart` during recovery backoff | `409 kc.rest.conflict_retry`; the pipeline's own recovery proceeds. | test |
| Translation blocked mid-update | The old pipeline and record are untouched; the update is validated before the pipeline is stopped. | test: blocked update leaves the running pipeline running |
| Delete of a connector with a position | `409 kc.rest.delete_discards_offsets` (v1); retained offsets (KR-5). | test; KR-5 adds the recreate-resumes chaos test |
| Database unavailable | `503 kc.rest.store_unavailable`; no partial state, because the record write is the last step of create. | fault injection |
| Listener bound to a LAN address with no token | Startup refusal `kc.rest.insecure_bind`. | test |
| Client sends a literal secret | `400 kc.rest.literal_secret` (default). | test |
| Request body very large or malformed JSON | 400 with `error_code`, bounded body size, no panic. | fuzz target |

Existing behaviour on the touched path, listed because the review has to read it: `orchestrator.Update`
already refuses a running pipeline and a config-provisioned pipeline, and the adapter never bypasses
either; `Stop(force=false)` already drains and checkpoints; `Start` already resumes from the stored
position. The adapter calls these and changes none of them. A pipeline created through the adapter is an
ordinary API pipeline: `conduit pipelines ls` shows it, and the web UI can stop it, which the adapter then
reports as `PAUSED` or `STOPPED` from the pipeline status, not from its own memory.

## Upgrade and rollback

- Off by default. Nothing changes for an installation that does not set `--api.kafka-connect.address`.
- The `kcrest/v1/` record is versioned. A reader that sees a higher version refuses to serve that
  connector (`kc.rest.store_version_unsupported`) instead of guessing.
- Rollback: unset the flag. Pipelines created through the adapter stay ordinary pipelines and keep
  running; the records are inert. Re-enabling the flag in a later version reads them again.
- Compatibility policy: the paths, status strings and response shapes in this document are the contract.
  Adding a field is allowed (clients ignore it, for the ones read here). Removing or renaming one follows
  announce, warn, remove over two minor versions.
- The Strimzi image (KR-4) is a separate artifact with its own tag; it does not change the main image.

## Observability

- Metrics on the existing registry: `conduit_kcrest_requests_total{route,method,code}`,
  `conduit_kcrest_request_seconds{route}`, `conduit_kcrest_translation_blocked_total{class,code}`,
  `conduit_kcrest_literal_secret_refused_total`, `conduit_kcrest_delete_refused_total`.
- Structured log line per mutating request with the connector name, pipeline ID, route and outcome code.
  Config values are never logged; the log hygiene test the other connectors use is reused.
- `GET /conduit/connectors/{name}/report` serves the stored compatibility report; `conduit pipelines
  describe` shows the connector name and the record generation.
- Runbook `docs/operations/kafka-connect-rest-api.md`: symptom, diagnosis and remediation for each
  `kc.rest.*` code, and the Strimzi `NotReady` and Terraform "timeout on deleting connector sync" cases.

## Test plan

1. **Golden contract tests** (`tests/kcrest/golden`): the pairs in this document, captured by a harness
   against `connect-debezium:3.2` and committed with the worker version in the file header. A differential
   test replays the same sequence against Conduit and compares status codes and JSON shapes, ignoring
   `worker_id` and ordering. Where Conduit differs on purpose (unknown class 400 not 500, one task,
   delete guard) the test says so by name.
2. **Strimzi call replay:** a Go client that makes the calls of `KafkaConnectApiImpl` in the order the
   operator makes them (create or PUT, `statusWithBackOff`, state transitions among running, paused and
   stopped, restart with both query flags, topics). Required in CI.
3. **go-kafka-connect high-level client test:** `CreateConnector(sync=true)`, `UpdateConnector`,
   `PauseConnector(sync=true)`, `DeleteConnector(sync=true)` against the listener, the exact path the
   Terraform provider takes.
4. **Strimzi end to end on kind** (nightly, not required): a `KafkaConnect` resource with the KR-4 image
   and a `KafkaConnector` for a translatable class; create, pause, resume, restart, delete. Settles the
   `/admin/loggers` and `/health` UNVERIFIED items. Not in `main`'s required contexts; it is a heavy job
   and path-filtered.
5. **Kafka UI smoke** (manual until a maintained image is pinned): list, create, pause, restart. Settles
   the extra-error-field question.
6. **Chaos:** kill -9 at each step of create, config change and delete (`tests/chaos`); recovery shows
   one pipeline per name, the record and pipeline agree, and the pipeline's position is unchanged.
7. **Properties and fuzz:** request-body fuzz target; a `rapid` property that the stored config round-trips
   byte for byte through create, update and read.
8. **Invariant tests:** a pause or restart under load loses no record (the existing lifecycle chaos suite
   runs with the adapter issuing the stops); `DELETE` guard has a `// guard: kc-delete-keeps-offsets
   tests=TestDeleteRefusesWhenPositionExists` marker and the guardmut gate must kill its removal.

## PR plan, risk tier and effort

Declared tiers use the CODEOWNERS floor: `pkg/kcrest` is not a Tier 1 path; `pkg/connector`,
`pkg/orchestrator` and `pkg/lifecycle` are. KR-1 to KR-4 and KR-6 add code only under new paths and call
the orchestrator without changing it, so they are Tier 2 unless review finds they must touch a Tier 1 path,
in which case the PR is re-declared Tier 1 and re-reviewed. KR-5 touches position storage and is Tier 1.

Effort is in agent-days: build, plus review rounds counted at 0.5 day per round for Tier 2 and Tier 3 and
0.75 for Tier 1 (a round is a fresh-context review plus the fixes it finds). Tier 1 assumes 2 to 4 rounds, as
the process has shown.

| PR | Scope | Tier | Build | Rounds | Review | Total |
| --- | --- | --- | --- | --- | --- | --- |
| KR-1 | Listener, auth, error envelope and codes, `GET /`, `/health`, `/connector-plugins`, `/connectors`, read endpoints, golden harness | 2 | 4.0 | 2 | 1.0 | 5.0 |
| KR-2 | `POST` and `PUT .../config` through `migrate.Run`, `kcrest/v1` store, unsupported and blocked errors, literal-secret refusal, report endpoint | 2 | 6.0 | 3 | 1.5 | 7.5 |
| KR-3 | pause, resume, stop, restart, task restart, state mapping, `409 conflict_retry`, guarded `DELETE` | 2 | 4.0 | 3 | 1.5 | 5.5 |
| KR-4 | Strimzi image with `kafka_connect_run.sh`, `kafka-connect.properties` mapping, kind e2e (nightly) | 3 | 5.0 | 2 | 0.5 | 5.5 |
| KR-5 | Retained offsets on delete, recreate-resumes, retention limit, chaos test | 1 | 6.0 | 4 | 3.0 | 9.0 |
| KR-6 | Terraform and Kafka UI conformance, `validate` endpoint, `llms.txt`, `conduit.io` docs, runbook | 2 | 3.0 | 2 | 1.0 | 4.0 |
| | | | **28.0** | | **8.5** | **36.5** |

The MVP is KR-1 to KR-3 (18.0 agent-days). It serves Terraform and Kafka UI for create, read, update,
pause, resume and restart. It serves Strimzi after KR-4. Delete of a connector that has run needs KR-5.
Ranges: KR-2 could reach 9.5 if the rest-export input needs changes in `kcmigrate`; KR-5 could reach 11.0
at four Tier 1 rounds with a rework of the identity fingerprint.

## Open decisions for DeVaris

1. **`DELETE` semantics (blocks the MVP wording).** Options: (a) discard offsets by default and document
   it; (b) fail closed in v1 and retain offsets in KR-5; (c) retain offsets from the first release,
   folding KR-5 into KR-3. **Recommendation: (b).** (a) is a silent duplicate gap, which the October
   rules do not allow to be resolved by documentation. (c) is correct but moves a Tier 1 PR into the MVP and
   delays it by about nine days. The cost of (b) is that Strimzi cannot delete a connector that has run until
   KR-5, which the release notes must state.
2. **Accept-gaps through REST.** Options: never (recommended), or a request header carrying the named
   codes to accept, mirroring `--accept-codes`. **Recommendation: never in v1.** A REST client cannot read
   the report before it sends the request, and a blanket accept would wave through the notes that state
   silent coercion.
3. **Literal secrets.** Options: refuse by default with an opt-in flag (recommended), accept and store in
   clear, or always refuse. **Recommendation: refuse by default, opt-in stores encrypted.** Terraform
   examples in the wild use literal passwords, so expect support questions; the refusal message names the
   fix.
4. **`tasks.max` greater than 1.** Options: accept with a warning and one task (recommended), or refuse.
   **Recommendation: accept with the `kc.tasks_max_reduced` note.** Refusing breaks Strimzi resources that
   set it by habit for classes that run one task anyway (Debezium does).
5. **Who builds the Strimzi image.** Options: this repo (recommended; the run script is a few lines and
   must track Strimzi's config format), or the Strimzi project. **Recommendation: this repo, Tier 3,
   unsupported on Strimzi versions other than the one the nightly job pins.**
6. **Port 8083 as the documented default.** Recommended, because Strimzi fixes it
   (`REST_API_PORT = 8083`); the flag has no default value, so nothing listens unless the user asks.

## Related

- `20261012-migrate-kafka-connect.md` and `20261014-migrate-kafka-connect-mapping-and-harness.md`: the
  rules, the report and the harness this reuses.
- `20261203-migrate-offset-import-mysql-and-other-outputs.md`: the `offsets` endpoints, deferred here.
- `20261016-secrets-at-rest.md`: encrypted storage for the literal-secret opt-in.
- `docs/operations/api-hardening.md`: the token and bind rules this listener repeats.
- `ROADMAP.md`, v0.23 "Drop-in": "Kafka Connect REST API compatibility".
