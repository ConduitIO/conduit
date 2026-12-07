#!/usr/bin/env bash
# Asserts that run-aws.sh forwards every tunable run.sh reads to the remote run,
# and forwards none of the ones that are properties of the machine it runs on.
#
# This is the test that would have caught the LOADER_WRITERS defect: #3414 added
# LOADER_WRITERS to run.sh, run-aws.sh kept forwarding a fixed list that
# predated it, and an AWS run would have measured with one writer — the 39.1k
# loader cap — whatever the caller asked for. Since the cap is what made the
# earlier parity results inadmissible, the AWS path would have reproduced the
# exact defect the fix was for, silently.
#
# No AWS, no terraform, no network: run-aws.sh with DRY_RUN=1 prints the remote
# command and provisions nothing.
#
# Usage: scripts/test-run-aws-forwarding.sh
set -euo pipefail
cd "$(dirname "$0")/.."

fails=0
fail() { echo "FAIL: $*" >&2; fails=$((fails + 1)); }

# Every ${VAR:-default} run.sh reads, which is the same derivation run-aws.sh
# uses. Deliberately NOT a copy of a list: a hardcoded list here would drift the
# same way the one in run-aws.sh did.
tunables=$(grep -ohE '\$\{[A-Z_]+:-' run.sh | sed -E 's/^\$\{//; s/:-$//' | sort -u)

# Properties of the box, or values run.sh DERIVES from a tunable it was given.
# run-aws.sh must drop both kinds. Read out of run-aws.sh's own
# RUN_SH_INTERNAL rather than copied here: a second hardcoded list is how the
# forwarded list drifted in the first place (#3416).
internal=$(sed -n 's/^RUN_SH_INTERNAL=(\(.*\))$/\1/p' run-aws.sh)
[ -n "$internal" ] || { echo "FAIL: cannot read RUN_SH_INTERNAL out of run-aws.sh" >&2; exit 1; }

# Set every tunable to a recognisable value, including the internal ones, so the
# test can tell "forwarded" from "dropped" for each.
env_args=()
for v in $tunables; do
  env_args+=("$v=probe-$v")
done

out=$(env "${env_args[@]}" HARNESS_MISMATCH_OK=1 DRY_RUN=1 bash run-aws.sh 3 loader-ceiling)
remote=$(printf '%s\n' "$out" | sed -n 's/^DRY_RUN remote: //p')
[ -n "$remote" ] || { echo "FAIL: DRY_RUN printed no remote command" >&2; exit 1; }

for v in $tunables; do
  case " $internal " in
    *" $v "*)
      if printf '%s' "$remote" | grep -q "$v=probe-$v"; then
        fail "$v is internal to a run but was forwarded"
      fi
      continue
      ;;
  esac
  if ! printf '%s' "$remote" | grep -q "$v=probe-$v"; then
    fail "run.sh reads $v but run-aws.sh does not forward it"
  fi
done

# The specific regression, named so a future reader sees why this test exists.
if ! printf '%s' "$remote" | grep -q 'LOADER_WRITERS=probe-LOADER_WRITERS'; then
  fail "LOADER_WRITERS is not forwarded; an AWS run would silently use 1 writer"
fi

# An unset tunable must not be forwarded as an empty value: run.sh's own default
# should apply, so that "unset" and "set to empty" stay distinguishable.
bare=$(env -u LOADER_WRITERS HARNESS_MISMATCH_OK=1 DRY_RUN=1 bash run-aws.sh 3 loader-ceiling | sed -n 's/^DRY_RUN remote: //p')
if printf '%s' "$bare" | grep -q 'LOADER_WRITERS='; then
  fail "an unset LOADER_WRITERS was forwarded anyway, overriding run.sh's default"
fi

# The instance must be ready before the first functional ssh. `terraform apply`
# returns while sshd is still refusing connections, and the clone step then died
# with "Connection refused" before any round ran. A static order check, because
# the real thing needs an instance: the sshd wait and the cloud-init wait must
# both appear before the clone, and the sshd wait must fail closed rather than
# fall through after its deadline.
# `|| true`: under `set -o pipefail` a grep that matches nothing fails the
# assignment and `set -e` would end the test with no message at all.
clone_line=$(grep -n 'cloning conduit' run-aws.sh | head -1 | cut -d: -f1 || true)
sshd_line=$(grep -n 'waiting for sshd' run-aws.sh | head -1 | cut -d: -f1 || true)
init_line=$(grep -n 'waiting for cloud-init' run-aws.sh | head -1 | cut -d: -f1 || true)
[ -n "$clone_line" ] || fail "cannot find the clone step in run-aws.sh"
if [ -z "$sshd_line" ] || [ "$sshd_line" -ge "${clone_line:-0}" ]; then
  fail "run-aws.sh clones before waiting for sshd; the run dies on Connection refused"
