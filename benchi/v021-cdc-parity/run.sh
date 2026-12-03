#!/usr/bin/env bash
# Runs the v0.21 CDC parity benchmark: Conduit vs Kafka Connect (Debezium
# Postgres) vs Redpanda Connect, on an equivalent Postgres CDC workload, with
# an A/A control (conduit vs conduit-aa), a Postgres-destination parity pair
# (conduit-pg vs connect-pg) and an S3-destination parity pair (conduit-s3 vs
# connect-s3).
#
# Each benchi invocation runs ONE arm, with fresh infrastructure, for a nominal
# 60s measured window (the real elapsed time is recorded in runs.csv). The ground-truth metric is, per destination kind:
#   - file-sink arms:  the number of lines the sink files accumulated in the
#     window (wc -l on /sink/out*.txt),
#   - Postgres-destination arms: the net rows the destination tables
#     accumulated (SELECT count(*) on bench_dest_*),
#   - S3-destination arms: the records the sink wrote to the MinIO bucket
#     (wc -l across every object in the bucket).
# Each is reported as ROWS_AFTER - ROWS_BEFORE, divided by the real elapsed window. See README.md
# and bench.yml.
#
# Usage: benchi/v021-cdc-parity/run.sh [ROUNDS] [ARM ...]
#   ROUNDS        number of measured rounds (default 3; the published runs used 5). One warmup round is
#                 discarded first.
#   ARM ...       subset of arms to run (default all twelve: every Conduit arm has an -aa twin).
#                 conduit conduit-aa connect conduit-pg connect-pg conduit-s3 connect-s3
#                 conduit-pg-aa conduit-s3-aa conduit-kafka-aa conduit-kafka connect-kafka
#                 conduit-50t conduit-50t-aa connect-50t conduit-kafka-50t conduit-kafka-50t-aa
#                 connect-kafka-50t (the multi-table arms: named explicitly, TABLES=50
#                 required; see README.md, "Multi-table arms")
#                 ackbytes-[kafka-]<arm>-<N>t[-aa] (the byte-cap arms of #3446, each
#                 on its own image; CONDUIT_ENGINE=v2, ACKBYTES_CONTROL_REF and
#                 ACKBYTES_IMPL_REF required; list in scripts/ackbytes-arms.sh, see
#                 README.md, "Byte-cap arms") (redpanda-connect needs an Enterprise
#                 license and is run only when named explicitly; loader-ceiling
#                 is the loader-only ceiling arm and must be named explicitly
#                 too, because it is a qualification run, not an arm)
#
# The `loader-ceiling` arm is the harness measuring ITSELF: the same loader
# against the same Postgres with no CDC arm attached, flat out. Its rate is the
# maximum offered load this box can produce with this LOADER_WRITERS, and
# README.md ("The ceiling rule") makes a result inadmissible when any arm comes
# within 5% of it — the harness was then the limiter, not the system under
# test. Run it in the SAME session, on the SAME box, with the SAME
# LOADER_WRITERS as the arms it qualifies.
#
# Env: BENCHI (benchi binary, default benchi), OUT (results dir), LOADER_RATE,
# LOADER_WRITERS (loader writer goroutines/connections, default 1 = the
# historical single-connection loader, which tops out near 39.1k ops/s),
# TABLES (number of tables/source+destination pairs, default 1; sweep 1, 2, 4),
# CONDUIT_BATCH_SIZE (sdk.batch.size; "default" = unset = shipped defaults), CONDUIT_BATCH_DELAY
# (sdk.batch.delay, default 100ms), LOADER_SLOT_TIMEOUT (default 600s — how
# long the loader waits for an arm's replication slot(s) before failing).
set -euo pipefail
cd "$(dirname "$0")"

