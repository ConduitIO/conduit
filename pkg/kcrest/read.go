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
	"strconv"
	"strings"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/lint"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/conduit/pkg/pipeline"
)

// Connector states as Kafka Connect reports them.
const (
	stateRunning    = "RUNNING"
	stateRestarting = "RESTARTING"
	stateFailed     = "FAILED"
)

// info is the body of GET /connectors/{name}.
type info struct {
	Name   string            `json:"name"`
	Config map[string]string `json:"config"`
	Tasks  []taskID          `json:"tasks"`
	Type   string            `json:"type"`
}

type taskID struct {
	Connector string `json:"connector"`
	Task      int    `json:"task"`
}

// status is the body of GET /connectors/{name}/status.
type status struct {
	Name      string          `json:"name"`
	Connector connectorStatus `json:"connector"`
	Tasks     []taskStatus    `json:"tasks"`
	Type      string          `json:"type"`
}

type connectorStatus struct {
	State    string `json:"state"`
	WorkerID string `json:"worker_id"`
	Trace    string `json:"trace,omitempty"`
}

type taskStatus struct {
	ID       int    `json:"id"`
	State    string `json:"state"`
	WorkerID string `json:"worker_id"`
	Trace    string `json:"trace,omitempty"`
}

const (
	jsonConfig = "config"
	keyTopics  = "topics"
)

// keyConnectorClass is the config key that names the connector class.
const keyConnectorClass = "connector.class"

// hiddenValue is what Kafka Connect shows in place of a password-typed value.
const hiddenValue = "[hidden]"

// visibleConfig returns the config as the client sent it plus the name, which
// Kafka Connect adds on the way out. The map is a copy.
//
// A value that is a secret is shown as [hidden]. What counts as a secret is
// what `conduit kc lint` and `kc diff` hide: the rule data says so, or the key
// name does (lint.IsSecret), or the value carries one (lint.LooksSecret, a URL
// with userinfo or a password= parameter). A config-provider reference
// (${file:...}, ${env:...}) is a pointer, not a secret, and is returned as it
// was sent: Strimzi compares what it sent with what it reads and would
// rewrite the connector on every reconcile otherwise. A plain secret value is
// refused on create and on PUT (kc.rest.literal_secret; a stored value the
// client sent back as [hidden] is kept as it is), so a record holds only
// references under secret keys; this hides what the refusal does not catch.
func (s *Server) visibleConfig(r *Record) map[string]string {
	class := r.Config[keyConnectorClass]
	out := make(map[string]string, len(r.Config)+1)
	for k, v := range r.Config {
		if s.isSecretValue(class, k, v) {
			v = hiddenValue
		}
		out[k] = v
	}
	out["name"] = r.Name
	return out
}

// isSecretValue is the one predicate for "this value is a secret": a read
// hides what it accepts and a write refuses it, so the two cannot disagree. A
// value that would be hidden on read but accepted on write would be stored
// and then overwritten by the placeholder when a UI reads and writes the
// config back.
func (s *Server) isSecretValue(class, key, value string) bool {
	if strings.TrimSpace(value) == "" || value == hiddenValue || rules.IsReference(value) {
		return false
	}
	return lint.IsSecret(s.engine.KeyInfo(class, key), key) || lint.LooksSecret(value)
}

func (s *Server) infoOf(r *Record) info {
	return info{Name: r.Name, Config: s.visibleConfig(r), Tasks: []taskID{{Connector: r.Name, Task: 0}}, Type: r.Type}
}

// lookup returns the record of the {name} path value, or writes the answer
// and returns false. A soft-deleted connector is not found, as in Connect.
// notFound is the message Connect gives for this endpoint.
func (s *Server) lookup(w http.ResponseWriter, req *http.Request, notFound string) (*Record, bool) {
	name := req.PathValue("name")
	rec, err := s.store.Get(req.Context(), name)
	switch {
	case err == nil && rec.DeletedAt == nil:
		return rec, true
	case err == nil, cerrors.Is(err, ErrNotFound):
		writeConnectError(w, http.StatusNotFound, strings.ReplaceAll(notFound, "%s", name))
	default:
		s.writeStoreError(w, err)
	}
	return nil, false
}

