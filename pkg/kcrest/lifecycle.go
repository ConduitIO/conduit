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
	"fmt"
	"math"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/pipeline"
)

// discardHeader is the header a caller sends to say, in so many words, that
// the offsets of a connector may be discarded.
const discardHeader = "X-Conduit-Discard-Offsets"

func wantsDiscard(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get(discardHeader), "true")
}

const unknownConnector = "Unknown connector %s" // captured: PUT /connectors/zzz/pause

// locked runs op under the connector's write lock, or answers 409
// kc.rest.conflict_retry when another request for it is in progress.
func (s *Server) locked(w http.ResponseWriter, name string, op func()) {
	unlock, ok := s.locks.try(name)
	if !ok {
		writeCoded(w, http.StatusConflict, codedError(CodeConflictRetry,
			"another request for connector "+name+" is in progress", "", "retry the request"))
		return
	}
	defer unlock()
	op()
}

// running reports whether the pipeline has a run to stop: running, or
// waiting in recovery.
func running(p *pipeline.Instance) bool {
	st := p.GetStatus()
	return st == pipeline.StatusRunning || st == pipeline.StatusRecovering
}

func failed(p *pipeline.Instance) bool {
	st := p.GetStatus()
	return st == pipeline.StatusDegraded || st == pipeline.StatusSystemStopped
}

// stopPipeline stops a running pipeline gracefully and waits for it: the
// pipeline has fully drained and its positions are durably persisted when this
// returns (invariant 7). The asynchronous Stop is never used, because
// everything after a stop (a start, a position check, a delete) would race the
// drain. A pipeline that is not running is left as it is.
func (s *Server) stopPipeline(ctx context.Context, p *pipeline.Instance) *refusal {
	if !running(p) {
		return nil
	}
	if err := s.pipelines.StopAndWait(ctx, p.ID); err != nil && !cerrors.Is(err, pipeline.ErrPipelineNotRunning) {
		return pipelineRefusal(err)
	}
	return nil
}

// pipelineOf reads the pipeline behind a record. A pipeline that is gone is
// an error, never recreated: its position went with it.
func (s *Server) pipelineOf(ctx context.Context, rec *Record) (*pipeline.Instance, *refusal) {
	p, err := s.pipelines.Get(ctx, rec.PipelineID)
	if err != nil {
		return nil, internalRefusal(cerrors.Errorf("the pipeline %s of connector %s cannot be read: %w", rec.PipelineID, rec.Name, err))
	}
	return p, nil
}

// setState records the state a client asked for and clears a refused-delete
// mark: the connector has been dealt with since.
func (s *Server) setState(ctx context.Context, rec *Record, state string) error {
	next := *rec
	next.RequestedState = state
	next.DeleteRefusedAt = nil
	return s.store.Put(ctx, &next)
}

func (s *Server) pause(w http.ResponseWriter, r *http.Request) { s.halt(w, r, StatePaused) }
func (s *Server) stop(w http.ResponseWriter, r *http.Request)  { s.halt(w, r, StateStopped) }

// halt is pause and stop. Conduit has one graceful stop, so both stop the
// pipeline; the record says which was asked for, and the status reports it.
// This differs from Connect, where pause keeps the tasks assigned and stop
// releases them.
func (s *Server) halt(w http.ResponseWriter, r *http.Request, state string) {
	rec, ok := s.lookup(w, r, unknownConnector)
	if !ok {
		return
	}
	s.locked(w, rec.Name, func() {
		ctx := r.Context()
		p, rf := s.pipelineOf(ctx, rec)
		if rf == nil {
			rf = s.stopPipeline(ctx, p)
		}
		if rf != nil {
			s.writeRefusal(ctx, w, rf)
			return
		}
		if err := s.setState(ctx, rec, state); err != nil {
			s.writeStoreError(w, err)
			return
		}
		s.logMutation(ctx, strings.ToLower(state), rec, "ok")
		if state == StatePaused {
			w.WriteHeader(http.StatusAccepted) // captured: 202, empty body
			return
		}
		w.WriteHeader(http.StatusNoContent) // captured: 204
	})
}

