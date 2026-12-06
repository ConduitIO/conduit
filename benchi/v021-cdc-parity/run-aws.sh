#!/usr/bin/env bash
# Runs the v0.21 CDC parity benchmark on a DEDICATED AWS instance.
#
#   benchi/v021-cdc-parity/run-aws.sh [ROUNDS] [ARM ...] [--keep]
#
#   ROUNDS   number of measured rounds (default 5, what the published runs used);
#            one warmup round is discarded first.
#   ARM ...  subset of arms: conduit conduit-aa connect conduit-pg connect-pg
#            conduit-s3 connect-s3 conduit-kafka connect-kafka (default: all twelve, every Conduit arm with an -aa twin). redpanda-connect is
#            NOT run by default — its postgres_cdc input is Redpanda Connect
#            ENTERPRISE, so a stock build refuses to start; see README.md.
#   --keep   keep the instance running after the run (default: destroy it).
#
# End to end:
#   1. cross-compile the loader for linux/amd64,
#   2. terraform-apply a fixed-size on-demand EC2 instance (c6i.2xlarge),
#   3. clone the conduit source onto the instance (the conduit arm builds its
#      image from the repo Dockerfile),
#   4. rsync this benchmark tree into conduit/benchi/,
#   5. run the same ./run.sh used locally,
#   6. rsync results back to ./results-aws/,
#   7. terraform-destroy (unless --keep).
#
# Requires: aws CLI + terraform + go (loader cross-compile), AWS creds.
#
# Env: every tunable run.sh reads is forwarded to it on the instance. The list is
# DERIVED from run.sh (see forward_env below), so a tunable added there cannot be
# silently dropped here. The ones you are most likely to set:
# TABLES (default 1; sweep 1, 2, 4; must be 50 for the -50t multi-table arms),
# CONDUIT_BATCH_SIZE (default "default" = no sdk.batch.* = shipped defaults; an
# integer is a TUNED run), CONDUIT_BATCH_DELAY (default 100ms), PG_DEST_URL_EXTRA
# (default empty), CONDUIT_ENGINE (classic|v2), CONDUIT_LOG_ARGS (empty = shipped
# info logging), CONDUIT_AVRO (default = shipped; false = TUNED), LOADER_RATE (default 20000), LOADER_WRITERS (default 1 — one connection caps
# the loader near 39.1k ops/s; raise it until the measured loader-ceiling clears 3x
# the fastest arm, and measure the ceiling in the same session), LOADER_SLOT_TIMEOUT (default
# 600s), RUN_LABEL, CONDUIT_REF (pin a commit SHA for a published result),
# ACKBYTES_CONTROL_REF / ACKBYTES_IMPL_REF (full SHAs, the byte-cap arms only;
# the instance fetches them by SHA, so a PR head works),
# SSH_KEY (default outside the repo), SSH_CIDR (default: this machine's /32).
set -euo pipefail
cd "$(dirname "$0")"

CONDUIT_REF="${CONDUIT_REF:-main}"   # conduit commit SHA/branch/tag to build the image from (pin a SHA for a result you will publish)
export TABLES=${TABLES:-1}
export CONDUIT_BATCH_SIZE=${CONDUIT_BATCH_SIZE:-default}   # default = shipped defaults; integer = TUNED
export PG_DEST_URL_EXTRA=${PG_DEST_URL_EXTRA:-}            # empty = shipped exec mode; non-empty = TUNED
export LOADER_RATE=${LOADER_RATE:-20000}
export RUN_LABEL=${RUN_LABEL:-shipped-defaults}
export CONDUIT_ENGINE=${CONDUIT_ENGINE:-classic}   # classic | v2 (--preview.pipeline-arch-v2)
export CONDUIT_LOG_ARGS=${CONDUIT_LOG_ARGS:-}      # empty = shipped info logging
export CONDUIT_AVRO=${CONDUIT_AVRO:-default}       # default = shipped withAvroSchema; false = TUNED
export CONDUIT_BATCH_DELAY=${CONDUIT_BATCH_DELAY:-100ms}
export LOADER_SLOT_TIMEOUT=${LOADER_SLOT_TIMEOUT:-600s}

KEEP=0
ARGS=()
while [ $# -gt 0 ]; do
  case "$1" in
    --keep) KEEP=1 ;;
    *) ARGS+=("$1") ;;
  esac
  shift
