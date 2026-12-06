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
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/conduitio/conduit-commons/database"
	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/http/apisec"
	"github.com/conduitio/conduit/pkg/kcmigrate/lint"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/goccy/go-json"
	"github.com/matryer/is"
	promclient "github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
	"pgregory.net/rapid"
)

// fakePipelines serves pipeline instances by ID.
type fakePipelines map[string]*pipeline.Instance

func (f fakePipelines) List(context.Context) map[string]*pipeline.Instance { return f }
func (f fakePipelines) Start(context.Context, string) error                { return nil }
func (f fakePipelines) StopAndWait(context.Context, string) error          { return nil }

func (f fakePipelines) Get(_ context.Context, id string) (*pipeline.Instance, error) {
	if p, ok := f[id]; ok {
		return p, nil
	}
	return nil, pipeline.ErrInstanceNotFound
}

func instance(id string, s pipeline.Status, errMsg string) *pipeline.Instance {
	p := &pipeline.Instance{ID: id, Error: errMsg}
	p.SetStatus(s)
	return p
}

func newTestServer(t *testing.T, token string, db database.DB, pls Pipelines) *Server {
	t.Helper()
	engine, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	return New(Config{Token: token, Version: "v9.9.9", Commit: "abc123"}, Deps{Store: NewStore(db), Pipelines: pls, Engine: engine, Logger: log.Nop(), Registry: promclient.NewRegistry()})
}

func seed(t *testing.T, db database.DB, r *Record) {
	t.Helper()
	if err := NewStore(db).Put(context.Background(), r); err != nil {
		t.Fatal(err)
	}
}

func do(h http.Handler, method, path string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(context.Background(), method, path, strings.NewReader(""))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func decode[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	b, _ := io.ReadAll(w.Body)
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("body %q is not the expected JSON: %v", b, err)
	}
	return v
}

func rec(name string) *Record {
	return &Record{
		Name: name, Type: TypeSource, PipelineID: "kc-" + name,
		Config:         map[string]string{"connector.class": "io.debezium.connector.mysql.MySqlConnector", "tasks.max": "1", "database.password": "${file:/secrets/db:password}"},
		Topics:         []string{"dbserver1", "dbserver1.inventory.customers"},
		RequestedState: StateRunning,
	}
}

func TestRootAndHealthNeedNoToken(t *testing.T) {
	is := is.New(t)
	s := newTestServer(t, "s3cret", &inmemory.DB{}, fakePipelines{})

	w := do(s.Handler(), http.MethodGet, "/", nil)
	is.Equal(w.Code, http.StatusOK)
	is.Equal(decode[rootInfo](t, w), rootInfo{Version: "v9.9.9", Commit: "abc123", KafkaClusterID: "conduit"})
	is.Equal(w.Header().Get("Content-Type"), "application/json")

	is.Equal(do(s.Handler(), http.MethodGet, "/health", nil).Code, http.StatusOK)
}

func TestAuthentication(t *testing.T) {
	db := &inmemory.DB{}
	seed(t, db, rec("a"))
	s := newTestServer(t, "s3cret", db, fakePipelines{"kc-a": instance("kc-a", pipeline.StatusRunning, "")})

	basic := func(user, pass string) map[string]string {
		r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
		r.SetBasicAuth(user, pass)
		return map[string]string{"Authorization": r.Header.Get("Authorization")}
	}
	for _, tc := range []struct {
		name string
		hdr  map[string]string
		want int
	}{
		{"none", nil, http.StatusUnauthorized},
		{"bearer", map[string]string{"Authorization": "Bearer s3cret"}, http.StatusOK},
		{"bearer lowercase scheme", map[string]string{"Authorization": "bearer s3cret"}, http.StatusOK},
		{"bearer wrong", map[string]string{"Authorization": "Bearer nope"}, http.StatusUnauthorized},
		{"basic any user", basic("terraform", "s3cret"), http.StatusOK},
		{"basic empty user", basic("", "s3cret"), http.StatusOK},
		{"basic wrong password", basic("terraform", "nope"), http.StatusUnauthorized},
		{"the token as a user name is not a password", basic("s3cret", ""), http.StatusUnauthorized},
		{"other scheme", map[string]string{"Authorization": "Digest s3cret"}, http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := do(s.Handler(), http.MethodGet, "/connectors", tc.hdr)
			is.New(t).Equal(w.Code, tc.want)
			if tc.want == http.StatusUnauthorized {
				body := decode[errorBody](t, w)
				is.New(t).Equal(body.ErrorCode, 401)
				is.New(t).Equal(body.ConduitCode, "api.unauthenticated")
				is.New(t).True(body.Suggestion != "")
				is.New(t).True(w.Header().Get("WWW-Authenticate") != "")
			}
		})
	}
}