fi
if [ -z "$init_line" ] || [ "$init_line" -ge "${clone_line:-0}" ]; then
  fail "run-aws.sh clones before waiting for cloud-init; Docker/Go/benchi may be missing"
fi
if ! grep -q 'did not accept a connection within' run-aws.sh; then
  fail "the sshd wait does not fail closed on timeout"
fi

# The harness-provenance guard. CONDUIT_REF pins the conduit IMAGE; run-aws.sh
# rsyncs the HARNESS from the working tree, so a run launched from a branch that
# lacks a harness fix measures a harness matching no commit while
# environment.txt records the ref and looks authoritative. On 2026-11-28 that
# voided a 2.5-hour twelve-arm pass: all 28 Conduit arms died on
# `code: api.token_required` because the pinned ref carried the compose startup
# guards and the working tree did not.
#
# Static checks, because the real thing needs a provisioned instance: the
# comparison must happen BEFORE the rsync, it must exit non-zero rather than
# warn, and the override must be an explicit opt-in that reaches
# environment.txt.
# `|| true` on each: a no-match grep under `set -o pipefail` would end this
# script with no message at all.
rsync_line=$(grep -n '^rsync -az' run-aws.sh | head -1 | cut -d: -f1 || true)
guard_line=$(grep -n 'refusing to run: the harness tree' run-aws.sh | head -1 | cut -d: -f1 || true)
[ -n "$rsync_line" ] || fail "cannot find the rsync step in run-aws.sh"
if [ -z "$guard_line" ]; then
  fail "run-aws.sh does not refuse a harness tree that differs from CONDUIT_REF; a run from the wrong branch measures a harness matching no commit"
elif [ "$guard_line" -ge "${rsync_line:-0}" ]; then
  fail "run-aws.sh checks the harness tree AFTER rsyncing it; the check must precede the sync"
fi
# The guard's OWN exit, not any exit in the file: the sshd readiness wait has
# one too, so `grep -q 'exit 1' run-aws.sh` would pass with the guard turned
# into a warning. Require an exit within 10 lines of the refusal message.
if [ -n "$guard_line" ]; then
  if ! sed -n "${guard_line},$((guard_line + 10))p" run-aws.sh | grep -qE '^\s*exit [1-9]'; then
    fail "the harness-provenance guard prints a refusal but does not exit non-zero; the run would continue with a mismatched harness"
  fi
fi
if ! grep -q 'HARNESS_MISMATCH_OK' run-aws.sh; then
  fail "run-aws.sh offers no deliberate override for the provenance guard"
fi
# The override must be recorded where the result is read, or a mismatched run
# cannot be told from a clean one afterwards.
if ! grep -q 'harness_matches_conduit_ref' run.sh; then
  fail "run.sh does not record harness_matches_conduit_ref in environment.txt, so a mismatched run is indistinguishable from a clean one"
fi
# 0 is non-empty, so a ${VAR:+...}/${VAR:-...} pair reports "no" on exactly the
# runs that are fine. That bug was written and caught once; pin it.
if grep -q 'HARNESS_MISMATCH_OK:+' run.sh; then
  fail "run.sh uses \${HARNESS_MISMATCH_OK:+...}, which fires for the value 0 that run-aws.sh exports on the GOOD path"
fi

# Live check, not only static: the guard runs before the DRY_RUN early exit, so
# a dry run reports a refusal rather than printing a command that would be
# refused. HEAD~50 is used as a ref that certainly differs from this tree; if
# the repository is shallower than that the check is skipped rather than
# reported as a pass it did not earn.
if git -C ../.. rev-parse --verify -q 'HEAD~50^{commit}' >/dev/null 2>&1; then
  if guard_out=$(CONDUIT_REF=HEAD~50 DRY_RUN=1 bash run-aws.sh 1 conduit 2>&1); then
    fail "run-aws.sh accepted CONDUIT_REF=HEAD~50 whose harness differs from this tree; it must refuse"
  elif ! printf '%s\n' "$guard_out" | grep -q 'refusing to run: the harness tree'; then
    fail "run-aws.sh refused a mismatched harness without saying why"
  elif ! printf '%s\n' "$guard_out" | grep -qE '^  [a-z].*\.(sh|yml|py)$'; then
    fail "the refusal does not name any differing file, so the operator cannot act on it"
  fi
  # And the override lets a deliberate experiment through.
  if ! ovr=$(HARNESS_MISMATCH_OK=1 CONDUIT_REF=HEAD~50 DRY_RUN=1 bash run-aws.sh 1 conduit 2>/dev/null); then
    fail "HARNESS_MISMATCH_OK=1 does not let a deliberately mismatched run proceed"
  elif ! printf '%s\n' "$ovr" | sed -n 's/^DRY_RUN remote: //p' | grep -qE '(^| )HARNESS_MISMATCH_OK=1( |$)'; then
    fail "a deliberately mismatched run does not forward HARNESS_MISMATCH_OK=1; environment.txt would not record the mismatch"
  fi