done
ROUNDS=${ARGS[0]:-5}
REST=("${ARGS[@]:1}")
if [ ${#REST[@]} -eq 0 ]; then REST=(conduit conduit-aa connect conduit-pg connect-pg conduit-s3 connect-s3 conduit-kafka connect-kafka); fi

# The throwaway key terraform generates. Keep it OUTSIDE the repo (override with
# SSH_KEY); .gitignore also excludes *.pem and .ssh/ as a backstop.
SSH_KEY=${SSH_KEY:-$HOME/.ssh/conduit-bench-$(terraform -chdir=terraform workspace show 2>/dev/null || echo default).pem}
# ServerAlive*: the benchmark ssh holds one connection open for the whole run
# (2h53m for thirteen arms over five rounds). Without keepalives a silent NAT
# or firewall timeout on an idle-looking channel ends the run with no output.
SSH_OPTS=(-i "$SSH_KEY" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null
          -o ServerAliveInterval=30 -o ServerAliveCountMax=10)

# 1. Cross-compile the loader (runs inside an alpine container → linux/amd64).
if [ -n "${DRY_RUN:-}" ]; then
  echo "==> skipping loader build (DRY_RUN)"
else
  echo "==> building loader for linux/amd64"
  (cd loader && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o loader-linux-amd64 .)
fi

# Tunables run.sh reads that are internal to one run and must NOT be forwarded:
# the benchi binary path, the results directory and the sampler PIDs are all
# properties of the machine the run happens on, not of the run.
# CONDUIT_GO_ENV and CONDUIT_ENGINE_ARGS are DERIVED by run.sh from
# CONDUIT_GOGC/CONDUIT_GOMEMLIMIT and CONDUIT_ENGINE, which are forwarded.
# Forwarding a derived value too would let a stale local one override the
# derivation on the remote. BENCH_DISK is set from terraform's output after
# apply; a local value would describe some other volume.
RUN_SH_INTERNAL=(BENCHI OUT IOSTAT_PID VMSTAT_PID CONDUIT_GO_ENV CONDUIT_ENGINE_ARGS BENCH_DISK)

# Build the env assignments for the remote run.sh by reading run.sh's own
# ${VAR:-default} references, so this script cannot forward a stale list.
#
# It did once: #3414 added LOADER_WRITERS to run.sh, this script kept forwarding
# a fixed list without it, and an AWS run would then have measured with one
# writer — the 39.1k cap — no matter what the caller asked for, which is the
# exact defect that made the earlier parity numbers inadmissible.
forward_env() {
  local v out=()
  while read -r v; do
    case " ${RUN_SH_INTERNAL[*]} " in *" $v "*) continue ;; esac
    [ -n "${!v+x}" ] || continue
    out+=("$v=$(printf '%q' "${!v}")")
  done < <(grep -ohE '\$\{[A-Z_]+:-' run.sh | sed -E 's/^\$\{//; s/:-$//' | sort -u)
  printf '%s' "${out[*]}"
}

REMOTE_ENV="$(forward_env)"

# CONDUIT_REF pins the CONDUIT IMAGE ONLY. The harness itself — run.sh,
# bench.yml, every compose file, the pipelines — comes from the LOCAL WORKING
# TREE, rsynced over the clone below. So a run launched from a branch that
# lacks a harness fix measures a harness that matches no commit, while
# environment.txt records the ref and looks authoritative.
#
# On 2026-11-28 that voided a 2.5-hour twelve-arm classic pass: CONDUIT_REF
# pinned a commit carrying the compose startup guards, the working tree was on
# a branch without them, and all 28 Conduit arms died on
# `code: api.token_required` with the instance's compose file showing no flags
# at a SHA that has them. The pre-existing `git_dirty_files_outside_benchi`
# counter could not catch it: it excludes `benchi`, which is precisely the tree
# that gets rsynced.
#
# So: refuse to launch when what is about to be rsynced differs from
# CONDUIT_REF, naming the files. HARNESS_MISMATCH_OK=1 overrides it for a
# deliberate experiment, and the override is recorded in environment.txt.
harness_diff() {
  # Paths under this directory that differ from CONDUIT_REF, or are uncommitted,
  # minus the ones rsync does not send.
  #
  # The filtering is one awk, not two greps, and that is load-bearing under this
  # script's `set -o pipefail`: grep exits 1 when NO line survives, which is
  # exactly the good path (a clean tree matching the ref produces no lines). The
  # pipeline then returned 1, the HARNESS_DIFF assignment below failed, and
  # `set -e` killed the script with no output at all -- so the guard blocked
  # every correct launch and said nothing. awk exits 0 on empty input, so
  # "nothing differs" is reported as an empty string instead of as a failure.
  # scripts/test-run-aws-forwarding.sh runs this path from a clean worktree.
  { git -C ../.. diff --name-only "$CONDUIT_REF" HEAD -- . 2>/dev/null || true
    git -C ../.. status --porcelain -- . 2>/dev/null | awk '{print $NF}' || true
  } | sed 's|^benchi/v021-cdc-parity/||' \
    | awk '!/^(terraform\/|results\/|results-aws\/|\.ssh\/|\.env)/ && !/\.(pem|key|tfstate.*)$/' \
    | sort -u
}
if git -C ../.. rev-parse --verify -q "$CONDUIT_REF^{commit}" >/dev/null 2>&1; then
  HARNESS_DIFF="$(cd . && harness_diff)"
else
  # A ref this clone cannot resolve (a remote branch not fetched) cannot be
  # compared. Fail closed: the whole point is that a mismatch is invisible.
  HARNESS_DIFF="(cannot resolve $CONDUIT_REF locally to compare)"
fi
if [ -n "$HARNESS_DIFF" ]; then
  if [ "${HARNESS_MISMATCH_OK:-0}" = "1" ]; then
    echo "==> WARNING: the harness tree differs from CONDUIT_REF=$CONDUIT_REF, continuing because HARNESS_MISMATCH_OK=1:" >&2
    printf '      %s\n' $HARNESS_DIFF >&2
  else
    {
      echo "refusing to run: the harness tree about to be rsynced differs from CONDUIT_REF=$CONDUIT_REF."
      echo "CONDUIT_REF pins the conduit IMAGE; these files come from the working tree, so the run"
      echo "would measure a harness that matches no commit. Differing or uncommitted paths:"
      printf '  %s\n' $HARNESS_DIFF
      echo "Fix: check out a tree that matches the ref (or set CONDUIT_REF to this tree's commit)."
      echo "Override for a deliberate experiment with HARNESS_MISMATCH_OK=1; it is recorded in environment.txt."
    } >&2
    exit 1
  fi
fi
export HARNESS_MISMATCH_OK="${HARNESS_MISMATCH_OK:-0}"
# forward_env derives only ${VAR:- references and ran before this verdict
# existed, and run.sh reads ${HARNESS_MISMATCH_OK-unset} without a colon so it
# can tell "not checked" from 0. Forward the verdict explicitly, or every AWS run
# records "harness_matches_conduit_ref unchecked" after the check passed.
REMOTE_ENV="$REMOTE_ENV HARNESS_MISMATCH_OK=$(printf '%q' "$HARNESS_MISMATCH_OK")"

# Byte-cap arms (README.md, "Byte-cap arms"): run.sh refuses a missing or
# abbreviated ACKBYTES_*_REF, a missing patch or a classic engine, but only on the
# instance. Refuse here too, before paying for one.
if ! bash scripts/ackbytes-arms.sh check "${REST[@]}"; then
  echo "refusing to provision: fix the byte-cap arm settings above" >&2
  exit 1
fi

# DRY_RUN prints what would run on the instance and provisions nothing. It is
# what scripts/test-run-aws-forwarding.sh asserts against.
if [ -n "${DRY_RUN:-}" ]; then
  echo "DRY_RUN rounds=$ROUNDS arms=${REST[*]}"
  echo "DRY_RUN conduit_ref=$CONDUIT_REF"
  echo "DRY_RUN remote: $REMOTE_ENV bash run.sh $ROUNDS ${REST[*]}"
  exit 0
fi

# 2. Provision. SSH is opened to this machine's /32 only (override with SSH_CIDR).
if [ -z "${SSH_CIDR:-}" ]; then
  SSH_CIDR="$(curl -fsS -m 5 https://checkip.amazonaws.com | tr -d '[:space:]')/32"
fi
export TF_VAR_ssh_cidr="$SSH_CIDR"
IP=""

# RUN_STARTED goes to 1 the moment the remote run.sh is invoked, so from that
# point on the instance holds measurements that exist nowhere else.
# RESULTS_COLLECTED goes to 1 only when a collection rsync has succeeded.
# scripts/should-destroy.sh turns the pair into the trap's decision; see its
# header for the pass this guard was written after losing.
RUN_STARTED=0
RESULTS_COLLECTED=0

cleanup() {
  local decision
  stop_mirror
  # `|| true` then a default: an unreadable decision must never delete. The
  # script exits 2 on a shape it cannot parse, and the fallback is "keep".
  decision=$(bash scripts/should-destroy.sh "$KEEP" "$RUN_STARTED" "$RESULTS_COLLECTED" 2>/dev/null || true)
  case "$decision" in destroy|keep) ;; *) decision=keep ;; esac

  if [ "$decision" = "destroy" ]; then
    echo "==> destroying instance"
    terraform -chdir=terraform destroy -auto-approve -input=false
    return
  fi

  if [ "$KEEP" = "1" ]; then
    echo "==> keeping instance (IP $IP); destroy with: terraform -chdir=terraform destroy -auto-approve"
    return
  fi

  # Fail closed. The run produced results and they are not on this machine, so
  # the instance stays up and the operator is told exactly how to fetch them.
  # An instance left running is a bill; a destroyed instance is a lost pass.
  echo "" >&2
  echo "REFUSING TO DESTROY: the benchmark ran but its results were not collected." >&2
  echo "The only copy is on the instance. Fetch them, then destroy it:" >&2
  echo "" >&2
  echo "  cd $(pwd)" >&2
  echo "  rsync -az -e 'ssh ${SSH_OPTS[*]}' 'ubuntu@$IP:~/conduit/benchi/v021-cdc-parity/results/' ./results-aws/" >&2
  echo "  terraform -chdir=terraform destroy -auto-approve" >&2
  echo "" >&2
  echo "The instance is still running and still costing money until you do." >&2
}
# Registered BEFORE apply so a failed or interrupted apply still destroys
# whatever it created; destroy on an empty state is a no-op. RUN_STARTED is
# still 0 at that point, so the fail-closed branch cannot strand an instance
# that never measured anything.
trap cleanup EXIT

