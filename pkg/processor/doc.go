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

// Package processor manages processors: their store, service, and running instances.
//
// # Running a processor
//
// [RunnableProcessor] is the one function both pipeline engines call to run a
// processor on records ([RunnableProcessor.Process]). It hands the processor a
// deep copy of its input, applies the optional condition, calls the processor
// and returns one sdk.ProcessedRecord per input record.
//
// A processor with the batch surface (sdk.BatchProcessor) is called through
// ProcessBatch, every other processor through Process. The result is positional:
// entry i is the outcome of record i. The package owns the engine's half of that
// contract:
//
//   - A result of the wrong length is never used, even in part. Every record of the
//     call is answered with panicguard.CodeProcessorBatchContract, which both
//     engines treat as "the processor is unusable" (invariant 3: nothing is
//     dropped, duplicated or half-applied). For a processor with the batch surface
//     any other length is a violation; for any processor, more entries than
//     records is. A shorter result from a processor without the batch surface is
//     left to the engines, which retry the missing records.
//   - An error from ProcessBatch is a failure of the whole batch and says nothing
//     about a record: every record is answered with panicguard.CodeProcessorBatchFailed,
//     which the arch-v2 processor task replays instead of nacking.
//   - Answers are placed at the index of the record they answer, so a stage keeps
//     its input order (invariant 4), also when a condition skips some records.
//
// [RunnableProcessor.Stateless] reads the processor's stateless declaration.
// Nothing acts on it yet: every stage runs serially.
//
// Design: docs/design-documents/20261016-processor-batch-api.md. Runbook:
// docs/operations/processor-batch-contract.md. Neighbours: pkg/processor/panicguard
// (the codes), pkg/lifecycle/stream and pkg/lifecycle-poc/funnel (the callers).
package processor
