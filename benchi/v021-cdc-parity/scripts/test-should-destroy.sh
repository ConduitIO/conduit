#!/usr/bin/env bash
# Truth table for scripts/should-destroy.sh, the decision that cost a
# 2h53m thirteen-arm pass on 2026-11-29 when it did not exist and the EXIT
# trap destroyed the instance after the collection rsync failed.
#
# The case that matters is the last one: a run that finished with results NOT
# collected must leave the instance alive. Everything else is there so a future
# edit cannot make "keep" unconditional and call it safety — an instance that
# is never destroyed is a standing bill.
#
# Usage: scripts/test-should-destroy.sh
set -euo pipefail
cd "$(dirname "$0")/.."

fails=0
fail() { echo "FAIL: $*" >&2; fails=$((fails + 1)); }

# want <expected> <keep> <run_started> <results_collected> <why>
want() {
  local expected=$1 keep=$2 started=$3 collected=$4 why=$5 got rc=0
  got=$(bash scripts/should-destroy.sh "$keep" "$started" "$collected" 2>/dev/null) || rc=$?
  if [ "$rc" -ne 0 ]; then
    fail "keep=$keep started=$started collected=$collected exited $rc; expected '$expected' ($why)"
    return
  fi
  if [ "$got" != "$expected" ]; then
    fail "keep=$keep started=$started collected=$collected gave '$got', expected '$expected' ($why)"
  fi
}

# --keep always wins: the operator asked for the box.
want keep 1 0 0 "--keep before the run started"
want keep 1 1 0 "--keep after a run whose results were not collected"
want keep 1 1 1 "--keep after a complete run"

# Nothing measured yet: destroy, which is why the trap is registered before
# terraform apply in the first place.
want destroy 0 0 0 "failed apply / provenance refusal / cloud-init failure"

# A finished run with its results safely on this machine.
want destroy 0 1 1 "run finished and results collected"

# THE REGRESSION. run.sh completed, the collection rsync did not. The results
# exist only on the instance, so destroying it deletes them.
want keep 0 1 0 "run finished but results were NOT collected"

# An unreadable decision is not a licence to delete: a bad argument shape must
# exit non-zero so run-aws.sh's `|| echo keep` fallback takes over, never
# print "destroy".
for bad in "" "1" "1 1" "1 1 1 1" "2 0 0" "0 x 0" "0 0 yes"; do
  # shellcheck disable=SC2086
  out=$(bash scripts/should-destroy.sh $bad 2>/dev/null) && {
    fail "should-destroy.sh accepted the argument shape '$bad' (printed '$out'); it must exit non-zero"
    continue
  }
  if [ "$out" = "destroy" ]; then
    fail "should-destroy.sh printed 'destroy' for the invalid argument shape '$bad'"
  fi
done

if [ "$fails" -ne 0 ]; then
  echo "$fails check(s) failed" >&2
  exit 1
fi
echo "ok: should-destroy.sh keeps the instance exactly when a finished run's results are not yet collected"