func TestNoTokenConfiguredIsOpen(t *testing.T) {
	is := is.New(t)
	s := newTestServer(t, "", &inmemory.DB{}, fakePipelines{})
	is.Equal(do(s.Handler(), http.MethodGet, "/connectors", nil).Code, http.StatusOK)
}

func TestUnknownPathAndMethodUseTheConnectEnvelope(t *testing.T) {
	is := is.New(t)
	s := newTestServer(t, "", &inmemory.DB{}, fakePipelines{})

	w := do(s.Handler(), http.MethodGet, "/nope", nil)
	is.Equal(w.Code, 404)
	is.Equal(decode[errorBody](t, w), errorBody{ErrorCode: 404, Message: "HTTP 404 Not Found"})

	w = do(s.Handler(), http.MethodPost, "/health", nil)
	is.Equal(w.Code, 405)
	is.Equal(decode[errorBody](t, w), errorBody{ErrorCode: 405, Message: "HTTP 405 Method Not Allowed"})
	is.Equal(w.Header().Get("Allow"), "GET")
}

func TestDeferredEndpointsAreCoded501(t *testing.T) {
	s := newTestServer(t, "", &inmemory.DB{}, fakePipelines{})
	for _, tc := range []struct{ method, path string }{
		{"GET", "/connectors/x/offsets"},
		{"PATCH", "/connectors/x/offsets"},
		{"DELETE", "/connectors/x/offsets"},
		{"PUT", "/connector-plugins/io.x.Y/config/validate"},
		{"GET", "/admin/loggers"},
		{"PUT", "/admin/loggers/root"},
		{"PUT", "/connectors/x/topics/reset"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			is := is.New(t)
			w := do(s.Handler(), tc.method, tc.path, nil)
			is.Equal(w.Code, http.StatusNotImplemented)
			b := decode[errorBody](t, w)
			is.Equal(b.ErrorCode, 501)
			is.Equal(b.ConduitCode, "kc.rest.not_implemented")
			is.True(b.Suggestion != "")
		})
	}
}

func TestPluginsListsOnlyWhatMigrateTranslates(t *testing.T) {
	is := is.New(t)
	s := newTestServer(t, "", &inmemory.DB{}, fakePipelines{})
	got := decode[[]pluginInfo](t, do(s.Handler(), http.MethodGet, "/connector-plugins", nil))
	classes := map[string]string{}
	for _, p := range got {
		classes[p.Class] = p.Type
		is.Equal(p.Version, "v9.9.9")
	}
	is.Equal(classes["io.debezium.connector.mysql.MySqlConnector"], "source")
	is.Equal(classes["io.confluent.connect.s3.S3SinkConnector"], "sink")
	// Heartbeat and checkpoint connectors produce no pipeline: listed would
	// mean accepted.
	_, hb := classes["org.apache.kafka.connect.mirror.MirrorHeartbeatConnector"]
	is.True(!hb)
	_, cp := classes["org.apache.kafka.connect.mirror.MirrorCheckpointConnector"]
	is.True(!cp)
}

