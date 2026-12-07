#!/usr/bin/env bash
# Decide the `tier1-review` commit status for ONE pull request and post it.
#
# Called by both paths in .github/workflows/tier1-review.yml: the per-PR job
# (a push, an edit or a verdict comment) and the backfill job (nightly, or
# `workflow_dispatch`). One script, so the two cannot drift into judging the
# same PR by different rules.
#
# The PR body, labels, comments and file list are fetched fresh from the API
# and handed to the gate as FILES, never on a command line: they are attacker-
# controlled text. CODEOWNERS and the module list come from the checkout, which
# is always the default branch, so a PR cannot edit the gate that judges it.
#
# Exit status is about whether a verdict could be reached and recorded, NOT
# about the verdict: a PR that fails the gate is posted as `failure` and this
# script exits 0. It exits 1 only when it could not decide or could not post,
# which is what makes the backfill's tally meaningful.
#
# Usage: tier1_status.sh PR_NUMBER
# Env:   GH_TOKEN, REPO, SIGNERS, REVIEWERS (optional); RUNNER_TEMP, GITHUB_STEP_SUMMARY,
#        GITHUB_SERVER_URL, GITHUB_RUN_ID when run by Actions.
set -uo pipefail

pr="${1:-}"
case "$pr" in
  "" | 0* | *[!0-9]*) echo "tier1-review: not a PR number: '$pr'" >&2; exit 1 ;;
esac

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
root="$(cd "$here/../.." && pwd)"
summary="${GITHUB_STEP_SUMMARY:-/dev/null}"
tmp="${RUNNER_TEMP:-/tmp}/tier1-review-$pr"
rm -rf "$tmp" && mkdir -p "$tmp" || exit 1

post_verdict() {
  local n="$1" sha state desc detail sep have verb
  sha=$(cat "$tmp/$n.sha")
  state=$(jq -r .state "$tmp/$n.json")
  desc=$(jq -r .description "$tmp/$n.json")
  detail=$(jq -r '.detail // .description' "$tmp/$n.json")
  # A changes-needed record also applies do-not-merge, which the gate rejects on
  # its own; an approve does not remove it (a human decides). Before the repost
  # check, so a label taken off by hand comes back on the next run even when the
  # verdict itself has not moved.
  #
  # The REST issues endpoint, not `gh pr edit --add-label`: that runs the GraphQL
  # `addLabelsToLabelable` mutation, which needs `pull-requests: write` on a PR,
  # and this workflow holds `issues: write` only, so the label was never applied
  # ("Resource not accessible by integration"). A failed label call is not
  # swallowed: the verdict is still posted below (it fails the PR on its own), and
  # the run exits 1 at the end, so the per-PR job goes red and the backfill counts
  # the PR undecided.
  if [ "$(jq -r .label "$tmp/$n.json")" = "true" ]; then
    # Creating a label that already exists fails; that is the normal case.
    gh label create do-not-merge --color B60205 --description "A review finding is open" -R "$REPO" >/dev/null 2>&1 || true
    if ! gh api -X POST "repos/$REPO/issues/$pr/labels" -f "labels[]=do-not-merge" >/dev/null; then
      label_failed=1
      echo "tier1-review #$pr: could not apply the do-not-merge label" | tee -a "$summary" >&2
    fi
  fi

  # Do not repost an identical verdict. The nightly backfill re-decides every open
  # PR, and a status history that gains a duplicate row a day buries the entries
  # that mean something. The unit separator keeps a description that contains the
  # separator character from matching across the boundary; a read failure leaves
  # `have` empty and falls through to posting, which is the safe direction.
  sep=$(printf '\037')
  have=$(gh api "repos/$REPO/commits/$sha/status" \
           --jq ".statuses[] | select(.context==\"tier1-review\") | .state + \"$sep\" + .description" \
           2>/dev/null | head -1)
  if [ "$have" = "$state$sep$desc" ]; then
    echo "tier1-review #$pr $sha $state unchanged: $detail" | tee -a "$summary" > "$tmp/line"
    return 0
  fi

  # `new` (the head had no verdict) and `changed` (it had a different one) are
  # reported apart, because they mean different things: the first is a PR the gate
  # had never reached, the second is a verdict that moved — a rules change, a
  # comment, or something else writing this context (#3400). Lumping them together
  # as "posted" made a disagreement look like routine backfill.
  verb=new
  [ -z "$have" ] || verb="changed (was ${have%%$sep*})"

  posted_sha=$sha; confirmed=0   # before the POST: a failed POST may still have applied
  gh api -X POST "repos/$REPO/statuses/$sha" \
    -f state="$state" -f context=tier1-review -f description="$desc" \
    -f target_url="${GITHUB_SERVER_URL:-https://github.com}/$REPO/actions/runs/${GITHUB_RUN_ID:-0}" \
    >/dev/null || return 1
  echo "tier1-review #$pr $sha $state $verb: $detail" | tee -a "$summary" > "$tmp/line"
}

