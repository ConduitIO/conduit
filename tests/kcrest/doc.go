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

// Package kcrest holds the contract tests of the Kafka Connect REST listener
// (pkg/kcrest). The fixtures in golden/ are request and response pairs
// captured on 2026-12-03 from a real Kafka Connect 4.0.0 worker
// (connect-debezium:3.2, distributed mode), as recorded in
// docs/design-documents/20261203-kafka-connect-rest-api-compatibility.md.
// The test replays each scenario against the listener and compares status
// codes and JSON shapes, ignoring worker_id.
//
// # Fixtures
//
// A scenario is one JSON file: a list of steps, each a request, the response
// the listener must return, where it came from (source) and an optional
// divergence. Source says "captured" when the worker gave exactly this
// response, and otherwise says what the response rests on (Kafka Connect's
// source or REST reference, not run on a worker). A divergence is a place
// where the response is not what the worker gave, on purpose, and says why.
// A scenario may seed a connector record, for the endpoints that read one
// before the create endpoint exists.
//
// # Shape comparison
//
// A response matches when the status codes are equal and the JSON values are
// equal, except that worker_id is ignored and an error body may carry the
// Conduit fields conduit_code, config_path, suggestion and report beside
// Connect's error_code and message. Any other extra or missing key fails.
package kcrest
