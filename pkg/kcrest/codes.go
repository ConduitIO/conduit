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

package kcrest

import (
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"google.golang.org/grpc/codes"
)

// Error codes of the Kafka Connect REST listener. They are public contracts
// from first release and are returned in the conduit_code field of the error
// body, beside Connect's own error_code and message.
var (
	// CodeInsecureBind is raised at startup when the Kafka Connect listener is
	// bound to an address reachable from the network and no API token is
	// configured. Fix: set api.token-file, or bind the listener to 127.0.0.1.
	CodeInsecureBind = conduiterr.Register("kc.rest.insecure_bind", codes.FailedPrecondition)
	// CodeNotImplemented is returned with HTTP 501 by a Kafka Connect endpoint
	// that exists in Kafka Connect and is deliberately not served yet: offsets,
	// plugin config validation, admin loggers, topic reset.
	CodeNotImplemented = conduiterr.Register("kc.rest.not_implemented", codes.Unimplemented)
	// CodeStoreUnavailable is returned with HTTP 503 when the Conduit database
	// cannot be read or written. No partial state is left behind: the record
	// write is the last step of a create.
	CodeStoreUnavailable = conduiterr.Register("kc.rest.store_unavailable", codes.Unavailable)
	// CodeStoreVersionUnsupported is returned when a connector's record was
	// written by a newer version than this one reads. The connector is not
	// served instead of being guessed at.
	CodeStoreVersionUnsupported = conduiterr.Register("kc.rest.store_version_unsupported", codes.FailedPrecondition)
	// CodeNameInvalid is returned with HTTP 400 for a connector name Conduit
	// cannot use as a pipeline name: empty, longer than 100 characters,
	// without a letter or digit, or one that maps to the pipeline of another
	// connector. Fix: use a name with letters or digits that differs from
	// the other connector's name by more than punctuation and case.
	CodeNameInvalid = conduiterr.Register("kc.rest.name_invalid", codes.InvalidArgument)
	// CodeConnectorClassMissing is returned with HTTP 400 when a request has
	// no connector.class. Kafka Connect refuses it the same way.
	CodeConnectorClassMissing = conduiterr.Register("kc.rest.connector_class_missing", codes.InvalidArgument)
	// CodeTranslationBlocked is returned with HTTP 400 when the connector class
	// is supported but the translation has a blocking finding. No pipeline is
	// created and the body carries the blocking entries, each with its code,
	// config path and suggested fix. None of those findings can be accepted by
	// the Conduit-Accept-Gap-Codes header (those are listed in
	// unacceptable_codes, and are acceptable=false in report): there is no
	// blanket accept-gaps path through REST. When every blocking finding can be
	// accepted by name the answer is kc.rest.gap_acceptance_required instead.
	CodeTranslationBlocked = conduiterr.Register("kc.rest.translation_blocked", codes.InvalidArgument)
	// CodeGapAcceptanceRequired is returned with HTTP 400 when a create is
	// blocked only by findings that a caller can accept by naming their codes,
	// and the request did not name them all. Nothing was created. The body's
	// report lists every finding the request did not accept, each with its
	// exact header (accept_header), and the body's accept_header is the header
	// that accepts them all. If any finding cannot be accepted by name the
	// answer is kc.rest.translation_blocked instead, because no header would
	// make the create succeed. Fix: read each finding, then resend with
	// Conduit-Accept-Gap-Codes. It is a 400, not a conflict: the same request
	// gets the same answer, so it is not retryable.
	CodeGapAcceptanceRequired = conduiterr.Register("kc.rest.gap_acceptance_required", codes.InvalidArgument)
	// CodeGapReacceptanceRequired is returned with HTTP 400 when a request
	// without the Conduit-Accept-Gap-Codes header would carry over the gaps
	// stored with the connector, and the stored acceptance does not cover what
	// the translation holds now: a finding that shares an accepted code but was
	// never acknowledged (a rule upgrade added it), or a record that holds only
	// codes, written before findings were recorded. Nothing was created or
	// changed. The body's report lists the findings that need acceptance.
	// Fix: read them, then resend with Conduit-Accept-Gap-Codes. It is a 400:
	// the same request gets the same answer.
	CodeGapReacceptanceRequired = conduiterr.Register("kc.rest.gap_reacceptance_required", codes.InvalidArgument)
	// CodeAcceptGapCodeInvalid is returned with HTTP 400 when the
	// Conduit-Accept-Gap-Codes header holds an unknown code, an empty one, no
	// code at all, or a value longer than 1 KiB. A typo is refused rather than
	// read as accepting nothing. Fix: use codes from the list in the
	// suggestion.
	CodeAcceptGapCodeInvalid = conduiterr.Register("kc.rest.accept_gap_code_invalid", codes.InvalidArgument)
	// CodeLiteralSecret is returned with HTTP 400 when a secret key (a
	// password, key or token) has a plain value instead of a config-provider
	// reference. Fix: use a reference such as ${file:/path/to/secrets:password}.
	CodeLiteralSecret = conduiterr.Register("kc.rest.literal_secret", codes.InvalidArgument)
	// CodeConflictRetry is returned with HTTP 409 while another request for the
	// same connector is in progress, or while its pipeline is starting or in
	// recovery backoff. The request changed nothing; retry it. Strimzi and the
	// Terraform client retry 409.
	CodeConflictRetry = conduiterr.Register("kc.rest.conflict_retry", codes.Aborted)
	// CodeHiddenValue is returned with HTTP 400 when a create carries the
	// placeholder [hidden], which GET returns in place of a secret, and no
	// stored value exists for that key to keep. On an update the placeholder
	// means "unchanged" and keeps the stored value. Fix: send the real value,
	// or a config-provider reference.
	CodeHiddenValue = conduiterr.Register("kc.rest.hidden_value", codes.InvalidArgument)
	// CodeDeleteDiscardsOffsets is returned with HTTP 409 by DELETE of a
	// connector whose pipeline holds a position, in the default delete mode.
	// Deleting it would delete the position, and a connector created again
	// under the same name would read its source from the start and deliver
	// every row again with no error, where Kafka Connect resumes. Fix: retry
	// with the header X-Conduit-Discard-Offsets: true to discard the position,
	// or start Conduit with api.kafka-connect.delete-mode=soft to keep it.
	CodeDeleteDiscardsOffsets = conduiterr.Register("kc.rest.delete_discards_offsets", codes.FailedPrecondition)
	// CodeRetainedOffsetsMismatch is returned with HTTP 409 when a connector is
	// created under the name of a soft-deleted one with a different config.
	// The old pipeline's position belongs to the old config, so nothing starts
	// from it and nothing starts fresh. Fix: send the original config to
	// resume, or send X-Conduit-Discard-Offsets: true to discard the retained
	// position, or DELETE /conduit/connectors/{name}/retained.
	CodeRetainedOffsetsMismatch = conduiterr.Register("kc.rest.retained_offsets_mismatch", codes.FailedPrecondition)
)