# wait_for_sshd <seconds> — poll until sshd answers. Returns 1 on timeout
# instead of exiting, so the collection path can report and keep the instance
# rather than dying with the results still on it.
wait_for_sshd() {
  local budget=$1
  local deadline=$((SECONDS + budget))
  until ssh "${SSH_OPTS[@]}" -o ConnectTimeout=5 -o BatchMode=yes "ubuntu@$IP" true 2>/dev/null; do
    if [ "$SECONDS" -ge "$deadline" ]; then
      echo "sshd did not accept a connection within ${budget}s on $IP" >&2
      return 1
    fi
    sleep 5
  done
}

# collect_results — rsync the remote results tree to ./results-aws/.
#
# It RETRIES, because the single attempt this replaced is exactly what lost the
# 2026-11-29 pass: run.sh had finished all five rounds, one rsync could not
# reach sshd ("kex_exchange_identification: read: Operation timed out"), and
# the trap then destroyed the instance with every result on it. One transient
# network failure should not be able to delete three hours of measurement.
#
# Sets RESULTS_COLLECTED=1 on the first success, which is what permits the
# trap to destroy.
collect_results() {
  local attempts=${COLLECT_ATTEMPTS:-5}
  local backoff=15
  local attempt
  mkdir -p results-aws
  for attempt in $(seq 1 "$attempts"); do
    # Wait for sshd first: a box that is merely busy answers late, and letting
    # rsync fail fast against it is the failure that was actually observed.
    wait_for_sshd 300 || true
    if rsync -az --partial -e "ssh ${SSH_OPTS[*]}" \
        "ubuntu@$IP:~/conduit/benchi/v021-cdc-parity/results/" ./results-aws/; then
      RESULTS_COLLECTED=1
      return 0
    fi
    if [ "$attempt" -lt "$attempts" ]; then
      echo "collection attempt $attempt/$attempts failed; retrying in ${backoff}s" >&2
      sleep "$backoff"
      backoff=$((backoff * 2))
    fi
  done
  echo "collection failed after $attempts attempts" >&2
  return 1
}

