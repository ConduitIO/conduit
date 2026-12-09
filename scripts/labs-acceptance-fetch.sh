#!/usr/bin/env bash
# Fetches, for every runnable entry of ConduitIO/labs-acceptance's manifest, the latest completed run of its own
# workflow on main and that run's matrix artifact, into OUTDIR:
#
#   OUTDIR/manifest.yaml                  the manifest at main's head (what `labscatalog publish -manifest` reads)
#   OUTDIR/runs.json                      one GitHub API run description per entry, each with manifest_sha256 added:
#                                         the sha256 of manifest.yaml read from git at that run's head_sha
#   OUTDIR/matrix-<name>/<run id>/matrix.json   the untrusted artifact of each of the entry's last runs
#
# Nothing here is trusted by itself: `labscatalog publish` binds each matrix to its run (internal/labscatalog.Bind)
# and refuses what does not bind. Needs gh (read access to the public repository) and jq.
#
# usage: scripts/labs-acceptance-fetch.sh OUTDIR [REPO]
set -euo pipefail

out="${1:?usage: labs-acceptance-fetch.sh OUTDIR [REPO]}"
repo="${2:-ConduitIO/labs-acceptance}"
mkdir -p "$out"

# Resolve the branch explicitly, once, to a sha, and use only the sha afterwards: a bare "main" is ambiguous
# when a tag of that name exists, and a tag on an unreviewed commit would compare "identical" to itself.
main_sha=$(gh api "repos/$repo/git/ref/heads/main" --jq .object.sha)
case "$main_sha" in [0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]*) ;; *) echo "cannot resolve refs/heads/main" >&2; exit 1;; esac
gh api -H 'Accept: application/vnd.github.raw+json' "repos/$repo/contents/manifest.yaml?ref=$main_sha" >"$out/manifest.yaml"

# Entries a workflow exists for: every workflow file entry-<name>.yml on main.
names=$(gh api "repos/$repo/contents/.github/workflows?ref=$main_sha" --jq '.[].name' | sed -n 's/^entry-\(.*\)\.yml$/\1/p' | sort)

# Scheduled runs are the evidence for "three consecutive non-pass nights"; manual (workflow_dispatch) runs count only as
# evidence of a pass, so anyone who can dispatch cannot add failing nights or push real ones out of the window. The two
# are fetched by their own limits: DelistAfter (3) plus one for a rerun, scheduled; one manual.
sched_runs=4
manual_runs=1

echo '[]' >"$out/runs.json"
declare -A manifest_sha_at=()
for name in $names; do
  # The last few completed scheduled or manual runs of this entry's workflow on main, newest first. --event is filtered
  # here, not only in Bind: a fork's pull request from a branch named main reports head_branch main, and would shadow
  # the scheduled runs in a list that is not filtered by event.
  ids=$( { gh run list -R "$repo" --workflow "entry-$name.yml" --branch main --event schedule --status completed --limit "$sched_runs" --json databaseId,createdAt
           gh run list -R "$repo" --workflow "entry-$name.yml" --branch main --event workflow_dispatch --status completed --limit "$manual_runs" --json databaseId,createdAt
         } | jq -rs 'add // [] | unique_by(.databaseId) | .[].databaseId')
  if [ -z "$ids" ]; then echo "entry-$name: no completed run on main" >&2; continue; fi
  for id in $ids; do
    run=$(gh api "repos/$repo/actions/runs/$id")
    head_sha=$(jq -r .head_sha <<<"$run")
    if [ -z "${manifest_sha_at[$head_sha]:-}" ]; then
      manifest_sha_at[$head_sha]=$(gh api -H 'Accept: application/vnd.github.raw+json' "repos/$repo/contents/manifest.yaml?ref=$head_sha" | shasum -a 256 | cut -d' ' -f1)
    fi
    # on_main: head_sha is reachable from refs/heads/main (compare head_sha...<sha of refs/heads/main> says the branch is
    # ahead or identical). A tag named main on an unreviewed commit has head_branch "main" too; reachability is what
    # proves it was reviewed.
    cmp=$(gh api "repos/$repo/compare/$head_sha...$main_sha" --jq .status 2>/dev/null || echo unknown)
    on_main=false
    if [ "$cmp" = identical ] || [ "$cmp" = ahead ]; then on_main=true; fi
    jq --argjson run "$(jq --arg m "${manifest_sha_at[$head_sha]}" --argjson om "$on_main" '{id,path,event,head_branch,head_sha,status,conclusion,html_url,created_at,head_repository:{full_name:.head_repository.full_name},manifest_sha256:$m,on_main:$om}' <<<"$run")" '. + [$run]' "$out/runs.json" >"$out/runs.json.tmp"
    mv "$out/runs.json.tmp" "$out/runs.json"
    gh run download "$id" -R "$repo" -n "matrix-$name" -D "$out/matrix-$name/$id" >/dev/null 2>&1 || echo "entry-$name: run $id has no matrix artifact" >&2
  done
done
echo "fetched $(jq length "$out/runs.json") runs from $repo@$main_sha into $out"
