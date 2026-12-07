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

// The real path: the adapter over the real provisioning service, pipeline,
// connector and processor services and a real (in-memory) store, as
// pkg/conduit wires it. The other tests in this package use a fake engine as
// the importer, which never reads the pipeline config, so they could not see
// that the adapter handed the provisioning service a config that was never
// enriched (#3722): its DLQ window was unset and the import dereferenced it.

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/goccy/go-json"

	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	omock "github.com/conduitio/conduit/pkg/orchestrator/mock"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/plugin/processor/egress"
	"github.com/conduitio/conduit/pkg/processor"
	"github.com/conduitio/conduit/pkg/provisioning"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	"github.com/matryer/is"
	promclient "github.com/prometheus/client_golang/prometheus"
	"go.uber.org/mock/gomock"
)

type noopProcessors struct{}

func (noopProcessors) NewProcessor(context.Context, string, string, egress.Policy) (sdk.Processor, error) {
	return sdk.NewProcessorFunc(sdk.Specification{Name: "noop"}, func(_ context.Context, r opencdc.Record) (opencdc.Record, error) {
		return r, nil
	}), nil
}

// realLife is the lifecycle the provisioning service and the adapter drive. It
// runs nothing: it keeps the pipeline status the way the lifecycle does, and
// its mutation mark refuses a Start while held.
type realLife struct {
	pls *pipeline.Service
	mu  sync.Mutex
	// marks counts the mutation marks held.
	marks int
	// stopErr, when set, is how StopAndWait fails: the engine records the
	// stop request before it tells the source to stop, so a source that has
	// just failed makes the stop error ("source node is not running", #3733)
	// while the run still ends stopped (pkg/lifecycle
	// TestServiceLifecycle_StopAfterSourceError_RecordsSourceError).
	stopErr error
	// startErr, when set, fails Start.
	startErr error
}

func (l *realLife) Start(ctx context.Context, id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.marks > 0 {
		return pipeline.ErrPipelineConfigChanging
	}
	if l.startErr != nil {
		return l.startErr
	}
	pl, err := l.pls.Get(ctx, id)
	if err != nil {
		return err
	}
	pl.SetStatus(pipeline.StatusRunning)
	return nil
}

func (l *realLife) Stop(ctx context.Context, id string, _ bool) error { return l.StopAndWait(ctx, id) }

func (l *realLife) StopAndWait(ctx context.Context, id string) error {
	pl, err := l.pls.Get(ctx, id)
	if err != nil {
		return err
	}
	pl.SetStatus(pipeline.StatusUserStopped)
	return l.stopErr
}

func (l *realLife) ReconfigureProcessor(context.Context, string, string) error { return nil }

func (l *realLife) TryLockForMutation(string) (func(), bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.marks++
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.marks--
		})
	}, true
}

// realEngine is the adapter's engine over the real services. Every call is
// also recorded on rec, so the tests that read h.eng.Calls() read the same
// log on both paths.
type realEngine struct {
	*pipeline.Service
	life *realLife
	prov *provisioning.Service
	rec  *fakeEngine
}

func (e *realEngine) Start(ctx context.Context, id string) error {
	e.rec.record("start " + id)
	return e.life.Start(ctx, id)
}

func (e *realEngine) StopAndWait(ctx context.Context, id string) error {
	e.rec.record("stop " + id)
	return e.life.StopAndWait(ctx, id)
}

func (e *realEngine) ImportAPI(ctx context.Context, cfg config.Pipeline, startAfter func(bool) bool) error {
	e.rec.record("import " + cfg.ID)
	return e.prov.ImportAPI(ctx, cfg, startAfter)
}

// HasPosition is false: nothing runs, so no source ever acks a position.
func (e *realEngine) HasPosition(context.Context, string) (bool, error) { return false, nil }

func (e *realEngine) Discard(ctx context.Context, id string, _ bool) error {
	e.rec.record("discard " + id)
	return e.prov.DeleteAPI(ctx, id, nil)
}