# Mirror the results tree here every COLLECT_INTERVAL seconds WHILE the run is
# in flight, so a failure at the end costs the rounds since the last mirror
# instead of all of them. Deliberately quiet and non-fatal: this is a safety
# net, not the authoritative collection, and it must not affect the run's exit
# status or set RESULTS_COLLECTED.
#
# Cost to the measurement: a few hundred KB of CSV and logs every few minutes
# against a 32-vCPU box, which is orders of magnitude below round-to-round
# variance. Set COLLECT_INTERVAL=0 to disable it.
MIRROR_PID=""
start_mirror() {
  local interval=${COLLECT_INTERVAL:-180}
  [ "$interval" != "0" ] || return 0
  mkdir -p results-aws
  (
    while true; do
      sleep "$interval"
      rsync -az --partial -e "ssh ${SSH_OPTS[*]}" \
        "ubuntu@$IP:~/conduit/benchi/v021-cdc-parity/results/" ./results-aws/ >/dev/null 2>&1 || true
    done
  ) &
  MIRROR_PID=$!
}
stop_mirror() {
  [ -n "$MIRROR_PID" ] || return 0
  kill "$MIRROR_PID" 2>/dev/null || true
  wait "$MIRROR_PID" 2>/dev/null || true
  MIRROR_PID=""
}

