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

package kcrest

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/matryer/is"
	promclient "github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/rs/zerolog"
)

// created returns a harness with one running connector named c.
func created(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, nil, nil)
	if w := h.post("c", okConfig()); w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	return h
}

func stateOf(t *testing.T, h *harness) string {
	t.Helper()
	return decode[status](t, h.send("GET", "/connectors/c/status", "")).Connector.State
}

func TestPauseResumeStop(t *testing.T) {
	is := is.New(t)
	h := created(t)
	base := len(h.eng.Calls())

	w := h.send("PUT", "/connectors/c/pause", "")
	is.Equal(w.Code, http.StatusAccepted) // captured: 202
	is.Equal(w.Body.Len(), 0)             // captured: empty body
	is.Equal(h.eng.Calls()[base:], []string{"stop kc-c"})
	is.Equal(stateOf(t, h), "PAUSED")
	rec, _ := NewStore(h.db).Get(context.Background(), "c")
	is.Equal(rec.RequestedState, StatePaused)

	// Pausing again stops nothing.
	is.Equal(h.send("PUT", "/connectors/c/pause", "").Code, http.StatusAccepted)
	is.Equal(len(h.eng.Calls()), base+1)

	w = h.send("PUT", "/connectors/c/resume", "")
	is.Equal(w.Code, http.StatusAccepted)
	is.Equal(w.Body.Len(), 0)
	is.Equal(h.eng.Calls()[base+1:], []string{"start kc-c"})
	is.Equal(stateOf(t, h), "RUNNING")
	// Resuming a running connector starts nothing.
	is.Equal(h.send("PUT", "/connectors/c/resume", "").Code, http.StatusAccepted)
	is.Equal(len(h.eng.Calls()), base+2)

	w = h.send("PUT", "/connectors/c/stop", "")
	is.Equal(w.Code, http.StatusNoContent) // captured: 204
	is.Equal(stateOf(t, h), "STOPPED")
	is.Equal(decode[status](t, h.send("GET", "/connectors/c/status", "")).Tasks, []taskStatus{})
	rec, _ = NewStore(h.db).Get(context.Background(), "c")
	is.Equal(rec.RequestedState, StateStopped)
	for _, c := range h.eng.Calls() {
		is.True(c != "stop kc-c force") // always graceful: invariant 7
	}
}

func TestLifecycleOfAnUnknownConnector(t *testing.T) {
	h := newHarness(t, nil, nil)
	for _, tc := range []struct{ method, path string }{
		{"PUT", "/connectors/zzz/pause"},
		{"PUT", "/connectors/zzz/resume"},
		{"PUT", "/connectors/zzz/stop"},
		{"POST", "/connectors/zzz/restart"},
		{"POST", "/connectors/zzz/tasks/0/restart"},
	} {
		is := is.New(t)
		w := h.send(tc.method, tc.path, "")
		is.Equal(w.Code, http.StatusNotFound)
		is.Equal(decode[errorBody](t, w), errorBody{ErrorCode: 404, Message: "Unknown connector zzz"}) // captured
	}
	is.New(t).Equal(len(h.eng.Calls()), 0)
}

