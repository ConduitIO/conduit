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
	"io"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/writelock"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/provisioning"
	"github.com/goccy/go-json"
)

// maxBodyBytes bounds a request body. A connector config is a few KiB; the
// largest real ones (a long table list) are far below this.
const maxBodyBytes = 1 << 20

// nameLocks serializes the writes of one connector name. A second write for a
// name that is being written does not wait: it is answered 409
// kc.rest.conflict_retry, which Strimzi and the Terraform client retry. The
// orchestrator's own admission lock still guards the pipeline underneath.
type nameLocks struct {
	mu   sync.Mutex
	held map[string]struct{}
}

func (l *nameLocks) try(name string) (unlock func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, busy := l.held[name]; busy {
		return nil, false
	}
	if l.held == nil {
		l.held = map[string]struct{}{}
	}
	l.held[name] = struct{}{}
	return func() {
		l.mu.Lock()
		delete(l.held, name)
		l.mu.Unlock()
	}, true
}

// marker is how a pipeline says which connector and which config generation
// it was built from, in its description. It lets a create that crashed
// between the pipeline and the record finish, and a config change that
// crashed between the record and the pipeline be re-applied.
var markerPattern = regexp.MustCompile(`^\[kcrest/v1 name=(\S+) gen=(\d+)\] `)

func marker(name string, gen int64) string {
	return fmt.Sprintf("[kcrest/v1 name=%s gen=%d] ", url.QueryEscape(name), gen)
}

// parseMarker returns the connector name and generation a pipeline
// description carries, or ok=false for a pipeline this adapter did not build.
func parseMarker(desc string) (name string, gen int64, ok bool) {
	m := markerPattern.FindStringSubmatch(desc)
	if m == nil {
		return "", 0, false
	}
	n, err := url.QueryUnescape(m[1])
	if err != nil {
		return "", 0, false
	}
	g, err := strconv.ParseInt(m[2], 10, 64)
	if err != nil {
		return "", 0, false
	}
	return n, g, true
}

// readBody reads a bounded request body.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		writeConnectError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("the request body is larger than %d bytes or unreadable", maxBodyBytes))
		return nil, false
	}
	return b, true
}

// parseConfig reads a JSON object of connector settings. Kafka Connect takes
// strings; clients also send numbers and booleans, which Connect stores as
// their text, and so does this. A null, object or array is refused: it has
// no text form.
func parseConfig(raw map[string]json.RawMessage) (map[string]string, error) {
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		s := strings.TrimSpace(string(v))
		switch {
		case strings.HasPrefix(s, `"`):
			var str string
			if err := json.Unmarshal(v, &str); err != nil {
				return nil, cerrors.Errorf("config value of %q is not a valid string", k)
			}
			out[k] = str
		case s == "true" || s == "false":
			out[k] = s
		case s != "" && (s[0] == '-' || (s[0] >= '0' && s[0] <= '9')):
			out[k] = s
		default:
			return nil, cerrors.Errorf("config value of %q must be a string, number or boolean", k)
		}
	}
	return out, nil
}

// createBody is the body of POST /connectors.
type createBody struct {
	Name         string                     `json:"name"`
	Config       map[string]json.RawMessage `json:"config"`
	InitialState string                     `json:"initial_state"`
}

// parseCreateBody reads a POST /connectors body. It never panics, whatever
// the bytes (a fuzz target holds it to that).
func parseCreateBody(b []byte) (name string, cfg map[string]string, state string, err error) {
	var body createBody
	if err := json.Unmarshal(b, &body); err != nil {
		return "", nil, "", cerrors.Errorf("Unable to parse the request body as a connector: %v", err)
	}
	cfg, err = parseConfig(body.Config)
	if err != nil {
		return "", nil, "", err
	}
	state, err = parseInitialState(body.InitialState)
	return body.Name, cfg, state, err
}

func parseInitialState(s string) (string, error) {
	switch strings.ToUpper(s) {
	case "", stateRunning:
		return StateRunning, nil
	case StatePaused:
		return StatePaused, nil
	case StateStopped:
		return StateStopped, nil
	}
	return "", cerrors.Errorf("initial_state %q is not one of RUNNING, PAUSED, STOPPED", s)
}