ROUNDS=${1:-3}
shift || true
ARMS=("$@")
if [ ${#ARMS[@]} -eq 0 ]; then
  ARMS=(conduit conduit-aa connect conduit-pg conduit-pg-aa connect-pg conduit-s3 conduit-s3-aa connect-s3 conduit-kafka conduit-kafka-aa connect-kafka)
fi

# Number of source tables (and source+destination pairs). The workload is
# SPLIT, not multiplied: the loader's fixed rate is divided round-robin across
# TABLES tables, and each arm gets TABLES sources + TABLES sinks. Exported so
# docker compose `${TABLES:-1}` interpolation (loader --tables, counter env for
# the connect registration hook) sees it. Default 1.
export TABLES=${TABLES:-1}
# Multi-table arms (conduit-50t, connect-50t, conduit-kafka-50t, ... and their
# -aa twins) run ONE source over all TABLES tables, and the number in the arm
# name is the table count it is published under. Refuse a mismatch rather than
# run "conduit-50t" over some other number of tables: TABLES is one value per
# run, so these arms also cannot share a run with a different TABLES.
for arm in "${ARMS[@]}"; do
  if [[ $arm =~ -([0-9]+)t(-aa)?$ ]] && [ "${BASH_REMATCH[1]}" != "$TABLES" ]; then
    echo "arm $arm captures ${BASH_REMATCH[1]} tables, but TABLES=$TABLES; set TABLES=${BASH_REMATCH[1]}" >&2
    exit 1
  fi
done
# Byte-cap arms (ackbytes-*; README.md, "Byte-cap arms"): each runs its own
# image, built below from a fresh scratch copy of ACKBYTES_CONTROL_REF (the
# `main` controls) or ACKBYTES_IMPL_REF (the implementation, #3471) with the
# arm's patch applied. Both must be full commit SHAs. Checked here, before
# anything is built, so a bad ref costs seconds rather than a build.
ACKBYTES_CONTROL_REF=${ACKBYTES_CONTROL_REF:-}
ACKBYTES_IMPL_REF=${ACKBYTES_IMPL_REF:-}
# shellcheck source=scripts/ackbytes-arms.sh
. scripts/ackbytes-arms.sh
ackbytes_check "${ARMS[@]}" || { echo "refusing to run the byte-cap arms above" >&2; exit 1; }
# One entry per distinct image ("<image> <build> <patch> <cap> <flush>"): the
# file and Kafka shapes of an arm, and a control and its -aa twin, share one.
ACKBYTES_SPECS=()
for arm in "${ARMS[@]}"; do
  [[ $arm == ackbytes-* ]] || continue
  spec=$(ackbytes_spec "$arm")
  case "|${ACKBYTES_SPECS[*]-}|" in *"$spec"*) ;; *) ACKBYTES_SPECS+=("$spec") ;; esac
done
# Conduit source batching (sdk.batch.size / sdk.batch.delay), baked into the
# generated pipeline by scripts/generate.sh. Debezium's max.batch.size defaults
# to 2048; Conduit's batch-of-one default is the known gap this surfaces.
# "default" = no sdk.batch.* at all = shipped defaults. An integer is a TUNED run.
export CONDUIT_BATCH_SIZE=${CONDUIT_BATCH_SIZE:-default}
# Engine: "classic" (the shipped default) or "v2" (--preview.pipeline-arch-v2 at
# its own defaults). Logging: empty = shipped default (info, text); set
# CONDUIT_LOG_ARGS="--log.level error --log.format json" only for a TUNED run.
export CONDUIT_ENGINE=${CONDUIT_ENGINE:-classic}
case "$CONDUIT_ENGINE" in
  classic) export CONDUIT_ENGINE_ARGS="" ;;
  v2)      export CONDUIT_ENGINE_ARGS="--preview.pipeline-arch-v2" ;;
  *) echo "CONDUIT_ENGINE must be classic or v2" >&2; exit 1 ;;
esac
export CONDUIT_LOG_ARGS=${CONDUIT_LOG_ARGS:-}
# "default" = the source's shipped logrepl.withAvroSchema (true); "false" is TUNED.
export CONDUIT_AVRO=${CONDUIT_AVRO:-default}
# Extra URL parameters for the builtin:postgres destination (empty = shipped
# default exec mode; "&default_query_exec_mode=cache_statement" is TUNED).
export PG_DEST_URL_EXTRA=${PG_DEST_URL_EXTRA:-}
export CONDUIT_BATCH_DELAY=${CONDUIT_BATCH_DELAY:-100ms}
# How long the loader waits for an arm's replication slot(s) before failing
# (see run() below). The slot names themselves are per-tool and computed in
# run(); the file-sink arms have no slot and write immediately. 600s is generous
# on purpose: a slow Kafka/Connect/JDBC startup on AWS must not trip it.
export LOADER_SLOT_TIMEOUT=${LOADER_SLOT_TIMEOUT:-600s}
# Loader writer goroutines, each on its own connection and owning a disjoint id
# range per table; one shared token bucket keeps LOADER_RATE the AGGREGATE
# rate, so this knob changes the loader's CEILING, never the offered load. 1 is
# the historical single-connection loader (every committed result was measured
# with it) and tops out near 39.1k ops/s, which is below the capacity of the
# file and Kafka arms — so any run meant to saturate an arm needs more, and a
# loader-ceiling run with the same value to prove it.
export LOADER_WRITERS=${LOADER_WRITERS:-1}

# Go runtime knobs for the Conduit arms only, assembled and VALIDATED by
# scripts/go-env.sh — see its header for why a bad value must refuse rather
# than pass through. Empty at the shipped default, and empty means GOGC and
# GOMEMLIMIT are not set in the container at all.
#
# Derived, never forwarded: run-aws.sh lists CONDUIT_GO_ENV as internal and
# forwards CONDUIT_GOGC/CONDUIT_GOMEMLIMIT instead, so the derivation happens
# once, on the box that runs the benchmark.
export CONDUIT_GOGC=${CONDUIT_GOGC:-}
export CONDUIT_GOMEMLIMIT=${CONDUIT_GOMEMLIMIT:-}
# A refusal inside the command substitution fails the assignment, and run.sh's
# `set -e` then stops the run with go-env.sh's message on stderr.
export CONDUIT_GO_ENV="$(bash scripts/go-env.sh assignments)"

