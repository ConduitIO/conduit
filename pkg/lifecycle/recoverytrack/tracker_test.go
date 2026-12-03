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
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/matryer/is"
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
	is.NoErr(tr.Exhausted(51)) // below the limit

	err := tr.Exhausted(50)
	is.True(err != nil)
	is.True(cerrors.IsFatalError(err))
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code.Reason(), "pipeline.record_recovery_exhausted")
	is.Equal(ce.ConfigPath, ConfigKey)
	is.True(ce.Suggestion != "")
	for _, want := range []string{`"s1"`, `"p"`, "50", "record too large", ConfigKey} {
		is.True(strings.Contains(err.Error(), want))
	}

	// a recovery that was not counted never exhausts, whatever came before
	tr.RecordRecovery(cerrors.New("connection refused"))
	is.NoErr(tr.Exhausted(1))
}

func TestRecoveryMessage(t *testing.T) {
	is := is.New(t)
	tr := New()
	r := tr.RecordRecovery(nack("s1", "p"))
	is.Equal(r.Message(Off), `recovering after a failed run (cause: nack_no_progress): node stopped: record too large `+
		`[source "s1" at position "p": 1 recoveries in a row with no new record acked]`)

	for i := 0; i < WarnAt; i++ {
		r = tr.RecordRecovery(nack("s1", "p"))
	}
	is.True(strings.HasSuffix(r.Message(Off), "will default to 10 in a future release]"))
	is.True(!strings.Contains(r.Message(5), "will default")) // the key is set: no announcement

	other := tr.RecordRecovery(cerrors.New("connection refused"))
	is.Equal(other.Message(Off), "recovering after a failed run (cause: other): connection refused")
	is.Equal(Recovery{}.Message(Off), "")

	long := opencdc.Position(strings.Repeat("x", 1000))
	is.True(len(FormatPosition(long)) < 200)
	is.Equal(FormatPosition(opencdc.Position("a\x00b")), `"a\x00b"`)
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