func (s *Server) writeStoreError(w http.ResponseWriter, err error) {
	// The client gets a coded, generic message; the full cause is logged here.
	s.logger.Error(context.Background()).Err(err).AnErr("cause", rootCause(err)).Msg("kafka connect REST: store error")
	if ce, ok := conduiterr.Get(err); ok {
		code := http.StatusServiceUnavailable
		if ce.Code == CodeStoreVersionUnsupported {
			code = http.StatusConflict
		}
		writeCoded(w, code, err)
		return
	}
	writeConnectError(w, http.StatusInternalServerError, "internal error")
}

// statusOf maps the pipeline behind r to a Connect status. It reads the
// pipeline, never its own memory, so a pipeline stopped from the web UI is
// reported as stopped.
//
// Connect has one connector and N tasks; Conduit runs one source or one
// destination per pipeline, so there is exactly one task. A paused connector
// reports its task paused, and a stopped one reports no tasks, which is what
// Connect settles to (it reports the stale RUNNING task for a moment after a
// pause or stop; clients poll for that, so reporting the settled state is
// safe).
func (s *Server) statusOf(r *Record, p *pipeline.Instance, err error) status {
	st := status{Name: r.Name, Type: r.Type, Tasks: []taskStatus{}}
	task := func(state, trace string) {
		st.Connector = connectorStatus{State: state, WorkerID: s.cfg.WorkerID, Trace: trace}
		st.Tasks = []taskStatus{{ID: 0, State: state, WorkerID: s.cfg.WorkerID, Trace: trace}}
	}
	if err != nil {
		// The cause is not shown to the client: it is the engine's own error.
		task(stateFailed, "the pipeline "+r.PipelineID+" of this connector cannot be read")
		return st
	}
	switch p.GetStatus() {
	case pipeline.StatusRunning:
		task(stateRunning, "")
	case pipeline.StatusRecovering:
		task(stateRestarting, "")
	case pipeline.StatusDegraded, pipeline.StatusSystemStopped:
		task(stateFailed, p.Error)
	case pipeline.StatusUserStopped:
		if r.RequestedState == StatePaused {
			task(StatePaused, "")
		} else {
			// Stopped by a stop request, or from outside the adapter.
			st.Connector = connectorStatus{State: StateStopped, WorkerID: s.cfg.WorkerID}
		}
	default:
		// A status this version does not know is failed, never running.
		task(stateFailed, p.Error)
	}
	return st
}

func (s *Server) statusFor(req *http.Request, r *Record) status {
	p, err := s.pipelines.Get(req.Context(), r.PipelineID)
	return s.statusOf(r, p, err)
}

// rootInfo is the body of GET /.
type rootInfo struct {
	Version        string `json:"version"`
	Commit         string `json:"commit"`
	KafkaClusterID string `json:"kafka_cluster_id"`
}

func (s *Server) getRoot(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, rootInfo{Version: s.cfg.Version, Commit: s.cfg.Commit, KafkaClusterID: defaultWorkerID})
}

// getHealth is the pod probe. Strimzi needs a 2xx and nothing else; the body
// is Conduit's, not a captured Connect body.
func (s *Server) getHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "healthy"})
}

type pluginInfo struct {
	Class   string `json:"class"`
	Type    string `json:"type"`
	Version string `json:"version"`
}

