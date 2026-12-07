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
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/conduitio/conduit-commons/database"
	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	"github.com/goccy/go-json"
	"github.com/matryer/is"
	promclient "github.com/prometheus/client_golang/prometheus"
)

// testClass is a connector class with a pipeline that translates with no
// blocking finding, which no real class does today (every real one carries a
// converter or output-shape finding that migrate blocks). It is the rule data
// of migrate's own tests: a Kafka source and a Kafka destination.
const testClass = `rulesVersion: 1
scope: source
class: com.example.Mirror
upstream: {name: example, version: "1.0"}
emits:
  - {plugin: builtin:kafka, role: source}
  - {plugin: builtin:kafka, role: destination}
keys:
  - key: source.cluster.bootstrap.servers
    status: translated
    emit: {kind: setting, side: source, name: servers}
    diff: identity
  - key: topics
    status: translated
    emit: {kind: list-setting, side: source, name: topics}
    diff: identity
  - key: target.cluster.bootstrap.servers
    status: translated
    emit: {kind: setting, side: destination, name: servers, layer: fallback}
    diff: identity
  - key: target.cluster.password
    status: translated
    emit: {kind: none}
    secret: true
    diff: secret
`

const testClassName = "com.example.Mirror"

// testEngine is the built-in shared rules plus testClass.
func testEngine(t testing.TB) *rules.Engine {
	t.Helper()
	fs := fstest.MapFS{"mirror.yaml": {Data: []byte(testClass)}}
	for name, path := range map[string]string{"shared.yaml": "../kcmigrate/rules/data/shared.yaml", "worker.yaml": "../kcmigrate/rules/data/worker.yaml"} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		fs[name] = &fstest.MapFile{Data: b}
	}
	e, err := rules.Load(fs)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func okConfig() map[string]string {
	return map[string]string{
		"connector.class":                  testClassName,
		"tasks.max":                        "1",
		"source.cluster.bootstrap.servers": "src:9092",
		"target.cluster.bootstrap.servers": "dst:9092",
		"topics":                           "orders,payments",
		"key.converter":                    "org.apache.kafka.connect.converters.ByteArrayConverter",
		"value.converter":                  "org.apache.kafka.connect.converters.ByteArrayConverter",
	}
}

// fakeEngine stands in for the orchestrator and the provisioning service.
type fakeEngine struct {
	mu        sync.Mutex
	pipes     map[string]*pipeline.Instance
	calls     []string
	importErr error
	startErr  error
	// positions says which pipelines hold a position; posErr makes the
	// question fail.
	positions map[string]bool
	posErr    error
	discarded []string
	// posFlip makes the first HasPosition answer "none" and then give the
	// pipeline a position, as a first ack landing right after the check.
	posFlip bool
	// gate, when set, blocks Import until it is closed; entered is signalled
	// once Import is waiting.
	gate    chan struct{}
	entered chan struct{}
}

func newFakeEngine() *fakeEngine {
	return &fakeEngine{pipes: map[string]*pipeline.Instance{}, positions: map[string]bool{}}
}

func (f *fakeEngine) HasPosition(_ context.Context, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	has := f.positions[id]
	if f.posFlip {
		f.posFlip = false
		f.positions[id] = true
	}
	return has, f.posErr
}

// Discard behaves like the real one: unless the loss is allowed it looks for a
// position once more and deletes nothing if there is one.
func (f *fakeEngine) Discard(_ context.Context, id string, allowPositionLoss bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !allowPositionLoss && f.positions[id] {
		return ErrPositionHeld
	}
	f.discarded = append(f.discarded, id)
	delete(f.pipes, id)
	delete(f.positions, id)
	return nil
}

func (f *fakeEngine) record(c string) { f.calls = append(f.calls, c) }

func (f *fakeEngine) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeEngine) Get(_ context.Context, id string) (*pipeline.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p, ok := f.pipes[id]; ok {
		return p, nil
	}
	return nil, pipeline.ErrInstanceNotFound
}

func (f *fakeEngine) List(context.Context) map[string]*pipeline.Instance {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]*pipeline.Instance{}
	for k, v := range f.pipes {
		out[k] = v
	}
	return out
}

func (f *fakeEngine) Start(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("start " + id)
	if f.startErr != nil {
		return f.startErr
	}
	f.pipes[id].SetStatus(pipeline.StatusRunning)
	return nil
}

func (f *fakeEngine) StopAndWait(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stopLocked(id)
}

