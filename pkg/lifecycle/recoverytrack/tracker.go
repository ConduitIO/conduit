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
	"fmt"
	"hash/maphash"
	"sync"
	"unicode/utf8"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/processor/panicguard"
)

const (
	// MaxAckedPositions is how many acked positions a source remembers, to
	// tell a replayed record from a new one. The oldest is dropped first.
	MaxAckedPositions = 1024

	// WarnAt is the no-progress count at which a recovery warns that the
	// bound will default on. It is the future default of
	// pipelines.error-recovery.max-same-record-retries, whatever the
	// configured value is.
	WarnAt = 10

	// ConfigKey is the Conduit config key that sets the bound.
	ConfigKey = "pipelines.error-recovery.max-same-record-retries"

	// Off is the value of the bound that turns the degrade off.
	Off = -1

	// BatchReplayLimit is how many times a batch that a batch processor failed
	// as a whole (panicguard.CodeProcessorBatchFailed) is replayed before the
	// pipeline degrades, when ConfigKey is off. Unlike a nack, which a dead-letter
	// queue can take, nothing but this bound ends a processor that fails every
	// batch, so it is never unbounded: a configured value of 1 or more replaces it
	// (lower or higher), and Off keeps it.
	BatchReplayLimit = 3
)

// Bounded reports whether limit turns the degrade on: only a value of 1 or
// more does. Off (-1) does not, and neither does 0, so an ErrRecoveryCfg built
// without the field (its zero value) keeps today's behaviour. The Conduit
// config rejects 0 rather than guess what it means.
func Bounded(limit int64) bool { return limit >= 1 }

// Tracker is the per-pipeline, per-source no-progress tracker of #2997. One
// Tracker belongs to a pipeline and is carried across its recovery restarts
// (like the recovery attempt counter); a manual start builds a new one, so the
// operator gets a fresh budget.
//
// It is always on: only the degrade is gated on the configured bound.
// Tracking is cheap (see Source.ObserveAck) and the warning, the Recovering
// status count and the metric split all need it.
type Tracker struct {
	mu      sync.Mutex // guards sources and last
	sources map[string]*Source
	last    Recovery
}

// New returns an empty Tracker.
func New() *Tracker {
	return &Tracker{sources: make(map[string]*Source)}
}

// Source returns the tracker's entry for the source connector sourceID,
// creating it on first use. The result is what the ack sites of that source
// call ObserveAck on; hold on to it rather than looking it up per record.
// A nil Tracker returns a nil Source, whose ObserveAck does nothing, so a
// node built without a tracker (a test) needs no special case.
func (t *Tracker) Source(sourceID string) *Source {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sourceLocked(sourceID)
}

// sourceLocked returns the entry for id, creating it. t.mu must be held.
func (t *Tracker) sourceLocked(id string) *Source {
	s, ok := t.sources[id]
	if !ok {
		s = &Source{id: id}
		t.sources[id] = s
	}
	return s
}

// Source is one source connector's entry: the positions it has acked
// end-to-end in this process, and its count of consecutive no-progress
// recoveries. The zero value is ready to use (the engine benchmark harness
// builds one by reflection so that it compiles against revisions that predate
// this package).
type Source struct {
	id string

	mu     sync.Mutex
	seeded bool
	// seed keys the position hashes. It is made on first use and is per
	// source, so a position hash from one source means nothing to another.
	seed maphash.Seed
	// A 64-bit hash of a random per-source seed stands in for a position, so
	// an ack allocates nothing. A collision makes one genuinely new ack look
	// like a replay, so a run is counted as no progress that was not: the
	// pipeline can degrade early with a coded error, never lose a record.
	//
	// prev is the set of positions acked before the current run began. It is
	// only read while a run is going and is rebuilt from ring when a recovery
	// ends the run, so an ack does one lookup and no map write.
	prev map[uint64]struct{}
	// ring holds the last MaxAckedPositions positions acked for the first
	// time, in order; next is the slot the next one overwrites once it is full.
	ring []uint64
	next int
	// progressed is set by a progress ack and cleared when a recovery ends the
	// run; it says whether this run made progress.
	progressed bool
	// count is the number of consecutive recoveries that ended in a nack with
	// no progress ack. A progress ack resets it.
	count int
}

// ID returns the ID of the source connector this entry belongs to. It is empty
// on a nil Source and on a zero-value one, so a nack path that names its origin
// with it leaves the nack unattributed when there is no tracker.
func (s *Source) ID() string {
	if s == nil {
		return ""
	}
	return s.id
}