func TestReadEndpoints(t *testing.T) {
	is := is.New(t)
	db := &inmemory.DB{}
	seed(t, db, rec("dbz-mysql"))
	s := newTestServer(t, "", db, fakePipelines{"kc-dbz-mysql": instance("kc-dbz-mysql", pipeline.StatusRunning, "")})
	h := s.Handler()

	wantConfig := map[string]string{
		"connector.class": "io.debezium.connector.mysql.MySqlConnector", "tasks.max": "1",
		"database.password": "${file:/secrets/db:password}", "name": "dbz-mysql",
	}

	is.Equal(decode[info](t, do(h, "GET", "/connectors/dbz-mysql", nil)),
		info{Name: "dbz-mysql", Config: wantConfig, Tasks: []taskID{{"dbz-mysql", 0}}, Type: "source"})
	// Invariant: the config comes back as it was sent, a config-provider
	// reference unresolved.
	is.Equal(decode[map[string]string](t, do(h, "GET", "/connectors/dbz-mysql/config", nil)), wantConfig)
	is.Equal(decode[[]string](t, do(h, "GET", "/connectors", nil)), []string{"dbz-mysql"})

	st := decode[status](t, do(h, "GET", "/connectors/dbz-mysql/status", nil))
	is.Equal(st.Connector, connectorStatus{State: "RUNNING", WorkerID: "conduit"})
	is.Equal(st.Tasks, []taskStatus{{ID: 0, State: "RUNNING", WorkerID: "conduit"}})
	is.Equal(st.Type, "source")

	tasks := decode[[]map[string]any](t, do(h, "GET", "/connectors/dbz-mysql/tasks", nil))
	is.Equal(len(tasks), 1)
	is.Equal(tasks[0]["id"], map[string]any{"connector": "dbz-mysql", "task": float64(0)})

	ts := decode[taskStatus](t, do(h, "GET", "/connectors/dbz-mysql/tasks/0/status", nil))
	is.Equal(ts.State, "RUNNING")
	is.Equal(do(h, "GET", "/connectors/dbz-mysql/tasks/1/status", nil).Code, 404)
	is.Equal(do(h, "GET", "/connectors/dbz-mysql/tasks/x/status", nil).Code, 404)

	topics := decode[map[string]map[string][]string](t, do(h, "GET", "/connectors/dbz-mysql/topics", nil))
	is.Equal(topics["dbz-mysql"]["topics"], []string{"dbserver1", "dbserver1.inventory.customers"})

	exp := decode[map[string]map[string]json.RawMessage](t, do(h, "GET", "/connectors?expand=status", nil))
	_, hasStatus := exp["dbz-mysql"]["status"]
	_, hasInfo := exp["dbz-mysql"]["info"]
	is.True(hasStatus && !hasInfo)
	exp = decode[map[string]map[string]json.RawMessage](t, do(h, "GET", "/connectors?expand=info&expand=status", nil))
	_, hasStatus = exp["dbz-mysql"]["status"]
	_, hasInfo = exp["dbz-mysql"]["info"]
	is.True(hasStatus && hasInfo)
}

func TestUnknownConnectorMessages(t *testing.T) {
	s := newTestServer(t, "", &inmemory.DB{}, fakePipelines{})
	for path, msg := range map[string]string{
		"/connectors/nope":        "Connector nope not found",
		"/connectors/nope/config": "Connector nope not found",
		"/connectors/nope/status": "No status found for connector nope", // captured from Kafka Connect 4.0.0
		"/connectors/nope/tasks":  "Connector nope not found",
		"/connectors/nope/topics": "Connector nope not found",
	} {
		t.Run(path, func(t *testing.T) {
			is := is.New(t)
			w := do(s.Handler(), "GET", path, nil)
			is.Equal(w.Code, 404)
			is.Equal(decode[errorBody](t, w), errorBody{ErrorCode: 404, Message: msg})
		})
	}
}

func TestSoftDeletedConnectorIsHidden(t *testing.T) {
	is := is.New(t)
	db := &inmemory.DB{}
	r := rec("gone")
	now := r.CreatedAt
	r.DeletedAt = &now
	seed(t, db, r)
	seed(t, db, rec("kept"))
	s := newTestServer(t, "", db, fakePipelines{})
	is.Equal(decode[[]string](t, do(s.Handler(), "GET", "/connectors", nil)), []string{"kept"})
	is.Equal(do(s.Handler(), "GET", "/connectors/gone", nil).Code, 404)
	is.Equal(do(s.Handler(), "GET", "/connectors/gone/status", nil).Code, 404)
}

