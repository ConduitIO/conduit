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

package orchestrator

import (
	"fmt"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/writelock"
	"github.com/conduitio/conduit/pkg/pipeline"
	"google.golang.org/grpc/codes"
)

// Orchestrator error codes. Every error carries one of these codes plus a
// suggested fix, so an API, MCP, or UI consumer knows what happened without
// parsing message text.
var (
	// CodeInvalidProcessorParentType is raised when a processor's parent is
	// neither a pipeline nor a connector.
	CodeInvalidProcessorParentType = conduiterr.Register("orchestrator.invalid_processor_parent_type", codes.InvalidArgument)
	// CodePipelineHasProcessorsAttached is raised when a pipeline cannot be
	// deleted because it still has processors attached.
	CodePipelineHasProcessorsAttached = conduiterr.Register("orchestrator.pipeline_has_processors_attached", codes.FailedPrecondition)
	// CodePipelineHasConnectorsAttached is raised when a pipeline cannot be
	// deleted because it still has connectors attached.
	CodePipelineHasConnectorsAttached = conduiterr.Register("orchestrator.pipeline_has_connectors_attached", codes.FailedPrecondition)
	// CodeConnectorHasProcessorsAttached is raised when a connector cannot
	// be deleted because it still has processors attached.
	CodeConnectorHasProcessorsAttached = conduiterr.Register("orchestrator.connector_has_processors_attached", codes.FailedPrecondition)
	// CodeImmutableProvisionedByConfig is raised when a pipeline, connector,
	// or processor provisioned by a config file is mutated through the API
	// instead of the config file.
	CodeImmutableProvisionedByConfig = conduiterr.Register("orchestrator.immutable_provisioned_by_config", codes.FailedPrecondition)
	// CodePipelineConfigBusy is raised when a config write is refused because
	// another write to the same pipeline held the pipeline's write lock for the
	// whole wait (5 seconds). Nothing was written; the call can be retried.
	CodePipelineConfigBusy = writelock.CodeBusy
	// CodePluginRequired is raised when an update names no plugin and the
	// entity has none stored to keep, so the update would leave it with an
	// empty plugin that can be neither started nor updated.
	CodePluginRequired = conduiterr.Register("orchestrator.plugin_required", codes.InvalidArgument)
	// CodeRedactedSettingWithoutStoredValue is raised when an update sends
	// the redacted placeholder "***" for a setting that has no stored value.
	// "***" in an update means "keep the stored value"; with nothing stored
	// there is nothing to keep, and storing "***" itself would silently
	// break the setting.
	CodeRedactedSettingWithoutStoredValue = conduiterr.Register("orchestrator.redacted_setting_without_stored_value", codes.InvalidArgument)
	// CodeRedactedSettingPluginChanged is raised when an update sends "***"
	// for a setting while changing the plugin (including only its version).
	// A stored value, typically a credential, is never carried to a
	// different plugin; the update must send real values.
	CodeRedactedSettingPluginChanged = conduiterr.Register("orchestrator.redacted_setting_plugin_changed", codes.InvalidArgument)
	// CodeRedactedSettingWithOtherChanges is raised when an update sends "***"
	// (keep the stored value) for a setting while any other setting in the same
	// update changes: a different value, an added key, or a removed key. A
	// stored value is kept only by a pure round trip, so an update that
	// repoints a host or URL cannot also ask Conduit to send the stored
	// credential there. The update must send real values.
	CodeRedactedSettingWithOtherChanges = conduiterr.Register("orchestrator.redacted_setting_with_other_changes", codes.InvalidArgument)
	// CodeCommitFailed is raised when the database refused the transaction that
	// holds a pipeline, connector or processor change. The change was rolled
	// back: the stored configuration and the in-memory state are both what they
	// were before the request, so it is safe to retry.
	CodeCommitFailed = conduiterr.Register("orchestrator.commit_failed", codes.Unavailable)
)

