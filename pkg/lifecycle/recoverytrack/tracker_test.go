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
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/processor/panicguard"
	"github.com/matryer/is"
	"github.com/rs/zerolog"
)

func nack(source, pos string) error {
	return fmt.Errorf("node stopped: %w", &pipeline.NackedError{
		Err: cerrors.New("record too large"), SourceID: source, Position: opencdc.Position(pos),
	})
}

func ack(s *Source, positions ...string) {
	ps := make([]opencdc.Position, len(positions))
	for i, p := range positions {
		ps[i] = opencdc.Position(p)
	}
	s.ObserveAck(ps)
}

// TestRecoveryBound_CountsOnlyNoProgressNacks: a nack of a source that acked
// nothing new is counted; another cause neither counts nor resets; a nack with
// no origin is not attributable and is not counted.
func TestRecoveryBound_CountsOnlyNoProgressNacks(t *testing.T) {
	is := is.New(t)
	tr := New()
	tr.Source("s1")

	r := tr.RecordRecovery(nack("s1", "p"))
	is.Equal(r.Cause, pipeline.RecoveryCauseNackNoProgress)
	is.Equal(r.Count, 1)
	is.Equal(r.SourceID, "s1")
	is.Equal(r.Position, opencdc.Position("p"))

	// another cause: not counted, and the count is not reset
	r = tr.RecordRecovery(cerrors.New("connection refused"))
	is.Equal(r.Cause, pipeline.RecoveryCauseOther)
	is.Equal(r.Count, 0)
	r = tr.RecordRecovery(nack("s1", "p"))
	is.Equal(r.Count, 2)

	// a nack nobody attributed (built outside the nack paths)
	r = tr.RecordRecovery(&pipeline.NackedError{Err: cerrors.New("x")})
	is.Equal(r.Cause, pipeline.RecoveryCauseNack)
	is.Equal(r.Count, 0)
	is.Equal(tr.RecordRecovery(nack("s1", "p")).Count, 3)

	// a source that never acked has no entry yet: still counted
	is.Equal(tr.RecordRecovery(nack("fresh", "q")).Count, 1)
}

// TestRecoveryBound_ProgressRunNotCounted: a run in which the source acked a new
// position made progress, so its nack is not counted and the count restarts.
func TestRecoveryBound_ProgressRunNotCounted(t *testing.T) {
	is := is.New(t)
	tr := New()
	s := tr.Source("s1")

	is.Equal(tr.RecordRecovery(nack("s1", "c")).Count, 1)
	is.Equal(tr.RecordRecovery(nack("s1", "c")).Count, 2)

	ack(s, "a") // progress in this run
	r := tr.RecordRecovery(nack("s1", "c"))
	is.Equal(r.Cause, pipeline.RecoveryCauseNack)
	is.Equal(r.Count, 0) // reset by the ack

	// the progress window is the run: the next run, without an ack, counts again
	is.Equal(tr.RecordRecovery(nack("s1", "c")).Count, 1)
}

// TestRecoveryBound_ReplayIsNotProgress: positions the source acked before are
// not progress when acked again, one or several, so a source that replays what
// it already acked cannot hide the loop.
func TestRecoveryBound_ReplayIsNotProgress(t *testing.T) {
	is := is.New(t)
	tr := New()
	s := tr.Source("s1")

	ack(s, "a", "b") // run 1: new
	is.Equal(tr.RecordRecovery(nack("s1", "c")).Count, 0)

	ack(s, "a", "b") // run 2: the same two again
	is.Equal(tr.RecordRecovery(nack("s1", "c")).Count, 1)
	ack(s, "a") // run 3: one of them
	is.Equal(tr.RecordRecovery(nack("s1", "c")).Count, 2)

	ack(s, "a", "b", "d") // run 4: a new one among the replayed
	r := tr.RecordRecovery(nack("s1", "c"))
	is.Equal(r.Cause, pipeline.RecoveryCauseNack)
	is.Equal(r.Count, 0)
}