func (f *fakeEngine) stopLocked(id string) error {
	f.record("stop " + id)
	f.pipes[id].SetStatus(pipeline.StatusUserStopped)
	return nil
}

// ImportAPI behaves like provisioning.Service.ImportAPI: a running pipeline is
// stopped and waited for first, the import is all or nothing, and the pipeline
// is started afterwards only if startAfter says so. It never refuses a
// running pipeline, because the real one stops it.
func (f *fakeEngine) ImportAPI(_ context.Context, cfg config.Pipeline, startAfter func(bool) bool) error {
	if f.gate != nil {
		f.entered <- struct{}{}
		<-f.gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	wasRunning := false
	if p, ok := f.pipes[cfg.ID]; ok && p.GetStatus() == pipeline.StatusRunning {
		wasRunning = true
		if err := f.stopLocked(cfg.ID); err != nil {
			return err
		}
	}
	f.record("import " + cfg.ID)
	if f.importErr != nil {
		return f.importErr
	}
	p, ok := f.pipes[cfg.ID]
	if !ok {
		p = &pipeline.Instance{ID: cfg.ID}
		f.pipes[cfg.ID] = p
	}
	p.Config = pipeline.Config{Name: cfg.Name, Description: cfg.Description}
	p.SetStatus(pipeline.StatusUserStopped)
	if startAfter != nil && startAfter(wasRunning) {
		f.record("start " + cfg.ID)
		if f.startErr != nil {
			return f.startErr
		}
		p.SetStatus(pipeline.StatusRunning)
	}
	return nil
}

type harness struct {
	*Server
	eng *fakeEngine
	db  database.DB
	// real is the engine of a harness built by newRealHarness, nil otherwise.
	real *realEngine
}

func newHarness(t testing.TB, engine *rules.Engine, db database.DB) *harness {
	t.Helper()
	if engine == nil {
		engine = testEngine(t)
	}
	if db == nil {
		db = &inmemory.DB{}
	}
	eng := newFakeEngine()
	s := New(Config{Version: "v9.9.9"}, Deps{Store: NewStore(db), Pipelines: eng, Importer: eng, Positions: eng, Discarder: eng, Engine: engine, Logger: log.Nop(), Registry: promclient.NewRegistry()})
	return &harness{Server: s, eng: eng, db: db}
}

func (h *harness) send(method, path string, body any) *httptest.ResponseRecorder {
	var rd *bytes.Reader
	switch b := body.(type) {
	case string:
		rd = bytes.NewReader([]byte(b))
	case []byte:
		rd = bytes.NewReader(b)
	default:
		raw, _ := json.Marshal(b)
		rd = bytes.NewReader(raw)
	}
	req := httptest.NewRequestWithContext(context.Background(), method, path, rd)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.Handler().ServeHTTP(w, req)
	return w
}

func (h *harness) post(name string, cfg map[string]string, extra ...string) *httptest.ResponseRecorder {
	body := map[string]any{"name": name, "config": cfg}
	if len(extra) > 0 {
		body["initial_state"] = extra[0]
	}
	return h.send("POST", "/connectors", body)
}

func TestTestClassTranslates(t *testing.T) {
	h := newHarness(t, nil, nil)
	w := h.post("probe", okConfig())
	if w.Code != http.StatusCreated {
		t.Fatalf("the test class must translate cleanly: %d %s", w.Code, w.Body)
	}
}

func TestCreate(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, nil, nil)
	w := h.post("Orders Mirror", okConfig())

	is.Equal(w.Code, http.StatusCreated)
	is.Equal(w.Header().Get("Location"), "http://example.com/connectors/Orders%20Mirror")
	body := decode[info](t, w)
	is.Equal(body.Name, "Orders Mirror")
	is.Equal(body.Tasks, []taskID{}) // captured: a create answers with no tasks yet
	is.Equal(body.Type, "source")
	is.Equal(body.Config["name"], "Orders Mirror")
	is.Equal(body.Config["topics"], "orders,payments")

	// The pipeline ID is deterministic, the pipeline starts, the record is last.
	is.Equal(h.eng.Calls(), []string{"import kc-orders-mirror", "start kc-orders-mirror"})
	p, err := h.eng.Get(context.Background(), "kc-orders-mirror")
	is.NoErr(err)
	name, gen, ok := parseMarker(p.Config.Description)
	is.True(ok)
	is.Equal(name, "Orders Mirror")
	is.Equal(gen, int64(1))

	rec, err := NewStore(h.db).Get(context.Background(), "Orders Mirror")
	is.NoErr(err)
	is.Equal(rec.PipelineID, "kc-orders-mirror")
	is.Equal(rec.Config["topics"], "orders,payments")
	_, hasName := rec.Config["name"]
	is.True(!hasName) // stored as sent
	is.True(len(rec.Report) > 0)

	// And it is readable through the read endpoints.
	is.Equal(h.send("GET", "/connectors/Orders%20Mirror/status", "").Code, http.StatusOK)
	is.Equal(decode[map[string]string](t, h.send("GET", "/connectors/Orders%20Mirror/config", ""))["name"], "Orders Mirror")
	rep := h.send("GET", "/conduit/connectors/Orders%20Mirror/report", "")
	is.Equal(rep.Code, http.StatusOK)
	is.True(strings.Contains(rep.Body.String(), "com.example.Mirror"))
}