func (s *Server) resume(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.lookup(w, r, unknownConnector)
	if !ok {
		return
	}
	s.locked(w, rec.Name, func() {
		ctx := r.Context()
		p, rf := s.pipelineOf(ctx, rec)
		if rf == nil && !running(p) {
			// Resumes from the stored position.
			if err := s.pipelines.Start(ctx, p.ID); err != nil {
				rf = pipelineRefusal(err)
			}
		}
		if rf != nil {
			s.writeRefusal(ctx, w, rf)
			return
		}
		if err := s.setState(ctx, rec, StateRunning); err != nil {
			s.writeStoreError(w, err)
			return
		}
		s.logMutation(ctx, "resume", rec, "ok")
		w.WriteHeader(http.StatusAccepted) // captured: 202, empty body
	})
}

func (s *Server) restart(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.lookup(w, r, unknownConnector)
	if !ok {
		return
	}
	q := r.URL.Query()
	_, hasTasks := q["includeTasks"]
	_, hasFailed := q["onlyFailed"]
	onlyFailed := strings.EqualFold(q.Get("onlyFailed"), "true")
	s.restartOne(w, r, rec, onlyFailed, hasTasks || hasFailed)
}

func (s *Server) restartTask(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.lookup(w, r, unknownConnector)
	if !ok {
		return
	}
	if r.PathValue("task") != "0" { // a connector has one task, numbered 0
		writeConnectError(w, http.StatusNotFound, "Unknown task "+r.PathValue("task")+" of connector "+rec.Name)
		return
	}
	s.restartOne(w, r, rec, false, false) // captured: 204
}

