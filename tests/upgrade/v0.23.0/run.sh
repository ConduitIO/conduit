#!/usr/bin/env bash
# v0.23.0 upgrade and rollback test: v0.22.3 -> new -> v0.22.3 -> new, on one data
# directory, with Postgres 17, Kafka 4.0.0 and SeaweedFS (compose.yml). See README.md.
#
#   CONDUIT_OLD=/path/to/conduit-v0.22.3 CONDUIT_NEW=/path/to/conduit-rc ./run.sh
#
# CONDUIT_ROLLBACK (default: CONDUIT_OLD) is the binary phase 3 rolls back to.
# ROLLBACK_EXPECT says what its drift halt of p3 must do: "degraded" (default:
# v0.22.4 and later) or "recovers" (v0.22.3 and earlier). Either way the check
# fails closed: any other behaviour is a FAIL.
#
# Writes $WORK/results.txt and the server logs; exits 1 if any check failed.
set -euo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
OLD=${CONDUIT_OLD:?set CONDUIT_OLD to the v0.22.3 binary}
NEW=${CONDUIT_NEW:?set CONDUIT_NEW to the binary under test}
ROLLBACK=${CONDUIT_ROLLBACK:-$OLD}
ROLLBACK_EXPECT=${ROLLBACK_EXPECT:-degraded}
WORK=${WORK:-$(mktemp -d)}
PROJECT=upg023
DC=(docker compose -p "$PROJECT" -f "$HERE/compose.yml")
HTTP=127.0.0.1:56821
GRPC=127.0.0.1:56822
RESULTS=$WORK/results.txt
FAILED=0
PID=

log() { echo "$*" | tee -a "$RESULTS"; }
check() { # check <description> <shell condition>
  if eval "$2"; then log "PASS  $1"; else log "FAIL  $1"; FAILED=1; fi
}
pq() { docker exec "$PROJECT-pg-1" psql -U postgres -d src -qAtc "$1"; }
produce() { # produce <first> <last>: messages m-<n> to topic ksrc
  seq "$1" "$2" | sed 's/^/m-/' | docker exec -i "$PROJECT-kafka-1" /opt/kafka/bin/kafka-console-producer.sh \
    --bootstrap-server localhost:9092 --topic ksrc >/dev/null
}
rows() { pq "INSERT INTO orders SELECT g, 'r'||g FROM generate_series($1, $2) g"; }
counts() { python3 "$HERE/count.py" "$PROJECT"; }
field() { python3 -c "import json,sys; print(json.loads(sys.argv[1])[sys.argv[2]])" "$1" "$2"; }
status() { curl -s "http://$HTTP/v1/pipelines/$1" | python3 -c 'import json,sys; d=json.load(sys.stdin)["state"]; print(d["status"])'; }
state_error() { curl -s "http://$HTTP/v1/pipelines/$1" | python3 -c 'import json,sys; print(json.load(sys.stdin)["state"].get("error",""))'; }
cli() { "$BIN" pipelines "$@" --api.grpc.address "$GRPC" >/dev/null; }

start() { # start <binary> <label>
  BIN=$1
  (cd "$WORK/data" && exec "$BIN" run --api.http.address "$HTTP" --api.grpc.address "$GRPC" \
    --pipelines.path ./pipelines >>"$WORK/$2.log" 2>&1) &
  PID=$!
  for _ in $(seq 1 120); do curl -sf "http://$HTTP/v1/pipelines" >/dev/null && break; sleep 0.5; done
  log "== $2: $("$BIN" version 2>/dev/null | head -1)"
  curl -s "http://$HTTP/v1/connectors/plugins" | python3 -c '
import json,sys
names=sorted(p["name"] for p in json.load(sys.stdin) if p["name"].split("@")[0] in
  ("builtin:postgres","builtin:kafka","builtin:s3","builtin:file","builtin:generator","builtin:log"))
print("   plugins: " + " ".join(names))' | tee -a "$RESULTS"
}
stop_server() { kill -TERM "$PID"; wait "$PID" || true; PID=; }
wait_for() { # wait_for <p3 unique ids> <p4 unique payloads>
  local c
  for _ in $(seq 1 60); do
    c=$(counts)
    [ "$(field "$c" p3_unique_ids)" -ge "$1" ] && [ "$(field "$c" p4_unique_payloads)" -ge "$2" ] && break
    sleep 3
  done
  log "   counts: $c"
  LAST=$c
}
watch_status() { # watch_status <pipeline> <seconds>: every status transition seen, in order
  local seen="" last="" s
  for _ in $(seq 1 $(( $2 * 2 ))); do
    s=$(status "$1"); [ "$s" != "$last" ] && seen="$seen $s" && last=$s; sleep 0.5
  done
  echo "${seen# }"
}
cleanup() { [ -n "$PID" ] && kill -TERM "$PID" 2>/dev/null; "${DC[@]}" down -v >/dev/null 2>&1 || true; }
trap cleanup EXIT