func TestCreateInitialState(t *testing.T) {
	for _, tc := range []struct {
		state     string
		wantStart bool
		wantState string
	}{{"RUNNING", true, "RUNNING"}, {"", true, "RUNNING"}, {"PAUSED", false, "PAUSED"}, {"STOPPED", false, "STOPPED"}} {
		t.Run(tc.state, func(t *testing.T) {
			is := is.New(t)
			h := newHarness(t, nil, nil)
			var w *httptest.ResponseRecorder
			if tc.state == "" {
				w = h.post("c", okConfig())
			} else {
				w = h.post("c", okConfig(), tc.state)
			}
			is.Equal(w.Code, http.StatusCreated)
			started := false
			for _, c := range h.eng.Calls() {
				started = started || strings.HasPrefix(c, "start")
			}
			is.Equal(started, tc.wantStart)
			st := decode[status](t, h.send("GET", "/connectors/c/status", ""))
			is.Equal(st.Connector.State, tc.wantState)
		})
	}
	is := is.New(t)
	h := newHarness(t, nil, nil)
	w := h.post("c", okConfig(), "BOGUS")
	is.Equal(w.Code, http.StatusBadRequest)
	is.Equal(len(h.eng.Calls()), 0)
}

func TestDuplicateCreateIs409(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, nil, nil)
	is.Equal(h.post("dup", okConfig()).Code, http.StatusCreated)
	w := h.post("dup", okConfig())
	is.Equal(w.Code, http.StatusConflict)
	is.Equal(decode[errorBody](t, w), errorBody{ErrorCode: 409, Message: "Connector dup already exists"}) // captured
	is.Equal(len(h.eng.Calls()), 2)                                                                       // nothing more was touched
}

// Captured on the real worker: the class check runs before the duplicate
// check, so an existing name with a bad class is an error about the class.
func TestClassIsCheckedBeforeDuplicate(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, nil, nil)
	is.Equal(h.post("dup", okConfig()).Code, http.StatusCreated)

	w := h.post("dup", map[string]string{"connector.class": "x"})
	is.Equal(w.Code, http.StatusBadRequest) // Connect answers 500; 400 is a deliberate divergence
	b := decode[errorBody](t, w)
	is.Equal(b.ConduitCode, "kc.connector_class_unsupported")
	is.Equal(b.ConfigPath, "connector.class")
	is.True(strings.HasPrefix(b.Message, "Failed to find any class that implements Connector and which name matches x, available connectors are: "))
	is.True(strings.Contains(b.Message, testClassName))
	is.True(b.Suggestion != "")
}

func TestMissingClass(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, nil, nil)
	w := h.post("bad", map[string]string{})
	is.Equal(w.Code, http.StatusBadRequest)
	b := decode[errorBody](t, w)
	is.Equal(b.ErrorCode, 400)
	is.Equal(b.ConduitCode, "kc.rest.connector_class_missing")
	is.Equal(b.ConfigPath, "connector.class")
	is.Equal(b.Message, "Connector config {name=bad} contains no connector type") // captured wording
	is.True(strings.Contains(b.Suggestion, testClassName))
}

func TestNoPipelineClassIsUnsupported(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, rulesBuiltin(t), nil)
	w := h.post("hb", map[string]string{"connector.class": "org.apache.kafka.connect.mirror.MirrorHeartbeatConnector"})
	is.Equal(w.Code, http.StatusBadRequest)
	is.Equal(decode[errorBody](t, w).ConduitCode, "kc.connector_class_unsupported")
}

