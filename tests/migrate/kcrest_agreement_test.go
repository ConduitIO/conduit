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

package migrate

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/migrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/conduit/pkg/kcrest"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	"github.com/conduitio/conduit/tests/migrate/harness"
	"github.com/goccy/go-json"
	promclient "github.com/prometheus/client_golang/prometheus"
)

// restPipelines stands in for the orchestrator and the provisioning service
// under the REST shim. The test is about the decision, so a pipeline is
// recorded and never run.
type restPipelines struct {
	mu    sync.Mutex
	pipes map[string]*pipeline.Instance
}

func (p *restPipelines) Get(_ context.Context, id string) (*pipeline.Instance, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if i, ok := p.pipes[id]; ok {
		return i, nil
	}
	return nil, pipeline.ErrInstanceNotFound
}

func (p *restPipelines) List(context.Context) map[string]*pipeline.Instance {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]*pipeline.Instance{}
	for k, v := range p.pipes {
		out[k] = v
	}
	return out
}
func (*restPipelines) Start(context.Context, string) error       { return nil }
func (*restPipelines) StopAndWait(context.Context, string) error { return nil }
func (*restPipelines) HasPosition(context.Context, string) (bool, error) {
	return false, nil
}
func (*restPipelines) Discard(context.Context, string, bool) error { return nil }

func (p *restPipelines) ImportAPI(_ context.Context, cfg config.Pipeline, _ func(bool) bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	i := &pipeline.Instance{ID: cfg.ID}
	i.Config = pipeline.Config{Name: cfg.Name, Description: cfg.Description}
	p.pipes[cfg.ID] = i
	return nil
}

type restHarness struct {
	srv   *kcrest.Server
	pipes *restPipelines
}

func newRESTHarness(t *testing.T, e *rules.Engine) *restHarness {
	t.Helper()
	p := &restPipelines{pipes: map[string]*pipeline.Instance{}}
	srv := kcrest.New(kcrest.Config{Version: "v0.0.0-test"}, kcrest.Deps{
		Store: kcrest.NewStore(&inmemory.DB{}), Pipelines: p, Importer: p, Positions: p, Discarder: p,
		Engine: e, Logger: log.Nop(), Registry: promclient.NewRegistry(),
	})
	return &restHarness{srv: srv, pipes: p}
}

// restOutcome is what a create answered.
type restOutcome struct {
	status      int
	conduitCode string
	configPath  string
	report      []byte // the stored report of a created connector
	pipeline    *pipeline.Instance
}

