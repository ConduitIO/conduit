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

**Sender contract (decided in this revision).** The response is the ack, so the sender must be able to replay.
`http.source` therefore opens only for a declared **sender profile** whose deadline and retry window have been
verified, and **refuses senders that never retry or whose retry window is short** (GitHub, Slack) with a coded error.
A spool mode that would admit them is priced as an option for DeVaris, not built here (see _Sender profiles_ and
decision 5).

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

Per-sender facts (verified 2026-12-03 from the pages named; this table drives the sender profiles):

| # | Sender | Response deadline | Automatic retries | On non-2xx or timeout | Source |
| --- | --- | --- | --- | --- | --- |
| S1 | GitHub | 10 seconds | **none**: "GitHub does not automatically redeliver failed deliveries" | delivery marked failed; redelivery only by API or UI | `docs.github.com/en/webhooks/using-webhooks/handling-failed-webhook-deliveries` |
| S2 | Slack Events API | "within three seconds" | 3 retries: nearly immediately, after 1 minute, after 5 minutes (window about 6 minutes) | any non-200 or a timeout (`http_timeout`) is retried on that schedule, then dropped | `docs.slack.dev/apis/events-api/` |
| S3 | Stripe | not stated on the page read (UNVERIFIED) | live mode up to 3 days, exponential backoff; sandbox 3 times over a few hours | "Endpoints must quickly return a 2xx"; per-status rules for 429, 503, 408 not read (UNVERIFIED) | `docs.stripe.com/webhooks` |
| S4 | Standard Webhooks | 15 to 30 s | multi-day schedule, exponential with jitter | non-2xx retried (spec); per-status rules not read | `standard-webhooks/spec/standard-webhooks.md` |

UNVERIFIED: Stripe's response deadline and the per-status retry rules of S3 and S4 (the defaults below are chosen
conservatively because of it); whether any common sender retries on a 408; behavior of `http.Server.Shutdown` with
long-held handlers under the Go toolchain Conduit builds with (standard library, to be tested not assumed).

## Design

### 1. Webhook source: the response is the ack

One `net/http` server per connector instance. A request moves through these steps; **a request gets exactly one of the
terminal answers below.**

1. **Admission, no body read.** Method and path match (`POST` by default; one path per instance), then reject a
   declared `Content-Length` over `maxBodyBytes` (default 1 MiB) with 413.
2. **Header-only authentication** for `bearer`, `basic` and `mtls` (section 2): failure is 401. These modes need no body,
   so they run before capacity and an unauthenticated caller cannot consume capacity or get a 429 or 503 that tells it
   anything. `hmac` modes cannot run yet; they need the body (step 4).
3. **Capacity, no body read.** If `pendingRecords` is at `maxPending` (default 1024) or reserved bytes at
   `maxPendingBytes`: **429** with `Retry-After`. If the connector is draining, the pipeline is stopped or not yet open,
   or the engine reports a stall: **503** with `Retry-After`. Neither reads the body. Both are non-2xx, so the sender
   retries. Bytes are reserved before the read: the declared `Content-Length` when present, else `maxBodyBytes` for a
   chunked request (the worst case it may send), and the reservation is released or trimmed to the real size after the
   read. For `hmac` modes this check runs **before authentication**, so an unauthenticated caller can use capacity
   and cause 429 for legitimate senders; that is the price of not reading unauthenticated bodies, bounded by an
   optional per-source-IP limit (`maxRequestsPerSecondPerIP`) and noted in failure mode 8.
4. **Read the body, then HMAC.** Read with `http.MaxBytesReader` (413 over the limit, 408 on `ReadTimeout`), then verify
   the signature over the raw bytes (section 2). Failure: 401, the reservation is released, nothing enters the record
   path. Only then does the request count as authenticated and proceed to the idempotency lookup (section 4).
