# OTLP logs receiver: premises verified against the OpenTelemetry Collector

## Summary

**Status: Proposed (2026-12-15).** Addendum to
[20261214-security-data-connectors.md](20261214-security-data-connectors.md), section 1d (OTLP logs receiver) and
premise P10. It records how a real OpenTelemetry Collector and the Go SDK treat each answer the `otlp` receiver can
give, before any receiver code relies on it. Section 1d, P10 and the failure table of the main design are updated in the
same change to state the corrected behaviour.

Result: P10 holds, and 13 premises (O1 to O13) are verified, with three corrections to section 1d:

1. **HTTP 500 is a permanent error to the Collector, which drops the data** (O2). The receiver must answer 503 for every
   internal error, never 500.
2. **Invalid UTF-8 reaches the receiver** (O9). A strict protobuf decoder rejects the whole request, and the OTLP/JSON
   payload cannot carry those bytes as valid JSON. The receiver decodes with the Collector's `pdata`, and a record whose
   strings are not valid UTF-8 is emitted in the protobuf payload format, flagged in metadata.
3. **`max_elapsed_time` bounds the persistent queue too** (O7). When it runs out, the item is deleted from the
   on-disk queue and is not sent again after the receiver recovers or the Collector restarts. The Collector's default
   is 5 minutes (O7c). The sender profile therefore admits a Collector only when `max_elapsed_time` is `0` (retry
   forever) or at least `minSenderRetryWindow` (proposed default 1 h, floor 15 min, as for the webhook source).

Risk tier: Tier 2 (docs only). Addresses #3799.

## Context

Section 1d makes the export response the ack: the receiver answers only after `Source.Ack` for every record in the
request. That guarantee ends at the sender's retry and queue (P10). Every design choice in 1d (the sender profile, the
`ackTimeout` rule, never using partial success) depends on how the sender reacts to each answer. Those reactions were
taken from the OTLP specification and memory. This addendum checks them against the real thing.

## How it was verified

- **Collector:** `otel/opentelemetry-collector-contrib:0.167.0@sha256:f563e1c93442c64c14b6922c9ec92ef611b74af509987e17014e685d64f2b8d0`
  (released 2026-12-11; reports `OpenTelemetry Collector Contrib/0.167.0 (linux/arm64) grpc-go/1.85.0`), in Docker
  Desktop on macOS arm64, `docker compose -p otlp-premises`, ports 127.0.0.1:47417 (Collector OTLP gRPC in) and 47418
  (health). Run as root only so `file_storage` can write to the named volume. Exporters: `otlp_grpc` (the `otlp` name is
  deprecated in 0.167.0 and logs a warning) and `otlphttp`.
- **Receiver under test:** a scripted OTLP logs receiver (`harness/otlpprobe.go.txt`), gRPC on 127.0.0.1:47317 and HTTP
  on 127.0.0.1:47318, built on `go.opentelemetry.io/collector/pdata` v1.73.0 and `google.golang.org/grpc` v1.86.0. A
  `mode.json` file scripts each answer: a gRPC code with or without `RetryInfo`, an HTTP status with or without
  `Retry-After`, a delay, or a partial success. It logs every request: transport, record count, sequence numbers, the
  gRPC deadline the server sees, compression, content type, size, and UTF-8 validity.
- **Load:** the same binary's `gen` mode sends sequence-numbered log records to the Collector over OTLP gRPC.
- **SDK:** `go.opentelemetry.io/otel/sdk/log` v1.48.0 with `otlploggrpc` v0.24.0 and the default batch processor.
- Each case uses short retry settings so it finishes quickly (`initial_interval: 500ms`, `max_interval: 2s`,
  `max_elapsed_time` per case). O7c uses the Collector's defaults.
- Date: 2026-12-15. Everything was torn down afterwards (`docker compose -p otlp-premises down -v`, image removed).

**Fixtures.** `20261215-security-data-connectors-otlp-premises/fixtures/<case>/` holds, per case, the Collector
config, the receiver's script (`mode.json`), the receiver's request log (`recv.jsonl`), the generator's output, notes,
and the Collector's log filtered to exporter, queue and receiver lines with the repeated resource attributes removed.
Nothing in them is secret: the hosts are Docker-internal and the data is generated. The receiver's tests reuse these
as recorded sender behaviour. The harness (`harness/`) reproduces every case with `bash harness/cases.sh [case]`; the
Go sources are stored as `.go.txt` so the repository's tooling does not build them.

## Results

