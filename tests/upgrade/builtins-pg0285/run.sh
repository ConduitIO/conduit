#!/usr/bin/env bash
# Built-in postgres v0.28.4 -> v0.28.5 upgrade, first-start, delete and
# rollback test with a real Postgres 17 (compose.yml). See README.md.
#
#   CONDUIT_OLD=/path/to/conduit-before-bump CONDUIT_NEW=/path/to/conduit-after-bump ./run.sh
#
# Writes $WORK/results.txt and one server log per phase; exits 1 if any check failed.
set -euo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
OLD=${CONDUIT_OLD:?set CONDUIT_OLD to the binary before the bump}
NEW=${CONDUIT_NEW:?set CONDUIT_NEW to the binary under test}
WORK=${WORK:-$(mktemp -d)}
PROJECT=upgpg
DC=(docker compose -p "$PROJECT" -f "$HERE/compose.yml")
HTTP=127.0.0.1:56861
GRPC=127.0.0.1:56862
RESULTS=$WORK/results.txt
FAILED=0
PID=
LOG=

log() { echo "$*" | tee -a "$RESULTS"; }
check() { # check <description> <shell condition>
  if eval "$2"; then log "PASS  $1"; else log "FAIL  $1"; FAILED=1; fi
}
pq() { docker exec "$PROJECT-pg-1" psql -U postgres -d src -qAtc "$1"; }
rows() { pq "INSERT INTO $1 SELECT g, 'r'||g FROM generate_series($2, $3) g"; }
p() { python3 "$HERE/pgu.py" "$1" "$HTTP" "$WORK" "${@:2}"; } # p <command> <pipeline> [args...]
unique() { python3 "$HERE/pgu.py" count "$WORK/out/$1.jsonl" | python3 -c 'import json,sys; print(json.load(sys.stdin)["unique"])'; }
dups() { python3 "$HERE/pgu.py" count "$WORK/out/$1.jsonl" | python3 -c 'import json,sys; print(json.load(sys.stdin)["duplicates"])'; }
slot_exists() { [ "$(pq "SELECT count(*) FROM pg_replication_slots WHERE slot_name = '$1'")" = 1 ]; }
plugins() { python3 "$HERE/pgu.py" plugins "$HTTP"; }

start() { # start <binary> <label>
  BIN=$1
  LOG=$WORK/$2.log
  # A server left over from an earlier run would answer in this one's place.
  if plugins >/dev/null 2>&1; then echo "something already serves $HTTP" >&2; exit 2; fi
  (cd "$WORK/data" && exec "$BIN" run --api.http.address "$HTTP" --api.grpc.address "$GRPC" \
    --connectors.file.allowed-dirs "$WORK/out" >>"$LOG" 2>&1) &
  PID=$!
  for _ in $(seq 1 120); do plugins >/dev/null 2>&1 && break; sleep 0.5; done
  log "== $2: plugins $(plugins)"
}
stop_server() { kill -TERM "$PID"; wait "$PID" || true; PID=; }

wait_rows() { # wait_rows <pipeline> <n>
  local i
  for i in $(seq 1 60); do [ "$(unique "$1")" -ge "$2" ] && break; sleep 2; done
}
exact() { # exact <phase> <pipeline> <n>: the sink holds ids 1..n once each
  wait_rows "$2" "$3"
  check "$1: $2 delivered $3 rows, no duplicates" "[ $(unique "$2") = $3 ] && [ '$(dups "$2")' = '[]' ]"
}
wait_status() { # wait_status <pipeline> <status>
  local i
  for i in $(seq 1 60); do [ "$(p status "$1")" = "$2" ] && break; sleep 0.5; done
}
refused() { # refused <phase> <pipeline> <code>: the pipeline stops with the code
  local e="" i
  for i in $(seq 1 60); do e=$(p error "$2"); [[ "$e" == *"$3"* ]] && break; sleep 0.5; done
  log "   $2: $(p status "$2"): ...${e: -220}"
  # The message may hold quotes, so it is matched here, not inside check's eval.
  local hit=false
  [[ "$e" == *"$3"* ]] && hit=true
  check "$1: $2 refused with $3" "$hit"
}

