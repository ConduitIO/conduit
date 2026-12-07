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

package provisioning

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	"google.golang.org/grpc/codes"
)

// Source positions and plans.
//
// A source connector's position is stored on its instance, under its id.
// deleteConnectorAction removes the instance, so any plan that deletes a
// source connector (removed, renamed, or recreated because an immutable field
// changed) throws the position away, and the new connector starts with none.
// Before this, such a change showed up as a generic
// "provisioning.connector.delete" and `deploy --apply --yes`, `apply` and the
// MCP deploy tool carried it out without a word about the position.

// CodeConnectorDropsPosition is the Change.Code of a delete that drops a
// stored source position, in place of "provisioning.connector.delete".
const CodeConnectorDropsPosition = "provisioning.connector.delete_drops_position"

// CodePositionResetRefused is raised when a plan or a pipelines.path change
// would delete a stored source position and the operator did not opt in.
// ApplyPlan and ApplyPlanLive raise it unless the caller passed WithPositionReset
// (the CLI's --allow-position-reset, per reviewed plan). Startup provisioning
// raises it unless the pipeline is listed in the server flag
// --pipelines.allow-position-reset (config key pipelines.allow-position-reset,
// environment variable CONDUIT_PIPELINES_ALLOW_POSITION_RESET), and then leaves
// the pipeline stopped. FailedPrecondition: the fix is on the operator's side,
// and the plan itself says what is dropped.
var CodePositionResetRefused = conduiterr.Register("provisioning.position_reset_refused", codes.FailedPrecondition)

// ApplyOption changes how ApplyPlan and ApplyPlanLive treat a plan. The zero
// options are the safe ones.
type ApplyOption func(*applyOptions)

type applyOptions struct {
	allowPositionReset bool
}

// WithPositionReset allows the apply to delete stored source positions. A
// caller passes it only after the operator named the intent explicitly (the
// CLI flag is --allow-position-reset); it is never a default.
func WithPositionReset() ApplyOption {
	return func(o *applyOptions) { o.allowPositionReset = true }
}

// AllowsPositionReset reports whether opts include WithPositionReset. The
// CLI's remote service uses it to put the choice on the wire.
func AllowsPositionReset(opts ...ApplyOption) bool {
	return resolveApplyOptions(opts).allowPositionReset
}

