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

package connector

import (
	"context"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit-connector-protocol/pconnector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/foundation/metrics"
	"github.com/conduitio/conduit/pkg/foundation/metrics/measure"
	"github.com/conduitio/conduit/pkg/plugin"
	connectorPlugin "github.com/conduitio/conduit/pkg/plugin/connector"
)

// DefaultTeardownFlushTimeout bounds how long Source.Teardown will wait
// (Persister.WaitPendingWritesContext) for the final forced flush and its
// deferred ack (Approach A, docs/design-documents/
// 20260723-source-ack-persist-ordering-fix.md) before proceeding with
// teardown regardless. Deliberately shorter than a typical Kubernetes
// terminationGracePeriodSeconds (commonly 30s): if this wait itself took the
// full grace period, a slow flush could cause the process to be SIGKILLed
// before Teardown's own bounded-wait fallback ever got to run, which would
// be strictly worse than proceeding early. See Teardown's doc comment for
// the failure mode this bound exists for.
const DefaultTeardownFlushTimeout = 10 * time.Second

// Deferred-ack delivery retry policy (Approach A2, docs/design-documents/
// 20260728-snapshot-handoff-deferred-ack-deadlock.md). A snapshot-gating
// source (e.g. Postgres) blocks its own progress until the snapshot-boundary
// ack is delivered, so a transient stream.Send failure for a deferred ack must
// be RETRIED until it succeeds, not dropped — a dropped boundary ack is a
// permanent handoff deadlock + silent post-snapshot CDC loss (invariant 3),
// not the benign no-op the pre-A2 code assumed. These constants bound that
// retry so a genuinely broken stream (not a transient blip) is escalated
// loudly via errs instead of retried forever. They are overridable per source
// via the deferredAck* fields below for deterministic tests (mirroring
// teardownFlushTimeout).
const (
	// DefaultDeferredAckMaxRetries bounds how many times the per-source
	// ack-delivery goroutine retries a transient stream.Send failure to a
	// running plugin before escalating the error via errs.
	DefaultDeferredAckMaxRetries = 12
	// DefaultDeferredAckBackoffInitial is the first inter-retry backoff; it
	// doubles each attempt, capped at DefaultDeferredAckBackoffCap.
	DefaultDeferredAckBackoffInitial = 10 * time.Millisecond
	// DefaultDeferredAckBackoffCap caps the exponential backoff between
	// deferred-ack retries.
	DefaultDeferredAckBackoffCap = 500 * time.Millisecond
)

type Source struct {
	Instance *Instance

	dispenser connectorPlugin.Dispenser
	plugin    connectorPlugin.SourcePlugin

	// errs is used to signal the node that the connector experienced an error
	// when it was processing something asynchronously (e.g. persisting state).
	errs chan error

	// stream is the stream used to exchange records and acks with the
	// source plugin.
	stream pconnector.SourceRunStreamClient

	// pendingRecv holds the result channel of a stream.Recv call started by
	// a Read whose context was canceled before the call returned. The next
	// Read consumes it instead of starting a new receive. Like the stream
	// itself, it is only accessed by Read, which must not be called
	// concurrently.
	pendingRecv <-chan recvResult

	// stopStream is a function that closes the context of the stream
	stopStream context.CancelFunc

	// streamCtx is the context that stopStream cancels — the single context
	// shared by both directions of the plugin stream (see run). The deferred-
	// ack delivery goroutine observes streamCtx.Done() as the authoritative
	// "the stream is being torn down" signal: once it is done, any stream.Send
	// resolves to ctx.Canceled rather than an actual send, so the goroutine
	// stops retrying and drops (benign — the position is already durable). It
	// is set once in run, before deliverDeferredAcks is started, so the
	// goroutine reads it race-free.
	streamCtx context.Context //nolint:containedctx // mirrors the stream's own contained ctx; read-only in the delivery goroutine

	// wg tracks the number of in flight calls to the connectorPlugin.
	wg sync.WaitGroup

	// ackMu guards pendingAcks, nextAckSeq and durableAckSeq below. It is
	// deliberately separate from Instance's RWMutex: onPersistFlushed runs
	// asynchronously (invoked from connector.Persister's flush callback,
	// see persister.go's callbackWg) and must be able to send the deferred
	// plugin-ack — which needs preparePluginCall's Instance.RLock — without
	// itself holding a lock that could be held by a concurrent caller
	// blocked waiting on this same flush (see Teardown, which forces and
	// awaits a flush without holding Instance's lock for exactly this
	// reason).
	ackMu sync.Mutex
	// pendingAcks is a FIFO queue, in the exact order Ack was called, of
	// positions whose durable persistence has been requested but not yet
	// confirmed. See Ack and onPersistFlushed.
	pendingAcks []pendingAck
	// nextAckSeq is a purely engine-internal, monotonically increasing
	// counter assigned to each Ack call — NOT derived from the opaque
	// connector Position bytes, which Source cannot generically parse or
	// compare (a Position's structure, e.g. per-partition offsets, is
	// entirely connector-defined). It is what lets onPersistFlushed
	// determine, without understanding Position's contents, which queued
	// acks a given durable flush covers, while still preserving invariant 4
	// (per-partition — here, per-connector — ordering): acks are always
	// delivered to the plugin in the exact order Ack assigned them a seq.
	nextAckSeq uint64
	// durableAckSeq is the highest seq confirmed durable so far. It only
	// ever advances (see onPersistFlushed) even if flush confirmations
	// arrive out of order.
	durableAckSeq uint64

	// deferredAckQueue is the FIFO hand-off from onPersistFlushed (which runs
	// in connector.Persister's shared callbackWg goroutine) to the dedicated
	// per-source delivery goroutine (deliverDeferredAcks). onPersistFlushed
	// appends the durable positions it drains here, in the exact order it
	// drains them, and returns fast — it never performs the (retryable,
	// possibly-slow) stream.Send itself, so a slow plugin no longer blocks the
	// process-wide flush cycle (Approach A2 narrows the blast radius #2680
	// flagged). Guarded by ackMu; each element is one Ack call's positions.
	deferredAckQueue []ackUnit

	// ackBacklog counts positions admitted by Ack that the plugin has not yet
	// received: in pendingAcks, in deferredAckQueue, or in a Send. Ack admits
	// a call only while it fits under the limit (see admitAck), which bounds
	// the memory a plugin that acks slower than records are delivered can
	// pin (#3446). Guarded by ackMu. See
	// docs/design-documents/20261130-bounded-source-ack-backlog.md.
	ackBacklog int
	// ackBytes is the sum of len(position) over the positions counted in
	// ackBacklog. A call adds the bytes it computed at admission and every
	// release site subtracts the number stored with the unit, never a
	// recomputed len. Guarded by ackMu. Amendment: a byte bound.
	ackBytes int64
	// ackPendingBytes is the part of ackBytes still in pendingAcks (not yet
	// durable). ackUnrequestedBytes is the part of that no flush request has
	// covered yet: the units registered after ackFlushReqSeq. Guarded by ackMu.
	ackPendingBytes     int64
	ackUnrequestedBytes int64
	// ackFlushReqSeq is nextAckSeq at the last flush request.
	// ackFlushOutstanding is true while a requested Flush has not returned.
	// Guarded by ackMu.
	ackFlushReqSeq      uint64
	ackFlushOutstanding bool
	// ackFlushInFlight / ackFlushInFlightMax count flush-on-wait goroutines
	// between start and Flush returning; tests assert the maximum is one.
	ackFlushInFlight int
	// ackFlushRequests counts flush-on-wait requests, for tests and the bound
	// they assert: requests <= registered bytes / max(cap - Ack, cap/2).
	ackFlushRequests    int
	ackFlushInFlightMax int
	// ackFlushWg tracks flush-on-wait goroutines; Teardown joins it.
	ackFlushWg sync.WaitGroup
	// ackAccountingErrLogged limits the accounting error log to once per
	// source. Guarded by ackMu.
	ackAccountingErrLogged bool
	// ackWaiters is the number of Ack calls parked in admitAck. Guarded by
	// ackMu. releaseAckLocked broadcasts only when it is non-zero, so the
	// uncontended path never closes or allocates a channel.
	ackWaiters int
	// ackWake is closed and replaced (under ackMu) to wake parked Ack calls.
	// Created in the constructor (Instance.Connector), never nil: Teardown
	// can run after a failed Open.
	ackWake chan struct{}
	// ackReleases counts stops that currently release the bound (see
	// ReleaseAckWaiters). It is a count, not a flag, so one failed stop
	// re-arming cannot re-park acks another in-flight stop relies on.
	// Guarded by ackMu.
	ackReleases int
	// ackFinal is set by Teardown and never reset: once teardown starts the
	// bound is off for good. Guarded by ackMu.
	ackFinal bool
	// ackBacklogLimit overrides DefaultSourceAckBacklogLimit. Zero (the
	// production default; only tests set it) means the default.
	ackBacklogLimit int
	// ackBytesLimit overrides DefaultSourceAckBacklogBytes, and
	// ackFlushOnWaitOff turns flush-on-wait off. Both are test-only.
	ackBytesLimit     int64
	ackFlushOnWaitOff bool
	// testAckFlushReturned, if set (tests only), runs in flushOnWait after
	// Persister.Flush returned and before the outstanding mark is cleared.
	testAckFlushReturned func()
	// testAckAccountingErr, if set (tests only), receives every counter clamp
	// or heal so drift fails CI instead of healing.
	testAckAccountingErr func(msg string)
	// ackFullLoggedAt rate-limits the "backlog full" info log to once a
	// minute. Guarded by ackMu.
	ackFullLoggedAt time.Time
	// ackGauge and ackWaitTimer are the per-source metric children, resolved
	// once (ackMetricsOnce) so the uncontended Ack path does no label lookup.
	ackMetricsOnce sync.Once
	ackGauge       metrics.Gauge
	ackBytesGauge  metrics.Gauge
	ackWaitTimers  [2]metrics.Timer // indexed by ackWaitReason
	ackAcctErrs    metrics.Counter
	posBytesGauge  metrics.Gauge
	// posBytesMax is the largest position (the last of each Ack call) seen so
	// far, for conduit_source_position_bytes_max.
	posBytesMax atomic.Int64
	// deferredAckClosed is set by Teardown (under ackMu) once it has begun
	// draining the delivery goroutine. After it is set, onPersistFlushed stops
	// enqueuing (a straggler flush's positions are already durable, so dropping
	// its ack during teardown is benign — restart re-delivers). Guarded by
	// ackMu.
	deferredAckClosed bool

	// deferredAckSignal wakes deliverDeferredAcks when new work is enqueued (or
	// when Teardown sets deferredAckClosed). Buffered (size 1) and sent to
	// non-blockingly, so a producer under ackMu never blocks on it; a single
	// buffered slot is sufficient because the goroutine always drains the
	// entire queue on each wakeup.
	deferredAckSignal chan struct{}
	// deliveryDone is closed by deliverDeferredAcks when it exits, so Teardown
	// can join it and guarantee no goroutine leak.
	deliveryDone chan struct{}
	// tearingDown is set true at the very start of Teardown, before any wait.
	// Once set, deliverDeferredAcks still RETRIES a transient send failure (to
	// deliver the final durable ack, invariant 7), except io.EOF, which means
	// the plugin ended the stream and is never retried (see deliverOneAck and
	// onAckStreamClosed), but never ESCALATES an
	// exhausted retry via errs — nothing reads errs during teardown, so an
	// escalation there would block the goroutine forever. While it is false
	// (plugin genuinely running), an exhausted retry escalates loudly, which
	// is safe because the node is reading errs. See deliverOneAck.
	tearingDown atomic.Bool
	// ackStreamClosed is set by the delivery goroutine the first time a
	// deferred-ack Send fails with io.EOF, i.e. the plugin ended the run
	// stream. It only makes that failure logged as a warning once; every
	// later ack is still attempted and fails the same way. See
	// onAckStreamClosed.
	ackStreamClosed atomic.Bool
	// persistErrs delivers persister failures to errs without ever blocking
	// a persister callback forever (see persistErrReporter). It is stopped
	// when Teardown starts and when Open fails after registering a persist.
	// Created in Instance.Connector.
	persistErrs *persistErrReporter
	// pendingPersistErr holds persist failures that could not be delivered
	// on errs (persistErrs stopped), so Teardown can return them instead of
	// reporting a clean stop. pendingPersistErrSeq is the durableAckSeq a
	// later successful flush must reach to supersede them: that flush stored
	// a later cumulative state, so the failure no longer leaves anything
	// undurable and is cleared. Both guarded by ackMu.
	pendingPersistErr    error
	pendingPersistErrSeq uint64

	// teardownFlushTimeout overrides DefaultTeardownFlushTimeout for
	// Teardown's bounded flush wait. Zero (the production default — this
	// field is only ever set by tests) means "use
	// DefaultTeardownFlushTimeout"; see Teardown.
	teardownFlushTimeout time.Duration

	// deferredAckMaxRetries and deferredAckBackoffCap override
	// DefaultDeferredAckMaxRetries / DefaultDeferredAckBackoffCap for the
	// deferred-ack delivery goroutine's retry policy. Zero (the production
	// default — these fields are only ever set by tests) means "use the
	// Default* constant"; see deliverOneAck.
	deferredAckMaxRetries int
	deferredAckBackoffCap time.Duration
	// testEscalating, if set (tests only), is called when the delivery
	// goroutine enters escalateDeferredAckFailure, so a test can wait for
	// that point instead of sleeping.
	testEscalating func()
	// pluginClosing is set, under Instance's lock, once Teardown has stopped
	// admitting plugin calls and is waiting for the in-flight ones. Reset by
	// Open.
	pluginClosing bool
	// testBeforePluginWait, if set (tests only), is called in Teardown after
	// plugin calls stopped being admitted and before it waits for the
	// in-flight ones, so a test can attempt a call in exactly that window.
	testBeforePluginWait func()
}