# decide NAME: fetch the PR fresh and write its verdict to $tmp/NAME.json, its
# head sha to $tmp/NAME.sha. Returns 1 when no verdict could be reached.
# `|| return 1` on each fetch: a half-read PR must not be judged on what did
# arrive. An empty comment or file list is a legitimate answer; a failed call is
# not.
decide() {
  local n="$1" sha rc=0
  gh api "repos/$REPO/pulls/$pr" > "$tmp/$n-pr.json" || return 1
  gh api --paginate "repos/$REPO/issues/$pr/comments" --jq '.[]' | jq -s . > "$tmp/$n-comments.json" || return 1
  gh api --paginate "repos/$REPO/pulls/$pr/files" --jq '.[]' | jq -s . > "$tmp/$n-files.json" || return 1

  # The FULL sha, not an abbreviation, in the line this script prints: the
  # backfill reads it off that line and passes it to tier1_provenance.sh, which
  # looks the status history up by sha. A short sha there matched no history and
  # read as "nothing to verify" — a silent pass in the one place that would
  # notice a forged status (#3400).
  sha=$(jq -r '.head.sha // ""' "$tmp/$n-pr.json")
  if [ "${#sha}" -lt 7 ]; then
    echo "tier1-review #$pr: no head sha in the API response" | tee -a "$summary" >&2
    return 1
  fi
  printf '%s' "$sha" > "$tmp/$n.sha"

  # The script exits 1 for every verdict but success (it prints the verdict
  # first), so its exit status is captured rather than left to abort the step —
  # an unguarded one used to abort before the status was posted, and a failing
  # PR showed a red check with no description.
  python3 "$root/.github/scripts/tier1_review.py" "$tmp/$n-pr.json" "$tmp/$n-comments.json" \
    --signers "$SIGNERS" --reviewers "${REVIEWERS:-}" --files "$tmp/$n-files.json" \
    --codeowners "$root/.github/CODEOWNERS" \
    --tier1-modules "$root/.github/tier1-modules.txt" \
    > "$tmp/$n.json" || rc=$?
  # A script that crashed printed no verdict: fail closed with a reason, so the
  # PR carries an `error` status rather than none at all.
  if ! jq -e '(.state | type == "string") and (.description | type == "string")' "$tmp/$n.json" >/dev/null 2>&1; then
    jq -n --arg d "tier1_review.py produced no verdict (exit $rc)" \
      '{state: "error", description: $d, label: false}' > "$tmp/$n.json" || return 1
  fi
}

# key NAME: what two decisions must agree on to be "the same decision".
key() { printf '%s %s %s' "$(cat "$tmp/$1.sha")" "$(jq -r .state "$tmp/$1.json")" "$(jq -r .description "$tmp/$1.json")"; }

# RACE (the backfill and a per-PR run overlap, in different concurrency groups):
# a verdict comment that lands between this script's fetch and its POST would let
# the run holding the OLDER read leave `success` standing over the newer
# `failure`. A status has no compare-and-swap, so the defence is to POST, then
# re-decide from fresh reads and, if the decision moved, POST the new one and
# check again. What the code guarantees:
#   * the script returns 0 only after a fresh re-read AFTER its last POST agreed
#     with what it posted (`confirmed`). A comment that landed before that
#     re-read is therefore reflected; one that lands after it triggers its own
#     run, which decides from a state that includes it.
#   * a `success` can be visible between the POST and the re-read (one decide's
#     worth of API calls). It is not left standing: see the next point.
#   * ANY exit after a POST that was not confirmed (a failed re-read, the round
#     cap, a failed or half-applied POST, SIGTERM or SIGINT from a cancel)
#     replaces the status with `error` ("unconfirmed verdict; rerun") on the same
#     head, best effort. If that POST fails too, the last status is whatever was
#     posted, and the exit is non-zero so the backfill counts the PR undecided
#     and the nightly re-decides it.
# A cancelled run's `error` can land after the run that superseded it has
# posted; that is fail closed (the PR waits for the nightly or a comment), never
# fail open.
#
# There is no separate re-read BEFORE the POST: the post-POST re-read plus the
# `error` fallback already bound what a stale decision can do, and a pre-POST
# read costs three API calls per PR on a nightly that walks every open PR. The
# price is that a stale `success` may be visible for one decide, not that it can
# stand.
max_rounds=5
posted_sha="" confirmed=0 label_failed=0

# Every exit path passes through here (`exit` in the loop, a failed `decide`, a
# signal): set -e is not in use, so a trap is the one place that cannot be skipped.
finish() {
  local rc=$?
  trap - EXIT
  if [ -n "$posted_sha" ] && [ "$confirmed" != 1 ]; then
    gh api -X POST "repos/$REPO/statuses/$posted_sha" \
      -f state=error -f context=tier1-review -f description="unconfirmed verdict; rerun" \
      -f target_url="${GITHUB_SERVER_URL:-https://github.com}/$REPO/actions/runs/${GITHUB_RUN_ID:-0}" \
      >/dev/null 2>&1 || true
    echo "tier1-review #$pr $posted_sha: verdict not confirmed after posting; set error" | tee -a "$summary" >&2
    [ "$rc" -ne 0 ] || rc=1
  fi
  exit "$rc"
}
trap finish EXIT
trap 'exit 143' TERM
trap 'exit 130' INT

decide cur || exit 1
round=0
while :; do
  round=$((round + 1))
  if [ "$round" -gt "$max_rounds" ]; then
    echo "tier1-review #$pr: the verdict kept moving for $max_rounds rounds" | tee -a "$summary" >&2
    exit 1
  fi
  post_verdict cur || exit 1
  decide post || exit 1
  if [ "$(key cur)" = "$(key post)" ]; then
    confirmed=1
    break
  fi
  cp "$tmp/post.json" "$tmp/cur.json"; cp "$tmp/post.sha" "$tmp/cur.sha"
done
# One line, the last decision made: the backfill reads the head and the state off it.
cat "$tmp/line"
# The verdict is posted and confirmed, so this exit does not replace it with
# `error`; it only makes the missing label visible as a failed run.
if [ "$label_failed" = 1 ]; then
  echo "tier1-review #$pr: verdict posted, but the do-not-merge label was not applied" | tee -a "$summary" >&2
  exit 1
fi
exit 0