func TestRestart(t *testing.T) {
	t.Run("without flags: 204, stop then start", func(t *testing.T) {
		is := is.New(t)
		h := created(t)
		base := len(h.eng.Calls())
		w := h.send("POST", "/connectors/c/restart", "")
		is.Equal(w.Code, http.StatusNoContent) // captured
		is.Equal(w.Body.Len(), 0)
		is.Equal(h.eng.Calls()[base:], []string{"stop kc-c", "start kc-c"})
	})
	t.Run("with a flag: 202 and the status", func(t *testing.T) {
		is := is.New(t)
		h := created(t)
		w := h.send("POST", "/connectors/c/restart?includeTasks=true&onlyFailed=false", "")
		is.Equal(w.Code, http.StatusAccepted) // captured
		st := decode[status](t, w)
		is.Equal(st.Connector.State, "RESTARTING")
		is.Equal(st.Tasks, []taskStatus{{ID: 0, State: "RESTARTING", WorkerID: "conduit"}})
		is.Equal(st.Name, "c")
		is.Equal(st.Type, "source")
		w = h.send("POST", "/connectors/c/restart?includeTasks=false", "")
		is.Equal(w.Code, http.StatusAccepted)
	})
	t.Run("onlyFailed restarts only a failed pipeline", func(t *testing.T) {
		is := is.New(t)
		h := created(t)
		base := len(h.eng.Calls())
		is.Equal(h.send("POST", "/connectors/c/restart?onlyFailed=true", "").Code, http.StatusAccepted)
		is.Equal(len(h.eng.Calls()), base) // running: nothing to restart
		h.eng.pipes["kc-c"].SetStatus(pipeline.StatusDegraded)
		is.Equal(h.send("POST", "/connectors/c/restart?onlyFailed=true", "").Code, http.StatusAccepted)
		is.Equal(h.eng.Calls()[base:], []string{"start kc-c"}) // already stopped: start only
	})
	t.Run("during recovery: 409, nothing touched", func(t *testing.T) {
		is := is.New(t)
		h := created(t)
		base := len(h.eng.Calls())
		h.eng.pipes["kc-c"].SetStatus(pipeline.StatusRecovering)
		w := h.send("POST", "/connectors/c/restart", "")
		is.Equal(w.Code, http.StatusConflict)
		is.Equal(decode[errorBody](t, w).ConduitCode, "kc.rest.conflict_retry")
		is.Equal(len(h.eng.Calls()), base)
	})
	t.Run("a paused connector is not started by a restart", func(t *testing.T) {
		is := is.New(t)
		h := created(t)
		is.Equal(h.send("PUT", "/connectors/c/pause", "").Code, http.StatusAccepted)
		base := len(h.eng.Calls())
		is.Equal(h.send("POST", "/connectors/c/restart", "").Code, http.StatusNoContent)
		is.Equal(len(h.eng.Calls()), base)
		is.Equal(stateOf(t, h), "PAUSED")
	})
	t.Run("task restart", func(t *testing.T) {
		is := is.New(t)
		h := created(t)
		base := len(h.eng.Calls())
		w := h.send("POST", "/connectors/c/tasks/0/restart", "")
		is.Equal(w.Code, http.StatusNoContent) // captured
		is.Equal(h.eng.Calls()[base:], []string{"stop kc-c", "start kc-c"})
		is.Equal(h.send("POST", "/connectors/c/tasks/1/restart", "").Code, http.StatusNotFound)
	})
}

func TestEngineRefusalsAreRetryable(t *testing.T) {
	is := is.New(t)
	h := created(t)
	h.eng.startErr = pipeline.ErrPipelineRunning
	h.send("PUT", "/connectors/c/pause", "")
	w := h.send("PUT", "/connectors/c/resume", "")
	is.Equal(w.Code, http.StatusConflict)
	is.Equal(decode[errorBody](t, w).ConduitCode, "kc.rest.conflict_retry")
	rec, _ := NewStore(h.db).Get(context.Background(), "c")
	is.Equal(rec.RequestedState, StatePaused) // a refused resume changed nothing

	h.eng.startErr = conduiterr.Wrap(pipeline.CodePipelineConfigChanging, "config changing", pipeline.ErrPipelineConfigChanging)
	w = h.send("PUT", "/connectors/c/resume", "")
	is.Equal(w.Code, http.StatusConflict)
	is.Equal(decode[errorBody](t, w).ConduitCode, "kc.rest.conflict_retry")
}

func TestWritesForOneNameAreSerialized(t *testing.T) {
	is := is.New(t)
	h := created(t)
	unlock, ok := h.locks.try("c")
	is.True(ok)
	defer unlock()
	for _, p := range []string{"pause", "resume", "stop"} {
		is.Equal(h.send("PUT", "/connectors/c/"+p, "").Code, http.StatusConflict)
	}
	is.Equal(h.send("POST", "/connectors/c/restart", "").Code, http.StatusConflict)
	is.Equal(h.send("DELETE", "/connectors/c", "").Code, http.StatusConflict)
}

