// Copyright © 2022 Meroxa, Inc.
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

//go:generate mockgen -typed -destination=mock/processor.go -package=mock -mock_names=Processor=Processor . Processor

package stream

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/foundation/metrics"
	"github.com/conduitio/conduit/pkg/processor/panicguard"
)

type ProcessorNode struct {
	Name           string
	Processor      Processor
	ProcessorTimer metrics.Timer
	// TeardownTimeout bounds Processor.Teardown; zero means
	// panicguard.DefaultTeardownTimeout.
	TeardownTimeout time.Duration

	base   pubSubNodeBase
	logger log.CtxLogger

	// Live-reconfigure state (see Reconfigure). swapMu guards pending and the
	// lazy creation of wakeCh; Processor itself is never guarded because it is
	// only ever read or swapped by the Run goroutine (applyPendingSwap runs there,
	// at a record boundary), so there is no concurrent access to guard.
	swapMu sync.Mutex
	// teardownAbandoned is set when a Teardown of this node's processor was
	// abandoned after its timeout (#3479). Reconfigure refuses from then on: each
	// swap would leak another goroutine and the late Teardown would run beside
	// the replacement.
	teardownAbandoned atomic.Bool
	pending           *pendingSwap
	wakeCh            chan struct{}
}

// pendingSwap is a staged live-reconfigure request. done carries the outcome back
// to the Reconfigure caller: nil on success, or an error if the new processor
// failed to open (in which case the old processor is kept). done is buffered
// (cap 1) so the Run goroutine never blocks delivering the result even if the
// caller has already given up (e.g. its context was cancelled).
type pendingSwap struct {
	newProcessor Processor
	done         chan error
}

type Processor interface {
	// Open configures and opens a processor plugin
	Open(ctx context.Context) error
	Process(context.Context, []opencdc.Record) []sdk.ProcessedRecord
	// Teardown tears down a processor plugin.
	// In case of standalone plugins, that means stopping the WASM module.
	Teardown(context.Context) error
}

func (n *ProcessorNode) ID() string {
	return n.Name
}

