# Metrics

## Overview

Conduit comes with a number of already defined metrics. The metrics available
are exposed through an HTTP API and ready to be scraped by Prometheus. It's also
possible to easily define new metrics with existing types, or just create a
completely new metric type.

## Accessing metrics

Metrics are exposed at `/metrics`. For example, if you're running Conduit
locally, you can get metrics if you run `curl localhost:8080/metrics`.

## Available metrics

- **Conduit metrics**: We currently have a number of high level pipeline,
  processor and connector metrics, all of which are defined
  in [`measure.go`](https://github.com/ConduitIO/conduit/blob/main/pkg/foundation/metrics/measure/measure.go).
  Those are:

    | Pipeline name                                  | Type      | Description                                                                                                    |
    |------------------------------------------------|-----------|----------------------------------------------------------------------------------------------------------------|
    | `conduit_pipelines`                            | Gauge     | Number of pipelines by status.                                                                                 |
    | `conduit_pipeline_recoveries_total` | Counter | Number of times a pipeline run ended with a non-fatal error and was sent to recovery, by pipeline name and `cause`: `nack_no_progress` (a record was nacked, the dead-letter queue did not take it, and its source acked no new record during the run; counted per source, see `pipelines.error-recovery.max-same-record-retries`), `nack` (the same, in a run in which the source did make progress) or `other` (any other error: connection loss, failed open, node error). A rising `nack_no_progress` count with a flat `other` count is the signature of a poison record; see [the runbook](operations/pipeline-recovering.md). The pipeline's `Recovering` status error carries the same cause, the error text and, for `nack_no_progress`, the source, position and count. Summed over `cause` it equals `pipeline_recovering_count` (same events, no cause label), which is kept for existing dashboards. |
    | `conduit_pipeline_status_persist_failures_total` | Counter | Number of pipeline status writes that failed to reach the pipeline store, by pipeline name. A run keeps going when its status write fails; the stored status, which decides what the next boot starts, lags until a later write lands. Should stay at 0; investigate the database when it rises. |
    | `conduit_plugin_protocol_deprecated` | Gauge | `1` for a standalone connector plugin that negotiated a deprecated connector protocol version (v2, removed no earlier than v0.24, or v1, no earlier than v0.25) when Conduit loaded it, `0` for one on the current protocol, by plugin, plugin version and negotiated protocol version. Protocol v2 is removed no earlier than v0.24; see [the runbook](operations/plugin-protocol-deprecated.md). |
    | `conduit_connector_ambient_credentials_total` | Counter | Number of built-in connector decisions about the host's ambient cloud credentials, by plugin and outcome (`used`, `denied_disabled`, `denied_endpoint`, `denied_redirect`, `denied_link_local`, `denied_resource`, `denied_proxy`). See [ambient credentials](operations/ambient-credentials.md). |
    | `conduit_kcrest_requests_total` | Counter | Requests served by the [Kafka Connect REST listener](operations/kafka-connect-rest-api.md), by `route` (the matched path pattern, never a connector name), `method` and status `code`. Only present when `api.kafka-connect.address` is set. |
    | `conduit_kcrest_translation_blocked_total` | Counter | Create or update requests the Kafka Connect REST listener refused because the translation had a blocking finding (`kc.rest.translation_blocked`, `kc.rest.gap_acceptance_required`), by connector `class` (a class the rules know, else `unknown`) and `code`. |
    | `conduit_kcrest_literal_secret_refused_total` | Counter | Create or update requests refused because a secret key held a plain value (`kc.rest.literal_secret`). |
    | `conduit_kcrest_delete_refused_total` | Counter | `DELETE` requests refused because the connector's pipeline holds a position (`kc.rest.delete_discards_offsets`). A count that rises with nobody acting means a client keeps trying to delete a connector it cannot; see [the runbook](operations/kafka-connect-rest-api.md). |
    | `conduit_kcrest_soft_deleted_connectors` | Gauge | Connectors deleted in `soft` mode whose pipelines and positions are kept, so their sources' resources (a Postgres replication slot, a consumer group seat) stay held. `NaN` when the store cannot be read. |
    | `conduit_kcrest_request_seconds` | Histogram | Duration of requests served by the Kafka Connect REST listener, by `route`. |
    | `conduit_connectors`                           | Gauge     | Number of connectors by type (source, destination).                                                            |
    | `conduit_processors`                           | Gauge     | Number of processors by name and type.                                                                         |
    | `conduit_connector_bytes`                      | Histogram | Number of bytes* a connector processed by pipeline name, plugin, type (source, destination) and component ID.  |
    | `conduit_connector_records_total`               | Counter   | Number of records a connector processed by pipeline name, plugin, type (source, destination) and component ID. |
    | `conduit_connector_errors_total`                | Counter   | Number of errors a connector returned by pipeline name, plugin, type (source, destination) and component ID.   |
    | `conduit_dlq_bytes`                            | Histogram | Number of bytes* a DLQ connector processed per pipeline and plugin.                                            |
    | `conduit_dlq_records_total`                     | Counter   | Number of records a DLQ connector processed per pipeline and plugin.                                           |
    | `conduit_dlq_errors_total`                      | Counter   | Number of errors a DLQ connector returned per pipeline and plugin.                                             |
    | `conduit_pipeline_execution_duration_seconds`  | Histogram | Amount of time records spent in a pipeline.                                                                    |
    | `conduit_connector_execution_duration_seconds` | Histogram | Amount of time spent reading or writing records per pipeline, plugin, connector type (source, destination) and component ID. |
    | `conduit_processor_execution_duration_seconds` | Histogram | Amount of time spent on processing records per pipeline, processor and component ID.                           |
    | `conduit_processor_avro_encode_schema_fallback_total` | Counter | Number of records the `avro.encode` `fromRecord` strategy encoded with an inferred schema because they carried none (by subject). |
    | `conduit_dlq_execution_duration_seconds`       | Histogram | Amount of time spent writing records to DLQ connector per pipeline and plugin.                                 |
    | `conduit_inspector_sessions`                   | Gauge     | Number of inspector sessions by ID of pipeline component (connector or processor)                              |
    | `conduit_funnel_destination_flushes_total`     | Counter   | Number of times an arch-v2 batching destination's buffer was taken for writing, by pipeline name, plugin, component ID and trigger (`size`, `bytes`, `deadline_arrival`, `deadline_timer`, `ack_queue`, `drain`, `close`). `deadline_timer` counts partial batches flushed by the `sdk.batch.delay` timer. |
    | `conduit_funnel_destination_flush_linger_seconds` | Histogram | Age of the oldest buffered record when an arch-v2 batching destination's buffer was taken for writing, by pipeline name, plugin and component ID. A p99 above twice `sdk.batch.delay` means the flush is waiting behind something; see [the runbook](operations/archv2-destination-batching.md#a-partial-batch-waits-longer-than-sdkbatchdelay). |
    | `conduit_funnel_destination_plugin_batching_neutralised_total` | Counter | Number of arch-v2 destination (and dead-letter-queue) builds whose plugin was configured with `sdk.batch.size` or `sdk.batch.delay` `0` so it does not batch behind the engine, by pipeline name, plugin and component ID. Counted once per start of the pipeline, recovery restarts included. A destination that is slow behind a 1-record source and is not counted may batch inside its plugin without declaring `sdk.batch.*`; see [the runbook](operations/archv2-destination-batching.md). |
    | `conduit_persister_commit_seconds` | Histogram | Time the connector persister's state store commit took, by `store` (`badger`, `sqlite`, `postgres`, `inmemory`, `other`). The upstream ack of a position waits for this commit, and a durable commit is an fsync, so a high p99 is a disk or database problem that delays every pipeline's acks. Alert when the p99 stays above 1 s; see [the runbook](operations/durable-state-commits.md#slow-state-commits). |
    | `conduit_source_ack_backlog` | Gauge | Positions a source's `Ack` admitted that its plugin has not yet received, by component ID. At 40,000 the plugin's ack rate is the pipeline's bottleneck; see [the runbook](operations/source-ack-backlog.md). |
    | `conduit_source_ack_wait_seconds` | Histogram | Time a source's `Ack` waited for the ack backlog to drain, by component ID and `reason` (`count` or `bytes`; `bytes` if both bounds hold the call). A non-zero rate means the pipeline runs at the plugin's ack rate. |
    | `conduit_orchestrator_write_lock_wait_seconds` | Histogram | Time an orchestrator config write (pipeline, connector or processor create, update or delete) waited for its pipeline's write lock, by write (for example `connectors.Delete`). Almost every observation is zero: a wait means two writes to one pipeline overlapped. |
    | `conduit_orchestrator_write_lock_refusals_total` | Counter | Config writes refused with `orchestrator.pipeline_config_busy` because the pipeline's write lock stayed held for 5 seconds, by write. A rising count means a write is stuck holding the lock, for example a connector delete hook that hangs. |
    | `conduit_source_ack_backlog_bytes` | Gauge | Position bytes a source's `Ack` admitted that its plugin has not yet received, by component ID. Bounded by 128 MiB (or two of the largest Acks); see [the runbook](operations/source-ack-backlog.md). |
    | `conduit_source_ack_backlog_bytes_cap` | Gauge | The byte bound the source's `Ack` admits against, by component ID. Set once when the source opens. |
    | `conduit_source_ack_flush_on_wait` | Gauge | 1 when an `Ack` that waits on the byte bound asks the persister to flush, else 0, by component ID. Set once when the source opens. |
    | `conduit_source_ack_accounting_errors_total` | Counter | Times the ack backlog counters drifted and were clamped or healed, by component ID. Any non-zero value is an engine bug (error code `CONNECTOR_SOURCE_ACK_BYTES_ACCOUNTING`). |
    | `conduit_source_position_bytes_max` | Gauge | Largest source position in bytes seen by a source's `Ack`, by component ID. Where it exceeds 3,355 B the 128 MiB byte bound binds before the 40,000 position bound. |

  *We calculate bytes based on the JSON representation of the record payload
  and key.

  **`component_id` label (added in P7):** `conduit_connector_bytes`,
  `conduit_connector_execution_duration_seconds` and
  `conduit_processor_execution_duration_seconds` carry a `component_id` label
  holding the connector or processor **instance ID** — the same ID space used
  by the topology nodes and by `conduit_inspector_sessions` /
  `conduit_inspector_dropped_records_total`. This is an additive change: no
  existing label was removed, so dashboards/queries that only aggregate on the
  pre-existing labels (`pipeline_name`, `plugin`, `type`/`processor`) keep
  working unchanged. Per-node attribution (e.g. a fleet UI's per-node
  throughput view) is opt-in — group or filter by `component_id` to get it.
  Because a new label starts a new Prometheus series, upgrading Conduit resets
  the counters/histograms these three metrics contribute to (the old series
  stop being written, new ones carrying `component_id` start from zero); this
  does not affect any other metric and has no effect on pipeline state or
  data.

  **Record and error counters (added for connector observability, #3013):**
  `conduit_connector_records_total` and `conduit_connector_errors_total` carry
  the same `pipeline_name`/`plugin`/`type`/`component_id` label set as
  `conduit_connector_bytes` and `conduit_connector_execution_duration_seconds`,
  so a dashboard can join records, bytes, latency and errors on `component_id`.
  `records` is incremented at the connector boundary — once per record read
  from a source, once per record a destination acknowledged — and therefore
  matches the bytes/latency metrics' existing semantics. `errors` is incremented
  once per read/write/ack failure the connector returns; it records only _that_
  an error occurred (never the message or code), so the metric's cardinality
  stays bounded. To get the error detail, read the pipeline error from the API
  or logs. The DLQ variants (`conduit_dlq_records_total`,
  `conduit_dlq_errors_total`) follow the DLQ bytes/duration metrics' two-label
  `pipeline_name`/`plugin` shape and count records written to, and errors
  returned by, the DLQ connector.

- **Go runtime metrics**: The default metrics exposed by Prometheus' official Go
  package, [client_golang](https://pkg.go.dev/github.com/prometheus/client_golang).
- **gRPC metrics**: The gRPC instrumentation package we use
  is [promgrpc](https://github.com/piotrkowalczuk/promgrpc). The metrics exposed
  are listed [here](https://github.com/piotrkowalczuk/promgrpc#metrics).
- **HTTP API metrics**: We
  use [promhttp](https://pkg.go.dev/github.com/prometheus/client_golang/prometheus/promhttp),
  Prometheus' official package for instrumentation of HTTP servers.

## Adding new metrics

Currently, we have a number of metric types already defined
in [`metrics.go`](https://github.com/ConduitIO/conduit/blob/main/pkg/pipeline/stream/metrics.go).
Those are: counter, gauge, timer and histogram and their "labeled" versions too.
A labeled metric is one where labels must be set before usage. In many cases,
the already present metric types should be sufficient.

Adding a new metric of an existing type is simple. Let's say we want to count
number of messages processed, per pipeline. To do so we will define a labeled
counter and increase the counter in source nodes, each time a message is read.

### Create a new labeled counter

To do so, add the following code
to [`measure.go`](https://github.com/ConduitIO/conduit/blob/main/pkg/foundation/metrics/measure/measure.go).

```go
PipelineMsgMetrics = metrics.NewLabeledCounter(
	"conduit_pipeline_msg_counter",
	"Number of messages per pipeline.",
	[]string{"pipeline_name"},
)
```

The labeled counter created here:

- has the name `conduit_pipeline_msg_counter`,
- has the description `Number of messages per pipeline.`,
- accepts a `pipeline_name` label.

### Instantiate a counter with a label

Think of the labeled counter as of a factory for counters. It lets us create
counters where the label it defines is set to a specific value (a pipeline name
in our case).

In other words, for each pipeline we will have a separate counter (for which the
`pipeline_name` label is set to the pipeline name). To do so, when building a
source node
in [`lifecycle.go`](https://github.com/ConduitIO/conduit/blob/main/pkg/pipeline/lifecycle.go),
we can add the following:

```go
sourceNode := stream.SourceNode{
	// initialize other fields
	PipelineMsgMetrics: measure.PipelineMsgMetrics.WithValues(pl.Config.Name),
}
```

### Increment the counter

When a message is successfully read in a source node, we can increment the
counter:

```go
r, err := n.Source.Read(ctx)
if err == nil {
	n.PipelineMsgMetrics.Inc()
}
```

### Check the metrics

Assuming you have a pipeline running locally, you can execute
`curl -Ss localhost:8080/metrics | grep conduit_pipeline_msg_counter` to check
your newly created metrics. You will see something along the lines of:

```text
# HELP conduit_pipeline_msg_counter Number of messages per pipeline.
# TYPE conduit_pipeline_msg_counter counter
conduit_pipeline_msg_counter{pipeline_name="my-new-pipeline"} 84
```