func rulesBuiltin(t testing.TB) *rules.Engine {
	t.Helper()
	e, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// A real class is supported but its translation has blocking findings today;
// the request is refused with each finding and nothing is created.
func TestBlockedTranslationCreatesNothing(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, rulesBuiltin(t), nil)
	cfg := map[string]string{
		"connector.class": "io.debezium.connector.mysql.MySqlConnector", "tasks.max": "1",
		"database.hostname": "mysql.internal", "database.port": "3306", "database.user": "${file:/s:u}", "database.password": "${file:/s:p}",
		"database.server.id": "184054", "topic.prefix": "dbserver1",
	}
	w := h.post("dbz", cfg)
	is.Equal(w.Code, http.StatusBadRequest)
	b := decode[struct {
		errorBody
		Report []blockingFinding `json:"report"`
	}](t, w)
	is.Equal(b.ConduitCode, "kc.rest.translation_blocked")
	is.True(len(b.Report) > 0)
	for _, f := range b.Report {
		is.True(f.Code != "" && f.Reason != "" && f.Fix != "") // code, reason and a suggested fix, each
	}
	is.Equal(len(h.eng.Calls()), 0)
	recs, err := NewStore(h.db).List(context.Background())
	is.NoErr(err)
	is.Equal(len(recs), 0)
}

func TestLiteralSecretIsRefused(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, nil, nil)
	cfg := okConfig()
	cfg["target.cluster.password"] = "hunter2"
	w := h.post("sec", cfg)
	is.Equal(w.Code, http.StatusBadRequest)
	b := decode[errorBody](t, w)
	is.Equal(b.ConduitCode, "kc.rest.literal_secret")
	is.Equal(b.ConfigPath, "config.target.cluster.password")
	is.True(strings.Contains(b.Suggestion, "${file:"))
	is.True(!strings.Contains(w.Body.String(), "hunter2")) // the key is named, never the value
	is.Equal(len(h.eng.Calls()), 0)

	// A reference is not a literal.
	cfg["target.cluster.password"] = "${file:/secrets/kafka.properties:password}"
	w = h.post("sec", cfg)
	if w.Code != http.StatusCreated {
		t.Fatalf("a reference is not a literal: %d %s", w.Code, w.Body)
	}
}

func TestNameInvalid(t *testing.T) {
	h := newHarness(t, nil, nil)
	for _, name := range []string{"", "   ", "...", "///", "-", strings.Repeat("a", 101)} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			w := h.post(name, okConfig())
			is.Equal(w.Code, http.StatusBadRequest)
			b := decode[errorBody](t, w)
			is.Equal(b.ConduitCode, "kc.rest.name_invalid")
			is.Equal(b.ConfigPath, "name")
			is.True(b.Suggestion != "")
		})
	}
	is.New(t).Equal(len(h.eng.Calls()), 0)
	// Captured: a name with a space and a slash is accepted.
	is.New(t).Equal(h.post("in valid/name", okConfig()).Code, http.StatusCreated)
}

// "A_b" and "a-b" map to one pipeline ID. The second is refused, never
// merged into the first.
func TestNamesThatShareAPipelineIDAreRefused(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, nil, nil)
	is.Equal(h.post("A_b", okConfig()).Code, http.StatusCreated)
	w := h.post("a-b", okConfig())
	is.Equal(w.Code, http.StatusConflict)
	is.Equal(decode[errorBody](t, w).ConduitCode, "kc.rest.name_invalid")
	is.Equal(h.eng.Calls(), []string{"import kc-a-b", "start kc-a-b"}) // the first connector's only
	_, err := NewStore(h.db).Get(context.Background(), "a-b")
	is.True(cerrors.Is(err, ErrNotFound))
}

func TestPipelineOfAnotherOriginIsNotAdopted(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, nil, nil)
	p := &pipeline.Instance{ID: "kc-mine", Config: pipeline.Config{Description: "somebody else's pipeline"}}
	p.SetStatus(pipeline.StatusRunning)
	h.eng.pipes["kc-mine"] = p
	w := h.post("mine", okConfig())
	is.Equal(w.Code, http.StatusConflict)
	is.Equal(decode[errorBody](t, w).ConduitCode, "kc.rest.name_invalid")
	is.Equal(len(h.eng.Calls()), 0)
}

// failingSet fails Set while armed, as a database that goes away between the
// pipeline create and the record write would.
type failingSet struct {
	database.DB
	mu   sync.Mutex
	fail bool
}

func (f *failingSet) Set(ctx context.Context, k string, v []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return cerrors.New("disk gone")
	}
	return f.DB.Set(ctx, k, v)
}