// pendingAck is one Source.Ack call's positions, queued until the resulting
// state write is confirmed durably flushed by the persister. See the
// Source.ackMu field doc.
type pendingAck struct {
	seq       uint64
	positions []opencdc.Position
	// bytes is the sum of len(position) counted at admission. Release
	// subtracts this number, never a recomputed len.
	bytes int64
}

// ackUnit is one Ack call's positions and the bytes counted for them, as
// handed from onPersistFlushed to the delivery goroutine.
type ackUnit struct {
	positions []opencdc.Position
	bytes     int64
}

type SourceState struct {
	Position opencdc.Position
}

func (s *Source) ID() string {
	return s.Instance.ID
}

func (s *Source) Errors() <-chan error {
	return s.errs
}

func (s *Source) Open(ctx context.Context) (err error) {
	s.Instance.Lock()
	defer s.Instance.Unlock()
	s.setAckBoundGauges()
	if s.Instance.connector != nil {
		// this shouldn't actually happen, it indicates a problem elsewhere
		return cerrors.New("another instance of the connector is already running")
	}

	s.Instance.logger.Debug(ctx).Msg("dispensing source connector plugin")
	s.plugin, err = s.dispenser.DispenseSource()
	if err != nil {
		return err
	}
	s.pluginClosing = false

	defer func() {
		// ensure the plugin gets torn down if something bad happens
		if err != nil {
			// The node does not call Teardown after a failed Open, so nothing
			// will read errs; stop the reporter so no persister callback can
			// block on it (#2925).
			s.persistErrs.stop()
			_, tdErr := s.plugin.Teardown(ctx, pconnector.SourceTeardownRequest{})
			if tdErr != nil {
				s.Instance.logger.Err(ctx, tdErr).Msg("could not tear down source connector plugin")
			}
			s.plugin = nil
		}
	}()

	err = s.configure(ctx)
	if err != nil {
		return err
	}

	err = s.activateConfig(ctx)
	if err != nil {
		return err
	}

	err = s.open(ctx)
	if err != nil {
		return err
	}

	err = s.run(ctx)
	if err != nil {
		return err
	}

	s.Instance.logger.Info(ctx).Msg("source connector plugin successfully started")

	s.Instance.connector = s
	s.Instance.persister.ConnectorStarted()

	// Start the dedicated per-source deferred-ack delivery goroutine (Approach
	// A2). It is started last, after every fallible step of Open has succeeded
	// (run, the last such step, has already set stream/streamCtx), so a failed
	// Open never leaks it. Teardown drains and joins it. See
	// deliverDeferredAcks and docs/design-documents/
	// 20260728-snapshot-handoff-deferred-ack-deadlock.md.
	s.deferredAckSignal = make(chan struct{}, 1)
	s.deliveryDone = make(chan struct{})
	go s.deliverDeferredAcks()

	return nil
}

func (s *Source) Stop(ctx context.Context) (opencdc.Position, error) {
	cleanup, err := s.preparePluginCall()
	defer cleanup()
	if err != nil {
		return nil, err
	}

	s.Instance.logger.Debug(ctx).Msg("sending stop signal to source connector plugin")
	resp, err := s.plugin.Stop(ctx, pconnector.SourceStopRequest{})
	if err != nil {
		return nil, cerrors.Errorf("could not stop source plugin: %w", err)
	}

	s.Instance.logger.Info(ctx).
		Str(log.RecordPositionHashField, log.KeyHash(resp.LastPosition)).
		Msg("source connector plugin successfully responded to stop signal")
	return resp.LastPosition, nil
}