func TestStatusMapping(t *testing.T) {
	paused, stopped := rec("p"), rec("p")
	paused.RequestedState, stopped.RequestedState = StatePaused, StateStopped
	running := rec("p")
	for _, tc := range []struct {
		name      string
		r         *Record
		p         *pipeline.Instance
		err       error
		connector string
		tasks     int
		traceHas  string
	}{
		{"running", running, instance("kc-p", pipeline.StatusRunning, ""), nil, "RUNNING", 1, ""},
		{"recovering", running, instance("kc-p", pipeline.StatusRecovering, ""), nil, "RESTARTING", 1, ""},
		{"user stopped after pause", paused, instance("kc-p", pipeline.StatusUserStopped, ""), nil, "PAUSED", 1, ""},
		{"user stopped after stop", stopped, instance("kc-p", pipeline.StatusUserStopped, ""), nil, "STOPPED", 0, ""},
		{"stopped from outside the adapter", running, instance("kc-p", pipeline.StatusUserStopped, ""), nil, "STOPPED", 0, ""},
		{"degraded", running, instance("kc-p", pipeline.StatusDegraded, "boom"), nil, "FAILED", 1, "boom"},
		{"system stopped", running, instance("kc-p", pipeline.StatusSystemStopped, "node lost"), nil, "FAILED", 1, "node lost"},
		{"pipeline missing", running, nil, pipeline.ErrInstanceNotFound, "FAILED", 1, "kc-p"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			s := newTestServer(t, "", &inmemory.DB{}, fakePipelines{})
			st := s.statusOf(tc.r, tc.p, tc.err)
			is.Equal(st.Connector.State, tc.connector)
			is.Equal(len(st.Tasks), tc.tasks)
			is.True(strings.Contains(st.Connector.Trace, tc.traceHas))
			// A pipeline stopped from the web UI is reported from the pipeline,
			// not from what the adapter last asked for.
			b, _ := json.Marshal(st)
			is.True(strings.Contains(string(b), `"tasks":[`)) // never null: clients iterate it
		})
	}
}

// brokenDB fails every call.
type brokenDB struct{ database.DB }

func (brokenDB) Get(context.Context, string) ([]byte, error) { return nil, cerrors.New("disk gone") }

func (brokenDB) GetKeys(context.Context, string) ([]string, error) {
	return nil, cerrors.New("disk gone")
}
func (brokenDB) Set(context.Context, string, []byte) error { return cerrors.New("disk gone") }

// The client message of a store failure is fixed. The cause (a driver or file
// system error) can name hosts, paths or SQL, and goes to the log only.
func TestStoreErrorDoesNotLeakTheCause(t *testing.T) {
	is := is.New(t)
	var logs bytes.Buffer
	engine, _ := rules.Builtin()
	s := New(Config{}, Deps{Store: NewStore(brokenDB{}), Pipelines: fakePipelines{}, Engine: engine, Logger: log.New(zerolog.New(&logs))})

	for _, path := range []string{"/connectors", "/connectors/a", "/connectors?expand=status"} {
		w := do(s.Handler(), "GET", path, nil)
		is.Equal(w.Code, http.StatusServiceUnavailable)
		is.True(!strings.Contains(w.Body.String(), "disk gone")) // the cause stays out of the response
		is.Equal(decode[errorBody](t, w).Message, "the Conduit database is unavailable")
	}
	is.True(strings.Contains(logs.String(), "disk gone")) // and in the log
}

func TestSecretsAreHiddenInResponses(t *testing.T) {
	is := is.New(t)
	db := &inmemory.DB{}
	r := rec("c")
	r.Config = map[string]string{
		"connector.class":                         "io.debezium.connector.mysql.MySqlConnector",
		"database.password":                       "hunter2",                      // a plain secret that reached the record
		"database.history.kafka.sasl.jaas.config": "plain pw",                     // secret by key name
		"connection.url":                          "jdbc:mysql://u:pw@db/x",       // secret inside a value
		"snapshot.password":                       "${file:/secrets/db:password}", // a reference stays
		"database.hostname":                       "db.internal",
		"tasks.max":                               "1",
		"database.ssl.keystore.password":          "",
	}
	seed(t, db, r)
	s := newTestServer(t, "", db, fakePipelines{"kc-c": instance("kc-c", pipeline.StatusRunning, "")})

	for _, path := range []string{"/connectors/c", "/connectors/c/config", "/connectors/c/tasks", "/connectors?expand=info"} {
		w := do(s.Handler(), "GET", path, nil)
		is.Equal(w.Code, http.StatusOK)
		body := w.Body.String()
		for _, secret := range []string{"hunter2", "plain pw", "u:pw@"} {
			is.True(!strings.Contains(body, secret)) // the value never leaves
		}
		is.True(strings.Contains(body, "[hidden]"))
		is.True(strings.Contains(body, "${file:/secrets/db:password}")) // a pointer is not a secret
		is.True(strings.Contains(body, "db.internal"))
	}
	cfg := decode[map[string]string](t, do(s.Handler(), "GET", "/connectors/c/config", nil))
	is.Equal(cfg["database.password"], "[hidden]")
	is.Equal(cfg["database.ssl.keystore.password"], "") // nothing to hide
	// The stored record is untouched: hiding is a property of the response.
	got, err := NewStore(db).Get(context.Background(), "c")
	is.NoErr(err)
	is.Equal(got.Config["database.password"], "hunter2")
}

