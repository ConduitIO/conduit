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
	"crypto/sha256"
	"crypto/subtle"
	"net"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/http/apisec"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	"github.com/conduitio/conduit/pkg/provisioning/config/yaml"
	promclient "github.com/prometheus/client_golang/prometheus"
)

// Config configures a [Server].
type Config struct {
	// Token is the API token. Empty means no authentication, which
	// [ValidateBind] allows on a loopback address only. HTTP Basic carries it
	// as the password with any user name; a Bearer header carries it as is.
	Token string
	// Version and Commit answer GET /. Commit defaults to the VCS revision of
	// the build, or "unknown" when the build info does not prove one (no VCS
	// stamp, or a modified tree); see revisionFromBuildInfo.
	Version string
	Commit  string
	// WorkerID is the worker_id reported in statuses; Conduit is one worker.
	// Defaults to "conduit".
	WorkerID string
	// DeleteMode is DeleteRefuse (the default when empty) or DeleteSoft.
	DeleteMode string
}

// defaultWorkerID is the worker_id of statuses and the kafka_cluster_id of
// GET /: Conduit is one worker in one "cluster".
const defaultWorkerID = "conduit"

// Pipelines is the part of the orchestrator the adapter uses. The adapter
// calls it and changes none of its behavior: Stop(force=false) drains and
// checkpoints, Start resumes from the stored position.
type Pipelines interface {
	Get(ctx context.Context, id string) (*pipeline.Instance, error)
	List(ctx context.Context) map[string]*pipeline.Instance
	Start(ctx context.Context, id string) error
	// StopAndWait stops the pipeline gracefully and returns only once it has
	// fully drained and its positions are durably persisted. The adapter never
	// uses the asynchronous Stop: a change made while a pipeline still drains
	// races its last acks.
	StopAndWait(ctx context.Context, id string) error
}

// Positions says whether a pipeline holds a position that a delete would
// discard. An error is treated as "holds one": the adapter fails closed.
type Positions interface {
	HasPosition(ctx context.Context, pipelineID string) (bool, error)
}

// ErrPositionHeld is returned by a [Discarder] that was not allowed to discard
// a position and found one.
var ErrPositionHeld = cerrors.New("kcrest: the pipeline holds a position")

// Discarder deletes a pipeline with its connectors, processors and positions.
//
// allowPositionLoss is true only when the caller said, in so many words, to
// discard offsets. When it is false the Discarder checks, after the pipeline
// has stopped and before it deletes anything, that no position exists, and
// returns [ErrPositionHeld] if one does: a position can appear between the
// adapter's own check and the delete (a young connector's first ack lands
// while its run drains), and that check cannot see it.
type Discarder interface {
	Discard(ctx context.Context, pipelineID string, allowPositionLoss bool) error
}

// Delete modes, the values of api.kafka-connect.delete-mode.
const (
	// DeleteRefuse is the default: DELETE of a connector whose pipeline holds
	// a position is refused.
	DeleteRefuse = "refuse"
	// DeleteSoft stops and hides the connector and keeps its pipeline and
	// position, so a connector created again under the name resumes.
	DeleteSoft = "soft"
)

// Importer creates or updates a pipeline from a config, tagged as
// provisioned by the API, as one atomic change: see
// provisioning.Service.ImportAPI, which satisfies it.
type Importer interface {
	ImportAPI(ctx context.Context, cfg config.Pipeline, startAfter func(wasRunning bool) bool) error
}

// Deps are what a [Server] works with.
type Deps struct {
	Store     *Store
	Pipelines Pipelines
	Importer  Importer
	Positions Positions
	Discarder Discarder
	Engine    *rules.Engine
	Logger    log.CtxLogger
	// Registry may be nil, which skips metrics.
	Registry promclient.Registerer
}

// Server is the Kafka Connect REST handler. It is safe for concurrent use.
type Server struct {
	cfg       Config
	store     *Store
	pipelines Pipelines
	importer  Importer
	positions Positions
	discarder Discarder
	parser    *yaml.Parser
	locks     nameLocks
	engine    *rules.Engine
	logger    log.CtxLogger
	metrics   *metrics
	token     [sha256.Size]byte
	handler   http.Handler
}

