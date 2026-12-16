# OTLP logs receiver: premises verified against the OpenTelemetry Collector

## Summary

**Status: Proposed (2026-12-15).** Addendum to
[20261214-security-data-connectors.md](20261214-security-data-connectors.md), section 1d (OTLP logs receiver) and
premise P10. It records how a real OpenTelemetry Collector and the Go SDK treat each answer the `otlp` receiver can
give, before any receiver code relies on it. Section 1d, P10 and the failure table of the main design are updated in the
same change to state the corrected behaviour.

Result: P10 holds, and 17 premises (O1 to O17) are verified. **Three premises were wrong** and are corrected:

1. **HTTP 500 is a permanent error to the Collector, which drops the data** (O2). The receiver must answer 503 for every
   internal error, never 500.
2. **Invalid UTF-8 reaches the receiver** (O9). A strict protobuf decoder rejects the whole request, and the OTLP/JSON
   payload cannot carry those bytes as valid JSON. The receiver decodes with the Collector's `pdata`, and a record whose
   strings are not valid UTF-8 is emitted in the protobuf payload format, flagged in metadata.
3. **`max_elapsed_time` bounds the persistent queue too** (O7). When it runs out, the item is deleted from the
   on-disk queue and is not sent again after the receiver recovers or the Collector restarts. The Collector's default
   is 5 minutes (O7c). The sender profile therefore admits a Collector only when `max_elapsed_time` is `0`
   (declared as `sender.retryWindow: unlimited`) or at least `minSenderRetryWindow` (proposed default 1 h, floor
   15 min, as for the webhook source).

