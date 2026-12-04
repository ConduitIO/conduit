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
	"strings"

	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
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

// CodePositionResetRefused is raised by ApplyPlan and ApplyPlanLive when the
// plan deletes a stored source position and the caller did not pass
// WithPositionReset (the CLI's --allow-position-reset). FailedPrecondition:
// the fix is on the caller's side, and the plan itself says what is dropped.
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
	ce.Suggestion = "keep the connector id unchanged to keep its position; if the reset is intended, re-run with " +
		"--allow-position-reset (a plan that is not reviewed, with --yes, is how positions were lost before)"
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

// positionGuard is the importOption config-file provisioning (Init) passes: the
// pipelines-directory counterpart of Plan's marking and ApplyPlan's refusal.
// Init runs the same actions builder as deploy, so a source connector that was
// removed from the file, or renamed in it (a delete of the old id and a create
// of the new one), deleted its stored position and the new connector started
// from nothing: with a Kafka source, at the end of the topic, so every record
// produced while Conduit was down was skipped (postmortem 20261204, observed:
// records 11-20). Unless the file sets allow-position-reset, such an import is
// refused with CodePositionResetRefused, before any change.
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
	// guard: init-position-reset-refused tests=TestService_Init_RefusesPositionDrop
	if len(drops) == 0 || newConfig.AllowPositionReset {
		return nil
	}
	var hints []string
	for _, c := range drops {
		if to, ok := renamedTo(oldConfig, newConfig, c.ID); ok {
			hints = append(hints, fmt.Sprintf("%s looks like a renamed %s (same type, plugin and settings): "+
				"keep the id %s in the file to keep its position", to, c.ID, c.ID))
		}
	}
	err := d.CheckPositionReset()
	ce, ok := conduiterr.Get(err)
	if !ok {
		return err
	}
	ce.Message += fmt.Sprintf(" (config file provisioning of pipeline %q)", newConfig.ID)
	ce.Suggestion = "keep the connector id unchanged to keep its position"
	if len(hints) > 0 {
		ce.Suggestion = strings.Join(hints, "; ") + ". There is no way to carry a position over to a new id"
	}
	ce.Suggestion += "; if the reset is intended, set 'allow-position-reset: true' on the pipeline in the file " +
		"(config version 2.3), restart, then remove it. The pipeline was left as it was and is not started"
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
