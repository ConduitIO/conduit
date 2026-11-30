#!/usr/bin/env bash
# Tests scripts/go-env.sh, the Go-runtime knob seam for the Conduit arms.
#
# The defect class this guards is not a wrong number but a MISLABELLED run: the
# Go runtime silently ignores a GOGC it cannot parse and uses 100, and silently
# ignores a GOMEMLIMIT without a valid suffix. A harness that passed those
# through would publish a file labelled tuned whose numbers are the default's.
# That is #3427 again (environment.txt said a batch delay was configured when
# the harness set nothing), so the seam must refuse, and the provenance line
# must only ever claim TUNED when something was actually applied.
#
# Usage: scripts/test-go-env.sh
set -euo pipefail
cd "$(dirname "$0")/.."

fails=0
fail() { echo "FAIL: $*" >&2; fails=$((fails + 1)); }

# want_assignments <expected> <gogc> <gomemlimit> <why>
want_assignments() {
  local expected=$1 gogc=$2 lim=$3 why=$4 got rc=0
  got=$(CONDUIT_GOGC="$gogc" CONDUIT_GOMEMLIMIT="$lim" bash scripts/go-env.sh assignments) || rc=$?
  if [ "$rc" -ne 0 ]; then
    fail "GOGC='$gogc' GOMEMLIMIT='$lim' was refused; expected '$expected' ($why)"
  elif [ "$got" != "$expected" ]; then
    fail "GOGC='$gogc' GOMEMLIMIT='$lim' gave '$got', expected '$expected' ($why)"
  fi
}

# reject <gogc> <gomemlimit> <why>
reject() {
  local gogc=$1 lim=$2 why=$3 out rc=0
  out=$(CONDUIT_GOGC="$gogc" CONDUIT_GOMEMLIMIT="$lim" bash scripts/go-env.sh assignments 2>&1) || rc=$?
  if [ "$rc" -eq 0 ]; then
    fail "GOGC='$gogc' GOMEMLIMIT='$lim' was ACCEPTED (gave '$out'); the Go runtime would ignore it and run the default while the result claims otherwise ($why)"
  elif [ -z "$out" ]; then
    fail "GOGC='$gogc' GOMEMLIMIT='$lim' was refused SILENTLY; a refusal with no message is indistinguishable from a crash"
  fi
}

# THE DEFAULT. Nothing set means nothing emitted: the container must not get a
# GOGC at all, because "set to 100" and "unset" are different provenance even
# when they behave alike today.
want_assignments ""                        ""    ""      "the shipped default sets neither variable"
want_assignments "GOGC=400"                "400" ""      "GOGC alone"
want_assignments "GOMEMLIMIT=4GiB"         ""    "4GiB"  "GOMEMLIMIT alone"
want_assignments "GOGC=400 GOMEMLIMIT=4GiB" "400" "4GiB" "both, in a stable order"
want_assignments "GOGC=off"                "off" ""      "'off' is the documented way to disable the GC pacer"
want_assignments "GOMEMLIMIT=1073741824"   ""    "1073741824" "a bare byte count is valid"
want_assignments "GOMEMLIMIT=512MiB"       ""    "512MiB" "MiB suffix"

# Values the Go runtime would IGNORE. Each one must refuse.
reject "4OO"  ""      "letter O instead of zero - the classic typo"
reject "0"    ""      "GOGC=0 is not a valid percentage"
reject "-1"   ""      "negative"
reject "abc"  ""      "not a number"
reject "100 " ""      "trailing space"
reject "OFF"  ""      "the runtime matches 'off' case-sensitively"
reject ""     "4gb"   "lower-case gb is not a suffix the runtime accepts"
reject ""     "4G"    "G alone is not a suffix the runtime accepts"
reject ""     "4 GiB" "a space inside the value"
reject ""     "GiB"   "a suffix with no number"
reject ""     "abc"   "not a byte count"