// ObserveAck records that the positions were acked end-to-end for this source:
// Source.Ack was called for them, which happens only after every destination
// acked the record, or the DLQ took it and acked it (invariant 1). A position
// that no earlier run of this process acked is a progress ack: it clears the
// source's no-progress count. A position an earlier run acked (a replayed
// record) is not.
//
// It is called on every acked record of a pipeline, so it is O(1) per position,
// takes one uncontended per-source mutex per call (per batch on arch v2), does
// one map lookup and no map write per position, and allocates nothing. It is
// safe for concurrent use and on a nil *Source.
func (s *Source) ObserveAck(positions []opencdc.Position) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if !s.seeded {
		s.seed = maphash.MakeSeed()
		s.seeded = true
	}
	for _, p := range positions {
		h := maphash.Bytes(s.seed, p)
		// A replayed record is acked but is not progress: the source resumed
		// from a position an earlier run had already acked.
		// guard: recovery-replayed-ack-is-not-progress tests=^TestRecoveryBound_ReplayIsNotProgress$
		if _, replayed := s.prev[h]; replayed {
			continue
		}
		s.remember(h)
		s.progressed = true
		s.count = 0
	}
	s.mu.Unlock()
}

// remember adds h to the ring, overwriting the oldest entry when it is full.
// The caller holds s.mu.
func (s *Source) remember(h uint64) {
	if len(s.ring) < MaxAckedPositions {
		s.ring = append(s.ring, h)
		return
	}
	s.ring[s.next] = h
	s.next = (s.next + 1) % MaxAckedPositions
}

// endRun starts the next run: positions acked so far are now "earlier", and the
// run has made no progress yet. The caller holds s.mu.
func (s *Source) endRun() {
	s.prev = make(map[uint64]struct{}, len(s.ring))
	for _, h := range s.ring {
		s.prev[h] = struct{}{}
	}
	s.progressed = false
}

// Recovery describes one recovery as the tracker saw it.
type Recovery struct {
	// Cause is pipeline.RecoveryCauseNackNoProgress when the run ended in a
	// nack and the nacked record's source acked no new position during it,
	// pipeline.RecoveryCauseNack for any other nack, and
	// pipeline.RecoveryCauseOther otherwise.
	Cause string
	// SourceID and Position say which source's record was nacked and where.
	// Empty for RecoveryCauseOther and for a nack with no origin.
	SourceID string
	Position opencdc.Position
	// Count is SourceID's number of consecutive no-progress recoveries,
	// including this one. Zero unless Cause is RecoveryCauseNackNoProgress.
	Count int
	// Err is the error that ended the run.
	Err error
}

// Counted reports whether this recovery was counted against a source.
func (r Recovery) Counted() bool { return r.Cause == pipeline.RecoveryCauseNackNoProgress }

// Message is the status message of a Recovering pipeline: the cause class, the
// error that ended the run, and, for a counted recovery, the source, the
// position and the count. limit is the configured bound; while it is Off and
// the count has reached WarnAt, the message also says the default will change.
// The text up to the first "): " is the stable prefix
// (docs/operations/pipeline-recovering.md).
func (r Recovery) Message(limit int64) string {
	if r.Err == nil {
		return ""
	}
	msg := fmt.Sprintf("recovering after a failed run (cause: %s): %s", r.Cause, BoundedError(r.Err))
	if r.Counted() {
		msg += fmt.Sprintf(" [source %q at position hash %s: %d recoveries in a row with no new record acked]",
			r.SourceID, PositionHash(r.Position), r.Count)
		if !Bounded(limit) && r.Count >= WarnAt {
			msg += " [" + ConfigKey + " will default to 10 in a future release]"
		}
	}
	return msg
}

// RecordRecovery classifies the error a run ended with, counts it against the
// source it names when that source made no progress during the run, and starts
// the next run's progress window. It is called once per recovery, after the
// run's nodes have stopped, so no ack of the finished run races it.
//
// Only a nack with no progress ack of its source is counted. Any other cause
// (a connection error, a failed Open, a rebalance) leaves every count as it is:
// it neither counts nor resets, so a destination whose connect step fails now
// and then cannot keep a poison loop alive.
func (t *Tracker) RecordRecovery(err error) Recovery {
	rec := Recovery{Cause: pipeline.RecoveryCause(err), Err: err}
	if t == nil {
		return rec // a run built without a tracker (a test): classified, never counted
	}

	var nacked *pipeline.NackedError
	nack := cerrors.As(err, &nacked)

	t.mu.Lock()
	defer t.mu.Unlock()

	// guard: recovery-counts-nack-per-source tests=^TestRecoveryBound_CountsOnlyNoProgressNacks$
	if nack && nacked.SourceID != "" {
		rec.SourceID = nacked.SourceID
		rec.Position = nacked.Position
		// A source that never acked anything has no entry yet: that is the
		// plain poison loop, no progress at all.
		s := t.sourceLocked(nacked.SourceID)
		s.mu.Lock()
		// guard: recovery-progress-run-not-counted tests=^TestRecoveryBound_ProgressRunNotCounted$
		if !s.progressed {
			s.count++
			rec.Cause = pipeline.RecoveryCauseNackNoProgress
			rec.Count = s.count
		}
		s.mu.Unlock()
	}

	// The run is over: the next one starts without progress, and what this one
	// acked is what the next one's replays are checked against.
	for _, s := range t.sources {
		s.mu.Lock()
		s.endRun()
		s.mu.Unlock()
	}
	t.last = rec
	return rec
}