// New builds a Server.
func New(cfg Config, d Deps) *Server {
	if cfg.WorkerID == "" {
		cfg.WorkerID = defaultWorkerID
	}
	if cfg.DeleteMode == "" {
		cfg.DeleteMode = DeleteRefuse
	}
	if cfg.Commit == "" {
		cfg.Commit = vcsRevision()
	}
	s := &Server{
		cfg: cfg, store: d.Store, pipelines: d.Pipelines, importer: d.Importer, positions: d.Positions, discarder: d.Discarder, engine: d.Engine,
		parser:  yaml.NewParser(d.Logger),
		logger:  d.Logger.WithComponent("kcrest.Server"),
		metrics: newMetrics(d.Registry),
		token:   sha256.Sum256([]byte(cfg.Token)),
	}
	s.metrics.softDeleted(d.Registry, s.countSoftDeleted)
	s.handler = s.routes()
	return s
}

// Handler returns the HTTP handler to serve.
func (s *Server) Handler() http.Handler { return s.handler }

// unknownCommit is what GET / reports as the commit when the build does not
// prove one. It is never replaced by a guess.
const unknownCommit = "unknown"

func vcsRevision() string {
	return revisionFromBuildInfo(debug.ReadBuildInfo())
}

// revisionFromBuildInfo returns the commit the binary was built from, or
// unknownCommit when the build info does not prove one. Go stamps vcs.revision
// only when it builds a package of the main module from a VCS checkout; a
// build from a list of .go files (the release build until v0.23.0) carries no
// VCS settings at all. A build from a modified tree (vcs.modified=true) is not
// that commit, so it is reported as unknown too rather than as a commit the
// binary does not match.
func revisionFromBuildInfo(info *debug.BuildInfo, ok bool) string {
	if !ok || info == nil {
		return unknownCommit
	}
	var revision, modified string
	for _, kv := range info.Settings {
		switch kv.Key {
		case "vcs.revision":
			revision = kv.Value
		case "vcs.modified":
			modified = kv.Value
		}
	}
	if revision == "" || modified != "false" {
		return unknownCommit
	}
	return revision
}

// handlers maps an HTTP method to its handler for one path.
type handlers map[string]http.HandlerFunc

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	add := func(pattern string, h handlers) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			f, ok := h[r.Method]
			if !ok {
				allow := make([]string, 0, len(h))
				for m := range h {
					allow = append(allow, m)
				}
				w.Header().Set("Allow", strings.Join(allow, ", "))
				writeConnectError(w, http.StatusMethodNotAllowed, "HTTP 405 Method Not Allowed")
				return
			}
			f(w, r)
		})
	}
	add("/{$}", handlers{http.MethodGet: s.getRoot})
	add("/health", handlers{http.MethodGet: s.getHealth})
	add("/connector-plugins", handlers{http.MethodGet: s.getPlugins})
	add("/connectors", handlers{http.MethodGet: s.listConnectors, http.MethodPost: s.createConnector})
	add("/connectors/{name}", handlers{http.MethodGet: s.getConnector, http.MethodDelete: s.deleteConnector})
	add("/connectors/{name}/pause", handlers{http.MethodPut: s.pause})
	add("/connectors/{name}/resume", handlers{http.MethodPut: s.resume})
	add("/connectors/{name}/stop", handlers{http.MethodPut: s.stop})
	add("/connectors/{name}/restart", handlers{http.MethodPost: s.restart})
	add("/connectors/{name}/tasks/{task}/restart", handlers{http.MethodPost: s.restartTask})
	add("/conduit/connectors", handlers{http.MethodGet: s.listRetained})
	add("/conduit/connectors/{name}/retained", handlers{http.MethodDelete: s.discardRetained})
	add("/connectors/{name}/config", handlers{http.MethodGet: s.getConfig, http.MethodPut: s.putConfig})
	add("/conduit/connectors/{name}/report", handlers{http.MethodGet: s.getReport})
	add("/connectors/{name}/status", handlers{http.MethodGet: s.getStatus})
	add("/connectors/{name}/tasks", handlers{http.MethodGet: s.getTasks})
	add("/connectors/{name}/tasks/{task}/status", handlers{http.MethodGet: s.getTaskStatus})
	add("/connectors/{name}/topics", handlers{http.MethodGet: s.getTopics})

	// Endpoints Kafka Connect has and this version deliberately does not
	// serve. A coded 501 tells a client why, where a 404 would say the path
	// does not exist.
	for _, p := range []string{
		"/connectors/{name}/offsets",
		"/connectors/{name}/topics/reset",
		"/connector-plugins/{class}/config/validate",
		"/admin/loggers",
		"/admin/loggers/{logger}",
	} {
		mux.HandleFunc(p, s.notImplemented)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeConnectError(w, http.StatusNotFound, "HTTP 404 Not Found")
	})
	return s.instrument(s.authenticate(mux))
}

