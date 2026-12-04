# Kafka Connect REST API compatibility

Conduit can serve the part of the Kafka Connect REST API that the Kafka Connect Terraform provider and Kafka UI
call, so those tools keep working when the runtime behind them is Conduit. The design is
[`20261203-kafka-connect-rest-api-compatibility.md`](../design-documents/20261203-kafka-connect-rest-api-compatibility.md).

This page covers what is served in this release and what to do when a call is refused. It grows with each part of
the feature; the endpoints for creating, changing, pausing, restarting and deleting connectors are listed under
_Not served yet_ until they ship.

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

`GET /`, `GET /health`, `GET /connector-plugins` (the connector classes `conduit migrate kafka-connect` can
translate; a class that is listed is a class that is accepted), `GET /connectors` (with `expand=status` and
`expand=info`), and for one connector `GET /connectors/{name}`, `/config`, `/status`, `/tasks`,
`/tasks/{id}/status` and `/topics`.

Errors use Kafka Connect's body, `{"error_code": 404, "message": "..."}`. Refusals made by Conduit add
`conduit_code`, `config_path` and `suggestion` beside them.

A connector has exactly one task: Conduit runs one source or one destination per pipeline.

## Not served yet

`POST /connectors`, `PUT /connectors/{name}/config`, pause, resume, stop, restart and `DELETE` are not served in this
release, so no connector can be created through the listener yet. A call to one answers `404` or `405` in Kafka
Connect's error body (`HTTP 404 Not Found`, `HTTP 405 Method Not Allowed`).

These exist in Kafka Connect and are deliberately deferred. They answer `501` with `kc.rest.not_implemented`:

- `GET`, `PATCH` and `DELETE /connectors/{name}/offsets`
- `PUT /connector-plugins/{class}/config/validate`
- `GET` and `PUT /admin/loggers` (the Strimzi 1.3.1 operator does not call it)
- `PUT /connectors/{name}/topics/reset`

## Errors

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

**Diagnosis.** The endpoint exists in Kafka Connect and is not served by this version (see _Not served yet_).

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