// Invariant 3: a delete that would drop a position, and so duplicate every row
// when the connector is created again, is refused and changes nothing.
func TestDeleteRefusesWhenPositionExists(t *testing.T) {
	is := is.New(t)
	var logs strings.Builder
	h := created(t)
	h.logger = log.New(zerolog.New(&logs))
	h.eng.positions["kc-c"] = true

	w := h.send("DELETE", "/connectors/c", "")
	is.Equal(w.Code, http.StatusConflict)
	b := decode[errorBody](t, w)
	is.Equal(b.ConduitCode, "kc.rest.delete_discards_offsets")
	is.True(strings.Contains(b.Suggestion, "X-Conduit-Discard-Offsets: true"))
	is.True(strings.Contains(b.Suggestion, "delete-mode=soft"))
	is.True(strings.Contains(b.Message, "connector c"))

	// Nothing was deleted, stopped or discarded: the pipeline keeps running.
	is.Equal(len(h.eng.discarded), 0)
	p, err := h.eng.Get(context.Background(), "kc-c")
	is.NoErr(err)
	is.Equal(p.GetStatus(), pipeline.StatusRunning)
	is.Equal(stateOf(t, h), "RUNNING")
	for _, c := range h.eng.Calls() {
		is.True(c != "stop kc-c")
	}
	// Loud: an ERROR log naming the fix, a metric, and the orphaned listing.
	is.True(strings.Contains(logs.String(), `"level":"error"`) && strings.Contains(logs.String(), "delete-mode=soft"))
	is.Equal(counterValue(t, h.metrics.deleteRefused), 1.0)
	items := decode[[]retainedItem](t, h.send("GET", "/conduit/connectors?state=orphaned", ""))
	is.Equal(len(items), 1)
	is.Equal(items[0].Name, "c")
	// Every retry is refused again and counted.
	is.Equal(h.send("DELETE", "/connectors/c", "").Code, http.StatusConflict)
	is.Equal(counterValue(t, h.metrics.deleteRefused), 2.0)

	// Any later change to the connector clears the mark.
	is.Equal(h.send("PUT", "/connectors/c/pause", "").Code, http.StatusAccepted)
	is.Equal(len(decode[[]retainedItem](t, h.send("GET", "/conduit/connectors?state=orphaned", ""))), 0)
}

// A young connector can show no position while it runs and hold one a moment
// later (the first ack lands before its run ends). Looking before the stop
// would drop it without the required header.
func TestDeleteOfARunningConnectorIsRefusedEvenWithoutAStoredPosition(t *testing.T) {
	is := is.New(t)
	h := created(t) // running, and positions["kc-c"] is false
	base := len(h.eng.Calls())

	w := h.send("DELETE", "/connectors/c", "")
	is.Equal(w.Code, http.StatusConflict)
	is.Equal(decode[errorBody](t, w).ConduitCode, "kc.rest.delete_discards_offsets")
	is.Equal(len(h.eng.Calls()), base) // not even stopped
	is.Equal(len(h.eng.discarded), 0)
	p, _ := h.eng.Get(context.Background(), "kc-c")
	is.Equal(p.GetStatus(), pipeline.StatusRunning)
}

// The position appears between the adapter's check and the delete. The
// Discarder looks again after the stop and deletes nothing.
func TestDeleteRefusesWhenPositionAppearsAfterTheCheck(t *testing.T) {
	for _, mode := range []string{DeleteRefuse, DeleteSoft} {
		t.Run(mode, func(t *testing.T) {
			is := is.New(t)
			h := created(t)
			h.cfg.DeleteMode = mode
			h.eng.pipes["kc-c"].SetStatus(pipeline.StatusUserStopped) // no run, so the check does not shortcut
			h.eng.posFlip = true                                      // the check says none, then one appears

			w := h.send("DELETE", "/connectors/c", "")
			if mode == DeleteRefuse {
				is.Equal(w.Code, http.StatusConflict)
				is.Equal(decode[errorBody](t, w).ConduitCode, "kc.rest.delete_discards_offsets")
			} else {
				is.Equal(w.Code, http.StatusNoContent) // soft: kept, hidden
				is.Equal(h.send("GET", "/connectors/c", "").Code, http.StatusNotFound)
			}
			is.Equal(len(h.eng.discarded), 0) // nothing was deleted
			_, err := h.eng.Get(context.Background(), "kc-c")
			is.NoErr(err)
			is.True(h.eng.positions["kc-c"]) // the position is still there
		})
	}
}

// An answer the adapter cannot get is treated as "holds a position".
func TestDeleteFailsClosedWhenThePositionCannotBeRead(t *testing.T) {
	is := is.New(t)
	h := created(t)
	h.eng.posErr = cerrors.New("connector store unreadable")
	is.Equal(h.send("DELETE", "/connectors/c", "").Code, http.StatusConflict)
	is.Equal(len(h.eng.discarded), 0)

	h.eng.posErr = nil
	h.positions = nil // and no way to ask at all
	is.Equal(h.send("DELETE", "/connectors/c", "").Code, http.StatusConflict)
	is.Equal(len(h.eng.discarded), 0)
}