// notImplemented answers a deferred endpoint with the coded 501.
func (s *Server) notImplemented(w http.ResponseWriter, r *http.Request) {
	writeCoded(w, http.StatusNotImplemented, codedError(CodeNotImplemented,
		r.Method+" "+r.URL.Path+" is not served by Conduit's Kafka Connect REST API yet",
		"", "use the Conduit API or CLI for this operation; see docs/operations/kafka-connect-rest-api.md for what is served"))
}

// open reports whether the request needs no credentials: the pod probe
// cannot send a token, and the root document is what a client reads to see
// that the address is a Connect worker at all.
func open(r *http.Request) bool {
	return r.Method == http.MethodGet && (r.URL.Path == "/" || r.URL.Path == "/health")
}

// authenticate refuses a request without the token when one is configured.
// It accepts Authorization: Bearer <token> and HTTP Basic with any user name
// and the token as the password (the Terraform client library and Kafka UI
// send Basic).
func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.Token == "" || open(r) || s.validCredentials(r) {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="conduit"`)
		writeCoded(w, http.StatusUnauthorized, codedError(apisec.CodeUnauthenticated,
			"missing or invalid credentials", "",
			"send Authorization: Bearer <api token>, or HTTP Basic with the API token as the password"))
	})
}

func (s *Server) validCredentials(r *http.Request) bool {
	var got string
	if h := r.Header.Get("Authorization"); len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		got = strings.TrimSpace(h[7:])
	} else {
		_, pass, ok := r.BasicAuth()
		if !ok {
			return false
		}
		got = pass
	}
	sum := sha256.Sum256([]byte(got))
	return subtle.ConstantTimeCompare(sum[:], s.token[:]) == 1
}

// statusWriter records the status code for metrics.
type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(c int) {
	w.code = c
	w.ResponseWriter.WriteHeader(c)
}

func (s *Server) instrument(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(sw, r)
		s.metrics.observe(r, sw.code, time.Since(start))
	})
}

// Guard refuses a request that check refuses, with Connect's error envelope
// and the check's own code. pkg/conduit passes the main API's
// apisec.BrowserPolicy.CheckRequest, so this listener gets the same Host
// (DNS rebinding) and Origin (CSRF) checks on a loopback bind. It does not
// apply the main API's Content-Type rule: Strimzi sends pause, resume and
// restart with no body and no content type, and the rule was written for
// browsers. Guard sits outside authentication, so a rebinding attempt is
// refused before any credential is considered.
func Guard(check func(*http.Request) error, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := check(r); err != nil {
			writeCoded(w, http.StatusForbidden, err)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ValidateBind refuses an address that is reachable from the network when no
// token is configured. It is the startup check behind kc.rest.insecure_bind;
// pkg/conduit calls it from Config.Validate.
func ValidateBind(address, token string) error {
	if address == "" || token != "" || isLoopback(address) {
		return nil
	}
	return codedError(CodeInsecureBind,
		"api.kafka-connect.address is "+address+", which is reachable from the network, and no API token is configured",
		"api.kafka-connect.address",
		"set api.token-file (CONDUIT_API_TOKEN_FILE) or api.token (CONDUIT_API_TOKEN), or bind api.kafka-connect.address to 127.0.0.1")
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