else
  echo "note: shallow clone, skipping the live provenance-guard check" >&2
fi

# THE GOOD PATH, which every check above missed. All of them either run the
# guard against a DELIBERATELY mismatched ref, or set HARNESS_MISMATCH_OK=1, so
# none of them ever saw a clean tree that matches CONDUIT_REF -- the only state
# a real launch is made from.
#
# In that state harness_diff produces no lines. Its filtering used to be two
# `grep -vE` stages, and grep exits 1 when NO line survives, so under
# run-aws.sh's own `set -o pipefail` the pipeline returned 1, the HARNESS_DIFF
# assignment failed, and `set -e` ended the script with no output whatsoever.
# The guard meant to protect a run blocked every correct launch silently, and
# every static check in this file passed while it did. (This file's own comment
# above warns about that grep behaviour -- for this script, not for the one
# under test.)
#
# A temporary worktree is how the clean state is obtained: the developer's own
# tree is usually dirty, which is precisely why the bug hid.
if git -C ../.. rev-parse --git-dir >/dev/null 2>&1; then
  wt=$(mktemp -d)
  rmwt() { git -C ../.. worktree remove --force "$wt" >/dev/null 2>&1 || rm -rf "$wt"; }
  if git -C ../.. worktree add -q --detach "$wt" HEAD >/dev/null 2>&1; then
    trap rmwt EXIT
    out=""
    rc=0
    out=$(cd "$wt/benchi/v021-cdc-parity" && DRY_RUN=1 CONDUIT_REF=HEAD bash run-aws.sh 1 loader-ceiling 2>&1) || rc=$?
    if [ "$rc" -ne 0 ]; then
      fail "run-aws.sh exited $rc from a CLEAN tree matching CONDUIT_REF, the state every real launch is made from; output was: ${out:-<nothing at all>}"
    elif ! printf '%s\n' "$out" | grep -q '^DRY_RUN remote: '; then
      fail "run-aws.sh produced no DRY_RUN plan from a clean tree matching CONDUIT_REF"
    fi
    # The verdict has to REACH the instance. run.sh records it in environment.txt
    # from ${HARNESS_MISMATCH_OK-unset} (no colon, so unset stays distinguishable
    # from 0), and forward_env only derives ${VAR:- references, so every AWS run
    # through pass L recorded "harness_matches_conduit_ref unchecked" while the
    # check had in fact passed.
    if ! printf '%s\n' "$out" | sed -n 's/^DRY_RUN remote: //p' | grep -qE '(^| )HARNESS_MISMATCH_OK=0( |$)'; then
      fail "run-aws.sh does not forward HARNESS_MISMATCH_OK=0 on the good path; environment.txt on the instance records the harness check as 'unchecked'"
    fi
    # And it must still refuse loudly when that same clean tree is dirtied.
    echo "# dirtied by test-run-aws-forwarding.sh" >> "$wt/benchi/v021-cdc-parity/run.sh"
    rc=0
    out=$(cd "$wt/benchi/v021-cdc-parity" && DRY_RUN=1 CONDUIT_REF=HEAD bash run-aws.sh 1 loader-ceiling 2>&1) || rc=$?
    if [ "$rc" -eq 0 ]; then
      fail "run-aws.sh accepted a tree with an uncommitted run.sh; the guard must refuse it"
    elif ! printf '%s\n' "$out" | grep -q 'refusing to run: the harness tree'; then
      fail "run-aws.sh refused a dirtied clean tree SILENTLY (no reason printed); a guard that exits without a message is indistinguishable from a crash"
    fi
    rmwt
    trap - EXIT
  else
    rm -rf "$wt"
    echo "note: could not create a worktree, skipping the clean-tree guard check" >&2
  fi
fi