5. **Enqueue.** Create the record, register `{position, responder}` in the ledger, hand it to the SDK through `Read`.
6. **Wait for the ack**, bounded by `ackTimeout`, whose default and ceiling come from the sender profile (see _Sender
   profiles_). Open refuses an `ackTimeout` at or above the profile's deadline.
   - `Ack(position)` arrives: write **200** (or the configured `successStatus` in 2xx, default 200). The response body is
     empty or the configured fixed body, never data from the pipeline. // Invariant 1: respond 2xx only after Ack
     // guard: webhook-2xx-after-ack tests=TestWebhook_NoTwoXXBeforeAck
   - `ackTimeout` elapses: **503** with `Retry-After`. The record is **still in flight** and may be acked later. This is
     the "response times out but the write commits" case (section 4).
   - Teardown, or the request context is cancelled (client went away): the handler answers 503 if it still can; the
     record remains in the ledger until Teardown, then is dropped from the ledger with no ack. The sender either never
     saw a 2xx and retries (correct) or has gone away (it retries after reconnect). // guard: webhook-no-2xx-on-teardown
7. **Never answer 202.** There is no "accepted, will process" mode in this design. It would make the response an ack
   of nothing unless a durable spool backs it, which is the option priced in decision 5.

Positions. Unlike a pull source there is nothing upstream to resume from, so the position is synthetic and exists for
the SDK's contract: `{v:1, epoch, seq}` with `epoch` a random per-process value. `Open(position)` ignores it other than
decoding it. State that does **not** exist: no checkpoint of unacked requests. A crash loses nothing the sender was told
about, because the sender was told nothing (no 2xx) until the ack. That is the whole argument for invariant 1 here, and
it means the guarantee is only as good as the sender's retry. That is a design input, not a documentation caveat:
the profile check below refuses senders whose retry behavior cannot carry the guarantee.

Graceful stop (invariant 7): on stop signal, stop accepting (503 + `Retry-After` for new requests), let in-flight handlers
wait for their acks up to `shutdownGrace`, then Teardown. Anything unacked at that point is answered 503. `http.Server`
read, write and idle timeouts are set (unlike H8): `ReadHeaderTimeout` 10 s, `ReadTimeout` 30 s, `IdleTimeout` 60 s,
`WriteTimeout` `ackTimeout` + 5 s.

Ordering. Requests are concurrent; the connector makes no ordering promise across requests. Within a batched request
(`batchMode: ndjson|json-array`, a single request carrying N records) records keep their order and the response waits
for **all** N acks (one 2xx for the batch; any non-ack means the whole request is non-2xx and the sender resends all N).
Partial acceptance is not offered: a sender cannot act on it.

### 1a. Sender profiles (fail closed on senders that cannot replay)

A "documented limitation" is not a resolution for a loss path, so the sender's replay behavior is configuration the
connector checks, not prose. `sender.profile` is required; Open refuses without it (`http.source.sender_required`).

| Profile | Deadline used | Default `ackTimeout` (max) | Retry window | Admitted |
| --- | --- | --- | --- | --- |
| `stripe` (S3) | 10 s assumed (UNVERIFIED) | 5 s (9 s) | days | yes |
| `standard` (S4) | 15 s (low end of the spec) | 8 s (14 s) | days | yes |
| `custom` | operator-declared `sender.deadline` and `sender.retryWindow` | default 50% of deadline (max: deadline minus 1 s) | operator-declared | only if `retryWindow` is at least `minSenderRetryWindow` (default 1 h) |
| `github` (S1) | 10 s | n/a | **none** | **refused**: `http.source.sender_cannot_replay` |
| `slack` (S2) | 3 s | n/a | about 6 min | **refused**: `http.source.sender_retry_window_short` |

- Open refuses any `ackTimeout` at or above the profile's deadline (`http.source.ack_timeout_exceeds_deadline`), and any
  `custom` profile with `retryWindow` below `minSenderRetryWindow`, including the retryless one (`retryWindow: 0`).
  // guard: webhook-sender-profile tests=TestSource_RefusesSendersThatCannotReplay
