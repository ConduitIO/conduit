#!/usr/bin/env bash
# Oversized requests (review B1 on #3806): O14 (refuse retryably, then raise the
# limit and recover), O15 (hard-cap detection), O16 (the Collector receiver's own
# default limit), O17 (is a 256 MiB hard cap practical).
set -u
. ./lib.sh

# collector EXPORTER STORAGE(on|off) MAXELAPSED TIMEOUT RECVMIB(0=default)
collector() {
  local exp=$1 storage=$2 maxel=$3 timeout=$4 mib=$5 name=$1 endpoint
  [ "$exp" = otlp ] && name=otlp_grpc
  if [ "$exp" = otlp ]; then endpoint="host.docker.internal:47317"; else endpoint="http://host.docker.internal:47318"; fi
  {
    echo "extensions:"
    echo "  health_check:"
    echo "    endpoint: 0.0.0.0:13133"
    [ "$storage" = on ] && printf '  file_storage:\n    directory: /var/lib/otelcol/queue\n    fsync: true\n'
    echo "receivers:"
    echo "  otlp:"
    echo "    protocols:"
    echo "      grpc:"
    echo "        endpoint: 0.0.0.0:4317"
    [ "$mib" != 0 ] && echo "        max_recv_msg_size_mib: $mib"
    echo "exporters:"
    echo "  $name:"
    echo "    endpoint: $endpoint"
    [ "$exp" = otlp ] && printf '    tls:\n      insecure: true\n'
    echo "    timeout: $timeout"
    echo "    retry_on_failure:"
    echo "      enabled: true"
    echo "      initial_interval: 500ms"
    echo "      max_interval: 2s"
    echo "      max_elapsed_time: $maxel"
    echo "    sending_queue:"
    echo "      enabled: true"
    [ "$storage" = on ] && echo "      storage: file_storage"
    echo "service:"
    if [ "$storage" = on ]; then echo "  extensions: [health_check, file_storage]"; else echo "  extensions: [health_check]"; fi
    echo "  pipelines:"
    echo "    logs:"
    echo "      receivers: [otlp]"
    echo "      exporters: [$name]"
  } > $P/collector.yaml
}

# raise NAME EXPORTER LIMIT: refused as too large for 8 s, then the limit is lifted.
raise() {
  local name=$1 exp=$2 limit=$3 d; d=$(newcase $name)
  mode "{\"fail\":0,\"maxRequestBytes\":$limit}"; cp $P/mode.json $d/mode-before.json
  collector $exp on 60s 5s 0; cp $P/collector.yaml $d/
  recv_start $d; up || return 1
  $PROBE gen -run $name -n 10 -batch 10 -pad 200 > $d/gen.out 2>&1
  sleep 8
  mode '{"fail":0}'; cp $P/mode.json $d/mode-after.json
  echo "maxRequestBytes lifted at $(date -u +%T)" >> $d/notes
  sleep 6; recv_stop; clog $d; down
  echo "== $name: $(grep -c request_too_large $d/recv.jsonl) refused as too large, $(grep -c -E '"answer":"(OK|200)' $d/recv.jsonl) accepted"
}
o14a() { raise O14a-http-oversized-503-then-raised otlphttp 100; }
o14b() { raise O14b-grpc-oversized-unavailable-then-raised otlp 500; }

o15() { # library max receive (hard cap) below the request: detected by the stats handler
  local d; d=$(newcase O15-grpc-over-hard-cap-detected)
  mode '{"fail":0}'; cp $P/mode.json $d/; collector otlp off 30s 5s 0; cp $P/collector.yaml $d/
  recv_start $d "-maxrecv 4000"; up || return 1
  $PROBE gen -run O15 -n 10 -batch 10 -pad 1000 > $d/gen.out 2>&1
  sleep 5; recv_stop; clog $d; down
  echo "== O15: $(cut -c1-200 $d/recv.jsonl)"
}

o16() { # the Collector's own OTLP receiver limit at its default
  local d; d=$(newcase O16-collector-receiver-default-limit)
  mode '{"fail":0}'; cp $P/mode.json $d/; collector otlp off 30s 5s 0; cp $P/collector.yaml $d/
  recv_start $d; up || return 1
  $PROBE gen -run O16a -n 3500 -batch 3500 -pad 1000 > $d/gen.out 2>&1
  $PROBE gen -run O16b -n 5000 -batch 5000 -pad 1000 >> $d/gen.out 2>&1
  sleep 4; recv_stop; clog $d; down
  echo "== O16: $(grep -v '^$' $d/gen.out | tr '\n' ' ' | cut -c1-400)"
}

# big NAME RECORDS: one request of RECORDS x ~1 KB through a Collector that accepts 1 GiB,
# to a receiver with a 256 MiB hard cap; sample the receiver's RSS.
big() {
  local name=$1 n=$2 d; d=$(newcase $name)
  mode '{"fail":0}'; cp $P/mode.json $d/; collector otlp off 0s 300s 1024; cp $P/collector.yaml $d/
  recv_start $d "-maxrecv 268435456"; up || return 1
  local pid; pid=$(cat $P/recv.pid)
  ( peak=0; while kill -0 $pid 2>/dev/null; do r=$(ps -o rss= -p $pid 2>/dev/null | tr -d ' '); [ -n "$r" ] && [ "$r" -gt "$peak" ] && peak=$r && echo $peak > $d/peak_rss_kb; sleep 0.2; done ) &
  local t0; t0=$(date +%s)
  $PROBE gen -run $name -n $n -batch $n -pad 1000 -timeout 300s > $d/gen.out 2>&1
  echo "gen returned after $(( $(date +%s) - t0 )) s" >> $d/notes
  for i in $(seq 1 60); do [ -s $d/recv.jsonl ] && break; sleep 2; done
  sleep 3; echo "receiver peak RSS $(cat $d/peak_rss_kb 2>/dev/null) KB" >> $d/notes
  docker stats --no-stream --format '{{.MemUsage}}' otlp-premises-collector-1 >> $d/notes 2>&1
  recv_stop; clog $d; down
  echo "== $name: $(cat $d/notes | tr '\n' ' '); $(cut -c1-160 $d/recv.jsonl)"
}
o17a() { big O17a-200MiB-under-256MiB-cap 200000; }
o17b() { big O17b-300MiB-over-256MiB-cap 300000; }

for c in ${@:-o14a o14b o15 o16 o17a o17b}; do $c; done
