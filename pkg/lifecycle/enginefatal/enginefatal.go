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
// The list also holds the deterministic failures of the processors that
// `conduit migrate kafka-connect` emits for Kafka Connect SMT chains: a record
// such a chain fails (a flatten key collision, a field.set copy from a field the
// record lacks, an error processor with code smt.record_rejected) fails again on
// every replay, so under the default DLQ the pipeline degrades with the code, as
// a Kafka Connect task with errors.tolerance=none stops, instead of going around
// the recovery loop on the same record. Each entry carries its written argument
// (see [Argument]).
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
	"github.com/conduitio/conduit/pkg/plugin"
	"github.com/conduitio/conduit/pkg/plugin/processor/builtin/impl"
	"github.com/conduitio/conduit/pkg/plugin/processor/builtin/impl/debezium/dbzcodes"
	"github.com/conduitio/conduit/pkg/plugin/processor/builtin/impl/field"
	"github.com/conduitio/conduit/pkg/plugin/processor/builtin/impl/flatten"
	"github.com/conduitio/conduit/pkg/processor/panicguard"
)

// fatalCodes is THE list. It is closed on purpose.
//
// How a code gets added: only codes that cannot be transient, and the PR
// adding it writes the argument down in the entry's Argument field, which
// TestFatalCodes_EveryCodeHasAnArgument requires: either the error recurs for the same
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
var fatalCodes = []entry{
	{
		// The destination's protocol (v1 or v2) cannot carry an integer outside
		// +-(2^53-1) exactly, so the write of that record is refused (#3668).
		Code: plugin.CodeIntegerNotRepresentable,
		Argument: "Raised from the Go type and value of an integer in the record and the protocol the " +
			"destination negotiated; no I/O. The same record is refused on every replay, so under the " +
			"halting DLQ a recoverable error would loop the pipeline in Recovering on the same record.",
	},
	{
		// A processor panicked: its state is unknown after a panic, so the engine
		// does not call it again (#3478). The justification is the unknown state,
		// not that the record is deterministic.
		Code: panicguard.CodeProcessorPanic,
		Argument: "State is unknown after a panic, so the engine does not call the processor again; " +
			"the cause is not a remote system.",
	},
	{
		// A standalone processor's guest was terminated at the process timeout:
		// its state is unknown after a termination, same argument as a panic, so the
		// default DLQ degrades the pipeline on both engines instead of looping it in
		// Recovering with a fresh guest that hangs again (#2998).
		Code: panicguard.CodeProcessorTimeout,
		Argument: "State is unknown after a termination, same argument as a panic; " +
			"the engine does not call the guest again.",
	},
	{
		// A processor returned a result of the wrong length for the call (#3016):
		// the result is positional, so none of it can be used, and a processor that
		// breaks its contract has an unknown state, so the engine does not call it
		// again.
		Code: panicguard.CodeProcessorBatchContract,
		Argument: "Raised by comparing the length of the result with the number of records of the call; " +
			"a function of the processor's code and the input, no I/O. A processor that returned the wrong " +
			"length for a batch does so for the same batch on every replay, and its state is unknown, so the " +
			"engine does not call it again.",
	},
	// The next five are the deterministic failures of the processors that
	// `conduit migrate kafka-connect` emits for SMT chains (A4 of
	// docs/design-documents/20261110-kafka-connect-smt-pack.md). Each is raised
	// only after the SDK schema middleware decoded the record: a registry that
	// cannot answer fails there, with its own non-listed code
	// (processor.avro_encode.registry_unavailable and the decode codes), never with
	// one of these. A schema version is immutable, so a decode that succeeded
	// yields the same structure on every replay.
	{
		Code: flatten.CodeKeyCollision,
		Argument: "Raised by comparing the flattened field names of one record under the configured delimiter; " +
			"a function of the record and the processor configuration, no I/O. The same record collides on every replay.",
	},
	{
		Code: flatten.CodeNotStructured,
		Argument: "Raised from the Go type of the flattened side (raw data); a function of the record and the " +
			"processor configuration, no I/O. The same record is raw on every replay.",
	},
	{
		Code: field.CodeSetFromMissing,
		Argument: "Raised when the field named by the static `from` reference is absent in the record; " +
			"`from` is a field reference, never a template, so nothing outside the record is read. " +
			"A function of the record and the configuration.",
	},
	{
		Code: field.CodeSetSideNotStructured,
		Argument: "Raised from the Go type of the side being read or written, or of the value being stored as a " +
			"whole side. That type is fixed by the record, the configuration and the configured `type`; a `value` " +
			"template can change the value but not its type class. No remote system decides it.",
	},
	{
		Code: field.CodeSetTimeMissing,
		Argument: "Raised when a date function of the `value` template is given a missing, empty or zero time; " +
			"the template reads only the record, so nothing outside it decides. A function of the record and " +
			"the configuration, no I/O. The same record has no time on every replay.",
	},
	{
		Code: impl.CodeSMTRecordRejected,
		Argument: "Raised only by the error processor configured with this code, whose condition is a " +
			"Go template over the record; it fires for the same record on every replay. " +
			"`migrate` emits conditions that read only the record (see FailRecord in pkg/kcmigrate/smt). " +
			"A hand-written condition that reads the clock or the environment is the author's choice and outside this argument.",
	},
	// The deterministic debezium.encode record errors (#3032 design, drift check
	// 2026-12-03). Each is raised from the record itself and the encoder's own
	// configuration, never from a remote system, so the same record fails
	// identically on every attempt and, under the halting DLQ the pipeline-start
	// hook requires for debezium.encode, would otherwise loop in Recovering.
	// debezium.registry_unavailable, debezium.latest_schema_mismatch (an operator
	// can register the schema the source now produces) and
	// debezium.registry_not_confluent (a configure-time refusal) are deliberately
	// absent: their cause is external or fixable without touching the record.
	{
		Code:     dbzcodes.DescriptorMissing,
		Argument: "Raised when the record carries no schema descriptor for the topic the encoder derives; a function of the record and the encoder configuration, no I/O. The same record has no descriptor on every replay.",
	},
	{
		Code:     dbzcodes.RecordSchemaMismatch,
		Argument: "Raised by comparing the record payload to its own descriptor; a function of the record alone. The same record mismatches on every replay.",
	},
	{
		Code:     dbzcodes.ValueOutOfRange,
		Argument: "Raised when a value does not fit the descriptor's type; a function of the record value and the descriptor, no I/O. The same value is out of range on every replay.",
	},
	{
		Code:     dbzcodes.UnsupportedType,
		Argument: "Raised from the descriptor type of a field, which the encoder either maps or does not; a function of the record and the encoder, no I/O.",
	},
	{
		Code:     dbzcodes.OldKeyUnavailable,
		Argument: "Raised when an update or delete record carries no before-image key the encoder needs; a function of the record. The same record lacks it on every replay.",
	},
	{
		Code:     dbzcodes.InvalidName,
		Argument: "Raised when a name derived from the topic or record is not valid in the output schema; a function of the record and the configuration, no I/O.",
	},
	{
		Code:     dbzcodes.OperationUnsupported,
		Argument: "Raised from the record's operation (for example truncate), which the encoder does not map; a function of the record, no I/O.",
	},
}

// entry is one listed code and the written argument for it. Argument is data,
// not a comment, so a test can require one for every code on the list.
type entry struct {
	Code     conduiterr.Code
	Argument string
}

// Argument returns the written argument for a listed code, and false when the
// code is not on the list.
func Argument(c conduiterr.Code) (string, bool) {
	for _, e := range fatalCodes {
		if e.Code.Reason() == c.Reason() {
			return e.Argument, true
		}
	}
	return "", false
}

// Codes returns a copy of the list, for tests and documentation.
func Codes() []conduiterr.Code {
	out := make([]conduiterr.Code, 0, len(fatalCodes))
	for _, e := range fatalCodes {
		out = append(out, e.Code)
	}
	return out
}

// IsFatalCode reports whether err carries one of the listed codes anywhere in
// its chain.
func IsFatalCode(err error) bool {
	for err != nil {
		ce, ok := conduiterr.Get(err)
		if !ok {
			return false
		}
		for _, e := range fatalCodes {
			if ce.Code.Reason() == e.Code.Reason() {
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