// Exhausted returns the fatal, coded error that degrades the pipeline when the
// last recovery was counted and reached limit, or nil. limit is the value of
// pipelines.error-recovery.max-same-record-retries; Off (-1), and anything
// else below 1, never degrades a recovery from nacked records, whatever the
// count. A whole-batch failure of a batch processor is bounded even then: it
// is replayed at most BatchReplayLimit (3) times, or limit times when limit is
// 1 or more, and then degrades with processor.batch_replay_exhausted.
func (t *Tracker) Exhausted(limit int64) error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	last := t.last
	t.mu.Unlock()

	// Invariants 1 and 3: a batch processor that fails every batch is replayed at
	// most BatchReplayLimit times (or the configured bound, when set), also with
	// the bound off. The degrade acks and drops nothing.
	if replayed, err := batchReplayExhausted(last, limit); replayed {
		return err
	}

	// guard: recovery-bound-off-never-degrades tests=^TestRecoveryBound_OffNeverDegrades$
	if !Bounded(limit) {
		return nil
	}
	// The limit is the number of restarts allowed, as for max-retries: the
	// recovery that would be restart number limit+1 degrades instead.
	// guard: recovery-bound-allows-limit-restarts tests=^TestRecoveryBound_LimitAllowsNRestarts$
	if !last.Counted() || int64(last.Count) <= limit {
		return nil
	}

	ce := conduiterr.New(pipeline.CodeRecordRecoveryExhausted, fmt.Sprintf(
		"records of source %q were nacked in %d recoveries in a row with no new record acked "+
			"(%s=%d, so %d restarts were allowed); last position hash %s; last error: %s",
		last.SourceID, last.Count, ConfigKey, limit, limit, PositionHash(last.Position), BoundedError(last.Err)))
	ce.ConfigPath = ConfigKey
	ce.Suggestion = "fix or remove the record the last error names, or the destination it was rejected by; " +
		"raise " + ConfigKey + " (-1 turns the bound off); or configure a dead-letter queue that stores records " +
		"(window size and nack threshold above 0). Nothing was acked or dropped: the source position is unchanged, " +
		"so the record is read again when the pipeline is started. The position itself is in the connector's state " +
		"(GET /v1/connectors/{id}); the hash here is for matching it to log lines"
	return cerrors.FatalError(ce)
}

// batchReplayExhausted decides a recovery whose run ended in a whole-batch
// failure of a batch processor. It returns handled=false for any other recovery.
// When handled, err is the fatal error that degrades the pipeline, or nil while
// replays are left.
func batchReplayExhausted(last Recovery, limit int64) (handled bool, err error) {
	if !last.Counted() {
		return false, nil
	}
	if ce, ok := conduiterr.Get(last.Err); !ok || ce.Code.Reason() != panicguard.CodeProcessorBatchFailed.Reason() {
		return false, nil
	}
	allowed := int64(BatchReplayLimit)
	if Bounded(limit) {
		allowed = limit
	}
	// guard: recovery-batch-failure-bounded-when-off tests=^TestRecoveryBound_BatchFailureBoundedWhenOff$
	if int64(last.Count) <= allowed {
		return true, nil
	}
	ce := conduiterr.New(panicguard.CodeProcessorBatchReplayExhausted, fmt.Sprintf(
		"a batch processor failed to process the same batch in %d attempts in a row with no new record acked "+
			"(%d replays were allowed); source %q, last position hash %s; last error: %s",
		last.Count, allowed, last.SourceID, PositionHash(last.Position), BoundedError(last.Err)))
	ce.ConfigPath = ConfigKey
	ce.Suggestion = "fix what the last error names (the processor or the service it calls) and start the pipeline " +
		"again: nothing was acked or dropped, so the batch is read again. The bound is " +
		fmt.Sprintf("%d replays unless %s is set to 1 or more, which replaces it. See docs/operations/processor-batch-contract.md", BatchReplayLimit, ConfigKey)
	return true, cerrors.FatalError(ce)
}

// maxErrorText bounds how much of a nack error the status, the fatal error and
// the log carry. A destination can put a whole record into its error text.
const maxErrorText = 512

// BoundedError renders err for a status, an error or a log field, cut at
// maxErrorText bytes (on a rune boundary).
func BoundedError(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if len(s) <= maxErrorText {
		return s
	}
	// Back up to a rune boundary, but at most utf8.UTFMax-1 bytes: input that is
	// not valid UTF-8 (all continuation bytes) keeps its text.
	cut := maxErrorText
	for back := 0; back < utf8.UTFMax-1 && cut > 0 && !utf8.RuneStart(s[cut]); back++ {
		cut--
	}
	return s[:cut] + "... (truncated)"
}
