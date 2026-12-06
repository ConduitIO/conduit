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
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit-connector-protocol/pconnector"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	lifecyclev1 "github.com/conduitio/conduit/pkg/lifecycle"
	"github.com/conduitio/conduit/pkg/lifecycle/recoverytrack"
	"github.com/conduitio/conduit/pkg/pipeline"
	connectorPlugin "github.com/conduitio/conduit/pkg/plugin/connector"
	pmock "github.com/conduitio/conduit/pkg/plugin/connector/mock"
	"github.com/google/uuid"
	"github.com/matryer/is"
	"github.com/rs/zerolog"
	"go.uber.org/mock/gomock"
)

// The tests in this file pin the per-source no-progress bound of #2997 on the
// arch v2 engine (docs/design-documents/20261202-poison-record-recovery-bound.md).
// The same scenarios run on the classic engine in pkg/lifecycle/recovery_bound_test.go;
// only the adapter section below differs between the two files.

// ---- adapter section: the only part that differs between the engines ----

func recoveryBoundCfg(limit int64) *lifecyclev1.ErrRecoveryCfg {
	cfg := testErrRecoveryCfg()
	cfg.MaxSameRecordRetries = limit
	return cfg
}

func newRecoveryBoundService(
	logger log.CtxLogger,
	limit int64,
	conns testConnectorService,
	plugins testConnectorPluginService,
	ps PipelineService,
) *Service {
	return NewService(logger, recoveryBoundCfg(limit), conns, testProcessorService{}, plugins, ps, false)
}

// ---- scenarios ----

// rbSource is one source of a scenario. records returns what the source emits
// in its run-th run (1-based). The mock source does not honour acks: it emits
// the same start again on every run, like a source that resumes inclusively.
type rbSource struct {
	records func(run int) []opencdc.Record
}

type rbScenario struct {
	// limit is pipelines.error-recovery.max-same-record-retries.
	limit int64
	// dlqWindow and dlqThreshold configure the DLQ; 0 and 0 is the default,
	// which takes nothing.
	dlqWindow, dlqThreshold int
	sources                 []rbSource
	// wantRecoveries ends the run of the scenario once that many Recovering
	// statuses were written (when it has not degraded before).
	wantRecoveries int
	// assertNoAcks asserts that no source ever received an ack.
	assertNoAcks bool
	// restart starts the pipeline again once it degraded and waits for the
	// first Recovering status of that second start.
	restart bool
}

type rbSeen struct {
	cause    string
	source   string
	position string
	count    int
	text     string
}

type rbResult struct {
	seen      []rbSeen // one per Recovering status, in order
	degraded  bool
	termErr   error
	sourceIDs []string
	msgs      []statusMsg
	// afterRestart is the Recovering statuses written after the manual restart.
	afterRestart []rbSeen
}

var (
	rbCountRE = regexp.MustCompile(`\[source "([^"]+)" at position hash ([0-9a-f]+): (\d+) recoveries in a row`)
	rbCauseRE = regexp.MustCompile(`^recovering after a failed run \(cause: ([a-z_]+)\)`)
)

func rbParse(msgs []statusMsg) []rbSeen {
	var out []rbSeen
	for _, m := range msgs {
		if m.status != pipeline.StatusRecovering {
			continue
		}
		s := rbSeen{text: m.msg}
		if c := rbCauseRE.FindStringSubmatch(m.msg); c != nil {
			s.cause = c[1]
		}
		if c := rbCountRE.FindStringSubmatch(m.msg); c != nil {
			s.source, s.position = c[1], c[2]
			s.count, _ = strconv.Atoi(c[3])
		}
		out = append(out, s)
	}
	return out
}

func rbRecord(pos string, poison bool) opencdc.Record {
	payload := "ok"
	if poison {
		payload = "poison"
	}
	return opencdc.Record{
		Key:       opencdc.RawData(pos),
		Payload:   opencdc.Change{After: opencdc.RawData(payload)},
		Position:  opencdc.Position(pos),
		Operation: opencdc.OperationCreate,
	}
}

func rbIsPoison(r opencdc.Record) bool {
	return strings.HasPrefix(string(r.Payload.After.Bytes()), "poison")
}

// fixed returns a records func that emits the same records on every run.
func fixed(recs ...opencdc.Record) func(int) []opencdc.Record {
	return func(int) []opencdc.Record { return recs }
}

