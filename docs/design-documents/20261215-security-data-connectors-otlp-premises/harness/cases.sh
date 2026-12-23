#!/usr/bin/env bash
# OTLP premise cases O1 to O13. Usage: cases.sh [case ...]  (default: all)
# Each case writes fixtures/<case>/{collector.yaml,mode.json,recv.jsonl,collector.log,gen.out,notes}.
set -u
. ./lib.sh

# simple NAME EXPORTER MODEJSON MAXELAPSED TIMEOUT WAIT [GENARGS...]
simple() {
  local name=$1 exp=$2 m=$3 maxel=$4 timeout=$5 wait=$6; shift 6
  local d; d=$(newcase $name)
  mode "$m"; cp $P/mode.json $d/; cfg $exp $maxel off 1000 $timeout; cp $P/collector.yaml $d/
  recv_start $d; up || return 1
  date -u +%T.%3N > $d/start
  $PROBE gen -run $name "$@" > $d/gen.out 2>&1
  sleep $wait; recv_stop; clog $d; down
  echo "== $name: $(wc -l < $d/recv.jsonl | tr -d ' ') requests seen; $(cat $d/gen.out | tail -1)"
}

o1a() { simple O1a-grpc-unavailable otlp '{"fail":-1,"grpcCode":"Unavailable"}' 8s 5s 14 -n 10 -batch 10; }
o1b() { simple O1b-grpc-unavailable-then-ok otlp '{"fail":3,"grpcCode":"Unavailable"}' 30s 5s 8 -n 10 -batch 10; }
o1c() { simple O1c-grpc-unavailable-retryinfo otlp '{"fail":2,"grpcCode":"Unavailable","retryInfoMs":3000}' 30s 5s 12 -n 10 -batch 10; }
o2a() { simple O2a-http-503-retry-after otlphttp '{"fail":2,"httpStatus":503,"retryAfter":"3"}' 30s 5s 12 -n 10 -batch 10; }
o2b() { simple O2b-http-429-retry-after otlphttp '{"fail":2,"httpStatus":429,"retryAfter":"2"}' 30s 5s 10 -n 10 -batch 10; }
o2c() { simple O2c-http-500 otlphttp '{"fail":1,"httpStatus":500}' 30s 5s 6 -n 10 -batch 10; }
o2d() { simple O2d-http-502 otlphttp '{"fail":1,"httpStatus":502}' 30s 5s 6 -n 10 -batch 10; }
o2e() { simple O2e-http-400 otlphttp '{"fail":1,"httpStatus":400}' 30s 5s 6 -n 10 -batch 10; }
o2f() { simple O2f-http-413 otlphttp '{"fail":1,"httpStatus":413}' 30s 5s 6 -n 10 -batch 10; }
o2g() { simple O2g-http-503-always otlphttp '{"fail":-1,"httpStatus":503}' 8s 5s 14 -n 10 -batch 10; }
o3a() { simple O3a-grpc-resource-exhausted otlp '{"fail":1,"grpcCode":"ResourceExhausted"}' 30s 5s 6 -n 10 -batch 10; }
o3b() { simple O3b-grpc-resource-exhausted-retryinfo otlp '{"fail":2,"grpcCode":"ResourceExhausted","retryInfoMs":1000}' 30s 5s 8 -n 10 -batch 10; }
o3c() { simple O3c-grpc-invalid-argument otlp '{"fail":1,"grpcCode":"InvalidArgument"}' 30s 5s 6 -n 10 -batch 10; }
o3d() { # the receiver's gRPC max receive size below the request
  local d; d=$(newcase O3d-grpc-over-max-recv)
  mode '{"fail":0}'; cp $P/mode.json $d/; cfg otlp 30s off 1000 5s; cp $P/collector.yaml $d/
  recv_start $d "-maxrecv 4000"; up || return 1
  $PROBE gen -run O3d -n 10 -batch 10 -pad 1000 > $d/gen.out 2>&1
  sleep 6; recv_stop; clog $d; down
  echo "== O3d: $(wc -l < $d/recv.jsonl | tr -d ' ') requests reached the handler"
}
o4a() { simple O4a-grpc-partial-success otlp '{"fail":0,"partialRejected":4,"partialMsg":"probe rejects 4"}' 30s 5s 5 -n 10 -batch 10; }
o4b() { simple O4b-http-partial-success otlphttp '{"fail":0,"partialRejected":4,"partialMsg":"probe rejects 4"}' 30s 5s 5 -n 10 -batch 10; }
o5a() { simple O5a-grpc-slow-ack otlp '{"fail":0,"delayMs":3000,"delayCount":1}' 30s 2s 10 -n 10 -batch 10; }
o5b() { simple O5b-http-slow-ack otlphttp '{"fail":0,"delayMs":3000,"delayCount":1}' 30s 2s 10 -n 10 -batch 10; }