Together with the oversized-request rule from the first review (O14 to O17), they make **eight changes to section 1d**,
listed in _Changes to section 1d_. The one residual loss, gRPC requests above the hard cap, is bounded and was accepted
by DeVaris on 2026-12-15 (_Decision: requests above the gRPC hard cap_).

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
- O14 to O17 (added after the first review) use the same image and harness (`harness/oversize.sh`), with the
  receiver's `maxRequestBytes` read from `mode.json` on every request so a run can raise it mid-retry, and its gRPC
  hard cap set with `-maxrecv`. O17 raises the Collector receiver's `max_recv_msg_size_mib` to 1024 to pass a
  210 MiB and a 316 MiB request.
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
| O14 | An oversized request refused retryably is kept by the Collector and delivered once the limit is raised | **Holds, both transports.** HTTP: the receiver read 101 bytes of a body over a 100-byte limit and answered 503 with `Retry-After: 1` without reading the rest; the Collector logged `Throttle (1s) ... HTTP Status Code 503`, retried 7 times, and the same 10 records were delivered (200) 1 s after the limit was lifted at 22:03:22. gRPC: a 3176-byte request over a 500-byte handler limit got `UNAVAILABLE` + `RetryInfo` 1 s five times (`otlp.request_too_large: 3176 bytes over maxRequestBytes 500` in the Collector's log), then OK when the limit was lifted at 22:03:40. No `Dropping data` in either | O14a, O14b |
| O15 | A request over the gRPC library's max receive size can be seen by the receiver | **Holds.** A `stats.Handler` sees the RPC end with `ResourceExhausted` (`grpc: received message after decompression larger than max 4000`) although the handler never runs. The Collector still drops it | O15 |
| O16 | The Collector's own OTLP receiver limit at its default | **4 MiB.** A 3,771,812-byte request was accepted; a 5,388,812-byte one was refused at the Collector's receiver with `ResourceExhausted ... (5388812 vs. 4194304)`, back to its client. A Collector at its defaults cannot accept, and so cannot forward unbatched, a request above 4 MiB | O16 |
| O17 | Is a 256 MiB gRPC hard cap practical | **Yes for memory, with a concurrency bound.** One request of 200,000 records, 220,872,428 bytes (210.6 MiB) decompressed, went through a Collector whose receiver accepts 1 GiB and was accepted under a 256 MiB cap; the receiver's peak RSS was 995 MB, about 4.5 times the request. A 331,072,430-byte (315.7 MiB) request was refused by the library before the handler, seen by the stats handler, and dropped by the Collector | O17a, O17b |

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

## Changes to section 1d

1. **Status codes.** The receiver's answers are limited to: success after every record is acked; gRPC `UNAVAILABLE`
   (with `RetryInfo`) or HTTP 503 (with `Retry-After`) for every condition that is not success, including internal
   errors, back-pressure, `ackTimeout`, shutdown, a stalled pipeline and an oversized request. HTTP 500, 400, 413,
   gRPC `INVALID_ARGUMENT`, `RESOURCE_EXHAUSTED` without `RetryInfo`, and partial success are never sent for data the
   receiver has not handled, because the Collector drops on each of them (O2', O2, O3, O4).
2. **`Retry-After` and `RetryInfo` are hints the Collector caps at its `max_interval`** (O1', O2). Back-pressure must
   assume the sender retries within `max_interval` (30 s by default, up to 38.8 s observed with randomization, O7c),
   whatever delay the receiver suggests.
3. **Decoding uses `pdata`, never strict protobuf-go** (O9). A record whose strings are not valid UTF-8 is emitted with
   the protobuf payload format and `otlp.invalid_utf8=true`, since the OTLP/JSON payload cannot carry it (O9'). Records
   with valid strings keep the OTLP/JSON payload.
4. **Oversized requests fail closed and can be recovered** (review B1; O14). `maxRequestBytes` (default 64 MiB,
   decompressed) is the receiver's own limit, decided in the receiver, never by a library:
   - HTTP: the receiver reads at most `maxRequestBytes` of the body (compressed bytes, and the decompressed stream is
     capped the same way) and answers **503 with `Retry-After`** for a larger one, never 413 (O14a).
   - gRPC: the handler answers **`UNAVAILABLE` with `RetryInfo`** for a request over `maxRequestBytes` (O14b).
   - Both log `otlp.request_too_large` at error level with the request's size and the limit, as a coded log line (a
     standalone connector has no metrics endpoint). The Collector keeps the item and retries it within its window, so
     an operator who raises `maxRequestBytes` within the sender's retry window loses nothing (runbook
     [`otlp-request-too-large`](../operations/otlp-request-too-large.md)).
5. **The gRPC hard cap is separate and higher.** The library's max receive size, `maxRequestHardCap` (default 256 MiB,
   at least `maxRequestBytes`), is a memory cap only (O17: peak RSS about 4.5 times the request). A request above it is
   refused by the library with `RESOURCE_EXHAUSTED` before the handler runs, which the sender drops (O3', O17b). The
   receiver detects it with a `stats.Handler` (O15) and **stops with the coded error `otlp.request_over_hard_cap`**
   (logged with the size), so the pipeline is degraded and visible
   instead of running on. The stop does not bring that request back: see _Decision: requests above the gRPC hard
   cap_. To bound memory, the gRPC server limits concurrent streams (`maxConcurrentStreams`, default 4) so at most that
   many hard-cap requests are held at once.
   The same detection covers every other answer the gRPC library gives before the receiver runs, found in review of
   the receiver (`ConduitIO/conduit-connector-otlp` PR 11, with fixtures there): an unknown compression is answered
   `UNIMPLEMENTED` and an unreadable compressed body `INTERNAL`, and the Collector drops on both after one attempt.
   The receiver registers every compression the Collector's `otlp_grpc` exporter offers (gzip, zstd, snappy; 0.167.0
   refuses lz4, zlib and deflate at start), its decompressors never fail (an undecompressable body becomes a
   malformed raw record), and anything left stops the source with `otlp.request_refused_by_library`. That residual is
   a separate decision: see _Decision: other gRPC library refusals_.
6. **Sender profile `collector-persistent-queue`** requires `sending_queue.storage` (O6) and declares the Collector's
   `retry_on_failure.max_elapsed_time` as `sender.retryWindow`. `0` there means "retry forever", so it is declared as
   **`sender.retryWindow: unlimited`**: in the webhook source `0` means "no retries" and is refused, and the same key
   must not mean the opposite here. `0` is refused as in the webhook source. The profile is admitted when the window is
   `unlimited` or at least `minSenderRetryWindow` (default 1 h, floor 15 min, as for the webhook source), because the
   queue deletes an item when the window runs out (O7). The Collector's default window, 5 minutes (O7c), is refused
   with `otlp.sender_cannot_replay`. The README recommends `max_elapsed_time: 0`.
7. **Runtime deadline (gRPC).** The server sees the caller's deadline (O5), so the receiver answers `UNAVAILABLE`
   shortly before it even when the declared `sender.exportTimeout` is wrong, and counts and logs the mismatch. HTTP
   relies on the declared value.
8. **SDK senders** keep data in memory and give up after their export timeout (O10): refused unless
   `sender.allowVolatileQueue: true` is named, as the design proposed.

## Decision: requests above the gRPC hard cap

**Decided by DeVaris on 2026-12-15: option (a)**, recorded on #3806 in comment
[7752603161](https://github.com/ConduitIO/conduit/pull/3806#issuecomment-7752603161) ("Decision @ df4616d"): a 256 MiB
library hard cap, detection with a `stats.Handler`, and a coded stop (`otlp.request_over_hard_cap`). Below the cap,
oversized requests fail closed with `UNAVAILABLE`/503 and are recoverable within the sender's retry window.

**The residual.** A gRPC request whose decompressed size exceeds `maxRequestHardCap` is rejected by the gRPC library
before the receiver's code runs. The library answers `RESOURCE_EXHAUSTED` without `RetryInfo`, the sender drops the
request (O3', O17b), and the receiver can only detect it afterwards (O15). HTTP has no such residual: the receiver
decides every HTTP size itself.

**The numbers.**

- A Collector at its defaults accepts at most 4 MiB per request on its OTLP receiver (O16) and forwards requests as
  received (O12). To reach the receiver above the cap, a sender must be configured to accept or build requests above
  256 MiB: a raised `max_recv_msg_size_mib` and exporter batching above 256 MiB. The default cap is 64 times the
  default Collector limit.
- 256 MiB is practical: a 210.6 MiB request was accepted with a peak RSS of 995 MB (O17a). With 4 concurrent streams
  the worst case is about 4.5 GB.
- Raising the cap to the gRPC maximum (2 GiB) would need about 9 GB of RSS per request by the same ratio, which no
  deployment should provide; and it would only move the residual to 2 GiB, not remove it. No gRPC hook sees the
  message length before the library reads the message, so the decision cannot be moved into the receiver.

**What (a) means in practice.** A request above the cap is lost at the sender, and the source stops at once with
`otlp.request_over_hard_cap`, so the operator sees it and the sender's later data waits in its queue instead of
following it. The README and the [runbook](../operations/otlp-request-too-large.md) tell operators to keep the
sender's batches under `maxRequestBytes`.

### Alternatives

- **(b) Also require a declared sender maximum.** The source would refuse to open unless the sender profile declares
  its largest request (`sender.maxRequestBytes`) at or under `maxRequestBytes`. It lost because the declaration cannot
  be verified: it narrows the residual to misdeclared senders without closing it, and adds a setting that reads as a
  guarantee it is not. (a) already detects the actual event and stops.
- **(c) HTTP only.** Refusing the gRPC transport removes the residual entirely, because the receiver decides every HTTP
  size itself. It lost on cost: gRPC is the transport most Collectors and SDKs use by default, and the residual it
  removes needs a sender deliberately configured above 64 times the default Collector limit (O16).
- **Raise the cap to the gRPC maximum (2 GiB).** About 9 GB of RSS per request by O17's ratio, and it only moves the
  residual to 2 GiB.

## Decision: other gRPC library refusals

**Decided by DeVaris on 2026-12-16**, extending option (a) of the hard-cap decision; recorded on #3808 in comment
[7756587242](https://github.com/ConduitIO/conduit/pull/3808#issuecomment-7756587242) ("Decision @ 58846f2"), with
his own confirmation in that thread. It is a separate decision from the hard cap above.

**What it covers.** A request the gRPC library refuses before the receiver's handler for a reason other than size.
With gzip, zstd and snappy registered and decompressors that never fail, what remains is a compression no Collector
offers, or an unknown method: the library answers `UNIMPLEMENTED`, and the sender drops the request. The receiver
detects it with the same `stats.Handler` and stops the source with `otlp.request_refused_by_library`. A caller that
cancelled or ran out of time is excluded: it retries.

**Why it is bounded.** A Collector cannot reach it with any compression it offers (fixtures in
`ConduitIO/conduit-connector-otlp`, `test/premises/library-refusals/`), so only a sender outside the profile, or a
misconfigured one, can; and the first such request stops the source, so it does not repeat unnoticed.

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