func runRecoveryBound(t *testing.T, sc rbScenario) rbResult {
	t.Helper()
	is := is.New(t)
	ctx, killAll := context.WithCancel(context.Background())
	defer killAll()
	logger := log.New(zerolog.Nop())
	db := &inmemory.DB{}
	persister := connector.NewPersister(logger, db, time.Second, 3)
	defer stopAndWaitPersister(t, killAll, persister)

	ps := pipeline.NewService(logger, db)
	pl, err := ps.Create(ctx, uuid.NewString(), pipeline.Config{Name: "bound"}, pipeline.ProvisionTypeAPI)
	is.NoErr(err)
	pl.DLQ.WindowSize = max(sc.dlqWindow, 1)
	pl.DLQ.WindowNackThreshold = sc.dlqThreshold

	ctrl := gomock.NewController(t)
	conns := testConnectorService{}
	plugins := testConnectorPluginService{}
	var res rbResult

	for _, spec := range sc.sources {
		source := dummySource(persister)
		var runs atomic.Int64
		disp := pmock.NewDispenser(ctrl)
		disp.EXPECT().DispenseSource().DoAndReturn(func() (connectorPlugin.SourcePlugin, error) {
			run := int(runs.Add(1))
			ackWant := pmock.SourcePluginWithAcks(0, false)
			if sc.assertNoAcks {
				ackWant = pmock.SourcePluginWithAcks(0, true)
			}
			p := pmock.NewConfigurableSourcePlugin(ctrl,
				pmock.SourcePluginWithConfigure(),
				pmock.SourcePluginWithOpen(),
				pmock.SourcePluginWithRun(),
				pmock.SourcePluginWithRecords(spec.records(run), nil),
				ackWant,
				pmock.SourcePluginWithTeardown(),
			)
			p.EXPECT().Stop(gomock.Any(), gomock.Any()).Return(pconnector.SourceStopResponse{}, nil).AnyTimes()
			return p, nil
		}).AnyTimes()
		conns[source.ID] = source
		plugins[source.Plugin] = disp
		res.sourceIDs = append(res.sourceIDs, source.ID)
		pl, err = ps.AddConnector(ctx, pl.ID, source.ID)
		is.NoErr(err)
	}

	destination := dummyDestination(persister)
	destDisp := pmock.NewDispenser(ctrl)
	destDisp.EXPECT().DispenseDestination().DoAndReturn(func() (connectorPlugin.DestinationPlugin, error) {
		p := pmock.NewConfigurableDestinationPlugin(ctrl,
			pmock.DestinationPluginWithConfigure(),
			pmock.DestinationPluginWithOpen(),
			pmock.DestinationPluginWithRun(),
			pmock.DestinationPluginWithRejectMatching("record too large", rbIsPoison),
			pmock.DestinationPluginWithTeardown(),
		)
		p.EXPECT().Stop(gomock.Any(), gomock.Any()).Return(pconnector.DestinationStopResponse{}, nil).AnyTimes()
		return p, nil
	}).AnyTimes()
	conns[destination.ID] = destination
	plugins[destination.Plugin] = destDisp
	pl, err = ps.AddConnector(ctx, pl.ID, destination.ID)
	is.NoErr(err)

	dlq := dummyDestination(persister)
	dlqDisp := pmock.NewDispenser(ctrl)
	dlqDisp.EXPECT().DispenseDestination().DoAndReturn(func() (connectorPlugin.DestinationPlugin, error) {
		p := pmock.NewConfigurableDestinationPlugin(ctrl,
			pmock.DestinationPluginWithConfigure(),
			pmock.DestinationPluginWithOpen(),
			pmock.DestinationPluginWithRun(),
			// the DLQ accepts whatever it is handed
			pmock.DestinationPluginWithRejectMatching("", func(opencdc.Record) bool { return false }),
			pmock.DestinationPluginWithTeardown(),
		)
		p.EXPECT().Stop(gomock.Any(), gomock.Any()).Return(pconnector.DestinationStopResponse{}, nil).AnyTimes()
		return p, nil
	}).AnyTimes()
	conns[testDLQID] = dlq
	plugins[dlq.Plugin] = dlqDisp
	pl.DLQ.Plugin = dlq.Plugin

	rec := &msgRecorder{statusRecorder: newStatusRecorder(ps)}
	ls := newRecoveryBoundService(logger, sc.limit, conns, plugins, rec)
	// The failure event carries the error the pipeline degraded with. It is
	// the reliable place to read it: WaitPipeline can return an earlier run's
	// error while the degrade is still being recorded.
	failures := make(chan error, 4)
	ls.OnFailure(func(e FailureEvent) { failures <- e.Error })
	is.NoErr(ls.Start(ctx, pl.ID))

	wait := func(cond func([]statusMsg) bool) []statusMsg {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for {
			msgs := rec.messages()
			if cond(msgs) {
				return msgs
			}
			if time.Now().After(deadline) {
				t.Fatalf("condition not met after 20s; statuses: %v", rec.snapshot())
			}
			time.Sleep(time.Millisecond)
		}
	}
	hasStatus := func(msgs []statusMsg, s pipeline.Status) int {
		n := 0
		for _, m := range msgs {
			if m.status == s {
				n++
			}
		}
		return n
	}

	res.msgs = wait(func(msgs []statusMsg) bool {
		return hasStatus(msgs, pipeline.StatusDegraded) > 0 ||
			(sc.wantRecoveries > 0 && hasStatus(msgs, pipeline.StatusRecovering) >= sc.wantRecoveries)
	})
	res.degraded = hasStatus(res.msgs, pipeline.StatusDegraded) > 0
	if res.degraded {
		select {
		case res.termErr = <-failures:
		case <-time.After(10 * time.Second):
			t.Fatalf("degraded without a failure event; statuses: %v", rec.snapshot())
		}
	}
	res.seen = rbParse(res.msgs)

	if sc.restart {
		is.True(res.degraded)
		before := len(rec.messages())
		is.NoErr(ls.Start(ctx, pl.ID))
		after := wait(func(msgs []statusMsg) bool {
			return hasStatus(msgs[before:], pipeline.StatusRecovering) >= 1
		})
		res.afterRestart = rbParse(after[before:])
	}

	_ = ls.Stop(ctx, pl.ID, true)
	_ = ls.WaitPipeline(pl.ID)
	return res
}

