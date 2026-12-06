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
	"sync"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"google.golang.org/grpc"
)

// shutdownBudget is the single deadline every shutdown step shares (#3492): the
// pipeline drain, the classic engine's wait, and the close of the gRPC and HTTP
// APIs. Its clock starts the first time any step asks for the deadline, which
// is when the tomb starts dying, and is never restarted, so the steps cannot
// each take a full timeout of their own and push the process exit past it.
//
// Invariant 7: the time from the stop request to the end of the drain is
// bounded by shutdown.timeout. The connector position flush and the database
// close that follow the drain are not part of the budget (they were not part
// of the fixed 30 s either).
type shutdownBudget struct {
	timeout time.Duration

	once     sync.Once
	deadline time.Time
}

// Deadline returns the moment the budget ends, starting the clock on the first
// call.
func (b *shutdownBudget) Deadline() time.Time {
	b.once.Do(func() { b.deadline = time.Now().Add(b.timeout) })
	return b.deadline
}

// Left returns what remains of the budget, never negative.
func (b *shutdownBudget) Left() time.Duration {
	if left := time.Until(b.Deadline()); left > 0 {
		return left
	}
	return 0
}

// shutdownTimeout returns the configured budget, for messages.
func (b *shutdownBudget) shutdownTimeout() time.Duration { return b.timeout }

// pipelineShutdowner is what the arch-v2 lifecycle service offers the runtime
// at exit: lifecycle-poc.Service.Shutdown.
type pipelineShutdowner interface {
	Shutdown(ctx context.Context, timeout time.Duration, onWait func(left time.Duration)) error
}

// shutdownPipelinesV2 drains the arch-v2 pipelines inside what is left of the
// shared budget. Shutdown itself keeps its five-sixths share before it forces
// the stop (see pkg/lifecycle-poc/shutdown.go).
func shutdownPipelinesV2(ctx context.Context, ls pipelineShutdowner, b *shutdownBudget, onWait func(left time.Duration)) error {
	var timeout time.Duration //nolint:staticcheck // guardmut needs a plain assignment below, not `:=`
	// Invariant 7: the drain gets the time left on the shared clock, not a
	// timeout of its own.
	// guard: shutdown-budget-shared-v2 tests=^TestShutdownPipelinesV2_
	timeout = b.Left()
	return ls.Shutdown(ctx, timeout, onWait)
}

// stopWithinBudget is the classic engine's drain: stopAll asks every pipeline
// to stop, wait joins them, and both run inside what is left of the shared
// shutdown budget. StopAll has no bound of its own (a stop that parks would
// otherwise hold the process past the budget, and the Wait after it would then
// get a fresh full timeout), so it runs beside the clock. It returns
// context.DeadlineExceeded when the budget ended first, which is what
// lifecycle.Service.Wait returned on its own timeout before.
//
// Invariant 7: the process exit is bounded by the shutdown budget whatever a
// pipeline does while it stops.
func stopWithinBudget(b *shutdownBudget, stopAll func(), wait func(time.Duration) error) error {
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		stopAll()
	}()
	timer := time.NewTimer(b.Left())
	defer timer.Stop()
	done := false
	select {
	case <-stopped:
		done = true
	case <-timer.C:
	}
	// guard: shutdown-budget-classic-stopall-bounded tests=^TestStopWithinBudget_
	if !done {
		return context.DeadlineExceeded
	}
	return wait(b.Left())
}

// stopGRPCWithin stops srv gracefully and gives up, with an error, when the
// shared budget ends first.
func stopGRPCWithin(srv *grpc.Server, b *shutdownBudget) error {
	gracefullyStopped := make(chan struct{})
	go func() {
		defer close(gracefullyStopped)
		srv.GracefulStop()
	}()

	timer := time.NewTimer(b.Left())
	defer timer.Stop()
	select {
	case <-gracefullyStopped:
		return nil // server stopped as expected
	case <-timer.C:
		return cerrors.Errorf("timeout %v exceeded while closing grpc server", b.shutdownTimeout())
	}
}

// shutdownHTTPWithin shuts srv down with a context that ends with the shared
// budget.
func shutdownHTTPWithin(srv interface{ Shutdown(context.Context) error }, b *shutdownBudget) error {
	ctx, cancel := context.WithDeadline(context.Background(), b.Deadline())
	defer cancel()
	return srv.Shutdown(ctx)
}