# Regenerate the N-dependent artifacts (pipelines/conduit.yml,
# pipelines/conduit-pg.yml, pipelines/conduit-s3.yml, pipelines/conduit-kafka.yml,
# infra/init.sql) for the TABLES / CONDUIT_BATCH_SIZE above.
bash scripts/generate.sh

BENCHI=${BENCHI:-benchi}
OUT=${OUT:-results/$(date +%Y%m%dT%H%M%S)-$(printf %s "${RUN_LABEL:-shipped-defaults}" | tr -c "A-Za-z0-9._=+-" "_")}
mkdir -p "$OUT"

# WINDOW is the measured steady-state window, bench.yml's `duration`. 60s is the
# published value and the only one a result may be published with: benchi/
# METHODOLOGY.md measured the A/A floor at +-13% over 30s and +-3% over 60s, so a
# shorter window buys speed with noise. benchi has no duration flag, so a
# non-default WINDOW is applied by rewriting the config into the output
# directory, which also records in the results exactly what was run.
#
# The CI smoke test uses a short window deliberately: it asks whether the
# harness delivers rows at all, which is a yes/no question that does not need a
# measurement-grade window.
WINDOW=${WINDOW:-60s}
CONFIG=bench.yml
if [ "$WINDOW" != "60s" ]; then
  # The rewritten config MUST live beside bench.yml: benchi resolves the
  # relative paths inside a config (./infra/compose.yml, ./tools/*.yml) against
  # that config file's own directory. Writing it to $OUT made every one of them
  # resolve under $OUT and the run died with "open .../$OUT/infra/compose.yml:
  # no such file or directory". Dot-prefixed and gitignored so a run cannot
  # leave a committable file behind; a copy goes into $OUT for the record.
  CONFIG=.bench-window.yml
  sed -E "s/^([[:space:]]*duration:[[:space:]]*).*/\1$WINDOW/" bench.yml > "$CONFIG"
  # Fail closed. A silent substitution failure would run the published 60s
  # window while every log line claimed the short one, which is the class of
  # defect this harness has already paid for three times.
  if [ "$(grep -cE "^[[:space:]]*duration:[[:space:]]*$WINDOW\$" "$CONFIG")" != "1" ]; then
    echo "WINDOW=$WINDOW did not substitute into $CONFIG; refusing to run" >&2
    exit 1
  fi
  cp "$CONFIG" "$OUT/bench-window-$WINDOW.yml"
  echo "==> WINDOW=$WINDOW (not the published 60s; results are not publishable)"
fi

# benchi creates and always removes a docker network named "benchi"; never run
# while another benchi holds it.
if [ -n "$(docker network ls --filter name='^benchi$' -q)" ]; then
  echo "a docker network named benchi exists (another benchi run?); not starting" >&2
  exit 1
fi

# benchi is a TUI and needs a terminal; script(1) provides one.
with_tty() {
  if script --version >/dev/null 2>&1; then
    script -q -e -c "$(printf '%q ' "$@")" /dev/null
  else
    script -q /dev/null "$@"
  fi
}

ARCH=$(docker info --format '{{.Architecture}}' | sed 's/aarch64/arm64/;s/x86_64/amd64/')

