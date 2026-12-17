#!/usr/bin/env bash
# Copyright © 2026 Meroxa, Inc.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# check-build-vcs.sh BINARY COMMIT
#
# Fails unless BINARY carries Go's VCS stamp for COMMIT from an unmodified
# tree. GoReleaser runs it after every release build, so a release whose
# binaries cannot say which commit they were built from fails instead of
# shipping one that answers "unknown" (the v0.23.0 binaries were built from
# ./cmd/conduit/main.go, a file list, which Go never stamps).
set -euo pipefail

if [ "$#" -ne 2 ] || [ -z "$1" ] || [ -z "$2" ]; then
  echo "usage: $0 BINARY COMMIT" >&2
  exit 2
fi
bin=$1
want=$2

info=$(go version -m "$bin") || { echo "check-build-vcs: cannot read the build info of $bin" >&2; exit 1; }
setting() { printf '%s\n' "$info" | awk -v k="$1" '$1 == "build" { split($2, kv, "="); if (kv[1] == k) { print substr($2, length(k) + 2) } }'; }

revision=$(setting vcs.revision)
modified=$(setting vcs.modified)

if [ -z "$revision" ]; then
  echo "check-build-vcs: $bin has no vcs.revision; build the package (./cmd/conduit), not a .go file, from a git checkout" >&2
  exit 1
fi
if [ "$revision" != "$want" ]; then
  echo "check-build-vcs: $bin was built from $revision, not $want" >&2
  exit 1
fi
if [ "$modified" != "false" ]; then
  echo "check-build-vcs: $bin was built from a modified tree (vcs.modified=${modified:-unset})" >&2
  exit 1
fi
echo "check-build-vcs: $bin built from $revision"