- Why refuse Slack as well as GitHub. Slack's 3 s deadline is often shorter than a loaded pipeline's ack time, and its
  retries stop after about 6 minutes (S2). A destination outage longer than that loses events at the sender, which the
  connector cannot prevent or detect. The 503 path is correct protocol, but the guarantee ends where the sender's
  retry window ends, and 6 minutes is shorter than a routine destination restart.
- The operator can lie in a `custom` profile. The check is a guard against mistakes and a record of the assertion
  (written to metadata and the startup log), not proof; the sender's own docs are the evidence and the docs for this
  connector cite them.
- For the refused senders the supported routes are a front proxy or queue that does retry (for example a durable queue
  in front of the connector, delivered through the `sqs` or `nats-jetstream` source), or the spool option below.
- **Option, not built here: durable spool that fails closed** (decision 5). Respond fast after a write-ahead-log append
  that Conduit then owns, ack the sender at that point, and replay the log into the pipeline after a crash. The promise
  changes to "durable in Conduit's spool", the WAL is a state store (invariant 5, kill-mid-write tests, disk-full
  behavior, a bounded size that answers 503 when full, replay ordering and the dedup interaction), and the engine
  owns a data-path component it does not have today. It would admit `github` and `slack` profiles. Priced below.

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
| `github` (H4) | raw body | `X-Hub-Signature-256` (`sha256=` prefix) | hex | none (GitHub gives none). **Verification only: the `github` sender profile is refused (S1)**; usable for the `custom` profile only where an operator has a replaying proxy in front |
| `stripe` (H5) | `<t>.<raw body>` | `Stripe-Signature` (`t=`, `v1=`) | hex | default 5 min; 0 refused |
| `slack` (H7) | `v0:<timestamp>:<raw body>` | `X-Slack-Signature`, `X-Slack-Request-Timestamp` | hex | 5 min. **Verification only: the `slack` sender profile is refused (S2)** |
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