func requireExhausted(t *testing.T, res rbResult, k int) {
	t.Helper()
	is := is.New(t)
	is.True(res.degraded)
	is.True(cerrors.IsFatalError(res.termErr))
	ce, ok := conduiterr.Get(res.termErr)
	is.True(ok)
	is.Equal(ce.Code.Reason(), "pipeline.record_recovery_exhausted")
	is.Equal(ce.ConfigPath, "pipelines.error-recovery.max-same-record-retries")
	is.True(ce.Suggestion != "")
	is.True(strings.Contains(res.termErr.Error(), "record too large")) // the last nack error
	is.True(strings.Contains(res.termErr.Error(), strconv.Itoa(k)))
}

// TestRecoveryBound_V2_DegradesAtLimit: a record that is nacked on every
// run and never acked is counted once per recovery and degrades the pipeline at
// the limit with the coded error, naming the source and the position. Nothing is
// acked: no source received an ack.
func TestRecoveryBound_V2_DegradesAtLimit(t *testing.T) {
	is := is.New(t)
	res := runRecoveryBound(t, rbScenario{
		limit:        3,
		sources:      []rbSource{{records: fixed(rbRecord("p1", true))}},
		assertNoAcks: true,
	})
	requireExhausted(t, res, 3)
	is.True(strings.Contains(res.termErr.Error(), res.sourceIDs[0]))
	is.True(strings.Contains(res.termErr.Error(), recoverytrack.PositionHash(opencdc.Position("p1"))))
	counts := []int{}
	for _, s := range res.seen {
		is.Equal(s.cause, pipeline.RecoveryCauseNackNoProgress)
		is.Equal(s.source, res.sourceIDs[0])
		is.Equal(s.position, recoverytrack.PositionHash(opencdc.Position("p1")))
		counts = append(counts, s.count)
	}
	// Three restarts are allowed; the fourth no-progress recovery degrades
	// instead of restarting, and its Recovering status is still written first.
	is.Equal(counts, []int{1, 2, 3, 4}) // 3 restarts allowed; the 4th recovery degrades
}