cleanup() { [ -n "$PID" ] && kill -TERM "$PID" 2>/dev/null; "${DC[@]}" down -v >/dev/null 2>&1 || true; }
trap cleanup EXIT

mkdir -p "$WORK/data" "$WORK/out"
: >"$RESULTS"
"${DC[@]}" up -d --wait pg >/dev/null
for t in ta tu tn td tz tm; do pq "CREATE TABLE $t (id int PRIMARY KEY, v text)"; done
rows ta 1 100
rows tn 1 50

# Phase 1, old build (postgres v0.28.4). pa acks rows, so it has a position. pu
# starts on an empty table with no snapshot: its slot exists, and it never acks
# a record (no position).
start "$OLD" phase1-old
p create pa ta pgu_a pgu_a_pub
p create pu tu pgu_u pgu_u_pub snapshotMode=never
p start pa
p start pu
rows ta 101 120
exact "phase 1" pa 120
wait_status pu STATUS_RUNNING
for _ in $(seq 1 30); do slot_exists pgu_u && break; sleep 1; done
check "phase 1: pu running on slot pgu_u with no record" "slot_exists pgu_u && [ $(unique pu) = 0 ]"
p stop pa
p stop pu
stop_server
rows ta 121 150
rows tu 1 20

# Phase 2, new build (postgres v0.28.5).
start "$NEW" phase2-new
check "phase 2: built-in postgres is v0.28.5" "[[ '$(plugins)' == *builtin:postgres@v0.28.5* ]]"
# pa resumes from its v0.28.4 position with no setting.
p start pa
exact "phase 2" pa 150
# pu has no position and its slot carries no owner mark: refused, then taken
# over once on purpose, then run without the setting.
p start pu
refused "phase 2" pu postgres.source.slot_owned_elsewhere
check "phase 2: pu delivered nothing while refused, slot kept" "[ $(unique pu) = 0 ] && slot_exists pgu_u"
p stop pu
p update pu tu pgu_u pgu_u_pub snapshotMode=never logrepl.allowSlotTakeover=true
p start pu
exact "phase 2 (takeover)" pu 20
rows tu 21 30
exact "phase 2 (takeover)" pu 30
p stop pu
p update pu tu pgu_u pgu_u_pub snapshotMode=never
p start pu
rows tu 31 40
exact "phase 2 (setting removed)" pu 40
# pn is created on the new build. Conduit must deliver "created" to the
# built-in plugin, or the source is refused with start_position_lost.
p create pn tn pgu_n pgu_n_pub
p start pn
exact "phase 2 (new source)" pn 50
rows tn 51 80
exact "phase 2 (new source)" pn 80
check "phase 2: pn running, no error" "[ '$(p status pn)' = STATUS_RUNNING ] && [ -z '$(p error pn)' ]"
# pd is a second source on pn's slot and publication, with the same settings.
# pn is stopped first, so nothing streams from the slot: the refusal and the
# kept slot are decided by the owner marks (Conduit connector IDs), not by the
# slot being busy. Rows written meanwhile must reach pn when it resumes.
p stop pn
for _ in $(seq 1 30); do [ "$(pq "SELECT active FROM pg_replication_slots WHERE slot_name = 'pgu_n'")" = f ] && break; sleep 1; done
check "phase 2: pn stopped, slot pgu_n inactive" "[ '$(pq "SELECT active FROM pg_replication_slots WHERE slot_name = 'pgu_n'")' = f ]"
rows tn 81 85
p create pd tn pgu_n pgu_n_pub
p start pd
refused "phase 2" pd postgres.source.slot_owned_elsewhere
refused "phase 2 (by owner mark)" pd "its last owner mark is another Conduit source's"
check "phase 2: pd delivered nothing while refused" "[ $(unique pd) = 0 ]"
rows tn 86 90
p stop pd
p delete pd
check "phase 2: deleting pd kept pn's slot" "slot_exists pgu_n"
check "phase 2: deleting pd kept the slot by owner mark (postgres.cleanup.slot_kept)" \
  "grep postgres.cleanup.slot_kept '$LOG' | grep -q \"its last owner mark is another Conduit source's\""
