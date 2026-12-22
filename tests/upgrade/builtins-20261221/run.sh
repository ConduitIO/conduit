#!/usr/bin/env bash
# Built-in connector upgrade and rollback test (2026-12-21 bump: postgres
# v0.26.0 -> v0.28.4, s3 v0.15.0 -> v0.18.2, SDK v0.18.2 -> v0.18.5 and the
# rest). old -> new -> old -> new on one data directory, with Postgres 17,
# Kafka 4.0.0 and SeaweedFS (compose.yml). See README.md.
#
#   CONDUIT_OLD=/path/to/conduit-before-bump CONDUIT_NEW=/path/to/conduit-after-bump ./run.sh
#
# Writes $WORK/results.txt and the server logs; exits 1 if any check failed.
set -euo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
OLD=${CONDUIT_OLD:?set CONDUIT_OLD to the binary before the bump}
NEW=${CONDUIT_NEW:?set CONDUIT_NEW to the binary under test}
WORK=${WORK:-$(mktemp -d)}
PROJECT=upgbi
DC=(docker compose -p "$PROJECT" -f "$HERE/compose.yml")
HTTP=127.0.0.1:56841
GRPC=127.0.0.1:56842
S3URL=http://127.0.0.1:56833
S3=(curl -sf --aws-sigv4 aws:amz:us-east-1:s3 --user upgkey:upgsecret1234)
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
objects() { # objects <first> <last>: objects s6/o-<n> in bucket upgsrc
  local i
  for i in $(seq "$1" "$2"); do "${S3[@]}" -X PUT --data-binary "o-$i" "$S3URL/upgsrc/s6/o-$i" >/dev/null; done
}
counts() { python3 "$HERE/count.py" "$PROJECT"; }
field() { python3 -c "import json,sys; print(json.loads(sys.argv[1])[sys.argv[2]])" "$1" "$2"; }
status() { curl -s "http://$HTTP/v1/pipelines/$1" | python3 -c 'import json,sys; print(json.load(sys.stdin)["state"]["status"])'; }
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
wait_for() { # wait_for <p3 ids> <p4 payloads> <p6 keys>
  local c
  for _ in $(seq 1 60); do
    c=$(counts)
    [ "$(field "$c" p3_unique_ids)" -ge "$1" ] && [ "$(field "$c" p4_unique_payloads)" -ge "$2" ] &&
      [ "$(field "$c" p6_unique_keys)" -ge "$3" ] && break
    sleep 3
  done
  log "   counts: $c"
  LAST=$c
}
exact() { # exact <phase> <p3> <p4> <p6>: every sink has exactly the expected set, no duplicates
  check "$1: p3 $2 rows, no duplicates" "[ $(field "$LAST" p3_unique_ids) = $2 ] && [ '$(field "$LAST" p3_duplicate_ids)' = '[]' ]"
  check "$1: p4 $3 messages, no duplicates" "[ $(field "$LAST" p4_unique_payloads) = $3 ] && [ $(field "$LAST" p4_duplicates) = 0 ]"
  check "$1: p6 $4 objects, no duplicates" "[ $(field "$LAST" p6_unique_keys) = $4 ] && [ $(field "$LAST" p6_duplicates) = 0 ]"
}
# refused_lossy: the new s3 source refuses the stored listing-mode config with
# s3.source.listing_lossy and delivers nothing (fail closed), until the operator
# applies the opt-in. Then it resumes from its stored position.
refused_lossy() { # refused_lossy <phase> <p6 keys delivered so far>
  local e="" i
  for i in $(seq 1 60); do e=$(state_error p6-s3-kafka); [[ "$e" == *s3.source.listing_lossy* ]] && break; sleep 0.5; done
  log "   p6 after start: $(status p6-s3-kafka): ${e:0:160}"
  check "$1: p6 refused with s3.source.listing_lossy" "[[ '$e' == *s3.source.listing_lossy* ]]"
  local c; c=$(counts)
  check "$1: p6 delivered nothing while refused" "[ $(field "$c" p6_unique_keys) = $2 ]"
  cli stop p6-s3-kafka || true
  cli apply "$HERE/pipelines/p6-s3-kafka-new.yaml" --yes
  cli start p6-s3-kafka || true
  log "   operator applied cdc.allowLossyListing: true and started p6"
}
cleanup() { [ -n "$PID" ] && kill -TERM "$PID" 2>/dev/null; "${DC[@]}" down -v >/dev/null 2>&1 || true; }
trap cleanup EXIT