func TestDeleteOfAConnectorThatNeverRan(t *testing.T) {
	is := is.New(t)
	h := created(t)
	for _, mode := range []string{DeleteRefuse, DeleteSoft} {
		h.cfg.DeleteMode = mode
		is.Equal(h.post("never-"+mode, okConfig(), "STOPPED").Code, http.StatusCreated)
		w := h.send("DELETE", "/connectors/never-"+mode, "")
		is.Equal(w.Code, http.StatusNoContent) // captured: 204
		is.Equal(w.Body.Len(), 0)
		is.Equal(h.send("GET", "/connectors/never-"+mode, "").Code, http.StatusNotFound)
		// Captured: a second delete is 404.
		w = h.send("DELETE", "/connectors/never-"+mode, "")
		is.Equal(w.Code, http.StatusNotFound)
		is.Equal(decode[errorBody](t, w).Message, "Connector never-"+mode+" not found")
	}
	is.Equal(len(h.eng.discarded), 2)
}

func TestDeleteWithTheDiscardHeader(t *testing.T) {
	is := is.New(t)
	h := created(t)
	h.eng.positions["kc-c"] = true
	r := newRequest("DELETE", "/connectors/c")
	r.Header.Set("X-Conduit-Discard-Offsets", "true")
	w := h.serve(r)
	is.Equal(w.Code, http.StatusNoContent)
	is.True(strings.Contains(w.Header().Get("Warning"), "offsets discarded"))
	is.Equal(h.eng.discarded, []string{"kc-c"})
	is.Equal(h.send("GET", "/connectors/c", "").Code, http.StatusNotFound)
	// The pipeline was stopped before it was deleted.
	is.True(contains(h.eng.Calls(), "stop kc-c"))
}

// Invariant 3: soft delete keeps the pipeline and its position.
func TestSoftDeleteKeepsPipelineAndPosition(t *testing.T) {
	is := is.New(t)
	h := created(t)
	h.cfg.DeleteMode = DeleteSoft
	h.eng.positions["kc-c"] = true

	w := h.send("DELETE", "/connectors/c", "")
	is.Equal(w.Code, http.StatusNoContent)

	is.Equal(len(h.eng.discarded), 0) // the pipeline delete was not called
	p, err := h.eng.Get(context.Background(), "kc-c")
	is.NoErr(err) // the pipeline is still there
	is.Equal(p.GetStatus(), pipeline.StatusUserStopped)
	has, _ := h.eng.HasPosition(context.Background(), "kc-c")
	is.True(has)                                  // and holds its position
	is.True(contains(h.eng.Calls(), "stop kc-c")) // after a graceful stop

	// Hidden from every read, as a deleted connector is in Connect.
	is.Equal(decode[[]string](t, h.send("GET", "/connectors", "")), []string{})
	for _, p := range []string{"", "/status", "/config", "/tasks", "/topics"} {
		is.Equal(h.send("GET", "/connectors/c"+p, "").Code, http.StatusNotFound)
	}
	is.Equal(h.send("PUT", "/connectors/c/pause", "").Code, http.StatusNotFound)
	// Visible to the operator, with the time and in the gauge.
	items := decode[[]retainedItem](t, h.send("GET", "/conduit/connectors?state=deleted", ""))
	is.Equal(len(items), 1)
	is.Equal(items[0].Pipeline, "kc-c")
	is.Equal(h.countSoftDeleted(), 1.0)
}

