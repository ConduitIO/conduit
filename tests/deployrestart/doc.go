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

// Package deployrestart is the real-binary regression test for
// docs/postmortems/20261204-deploy-pipeline-deletion-and-position-reset.md,
// bug A: every server restart deleted the pipelines `conduit pipelines deploy`
// had created, together with their connectors and stored source positions
// (invariants 2 and 3).
//
// The test builds the conduit binary from this tree, starts `conduit run` on a
// Badger store with an empty pipelines directory, deploys a file-to-file
// pipeline through the live API with `conduit pipelines deploy --apply --yes`,
// lets it deliver 100 records, stops the server with SIGTERM, appends 50 more
// input lines and starts the server again on the same store. It requires that
// the pipeline still exists, that no origin-unknown warning was swallowed, and
// that the output is exactly the 150 input lines in order: no loss, and no
// replay, which also proves the source resumed from its stored position.
//
// Set CONDUIT_DEPLOYRESTART_BIN to a prebuilt binary (for example one built
// from v0.22.0) to run the same scenario against it; the test is expected to
// FAIL on those binaries, which is how the bug was reproduced. It is not part
// of "make test" (it builds the binary and starts processes): run it with
//
//	go test ./tests/deployrestart/
//
// kafka_test.go repeats the scenario with a real Kafka source (a source that
// starts at the end, so a lost position is lost records) and adds the orphan
// case: a pipeline an older release provisioned from a file whose file was then
// removed must be kept but not resumed, and the dev-watcher case: a pipeline
// `conduit run --dev` created from a file must be deleted, not resumed, when its
// file is removed and the server restarts without --dev. Set CONDUIT_TEST_KAFKA to a broker
// address (for example localhost:59092) and, for the orphan test,
// CONDUIT_DEPLOYRESTART_OLD_BIN to a v0.22.0 binary.
//
// It is not wired into a CI workflow yet (Process maturity table in
// CLAUDE.md); the postmortem lists wiring it as an open action.
package deployrestart