func (h *restHarness) create(t *testing.T, name string, cfg map[string]string, header string) restOutcome {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"name": name, "config": cfg})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/connectors", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if header != "" {
		req.Header.Set(kcrest.AcceptGapCodesHeader, header)
	}
	w := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(w, req)
	out := restOutcome{status: w.Code}
	var b struct {
		ConduitCode string `json:"conduit_code"`
		ConfigPath  string `json:"config_path"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &b)
	out.conduitCode, out.configPath = b.ConduitCode, b.ConfigPath
	if w.Code == http.StatusCreated {
		rw := httptest.NewRecorder()
		h.srv.Handler().ServeHTTP(rw, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/conduit/connectors/"+name+"/report", http.NoBody))
		out.report = rw.Body.Bytes()
		for _, i := range h.pipes.List(t.Context()) {
			out.pipeline = i
		}
	}
	return out
}

// cliOutcome is what `migrate kafka-connect` did with the same connector.
type cliOutcome struct {
	exit   int
	report *kcmigrate.Report
}

func runCLI(t *testing.T, input string, flags ...string) cliOutcome {
	t.Helper()
	args := append([]string{"migrate", "kafka-connect", input}, flags...)
	out, err := inProcess{}.Migrate(t.Context(), harness.Request{Args: args, OutDir: filepath.Join(t.TempDir(), "out")})
	if err != nil {
		t.Fatalf("cli: %v", err)
	}
	rep := &kcmigrate.Report{}
	// A run that fails before it translates (a bad name, an unreadable input)
	// writes no report; its exit code is the whole outcome.
	if raw, ok := out.Files[migrate.ReportFile]; ok {
		if err := json.Unmarshal(raw, rep); err != nil {
			t.Fatalf("cli report: %v", err)
		}
	}
	return cliOutcome{exit: out.ExitCode, report: rep}
}

// blockers reads a report: the codes a caller can accept by name, and whether
// any blocking finding cannot be.
func blockers(rep *kcmigrate.Report) (namable []string, never bool) {
	for _, c := range rep.Connectors {
		for _, e := range c.Entries {
			switch {
			case !e.Blocking:
			case migrate.NeedsNamedAcceptanceEntry(e):
				namable = append(namable, e.Code)
			default:
				never = true
			}
		}
		for _, n := range c.Notes {
			switch {
			case !n.Blocking:
			case migrate.NeedsNamedAcceptance(n):
				namable = append(namable, n.Code)
			default:
				never = true
			}
		}
	}
	slices.Sort(namable)
	return slices.Compact(namable), never
}

func acceptFlags(codes []string) []string {
	flags := []string{"--accept-gaps"}
	for _, c := range codes {
		flags = append(flags, "--accept-gap-code", c)
	}
	return flags
}

func gapCodes(rep *kcmigrate.Report) []string {
	var out []string
	for _, g := range rep.AcceptedGaps {
		out = append(out, g.Code)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// agreeStats counts what the comparison covered, so a corpus change that
// leaves nothing to compare fails the test instead of passing it.
type agreeStats struct{ compared, accepted, skipped int }

// agree runs the CLI and the REST create on one connector and checks the
// decisions against each other. See TestKCRESTAgreesWithTheCLI.
//
//nolint:gocyclo // one comparison per scenario, in the order the doc comment states them
func agree(t *testing.T, engine *rules.Engine, name string, cfg map[string]string, st *agreeStats) {
	t.Helper()
	// REST refuses a secret that is not a config-provider reference
	// before it translates anything, and the CLI does not. Give both the
	// same input with each such secret as a reference, so the decision
	// compared is the translation's.
	scratch := newRESTHarness(t, engine)
	for range 32 {
		o := scratch.create(t, name, cfg, "")
		if o.conduitCode != "kc.rest.literal_secret" {
			break
		}
		key := strings.TrimPrefix(o.configPath, "config.")
		cfg[key] = "${file:/secrets/kc.properties:" + key + "}"
	}
	raw, _ := json.Marshal(map[string]any{"name": name, "config": cfg})
	input := filepath.Join(t.TempDir(), "connector.json")
	if err := os.WriteFile(input, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	base := runCLI(t, input)
	namable, never := blockers(base.report)

	// No header.
	none := newRESTHarness(t, engine).create(t, name, cfg, "")
	if refusedBeforeTranslation(none.conduitCode) {
		st.skipped++
		t.Skipf("REST refuses this input before it translates it: %s", none.conduitCode)
	}
	st.compared++
	if got, want := none.status == http.StatusCreated, base.exit == 0; got != want {
		t.Fatalf("no header: REST created=%v, CLI exit %d", got, base.exit)
	}

	if len(namable) == 0 {
		return
	}
	// Every acceptable code named.
	all := runCLI(t, input, acceptFlags(namable)...)
	rest := newRESTHarness(t, engine).create(t, name, cfg, strings.Join(namable, ","))
	wantCreated := all.exit == 0 && !never
	if got := rest.status == http.StatusCreated; got != wantCreated {
		t.Fatalf("all codes %v: REST status %d (%s), CLI exit %d, unnamed blockers left: %v", namable, rest.status, rest.conduitCode, all.exit, never)
	}
	if rest.status == http.StatusCreated {
		st.accepted++
		var rep kcmigrate.Report
		if err := json.Unmarshal(rest.report, &rep); err != nil {
			t.Fatal(err)
		}
		if got, want := gapCodes(&rep), gapCodes(all.report); !slices.Equal(got, want) {
			t.Fatalf("accepted gaps differ: REST %v, CLI %v", got, want)
		}
		if !strings.Contains(rest.pipeline.Config.Description, strings.Join(namable, ",")) {
			t.Fatalf("the pipeline does not record the accepted codes: %q", rest.pipeline.Config.Description)
		}
	}
	if never && rest.conduitCode == "kc.rest.gap_acceptance_required" {
		t.Fatalf("gap_acceptance_required with a finding no header accepts")
	}

	// All but one: partial acceptance never creates.
	if len(namable) < 2 {
		return
	}
	for i := range namable {
		partial := slices.Concat(namable[:i], namable[i+1:])
		cli := runCLI(t, input, acceptFlags(partial)...)
		r := newRESTHarness(t, engine).create(t, name, cfg, strings.Join(partial, ","))
		if r.status == http.StatusCreated || cli.exit == 0 {
			t.Fatalf("without %s: REST status %d, CLI exit %d; both must refuse", namable[i], r.status, cli.exit)
		}
		wantCode := "kc.rest.gap_acceptance_required"
		if never {
			wantCode = "kc.rest.translation_blocked"
		}
		if r.status != http.StatusBadRequest || r.conduitCode != wantCode {
			t.Fatalf("without %s: REST status %d (%s), want 400 %s", namable[i], r.status, r.conduitCode, wantCode)
		}
	}
}

// TestKCRESTAgreesWithTheCLI: for every corpus case that is one connector, the
// REST create (POST /connectors with Conduit-Accept-Gap-Codes) and the CLI
// (`migrate kafka-connect --accept-gaps --accept-gap-code`) reach the same
// decision, because both ask migrate.Run. The one difference is designed: the
// CLI's --accept-gaps accepts a blocking finding that no code names, and REST
// never does. So, per case:
//
//   - with no header REST creates exactly when the CLI with no flag exits 0;
//   - naming every acceptable code creates exactly when the CLI with those
//     codes exits 0 and no blocking finding is left that no code accepts, and
//     then the two accept the same gaps;
//   - naming all but one code creates nothing where the CLI exits non-zero
//     too, and REST answers 400 kc.rest.gap_acceptance_required exactly when the header would have been enough;
//   - REST never creates where the CLI exits non-zero.
func TestKCRESTAgreesWithTheCLI(t *testing.T) {
	engine, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	var st agreeStats
	for _, c := range loadCorpus(t) {
		inputs := c.Inputs()
		if len(inputs) != 1 {
			st.skipped++
			continue
		}
		input := filepath.Join(c.Dir, filepath.FromSlash(inputs[0]))
		content, err := os.ReadFile(input)
		if err != nil {
			t.Fatal(err)
		}
		cs, err := kcmigrate.ParseConnectors(kcmigrate.Input{Name: input, Content: content}, "")
		if err != nil || len(cs) != 1 || cs[0].Name == "" {
			st.skipped++
			continue
		}
		conn := cs[0]
		cfg := map[string]string{}
		for _, kv := range conn.Config {
			cfg[kv.Key] = kv.Value.Reveal()
		}
		t.Run(c.Rel, func(t *testing.T) { agree(t, engine, conn.Name, cfg, &st) })
	}
	t.Logf("compared %d cases, skipped %d", st.compared, st.skipped)
	if st.compared < 20 {
		t.Fatalf("only %d corpus cases were compared; the corpus shape changed under this test", st.compared)
	}
}

// refusedBeforeTranslation says whether a REST answer is one of the refusals
// that come before migrate runs (class, name and secret checks), which the CLI
// does not make.
func refusedBeforeTranslation(code string) bool {
	switch code {
	case "kc.connector_class_unsupported", "kc.rest.connector_class_missing", "kc.rest.name_invalid",
		"kc.rest.literal_secret", "kc.rest.hidden_value":
		return true
	}
	return false
}

// TestKCRESTAgreesWithTheCLI_NamedGapsOnly: no corpus case translates with only
// named gaps left (each carries a kc.setting_required, a converter or an
// unsupported key as well), so the accepting side of the comparison needs
// configs that do. The JDBC sink has them; each is compared the same way, and
// each must be created when its codes are named.
func TestKCRESTAgreesWithTheCLI_NamedGapsOnly(t *testing.T) {
	engine, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	const byteArray = "org.apache.kafka.connect.converters.ByteArrayConverter"
	base := func(insert, pk string, extra ...string) map[string]string {
		cfg := map[string]string{
			"connector.class": "io.confluent.connect.jdbc.JdbcSinkConnector", "tasks.max": "1", "topics": "orders",
			"connection.url": "jdbc:postgresql://db.internal:5432/sinkdb", "connection.user": "u",
			"connection.password": "${file:/s:p}", "insert.mode": insert, "pk.mode": pk, "auto.create": "false",
			"table.name.format": "orders", "key.converter": byteArray, "value.converter": byteArray,
			"consumer.override.bootstrap.servers": "kafka:9092",
		}
		if pk == "record_key" {
			cfg["pk.fields"] = "id"
		}
		for i := 0; i+1 < len(extra); i += 2 {
			cfg[extra[i]] = extra[i+1]
		}
		return cfg
	}
	tests := map[string]map[string]string{
		"insert, no key":               base("insert", "none"),
		"insert on the record key":     base("insert", "record_key"),
		"upsert on the record key":     base("upsert", "record_key"),
		"insert, key, deletes enabled": base("insert", "record_key", "delete.enabled", "true"),
	}
	var st agreeStats
	for name, cfg := range tests {
		t.Run(name, func(t *testing.T) { agree(t, engine, "orders-sink", cfg, &st) })
	}
	if st.accepted != len(tests) {
		t.Fatalf("%d of %d named-gap configs were created with their codes named", st.accepted, len(tests))
	}
}