func (s *Server) createConnector(w http.ResponseWriter, r *http.Request) {
	b, ok := readBody(w, r)
	if !ok {
		return
	}
	name, cfg, state, err := parseCreateBody(b)
	if err != nil {
		writeConnectError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.write(w, r, name, cfg, state, false)
}

func (s *Server) putConfig(w http.ResponseWriter, r *http.Request) {
	b, ok := readBody(w, r)
	if !ok {
		return
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		writeConnectError(w, http.StatusBadRequest, "Unable to parse the request body as a connector config: "+err.Error())
		return
	}
	cfg, err := parseConfig(raw)
	if err != nil {
		writeConnectError(w, http.StatusBadRequest, err.Error())
		return
	}
	name := r.PathValue("name")
	if n, ok := cfg["name"]; ok && n != name {
		writeConnectError(w, http.StatusBadRequest,
			fmt.Sprintf("Connector name configuration (%s) doesn't match connector name in the URL (%s)", n, name))
		return
	}
	s.write(w, r, name, cfg, StateRunning, true)
}

// write creates a connector, or updates it when put is set and it exists.
func (s *Server) write(w http.ResponseWriter, r *http.Request, name string, cfg map[string]string, state string, put bool) {
	ctx := r.Context()
	acc, rf := parseAcceptCodes(r)
	if rf != nil {
		s.writeRefusal(ctx, w, rf)
		return
	}
	unlock, ok := s.locks.try(name)
	if !ok {
		writeCoded(w, http.StatusConflict, codedError(CodeConflictRetry,
			"another request for connector "+name+" is in progress", "", "retry the request"))
		return
	}
	defer unlock()

	rec, err := s.store.Get(ctx, name)
	if err != nil && !cerrors.Is(err, ErrNotFound) {
		s.writeStoreError(w, err)
		return
	}
	var stored map[string]string
	if err == nil {
		stored = rec.Config
	}
	kept, rf := restoreHidden(cfg, stored)
	if rf != nil {
		s.writeRefusal(ctx, w, rf)
		return
	}
	accept := acc.codes
	var prior *priorAcceptance
	// guard: kc-accept-codes-carry-over tests=TestPut_AcceptanceBelongsToTheConfig|TestRecreateAfterSoftDelete_KeepsAcceptedCodes
	if !acc.present && err == nil && reflect.DeepEqual(rec.Config, cfg) {
		// The same config again, as Strimzi and Terraform send it on every
		// reconcile: it was accepted with these codes, so it is accepted with
		// them and the request is a no-op, not a new 409. A changed config
		// gets no such carry-over: it has to name its own codes.
		accept = rec.AcceptedGapCodes
		prior = &priorAcceptance{codes: rec.AcceptedGapCodes, set: rec.AcceptedGaps}
	}
	tr, rf := s.translate(ctx, name, cfg, kept, accept, prior)
	if rf != nil {
		s.countRefusal(rf, cfg)
		s.writeRefusal(ctx, w, rf)
		return
	}
	if err == nil && rec.DeletedAt != nil {
		// A soft-deleted connector: an identical config revives it, a
		// different one is refused, and a discard header starts over.
		if s.reviveOrRefuse(w, r, rec, cfg, state, tr) {
			return
		}
		rec, err = nil, ErrNotFound
	}
	switch {
	case err == nil && !put:
		writeConnectError(w, http.StatusConflict, "Connector "+name+" already exists")
	case err == nil:
		s.update(w, r, rec, cfg, tr)
	case cerrors.Is(err, ErrNotFound):
		s.create(w, r, name, cfg, state, tr)
	default:
		s.writeStoreError(w, err)
	}
}

// restoreHidden keeps what a UI's read-modify-write would otherwise destroy.
// GET returns a secret as [hidden]; a client that sends that back means "leave
// it", not "set the secret to the text [hidden]". The stored value is put
// back into cfg and reported in kept, which is not checked again as a new
// secret: the client did not send it. With nothing stored to keep (a create, or a key the stored
// config does not have) the placeholder is refused, naming the key.
func restoreHidden(cfg, stored map[string]string) (kept map[string]bool, rf *refusal) {
	for k, v := range cfg {
		if v != hiddenValue {
			continue
		}
		old, ok := stored[k]
		if !ok {
			return nil, refuse(http.StatusBadRequest, CodeHiddenValue,
				"the value of config."+k+" is "+hiddenValue+", the placeholder GET returns in place of a secret, and there is no stored value to keep",
				"config."+k, "send the real value, or a config-provider reference such as ${file:/path/to/secrets.properties:"+k+"}")
		}
		cfg[k] = old
		if kept == nil {
			kept = map[string]bool{}
		}
		kept[k] = true
	}
	return kept, nil
}

func (s *Server) countRefusal(rf *refusal, cfg map[string]string) {
	ce, ok := conduiterr.Get(rf.err)
	if !ok || (ce.Code != CodeTranslationBlocked && ce.Code != CodeGapAcceptanceRequired && ce.Code != CodeGapReacceptanceRequired && ce.Code != CodeLiteralSecret) {
		return
	}
	class := "unknown"
	if f := s.engine.Classify(kcmigrate.Connector{Class: cfg[keyConnectorClass]}).Rules; f != nil {
		class = cfg[keyConnectorClass] // a class the rules know, so the label set is bounded
	}
	s.metrics.refused(ce.Code.Reason(), class)
}

func (s *Server) create(w http.ResponseWriter, r *http.Request, name string, cfg map[string]string, state string, tr *translation) {
	ctx := r.Context()
	// Invariant (design, failure modes): a pipeline with this ID and no
	// record is either this connector's half-finished create, which is
	// finished here, or another connector's, which is refused. Never
	// adopted blindly.
	existing, err := s.pipelines.Get(ctx, tr.pipeline.ID)
	switch {
	case err == nil:
		owner, _, ours := parseMarker(existing.Config.Description)
		if !ours || owner != name {
			writeCoded(w, http.StatusConflict, codedError(CodeNameInvalid,
				"the pipeline "+tr.pipeline.ID+" that the name "+name+" maps to already exists and does not belong to this connector",
				"name", "use a connector name that differs by more than case and punctuation, or remove the pipeline"))
			return
		}
	case !cerrors.Is(err, pipeline.ErrInstanceNotFound):
		s.writeStoreError(w, storeUnavailable(err))
		return
	}

	const gen = 1
	tr.pipeline.Description = marker(name, gen) + tr.pipeline.Description
	if rf := s.applyPipeline(ctx, tr, func(bool) bool { return state == StateRunning }); rf != nil {
		s.writeRefusal(ctx, w, rf)
		return
	}
	rec := &Record{
		Name: name, Config: cfg, PipelineID: tr.pipeline.ID, Type: tr.role, Topics: tr.topics,
		RequestedState: state, Generation: gen, Report: tr.report, CreatedAt: time.Now().UTC(),
		AcceptedGapCodes: tr.accepted,
		AcceptedGaps:     tr.acceptedSet,
	}
	// Last step: until the record exists the connector does not, to a
	// client. A crash before this line leaves a marked pipeline that the
	// next create for the name finishes.
	if err := s.store.Put(ctx, rec); err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.logMutation(ctx, "create", rec, "ok")
	s.logAcceptedGaps(ctx, "create", rec)
	w.Header().Set("Location", s.location(r, name))
	s.addWarnings(w, tr)
	// A create answers with no tasks: Connect has not assigned any yet.
	writeJSON(w, http.StatusCreated, s.createdInfo(rec))
}

func (s *Server) update(w http.ResponseWriter, r *http.Request, rec *Record, cfg map[string]string, tr *translation) {
	ctx := r.Context()
	p, err := s.pipelines.Get(ctx, rec.PipelineID)
	if reflect.DeepEqual(rec.Config, cfg) && slices.Equal(rec.AcceptedGapCodes, tr.accepted) && reflect.DeepEqual(rec.AcceptedGaps, tr.acceptedSet) {
		if err == nil {
			if _, gen, _ := parseMarker(p.Config.Description); gen == rec.Generation {
				// Nothing to do, and nothing is touched: Strimzi PUTs the same
				// config on every reconcile that it thinks differs.
				writeJSON(w, http.StatusOK, s.createdInfo(rec))
				return
			}
		}
		// The record already has this config but the pipeline does not carry
		// its generation: an earlier attempt wrote the record and then failed
		// or crashed. Bring the pipeline to the record; the record is not
		// written again and its generation is not advanced.
		tr.pipeline.Description = marker(rec.Name, rec.Generation) + tr.pipeline.Description
		if rf := s.applyPipeline(ctx, tr, restoreState); rf != nil {
			s.logMutation(ctx, "update", rec, "pipeline_not_updated")
			s.writeRefusal(ctx, w, rf)
			return
		}
		s.logMutation(ctx, "update", rec, "reapplied")
		s.addWarnings(w, tr)
		writeJSON(w, http.StatusOK, s.createdInfo(rec))
		return
	}
	next := *rec
	next.Config, next.Type, next.Topics, next.Report = cfg, tr.role, tr.topics, tr.report
	next.AcceptedGapCodes, next.AcceptedGaps = tr.accepted, tr.acceptedSet
	next.Generation = rec.Generation + 1
	next.DeleteRefusedAt = nil // the connector has been dealt with since
	tr.pipeline.Description = marker(rec.Name, next.Generation) + tr.pipeline.Description

	// Record first, then the pipeline (design, failure modes): a crash
	// between the two leaves a record whose generation the pipeline does not
	// carry, which a retry of this request, or the next start, re-applies.
	if err := s.store.Put(ctx, &next); err != nil {
		s.writeStoreError(w, err)
		return
	}
	if rf := s.applyPipeline(ctx, tr, restoreState); rf != nil {
		if rf.status == http.StatusConflict && (isPositionRefusal(rf.err) || isStopFailed(rf.err)) {
			// Record-ahead is safe here, so this restore may be best effort.
			// The engine refuses before it changes anything. Usually that is
			// before it stops the pipeline; if a position appeared after its
			// preflight it is after the stop, and the engine puts a running
			// pipeline back. (If that restart fails the engine answers
			// provisioning.refused_pipeline_not_restarted, a 503 that is not
			// this branch: the record is then NOT restored, it stays one
			// generation ahead of a pipeline that is stopped on its old
			// config with its position intact. That is safe, nothing is
			// lost; the operator resumes the connector, see
			// docs/operations/kafka-connect-rest-api.md.) Either
			// way the pipeline and its position are intact. If this Put
			// fails or we crash, the record is one generation ahead of the
			// pipeline: Reconcile re-applies at start and is refused again,
			// with a log. Only the GET of the config is wrong in that window.
			// A deterministic refusal, not a transient failure: nothing was
			// changed, so the record goes back to what the pipeline carries
			// and a GET of the config does not show a config that never ran.
			if perr := s.store.Put(ctx, rec); perr != nil {
				s.logger.Error(ctx).Err(perr).Str("connector", rec.Name).Msg("kafka connect REST: could not restore the record after a refused update")
			}
		}
		s.logMutation(ctx, "update", &next, "pipeline_not_updated")
		s.writeRefusal(ctx, w, rf)
		return
	}
	s.logMutation(ctx, "update", &next, "ok")
	s.logAcceptedGaps(ctx, "update", &next)
	s.addWarnings(w, tr)
	writeJSON(w, http.StatusOK, s.createdInfo(&next))
}

// applyPipeline creates or updates the pipeline of tr through the
// provisioning service's ImportAPI, which holds the pipeline's lock and the
// lifecycle's mutation mark for the whole change, stops a running pipeline
// with StopAndWait (drained, positions durable: invariant 7), imports in one
// store transaction (invariant 5), and starts it again when startAfter says
// so, given whether it was running. An update restarts only what was running;
// a create starts per the requested state.
//
// Nothing here stops, imports or starts on its own: a Start from the main API
// or the CLI is refused by the mark until the import has committed, so no run
// is ever built from a half-applied config.
func (s *Server) applyPipeline(ctx context.Context, tr *translation, startAfter func(wasRunning bool) bool) *refusal {
	if err := s.importer.ImportAPI(ctx, tr.pipeline, startAfter); err != nil {
		return pipelineRefusal(err)
	}
	return nil
}

// restoreState starts a pipeline after an update only if it was running.
func restoreState(wasRunning bool) bool { return wasRunning }

// pipelineRefusal maps an engine error to the answer: a pipeline that is
// starting, running or recovering is a retryable 409, anything else is an
// internal error carrying the engine's own code when it has one.
func pipelineRefusal(err error) *refusal {
	// A write of the same pipeline through the main API holds its write lock
	// (#2992): the same retryable answer, nothing was changed.
	if cerrors.Is(err, pipeline.ErrPipelineRunning) || cerrors.Is(err, pipeline.ErrPipelineConfigChanging) || cerrors.Is(err, writelock.ErrBusy) {
		return refuse(http.StatusConflict, CodeConflictRetry,
			"the pipeline is starting, running or recovering, so it cannot be changed now", "", "retry the request")
	}
	// Invariant 2: a change that would delete a stored source position is
	// refused by the engine, and answered as a conflict with its own code
	// and suggestion, not as an internal error.
	if isPositionRefusal(err) {
		return &refusal{status: http.StatusConflict, err: err}
	}
	// The running pipeline could not be stopped for the change (#3733): its
	// source had failed. Nothing was changed and the engine put the pipeline
	// back, so this is a conflict the client may resend once the cause is fixed.
	if isStopFailed(err) {
		return &refusal{status: http.StatusConflict, err: err}
	}
	// The change was refused after the pipeline was stopped for it and it
	// could not be restarted: say so, the caller must start it.
	if ce, ok := conduiterr.Get(err); ok && ce.Code.Reason() == provisioning.CodeRefusedPipelineNotRestarted.Reason() {
		return &refusal{status: http.StatusServiceUnavailable, err: err}
	}
	return internalRefusal(err)
}

func (s *Server) createdInfo(r *Record) info {
	return info{Name: r.Name, Config: s.visibleConfig(r), Tasks: []taskID{}, Type: r.Type}
}

func (s *Server) location(r *http.Request, name string) string {
	return "http://" + r.Host + "/connectors/" + url.PathEscape(name)
}

func (s *Server) addWarnings(w http.ResponseWriter, tr *translation) {
	for _, h := range tr.warnings {
		w.Header().Add("Warning", h)
	}
}

// logMutation logs one mutating request. Config values are never logged.
func (s *Server) logMutation(ctx context.Context, route string, r *Record, outcome string) {
	s.logger.Info(ctx).Str("connector", r.Name).Str("pipeline", r.PipelineID).Str("route", route).
		Int64("generation", r.Generation).Str("outcome", outcome).Msg("kafka connect REST request")
}

// logAcceptedGaps is the audit line of a create or update that accepted gaps by
// name: which connector, which codes. It is a warning, not an info line,
// because the pipeline it describes runs with a behavior the original
// connector did not have, and an operator reading logs for why should find it.
// Nothing is logged when no gap was accepted.
func (s *Server) logAcceptedGaps(ctx context.Context, route string, r *Record) {
	if len(r.AcceptedGapCodes) == 0 {
		return
	}
	s.logger.Warn(ctx).Str("connector", r.Name).Str("pipeline", r.PipelineID).Str("route", route).
		Int64("generation", r.Generation).Strs("accepted_gap_codes", r.AcceptedGapCodes).
		Msg("kafka connect REST: gaps accepted by name through " + AcceptGapCodesHeader)
}

func (s *Server) getReport(w http.ResponseWriter, req *http.Request) {
	r, ok := s.lookup(w, req, "Connector %s not found")
	if !ok {
		return
	}
	if len(r.Report) == 0 {
		writeConnectError(w, http.StatusNotFound, "No report stored for connector "+r.Name)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(r.Report)
}

// isStopFailed reports whether err is the engine's answer that the running
// pipeline could not be stopped for a change and was left on its old config.
func isStopFailed(err error) bool {
	ce, ok := conduiterr.Get(err)
	return ok && ce.Code.Reason() == provisioning.CodePipelineStopFailed.Reason()
}

func isPositionRefusal(err error) bool {
	ce, ok := conduiterr.Get(err)
	return ok && ce.Code.Reason() == provisioning.CodePositionResetRefused.Reason()
}
