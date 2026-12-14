# Security data connectors: ingestion primitives, SIEM and lake destinations, OCSF, and a SaaS audit-log kit

## Summary

**Status: Proposed (2026-12-14).** Design only. No connector code until DeVaris decides the items in _Open decisions_.
Requested by DeVaris on 2026-12-14 ("security is a big area of opportunity for us ... help me think of a connector
strategy").

Roadmap items touched: none exist yet. This proposes a **Security data** track that ships continuously, outside the
Conduit release train (see _Delivery model_). It builds on the HTTP family core
([20261203-http-webhooks-family-core.md](20261203-http-webhooks-family-core.md)), the
object-storage family in the [v0.23 catalog plan](20261203-v023-catalog-plan.md), the v0.24 roadmap item
`conduit connector generate --from-openapi`, and the v0.25 state layer
([ADR 20261008](../architecture-decision-records/20261008-state-layer-scope-windows-and-bounded-lateness.md)). Risk tier
of this document: Tier 2 (docs only). Per-PR tiers are in _Risk tier per PR_.

Security teams move audit logs, findings and telemetry from hundreds of systems into a SIEM or a security data lake.
The work they buy a pipeline for is reducing volume before the SIEM bills for it, normalizing to a shared schema
(OCSF), enriching, and routing to more than one place. The connector count matters for evaluation, but most of the
catalog reduces to a few transports.

Seven decisions:

1. **Primitives before products.** Most security sources already export through S3, syslog, a webhook, a stream, or
   OTLP. A syslog source, an S3-notification (S3+SQS) source, the webhook source that already exists, and an OTLP logs
   receiver cover most sources without per-vendor code. They ship first.
2. **SIEM destinations are presets of one HTTP destination**, the one the HTTP family core design already specifies,
   not a connector each. A preset fixes the endpoint shape, the auth, the batch encoding, the size limits, how a
   response is classified, and **what the destination's acknowledgment means**. Security Lake is a native destination
   on the object-storage family (OCSF Parquet with its partition layout), not an HTTP preset.
3. **The ack rule decides each preset (invariant 1).** A preset whose 2xx does not mean durable (Splunk HEC without
   indexer acknowledgment, for example) is refused by default. Accepting it is an explicit, loudly named option. See
   _Destinations_ and decision D3.
4. **OCSF normalization ships as code, not configuration.** Each source family gets a mapping processor written in Go
   and compiled to WASM (CLAUDE.md: no bespoke transformation DSL), with an `ocsf-validate` processor that checks
   output against a pinned schema version. Fields the mapping does not place go to OCSF's `unmapped` object, never
   dropped (invariant 6).
5. **The SaaS long tail comes from a polling kit plus generation, not hand-written connectors.** A shared Go package
   handles auth, time-window and cursor checkpointing, pagination, rate limits, late events, and the cursor-gap check.
   Each vendor is a thin connector generated against it and certified with recorded fixtures. A declarative YAML API
   spec was considered and rejected (see _Alternatives_).
6. **Unacknowledged transports fail closed.** Plain UDP and TCP syslog have no application-level ack, so a crash loses
   what the kernel and Conduit held, and the sender never resends. The syslog source refuses them unless the operator
   opts in by name. RELP, which acknowledges, carries the full guarantee. This follows the sender-profile rule in the
   HTTP family core design. See decision D2.
7. **Connectors and packs ship when certified, not with a Conduit release.** Everything in this track is a standalone
   connector, a standalone WASM processor, or an SDK package, each with its own tags and registry entries. Only an
   engine change waits for a Conduit release. See _Delivery model_.

The central claim for review: **no source in this design tells its upstream that a record is handled before
`Source.Ack` for that record, and no destination reports a record written on a response that does not mean the
system stored it, unless an operator named that risk in configuration.**

## Problem

Conduit's catalog has no security-specific sources or destinations, no syslog source, and no OCSF support. What exists
that a security pipeline would use:

| Need | What exists (2026-12-14) |
| --- | --- |
| Webhook intake | `ConduitIO/conduit-connector-http` v0.5.0: `mode: webhook`, response after ack, sender profiles, HMAC, dedup window |
| HTTP polling | same connector, `mode: poll` (frozen; no pagination, no cursor checkpointing) |
| S3 objects | `ConduitIO/conduit-connector-s3` v0.15.0: lists the bucket. Its README says listing "cannot be lossless" and that "lossless S3 change capture needs bucket event notifications, which this connector does not use" |
| SQS | `conduitio-labs/conduit-connector-sqs`: one message per record, delete on ack |
| Streams | Kafka (builtin), NATS JetStream, labs Kinesis, GCP Pub/Sub, Azure Event Hub |
| Search and lake destinations | Elasticsearch, ClickHouse, S3 (Parquet), labs Snowflake, BigQuery (source only), Iceberg (reference only) |
| Processors | `field.*`, `filter`, `split`, `json.*`, `avro.*`, `webhook.http`, WASM standalone processors |

Missing: syslog in any form; S3 change capture through notifications; any SIEM-specific destination; Security Lake;
OCSF mapping and validation; enrichment lookups (GeoIP, asset, identity, threat intel); a polling foundation that
survives API pagination, rate limits and retention windows; and every SaaS audit-log source.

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
  Every source in this design acks upstream only after `Source.Ack`. Every destination reports success only on a
  response that means the system stored the record.
- **Fail closed at decision points** (October rules). A poll cursor older than the vendor's retention, a missing S3
  object named in a notification, a bucket whose notification no longer points at the queue, and an unacknowledged
  transport are decision points. Each stops with a coded error. The unsafe path is an explicit, named option.
- **Invariant 6.** OCSF mapping never drops or coerces silently. Unplaced fields go to `unmapped`. A value that cannot
  be converted fails the record to the DLQ, with a code.
- **No bespoke transformation DSL** (CLAUDE.md). Mappings are Go code compiled to WASM. Established query languages
  stay allowed as processor parameters.
- **State layer scope** (ADR 20261008). Dedup with TTL, lookup tables, stream-table joins and windowed aggregates are
  in scope and land with the state layer (v0.25). Nothing in this design adds an excluded item.
- **Solo maintainer.** The track must reuse the HTTP family core, the object-storage family, the SDK, generation and
  the registry. A plan that needs a hand-maintained connector per vendor is out.
- **Premises about external systems are verified against a real server before code** (CLAUDE.md). This document
  cites vendor documentation only. Every connector PR verifies its premises against the real system and cites the
  result (see _Premises_).

## Premises (documentation only; each is verified against a real system in its own PR)

| # | Premise | Source (fetched 2026-12-14) | Matters for |
| --- | --- | --- | --- |
| P1 | Splunk HEC answers 200 when data "appears to be valid", before indexing. Indexer acknowledgment (`useACK=true` per token) returns an `ackID`, polled on `/services/collector/ack` with a channel GUID. A `true` means the data was replicated, not that it parsed. | Splunk docs, "About HTTP Event Collector Indexer Acknowledgment" (Enterprise 10.6) | HEC preset ack rule |
| P2 | Indexer acknowledgment is supported in Splunk Enterprise only. Splunk Cloud supports it for Kinesis Firehose. | same page, `docs.splunk.com/.../LATEST/Data/AboutHECIDXAck` | D3 |
| P3 | Azure Monitor's HTTP Data Collector API lost support on 2026-09-14. The replacement is the Logs Ingestion API (DCR, optional DCE, Entra ID OAuth), with a limit of 1 MB per call. | Microsoft Learn, "Migrate from the HTTP Data Collector API to the Logs Ingestion API" | Sentinel preset targets the Logs Ingestion API only |
| P4 | Security Lake custom sources take Parquet objects, one OCSF event class per object, under `ext/<source>/region=<r>/accountId=<id>/eventDay=<YYYYMMDD>/` (UTC day), zstd preferred, data pages up to 1 MB uncompressed, row groups up to 256 MB. Files arrive between every 5 minutes and once per event day. | AWS, "Collecting data from custom sources in Security Lake" | Security Lake destination |
| P5 | Security Lake custom sources accept OCSF 1.3 and earlier. | secondary sources only (third-party docs and articles); **verify on the AWS page and on a real lake** | OCSF version target, D4 |
| P6 | The latest OCSF release is 1.10.0 (2026-11-20). 1.9.0 deprecated Account Change (3001) for User Management (3007). | `ocsf/ocsf-schema` releases | version pinning |
| P7 | RELP (rsyslog `omrelp`/`imrelp`) acknowledges each message to the sender, which resends unacknowledged messages after reconnect. | **UNVERIFIED**: from memory; verify against rsyslog in a container | D2 |
| P8 | SaaS audit APIs keep events for a bounded window (for example, a few months), and some publish events late. | **UNVERIFIED**: per vendor, measured in each source's PR | poll kit gap and overlap rules |

## Design

### Layer 1: ingestion primitives

#### 1a. Syslog source (new connector, `syslog`)

- Listeners: RELP, TCP (RFC 6587 octet counting and non-transparent framing), TLS over TCP (RFC 5425), UDP (RFC 5426).
  Parsers: RFC 5424, RFC 3164 with a configured year and time zone, and `raw` (the line as bytes, unparsed).
- Parse failure: with `parse: strict` (the default), the record goes to the DLQ with `syslog.parse_failed` and the raw
  bytes. With `parse: raw-on-failure`, the raw line is passed on with a `syslog.parse.error` metadata key. A record is
  never dropped.
- **The ack rule per transport.**
  - RELP: the source sends the RELP response for a message only after `Source.Ack` for its record. A crash before that
    leaves the message unacknowledged, and the sender resends it (P7). Full at-least-once guarantee.
  - TCP and TLS: syslog over TCP has no application ack. The sender's message is gone once it is in the socket buffer.
    A Conduit crash loses what Conduit had read but not acked. **Refused unless
    `transport.allowUnacknowledged: true`**, with error `syslog.transport_unacknowledged` naming the transport and RELP
    as the alternative.
  - UDP: the same rule, plus kernel drops when the receive buffer fills. When opted in, the source reads the socket's
    drop counter (`SO_RXQ_OVFL` on Linux) and exports it as `conduit_syslog_udp_dropped_total`. UNVERIFIED: the
    counter's behavior on macOS. On a platform without the counter, Open refuses UDP (`syslog.udp_drops_unobservable`).
  - Decision D2 asks DeVaris whether the opt-in exists at all, or whether TCP and UDP are refused outright.
- Backpressure: RELP uses its window. TCP stops reading, so the sender's buffer fills. UDP cannot push back; drops are
  counted.
- Position: per connection, informational only. Replay comes from the sender (RELP), not from Conduit.
- Shutdown (invariant 7): stop accepting connections, drain read records to ack, send RELP responses, close.

#### 1b. S3 notification source (`s3` gains `mode: notifications`)

Lossless S3 change capture, which the S3 README says the listing mode cannot provide.

- Reads S3 event notifications from SQS (direct, or SNS-wrapped, or EventBridge-wrapped; the envelope is configured,
  not guessed). Each notification names objects. The source reads each object and splits it into records with the
  existing format readers (JSON lines, gzip, CloudTrail's `Records` array, Parquet).
- **Ack rule:** the SQS message is deleted only after every record of every object it names is acked. Until then the
  source extends the message's visibility timeout. A crash leaves the message in the queue, and SQS redelivers it.
  Redelivery produces duplicates, which at-least-once allows. Position: (message id, object key, version id, record
  index), so a restart within one object skips nothing.
- **Fail-closed points:**
  - A notified object that is missing when read: `s3.notification.object_missing`. The pipeline stops. Never skipped.
  - At Open and every `notifications.verifyInterval` (default 10 min): `GetBucketNotificationConfiguration` must route
    the configured events to this queue (or its SNS topic or EventBridge rule). If not: `s3.notification.unrouted`.
    A removed notification produces silence, not errors, so this check is the only way to see it.
  - A message the source cannot parse: DLQ with `s3.notification.unparseable`. The message is deleted only after the
    DLQ write is acked.
  - Optional reconciliation: `notifications.reconcile: listing` lists the prefix on a schedule and reports objects
    with no matching notification. Report only, with a metric, because the listing has the same lateness problem the
    README describes.
- Reuses the labs SQS client code, but is part of the `s3` connector: one connector owns the object format readers.
- Delivery: `s3` is a built-in connector whose version Conduit pins. The new mode ships first in a standalone build of
  `s3` from the same repository and tag, so users do not wait for a Conduit release (see _Delivery model_). The built-in
  copy picks it up at the next Conduit bump.

#### 1c. Webhooks (exists) and Firehose

`http` v0.5.0 already answers only after ack, with sender profiles. Add a `firehose` sender profile for Amazon Data
Firehose HTTP endpoint delivery (request and response envelope, access key header, retry window). UNVERIFIED:
Firehose's retry duration and response deadline; verified in that PR.

#### 1d. OTLP logs receiver (new connector, `otlp`)

gRPC and HTTP/protobuf OTLP logs. OTLP's export response is the ack: the receiver answers only after `Source.Ack` for
every record of the request, using the same rule as the webhook source. Traces and metrics stay out of scope until a
user asks. This also covers the AI tool telemetry that some products send as OTLP.

### Layer 2: destinations

#### 2a. SIEM presets on the HTTP destination

The HTTP family core design specifies the rebuilt `http` destination: timeouts, bounded retries, `Retry-After`,
idempotency keys, status classification, a pinned host. A **preset** is a named profile on that destination:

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

1. Request shape and batch encoding (NDJSON, a JSON array, a wrapped envelope), and maximum batch bytes and records
   (Sentinel: 1 MB per call, P3).
2. Auth: static token, OAuth client credentials (Sentinel's Entra ID, Google service account), or an HMAC signature.
3. Response classification, including **partial success**: a 2xx whose body reports per-record failures is parsed and
   classified per record. A 2xx is never taken as success for the whole batch without reading the body where the API
   can report partial failure.
4. **The ack meaning**, the ack rule below.

Initial presets, in order of measured demand (decision D1 can reorder): `splunk-hec`, `sentinel` (Logs Ingestion API
only, P3), `google-secops`, `crowdstrike-ngsiem`, `panther`, `xsiam`, `sumo`, `qradar`, `rapid7`. Elastic and
OpenSearch keep their own connector. Each preset ships with a contract test against a recorded server exchange and,
where a container exists (Splunk Enterprise does), against the real server.

**The ack rule for presets (invariant 1).** Each preset declares what its success response means: `durable` (the
system says it stored the data), `acknowledged-async` (success needs a second call: Splunk indexer acknowledgment), or
`accepted` (the system queued it and makes no durability statement). The destination acks a record only when its
preset's condition holds. For `acknowledged-async`, the destination keeps the batch pending, polls the ack endpoint,
and acks records only when the ack is `true`. When the ack does not arrive within `ack.timeout`, the batch is resent:
at-least-once, which may duplicate. Presets whose only mode is `accepted` open only with `<preset>.ack: accepted`
named in the configuration. The status API shows that ack mode on the pipeline. UNVERIFIED for every preset except
Splunk: which ack class it belongs to. Each preset's PR establishes this against the real service, and a preset
without a verified class does not ship.

#### 2b. Security Lake destination (`s3` gains `layout: security-lake`)

On the object-storage family: Parquet, zstd, one OCSF class per object, partitioned
`ext/<source>/region=<r>/accountId=<id>/eventDay=<YYYYMMDD>` by the record's own UTC event time (P4).

- Records are grouped by (`class_uid`, `accountId`, `eventDay`). A record whose `class_uid` has no configured custom
  source fails to the DLQ with `securitylake.class_unrouted`, never written to another class's prefix.
- A record with no parseable event time fails with `securitylake.time_missing`. It is never given ingest time, which
  would put it in the wrong `eventDay`.
- A record whose `metadata.version` is newer than the version the lake accepts fails with
  `securitylake.ocsf_version_unsupported` (P5, decision D4).
- Ack: a record is acked when the object holding it has been written (a successful `PutObject` or completed multipart
  upload). Object commit and the ack rule come from the object-storage family design.
- Credentials: assume the provider role that Security Lake creates, with the external ID. No static keys in examples.

#### 2c. Lakes

Snowflake, Databricks, BigQuery, ClickHouse and Iceberg are general catalog work (v0.23 catalog plan) and are not
duplicated here. This design only asks that each lands with an OCSF example pipeline.

### Layer 3: processors

#### 3a. OCSF mapping packs (standalone WASM processors, `ocsf-<family>`)

- One processor per source family (`ocsf-cloudtrail`, `ocsf-okta`, `ocsf-vpcflow`, ...), written in Go against
  generated OCSF types for a pinned schema version. Mapping logic is code with unit tests per event type, so it is
  reviewable and testable, and it is not a configuration language.
- Each record sets `class_uid`, `category_uid`, `activity_id`, `type_uid`, `time`, `severity_id`, and
  `metadata.version`, `metadata.product`. Source fields the mapping does not place go to `unmapped`, with their original
  path (invariant 6).
- A source value the target cannot hold (a timestamp that does not parse, an enum outside the mapped set) fails the
  record to the DLQ with `ocsf.<family>.<field>_unconvertible`. No lenient mode. A record whose event type the pack
  does not know maps to the Base Event class (0) with everything in `unmapped`, so nothing is dropped, and a counter
  per unknown type shows the pack's coverage.
- Packs are versioned by (pack version, OCSF version). A pack that emits two OCSF versions is two builds.

#### 3b. `ocsf-validate` (standalone WASM processor)

A standalone processor, not a built-in, so it ships on its own cadence with the packs (see _Delivery model_).
Validates a record against an embedded OCSF schema of a configured version: required attributes, types, enum values,
class membership. Failure goes to the DLQ with the path and the rule broken. It runs after every mapping pack in the
reference pipelines and in each pack's tests.

#### 3c. Reduction

- What exists: `filter` with conditions, `field.exclude`. Filtering is intended loss and stays explicit: every filter
  in a reference pipeline is named and counted (`conduit_processor_filtered_total{processor=...}`), so reduction is
  measured, not assumed. No sampling processor ships in this track. Sampling audit logs drops evidence and needs its
  own design if a user asks.
- With the state layer (v0.25): dedup with TTL, and windowed aggregation for high-volume classes (flow logs, DNS),
  within ADR 20261008.

#### 3d. Enrichment

- With the state layer: lookup tables (asset inventory, identity, IOC lists) and stream-table joins, fed by any
  source (a CMDB table over CDC, a threat-intel feed through the poll kit).
- GeoIP: a processor that reads an operator-supplied MaxMind-format database file. Conduit does not bundle a database;
  UNVERIFIED: the license terms of the free databases. A record whose IP has no match passes through unchanged, with a
  metadata flag. A missing or unreadable database file fails Open.
- PII redaction: tracked separately (the redaction work); security pipelines are a consumer.

### The SaaS audit-log kit

A Go package in `conduit-connector-sdk` (proposed path `sdk/poll`, kept internal to a first connector until a
second one uses it, the same rule as the vector-family core) with:

- **Auth:** API key, OAuth2 client credentials, OAuth2 with refresh token (stored in the position, never logged),
  JWT bearer.
- **Checkpoint:** a time window (`since`, `until`) or an opaque vendor cursor, stored in the position. Positions are
  versioned from the first release (invariant 2).
- **Late events:** time-window sources re-read an overlap (`overlap`, per vendor) and drop events already delivered,
  by vendor event id, using a set of ids at the window boundary that is kept in the position. That set is bounded by
  the overlap; ids older than the overlap are not kept. Crash-safe because the set and the cursor are written in the
  same position.
- **Pagination and rate limits:** link-header, cursor and offset pagination; token-bucket limiting; `Retry-After`;
  bounded backoff. A page fetch that keeps failing stops the pipeline with a coded error. It never skips the page.
- **Gap check (fail closed):** if the checkpoint is older than the vendor's declared retention, or the vendor rejects
  the cursor as expired, the source stops with `poll.cursor_expired`, naming the first time that can no longer be
  read. The only way past it is `poll.allowGap: true`, named the same way as `logrepl.allowWALGap`, and the source
  then emits a gap marker record so the gap is visible downstream.
- **Backfill:** a configured start time. The first run reads forward from it.

Each vendor source is a thin connector generated against the kit (the `--from-openapi` generator on the v0.24
roadmap, or `conduit generate`), reviewed like any other PR, and certified with:

- recorded fixtures of real responses, including pagination, rate limiting, an expired cursor and an empty window;
- an acceptance test on the fixtures in every PR;
- a scheduled run against a live test account where one is available (decision D6).

Candidate first set (identity, cloud, and SaaS admin audit logs; order set by D1): Okta System Log, Microsoft Entra ID
and Microsoft 365 audit, Google Workspace, GitHub audit log, 1Password, Slack audit, Atlassian, Salesforce, Duo,
Cloudflare (Logpush through S3 or HTTP, no poller needed), AWS GuardDuty and Security Hub (through EventBridge to SQS,
no poller needed), and the Anthropic and OpenAI compliance APIs.

### Registry

Add a `security` category and an `ocsf` capability to the registry manifest, so `conduit connector search` can filter
for them. Additive fields only.

## Alternatives considered

1. **A connector per vendor, written by hand.** Rejected: at one maintainer, a catalog of hundreds is unmaintainable,
   and it repeats pagination, auth and checkpoint bugs in each one.
2. **A declarative API spec (YAML describing auth, pagination and cursors) interpreted at run time.** It needs the
   least code per vendor. Rejected for now: it grows into a configuration language (conditions, templates, response
   expressions), which CLAUDE.md rules out, and a spec bug is harder to test than Go. Generated Go gets most of the
   saving and stays testable. Reconsider if generation does not keep up.
3. **One connector per SIEM.** Rejected: the HTTP destination already owns timeouts, retries, idempotency and status
   classification. A preset adds only what differs. A SIEM whose protocol is not HTTP batch (QRadar's syslog intake,
   for example) gets its own connector when a user needs it.
4. **Host the Kafka Connect or Logstash plugin ecosystems for security sources.** The Kafka Connect wrapper will give
   some of these anyway, and that is welcome. But most security SaaS sources have no Kafka Connect connector, and
   Logstash plugins are Ruby with no ack contract.
5. **Normalize to another schema (Elastic ECS, Sentinel ASIM, Chronicle UDM).** Rejected as the core format: OCSF is
   vendor-neutral, Linux Foundation governed, and Security Lake's native format. Mappings from OCSF to a SIEM's schema
   can be added per preset if a SIEM requires one.
6. **Accept plain TCP and UDP syslog with a README warning.** Rejected: a documented limitation is not a resolution
   for loss (October rules). See D2 for the named opt-in.

## Failure modes

| Failure | What happens | Detection |
| --- | --- | --- |
| Conduit killed mid-batch (any source) | Unacked records are redelivered by the upstream (RELP sender, SQS, webhook sender, OTLP client) or re-read from the position (poll kit) | chaos tests per source; duplicates allowed |
| Syslog over TCP or UDP, crash or overload | Loss. Refused unless named; when named, UDP drops are counted | `syslog.transport_unacknowledged`; `conduit_syslog_udp_dropped_total` |
| S3 notification for an object that no longer exists | Pipeline stops | `s3.notification.object_missing` |
| Bucket notification removed or redirected | Pipeline stops at the next check | `s3.notification.unrouted` |
| SQS visibility timeout expires during a large object | Message redelivered while still being read | visibility is extended while reading; a duplicate counter |
| SaaS cursor older than retention | Pipeline stops, naming the unreadable range | `poll.cursor_expired` |
| SaaS API publishes events late | Overlap re-read catches events up to `overlap` late; later ones are missed | per-source measurement in its PR (P8); the overlap default comes from that measurement |
| Rate limit or 5xx storm | Backoff; stop after the bound | `poll.fetch_failed` with the last status |
| SIEM returns 2xx with per-record failures | Failed records retried or sent to the DLQ per classification | partial-success contract test per preset |
| SIEM returns 2xx that does not mean stored | Refused unless named (`accepted`) | config check at Open; ack mode in status |
| Splunk ack never turns `true` | Batch resent after `ack.timeout`; duplicates possible | `conduit_http_ack_timeouts_total` |
| OCSF value cannot be converted | Record to DLQ | `ocsf.<family>.<field>_unconvertible` |
| Unknown vendor event type | Base Event with everything in `unmapped` | `conduit_ocsf_unknown_type_total{pack,type}` |
| OCSF version newer than Security Lake accepts | Record to DLQ | `securitylake.ocsf_version_unsupported` |
| Record has no event time (Security Lake) | Record to DLQ | `securitylake.time_missing` |
| Credentials revoked (any vendor) | Pipeline stops with the vendor's auth error, coded | `<connector>.auth_rejected` |

### External-state catalogue (October rule)

Per source family, what can happen while Conduit is not looking, and the test for each. Each connector's own design
section repeats its rows with test names.

- **Syslog:** sender restarts and resends (RELP: duplicates, allowed); sender switches to another receiver; the TLS
  certificate rotates.
- **S3 notifications:** queue purged (loss upstream of Conduit: detected only by the optional reconciliation listing,
  stated in the connector's README as the operator's risk, decision D5); notification removed (`unrouted`); object
  deleted or overwritten between notification and read (`object_missing`; overwrite is read by version id when
  versioning is on, otherwise refused at Open unless the operator states objects are immutable); bucket policy
  revoked (`auth_rejected`).
- **SaaS APIs:** retention shrinks (`cursor_expired`); tenant migrated or token rotated (`auth_rejected`); vendor
  changes an event's shape (an unknown field goes to `unmapped`; a type change fails the record).
- **SIEMs:** index or table deleted (the preset classifies the vendor's error as terminal, not retryable); token
  revoked; ingestion quota exceeded (retryable, with backoff, then a stop).
- **Security Lake:** custom source deleted or role trust changed (`auth_rejected`); Glue crawler not run (data written
  but not queryable; outside Conduit, noted in the docs and checked by the reference pipeline's end-to-end test).

## Upgrade and rollback

All new connectors and processors are additive. Existing changes:

- `s3` gains `mode: notifications` and `layout: security-lake`. Existing modes and their positions are unchanged.
  Notification positions carry a version byte from the first release.
- `http` gains presets and the `firehose` sender profile. A pipeline with no preset behaves as before.
- Rollback: a pipeline using a new mode or preset does not open on an older connector version, which rejects the
  unknown setting with a coded error. No serialized state is shared with existing modes.
- Poll-kit positions are versioned. A position format change ships a migration and an upgrade test (invariant 2).

## Observability

- Per source: records read, acked, and in flight; upstream acks sent; and for syslog, UDP drops and parse failures.
- Per S3 notification source: queue depth (from SQS attributes), visibility extensions, notification-route check
  results, reconciliation mismatches.
- Per poll source: cursor lag (now minus cursor time), overlap duplicates dropped, rate-limit waits, pages fetched.
- Per preset: ack mode (in status), batch size, ack latency, partial-failure counts, ack timeouts.
- Per mapping pack: records per OCSF class, unknown types, unconvertible fields.
- Runbook entries under `docs/operations/` for each coded stop: `cursor_expired`, `object_missing`, `unrouted`,
  `transport_unacknowledged`, `auth_rejected`.

## Test plan

- **Every source:** acceptance v2; kill -9 mid-batch with verification that every upstream message is either acked
  after its record was written or redelivered (chaos); a guard marked `// guard:` for each fail-closed check, with
  the test that kills its mutant.
- **Syslog:** RELP against rsyslog in a container (P7 verified there); fuzz targets for the RFC 5424 and 3164 parsers
  and the octet-counting framer.
- **S3 notifications:** LocalStack or MinIO with SQS; tests for object missing, notification removed, visibility
  expiry and redelivery.
- **Poll kit:** an in-process fake vendor that paginates, rate-limits, publishes late, and expires cursors; property
  tests for the overlap dedup (no event delivered zero times; a duplicate only across a crash); fuzz on the position
  decoder.
- **Presets:** recorded exchanges for each, including partial success; Splunk Enterprise in a container for indexer
  acknowledgment.
- **OCSF packs:** golden tests per event type from recorded vendor samples; `ocsf-validate` over every output;
  property: no source field disappears (each one is mapped or in `unmapped`).
- **Reference pipeline:** CloudTrail through S3 notifications, `ocsf-cloudtrail`, `ocsf-validate`, to Security Lake
  (MinIO-backed in CI, a real lake on a schedule) and to Splunk (container), with the filter counts and the byte
  reduction measured with benchi. No reduction or throughput number is published without that run.

## Risk tier per PR

- This document: Tier 2.
- Each new connector, preset, pack, and the poll kit: Tier 2 (connector or processor surface), with the data-path rules
  applied inside the connector: ack rule, fail-closed checks, guards, chaos test.
- `ocsf-validate`: Tier 2, in its own repository.
- Any engine change these need (for example, a new status field for a destination's ack mode): Tier 1.

## Delivery model

Connectors and processors are plugins. Nothing in this track needs a Conduit release except an engine change, so the
track ships continuously: each item is released when it passes its own gates, and users install it without upgrading
Conduit.

**What ships on its own cadence:**

- **Standalone connectors** (`syslog`, `otlp`, each SaaS source): own repository, own tags, published to the registry
  through the connector release gate. Installing one needs no Conduit upgrade.
- **Standalone WASM processors** (every `ocsf-<family>` pack and `ocsf-validate`): the same.
- **The poll kit**: a package in `conduit-connector-sdk`, released with the SDK. Sources pick it up when they bump the
  SDK.
- **Changes to built-in connectors** (`s3` notification mode and Security Lake layout; `http` presets if `http`
  becomes built-in): released from the connector's repository as a standalone build first. An unprefixed plugin name
  resolves to the standalone plugin and falls back to the built-in one only when no standalone plugin is installed
  (`pkg/plugin/connector/service.go`, `newDispenser`, `PluginTypeAny`), so an installed standalone `s3` runs ahead of
  the built-in copy. The built-in copy follows at the next Conduit bump.

**What waits for a Conduit release:** engine changes only. Today that is showing a destination's ack mode in pipeline
status, and anything the state layer needs (dedup, aggregation, lookup enrichment), which ships with the state layer
(v0.25).

**Continuous generation for the SaaS long tail.** A scheduled workflow, per vendor on a work list:

1. generates the source against the poll kit;
2. runs its acceptance test on recorded fixtures;
3. opens a PR labelled `generated` with the fixtures and the generator's version.

The PR is reviewed like any Tier 2 PR and merged on an approve and green CI. A release then follows through the
connector release gate. Nothing generated is released without review. Nightly runs against live accounts (decision
D6) catch vendor API drift and open an issue on the source's repository.

**What still paces delivery:**

- **Registry signing.** A release reaches `conduit connector install` only when the registry index is re-signed, which
  DeVaris does by hand. Connectors land in the index at the signing cadence, not per release. A user can still
  install from the GitHub release before that.
- **The connector release gate**: `connector.yaml` version matching the tag, acceptance tests, chaos tests.
- **Minimum Conduit version**: a connector built on a newer SDK or protocol may need a newer Conduit. The registry
  manifest records the minimum, and `conduit connector install` refuses a connector the running Conduit cannot load.
  UNVERIFIED: that install checks the minimum today; verified in the first release PR of the track.

**Order** (subject to D1), not tied to Conduit versions:

1. syslog source (RELP first); S3 notification mode (standalone `s3` build); `splunk-hec` and `sentinel` presets;
   `ocsf-cloudtrail`; `ocsf-validate`; Security Lake layout; the CloudTrail reference pipeline.
2. The poll kit and the generation workflow, then generated SaaS sources by demand; OTLP receiver; remaining presets.
3. With the state layer (v0.25): dedup, aggregation and lookup enrichment.
4. The registry `security` category; community packs.

`ROADMAP.md` gets one track entry that links here, not items per Conduit version.

## Open decisions for DeVaris

- **D1. Wedge or coverage.** Wedge: lead with OCSF packs, Security Lake and the reduction story, and find a design
  partner. Coverage: primitives and presets only, enough for evaluation checklists. This sets the order of everything
  above.
- **D2. Unacknowledged syslog transports.** (a) Refuse TCP and UDP outright, RELP only. (b) Allow them with
  `transport.allowUnacknowledged: true` and counters (proposed). Most network devices only speak UDP or TCP syslog, so
  (a) excludes them.
- **D3. Presets without a durable ack** (Splunk Cloud HEC, likely others). Proposed: refuse unless
  `<preset>.ack: accepted` is named, and show the mode in status. Alternative: do not ship such presets.
- **D4. OCSF version.** Proposed: packs emit 1.3.0 for Security Lake (if P5 holds) and the current release otherwise,
  as two builds. Alternative: one version, 1.3.0, everywhere until Security Lake moves.
- **D5. S3 queue purge.** A purge loses notifications before Conduit sees them. Proposed: reconciliation listing as
  a report, documented as outside Conduit's guarantee because the loss happens in the operator's queue. Alternative:
  make reconciliation required, at the cost of listing the bucket on a schedule.
- **D6. Live test accounts** for SaaS sources and SIEMs: which ones to pay for, and where the secrets live.
- **D7. Capacity.** The track has no release slots, but it competes for the same review and maintenance time as
  v0.24 and v0.25. Which work it displaces.

## Effort estimate

| Item | Size |
| --- | --- |
| Syslog source (RELP, TCP, TLS, UDP, two parsers) | M |
| S3 notification mode | M |
| HTTP presets framework plus `splunk-hec` (with indexer ack) and `sentinel` | M |
| Each further preset | S |
| Security Lake layout | S, after the object-storage family's Parquet writer |
| `ocsf-validate` and generated OCSF types | M |
| Each OCSF pack | S to M |
| Poll kit | L |
| Each generated SaaS source, with fixtures | S |
| OTLP logs receiver | M |
| Reference pipeline with benchi | S |

## Related

- [HTTP and webhooks on the HTTP family core](20261203-http-webhooks-family-core.md)
- [v0.23 catalog plan](20261203-v023-catalog-plan.md)
- [Vector destination family](20261208-vector-destination-family.md) (the family-core extraction rule)
- [Processor gap pack](20261209-processor-gap-pack.md)
- [ADR 20261008: state layer scope](../architecture-decision-records/20261008-state-layer-scope-windows-and-bounded-lateness.md)
- [Postmortem 20261021: data loss and process failures](../postmortems/20261021-data-loss-and-process-failures.md)
- OCSF schema: <https://schema.ocsf.io/>
