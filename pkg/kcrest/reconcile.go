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

package kcrest

import (
	"context"
	"strings"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
)

// Reconcile repairs what a crash can leave between the two writes of a
// config change, and reports what it cannot repair. It runs once at startup,
// before the listener serves.
//
//   - A record whose generation the pipeline does not carry (the crash came
//     after the record write and before the pipeline update) is re-applied:
//     the stored config is translated again and imported, the pipeline being
//     stopped first and started again only if it was running.
//   - A record whose pipeline is gone is logged at ERROR and left alone. The
//     adapter never recreates a pipeline on its own: the position is gone
//     with it, and a recreated one would start fresh.
//   - A pipeline built by this adapter that has no record (the crash came
//     between the pipeline create and the record write) is logged and left
//     alone; the next create for that name finishes it.
func (s *Server) Reconcile(ctx context.Context) error {
	recs, err := s.store.List(ctx)
	if err != nil {
		return cerrors.Errorf("kcrest: list records: %w", err)
	}
	known := map[string]bool{}
	for _, rec := range recs {
		known[rec.PipelineID] = true
		if rec.DeletedAt != nil {
			continue
		}
		p, err := s.pipelines.Get(ctx, rec.PipelineID)
		if err != nil {
			s.logger.Error(ctx).Str("connector", rec.Name).Str("pipeline", rec.PipelineID).
				Msg("kafka connect REST: the pipeline of a connector is missing and is not recreated; its position went with it")
			continue
		}
		_, gen, ok := parseMarker(p.Config.Description)
		if ok && gen == rec.Generation {
			continue
		}
		tr, rf := s.translate(ctx, rec.Name, rec.Config, allKeys(rec.Config), rec.AcceptedGapCodes, &priorAcceptance{codes: rec.AcceptedGapCodes, set: rec.AcceptedGaps})
		if rf != nil {
			s.logger.Error(ctx).Str("connector", rec.Name).Str("pipeline", rec.PipelineID).
				Msg("kafka connect REST: the stored config of a connector no longer translates; its pipeline was not updated")
			continue
		}
		tr.pipeline.Description = marker(rec.Name, rec.Generation) + tr.pipeline.Description
		if rf := s.applyPipeline(ctx, tr, restoreState); rf != nil {
			s.logger.Error(ctx).Err(rf.err).Str("connector", rec.Name).Msg("kafka connect REST: re-applying a config change failed")
			continue
		}
		s.logMutation(ctx, "reconcile", rec, "reapplied")
	}
	for id, p := range s.pipelines.List(ctx) {
		if !strings.HasPrefix(id, pipelinePrefix) || known[id] {
			continue
		}
		if name, _, ok := parseMarker(p.Config.Description); ok {
			s.logger.Warn(ctx).Str("pipeline", id).Str("connector", name).
				Msg("kafka connect REST: a pipeline built for a connector has no record; the next create for that name finishes it")
		}
	}
	return nil
}

// allKeys is every key of cfg: a stored config was accepted when it was
// written, so re-translating it at startup does not check it as new input.
func allKeys(cfg map[string]string) map[string]bool {
	out := make(map[string]bool, len(cfg))
	for k := range cfg {
		out[k] = true
	}
	return out
}