// Teardown closes the source's stream and plugin. Invariant 7 (graceful
// shutdown must not drop the final ack): before actually tearing the plugin
// down, this forces any position write still sitting in the persister's
// debounce batch to flush now, and waits for that flush's deferred plugin-ack
// (Ack/onPersistFlushed, Approach A) to actually be SENT — while the stream
// is still fully open in both directions. Without this, a graceful shutdown
// could tear down the plugin between "position flushed" and "plugin acked"
// (lifecycle.Service.StopAndWait's own WaitPersisted call happens only after
// the pipeline's nodes — including this Teardown — have already run),
// silently dropping the final ack even though the crash-path ordering fix
// prevents the equivalent data-loss bug on a kill -9. See
// docs/design-documents/20260723-source-ack-persist-ordering-fix.md,
// "Graceful shutdown (invariant 7)".
//
// Under Approach A2 (docs/design-documents/
// 20260728-snapshot-handoff-deferred-ack-deadlock.md) the actual stream.Send
// of each deferred ack is performed by the dedicated per-source delivery
// goroutine (deliverDeferredAcks), not inline in onPersistFlushed. So the
// flush-and-wait below only guarantees the final durable positions are
// ENQUEUED; the additional waitDeliveryDrain step (also before stopStream,
// also bounded by the same budget) is what guarantees they are actually SENT
// before the stream is closed. tearingDown is set first so that, from here on,
// the delivery goroutine still retries transient sends but never escalates via
// errs (nothing reads errs during teardown).
//
// Critically, this flush-and-wait must happen BEFORE stopStream, not after:
// stopStream cancels the one context shared by both directions of the
// plugin stream (see run's context.WithCancel and, for the in-memory
// transport, pkg/plugin/connector/builtin/stream.go's inMemoryStream — a
// real gRPC stream's client context works the same way). A deferred ack's
// stream.Send racing an already-canceled context resolves to ctx.Err() far
// more often than an actual send (a permanently-ready select case beats one
// that depends on a concurrent receiver), so sending after stopStream would
// silently and near-deterministically drop the final ack instead of
// delivering it — the exact bug this reordering exists to avoid. Read
// unblocking (stopStream's other job, for a source blocked waiting for a
// record that will never come) is deliberately delayed until after the
// flush instead.
//
// Failure mode: graceful shutdown racing a stuck/slow flush. Before this
// fix, Teardown never touched the persister at all, so a wait here is new
// exposure: an unbounded wait would let a stalled disk or a badger
// compaction pause hang graceful shutdown indefinitely, trading the sev-0
// ack-before-persist bug for a possible-hang-on-shutdown bug. The wait below
// is therefore bounded (Persister.WaitPendingWritesContext, honoring both
// ctx and DefaultTeardownFlushTimeout) — on timeout or ctx cancellation,
// Teardown logs a warning and proceeds with teardown anyway rather than
// blocking forever. That fallback is safe, not merely convenient: the
// SIGKILL chaos suite (tests/chaos, TestSIGKILL_PruningUpstream_NoGap /
// TestSIGKILL_DurableUpstream_NoGap) already proves the crash path never
// produces a gap, so a forced teardown here — before the deferred ack was
// confirmed sent — degrades to exactly that same, already-proven-safe
// outcome: at worst a benign duplicate on the next run (the position may
// not have reached disk yet, so a restart simply re-delivers it), never a
// gap.
//
// Teardown returns an error if a position write reported to this source
// failed after teardown began (see reportPersistError), even when the plugin
// itself tore down cleanly: the final positions are then not durable and
// their acks were withheld, so the stop was not clean (#2925). A failure
// reported after the bounded flush wait gave up is logged only.
func (s *Source) Teardown(ctx context.Context) error {
	// Signal the deferred-ack delivery goroutine that we are tearing down,
	// before any wait below. From here on it will still retry a transient send
	// (to deliver the final durable ack during the bounded drain) but will
	// never escalate an exhausted retry via errs — nothing reads errs during
	// teardown, so an escalation there would deadlock the goroutine. See the
	// tearingDown field doc and deliverOneAck.
	s.tearingDown.Store(true)
	// Teardown is final: release every parked Ack for good (#3446). Before any
	// wait below, so no Ack can hold a teardown up on the backlog bound.
	s.FinalizeAckRelease()
	s.persistErrs.stop()

	s.Instance.Lock()
	if s.plugin == nil {
		s.Instance.Unlock()
		return plugin.ErrPluginNotRunning
	}
	s.Instance.Unlock()

	// Deliberately not holding s.Instance's lock across this wait:
	// onPersistFlushed's deferred ack needs preparePluginCall's
	// Instance.RLock to succeed while s.plugin is still considered running
	// (checked again below), which would deadlock against an exclusive
	// lock held here. funnel.Worker.Stop drains every destination
	// flusher (and so the Acks it issues) before it calls Teardown, but that is
	// best effort, not a guarantee: the drain can time out or fail, and a
	// force-stop or fatal error skips it, so an Ack can still be issued while or
	// after Teardown runs. That is safe because of the wait group, not because of
	// the ordering: an Ack already in flight is waited for below (wg), and one that
	// starts after the plugin is released fails in preparePluginCall with
	// plugin.ErrPluginNotRunning, which persists no position, so the records
	// replay (at-least-once).
	timeout := s.teardownFlushTimeout
	if timeout <= 0 {
		timeout = DefaultTeardownFlushTimeout
	}
	// Both the flush wait and the delivery-goroutine drain below share one
	// bound (DefaultTeardownFlushTimeout): they must complete, in total,
	// before we cancel the stream and tear the plugin down. deadline anchors
	// that single budget.
	deadline := time.Now().Add(timeout)
	// Flush with a detached context, as ConnectorStopped does: ctx is the
	// connector context, which a force-stop cancels, and a canceled context
	// would fail NewTransaction on a ctx-aware store and with it every
	// connector sharing the batch. The wait below still honors ctx.
	s.Instance.persister.Flush(context.Background())
	if err := s.Instance.persister.WaitPendingWritesContext(ctx, timeout); err != nil {
		// Bounded-wait fallback (see doc comment above): proceed with
		// teardown rather than hang. The deferred ack for whatever is still
		// in flight may not have been sent, but the position is either
		// already durable (benign duplicate) or not yet durable (the
		// plugin was never told to commit past it either, so nothing is
		// lost) — never a gap, by the same reasoning the SIGKILL chaos
		// suite already establishes for a hard crash, which this bounded
		// wait is strictly safer than.
		s.Instance.logger.Warn(ctx).Err(err).
			Dur("timeout", timeout).
			Msg("timed out waiting for the final flush/deferred ack before tearing down source connector plugin; proceeding with teardown anyway (safe: at worst a benign duplicate on restart, never a gap — see Teardown's doc comment)")
	}

	// Join flush-on-wait goroutines inside the same budget. FinalizeAckRelease
	// above already stopped new requests. One can still be inside Flush,
	// blocked on the previous store write; it then outlives Teardown by at
	// most that write and holds no Source lock.
	s.waitAckFlushes(time.Until(deadline))

	// The forced flush above has run its onPersistFlushed callbacks (waited on
	// by WaitPendingWritesContext), so the final durable positions are now
	// enqueued for delivery. Close the queue and drain the delivery goroutine
	// so the FINAL ack is actually SENT before we cancel the stream below —
	// bounded by whatever remains of the same budget. On timeout we proceed:
	// stopStream then cancels the stream and the goroutine finishes fast,
	// degrading any still-undelivered ack to the already-proven-safe benign
	// duplicate on restart (never a gap), exactly as the flush-wait fallback
	// above. This is Approach A2's move of #2680's bounded-drain from the
	// persister callback onto the delivery goroutine.
	s.ackMu.Lock()
	s.deferredAckClosed = true
	s.ackMu.Unlock()
	s.signalDelivery()
	s.waitDeliveryDrain(ctx, time.Until(deadline))

	s.Instance.Lock()
	if s.plugin == nil {
		// Another Teardown call already finished while this one was
		// unlocked above. Should not happen given funnel.Worker's own
		// teardownMu serialization, but Teardown is a public method on an
		// exported type and must stay safe if ever called concurrently.
		s.Instance.Unlock()
		return plugin.ErrPluginNotRunning
	}

	s.Instance.logger.Debug(ctx).Msg("closing stream")
	// close stream — only now that every deferred ack pending at the start
	// of this call has already been sent (see doc comment above).
	if s.stopStream != nil {
		s.stopStream()
	}
	s.Instance.Unlock()

	// Join the delivery goroutine before waiting on in-flight plugin calls and
	// tearing the plugin down. If the bounded drain above already saw it exit,
	// this returns immediately; if the drain timed out, stopStream just
	// canceled streamCtx, so the goroutine's in-flight/queued sends now fail
	// fast (ctx.Canceled) and its retry backoff aborts — it exits promptly.
	// This guarantees no goroutine leak and that no deferred-ack send races
	// the plugin.Teardown below (which nils s.plugin).
	if s.deliveryDone != nil {
		<-s.deliveryDone
	}

	// Stop admitting plugin calls before waiting for the running ones. Without
	// this, a Read from the source node's fetch goroutine can pass
	// preparePluginCall (plugin still set) and wg.Add(1) while wg.Wait below
	// is already running, so it reaches the plugin as Teardown tears it down:
	// a data race on the WaitGroup that the race detector reports (about 1 in
	// 300 runs of TestPoisonRecord_DefaultDLQ_RecoversForever), and a call on
	// a closed plugin. A call refused here persists nothing, so its records
	// replay (invariant 3, at-least-once).
	s.Instance.Lock()
	if s.plugin == nil {
		s.Instance.Unlock()
		return plugin.ErrPluginNotRunning
	}
	s.pluginClosing = true
	s.Instance.Unlock()
	if s.testBeforePluginWait != nil {
		s.testBeforePluginWait()
	}

	// wait for any calls to the plugin to stop running (e.g. Stop, or a Read
	// that was blocked waiting for a record that will never come, now
	// unblocked by the stopStream call above)
	s.wg.Wait()

	s.Instance.Lock()
	defer s.Instance.Unlock()
	if s.plugin == nil {
		return plugin.ErrPluginNotRunning
	}

	s.Instance.logger.Debug(ctx).Msg("tearing down source connector plugin")
	_, err := s.plugin.Teardown(ctx, pconnector.SourceTeardownRequest{})

	s.plugin = nil
	s.Instance.connector = nil
	s.Instance.persister.ConnectorStopped()

	// A final position write that failed during teardown (reportPersistError)
	// means the stop was not clean: the last positions are not durable and
	// their acks were withheld. Report it rather than a successful teardown.
	s.ackMu.Lock()
	persistErr := s.pendingPersistErr
	s.ackMu.Unlock()
	if persistErr != nil {
		persistErr = cerrors.Errorf("failed to persist source connector position during teardown: %w", persistErr)
	}

	if err != nil {
		return cerrors.Join(cerrors.Errorf("could not tear down source connector plugin: %w", err), persistErr)
	}
	if persistErr != nil {
		return persistErr
	}

	s.Instance.logger.Info(ctx).Msg("source connector plugin successfully torn down")
	return nil
}

func (s *Source) Read(ctx context.Context) ([]opencdc.Record, error) {
	cleanup, err := s.preparePluginCall()
	defer cleanup()
	if err != nil {
		return nil, err
	}

	if s.stream == nil {
		return nil, cerrors.Errorf("source stream not open: %w", connectorPlugin.ErrStreamNotOpen)
	}

	// stream.Recv does not observe ctx, so it runs in its own goroutine and
	// Read selects on its result and ctx.Done(). A receive whose Read was
	// canceled stays pending and is picked up by the next Read, so records
	// the plugin sends in the meantime are not dropped.
	if s.pendingRecv == nil {
		s.pendingRecv = s.recv()
	}
	var res recvResult
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res = <-s.pendingRecv:
		s.pendingRecv = nil
	}
	resp, err := res.resp, res.err
	if err != nil {
		// A connector-declared fatal code degrades the pipeline instead of
		// letting the error recovery restart it (#3789).
		return nil, classifySourceError(err)
	}

	now := strconv.FormatInt(time.Now().UnixNano(), 10)
	// Index into the slice: a range variable is a copy, so sanitizing &r
	// would drop every assignment to the record itself (#3107).
	for i := range resp.Records {
		s.sanitizeRecord(&resp.Records[i], now)
	}

	s.Instance.inspector.Send(ctx, resp.Records)
	return resp.Records, nil
}

// recvResult is the outcome of a single stream.Recv call.
type recvResult struct {
	resp pconnector.SourceRunResponse
	err  error
}

// recv starts a stream.Recv call in a separate goroutine and returns a channel
// that receives its result. The call is tracked in wg, so Teardown waits for
// it (it returns once stopStream closes the stream) before tearing down the
// plugin. It must only be called while a plugin call is in flight (see
// preparePluginCall).
func (s *Source) recv() <-chan recvResult {
	ch := make(chan recvResult, 1)
	stream := s.stream
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		resp, err := stream.Recv()
		ch <- recvResult{resp: resp, err: err}
	}()
	return ch
}