mkdir -p "$WORK/data/pipelines"
: >"$RESULTS"
"${DC[@]}" up -d --wait pg >/dev/null
"${DC[@]}" up -d kafka s3 >/dev/null
for _ in $(seq 1 60); do docker exec "$PROJECT-kafka-1" /opt/kafka/bin/kafka-topics.sh --bootstrap-server localhost:9092 --list >/dev/null 2>&1 && break; sleep 2; done
for t in ksrc pgcdc s3cdc; do docker exec "$PROJECT-kafka-1" /opt/kafka/bin/kafka-topics.sh --bootstrap-server localhost:9092 --create --if-not-exists --topic $t >/dev/null; done
for _ in $(seq 1 60); do "${S3[@]}" -X PUT "$S3URL/upgbucket" >/dev/null 2>&1 && break; sleep 2; done
"${S3[@]}" -X PUT "$S3URL/upgsrc" >/dev/null
# The s3 source refuses an unversioned bucket (s3.source.bucket_unversioned).
"${S3[@]}" -X PUT "$S3URL/upgsrc?versioning" \
  --data '<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Status>Enabled</Status></VersioningConfiguration>' >/dev/null
pq "CREATE TABLE orders (id int PRIMARY KEY, v text)"
rows 1 100
objects 1 50

# Phase 1: the old binary stores and runs every pipeline (postgres writes position v6).
start "$OLD" phase1-old
for f in p3-pg-kafka p4-kafka-s3 p6-s3-kafka-old; do cli apply "$HERE/pipelines/$f.yaml" --yes; done
for p in p3-pg-kafka p4-kafka-s3 p6-s3-kafka; do cli start "$p"; done
rows 101 300; produce 1 500; objects 51 200
wait_for 300 500 200
exact "phase 1" 300 500 200
for p in p3-pg-kafka p4-kafka-s3 p6-s3-kafka; do cli stop "$p" || true; done
stop_server
rows 301 400; produce 501 800; objects 201 300

# Phase 2: upgrade. p3 and p4 resume from old positions; p6 must refuse until the opt-in.
start "$NEW" phase2-new
for p in p3-pg-kafka p4-kafka-s3; do cli start "$p" || true; done
cli start p6-s3-kafka || true
refused_lossy "phase 2" 200
rows 401 500; produce 801 1000; objects 301 400
wait_for 500 1000 400
exact "phase 2" 500 1000 400
stop_server  # SIGTERM with every pipeline running (postgres now writes position v7)
rows 501 600; produce 1001 1100; objects 401 450

# Phase 3: rollback to the old binary on the data the new one wrote. The old
# s3 connector does not know cdc.allowLossyListing, so the operator re-applies
# the old config first (s3 v0.18.0 release notes, "Rollback of the source change").
start "$OLD" phase3-rollback
sleep 5
log "   p6 on rollback: $(status p6-s3-kafka): $(state_error p6-s3-kafka | head -c 160)"
cli stop p6-s3-kafka || true
cli apply "$HERE/pipelines/p6-s3-kafka-old.yaml" --yes
cli start p6-s3-kafka || true
for p in p3-pg-kafka p4-kafka-s3; do log "   $p: $(status "$p")"; done
wait_for 600 1100 450
exact "phase 3" 600 1100 450
stop_server
rows 601 650; produce 1101 1150; objects 451 500

# Phase 4: upgrade again; the stored p6 config is the old one again, so it refuses again.
start "$NEW" phase4-new
refused_lossy "phase 4" 450
wait_for 650 1150 500
exact "phase 4" 650 1150 500
for p in p3-pg-kafka p4-kafka-s3 p6-s3-kafka; do log "   $p: $(status "$p")"; done
stop_server

log "== results in $RESULTS, logs in $WORK"
exit $FAILED