func (n *ProcessorNode) Run(ctx context.Context) error {
	_, cleanup, err := n.base.Trigger(ctx, n.logger, nil)
	if err != nil {
		return err
	}
	defer cleanup()
	// Read the inbound channel directly and select over it together with the
	// wake signal (below), rather than using Trigger's blocking Receive, so a
	// live reconfigure applies promptly even when no records are flowing.
	in := n.base.In()
	wake := n.wake()

	// Teardown needs to be called even if Open() fails
	// (to mark the processor as not running)
	defer func() {
		n.logger.Debug(ctx).Msg("tearing down processor")
		// Invariant 7: bounded, so a Teardown that can never return (a processor
		// that panicked holding a lock Teardown needs, #3479) cannot hang this
		// node, and with it the pipeline's shutdown. The timeout is logged by
		// panicguard.CallBounded (guard processor-teardown-bounded, killed by
		// TestProcessorNode_TeardownHungAfterPanic_*): this site has no
		// observable effect of its own, because Run does not surface teardown
		// errors, so it carries no marker of its own.
		// proc is captured here, not read from n inside the closure: the closure
		// may outlive Run.
		proc := n.Processor
		tdErr := panicguard.CallBounded(ctx, n.logger, n.ID(), panicguard.PhaseTeardown, n.TeardownTimeout, func() error {
			return proc.Teardown(ctx)
		})
		if panicguard.IsTeardownTimeout(tdErr) {
			// The instance stays marked running until the stuck Teardown
			// returns: start/update/delete fail with a coded error instead of
			// running a second plugin beside it.
			// guard: classic-teardown-abandoned-marked tests=^TestProcessorNode_TeardownTimeout_MarksProcessorAbandoned$
			panicguard.MarkTeardownAbandoned(proc)
			n.teardownAbandoned.Store(true)
		}
		err = cerrors.LogOrReplace(err, tdErr, func() {
			n.logger.Err(ctx, tdErr).Msg("could not tear down processor")
		})
	}()

	n.logger.Debug(ctx).Msg("opening processor")
	if pErr := panicguard.Call(ctx, n.logger, n.ID(), panicguard.PhaseOpen, func() {
		err = n.Processor.Open(ctx)
	}); pErr != nil {
		err = pErr
	}
	if err != nil {
		n.logger.Err(ctx, err).Msg("failed opening processor")
		return cerrors.Errorf("couldn't open processor: %w", err)
	}

	for {
		// Invariant 4/1: apply a staged live reconfigure at this record boundary,
		// before receiving the next record. applyPendingSwap runs in THIS
		// goroutine, so n.Processor is never swapped while Process (below) is
		// executing — no record straddles a swap, and the swap sees no in-flight
		// record inside this node. Records already forwarded used the old config;
		// records received after the swap use the new one, in order.
		n.applyPendingSwap(ctx)

		var msg *Message
		select {
		case <-ctx.Done():
			// Mirrors nodeBase.Receive's logging for observability parity.
			n.logger.Debug(ctx).Msg("context closed while waiting for message")
			return ctx.Err()
		case <-wake:
			// Woken by Reconfigure to apply a staged swap promptly (the pipeline
			// may be idle, with nothing arriving on in). Loop back to
			// applyPendingSwap above.
			continue
		case m, ok := <-in:
			if !ok {
				// Inbound channel closed: upstream is done, so are we.
				n.logger.Debug(ctx).Msg("incoming messages channel closed")
				return nil
			}
			msg = m
		}

		if msg.filtered {
			n.logger.Trace(ctx).Str(log.MessageIDField, msg.ID()).
				Msg("message marked as filtered, sending directly to next node")
			err = n.base.Send(ctx, n.logger, msg)
			if err != nil {
				return msg.Nack(err, n.ID())
			}
			continue
		}

		executeTime := time.Now()
		recsIn := []opencdc.Record{msg.Record}
		var recsOut []sdk.ProcessedRecord
		panicErr := panicguard.Call(ctx, n.logger, n.ID(), panicguard.PhaseProcess, func() {
			recsOut = n.Processor.Process(msg.Ctx, recsIn)
		})
		n.ProcessorTimer.Update(time.Since(executeTime))

		// A processor that gave up on the call (a standalone guest that hit its
		// process timeout, #2998) says so in an error record and is as unusable
		// as one that panicked: handle it by the same branch below.
		// guard: classic-processor-unusable-result-degrades tests=^TestProcessorNode_Timeout
		if panicErr == nil {
			panicErr = panicguard.UnusableResult(recsOut)
		}

		// Invariant 1/3: a processor that panicked did not process this record, so
		// it must be neither acked nor dropped. Nack it with the coded error so the
		// DLQ policy decides, then stop the node: the processor's state is unknown
		// after a panic, so it is never called again (the pipeline degrades; a
		// restart builds a fresh processor). Same shape as the unknown-record-type
		// branch in handleProcessedRecord.
		// guard: classic-processor-panic-nacks-and-stops tests=^TestProcessorNode_Panic
		if panicErr != nil {
			if nackErr := msg.Nack(panicErr, n.ID()); nackErr != nil {
				return cerrors.FatalError(nackErr)
			}
			return cerrors.FatalError(panicErr)
		}

		if len(recsIn) != len(recsOut) {
			err := cerrors.Errorf("processor was given %v record(s), but returned %v", len(recsIn), len(recsOut))
			// todo when processors can accept multiple records
			// make sure that we ack as many records as possible
			// (here we simply nack all of them, which is always only one)
			if nackErr := msg.Nack(err, n.ID()); nackErr != nil {
				return cerrors.FatalError(nackErr)
			}
			return cerrors.FatalError(err)
		}

		if err := n.handleProcessedRecord(ctx, msg, recsOut[0]); err != nil {
			return err
		}
	}
}

// handleProcessedRecord routes one ProcessedRecord returned by the processor.
// It returns nil to continue the run loop (the record was forwarded, filtered,
// or nacked-and-handled) and a non-nil error to stop the node (a fatal
// condition, or an unhandled nack). Extracted from Run purely to keep Run's
// cyclomatic complexity in check; behaviour is identical to the prior inline
// switch.
func (n *ProcessorNode) handleProcessedRecord(ctx context.Context, msg *Message, rec sdk.ProcessedRecord) error {
	switch v := rec.(type) {
	case sdk.SingleRecord:
		// handleSingleRecord already checks the nack error (if any), so
		// returning its error is enough.
		return n.handleSingleRecord(ctx, msg, v)
	case sdk.FilterRecord:
		msg.filtered = true
		n.logger.Trace(ctx).
			Str(log.MessageIDField, msg.ID()).
			Msg("message marked as filtered, sending directly to next node")
		if err := n.base.Send(ctx, n.logger, msg); err != nil {
			return msg.Nack(err, n.ID())
		}
		return nil
	case sdk.ErrorRecord:
		if err := msg.Nack(v.Error, n.ID()); err != nil {
			return cerrors.FatalError(cerrors.Errorf("error executing processor: %w", err))
		}
		return nil
	case sdk.MultiRecord:
		// A fan-out result (one input → N output records) is only supported by
		// pipeline architecture v2 (the funnel lifecycle). The classic engine is
		// one-record-in-one-record-out, so return an actionable coded error naming
		// the flag instead of the generic "unknown record type" — a developer
		// running e.g. ai.chunk/split/clone here otherwise has no way to know the
		// fix is --preview.pipeline-arch-v2. Fatal (a pipeline misconfiguration for
		// this engine), not a per-record DLQ.
		err := conduiterr.New(CodeFanOutRequiresArchV2, fmt.Sprintf(
			"processor %q emitted a fan-out result (%d records from 1 input), which the default "+
				"pipeline engine does not support", n.ID(), len(v)))
		err.Suggestion = "enable pipeline architecture v2: run with --preview.pipeline-arch-v2 " +
			"(or set preview.pipeline-arch-v2: true in the config); fan-out processors " +
			"(e.g. ai.chunk, split, clone) require it"
		if nackErr := msg.Nack(err, n.ID()); nackErr != nil {
			return cerrors.FatalError(nackErr)
		}
		return cerrors.FatalError(err)
	default:
		err := cerrors.Errorf("processor returned unknown record type: %T", v)
		if nackErr := msg.Nack(err, n.ID()); nackErr != nil {
			return cerrors.FatalError(nackErr)
		}
		return cerrors.FatalError(err)
	}
}

