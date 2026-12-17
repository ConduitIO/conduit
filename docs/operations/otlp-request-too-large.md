# OTLP request too large (`otlp.request_too_large`, `otlp.request_over_hard_cap`)

The `otlp` source refuses an export request whose decompressed size is over its `maxRequestBytes` setting (default
64 MiB). It never answers with a status the sender treats as permanent: HTTP gets 503 with `Retry-After`, gRPC gets
`UNAVAILABLE` with `RetryInfo`. An OpenTelemetry Collector keeps the request in its sending queue and retries it until
its `retry_on_failure.max_elapsed_time` runs out (verified: design addendum
[20261215-security-data-connectors-otlp-premises.md](../design-documents/20261215-security-data-connectors-otlp-premises.md),
O14). Nothing is lost while that window is open.

Above `maxRequestBytes` there is a second, higher limit for gRPC only: `maxRequestHardCap` (default 256 MiB), the
gRPC library's maximum message size. A request over it is refused by the library before the source sees it, and the
sender **drops** it. The source detects that and stops with `otlp.request_over_hard_cap`.

## Symptom

- `otlp.request_too_large` in the Conduit log at error level, with the request's size and the limit, repeating with
  each retry. A standalone connector has no metrics endpoint, so the coded log line is the signal. The sender's own
  log shows retries (`Exporting failed. Will retry`, with `HTTP Status Code 503` or
  `otlp.request_too_large ... over maxRequestBytes`). Its queue grows. No records from it arrive.
- `otlp.request_over_hard_cap`: the pipeline is degraded with that code (logged at error level), and the sender
  logged `Exporting failed. Dropping data.` with `ResourceExhausted`.

## Diagnosis

1. Read the size in the error and compare it with `maxRequestBytes` (and, for gRPC, `maxRequestHardCap`).
2. Find what makes the sender's requests that large: its `sending_queue.batch` settings, or a raised
   `max_recv_msg_size_mib` on its receiver that lets large requests in. A Collector at its defaults forwards at most
   4 MiB per request.
3. Check the sender's retry window (`retry_on_failure.max_elapsed_time`). That is how long you have. With
   `max_elapsed_time: 0` (declared as `sender.retryWindow: unlimited`), you are not on a clock.

## Remediation

**`otlp.request_too_large`** (nothing is lost yet):

1. Raise `maxRequestBytes` on the source to at least the reported size, and at most `maxRequestHardCap`. Restart the
   pipeline. Do it within the sender's retry window.
2. The sender's next retry is accepted and its queue drains. Check that `otlp.request_too_large` stops appearing in
   the log.
3. If the size is above what you want to hold in memory (peak memory is about 4.5 times the request), lower the
   sender's batch size instead, and restart the sender before its window runs out. Requests already in its queue keep
   their size, so raise the limit long enough to drain them.

**`otlp.request_over_hard_cap`** (that request is lost at the sender):

1. Lower the sender's batch size so its requests stay under `maxRequestBytes`.
2. Restart the pipeline. The sender's later data waited in its queue while the source was stopped and is delivered.
3. Find the lost request's time range in the sender's log (`Dropping data`, `dropped_items`) and replay it from the
   origin if the origin can replay.
