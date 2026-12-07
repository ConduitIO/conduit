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

package recoverytrack

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/foundation/log"
)

// Log reports a recovery that was counted against a source: a warning on every
// one, and, once the count has reached WarnAt while the bound is off, a second
// warning that says the default of the bound will change. It logs a hash of the
// position, not the position, because positions can carry record content. A
// recovery that was not counted logs nothing here.
func Log(ctx context.Context, logger log.CtxLogger, pipelineID string, r Recovery, limit int64) {
	if !r.Counted() {
		return
	}
	hash := PositionHash(r.Position)
	logger.Warn(ctx).
		Str("error", BoundedError(r.Err)).
		Str(log.PipelineIDField, pipelineID).
		Str("connector_id", r.SourceID).
		Str("position_hash", hash).
		Int("no_progress_recoveries", r.Count).
		Msg("pipeline recovered after a nack and the source acked no new record since the last recovery")

	if !Bounded(limit) && r.Count >= WarnAt {
		logger.Warn(ctx).
			Str(log.PipelineIDField, pipelineID).
			Str("connector_id", r.SourceID).
			Str("position_hash", hash).
			Int("no_progress_recoveries", r.Count).
			Msg(ConfigKey + " is off (-1), so this pipeline recovers without end. " +
				"The default will change to 10 in a future release, two minor versions after this key was introduced " +
				"at the earliest; the pipeline will then degrade with pipeline.record_recovery_exhausted instead. " +
				"Set " + ConfigKey + " explicitly to choose now: -1 keeps the current behaviour")
	}
}

// PositionHash is a short, stable digest of a position for log fields.
func PositionHash(p opencdc.Position) string {
	sum := sha256.Sum256(p)
	return hex.EncodeToString(sum[:8])
}