func (n *ProcessorNode) Sub(in <-chan *Message) {
	n.base.Sub(in)
}

func (n *ProcessorNode) Pub() <-chan *Message {
	return n.base.Pub()
}

func (n *ProcessorNode) SetLogger(logger log.CtxLogger) {
	n.logger = logger
}

// wake returns the node's wake channel, creating it on first use. It is a
// buffered (cap 1) signal channel used by Reconfigure to nudge an idle Run loop.
// Guarded by swapMu because Run and Reconfigure may first touch it concurrently.
func (n *ProcessorNode) wake() chan struct{} {
	n.swapMu.Lock()
	defer n.swapMu.Unlock()
	if n.wakeCh == nil {
		n.wakeCh = make(chan struct{}, 1)
	}
	return n.wakeCh
}

// Reconfigure performs a live, in-place swap of this node's Processor to
// newProcessor, applied by the Run goroutine at the next record boundary without
// restarting the pipeline. It blocks until the swap is applied (returns nil), the
// new processor fails to Open (returns the error; the old processor is kept
// running so the pipeline never drops), or ctx is done (returns ctx.Err()).
//
// Concurrency: Reconfigure only stages the request and signals Run; the swap
// itself — Open of the new processor, the switch, and Teardown of the old — is
// performed exclusively by the Run goroutine (see applyPendingSwap), so
// n.Processor is never mutated concurrently with Process. Only one reconfigure
// may be in flight at a time; a second concurrent call returns an error.
//
// Invariant 3: a reconfigure never drops or reorders records. The swap happens at
// a record boundary; during it, backpressure pauses the source, so no record is
// lost and no position advances.
func (n *ProcessorNode) Reconfigure(ctx context.Context, newProcessor Processor) error {
	// Invariant 7 / #3479: fail closed while an abandoned Teardown may still run.
	// guard: classic-reconfigure-refused-after-abandoned-teardown tests=^TestProcessorNode_Reconfigure_RefusedAfterAbandonedTeardown$
	if n.teardownAbandoned.Load() {
		return panicguard.TeardownAbandonedError(n.ID(), "live-reconfigure", nil)
	}
	done := make(chan error, 1)
	wake := n.wake()

	n.swapMu.Lock()
	if n.pending != nil {
		n.swapMu.Unlock()
		return cerrors.New("a processor reconfigure is already in progress")
	}
	n.pending = &pendingSwap{newProcessor: newProcessor, done: done}
	n.swapMu.Unlock()

	// Nudge an idle Run loop so the swap applies promptly even with no records
	// flowing. Non-blocking on a cap-1 buffered channel: never blocks the caller,
	// and a token already in the buffer is enough to wake the loop.
	select {
	case wake <- struct{}{}:
	default:
	}

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		// Caller gave up. Best-effort withdraw so a later reconfigure isn't
		// blocked; if Run already claimed the request, this is a no-op and the
		// swap still completes (done is buffered, so Run never blocks delivering
		// its now-ignored result).
		n.swapMu.Lock()
		if n.pending != nil && n.pending.done == done {
			n.pending = nil
		}
		n.swapMu.Unlock()
		return ctx.Err()
	}
}

// TeardownAbandoned reports whether a Teardown of this node's processor was
// abandoned after its timeout, in which case Reconfigure refuses. Callers can
// check it before building a replacement they would otherwise have to tear down.
func (n *ProcessorNode) TeardownAbandoned() bool { return n.teardownAbandoned.Load() }

