# HTTP and webhooks on the HTTP family core

## Summary

**Status: Proposed (2026-12-03).** Design only. No code until DeVaris decides the items in _Open decisions_.

Roadmap item (v0.23): "Catalog: HTTP/webhooks on the HTTP family core — a rebuilt source whose response waits for the
ack, plus a destination".

This designs three things in one connector, `http`:

1. **`httpcore`**, the HTTP family core: a small internal package (server wrapper, request authentication, outbound
   client, status classification). It is the first concrete answer to "what is a family core" in the
   [v0.23 catalog plan](20261203-v023-catalog-plan.md) (decision 1): a shared Go package inside the connector's
   repository, used by both halves, with tests of its own. It is not a separate module until a second HTTP-family
   connector (Shopify, GitHub; roadmap v0.26) needs it.
2. A **webhook source** (`mode: webhook`) that answers **2xx only after the record has been durably handled
   downstream** (invariant 1). The HTTP response is the upstream ack, and the sender, not Conduit, is the replay buffer.
3. A rebuilt **destination** with timeouts, bounded retries, `Idempotency-Key`, correct status classification and a
   pinned host.

The existing polling source is kept as `mode: poll`, unchanged and frozen.

The central claim to check in review: **no code path writes a 2xx status before `Source.Ack` for that request's
record, and every path that cannot get an ack answers non-2xx.** Everything else is in service of that sentence.

## Problem

`conduitio-labs/conduit-connector-http` (`@44c9755`, last commit 2026-11-06) has a polling source and a destination, SDK
`v0.14.1`, and no acceptance test. It cannot receive webhooks, and its destination has gaps that matter once the
connector carries data:

- `destination.go:111`: `d.client = &http.Client{}`. No timeout of any kind. A receiver that accepts the connection and
  never answers blocks `Write` forever, which stalls the pipeline with no error.
- `destination.go:183-218` (`sendRequest`): any status below 400 is success, including 3xx after the client's default
  redirect handling, and 202 "accepted, not processed". Any 4xx/5xx is an error with no retry policy and no
  `Retry-After` handling; 429 and 400 are treated alike.
- `destination.go:140-148`: sequential, no batching, returns the index on error. Fine as a prefix contract; no
  idempotency header, so a retry after a response lost in transit double-applies.
- `destination.go:162-181`: the URL is a Go template over the whole record (`.Key`, `.Metadata`, ...). **Record data can
  choose the host.** Pipeline settings come from authenticated API users, but record contents do not.

Bento's `http_server` input, the obvious thing to host instead, shows what a naive "wait for the pipeline" webhook does
(`warpstreamlabs/bento@8dc2941`, `internal/impl/io/input_http_server.go`): it hands the message to the pipeline
(`:617`), and on its own `timeout` while waiting for the result answers **408** (`:641-644`) with the message still in
flight; it builds `&http.Server{Addr: ...}` with no read timeouts (`:402`); and it has no HMAC verification (the file
contains no `hmac`). A 408 from a request that later commits is the case this design has to get right.

## Constraints

- Invariants 1 to 3 and 7. A 2xx is an ack to the sender; an early 2xx is data loss the sender will never retry.
  Shutdown drains in-flight requests, answers them after their acks, then exits; `kill -9` must be recoverable without
  loss (the sender retries every request that got no 2xx).
- At-least-once is the floor. A sender that retries after a lost or late response produces a duplicate by design; the
  design must make duplicates detectable and, within a bounded window, suppressible. It must never trade a drop for a
  duplicate.
- No bespoke DSL. Authentication schemes are an enumerated set of fixed schemes, not a template language.
- Errors are API: stable codes, config path, suggested fix.
- State layer scope (ADR 20261008): dedup with TTL belongs to the state layer, whose prerequisites (arch-v2 default,
  partition claims) have not shipped. This connector cannot use it yet and must not grow its own persistent dedup store.
- "Never mark a connector supported without acceptance tests passing in CI."
- Egress: `pkg/foundation/connegress` confines where **built-in** connectors may connect (its package comment) and
  always refuses cloud metadata endpoints. A standalone connector is outside that process, so the destination carries
  its own check (below).

## Verified premises

Read from source or vendor documentation on 2026-12-03. Nothing was run against a live server.

