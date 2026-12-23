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

package connector

import (
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"google.golang.org/grpc/codes"
)

// Connector error codes. Every error carries one of these codes plus a
// suggested fix, so an API, MCP, or UI consumer knows what happened without
// parsing message text.
var (
	// CodeConnectorNotFound is raised when a referenced connector instance
	// cannot be located.
	CodeConnectorNotFound = conduiterr.Register("connector.instance_not_found", codes.NotFound)
	// CodeConnectorRunning is raised when an operation requires the
	// connector to not be running, but a connector instance for it already
	// exists.
	CodeConnectorRunning = conduiterr.Register("connector.running", codes.FailedPrecondition)
	// CodeConnectorInvalidType is raised when a connector type is neither
	// "source" nor "destination".
	CodeConnectorInvalidType = conduiterr.Register("connector.invalid_type", codes.InvalidArgument)
	// CodeConnectorStatePersistFailed is raised when a connector's state write
	// (source position, last active config) could not be committed to the
	// store. When one connector's write fails, only that connector receives
	// this error and the rest of the batch is committed. When opening or
	// committing the transaction fails, every connector still in that attempt
	// receives it. A source that receives it has not acked the affected
	// positions upstream, so a restart re-reads from the last stored position.
	CodeConnectorStatePersistFailed = conduiterr.Register("connector.state_persist_failed", codes.Unavailable)
	// CodeConnectorDeleteHookRan is raised when a connector is started after a
	// delete that was rolled back but had already delivered the "deleted"
	// lifecycle event to the plugin. The plugin may have released resources
	// its saved position depends on (for example a Postgres replication
	// slot), so resuming from that position could skip records. The connector
	// refuses to start until it is deleted and created again, or Conduit is
	// restarted after the resources were checked (#3137).
	CodeConnectorDeleteHookRan = conduiterr.Register("connector.delete_hook_ran", codes.FailedPrecondition)
	// CodeConnectorDeleting is raised when a connector is started while it is
	// being deleted. The start would write the connector's record (its active
	// config) after the delete removed it, and bring it back (#3813).
	CodeConnectorDeleting = conduiterr.Register("connector.deleting", codes.FailedPrecondition)
	// CodeConnectorDeleteHookFailed is raised when a connector's delete is
	// refused because the plugin's "deleted" hook did not succeed: the plugin
	// could not be dispensed (a missing or broken binary) or its hook returned
	// an error. The hook is the only way Conduit can release what the
	// connector created on the other side (a Postgres replication slot, for
	// example), so the connector is left in place and the delete can be
	// retried once the cause is fixed — removing the record first would
	// orphan that resource with nothing left to retry from (#3058).
	//
	// A cause that carries its own code keeps it: a delete refused because
	// the connector is still running reports CodeConnectorRunning.
	CodeConnectorDeleteHookFailed = conduiterr.Register("connector.delete_hook_failed", codes.FailedPrecondition)
	// CodeConnectorDeleteHookUnresolvable is raised when a connector is deleted
	// while its stored settings no longer resolve (an environment variable that
	// left env.allow or is gone, a path outside the allowed directories), so
	// the plugin's "deleted" hook cannot run. Deleting anyway would leave what
	// the hook cleans up behind: a Postgres replication slot keeps retaining WAL
	// on the database until someone drops it. The delete is refused; restore the
	// setting, or delete with force to skip the hook.
	CodeConnectorDeleteHookUnresolvable = conduiterr.Register("connector.delete_hook_unresolvable", codes.FailedPrecondition)
)

// statePersistSuggestion is the Suggestion carried by
// CodeConnectorStatePersistFailed errors.
const statePersistSuggestion = "nothing was acknowledged upstream for the failed writes; fix the store error " +
	"named in the message and restart the pipeline, which resumes from its last stored position " +
	"(see docs/operations/connector-state-write-failures.md)"
