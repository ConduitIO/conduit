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
		d.PipelineID, strings.Join(ids, ", ")))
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
		var old config.Connector
		for _, oc := range oldConfig.Connectors {
			if oc.ID == c.ID {
				old = oc
				break
			}
		}
		if old.Type != config.TypeSource {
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
	default:
		return true
	}
}
