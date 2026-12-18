#!/usr/bin/env bash
# O7c: the exporter's default retry settings (no retry_on_failure, no timeout in the config):
# how long until the Collector drops a request the receiver always answers UNAVAILABLE.
set -u
. ./lib.sh
d=$(newcase O7c-default-retry-settings)
mode '{"fail":-1,"grpcCode":"Unavailable"}'; cp $P/mode.json $d/
cat > $P/collector.yaml <<'YAML'
extensions:
  health_check:
    endpoint: 0.0.0.0:13133
receivers:
  otlp:
    protocols:
      grpc:
        endpoint: 0.0.0.0:4317
exporters:
  otlp_grpc:
    endpoint: host.docker.internal:47317
    tls:
      insecure: true
service:
  extensions: [health_check]
  pipelines:
    logs:
      receivers: [otlp]
      exporters: [otlp_grpc]
YAML
cp $P/collector.yaml $d/
recv_start $d; up || exit 1
$PROBE gen -run O7c -n 10 -batch 10 > $d/gen.out 2>&1
for i in $(seq 1 80); do grep -q 'Dropping data' <(dc logs --no-log-prefix collector 2>&1) && break; sleep 5; done
recv_stop; clog $d; down
echo "== O7c: first $(head -1 $d/recv.jsonl | cut -c7-18) last $(tail -1 $d/recv.jsonl | cut -c7-18) attempts $(wc -l < $d/recv.jsonl | tr -d ' ')"
grep 'Dropping data' $d/collector.log | cut -c1-40