// Ack acknowledges that the records at the given positions were fully
// processed downstream (or routed to the DLQ, from the caller's point of
// view — see funnel.Worker.Ack/Nack). It does not send the ack to the plugin
// synchronously.
//
// Invariant 1: ack only after the resulting position is durably persisted.
// The plugin ack (stream.Send, driven from onPersistFlushed) is deferred
// until the persister confirms this exact call's resulting state write has
// been durably flushed. This is Approach A from
// docs/design-documents/20260723-source-ack-persist-ordering-fix.md: a
// plugin's own upstream commit — e.g. a Postgres replication slot's
// confirmed_flush_lsn advance, which frees WAL for recycling — must never be
// triggered before Conduit's own crash-recoverable record of that position
// exists on disk, or a crash in between loses the position while the
// upstream has already discarded the data (sev-0, see
// docs/postmortems/20260723-source-ack-persist-ordering.md). Do not
// reintroduce a synchronous stream.Send here without re-reading that design
// doc.
//
// The persister's debounce/batching (persister.go's DefaultPersisterDelayThreshold
// / DefaultPersisterBundleCountThreshold) is unchanged by this — durability
// still lands on the same schedule it always did. What changes is that the
// plugin only learns about it once it's true, which delays a pruning
// upstream's WAL/log retention release by up to one debounce interval —
// bounded, tunable, and the entire trade this fix makes (see the design
// doc's Decision section).
func (s *Source) Ack(ctx context.Context, p []opencdc.Position) error {
	n := len(p)
	// Bytes are the sum of len(position): one sequential pass over the slice
	// headers (a few microseconds for 8,192 positions). int64 so linux/386
	// cannot wrap.
	var b int64
	for _, pos := range p {
		b += int64(len(pos))
	}
	// Invariant 7 / #3446: bound the positions and position bytes admitted but
	// not yet received by the plugin, so a plugin that acks slower than records
	// are delivered slows the pipeline instead of growing memory until the
	// process is killed. The wait holds no lock and no wg slot (see admitAck,
	// where the guard markers sit on the wait itself).
	if err := s.admitAck(ctx, n, b); err != nil {
		return err
	}
	s.notePositionBytes(p)
	// Until the positions are queued in pendingAcks they are this call's to
	// release; once queued, delivery (or teardown) releases them.
	owned := true
	defer func() {
		if owned {
			s.ackMu.Lock()
			// guard: source-ack-bytes-release-unregistered tests=^TestSource_AckBacklogBytesReturnToZero$
			s.releaseAckLocked(n, b)
			s.ackMu.Unlock()
		}
	}()

	cleanup, err := s.preparePluginCall()
	defer cleanup()
	if err != nil {
		return err
	}

	if s.stream == nil {
		return cerrors.Errorf("source stream not open: %w", connectorPlugin.ErrStreamNotOpen)
	}

	// lock as we are updating the state and leave it locked so the persister
	// can safely prepare the connector before it stores it
	s.Instance.Lock()
	defer s.Instance.Unlock()
	s.Instance.setState(SourceState{Position: p[len(p)-1]})

	// Invariant 4 (per-partition/per-connector ordering): queue this ack
	// under the same lock used to update state and register the persist
	// call, so pendingAcks is always populated in exactly the order Ack is
	// called — see the seq field doc for why a purely-internal counter,
	// not the opaque Position, is what onPersistFlushed uses to know what
	// it may safely release to the plugin.
	s.ackMu.Lock()
	s.nextAckSeq++
	seq := s.nextAckSeq
	s.pendingAcks = append(s.pendingAcks, pendingAck{seq: seq, positions: p, bytes: b})
	s.ackPendingBytes += b
	s.ackUnrequestedBytes += b
	owned = false
	s.ackMu.Unlock()

	// The call covers every position in the batch (len(p)), so the persister's
	// count threshold bounds positions, not calls.
	err = s.Instance.persister.Persist(ctx, s.Instance, len(p), func(err error) {
		s.onPersistFlushed(seq, err)
	})
	if err != nil {
		return cerrors.Errorf("failed to persist source connector: %w", err)
	}
	return nil
}

// onPersistFlushed is invoked by connector.Persister once the state write
// registered by the Ack call that produced sequence number seq has either
// been durably committed (err == nil) or failed (err != nil). It is called
// from within a goroutine that persister.go's flushNow's callbackWg tracks,
// so any deferred plugin-ack this method sends is awaited by
// Persister.WaitPendingWrites — see that method's doc for why that matters
// for graceful shutdown (invariant 7).
//
// seq need not be the exact Ack call whose PersistCallback the persister
// happened to retain (Persister.Persist's batch map keeps only the LAST
// callback registered for a connector before a flush runs, see persister.go)
// — since Source.Ack always writes the connector's cumulative, monotonically
// advancing SourceState.Position, whichever flush actually lands durably
// necessarily covers every seq up to (and including) the one it was
// registered for. Flush confirmations can also arrive out of order (case:
// a later-registered flush's transaction happens to finish before an
// earlier one still in flight); durableAckSeq only ever advances forward
// and pendingAcks is drained from its head up to whatever the current
// durableAckSeq permits, so out-of-order arrival can only make this method
// a safe no-op for a seq already covered by a previous call — never a
// double-send and never a gap.
func (s *Source) onPersistFlushed(seq uint64, err error) {
	if err != nil {
		// Invariant 1: never ack the plugin for a write that did not durably
		// land. The queued positions stay queued and are not handed to the
		// delivery goroutine. A later successful flush of this connector
		// writes its cumulative (later) position, which covers these seqs, so
		// releasing them then is safe; until then nothing is sent.
		// Invariant 3: the failure is surfaced, not dropped (#2925).
		s.reportPersistError(seq, err)
		return
	}

	appended := false
	s.ackMu.Lock()
	if seq > s.durableAckSeq {
		s.durableAckSeq = seq
	}
	if s.pendingPersistErr != nil && s.durableAckSeq >= s.pendingPersistErrSeq {
		// A later cumulative state landed; the earlier failure no longer
		// leaves anything undurable (see reportPersistError).
		s.pendingPersistErr = nil
	}
	i := 0
	for ; i < len(s.pendingAcks) && s.pendingAcks[i].seq <= s.durableAckSeq; i++ {
		// Approach A2: hand the durable positions to the dedicated per-source
		// delivery goroutine (deliverDeferredAcks) in FIFO order instead of
		// sending them to the plugin inline here. Appending under ackMu keeps
		// enqueue order identical to drain order (invariant 4) and returns
		// fast — this callback runs in connector.Persister's shared callbackWg
		// goroutine, so it must not block on a (retryable, possibly-slow)
		// stream.Send (that would widen the process-wide flush blast radius
		// #2680 flagged). If Teardown has already begun draining
		// (deferredAckClosed), the positions are still durable, so dropping
		// their ack now is benign — restart re-delivers.
		pa := s.pendingAcks[i]
		// The unit is durable: it is no longer pending. A skipped wake here
		// is safe, because it can only turn the flush condition from true to
		// false.
		s.ackPendingBytes -= pa.bytes
		// Exact: a request sets ackFlushReqSeq to nextAckSeq, so every unit
		// appended before it is on the requested side, and only a unit
		// appended after it (seq > ackFlushReqSeq) is still in
		// ackUnrequestedBytes. A would-be negative value is drift.
		if pa.seq > s.ackFlushReqSeq {
			s.ackUnrequestedBytes -= pa.bytes
			if s.ackUnrequestedBytes < 0 {
				s.ackAccountingErrorLocked("unrequested bytes went below zero")
				s.ackUnrequestedBytes = 0
			}
		}
		if s.ackPendingBytes < 0 {
			s.ackAccountingErrorLocked("pending bytes went below zero")
			s.ackPendingBytes = 0
		}
		if !s.deferredAckClosed {
			s.deferredAckQueue = append(s.deferredAckQueue, ackUnit{positions: pa.positions, bytes: pa.bytes})
			appended = true
		} else {
			// Not delivered (teardown has closed the queue): it leaves the
			// backlog here, or a waiter could never be admitted.
			// guard: source-ack-bytes-release-closed tests=^TestSource_AckBacklogBytesReturnToZero$
			s.releaseAckLocked(len(pa.positions), pa.bytes)
		}
	}
	s.pendingAcks = s.pendingAcks[i:]
	s.ackMu.Unlock()

	if appended {
		s.signalDelivery()
	}
}

// reportPersistError surfaces a failed position/state write for this source.
// While the plugin is running it sends err on errs, which the source node
// reads and turns into a pipeline failure. Once persistErrs is stopped
// (teardown started, or Open failed) nothing reads errs, so the error is
// kept for Teardown to return, unless a flush that reached supersededAt has
// already landed since. It never blocks forever: it runs inside a persister
// callback (see persistErrReporter).
//
// Invariant 3: a failed position write is surfaced, never dropped silently,
// while it still leaves positions undurable.
func (s *Source) reportPersistError(supersededAt uint64, err error) {
	if s.persistErrs.send(err) {
		return
	}
	s.ackMu.Lock()
	superseded := s.durableAckSeq >= supersededAt
	if !superseded {
		s.pendingPersistErr = cerrors.Join(s.pendingPersistErr, err)
		s.pendingPersistErrSeq = max(s.pendingPersistErrSeq, supersededAt)
	}
	s.ackMu.Unlock()
	if superseded {
		s.Instance.logger.Warn(context.Background()).Err(err).
			Msg("source connector position write failed, but a later write has already landed; nothing is left undurable")
		return
	}
	s.Instance.logger.Err(context.Background(), err).
		Msg("failed to persist source connector position while stopping; its pending acks were not sent to the plugin")
}

// signalDelivery wakes the deferred-ack delivery goroutine without blocking.
// deferredAckSignal is buffered (size 1); a non-blocking send is sufficient
// because deliverDeferredAcks always drains the whole queue on each wakeup, so
// at most one pending wakeup ever needs to be latched.
func (s *Source) signalDelivery() {
	select {
	case s.deferredAckSignal <- struct{}{}:
	default:
	}
}

// deliverDeferredAcks is the dedicated per-source ack-delivery goroutine
// (Approach A2, docs/design-documents/
// 20260728-snapshot-handoff-deferred-ack-deadlock.md). It reads the FIFO
// deferredAckQueue that onPersistFlushed populates and delivers each durable
// position set to the plugin, in order, retrying transient failures while the
// plugin is running (see deliverOneAck). It exists so a snapshot-gating source
// (e.g. Postgres), which blocks its own progress until the snapshot-boundary
// ack is delivered, can never lose that ack to a transient send failure — the
// pre-A2 code logged-and-dropped it, which for such a source is a permanent
// handoff deadlock + silent post-snapshot CDC loss (invariant 3).
//
// It is started in Open (after run has set stream/streamCtx) and exits once
// Teardown has set deferredAckClosed and it has drained everything queued
// before that point. On exit it closes deliveryDone, which Teardown joins to
// guarantee no leak.
func (s *Source) deliverDeferredAcks() {
	defer close(s.deliveryDone)
	for {
		s.ackMu.Lock()
		queue := s.deferredAckQueue
		s.deferredAckQueue = nil
		closed := s.deferredAckClosed
		s.ackMu.Unlock()

		for _, unit := range queue {
			s.deliverOneAck(unit.positions)
			// Whatever the outcome (delivered, io.EOF, exhausted, dropped in
			// teardown) these positions are done: release them so admitAck
			// can make progress without any further Ack (liveness, #3446).
			s.ackMu.Lock()
			// guard: source-ack-bytes-release-delivered tests=^TestSource_AckBacklogBytesReturnToZero$
			s.releaseAckLocked(len(unit.positions), unit.bytes)
			s.ackMu.Unlock()
		}

		if len(queue) > 0 {
			// We may have raced a producer that enqueued more while we were
			// delivering; re-check the queue before parking.
			continue
		}
		if closed {
			// Teardown has closed the queue and we have drained everything
			// enqueued before it did (onPersistFlushed stops enqueuing once
			// deferredAckClosed is set, all under ackMu, so there is nothing
			// left to come). Exit.
			return
		}
		// Nothing to do; park until a producer (or Teardown) signals. The
		// signal is latched (buffered size 1) and sent after the enqueue/close
		// under ackMu, so this can never miss a wakeup.
		<-s.deferredAckSignal
	}
}

