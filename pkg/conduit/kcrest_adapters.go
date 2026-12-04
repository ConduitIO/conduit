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
