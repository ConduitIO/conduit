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

package generate

import (
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"google.golang.org/grpc/codes"
)

// candidateProcessorsPath is the JSON pointer, into a generated pipeline file,
// of the pipeline's processors: the config path generate's findings point at
// when a processor is missing.
const candidateProcessorsPath = "/pipelines/0/processors"

// Error codes owned by the generation loop, from the generate design doc's §8
// taxonomy. They are a public contract — agents and scripts branch on the
// reason string — so they are never reworded or renumbered without a
// deprecation note.
//
// Provider-resolution and provider-call codes live in the provider
// subpackage; these are the two the loop itself raises when a model's output
// never clears a gate within the retry budget.
var (
	// CodeParseFailed: the provider replied, but nothing in the reply could
	// be read as a pipeline config within the retry budget. Internal (exit 1,
	// runtime) rather than InvalidArgument, because the user's request was
	// well-formed — the boundary failed, not their input.
	CodeParseFailed = conduiterr.Register("generate.parse_failed", codes.Internal)

	// CodeValidateFailed: a candidate parsed but never passed validate within
	// the retry budget. FailedPrecondition (exit 2, validation): the request
	// was understood, the artifact it produced is not usable as-is, and the
	// findings say exactly why.
	//
	// The last attempt's validate.Report travels back on Result.Report — it is
	// never discarded, because the findings are the only thing that tells the
	// user (or an agent) what to change.
	CodeValidateFailed = conduiterr.Register("generate.validate_failed", codes.FailedPrecondition)

	// CodeSemanticMismatch: the candidate passed validate but did not do what
	// was asked — wrong connector, swapped direction, a requested filter
	// missing. A schema-valid pipeline that confidently does the wrong thing
	// is the failure mode the semantic checker exists for, so it gets its own
	// code rather than hiding inside validate_failed.
	CodeSemanticMismatch = conduiterr.Register("generate.semantic_mismatch", codes.FailedPrecondition)

	// CodeSensitiveIntentUnverified: the request mentions sensitive data (an
	// ssn, an email, a password, a card number, pii, ...) and no candidate
	// within the retry budget carried an unconditional field.exclude or
	// field.set processor whose field names it, and the caller did not pass
	// --allow-sensitive-passthrough, so the protective step could not be
	// verified. FailedPrecondition (exit 2, validation), and a code of its
	// own rather than semantic_mismatch, because the fix differs and the
	// stake is exposure: a pipeline that validates and still delivers the
	// field the request named. The floor keys on the noun, never on a verb,
	// and fails closed. The candidate is never written or shown as a passing
	// result; fix: add a field.exclude (or field.set mask) processor on the
	// field, or pass --allow-sensitive-passthrough to accept that the field
	// flows through unmodified.
	CodeSensitiveIntentUnverified = conduiterr.Register("generate.sensitive_intent_unverified", codes.FailedPrecondition)

	// CodeAmbiguousPrompt: the request could not be pinned to a pipeline.
	//
	// Raised in two places, deliberately conservative pre-call (design §9):
	// before any provider call ONLY when the prompt is empty or names one role
	// for two different connectors; otherwise post-hoc, when a candidate's
	// connectors cannot be traced to anything the request actually said. A
	// merely terse request is never refused pre-call — it goes to the model,
	// which reads intent far better than a keyword table, and the result is
	// judged the normal way.
	CodeAmbiguousPrompt = conduiterr.Register("generate.ambiguous_prompt", codes.InvalidArgument)

	// CodeDestinationExists: the resolved output path already exists and
	// --force was not passed (design §8, amended 2026-08-21).
	//
	// It is a code of its own rather than the foundational
	// common.invalid_argument because the consumer is frequently an agent, and
	// "that file already exists" is fixed by re-running with --force or a
	// different --out, while a generic invalid-argument is fixed by changing
	// the request. A caller that cannot tell those apart from the code has to
	// parse the message.
	//
	// AlreadyExists shares the Validation exit bucket with InvalidArgument
	// (pkg/conduit/exitcode, fromGRPCCode), so this is additive: the process
	// still exits 2, only the reason string a machine reads gets more
	// specific.
	CodeDestinationExists = conduiterr.Register("generate.destination_exists", codes.AlreadyExists)

	// CodeSensitiveIntentUnsupported: the request asks to remove, mask,
	// redact or otherwise protect data, or names a sensitive field, and
	// generate cannot yet verify that the pipeline it produced protects the
	// right field. Raised before any provider call. FailedPrecondition (exit
	// 2): the request is understood and refused, and the suggestion says how
	// to get the protection by hand.
	//
	// It fails closed by design: a pipeline that still carries the field the
	// user asked to remove would be a data exposure that exits 0. The match is
	// a keyword check and over-refuses (for example "drop duplicates"); there
	// is no opt-in flag. It is replaced when verification becomes structural.
	CodeSensitiveIntentUnsupported = conduiterr.Register("generate.sensitive_intent_unsupported", codes.FailedPrecondition)
)