// deliverOneAck delivers one previously-queued Ack call's positions to the
// plugin now that the resulting position is known durable.
//
// Invariant 3 (at-least-once) at a snapshot→CDC handoff: while the plugin is
// running, a transient stream.Send failure is RETRIED with bounded backoff
// until it succeeds — it is NOT dropped. A snapshot-gating source emits no
// further records until it receives the snapshot-boundary ack, so there is no
// "next ack" to carry a dropped one; dropping it deadlocks the handoff and
// silently loses all post-snapshot CDC. If the retries exhaust while the
// plugin is genuinely running (a broken stream, not teardown), the error is
// escalated via errs — safe, because the node is reading errs while running;
// a loud failure of an already-broken connector is correct.
//
// During teardown the calculus flips back to #2680's proven-safe behavior: the
// position is already durable, so a failed/undelivered ack is a benign
// duplicate on restart, never a gap. So once teardown has begun (tearingDown
// set, or streamCtx canceled by stopStream), an exhausted/failed send is
// dropped and NEVER escalated — escalating during teardown would block on the
// unbuffered errs channel that nothing is reading, a self-inflicted deadlock.
// The stream must stay open during Teardown's bounded drain (Teardown cancels
// streamCtx only after that drain) precisely so these final sends can succeed.
//
// A Send that fails with io.EOF is never retried, running or tearing down: the
// plugin has ended the stream, so the ack cannot be delivered by any retry.
// It stays undelivered (see onAckStreamClosed), which is the same benign
// duplicate-on-restart outcome as a teardown drop, reached without spending
// the teardown budget on backoff (#2900).
func (s *Source) deliverOneAck(positions []opencdc.Position) {
	attempt := 0
	for {
		cleanup, err := s.preparePluginCall()
		if err != nil {
			// Plugin already torn down; benign (position durable).
			cleanup()
			return
		}
		if s.stream == nil {
			cleanup()
			return
		}
		sendErr := s.stream.Send(pconnector.SourceRunRequest{AckPositions: positions})
		cleanup()
		if sendErr == nil {
			return // delivered
		}

		// If the stream is already being torn down, every further send will
		// resolve to ctx.Canceled the same way; stop retrying and drop
		// (benign — the position is durable, restart re-delivers).
		if s.streamTornDown() {
			return
		}

		// io.EOF means the plugin side ended the stream (its Run returned).
		// That is terminal on both transports: gRPC's SendMsg returns io.EOF
		// once the server has finished the RPC and on every Send after it,
		// and the in-memory builtin stream does the same once closed. No
		// retry can deliver this ack, so retrying only burned Teardown's
		// whole budget (#2900).
		if cerrors.Is(sendErr, io.EOF) {
			s.onAckStreamClosed(positions, sendErr)
			return
		}

		attempt++
		if attempt >= s.maxDeferredAckRetries() {
			// Retries exhausted. Escalate only if the plugin is genuinely
			// running (not tearing down): during teardown, dropping is benign
			// and escalating would deadlock on errs.
			if !s.tearingDown.Load() {
				s.Instance.logger.Warn(context.Background()).Err(sendErr).
					Msg("exhausted retries delivering deferred ack to a running source connector plugin; escalating (stream appears broken)")
				s.escalateDeferredAckFailure(sendErr)
			}
			return
		}

		s.Instance.logger.Debug(context.Background()).Err(sendErr).
			Int("attempt", attempt).
			Msg("transient failure delivering deferred ack to running source connector plugin; retrying")
		if !s.backoffDeferredAck(attempt) {
			// Backoff aborted because the stream was torn down; drop (benign).
			return
		}
	}
}

// onAckStreamClosed handles a deferred ack whose Send failed because the
// plugin ended the run stream. The ack is not delivered and is not retried.
//
// Invariant 1 still holds: nothing was sent, so the plugin was never told it
// may commit past these positions upstream. Invariant 3 holds because the
// positions are already durable in Conduit: on restart the plugin is opened
// from them, and anything its upstream had not committed is read again (a
// duplicate, never a gap).
//
// It is deliberately not escalated on errs. The stream ending is already
// surfaced by Read: the node is always reading, and Recv on an ended stream
// returns the plugin's own error (or io.EOF for a clean return). An escalated
// io.EOF here would race that real cause to the node and could win, so a
// fatal plugin error would be reported as a retryable EOF and the pipeline
// would recover instead of degrading (#1659 is about exactly that cause).
//
// The first such failure is logged as a warning; later acks on the same
// ended stream are logged at debug level only.
func (s *Source) onAckStreamClosed(positions []opencdc.Position, sendErr error) {
	if !s.ackStreamClosed.CompareAndSwap(false, true) {
		s.Instance.logger.Debug(context.Background()).
			Int("positions", len(positions)).
			Msg("source connector plugin closed its stream; deferred ack not delivered")
		return
	}
	s.Instance.logger.Warn(context.Background()).Err(sendErr).
		Int("positions", len(positions)).
		Msg("source connector plugin closed its stream before acks could be delivered; the plugin will replay from the last durable position on restart")
}

// streamTornDown reports whether the plugin stream's context has been canceled
// (by stopStream in Teardown or run's error path). Once it has, a stream.Send
// resolves to ctx.Canceled rather than an actual delivery, so the delivery
// goroutine treats this as "teardown, stop retrying, drop benign".
func (s *Source) streamTornDown() bool {
	if s.streamCtx == nil {
		return false
	}
	select {
	case <-s.streamCtx.Done():
		return true
	default:
		return false
	}
}

// escalateDeferredAckFailure surfaces a deferred-ack delivery failure to the
// node via errs. It gives up as soon as Teardown starts (persistErrs stopped:
// the node has stopped reading errs) or the stream is canceled, so the
// delivery goroutine never blocks forever. Giving up at Teardown's start, not
// only at stopStream, matters: stopStream runs after Teardown's drain wait,
// which waits for this goroutine, so an escalation that waited for stopStream
// held up the drain for the whole teardown budget (#2900).
func (s *Source) escalateDeferredAckFailure(err error) {
	if s.testEscalating != nil {
		s.testEscalating()
	}
	var streamDone <-chan struct{}
	if s.streamCtx != nil {
		streamDone = s.streamCtx.Done()
	}
	select {
	case s.errs <- err:
	case <-s.persistErrs.stopped:
		s.Instance.logger.Warn(context.Background()).Err(err).
			Msg("source connector is tearing down; deferred ack delivery failure not escalated")
	case <-streamDone:
	}
}

// maxDeferredAckRetries returns the per-source retry bound, honoring a
// test-only override (see the deferredAckMaxRetries field).
func (s *Source) maxDeferredAckRetries() int {
	if s.deferredAckMaxRetries > 0 {
		return s.deferredAckMaxRetries
	}
	return DefaultDeferredAckMaxRetries
}

// backoffDeferredAck sleeps the exponential backoff for the given retry
// attempt (capped, honoring the deferredAckBackoffCap test override), aborting
// early if the stream is torn down. It returns false if the sleep was aborted
// (the caller should stop retrying), true if it elapsed normally.
func (s *Source) backoffDeferredAck(attempt int) bool {
	backoffCap := s.deferredAckBackoffCap
	if backoffCap <= 0 {
		backoffCap = DefaultDeferredAckBackoffCap
	}
	d := backoffCap
	if attempt >= 1 {
		if shift := attempt - 1; shift < 62 {
			if candidate := DefaultDeferredAckBackoffInitial << uint(shift); candidate > 0 && candidate < backoffCap {
				d = candidate
			}
		}
	}

	timer := time.NewTimer(d)
	defer timer.Stop()
	if s.streamCtx == nil {
		<-timer.C
		return true
	}
	select {
	case <-timer.C:
		return true
	case <-s.streamCtx.Done():
		return false
	}
}

// waitDeliveryDrain waits, bounded by timeout, for the deferred-ack delivery
// goroutine to finish delivering everything queued before Teardown closed the
// queue and to exit. On timeout it logs and returns so Teardown can proceed
// (stopStream then makes the goroutine finish fast; any still-undelivered ack
// degrades to a benign duplicate on restart, never a gap).
func (s *Source) waitDeliveryDrain(ctx context.Context, timeout time.Duration) {
	if s.deliveryDone == nil {
		return
	}
	if timeout < 0 {
		timeout = 0
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-s.deliveryDone:
	case <-ctx.Done():
		s.warnDeliveryDrainTimedOut(ctx)
	case <-timer.C:
		// Double-check it didn't just finish to avoid a spurious warning when
		// the goroutine exits at almost exactly the deadline.
		select {
		case <-s.deliveryDone:
		default:
			s.warnDeliveryDrainTimedOut(ctx)
		}
	}
}

func (s *Source) warnDeliveryDrainTimedOut(ctx context.Context) {
	s.Instance.logger.Warn(ctx).
		Msg("gave up draining pending deferred acks within the teardown budget; proceeding with teardown (safe: at worst a benign duplicate on restart, never a gap — see Teardown's doc comment)")
}

func (s *Source) OnDelete(ctx context.Context) (err error) {
	// The lock is taken before LastActiveConfig is read: Open writes it (and
	// Instance.connector) while holding the write lock, so reading it
	// unsynchronized races with a concurrent start.
	s.Instance.Lock()
	defer s.Instance.Unlock()

	if s.Instance.LastActiveConfig.Settings == nil {
		return nil // the connector was never started, nothing to trigger
	}

	s.Instance.logger.Debug(ctx).Msg("dispensing source connector plugin")
	s.plugin, err = s.dispenser.DispenseSource()
	if err != nil {
		return err
	}

	_, err = s.triggerLifecycleEvent(ctx, s.Instance.LastActiveConfig.Settings, nil)

	// call teardown to close plugin regardless of the error
	_, tdErr := s.plugin.Teardown(ctx, pconnector.SourceTeardownRequest{})

	s.plugin = nil

	err = cerrors.LogOrReplace(err, tdErr, func() {
		s.Instance.logger.Err(ctx, tdErr).Msg("could not tear down source connector plugin")
	})
	if err != nil {
		// Redacted here, as in configure, open and run: the plugin's error
		// text can echo the resolved settings this event was built from, and
		// those carry env-expanded secrets (#2566).
		return cerrors.Errorf("could not trigger lifecycle event: %w", s.Instance.redactError(err))
	}

	return nil
}

