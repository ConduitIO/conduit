#!/usr/bin/env bash
# The s3 arms' ground-truth hooks must REFUSE rather than report a count they
# cannot trust.
#
# The defect this guards: the hooks used to end
#
#   aws s3 cp --recursive s3://bench/ /tmp/s3dump --quiet 2>/dev/null || true
#   find /tmp/s3dump -type f -exec cat {} + | wc -l
#
# so a download that failed or stopped early printed a plausible SMALLER number
# and became rows_before/rows_after in runs.csv — the published rate. Nothing
# anywhere said the instrument had failed. That is the same defect class as
# #3427 (environment.txt claimed a batch delay the harness never set): output
# that looks like a measurement and is not.
#
# It did not fire in the 2026-11-30 runs — the s3 counts were consistent to
# 0.2% across rounds and scaled correctly with CONDUIT_AVRO — which is exactly
# why it needs a test rather than a reading.
#
# Every grep below runs on COMMENT-STRIPPED yaml. A grep a comment can satisfy
# is not a check: that happened twice on 2026-11-30, once in
# test-run-aws-forwarding.sh where the comment naming should-destroy.sh
# satisfied the check for calling it.
#
# Usage: scripts/test-s3-ground-truth-fail-closed.sh
set -euo pipefail
cd "$(dirname "$0")/.."

fails=0
fail() { echo "FAIL: $*" >&2; fails=$((fails + 1)); }

# Strip full-line and trailing comments, then keep only the s3 count hooks.
code=$(sed 's/#.*//' bench.yml)

has() { printf '%s\n' "$code" | grep -qE "$1"; }

# 1. The download's exit status must never be discarded.
if printf '%s\n' "$code" | grep -E 's3 cp --recursive s3://bench' | grep -q '|| true'; then
  fail "an s3 ground-truth download still ends '|| true', so a failed or partial copy is counted as ground truth"
fi

# 2. ...and must be branched on.
if ! has 'if ! aws .*s3 cp --recursive s3://bench'; then
  fail "no s3 ground-truth download branches on its own exit status"
fi

# 3. A refusal must be loud. A silent refusal is indistinguishable from zero
#    records delivered, which is a different finding entirely.
if ! has 'S3_GROUND_TRUTH_REFUSED'; then
  fail "a refusing s3 count prints no diagnostic; a silent refusal cannot be told from a dead arm"
fi

# 4. Exit status alone is not enough: `cp` can exit 0 having written fewer
#    objects than the bucket holds. The object counts must be compared.
if ! has 's3 ls --recursive s3://bench.* --summarize'; then
  fail "the s3 count does not cross-check the bucket's object count, so a short but successful copy is still reported"
fi

# 4b. ...and the measurement must actually be COMPARED. Checking only that
#     `s3 ls --summarize` appears is not enough: replacing the comparison with
#     `if false` left check 4 green, because the listing was still there and
#     merely unused. The comparison must be got < want (NOT equality -- the
#     bucket grows while the loader runs, so demanding equality refuses every
#     healthy round; that cost a pass on 2026-11-30).
if ! has '\[ "\$got" -lt "\$want" \]'; then
  fail "the s3 count measures the bucket but never compares it, or compares it for equality against a bucket that grows during the download"
fi
if printf '%s\n' "$code" | grep -qE '\[ "\$want" != "\$got" \]'; then
  fail "the s3 count compares bucket and download for EQUALITY; the bucket grows during the download, so this refuses every healthy round"
fi

# 5. BOTH hooks must refuse, not just one. A before-count that refuses and an
#    after-count that does not still yields a wrong delta.
refusals=$(printf '%s\n' "$code" | grep -c 'exit 1' || true)
if [ "$refusals" -lt 2 ]; then
  fail "expected both the before- and after-count s3 hooks to exit non-zero on refusal, found $refusals refusal site(s)"
fi

# 6. The s3 count must not be interpolated directly into the ROWS_* line: a
#    function whose failure is swallowed by $( ) prints 'ROWS_AFTER=' and the
#    hook exits 0, which is the defect wearing a different hat.
#
#    Scoped to the two s3 hooks on purpose. The file, pg, kafka and
#    loader-ceiling hooks have the SAME defect and are NOT fixed here — three
#    of them fail open to ZERO, which inflates a rate rather than deflating it,
#    and one of those is the loader-ceiling count that the whole ceiling rule
#    is computed from. Tracked separately; do not widen this check until they
#    are fixed, or it fails on code this PR deliberately did not touch.
s3_hooks=$(printf '%s\n' "$code" | awk '
  /- name: wait-and-count-before-s3/ {inside=1}
  /- name: count-after-s3/           {inside=1}
  /- name: / && !/-s3/               {if (inside) inside=0}
  inside {print}
')
for v in ROWS_BEFORE ROWS_AFTER; do
  if printf '%s\n' "$s3_hooks" | grep -qE "echo \"$v=\\\$\(count\)\""; then
    fail "$v in an s3 hook is interpolated from \$(count) directly, so a refusal is swallowed and the hook still exits 0"
  fi
done

# 6b. Both s3 hooks must be in the scoped region at all, or check 6 is vacuous.
for marker in 'ROWS_BEFORE=\$v' 'ROWS_AFTER=\$v'; do
  if ! printf '%s\n' "$s3_hooks" | grep -qE "$marker"; then
    fail "the scoped s3 region does not contain $marker; the scoping in check 6 has drifted and that check now proves nothing"
  fi
done

# 7. run.sh must still treat a missing count as NA rather than zero — the
#    refusal above is only fail-closed because of this.
run_code=$(sed 's/#.*//' run.sh)
# Match the whole field list, not a substring: a mutant that writes
# "0,0,0,NA,NA,NA,NA" still contains 'NA,NA,NA' and survived this check at
# first, which would have let a refused count be recorded as zero rows
# delivered — a dead arm, not a skipped round.
if ! printf '%s\n' "$run_code" | grep -qE '\$tool,NA,NA,NA,NA,NA,NA,NA'; then
  fail "run.sh no longer writes an all-NA row for a round with no ROWS_* value, so a refused count would become a real-looking row"
fi

if [ "$fails" -ne 0 ]; then
  echo "$fails check(s) failed" >&2
  exit 1
fi
echo "ok: both s3 ground-truth hooks refuse on a failed or short download, say so, and run.sh records the round as NA"
