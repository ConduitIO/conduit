#!/usr/bin/env bash
# Decides whether run-aws.sh's EXIT trap may destroy the instance.
#
# This exists as its own script because getting it wrong destroys measurements
# that cost hours. On 2026-11-29 a thirteen-arm, five-round pass completed on
# the instance, run.sh printed its results line, and the collection rsync then
# failed to reach sshd:
#
#   ==> collecting results to ./results-aws/
#   kex_exchange_identification: read: Operation timed out
#   banner exchange: Connection to 52.53.154.111 port 22: Operation timed out
#   rsync(91851): error: unexpected end of file
#   ==> destroying instance
#
# The trap destroyed the box with every result still on it. 2h53m of
# measurement, deleted one step after it was produced, by the cleanup path
# meant to stop the instance from being left running. Same shape as the
# provenance guard that killed every launch silently that morning: a mechanism
# that destroys the thing it exists to protect.
#
# So the rule is fail closed, in the postmortem's sense: where the script
# cannot tell that the results are safe, it does NOT destroy. An instance left
# running costs money and is visible in the console; a destroyed instance costs
# the whole pass and is not recoverable at any price.
#
# Usage: should-destroy.sh <keep> <run_started> <results_collected>
#   keep              1 when --keep was passed
#   run_started       1 once the remote run.sh has been invoked
#   results_collected 1 once the collection rsync has succeeded
#
# Prints "destroy" or "keep" and exits 0. Any other argument shape exits 2,
# which run-aws.sh treats as "keep" — an unreadable decision is not a licence
# to delete.
set -euo pipefail

if [ "$#" -ne 3 ]; then
  echo "usage: should-destroy.sh <keep> <run_started> <results_collected>" >&2
  exit 2
fi

for a in "$@"; do
  case "$a" in
    0|1) ;;
    *) echo "should-destroy.sh: arguments must be 0 or 1 (got '$a')" >&2; exit 2 ;;
  esac
done

keep=$1
run_started=$2
results_collected=$3

# --keep is the operator asking for the box to stay. Nothing overrides it.
if [ "$keep" = "1" ]; then
  echo keep
  exit 0
fi

# Nothing was measured yet, so there is nothing on the box worth keeping: a
# failed terraform apply, a provenance refusal, a cloud-init that did not come
# up. Destroying here is the whole point of registering the trap before apply.
if [ "$run_started" = "0" ]; then
  echo destroy
  exit 0
fi

# A run happened. The box may only be destroyed once its results are known to
# be on this machine.
if [ "$results_collected" = "1" ]; then
  echo destroy
else
  echo keep
fi