// Crash between the pipeline and the record: the next create for the name
// finishes the work, and there is one pipeline, one record.
func TestCreateIsRepeatableAfterTheRecordWriteFails(t *testing.T) {
	is := is.New(t)
	db := &failingSet{DB: &inmemory.DB{}, fail: true}
	h := newHarness(t, nil, db)

	w := h.post("c", okConfig())
	is.Equal(w.Code, http.StatusServiceUnavailable)
	is.Equal(decode[errorBody](t, w).ConduitCode, "kc.rest.store_unavailable")
	is.Equal(len(h.eng.pipes), 1) // the pipeline exists; to a client the connector does not
	is.Equal(h.send("GET", "/connectors/c", "").Code, http.StatusNotFound)

	db.mu.Lock()
	db.fail = false
	db.mu.Unlock()
	w = h.post("c", okConfig())
	if w.Code != http.StatusCreated {
		t.Fatalf("retry: %d %s", w.Code, w.Body)
	}
	is.Equal(len(h.eng.pipes), 1)
	recs, _ := NewStore(db).List(context.Background())
	is.Equal(len(recs), 1)
	// The first attempt had started the pipeline: the retry stops it
	// gracefully, imports, and starts it again, so it runs once at the end.
	is.Equal(h.eng.Calls(), []string{"import kc-c", "start kc-c", "stop kc-c", "import kc-c", "start kc-c"})
	p, _ := h.eng.Get(context.Background(), "kc-c")
	is.Equal(p.GetStatus(), pipeline.StatusRunning)
}

func TestPutCreatesAndUpdates(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, nil, nil)

	w := h.send("PUT", "/connectors/mirror/config", okConfig())
	is.Equal(w.Code, http.StatusCreated) // captured: PUT of an unknown name creates
	is.Equal(w.Header().Get("Location"), "http://example.com/connectors/mirror")
	is.Equal(decode[info](t, w).Tasks, []taskID{})
	is.Equal(h.eng.Calls(), []string{"import kc-mirror", "start kc-mirror"})

	// Same config: 200 and nothing touched (Strimzi PUTs on every reconcile
	// that it believes differs).
	w = h.send("PUT", "/connectors/mirror/config", okConfig())
	is.Equal(w.Code, http.StatusOK)
	is.Equal(len(h.eng.Calls()), 2)

	// A change on a running connector: stop (graceful), import, start.
	cfg := okConfig()
	cfg["topics"] = "orders"
	w = h.send("PUT", "/connectors/mirror/config", cfg)
	is.Equal(w.Code, http.StatusOK)
	is.Equal(h.eng.Calls()[2:], []string{"stop kc-mirror", "import kc-mirror", "start kc-mirror"})
	rec, _ := NewStore(h.db).Get(context.Background(), "mirror")
	is.Equal(rec.Generation, int64(2))
	is.Equal(rec.Config["topics"], "orders")
	p, _ := h.eng.Get(context.Background(), "kc-mirror")
	_, gen, _ := parseMarker(p.Config.Description)
	is.Equal(gen, int64(2))

	// tasks.max changes are a config change too.
	cfg["tasks.max"] = "3"
	w = h.send("PUT", "/connectors/mirror/config", cfg)
	is.Equal(w.Code, http.StatusOK)
	is.True(strings.Contains(strings.Join(w.Header().Values("Warning"), ";"), "kc.tasks_max_reduced"))
}

func TestUpdateOfAStoppedConnectorLeavesItStopped(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, nil, nil)
	is.Equal(h.post("c", okConfig(), "STOPPED").Code, http.StatusCreated)
	cfg := okConfig()
	cfg["topics"] = "x"
	is.Equal(h.send("PUT", "/connectors/c/config", cfg).Code, http.StatusOK)
	is.Equal(h.eng.Calls(), []string{"import kc-c", "import kc-c"}) // never started
}

func TestPutNameMustMatchTheURL(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, nil, nil)
	cfg := okConfig()
	cfg["name"] = "other"
	w := h.send("PUT", "/connectors/mirror/config", cfg)
	is.Equal(w.Code, http.StatusBadRequest)
	is.Equal(len(h.eng.Calls()), 0)
	cfg["name"] = "mirror"
	is.Equal(h.send("PUT", "/connectors/mirror/config", cfg).Code, http.StatusCreated)
}