1. **Stable identity and a body fingerprint.** The record key is the sender's idempotency value when the request carries
   one (`Idempotency-Key`, `webhook-id`; Stripe's event id from the JSON body is **not** read: no body parsing for dedup),
   else absent and no dedup applies. Alongside the key the connector keeps `bodyHash = sha256(raw body)` (the bytes the
   HMAC was checked against). The key is also written to metadata `http.idempotency_key` and the hash to
   `http.body_sha256`. Downstream upserts and the destination's own `Idempotency-Key` then make a duplicate harmless.
2. **In-flight coalescing.** A second request with the same key while the first is still in the ledger attaches to the
   first record's responder **only if its `bodyHash` equals the first's**. One record, two responses, both after the one
   ack.
3. **Recently-acked cache.** A bounded in-memory cache (`dedupWindow`, default 10 min, `dedupMaxKeys`, default 100000,
   LRU) of `key -> bodyHash` for keys acked by this process. A retry inside the window **with the same `bodyHash`** gets
   **200 immediately** with `Conduit-Idempotent-Replay: true` and creates no record. The key is inserted only at `Ack`,
   never before. // guard: webhook-dedup-insert-at-ack
4. **Conflict: same key, different body.** In layer 2 or 3, a request whose `bodyHash` differs from the stored one is
   **never** answered 2xx and never creates a record. It gets **409** with the coded body `http.source.idempotency_conflict`,
   a counter by reason, and a log line carrying the key and both hashes (not the bodies). A sender or client that reuses
   a key for a different payload is wrong, and a 2xx would tell it that its second payload was delivered when it was
   not (invariant 3). // guard: webhook-dedup-body-match tests=TestWebhook_SameKeyDifferentBodyIs409
   The comparison is constant-time on the hashes; the hash itself is not secret, but the key may be, so it is never
   used as a metric label.

The cache is lost on restart, so a retry after a restart produces one duplicate record downstream: at-least-once,
detectable by key and `http.body_sha256`. This residual duplicate is the contract (invariant 3: duplicates yes, drops
never). It is not a drop and it is not hidden: it is recorded as the `webhook.duplicate_after_restart` expected-duplicate
case in the test plan and in the docs, with the state layer named as the fix once it exists.

The 200 from layer 3 is safe because the cache only ever holds keys whose records were acked **and** it answers only
for the same body: it is the same fact the sender would have been told the first time.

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
   retry already provides for free. Lost **for the base design**, but it is the only way to admit GitHub and Slack,
   so it is priced as an option (decision 5).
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
2a. **Sender cannot replay** (GitHub never retries; Slack stops after about 6 minutes). Refused at Open by the sender
   profile, not handled at runtime.
2b. **Same idempotency key, different body.** 409 `http.source.idempotency_conflict`, no record, no 2xx.
3. **Ack never comes** (pipeline stalled, destination down). Handlers answer 503 at `ackTimeout`; new requests get
   429/503 once `maxPending` is hit. Memory is bounded by `maxPending` and `maxPendingBytes`.
4. **Slow-loris or oversized body.** `ReadHeaderTimeout`, `ReadTimeout`, `MaxBytesReader`; 413/408 before any record exists.
5. **Forged or replayed request.** 401 before parsing; stale timestamps refused where the scheme has one; replays of a
   validly signed request inside the window are coalesced or replayed-200 by idempotency key when the sender provides
   one. A scheme with no timestamp and no id (GitHub's signature alone) cannot detect a replay: documented per scheme,
   mitigated by the delivery-id header.
6. **Secret rotation mid-flight.** Several secrets accepted; removal of the old one is a config change.
7. **Clock skew** against the 5-minute windows. 401 `stale`; metric by reason; runbook says check NTP (H5).
8. **Capacity spent by unauthenticated callers** (HMAC modes check capacity before the body). Possible 429 for legitimate
   senders under a flood; mitigated by the per-IP limit and the front proxy; bearer, basic and mTLS authenticate first.
   Also: **sender retries on 503 faster than we recover.** `Retry-After` set from the current backlog estimate, capped;
   429/503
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
- `TestSource_RefusesSendersThatCannotReplay`: `github`, `slack`, a `custom` profile with `retryWindow: 0` or below
  `minSenderRetryWindow`, a missing profile, and an `ackTimeout` at or above the deadline all fail Open with their codes.
- `TestWebhook_SameKeyDifferentBodyIs409`: same key, different body, in flight and after ack: always 409, never 2xx,
  no record created, and the original record's response is unaffected. Kills the mutant that drops the hash compare.
- Request-order tests: a flood of unauthenticated bearer requests gets 401 without touching capacity; an HMAC request at
  capacity gets 429 without its body being read; a chunked request reserves `maxBodyBytes`.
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
5. **GitHub and Slack: refuse, or build a fail-closed spool.** This is a real trade, not a documentation choice.
   Recommend **refuse in v0.23** (this design): `github` and `slack` profiles fail Open with coded errors, and the
   supported route for them is a replaying queue in front. The alternative is the durable-spool mode of section 1a:
   respond after a WAL append, ack later, replay after a crash. It keeps durable-before-respond, but it adds a state
   store, kill-mid-write and disk-full tests, a size bound that answers 503 when full, and a promise of "durable in
   Conduit's spool". Priced below as PR 6 (about 4.2 agent-days on the reviewer's figures, **not** in the 10.75 total).
   Opt-in without a spool (an `allowNoRetrySender` flag meaning at-most-once on failure) is **not** offered: it is
   availability over safety on a loss path, which the October rules put with you.
6. **Fate of the polling source.** Recommend keep as `mode: poll`, frozen, JS parser as is, no new features, revisit when
   the HTTP family has a second client.
7. **Persistent dedup.** Recommend deferring to the state layer (ADR 20261008, "dedup with TTL"), not the connector.
   This is not a deferral of a loss or exposure gap: the residual case is a keyed duplicate under at-least-once. If you
   read it as a gap anyway, the only fix inside this connector is the spool of decision 5.

## Effort estimate

Model (set by the request): build days plus review rounds, **4 rounds per Tier 1 PR and 2 per Tier 2 PR**, each round
0.5 to 2 h of agent time. Point: the midpoint, 1.25 h per round, at 8 h to the agent-day: one round is 0.156 day, so a
Tier 1 PR's review is **0.625 day** (range 0.25 to 1.0) and a Tier 2 PR's is **0.3125 day** (range 0.125 to 0.5). This
adopts the fresh-context reviewer's re-derivation on PR #3548 (build days lower for PRs 1 and 3, higher for PR 2, plus
0.5 for the per-sender verification table); my first draft used 1 h per round and 14.5 days. Human sign-off wait is not
counted. Build days are estimates (UNVERIFIED), sized against the throughput other docs cite.

