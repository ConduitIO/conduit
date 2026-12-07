# Source ack backlog

A source connector's `Ack` is bounded (#3446). Conduit holds every position that a source has acked until the
connector's plugin has received that ack. The plugin receives acks one position at a time. If the pipeline delivers
records faster than the plugin takes acks, the held positions would otherwise grow until the process ran out of
memory. Instead, once 40,000 positions or 128 MiB of position bytes are held, `Ack` waits for the plugin to catch up.
The byte bound never admits less than two of the largest single `Ack`s, and a single `Ack` larger than the bound is
admitted alone. The pipeline then runs at the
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

Check `conduit_source_position_bytes_max` for that source. The byte bound binds from about 3,355 B per position, which
is about 46 Postgres tables on v0.24.0 or later: a 50-table source (about 3.6 KB per position) is held at about 37,000
positions, and a 200-table source (about 14 KB) at about 9,400 positions, in both cases at 128 MiB. Positions still grow
with the table count. On v0.23.x and earlier they were about twice that, so the bound binds earlier. The first run
after upgrading to v0.24.0 can be larger, because positions written by earlier releases keep their longer entries until
each table has been seen again.

### Alerts

Example Prometheus rules. The thresholds are starting points; tune them to the memory you budget per pipeline.

```yaml
groups:
  - name: conduit-source-ack-backlog
    rules:
      # The held position bytes are above 90% of the byte bound, so the byte
      # bound, not the position count, is limiting this source. Dividing by the
      # cap gauge keeps the rule right if the default changes.
      - alert: ConduitSourceAckBacklogMemoryHigh
        expr: conduit_source_ack_backlog_bytes / conduit_source_ack_backlog_bytes_cap > 0.9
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
      # An engine bug: the backlog counters drifted and were reset.
      - alert: ConduitSourceAckAccountingError
        expr: increase(conduit_source_ack_accounting_errors_total[1h]) > 0
        labels:
          severity: warning
```

Pair the second rule with the pipeline's own throughput: a full backlog with no records moving is the next section.

### Remediation

- Do not raise anything to work around it. The bound is what keeps the process alive.
- Fewer tables per Postgres pipeline means smaller positions and cheaper acks. Postgres connector v0.24.0 or later
  halves the position size.
- If the backlog stays full while throughput falls to zero, the plugin has stopped taking acks. See the next
  section.

## The pipeline is throttled by the byte cap

### Symptom

`conduit_source_ack_wait_seconds` has a non-zero rate with `reason="bytes"`, `conduit_source_ack_backlog_bytes` sits at
`conduit_source_ack_backlog_bytes_cap`, and `conduit_source_ack_backlog` is below 40,000. The info log says
`reason=bytes` with `held_bytes` and `cap_bytes`.

### Diagnosis

Positions are large because the source has many tables. Check `conduit_source_position_bytes_max`. An `Ack` that waits on
bytes asks the persister to flush instead of waiting for its one second timer, so the wait is the plugin's ack rate,
not the timer. With older Postgres connectors (position version 5) the positions are about twice the size and the bound
admits about half as many.

### Remediation

Fewer tables per pipeline, or a newer connector. Do not raise anything: the bound is what keeps the process alive.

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
