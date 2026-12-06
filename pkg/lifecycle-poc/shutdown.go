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
	"sync/atomic"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
)

// shutdownIntervals is how many equal steps Shutdown divides its budget into.
// The forced stop fires at the start of the last one.
const shutdownIntervals = 6

// Shutdown is the process-exit stop: it asks every pipeline to stop gracefully
// (drain in flight records, checkpoint), and if they have not stopped when the
// last of shutdownIntervals steps of timeout begins, stops them forcefully. It
// returns once every pipeline has stopped, and the goroutines Shutdown started
// have returned, or timeout has elapsed since the call, whichever is first, so
// the caller's exit is bounded by timeout whatever a destination or source does
// (#2990).
//
// The result tells a clean drain from a cut-short one (#3492). nil means every
// pipeline drained gracefully inside the budget. A *conduiterr.ConduitError
// with CodeShutdownForced means the forced stop was issued, or something had
// not stopped when the budget ended; the caller should exit non-zero. Any
// other error is what Wait reported for a graceful stop (a pipeline that
// failed while stopping).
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
// Invariant 7: nothing Shutdown started outlives it, within the budget. Wait
// returning means the runs are done, not that the StopAll calls that stopped
// them have returned; both are joined, bounded by what is left of the budget,
// so the runtime cannot flush the persister and close the database under a
// StopAll that is still touching pipelines.
//
// Invariant 1/3: nothing here acks. A forced stop leaves whatever the
// destination had not acknowledged unacked upstream, and it replays on
// restart (at-least-once).
func (s *Service) Shutdown(ctx context.Context, timeout time.Duration, onWait func(left time.Duration)) error {
	deadline := time.Now().Add(timeout)
	stopped := make(chan struct{})
	var forced atomic.Bool
	escalated := make(chan struct{})

	// guard: lifecycle-poc-shutdown-force-armed-before-graceful-stop tests=^TestService_Shutdown_WedgedDestination_IsBoundedAndForced$
	s.armForcedStop(ctx, timeout, stopped, escalated, &forced, onWait)

	// The graceful stop may never return on its own (see above), so it runs
	// beside the forced stop, not before it. Wait reports the outcome of the
	// runs; the graceful call's own error is only logged.
	graceful := make(chan struct{})
	go func() {
		defer close(graceful)
		if err := s.StopAll(ctx, false); err != nil {
			s.logger.Err(ctx, err).Msg("some pipelines stopped with an error")
		}
		if s.testGracefulStopReturned != nil {
			s.testGracefulStopReturned()
		}
	}()

	waitErr := s.Wait(timeout)
	close(stopped) // end the escalation loop; a forced StopAll already begun finishes

	// guard: lifecycle-poc-shutdown-joins-graceful-stop tests=^TestService_Shutdown_(JoinsGracefulStop|JoinIsBoundedByBudget)$
	if !joinUntil(deadline, graceful, escalated) {
		return shutdownResult(waitErr, forced.Load(), false)
	}
	return shutdownResult(waitErr, forced.Load(), true)
}

// shutdownResult maps what Shutdown observed to its result: see Shutdown.
func shutdownResult(waitErr error, forced, joined bool) error {
	timedOut := !joined || cerrors.Is(waitErr, context.DeadlineExceeded)
	if !forced && !timedOut {
		return waitErr
	}
	msg := "pipelines did not drain gracefully within the shutdown budget and were stopped forcefully; records not yet acknowledged downstream are delivered again on the next start"
	if timedOut {
		msg = "some pipelines had not stopped when the shutdown budget ended, even after a forced stop; records not yet acknowledged downstream are delivered again on the next start"
	}
	if waitErr != nil && !cerrors.Is(waitErr, context.DeadlineExceeded) {
		msg += ": " + waitErr.Error()
	}
	return conduiterr.New(CodeShutdownForced, msg)
}

// joinUntil waits for every channel to close or deadline to pass, and reports
// whether they all closed.
func joinUntil(deadline time.Time, chans ...<-chan struct{}) bool {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	for _, c := range chans {
		select {
		case <-c:
		case <-timer.C:
			return false
		}
	}
	return true
}

// armForcedStop starts the escalation: shutdownIntervals steps of
// timeout/shutdownIntervals, the forced StopAll at the start of the last, until
// stopped is closed. It sets forced before the forced StopAll is issued, and
// done is closed when the escalation goroutine has returned, which is after a
// forced StopAll it began.
func (s *Service) armForcedStop(ctx context.Context, timeout time.Duration, stopped <-chan struct{}, done chan<- struct{}, forced *atomic.Bool, onWait func(time.Duration)) {
	interval := timeout / shutdownIntervals
	go func() {
		defer close(done)
		for i := shutdownIntervals; i > 0; i-- {
			if i == 1 {
				// Last step: stop forcefully.
				forced.Store(true)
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