| # | PR | Tier | Build | Review point | Total point |
| --- | --- | --- | --- | --- | --- |
| 1 | `httpcore`: server wrapper and limits, bearer/basic/mTLS, HMAC schemes with vendor vectors, outbound client, status classification, fuzz and property tests | 1 | 1.5 | 0.625 | 2.125 |
| 2 | Webhook source: ledger, ack-bound response, sender profiles, capacity-then-body order, 429/503 and `Retry-After`, coalescing and replay cache with body-hash conflict, graceful stop, guards, `TestWebhook_NoTwoXXBeforeAck`, SIGKILL chaos | 1 | 2.5 | 0.625 | 3.125 |
| 3 | Destination rebuild: timeouts, status table, bounded retry with `Retry-After`, `Idempotency-Key`, host pinning, batch mode, `legacyStatusHandling` | 1 | 1.5 | 0.625 | 2.125 |
| 4 | SDK `v0.14.1` to `v0.18.1`, acceptance suite v2 for both halves, external-state cases, guardmut wiring, CI (no Docker) | 2 | 1.5 | 0.3125 | 1.8125 |
| 5 | Repo transfer mechanics, signed release and registry entry, README with delivery semantics, runbooks, `llms.txt` and `conduit.io` docs, one example pipeline | 2 | 0.75 | 0.3125 | 1.0625 |
| 5a | Per-sender verification: re-read S1 to S4 and the per-status retry rules, resolve the UNVERIFIED cells of the sender table, fold results into the profiles and docs | (rides in PR 2 and 5) | 0.5 | 0 | 0.5 |
| | **Total** | | **8.25** | **2.5** | **10.75** |

Review arithmetic: Tier 1 PRs 1, 2, 3 = 3 x 0.625 = 1.875; Tier 2 PRs 4, 5 = 2 x 0.3125 = 0.625; 2.5. Point 8.25 + 2.5 =
**10.75 agent-days**. Low: 3 x 0.25 + 2 x 0.125 = 1.0, so 9.25. High: 3 x 1.0 + 2 x 0.5 = 4.0, so 12.25. Range **9.25 to
12.25**.

**Priced option, not in the total (decision 5):** PR 6, durable spool that fails closed: build 2.5 (WAL with atomic
append and fsync policy, replay at Open, size bound and 503 when full, disk-full behavior, dedup interaction),
Tier 1 review 0.625, plus chaos (kill mid-append, mid-replay) in the same PR: about **3.1 agent-days**; admitting the
`github` and `slack` profiles and their sender tests adds 0.75 build and 0.3125 review (Tier 2): **about 4.2 agent-days
in all** (UNVERIFIED build figures).

Order: 1, then 2 and 3 in parallel (both need `httpcore`), then 4, then 5. Benchi and the `certified` tier work
(family-core status, benchmark baseline) are not in this estimate; they follow the repository transfer.

## Related

- `ROADMAP.md`, "Catalog track" and "v0.23 — Drop-in"
- [v0.23 catalog plan](20261203-v023-catalog-plan.md) (HTTP/webhooks section and decision 1)
- [Bento / Redpanda Connect adapter](20261203-bento-redpanda-connect-adapter.md)
- [Acceptance suite v2](20261013-acceptance-suite-v2.md), ADR 20261008 state layer scope
- `conduitio-labs/conduit-connector-http@44c9755`, `warpstreamlabs/bento@8dc2941`, `ConduitIO/conduit-connector-sdk@b1f581a`
