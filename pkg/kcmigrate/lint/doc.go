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

// Package lint is the engine behind `conduit kc lint` and the kc_lint MCP
// tool: an offline check of Kafka Connect connector configs (and, optionally,
// a worker properties file) that needs no Conduit runtime and writes
// nothing. It is useful to teams that never migrate.
//
// The design is docs/design-documents/20261012-migrate-kafka-connect.md
// ("kc lint") and 20261014-migrate-kafka-connect-mapping-and-harness.md
// ("kc lint additions", which specifies KIP-1188), narrowed to this
// implementation by docs/design-documents/20261203-kc-lint-and-diff.md.
//
// # Core types
//
//   - [Request] is the input: connector configs and an optional worker file,
//     by content, so the CLI and the MCP tool share [Lint].
//   - [Finding] is one located finding: rule code, severity, message, the
//     config path and origin of the key, and a suggested fix.
//   - [Result] is the `result` of the CLI's --json envelope.
//   - [Rules] lists every rule with its default severity.
//
// # Invariants
//
//   - No secrets in output. Findings name keys and origins, never values.
//     Where a value matters to the message (an override key's name, a policy
//     name) it is a config key or an enum, never a user value; the one
//     user-supplied string that reaches a message is a worker's override
//     policy class name, and only when it is not one of the four built-in
//     policies.
//   - Unknown key names are never printed. A key is named only when the rule
//     data lists it by exact name for the connector's class (or the worker
//     or shared rules), or is an override of a standard Kafka client config;
//     every other key is "<unknown key #n>" with its file and line.
//   - Determinism. Findings are ordered by connector (input order), then key
//     origin, then rule code; no map order, clock or host reaches output.
//   - Parsing is the migration's parsing: [kcmigrate.ParseConnectors] and
//     [kcmigrate.ParseWorker], so lint and migrate cannot disagree about
//     what a key is, and rules that depend on "what is a known key" read the
//     same rule data (package rules).
//   - A rule that cannot be evaluated says so. A connector whose class has
//     no rule file gets kc.lint.class_unchecked instead of silence, because
//     "no unknown_key finding" would otherwise read as "all keys known".
package lint