# THE PROVENANCE LINE. It must never claim TUNED for a run that set nothing,
# and must name what it applied when it did.
line=$(bash scripts/go-env.sh provenance)
case "$line" in
  conduit_go_env*) ;;
  *) fail "the provenance line does not start with the conduit_go_env key (got '$line')" ;;
esac
if printf '%s' "$line" | grep -qi 'tuned'; then
  fail "the shipped default's provenance line claims TUNED: '$line'"
fi
if ! printf '%s' "$line" | grep -q 'not set'; then
  fail "the shipped default's provenance line does not say the variables are unset: '$line'"
fi

tuned=$(CONDUIT_GOGC=400 CONDUIT_GOMEMLIMIT=4GiB bash scripts/go-env.sh provenance)
if ! printf '%s' "$tuned" | grep -q 'TUNED'; then
  fail "a tuned run's provenance line does not say TUNED: '$tuned'"
fi
for want in 'GOGC=400' 'GOMEMLIMIT=4GiB'; do
  if ! printf '%s' "$tuned" | grep -q "$want"; then
    fail "a tuned run's provenance line does not name $want: '$tuned'"
  fi
done

# A bad subcommand must not quietly behave like one of the good ones.
if out=$(bash scripts/go-env.sh 2>&1); then
  fail "go-env.sh with no subcommand succeeded (printed '$out')"
fi
if out=$(bash scripts/go-env.sh assignment 2>&1); then
  fail "go-env.sh accepted the misspelled subcommand 'assignment' (printed '$out')"
fi

# EVERY Conduit arm must thread the assignments, or a new arm added later runs
# with the default while the results file says the whole run was tuned.
shopt -s nullglob
composes=(tools/compose-conduit*.yml)
[ "${#composes[@]}" -ge 8 ] || fail "expected at least 8 Conduit compose files, found ${#composes[@]}"
for f in "${composes[@]}"; do
  if ! grep -q 'CONDUIT_GO_ENV' "$f"; then
    fail "$f does not thread \${CONDUIT_GO_ENV:-} into its command; this arm would ignore the Go knobs while the run is labelled tuned"
  fi
  # It has to be a prefix of the exec, not an environment: entry further down —
  # the assignments must apply to the conduit process itself.
  if ! grep -q 'CONDUIT_GO_ENV:-} exec /app/conduit run' "$f"; then
    fail "$f threads CONDUIT_GO_ENV but not as a prefix of 'exec /app/conduit run', so it may not reach the process"
  fi
done

# run.sh must use the seam for BOTH the assignments and the provenance line.
# Comments stripped first: a grep that a comment can satisfy is not a check
# (learned in test-run-aws-forwarding.sh, where exactly that happened).
run_code=$(sed 's/#.*//' run.sh)
if ! printf '%s\n' "$run_code" | grep -q 'go-env.sh assignments'; then
  fail "run.sh does not get CONDUIT_GO_ENV from scripts/go-env.sh, so a bad value is not validated"
fi
if ! printf '%s\n' "$run_code" | grep -q 'go-env.sh provenance'; then
  fail "run.sh does not get the conduit_go_env line from scripts/go-env.sh, so the label and what it labels can drift"
fi
# And run-aws.sh must forward the inputs while NOT forwarding the derived value.
aws_code=$(sed 's/#.*//' run-aws.sh)
if ! printf '%s\n' "$aws_code" | grep -q 'RUN_SH_INTERNAL=.*CONDUIT_GO_ENV'; then
  fail "run-aws.sh does not list CONDUIT_GO_ENV as internal; a stale local value would override the remote derivation"
fi

if [ "$fails" -ne 0 ]; then
  echo "$fails check(s) failed" >&2
  exit 1
fi
echo "ok: go-env.sh emits nothing at the shipped default, refuses every value the Go runtime would silently ignore, labels a tuned run with what it applied, and all ${#composes[@]} Conduit arms thread it"
