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

// Package preflight holds the offset-independent checks of the Debezium
// Postgres cutover that need only the connector's Kafka Connect config.
//
// They run before Debezium is stopped (`conduit migrate kafka-connect
// --import-offset --dry-run` reports them, `--cutover` refuses on them) and
// are the same predicates `conduit kc lint --for-cutover` uses, so the two
// cannot disagree.
//
// # Invariants
//
// Invariant 3: a refusal here exists because the setting can make a restarted
// Debezium, or the import, skip changes that nobody delivered. Refusals are
// never accepted by --accept-gaps. The findings that only warn
// (CodeLossySourceConfig) describe changes Debezium itself dropped under its
// own configuration, which the import cannot recover.
//
// The checks read the effective config: the last occurrence of a key wins, as
// in Kafka Connect. Values are compared and never printed.
package preflight