# persistent NAME STORAGE: receiver down, 100 records queued, collector SIGKILLed and restarted, then receiver up.
persistent() {
  local name=$1 storage=$2 d; d=$(newcase $name)
  mode '{"fail":0}'; cp $P/mode.json $d/; cfg otlp 0s $storage 1000 5s; cp $P/collector.yaml $d/
  up || return 1
  $PROBE gen -run $name -n 100 -batch 10 > $d/gen.out 2>&1
  sleep 3
  echo "\$ docker kill -s KILL otlp-premises-collector-1" >> $d/notes
  docker kill -s KILL otlp-premises-collector-1 >> $d/notes 2>&1
  dc logs --no-log-prefix collector > $d/collector-before-kill.log 2>&1
  dc start >/dev/null 2>&1; sleep 4
  recv_start $d; sleep 12; recv_stop; clog $d; down
  echo "== $name: $(python3 -I -c 'import json,sys; s=set(); [s.update(range(e["seqs"][0], e["seqs"][-1]+1)) for e in map(json.loads, open(sys.argv[1])) if e.get("seqs") and e["answer"].startswith("OK")]; print(len(s), "distinct seqs delivered of 100")' $d/recv.jsonl 2>/dev/null || echo 0)"
}
o6a() { persistent O6a-persistent-queue-kill on; }
o6b() { persistent O6b-memory-queue-kill off; }

# window NAME MAXELAPSED FAILSECONDS: persistent queue, receiver UNAVAILABLE for FAILSECONDS, then OK.
window() {
  local name=$1 maxel=$2 secs=$3 d; d=$(newcase $name)
  mode '{"fail":-1,"grpcCode":"Unavailable"}'; cp $P/mode.json $d/; cfg otlp $maxel on 1000 5s; cp $P/collector.yaml $d/
  recv_start $d; up || return 1
  $PROBE gen -run $name -n 30 -batch 10 > $d/gen.out 2>&1
  sleep $secs
  mode '{"fail":0}'; echo "receiver switched to OK at $(date -u +%T)" >> $d/notes
  sleep 12
  echo "collector restarted at $(date -u +%T)" >> $d/notes
  dc restart >/dev/null 2>&1; sleep 10
  recv_stop; clog $d; down
  echo "== $name: $(grep -c '"OK' $d/recv.jsonl) OK answers, $(grep -c Unavailable $d/recv.jsonl) UNAVAILABLE answers"
}
o7a() { window O7a-persistent-queue-max-elapsed-8s 8s 20; }
o7b() { window O7b-persistent-queue-max-elapsed-0 0s 40; }

o8() { # queue_size 2, receiver down, 20 single-record requests
  local d; d=$(newcase O8-queue-full)
  cfg otlp 0s off 2 5s; cp $P/collector.yaml $d/; up || return 1
  $PROBE gen -run O8 -n 20 -batch 1 > $d/gen.out 2>&1
  sleep 3; clog $d; down
  echo "== O8: $(tail -1 $d/gen.out)"
}
o9a() { simple O9a-grpc-invalid-utf8 otlp '{"fail":0}' 30s 5s 4 -n 2 -batch 2 -badutf8; }
o9b() { simple O9b-http-invalid-utf8 otlphttp '{"fail":0}' 30s 5s 4 -n 2 -batch 2 -badutf8; }
o10() { # Go SDK straight to the receiver, which is UNAVAILABLE throughout
  local d; d=$(newcase O10-go-sdk-unavailable)
  mode '{"fail":-1,"grpcCode":"Unavailable"}'; cp $P/mode.json $d/
  recv_start $d
  $PROBE sdk -addr 127.0.0.1:47317 -run O10 -n 50 -shutdown 120s > $d/gen.out 2>&1
  recv_stop
  echo "== O10: $(tail -1 $d/gen.out); $(wc -l < $d/recv.jsonl | tr -d ' ') attempts"
}
o11a() { simple O11a-http-json otlphttp '{"fail":0}' 30s 5s 4 -n 4 -batch 4; }
o11b() { # same as O11a with encoding json
  local d; d=$(newcase O11b-http-json-encoding)
  mode '{"fail":0}'; cp $P/mode.json $d/; cfg otlphttp 30s off 1000 5s json; cp $P/collector.yaml $d/
  recv_start $d; up || return 1
  $PROBE gen -run O11b -n 4 -batch 4 > $d/gen.out 2>&1; sleep 4; recv_stop; clog $d; down
  echo "== O11b: $(head -c 300 $d/recv.jsonl)"
}
o12() { simple O12-request-sizes otlp '{"fail":0}' 30s 5s 6 -n 20000 -batch 5000 -pad 500; }
o13() { # receiver holds the request; collector SIGKILLed and restarted with a persistent queue
  local d; d=$(newcase O13-restart-while-held)
  mode '{"fail":0,"delayMs":60000,"delayCount":1}'; cp $P/mode.json $d/; cfg otlp 0s on 1000 120s; cp $P/collector.yaml $d/
  recv_start $d; up || return 1
  $PROBE gen -run O13 -n 10 -batch 10 > $d/gen.out 2>&1
  sleep 3
  docker kill -s KILL otlp-premises-collector-1 >> $d/notes 2>&1; echo "collector SIGKILLed at $(date -u +%T) while the receiver held the request" >> $d/notes
  dc logs --no-log-prefix collector > $d/collector-before-kill.log 2>&1
  dc start >/dev/null 2>&1; sleep 12
  recv_stop; clog $d; down
  echo "== O13: $(cut -c1-160 $d/recv.jsonl)"
}

all="o1a o1b o1c o2a o2b o2c o2d o2e o2f o2g o3a o3b o3c o3d o4a o4b o5a o5b o6a o6b o7a o7b o8 o9a o9b o10 o11a o11b o12 o13"
for c in ${@:-$all}; do $c; done