// TestRecoveryBound_OffNeverDegrades: with the default -1 the counter still
// runs (status count, warning) but nothing degrades, however high it gets.
func TestRecoveryBound_OffNeverDegrades(t *testing.T) {
	is := is.New(t)
	res := runRecoveryBound(t, rbScenario{
		limit:          -1,
		sources:        []rbSource{{records: fixed(rbRecord("p1", true))}},
		wantRecoveries: 14,
	})
	is.True(!res.degraded)
	is.True(len(res.seen) >= 14)
	for i, s := range res.seen {
		is.Equal(s.count, i+1) // counted without a gap
	}
	last := res.seen[len(res.seen)-1]
	is.True(strings.Contains(last.text, "max-same-record-retries will default to 10")) // the announcement
	is.True(!strings.Contains(res.seen[0].text, "will default"))                       // not before the count reaches 10
}

// TestRecoveryBound_V2_ProgressAckResets: a record acked end-to-end in a
// run is progress, so that run's nack is not counted (cause nack). When the
// source replays that record, it is acked but is not progress: the following
// runs are counted. The replay holds for several acked records (A, B).
func TestRecoveryBound_V2_ProgressAckResets(t *testing.T) {
	is := is.New(t)
	res := runRecoveryBound(t, rbScenario{
		limit: 4,
		sources: []rbSource{{records: fixed(
			rbRecord("a", false), rbRecord("b", false), rbRecord("c", true),
		)}},
	})
	requireExhausted(t, res, 4)
	is.True(len(res.seen) >= 5)
	is.Equal(res.seen[0].cause, pipeline.RecoveryCauseNack) // a and b were new: progress, not counted
	is.Equal(res.seen[0].count, 0)
	counts := []int{}
	for _, s := range res.seen[1:] {
		is.Equal(s.cause, pipeline.RecoveryCauseNackNoProgress) // a and b replayed: not progress
		is.Equal(s.position, recoverytrack.PositionHash(opencdc.Position("c")))
		counts = append(counts, s.count)
	}
	is.Equal(counts, []int{1, 2, 3, 4, 5})
}

// TestRecoveryBound_V2_HealthySourceDoesNotReset: a healthy source that
// acks a new record on every run does not reset the poison source's count, and
// the poison source's changing position does not hide the loop.
func TestRecoveryBound_V2_HealthySourceDoesNotReset(t *testing.T) {
	is := is.New(t)
	res := runRecoveryBound(t, rbScenario{
		limit: 4,
		sources: []rbSource{
			{records: func(run int) []opencdc.Record { return []opencdc.Record{rbRecord("poison-"+strconv.Itoa(run), true)} }},
			{records: func(run int) []opencdc.Record { return []opencdc.Record{rbRecord("healthy-"+strconv.Itoa(run), false)} }},
		},
	})
	requireExhausted(t, res, 4)
	poison := res.sourceIDs[0]
	var counts []int
	for _, s := range res.seen {
		if s.source == poison && s.cause == pipeline.RecoveryCauseNackNoProgress {
			counts = append(counts, s.count)
		}
	}
	is.Equal(counts, []int{1, 2, 3, 4, 5}) // never reset, whatever the healthy source acked
}

// TestRecoveryBound_V2_TwoPoisonSources: two sources whose records are
// both nacked each keep their own entry, so the one that degrades the
// pipeline shows an unbroken count whichever of the two ended each run.
func TestRecoveryBound_V2_TwoPoisonSources(t *testing.T) {
	is := is.New(t)
	res := runRecoveryBound(t, rbScenario{
		limit: 3,
		sources: []rbSource{
			{records: fixed(rbRecord("s1", true))},
			{records: fixed(rbRecord("s2", true))},
		},
	})
	requireExhausted(t, res, 3)
	named := ""
	for _, id := range res.sourceIDs {
		if strings.Contains(res.termErr.Error(), id) {
			named = id
		}
	}
	is.True(named != "")
	var counts []int
	for _, s := range res.seen {
		if s.source == named {
			counts = append(counts, s.count)
		}
	}
	is.Equal(counts, []int{1, 2, 3, 4}) // the other source's nacks did not reset it
}

// TestRecoveryBound_V2_ManualRestartGetsFreshBudget: a pipeline degraded
// by the bound that the operator starts again gets a new count, not the old one.
func TestRecoveryBound_V2_ManualRestartGetsFreshBudget(t *testing.T) {
	is := is.New(t)
	res := runRecoveryBound(t, rbScenario{
		limit:   3,
		sources: []rbSource{{records: fixed(rbRecord("p1", true))}},
		restart: true,
	})
	requireExhausted(t, res, 3)
	is.True(len(res.afterRestart) >= 1)
	is.Equal(res.afterRestart[0].count, 1)
}