check "phase 2: deleting pd did not keep the slot for being busy" "! grep -q 'still streams from it' '$LOG'"
check "phase 2: deleting pd kept pn's publication" "[ '$(pq "SELECT count(*) FROM pg_publication WHERE pubname = 'pgu_n_pub'")' = 1 ]"
p start pn
exact "phase 2 (pn resumed after pd)" pn 90
rows tn 91 95
exact "phase 2 (pd deleted)" pn 95
# pm is new, but its first start fails: its publication, created by hand, does
# not publish tm. Conduit recorded that start, so the start after the fix gets
# no "created" and is refused with start_position_lost; nothing was read.
# Recreating the pipeline starts it (postgres v0.28.5 release notes, #560).
pq "CREATE PUBLICATION pgu_m_pub FOR TABLE ta"
rows tm 1 5
p create pm tm pgu_m pgu_m_pub
p start pm
refused "phase 2" pm postgres.source.publication_mismatch
check "phase 2: pm created no slot" "! slot_exists pgu_m"
pq "ALTER PUBLICATION pgu_m_pub ADD TABLE tm"
p stop pm
p start pm
refused "phase 2 (after the fix)" pm postgres.source.start_position_lost
check "phase 2: pm delivered nothing while refused" "[ $(unique pm) = 0 ]"
p stop pm
p delete pm
p create pm tm pgu_m pgu_m_pub
p start pm
exact "phase 2 (pm recreated)" pm 5
p stop pm
p delete pm
check "phase 2: deleting pm dropped its slot" "! slot_exists pgu_m"
# pz is created and started on an empty table with no snapshot: its slot
# exists, no record is acked, and the server stops before any is.
p create pz tz pgu_z pgu_z_pub snapshotMode=never
p start pz
wait_status pz STATUS_RUNNING
for _ in $(seq 1 30); do slot_exists pgu_z && break; sleep 1; done
check "phase 2: pz running on slot pgu_z with no record" "slot_exists pgu_z && [ $(unique pz) = 0 ]"
stop_server # SIGTERM with pa, pu, pn and pz running
rows ta 151 160
rows tn 96 100
rows tz 1 10

# Phase 3, new build restarted: running pipelines resume. pz restarts with no
# position on the slot its first start created (no "created" this time).
start "$NEW" phase3-new
exact "phase 3" pa 160
exact "phase 3" pn 100
exact "phase 3 (restart before first ack)" pz 10
check "phase 3: pz running, no error" "[ '$(p status pz)' = STATUS_RUNNING ] && [ -z '$(p error pz)' ]"
# Deleting pn, which ran on v0.28.5, drops its slot.
p stop pn
p delete pn
check "phase 3: deleting pn dropped its slot" "! slot_exists pgu_n"
stop_server
rows ta 161 170
rows tu 41 50
rows tz 11 20

# Phase 4, rollback to the old build on the data and slots the new one wrote.
start "$OLD" phase4-rollback
exact "phase 4 (rollback)" pa 170
exact "phase 4 (rollback)" pu 50
exact "phase 4 (rollback)" pz 20
stop_server
rows ta 171 180
rows tz 21 25

# Phase 5, new build again; then delete pa, whose slot v0.28.5 marks again.
start "$NEW" phase5-new
exact "phase 5" pa 180
exact "phase 5" pz 25
p stop pa
p delete pa
check "phase 5: deleting pa dropped its slot" "! slot_exists pgu_a"
stop_server

log "   slots left: $(pq "SELECT coalesce(string_agg(slot_name, ','), '') FROM pg_replication_slots")"
log "== results in $RESULTS, logs in $WORK"
exit $FAILED
