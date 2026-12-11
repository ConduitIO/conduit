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

// Package labscatalog turns the results of the labs acceptance matrix
// (github.com/ConduitIO/labs-acceptance) into the published listing of labs
// connectors: docs/catalog/labs-acceptance.md and .json, the optional
// "conformance" evidence block for registry entries, the integrity-gap register
// (catalog/integrity-gaps.yaml) and the de-listing policy.
//
// The matrix runs third-party code in a separate, empty repository, so
// everything it produces is untrusted input here: it is decoded with size caps,
// every field this package uses is validated, strings are sanitized before they
// reach Markdown, and a result counts only after Bind has tied it to the one
// workflow run dedicated to its connector. This package executes nothing from a
// result and holds no secrets.
//
// # Invariants
//
//   - Only an outcome "pass" can be listed, and "pass" is never listed while a
//     row of the integrity-gap register for that connector is open (outcome
//     data-integrity-open). A row is closed only with a fix reference and a
//     named regression test, and a row can never be deleted or reclassified by
//     an edit (CheckGapEdit). A documented limitation is not a resolution
//     (CLAUDE.md, rules from the October 2026 incidents).
//   - Fail closed: a matrix that is malformed, stale, unbound, carries an
//     unknown publish blocker or disagrees with the manifest it names is not
//     listable, and the connector is shown with the reason.
//   - A listed connector is de-listed immediately when an integrity row opens,
//     and after three consecutive observations that are not "pass" otherwise
//     (Publish). The listed count may fall only through a de-listing record
//     (Ratchet), so automation can lower it and a hand edit cannot.
//   - Output is deterministic: the same inputs render the same bytes, and the
//     Markdown is rendered from the JSON, so the two cannot disagree.
//
// A pass says the connector can be written to and read from through the SDK
// interfaces one call at a time (acceptance suite v1). It says nothing about
// acks, crashes or ordering, and the page and the conformance block name the
// suite so nobody reads it as production safety.
package labscatalog
