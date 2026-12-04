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

// kcDiscarder deletes a pipeline with everything under it through the
// provisioning service's DeleteAPI, which holds the pipeline lock and the
// lifecycle's mutation mark from the position check to the last delete, in one
// store transaction, with each connector's delete hook (a slot cleanup) run.
type kcDiscarder struct {
	o *orchestrator.Orchestrator
	p interface {
		DeleteAPI(ctx context.Context, id string, guard func(ctx context.Context) error) error
	}
}

// Discard deletes the pipeline, its connectors and processors.
//
// Unless allowPositionLoss is set, DeleteAPI first runs a check for a position
// under the mutation mark, after the pipeline has stopped and with every Start
// refused, and returns kcrest.ErrPositionHeld, deleting nothing, if there is
// one. A Start therefore cannot run, ack a record and move a position between
// the check and the delete of any of the pipeline's sources. An error from the
// check is returned as it is: no answer is not "no position".
func (k kcDiscarder) Discard(ctx context.Context, pipelineID string, allowPositionLoss bool) error {
	var guard func(context.Context) error
	if !allowPositionLoss {
		guard = func(ctx context.Context) error {
			has, err := kcPositions{k.o}.HasPosition(ctx, pipelineID)
			if err != nil {
				return err
			}
			if has {
				return kcrest.ErrPositionHeld
			}
			return nil
		}
	}
	return k.p.DeleteAPI(ctx, pipelineID, guard)
}
