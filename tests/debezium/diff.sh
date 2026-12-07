#!/usr/bin/env bash
# Diff Conduit's Debezium-compatible output against real Debezium's.
#
#   tests/debezium/diff.sh <debezium-version> <converter> [variant]
#
# variant (default main):
#   main              the workload without its two logical decoding messages
#                     (the source cannot write them yet, planned 6b); the
#                     streaming events must match the golden.
#   messages-refused  the full workload, debezium.skipLogicalMessages off: the
#                     pipeline must fail with debezium.logical_message_unsupported
#                     naming the message prefix and its LSN, leave RUNNING (the
#                     engine treats a source error as recoverable, so the
#                     terminal state today is RECOVERING, not stopped or
#                     degraded), and must not write anything after the message.
#   messages-skipped  the full workload with debezium.skipLogicalMessages on:
#                     both messages must be logged as skipped and counted, the
#                     pipeline must keep running, and the rest of the output
#                     must match the golden exactly as in main.
#   truncate-refused  the workload of main, logrepl.allowTruncateSkip off: the
#                     source must fail at the TRUNCATE of golden.nopk with
#                     postgres.source.truncate_refused naming the table and its
#                     LSN (connector v0.25.2 and later), leave RUNNING, and must
#                     not write anything after the TRUNCATE.
#
# <debezium-version> and <converter> name a committed golden capture
# (testdata/golden/<version>/<converter>, taken from real Debezium by
# capture.sh). The script runs the same workload through a Conduit pipeline,
# builtin Postgres source in Debezium mode -> debezium.encode -> Kafka
# destination, reads every message the pipeline wrote, and compares it with the
# golden using goldendiff -stream-only.
#
# Every run uses its own compose project and ephemeral host ports and tears the
# stack down on exit. It starts Postgres, Kafka and, for avro, Schema Registry;
# Debezium itself is not started: the goldens are its output.
#
# What is compared is what the pipeline produces today: the streaming events of
# the tables. The committed snapshot reads, the transaction topic and the
# logical messages are dropped from the committed side and reported by
# goldendiff on stderr. Everything else, topic, key, value bytes, headers,
# partition and order per partition, must match, wall-clock fields aside.
#
# CONDUIT_BIN selects the Conduit binary (default: built from this checkout).
# The binary must carry a Postgres connector with debezium.enabled and a Kafka
# connector that declares conduit.capability.messages.version.
set -euo pipefail

version=${1:?usage: diff.sh <2.7.4|3.7.0> <json|json-numeric|json-txmeta|json-noschema|avro>}
converter=${2:?usage: diff.sh <2.7.4|3.7.0> <json|json-numeric|json-txmeta|json-noschema|avro>}
variant=${3:-main}
case $variant in
  main|messages-refused|messages-skipped|truncate-refused) ;;
  *) echo "unknown variant $variant; known: main messages-refused messages-skipped truncate-refused" >&2; exit 2 ;;
esac

case $version in
  2.7.4) compat=2.6; extended=false ;;
  3.7.0) compat=3.5; extended=true ;;
  *) echo "unknown Debezium version $version; known: 2.7.4 3.7.0" >&2; exit 2 ;;
esac

here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
golden="$here/testdata/golden/$version/$converter"
[[ -f $golden/events.jsonl ]] || { echo "no golden capture at $golden" >&2; exit 2; }

work=$(mktemp -d)
project="dbzdiff-${version//./}-${converter}-${variant//-/}-$$"
conduit_pid=""

free_port() {
  python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()'
}

export COMPOSE_PROJECT_NAME=$project
# compose.yaml names the Debezium image for the connect service, which this
# script never starts; the variable only has to be set.
export DEBEZIUM_IMAGE=unused
export KAFKA_HOST_PORT
KAFKA_HOST_PORT=$(free_port)

compose() { docker compose -p "$project" -f "$here/compose.yaml" "$@"; }

