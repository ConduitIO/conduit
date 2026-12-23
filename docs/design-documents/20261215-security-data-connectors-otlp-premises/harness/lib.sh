# Helpers for the OTLP premise cases. Source it.
P=.
dc() { docker compose -p otlp-premises -f $P/docker-compose.yml "$@"; }
PROBE=$P/otlpprobe
# cfg EXPORTER(otlp|otlphttp) MAXELAPSED STORAGE(on|off) QUEUESIZE TIMEOUT [ENCODING] [RETRY(true|false)]
cfg() {
  local exp=$1 maxel=$2 storage=$3 qsize=$4 timeout=$5 enc=${6:-proto} retry=${7:-true}
  local endpoint storage_line ext_line exts name=$exp; [ "$exp" = otlp ] && name=otlp_grpc
  if [ "$exp" = otlp ]; then endpoint="host.docker.internal:47317"; else endpoint="http://host.docker.internal:47318"; fi
  if [ "$storage" = on ]; then storage_line="      storage: file_storage"; ext_line="  file_storage:
    directory: /var/lib/otelcol/queue
    fsync: true"; exts="[health_check, file_storage]"; else storage_line=""; ext_line=""; exts="[health_check]"; fi
  {
    echo "extensions:"
    echo "  health_check:"
    echo "    endpoint: 0.0.0.0:13133"
    [ -n "$ext_line" ] && echo "$ext_line"
    echo "receivers:"
    echo "  otlp:"
    echo "    protocols:"
    echo "      grpc:"
    echo "        endpoint: 0.0.0.0:4317"
    echo "exporters:"
    echo "  $name:"
    echo "    endpoint: $endpoint"
    if [ "$exp" = otlp ]; then echo "    tls:"; echo "      insecure: true"; else echo "    encoding: $enc"; fi
    echo "    timeout: $timeout"
    echo "    retry_on_failure:"
    echo "      enabled: $retry"
    echo "      initial_interval: 500ms"
    echo "      max_interval: 2s"
    echo "      max_elapsed_time: $maxel"
    echo "    sending_queue:"
    echo "      enabled: true"
    echo "      queue_size: $qsize"
    [ -n "$storage_line" ] && echo "$storage_line"
    echo "service:"
    echo "  extensions: $exts"
    echo "  pipelines:"
    echo "    logs:"
    echo "      receivers: [otlp]"
    echo "      exporters: [$name]"
  } > $P/collector.yaml
}
up() { dc up -d --force-recreate >/dev/null 2>&1; for i in $(seq 1 60); do curl -sf -m 1 http://127.0.0.1:47418/ >/dev/null && return 0; sleep 1; done; echo "collector not healthy"; dc logs --tail 30; return 1; }
down() { dc down -v >/dev/null 2>&1; }
mode() { echo "$1" > $P/mode.json; }
recv_start() { $PROBE recv -mode $P/mode.json -out $1/recv.jsonl ${2:-} >>$1/recv.stderr 2>&1 & echo $! > $P/recv.pid; sleep 0.5; }
recv_stop() { [ -f $P/recv.pid ] && kill $(cat $P/recv.pid) 2>/dev/null; rm -f $P/recv.pid; sleep 0.3; }
clog() { dc logs --no-log-prefix collector > $1/collector.log 2>&1; }
newcase() { local d=$P/fixtures/$1; rm -rf $d; mkdir -p $d; echo $d; }
