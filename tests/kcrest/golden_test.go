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

package kcrest_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/conduit/pkg/kcrest"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	"github.com/goccy/go-json"
)

type scenario struct {
	Name   string `json:"name"`
	Worker string `json:"worker"`
	Seed   *seed  `json:"seed"`
	Steps  []step `json:"steps"`
}

type seed struct {
	Name   string            `json:"name"`
	Type   string            `json:"type"`
	Config map[string]string `json:"config"`
	Topics []string          `json:"topics"`
}

type step struct {
	Source  string `json:"source"`
	Request struct {
		Method string          `json:"method"`
		Path   string          `json:"path"`
		Body   json.RawMessage `json:"body"`
	} `json:"request"`
	Response struct {
		Status  int               `json:"status"`
		Headers map[string]string `json:"headers"`
		Body    json.RawMessage   `json:"body"`
	} `json:"response"`
	Divergence string `json:"divergence"`
}

// conduitFields may ride beside Connect's error envelope.
var conduitFields = map[string]bool{"conduit_code": true, "config_path": true, "suggestion": true, "report": true}

// engine stands in for the orchestrator and the provisioning service.
type engine struct {
	mu    sync.Mutex
	pipes map[string]*pipeline.Instance
}

func (e *engine) List(context.Context) map[string]*pipeline.Instance {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := map[string]*pipeline.Instance{}
	for k, v := range e.pipes {
		out[k] = v
	}
	return out
}

func (e *engine) Start(_ context.Context, id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pipes[id].SetStatus(pipeline.StatusRunning)
	return nil
}

func (e *engine) StopAndWait(_ context.Context, id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pipes[id].SetStatus(pipeline.StatusUserStopped)
	return nil
}

func (e *engine) ImportAPI(_ context.Context, cfg config.Pipeline, startAfter func(bool) bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	p, ok := e.pipes[cfg.ID]
	wasRunning := ok && p.GetStatus() == pipeline.StatusRunning
	if !ok {
		p = &pipeline.Instance{ID: cfg.ID}
		e.pipes[cfg.ID] = p
	}
	p.Config = pipeline.Config{Name: cfg.Name, Description: cfg.Description}
	p.SetStatus(pipeline.StatusUserStopped)
	if startAfter != nil && startAfter(wasRunning) {
		p.SetStatus(pipeline.StatusRunning)
	}
	return nil
}

// HasPosition is false: the fixtures' connectors never ran, so a delete
// discards nothing (a delete that would is covered in pkg/kcrest).
func (e *engine) HasPosition(context.Context, string) (bool, error) { return false, nil }

func (e *engine) Discard(_ context.Context, id string, _ bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.pipes, id)
	return nil
}

func (e *engine) Get(_ context.Context, id string) (*pipeline.Instance, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if i, ok := e.pipes[id]; ok {
		return i, nil
	}
	return nil, pipeline.ErrInstanceNotFound
}

// testRules is the built-in shared rules plus a class that translates with no
// blocking finding (testdata/mirror.yaml), because no built-in class does yet:
// each carries a converter or an output-shape finding that migrate blocks.
func testRules(t *testing.T) *rules.Engine {
	t.Helper()
	fsys := fstest.MapFS{}
	for name, path := range map[string]string{
		"mirror.yaml": "testdata/mirror.yaml",
		"shared.yaml": "../../pkg/kcmigrate/rules/data/shared.yaml",
		"worker.yaml": "../../pkg/kcmigrate/rules/data/worker.yaml",
	} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		fsys[name] = &fstest.MapFile{Data: b}
	}
	e, err := rules.Load(fsys)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestGolden(t *testing.T) {
	files, err := filepath.Glob("golden/*.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("no golden fixtures: %v", err)
	}
	rulesEngine := testRules(t)
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var sc scenario
		if err := json.Unmarshal(raw, &sc); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if sc.Worker == "" {
			t.Fatalf("%s: a golden file names the worker it was captured from", f)
		}
		t.Run(strings.TrimSuffix(filepath.Base(f), ".json"), func(t *testing.T) {
			db := &inmemory.DB{}
			eng := &engine{pipes: map[string]*pipeline.Instance{}}
			if s := sc.Seed; s != nil {
				rec := &kcrest.Record{
					Name: s.Name, Type: s.Type, Config: s.Config, Topics: s.Topics,
					PipelineID: "kc-" + s.Name, RequestedState: kcrest.StateRunning,
				}
				if err := kcrest.NewStore(db).Put(context.Background(), rec); err != nil {
					t.Fatal(err)
				}
				p := &pipeline.Instance{ID: rec.PipelineID}
				p.SetStatus(pipeline.StatusRunning)
				eng.pipes[rec.PipelineID] = p
			}
			srv := kcrest.New(kcrest.Config{}, kcrest.Deps{Store: kcrest.NewStore(db), Pipelines: eng, Importer: eng, Positions: eng, Discarder: eng, Engine: rulesEngine, Logger: log.Nop()})
			for i, st := range sc.Steps {
				var body io.Reader = http.NoBody
				if len(st.Request.Body) > 0 {
					body = bytes.NewReader(st.Request.Body)
				}
				req := httptest.NewRequestWithContext(context.Background(), st.Request.Method, st.Request.Path, body)
				req.Host = "localhost:8083"
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				srv.Handler().ServeHTTP(w, req)

				if w.Code != st.Response.Status {
					t.Fatalf("step %d %s %s: status %d, want %d (%s); body %s", i, st.Request.Method, st.Request.Path, w.Code, st.Response.Status, st.Source, w.Body)
				}
				for k, v := range st.Response.Headers {
					if got := w.Header().Get(k); got != v {
						t.Fatalf("step %d %s %s: header %s is %q, want %q (%s)", i, st.Request.Method, st.Request.Path, k, got, v, st.Source)
					}
				}
				if len(st.Response.Body) == 0 {
					if w.Body.Len() != 0 {
						t.Fatalf("step %d %s %s: want an empty body, got %s (%s)", i, st.Request.Method, st.Request.Path, w.Body, st.Source)
					}
					continue
				}
				var got, want any
				if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
					t.Fatalf("step %d: body %q is not JSON", i, w.Body)
				}
				if err := json.Unmarshal(st.Response.Body, &want); err != nil {
					t.Fatalf("step %d: fixture body: %v", i, err)
				}
				diff := compare("$", want, got)
				if diff != "" {
					t.Fatalf("step %d %s %s: %s\n got  %s\n want %s\n(%s)", i, st.Request.Method, st.Request.Path, diff, w.Body, st.Response.Body, st.Source)
				}
			}
		})
	}
}

// compare returns "" when got matches want under the rules in doc.go.
func compare(path string, want, got any) string {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return path + ": want an object"
		}
		for k, wv := range w {
			gv, ok := g[k]
			if !ok {
				return path + "." + k + ": missing"
			}
			if k == "worker_id" {
				continue
			}
			if d := compare(path+"."+k, wv, gv); d != "" {
				return d
			}
		}
		_, isErr := g["error_code"]
		for k := range g {
			if _, ok := w[k]; !ok && (!isErr || !conduitFields[k]) {
				return path + "." + k + ": unexpected key"
			}
		}
		return ""
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return path + ": array length differs"
		}
		for i := range w {
			if d := compare(path+"[]", w[i], g[i]); d != "" {
				return d
			}
		}
		return ""
	default:
		if !reflect.DeepEqual(want, got) {
			return path + ": value differs"
		}
		return ""
	}
}
