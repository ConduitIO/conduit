# Source ack backlog

A source connector's `Ack` is bounded (#3446). Conduit holds every position that a source has acked until the
connector's plugin has received that ack. The plugin receives acks one position at a time. If the pipeline delivers
records faster than the plugin takes acks, the held positions would otherwise grow until the process ran out of
memory. Instead, once 40,000 positions are held, `Ack` waits for the plugin to catch up. The pipeline then runs at the
plugin's ack rate, and memory stays bounded.

This is not a fault. It means the plugin's ack rate is the pipeline's bottleneck.

## The pipeline runs slower than the destination can write

### Symptom

Throughput plateaus below what the destination sustains on its own. `conduit_source_ack_backlog` sits at or near
40,000, and `conduit_source_ack_wait_seconds` has a non-zero rate. The logs show, at most once a minute per source:

```text
source ack backlog full: pipeline running at the connector's ack rate
```

### Diagnosis

The source plugin's `Ack` costs more per position than the rest of the pipeline. For the Postgres source, every position
carries an entry for every table it has seen. Connector releases before `conduit-connector-postgres#483` decode that
history on every ack, so the more tables a pipeline has, the slower each ack is. From the first release that includes
that change, an ack scans the position without decoding the history, except while a schema-drift halt is pending. The scan
still reads every byte, so the cost grows with the position's size. From connector v0.24.0 (position version 6,
`conduit-connector-postgres#482`) the entry is one 16-character hash per table, about half the size it was.

Check `conduit_source_position_bytes_max` for that source. Memory held by a full backlog is about that number times
40,000. For a Postgres source on v0.24.0 or later that is about 3.6 KB per position and 138 MiB at 50 tables, and about
14 KB and 544 MiB at 200 tables; it still grows with the table count. On v0.23.x and earlier it was about twice that
(about 290 MiB at 50 tables). The first run after upgrading to v0.24.0 can be larger, because positions written by
earlier releases keep their longer entries until each table has been seen again.

### Alerts

Example Prometheus rules. The thresholds are starting points; tune them to the memory you budget per pipeline.

```yaml
groups:
  - name: conduit-source-ack-backlog
    rules:
      # A full backlog would hold more than 256 MiB for this source. The bound
      # is 40,000 positions, not bytes, so large positions mean large memory.
      - alert: ConduitSourceAckBacklogMemoryHigh
        expr: conduit_source_position_bytes_max * 40000 > 256 * 1024 * 1024
        for: 10m
        labels:
          severity: warning
      # Acks have kept waiting for the backlog to drain for 15 minutes: the
      # pipeline runs at the plugin's ack rate. Not a fault. The wait timer
      # records only an Ack that waited, so its rate alone is the signal; the
      # backlog gauge dips below 40,000 between releases and would reset `for`.
      - alert: ConduitSourceAckRateBound
        expr: rate(conduit_source_ack_wait_seconds_count[5m]) > 0
        for: 15m
        labels:
          severity: info
```

Pair the second rule with the pipeline's own throughput: a full backlog with no records moving is the next section.

### Remediation

- Do not raise anything to work around it. The bound is what keeps the process alive.
- Fewer tables per Postgres pipeline means smaller positions and cheaper acks. Postgres connector v0.24.0 or later
  halves the position size.
- If the backlog stays full while throughput falls to zero, the plugin has stopped taking acks. See the next
  section.

## The backlog is full and nothing moves

### Symptom

`conduit_source_ack_backlog` is at the limit, records-out is zero, and `conduit_source_ack_wait_seconds` keeps
growing.

### Diagnosis

The plugin's `Ack` is hung, for example on a broken connection to the upstream system. The pipeline stalls with
bounded memory instead of growing.

### Remediation

Stop or restart the pipeline. A stop releases the waiting acks first, so the stop takes no longer than it would
without the bound. Records after the last durable position are delivered again on restart (at-least-once).

## A per-message-ack source saw duplicates after a stop

### Symptom

After a forced or timed-out stop, a source that acks individual messages (for example RabbitMQ or SQS) receives some
messages again.

### Diagnosis

An `Ack` that was waiting when the stop's context ended returns `CONNECTOR_SOURCE_ACK_WAIT_CANCELED`, and its
positions are never sent to the plugin. Cumulative sources such as Postgres and Kafka are unaffected, because a later
ack covers them. A per-message-ack source's broker redelivers those messages after its visibility timeout or a
reconnect. Any `Ack` error has the same outcome.

### Remediation

None needed: this is at-least-once delivery. Make the destination idempotent if duplicates matter.