// getPlugins lists the classes migrate has rules for.
func (s *Server) getPlugins(w http.ResponseWriter, _ *http.Request) {
	out := []pluginInfo{}
	for _, class := range s.engine.Classes() {
		// Classify with no keys yields the class's rule file without touching
		// a config. A class with no pipeline (the MirrorMaker heartbeat and
		// checkpoint connectors) is not listed: a create of it can never
		// succeed. Listing a class says migrate has rules for it, not that a
		// create of it is accepted: that needs a config with no blocking
		// finding, and no real class has one today
		// (TestCreate_NoRealClassIsAcceptedToday).
		f := s.engine.Classify(kcmigrate.Connector{Class: class}).Rules
		if f == nil || f.NoPipeline() {
			continue
		}
		out = append(out, pluginInfo{Class: class, Type: f.Scope, Version: s.cfg.Version})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) listConnectors(w http.ResponseWriter, req *http.Request) {
	recs, err := s.store.List(req.Context())
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	live := recs[:0:0]
	for _, r := range recs {
		if r.DeletedAt == nil {
			live = append(live, r)
		}
	}
	expand := map[string]bool{}
	for _, e := range req.URL.Query()["expand"] {
		expand[e] = true
	}
	if !expand["status"] && !expand["info"] {
		names := make([]string, 0, len(live))
		for _, r := range live {
			names = append(names, r.Name)
		}
		writeJSON(w, http.StatusOK, names)
		return
	}
	out := make(map[string]map[string]any, len(live))
	for _, r := range live {
		m := map[string]any{}
		if expand["status"] {
			m["status"] = s.statusFor(req, r)
		}
		if expand["info"] {
			m["info"] = s.infoOf(r)
		}
		out[r.Name] = m
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) getConnector(w http.ResponseWriter, req *http.Request) {
	if r, ok := s.lookup(w, req, "Connector %s not found"); ok {
		writeJSON(w, http.StatusOK, s.infoOf(r))
	}
}

func (s *Server) getConfig(w http.ResponseWriter, req *http.Request) {
	if r, ok := s.lookup(w, req, "Connector %s not found"); ok {
		writeJSON(w, http.StatusOK, s.visibleConfig(r))
	}
}

func (s *Server) getStatus(w http.ResponseWriter, req *http.Request) {
	if r, ok := s.lookup(w, req, "No status found for connector %s"); ok {
		writeJSON(w, http.StatusOK, s.statusFor(req, r))
	}
}

// getTasks answers with the one task. Connect's task config is the connector
// config plus task.class; the class of Connect's task is not known here, so
// it is left out rather than invented.
func (s *Server) getTasks(w http.ResponseWriter, req *http.Request) {
	if r, ok := s.lookup(w, req, "Connector %s not found"); ok {
		writeJSON(w, http.StatusOK, []map[string]any{{
			"id":       taskID{Connector: r.Name, Task: 0},
			jsonConfig: s.visibleConfig(r),
		}})
	}
}

func (s *Server) getTaskStatus(w http.ResponseWriter, req *http.Request) {
	r, ok := s.lookup(w, req, "Connector %s not found")
	if !ok {
		return
	}
	// A connector has one task, numbered 0.
	if n, err := strconv.Atoi(req.PathValue("task")); err != nil || n != 0 {
		writeConnectError(w, http.StatusNotFound, "Unknown task "+req.PathValue("task")+" of connector "+r.Name)
		return
	}
	st := s.statusFor(req, r)
	if len(st.Tasks) == 0 {
		writeConnectError(w, http.StatusNotFound, "No status found for task "+r.Name+"-0")
		return
	}
	writeJSON(w, http.StatusOK, st.Tasks[0])
}

func (s *Server) getTopics(w http.ResponseWriter, req *http.Request) {
	if r, ok := s.lookup(w, req, "Connector %s not found"); ok {
		topics := r.Topics
		if topics == nil {
			topics = []string{}
		}
		writeJSON(w, http.StatusOK, map[string]any{r.Name: map[string][]string{keyTopics: topics}})
	}
}

// rootCause returns the innermost error of a chain. A ConduitError's Error is
// its client-safe message, so the log needs the cause itself.
func rootCause(err error) error {
	for {
		next := cerrors.Unwrap(err)
		if next == nil {
			return err
		}
		err = next
	}
}
