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

// Package kcrest serves the subset of the Kafka Connect REST API that the
// Kafka Connect Terraform provider, Kafka UI and the Strimzi operator call,
// so those tools keep working when the runtime behind them is Conduit. The
// design is docs/design-documents/20261203-kafka-connect-rest-api-compatibility.md;
// where this package and that document differ, the document is wrong or this
// package is a bug.
//
// The listener is a control-plane adapter on its own port. It translates a
// Connect request into calls on the orchestrator and keeps one record per
// connector in the Conduit database. It adds nothing to the data path and
// changes no ack, position or checkpoint code.
//
// # Core types
//
//   - [Server] is the HTTP handler: routing, authentication, the Connect
//     error envelope and the read endpoints.
//   - [Store] holds the [Record] of every connector under the key prefix
//     kcrest/v1/. The record, not the engine, is the source of truth for the
//     config a client sent and for the state it asked for.
//
// # Invariants
//
//   - A config is returned exactly as it was sent, plus its name. Strimzi
//     compares what it sent with what it reads and rewrites the connector on
//     every reconcile if the two differ. The translated pipeline is a
//     separate thing and never reaches a response.
//   - Nothing is accepted and run as something else. A request whose
//     translation cannot be exact is refused with a coded error.
//   - Nothing here deletes a pipeline that holds a position unless the caller
//     says so in so many words (see the design's DELETE section).
//   - Every refusal carries a stable conduit_code beside Connect's own
//     error_code and message.
//   - The listener never serves the network without a token: a non-loopback
//     address is refused at startup ([ValidateBind]).
//
// # Relationship to neighbors
//
// pkg/kcmigrate translates a connector config into a pipeline; this package
// calls it. pkg/orchestrator runs pipelines; this package calls it and never
// bypasses its refusals. pkg/conduit wires the listener next to the other API
// servers.
package kcrest