func TestRecreateAfterSoftDelete(t *testing.T) {
	setup := func(t *testing.T) *harness {
		h := created(t)
		h.cfg.DeleteMode = DeleteSoft
		h.eng.positions["kc-c"] = true
		if w := h.send("DELETE", "/connectors/c", ""); w.Code != http.StatusNoContent {
			t.Fatalf("delete: %d", w.Code)
		}
		return h
	}
	t.Run("identical config revives and resumes from the position", func(t *testing.T) {
		is := is.New(t)
		h := setup(t)
		base := len(h.eng.Calls())
		w := h.post("c", okConfig())
		is.Equal(w.Code, http.StatusCreated)
		is.Equal(h.eng.Calls()[base:], []string{"start kc-c"}) // started; not imported again, not discarded
		is.Equal(len(h.eng.discarded), 0)
		is.Equal(stateOf(t, h), "RUNNING")
		is.Equal(decode[[]string](t, h.send("GET", "/connectors", "")), []string{"c"})
		has, _ := h.eng.HasPosition(context.Background(), "kc-c")
		is.True(has)
		is.Equal(h.countSoftDeleted(), 0.0)
	})
	t.Run("PUT with an identical config revives too, and honours a stopped request", func(t *testing.T) {
		is := is.New(t)
		h := setup(t)
		w := h.send("PUT", "/connectors/c/config", okConfig())
		is.Equal(w.Code, http.StatusCreated)
		is.Equal(stateOf(t, h), "RUNNING")
		h2 := setup(t)
		base := len(h2.eng.Calls())
		is.Equal(h2.post("c", okConfig(), "STOPPED").Code, http.StatusCreated)
		is.Equal(len(h2.eng.Calls()), base) // asked for stopped: not started
		is.Equal(stateOf(t, h2), "STOPPED")
	})
	t.Run("a different config is refused and nothing starts", func(t *testing.T) {
		is := is.New(t)
		h := setup(t)
		base := len(h.eng.Calls())
		cfg := okConfig()
		cfg["topics"] = "other"
		cfg["tasks.max"] = "2"
		w := h.post("c", cfg)
		is.Equal(w.Code, http.StatusConflict)
		b := decode[errorBody](t, w)
		is.Equal(b.ConduitCode, "kc.rest.retained_offsets_mismatch")
		is.True(strings.Contains(b.Message, "tasks.max, topics")) // names, sorted, no values
		is.True(!strings.Contains(w.Body.String(), "other"))
		is.True(strings.Contains(b.Suggestion, "X-Conduit-Discard-Offsets") && strings.Contains(b.Suggestion, "/retained"))
		is.Equal(len(h.eng.Calls()), base)
		is.Equal(len(h.eng.discarded), 0)
		is.Equal(h.send("PUT", "/connectors/c/config", cfg).Code, http.StatusConflict) // PUT too
	})
	t.Run("a different config with the discard header starts over", func(t *testing.T) {
		is := is.New(t)
		h := setup(t)
		cfg := okConfig()
		cfg["topics"] = "other"
		r := newJSONRequest("POST", "/connectors", map[string]any{"name": "c", "config": cfg})
		r.Header.Set("X-Conduit-Discard-Offsets", "true")
		w := h.serve(r)
		is.Equal(w.Code, http.StatusCreated)
		is.Equal(h.eng.discarded, []string{"kc-c"}) // the old pipeline and position went first
		has, _ := h.eng.HasPosition(context.Background(), "kc-c")
		is.True(!has)
		is.Equal(decode[map[string]string](t, h.send("GET", "/connectors/c/config", ""))["topics"], "other")
		rec, _ := NewStore(h.db).Get(context.Background(), "c")
		is.Equal(rec.Generation, int64(1))
		is.True(rec.DeletedAt == nil)
	})
	t.Run("the explicit discard of retained offsets", func(t *testing.T) {
		is := is.New(t)
		h := setup(t)
		w := h.send("DELETE", "/conduit/connectors/c/retained", "")
		is.Equal(w.Code, http.StatusNoContent)
		is.Equal(h.eng.discarded, []string{"kc-c"})
		_, err := NewStore(h.db).Get(context.Background(), "c")
		is.True(cerrors.Is(err, ErrNotFound))
		is.Equal(h.send("DELETE", "/conduit/connectors/c/retained", "").Code, http.StatusNotFound)
		// A connector that is not deleted is not "retained".
		is.Equal(h.post("live", okConfig()).Code, http.StatusCreated)
		is.Equal(h.send("DELETE", "/conduit/connectors/live/retained", "").Code, http.StatusNotFound)
		is.Equal(len(h.eng.discarded), 1)
	})
}

func TestListRetainedNeedsAState(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, nil, nil)
	is.Equal(h.send("GET", "/conduit/connectors", "").Code, http.StatusBadRequest)
	is.Equal(h.send("GET", "/conduit/connectors?state=x", "").Code, http.StatusBadRequest)
	is.Equal(decode[[]retainedItem](t, h.send("GET", "/conduit/connectors?state=deleted", "")), []retainedItem{})
}

func TestSoftDeletedGaugeIsRegistered(t *testing.T) {
	is := is.New(t)
	h := created(t)
	reg := promclient.NewRegistry()
	h.metrics.softDeleted(reg, h.countSoftDeleted)
	mfs, err := reg.Gather()
	is.NoErr(err)
	is.Equal(len(mfs), 1)
	is.Equal(mfs[0].GetName(), "conduit_kcrest_soft_deleted_connectors")
}

func counterValue(t *testing.T, c promclient.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}
