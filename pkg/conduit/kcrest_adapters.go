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

package conduit

import (
	"context"

	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/kcrest"
	"github.com/conduitio/conduit/pkg/orchestrator"
)

// kcPipelines is the orchestrator's pipelines plus the lifecycle's
// StopAndWait, which the orchestrator does not expose: the Kafka Connect REST
// adapter must know a pipeline has fully drained, with its positions durably
// persisted, before it reports it stopped or changes it.
type kcPipelines struct {
	*orchestrator.PipelineOrchestrator
	lifecycle interface {
		StopAndWait(ctx context.Context, pipelineID string) error
	}
}

// StopAndWait stops the pipeline gracefully and returns once it has drained.
func (k kcPipelines) StopAndWait(ctx context.Context, pipelineID string) error {
	return k.lifecycle.StopAndWait(ctx, pipelineID)
}

// kcPositions answers the Kafka Connect REST adapter's question "does this
// pipeline hold a position a delete would discard".
type kcPositions struct{ o *orchestrator.Orchestrator }

// HasPosition reports whether any source connector of the pipeline holds a
// position. Every error is returned, never swallowed: the adapter treats one
// as "holds a position" and refuses to delete.
func (k kcPositions) HasPosition(ctx context.Context, pipelineID string) (bool, error) {
	p, err := k.o.Pipelines.Get(ctx, pipelineID)
	if err != nil {
		return false, err
	}
	for _, id := range p.ConnectorIDs {
		c, err := k.o.Connectors.Get(ctx, id)
		if err != nil {
			return false, err
		}
		if c.Type != connector.TypeSource {
			continue
		}
		switch st := c.State.(type) {
		case connector.SourceState:
			if len(st.Position) > 0 {
				return true, nil
			}
		case *connector.SourceState:
			if st != nil && len(st.Position) > 0 {
				return true, nil
			}
		case nil:
		default:
			// A state shape this code does not know: assume a position.
			return true, nil
		}
	}
	return false, nil
}

// kcDiscarder deletes a pipeline with everything under it, through the
// orchestrator, so its admission rules (a running pipeline is refused) and
// its connector delete hooks (a slot cleanup) apply.
type kcDiscarder struct{ o *orchestrator.Orchestrator }

// Discard deletes the processors of the pipeline's connectors, the
// connectors, the pipeline's own processors, then the pipeline. The caller
// has stopped the pipeline and waited for it.
//
// Unless allowPositionLoss is set, it first looks for a position now that the
// pipeline has stopped and returns kcrest.ErrPositionHeld, deleting nothing,
// if there is one. An error from that look is returned as it is: no answer is
// not "no position".
func (k kcDiscarder) Discard(ctx context.Context, pipelineID string, allowPositionLoss bool) error {
	if !allowPositionLoss {
		has, err := kcPositions{k.o}.HasPosition(ctx, pipelineID)
		if err != nil {
			return err
		}
		if has {
			return kcrest.ErrPositionHeld
		}
	}
	p, err := k.o.Pipelines.Get(ctx, pipelineID)
	if err != nil {
		return err
	}
	for _, id := range p.ConnectorIDs {
		c, err := k.o.Connectors.Get(ctx, id)
		if err != nil {
			return err
		}
		for _, pid := range c.ProcessorIDs {
			if err := k.o.Processors.Delete(ctx, pid); err != nil {
				return cerrors.Errorf("delete processor %s: %w", pid, err)
			}
		}
		if err := k.o.Connectors.Delete(ctx, id); err != nil {
			return cerrors.Errorf("delete connector %s: %w", id, err)
		}
	}
	for _, pid := range p.ProcessorIDs {
		if err := k.o.Processors.Delete(ctx, pid); err != nil {
			return cerrors.Errorf("delete processor %s: %w", pid, err)
		}
	}
	return k.o.Pipelines.Delete(ctx, pipelineID)
}