echo "==> provisioning instance (terraform apply)"
terraform -chdir=terraform init -input=false >/dev/null
terraform -chdir=terraform apply -auto-approve -input=false

IP=$(terraform -chdir=terraform output -raw public_ip)
# The disk limit is part of the result: a file arm at the volume's throughput
# measures the disk. Record what was provisioned (run.sh writes it to
# environment.txt).
BENCH_DISK=$(terraform -chdir=terraform output -raw disk)
REMOTE_ENV="$REMOTE_ENV BENCH_DISK=$(printf '%q' "$BENCH_DISK")"
mkdir -p "$(dirname "$SSH_KEY")"
terraform -chdir=terraform output -raw private_key_pem > "$SSH_KEY"
chmod 600 "$SSH_KEY"
echo "==> instance ready at $IP"

# 2b. Wait for the instance to be usable. `terraform apply` returns when EC2
# reports the instance running, which is ~13 s after creation and well before
# sshd accepts a connection, let alone before cloud-init has installed Docker,
# Go and benchi. Without this wait the next step failed with
# "ssh: connect to host ... port 22: Connection refused" and the run was over
# before it started. Both waits fail closed: no run on a box that is not ready.
echo "==> waiting for sshd on $IP"
wait_for_sshd 300 || exit 1

echo "==> waiting for cloud-init (Docker, Go, benchi)"
if ! ssh "${SSH_OPTS[@]}" "ubuntu@$IP" "cloud-init status --wait"; then
  echo "cloud-init did not finish cleanly; its status and the tail of its log:" >&2
  ssh "${SSH_OPTS[@]}" "ubuntu@$IP" "cloud-init status --long; sudo tail -40 /var/log/cloud-init-output.log" >&2 || true
  exit 1
fi

# The tools the run needs, checked rather than assumed: a cloud-init that exits
# 0 with a half-installed box would otherwise fail later, inside a round, and
# look like a benchmark result.
ssh "${SSH_OPTS[@]}" "ubuntu@$IP" \
  'set -e; docker --version; go version; benchi --help >/dev/null; echo "instance tools ok"'

# 3. Clone the conduit source (the conduit arm builds its image from it).
echo "==> cloning conduit @ ${CONDUIT_REF} onto the instance"
ssh "${SSH_OPTS[@]}" "ubuntu@$IP" \
  "rm -rf ~/conduit && git clone -q https://github.com/ConduitIO/conduit.git ~/conduit && git -C ~/conduit checkout -q '${CONDUIT_REF}' && git -C ~/conduit rev-parse HEAD"

# 4. rsync this benchmark tree into conduit/benchi/.
#
echo "==> syncing benchmark tree into ~/conduit/benchi/v021-cdc-parity/"
ssh "${SSH_OPTS[@]}" "ubuntu@$IP" "mkdir -p ~/conduit/benchi"
rsync -az -e "ssh ${SSH_OPTS[*]}" \
  --exclude terraform --exclude results --exclude results-aws --exclude '*.pem' --exclude .ssh --exclude '*.tfstate*' --exclude .env \
  ./ "ubuntu@$IP:~/conduit/benchi/v021-cdc-parity/"

# 5. Put the linux loader in place and run.
echo "==> running benchmark (rounds=$ROUNDS arms=${REST[*]} tables=$TABLES batch=$CONDUIT_BATCH_SIZE writers=${LOADER_WRITERS:-1})"
# From here on the instance holds measurements that exist nowhere else, so the
# trap may no longer destroy it until they have been collected.
RUN_STARTED=1
start_mirror
run_rc=0
ssh "${SSH_OPTS[@]}" "ubuntu@$IP" \
  "cd ~/conduit/benchi/v021-cdc-parity && mv -f loader/loader-linux-amd64 loader/loader && chmod +x loader/loader && $REMOTE_ENV bash run.sh $ROUNDS ${REST[*]}" || run_rc=$?
stop_mirror

# 6. Collect results. This runs even when the run itself failed: a partial
# results tree is how a failed run gets diagnosed, and it is the only copy.
echo "==> collecting results to ./results-aws/"
if ! collect_results; then
  echo "the benchmark's results could not be collected; the instance is kept so they can be fetched by hand" >&2
  exit 1
fi

if [ "$run_rc" -ne 0 ]; then
  echo "the benchmark exited $run_rc; its partial results were collected to benchi/v021-cdc-parity/results-aws/" >&2
  exit "$run_rc"
fi

echo "==> done. results in benchi/v021-cdc-parity/results-aws/"