// commitFailedErr wraps the error a failed transaction commit returned with
// CodeCommitFailed and a suggestion. The cause stays reachable through
// errors.Is and errors.As.
//
// Invariant 5: the caller's rollback has restored memory to match the store,
// which the failed commit left unchanged; the code tells the client nothing
// was stored.
func commitFailedErr(cause error) error {
	e := conduiterr.Wrap(CodeCommitFailed, "could not commit the db transaction; the change was not saved", cause)
	e.Suggestion = "nothing was changed; check the database (disk space, permissions, health) and retry the request"
	return e
}

// pipelineRunningErr wraps pipeline.ErrPipelineRunning with the
// pipeline.CodePipelineRunning code and a suggestion. msg is the
// boundary-level, human-readable message (Wrap replaces, not concatenates,
// the wrapped cause's text).
//
// Invariant: errors.Is(err, pipeline.ErrPipelineRunning) still holds — the
// sentinel is wrapped, and the ConduitError adds the machine-actionable code.
func pipelineRunningErr(msg string) error {
	e := conduiterr.Wrap(pipeline.CodePipelineRunning, msg, pipeline.ErrPipelineRunning)
	e.Suggestion = "the pipeline is running; stop it before making this change"
	return e
}

// immutableProvisionedByConfigErr wraps ErrImmutableProvisionedByConfig with
// the CodeImmutableProvisionedByConfig code and a suggestion. msg is the
// boundary-level, human-readable message.
//
// Invariant: errors.Is(err, ErrImmutableProvisionedByConfig) still holds —
// the sentinel is wrapped, and the ConduitError adds the machine-actionable
// code.
func immutableProvisionedByConfigErr(msg string) error {
	e := conduiterr.Wrap(CodeImmutableProvisionedByConfig, msg, ErrImmutableProvisionedByConfig)
	e.Suggestion = "change the corresponding pipeline configuration file instead"
	return e
}

// invalidProcessorParentTypeErr wraps ErrInvalidProcessorParentType with the
// CodeInvalidProcessorParentType code and a suggestion. msg is the
// boundary-level, human-readable message.
//
// Invariant: errors.Is(err, ErrInvalidProcessorParentType) still holds — the
// sentinel is wrapped, and the ConduitError adds the machine-actionable
// code.
func invalidProcessorParentTypeErr(msg string) error {
	e := conduiterr.Wrap(CodeInvalidProcessorParentType, msg, ErrInvalidProcessorParentType)
	e.Suggestion = `set the processor parent type to either "pipeline" or "connector"`
	return e
}

// staleValidationErr is returned when what an update validated is no longer
// what it would store: a write to the same entity finished while the update was
// validating (a plugin process start, outside the write lock), and the stored
// values a "***" or an omitted plugin stands for have changed. Nothing was
// written. The code is the retryable CodePipelineConfigBusy.
//
// Invariant: errors.Is(err, ErrPipelineConfigBusy) still holds.
func staleValidationErr(op, what string) error {
	e := conduiterr.Wrap(CodePipelineConfigBusy,
		fmt.Sprintf("%s: %s was changed by another write while this update was being validated", op, what),
		ErrPipelineConfigBusy)
	e.Suggestion = "another change to this pipeline finished first; read the current config and retry"
	return e
}

// effectiveUpdatePlugin returns the plugin an update stores. An update that
// names no plugin keeps the stored one: the field is a reference, not a
// setting, and an empty reference is never valid, so there is no meaning to
// lose. If nothing is stored either (an entity an earlier version blanked),
// the update is refused with CodePluginRequired instead of storing "" again.
func effectiveUpdatePlugin(stored, requested string) (string, error) {
	if requested != "" {
		return requested, nil
	}
	if stored != "" {
		return stored, nil
	}
	e := conduiterr.New(CodePluginRequired, "the update names no plugin and none is stored to keep")
	e.ConfigPath = "/plugin"
	e.Suggestion = `send "plugin", for example "builtin:generator"; run ` + "`conduit connectors list`" + ` to see available built-in plugins`
	return "", e
}