// restartOne restarts the connector's single unit: a graceful stop, then a
// start from the stored position. includeTasks=false restarts the same unit,
// since Conduit has no separate connector instance.
//
// A connector the client paused or stopped is not started by a restart: the
// restart is a no-op and it stays as asked. A pipeline in recovery backoff is
// refused (409 kc.rest.conflict_retry): its own recovery proceeds.
func (s *Server) restartOne(w http.ResponseWriter, r *http.Request, rec *Record, onlyFailed, withBody bool) {
	s.locked(w, rec.Name, func() {
		ctx := r.Context()
		p, rf := s.pipelineOf(ctx, rec)
		switch {
		case rf != nil:
		case p.GetStatus() == pipeline.StatusRecovering:
			rf = refuse(http.StatusConflict, CodeConflictRetry,
				"the pipeline of connector "+rec.Name+" is recovering; its own recovery proceeds", "", "retry the request once it is running or failed")
		case rec.RequestedState != StateRunning, onlyFailed && !failed(p):
			// Nothing to restart.
		default:
			if rf = s.stopPipeline(ctx, p); rf == nil {
				if err := s.pipelines.Start(ctx, p.ID); err != nil {
					rf = pipelineRefusal(err)
				}
			}
		}
		if rf != nil {
			s.writeRefusal(ctx, w, rf)
			return
		}
		s.logMutation(ctx, "restart", rec, "ok")
		if !withBody {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		st := status{
			Name: rec.Name, Type: rec.Type,
			Connector: connectorStatus{State: stateRestarting, WorkerID: s.cfg.WorkerID},
			Tasks:     []taskStatus{{ID: 0, State: stateRestarting, WorkerID: s.cfg.WorkerID}},
		}
		writeJSON(w, http.StatusAccepted, st) // captured: 202 with the status
	})
}

// hasPosition reports whether deleting the connector's pipeline would delete
// a position. An answer it cannot give is "yes": at a decision point it
// cannot evaluate, the adapter stops.
//
// A pipeline with a run (running or recovering) counts as holding one,
// whatever its stored state says: the stored position is set when the source
// is acked, so a young connector that is running can show none and hold one a
// moment later. Asking it to stop first, to look again, would stop a pipeline
// for a request that is then refused. discard checks once more after the stop.
func (s *Server) hasPosition(ctx context.Context, rec *Record) bool {
	if s.positions == nil {
		return true
	}
	p, err := s.pipelines.Get(ctx, rec.PipelineID)
	if err != nil && !cerrors.Is(err, pipeline.ErrInstanceNotFound) {
		return true
	}
	if err == nil && running(p) {
		return true
	}
	has, err := s.positions.HasPosition(ctx, rec.PipelineID)
	if err != nil {
		s.logger.Warn(ctx).Err(err).Str("connector", rec.Name).Msg("kafka connect REST: cannot tell whether the pipeline holds a position; treating it as holding one")
		return true
	}
	return has
}

// discard deletes the pipeline of rec with its position, then the record. The
// pipeline is stopped first, and waited for. It is the one place the adapter
// deletes a pipeline.
//
// allowPositionLoss is true when the caller said to discard offsets. When it
// is false, the Discarder looks for a position once the pipeline has stopped
// and before it deletes anything; one that appeared since hasPosition looked
// is reported as heldBack, and nothing is deleted (the pipeline stays
// stopped, with its position).
func (s *Server) discard(ctx context.Context, rec *Record, allowPositionLoss bool) (heldBack bool, rf *refusal) {
	p, err := s.pipelines.Get(ctx, rec.PipelineID)
	switch {
	case err == nil:
		if rf := s.stopPipeline(ctx, p); rf != nil {
			return false, rf
		}
		if err := s.discarder.Discard(ctx, rec.PipelineID, allowPositionLoss); err != nil {
			if cerrors.Is(err, ErrPositionHeld) {
				return true, nil
			}
			return false, pipelineRefusal(err)
		}
	case !cerrors.Is(err, pipeline.ErrInstanceNotFound):
		return false, internalRefusal(err)
	}
	if err := s.store.Delete(ctx, rec.Name); err != nil {
		return false, &refusal{status: http.StatusServiceUnavailable, err: err}
	}
	return false, nil
}

func (s *Server) deleteConnector(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.lookup(w, r, "Connector %s not found")
	if !ok {
		return
	}
	s.locked(w, rec.Name, func() {
		ctx := r.Context()
		discard := wantsDiscard(r)
		hasPos := s.hasPosition(ctx, rec)

		switch {
		case !hasPos || discard:
			// Nothing to retain (a connector that never ran), or the caller
			// said to discard. In the first case a position that appeared
			// since hasPosition looked is caught inside discard, after the
			// stop, and handled as if it had been there.
			heldBack, rf := s.discard(ctx, rec, discard)
			switch {
			case rf != nil:
				s.writeRefusal(ctx, w, rf)
			case heldBack && s.cfg.DeleteMode == DeleteSoft:
				s.softDelete(w, r, rec)
			case heldBack:
				// guard: kc-delete-rechecks-position tests=TestDeleteRefusesWhenPositionAppearsAfterTheCheck
				s.refuseDelete(w, r, rec)
			default:
				s.logMutation(ctx, "delete", rec, "ok")
				if hasPos {
					s.logger.Warn(ctx).Str("connector", rec.Name).Msg("kafka connect REST: the position of a deleted connector was discarded at the caller's request")
					w.Header().Add("Warning", `299 conduit "offsets discarded"`)
				}
				w.WriteHeader(http.StatusNoContent)
			}
			return
		case s.cfg.DeleteMode == DeleteSoft:
			// Invariant 3: soft delete keeps the pipeline and its position.
			// guard: kc-soft-delete-keeps-position tests=TestSoftDeleteKeepsPipelineAndPosition
			s.softDelete(w, r, rec)
			return
		default:
			// Invariant 3 (design: DELETE): a delete that would drop the
			// position, and so duplicate every row on a re-create, is
			// refused, never carried out.
			// guard: kc-delete-keeps-offsets tests=TestDeleteRefusesWhenPositionExists
			s.refuseDelete(w, r, rec)
			return
		}
	})
}

func (s *Server) refuseDelete(w http.ResponseWriter, r *http.Request, rec *Record) {
	ctx := r.Context()
	now := time.Now().UTC()
	next := *rec
	next.DeleteRefusedAt = &now
	if err := s.store.Put(ctx, &next); err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.metrics.deleteRefused.Inc()
	s.logger.Error(ctx).Str("connector", rec.Name).Str("pipeline", rec.PipelineID).
		Msg("kafka connect REST: DELETE refused, it would discard the connector's offsets and the pipeline keeps running; " +
			"retry with " + discardHeader + ": true, or start Conduit with --api.kafka-connect.delete-mode=soft")
	writeCoded(w, http.StatusConflict, codedError(CodeDeleteDiscardsOffsets,
		"deleting connector "+rec.Name+" would discard its offsets, so a connector created again under the name would read its source from the start and deliver every row again",
		"", "retry with "+discardHeader+": true to discard the offsets, or start Conduit with --api.kafka-connect.delete-mode=soft to keep them"))
}

// softDelete stops the pipeline gracefully, keeps the pipeline and its
// position, and hides the connector.
func (s *Server) softDelete(w http.ResponseWriter, r *http.Request, rec *Record) {
	ctx := r.Context()
	p, rf := s.pipelineOf(ctx, rec)
	if rf == nil {
		rf = s.stopPipeline(ctx, p)
	}
	if rf != nil {
		s.writeRefusal(ctx, w, rf)
		return
	}
	// Invariant 3 (design: DELETE, soft): this path never calls the pipeline
	// delete. The position stays, so a connector created again with the same
	// config resumes.
	now := time.Now().UTC()
	next := *rec
	next.DeletedAt, next.DeleteRefusedAt, next.RequestedState = &now, nil, StateStopped
	if err := s.store.Put(ctx, &next); err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.logMutation(ctx, "soft_delete", rec, "ok")
	w.WriteHeader(http.StatusNoContent)
}

// reviveOrRefuse handles a create for the name of a soft-deleted connector.
// It returns true when it answered.
//
// An identical config un-deletes: the record is revived and the pipeline
// started when a running connector is asked for, resuming from the retained
// position. A different config is refused naming the keys that differ; the
// retained position belongs to the old config, so nothing starts from it and
// nothing starts fresh. X-Conduit-Discard-Offsets: true discards the old
// pipeline and position first, and the create then proceeds as a new one.
func (s *Server) reviveOrRefuse(w http.ResponseWriter, r *http.Request, rec *Record, cfg map[string]string, state string, tr *translation) (answered bool) {
	ctx := r.Context()
	switch {
	case wantsDiscard(r):
		if _, rf := s.discard(ctx, rec, true); rf != nil {
			s.writeRefusal(ctx, w, rf)
			return true
		}
		s.logger.Warn(ctx).Str("connector", rec.Name).Msg("kafka connect REST: retained offsets discarded at the caller's request")
		return false
	case !reflect.DeepEqual(rec.Config, cfg):
		writeCoded(w, http.StatusConflict, codedError(CodeRetainedOffsetsMismatch,
			"connector "+rec.Name+" was deleted with its offsets retained, and this config differs from it in: "+strings.Join(differingKeys(rec.Config, cfg), ", "),
			"", "send the original config to resume from the retained offsets, send "+discardHeader+": true to discard them, or DELETE /conduit/connectors/"+rec.Name+"/retained"))
		return true
	}

	p, rf := s.pipelineOf(ctx, rec)
	if rf == nil && p != nil {
		if _, gen, _ := parseMarker(p.Config.Description); gen != rec.Generation {
			tr.pipeline.Description = marker(rec.Name, rec.Generation) + tr.pipeline.Description
			rf = s.applyPipeline(ctx, tr, restoreState)
		}
	}
	if rf == nil && state == StateRunning {
		if p, err := s.pipelines.Get(ctx, rec.PipelineID); err == nil && !running(p) {
			if err := s.pipelines.Start(ctx, rec.PipelineID); err != nil {
				rf = pipelineRefusal(err)
			}
		}
	}
	if rf != nil {
		s.writeRefusal(ctx, w, rf)
		return true
	}
	next := *rec
	next.DeletedAt, next.DeleteRefusedAt, next.RequestedState = nil, nil, state
	next.AcceptedGapCodes, next.AcceptedGaps = tr.accepted, tr.acceptedSet
	if err := s.store.Put(ctx, &next); err != nil {
		s.writeStoreError(w, err)
		return true
	}
	s.logMutation(ctx, "revive", &next, "ok")
	w.Header().Set("Location", s.location(r, rec.Name))
	writeJSON(w, http.StatusCreated, s.createdInfo(&next))
	return true
}

// differingKeys lists the config keys whose value differs or that only one
// side has. Names only: values are never put in a message.
func differingKeys(a, b map[string]string) []string {
	seen := map[string]bool{}
	var out []string
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			seen[k] = true
			out = append(out, k)
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok && !seen[k] {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// retainedItem is one entry of GET /conduit/connectors.
type retainedItem struct {
	Name     string    `json:"name"`
	Pipeline string    `json:"pipeline"`
	Since    time.Time `json:"since"`
}

// listRetained lists soft-deleted connectors (state=deleted), whose pipelines
// still hold their sources' resources, and connectors whose last request was
// a refused delete (state=orphaned), which keep running with nothing
// describing them.
func (s *Server) listRetained(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	if state != "deleted" && state != "orphaned" {
		writeConnectError(w, http.StatusBadRequest, "state must be deleted or orphaned")
		return
	}
	recs, err := s.store.List(r.Context())
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	out := []retainedItem{}
	for _, rec := range recs {
		switch {
		case state == "deleted" && rec.DeletedAt != nil:
			out = append(out, retainedItem{rec.Name, rec.PipelineID, *rec.DeletedAt})
		case state == "orphaned" && rec.DeletedAt == nil && rec.DeleteRefusedAt != nil:
			out = append(out, retainedItem{rec.Name, rec.PipelineID, *rec.DeleteRefusedAt})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// discardRetained is the explicit, logged discard of a soft-deleted
// connector's pipeline and position.
func (s *Server) discardRetained(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	s.locked(w, name, func() {
		ctx := r.Context()
		rec, err := s.store.Get(ctx, name)
		switch {
		case cerrors.Is(err, ErrNotFound), err == nil && rec.DeletedAt == nil:
			writeConnectError(w, http.StatusNotFound, fmt.Sprintf("No retained connector %s", name))
			return
		case err != nil:
			s.writeStoreError(w, err)
			return
		}
		if _, rf := s.discard(ctx, rec, true); rf != nil {
			s.writeRefusal(ctx, w, rf)
			return
		}
		s.logger.Warn(ctx).Str("connector", name).Str("pipeline", rec.PipelineID).Msg("kafka connect REST: retained offsets discarded")
		w.WriteHeader(http.StatusNoContent)
	})
}

// countSoftDeleted is the value of the soft-deleted gauge: NaN when the store
// cannot be read, so a scrape shows the gap and not a false zero.
func (s *Server) countSoftDeleted() float64 {
	recs, err := s.store.List(context.Background())
	if err != nil {
		return math.NaN()
	}
	n := 0
	for _, rec := range recs {
		if rec.DeletedAt != nil {
			n++
		}
	}
	return float64(n)
}
