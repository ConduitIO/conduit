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

package writelock

import (
	"context"
	"fmt"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/metrics/measure"
	"google.golang.org/grpc/codes"
)

// CodeBusy is the code of a config write refused because another write to the
// same pipeline held its write lock for the whole wait (5 seconds). Nothing was
// written; the call can be retried. It is registered here, not in the
// orchestrator, because both the orchestrator and provisioning (the Kafka
// Connect REST adapter's writes) are refused with it.
var CodeBusy = conduiterr.Register("orchestrator.pipeline_config_busy", codes.Aborted)

// Hold is one write's hold on one pipeline's lock, for use with defer:
//
//	var hold writelock.Hold
//	defer hold.Release()
//	if err := hold.Acquire(ctx, locks, pipelineID, "connectors.Delete"); err != nil {
//		return err
//	}
//
// The zero value holds nothing and Release on it is a no-op.
type Hold struct {
	unlock func()
}

// Acquire takes the lock of key for the write named op, waiting at most the
// set's bound and never past ctx, and records the wait and any refusal in the
// metrics. A refusal because the lock stayed held is a coded error (CodeBusy,
// errors.Is(err, ErrBusy)); a ctx that ended is wrapped. A second Acquire on
// the same Hold keeps the first.
func (h *Hold) Acquire(ctx context.Context, l *Locks, key, op string) error {
	if h.unlock != nil {
		return nil
	}
	start := time.Now()
	unlock, err := l.Lock(ctx, key, op)
	measure.OrchestratorWriteLockWaitTimer.WithValues(op).UpdateSince(start)
	if err != nil {
		var busy *BusyError
		if cerrors.As(err, &busy) {
			measure.OrchestratorWriteLockRefusalsCounter.WithValues(op).Inc()
			return RefusedErr(busy, op)
		}
		return cerrors.Errorf("%s: could not take the write lock of pipeline %q: %w", op, key, err)
	}
	h.unlock = unlock
	return nil
}

// Release gives the lock back. It is idempotent.
func (h *Hold) Release() {
	if h.unlock != nil {
		h.unlock()
		h.unlock = nil
	}
}

// RefusedErr is the coded error for a write that busy refused: CodeBusy, the
// ErrBusy sentinel, and the suggestion to retry.
//
// Invariant: errors.Is(err, ErrBusy) still holds — the sentinel is wrapped, and
// the ConduitError adds the machine-actionable code.
func RefusedErr(busy *BusyError, op string) error {
	msg := fmt.Sprintf("%s: pipeline %q is being changed by another write", op, busy.Key)
	if busy.HeldBy != "" {
		msg = fmt.Sprintf("%s: pipeline %q is being changed by %s", op, busy.Key, busy.HeldBy)
	}
	e := conduiterr.Wrap(CodeBusy, msg, ErrBusy)
	e.Suggestion = "another change to this pipeline is in progress; retry"
	return e
}