| # | Premise | Evidence |
| --- | --- | --- |
| H1 | Source contract: `Read` may be called concurrently with `Ack`; `Ack` signals successful processing; after `Teardown` there are no more `Ack` calls; there is no nack. `Open` receives the last processed position. | `ConduitIO/conduit-connector-sdk@b1f581a` `source.go:62-115` |
| H2 | Labs destination: no client timeout, `>= 400` is the only failure, URL is a record template, no idempotency header. | `conduit-connector-http@44c9755` `destination.go:111, 150-198` |
| H3 | Labs source: polling with a limiter, JavaScript request builder and response parser (`goja`), position from the JS record or `unix-<now>`. | `source.go:123-160, 280-365`, `js_functions.go`, `go.mod` |
| H4 | GitHub signs with `X-Hub-Signature-256`: HMAC-SHA256, hex digest, value prefixed `sha256=`, over the payload with the webhook secret. | `docs.github.com/en/webhooks/using-webhooks/validating-webhook-deliveries` |
| H5 | Stripe: `Stripe-Signature` header with a timestamp and a `v1` HMAC over timestamp plus raw body; default tolerance 5 minutes, and tolerance 0 disables the recency check; endpoints must return 2xx quickly; live-mode retries for up to three days with exponential backoff. | `docs.stripe.com/webhooks` |
| H6 | Standard Webhooks: `webhook-id`, `webhook-timestamp`, `webhook-signature`; HMAC-SHA256 over `msg_id.timestamp.payload`, base64; verify the timestamp within a tolerance; use `webhook-id` as an idempotency key; delivery timeout 15 to 30 s; multi-day retry schedule with jitter. | `github.com/standard-webhooks/standard-webhooks` `spec/standard-webhooks.md` |
| H7 | Slack: `X-Slack-Signature`, HMAC-SHA256 hex over `v0:<timestamp>:<raw body>`, timestamp within 5 minutes. | `docs.slack.dev/authentication/verifying-requests-from-slack/` |
| H8 | Bento `http_server` answers 408 after the pipeline already has the message, creates its server without read timeouts, and has no HMAC. | `input_http_server.go:402, 617-644` |
| H9 | `pkg/foundation/connegress` is for built-in connectors; metadata endpoints are always refused there. | `pkg/foundation/connegress/connegress.go:15-29` |

UNVERIFIED: how each named vendor's retry policy treats 429, 503 and a `Retry-After` header (only Stripe's and the
Standard Webhooks retry schedules were read, not their per-status rules); GitHub's and Shopify's response deadlines
(not stated on the pages read); whether any common sender retries on a 408; behavior of `http.Server.Shutdown` with
long-held handlers under the Go toolchain Conduit builds with (standard library, to be tested not assumed).

## Design

### 1. Webhook source: the response is the ack

One `net/http` server per connector instance. A request moves through these steps; **a request gets exactly one of the
terminal answers below.**

1. **Admission before reading the body.** Method and path match (`POST` by default; one path per instance), then
   `Content-Length` and `http.MaxBytesReader` (`maxBodyBytes`, default 1 MiB): 413 over the limit.
2. **Authenticate before parsing** (section 2). Failure: 401, nothing enters the record path.
3. **Capacity.** If `pendingRecords` is at `maxPending` (default 1024) or `pendingBytes` at `maxPendingBytes`: **429** with
   `Retry-After`. If the connector is draining, the pipeline is stopped or not yet open, or the engine reports a stall:
   **503** with `Retry-After`. Neither reads the body. Both are non-2xx, so the sender retries.