func resolveApplyOptions(opts []ApplyOption) applyOptions {
	var o applyOptions
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// CheckPositionReset returns an error coded CodePositionResetRefused when d
// drops a stored source position and opts do not include WithPositionReset.
// ApplyPlan and ApplyPlanLive call it; the CLI calls it before it prompts, so
// an operator is not asked to confirm a plan that will be refused.
func (d Diff) CheckPositionReset(opts ...ApplyOption) error {
	drops := d.PositionDrops()
	if len(drops) == 0 || resolveApplyOptions(opts).allowPositionReset {
		return nil
	}
	ids := make([]string, len(drops))
	for i, c := range drops {
		ids[i] = c.ID
	}
	ce := conduiterr.New(CodePositionResetRefused, fmt.Sprintf(
		"plan for pipeline %q deletes the stored source position of %s: the replacement connector starts with no "+
			"position and re-reads the source (duplicates) or, for a source that starts at the end without one, skips records",
		d.PipelineID, strings.Join(ids, ", "),
	))
	ce.Suggestion = "keep the connector id unchanged to keep its position. --allow-position-reset deletes the position: " +
		"the replacement re-reads the source from its start (duplicates) or, for a source that starts at the end, " +
		"skips every record produced since; use it only if that is intended, never to get past this error " +
		"(see docs/operations/position-reset-refused.md)"
	return ce
}

// markPositionDrops sets DropsPosition (and the code) on every delete of a
// source connector that has a stored position. oldConfig is the pipeline as
// stored; it says which deleted connectors are sources.
//
// Fail closed: where the position cannot be read, or has a shape this code does
// not know, the delete is marked. A source that was never started has no
// position and is not marked.
func (s *Service) markPositionDrops(ctx context.Context, oldConfig config.Pipeline, changes []Change) {
	for i, c := range changes {
		if c.Resource != ResourceConnector || c.Action != ChangeActionDelete {
			continue
		}
		// Only a connector the stored config says is a destination is skipped;
		// one that is not found there is checked by its stored state like a
		// source (fail closed).
		var old config.Connector
		for _, oc := range oldConfig.Connectors {
			if oc.ID == c.ID {
				old = oc
				break
			}
		}
		if old.ID != "" && old.Type == config.TypeDestination {
			continue
		}
		if s.hasStoredPosition(ctx, c.ID) {
			changes[i].DropsPosition = true
			changes[i].Code = CodeConnectorDropsPosition
		}
	}
}

func (s *Service) hasStoredPosition(ctx context.Context, connectorID string) bool {
	inst, err := s.connectorService.Get(ctx, connectorID)
	if err != nil {
		// Not found: nothing stored, and Do tolerates it. Any other error: we
		// cannot tell, so say it drops.
		return !cerrors.Is(err, connector.ErrInstanceNotFound)
	}
	// A running source's Ack replaces State on the live instance, and this read
	// decides whether a plan drops a position (invariants 2 and 3), so it reads
	// a snapshot, never the live field (#3651).
	// guard: provisioning-position-snapshot tests=^TestHasStoredPosition_ReadsSnapshot$ env=GOFLAGS=-race
	inst = inst.Snapshot()
	switch st := inst.State.(type) {
	case nil:
		return false
	case connector.SourceState:
		return len(st.Position) > 0
	case connector.DestinationState:
		return false
	default:
		return true
	}
}

// PositionResetFlag is the operator-level server flag that lets startup
// provisioning apply a pipelines.path change that deletes a source's stored
// position, for the pipeline IDs it lists. It is also the config-file key
// (pipelines.allow-position-reset) and, as an environment variable,
// CONDUIT_PIPELINES_ALLOW_POSITION_RESET. It is not a field of the pipeline
// config: the pipeline config schema is a public contract and an opt-in left in
// a file would be a standing one. It does not affect `conduit pipelines
// deploy|apply` or the API, which have their own per-plan --allow-position-reset.
const PositionResetFlag = "pipelines.allow-position-reset"

// ServiceOption configures a Service.
type ServiceOption func(*Service)

// WithStartupPositionReset lists the pipeline IDs for which startup
// provisioning (Init) may delete a source's stored position because the source
// was removed from, or renamed in, the pipelines directory. It is the operator's
// explicit opt-in (PositionResetFlag) and applies only to Init.
func WithStartupPositionReset(pipelineIDs []string) ServiceOption {
	return func(s *Service) {
		s.allowPositionReset = make(map[string]bool, len(pipelineIDs))
		for _, id := range pipelineIDs {
			if id = strings.TrimSpace(id); id != "" {
				s.allowPositionReset[id] = true
			}
		}
	}
}

// warnUnmatchedPositionReset warns about listed IDs that match no pipeline in
// the pipelines directory (a typo would otherwise leave the refusal in place
// with no hint why the flag did nothing).
func (s *Service) warnUnmatchedPositionReset(ctx context.Context, seen []string) {
	for id := range s.allowPositionReset {
		if !slices.Contains(seen, id) {
			s.logger.Warn(ctx).Str(log.PipelineIDField, id).
				Msg(PositionResetFlag + " lists a pipeline ID that is not in the pipelines directory; it has no effect")
		}
	}
}

// positionGuard is the importOption config-file provisioning (Init) passes: the
// pipelines-directory counterpart of Plan's marking and ApplyPlan's refusal.
// Init runs the same actions builder as deploy, so a source connector that was
// removed from the file, or renamed in it (a delete of the old id and a create
// of the new one), deleted its stored position and the new connector started
// from nothing: with a Kafka source, at the end of the topic, so every record
// produced while Conduit was down was skipped (postmortem 20261204, observed:
// records 11-20). Unless the operator lists the pipeline in
// --pipelines.allow-position-reset, such an import is refused with
// CodePositionResetRefused, before any change.
//
// Invariant 2: the stored position is the only thing that lets the source
// resume where it stopped.
func (s *Service) positionGuard(ctx context.Context, oldConfig, newConfig config.Pipeline, actions []action) error {
	changes := make([]Change, 0, len(actions))
	for _, a := range actions {
		changes = append(changes, a.Describe())
	}
	s.markPositionDrops(ctx, oldConfig, changes)
	d := Diff{PipelineID: newConfig.ID, Changes: changes}
	drops := d.PositionDrops()
	if len(drops) == 0 {
		return nil
	}
	if s.allowPositionReset[newConfig.ID] {
		ids := make([]string, len(drops))
		for i, c := range drops {
			ids[i] = c.ID
		}
		s.logger.Warn(ctx).Str(log.PipelineIDField, newConfig.ID).Strs("connectors", ids).
			Msg("deleting the stored source position of " + strings.Join(ids, ", ") + " because " +
				PositionResetFlag + " lists this pipeline; remove it from the flag before the next restart")
		return nil
	}
	// guard: init-position-reset-refused tests=TestService_Init_RefusesPositionDrop
	if err := d.CheckPositionReset(); err != nil {
		return initRefusal(err, oldConfig, newConfig, drops)
	}
	return nil
}

// initRefusal adds the config-file context and the way out to the refusal
// CheckPositionReset raised for an Init import.
func initRefusal(err error, oldConfig, newConfig config.Pipeline, drops []Change) error {
	var hints []string
	for _, c := range drops {
		if to, ok := renamedTo(oldConfig, newConfig, c.ID); ok {
			hints = append(hints, fmt.Sprintf("%s looks like a renamed %s (same type, plugin and settings): "+
				"keep the id %s in the file to keep its position", to, c.ID, c.ID))
		}
	}
	ce, ok := conduiterr.Get(err)
	if !ok {
		return err
	}
	ce.Message += fmt.Sprintf(" (config file provisioning of pipeline %q)", newConfig.ID)
	ce.ConfigPath = PositionResetFlag
	ce.Suggestion = "keep the connector id unchanged to keep its position"
	if len(hints) > 0 {
		ce.Suggestion = strings.Join(hints, "; ") + ". There is no way to carry a position over to a new id"
	}
	ce.Suggestion += fmt.Sprintf("; only if the reset is intended (the new connector re-reads from its start, or skips "+
		"every record produced since if the source starts at the end), restart Conduit with --%s=%s (or set %s in the "+
		"config file, or CONDUIT_PIPELINES_ALLOW_POSITION_RESET) for that one start, then remove it. "+
		"The pipeline was left as it was and is not started", PositionResetFlag, newConfig.ID, PositionResetFlag)
	return ce
}

// renamedTo finds, for the dropped source connector id, a connector in the new
// config that is not in the old one and has the same type, plugin and
// settings: a rename.
func renamedTo(oldConfig, newConfig config.Pipeline, id string) (string, bool) {
	var old config.Connector
	for _, c := range oldConfig.Connectors {
		if c.ID == id {
			old = c
		}
	}
	for _, nc := range newConfig.Connectors {
		if nc.Type != old.Type || nc.Plugin != old.Plugin || !maps.Equal(nc.Settings, old.Settings) {
			continue
		}
		inOld := false
		for _, oc := range oldConfig.Connectors {
			if oc.ID == nc.ID {
				inOld = true
			}
		}
		if !inOld {
			return nc.ID, true
		}
	}
	return "", false
}

// isPositionResetRefused reports whether err carries CodePositionResetRefused.
func isPositionResetRefused(err error) bool {
	ce, ok := conduiterr.Get(err)
	return ok && ce.Code.Reason() == CodePositionResetRefused.Reason()
}

// apiPositionGuard is the importOption ImportAPI passes: an API change that
// would delete a stored source position (the REST adapter's PUT moving a
// connector to another id or role) is refused with CodePositionResetRefused,
// before any change. There is no opt-in on this path: the adapter's only way
// to discard a position is its explicit DELETE with offsets discarded.
//
// Invariant 2: the stored position is the only thing that lets the source
// resume where it stopped. Fail closed: where the position cannot be read the
// delete is marked (markPositionDrops).
func (s *Service) apiPositionGuard(ctx context.Context, oldConfig, newConfig config.Pipeline, actions []action) error {
	// The backstop for a position that appeared after the preflight: the
	// pipeline has been stopped by now, so a refusal here is followed by a
	// restart in ImportAPI.
	// guard: importapi-position-backstop tests=^TestImportAPI_PositionAppearsAfterPreflight$
	if err := s.positionDropRefusal(ctx, oldConfig, newConfig, actions); err != nil {
		return err
	}
	return nil
}

// positionDropRefusal returns CodePositionResetRefused when the actions would
// delete a stored source position. It changes nothing.
func (s *Service) positionDropRefusal(ctx context.Context, oldConfig, newConfig config.Pipeline, actions []action) error {
	changes := make([]Change, 0, len(actions))
	for _, a := range actions {
		changes = append(changes, a.Describe())
	}
	s.markPositionDrops(ctx, oldConfig, changes)
	d := Diff{PipelineID: newConfig.ID, Changes: changes}
	return d.CheckPositionReset()
}

// preflightPositionDrop is the position check run read-only, before ImportAPI
// stops anything. A running source counts as holding a position only through
// its stored state, which is what apiPositionGuard reads too; a position that
// appears between this check and the stop is caught by the guard in the import.
func (s *Service) preflightPositionDrop(ctx context.Context, desired config.Pipeline) error {
	oldConfig, err := s.Export(ctx, desired.ID)
	if err != nil {
		if cerrors.Is(err, pipeline.ErrInstanceNotFound) {
			return nil // a new pipeline has nothing to drop
		}
		return cerrors.Errorf("could not export pipeline %q: %w", desired.ID, err)
	}
	if aligned := alignLegacyIDs(oldConfig, desired); aliasedIDs(desired, aligned) != nil {
		desired = aligned
	}
	actions := s.newActionsBuilder().Build(oldConfig, desired)
	return s.positionDropRefusal(ctx, oldConfig, desired, actions)
}
