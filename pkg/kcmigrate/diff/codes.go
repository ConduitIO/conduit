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

package diff

import (
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"google.golang.org/grpc/codes"
)

// Change codes: the code of a [Change]. Domain results, not command errors.
// They are registered as InvalidArgument so the exit-code classifier puts
// them in the validation bucket. Public contracts from first release.
var (
	// CodeIdentityChanged: a key that decides where state or data lives
	// changed (name, connector class, topic prefix, slot, subject strategy).
	CodeIdentityChanged = conduiterr.Register("kc.diff.identity_changed", codes.InvalidArgument)
	// CodeBehaviorChanged: a key that changes what the connector does to
	// records changed, or a key with no rule (unknown keys count here).
	CodeBehaviorChanged = conduiterr.Register("kc.diff.behavior_changed", codes.InvalidArgument)
	// CodeTuningChanged: a batch size, interval or timeout changed.
	CodeTuningChanged = conduiterr.Register("kc.diff.tuning_changed", codes.InvalidArgument)
	// CodeSecretChanged: a secret key's value changed; no value is shown.
	CodeSecretChanged = conduiterr.Register("kc.diff.secret_changed", codes.InvalidArgument)
	// CodeConnectorAdded: a connector exists only in the new version.
	CodeConnectorAdded = conduiterr.Register("kc.diff.connector_added", codes.InvalidArgument)
	// CodeConnectorRemoved: a connector exists only in the old version.
	CodeConnectorRemoved = conduiterr.Register("kc.diff.connector_removed", codes.InvalidArgument)
)

// Registry finding codes. Domain results in the registry section of a result.
var (
	// CodeSubjectAdded: a subject only the new version writes. It has no
	// history, so no compatibility guarantee exists for existing consumers.
	CodeSubjectAdded = conduiterr.Register("kc.diff.subject_added", codes.InvalidArgument)
	// CodeSubjectOrphaned: a subject only the old version wrote; its
	// consumers stop receiving new schemas.
	CodeSubjectOrphaned = conduiterr.Register("kc.diff.subject_orphaned", codes.InvalidArgument)
	// CodeSubjectsUnderivable: the subjects of a connector cannot be derived
	// from its config (a regex topic list, a topic-routing transform, a
	// record-name strategy), so drift was not assessed for it.
	CodeSubjectsUnderivable = conduiterr.Register("kc.diff.subjects_underivable", codes.InvalidArgument)
	// CodeSchemaIncompatible: the registry says a candidate schema is not
	// compatible with the subject's latest version. The message carries the
	// level and the registry's explanation.
	CodeSchemaIncompatible = conduiterr.Register("kc.diff.schema_incompatible", codes.InvalidArgument)
	// CodeCompatibilityNone: the subject's level is NONE, so the check
	// cannot fail and proves nothing.
	CodeCompatibilityNone = conduiterr.Register("kc.diff.compatibility_none", codes.InvalidArgument)
	// CodeSubjectNotRegistered: a subject the registry has no version of, so
	// there is nothing to be compatible with.
	CodeSubjectNotRegistered = conduiterr.Register("kc.diff.subject_not_registered", codes.InvalidArgument)
)

// Command errors of kc diff. Hard failures with an envelope error.
var (
	// CodeFailOnInvalid: --fail-on is not identity, behavior or any. Exit 2.
	CodeFailOnInvalid = conduiterr.Register("kc.diff.fail_on_invalid", codes.InvalidArgument)
	// CodeSideEmpty: one side of the diff has no connector config. Exit 2.
	CodeSideEmpty = conduiterr.Register("kc.diff.side_empty", codes.InvalidArgument)
	// CodeRegistryURLInvalid: --registry-url is not a usable URL. Exit 2.
	CodeRegistryURLInvalid = conduiterr.Register("kc.diff.registry_url_invalid", codes.InvalidArgument)
	// CodeRegistryAuthInvalid: --registry-auth is not a ${VAR} reference to
	// a set variable, so a literal credential never sits on a command line.
	// Exit 2.
	CodeRegistryAuthInvalid = conduiterr.Register("kc.diff.registry_auth_invalid", codes.InvalidArgument)
	// CodeSchemaInvalid: a --schema argument is not SUBJECT=FILE, or its
	// file is unreadable. Exit 2.
	CodeSchemaInvalid = conduiterr.Register("kc.diff.schema_invalid", codes.InvalidArgument)
	// CodeRegistryUnreachable: the registry did not give a usable answer
	// (transport error, timeout, 5xx, redirect). Never a pass. Exit 3.
	CodeRegistryUnreachable = conduiterr.Register("kc.diff.registry_unreachable", codes.Unavailable)
	// CodeRegistryRejected: the registry refused a request (401, 403, other
	// 4xx). Exit 3: the fix is credentials or permissions, outside the
	// inputs.
	CodeRegistryRejected = conduiterr.Register("kc.diff.registry_rejected", codes.PermissionDenied)
)