4. **Idempotency lookup** (section 4).
5. **Enqueue.** Create the record, register `{position, responder}` in the ledger, hand it to the SDK through `Read`.
6. **Wait for the ack**, bounded by `ackTimeout` (default 25 s, deliberately below the 30 s upper bound of H6; must stay
   below the sender's own deadline, which is documented per scheme).
   - `Ack(position)` arrives: write **200** (or the configured `successStatus` in 2xx, default 200). The response body is
     empty or the configured fixed body, never data from the pipeline. // Invariant 1: respond 2xx only after Ack
     // guard: webhook-2xx-after-ack tests=TestWebhook_NoTwoXXBeforeAck
   - `ackTimeout` elapses: **503** with `Retry-After`. The record is **still in flight** and may be acked later. This is
     the "response times out but the write commits" case (section 4).
   - Teardown, or the request context is cancelled (client went away): the handler answers 503 if it still can; the
     record remains in the ledger until Teardown, then is dropped from the ledger with no ack. The sender either never
     saw a 2xx and retries (correct) or has gone away (it retries after reconnect). // guard: webhook-no-2xx-on-teardown
7. **Never answer 202.** There is no "accepted, will process" mode. It would make the response an ack of nothing
   (decision 5 asks DeVaris to confirm it stays out).

Positions. Unlike a pull source there is nothing upstream to resume from, so the position is synthetic and exists for
the SDK's contract: `{v:1, epoch, seq}` with `epoch` a random per-process value. `Open(position)` ignores it other than
decoding it. State that does **not** exist: no checkpoint of unacked requests. A crash loses nothing the sender was told
about, because the sender was told nothing (no 2xx) until the ack. That is the whole argument for invariant 1 here, and
it means the guarantee is only as good as the sender's retry. Docs state that a sender that does not retry non-2xx is
not supported, and the doc table lists the well-known senders' behavior as UNVERIFIED until tested.

Graceful stop (invariant 7): on stop signal, stop accepting (503 + `Retry-After` for new requests), let in-flight handlers
wait for their acks up to `shutdownGrace`, then Teardown. Anything unacked at that point is answered 503. `http.Server`
read, write and idle timeouts are set (unlike H8): `ReadHeaderTimeout` 10 s, `ReadTimeout` 30 s, `IdleTimeout` 60 s,
`WriteTimeout` `ackTimeout` + 5 s.

Ordering. Requests are concurrent; the connector makes no ordering promise across requests. Within a batched request
(`batchMode: ndjson|json-array`, a single request carrying N records) records keep their order and the response waits
for **all** N acks (one 2xx for the batch; any non-ack means the whole request is non-2xx and the sender resends all N).
Partial acceptance is not offered: a sender cannot act on it.

### 2. Authentication

Every source instance must configure an `auth` block; an instance with none **refuses to open**
(`http.source.auth_required`). `auth.mode: none` plus `allowUnauthenticated: true` is the explicit, loudly named
opt-in (the `logrepl.allowWALGap` shape), refused unless the listener is on loopback.

| Mode | What it checks |
| --- | --- |
| `bearer` | `Authorization: Bearer <token>`, constant-time compare against one or more configured tokens |
| `basic` | username and password, constant-time |
| `hmac` | a fixed scheme (below), with one or more secrets for rotation |
| `mtls` | client certificate chain against a configured CA (needs `tls`) |

`hmac` schemes are an enumerated set, not a template:

| `scheme` | Signed bytes | Header | Encoding | Replay window |
| --- | --- | --- | --- | --- |
| `github` (H4) | raw body | `X-Hub-Signature-256` (`sha256=` prefix) | hex | none (GitHub gives none); `webhook-id`-style key is the delivery header `X-GitHub-Delivery` for idempotency |
| `stripe` (H5) | `<t>.<raw body>` | `Stripe-Signature` (`t=`, `v1=`) | hex | default 5 min; 0 refused |
| `slack` (H7) | `v0:<timestamp>:<raw body>` | `X-Slack-Signature`, `X-Slack-Request-Timestamp` | hex | 5 min |
| `standard` (H6) | `<id>.<timestamp>.<raw body>` | `webhook-signature`, `webhook-id`, `webhook-timestamp` | base64 | default 5 min |
| `generic-sha256` | raw body | configurable header name and optional prefix | hex or base64 | none unless `timestampHeader` set |

Rules common to all schemes: verify over the **raw bytes read after `MaxBytesReader`**, before any parsing; compare with
`hmac.Equal`; accept any of several secrets (rotation) and any of several `v1` signatures where the scheme sends more
than one; a timestamp tolerance of 0 or negative is a config error; the secret never appears in logs, errors or
metrics; a failure answers 401 with a fixed body and increments a counter labelled by reason only (`missing`, `format`,
`mismatch`, `stale`), never by the presented value. `// guard: webhook-auth-before-parse`.

Secrets come from the engine's secret references (`${VAR}` is allow-listed by the hardening work in v0.21).

### 3. Destination

- `http.Client` with `Timeout` (`requestTimeout`, default 30 s), explicit `Transport` limits, and redirects **not
  followed** by default (a redirect on a `POST` is not success). Any 3xx is a failure with its own code
  (`http.destination.redirect`), configurable `followRedirects` for GET/HEAD-style use.
- **Status classification** (a table, not code scattered in `sendRequest`):

  | Status | Meaning | Action |
  | --- | --- | --- |
  | 200, 201, 204 | delivered | ack |
  | other 2xx (202, 206, ...) | **not** proof of durable handling | failure by default (`http.destination.unexpected_2xx`); `acceptStatus: [202]` opts in per pipeline |
  | 408, 425, 429, 500, 502, 503, 504 | transient | retry with backoff, honoring `Retry-After` (seconds or HTTP-date), up to `maxRetries` (default 5) and `retryBudget` (default 60 s); then fail |
  | other 4xx | permanent | fail; the record is not retried and the pipeline's DLQ policy applies |
  | transport error after the request was sent (timeout, reset) | **unknown outcome** | retry only if idempotent (below), else fail |

- **Idempotency.** For `POST` and `PATCH` the destination sets `Idempotency-Key` (default header name, configurable) to
  `<pipelineID>:<hex(sha256(position))>` (decision 3). The value is stable across retries of one delivery, so a retry
  reuses the same key. `PUT` and
  `DELETE` are treated as idempotent by method. Without a receiver that honors the header the key is inert, and the
  docs say that; the destination never claims exactly-once.
- **Host pinning.** The URL template may vary path and query only. After evaluation the scheme, host and port must equal
  the configured base's, otherwise the write fails with `http.destination.host_changed`. Cloud metadata addresses
  (link-local 169.254.0.0/16, `fd00:ec2::/32`, `metadata.google.internal`) are refused whatever the configuration
  says, mirroring `connegress`'s always-on rule (H9). An optional `allowHosts` list lets an operator narrow further.
  This fixes the record-chooses-the-host gap (H2).
- **Batching.** Optional `batchMode` (`ndjson` or `json-array`) sends one request per Conduit batch. A non-2xx response
  fails the whole batch (the receiver gave no per-record result), so the destination returns the prefix count 0 and
  the SDK retries or fails the batch as a unit.
- **Write semantics.** `Write` returns only after the last request for those records has its classified success
  (invariant 1). Single-request mode keeps the existing prefix contract.
- Delete handling (the 2026-11-06 fix: a record without `payload.after` cannot go out as an empty body) is kept.

### 4. The response times out but the write commits

Sequence: request R arrives, record enters the pipeline, the ack takes longer than `ackTimeout`, handler answers 503, the
record is then acked, and the sender retries R. Without help, the retry becomes a second record.

Three layers, each bounded, none persistent (persistent dedup is the state layer's job and out of reach, constraints):

1. **Stable identity.** The record key is the sender's idempotency value when the request carries one (`Idempotency-Key`,
   `X-GitHub-Delivery`, `webhook-id`, Stripe event id from the JSON body is **not** read: no body parsing for dedup),
   else absent. The value is also written to metadata `http.idempotency_key`. Downstream upserts and the destination's
   own `Idempotency-Key` then make the duplicate harmless.
2. **In-flight coalescing.** A second request with the same key while the first is still in the ledger attaches to the
   first record's responder. One record, two responses, both after the one ack.
3. **Recently-acked cache.** A bounded in-memory cache (`dedupWindow`, default 10 min, `dedupMaxKeys`, default 100000,
   LRU) of keys acked by this process. A retry inside the window gets **200 immediately** with
   `Conduit-Idempotent-Replay: true` and creates no record. The key is inserted only at `Ack`, never before. // guard:
   webhook-dedup-insert-at-ack. The cache is lost on restart, so a retry after a restart produces one duplicate record
   downstream: at-least-once, detectable by key. This residual duplicate is the contract (invariant 3: duplicates yes,
   drops never). It is not a drop and it is not hidden: it is recorded as the `webhook.duplicate_after_restart`
   expected-duplicate case in the test plan and in the docs, with the state layer named as the fix once it exists.

The 200 from layer 3 is safe because the cache only ever holds keys whose records were acked: it is the same fact the
sender would have been told the first time.

### 5. Observability and operations

See _Observability_. The listener, TLS (`tls.certFile`, `tls.keyFile`, reload on SIGHUP is out of scope for preview),
path and limits are configuration; a Kubernetes `Service` and ingress are the operator's. A single instance listens on one
port; a fleet of pipelines needs a port each or a front proxy (decision 4).

## Alternatives considered

1. **Host Bento's `http_server` through the Bento adapter** ([adapter design](20261203-bento-redpanda-connect-adapter.md)).
   Lost: its 408-after-handoff behavior (H8), no HMAC, no read timeouts, and the adapter classes `http_server` as
   "reads consume the record", so it is not admitted there. Auth and the ack-bound response are the whole feature, and
   both live inside the component.
2. **Async webhook: spool to disk, answer 202.** Lost: it turns the response into an ack of a local spool and adds a
   state store to the connector, a crash-safety surface (invariant 5, kill-mid-write tests) for a feature the sender's
   retry already provides for free. It stays out unless DeVaris wants spool-and-ack for senders that never retry
   (decision 5).
3. **Engine-hosted ingress** (one shared HTTP listener in the engine routing to pipelines). Lost for the preview: it
   adds a subsystem to the engine and a data-path component with its own ack plumbing. It is the right shape once
   there are many webhook pipelines per instance, and decision 4 records it as a later option.
4. **Persist a dedup store in the connector.** Lost: ADR 20261008 puts dedup with TTL in the state layer, committed
   atomically with the checkpoint; a private store here would be a second state mechanism with its own recovery tests.
5. **A template language for signature schemes.** Lost: a DSL. Enumerated schemes cover the senders in H4 to H7 and the
   `generic-sha256` escape hatch covers the common shape.
6. **Write the new source as a separate connector (`http-server`).** Lost: the labs repository already has a private,
   dormant `http-server`; splitting the source and destination fragments the family core and the plugin name users know.
   Decision 1 still asks where the repository lives.

## Failure modes

1. **Crash between enqueue and ack.** No 2xx was sent, the sender retries. Duplicate only if the record had already
   reached the destination (it was acked downstream, the process died before answering): one duplicate, keyed.
2. **Crash after Ack, before the response is written.** Same: sender sees a broken connection, retries, one duplicate
   (key in metadata; cache lost on restart).
3. **Ack never comes** (pipeline stalled, destination down). Handlers answer 503 at `ackTimeout`; new requests get
   429/503 once `maxPending` is hit. Memory is bounded by `maxPending` and `maxPendingBytes`.
4. **Slow-loris or oversized body.** `ReadHeaderTimeout`, `ReadTimeout`, `MaxBytesReader`; 413/408 before any record exists.
5. **Forged or replayed request.** 401 before parsing; stale timestamps refused where the scheme has one; replays of a
   validly signed request inside the window are coalesced or replayed-200 by idempotency key when the sender provides
   one. A scheme with no timestamp and no id (GitHub's signature alone) cannot detect a replay: documented per scheme,
   mitigated by the delivery-id header.
6. **Secret rotation mid-flight.** Several secrets accepted; removal of the old one is a config change.
7. **Clock skew** against the 5-minute windows. 401 `stale`; metric by reason; runbook says check NTP (H5).
8. **Sender retries on 503 faster than we recover.** `Retry-After` set from the current backlog estimate, capped; 429/503
   are cheap (no body read).
9. **Shutdown with requests in flight.** Drain up to `shutdownGrace`, unacked handlers answer 503. Never 2xx.
10. **Duplicate after restart** (section 4 layer 3). Expected duplicate, tested, documented.
11. **Receiver commits but the response is lost (destination).** Unknown-outcome retry reuses `Idempotency-Key`; a receiver
    that ignores it sees a duplicate. Documented per receiver in the destination README; never reported as exactly-once.
12. **Redirect or SSRF through the URL template.** `host_changed`, metadata ranges refused, no redirect following.
13. **Header injection through record-derived header values.** Values are validated against the HTTP token/field-value
    grammar; a failure is a coded error.
14. **Large `Retry-After`.** Capped by `retryBudget`; when the budget is exceeded the write fails and the pipeline's DLQ
    or stop policy applies.

### External-state catalogue (October rule)

For the destination, what can happen to the receiver while Conduit is not looking, each with a test:

| Case | Expected |
| --- | --- |
| Receiver URL moves (301/308) | fails `http.destination.redirect`; no silent follow |
| Receiver replaced by another service on the same URL | not detectable from the client side; documented. 4xx shapes from the new service surface as permanent failures |
| Receiver accepts and hangs | `requestTimeout`, then unknown-outcome retry rules |
| Receiver commits then drops the connection | unknown outcome; idempotent retry with the same key; counted duplicate in the test |
| Half-open connection / TLS certificate expired or rotated | request fails with a coded transport error; no ack |
| Credentials revoked (401/403) | permanent failure, coded, no data change |
| Rate-limited (429 with `Retry-After`) | backoff honoring the header; budget enforced |
| Receiver restored from an older snapshot | not detectable; documented |

For the source, the "system behind it" is the sender: it can stop retrying, change its signing secret, or resend old
events. Tests cover the secret change (401 and counter), stale and replayed deliveries, and a sender that gives up.

## Upgrade and rollback

- The `http` plugin name and the destination's existing parameters are kept; `mode` defaults to `poll` for any config that
  has none of the new parameters, so existing pipelines run as before. The destination's behavior changes in four
  visible ways, each a breaking change under the contract rules and announced in the release notes with a migration note:
  default timeout, 3xx and other-2xx are no longer success, redirects not followed, host pinned.
  Deprecation path for the old behavior: `legacyStatusHandling: true` for two minors (announce, warn, remove).
- Rollback: pin the previous connector version. The webhook source has no persisted state, so there is nothing to
  migrate back. The position codec is versioned (`v:1`).

## Observability

Source: requests by terminal answer (200, 401, 413, 429, 503, 408), ack latency histogram (request arrival to ack),
ledger depth and oldest-pending age, in-flight bytes, auth failures by reason, coalesced requests, replayed-200 count,
dedup cache size and evictions. Destination: requests by class, retries, `Retry-After` honored, unknown-outcome count,
redirect and host-changed refusals, request latency. `inspect` shows the stall reason when `maxPending` is reached.
Runbooks under `docs/operations/`: webhook 503 storm, auth failures after secret rotation, stale-timestamp rejections,
destination retry budget exhausted.

## Test plan

- **The headline test**, `TestWebhook_NoTwoXXBeforeAck`: a harness destination that holds acks; N concurrent requests;
  assert **no** response has a 2xx status until the test releases that record's ack, across forced timeouts, Teardown,
  context cancellation and a stopped pipeline. Kills the mutant that responds on enqueue.
- Chaos (SIGKILL) of the connector process with requests in flight: every request without a 2xx has its record either
  absent downstream or present once keyed; no 2xx request is missing downstream. Counts duplicates.
- Property tests (`rapid`): signature verification round trips for each scheme against vendor test vectors (to be
  taken from the vendors' published examples at implementation time) and rejects every single-bit mutation of body,
  signature and timestamp; ledger invariants (one terminal answer per request; ack-before-2xx).
- Fuzz: the header parsers (`Stripe-Signature`, `Retry-After`, `Idempotency-Key`), NDJSON and JSON-array batch decoding,
  the signature header formats.
- Dedup tests: in-flight coalescing, replayed-200 only after ack, expiry, eviction, restart
  duplicate (expected-duplicate case).
- Destination against an in-process `httptest` server with scripted failures: each row of the status table, hang,
  commit-then-drop, redirect, host change, `Retry-After` forms.
- Acceptance suite v2 for the source (in process) and the destination (in-process server) with the connector on SDK
  `v0.18.1`; guardmut for the marked guards; external-state cases above. Everything runs with no Docker.
- Interop smoke against real senders' documented sample payloads is **not** claimed here: UNVERIFIED until tested.

## Risk tier per PR

See _Effort estimate_. Auth and the ack-bound response are Tier 1 (exposure and data path); tests-only and docs PRs are
Tier 2.

## Open decisions for DeVaris

1. **Where the repository lives.** Recommend **transfer `conduitio-labs/conduit-connector-http` to `ConduitIO`** (the
   `mysql` and `elasticsearch` precedent), rewrite in place, keep the plugin name. Alternative: a new repository and
   deprecate the labs one. Also required for the `certified` tier ("maintained by the Conduit project").
2. **Family core scope.** Recommend an internal package in this repository, promoted to a module when Shopify or GitHub
   (v0.26) needs it. Alternative: a shared module now (YAGNI against CLAUDE.md's "two real implementations" rule).
3. **Idempotency key for the destination.** Recommend `<pipelineID>:<hex(sha256(position))>`, stable across retries of one
   delivery, and the record key where one exists as an optional `idempotencyKeyFrom: key`. Alternative: a user template
   (a DSL); recommend no.
4. **One listener per instance, or engine ingress later.** Recommend one listener per instance now and an engine-hosted
   ingress as a separate design if more than a handful of webhook pipelines per host appear.
5. **Async/spool mode for senders that never retry.** Recommend **no**. It needs a durable spool, its own chaos suite and
   a different promise (ack means "spooled"). If you want it, it is a separate design.
6. **Fate of the polling source.** Recommend keep as `mode: poll`, frozen, JS parser as is, no new features, revisit when
   the HTTP family has a second client.
7. **Persistent dedup.** Recommend deferring to the state layer (ADR 20261008, "dedup with TTL"), not the connector.
   This is not a deferral of a loss or exposure gap: the residual case is a keyed duplicate under at-least-once. If you
   read it as a gap anyway, the only fix inside this connector is the spool of decision 5.

## Effort estimate

Model (set by the request): build days plus review rounds, **4 per Tier 1 PR and 2 per Tier 2 PR**, 0.5 to 2 h per round.
At 8 h to the agent-day and 1 h per round at the point, one round is 0.125 day (0.0625 to 0.25). Tier 1 review = 0.50 day
(0.25 to 1.0), Tier 2 = 0.25 day (0.125 to 0.5). This is lighter than the 0.25-day-per-round figure in other recent
design docs; rounds were not re-measured. Human sign-off wait is not counted. Build days include tests and docs for that
PR and are my estimates (UNVERIFIED), sized against the throughput other docs cite (a 3k-line connector PR in about a day).

| # | PR | Tier | Build | Review point | Total point |
| --- | --- | --- | --- | --- | --- |
| 1 | `httpcore`: server wrapper and limits, bearer/basic/mTLS, five HMAC schemes with vendor vectors, outbound client, status classification, fuzz and property tests | 1 | 2.5 | 0.50 | 3.00 |
| 2 | Webhook source: ledger, ack-bound response, 429/503 and `Retry-After`, coalescing and replay cache, graceful stop, guards, `TestWebhook_NoTwoXXBeforeAck`, SIGKILL chaos | 1 | 3.5 | 0.50 | 4.00 |
| 3 | Destination rebuild: timeouts, status table, bounded retry with `Retry-After`, `Idempotency-Key`, host pinning, batch mode, `legacyStatusHandling` | 1 | 2.5 | 0.50 | 3.00 |
| 4 | SDK `v0.14.1` to `v0.18.1`, acceptance suite v2 for both halves, external-state cases, guardmut wiring, CI (no Docker) | 2 | 2.5 | 0.25 | 2.75 |
| 5 | Repo transfer mechanics, signed release and registry entry, README with delivery semantics, runbooks, `llms.txt` and `conduit.io` docs, one example pipeline | 2 | 1.5 | 0.25 | 1.75 |
| | **Total** | | **12.5** | **2.00** | **14.50** |

Review arithmetic: Tier 1 PRs 1, 2, 3 = 3 x 0.50 = 1.50; Tier 2 PRs 4, 5 = 2 x 0.25 = 0.50; 2.00.
Low: 3 x 0.25 + 2 x 0.125 = 1.00
so 13.50. High: 3 x 1.0 + 2 x 0.5 = 4.00 so 16.50. Range **13.5 to 16.5 agent-days, point 14.5.**

Order: 1, then 2 and 3 in parallel (both need `httpcore`), then 4, then 5. PR 4's SDK bump can start earlier on a branch,
but the acceptance suite v2 cases only mean something against the rebuilt halves. Benchi and the `certified` tier work
(family-core status, benchmark baseline) are not in this estimate; they follow the repository transfer.

## Related

- `ROADMAP.md`, "Catalog track" and "v0.23 — Drop-in"
- [v0.23 catalog plan](20261203-v023-catalog-plan.md) (HTTP/webhooks section and decision 1)
- [Bento / Redpanda Connect adapter](20261203-bento-redpanda-connect-adapter.md)
- [Acceptance suite v2](20261013-acceptance-suite-v2.md), ADR 20261008 state layer scope
- `conduitio-labs/conduit-connector-http@44c9755`, `warpstreamlabs/bento@8dc2941`, `ConduitIO/conduit-connector-sdk@b1f581a`