echo "==> building loader (linux/$ARCH)"
(cd loader && CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" go build -trimpath -o loader .)

echo "==> building conduit image (conduit-bench:v021-cdc-parity) from the working tree"
docker build -q -t conduit-bench:v021-cdc-parity -f ../../Dockerfile ../.. >/dev/null

# Byte-cap arm images, one per arm: conduit-bench:ackbytes-<arm>. Each is built
# from a FRESH scratch clone of ../.. checked out at the arm's ref, with the arm's
# patch applied there and nowhere else. A shared tree could carry one arm's patch
# into the next (run-aws.sh rsyncs the local tree over the clone), and the
# working tree is what every other arm builds from. The Dockerfile and Makefile
# are the ref's own, unchanged; the clone keeps .git so the Makefile's
# `git describe --dirty` stamps a patched build as -dirty.
#
# Fail closed: `git apply --check` first, then `git apply`, and either failing
# stops the run (set -e). So does a ref the clone cannot check out.
ackbytes_resolve_ref() { # sha — make the commit available in ../.. (a PR head is on no branch)
  if ! git -C ../.. cat-file -e "$1^{commit}" 2>/dev/null; then
    echo "==> fetching $1 from origin"
    git -C ../.. fetch -q origin "$1"
  fi
  git -C ../.. cat-file -e "$1^{commit}"
}
ackbytes_build() { # image build patch
  local image=$1 build=$2 patch=$3 ref scratch
  case "$build" in
    control) ref=$ACKBYTES_CONTROL_REF ;;
    impl)    ref=$ACKBYTES_IMPL_REF ;;
  esac
  ackbytes_resolve_ref "$ref"
  # Plain `mktemp -d`: it honours the box's own TMPDIR. Naming TMPDIR with a
  # default here would make run-aws.sh forward this machine's TMPDIR to the
  # instance (it forwards every defaulted variable run.sh reads, comments
  # included), where that directory does not exist.
  scratch=$(mktemp -d)
  echo "==> building conduit image (conduit-bench:$image) from $build $ref, patch ${patch/#-/none}, in $scratch"
  git clone -q --no-checkout ../.. "$scratch"
  git -C "$scratch" checkout -q --detach "$ref"
  if [ "$patch" != "-" ]; then
    if ! git -C "$scratch" apply --check "$PWD/patches/$patch.patch"; then
      echo "patches/$patch.patch does not apply to $ref; refusing to build $image" >&2
      exit 1
    fi
    git -C "$scratch" apply "$PWD/patches/$patch.patch"
  fi
  docker build -q -t "conduit-bench:$image" -f "$scratch/Dockerfile" "$scratch" >/dev/null
  rm -rf "$scratch"
}
# The control and the implementation must differ only by the byte bound. Their
# Postgres connector is the one dependency these arms measure, and the design's
# control (78fbaf7f, connector v0.24.0) and #3471's head (v0.24.1) do differ, so
# refuse a pair whose go.mod pins two versions. Use #3471's merge base as the
# control.
if [ -n "$ACKBYTES_CONTROL_REF" ] && [ -n "$ACKBYTES_IMPL_REF" ] && [ ${#ACKBYTES_SPECS[@]} -gt 0 ]; then
  ackbytes_resolve_ref "$ACKBYTES_CONTROL_REF"
  ackbytes_resolve_ref "$ACKBYTES_IMPL_REF"
  pg_ctl=$(git -C ../.. show "$ACKBYTES_CONTROL_REF:go.mod" | awk '$1=="github.com/conduitio/conduit-connector-postgres"{print $2}')
  pg_impl=$(git -C ../.. show "$ACKBYTES_IMPL_REF:go.mod" | awk '$1=="github.com/conduitio/conduit-connector-postgres"{print $2}')
  if [ -z "$pg_ctl" ] || [ "$pg_ctl" != "$pg_impl" ]; then
    echo "ACKBYTES_CONTROL_REF pins conduit-connector-postgres '${pg_ctl:-?}' and ACKBYTES_IMPL_REF pins '${pg_impl:-?}';" >&2
    echo "the arms would measure the connector change too. Use the implementation's merge base as the control." >&2
    exit 1
  fi
fi
for spec in ${ACKBYTES_SPECS[@]+"${ACKBYTES_SPECS[@]}"}; do
  read -r img build patch _ <<<"$spec"
  ackbytes_build "$img" "$build" "$patch"
done

echo "==> building connect image (connect-debezium:3.2) — Debezium connect + FileStreamSink + JDBC sink + S3 sink"
docker build -q -t connect-debezium:3.2 -f tools/connect.Dockerfile tools/ >/dev/null

echo "==> ensuring sink and postgres data volumes"
docker volume create cdcparity-sink >/dev/null
# Postgres data on disk, not tmpfs (infra/compose.yml explains why); the
# container empties it at start, so reusing the volume across arms is safe.
docker volume create cdcparity-pgdata >/dev/null

echo "==> recording environment"
{
  echo "git $(git -C ../.. rev-parse HEAD) $(git -C ../.. describe --tags --always 2>/dev/null || true)"
  echo "benchi $("$BENCHI" -v 2>&1 | head -1)"
  echo "docker $(docker version --format '{{.Server.Version}}') arch=$(docker info --format '{{.Architecture}}')"
  echo "arms ${ARMS[*]}"
  echo "rounds $ROUNDS"
  echo "loader_rate ${LOADER_RATE:-20000}"
  echo "loader_writers $LOADER_WRITERS (1 = the historical single-connection loader; the ceiling is per-writer-count, so a loader-ceiling run qualifies only runs made with the same value)"
  echo "pg_dest_url_extra ${PG_DEST_URL_EXTRA:-<none: shipped default exec mode>}"
  echo "label ${RUN_LABEL:-shipped-defaults}"
  echo "git_dirty_files_outside_benchi $(git -C ../.. status --porcelain -- . ':!benchi' 2>/dev/null | wc -l | tr -d ' ')"
  # The line above deliberately EXCLUDES benchi, so it says nothing about the
  # harness itself — and run-aws.sh rsyncs the harness from the working tree
  # rather than from CONDUIT_REF, so the harness is exactly what a reader needs
  # the provenance of. On 2026-11-28 a 2.5-hour pass was voided by a harness
  # tree that did not match the pinned ref while this file recorded only the
  # ref. These two lines are the missing half.
  echo "harness_dirty_files $(git -C ../.. status --porcelain -- . 2>/dev/null | wc -l | tr -d ' ')"
  # Explicit case, not a ${:+}/${:-} pair: run-aws.sh exports 0 on the good
  # path, and 0 is NON-EMPTY, so ${VAR:+...} fires for it and the line would
  # read "no" on exactly the runs that are fine.
  case "${HARNESS_MISMATCH_OK-unset}" in
    0)     echo "harness_matches_conduit_ref yes (run-aws.sh compared the rsynced tree against CONDUIT_REF)" ;;
    1)     echo "harness_matches_conduit_ref NO - HARNESS_MISMATCH_OK=1 was set, so the harness does not match CONDUIT_REF" ;;
    unset) echo "harness_matches_conduit_ref unchecked (run.sh invoked directly, not through run-aws.sh)" ;;
    *)     echo "harness_matches_conduit_ref unknown (HARNESS_MISMATCH_OK=${HARNESS_MISMATCH_OK})" ;;
  esac
  echo "conduit_engine $CONDUIT_ENGINE (args: ${CONDUIT_ENGINE_ARGS:-<none, shipped default>})"
  echo "conduit_log_args ${CONDUIT_LOG_ARGS:-<none: shipped info/text logging>}"
  echo "conduit_avro logrepl.withAvroSchema=${CONDUIT_AVRO} (default = not set = shipped)"
  bash scripts/go-env.sh provenance
  echo "snapshot_mode never (a WORKLOAD choice, not a default)"
  echo "conduit_connectors $(grep -E 'conduit-connector-(postgres|s3|file|kafka|sdk) ' ../../go.mod | awk '{print $1"@"$2}' | tr '\n' ' ')"
  echo "kernel $(uname -r) cpus=$(nproc) mem_kb=$(awk '/MemTotal/{print $2}' /proc/meminfo)"
  echo "postgres_config $(awk '$1=="-" && $2=="-c" {getline; if ($2 ~ /^[a-z_]+=/) printf "%s ", $2}' infra/compose.yml)(infra/compose.yml)"
  # df runs in a container: /var/lib/docker is root-only and run.sh is not.
  echo "postgres_data docker volume cdcparity-pgdata on $(docker run --rm -v cdcparity-pgdata:/d alpine:3.20 df -P /d 2>/dev/null | awk 'NR==2{print $1" ("$2" KiB)"}' | grep . || echo unknown) (not tmpfs; emptied at each arm's start)"
  echo "disk ${BENCH_DISK:-unknown (run.sh invoked directly; run-aws.sh records the provisioned volume)}"
  echo "instance_type $(T=$(curl -s -m 2 -X PUT -H 'X-aws-ec2-metadata-token-ttl-seconds: 60' http://169.254.169.254/latest/api/token 2>/dev/null); curl -s -m 2 -H "X-aws-ec2-metadata-token: $T" http://169.254.169.254/latest/meta-data/instance-type 2>/dev/null || echo unknown)"
  for img in postgres:17 apache/kafka:4.0.0 quay.io/debezium/connect:3.2 alpine:3.20; do
    docker pull -q "$img" >/dev/null 2>&1 || true
    echo "image $img $(docker image inspect --format '{{index .RepoDigests 0}}' "$img" 2>/dev/null || echo unknown)"
  done
  echo "postgres_server $(docker run --rm --entrypoint postgres postgres:17 --version 2>/dev/null)"
  echo "kafka_connect_runtime $(docker run --rm --entrypoint sh connect-debezium:3.2 -c 'ls /kafka/libs | grep -E "^connect-runtime-" | head -1' 2>/dev/null)"
  echo "debezium_postgres_connector $(docker run --rm --entrypoint sh connect-debezium:3.2 -c 'ls /kafka/connect/debezium-connector-postgres | grep -E "^debezium-connector-postgres-" | head -1' 2>/dev/null)"
  echo "debezium_image_tag quay.io/debezium/connect:3.2 (the tag is the DEBEZIUM version, 3.2; the Kafka Connect runtime is the connect-runtime jar above)"
  echo "jdbc_sink kafka-connect-jdbc-10.9.6 ; s3_sink confluentinc-kafka-connect-s3-12.1.11 (tools/connect.Dockerfile)"
  echo "tables $TABLES"
  # Whether destination batching was actually configured. Its own script so a
  # test can call it with a table of inputs: environment.txt used to print
  # `conduit_batch_delay 100ms` on runs where generate.sh emitted no
  # sdk.batch.* at all, which reads as a configured delay and as evidence that
  # arch-v2's destination-batching path was exercised. See
  # scripts/batching-provenance.sh.
  bash scripts/batching-provenance.sh "$CONDUIT_BATCH_SIZE" "$CONDUIT_BATCH_DELAY"
  echo "loader_slot_timeout ${LOADER_SLOT_TIMEOUT:-600s}"
  # Byte-cap arms: which commit and which patch (with its hash) each image was
  # built from, and the gauge values the arm must show. Published numbers come
  # only from unpatched builds (patch none).
  for spec in ${ACKBYTES_SPECS[@]+"${ACKBYTES_SPECS[@]}"}; do
    read -r img build patch cap flush <<<"$spec"
    ref=$ACKBYTES_CONTROL_REF; [ "$build" = impl ] && ref=$ACKBYTES_IMPL_REF
    if [ "$patch" = "-" ]; then
      phash=none
    else
      phash="patches/$patch.patch sha256=$( (sha256sum "patches/$patch.patch" 2>/dev/null || shasum -a 256 "patches/$patch.patch") | awk '{print $1}')"
    fi
    echo "ackbytes_image conduit-bench:$img build=$build ref=$ref patch=$phash expect_cap=$cap expect_flush_on_wait=$flush postgres_connector=$(git -C ../.. show "$ref:go.mod" 2>/dev/null | awk '$1=="github.com/conduitio/conduit-connector-postgres"{print $2}' || true) id=$(docker image inspect --format '{{.Id}}' "conduit-bench:$img" 2>/dev/null || echo unknown)"
  done
} > "$OUT/environment.txt"