// preparePluginCall makes sure the plugin is running and registers a new plugin
// call in the wait group. The returned function should be called in a deferred
// statement to signal the plugin call is over.
func (s *Source) preparePluginCall() (func(), error) {
	s.Instance.RLock()
	defer s.Instance.RUnlock()
	if s.plugin == nil {
		return func() { /* do nothing */ }, plugin.ErrPluginNotRunning
	}
	// Invariant 3: no plugin call may start once Teardown is waiting for the
	// in-flight ones; wg.Add concurrent with wg.Wait is a race, and the call
	// would run against a plugin that is being torn down.
	// guard: source-teardown-refuses-new-plugin-calls tests=^TestSource_Teardown_RefusesPluginCallsWhileDraining$
	if s.pluginClosing {
		return func() { /* do nothing */ }, plugin.ErrPluginNotRunning
	}
	// increase wait group so Teardown knows a call to the plugin is running
	s.wg.Add(1)
	return s.wg.Done, nil
}

// state returns the SourceState for this connector, or a
// CodeConnectorLifecycleStateUnknown error when the stored state is of another
// type (see sourceStateOf).
func (s *Source) state() (SourceState, error) {
	return sourceStateOf(s.Instance)
}

func (s *Source) configure(ctx context.Context) error {
	s.Instance.logger.Trace(ctx).Msg("configuring source connector plugin")
	settings, err := s.Instance.pluginSettings(s.Instance.Config.Settings, useConfigure, nil)
	if err != nil {
		return cerrors.Errorf("could not resolve source connector settings: %w", err)
	}
	_, err = s.plugin.Configure(ctx, pconnector.SourceConfigureRequest{Config: settings})
	if err != nil {
		return cerrors.Errorf("could not configure source connector plugin: %w", connectorPlugin.MapSDKCode(s.Instance.redactError(err)))
	}
	return nil
}

func (s *Source) open(ctx context.Context) error {
	s.Instance.logger.Trace(ctx).Msg("opening source connector plugin")
	st, err := s.state()
	// Invariant 2 (#3813): the plugin is opened only at a position read from
	// a SourceState; any other stored type refuses the start with a coded
	// error, never a panic and never a start from no position.
	// guard: connector-source-open-refuses-unknown-state tests=^TestSource_Open_UnknownStateType_DoesNotPanic$
	if err != nil {
		return err
	}
	_, err = s.plugin.Open(ctx, pconnector.SourceOpenRequest{
		Position: st.Position,
	})
	if err != nil {
		return cerrors.Errorf("could not open source connector plugin: %w", s.Instance.redactError(err))
	}
	return nil
}

func (s *Source) run(ctx context.Context) error {
	s.Instance.logger.Trace(ctx).Msg("running source connector plugin")
	ctx, stopStream := context.WithCancel(ctx)
	stream := s.plugin.NewStream()
	err := s.plugin.Run(ctx, stream)
	if err != nil {
		stopStream()
		return cerrors.Errorf("could not run source connector plugin: %w", s.Instance.redactError(err))
	}
	s.stream = stream.Client()
	s.pendingRecv = nil
	s.stopStream = stopStream
	s.streamCtx = ctx
	return nil
}

// activateConfig delivers the lifecycle event Open owes the plugin, if any,
// and records the start durably as LastActiveConfig before Open goes on to
// open the plugin (see lifecycle_config.go, #3813, and
// lifecycle_provenance.go, #3816).
//
// A first start records the config whether the plugin implemented "created"
// or answered Unimplemented, and a first start with no settings records an
// empty settings map. So once a source has started, a later plugin that
// implements the events gets "updated" or nothing, never "created". A later
// start with a changed config records it only when the plugin acknowledged
// "updated": after an Unimplemented answer the old LastActiveConfig stays, so
// a plugin that implements the events later still gets "updated" from the
// config it last acknowledged (#3832).
//
// A source with no LastActiveConfig is decided from its stored state:
//
//   - a stored position: it already ran, so it does not get "created"; its
//     LastActiveConfig is backfilled with the current config instead
//     (sourceHasStoredProgress);
//   - no position and not FirstStartPending (not created by a version that
//     records starts): it may have run under an older version, so it is
//     refused with CodeConnectorLifecycleProvenanceUnknown unless the
//     operator confirmed its first start
//     (connectors.lifecycle.confirm-first-start);
//   - otherwise it is new and gets "created".
func (s *Source) activateConfig(ctx context.Context) error {
	// Invariant 3 (#3813): refused while the connector is being deleted (a
	// write would bring its record back), and while an earlier start's write
	// is in flight (memory already holds the new LastActiveConfig; deciding
	// from it would deliver no event and open the plugin with nothing durable).
	// guard: connector-source-refuses-pending-active-config tests=^TestSource_Open_RefusedWhileActiveConfigWritePending$
	if err := s.Instance.checkActiveConfigWrite(); err != nil {
		return err
	}
	last := s.Instance.LastActiveConfig.Settings
	current := eventSettings(last, s.Instance.Config.Settings)
	if last == nil {
		// The state is checked whatever the settings are; only the backfill
		// and the provenance check (and, in triggerLifecycleEvent, the event)
		// depend on them.
		existing, err := sourceHasStoredProgress(s.Instance)
		// Invariant 3 (#3813): state that cannot be read as a position
		// refuses the start; guessing "new" would deliver "created" to a
		// source that may already have run.
		// guard: connector-source-lifecycle-unknown-state-fails-closed tests=^TestSource_Open_UnknownStateTypeWithoutLastActiveConfig_Refuses$
		if err != nil {
			return err
		}

		// Invariant 3 (#3813): a source that already holds a position is not
		// new; "created" would tell its plugin to start as if for the first
		// time (Kinesis startFromLatest: at the tip of the stream, skipping
		// records).
		// guard: connector-source-lifecycle-backfill-skips-created tests=^TestSource_Open_StoredPositionWithoutLastActiveConfig_Backfills$
		if existing && current != nil {
			s.Instance.logger.Info(ctx).
				Msg("source connector has a stored position but no last active config (created before lifecycle events, " +
					"by a plugin without them, or imported); recording the current config as active without delivering " +
					"the \"created\" lifecycle event")
			return s.Instance.persistActiveConfig(ctx)
		}

		if !existing && current != nil {
			if err := s.checkProvenance(ctx); err != nil {
				return err
			}
		}
	}

	delivered, err := s.triggerLifecycleEvent(ctx, last, current)
	if err != nil {
		return err
	}
	if s.isEqual(last, current) && last != nil {
		return nil // started before with this config: nothing to record
	}
	// Invariant 3 (#3832): a config change the plugin did not acknowledge is
	// not recorded. With a LastActiveConfig and a different config the event
	// is "updated" (eventSettings never returns nil here), so not delivered
	// means the plugin answered Unimplemented. Recording the new config would
	// hide the change for good: a later plugin that implements the events
	// would compare the new config with itself and never get "updated A to
	// B", so its cleanup of what A held (a slot, a publication) never runs.
	// Keeping A costs a plugin that never implements the events one more
	// Unimplemented "updated" per start, nothing else.
	// guard: connector-source-unimplemented-update-keeps-active-config tests=^TestSource_Open_UnimplementedUpdate_KeepsActiveConfig$
	if !delivered && last != nil {
		s.Instance.logger.Info(ctx).
			Msg("source connector plugin does not implement lifecycle events; keeping the last active config, " +
				"so the plugin gets the \"updated\" lifecycle event once it implements them")
		return nil
	}
	// Invariant 3 (#3813, #3816): the start is durable before the plugin
	// opens, whether the plugin got the event or answered Unimplemented to
	// "created" (triggerLifecycleEvent then returns no error and false), and
	// with no settings at all (recorded as an empty map). A crash after this
	// point cannot deliver "created" again; a crash before it repeats it
	// before anything was read. Not recording an Unimplemented first start
	// made a later plugin upgrade get "created" after the source had run
	// (#3816).
	// guard: connector-source-lifecycle-config-durable-before-open tests=^TestSource_Open_(ActiveConfigDurableBeforePluginOpen|UnimplementedLifecycle_RecordsStart)$
	err = s.Instance.persistActiveConfig(ctx)
	return err
}

// checkProvenance refuses the start of a source with no LastActiveConfig, no
// stored position and no FirstStartPending, unless the operator confirmed that it never started (#3816). It is called
// only when "created" would otherwise be delivered.
func (s *Source) checkProvenance(ctx context.Context) error {
	t := s.Instance.lifecycleTracking
	if !t.provenanceUnknown(s.Instance) {
		return nil
	}
	// Invariant 3 (#3816): fail closed. Conduit cannot tell this source from
	// one an older version started without recording it, and "created" makes
	// a connector start as if for the first time (Kinesis startFromLatest:
	// at the tip, skipping what it had not acked). Only the operator's
	// confirmation for this connector lets it through.
	// guard: connector-source-provenance-unknown-refuses tests=^TestSource_Open_PreTrackingWithoutPositionOrStart_Refuses$
	if !t.confirmed[s.Instance.ID] {
		return provenanceError(s.Instance)
	}
	s.Instance.logger.Warn(ctx).
		Msgf("source connector has no stored position and no recorded start, and was not created by a Conduit "+
			"version that records starts; %s confirms it has never started, so it gets the \"created\" lifecycle event",
			ConfirmFirstStartConfigPath)
	return nil
}

