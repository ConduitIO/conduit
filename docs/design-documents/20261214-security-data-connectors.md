# Security data connectors: ingestion primitives, SIEM and lake destinations, OCSF, and SaaS audit-log sources

## Summary

**Status: Proposed (2026-12-14).** Design only. No connector code until DeVaris decides the items in _Open decisions_.
Requested by DeVaris on 2026-12-14 ("security is a big area of opportunity for us ... help me think of a connector
strategy"). Revised the same day after the first review (findings in the PR thread).

Roadmap items touched: none exist yet. This proposes a **Security data** track that ships continuously, outside the
Conduit release train (see _Delivery model_). It builds on the HTTP family core
([20261203-http-webhooks-family-core.md](20261203-http-webhooks-family-core.md)), the object-storage family in the
[v0.23 catalog plan](20261203-v023-catalog-plan.md), the v0.25 roadmap item "Shopify and GitHub connectors (new builds)
on the HTTP/SaaS family core", the v0.24 roadmap item `conduit connector generate --from-openapi`, and the state layer
([ADR 20261008](../architecture-decision-records/20261008-state-layer-scope-windows-and-bounded-lateness.md); dedup and
stream-table joins in v0.25, windows and aggregates in v0.27). Risk tier of this document: Tier 2 (docs only). Per-PR
tiers are in _Risk tier per PR_.

Security teams move audit logs, findings and telemetry from hundreds of systems into a SIEM or a security data lake.
The work they buy a pipeline for is reducing volume before the SIEM bills for it, normalizing to a shared schema
(OCSF), enriching, and routing to more than one place. The connector count matters for evaluation, but most of the
catalog reduces to a few transports.

Seven decisions:

1. **Primitives before products.** Most security sources already export through S3, syslog, a webhook, a stream, or
   OTLP. A syslog source, an S3-notification (S3+SQS) source, the webhook source (merged, not yet released), and an
   OTLP logs receiver cover most sources without per-vendor code. They come first.
2. **SIEM destinations are presets of one HTTP destination**, the one the HTTP family core design specifies, not a
   connector each. A preset fixes the endpoint shape, the auth, the batch encoding, the size limits, how a response is
   classified (including partial failure inside a 4xx), and **what the destination's acknowledgment means**. Security
   Lake is a layout of the object-storage family (typed OCSF Parquet), not an HTTP preset.
3. **The ack rule decides each preset (invariant 1).** A preset whose success response does not mean durable (Splunk
   HEC without indexer acknowledgment, for example) is refused by default. Accepting it is an explicit, named option
   (decision D3).
4. **OCSF normalization ships as code, not configuration.** Each source family gets a mapping processor written in Go
   and compiled to WASM (CLAUDE.md: no bespoke transformation DSL), and an `ocsf-validate` processor checks output
   against a pinned schema version. Fields the mapping does not place go to OCSF's `unmapped` object, never dropped
   (invariant 6).
5. **The SaaS long tail comes from the HTTP/SaaS family core plus generation, not hand-written connectors.** The
   polling half of that core handles auth, checkpointing, pagination, rate limits, late events and retention gaps,
   and each vendor source is a thin connector generated against it and certified with recorded fixtures. A
   declarative YAML API spec was considered and rejected (see _Alternatives_).
6. **Every loss path this design can see fails closed or is a named opt-in.** That covers unacknowledged syslog
   transports, SaaS events published later than the vendor's bound, SaaS cursors past retention, S3 notifications
   lost to a queue's redrive policy, retention or purge, and bucket routing that is changed or cannot be checked.
   Where a loss happens outside Conduit at the sender, the connector refuses what it can identify (a volatile queue, a
   short retry window) and requires a named opt-in for what no sender configuration prevents (the RELP send window on
   a sender restart, P7), the same rule as the HTTP family core's sender profiles.
7. **Connectors and packs ship when certified, not with a Conduit release.** Only engine changes and changes to the
   CLI or a built-in wait for one. See _Delivery model_.

The central claim for review: **no source in this design tells its upstream that a record is handled before
`Source.Ack` for that record, no destination reports a record written on a response that does not mean the system
stored it, and no loss path the connector can observe passes without a coded stop, unless an operator named that risk
in configuration.**

## Problem

Conduit's catalog has no security-specific sources or destinations, no syslog source, and no OCSF support. What exists
that a security pipeline would use (checked 2026-12-14):

| Need | What exists |
| --- | --- |
| Webhook intake | `ConduitIO/conduit-connector-http`: webhook mode (response after ack, sender profiles, HMAC, dedup window) and the rebuilt destination are **merged on `main` (#106 to #108, 2026-12-09) but not released**; the latest tag, v0.5.0 (2026-11-06), has only the polling source and the old destination |
| HTTP polling | `http` `mode: poll` (frozen; no pagination, no cursor checkpointing) |
| S3 objects | `ConduitIO/conduit-connector-s3` v0.15.0, built in: lists the bucket and emits **one record per object**; it has no readers that split an object into records. Its README says listing "cannot be lossless" and that "lossless S3 change capture needs bucket event notifications, which this connector does not use". Ambient AWS credentials are allowed only for `builtin:s3` |
| SQS | `conduitio-labs/conduit-connector-sqs`: one message per record |
| Streams | Kafka (built in), NATS JetStream, labs Kinesis, GCP Pub/Sub, Azure Event Hub |
| Search and lake destinations | Elasticsearch, ClickHouse, S3 (Parquet with string columns, no zstd), labs Snowflake, BigQuery (source only), Iceberg (reference only) |
| Processors | `field.*`, `filter`, `split`, `json.*`, `avro.*`, `webhook.http`, WASM standalone processors |

Missing: syslog in any form; S3 change capture through notifications; splitting an object into records; any
SIEM-specific destination; typed Parquet; Security Lake; OCSF mapping and validation; enrichment lookups; the polling
half of the HTTP/SaaS family core; and every SaaS audit-log source.

### What the category looks like

Vendor integration pages show the shape of the work. Monad's integrations page (fetched 2026-12-14) lists about 400
integrations, counted per API endpoint: three entries for 1Password (audit events, item usages, sign-in attempts) and
nine for Anthropic. Its sources are mostly polls of SaaS audit-log APIs, plus a few push transports: Firehose HTTP,
S3+SQS, webhooks. Its destinations, about 45, fall into three groups: SIEMs (Splunk, Microsoft Sentinel, Google
SecOps, QRadar, Cortex XSIAM, CrowdStrike Next-Gen SIEM, Panther, Sumo Logic, Rapid7, Elastic, Wazuh); security and
analytics lakes (Security Lake as OCSF, Snowflake, Databricks, BigQuery, object storage); and observability tools.
Most SIEM intake endpoints take "POST newline-delimited JSON with a token".

Open-source tools in the same space: Vector and Fluent Bit (general log shippers), and Tenzir (security pipelines,
with a Security Lake writer). None of them states an end-to-end ack contract that a security buyer can check.

## Constraints

- **Invariants 1 to 3 and 7.** Audit logs are evidence. A gap is a compliance finding even when nobody notices it.
  Every source acks upstream only after `Source.Ack`. Every destination reports success only on a response that means
  the system stored the record.
- **Fail closed at decision points** (October rules). Each decision point in this design is listed in _Failure modes_
  with its code. The unsafe path is an explicit, named option.
- **Invariant 6.** OCSF mapping never drops or coerces silently. Unplaced fields go to `unmapped`. A value that cannot
  be converted fails the record to the DLQ, with a code.
- **No bespoke transformation DSL** (CLAUDE.md). Mappings are Go code compiled to WASM.
- **State layer scope** (ADR 20261008). Dedup with TTL and stream-table joins land in v0.25; windows and aggregates in
  v0.27. Nothing here adds an excluded item.
- **Solo maintainer.** The track reuses the HTTP/SaaS family core, the object-storage family, generation and the
  registry. A hand-maintained connector per vendor is out.
- **Premises about external systems are verified against a real server before code** (CLAUDE.md). This document
  cites vendor documentation. Every connector PR verifies its premises against the real system and cites the result.

## Premises (documentation only; each is verified against a real system in its own PR)

| # | Premise | Source (fetched 2026-12-14) | Matters for |
| --- | --- | --- | --- |
| P1 | Splunk HEC answers 200 when data "appears to be valid", before indexing. Indexer acknowledgment (`useACK=true` per token) returns an `ackID`, polled on `/services/collector/ack` with a channel GUID. A `true` means the data was replicated, not that it parsed. | Splunk docs, "About HTTP Event Collector Indexer Acknowledgment" (Enterprise 10.6) | HEC preset ack rule; **verified 2026-12-14** against splunk/splunk 10.6.2.5 (http#114): a `true` is reported once, then the id reads `false`; a token without `useACK` returns no ackId |
| P2 | Indexer acknowledgment is supported in Splunk Enterprise only. Splunk Cloud supports it for Kinesis Firehose. | same page (`AboutHECIDXAck`, LATEST) | D3 |
| P3 | Azure Monitor's HTTP Data Collector API lost support on 2026-09-14. The replacement is the Logs Ingestion API (DCR, optional DCE, Entra ID OAuth), with a limit of 1 MB per call. | Microsoft Learn, "Migrate from the HTTP Data Collector API to the Logs Ingestion API" | Sentinel preset targets the Logs Ingestion API only |
| P4 | Security Lake custom sources take Parquet objects, one OCSF event class per object, under `ext/<source>/<sourceVersion>/region=<r>/accountId=<id>/eventDay=<YYYYMMDD>/` (UTC day), zstd preferred, data pages up to 1 MB uncompressed, row groups up to 256 MB. | AWS, "Collecting data from custom sources in Security Lake"; the `<sourceVersion>` segment is not on that page but is in the location `CreateCustomLogSource` returns | Security Lake layout; **verified 2026-12-15** (SL1 below; the first version of this premise lacked the version segment) |
| P5 | Security Lake custom sources accept OCSF 1.3 and earlier. | same AWS page ("OCSF version 1.3 and earlier") | D4 |
| P6 | The latest OCSF release is 1.10.0 (2026-11-20). 1.9.0 deprecated Account Change (3001) for User Management (3007). So a Security Lake build cannot emit 3007. | `ocsf/ocsf-schema` releases; the 1.10.0 release is tagged `1.10` upstream (commit 2d20903), 1.3.0 is tagged `1.3.0` (c8bde8c) | version pinning |
| P7 | **Verified 2026-12-14, second half false.** rsyslog 8.2610.0 with librelp 1.15.0: when the receiver dies, `omrelp` resends every unacknowledged message, but only once it next has a message to send. When rsyslog itself restarts (SIGTERM or SIGKILL), messages already sent and not yet acknowledged are lost with every action queue type (in-memory, disk-assisted with `saveOnShutdown`, pure disk with `checkpointInterval=1`): they live only in librelp's in-memory send window. Messages still queued and not yet sent survive SIGTERM with a disk-assisted queue and SIGKILL with a pure disk queue. | 11 scenarios against rsyslog in a container; harness and raw output in the syslog connector's `test/p7/` and `docs/premises.md` | RELP admission, D11 |
| P8 | SaaS audit APIs keep events for a bounded window, and some publish events late. Each vendor either offers a cursor ordered by publish or ingest time, or documents a maximum publish delay, or neither. | **UNVERIFIED**: per vendor, in each source's PR | poll admission rule |
| P9 | Splunk HEC rejects a batch with a bad event as 400 with `invalid-event-number`: events before it are indexed and the rest are not. Whether that response carries an `ackId` is unknown. | **Verified 2026-12-14** (http#114): the 400 carries an ackId except when N=0; events before N are indexed. Codes 6, 12, 13, 15 report N 0-based; **code 7 (incorrect index) reports N 1-based** | HEC partial failure |
| P10 | OpenTelemetry exporters retry for a bounded time, and their sending queue is in memory unless a persistent storage extension is configured. | **Verified 2026-12-15** against Collector contrib 0.167.0 and the Go SDK (log v1.48.0), with corrections: the bound applies to the persistent queue too, the Collector's default is about 5 minutes, and HTTP 500 is permanent. See [the OTLP premises addendum](20261215-security-data-connectors-otlp-premises.md) (O1 to O13) | OTLP sender profiles |

## Design

### Layer 1: ingestion primitives

#### 1a. Syslog source (new standalone connector, `syslog`)

- Listeners: RELP, TCP (RFC 6587 octet counting and non-transparent framing), TLS over TCP (RFC 5425), UDP (RFC 5426).
  Parsers: RFC 5424, RFC 3164 with a configured year and time zone, and `raw`. The parser is one Go package, shared
  with a `syslog.parse` processor for syslog lines arriving through other transports (Kafka, S3). This answers the
  processor gap pack's `parse_log` row ("demand not evidenced"): this track is that demand.
- Parse failure: with `parse: strict` (the default), the record goes to the DLQ with `syslog.parse_failed` and the raw
  bytes. With `parse: raw-on-failure`, the raw line passes on with a `syslog.parse.error` metadata key. Never dropped.
- **Non-transparent framing** (a newline ends a message) splits a message that contains a newline, and the head
  fragment cannot be told apart from a whole message. Refused unless `framing.allowNonTransparent: true` is named
  (`syslog.framing_ambiguous`). When named, under `parse: strict` a continuation frame (no valid `<PRI>` header) fails
  to the DLQ with `syslog.frame_invalid`, but the head fragment goes downstream truncated; the option's documentation
  says so. Octet counting has no such ambiguity.
- **The ack rule per transport.**
  - RELP: the source sends the RELP response for a message only after `Source.Ack` for its record. A Conduit crash
    leaves the message unacknowledged and the sender resends it when it next has traffic (P7). **A sender restart
    loses every message in its RELP send window** (P7): rsyslog keeps that window only in memory, whatever its queue
    type. Because the source holds each response until `Source.Ack`, up to the sender's window of messages is in that
    state whenever the pipeline is behind. No sender profile closes this, so RELP, like TCP and UDP, is an
    unacknowledged transport for sender restarts: **refused unless `transport.allowSenderWindowLoss: true`** is named
    (`syslog.relp_window_unprotected`), and its documentation states the loss (up to `windowSize` messages per sender
    restart). What RELP still gives over TCP: a Conduit crash alone loses nothing, because the sender resends its
    window once it next logs. But an idle sender keeps that window in memory until then, so a Conduit crash followed
    by a sender restart before its next message loses the window (P7, S11). A network break was not tested and is
    treated like a Conduit crash until it is. A `sender.profile` is
    still required, for the queue and retry window: messages still queued at the sender survive its restart only with
    a pure disk queue (SIGKILL) or a disk-assisted one (SIGTERM), and an outage longer than the retry window loses data
    at the sender (`syslog.sender_cannot_replay`). Decision D11 (in _Decisions_) chose this named opt-in over refusing
    rsyslog senders or building a Conduit-side spool (a write-ahead to local disk with fsync before the RELP response,
    which narrows the window to the fsync time but does not close it); the spool stays a possible later design shared
    with webhooks.
  - TCP and TLS: syslog over TCP has no application ack. A Conduit crash loses what Conduit had read but not acked.
    **Refused unless `transport.allowUnacknowledged: true`** (`syslog.transport_unacknowledged`, naming RELP as the
    narrower alternative: it loses only on a sender restart).
  - UDP: the same rule. When opted in, the source exports the socket's overflow counter (`SO_RXQ_OVFL` on Linux) as
    `conduit_syslog_udp_socket_overflow_total`. That counts drops at the socket buffer only. Loss on the network is not
    observable, and the opt-in's documentation says so. On a platform without the counter, Open refuses UDP
    (`syslog.udp_overflow_unobservable`).
  - Decision D2 asks whether TCP and UDP are admitted at all.
- Backpressure: RELP uses its window. TCP stops reading. UDP cannot push back.
- Shutdown (invariant 7): stop accepting connections, drain read records to ack, send RELP responses, close.

#### 1b. S3 notification source (`s3` gains `mode: notifications` and object readers)

Lossless S3 change capture, which the listing mode cannot provide. Two pieces of new data-path work in `s3`:

**Object readers.** Today `s3` emits one record per object. This adds readers that split an object into records:
JSON lines, gzip, CloudTrail's `Records` array, Parquet. Position: (object key, version id, record index). A restart
inside an object resumes after the last acked record index. A reader that fails partway fails the object to the DLQ
with `s3.reader.<format>_failed` and the byte offset; it never emits a partial object as complete. Fuzz targets for
every reader.

**Notification intake.**

- Reads S3 event notifications from SQS: direct, SNS-wrapped, or EventBridge-wrapped (configured, not guessed). Key
  decoding is per envelope: S3 and SNS bodies carry the key URL-encoded (a space as `+`, a `+` as `%2B`), EventBridge
  bodies carry it as stored, so decoding an EventBridge key would turn a `+` into a space (N2).
- **Ack rule:** the SQS message is deleted only after every record of every object it names is acked. While reading,
  the source extends the message's visibility timeout. SQS caps a message's total visibility at 12 hours from its first
  receive, and the time already spent counts, so each extension is at most 43200 s minus the time since the first
  receive; the source computes it rather than asking for 12 hours, which SQS refuses (N4). A message whose objects take
  longer becomes visible again and is received again. The source recognizes its own in-flight message by id, keeps the
  newest receipt handle, and does not start a second read. An older handle can still delete the message (N4), so
  safety does not come from the handle: deletion is gated on every record of every object the message names being
  acked, and the source assumes one consumer per queue, so no other copy of the message is in flight when it deletes.
  A second consumer splits notifications between pipelines; that misroutes, cannot be detected from SQS, and with a
  stale handle one consumer could delete a message the other is still reading, so the docs require one consumer per
  queue.
- **Start and mode switches.** A new pipeline runs the listing snapshot first and then watches the queue with `W` at
  the snapshot's cut. `notifications.start: now` skips the objects already in the bucket (a named opt-in, approved by
  DeVaris on 2026-12-15). A pipeline that has a listing position is refused in notification mode, during the
  snapshot (`s3.notification.mode_switch_mid_snapshot`) and in change capture (`s3.source.mode_switch_requires_reset`);
  the fix is a reset to a new snapshot. Starting from the change capture position would inherit listing mode's
  best-effort gap below `S` (an object that became visible late by more than the lookback stays missed), so the
  switch is refused rather than documented (decided by DeVaris, 2026-12-15). The listing gap itself is tracked in
  `conduit-connector-s3` #1183.
- **Queue checks at Open and every `notifications.verifyInterval`** (default 10 min):
  - `RedrivePolicy` set on the queue: repeated receives can move a notification to the queue's own DLQ, where Conduit
    never reads it. Refused (`s3.notification.queue_redrive`) unless the redrive DLQ is configured as a second input,
    which the source then reads too.
  - `MessageRetentionPeriod`: the position records the time of the last successful receive. On Open, if the pipeline
    was stopped longer than the retention period minus a margin, messages may have expired. The source logs
    `s3.notification.retention_exceeded` and reconciliation (below) delivers the objects those messages named; nothing
    here relies on the messages surviving. With reconciliation turned off, the same condition stops the pipeline
    instead, because nothing else would recover those objects. While running, the oldest `SentTimestamp` among the
    messages the source receives, reported with `ApproximateNumberOfMessages`, above half the retention period raises
    the `s3.notification.retention_at_risk` alert. That age is a lower bound on the oldest message in the queue (a
    message not received yet can be older); `ApproximateAgeOfOldestMessage` is a CloudWatch metric, not a queue
    attribute (N5). Stopping would not stop SQS from expiring messages, so the alert does not stop the pipeline.
  - Bucket routing: `GetBucketNotificationConfiguration` (or the SNS subscription or EventBridge rule) must route the
    configured events to this queue. If not: `s3.notification.unrouted`. If the check cannot run (AccessDenied on a
    cross-account log-archive bucket, missing EventBridge or SNS permissions): `s3.notification.route_unverifiable`.
    Both stop the pipeline. `notifications.routeCheck: skip` is the named way past the second; it requires
    reconciliation (below).
- A notified object that is missing when read: `s3.notification.object_missing`. Stops. Never skipped. With versioning
  off and the object overwritten between notification and read, the read gets the new bytes; Open refuses an
  unversioned bucket unless the operator sets `notifications.objectsImmutable: true` (log buckets usually are).
- A message the source cannot parse stops the source with `s3.notification.unparseable` and is not deleted. There is no
  source-side DLQ. With a redrive policy and its DLQ read as a second input, SQS moves the message there after
  `maxReceiveCount` receives, where it stops the source again until the operator removes it.

**Reconciliation (the backfill for what notifications missed).** Loss of notifications before Conduit sees them (a
queue purge, a routing change during the check interval, an expired message, downtime past retention) is invisible to
the queue checks. So reconciliation is **on by default**, and it works from a **watermark**, not a fixed horizon:

- The position holds a reconciliation watermark `W`: every object last modified before `W` is known delivered.
- Each pass lists objects modified in [`W - margin`, `now - settle`) and delivers every one with no delivered
  notification. The pass's target, `now - settle`, is a candidate. `W` moves to it, in the position, only after every
  record the pass emitted is acked; notification records acked meanwhile carry the last committed `W`, never the
  candidate. So a crash mid-pass resumes from the old `W` and repeats the pass (duplicates, never a skip).
  `// Invariant 2: the reconciliation watermark only advances past objects whose records are all acked.`
  Chaos test: kill -9 mid-pass, with notification records interleaved, then check that no object below the resumed
  `W` is undelivered.
- **Multipart uploads.** S3 lists a multipart upload by the time it was initiated, not completed (the s3 README,
  listing mode). An upload initiated before `W - margin` and completed after `W` moved would sit below `W` forever.
  So `W` never passes the initiation time of an upload still in progress (`ListMultipartUploads` under the same
  prefixes), with the same bound listing mode uses: an upload pending longer than `cdc.maxPendingUploadAge` stops the
  source unless `allowMissedUploads` is named. Guard marked `// guard: reconcile-pending-uploads`, with a test that
  fails when the guard is removed.
- With these rules, `W` never passes an object that was not delivered, so a purge of a backlog of any age, or downtime
  of any length, is covered by the next pass.
- The delivered set covers only objects since `W`, keyed by (key, version id), so it is bounded by the pass interval
  times the object rate, not by bucket size. If it would pass `reconcile.maxTracked` (default sized in the PR), the
  source runs a pass early; if a pass cannot bring it under the limit, it stops with `s3.reconcile.set_limit`.
- S3 cannot list by time, so reconciliation needs a key layout partitioned by time (`reconcile.prefixTemplate`, for
  example CloudTrail's `AWSLogs/<account>/CloudTrail/<region>/YYYY/MM/DD/`) or a prefix small enough to list. Open
  refuses a configuration it cannot list by time with `s3.reconcile.unbounded_listing`. The template is only safe if a
  key's date is its write date. A producer that partitions by event time writes late objects into old date prefixes,
  which reconciliation never lists again. So:
  - The template's time zone is a setting (`reconcile.templateTimeZone`, default UTC).
  - The producer is declared: `reconcile.producer` is one of `cloudtrail`, `vpc-flow-logs`, `logpush` (producers
    with a write-time layout, each verified against real objects in its PR, per D10) or `other`. Only a declared
    write-time producer may use `reconcile.prefixTemplate`. With `other`, reconciliation lists the configured prefix
    in full, and Open refuses a prefix it cannot list in full with `s3.reconcile.unbounded_listing`. A producer value
    whose layout has not been verified yet is refused (`s3.reconcile.producer_unverified`).
  - Every notified key is checked in both directions: if its template date differs from the notification's
    `eventTime` date by more than `reconcile.templateTolerance` (default one day), earlier or later, the source stops
    with `s3.reconcile.template_mismatch`. CloudTrail writes by delivery time, so its layout passes.
  - Each pass lists every date prefix from `date(W - margin) - tolerance` to `date(now) + tolerance`, and selects
    objects by `LastModified` at or after `W - margin`, not by the key's date. An object whose key date is within the
    tolerance of its write date is in the listed range: a late key in yesterday's prefix and a forward-dated key in
    tomorrow's are both listed.
  - The check runs on every notified key, so it samples the producer's behaviour; it cannot see an object whose
    notification was lost, which is the object reconciliation exists for. A miss therefore needs two faults at once:
    a producer that writes one object outside the tolerance while its notified objects conform, and that object's
    notification lost. Closing it means listing the whole bucket. DeVaris accepted this residual as D10, for
    declared write-time producers only (see `reconcile.producer` above and _Decisions_).
  - Tests, one per direction: a key written today into yesterday's prefix with its notification dropped, and a key
    written today into tomorrow's prefix with its notification dropped; each is delivered by reconciliation, and each
    fails when the listed range is cut back to the key-date window.
- Turning reconciliation off needs `notifications.reconcile: none` with `notifications.allowUnreconciled: true`.

Listing lateness, the problem the README describes for listing mode, only delays a backfill: `settle` covers it.
UNVERIFIED: the delivered-set size for a busy organization CloudTrail bucket at a 10-minute pass interval; measured in
the PR.

#### 1c. Webhooks and Firehose

The `http` webhook source answers only after ack and requires sender profiles. It needs its first release. Add a
`firehose` sender profile for Amazon Data Firehose HTTP endpoint delivery. UNVERIFIED: Firehose's retry duration and
response deadline; verified in that PR.

#### 1d. OTLP logs receiver (new standalone connector, `otlp`)

gRPC and HTTP OTLP logs (protobuf, and OTLP/JSON on the same `/v1/logs` path, DeVaris 2026-12-15: a 415 would make the
sender drop the batch). The export response is the ack: the receiver answers only after `Source.Ack` for every record
of the request. As with webhooks, the guarantee ends at the sender's retry and queue (P10), so `sender.profile` is
required. A profile declares the queue type, the retry limit (the Collector's `max_elapsed_time`) and the client's
export timeout. The behaviour below is verified against the Collector in the
[OTLP premises addendum](20261215-security-data-connectors-otlp-premises.md) (O1 to O13).

- `collector-persistent-queue` (a Collector whose sending queue has `storage`) is admitted when its declared retry
  window is `sender.retryWindow: unlimited` (the Collector's `max_elapsed_time: 0`, retry forever) or at least
  `minSenderRetryWindow` (default 1 h, floor 15 min, as for the webhook source). `0` is refused, as in the webhook
  source, where it means no retries. The queue deletes an item when `max_elapsed_time` runs out, persistent or not (O7),
  and the Collector's default window is about 5 minutes (O7c), so a Collector at its defaults is refused. SDK exporters
  (in-memory, give up after their export timeout, O10) and Collectors with an in-memory queue or a short window are
  refused (`otlp.sender_cannot_replay`) unless `sender.allowVolatileQueue: true` is named. An outage longer than the
  declared window loses data at the sender, as with webhooks.
- `ackTimeout` must be below the declared export timeout (`otlp.ack_timeout_exceeds_deadline`). On gRPC the receiver
  also sees the caller's own deadline (O5) and answers before it, logging a profile that declared a longer one.
- **Answers.** Success only after every record of the request is acked. Every other condition (`ackTimeout`,
  back-pressure, shutdown, a stalled pipeline, any internal error) is answered gRPC `UNAVAILABLE` with `RetryInfo` or
  HTTP 503 with `Retry-After`. Never HTTP 500, 400 or 413, gRPC `INVALID_ARGUMENT` or `RESOURCE_EXHAUSTED` without
  `RetryInfo`, and never a partial success with rejected records: the Collector drops the data on each of them (O2, O3,
  O4). The retry hints are capped by the sender's `max_interval` (O1, O2), so back-pressure assumes a retry within it.
- **Decoding** uses the Collector's `pdata`, never strict protobuf decoding, which rejects a whole request over one
  invalid UTF-8 string that the Collector passes through (O9). A body that cannot be decoded at all becomes one record
  with the raw bytes and `otlp.malformed=true`, acked and then answered with success (DeVaris, 2026-12-15), logged at
  warn with `otlp.malformed_body`.
- **Mapping.** One record per LogRecord. The payload is OTLP/JSON of a one-record `LogsData` (resource, scope and record,
  exact by the OTLP/JSON rules: int64 as strings, bytes as base64). A record with a string that is not valid UTF-8 is
  emitted in the protobuf payload format with `otlp.invalid_utf8=true`, because JSON cannot carry those bytes (O9').
  `opencdc.createdAt` is the record's time, else its observed time, else unset; the Collector does not fill observed
  time for OTLP input (addendum, "Also observed").
- **Oversized requests fail closed and can be recovered** (addendum O14 to O17). `maxRequestBytes` (default 64 MiB,
  decompressed) is decided by the receiver: HTTP reads at most that much and answers 503 with `Retry-After`, never 413;
  gRPC answers `UNAVAILABLE` with `RetryInfo`. Both log `otlp.request_too_large` with the size and the limit (a coded
  log line). The sender keeps the item and retries, so raising `maxRequestBytes` within its window loses nothing
  ([runbook](../operations/otlp-request-too-large.md)). The gRPC library's own limit, `maxRequestHardCap` (default 256
  MiB, with `maxConcurrentStreams` bounding memory), sits above it; a request beyond the hard cap is refused by the
  library before the receiver runs and dropped by the sender. The receiver detects it and stops with
  `otlp.request_over_hard_cap`; any other answer the library gives before the receiver runs (an unknown compression, an
  unreadable body) stops it with `otlp.request_refused_by_library`. Both bounded residuals were accepted by DeVaris, as
  two separate decisions: the hard cap on 2026-12-15 (option (a), recorded on #3806), and the other library refusals on
  2026-12-16 (extending option (a), recorded on #3808). The numbers, the alternatives and both decisions are in the
  addendum.

Traces and metrics are out of scope until a user asks.

### Layer 2: destinations

#### 2a. SIEM presets on the HTTP destination

A **preset** is a named profile on the rebuilt `http` destination (timeouts, bounded retries, `Retry-After`,
idempotency keys, status classification, a pinned host):

```yaml
# names are proposals
destination: http
settings:
  preset: splunk-hec
  url: https://splunk.example.com:8088
  auth.token: ${SPLUNK_HEC_TOKEN}
  splunk.ack: indexer   # indexer (default) | accepted (named opt-in, see D3)
```

A preset fixes:

1. Request shape, batch encoding, and maximum batch bytes and records (Sentinel: 1 MB per call, P3).
2. Auth: static token, OAuth client credentials (Entra ID, Google service account), or an HMAC signature.
3. Response classification, including **partial failure in any status**. A 2xx whose body reports per-record failures
   is parsed per record. A 4xx that reports which record failed is split: for Splunk HEC's `invalid-event-number` N
   (P9), record N goes to the DLQ with the vendor's reason and records after N are resent. Records before N are acked
   only if the response carries an `ackId` that later returns `true`; without one they cannot be confirmed and are
   resent (duplicates, at-least-once). Errors are classified by the vendor's code, not only the HTTP status: an error
   about the request or configuration (for HEC, an incorrect index, an invalid token, a disabled token) stops the
   destination with `http.preset.config_rejected` instead of sending records to the DLQ one at a time; only an error
   about one event's data goes to the DLQ. UNVERIFIED: the HEC code list; verified in a container. A response the
   preset cannot attribute to records fails the whole batch as retryable or terminal; it never marks records
   written.
4. **The ack meaning**, below.

Initial presets (order set by D1): `splunk-hec`, `sentinel` (Logs Ingestion API only, P3), `google-secops`,
`crowdstrike-ngsiem`, `panther`, `xsiam`, `sumo`, `qradar`, `rapid7`. Elastic and OpenSearch keep their own connector.

**The ack rule for presets (invariant 1).** Each preset declares what its success response means: `durable` (the
system says it stored the data), `acknowledged-async` (success needs a second call, as with Splunk indexer
acknowledgment), or `accepted` (queued, no durability statement). The destination acks a record only when its
preset's condition holds. For `acknowledged-async`, the destination keeps the batch pending, polls the ack endpoint,
and acks records only on `true`; after `ack.timeout` the batch is resent (at-least-once, may duplicate). Presets
whose only mode is `accepted` open only with `<preset>.ack: accepted` named. Every preset except Splunk has an
UNVERIFIED ack class; each preset's PR establishes it against the real service, and a preset without a verified class
does not ship. Showing the ack mode in pipeline status is an engine change (see _Delivery model_); until it ships, the
connector logs the mode at Open and exports it as a labelled gauge.

#### 2b. Security Lake (`s3` gains `layout: security-lake`)

Depends on two pieces of object-storage family work that do not exist yet: **typed Parquet columns** (the `s3` writer
writes string columns today) and **zstd**. The layout does not ship before both.

- `unmapped` is written losslessly as a map from the original field path to its JSON-encoded value, so any source
  value survives typed columns. Property test: decoding `unmapped` from the Parquet object returns every source field
  the pack did not place, byte for byte.
- Types come from the OCSF schema, derived by the writer. Records arrive as plain structured OCSF events with no
  record schema attached. The writer looks up the generated schema for the record's `metadata.version` and
  `class_uid` (`ocsf.AvroSchema` in `conduit-processor-ocsf-validate`), JSON-encodes `unmapped` and the values the schema
  types as strings (objects deeper than depth 4, `json_t`), and writes typed Parquet. It refuses a record whose
  (version, class) has no generated schema (`securitylake.schema_missing`) or that does not fit it after that
  encoding (`securitylake.schema_mismatch`). Packs attach no schema: `conduit-processor-sdk`'s schema-encode
  middleware, on by default, would infer and register a new schema version under the same subject whenever a record's
  structured `unmapped` did not fit the string-typed field, silently replacing the OCSF schema (review of #3799,
  2026-12-14).
- One OCSF class per object, partitioned
  `ext/<source>/<sourceVersion>/region=<r>/accountId=<id>/eventDay=<YYYYMMDD>` by the record's own UTC event time.
  The `<sourceVersion>` segment is part of the location Security Lake returns for a custom source, and the provider
  role can write only under it (SL1, corrected from P4). A record whose `class_uid` has no configured custom source:
  `securitylake.class_unrouted`. No parseable event time: `securitylake.time_missing` (never ingest time).
  `metadata.version` other than the built-in 1.3.0 schema: `securitylake.schema_missing` (newer than 1.3:
  `securitylake.ocsf_version_unsupported`, P5).
- **The writer enforces class and version; the lake does not.** A custom source is created for one class, but an
  object of another class or another OCSF version under its location is accepted: the Glue crawler merges the
  schemas into the source's table and the rows are queryable there (SL5, SL6). So these refusals are the only
  guard, and they fail closed.
- **`accountId`** comes from the configuration (decided 2026-12-15). A record whose `cloud.account.uid` is set and
  differs is refused with `securitylake.account_mismatch`; a record with no account goes to `accountId=external`, as
  AWS advises for data from outside AWS.
- **Objects are cut by time and size** (decided 2026-12-15): small objects work but are expensive, since typed OCSF
  has thousands of leaf columns and a 5-row object is about 0.9 MB (SL3). A connector cannot hold records across
  `Write` calls without acking them, so the time window is whatever batches records before `Write`, which differs per
  engine; the writer cuts each batch it is handed into objects of at most **64 MiB** (below):
  - **Classic engine.** The SDK batches: `sdk.batch.delay` (time) and `sdk.batch.size` (count), from this
    destination's settings. The engine has no ack stall timeout on this path. At `Stop` the SDK waits up to one
    minute for the last record and flushes for at most one more (`conduit-connector-sdk` v0.18.2 `destination.go`,
    `stopTimeout`); records still unacked at `Teardown` are not acked and are delivered again after the restart.
  - **arch-v2.** The funnel batches the destination itself with the pipeline's `sdk.batch.*` (or the connector spec's
    defaults, 1000 records and 1 second) and sets the plugin's own to 0 (`pkg/lifecycle-poc/funnel`). On arch-v2, users
    must set `sdk.batch.size: 100000` and `sdk.batch.delay: 5m` in the pipeline: the connector sees neither, so it can
    neither apply nor check them. Records waiting in the funnel's window are not yet written, so the window's length is
    not bounded by a timeout. What is bounded is the time between handing a flush to `Write` and its acks:
    `destinationStallTimeout` (one minute, `destination_ahead.go`). On the synchronous paths (fan-out to several
    destinations, the DLQ, the flush in `Close` at stop) each `Ack` wait is bounded by it; on the pipelined path it
    fires when the write-ahead bound (`(maxInFlightFlushes+2)` flushes) is full and no ack came for a minute. Either way
    the pipeline stops with `pipeline.destination_withheld_acks` and nothing of the flush is acked upstream (redelivered
    on restart; fail closed, never loss). At stop, the drain replays nothing itself: flushes whose acks did not arrive
    are dropped unacked and the source resumes from its last acked position.
  - **The object bound.** Measured on an Apple M3 Max against a local MinIO (2026-12-15) with the harness in
    [fixtures/20261214-security-data-connectors/sl-measure](fixtures/20261214-security-data-connectors/sl-measure/)
    (`gen` encodes N synthetic OCSF 1.3.0 Authentication events with 1 KB random messages through the `s3` writer's
    own `typedparquet.CompileColumns(ocsf.AvroSchema(3002))` path and prints the time per phase; `put` times
    `PutObject` of the file, three times, with `If-None-Match: *`). A 256 MB object (380 000 events) took about 32 s
    to encode (normalize 3.6 s, column append 20.2 s, Parquet write 8.5 s; 7 GB peak memory) and 2.6 to 3.5 s to
    put; a 64 MB object (95 000 events) 5.8 s to encode and 0.6 s to put. That is about 680 bytes per event on disk
    (257 698 488 bytes / 380 000; 65 246 834 / 95 000). 256 MB leaves too little margin under one minute on a slower
    CPU or link, so the layout cuts objects at 64 MiB (decided by DeVaris on 2026-12-15; Security Lake asks for row
    groups up to 256 MB, smaller objects are allowed).
  - **How the cut is reached.** The window is a record count and a delay, and the destination's general defaults
    (1000 records, 1 second) cut objects far below 64 MiB. The recommended settings are `sdk.batch.size` 100 000
    (about 64 MiB at the measured 680 bytes per event) and `sdk.batch.delay` 5 minutes, set in the pipeline on either
    engine. The layout cannot apply them as defaults: a connector cannot tell an explicit `1000` or `1s` from the
    spec default, and on arch-v2 it sees no batching at all. So it changes neither, and at Open logs
    `securitylake.small_objects` when the settings it sees are below the recommended ones, and
    `securitylake.batch_unseen` when it sees none (always on arch-v2). It does not refuse (D13, decided). The 64 MiB
    bound itself is enforced by bytes:
    the writer encodes a batch per class and directory, and an object
    larger than 64 MiB is split in two until every object is at most 64 MiB, so larger events make more objects per
    window, never larger ones. A flush is written object by object; on arch-v2 a flush that holds many objects takes
    their time together, so keep the pipeline's `sdk.batch.size` such that a flush encodes and uploads well under a
    minute. A flush that takes longer fails closed as above.
- **No Open probe under the lake location, and no overwrite without it.** The `s3` destination's conditional-write
  probe writes
  `<prefix>/.conduit-probe/<uuid>` and deletes it. Under a custom source's location the provider role cannot delete
  (it has `PutObject`, `GetObject`, `PutObjectAcl` only), and the lake's lifecycle rule covers only
  `ext/<source>/<sourceVersion>/region=`, so every Open would leave a probe object that never expires (SL8). The
  layout does not probe. Without the probe, an overwrite still needs two writes to the same key, and object keys are
  unique by construction (`<UnixNano>-<writer id>-<counter>.parquet`: the write time, a random id per writer and a
  counter), so a redelivered batch is a new object, a duplicate, never a replacement. The writer also keeps sending
  `If-None-Match: *` on every `PutObject`, which AWS S3 enforces, so a collision would fail with
  `s3.destination.key_exists` (records not acked) rather than replace an object; the layout's PR tests this.
- Ack: when the object holding the record has been written. Object commit comes from the object-storage family.
- **Credentials.** Security Lake gives each custom source a role to assume, with an external ID. `s3` has no
  assume-role settings today, so this adds `aws.assumeRole.arn` and `aws.assumeRole.externalId` (new configuration
  surface, documented and validated like the rest). Assuming the role needs base credentials. A standalone `s3` gets
  none from the host: ambient credentials, including web identity (IRSA) and instance profiles, are the AWS default
  chain, which only `builtin:s3` may use (`docs/operations/ambient-credentials.md`; anything else refuses with
  `connector.ambient_credentials_disabled`). So a standalone build needs static base keys. Decision D8. The provider
  role's `MaxSessionDuration` is one hour, so the writer refreshes the assumed credentials; deleting the custom source
  deletes the role and invalidates sessions already issued (`InvalidAccessKeyId`), which the writer reports as
  `auth_rejected` (SL7).

#### 2c. Lakes

Snowflake, Databricks, BigQuery, ClickHouse and Iceberg are general catalog work (v0.23 catalog plan). This design asks
only that each lands with an OCSF example pipeline.

### Layer 3: processors

#### 3a. OCSF mapping packs (standalone WASM processors, `ocsf-<family>`)

- One processor per source family (`ocsf-cloudtrail`, `ocsf-okta`, `ocsf-vpcflow`, ...), in Go against OCSF types
  generated for a pinned schema version, with unit tests per event type.
- Each record sets `class_uid`, `category_uid`, `activity_id`, `type_uid`, `time`, `severity_id`, `metadata.version`
  and `metadata.product`. It attaches no record schema (see 2b). Source fields the mapping does not place go to
  `unmapped` with their original path (invariant 6).
- A value the target cannot hold fails the record to the DLQ with `ocsf.<family>.<field>_unconvertible`. A record
  whose event type the pack does not know maps to the Base Event class (0) with everything in `unmapped`, counted per
  type.
- Packs are versioned by (pack version, OCSF version). Two OCSF versions are two builds (D4). The 1.3 build maps
  identity changes to Account Change (3001); the current build uses User Management (3007).

#### 3b. `ocsf-validate` (standalone WASM processor)

Validates a record against an embedded OCSF schema of a configured version: required attributes, types, enum values,
class membership. Failure goes to the DLQ with the path and the rule broken. It runs after every pack in the
reference pipelines and in each pack's tests.

#### 3c. Reduction

- What exists: `filter` with conditions, `field.exclude`. Filtering is intended loss and stays explicit. Counting it
  per processor needs a new engine metric, `conduit_processor_filtered_total` (engine work, Tier 1, waits for a Conduit
  release). Until then the reference pipelines measure reduction with benchi from records in and out.
- No sampling processor ships in this track. Sampling audit logs drops evidence and needs its own design.
- With the state layer: dedup with TTL (v0.25); windowed aggregation for high-volume classes such as flow logs and DNS
  (v0.27).

#### 3d. Enrichment

- With the state layer (v0.25): lookup tables (asset inventory, identity, IOC lists) and stream-table joins.
- GeoIP: a processor that reads an operator-supplied MaxMind-format database file. Conduit does not bundle a database;
  UNVERIFIED: the license terms of the free databases. No match passes the record through with a metadata flag. A
  missing or unreadable file fails Open.

### SaaS audit-log sources on the HTTP/SaaS family core

`ROADMAP.md` v0.25 plans Shopify and GitHub connectors "on the HTTP/SaaS family core". The polling kit this track needs
is the polling half of that core, not a separate package. It is built once, in the `http` connector's repository
beside `httpcore` (the HTTP family core design's rule: a shared package inside the repository until a second
connector needs it, then its own module), and extracted when the first SaaS source starts. It provides:

- **Auth:** API key, OAuth2 client credentials, OAuth2 with refresh token (kept in the position, never logged), JWT.
- **Checkpoint:** a time window or an opaque vendor cursor, in a versioned position (invariant 2).
- **Pagination and rate limits:** link-header, cursor and offset pagination; token-bucket limiting; `Retry-After`;
  bounded backoff. A page fetch that keeps failing stops with `poll.fetch_failed`. It never skips the page.
- **Retention gap (fail closed):** if the checkpoint is older than the vendor's retention, or the vendor rejects the
  cursor as expired, the source stops with `poll.cursor_expired`, naming the first time that can no longer be read.
  The only way past it is `poll.allowGap: true` (named like `logrepl.allowWALGap`), and the source then emits a gap
  marker record.
- **Late events (fail closed).** Admission is checked when the source is generated and recorded in its manifest
  (P8). Every admitted vendor must give each event a stable, unique id. Then:
  1. **An ordered cursor** by publish or ingest time: admitted. Lateness cannot cause a miss.
  2. **Only a documented maximum publish delay** `D`: **refused by default** (`poll.ordering_unbounded`). An event
     published later than any re-read horizon is missed with no signal, and no finite horizon closes that. Admitted
     only with `poll.allowBoundedDelay: true` named, and then: the source never closes a window that ends later than
     `now - D`; an **audit pass** re-reads closed windows within `poll.auditHorizon` (at least `2 x D`), delivers any
     event it finds that was not delivered, and stops with `poll.delay_bound_exceeded`. The option's documentation
     states what remains: events later than the audit horizon. D9 declined this option on 2026-12-14, so it is not
     implemented; the text stays as the design to use if a vendor is reconsidered.
  3. **Neither:** not admitted (`poll.ordering_unknown`). No setting admits it.
- **Bounded position state.** The audit pass keeps delivered ids only within `poll.auditHorizon`. If the set would pass
  `poll.maxTracked`, the source stops with `poll.audit_set_limit` rather than drop ids. Sized per vendor in its PR.
- **Backfill:** a configured start time.

Each vendor source is a thin connector generated against the core with `conduit connector generate --from-openapi`
(a v0.24 CLI item; `conduit generate` produces pipeline configurations, not connectors), reviewed like any other PR,
and certified with recorded fixtures (pagination, rate limiting, an expired cursor, an empty window, a late event), an
acceptance test on the fixtures in every PR, and a scheduled run against a live account where one exists (D6).

Candidate first set (order set by D1): Okta System Log, Microsoft Entra ID and Microsoft 365 audit, Google Workspace,
GitHub audit log, 1Password, Slack audit, Atlassian, Salesforce, Duo, and the Anthropic and OpenAI compliance APIs.
Cloudflare Logpush (S3 or HTTP) and AWS GuardDuty and Security Hub (EventBridge to SQS) need no poller.

### Registry

Add a `security` category and an `ocsf` capability to the registry manifest. Additive fields only.

## Delivery model

Connectors and processors are plugins, so most of this track ships continuously: each item is released when it passes
its own gates, and users install it without upgrading Conduit.

**On its own cadence:**

- **Standalone connectors** (`syslog`, `otlp`, each SaaS source) and **standalone WASM processors** (every
  `ocsf-<family>`, `ocsf-validate`, `syslog.parse`): own repository, own tags, published through the connector release
  gate.
- **The HTTP/SaaS family core**: released with the `http` connector until it is extracted.
- **Changes to built-in connectors** (`s3` readers, notification mode, Security Lake layout): released from the
  connector's repository as a standalone build first. An unprefixed plugin name resolves to the standalone plugin and
  falls back to the built-in only when no standalone plugin is installed (`pkg/plugin/connector/service.go`,
  `newDispenser`, `PluginTypeAny`; any other standalone error propagates). The built-in copy follows at the next
  Conduit bump. Two consequences, in _Upgrade and rollback_: installing the standalone build moves every unprefixed
  `s3` pipeline on that host to it, and a standalone `s3` gets no ambient credentials (D8).

**Waits for a Conduit release:**

- Engine changes: ack mode in pipeline status; `conduit_processor_filtered_total`.
- CLI changes: `conduit connector generate --from-openapi` (v0.24). The generation workflow runs on a Conduit build
  that has it; the connectors it generates do not depend on it.
- The state layer: dedup and joins (v0.25), windows and aggregates (v0.27).
- Built-in copies of `s3` changes, which also bring ambient credentials to the new modes.

**Continuous generation for the SaaS long tail.** A scheduled workflow, per vendor on a work list: generates the
source against the core, runs its acceptance test on recorded fixtures, and opens a PR labelled `generated` with the
fixtures and the generator's version. Reviewed like any Tier 2 PR, merged on an approve and green CI, released through
the connector release gate. Nothing generated is released without review. Nightly runs against live accounts (D6)
open an issue on the source's repository when a vendor's API drifts.

**What still paces delivery:**

- **Registry signing.** A release reaches `conduit connector install` when the registry index is re-signed, which
  DeVaris does by hand. Users can install from the GitHub release before that.
- **The connector release gate**: `connector.yaml` version matching the tag, acceptance tests, chaos tests.
- **Minimum Conduit version.** A connector on a newer SDK or protocol may need a newer Conduit. The registry manifest
  records the minimum. UNVERIFIED: that `conduit connector install` refuses a connector the running Conduit cannot
  load; verified in the first release PR of the track.

**Order** (subject to D1), not tied to Conduit versions:

1. `http` release (webhook mode); syslog source (TCP, TLS and UDP behind D2's opt-in; RELP behind D11's opt-in) and
   `syslog.parse`; `s3` object readers and notification mode (standalone build); the `splunk-hec` preset (`sentinel`
   once D6 provides a test workspace); `ocsf-cloudtrail`; `ocsf-validate`.
2. Typed Parquet and zstd on the object-storage family, then the Security Lake layout and the CloudTrail reference
   pipeline.
3. The HTTP/SaaS family core's polling half and the generation workflow (after `--from-openapi`), then generated SaaS
   sources; OTLP receiver; remaining presets.
4. Enrichment and dedup with the state layer (v0.25), aggregation (v0.27); the registry `security` category.

`ROADMAP.md` gets one track entry that links here, plus the engine and CLI items above in their releases.

## Implementation findings (2026-12-14)

What the first builds found that this design did not say, or said wrongly. Each item is reflected in the merged code;
the sections above are not rewritten, so read this section with them.

**SDK limits (all sources and destinations).**

- **A source cannot send a record to the DLQ.** The source-side DLQ
  ([20261203-source-side-dead-letter-queue.md](20261203-source-side-dead-letter-queue.md)) is a design only. So
  section 1a's "parse failure goes to the DLQ" and section 1b's "reader failure goes to the DLQ" are not possible:
  syslog under `parse: strict` and an `s3` reader failure stop the source with the coded error instead. The DLQ
  route for syslog is `parse: raw-on-failure` plus an `error` processor on `syslog.parse.error` (syslog README). With
  the default `max-retries: -1`, a stopped source makes the pipeline loop between recovering and failing on the same
  input; a finite `max-retries` gives a degraded pipeline. The typed fatal error that ends the loop is
  #3791.
- **A destination's `Write` cannot answer per record.** SDK v0.18.2 acks `batch[:n]` and nacks `batch[n:]`. Section
  2a's "records after N are resent" is implemented inside the same `Write`: the preset resends records after N,
  confirms them by the ack rule, then returns `(N, err)`, so a redelivery or DLQ copy of them is a duplicate
  (DeVaris, 2026-12-14). A further rejection inside that tail is handled the same way, at most 16 times per `Write`.
  "`config_rejected` stops the destination with records unacked" depends on the DLQ policy until
  #3800 lets a destination declare a fatal code; the http README says to keep the default policy.
- **A standalone plugin cannot publish Conduit metrics.** The syslog UDP overflow counter is logged and served on an
  optional `metrics.addr`; the preset's ack-mode gauge reaches Conduit's registry only from a built-in copy. The Open
  log line is the signal for standalone plugins.

**Splunk HEC (http#114).**

- Ack ids restart at 0 on the same channel after a splunkd restart, and a load balancer without sticky sessions gives
  each node its own counter. One `true` could then confirm two requests. The preset accepts each ackId once per
  session: a repeated id, or any transport error, discards every waiting id, moves to a new channel and resends the
  waiting records. The client keeps cookies so cookie-based stickiness works; the README states the requirement.
- Code 7's 1-based event number is never trusted; code 7 is a configuration stop.
- HEC answers 200 and an ackId that turns `true` for an object with no `"event"` field, and does not index it. The
  preset always builds the envelope, so no record can produce that shape.

**Syslog (syslog#8).**

- P7 holds for a network break that resets the connection (S14: every message resent on a new connection); a silent
  partition long enough for TCP to give up was not tested. A single new message does not always prompt the resend; a
  sender that keeps logging does.
- `rsyslog-disk-queue` admits only a pure disk queue. A disk-assisted queue loses every queued, unsent message on
  SIGKILL (P7, S6) and is refused (`rsyslog-disk-assisted-queue`, `syslog.sender_cannot_replay`).
- Added code `syslog.sender_required`, matching the webhook source.

**S3 object readers (s3#1172).**

- A position inside an object needs more than (key, version id, index): it also carries the ETag and Last-Modified
  (unversioned buckets), the operation, the reader identity and the object's own listing position. The worst case at
  default settings is about 340 KB per record in flight; it is bounded by `cdc.maxEarlyObjects` and is not a loss
  path.
- Split records are keyed `<key>#<index>`. A delete or a shrinking overwrite leaves stale `<key>#i` records in a
  destination that upserts or deletes by key.
- New stop codes: `s3.reader.object_changed` (the version a resume needs is gone), `s3.reader.cursor_out_of_range`,
  `s3.reader.metadata_conflict`.
- **Parquet is refused** (`s3.source.config_invalid`). xitongsys/parquet-go panics in its own goroutines on malformed
  input, ignores column read errors and pads short columns with nulls; its last release is from 2021. The reader is to
  be rebuilt on `github.com/apache/arrow-go/v18/parquet`, the library the object-storage family already chose for
  writing, subject to DeVaris's dependency decision.

**OCSF (ocsf-validate#8).**

- The fully typed OCSF object graph exceeds `conduit-commons`' Avro complexity limit. The generated record schemas are
  typed to object depth 4; deeper objects, `json_t` values and generic objects are JSON-encoded strings, so nothing is
  lost, but a Security Lake query on a path deeper than four objects reads a JSON string.
- Records carry `unmapped` and the deeper values as JSON objects; the generated schema declares strings. So packs
  attach no record schema, and **the Security Lake writer (section 2b) derives the schema from `metadata.version` and
  `class_uid` and does the JSON encoding** when it writes typed Parquet. Mapping packs and the validator keep working
  on plain structured records, and SIEM destinations receive `unmapped` as an object.
- The validator refuses a repeated JSON key at any depth (`ocsf.validate.payload_invalid`): `encoding/json` keeps the
  last value, and a parser that keeps the first would read a value nobody validated.
- OCSF `constraints` (`at_least_one`, `just_one`) and observables are not checked yet; extensions fail as unknown
  attributes.

**S3 notification mode: corrections and the premises to verify before code (PR 0).**

Two corrections to section 1b (section 1b now states the corrected behaviour; these entries keep the reasons):

- **The queue's oldest-message age.** Section 1b first read `ApproximateAgeOfOldestMessage` "while running" to raise
  `s3.notification.retention_at_risk`. That is a CloudWatch metric, not a queue attribute. `GetQueueAttributes` does
  not return it; its attribute names are `All`, `Policy`, `VisibilityTimeout`, `MaximumMessageSize`,
  `MessageRetentionPeriod`, `ApproximateNumberOfMessages`, `ApproximateNumberOfMessagesNotVisible`,
  `CreatedTimestamp`, `LastModifiedTimestamp`, `QueueArn`, `ApproximateNumberOfMessagesDelayed`, `DelaySeconds`,
  `ReceiveMessageWaitTimeSeconds`, `RedrivePolicy`, `FifoQueue`, `ContentBasedDeduplication`, `KmsMasterKeyId`,
  `KmsDataKeyReusePeriodSeconds`, `DeduplicationScope`, `FifoThroughputLimit`, `RedriveAllowPolicy` and
  `SqsManagedSseEnabled` (Amazon SQS API Reference, `GetQueueAttributes`, fetched 2026-12-14). Verified on a real
  queue (N5): asking for it answers `InvalidAttributeName`, "Unknown Attribute ApproximateAgeOfOldestMessage."
  Reading the metric would need `cloudwatch:GetMetricData` and lags about a minute. The
  source instead takes the oldest `SentTimestamp` among the messages it receives, together with
  `ApproximateNumberOfMessages`. **This is a lower bound on the age of the oldest message in the queue**: the source
  sees only the messages SQS hands it, and a message that has not been received yet can be older. The check is an
  alert, not a stop, and reconciliation covers any message that expires, so a lower bound is enough for it; it must
  not be read as the queue's true oldest age.
- **An unparseable message.** Section 1b first sent it "to the DLQ ... deleted only after the DLQ write is acked". A
  source has no DLQ (see the SDK limits above). The source stops with `s3.notification.unparseable` and does not
  delete the message. With a redrive policy and the redrive DLQ read as a second input, SQS moves the message after
  `maxReceiveCount` receives and the source reads it from there, where it stops again; the operator removes it. With
  the default `max-retries: -1` the pipeline loops between recovering and failing until then (#3791).

Two more corrections, found by the premise runs below:

- **A stale receipt handle still deletes.** Section 1b first said the source replaces the receipt handle when a message
  is received again, because "the old handle can no longer delete the message". On a real queue (N4) the first handle,
  used after the message had been received a second time, deleted it (`DeleteMessage` succeeded, request
  `bc4ec94f-cd98-5759-87e8-aad524363624`; the message was gone). The source still keeps the latest handle, as AWS
  advises, but the design must not rely on an old handle failing: a handle the source holds for a message it has
  finished with can delete a later receive of it. The source deletes a message only once every record of every
  object it names is acked, whichever handle it holds then.
- **The 12-hour visibility cap counts the time already spent.** `ChangeMessageVisibility` to 43200 s right after a
  receive is refused ("Total VisibilityTimeout for the message is beyond the limit [43200 seconds]"), 43000 s is
  accepted, and 10 s later 43195 s is refused while 43000 s is accepted (N4). So an extension is bounded by 43200 s
  minus the time since the first receive, and the source must compute it, not ask for 12 hours.
- **EventBridge keys are not URL-encoded; S3 and SNS keys are** (N2). The same key `a b+c ü.txt` arrives as
  `a+b%2Bc+%C3%BC.txt` in the S3 event (direct and through SNS) and as `k l+m.txt` (unencoded) in the EventBridge
  event's `detail.object.key`. Decoding is per envelope; decoding an EventBridge key would change a `+` into a space.

Premises section 1b rests on, each verified against **real AWS** before the code that relies on it. The runs used a
scoped IAM user in a single region (us-west-1); every resource had the prefix `conduit-s3notif-` and the tag
`purpose=conduit-s3-notification-premises`, and all were deleted afterwards. Account IDs, ARNs, principal IDs and IP
addresses are redacted in the recorded responses, which become the test fixtures in the intake PR. LocalStack runs
the CI behaviour tests and is never cited as evidence of AWS behaviour. Runs: 2026-12-15, boto3 1.45.0.

| # | Premise | Result (us-west-1, 2026-12-15) | Relied on by |
| --- | --- | --- | --- |
| N1 | The message shapes: S3 to SQS directly; through SNS, with and without raw message delivery; through EventBridge; and the `s3:TestEvent` message | **Verified.** Direct and SNS raw: `{"Records":[...]}`. SNS without raw delivery: an SNS envelope (`Type`, `MessageId`, `TopicArn`, `Subject`, `Message`, `Timestamp`, signature fields) whose `Message` is the S3 event as a JSON string. EventBridge: `version`, `id`, `detail-type` `Object Created`, `source` `aws.s3`, `time` (whole seconds), `detail.object` with `key`, `size`, `etag`, `version-id`, `sequencer`. `s3:TestEvent` (`Service`, `Event`, `Time`, `Bucket`, `RequestId`, `HostId`) reaches the direct and the SNS routes when the configuration is written, not EventBridge | intake |
| N2 | Keys in events are URL-encoded; the `eventTime` format; `versionId` and `sequencer` in a versioned bucket; a writer cannot set `LastModified` | **Verified, with the EventBridge difference above.** `eventTime` `2026-12-15T07:07:04.150Z` (milliseconds) in S3 events. `versionId` and `sequencer` present. `PutObject` has no `LastModified` parameter, and a `CopyObject` of an object gets its own `LastModified` (copy `07:07:06`, source `07:07:05`; event `ObjectCreated:Copy`) | intake, delivered set, reconciliation |
| N3 | A completed multipart upload: `eventTime` is completion, `LastModified` is initiation | **Verified.** Initiated `07:07:05`, completed 70 s later: `HeadObject` and the versions listing say `LastModified` `07:07:06`; the event `ObjectCreated:CompleteMultipartUpload` says `eventTime` `07:08:15.834Z` | template check, multipart hold |
| N4 | The 12-hour visibility cap; a new receipt handle on a second receive; whether the earlier handle still deletes | **Verified, two corrections above.** Second receive: same `MessageId`, new receipt handle, `ApproximateReceiveCount` 2. The old handle deleted the message | intake (visibility ceiling) |
| N5 | `GetQueueAttributes` returns `RedrivePolicy` and `MessageRetentionPeriod`, not `ApproximateAgeOfOldestMessage`; `SentTimestamp` per message; S3 refuses a FIFO destination | **Verified.** `All` returned `RedrivePolicy` (`{"deadLetterTargetArn":...,"maxReceiveCount":5}`) and `MessageRetentionPeriod` `3600`; `ApproximateAgeOfOldestMessage`: `InvalidAttributeName` (request `d4c6c650-527c-5590-9bf1-a5cabba0b4ed`). `SentTimestamp` is epoch milliseconds. A FIFO queue as a destination: `InvalidArgument`, "FIFO SQS queues are not supported." (request `EX2BZF54FBBYVR34`) | queue checks |
| N6 | `GetBucketNotificationConfiguration` shapes; `AccessDenied` when the call is denied; routing through SNS and EventBridge can be proven | **Verified.** The configuration has `QueueConfigurations`, `TopicConfigurations` and `EventBridgeConfiguration` (an empty object when on). Denied by a bucket policy: HTTP 403 `AccessDenied` (request `BTHRY8BRZPWP0ZZ8`). `ListSubscriptionsByTopic` lists both SQS subscriptions. `TestEventPattern` with the rule's pattern and the recorded event: `true`; the same event with another key: `false` (requests `38d82fad-9b94-4d75-9924-c002a4698220`, `7e6cc0df-7ea7-4de7-a5c8-05a34cf7739b`). A bucket in another account was not tried | route checks |
| N7 | A standard queue can deliver one notification more than once | **Mechanism verified, duplicates documented only.** A message not deleted before its visibility ends is received again (`ApproximateReceiveCount` 1, then 2, same `MessageId`). A true duplicate (one send, two deliveries while the first is still invisible) cannot be forced; AWS documents it for standard queues, so the source dedups by (key, version id) | delivered set |
| N8 | CloudTrail, VPC flow logs and Logpush date their keys by delivery (write) time | CloudTrail: **verified within one day, not across midnight.** A single-region trail wrote three objects under `AWSLogs/<account>/CloudTrail/us-west-1/2026/12/15/`; each key's date matches the object's `LastModified` date. The time in the file name is a five-minute delivery window, not the write time, and can be after it: `..._20261215T0720Z_....json.gz` was written at `07:19:02` with events `07:14:04` to `07:18:05`, and `..._20261215T0715Z_....json.gz` at `07:18:06` with an event at `07:13:10`. So the layout follows delivery time to within minutes, which `reconcile.templateTolerance` (one day) covers. No delivery crossed midnight UTC, so a key dated the day before its write was not observed either way; `cloudtrail` stays refused (`producer_unverified`) until a capture spans 00:00 UTC. VPC flow logs: **not verified**; a VPC with no instance carries no traffic, so it writes no flow-log objects, and launching one was outside the approved scope. Logpush: **not verified** (no account, D6); stays refused | `reconcile.producer` |

**Security Lake: corrections and the premises verified before code (PR 0).**

Section 2b now states the corrected behaviour; the table keeps the evidence. The runs enabled Security Lake in one
region (us-west-1) of an account where it had never been enabled (`ListDataLakes` over all 17 Security Lake regions
answered `[]` first), with no AWS-native sources, and created one custom source, `conduit-seclake-auth`, for the
AUTHENTICATION class. Objects were written as that source's provider role, assumed with its external ID, as typed
Parquet produced by the `s3` writer's own path (`typedparquet.CompileColumns` over `ocsf.AvroSchema`, OCSF 1.3.0,
class 3002), then crawled with the source's Glue crawler and queried with Athena. A scoped IAM user did all of it; the
data lake, the custom source, the buckets, the roles, the Glue database and the Lake Formation settings were removed
or restored afterwards (the three service-linked roles stay). Account IDs, ARNs and the lake bucket's id are
redacted. Runs: 2026-12-15, boto3 1.45.0.

| # | Premise | Result (us-west-1, 2026-12-15) | Relied on by |
| --- | --- | --- | --- |
| SL1 | The custom source's location and what the provider role may write | **Corrected.** `CreateCustomLogSource` returns the location `s3://aws-security-data-lake-us-west-1-<uid>/ext/conduit-seclake-auth/1.0/`: a `<sourceVersion>` segment that P4 and section 2b did not have. The provider role `AmazonSecurityLake-Provider-<source>-<region>` (boundary `AmazonSecurityLakePermissionsBoundary`) allows `s3:PutObject`, `s3:GetObject`, `s3:PutObjectAcl` on `ext/<source>/1.0/*` and `ListBucket`, `GetBucketLocation` on the bucket; no `DeleteObject`. Writing without the version segment, or under another source: `AccessDenied` (requests `7H9B2HNMZ3JD66YG`, `7H93ZG1MXSTYGKJQ`) | layout path, Open probe |
| SL2 | Partitions `region=`, `accountId=`, `eventDay=`, and when new data is queryable | **Verified.** Objects under `region=us-west-1/accountId=<account>/eventDay=20261215/`, `accountId=external/...` and a backdated `eventDay=20261210/` became Glue partitions (keys `region`, `accountid`, `eventday`) and Athena counted their rows (query `2e20c5a8-1389-498c-a826-c161e61ba72c`). A new partition appeared about 2.5 minutes after its object was written **without a crawler run** (the crawler's last run did not change); new columns appear only when the crawler runs | partition layout, `accountId` |
| SL3 | Object format: Parquet codec, object name, size | **Verified.** zstd and snappy objects both read in Athena. An object without the `.parquet` extension was crawled and read. Typed OCSF 1.3.0 Authentication (51 top-level columns, thousands of leaves) costs about 0.9 MB for 5 rows, so many small objects are expensive; the AWS guidance (objects every 5 minutes to 1 day, or above 256 MB) is met only when the pipeline sets the recommended `sdk.batch.size` 100 000 and `sdk.batch.delay` 5m (section 2b), which reach about 64 MiB per object at the measured 680 bytes per event; the connector cannot set or see them, and warns at Open (D13, decided: warn); the 64 MiB size cut is for arch-v2's one-minute ack bound | object cut |
| SL4 | The crawler's table types from our typed Parquet | **Verified.** 51 columns: `time` `bigint`, `unmapped` `map<string,string>`, objects as `struct<...>` to depth 4, enums as `int`/`string`. Athena returned `unmapped['vendor.field']` as the exact JSON string written (query `65984c67-3fb7-4cdc-96b4-d2516c99758d`) | schema derivation, `unmapped` |
| SL5 | Mixed OCSF versions in one source | **The lake accepts them.** An OCSF 1.10.0 object of the same class (84 columns) under the 1.3 source was crawled into the same table, which grew to 85 columns (`CombineCompatibleSchemas`, `UPDATE_IN_DATABASE`), and its rows were returned with `metadata.version` `1.10.0` (query `afe65335-e528-4e5b-89e8-9b81f1550f61`). So only the writer can refuse versions | `securitylake.ocsf_version_unsupported`, `schema_missing` |
| SL6 | Another class under a source created for one class | **The lake accepts it.** A class 3001 object under the AUTHENTICATION source was crawled into its table and counted (5 rows, partition `eventDay=20261214`). So only the writer routes classes | `securitylake.class_unrouted` |
| SL7 | Provider role credentials, encryption headers | **Verified.** Trust: the account root with `sts:ExternalId`; a wrong or missing external ID: `AccessDenied` (request `aec681a5-10f5-46f5-9d01-8292d552b40e`). `MaxSessionDuration` 3600; 7200 s: `ValidationError`. Bucket default encryption AES256 with a bucket key, SSE-C blocked. Explicit `AES256`, `aws:kms` (AWS-managed key) and ACL `bucket-owner-full-control` writes were accepted and readable. Custom source deleted while a session was held: the next write failed `InvalidAccessKeyId` (request `15NPX056CJATTVQR`) and a new `AssumeRole` `AccessDenied`. A customer-managed KMS key was not tried | credentials, `auth_rejected` |
| SL8 | The `s3` destination's Open probe under the location | **It leaks.** The probe write succeeded (request `7H9B6THDCSCX1C5A`); its delete: `AccessDenied`. The lifecycle rule covers `ext/<source>/1.0/region=` only, so the probe never expires. Athena does not read it (it is outside the partitions) | no probe in the layout |
| SL9 | Lake retention | **By write time.** The rule Security Lake writes for a custom source is an S3 lifecycle rule (`Expiration Days` and `NoncurrentVersionExpiration` on `ext/<source>/1.0/region=`), so an object expires that many days after it was written, whatever its `eventDay`. A late event written today lives the full retention from today | D12 (decided: no writer-side refusal) |
| SL10 | Every OCSF 1.3.0 class compiles to typed Parquet | **Verified locally.** `typedparquet.CompileColumns(ocsf.AvroSchema(uid))` succeeds for all 65 classes of OCSF 1.3.0 (the depth-4 named-record references are not treated as recursion). The layout's tests keep this for every class | schema derivation |

Not covered on AWS: a customer-managed KMS key on the lake bucket, an organization-level lake, a rollup region, and
Security Lake's own conditional-write (`If-None-Match`) behaviour, which the layout's PR tests against S3. How a
destination's refusal of one record reaches the DLQ (the nack path, classic and arch-v2) is an engine property, verified
in the layout's PR against a local Conduit.

## Alternatives considered

1. **A connector per vendor, written by hand.** Rejected: at one maintainer, hundreds of connectors are unmaintainable,
   and each repeats pagination, auth and checkpoint bugs.
2. **A declarative API spec (YAML describing auth, pagination and cursors) interpreted at run time.** Least code per
   vendor. Rejected for now: it grows into a configuration language (conditions, templates, response expressions),
   which CLAUDE.md rules out, and a spec bug is harder to test than Go. Reconsider if generation does not keep up.
3. **One connector per SIEM.** Rejected: the HTTP destination already owns timeouts, retries, idempotency and status
   classification. A SIEM whose intake is not HTTP batch gets its own connector when a user needs it.
4. **Host the Kafka Connect or Logstash plugin ecosystems for security sources.** The Kafka Connect wrapper will give
   some of these anyway. Most security SaaS sources have no Kafka Connect connector, and Logstash plugins are Ruby with
   no ack contract.
5. **Normalize to another schema (Elastic ECS, Sentinel ASIM, Chronicle UDM).** Rejected as the core format: OCSF is
   vendor-neutral, Linux Foundation governed, and Security Lake's native format.
6. **Accept plain TCP and UDP syslog with a README warning.** Rejected: a documented limitation is not a resolution
   for loss (October rules). See D2.
7. **A separate polling package in `conduit-connector-sdk`.** Rejected after review: `ROADMAP.md` already plans the
   HTTP/SaaS family core, and two cores for the same job would diverge.

## Failure modes

| Failure | What happens | Detection |
| --- | --- | --- |
| Conduit killed mid-batch (any source) | Unacked records are redelivered by the upstream (RELP sender once it next logs, SQS, webhook or OTLP sender) or re-read from the position | chaos tests per source; duplicates allowed |
| Syslog over TCP or UDP | Loss on crash or overload. Refused unless named; when named, socket overflow is counted, network loss is not observable | `syslog.transport_unacknowledged`; `conduit_syslog_udp_socket_overflow_total` |
| Non-transparent syslog framing | Refused unless named; when named, continuation frames fail and head fragments pass truncated | `syslog.framing_ambiguous`, `syslog.frame_invalid` |
| RELP sender restarts with messages in its send window | Those messages lost (P7). RELP refused unless the loss is named | `syslog.relp_window_unprotected` |
| RELP or OTLP sender with an in-memory queue or a short retry window | Loss of messages still queued at the sender (not the RELP send window, which the row above covers). Refused unless the profile declares a durable queue and long enough retry, or the opt-in is named | `syslog.sender_cannot_replay`, `otlp.sender_cannot_replay` |
| OTLP ack slower than the client's export timeout | Refused at Open; at run time a retryable error, never success | `otlp.ack_timeout_exceeds_deadline` |
| OTLP Collector at its default retry window (about 5 minutes), persistent queue or not | Refused: the queue deletes an item when the window runs out (addendum O7, O7c) | `otlp.sender_cannot_replay` |
| OTLP request over `maxRequestBytes` | 503 / `UNAVAILABLE` with a retry hint; the sender keeps it and retries; raise the limit within the sender's window (addendum O14) | `otlp.request_too_large`, runbook |
| OTLP gRPC request over the hard cap (default 256 MiB) | Refused by the library before the receiver runs; the sender drops it. Detected; the source stops. Residual loss accepted by DeVaris, 2026-12-15 (addendum, _Decision_) | `otlp.request_over_hard_cap` |
| OTLP body that cannot be decoded | One raw record (`otlp.malformed=true`), acked, then success | `otlp.malformed_body` |
| S3 object reader fails partway | Object to the DLQ with the offset; never emitted as complete | `s3.reader.<format>_failed` |
| Notification for a missing object | Stop | `s3.notification.object_missing` |
| Queue has a redrive policy | Refused unless the redrive DLQ is also read | `s3.notification.queue_redrive` |
| Pipeline stopped longer than queue retention | Expired messages' objects delivered by reconciliation from the watermark; with reconciliation off, stop | `s3.notification.retention_exceeded` |
| Multipart upload initiated before the watermark, completed after | Watermark held at its initiation time; stop past `cdc.maxPendingUploadAge` | `// guard: reconcile-pending-uploads` |
| Producer writes late objects into old date prefixes | Stop | `s3.reconcile.template_mismatch` |
| Template used for an undeclared or unverified producer | Refused at Open | `s3.reconcile.producer_unverified`, `s3.reconcile.unbounded_listing` |
| Crash mid-reconciliation pass | Pass repeats from the committed watermark | chaos test |
| Queue backlog nears retention | Alert; reconciliation covers any expiry | `s3.notification.retention_at_risk` |
| Processing outlasts the 12 h visibility ceiling (43200 s minus the time since the first receive) | Each extension is computed under the ceiling; past it the message is redelivered to this source, recognized by id, not read again, and deleted only after every record is acked (a stale handle deletes too, so the ack gate and one consumer per queue are what prevent an early delete) | in-flight receive counter |
| Reconciliation set too large, or listing not bounded by time | Stop, or refused at Open | `s3.reconcile.set_limit`, `s3.reconcile.unbounded_listing` |
| Bucket routing removed, or cannot be checked | Stop; reconciliation backfills from the last verified time | `s3.notification.unrouted`, `s3.notification.route_unverifiable` |
| Queue purged, any backlog age | Invisible to queue checks; reconciliation delivers from the watermark | reconciliation backfill counter |
| SaaS cursor older than retention | Stop, naming the unreadable range | `poll.cursor_expired` |
| Vendor with only a publish-delay bound | Refused unless named; when named, events later than the audit horizon are missed | `poll.ordering_unbounded` |
| SaaS event later than the bound, inside the audit horizon | Delivered by the audit pass, then stop | `poll.delay_bound_exceeded` |
| Audit set too large | Stop | `poll.audit_set_limit` |
| Vendor with no ordering and no bound | Not admitted | `poll.ordering_unknown` |
| Rate limit or 5xx storm | Backoff; stop after the bound | `poll.fetch_failed` |
| SIEM partial failure (2xx body or 4xx with a record index) | Failed record to the DLQ, the rest resent or acked by the ack rule | partial-failure contract test per preset |
| SIEM response that cannot be attributed to records | Whole batch failed, never marked written | `http.preset.response_unattributable` |
| SIEM rejects the request or configuration (wrong index, bad token) | Destination stops; records stay unacked | `http.preset.config_rejected` |
| SIEM success that does not mean stored | Refused unless named | config check at Open |
| Splunk ack never turns `true` | Batch resent after `ack.timeout` | `conduit_http_ack_timeouts_total` |
| OCSF value cannot be converted | Record to the DLQ | `ocsf.<family>.<field>_unconvertible` |
| Unknown vendor event type | Base Event with everything in `unmapped` | `conduit_ocsf_unknown_type_total` |
| Security Lake: no schema, wrong class, no event time, version above 1.3, account mismatch | Record to the DLQ | `securitylake.*` codes above |
| Credentials revoked | Stop | `<connector>.auth_rejected` |

### External-state catalogue (October rule)

Each connector's own design section repeats its rows with test names.

- **Syslog:** sender restarts (RELP: its send window is lost, P7; queued messages survive only with the declared disk
  queue); sender switches receiver;
  TLS certificate rotates.
- **S3 notifications:** queue purged (reconciliation); redrive policy added later (periodic check); retention shortened
  (periodic check); notification removed or redirected (`unrouted`); permissions to read routing removed
  (`route_unverifiable`); object deleted (`object_missing`) or overwritten (versioning, or the immutability
  declaration); bucket policy revoked (`auth_rejected`).
- **SaaS APIs:** retention shrinks (`cursor_expired`); publish delay grows (`delay_bound_exceeded`); token rotated or
  tenant migrated (`auth_rejected`); event shape changes (unknown fields to `unmapped`, type changes fail the record).
- **SIEMs:** index or table deleted (classified terminal); token revoked; quota exceeded (retryable, then stop).
- **Security Lake:** custom source deleted (the provider role goes with it; held sessions fail with
  `InvalidAccessKeyId`) or role trust or external ID changed (`AccessDenied` on `AssumeRole`): `auth_rejected`, stop,
  nothing acked (SL7). Lake disabled, or re-enabled with a new bucket: the write fails; the writer never recreates a
  bucket. New columns are not queryable until the crawler runs (partitions appear without it, SL2); checked by the
  reference pipeline's end-to-end test. The lake's lifecycle expires objects by write time (SL9; decided in D12: no
  writer-side refusal).

## Upgrade and rollback

- New connectors and processors are additive.
- `s3` gains readers, `mode: notifications` and `layout: security-lake`. Existing modes and positions are unchanged;
  new positions carry a version byte from the first release.
- **Installing a standalone `s3` build moves every pipeline on the host that names the plugin without a prefix**
  (`s3`) onto the standalone build, because unprefixed names prefer standalone plugins. Those pipelines then lose
  ambient credentials and fail at configure time with `connector.ambient_credentials_disabled` if they relied on
  them. The docs tell operators to name `standalone:s3` in the pipelines that need the new modes and `builtin:s3` in
  the rest before installing it. UNVERIFIED: whether the installer can warn about unprefixed pipelines; checked in the
  `s3` PR.
- A standalone plugin is subject to the egress allowlist and the built-in is not, so an unprefixed pipeline moved onto
  standalone `s3` can be refused where it worked before. Same remedy: name `builtin:s3`.
- Rolling back from the standalone build to the built-in one is a connector downgrade on the same positions. The `s3`
  PR adds a downgrade test: listing-mode pipelines run on the standalone build, then resume on the built-in copy
  with no skipped object.
- `http` gains presets and the `firehose` profile. A pipeline with no preset behaves as before.
- Rollback: a pipeline using a new mode or preset does not open on an older connector version, which rejects the
  unknown setting with a coded error. Removing the standalone `s3` returns unprefixed pipelines to the built-in copy;
  a pipeline that used a new mode then fails to open rather than running in another mode.
- Poll and notification positions are versioned; a format change ships a migration and an upgrade test (invariant 2).

## Observability

- Per source: records read, acked and in flight; upstream acks sent; syslog socket overflow and parse failures.
- S3 notifications: queue depth and oldest-message age, visibility extensions, queue and routing check results,
  reconciliation backfills.
- Poll sources: cursor lag, audit-pass findings, rate-limit waits, pages fetched.
- Presets: ack mode (log and gauge until the status field ships), batch size, ack latency, partial failures, ack
  timeouts.
- Packs: records per OCSF class, unknown types, unconvertible fields.
- Runbook entries under `docs/operations/` for every coded stop in _Failure modes_.

## Test plan

- **Every source:** acceptance v2; kill -9 mid-batch with a check that every upstream message is either acked after
  its record was written or redelivered; a `// guard:` for each fail-closed check, with the test that kills its
  mutant.
- **Syslog:** RELP against rsyslog in a container (the P7 harness): Conduit killed mid-stream with every message
  redelivered after a trigger message, and a sender restart reported as the stated window loss; fuzz targets for the
  5424 and 3164 parsers and both framers; a split-message test for non-transparent framing.
- **S3:** fuzz targets for every reader; LocalStack or MinIO with SQS for object missing, redrive policy, retention
  exceeded, routing removed and unverifiable, visibility extensions bounded by 43200 s minus the elapsed time (never
  refused by SQS), a message received again past the ceiling (not read again, deleted once after the final ack), a
  stale handle used after a re-receive (no delete before every record is acked), a purge of a
  backlog older than the pass interval, and
  downtime longer than retention, each followed by reconciliation from the watermark.
- **Poll core:** an in-process fake vendor that paginates, rate-limits, publishes late within and beyond its bound,
  and expires cursors; property tests for the audit pass (inside the audit horizon, no event is delivered zero times
  without a stop;
  ordered-cursor sources deliver every event); fuzz on the
  position decoder.
- **Presets:** recorded exchanges for each, including partial failures in 2xx and 4xx; Splunk Enterprise in a
  container for indexer acknowledgment and `invalid-event-number` (P9).
- **OCSF packs:** golden tests per event type from recorded samples; `ocsf-validate` over every output; property: no
  source field disappears.
- **Reference pipeline:** CloudTrail through S3 notifications, `ocsf-cloudtrail`, `ocsf-validate`, to Security Lake
  (MinIO-backed in CI, a real lake on a schedule) and to Splunk (container). Reduction and throughput measured with
  benchi; no number published without that run.

## Risk tier per PR

- This document: Tier 2.
- New connectors, presets, packs and the poll core: Tier 2, with the data-path rules applied inside the connector.
- `s3` readers and notification mode: Tier 2 by path, reviewed to the Tier 1 bar (failure-mode analysis, chaos and
  upgrade tests) because they change how an existing connector positions and acks.
- Engine changes (ack mode in status, `conduit_processor_filtered_total`) and any change to the ambient-credential
  policy: Tier 1.

## Open decisions for DeVaris

- **D1. Wedge or coverage.** Wedge: OCSF packs, Security Lake and the reduction story first, with a design partner.
  Coverage: primitives and presets only. This sets the order of everything above.
- **D2. Unacknowledged syslog transports.** (a) RELP only (which, per P7, still loses its send window on a sender
  restart; see D11). (b) TCP and UDP with `transport.allowUnacknowledged: true` and the overflow counter (proposed).
  Most network devices speak only UDP or TCP syslog, so (a) excludes them.
- **D3. Presets without a durable ack** (Splunk Cloud HEC, likely others). Proposed: refuse unless
  `<preset>.ack: accepted` is named. Alternative: do not ship such presets.
- **D4. OCSF version.** Proposed: two builds per pack, 1.3.0 for Security Lake (P5) and the current release for the
  rest. Alternative: 1.3.0 everywhere until Security Lake moves.
- **D5. Reconciliation default.** Proposed: on by default, with a named opt-out. Cost: listing time-partitioned
  prefixes on a schedule (S3 request charges) and a bounded delivered set in the position.
- **D6. Live test accounts** for SaaS sources and SIEMs: which ones to pay for, and where the secrets live.
- **D7. Capacity.** The track has no release slots but competes for review and maintenance time with v0.24 and v0.25.
- **D8. Credentials for standalone `s3` modes.** Web identity and instance profiles are ambient, so a standalone build
  gets neither. (a) Standalone builds take static base keys (plus the new assume-role settings); ambient credentials
  arrive with the built-in copy at the next Conduit release. (b) Extend the ambient-credential policy to signed
  registry plugins (a security change, Tier 1). (c) Ship the new `s3` modes built-in only, tied to Conduit releases.
  Proposed: (a) for early adopters, with (c) as the supported path; many security teams will not accept static keys.
- **D12. Security Lake retention and late events.** Decided by DeVaris on 2026-12-15: no writer-side refusal. The lake
  expires objects by write time (SL9), so a record is kept for the configured retention from when it is written,
  whatever its event day: a late record written to an old `eventDay` is not deleted early, and nothing written is
  lost before the retention the lake owner set. Still open: whether to add an optional setting that refuses records
  older than a configured age, for owners who do not want late events in old partitions at all.
- **D13. Security Lake batch settings below the recommendation.** Decided by DeVaris on 2026-12-16: (a) warn, below.
  The object cut's default (5 minutes, about 64 MiB)
  cannot be implemented as a default: the connector cannot see the engine's batch settings (on classic it cannot tell
  an explicit `1000`/`1s` from the spec default; on arch-v2 it is configured with 0 for both). The interim is the
  recommendation in section 2b (`sdk.batch.size: 100000`, `sdk.batch.delay: 5m`) and two coded warnings at Open,
  `securitylake.small_objects` and `securitylake.batch_unseen`. (a) Warn (proposed): small objects cost money but
  lose nothing. (b) Refuse at Open below the recommendation unless `securityLake.allowSmallObjects: true` is set;
  classic only, because on arch-v2 the connector sees 0/0 and would refuse every pipeline.
- **D9. Vendors with only a publish-delay bound.** Proposed: refused by default, admitted with
  `poll.allowBoundedDelay: true` and the audit pass. The alternative is to support only vendors with an ordered
  cursor. Which vendors fall in each group is measured per vendor (P8). This is a loss path that remains when the
  option is named, so it needs DeVaris's written acceptance on this PR.

## Decisions (2026-12-14)

DeVaris, 2026-12-14: "Do all the things in the order you recommend". Read as accepting the proposed option for each
decision that has one, and the order in _Delivery model_:

- **D1:** the order in _Delivery model_: primitives and the first presets, then Security Lake and OCSF, then SaaS
  sources, then the state-layer pieces.
- **D2:** (b). TCP and UDP syslog with `transport.allowUnacknowledged: true`.
- **D3:** presets without a durable ack open only with `<preset>.ack: accepted` named.
- **D4:** two builds per pack, OCSF 1.3.0 for Security Lake and the current release for the rest.
- **D5:** reconciliation on by default, with a named opt-out.
- **D7:** the track starts after the v0.23.0 release work (cut 2026-12-15, tag 2026-12-17) and pauses with vacation
  mode (2026-12-20 to 2027-01-04), when no merges can land.
- **D8:** (a) static base keys for standalone builds, (c) the built-in copy as the supported path.

Every named opt-in in this document (D2, D3, the `allow*` settings) trades a stated loss for availability, which
CLAUDE.md allows only with a design doc and DeVaris's approval; his sign-off on this document is that approval for
each one listed here. D9, D10 and D11 were answered separately on the PR, below, because each named a gap that
needed a specific answer. The instruction above was given in a working session; DeVaris confirmed this section on
the PR in a comment Claude posted from the devarismeroxa account at his instruction, with his text supplied
verbatim.

Answered on the PR by DeVaris, 2026-12-14
(<https://github.com/ConduitIO/conduit/pull/3799#issuecomment-7713235884>), confirming this section as written:

- **D9:** declined for now. Only vendors with an ordered cursor are supported; `poll.allowBoundedDelay` is not
  implemented. Revisit per vendor with measured delay data.
- **D10:** accepted, provided each producer's write-time layout (CloudTrail, VPC flow logs, Logpush) is verified
  against real objects in its PR. Producers are declared with `reconcile.producer` (section 1b). Any other producer
  must use a prefix small enough to list in full, or Open refuses it with `s3.reconcile.unbounded_listing`. The
  options were: accept the two-fault residual for declared write-time producers (chosen), or require full listing
  for every producer.
- **D11:** (a) accepted. The options were (a) admit RELP only with a named opt-in that states the loss, (b) admit no
  rsyslog sender, (c) a Conduit-side spool. RELP is admitted only with `transport.allowSenderWindowLoss: true`, whose
  documentation states the loss (up to `windowSize` messages per sender restart). Option (c) stays a possible later
  design shared with webhooks.

Answered by DeVaris on 2026-12-15, for the Security Lake layout (section 2b):

- **`accountId`:** from the configuration, with a mismatch check: a record whose `cloud.account.uid` differs is
  refused with `securitylake.account_mismatch`; a record with no account goes to `external`.
- **Object cut:** by time and size, default 5 minutes or 256 MB, acks only after the `PutObject` succeeds. No SDK or
  engine timeout shorter than the window may exist on classic or arch-v2; if one does, Open refuses a longer window.
  The chaos test kills mid-window and shows nothing held in it was acked.
- **Object cut, changed by DeVaris on 2026-12-15** to 5 minutes or 64 MiB, after measurements (256 MB: about 32 s
  encode + 3 s PUT on an M3 Max; arch-v2 1-minute stall on the sync paths). Section 2b has the measurements and the
  harness.
- **Dependency:** the writer imports `ocsf` from `conduit-processor-ocsf-validate` now; moving the package to
  `conduit-commons` is a later change.
- **Retention:** no writer-side refusal; documented (D12, decided). An optional age setting is still open.

Recorded by Claude on 2026-12-15, not a DeVaris answer: the "default 5 minutes or 256 MB" (later 64 MiB) above
cannot be implemented as a default, because the connector cannot see the engine's batch settings (section 2b). The
interim is a recommendation (`sdk.batch.size: 100000`, `sdk.batch.delay: 5m`) and the coded warnings
`securitylake.small_objects` and `securitylake.batch_unseen`. Whether to refuse instead was D13, decided below.

Answered by DeVaris on 2026-12-16:

- **D13:** (a) warn. The layout logs `securitylake.small_objects` and `securitylake.batch_unseen` at Open and does not
  refuse; `securityLake.allowSmallObjects` is not implemented. Small objects cost money and query time but lose
  nothing, and a refusal would work only on classic. The engine passing its effective batch settings to the connector
  is tracked in <https://github.com/ConduitIO/conduit/issues/3809>; it changes the connector protocol, so it needs its
  own versioning discussion.

Still open:

- **D12 (Security Lake retention):** decided as above; only the optional age setting is open.
- **D6 (paid test accounts):** spends money. Until DeVaris names accounts, testing uses containers, recorded fixtures
  and free tiers only.

## Effort estimate

| Item | Size |
| --- | --- |
| Syslog source and `syslog.parse` | M |
| `s3` object readers | M |
| `s3` notification mode with queue checks and reconciliation | L |
| Presets framework plus `splunk-hec` (indexer ack, partial failure) and `sentinel` | M |
| Each further preset | S |
| Typed Parquet and zstd (object-storage family) | M |
| Security Lake layout | S, after typed Parquet |
| `ocsf-validate`, generated OCSF types and schemas | M |
| Each OCSF pack | S to M |
| Polling half of the HTTP/SaaS family core, with the audit pass | L |
| Generation workflow | M, after `--from-openapi` |
| Each generated SaaS source, with fixtures | S |
| OTLP logs receiver | M |
| Reference pipeline with benchi | S |

## Related

- [HTTP and webhooks on the HTTP family core](20261203-http-webhooks-family-core.md)
- [v0.23 catalog plan](20261203-v023-catalog-plan.md)
- [Vector destination family](20261208-vector-destination-family.md) (the family-core extraction rule)
- [Processor gap pack](20261209-processor-gap-pack.md) (`parse_log`)
- [ADR 20261008: state layer scope](../architecture-decision-records/20261008-state-layer-scope-windows-and-bounded-lateness.md)
- [Postmortem 20261021: data loss and process failures](../postmortems/20261021-data-loss-and-process-failures.md)
- [Ambient credentials](../operations/ambient-credentials.md)
- OCSF schema: <https://schema.ocsf.io/>