# slot_list <base> — comma-separated replication slot names for TABLES tables,
# e.g. "conduit_slot_0,conduit_slot_1". Each CDC source creates one slot per
# table; the loader waits for all of them before writing.
slot_list() {
  local base=$1 out="" i
  for ((i = 0; i < TABLES; i++)); do
    out="${out}${out:+,}${base}_${i}"
  done
  echo "$out"
}

run() { # tool label
  local tool=$1 label=$2
  local dir="$OUT/$label"
  mkdir -p "$dir"
  cat /proc/loadavg > "$dir/load-before.txt" 2>/dev/null || uptime > "$dir/load-before.txt"
  # The loader waits for the arm's replication slot(s) before writing (the
  # slot-aware replacement for the old blind LOADER_DELAY): a Postgres-destination
  # arm's row count must reflect only post-slot steady-state changes, so the
  # loader polls pg_replication_slots and starts writing once every named slot
  # exists, bounded by LOADER_SLOT_TIMEOUT. The S3-/Kafka-destination arms use the
  # same snapshotMode=never source and get their slot(s) too, so the loader's
  # initial fill lands after the slot exists. The file-sink arms (and redpanda)
  # count events, not net rows, have no slot to wait for, and pass an empty list,
  # so the loader starts immediately — unchanged.
  local loader_slots=""
  # The loader-ceiling arm measures the HARNESS, not an arm: it runs flat out
  # (LOADER_RATE ignored) with no CDC pipeline attached, so its rate is the
  # maximum offered load this box can produce at this LOADER_WRITERS. Keeping
  # LOADER_WRITERS as given is the point — a ceiling measured with a different
  # writer count qualifies nothing (README.md, "The ceiling rule").
  local loader_unbounded=false
  if [ "$tool" = "loader-ceiling" ]; then
    loader_unbounded=true
  fi
  case "$tool" in
    conduit-pg|conduit-s3|conduit-pg-aa|conduit-s3-aa) loader_slots=$(slot_list conduit_slot) ;;
    connect-pg)                loader_slots=$(slot_list debezium_pg_slot) ;;
    connect-s3)                loader_slots=$(slot_list debezium_slot) ;;
    connect-kafka)             loader_slots=$(slot_list debezium_kafka_slot) ;;
    conduit-kafka|conduit-kafka-aa) loader_slots=$(slot_list conduit_kafka_slot) ;;
    # Multi-table arms: one source, so one slot whatever TABLES is. The file
    # arms (conduit-50t, connect-50t) wait for no slot, like conduit/connect.
    conduit-kafka-50t|conduit-kafka-50t-aa) loader_slots=conduit_kafka_mt_slot ;;
    connect-kafka-50t)         loader_slots=debezium_kafka_mt_slot ;;
    # Byte-cap arms: the source's slot AND ackbytes_load_gate, which bench.yml's
    # ackbytes-release-load hook creates only after the gauge check has passed.
    # So the gauges are checked before load starts, and a failed check means no
    # load at all. Both shapes wait, controls included, so every arm starts its
    # load the same way.
    ackbytes-kafka-*)          loader_slots=conduit_kafka_mt_slot,ackbytes_load_gate ;;
    ackbytes-*)                loader_slots=conduit_mt_slot,ackbytes_load_gate ;;
  esac
  # The byte-cap arm's image and the gauge values it must show (empty for the
  # `main` controls, which the gauge check does not run on; rule 4). Passed to
  # benchi like LOADER_SLOTS below, so they reach docker compose and nothing else.
  local ab_image="" ab_build="" ab_cap="" ab_flush="" ab_sources=""
  if [[ $tool == ackbytes-* ]]; then
    read -r ab_image ab_build _ ab_cap ab_flush <<<"$(ackbytes_spec "$tool")"
    ab_image="conduit-bench:$ab_image"
    if [ "$ab_build" = control ]; then
      ab_cap="" ab_flush=""
    else
      # One source per arm: both shapes run one multi-table pipeline.
      ab_sources=1
    fi
  fi
  # PROFILE=1: diagnostic run only (never used for a published rate) — the
  # Conduit process writes CPU and heap profiles on graceful shutdown.
  if [ "${PROFILE:-0}" = "1" ]; then
    mkdir -p "$dir/prof" && chmod 777 "$dir/prof"
    case "$dir" in /*) export PROF_DIR="$dir/prof" ;; *) export PROF_DIR="$PWD/$dir/prof" ;; esac
    export CONDUIT_EXTRA_ARGS="--dev.cpuprofile /prof/cpu.pprof --dev.memprofile /prof/mem.pprof ${PROFILE_EXTRA_ARGS:-}"
  fi
  # Resource sampling for the whole run (CPU/mem per container, instance CPU/IO).
  # Diagnostic only: the comparison number is the ground-truth count.
  ( while true; do
      docker stats --no-stream --format '{{.Name}},{{.CPUPerc}},{{.MemUsage}},{{.NetIO}},{{.BlockIO}}' 2>/dev/null | sed "s/^/$(date +%s),/"
      sleep 5
    done ) > "$dir/docker-stats.csv" 2>/dev/null &
  local sampler=$!
  # WAL pressure on the source database (wal.csv: WAL bytes/s from
  # pg_current_wal_lsn deltas, per-slot walsender pid/CPU ticks and flush lag).
  # Diagnostic AND admissibility input: the pipeline's ceiling may be the
  # source's WAL generation or its logical decoding rather than either CDC
  # system, and scripts/summarize.py says so instead of reporting a tie.
  bash scripts/sample-wal.sh "$dir" >/dev/null 2>&1 &
  local walsampler=$!
  # The loader's achieved rate and any UNDERRUN line are NOT captured here.
  # benchi already writes them, prefixed `cdcparity-loader |`, to
  # <round>/<pipeline>/infra_postgres.log — the compose project that defines the
  # loader is the `postgres` infrastructure entry in bench.yml, so benchi files
  # every one of its services' output under that one name:
  #
  #   cdcparity-loader | loader: offered=175000 ops/s writers=8 tables=1 ...
  #   cdcparity-loader | loader: 174800 ops/s (target 175000), total 874000
  #
  # A hand-rolled `docker logs` capture used to live here and wrote an empty
  # loader.log in all 152 rounds of every published AWS run, which then read as
  # "the loader-side admissibility check is missing from this data" when the
  # data was in benchi's file the whole time. It is the second capture in this
  # file to duplicate something benchi already records (the first streamed tool
  # containers that benchi writes to tool_<tool>.log, #3417). Read benchi's
  # output; do not re-capture it.
  if command -v vmstat >/dev/null 2>&1; then vmstat -t 5 > "$dir/vmstat.txt" 2>/dev/null & VMSTAT_PID=$!; fi
  if command -v iostat >/dev/null 2>&1; then iostat -x -t 5 > "$dir/iostat.txt" 2>/dev/null & IOSTAT_PID=$!; fi
  # Bounded: a stuck arm cannot hold the machine (each arm has its own
  # registration/warmup waits, so 900s is generous).
  LOADER_SLOTS="$loader_slots" LOADER_SLOT_TIMEOUT="${LOADER_SLOT_TIMEOUT:-600s}" \
    LOADER_RATE="${LOADER_RATE:-20000}" LOADER_UNBOUNDED="$loader_unbounded" \
    ACKBYTES_IMAGE="$ab_image" ACKBYTES_EXPECT_CAP="$ab_cap" \
    ACKBYTES_EXPECT_FLUSH="$ab_flush" ACKBYTES_EXPECT_SOURCES="$ab_sources" \
    with_tty timeout 900 "$BENCHI" -config "$CONFIG" -tool "$tool" -out "$dir" < /dev/null > /dev/null 2>&1 || {
      rc=$?
      # Fail loudly WITH the reason. benchi's stdout goes to /dev/null above and
      # benchi.log records only "container ... is dead (exit code: 2)", so an
      # exit code alone says nothing about why. benchi does write each tool
      # container's own stderr to <round>/<pipeline>/tool_<tool>.log, where a
      # start-time refusal prints its coded reason — nothing used to point at
      # that file. On 2026-11-28 that cost a 2.3h twelve-arm run: every Conduit
      # arm died on `code: api.token_required`, the reason was sitting in
      # tool_conduit.log, and the report said only `exited 1`.
      echo "run $dir exited $rc" >&2
      # Two greps, not one pattern: an ERROR line carries quoted fields BEFORE
      # error= (`level=ERROR msg="Error initializing" error="..."`), and a
      # single [^"]* between them cannot cross the quote in msg=. The one
      # pattern this replaced printed nothing for exactly that line, which is
      # how the reason stayed hidden a second time.
      grep -h 'level=ERROR' "$dir/benchi.log" 2>/dev/null | grep -oE 'error="[^"]*"' | tail -1 >&2 || true
      grep -hoE 'code: [a-z0-9_.]+' "$dir"/*/tool_*.log 2>/dev/null | sort -u | head -3 >&2 || true
    }
  kill "$sampler" "$walsampler" ${VMSTAT_PID:-} ${IOSTAT_PID:-} 2>/dev/null || true
  # sample-wal.sh and the loader-log tail each run a child (docker exec/logs);
  # kill the whole process group so no docker client is left behind between arms.
  pkill -P "$walsampler" 2>/dev/null || true
  wait "$sampler" "$walsampler" 2>/dev/null || true
  VMSTAT_PID=""; IOSTAT_PID=""
  cat /proc/loadavg > "$dir/load-after.txt" 2>/dev/null || uptime > "$dir/load-after.txt"
  local before after tsb tsa srcb srca key
  getv() { grep -o "$1=[0-9]*" "$dir/benchi.log" 2>/dev/null | grep -o '[0-9]*$' | tail -1 || true; }
  before=$(getv ROWS_BEFORE); after=$(getv ROWS_AFTER)
  tsb=$(getv TS_BEFORE_MS); tsa=$(getv TS_AFTER_MS)
  # Postgres-destination arms count NET live rows; every other arm counts
  # events. The loader-ceiling arm has no destination at all: its ROWS_* hooks
  # read the SOURCE event counter, so rows and src are the same instrument read
  # a moment apart and its "lag" is meaningless by construction.
  case "$tool" in conduit-pg|connect-pg|conduit-pg-aa) key=SRC_NET ;; *) key=SRC_EVENTS ;; esac
  srcb=$(getv ${key}_BEFORE); srca=$(getv ${key}_AFTER)
  if [ -n "${before:-}" ] && [ -n "${after:-}" ]; then
    echo "$label,$tool,$before,$after,$(( after - before )),${tsb:-NA},${tsa:-NA},${srcb:-NA},${srca:-NA}" >> "$OUT/runs.csv"
  else
    echo "$label,$tool,NA,NA,NA,NA,NA,NA,NA" >> "$OUT/runs.csv"
  fi
  # Byte-cap arms: the gauge check's verdict for this round, which
  # scripts/ackbytes-gate.py requires to be `pass` for every implementation
  # round it compares. `missing` means the check never printed one (the arm died
  # before it, or the hook did not run); the gate treats that as a failure too.
  if [[ $tool == ackbytes-* ]]; then
    local verdict=exempt
    if [ "$ab_build" != control ]; then
      verdict=$(grep -oE 'ACKBYTES_GAUGE_VERDICT=[a-z]+' "$dir/benchi.log" 2>/dev/null | tail -1 | cut -d= -f2 || true)
      verdict=${verdict:-missing}
    fi
    echo "$label,$tool,$verdict" >> "$OUT/ackbytes-gauge.csv"
    if [ "$verdict" != pass ] && [ "$verdict" != exempt ]; then
      echo "byte-cap gauge check for $label: $verdict; this round is void (see $dir/benchi.log)" >&2
      grep -hoE 'ACKBYTES_GAUGE_VERDICT=.*' "$dir/benchi.log" 2>/dev/null | tail -1 >&2 || true
    fi
  fi
}

# rows_* = destination ground truth; src_* = the source tables' cumulative
# change counters (events, or net rows for the pg arms) at the same instants,
# so lag = src - rows and elapsed = ts_after - ts_before (ms).
echo "label,tool,rows_before,rows_after,rows_delta,ts_before_ms,ts_after_ms,src_before,src_after" > "$OUT/runs.csv"
if [ ${#ACKBYTES_SPECS[@]} -gt 0 ]; then
  echo "label,tool,verdict" > "$OUT/ackbytes-gauge.csv"
fi

# Warmup round (discarded): brings up every arm once so the first real round
# is not the machine's first cold start.
for arm in "${ARMS[@]}"; do
  run "$arm" "warmup-$arm"
done

# Rotated order (Latin square): round r starts at arm (r-1) mod N, so drift
# across the session lands on every arm equally.
N=${#ARMS[@]}
for ((r = 1; r <= ROUNDS; r++)); do
  for k in $(seq 0 $((N - 1))); do
    arm=${ARMS[$(( (r - 1 + k) % N ))]}
    run "$arm" "r$r-$arm"
  done
done

echo "results in $OUT/runs.csv"