// TestRecoveryBound_ReplayWindowIsBounded: past MaxAckedPositions the oldest
// position is forgotten and its replay counts as progress. That fails open: the
// loop continues as it does today, nothing is lost.
func TestRecoveryBound_ReplayWindowIsBounded(t *testing.T) {
	is := is.New(t)
	tr := New()
	s := tr.Source("s1")

	for i := 0; i < MaxAckedPositions+1; i++ {
		ack(s, "pos-"+strconv.Itoa(i))
	}
	is.Equal(tr.RecordRecovery(nack("s1", "c")).Count, 0)

	ack(s, "pos-1") // still remembered: a replay
	is.Equal(tr.RecordRecovery(nack("s1", "c")).Count, 1)

	ack(s, "pos-0") // dropped: looks new
	is.Equal(tr.RecordRecovery(nack("s1", "c")).Count, 0)
}

// TestRecoveryBound_ProgressAckResetsOnlyItsSource: a healthy source acking does
// not reset a poison source's count, and two poison sources each keep their own.
func TestRecoveryBound_ProgressAckResetsOnlyItsSource(t *testing.T) {
	is := is.New(t)
	tr := New()
	poison, healthy, poison2 := tr.Source("poison"), tr.Source("healthy"), tr.Source("poison2")

	for run := 1; run <= 3; run++ {
		ack(healthy, "h"+strconv.Itoa(run)) // new every run
		is.Equal(tr.RecordRecovery(nack("poison", "p")).Count, run)
	}
	is.Equal(tr.RecordRecovery(nack("poison2", "q")).Count, 1) // its own entry
	is.Equal(tr.RecordRecovery(nack("poison", "p")).Count, 4)
	ack(poison2, "q0")
	is.Equal(tr.RecordRecovery(nack("poison", "p")).Count, 5) // poison2's ack did not touch it
	ack(poison, "p0")
	is.Equal(tr.RecordRecovery(nack("poison", "p")).Count, 0) // its own ack did
}

// TestRecoveryBound_OffNeverDegrades: with the bound off (-1, or the zero value
// of an ErrRecoveryCfg) the count is kept and nothing degrades. At the limit the
// error is fatal, coded, and names the source, position, limit and last error.
func TestRecoveryBound_OffNeverDegrades(t *testing.T) {
	is := is.New(t)
	tr := New()
	for i := 0; i < 50; i++ {
		tr.RecordRecovery(nack("s1", "p"))
		is.NoErr(tr.Exhausted(Off))
		is.NoErr(tr.Exhausted(0))
	}
	is.NoErr(tr.Exhausted(50)) // 50 restarts allowed, this is the 50th recovery

	err := tr.Exhausted(49)
	is.True(err != nil)
	is.True(cerrors.IsFatalError(err))
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code.Reason(), "pipeline.record_recovery_exhausted")
	is.Equal(ce.ConfigPath, ConfigKey)
	is.True(ce.Suggestion != "")
	for _, want := range []string{`"s1"`, PositionHash(opencdc.Position("p")), "49", "50", "record too large", ConfigKey} {
		is.True(strings.Contains(err.Error(), want))
	}

	// a recovery that was not counted never exhausts, whatever came before
	tr.RecordRecovery(cerrors.New("connection refused"))
	is.NoErr(tr.Exhausted(1))
}

// TestRecoveryBound_LimitAllowsNRestarts: max-same-record-retries=N allows N
// restarts, as max-retries=N does: recoveries 1..N restart and recovery N+1
// degrades. At 99929ffe the check was >= and N=3 degraded at recovery 3.
func TestRecoveryBound_LimitAllowsNRestarts(t *testing.T) {
	for _, n := range []int64{1, 3, 10} {
		is := is.New(t)
		tr := New()
		for i := int64(1); i <= n; i++ {
			tr.RecordRecovery(nack("s1", "p"))
			is.NoErr(tr.Exhausted(n)) // recovery i <= N restarts
		}
		tr.RecordRecovery(nack("s1", "p"))
		is.True(tr.Exhausted(n) != nil) // recovery N+1 degrades
	}
}