// Failure mode: translation blocked mid-update. The running pipeline keeps
// running and the record is untouched.
func TestBlockedUpdateLeavesTheRunningPipelineRunning(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, nil, nil)
	is.Equal(h.post("c", okConfig()).Code, http.StatusCreated)
	before := h.eng.Calls()

	cfg := okConfig()
	cfg["no.such.setting"] = "1" // kc.key_unknown, blocking
	w := h.send("PUT", "/connectors/c/config", cfg)
	is.Equal(w.Code, http.StatusBadRequest)
	is.Equal(decode[errorBody](t, w).ConduitCode, "kc.rest.translation_blocked")
	is.Equal(h.eng.Calls(), before) // no stop, no import
	p, _ := h.eng.Get(context.Background(), "kc-c")
	is.Equal(p.GetStatus(), pipeline.StatusRunning)
	rec, _ := NewStore(h.db).Get(context.Background(), "c")
	is.Equal(rec.Generation, int64(1))
	_, has := rec.Config["no.such.setting"]
	is.True(!has)
}

// While a run is starting or recovering the engine refuses the change; that is
// a retryable 409. The retry then converges, because the record is ahead of
// the pipeline and a repeat of the request re-applies it.
func TestUpdateWhileTheEngineRefusesIsRetryable(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, nil, nil)
	is.Equal(h.post("c", okConfig(), "STOPPED").Code, http.StatusCreated)
	cfg := okConfig()
	cfg["topics"] = "x"

	h.eng.importErr = pipeline.ErrPipelineRunning
	w := h.send("PUT", "/connectors/c/config", cfg)
	is.Equal(w.Code, http.StatusConflict)
	is.Equal(decode[errorBody](t, w).ConduitCode, "kc.rest.conflict_retry")

	h.eng.importErr = nil
	w = h.send("PUT", "/connectors/c/config", cfg)
	is.Equal(w.Code, http.StatusOK)
	p, _ := h.eng.Get(context.Background(), "kc-c")
	is.True(strings.HasPrefix(p.Config.Description, "[kcrest/v1 name=c gen=2] "))
	// And now it is a no-op.
	n := len(h.eng.Calls())
	is.Equal(h.send("PUT", "/connectors/c/config", cfg).Code, http.StatusOK)
	is.Equal(len(h.eng.Calls()), n)
}

func TestEngineFailureIsGenericAndNotLeaked(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, nil, nil)
	h.eng.importErr = cerrors.New("dial tcp 10.1.2.3:5432: secret-host refused")
	w := h.post("c", okConfig())
	is.Equal(w.Code, http.StatusInternalServerError)
	is.True(!strings.Contains(w.Body.String(), "secret-host"))
	is.Equal(decode[errorBody](t, w).Message, "internal error")
	recs, _ := NewStore(h.db).List(context.Background())
	is.Equal(len(recs), 0)
}

// Two writers for one name: the loser is told to retry; there is one pipeline.
func TestConcurrentWritesForOneNameAreSerialized(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, nil, nil)
	h.eng.gate = make(chan struct{})
	h.eng.entered = make(chan struct{}, 1)

	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- h.post("c", okConfig()) }()
	<-h.eng.entered // the first request is inside Import, holding the name

	w := h.send("PUT", "/connectors/c/config", okConfig())
	is.Equal(w.Code, http.StatusConflict)
	is.Equal(decode[errorBody](t, w).ConduitCode, "kc.rest.conflict_retry")
	// A different name is not blocked by it.
	h2 := h.send("GET", "/connectors", "")
	is.Equal(h2.Code, http.StatusOK)

	close(h.eng.gate)
	is.Equal((<-first).Code, http.StatusCreated)
	is.Equal(len(h.eng.pipes), 1)
}

func TestRequestBodies(t *testing.T) {
	h := newHarness(t, nil, nil)
	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{"malformed JSON", `{"name":`, 400},
		{"not an object", `[]`, 400},
		{"null config value", `{"name":"c","config":{"connector.class":null}}`, 400},
		{"object config value", `{"name":"c","config":{"connector.class":{}}}`, 400},
		{"bad initial state", `{"name":"c","config":{},"initial_state":"x"}`, 400},
		{"too large", `{"name":"c","config":{"a":"` + strings.Repeat("x", maxBodyBytes) + `"}}`, 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			w := h.send("POST", "/connectors", tc.body)
			is.Equal(w.Code, tc.want)
			is.Equal(decode[errorBody](t, w).ErrorCode, tc.want)
		})
	}
	is.New(t).Equal(len(h.eng.Calls()), 0)

	// Numbers and booleans are stored as their text, as Connect does.
	is := is.New(t)
	cfg := okConfig()
	body := map[string]any{"name": "n", "config": map[string]any{}}
	for k, v := range cfg {
		body["config"].(map[string]any)[k] = v
	}
	body["config"].(map[string]any)["tasks.max"] = 1
	w := h.send("POST", "/connectors", body)
	is.Equal(w.Code, http.StatusCreated)
	is.Equal(decode[info](t, w).Config["tasks.max"], "1")
}