| # | Premise | Result | Evidence |
| --- | --- | --- | --- |
| O1 | gRPC `UNAVAILABLE` is retried with backoff until `max_elapsed_time`, then dropped | **Holds.** 7 attempts over 7.5 s, then `Exporting failed. Dropping data. ... "no more retries left: rpc error: code = Unavailable ...", "dropped_items": 10`. Three failures then OK: delivered on the 4th attempt | O1a, O1b |
| O1' | `RetryInfo` sets the retry delay | **Capped by `max_interval`.** `RetryInfo` 3 s logged as `Throttle (3s)` but retried after `"interval": "2s"` (`max_interval: 2s`) | O1c |
| O2 | HTTP 429, 502, 503 retried (with `Retry-After`); 400 and 413 permanent | **Holds.** 503 and 429 retried; `Retry-After: 3` also capped at `max_interval` (2 s gaps). 502 retried. 400 and 413: `Dropping data`, `Permanent error` | O2a, O2b, O2d, O2e, O2f, O2g |
| O2' | HTTP 500 is retried | **False. Correction 1.** One attempt, then `"not retryable error: Permanent error: ... HTTP Status Code 500"`, `Dropping data` | O2c |
| O3 | `RESOURCE_EXHAUSTED` is permanent without `RetryInfo`, retried with it; `INVALID_ARGUMENT` permanent | **Holds.** Without: one attempt, `Dropping data`, `"dropped_items": 10`. With `RetryInfo` 1 s: retried, delivered on the 3rd attempt. `INVALID_ARGUMENT`: dropped | O3a, O3b, O3c |
| O3' | A request over the receiver's gRPC max receive size | **Permanent drop.** The gRPC server answers `ResourceExhausted` (`received message after decompression larger than max`) before the handler runs; the Collector drops the data. The limit applies to the decompressed size | O3d |
| O4 | Partial success with `rejected_log_records > 0` is treated as success and the rejected records are dropped | **Holds**, both transports: `warn ... Partial success response ... "message": "probe rejects 4", "dropped_log_records": 4`, no retry | O4a, O4b |
| O5 | The sender's export timeout cancels a slow answer and retries the request | **Holds**, both transports. The first attempt is cancelled at the timeout (`client-gone: context canceled`) and the same records are sent again 0.3 to 0.4 s later. **The gRPC server sees the caller's deadline** (`deadlineMs` 1999 of a 2 s timeout, 4999 of 5 s, 119999 of 120 s). HTTP carries no deadline | O5a, O5b, all gRPC cases |
| O6 | A persistent queue (`file_storage`) survives SIGKILL; a memory queue does not | **Holds.** Receiver down, 100 records queued, Collector `docker kill -s KILL`, restarted, receiver up: **100 of 100** delivered with `file_storage`, **0 of 100** without | O6a, O6b |
| O7 | `max_elapsed_time` bounds a persistent queue | **Holds. Correction 3.** `max_elapsed_time: 8s`: each batch is dropped after 8 s of `UNAVAILABLE`. After the receiver recovered, nothing was sent, and after a Collector restart the queue was empty. `max_elapsed_time: 0`: retried for 40 s and delivered all 3 batches once the receiver answered OK | O7a, O7b |
| O7c | The Collector's default retry window | See the row below this table | O7c |
| O8 | A full sending queue drops data | **It rejects instead.** With `queue_size: 2` and the receiver down, the Collector logs `Exporting failed. Rejecting data. ... "sending queue is full"` and answers its own client `UNAVAILABLE: sending queue is full` (18 of 20 requests). The loss, if any, moves to the Collector's upstream | O8 |
| O9 | Invalid UTF-8 from a sender reaches the receiver | **Holds. Correction 2.** An attribute `"\xff\xfe ok"` passes the Collector unchanged on both exporters (`fffe206f6b` at the receiver). `pdata` decodes it and keeps the bytes; `google.golang.org/protobuf` rejects the whole request (`string field contains invalid UTF-8`) | O9a, O9b |
| O9' | OTLP/JSON can carry those bytes | **Not as valid JSON.** `pdata`'s JSON marshaler writes the raw bytes into the JSON string (it round-trips through `pdata`, but the output is not valid UTF-8, and a standard JSON parser replaces them). int64 above 2^53 is written as a string (`"9007199254740993"`) and bytes as base64, as the OTLP/JSON spec says | `harness/jsoncheck.go.txt` |
| O10 | An SDK exporter keeps its queue in memory and gives up after a bounded time | **Holds.** The Go SDK made 2 attempts (the second with 3.8 s of deadline left), then `Shutdown` returned `exporter export timeout: rpc error: code = Unavailable` after 10.0 s. The 50 records exist nowhere else. The SDK sends without compression by default | O10 |
| O11 | Compression and content types | Both Collector exporters gzip by default (`grpc-encoding` and `Content-Encoding: gzip`). `otlphttp` sends `application/x-protobuf`, or `application/json` with `encoding: json` | O11a, O11b, all cases |
| O12 | Request sizes the Collector sends | **Forwarded as received.** With the default sending queue (no batching configured), 4 requests of 5000 records reached the receiver as 4 requests of 2.95 MB (decompressed). The default gRPC server limit, 4 MiB, is close to that; above it, see O3' | O12 |
| O13 | A request held by the receiver when the Collector is SIGKILLed is sent again, not lost | **Holds.** The held attempt ends with `client-gone: context canceled`. After restart the Collector logs `Loaded queue metadata ... "dispatchedItems": 1`, `Moved items for dispatching back to queue`, and sends the same 10 records again, answered OK | O13 |