func TestGuardRefusesWithTheConnectEnvelope(t *testing.T) {
	is := is.New(t)
	s := newTestServer(t, "", &inmemory.DB{}, fakePipelines{})
	h := Guard(func(r *http.Request) error {
		if r.Host == "evil.example" {
			return codedError(apisec.CodeHostForbidden, "host not allowed", "", "use a loopback name")
		}
		return nil
	}, s.Handler())

	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(context.Background(), "GET", "/connectors", nil)
	req.Host = "evil.example"
	h.ServeHTTP(w, req)
	is.Equal(w.Code, http.StatusForbidden)
	b := decode[errorBody](t, w)
	is.Equal(b.ErrorCode, 403)
	is.Equal(b.ConduitCode, "api.host_forbidden")

	w = httptest.NewRecorder()
	req = httptest.NewRequestWithContext(context.Background(), "GET", "/connectors", nil)
	req.Host = "localhost:8083"
	h.ServeHTTP(w, req)
	is.Equal(w.Code, http.StatusOK)
}

func TestStoreUnavailableIs503(t *testing.T) {
	s := newTestServer(t, "", brokenDB{}, fakePipelines{})
	for _, path := range []string{"/connectors", "/connectors/a", "/connectors/a/status", "/connectors?expand=status"} {
		is := is.New(t)
		w := do(s.Handler(), "GET", path, nil)
		is.Equal(w.Code, http.StatusServiceUnavailable)
		is.Equal(decode[errorBody](t, w).ConduitCode, "kc.rest.store_unavailable")
	}
}

func TestNewerRecordVersionIsRefused(t *testing.T) {
	is := is.New(t)
	db := &inmemory.DB{}
	b, _ := json.Marshal(map[string]any{"version": storeVersion + 1, "name": "future", "config": map[string]string{}})
	is.NoErr(db.Set(context.Background(), recordKey("future"), b))
	seed(t, db, rec("ok"))
	s := newTestServer(t, "", db, fakePipelines{})

	w := do(s.Handler(), "GET", "/connectors/future", nil)
	is.Equal(w.Code, http.StatusConflict)
	is.Equal(decode[errorBody](t, w).ConduitCode, "kc.rest.store_version_unsupported")
	// The list serves what it understands and skips the rest.
	is.Equal(decode[[]string](t, do(s.Handler(), "GET", "/connectors", nil)), []string{"ok"})
}

func TestValidateBind(t *testing.T) {
	for _, tc := range []struct {
		addr, token string
		refuse      bool
	}{
		{"", "", false},
		{"127.0.0.1:8083", "", false},
		{"localhost:8083", "", false},
		{"[::1]:8083", "", false},
		{":8083", "", true},
		{"0.0.0.0:8083", "", true},
		{"10.1.2.3:8083", "", true},
		{":8083", "tok", false},
		{"10.1.2.3:8083", "tok", false},
	} {
		t.Run(tc.addr+"/"+tc.token, func(t *testing.T) {
			is := is.New(t)
			err := ValidateBind(tc.addr, tc.token)
			if !tc.refuse {
				is.NoErr(err)
				return
			}
			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.Code, CodeInsecureBind)
			is.Equal(ce.ConfigPath, "api.kafka-connect.address")
			is.True(ce.Suggestion != "")
		})
	}
}

func TestMetricLabelsAreBounded(t *testing.T) {
	is := is.New(t)
	reg := promclient.NewRegistry()
	engine, _ := rules.Builtin()
	s := New(Config{}, Deps{Store: NewStore(&inmemory.DB{}), Pipelines: fakePipelines{}, Engine: engine, Logger: log.Nop(), Registry: reg})
	for _, name := range []string{"a", "b", "c"} {
		do(s.Handler(), "GET", "/connectors/"+name+"/status", nil)
	}
	do(s.Handler(), "BREW", "/connectors", nil)
	mfs, err := reg.Gather()
	is.NoErr(err)
	routes := map[string]bool{}
	for _, mf := range mfs {
		if mf.GetName() != "conduit_kcrest_requests_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "route" {
					routes[l.GetValue()] = true
				}
				if l.GetName() == "method" {
					is.True(l.GetValue() != "BREW")
				}
			}
		}
	}
	// Three connector names, one route.
	is.Equal(routes, map[string]bool{"/connectors/{name}/status": true, "/connectors": true})
}