cleanup() {
  status=$?
  if [[ -n $conduit_pid ]] && kill -0 "$conduit_pid" 2>/dev/null; then
    kill "$conduit_pid" 2>/dev/null || true
    wait "$conduit_pid" 2>/dev/null || true
  fi
  if (( status != 0 )) && [[ -f $work/conduit.log ]]; then
    echo "--- conduit log (tail) ---" >&2
    tail -n 60 "$work/conduit.log" >&2 || true
  fi
  compose down -v --remove-orphans >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

services=(postgres kafka)
[[ $converter == avro ]] && services+=(schema-registry)
compose up -d --wait "${services[@]}"

port_of() { compose port "$1" "$2" | sed 's/.*://'; }
pg_port=$(port_of postgres 5432)
psql_run() { compose exec -T postgres psql -v ON_ERROR_STOP=1 -q -U postgres -d golden "$@"; }
psql_run < "$here/sql/01-schema.sql"

if [[ -n ${CONDUIT_BIN:-} ]]; then
  bin=$CONDUIT_BIN
else
  bin=$work/conduit
  go -C "$root" build -o "$bin" ./cmd/conduit
fi

# The tables of the workload, in the order Debezium sees them.
tables=$(grep -o 'CREATE TABLE golden\.[a-z_]*' "$here/sql/01-schema.sql" | sed 's/CREATE TABLE golden\.//' | paste -sd, -)

# The encoder settings that mirror the converter of the golden capture.
enc=""
registry_args=()
registry_flag=()
case $converter in
  json)          enc='key.converter: json
              value.converter: json' ;;
  json-numeric)  enc='key.converter: json
              value.converter: json
              json.decimal.format: NUMERIC' ;;
  json-txmeta)   enc='key.converter: json
              value.converter: json' ;;
  json-noschema) enc='key.converter: json
              value.converter: json
              key.json.schemas.enable: "false"
              value.json.schemas.enable: "false"' ;;
  avro)
    sr_port=$(port_of schema-registry 8081)
    registry_args=(--schema-registry.type confluent --schema-registry.confluent.connection-string "http://127.0.0.1:$sr_port")
    registry_flag=(-registry "http://127.0.0.1:$sr_port") ;;
  *) echo "unknown converter $converter" >&2; exit 2 ;;
esac
txmeta=false
[[ $converter == json-txmeta ]] && txmeta=true
# Only messages-skipped opts in to losing logical decoding messages.
skip_messages=false
[[ $variant == messages-skipped ]] && skip_messages=true
# Debezium skips a TRUNCATE by default (skipped.operations=t), so every variant
# but truncate-refused sets the source's explicit opt-in to do the same.
allow_truncate_skip=true
[[ $variant == truncate-refused ]] && allow_truncate_skip=false

mkdir -p "$work/pipelines"
cat > "$work/pipelines/dbz.yaml" <<EOF
version: 2.2
pipelines:
  - id: dbz-diff
    status: running
    connectors:
      - id: pg
        type: source
        plugin: builtin:postgres
        settings:
          url: postgres://postgres:golden@127.0.0.1:$pg_port/golden?sslmode=disable&search_path=golden,public
          tables: $tables
          cdcMode: logrepl
          snapshotMode: never
          logrepl.slotName: dbz_golden
          logrepl.publicationName: dbz_golden
          sdk.schema.extract.key.enabled: "false"
          sdk.schema.extract.payload.enabled: "false"
          debezium.enabled: "true"
          debezium.compat: "$compat"
          debezium.topic.prefix: dbz
          debezium.provide.transaction.metadata: "$txmeta"
          debezium.skipLogicalMessages: "$skip_messages"
          # The workload truncates golden.nopk, which Debezium skips by default
          # (skipped.operations=t). From connector v0.25.2 the source stops at a
          # TRUNCATE unless this is set (postgres.source.truncate_refused).
          logrepl.allowTruncateSkip: "$allow_truncate_skip"
      - id: kafka
        type: destination
        plugin: builtin:kafka
        settings:
          servers: 127.0.0.1:$KAFKA_HOST_PORT
          topic: unused
          acks: all
        processors:
          - id: enc
            plugin: debezium.encode
            settings:
              debezium.compat: "$compat"
              debezium.extended.headers.enabled: "$extended"
              $enc
EOF

http_port=$(free_port)
grpc_port=$(free_port)
"$bin" run \
  --db.type badger --db.badger.path "$work/db" \
  --pipelines.path "$work/pipelines" \
  --api.http.address "127.0.0.1:$http_port" --api.grpc.address "127.0.0.1:$grpc_port" \
  "${registry_args[@]}" > "$work/conduit.log" 2>&1 &
conduit_pid=$!

# The slot is active once the source streams.
deadline=$((SECONDS + 120))
until psql_run -tAc "SELECT active FROM pg_replication_slots WHERE slot_name = 'dbz_golden'" | grep -qx t; do
  if ! kill -0 "$conduit_pid" 2>/dev/null; then echo "conduit exited before streaming" >&2; exit 1; fi
  if (( SECONDS > deadline )); then echo "replication slot never became active" >&2; exit 1; fi
  sleep 1
done
sleep 3

# The committed goldens were captured with the messages in the workload, so the
# shared file keeps them. The main variant does not send them: the source
# refuses them until they are built (6b), and -stream-only drops their topic from
# the committed side anyway.
if [[ $variant == main || $variant == truncate-refused ]]; then
  grep -v 'pg_logical_emit_message' "$here/sql/02-stream.sql" | psql_run
else
  psql_run < "$here/sql/02-stream.sql"
fi