**O7c, the Collector's default retry window.** With no `retry_on_failure` and no `timeout` in the exporter config and
the receiver answering `UNAVAILABLE` throughout: 14 attempts from 21:19:55.130 to 21:24:35.258, then `Exporting
failed. Dropping data.` The default window is therefore about 5 minutes (4 min 40 s here, the last backoff not fitting
in the rest). The intervals grew to 20.0, 26.9, 28.7 and 38.8 s (the documented `max_interval` of 30 s with
randomization). The default export timeout is 5 s (`deadlineMs` 4998). A Collector left at its defaults loses data
after a 5-minute receiver outage, persistent queue or not.

Also observed: the Collector's OTLP receiver does not fill `observed_time_unix_nano` for records that arrive over OTLP
(every case shows `observedNs: 0`), so the mapping's time rule must not assume an observed time is present. And the
Collector answers its own client success as soon as data is enqueued (every `gen` run reports `ok`), so a drop inside a
Collector is never visible upstream of it: only the Collector's log and metrics show it.

## Corrections to section 1d

1. **Status codes.** The receiver's answers are limited to: success after every record is acked; gRPC `UNAVAILABLE`
   (with `RetryInfo`) or HTTP 503 (with `Retry-After`) for every condition that is not success, including internal
   errors, back-pressure, `ackTimeout`, shutdown and a stalled pipeline. HTTP 500, 400, 413, gRPC `INVALID_ARGUMENT`,
   `RESOURCE_EXHAUSTED` without `RetryInfo`, and partial success are never sent for data the receiver has not handled,
   because the Collector drops on each of them (O2', O2, O3, O4).
2. **`Retry-After` and `RetryInfo` are hints the Collector caps at its `max_interval`** (O1', O2). Back-pressure must
   assume the sender retries within `max_interval` (30 s by default, up to 38.8 s observed with randomization, O7c),
   whatever delay the receiver suggests.
3. **Decoding uses `pdata`, never strict protobuf-go** (O9). A record whose strings are not valid UTF-8 is emitted with
   the protobuf payload format and `otlp.invalid_utf8=true`, since the OTLP/JSON payload cannot carry it (O9'). Records
   with valid strings keep the OTLP/JSON payload.
4. **The receive limit (`maxRequestBytes`) defaults to 64 MiB decompressed**, well above what a Collector forwards
   without batching (O12), because a request over the limit is dropped by the sender (O3'). The README tells operators
   to keep `sending_queue.batch` sizes under it. A request over the limit is logged with
   `otlp.request_too_large` and counted; the receiver cannot make the sender keep it.
5. **Sender profile `collector-persistent-queue`** requires `sending_queue.storage` (O6) and declares
   `sender.retryWindow` = `retry_on_failure.max_elapsed_time`. It is admitted when the window is `0` or at least
   `minSenderRetryWindow` (default 1 h, floor 15 min, as for the webhook source), because the queue deletes an item
   when the window runs out (O7). The Collector's default window, 5 minutes (O7c), is refused with
   `otlp.sender_cannot_replay`. The README recommends `max_elapsed_time: 0`.
6. **Runtime deadline (gRPC).** The server sees the caller's deadline (O5), so the receiver answers `UNAVAILABLE`
   shortly before it even when the declared `sender.exportTimeout` is wrong, and counts and logs the mismatch. HTTP
   relies on the declared value.
7. **SDK senders** keep data in memory and give up after their export timeout (O10): refused unless
   `sender.allowVolatileQueue: true` is named, as the design proposed.

## Not verified

- HTTP 504: covered by the OTLP specification's retryable list; not provoked here.
- A Collector `filelog` or other non-OTLP upstream: O8 shows a full queue answers the upstream `UNAVAILABLE`; whether a
  given upstream receiver keeps or drops data on that answer is that receiver's behaviour, outside this design.
- SDKs other than Go.

## Related

- [Security data connectors](20261214-security-data-connectors.md), section 1d and P10
- [HTTP and webhooks on the HTTP family core](20261203-http-webhooks-family-core.md) (sender profiles, the webhook
  retry-window floor)
- OTLP specification, "OTLP/gRPC Response" and "OTLP/HTTP Response" (retryable codes)