// applyPendingSwap applies a staged Reconfigure request, if any. It MUST be
// called only from the Run goroutine, between records, so that n.Processor is
// never swapped while Process is executing.
//
// Open-before-teardown: the new processor is opened first; only if Open succeeds
// is it switched in and the old one torn down. If Open fails, the old processor
// keeps running and the error is reported to the Reconfigure caller — a bad edit
// never drops the pipeline (invariant 3).
func (n *ProcessorNode) applyPendingSwap(ctx context.Context) {
	n.swapMu.Lock()
	p := n.pending
	n.pending = nil
	n.swapMu.Unlock()
	if p == nil {
		return
	}

	var err error
	if pErr := panicguard.Call(ctx, n.logger, n.ID(), panicguard.PhaseOpen, func() {
		err = p.newProcessor.Open(ctx)
	}); pErr != nil {
		err = pErr
	}
	if err != nil {
		// Keep the current processor running; report the failure. Best-effort
		// teardown of the failed new processor (Open may have partially
		// initialized it, e.g. started a WASM module), mirroring Run's defer.
		// reconfigureTeardown, not Teardown: the current (old) processor and this
		// failed new one share the same processor.Instance, so clearing the
		// instance's running flag here would mark the STILL-running old processor
		// stopped. See teardownForReconfigure.
		if tdErr := n.teardownForReconfigureGuarded(ctx, p.newProcessor); tdErr != nil {
			n.logger.Warn(ctx).Err(tdErr).Msg("could not tear down new processor after failed live-reconfigure open")
		}
		p.done <- cerrors.Errorf("could not open new processor for live reconfigure, keeping current processor: %w", err)
		return
	}

	old := n.Processor
	n.Processor = p.newProcessor
	// reconfigureTeardown, not Teardown: old and the new (now-live) processor
	// share the same processor.Instance, which stays running via the new one.
	// A plain Teardown here would clear that shared instance's running flag,
	// wrongly marking the live processor stopped and disarming the Update/Delete
	// guards. Only a real pipeline stop clears running (via the node's normal
	// Teardown of its current processor).
	if tdErr := n.teardownForReconfigureGuarded(ctx, old); tdErr != nil {
		// The swap already succeeded; a teardown error on the old processor is
		// logged, not surfaced as a swap failure.
		n.logger.Warn(ctx).Err(tdErr).Msg("could not tear down previous processor after live reconfigure")
	}
	p.done <- nil
}

// teardownForReconfigureGuarded is teardownForReconfigure with a panic in the
// processor's Teardown turned into an error (#3474).
func (n *ProcessorNode) teardownForReconfigureGuarded(ctx context.Context, proc Processor) error {
	err := panicguard.CallBounded(ctx, n.logger, n.ID(), panicguard.PhaseTeardown, n.TeardownTimeout, func() error {
		return teardownForReconfigure(ctx, proc)
	})
	if panicguard.IsTeardownTimeout(err) {
		// No further reconfigure: see Reconfigure. The instance is not marked
		// abandoned: it stays running through the other runnable of the swap.
		n.teardownAbandoned.Store(true)
	}
	return err
}

// teardownForReconfigure tears down proc during a live swap without clearing the
// running state of a shared processor Instance. The built-in RunnableProcessor
// embeds a single *Instance shared across the runnables of a swap, so tearing one
// down with the plain Teardown would clear the instance's running flag even though
// the instance stays running via the swap's other runnable. A Processor that needs
// this distinction implements TeardownForReconfigure; any other implementation
// (e.g. a test mock) falls back to the plain Teardown, which is correct for
// processors that don't share instance state across a swap.
func teardownForReconfigure(ctx context.Context, proc Processor) error {
	if rp, ok := proc.(interface {
		TeardownForReconfigure(context.Context) error
	}); ok {
		return rp.TeardownForReconfigure(ctx)
	}
	return proc.Teardown(ctx)
}

// handleSingleRecord handles a sdk.SingleRecord by checking the position,
// setting the new record on the message and sending it downstream.
// If there are any errors, the method nacks the message and returns
// an appropriate error (if nack-ing failed, it returns the nack error)
func (n *ProcessorNode) handleSingleRecord(ctx context.Context, msg *Message, rec sdk.SingleRecord) error {
	if !bytes.Equal(rec.Position, msg.Record.Position) {
		err := cerrors.Errorf(
			"processor changed position (hash %s to hash %s) "+
				"(not allowed because source connector cannot correctly acknowledge messages)",
			log.KeyHash(msg.Record.Position),
			log.KeyHash(rec.Position),
		)

		if nackErr := msg.Nack(err, n.ID()); nackErr != nil {
			return nackErr
		}
		// correctly nacked (sent to the DLQ)
		// so we return the "original" error here
		return err
	}

	msg.Record = opencdc.Record(rec)
	err := n.base.Send(ctx, n.logger, msg)
	if err != nil {
		return msg.Nack(err, n.ID())
	}

	return nil
}