# THE COLLECT-BEFORE-DESTROY GUARD. On 2026-11-29 a thirteen-arm five-round
# pass completed on the instance, run.sh printed its results line, and the
# collection rsync then failed to reach sshd. The EXIT trap destroyed the box
# with every result on it: 2h53m of measurement deleted one step after it was
# produced. The decision itself is unit-tested in test-should-destroy.sh; these
# checks pin that run-aws.sh actually uses it, and that the pieces around it
# cannot quietly revert.
# Every check below greps run-aws.sh with its COMMENTS STRIPPED. Written the
# obvious way, `grep -q 'should-destroy.sh' run-aws.sh` passed against a
# version whose trap decided on --keep alone, because the comment explaining
# the guard still named the script. A guard test that a comment can satisfy is
# not a guard test; this file's whole purpose is to not make that mistake.
aws_code=$(sed 's/#.*//' run-aws.sh)
code_has() { printf '%s\n' "$aws_code" | grep -qE "$1"; }

if ! code_has 'bash scripts/should-destroy\.sh .*KEEP.*RUN_STARTED.*RESULTS_COLLECTED'; then
  fail "run-aws.sh does not CALL scripts/should-destroy.sh with all three inputs; its EXIT trap decides on --keep alone and will destroy an instance whose results were never collected"
fi
if ! code_has 'REFUSING TO DESTROY'; then
  fail "run-aws.sh has no refusal message for the uncollected-results case; a trap that keeps the instance silently is indistinguishable from one that leaked it"
fi
# The refusal must tell the operator how to fetch the results by hand, or
# keeping the instance buys nothing.
if ! code_has 'rsync -az --partial -e'; then
  fail "run-aws.sh does not use a resumable (--partial) collection rsync"
fi
if ! code_has 'RESULTS_COLLECTED=1'; then
  fail "run-aws.sh never sets RESULTS_COLLECTED, so the destroy decision has no input"
fi
# A single attempt is what lost the pass. Require a retry budget around the
# collection, not just a lone rsync.
if ! code_has 'COLLECT_ATTEMPTS'; then
  fail "the collection rsync has no retry budget; one transient ssh failure must not be able to lose a run"
fi
# RUN_STARTED has to be raised BEFORE the benchmark is launched. Raised after,
# a run that dies mid-flight looks to the trap like a run that never started,
# and its partial results are destroyed.
started_line=$(grep -n '^RUN_STARTED=1' run-aws.sh | head -1 | cut -d: -f1 || true)
# The real launch, not the DRY_RUN plan line that also prints `bash run.sh`:
# match the one that moves the loader into place and captures run_rc.
runsh_line=$(grep -n 'loader/loader-linux-amd64 loader/loader' run-aws.sh | head -1 | cut -d: -f1 || true)
if [ -z "$started_line" ]; then
  fail "run-aws.sh never raises RUN_STARTED, so the trap cannot tell a measured instance from a bare one"
elif [ -n "$runsh_line" ] && [ "$started_line" -ge "$runsh_line" ]; then
  fail "run-aws.sh raises RUN_STARTED at line $started_line, AFTER launching run.sh at line $runsh_line; a run that dies mid-flight would have its partial results destroyed"
fi
# Collection must also happen when the run itself failed: a partial tree is how
# a failed run is diagnosed, and it is the only copy.
if ! code_has 'run_rc=\$\?'; then
  fail "run-aws.sh aborts on a failed benchmark instead of capturing its status and collecting the partial results first"
fi
# And the long benchmark ssh needs keepalives: it holds one connection for
# hours, and a silent idle timeout ends the run with no output at all.
if ! code_has 'ServerAliveInterval'; then
  fail "run-aws.sh does not set ServerAliveInterval; the multi-hour benchmark ssh can be dropped silently by a NAT or firewall timeout"
fi

# Functional: the decision script must exist and be runnable from run-aws.sh's
# own working directory, since that is how cleanup() invokes it.
if ! out=$(bash scripts/should-destroy.sh 0 1 0 2>&1); then
  fail "scripts/should-destroy.sh is not runnable from the harness root: $out"
elif [ "$out" != "keep" ]; then
  fail "scripts/should-destroy.sh says '$out' for a finished run with uncollected results; it must say 'keep'"
fi

if [ "$fails" -ne 0 ]; then
  echo "$fails check(s) failed" >&2
  exit 1
fi
echo "ok: run-aws.sh forwards all $(printf '%s\n' $tunables | wc -l | tr -d ' ') run.sh tunables except the $(printf '%s\n' $internal | wc -w | tr -d ' ') internal ones"
