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
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"google.golang.org/grpc/codes"
)

// Lifecycle provenance (#3816).
//
// A source with no LastActiveConfig and no stored position gets the "created"
// lifecycle event, and connectors read "created" as "first start ever"
// (lifecycle_config.go). From this version on, every Open records the start
// durably before the plugin opens, whether or not the plugin implements the
// lifecycle events (activateConfig).
//
// "No LastActiveConfig" is still no evidence that a source never started: an
// older version may have started it without recording anything (it predates
// lifecycle events, its plugin answered Unimplemented, or it was killed before
// its asynchronous LastActiveConfig write). So the evidence is positive and
// per connector: Service.Create sets FirstStartPending, and the start that
// records LastActiveConfig clears it. A source with no LastActiveConfig, no
// position and no FirstStartPending is refused with
// CodeConnectorLifecycleProvenanceUnknown until an operator recreates it or
// confirms that its next start is its first (Conduit config
// connectors.lifecycle.confirm-first-start), per DeVaris's decision of
// 2026-12-21 (fail closed).
//
// FirstStartPending must also survive a downgrade without letting the older
// version send "created" and then lose the record of it (the older version
// writes LastActiveConfig asynchronously, so a SIGKILL after "created" leaves
// the record as it was). Store.encode therefore writes a pending connector
// with a LastActiveConfig holding FirstStartPendingSettingKey, whose value
// v0.21 to v0.23 cannot resolve: they refuse its start before any event and
// delete it without "deleted" (#3818). An older version that rewrites the
// record drops FirstStartPending but keeps the key, and Store.decode reads
// the key as pending too. The cost, a pending source that cannot start on the
// older version, is fail closed (TestUpgrade_DowngradeStartKilledThenReupgrade_CreatedOnce).
// Rollback to v0.20 or older is not supported: those versions do not resolve
// the previous settings of an event.

// CodeConnectorLifecycleProvenanceUnknown is raised when a source that may
// already have run would get the "created" lifecycle event: it has no stored
// position and no recorded start, and it was not created by a Conduit version
// that records starts (it was created by an older version, before an upgrade
// or after a downgrade). Conduit cannot tell a connector that never started
// from one an older version started without recording it, and connectors
// treat "created" as their first start (a Kinesis source with startFromLatest
// starts at the tip of the stream and skips every record it had not acked),
// so the pipeline stops instead (#3816). Recreate the connector, or list its
// ID in connectors.lifecycle.confirm-first-start if this really is its first
// start.
var CodeConnectorLifecycleProvenanceUnknown = conduiterr.Register("connector.lifecycle_provenance_unknown", codes.FailedPrecondition)

// ConfirmFirstStartConfigPath is the Conduit configuration key that lists the
// connector IDs an operator confirms have never started.
const ConfirmFirstStartConfigPath = "connectors.lifecycle.confirm-first-start"

// lifecycleTracking is what an Instance needs to decide its provenance beyond
// its own record: the operator's confirmations. The Service builds it once
// and attaches it to every instance it loads or creates (Restore only takes
// back an instance one of those built). It is never changed, so it needs no
// lock.
type lifecycleTracking struct {
	confirmed map[string]bool
}

// provenanceUnknown reports whether inst, a source with no LastActiveConfig
// and no position, may have been started by a version that did not record it:
// every connector this version creates is FirstStartPending until its start
// is recorded.
//
// A nil tracking means the instance was not built by a Service (unit tests,
// the chaos children that drive an Instance directly), and the check is
// skipped. Every production instance comes from Service.Init or Create, which
// attach it (TestService_AttachesLifecycleTracking).
func (t *lifecycleTracking) provenanceUnknown(inst *Instance) bool {
	if t == nil {
		return false
	}
	return !inst.FirstStartPending
}

// provenanceError is the refusal for a source with no position, no
// LastActiveConfig and no FirstStartPending.
func provenanceError(inst *Instance) error {
	ce := conduiterr.New(CodeConnectorLifecycleProvenanceUnknown, fmt.Sprintf(
		"source connector %q (plugin %q, pipeline %q, created %s) has no stored position and no recorded start, "+
			"and it was not created by a Conduit version that records connector starts: Conduit cannot tell whether "+
			"it already ran, so it does not send the \"created\" lifecycle event, which connectors treat as their "+
			"first start, and refuses to start it",
		inst.ID, inst.Plugin, inst.PipelineID, inst.CreatedAt.UTC().Format(time.RFC3339Nano),
	))
	ce.ConfigPath = ConfirmFirstStartConfigPath
	ce.Suggestion = fmt.Sprintf("either recreate the connector (delete it and create it again; its first start is then "+
		"a genuine first start), or, if you know it has never started, add %q to %s in Conduit's configuration and "+
		"restart Conduit; remove it after the pipeline is running. See docs/operations/connector-lifecycle-provenance-unknown.md",
		inst.ID, ConfirmFirstStartConfigPath)
	// Fatal: a restart by the error recovery would only refuse again. The
	// pipeline degrades and waits for the operator.
	return cerrors.FatalError(ce)
}

// isProvenanceCandidate reports whether inst is a source that a start would
// send "created" with nothing stored to show it never ran: settings present
// (an event is due), no LastActiveConfig, no stored position. Stored state of
// an unknown type is not a candidate; Open refuses it on its own
// (CodeConnectorLifecycleStateUnknown).
func isProvenanceCandidate(inst *Instance) bool {
	if inst.Type != TypeSource || inst.ProvisionedBy == ProvisionTypeDLQ {
		return false
	}
	if inst.Config.Settings == nil || inst.LastActiveConfig.Settings != nil {
		return false
	}
	progress, err := sourceHasStoredProgress(inst)
	return err == nil && !progress
}

// reportConfirmations logs, once at Init, what each confirmed ID does: a
// connector that will get "created" on its next start because of it, or an
// entry that has no effect and should be removed.
func reportConfirmations(ctx context.Context, logger log.CtxLogger, t *lifecycleTracking, connectors map[string]*Instance) {
	ids := make([]string, 0, len(t.confirmed))
	for id := range t.confirmed {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		c, ok := connectors[id]
		switch {
		case !ok:
			logger.Warn(ctx).Str(log.ConnectorIDField, id).
				Msgf("%s lists a connector that does not exist; remove the entry", ConfirmFirstStartConfigPath)
		case isProvenanceCandidate(c) && t.provenanceUnknown(c):
			logger.Warn(ctx).Str(log.ConnectorIDField, id).
				Msgf("%s confirms that this source has never started: its next start sends the \"created\" lifecycle "+
					"event; remove the entry once the pipeline runs", ConfirmFirstStartConfigPath)
		default:
			logger.Warn(ctx).Str(log.ConnectorIDField, id).
				Msgf("%s lists a connector whose start does not need it (it has a recorded start or position, or was "+
					"created by this version and has not started yet); the entry has no effect, remove it", ConfirmFirstStartConfigPath)
		}
	}
}