// TestConfigRoundTripProperty: whatever config a record holds, GET config
// returns exactly that config plus the name, and the stored map is not
// altered by serving it (invariant: a config is returned as sent).
func TestConfigRoundTripProperty(t *testing.T) {
	s := newTestServer(t, "", &inmemory.DB{}, fakePipelines{})
	rapid.Check(t, func(rt *rapid.T) {
		// GET config hides a plain value under a secret-named key (and a value
		// that carries a credential) as [hidden], whatever wrote it, so "returned
		// as sent" only holds for non-secret keys and non-credential values; the
		// hiding itself is pinned by TestConfigRoundTripSecrets and the hiding
		// test. Secret keys are still drawn below with the values that must
		// round-trip: a ${...} reference or a blank. Seed 9853631388841108715
		// drew {"akey":"A"}.
		cfg := rapid.MapOf(
			rapid.StringMatching(`[a-z][a-z.]{0,12}`).Filter(func(k string) bool { return !lint.IsSecret(rules.KeyInfo{}, k) }),
			rapid.String().Filter(func(v string) bool { return !lint.LooksSecret(v) }),
		).Draw(rt, "config")
		secretCfg := rapid.MapOf(
			rapid.StringMatching(`[a-z]{1,6}\.(password|secret|key)`),
			rapid.OneOf(rapid.Just(""), rapid.Just("   "), rapid.StringMatching(`\$\{(file|env):[a-z/]{1,8}(:[a-z]{1,6})?\}`)),
		).Draw(rt, "secretConfig")
		for k, v := range secretCfg {
			cfg[k] = v
		}
		delete(cfg, "name")
		// Names made only of dots or slashes cannot be addressed over HTTP (the
		// mux cleans them out of the path); kc.rest.name_invalid refuses them
		// when a connector is created. Everything else, a space and a slash
		// included (Connect accepts "in valid/name"), round-trips.
		name := rapid.StringMatching(`[A-Za-z0-9 _./-]{1,20}`).Filter(func(n string) bool { return strings.Trim(n, "./") != "" }).Draw(rt, "name")
		r := &Record{Name: name, Type: TypeSink, PipelineID: "kc-x", Config: cfg}
		if err := s.store.Put(context.Background(), r); err != nil {
			rt.Fatal(err)
		}
		req := httptest.NewRequestWithContext(context.Background(), "GET", "/connectors/"+url.PathEscape(name)+"/config", nil)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code != 200 {
			rt.Fatalf("status %d for name %q: %s", w.Code, name, w.Body.String())
		}
		var got map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			rt.Fatal(err)
		}
		want := map[string]string{"name": name}
		for k, v := range cfg {
			want[k] = v
		}
		if len(got) != len(want) {
			rt.Fatalf("got %v want %v", got, want)
		}
		for k, v := range want {
			if got[k] != v {
				rt.Fatalf("key %q: got %q want %q", k, got[k], v)
			}
		}
	})
}

// TestConfigRoundTripSecrets pins the contract the round-trip property leaves
// out: under a secret-named key a plain value is shown as [hidden] (Connect
// does the same for password-typed keys), a config-provider reference is
// returned as sent, and a non-secret key is returned as sent. The first case
// is the counterexample rapid found (#3612): "akey" is secret by name.
func TestConfigRoundTripSecrets(t *testing.T) {
	for _, tc := range []struct{ key, val, want string }{
		{"akey", "A", hiddenValue},
		{"database.password", "hunter2", hiddenValue},
		{"database.password", "${file:/secrets/db:password}", "${file:/secrets/db:password}"},
		{"akey", "", ""},
		{"a.b", "A", "A"},
	} {
		t.Run(tc.key+"="+tc.val, func(t *testing.T) {
			is := is.New(t)
			s := newTestServer(t, "", &inmemory.DB{}, fakePipelines{})
			r := &Record{Name: " ", Type: TypeSink, PipelineID: "kc-x", Config: map[string]string{tc.key: tc.val}}
			is.NoErr(s.store.Put(context.Background(), r))
			w := do(s.Handler(), "GET", "/connectors/"+url.PathEscape(" ")+"/config", nil)
			is.Equal(w.Code, http.StatusOK)
			is.Equal(decode[map[string]string](t, w)[tc.key], tc.want)
		})
	}
}
