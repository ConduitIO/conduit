// Copyright © 2026 Meroxa, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package deployposition is the real-binary regression test for bug B of
// docs/postmortems/20261204-deploy-pipeline-deletion-and-position-reset.md:
// `conduit pipelines deploy --apply` / `apply` silently deleted a source
// connector's stored position (invariants 2 and 3).
//
// It builds the conduit binary from this tree, runs `conduit run`, deploys a
// file-to-file pipeline through the live API and drives the scenarios of the
// bug: a renamed source connector (refused without --allow-position-reset,
// position intact, the plan naming the drop in text and --json), and this
// tree's CLI against an older server (refused with
// provisioning.server_too_old). Set CONDUIT_DEPLOYPOSITION_BIN to test a
// prebuilt binary instead, and CONDUIT_DEPLOYPOSITION_OLD_BIN to a v0.22.0
// binary to run the older-server test. Not part of "make test"; not wired into
// CI yet (see the postmortem's actions).
package deployposition