if [[ $variant == messages-refused ]]; then
  # The source must fail at the first message with the coded error naming the
  # prefix and the LSN. The pipeline does not stop: the engine retries a source
  # error, so it sits in RECOVERING (not degraded; that needs the code on the
  # engine's fatal list). Nothing after the message may be written (the sentinel
  # is the last statement of the workload, after both messages).
  deadline=$((SECONDS + 60))
  until grep -Eq 'debezium\.logical_message_unsupported.*prefix [^a-z]*golden[^a-z]* at LSN [0-9A-F]+/[0-9A-F]+' "$work/conduit.log"; do
    if (( SECONDS > deadline )); then echo "no debezium.logical_message_unsupported error naming the prefix and LSN in the log" >&2; exit 1; fi
    sleep 1
  done
  status=STATUS_RUNNING
  until [[ $status != STATUS_RUNNING ]]; do
    if (( SECONDS > deadline )); then echo "pipeline kept running after a logical message" >&2; exit 1; fi
    status=$(curl -sf "http://127.0.0.1:$http_port/v1/pipelines/dbz-diff" | python3 -c 'import json,sys; print(json.load(sys.stdin)["state"]["status"])')
    sleep 1
  done
  if compose exec -T kafka kafka-topics --bootstrap-server kafka:29092 --list | grep -qx dbz.golden.sentinel; then
    echo "the pipeline wrote records after the logical message" >&2
    exit 1
  fi
  echo "ok: pipeline status $status, debezium.logical_message_unsupported named the prefix and LSN, nothing written after the message"
  exit 0
fi

if [[ $variant == truncate-refused ]]; then
  # The source must fail at the TRUNCATE with the coded error naming the table
  # and the LSN; the engine retries a source error, so the pipeline leaves
  # RUNNING and sits in RECOVERING. Nothing after the TRUNCATE may be written:
  # the sentinel insert is the statement right after it.
  deadline=$((SECONDS + 60))
  until sed $'s/\x1b\\[[0-9;]*m//g' "$work/conduit.log" | grep 'postgres\.source\.truncate_refused' \
    | grep -Eq 'TRUNCATE of [^ ]*golden[^ ]*nopk[^ ]* at LSN [0-9A-F]+/[0-9A-F]+'; do
    if (( SECONDS > deadline )); then echo "no postgres.source.truncate_refused error naming golden.nopk and the LSN in the log" >&2; exit 1; fi
    sleep 1
  done
  status=STATUS_RUNNING
  until [[ $status != STATUS_RUNNING ]]; do
    if (( SECONDS > deadline )); then echo "pipeline kept running after a TRUNCATE" >&2; exit 1; fi
    status=$(curl -sf "http://127.0.0.1:$http_port/v1/pipelines/dbz-diff" | python3 -c 'import json,sys; print(json.load(sys.stdin)["state"]["status"])')
    sleep 1
  done
  if compose exec -T kafka kafka-topics --bootstrap-server kafka:29092 --list | grep -qx dbz.golden.sentinel; then
    echo "the pipeline wrote records after the TRUNCATE" >&2
    exit 1
  fi
  echo "ok: pipeline status $status, postgres.source.truncate_refused named golden.nopk and the LSN, nothing written after the TRUNCATE"
  exit 0
fi

fresh="$work/fresh/$version/$converter"
mkdir -p "$fresh"
go -C "$root" run ./tests/debezium/cmd/capture \
  -brokers "127.0.0.1:$KAFKA_HOST_PORT" "${registry_flag[@]}" -out "$fresh"

# The pipeline must still be running: a degraded pipeline wrote a prefix.
status=$(curl -sf "http://127.0.0.1:$http_port/v1/pipelines/dbz-diff" | python3 -c 'import json,sys; print(json.load(sys.stdin)["state"]["status"])')
if [[ $status != STATUS_RUNNING ]]; then
  echo "pipeline status is $status after the workload" >&2
  exit 1
fi

if [[ $variant == messages-skipped ]]; then
  # Both messages (one transactional, one not) skipped, logged and counted.
  # The log is console formatted with colour codes; strip them before matching.
  sed $'s/\x1b\\[[0-9;]*m//g' "$work/conduit.log" | grep 'skipping a logical decoding message' > "$work/skipped.log" || true
  if [[ $(wc -l < "$work/skipped.log") -ne 2 ]] || ! grep -q 'prefix=golden' "$work/skipped.log" \
    || ! grep -q 'skipped_total=1' "$work/skipped.log" || ! grep -q 'skipped_total=2' "$work/skipped.log"; then
    echo "expected exactly two skipped-message log lines (prefix=golden, skipped_total=1 and 2); got:" >&2
    cat "$work/skipped.log" >&2
    exit 1
  fi
  echo "ok: 2 logical messages skipped and counted"
fi

mkdir -p "$work/committed/$version"
cp -R "$golden" "$work/committed/$version/"
go -C "$root" run ./tests/debezium/cmd/goldendiff -stream-only "$work/committed" "$work/fresh"