func (s *Source) triggerLifecycleEvent(ctx context.Context, oldConfig, newConfig map[string]string) (ok bool, err error) {
	if s.isEqual(oldConfig, newConfig) {
		return false, nil // nothing to do, last active config is the same as current one
	}

	// Invariant (settings boundary): the plugin gets the same vetted, resolved
	// settings it gets in Configure, never the raw stored text. A refusal here
	// (for example a ${VAR} the operator has not allowed) fails the event.
	oldConfig, err = s.Instance.pluginSettings(oldConfig, useEvent, nil)
	if err != nil {
		if newConfig == nil {
			// "deleted": a setting that no longer resolves (a ${VAR} that left
			// env.allow, or a path outside the allowed directories) must not
			// make the connector undeletable. The plugin is not told, so its
			// own cleanup (for example dropping a replication slot) does not
			// run and has to be done by hand. Only the error is logged, never
			// a setting value.
			s.Instance.logger.Warn(ctx).Err(err).
				Msg("skipping lifecycle event \"deleted\" on source connector plugin: its settings could not be resolved; plugin-side cleanup must be done manually")
			return false, nil
		}
		return false, cerrors.Errorf("could not resolve the previous connector settings for the lifecycle event: %w", err)
	}
	newConfig, err = s.Instance.pluginSettings(newConfig, useEvent, nil)
	if err != nil {
		return false, cerrors.Errorf("could not resolve the connector settings for the lifecycle event: %w", err)
	}

	defer func() {
		// Older connectors that predate the lifecycle methods return an
		// "Unimplemented" gRPC status, which the protocol client unwraps into
		// pconnector.ErrUnimplemented (a distinct sentinel from plugin.ErrUnimplemented,
		// despite the identical message). Match pconnector's sentinel so we stay
		// backwards compatible instead of fatally erroring. See issue #1999.
		if cerrors.Is(err, pconnector.ErrUnimplemented) {
			s.Instance.logger.Trace(ctx).Msg("lifecycle events not implemented on source connector plugin (it's probably an older connector)")
			err = nil // ignore error to stay backwards compatible
		}
	}()

	switch {
	// created
	case oldConfig == nil && newConfig != nil:
		s.Instance.logger.Trace(ctx).Msg("triggering lifecycle event \"created\" on source connector plugin")
		_, err := s.plugin.LifecycleOnCreated(ctx, pconnector.SourceLifecycleOnCreatedRequest{Config: newConfig})
		if err != nil {
			return false, cerrors.Errorf("error while triggering lifecycle event \"created\": %w", err)
		}
		return true, nil

	// updated
	case oldConfig != nil && newConfig != nil:
		s.Instance.logger.Trace(ctx).Msg("triggering lifecycle event \"updated\" on source connector plugin")
		_, err := s.plugin.LifecycleOnUpdated(ctx, pconnector.SourceLifecycleOnUpdatedRequest{
			ConfigBefore: oldConfig,
			ConfigAfter:  newConfig,
		})
		if err != nil {
			return false, cerrors.Errorf("error while triggering lifecycle event \"updated\": %w", err)
		}
		return true, nil

	// deleted
	case oldConfig != nil && newConfig == nil:
		s.Instance.logger.Trace(ctx).Msg("triggering lifecycle event \"deleted\" on source connector plugin")
		_, err := s.plugin.LifecycleOnDeleted(ctx, pconnector.SourceLifecycleOnDeletedRequest{Config: oldConfig})
		// guard: connector-source-delete-hook-marks-instance tests=^TestService_Restore_AfterDeleteHook$
		if !cerrors.Is(err, pconnector.ErrUnimplemented) {
			// Invariant 3 (#3137): the plugin got the event and may have
			// released what the position refers to, even if it failed. A
			// restored instance must not start from that position.
			s.Instance.deleteHookRan = true
		}
		if err != nil {
			return false, cerrors.Errorf("error while triggering lifecycle event \"deleted\": %w", err)
		}
		return true, nil

	// default should never happen
	default:
		// oldConfig/newConfig are connector settings and routinely carry
		// secrets (DB urls with embedded passwords, SASL credentials, access
		// keys). log.RedactAll redacts every value until per-parameter
		// sensitivity metadata exists - see pkg/foundation/log/redact.go.
		s.Instance.logger.Warn(ctx).
			Any("oldConfig", log.RedactAll(oldConfig)).
			Any("newConfig", log.RedactAll(newConfig)).
			Msg("unexpected combination of old and new config")
		// don't return an error when no event was triggered, strictly speaking
		// the action did not fail
		return false, nil
	}
}

// sanitizeRecord stamps the metadata Conduit guarantees on every record it
// reads from a source: opencdc.readAt (when the connector did not set it) and
// conduit.source.connector.id. It allocates the metadata map when the
// connector left it nil.
//
// It deliberately leaves nil Key, Payload.Before and Payload.After nil. nil is
// how "absent" travels through the engine and the SDK schema middleware, and
// a zero-length RawData is a valid, present encoding (an empty key, a
// zero-field record), so substituting one for the other would change what a
// record means. See #3107.
//
// Invariant 6: Conduit adds metadata here but never rewrites the record's key
// or payload.
func (s *Source) sanitizeRecord(r *opencdc.Record, now string) {
	if r.Metadata == nil {
		r.Metadata = make(opencdc.Metadata, 2)
	}
	if r.Metadata[opencdc.MetadataReadAt] == "" {
		r.Metadata[opencdc.MetadataReadAt] = now
	}
	if r.Metadata[opencdc.MetadataConduitSourceConnectorID] == "" {
		r.Metadata[opencdc.MetadataConduitSourceConnectorID] = s.Instance.ID
	}
}

func (*Source) isEqual(cfg1, cfg2 map[string]string) bool {
	if len(cfg1) != len(cfg2) {
		return false
	}
	for k, v := range cfg1 {
		if w, ok := cfg2[k]; !ok || v != w {
			return false
		}
	}
	return (cfg1 != nil) == (cfg2 != nil)
}

// DefaultSourceAckBacklogLimit bounds the positions Source.Ack has admitted
// that the plugin has not yet received. A call that does not fit waits, unless
// the backlog is empty (so a single larger call is admitted alone). The backlog
// therefore never exceeds max(limit, largest single Ack). It must stay well
// above DefaultPersisterBundleCountThreshold, or a full backlog could be all
// positions waiting on the persister's timer (pinned by
// TestSource_LimitAboveBundleThreshold). See
// docs/design-documents/20261130-bounded-source-ack-backlog.md.
const DefaultSourceAckBacklogLimit = 40_000

// AckWaitCanceledError is returned by Source.Ack when its context ended while
// the call was waiting for the ack backlog to drain. Nothing was counted,
// queued or persisted for that call. Callers treat it as a stop, not a
// pipeline failure, so it never masks the real cause (#1659).
type AckWaitCanceledError struct {
	Err error
}

// AckWaitCanceledCode is the stable error code of AckWaitCanceledError.
const AckWaitCanceledCode = "CONNECTOR_SOURCE_ACK_WAIT_CANCELED"

func (e *AckWaitCanceledError) Error() string {
	return AckWaitCanceledCode + ": source ack canceled while waiting for the ack backlog to drain: " + e.Err.Error()
}

func (e *AckWaitCanceledError) Unwrap() error { return e.Err }

func (s *Source) ackLimit() int {
	if s.ackBacklogLimit > 0 {
		return s.ackBacklogLimit
	}
	return DefaultSourceAckBacklogLimit
}

// DefaultSourceAckBacklogBytes bounds the position bytes Source.Ack has
// admitted that the plugin has not yet received. The count bound alone does
// not bound memory: a Postgres position grows with its table count (14 KB at
// 200 tables, 544 MiB at 40,000 positions). A call of b bytes is admitted
// while ackBytes+b <= max(DefaultSourceAckBacklogBytes, 2*b), so the cap never
// admits less than two of the largest Acks in flight and a single Ack larger
// than the cap is admitted alone. Provisional until the 200-table benchmark
// arms have run. See
// docs/design-documents/20261130-bounded-source-ack-backlog.md, "Amendment: a
// byte bound".
const DefaultSourceAckBacklogBytes = 128 << 20

// ackBytesCap is the byte bound admitAck reads. The cap gauge is set from the
// same accessor, so what the harness scrapes is what admission uses.
func (s *Source) ackBytesCap() int64 {
	if s.ackBytesLimit > 0 {
		return s.ackBytesLimit
	}
	return DefaultSourceAckBacklogBytes
}

// ackFlushOnWait reports whether an Ack that waits on bytes asks the
// persister to flush. Always true in production; tests turn it off.
func (s *Source) ackFlushOnWait() bool { return !s.ackFlushOnWaitOff }

// ackWaitReason is the bound that held a waiting Ack. If both fail it is
// ackWaitBytes, the one flush-on-wait acts on.
type ackWaitReason int

const (
	ackWaitCount ackWaitReason = iota
	ackWaitBytes
)

func (r ackWaitReason) String() string {
	if r == ackWaitBytes {
		return "bytes"
	}
	return "count"
}

// admitAck waits until n positions and b bytes fit in the ack backlog, then
// counts them. The check, the increment and capturing the wake channel happen
// under one ackMu hold, so there is no lost wakeup and two callers cannot both
// pass a check only one fits. It runs before preparePluginCall and
// Instance.Lock: a wait holding a wg slot would deadlock Teardown's wg.Wait,
// and one holding Instance.Lock would deadlock the delivery goroutine's RLock.
func (s *Source) admitAck(ctx context.Context, n int, b int64) error {
	limit := s.ackLimit()
	capBytes := s.ackBytesCap()
	s.ackMu.Lock()
	waited := false
	reason := ackWaitCount
	var start time.Time
	for {
		park := false
		// Invariant 7 / #3446: wait while the call does not fit. Without this
		// wait the backlog of positions the plugin has not received is
		// unbounded.
		// guard: source-ack-backlog-bound tests=^TestSource_AckBacklogIsBounded$
		if s.ackReleases == 0 && !s.ackFinal && s.ackBacklog > 0 && s.ackBacklog+n > limit {
			park = true
			reason = ackWaitCount
		}
		// Invariant 7 / #3446 amendment: the same wait for bytes. The call is
		// admitted while held bytes plus its own fit under max(cap, 2*b); one
		// Ack larger than the cap is admitted when nothing is held.
		// guard: source-ack-backlog-byte-bound tests=^TestSource_AckBacklogBytesAreBounded$
		if s.ackReleases == 0 && !s.ackFinal && s.ackBytes+b > max(capBytes, 2*b) {
			park = true
			reason = ackWaitBytes
		}
		if !park {
			break
		}
		logFull := false
		backlog, held := s.ackBacklog, s.ackBytes
		if !waited {
			waited = true
			start = time.Now()
			logFull = s.ackBacklogFullLogLocked(start)
		}
		flush := s.requestAckFlushLocked(reason, b, capBytes)
		wake := s.ackWakeLocked()
		s.ackWaiters++
		reqSeq := s.ackFlushReqSeq
		s.ackMu.Unlock()
		if flush {
			s.Instance.logger.Debug(context.Background()).
				Uint64("registered_seq", reqSeq).
				Msg("source ack waiting on bytes: requesting a persister flush")
			go s.flushOnWait() //nolint:gosec // the flush is the persister's own background write; it must outlive ctx
		}
		if logFull {
			s.logAckBacklogFull(reason, backlog, limit, held, capBytes)
		}
		select {
		case <-wake:
		case <-ctx.Done():
			s.ackMu.Lock()
			s.ackWaiters--
			s.ackMu.Unlock()
			s.observeAckWait(start, reason)
			return &AckWaitCanceledError{Err: ctx.Err()}
		}
		s.ackMu.Lock()
		s.ackWaiters--
	}
	s.ackBacklog += n
	s.ackBytes += b
	backlog, held := s.ackBacklog, s.ackBytes
	s.ackMu.Unlock()
	s.setAckBacklogGauges(backlog, held)
	if waited {
		s.observeAckWait(start, reason)
	}
	return nil
}

