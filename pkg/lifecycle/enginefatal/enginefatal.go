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

// Package enginefatal holds the closed list of engine-owned error codes that
// are fatal under the DLQ's default threshold 0 (#2997).
//
// With threshold 0 a nack is refused, and the refusal used to be a plain error,
// which both engines treat as recoverable: the pipeline goes Recovering,
// restarts and reads the same record again. That is right for a transient cause
// and an endless loop for one that recurs on every attempt. For the codes listed
// here the cause is the engine's own (a processor that panicked, a standalone
// processor terminated at its process timeout: its state is unknown either way)
// and recurs for the same record, so the DLQ refusal is returned as a fatal
// error and the pipeline degrades once.
//
// Invariants: this package never acks anything. A refused nack leaves the record
// unacked, so it replays (invariants 1 and 3). The list is closed, so every
// other error, including every code whose cause is a remote system, keeps
// today's behaviour.
//
// Neighbours: pkg/lifecycle/stream (classic, DLQHandlerNode.Nack) and
// pkg/lifecycle-poc/funnel (arch v2, DLQ.Nack) call [Classify].
package enginefatal

import (
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/plugin/processor/builtin/impl/debezium/dbzcodes"
	"github.com/conduitio/conduit/pkg/processor/panicguard"
)

// fatalCodes is THE list. It is closed on purpose.
//
// How a code gets added: only codes that cannot be transient, and the PR
// adding it writes the argument down: either the error recurs for the same
// record and configuration independent of any external system, or continuing
// is unsafe. A code whose cause can be a remote system does not qualify,
// whatever its gRPC status: Unavailable, DeadlineExceeded, Aborted, and in
// particular processor.avro_encode.registry_unavailable (a schema registry
// blip must keep recovering). Do not add a code because it usually recurs: a
// wrong entry degrades a pipeline over a transient failure.
//
// Do not classify error strings or connector-supplied text here.
//
// schema.avro.limit_exceeded is deliberately NOT on the list. Every site that
// produces it, including the in-process ones, derives it from an error-text
// match (schemaregistry.ClassifyDecodeError), so a nack carrying it cannot be
// told apart from one a plugin reported as text. It can join once errors carry
// an engine-origin marker that a plugin string cannot forge.
var fatalCodes = []conduiterr.Code{
	// A processor panicked: its state is unknown after a panic, so the engine
	// does not call it again (#3478). The justification is the unknown state,
	// not that the record is deterministic.
	panicguard.CodeProcessorPanic,
	// A standalone processor's guest was terminated at the process timeout:
	// its state is unknown after a termination, same argument as a panic, so the
	// default DLQ degrades the pipeline on both engines instead of looping it in
	// Recovering with a fresh guest that hangs again (#2998).
	panicguard.CodeProcessorTimeout,

	// The deterministic debezium.encode record errors (#3032 design, drift check
	// 2026-12-03). The argument, as this list demands it: each of these is
	// raised from the record itself and the encoder's own configuration (a
	// descriptor, a value, an operation, a name derived from a topic), never
	// from a remote system. The same record fails identically on every attempt,
	// so a restart can only read it again: with the DLQ halting (window 1,
	// threshold 0, which the pipeline-start hook requires for debezium.encode)
	// and without this entry the pipeline would loop in Recovering. They are
	// not "usually" deterministic: debezium.registry_unavailable,
	// debezium.latest_schema_mismatch (an operator can register the schema the
	// source now produces) and debezium.registry_not_confluent (a configure-time
	// refusal) are deliberately absent because their cause is external or fixable
	// without touching the record.
	dbzcodes.DescriptorMissing,
	dbzcodes.RecordSchemaMismatch,
	dbzcodes.ValueOutOfRange,
	dbzcodes.UnsupportedType,
	dbzcodes.OldKeyUnavailable,
	dbzcodes.InvalidName,
	dbzcodes.OperationUnsupported,
}

// Codes returns a copy of the list, for tests and documentation.
func Codes() []conduiterr.Code {
	return append([]conduiterr.Code(nil), fatalCodes...)
}

// IsFatalCode reports whether err carries one of the listed codes anywhere in
// its chain.
func IsFatalCode(err error) bool {
	for err != nil {
		ce, ok := conduiterr.Get(err)
		if !ok {
			return false
		}
		for _, c := range fatalCodes {
			if ce.Code.Reason() == c.Reason() {
				return true
			}
		}
		err = ce.Unwrap()
	}
	return false
}

// Classify returns err as a fatal error when it carries a listed code, and err
// unchanged otherwise. It is applied only where the DLQ refuses a nack under
// threshold 0. Invariant 3: the record stays unacked and replays, nothing is
// dropped.
func Classify(err error) error {
	// guard: engine-fatal-code-classified tests=^TestClassify_ListedCodeIsFatal$
	if IsFatalCode(err) {
		return cerrors.FatalError(err)
	}
	return err
}