mkdir -p "$WORK/data/pipelines" "$WORK/data/files"
cp "$HERE"/pipelines/provisioned/*.yaml "$WORK/data/pipelines/"
: >"$RESULTS"
"${DC[@]}" up -d --wait pg >/dev/null
"${DC[@]}" up -d kafka s3 >/dev/null
for _ in $(seq 1 60); do docker exec "$PROJECT-kafka-1" /opt/kafka/bin/kafka-topics.sh --bootstrap-server localhost:9092 --list >/dev/null 2>&1 && break; sleep 2; done
for t in ksrc pgcdc; do docker exec "$PROJECT-kafka-1" /opt/kafka/bin/kafka-topics.sh --bootstrap-server localhost:9092 --create --if-not-exists --topic $t >/dev/null; done
for _ in $(seq 1 60); do curl -s --aws-sigv4 aws:amz:us-east-1:s3 --user upgkey:upgsecret1234 -X PUT http://127.0.0.1:56813/upgbucket >/dev/null 2>&1 && break; sleep 2; done
pq "CREATE TABLE orders (id int PRIMARY KEY, v text)"
rows 1 100

# Phase 1: v0.22.3 stores and runs every pipeline.
start "$OLD" phase1-v0.22.3
# apply stores a pipeline stopped; start each one.
for f in "$HERE"/pipelines/apply/*.yaml; do cli apply "$f" --yes; done
for p in p2-gen-file p3-pg-kafka p4-kafka-s3 p5-date; do cli start "$p"; done
rows 101 300; produce 1 500
wait_for 300 500
check "phase 1: p3 300 rows, no duplicates" "[ $(field "$LAST" p3_unique_ids) = 300 ] && [ '$(field "$LAST" p3_duplicate_ids)' = '[]' ]"
check "phase 1: p4 500 messages, no duplicates" "[ $(field "$LAST" p4_unique_payloads) = 500 ] && [ $(field "$LAST" p4_duplicates) = 0 ]"
for p in p2-gen-file p3-pg-kafka p4-kafka-s3 p5-date; do cli stop "$p" || true; done  # p5 may have finished
stop_server
rows 301 400; produce 501 800

# Phase 2: upgrade. User-stopped pipelines stay stopped and are started.
start "$NEW" phase2-new
for p in p2-gen-file p3-pg-kafka p4-kafka-s3 p5-date; do cli start "$p" || true; done
rows 401 500; produce 801 1000
wait_for 500 1000
check "phase 2: p3 500 rows, no duplicates" "[ $(field "$LAST" p3_unique_ids) = 500 ] && [ '$(field "$LAST" p3_duplicate_ids)' = '[]' ]"
check "phase 2: p4 1000 messages, no duplicates" "[ $(field "$LAST" p4_unique_payloads) = 1000 ] && [ $(field "$LAST" p4_duplicates) = 0 ]"
sleep 5
E=$(state_error p5-date)
log "   p5-date: $(status p5-date): ${E:0:120}"
check "phase 2: p5-date degraded with field.set.time_missing at the start of its status error" "[[ '$(status p5-date)' == STATUS_DEGRADED && '${E:0:24}' == 'field.set.time_missing: ' ]]"
stop_server  # SIGTERM with p2-p4 running
rows 501 600; produce 1001 1100

# Phase 3: rollback. v0.21.1 (bundled by v0.22.x) halts p3 at its first change
# with postgres.schema_drift.halt. From v0.22.4 on the pipeline must stay
# degraded with nothing delivered until an operator starts it; v0.22.3 and
# earlier restart it by themselves (ROLLBACK_EXPECT=recovers).
start "$ROLLBACK" phase3-rollback
S3=$(watch_status p3-pg-kafka 30)
log "   p3 status transitions after rollback: $S3"
E3=$(state_error p3-pg-kafka)
C3=$(counts)
log "   p3 rows on the topic before any operator action: $(field "$C3" p3_unique_ids)"
if [ "$ROLLBACK_EXPECT" = degraded ]; then
  check "phase 3: p3 went running -> degraded and nothing else" "[ '$S3' = 'STATUS_RUNNING STATUS_DEGRADED' ] || [ '$S3' = 'STATUS_DEGRADED' ]"
  HALT=0; [[ "$E3" == *'postgres.schema_drift.halt: '* ]] && HALT=1
  check "phase 3: p3 status error carries postgres.schema_drift.halt" "[ $HALT = 1 ]"
  check "phase 3: no row delivered before the operator start" "[ $(field "$C3" p3_unique_ids) = 500 ]"
  # A pipeline that is not degraded refuses the start; the checks above already failed then.
  cli start p3-pg-kafka || log "   start refused: p3 was not stopped"
  log "   operator started p3"
else
  check "phase 3: p3 recovered by itself (v0.22.3 behaviour)" "[[ '$S3' == *STATUS_RECOVERING* && '$(status p3-pg-kafka)' == STATUS_RUNNING ]]"
fi
wait_for 600 1100
check "phase 3: p3 600 rows, no duplicates" "[ $(field "$LAST" p3_unique_ids) = 600 ] && [ '$(field "$LAST" p3_duplicate_ids)' = '[]' ]"
check "phase 3: p4 1100 messages, no duplicates" "[ $(field "$LAST" p4_unique_payloads) = 1100 ] && [ $(field "$LAST" p4_duplicates) = 0 ]"
log "   p3 drift markers on the topic: $(field "$LAST" p3_markers)"
log "   first marker: $(field "$LAST" p3_first_marker)"
grep -c 'postgres.schema_drift.halt' "$WORK/phase3-rollback.log" | sed 's/^/   schema_drift.halt log lines: /' | tee -a "$RESULTS"
stop_server
rows 601 650; produce 1101 1150

# Phase 4: upgrade again.
start "$NEW" phase4-new
wait_for 650 1150
check "phase 4: p3 650 rows, no duplicates" "[ $(field "$LAST" p3_unique_ids) = 650 ] && [ '$(field "$LAST" p3_duplicate_ids)' = '[]' ]"
check "phase 4: p4 1150 messages, no duplicates" "[ $(field "$LAST" p4_unique_payloads) = 1150 ] && [ $(field "$LAST" p4_duplicates) = 0 ]"
log "   p3 status: $(status p3-pg-kafka)"

# Phase 5: a real schema change on the new binary halts p3 and leaves it degraded.
pq "ALTER TABLE orders ADD COLUMN extra int"
rows 651 652
S5=$(watch_status p3-pg-kafka 30)
log "   p3 statuses for 30 s after the DDL: $S5"
check "phase 5: drift halt degrades p3 and is not recovered" "[[ '$S5' == *STATUS_DEGRADED* && '$S5' != *STATUS_RECOVERING* && '$(status p3-pg-kafka)' == STATUS_DEGRADED ]]"
log "   p3 error: $(state_error p3-pg-kafka | grep -o 'postgres.schema_drift.halt[^;]*' | head -1)"
cli start p3-pg-kafka
wait_for 652 1150
check "phase 5: after an operator start, rows 651-652 once each, nothing lost" "[ $(field "$LAST" p3_unique_ids) = 652 ] && [ '$(field "$LAST" p3_duplicate_ids)' = '[]' ]"
stop_server

log "== results in $RESULTS, logs in $WORK"
exit $FAILED