// TestRecoveryBound_NoRawPositionOrLongErrorLeaks: the raw position bytes appear
// in no log line, status text or error text, and a long nack error is cut.
func TestRecoveryBound_NoRawPositionOrLongErrorLeaks(t *testing.T) {
	is := is.New(t)
	const secret = "SECRET-POSITION-ROW-42"
	long := strings.Repeat("e", 5000)
	nackErr := fmt.Errorf("node stopped: %w", &pipeline.NackedError{
		Err: cerrors.New("write failed: " + long), SourceID: "s1", Position: opencdc.Position(secret),
	})

	var buf bytes.Buffer
	logger := log.New(zerolog.New(&buf))
	ctx := context.Background()

	tr := New()
	var texts []string
	for i := 0; i < WarnAt+2; i++ {
		rec := tr.RecordRecovery(nackErr)
		Log(ctx, logger, "pl-1", rec, Off)
		texts = append(texts, rec.Message(Off))
	}
	exhausted := tr.Exhausted(1)
	is.True(exhausted != nil)
	logger.Err(ctx, exhausted).Msg("pipeline stopped") // what the degrade path logs
	texts = append(texts, exhausted.Error(), fmt.Sprintf("%+v", exhausted))

	is.True(buf.Len() > 0)
	is.True(!strings.Contains(buf.String(), secret))
	is.True(strings.Contains(buf.String(), PositionHash(opencdc.Position(secret))))
	for _, txt := range texts {
		is.True(!strings.Contains(txt, secret))
		is.True(len(txt) < 2000) // the 5000-byte error was cut
	}
}

func TestRecoveryMessage(t *testing.T) {
	is := is.New(t)
	tr := New()
	r := tr.RecordRecovery(nack("s1", "p"))
	is.Equal(r.Message(Off), `recovering after a failed run (cause: nack_no_progress): node stopped: record too large `+
		`[source "s1" at position hash `+PositionHash(opencdc.Position("p"))+`: 1 recoveries in a row with no new record acked]`)

	for i := 0; i < WarnAt; i++ {
		r = tr.RecordRecovery(nack("s1", "p"))
	}
	is.True(strings.HasSuffix(r.Message(Off), "will default to 10 in a future release]"))
	is.True(!strings.Contains(r.Message(5), "will default")) // the key is set: no announcement

	other := tr.RecordRecovery(cerrors.New("connection refused"))
	is.Equal(other.Message(Off), "recovering after a failed run (cause: other): connection refused")
	is.Equal(Recovery{}.Message(Off), "")

	is.Equal(BoundedError(nil), "")
	is.Equal(BoundedError(cerrors.New("short")), "short")
	cut := BoundedError(cerrors.New(strings.Repeat("é", 600)))
	is.True(strings.HasSuffix(cut, "... (truncated)"))
	is.True(utf8.ValidString(cut))
	// invalid UTF-8 (only continuation bytes) is still cut at the bound, not at 0
	bad := BoundedError(cerrors.New(strings.Repeat("\x80", 2000)))
	is.True(len(bad) >= maxErrorText-utf8.UTFMax && len(bad) <= maxErrorText+len("... (truncated)"))
}

// TestObserveAck_Concurrent runs the ack and recovery paths together under the
// race detector.
func TestObserveAck_Concurrent(t *testing.T) {
	tr := New()
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		s := tr.Source("s" + strconv.Itoa(g%2))
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				ack(s, strconv.Itoa(i%1500))
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			tr.RecordRecovery(nack("s0", "p"))
			_ = tr.Exhausted(5)
		}
	}()
	wg.Wait()
}

func TestNilSourceIsNoOp(t *testing.T) {
	is := is.New(t)
	var s *Source
	s.ObserveAck([]opencdc.Position{opencdc.Position("a")})
	is.Equal(s.ID(), "")
	var tr *Tracker
	is.True(tr.Source("x") == nil)
}