func TestReportNotFound(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, nil, nil)
	is.Equal(h.send("GET", "/conduit/connectors/nope/report", "").Code, http.StatusNotFound)
}

func TestReconcile(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, nil, nil)
	is.Equal(h.post("behind", okConfig(), "STOPPED").Code, http.StatusCreated)
	is.Equal(h.post("fine", okConfig(), "STOPPED").Code, http.StatusCreated)
	is.Equal(h.post("gone", okConfig(), "STOPPED").Code, http.StatusCreated)

	// Crash after the record write of a config change: record at generation 5,
	// pipeline at 1.
	st := NewStore(h.db)
	rec, _ := st.Get(context.Background(), "behind")
	rec.Generation = 5
	rec.Config["topics"] = "after-crash"
	is.NoErr(st.Put(context.Background(), rec))
	// A pipeline that was removed behind the adapter's back.
	delete(h.eng.pipes, "kc-gone")
	// A built pipeline with no record.
	orphan := &pipeline.Instance{ID: "kc-orphan", Config: pipeline.Config{Description: marker("orphan", 1) + "x"}}
	orphan.SetStatus(pipeline.StatusUserStopped)
	h.eng.pipes["kc-orphan"] = orphan
	before := len(h.eng.Calls())

	is.NoErr(h.Reconcile(context.Background()))

	calls := h.eng.Calls()[before:]
	is.Equal(calls, []string{"import kc-behind"}) // re-applied; never recreated, never started
	p, _ := h.eng.Get(context.Background(), "kc-behind")
	_, gen, _ := parseMarker(p.Config.Description)
	is.Equal(gen, int64(5))
	_, err := h.eng.Get(context.Background(), "kc-gone")
	is.True(cerrors.Is(err, pipeline.ErrInstanceNotFound)) // not recreated: its position went with it
	_, err = h.eng.Get(context.Background(), "kc-orphan")
	is.NoErr(err) // left alone

	// Idempotent.
	is.NoErr(h.Reconcile(context.Background()))
	is.Equal(len(h.eng.Calls()), before+1)
}

func TestMarker(t *testing.T) {
	is := is.New(t)
	for _, name := range []string{"a", "in valid/name", "ünï", "a b=c]"} {
		n, g, ok := parseMarker(marker(name, 7) + "description")
		is.True(ok)
		is.Equal(n, name)
		is.Equal(g, int64(7))
	}
	_, _, ok := parseMarker("hand written")
	is.True(!ok)
}

func TestPipelineID(t *testing.T) {
	for name, want := range map[string]string{
		"dbz-mysql": "kc-dbz-mysql", "Orders Mirror": "kc-orders-mirror", "in valid/name": "kc-in-valid-name", "A_b": "kc-a-b", "--x--": "kc-x",
	} {
		id, rf := pipelineID(name)
		if rf != nil || id != want {
			t.Errorf("%q: got %q %v, want %q", name, id, rf, want)
		}
	}
}

// A UI reads the config, edits one field and writes it back. GET shows a secret
// as [hidden]; the write must not store that text over the real value.
func TestPutOfTheHiddenPlaceholderKeepsTheStoredSecret(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, nil, nil)
	is.Equal(h.post("c", okConfig()).Code, http.StatusCreated)
	// A secret in the store (a record an earlier version accepted).
	st := NewStore(h.db)
	rec, _ := st.Get(context.Background(), "c")
	rec.Config["target.cluster.password"] = "hunter2"
	is.NoErr(st.Put(context.Background(), rec))

	got := decode[map[string]string](t, h.send("GET", "/connectors/c/config", ""))
	is.Equal(got["target.cluster.password"], "[hidden]")
	got["topics"] = "edited" // the edit
	delete(got, "name")
	w := h.send("PUT", "/connectors/c/config", got)
	is.Equal(w.Code, http.StatusOK)
	is.True(!strings.Contains(w.Body.String(), "hunter2"))

	rec, _ = st.Get(context.Background(), "c")
	is.Equal(rec.Config["target.cluster.password"], "hunter2") // the secret survived
	is.Equal(rec.Config["topics"], "edited")                   // and the edit landed

	// Writing the same thing back changes nothing at all.
	n := len(h.eng.Calls())
	is.Equal(h.send("PUT", "/connectors/c/config", got).Code, http.StatusOK)
	is.Equal(len(h.eng.Calls()), n)
}

