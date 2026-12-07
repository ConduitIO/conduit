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

// Package orchestrator is the orchestration layer, coordinating pipelines, connectors, and processors.
//
// # Config writes are serialized per pipeline
//
// The nine config writes (pipeline Update, Delete and UpdateDLQ; connector and
// processor Create, Update and Delete) each read entities, check them, and then
// write. Two of them on one pipeline must not overlap, or one acts on a check
// the other has made false: a pipeline Delete that saw no connectors deletes
// the pipeline under a connector Create that has since added one, and leaves a
// connector whose pipeline is gone (#2992).
//
// Every write therefore takes the pipeline's write lock (writeHold, backed by
// pkg/foundation/writelock) before it opens its transaction and before it reads
// any entity it acts on, reads and checks everything again under it, and
// releases it last, after the transaction and any rollback. The wait is bounded
// to 5 seconds and ends with the request context; a write that cannot get the
// lock is refused with orchestrator.pipeline_config_busy and has written
// nothing.
//
// Lock order, outermost first: the write lock of one pipeline; the DB
// transaction; the lifecycle's mutation mark (#2961, a leaf under its own
// mutex); the services' own mutexes. A call holds one pipeline's lock and never
// calls the lifecycle's Start, Stop or StopAndWait while holding it. Nothing
// below the orchestrator calls back into it. The lock is process-local memory:
// it does not exclude a second Conduit process on the same store.
//
// The run-admission mark is unchanged and still decides whether a pipeline may
// be written at all: the write lock orders writers against each other, the mark
// orders writers against Start.
package orchestrator