// BenchmarkObserveAck is the per-ack cost the tracker adds to the hot path: a
// batch of positions, all new, the ring full and the earlier-run set full.
func BenchmarkObserveAck(b *testing.B) {
	for _, batch := range []int{1, 100} {
		b.Run("batch="+strconv.Itoa(batch), func(b *testing.B) {
			// A recovery after a full ring of acks: the lookup runs against the
			// largest earlier-run set, as it does after a long-lived run.
			tr := New()
			s := tr.Source("s1")
			for i := 0; i < MaxAckedPositions; i++ {
				ack(s, "warm-"+strconv.Itoa(i))
			}
			tr.RecordRecovery(nack("s1", "p"))
			positions := make([]opencdc.Position, batch)
			for i := range positions {
				positions[i] = make(opencdc.Position, 24)
			}
			b.ReportAllocs()
			b.ResetTimer()
			var n uint64
			for i := 0; i < b.N; i++ {
				for j := range positions {
					n++
					positions[j][0], positions[j][1], positions[j][2], positions[j][3] = byte(n), byte(n>>8), byte(n>>16), byte(n>>24)
				}
				s.ObserveAck(positions)
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*batch), "ns/position")
		})
	}
}

func batchFailedNack(source, pos string) error {
	cause := conduiterr.New(panicguard.CodeProcessorBatchFailed, `processor "p1" failed to process a batch of 4 record(s): service down`)
	return cerrors.Errorf("task proc1: %w", &pipeline.NackedError{Err: cause, SourceID: source, Position: opencdc.Position(pos)})
}

// TestRecoveryBound_BatchFailureBoundedWhenOff: a batch a processor failed as a
// whole is replayed BatchReplayLimit times and the next recovery degrades, with
// pipelines.error-recovery.max-same-record-retries off, with nothing acked. A
// plain nack under the same off bound still never degrades.
func TestRecoveryBound_BatchFailureBoundedWhenOff(t *testing.T) {
	is := is.New(t)
	tr := New()
	for i := 1; i <= BatchReplayLimit; i++ {
		tr.RecordRecovery(batchFailedNack("s1", "p1"))
		is.NoErr(tr.Exhausted(Off)) // replay i of 3 is allowed
	}
	tr.RecordRecovery(batchFailedNack("s1", "p1"))
	err := tr.Exhausted(Off)
	is.True(err != nil)
	is.True(cerrors.IsFatalError(err))
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code.Reason(), panicguard.CodeProcessorBatchReplayExhausted.Reason())
	is.True(strings.Contains(err.Error(), `processor "p1"`)) // names the processor and the last error
	is.True(strings.Contains(err.Error(), "service down"))

	plain := New()
	for i := 0; i < 10; i++ {
		plain.RecordRecovery(nack("s1", "p"))
		is.NoErr(plain.Exhausted(Off))
	}
}

// A configured bound of 1 or more replaces the default, lower or higher; zero
// and below never unbound a batch failure.
func TestRecoveryBound_BatchFailureConfiguredBound(t *testing.T) {
	for _, tc := range []struct{ limit, allowed int64 }{{1, 1}, {2, 2}, {10, 10}, {0, 3}, {-1, 3}, {-5, 3}} {
		is := is.New(t)
		tr := New()
		for i := int64(1); i <= tc.allowed; i++ {
			tr.RecordRecovery(batchFailedNack("s1", "p"))
			is.NoErr(tr.Exhausted(tc.limit))
		}
		tr.RecordRecovery(batchFailedNack("s1", "p"))
		is.True(tr.Exhausted(tc.limit) != nil)
	}
}

// A progress ack between replays resets the count, as for any counted recovery.
func TestRecoveryBound_BatchFailureProgressResets(t *testing.T) {
	is := is.New(t)
	tr := New()
	src := tr.Source("s1")
	for i := 0; i < 2*BatchReplayLimit; i++ {
		src.ObserveAck([]opencdc.Position{opencdc.Position(fmt.Sprintf("new-%d", i))})
		tr.RecordRecovery(batchFailedNack("s1", "p"))
		is.NoErr(tr.Exhausted(Off))
	}
}