func TestHiddenPlaceholderWithNothingToKeepIsRefused(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, nil, nil)
	cfg := okConfig()
	cfg["target.cluster.password"] = "[hidden]"
	w := h.post("c", cfg) // a create has nothing stored
	is.Equal(w.Code, http.StatusBadRequest)
	b := decode[errorBody](t, w)
	is.Equal(b.ConduitCode, "kc.rest.hidden_value")
	is.Equal(b.ConfigPath, "config.target.cluster.password")
	is.Equal(len(h.eng.Calls()), 0)

	is.Equal(h.post("c", okConfig()).Code, http.StatusCreated)
	cfg["topics"] = "x" // an update that adds a secret key it does not have
	w = h.send("PUT", "/connectors/c/config", cfg)
	is.Equal(w.Code, http.StatusBadRequest)
	is.Equal(decode[errorBody](t, w).ConduitCode, "kc.rest.hidden_value")
}

// A write accepts exactly what a read would not hide, so a read-modify-write
// round trip can never turn a stored value into the placeholder.
func TestWriteRefusesWhatReadWouldHide(t *testing.T) {
	for name, tc := range map[string]struct{ key, value string }{
		"secret by key name":      {"target.cluster.password", "hunter2"},
		"credentials in a URL":    {"source.cluster.bootstrap.servers", "sasl://alice:s3cret@src:9092"},
		"password in a parameter": {"source.cluster.bootstrap.servers", "src:9092?password=s3cret"},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			h := newHarness(t, nil, nil)
			cfg := okConfig()
			cfg[tc.key] = tc.value
			w := h.post("c", cfg)
			is.Equal(w.Code, http.StatusBadRequest)
			b := decode[errorBody](t, w)
			is.Equal(b.ConduitCode, "kc.rest.literal_secret")
			is.Equal(b.ConfigPath, "config."+tc.key)
			is.True(!strings.Contains(w.Body.String(), "s3cret") && !strings.Contains(w.Body.String(), "hunter2"))
			is.Equal(len(h.eng.Calls()), 0)
		})
	}
	// And what is accepted comes back unchanged, never as the placeholder.
	is := is.New(t)
	h := newHarness(t, nil, nil)
	cfg := okConfig()
	cfg["target.cluster.password"] = "${file:/secrets/kafka.properties:password}"
	is.Equal(h.post("c", cfg).Code, http.StatusCreated)
	got := decode[map[string]string](t, h.send("GET", "/connectors/c/config", ""))
	for k, v := range cfg {
		is.Equal(got[k], v)
	}
}

// Terraform and Kafka UI show only the message of an error, so it must name
// the blocking findings.
func TestBlockedMessageNamesTheFindings(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, rulesBuiltin(t), nil)
	cfg := map[string]string{
		"connector.class": "io.debezium.connector.mysql.MySqlConnector", "tasks.max": "1",
		"database.hostname": "mysql.internal", "database.port": "3306", "database.user": "${file:/s:u}", "database.password": "${file:/s:p}",
		"database.server.id": "184054", "topic.prefix": "dbserver1",
	}
	w := h.post("dbz", cfg)
	is.Equal(w.Code, http.StatusBadRequest)
	b := decode[struct {
		errorBody
		Report []blockingFinding `json:"report"`
	}](t, w)
	is.True(len(b.Report) > 3)
	is.True(strings.HasPrefix(b.Message, "the connector config of dbz cannot be translated exactly"))
	for _, f := range b.Report[:3] {
		is.True(strings.Contains(b.Message, f.Code)) // each listed finding is in the message
		path := f.ConfigPath
		if path != "" {
			is.True(strings.Contains(b.Message, path))
		}
	}
	is.True(strings.Contains(b.Message, "and ")) // the rest are counted, not dropped
	is.True(strings.Contains(b.Message, "see report"))
	is.Equal(strings.Count(b.Message, "\n"), 3)
	is.True(!strings.Contains(b.Message, "hunter2"))
}

func newRequest(method, path string) *http.Request {
	r := httptest.NewRequestWithContext(context.Background(), method, path, http.NoBody)
	r.Header.Set("Content-Type", "application/json")
	return r
}

func newJSONRequest(method, path string, body any) *http.Request {
	raw, _ := json.Marshal(body)
	r := httptest.NewRequestWithContext(context.Background(), method, path, bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	return r
}

func (h *harness) serve(r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.Handler().ServeHTTP(w, r)
	return w
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}