// newRealHarness is newHarness over the real services. h.eng is only the call
// log (see realEngine); h.real is the engine.
func newRealHarness(t testing.TB, engine *rules.Engine) *harness {
	t.Helper()
	if engine == nil {
		engine = testEngine(t)
	}
	logger := log.Nop()
	db := &inmemory.DB{}
	pls := pipeline.NewService(logger, db)
	conns := connector.NewService(logger, db, nil)
	procs := processor.NewService(logger, db, noopProcessors{})
	life := &realLife{pls: pls}

	ctrl := gomock.NewController(t)
	plugins := omock.NewConnectorPluginService(ctrl)
	plugins.EXPECT().ValidateSourceConfig(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	plugins.EXPECT().ValidateDestinationConfig(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	prov := provisioning.NewService(db, logger, pls, conns, procs, plugins, life, t.TempDir())

	rec := newFakeEngine()
	re := &realEngine{Service: pls, life: life, prov: prov, rec: rec}
	s := New(Config{Version: "v9.9.9"}, Deps{Store: NewStore(db), Pipelines: re, Importer: re, Positions: re, Discarder: re, Engine: engine, Logger: logger, Registry: promclient.NewRegistry()})
	return &harness{Server: s, eng: rec, db: db, real: re}
}

// harnessMaker builds a harness over the fake engine or over the real services.
type harnessMaker func(t testing.TB, engine *rules.Engine) *harness

// bothPaths runs body over the fake engine and over the real services.
func bothPaths(t *testing.T, body func(t *testing.T, mk harnessMaker)) {
	t.Helper()
	t.Run("fake", func(t *testing.T) {
		body(t, func(t testing.TB, engine *rules.Engine) *harness { return newHarness(t, engine, nil) })
	})
	t.Run("real", func(t *testing.T) { body(t, newRealHarness) })
}

// enrichedPipeline fails the test unless the pipeline of the connector name is
// what every other source of a config produces: the DLQ defaults, and
// connector IDs prefixed with the pipeline ID.
func enrichedPipeline(t *testing.T, h *harness, name string) {
	t.Helper()
	is := is.New(t)
	ctx := context.Background()
	rec, err := NewStore(h.db).Get(ctx, name)
	is.NoErr(err)
	id := rec.PipelineID
	pl, err := h.real.Get(ctx, id)
	is.NoErr(err)
	is.Equal(pl.DLQ, pipeline.DefaultDLQ) // the DLQ defaults, like any other source
	is.Equal(pl.ProvisionedBy, pipeline.ProvisionTypeAPI)
	is.True(len(pl.ConnectorIDs) > 0)
	for _, cid := range pl.ConnectorIDs {
		is.True(strings.HasPrefix(cid, id+":")) // prefixed with the pipeline ID
	}
}

// A clean create through the real provisioning service: it used to panic.
func TestRealPath_Create(t *testing.T) {
	is := is.New(t)
	h := newRealHarness(t, nil)
	w := h.post("probe", okConfig())
	is.Equal(w.Code, http.StatusCreated)
	enrichedPipeline(t, h, "probe")
	rec, err := NewStore(h.db).Get(context.Background(), "probe")
	is.NoErr(err)
	pl, err := h.real.Get(context.Background(), rec.PipelineID)
	is.NoErr(err)
	is.Equal(pl.GetStatus(), pipeline.StatusRunning)
}

// A create that names the gap codes it accepts: the repro of #3722.
func TestRealPath_AcceptedCreate(t *testing.T) {
	is := is.New(t)
	h := newRealHarness(t, rulesBuiltin(t))
	w := h.postAccepting("s", jdbcSinkConfig("upsert", "record_key"), carryCodes)
	is.Equal(w.Code, http.StatusCreated)
	enrichedPipeline(t, h, "s")
}

// A PUT of a changed config reconciles the existing pipeline: the update path
// reads the same DLQ window the create does.
func TestRealPath_PutReconcile(t *testing.T) {
	is := is.New(t)
	h := newRealHarness(t, rulesBuiltin(t))
	is.Equal(h.postAccepting("s", jdbcSinkConfig("upsert", "record_key"), carryCodes).Code, http.StatusCreated)

	changed := jdbcSinkConfig("upsert", "record_key")
	changed["table.name.format"] = "orders_v2"
	is.Equal(h.putAccepting("s", changed, carryCodes).Code, http.StatusOK)
	enrichedPipeline(t, h, "s")
	rec, err := NewStore(h.db).Get(context.Background(), "s")
	is.NoErr(err)
	is.Equal(rec.Config["table.name.format"], "orders_v2")
}

// A soft-deleted connector created again goes through the real import again.
func TestRealPath_SoftDeleteRecreate(t *testing.T) {
	is := is.New(t)
	h := newRealHarness(t, rulesBuiltin(t))
	h.cfg.DeleteMode = DeleteSoft
	cfg := jdbcSinkConfig("insert", "none")
	is.Equal(h.postAccepting("d", cfg, "kc.default_differs").Code, http.StatusCreated)
	is.Equal(h.send(http.MethodDelete, "/connectors/d", "").Code, http.StatusNoContent)
	is.Equal(h.postAccepting("d", cfg, "").Code, http.StatusCreated)
	enrichedPipeline(t, h, "d")
}

// #3733: a PUT that arrives while the pipeline's source is failing. The stop
// the import needs errors out, and the run ends stopped. The answer must be
// coded, say what to do, and leave nothing behind it: the pipeline is running
// on its old config and the stored record matches it.
func TestRealPath_PutWhileSourceFails(t *testing.T) {
	is := is.New(t)
	h := newRealHarness(t, rulesBuiltin(t))
	is.Equal(h.postAccepting("d", jdbcSinkConfig("insert", "none"), carryCodes).Code, http.StatusCreated)
	ctx := context.Background()
	before, err := NewStore(h.db).Get(ctx, "d")
	is.NoErr(err)

	h.real.life.stopErr = cerrors.New("could not stop pipeline: source node is not running")
	changed := jdbcSinkConfig("insert", "none")
	changed["table.name.format"] = "orders_v2"
	w := h.putAccepting("d", changed, carryCodes)

	is.Equal(w.Code, http.StatusConflict)
	var body errorBody
	is.NoErr(json.Unmarshal(w.Body.Bytes(), &body))
	is.Equal(body.ConduitCode, provisioning.CodePipelineStopFailed.Reason())
	is.True(body.Suggestion != "")
	is.True(strings.Contains(body.Message, "nothing was changed"))

	after, err := NewStore(h.db).Get(ctx, "d")
	is.NoErr(err)
	is.Equal(after.Generation, before.Generation) // the record did not run ahead
	is.Equal(after.Config, before.Config)
	pl, err := h.real.Get(ctx, after.PipelineID)
	is.NoErr(err)
	is.Equal(pl.GetStatus(), pipeline.StatusRunning) // not left stopped by a failed request
}

// The pipeline cannot be started again after the failed stop: the answer is
// the existing refused_pipeline_not_restarted, which says it is stopped.
func TestRealPath_PutWhileSourceFails_NotRestarted(t *testing.T) {
	is := is.New(t)
	h := newRealHarness(t, rulesBuiltin(t))
	is.Equal(h.postAccepting("d", jdbcSinkConfig("insert", "none"), carryCodes).Code, http.StatusCreated)
	h.real.life.stopErr = cerrors.New("could not stop pipeline: source node is not running")
	h.real.life.startErr = cerrors.New("start refused")
	changed := jdbcSinkConfig("insert", "none")
	changed["table.name.format"] = "orders_v2"
	w := h.putAccepting("d", changed, carryCodes)

	is.Equal(w.Code, http.StatusServiceUnavailable)
	var body errorBody
	is.NoErr(json.Unmarshal(w.Body.Bytes(), &body))
	is.Equal(body.ConduitCode, provisioning.CodeRefusedPipelineNotRestarted.Reason())
	is.True(body.Suggestion != "")
}