// requestAckFlushLocked implements flush-on-wait: a waiter blocked on bytes asks
// the persister to flush when the pending bytes that no request has covered
// block it on their own. A flush frees no bytes; it makes pending units durable
// so delivery can drain them. Only the persister's own atomic batch write runs,
// so Invariants 1 and 5 are untouched. It reports whether the caller must start
// flushOnWait (the WaitGroup slot is already added). Requires ackMu.
func (s *Source) requestAckFlushLocked(reason ackWaitReason, b, capBytes int64) bool {
	// guard: source-ack-byte-wait-flushes tests=^TestSource_AckByteWaitFlushesPersister$
	if reason == ackWaitBytes && s.ackFlushOnWait() && !s.ackFlushOutstanding &&
		s.ackUnrequestedBytes > 0 && s.ackUnrequestedBytes+b > max(capBytes, 2*b) &&
		s.Instance != nil && s.Instance.persister != nil {
		// nextAckSeq, not the registered seq: it matches zeroing
		// ackUnrequestedBytes (every unit appended so far is now requested),
		// which keeps that counter exact. A unit appended but not yet
		// registered when Flush runs is covered by its own Persist arming
		// the timer, as before.
		s.ackFlushReqSeq = s.nextAckSeq
		s.ackUnrequestedBytes = 0
		s.ackFlushOutstanding = true
		s.ackFlushRequests++
		s.ackFlushWg.Add(1)
		return true
	}
	return false
}

// flushOnWait runs on its own goroutine so the waiter stays interruptible by
// its ctx and by a stop's release: Flush can block on the previous store write
// while it holds the persister's mutex. It wakes nobody when it returns, since
// the write has only been triggered; the wake for freed bytes comes from
// onPersistFlushed and delivery. It does wake waiters once, after clearing the
// outstanding mark, so a waiter refused a request meanwhile can ask again.
func (s *Source) flushOnWait() {
	defer s.ackFlushWg.Done()
	s.ackMu.Lock()
	s.ackFlushInFlight++
	s.ackFlushInFlightMax = max(s.ackFlushInFlightMax, s.ackFlushInFlight)
	s.ackMu.Unlock()
	s.Instance.persister.Flush(context.Background())
	if s.testAckFlushReturned != nil {
		s.testAckFlushReturned()
	}
	s.ackMu.Lock()
	s.ackFlushInFlight--
	s.ackFlushOutstanding = false
	// Invariant 7 / #3667: a waiter that parked while this flush was still
	// marked outstanding was refused its own flush request, and delivery has
	// nothing left to release when every held byte is a unit registered after
	// this request. Clearing the mark is the only event that lets that waiter
	// request one, so it must wake the waiters to re-evaluate. Without it the
	// Ack stays parked until something unrelated releases bytes.
	// guard: source-ack-flush-done-wakes tests=^TestSource_AckParkedDuringOutstandingFlushIsWoken$
	if s.ackWaiters > 0 {
		s.broadcastAckWakeLocked()
	}
	s.ackMu.Unlock()
}

// waitAckFlushes joins the flush-on-wait goroutines, giving up after timeout.
func (s *Source) waitAckFlushes(timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		s.ackFlushWg.Wait()
		close(done)
	}()
	if timeout < 0 {
		timeout = 0
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		if s.Instance != nil {
			s.Instance.logger.Warn(context.Background()).
				Dur("timeout", timeout).
				Msg("timed out waiting for a requested persister flush during teardown; it finishes when the store write does")
		}
	}
}

// ackAccountingErrorLocked reports a clamp or heal of the ack backlog
// counters. They are an engine bug, not input: the counter is clamped so
// admission cannot wedge, but never silently. Requires ackMu.
func (s *Source) ackAccountingErrorLocked(msg string) {
	if s.testAckAccountingErr != nil {
		s.testAckAccountingErr(msg)
	}
	s.ackMetrics()
	s.ackAcctErrs.Inc()
	if s.ackAccountingErrLogged || s.Instance == nil {
		return
	}
	s.ackAccountingErrLogged = true
	s.Instance.logger.Error(context.Background()).
		Str("code", AckBytesAccountingCode).
		Int("held_count", s.ackBacklog).
		Int64("held_bytes", s.ackBytes).
		Msg("source ack backlog counters drifted and were reset: " + msg)
}

// AckBytesAccountingCode is the stable error code logged when the ack backlog
// counters drift and are clamped or healed.
const AckBytesAccountingCode = "CONNECTOR_SOURCE_ACK_BYTES_ACCOUNTING"

// notePositionBytes records the size of the last position of an Ack call when
// it is the largest seen. One len per call, not per position: the bound is in
// positions and this gauge says what a position costs (#3446).
func (s *Source) notePositionBytes(p []opencdc.Position) {
	if len(p) == 0 {
		return
	}
	l := int64(len(p[len(p)-1]))
	for {
		cur := s.posBytesMax.Load()
		if l <= cur {
			return
		}
		if s.posBytesMax.CompareAndSwap(cur, l) {
			s.ackMetrics()
			s.posBytesGauge.Set(float64(l))
			return
		}
	}
}

// releaseAckLocked removes n positions and b bytes from the backlog and wakes
// parked Ack calls if there are any. b is the number stored when the call was
// admitted, so no call site can release the count and forget the bytes.
// A subtraction that would go below zero, or a residue at an empty count, is
// an engine bug: it is clamped, healed and reported (see
// ackAccountingErrorLocked). Requires ackMu.
func (s *Source) releaseAckLocked(n int, b int64) {
	s.ackBacklog -= n
	s.ackBytes -= b
	if s.ackBacklog < 0 {
		s.ackAccountingErrorLocked("backlog count went below zero")
		s.ackBacklog = 0
	}
	if s.ackBytes < 0 {
		s.ackAccountingErrorLocked("backlog bytes went below zero")
		s.ackBytes = 0
	}
	if s.ackBacklog == 0 && (s.ackBytes != 0 || s.ackPendingBytes != 0 || s.ackUnrequestedBytes != 0) {
		// Nothing is held, so any residue is drift. Zero it so it can never
		// wedge admission, and say so.
		s.ackAccountingErrorLocked("byte residue at an empty backlog")
		s.ackBytes, s.ackPendingBytes, s.ackUnrequestedBytes = 0, 0, 0
	}
	if s.ackWaiters > 0 {
		s.broadcastAckWakeLocked()
	}
	s.setAckBacklogGauges(s.ackBacklog, s.ackBytes)
}

// broadcastAckWakeLocked wakes every parked Ack call. Requires ackMu.
func (s *Source) broadcastAckWakeLocked() {
	if s.ackWake != nil {
		close(s.ackWake)
	}
	s.ackWake = make(chan struct{})
}

// ackWakeLocked returns the current wake channel, creating it if a Source was
// built without the constructor (tests). Requires ackMu.
func (s *Source) ackWakeLocked() chan struct{} {
	if s.ackWake == nil {
		s.ackWake = make(chan struct{})
	}
	return s.ackWake
}

func (s *Source) ackMetrics() {
	s.ackMetricsOnce.Do(func() {
		id := ""
		if s.Instance != nil {
			id = s.Instance.ID
		}
		s.ackGauge = measure.SourceAckBacklogGauge.WithValues(id)
		s.ackBytesGauge = measure.SourceAckBacklogBytesGauge.WithValues(id)
		s.ackWaitTimers[ackWaitCount] = measure.SourceAckWaitTimer.WithValues(id, ackWaitCount.String())
		s.ackWaitTimers[ackWaitBytes] = measure.SourceAckWaitTimer.WithValues(id, ackWaitBytes.String())
		s.ackAcctErrs = measure.SourceAckAccountingErrorsCounter.WithValues(id)
		s.posBytesGauge = measure.SourcePositionBytesMax.WithValues(id)
	})
}

func (s *Source) setAckBacklogGauges(backlog int, held int64) {
	s.ackMetrics()
	s.ackGauge.Set(float64(backlog))
	s.ackBytesGauge.Set(float64(held))
}

// setAckBoundGauges publishes the bounds admission uses, from the same
// accessors admitAck reads, so a build that changes one and not the other is
// visible to the benchmark harness.
func (s *Source) setAckBoundGauges() {
	id := ""
	if s.Instance != nil {
		id = s.Instance.ID
	}
	measure.SourceAckBacklogBytesCapGauge.WithValues(id).Set(float64(s.ackBytesCap()))
	on := 0.0
	if s.ackFlushOnWait() {
		on = 1
	}
	measure.SourceAckFlushOnWaitGauge.WithValues(id).Set(on)
}

func (s *Source) observeAckWait(start time.Time, reason ackWaitReason) {
	s.ackMetrics()
	s.ackWaitTimers[reason].UpdateSince(start)
}

// ackBacklogFullLogLocked reports whether the "backlog full" info log is due
// (first wait, then at most once a minute). Requires ackMu; the caller logs
// after unlocking.
func (s *Source) ackBacklogFullLogLocked(now time.Time) bool {
	if !s.ackFullLoggedAt.IsZero() && now.Sub(s.ackFullLoggedAt) < time.Minute {
		return false
	}
	s.ackFullLoggedAt = now
	return true
}

func (s *Source) logAckBacklogFull(reason ackWaitReason, backlog, limit int, heldBytes, capBytes int64) {
	if s.Instance == nil {
		return
	}
	s.Instance.logger.Info(context.Background()).
		Str("reason", reason.String()).
		Int("backlog", backlog).
		Int("limit", limit).
		Int64("held_bytes", heldBytes).
		Int64("cap_bytes", capBytes).
		Msg("source ack backlog full: pipeline running at the connector's ack rate (see docs/operations/source-ack-backlog.md)")
}

// ReleaseAckWaiters turns the ack backlog bound off for one stop and wakes
// every parked Ack call, which is then admitted (and still counted). A stop
// calls it before anything that could wait on a parked Ack (Worker.Stop's
// processing lock, the classic stop control message), so a plugin whose acks
// hang cannot make a stop slower than before #3446.
//
// The returned rearm undoes exactly this release and is safe to call more than
// once; a stop calls it when it fails before teardown commits, so the bound is
// never left off while the pipeline keeps running. Releases are counted, so one
// stop re-arming cannot re-park acks another in-flight stop relies on. It does
// not set tearingDown: delivery failures still escalate while running.
func (s *Source) ReleaseAckWaiters() (rearm func()) {
	s.ackMu.Lock()
	s.ackReleases++
	s.broadcastAckWakeLocked()
	s.ackMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.ackMu.Lock()
			if s.ackReleases > 0 {
				s.ackReleases--
			}
			s.ackMu.Unlock()
		})
	}
}

// FinalizeAckRelease turns the ack backlog bound off for good and wakes every
// parked Ack call. Teardown and a force-stop call it; nothing re-arms after it.
func (s *Source) FinalizeAckRelease() {
	s.ackMu.Lock()
	s.ackFinal = true
	s.broadcastAckWakeLocked()
	s.ackMu.Unlock()
}
