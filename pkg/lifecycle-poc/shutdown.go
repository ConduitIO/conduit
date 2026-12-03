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

package lifecycle

import (
	"context"
	"time"
)

// shutdownIntervals is how many equal steps Shutdown divides its budget into.
// The forced stop fires at the start of the last one.
const shutdownIntervals = 6

// Shutdown is the process-exit stop: it asks every pipeline to stop gracefully
// (drain in flight records, checkpoint), and if they have not stopped when the
// last of shutdownIntervals steps of timeout begins, stops them forcefully. It
// returns once every pipeline has stopped or timeout has elapsed since the
// call, whichever is first, so the caller's exit is bounded by timeout whatever
// a destination or source does (#2990).
//
// onWait, if not nil, is called at the start of each step with the time left.
//
// Invariant 7 (enforcement site): the graceful stop and the forced stop are
// not sequential. StopAll(ctx, false) blocks for as long as any worker's Stop
// does, and Worker.Stop waits for its processing lock, which is held across a
// destination write and its acks. A destination that buffers and withholds
// acks therefore parks the graceful StopAll indefinitely, and a forced stop
// that is only started after it returns never starts. Arming the forced stop
// first means it fires on schedule regardless, and cancelling the run is what
// releases the worker the graceful stop was waiting on.
//
// Invariant 1/3: nothing here acks. A forced stop leaves whatever the
// destination had not acknowledged unacked upstream, and it replays on
// restart (at-least-once).
func (s *Service) Shutdown(ctx context.Context, timeout time.Duration, onWait func(left time.Duration)) error {
	stopped := make(chan struct{})
	defer close(stopped)

	// guard: lifecycle-poc-shutdown-force-armed-before-graceful-stop tests=^TestService_Shutdown_WedgedDestination_IsBoundedAndForced$
	s.armForcedStop(ctx, timeout, stopped, onWait)

	// The graceful stop may never return on its own (see above), so it runs
	// beside the forced stop, not before it. Wait reports the outcome of the
	// runs; the graceful call's own error is only logged.
	go func() {
		if err := s.StopAll(ctx, false); err != nil {
			s.logger.Err(ctx, err).Msg("some pipelines stopped with an error")
		}
	}()

	return s.Wait(timeout)
}

// armForcedStop starts the escalation: shutdownIntervals steps of
// timeout/shutdownIntervals, the forced StopAll at the start of the last, until
// stopped is closed.
func (s *Service) armForcedStop(ctx context.Context, timeout time.Duration, stopped <-chan struct{}, onWait func(time.Duration)) {
	interval := timeout / shutdownIntervals
	go func() {
		for i := shutdownIntervals; i > 0; i-- {
			if i == 1 {
				// Last step: stop forcefully.
				_ = s.StopAll(ctx, true)
			}
			if onWait != nil {
				onWait(time.Duration(i) * interval)
			}
			select {
			case <-time.After(interval):
			case <-stopped:
				return
			}
		}
	}()
}
