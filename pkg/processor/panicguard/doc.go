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

// Package panicguard turns a panic inside a processor into a coded error.
//
// A processor is plugin-shaped code that runs inside the engine's goroutines.
// A built-in processor that panics would otherwise unwind to the top of the
// goroutine and end the whole Conduit process, taking every other pipeline down
// with it, and a record that triggers the panic deterministically would crash
// the process on every restart (#3474).
//
// Both pipeline engines call a processor through [Call] at the processor node
// boundary (pkg/lifecycle/stream.ProcessorNode, pkg/lifecycle-poc/funnel.
// ProcessorTask). The boundary is deliberately the only place that recovers:
// recovering per record deep inside processors would hide the bug and leave the
// engine unable to say which processor failed.
//
// The package also owns [CodeProcessorTimeout], the code a standalone processor
// puts on the error records of a Process call it gave up on (#2998), and
// [Unusable] and [UnusableResult], which let the node boundary treat that
// failure like a panic: nack, then stop calling the processor. See
// docs/design-documents/20261202-wasm-process-timeout.md.
//
// Invariants:
//   - A recovered panic is never silent. It is logged at error level with the
//     processor ID, the phase and the panic value, and returned as a
//     [CodeProcessorPanic] error. The stack goes to the debug log.
//   - Recovering does not make anything acked. The caller owns what the error
//     means for the records in flight (invariants 1 and 3): both engines nack
//     them, so the DLQ policy decides, and neither acks a record the processor
//     did not process.
//   - A processor that panicked has unknown internal state. The callers stop
//     calling it and degrade the pipeline; see
//     docs/design-documents/20261202-processor-panic-recovery.md.
package panicguard
