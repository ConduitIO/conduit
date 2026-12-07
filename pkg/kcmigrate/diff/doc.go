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

// Package diff is the engine behind `conduit kc diff` and the kc_diff MCP
// tool. It compares two versions of Kafka Connect connector configs
// semantically (not as text) and, optionally, checks the schemas the new
// version will write against a Schema Registry.
//
// The design is docs/design-documents/20261012-migrate-kafka-connect.md
// ("kc diff") and 20261014-migrate-kafka-connect-mapping-and-harness.md
// ("kc diff additions"), narrowed to this implementation by
// docs/design-documents/20261203-kc-lint-and-diff.md.
//
// # Two jobs
//
// [Diff] compares configs: connectors are paired by name, keys are compared
// on the effective config (the last occurrence of a key wins, as in Kafka
// Connect), and each difference is classified identity, behavior, tuning or
// secret from the rule data's `diff:` field. It also re-runs kc lint on both
// sides and reports which findings the change introduced, resolved or left.
//
// [Check] does the registry part, on top of a [Result]: it derives the
// subjects each side writes, reports subject drift, and for candidate
// schemas the caller supplies asks the registry whether each is compatible
// with the subject's latest version at the level the registry holds. It is
// read-only (package registry) and is never reached from the MCP tool.
//
// # Invariants
//
//   - No secrets in output. A key is a secret when its rule says so, its name
//     does (kcmigrate.IsSecretKey), or either value looks like one (a URL
//     with userinfo, password=, secret= or token= inside a value). A secret
//     key's change is found by comparing SHA-256 digests and is reported as
//     "changed" with no value and no digest, so the output cannot be used to
//     confirm a guess.
//   - Fail closed on values. A value is printed only for a key on the
//     exact-name allowlist in printable.go and only when it matches that
//     key's own shape. Rule data, prefix rules and "known key" never make a
//     value printable.
//   - Unknown key names are never printed: a key is named only when the rule
//     data lists it by exact name (rules.Engine.ExactKey), else it is
//     "<unknown key #n>". Connector names, classes and parser errors are
//     shape-checked (package lint: DisplayName, ShownClass, ScrubError). Identity maps (pairing, renames, the
//     lint delta) use the real names, never what output shows.
//   - Over-report, never under-report. A key with no rule is classified
//     behavior, never tuning, so a missing classification cannot hide a
//     change from --fail-on behavior.
//   - Unreachable is never a pass. A registry that cannot be reached fails
//     the command with a coded error; it never yields "compatible".
//   - Deterministic: connectors in new-side input order (removed ones after),
//     keys sorted; no map order, clock or host reaches output.
package diff
