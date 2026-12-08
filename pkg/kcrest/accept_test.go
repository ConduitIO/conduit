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
	"slices"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/kcmigrate/migrate"
	"github.com/goccy/go-json"
	"github.com/matryer/is"
	"github.com/rs/zerolog"
)

const (
	gapByteArray = "org.apache.kafka.connect.converters.ByteArrayConverter"
	gapHeader    = AcceptGapCodesHeader
	gapFalse     = "false"
	gapTrue      = "true"
)

// jdbcSinkConfig is a JDBC sink config whose only blocking findings are gaps a
// caller can accept by name: kc.default_differs, twice. With pk.mode=record_key
// and insert.mode=upsert it also carries kc.delivery_semantics_differ.
func jdbcSinkConfig(insert, pk string) map[string]string {
	cfg := map[string]string{
		"connector.class": "io.confluent.connect.jdbc.JdbcSinkConnector", "tasks.max": "1", "topics": "orders",
		"connection.url": "jdbc:postgresql://db.internal:5432/sinkdb", "connection.user": "u",
		"connection.password": "${file:/s:p}", "insert.mode": insert, "pk.mode": pk, "auto.create": gapFalse,
		"table.name.format": "orders", "key.converter": gapByteArray, "value.converter": gapByteArray,
		"consumer.override.bootstrap.servers": "kafka:9092",
	}
	if pk == "record_key" {
		cfg["pk.fields"] = "id"
	}
	return cfg
}

// request sends a request with the accept header when header is not empty.
func (h *harness) request(method, path string, body any, header string) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	r := httptest.NewRequestWithContext(context.Background(), method, path, bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	if header != "" {
		r.Header.Set(gapHeader, header)
	}
	return h.serve(r)
}

func (h *harness) postAccepting(name string, cfg map[string]string, header string) *httptest.ResponseRecorder {
	return h.request(http.MethodPost, "/connectors", map[string]any{"name": name, "config": cfg}, header)
}

func (h *harness) putAccepting(name string, cfg map[string]string, header string) *httptest.ResponseRecorder {
	return h.request(http.MethodPut, "/connectors/"+name+"/config", cfg, header)
}

type gapBody struct {
	errorBody
	Report []blockingFinding `json:"report"`
}

func (h *harness) nothingCreated(t *testing.T) {
	t.Helper()
	is := is.New(t)
	for _, c := range h.eng.Calls() {
		is.True(!strings.HasPrefix(c, "import ")) // no pipeline was written
	}
	recs, err := NewStore(h.db).List(context.Background())
	is.NoErr(err)
	is.Equal(len(recs), 0)
}

// TestParseAcceptCodes: the header is read strictly. A typo is a 400, never
// "accept nothing" or "accept something else".
func TestParseAcceptCodes(t *testing.T) {
	tests := []struct {
		name      string
		values    []string
		wantCodes []string
		present   bool
		wantErr   string // substring of the message, empty for success
	}{
		{name: "absent"},
		{name: "one code", values: []string{"kc.default_differs"}, wantCodes: []string{"kc.default_differs"}, present: true},
		{name: "two, spaces and order", values: []string{" kc.resume_unavailable , kc.default_differs"}, wantCodes: []string{"kc.default_differs", "kc.resume_unavailable"}, present: true},
		{name: "repeated header lines are joined", values: []string{"kc.default_differs", "kc.smt_unsupported"}, wantCodes: []string{"kc.default_differs", "kc.smt_unsupported"}, present: true},
		{name: "duplicates collapse", values: []string{"kc.default_differs,kc.default_differs"}, wantCodes: []string{"kc.default_differs"}, present: true},
		{name: "empty value", values: []string{""}, wantErr: "empty code"},
		{name: "empty item", values: []string{"kc.default_differs,,kc.smt_unsupported"}, wantErr: "empty code"},
		{name: "unknown code", values: []string{"kc.default_differs,kc.nope"}, wantErr: "kc.nope"},
		{name: "a code no gap needs a name for", values: []string{"kc.setting_required"}, wantErr: "kc.setting_required"},
		{name: "case matters", values: []string{"KC.DEFAULT_DIFFERS"}, wantErr: "KC.DEFAULT_DIFFERS"},
		{name: "too long", values: []string{strings.Repeat("kc.default_differs,", 80)}, wantErr: "longer than"},
		{name: "long unknown code is cut in the message", values: []string{strings.Repeat("x", 500)}, wantErr: strings.Repeat("x", 64) + "..."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			r := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/connectors", http.NoBody)
			for _, v := range tt.values {
				r.Header.Add(gapHeader, v)
			}
			got, rf := parseAcceptCodes(r)
			if tt.wantErr != "" {
				is.True(rf != nil)
				is.Equal(rf.status, http.StatusBadRequest)
				w := httptest.NewRecorder()
				rf.write(w)
				b := decode[errorBody](t, w)
				is.Equal(b.ConduitCode, "kc.rest.accept_gap_code_invalid")
				is.True(strings.Contains(b.Message, tt.wantErr))
				is.True(strings.Contains(b.Suggestion, "kc.default_differs")) // the list a caller can pick from
				is.True(len(b.Message) < 400)                                 // bounded whatever was sent
				return
			}
			is.True(rf == nil)
			is.Equal(got.codes, tt.wantCodes)
			is.Equal(got.present, tt.present)
		})
	}
}

// gapClassCases: the best config of each real class, what a create answers
// without the header, and what it answers when the header names every code the
// answer lists as acceptable. Today only the JDBC sink has a config whose
// every blocking finding is a named gap; every other class carries a finding
// no header accepts (kc.setting_required, kc.key_unsupported, ...), so the
// header cannot create it and the answer stays 400 kc.rest.translation_blocked.
var gapClassCases = []struct {
	name, class string
	cfg         map[string]string
	// without header
	wantStatus int
	wantCode   string
	// never are the codes in unacceptable_codes; acceptable the codes of the
	// findings a header would accept.
	never, acceptable []string
	// created: the status of a create with every acceptable code named.
	created int
}{
	{"debezium postgres", "io.debezium.connector.postgresql.PostgresConnector", map[string]string{
		"database.hostname": "pg.internal", "database.port": "5432", "database.user": "u", "database.password": "${file:/s:p}",
		"database.dbname": "shop", "plugin.name": "pgoutput", "topic.prefix": "shop", "table.include.list": "public.orders",
		"key.converter": "org.apache.kafka.connect.json.JsonConverter", "value.converter": "org.apache.kafka.connect.json.JsonConverter",
		"producer.override.bootstrap.servers": "kafka:9092",
	}, http.StatusBadRequest, "kc.rest.translation_blocked", []string{"kc.setting_required"}, []string{"kc.publication_unverified", "kc.resume_unavailable"}, http.StatusBadRequest},
	{"debezium mysql", "io.debezium.connector.mysql.MySqlConnector", map[string]string{
		"database.hostname": "mysql.internal", "database.port": "3306", "database.user": "u", "database.password": "${file:/s:p}",
		"database.server.id": "184054", "topic.prefix": "shop", "database.include.list": "shop", "table.include.list": "shop.orders",
		"key.converter": gapByteArray, "value.converter": gapByteArray, "producer.override.bootstrap.servers": "kafka:9092",
	}, http.StatusBadRequest, "kc.rest.translation_blocked", []string{"kc.default_differs", "kc.key_approximated"}, []string{"kc.output_shape_differs"}, http.StatusBadRequest},
	{"jdbc source", "io.confluent.connect.jdbc.JdbcSourceConnector", map[string]string{
		"connection.url": "jdbc:postgresql://db.internal:5432/src", "connection.user": "u", "connection.password": "${file:/s:p}",
		"mode": "incrementing", "incrementing.column.name": "id", "table.whitelist": "orders", "topic.prefix": "pg-",
		"key.converter": gapByteArray, "value.converter": gapByteArray, "producer.override.bootstrap.servers": "kafka:9092",
	}, http.StatusBadRequest, "kc.rest.translation_blocked", []string{"kc.key_approximated", "kc.key_unsupported", "kc.output_shape_differs", "kc.setting_required"}, nil, http.StatusBadRequest},
	{
		"jdbc sink", "io.confluent.connect.jdbc.JdbcSinkConnector", jdbcSinkConfig("insert", "none"),
		http.StatusBadRequest, "kc.rest.gap_acceptance_required", nil,
		[]string{"kc.default_differs"},
		http.StatusCreated,
	},
	{
		"jdbc sink upsert on the record key", "io.confluent.connect.jdbc.JdbcSinkConnector", jdbcSinkConfig("upsert", "record_key"),
		http.StatusBadRequest, "kc.rest.gap_acceptance_required", nil,
		[]string{"kc.default_differs", "kc.delivery_semantics_differ"},
		http.StatusCreated,
	},
	{"elasticsearch sink", "io.confluent.connect.elasticsearch.ElasticsearchSinkConnector", map[string]string{
		"topics": "orders", "connection.url": "http://es.internal:9200", "key.ignore": gapFalse, "schema.ignore": gapTrue,
		"write.method": "upsert", "behavior.on.null.values": "delete", "key.converter": gapByteArray, "value.converter": gapByteArray,
		"consumer.override.bootstrap.servers": "kafka:9092",
	}, http.StatusBadRequest, "kc.rest.translation_blocked", []string{"kc.key_approximated", "kc.setting_required"}, []string{"kc.document_id_differs"}, http.StatusBadRequest},
	{"s3 sink", "io.confluent.connect.s3.S3SinkConnector", map[string]string{
		"topics": "orders", "s3.bucket.name": "b", "s3.region": "us-east-1", "storage.class": "io.confluent.connect.s3.storage.S3Storage",
		"format.class": "io.confluent.connect.s3.format.bytearray.ByteArrayFormat", "flush.size": "100",
		"key.converter": gapByteArray, "value.converter": gapByteArray, "consumer.override.bootstrap.servers": "kafka:9092",
	}, http.StatusBadRequest, "kc.rest.translation_blocked", []string{"kc.key_unsupported", "kc.output_shape_differs", "kc.setting_required"}, nil, http.StatusBadRequest},
	{"mirror source", "org.apache.kafka.connect.mirror.MirrorSourceConnector", map[string]string{
		"source.cluster.alias": "a", "target.cluster.alias": "b", "source.cluster.bootstrap.servers": "src:9092",
		"target.cluster.bootstrap.servers": "dst:9092", "topics": "orders", "key.converter": gapByteArray, "value.converter": gapByteArray,
	}, http.StatusBadRequest, "kc.rest.translation_blocked", []string{"kc.default_differs", "kc.offsets_not_migrated", "kc.output_shape_differs"}, nil, http.StatusBadRequest},
}

// TestCreate_GapAcceptanceByClass: for each real class, a create without the
// header is refused as the table says, with the acceptable findings flagged,
// and a create naming every acceptable code is created only when no finding is
// left that no header accepts. A refusal creates nothing.
func TestCreate_GapAcceptanceByClass(t *testing.T) {
	for _, tt := range gapClassCases {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			h := newHarness(t, rulesBuiltin(t), nil)
			cfg := map[string]string{"connector.class": tt.class, "tasks.max": "1"}
			for k, v := range tt.cfg {
				cfg[k] = v
			}

			w := h.postAccepting("probe", cfg, "")
			is.Equal(w.Code, tt.wantStatus)
			b := decode[struct {
				gapBody
				Never []string `json:"unacceptable_codes"`
			}](t, w)
			is.Equal(b.ConduitCode, tt.wantCode)
			is.Equal(b.Never, tt.never)
			var acceptable []string
			for _, f := range b.Report {
				is.Equal(f.Acceptable, f.AcceptHeader != "") // each acceptable finding says the exact header
				if f.Acceptable {
					is.Equal(f.AcceptHeader, gapHeader+": "+f.Code)
					if !slices.Contains(acceptable, f.Code) {
						acceptable = append(acceptable, f.Code)
					}
				}
			}
			slices.Sort(acceptable)
			is.Equal(acceptable, tt.acceptable)
			h.nothingCreated(t)

			if len(tt.acceptable) == 0 {
				return
			}
			w = h.postAccepting("probe", cfg, strings.Join(tt.acceptable, ","))
			is.Equal(w.Code, tt.created)
			if tt.created != http.StatusCreated {
				// A header cannot clear a finding that no header accepts.
				is.Equal(decode[errorBody](t, w).ConduitCode, "kc.rest.translation_blocked")
				h.nothingCreated(t)
			}
		})
	}
}

// A create with no header lists the gaps and the exact header, and creates
// nothing; naming them creates the connector and records what was accepted.
func TestCreate_MissingHeaderListsTheCodes_NamingThemCreates(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, rulesBuiltin(t), nil)
	cfg := jdbcSinkConfig("upsert", "record_key")

	w := h.postAccepting("orders-sink", cfg, "")
	is.Equal(w.Code, http.StatusBadRequest)
	b := decode[struct {
		gapBody
		AcceptHeader string   `json:"accept_header"`
		Never        []string `json:"unacceptable_codes"`
	}](t, w)
	is.Equal(b.ConduitCode, "kc.rest.gap_acceptance_required")
	is.Equal(b.AcceptHeader, gapHeader+": kc.default_differs,kc.delivery_semantics_differ")
	is.True(len(b.Never) == 0) // nothing that no header accepts
	is.True(strings.Contains(b.Suggestion, b.AcceptHeader))
	is.True(strings.Contains(b.Message, "kc.default_differs") || strings.Contains(b.Message, "kc.delivery_semantics_differ"))
	is.True(len(b.Report) >= 2)
	h.nothingCreated(t)

	w = h.postAccepting("orders-sink", cfg, "kc.delivery_semantics_differ, kc.default_differs")
	is.Equal(w.Code, http.StatusCreated)
	is.Equal(w.Header().Get("Warning"), `199 conduit "kc.gaps_accepted"`)

	// Audited: the record, the pipeline's description and the report.
	rec, err := NewStore(h.db).Get(context.Background(), "orders-sink")
	is.NoErr(err)
	is.Equal(rec.AcceptedGapCodes, []string{"kc.default_differs", "kc.delivery_semantics_differ"})
	p, err := h.eng.Get(context.Background(), "kc-orders-sink")
	is.NoErr(err)
	is.True(strings.HasPrefix(p.Config.Description, "[kcrest/v1 name=orders-sink gen=1] "))
	is.True(strings.HasSuffix(p.Config.Description, "Gaps accepted over REST by Conduit-Accept-Gap-Codes: kc.default_differs,kc.delivery_semantics_differ."))
	rep := decode[struct {
		AcceptedGaps []struct{ Code string } `json:"acceptedGaps"`
	}](t, h.send(http.MethodGet, "/conduit/connectors/orders-sink/report", ""))
	is.True(len(rep.AcceptedGaps) >= 2)
	// GET /connectors/{name}/config is the config as sent: the header is not a config key.
	got := decode[map[string]string](t, h.send(http.MethodGet, "/connectors/orders-sink/config", ""))
	is.Equal(got["pk.mode"], "record_key")
}

// Partial acceptance is still a refusal: the codes left are listed, and what
// was named is not forgotten in the header that would finish it.
func TestCreate_PartialAcceptanceIsRefused(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, rulesBuiltin(t), nil)
	cfg := jdbcSinkConfig("upsert", "record_key")

	w := h.postAccepting("p", cfg, "kc.default_differs")
	is.Equal(w.Code, http.StatusBadRequest)
	b := decode[struct {
		gapBody
		AcceptHeader string `json:"accept_header"`
	}](t, w)
	is.Equal(b.ConduitCode, "kc.rest.gap_acceptance_required")
	for _, f := range b.Report {
		is.Equal(f.Code, "kc.delivery_semantics_differ") // only what is left
	}
	is.True(len(b.Report) > 0)
	is.Equal(b.AcceptHeader, gapHeader+": kc.default_differs,kc.delivery_semantics_differ")
	h.nothingCreated(t)

	// The same, the other way round.
	w = h.postAccepting("p", cfg, "kc.delivery_semantics_differ")
	is.Equal(w.Code, http.StatusBadRequest)
	h.nothingCreated(t)
}

// An unknown code is a 400 with its own stable code, also when the config would
// otherwise be created, and creates nothing.
func TestCreate_UnknownCodeIs400(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, nil, nil) // the test class translates cleanly
	for _, header := range []string{"kc.not_a_code", "kc.default_differs,,", "kc.setting_required"} {
		w := h.postAccepting("probe", okConfig(), header)
		is.Equal(w.Code, http.StatusBadRequest)
		b := decode[errorBody](t, w)
		is.Equal(b.ConduitCode, "kc.rest.accept_gap_code_invalid")
		is.Equal(b.ConfigPath, "header "+gapHeader)
		is.True(b.Suggestion != "")
		is.Equal(w.Header().Get("Warning"), "")
	}
	h.nothingCreated(t)
	// PUT reads the header the same way.
	is.Equal(h.putAccepting("probe", okConfig(), "kc.not_a_code").Code, http.StatusBadRequest)
	h.nothingCreated(t)
	// And a header that names a known code the config does not need is
	// ignored: the connector is created and nothing is recorded as accepted.
	w := h.postAccepting("probe", okConfig(), "kc.default_differs")
	is.Equal(w.Code, http.StatusCreated)
	is.Equal(w.Header().Get("Warning"), "")
	rec, err := NewStore(h.db).Get(context.Background(), "probe")
	is.NoErr(err)
	is.Equal(len(rec.AcceptedGapCodes), 0)
}

// A header on a request that needs none does nothing else: the clean class
// creates as it did, with nothing in the description.
func TestCreate_NoHeaderBehaviorIsUnchanged(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, nil, nil)
	w := h.post("probe", okConfig())
	is.Equal(w.Code, http.StatusCreated)
	p, err := h.eng.Get(context.Background(), "kc-probe")
	is.NoErr(err)
	is.True(!strings.Contains(p.Config.Description, "Gaps accepted"))
}

// Fail closed: a gap that drops a data-protection setting is its own code, and
// naming another code does not accept it. A Debezium Postgres connector that
// excludes a column is refused with kc.debezium_mode_refused flagged as
// acceptable only by that code, and the header that names the resume gap alone
// leaves it blocked.
func TestCreate_NamingOneCodeDoesNotAcceptAnother(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, rulesBuiltin(t), nil)
	cfg := map[string]string{"connector.class": "io.debezium.connector.postgresql.PostgresConnector", "tasks.max": "1"}
	for k, v := range gapClassCases[0].cfg {
		cfg[k] = v
	}
	cfg["column.exclude.list"] = "public.orders.card_number"

	left := func(header string) map[string]bool {
		w := h.postAccepting("pg", cfg, header)
		is.True(w.Code != http.StatusCreated)
		b := decode[gapBody](t, w)
		out := map[string]bool{}
		for _, f := range b.Report {
			out[f.Code] = f.Acceptable
		}
		return out
	}
	none := left("")
	is.Equal(none["kc.debezium_mode_refused"], true)
	is.Equal(none["kc.resume_unavailable"], true)
	got := left("kc.resume_unavailable")
	_, resumeLeft := got["kc.resume_unavailable"]
	is.True(!resumeLeft)                            // accepted: no longer listed
	is.Equal(got["kc.debezium_mode_refused"], true) // still blocking, and still needs its own code
	h.nothingCreated(t)
}

// The acceptance belongs to the config it was given with: the same config
// again with no header is a no-op that keeps it; a changed config, or the same
// one with other codes, is decided on its own request.
func TestPut_AcceptanceBelongsToTheConfig(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, rulesBuiltin(t), nil)
	cfg := jdbcSinkConfig("upsert", "record_key")
	is.Equal(h.postAccepting("s", cfg, "kc.default_differs,kc.delivery_semantics_differ").Code, http.StatusCreated)
	imports := func() int {
		n := 0
		for _, c := range h.eng.Calls() {
			if c == "import kc-s" {
				n++
			}
		}
		return n
	}
	is.Equal(imports(), 1)

	// Strimzi and Terraform send the same config again without the header.
	w := h.putAccepting("s", cfg, "")
	is.Equal(w.Code, http.StatusOK)
	is.Equal(imports(), 1) // nothing was touched
	rec, _ := NewStore(h.db).Get(context.Background(), "s")
	is.Equal(rec.Generation, int64(1))
	// A POST of the same config says the connector exists, as Connect does.
	w = h.postAccepting("s", cfg, "")
	is.Equal(w.Code, http.StatusConflict)
	exists := decode[errorBody](t, w)
	is.Equal(exists.ConduitCode, "")
	is.True(strings.Contains(exists.Message, "already exists"))

	// A changed config carries nothing over.
	changed := jdbcSinkConfig("upsert", "record_key")
	changed["table.name.format"] = "orders2"
	w = h.putAccepting("s", changed, "")
	is.Equal(w.Code, http.StatusBadRequest)
	is.Equal(decode[errorBody](t, w).ConduitCode, "kc.rest.gap_acceptance_required")
	rec, _ = NewStore(h.db).Get(context.Background(), "s")
	is.Equal(rec.Config["table.name.format"], "orders") // unchanged
	is.Equal(imports(), 1)

	// Named again, it changes, and the record keeps the new list.
	w = h.putAccepting("s", changed, "kc.default_differs,kc.delivery_semantics_differ")
	is.Equal(w.Code, http.StatusOK)
	rec, _ = NewStore(h.db).Get(context.Background(), "s")
	is.Equal(rec.Generation, int64(2))
	is.Equal(rec.AcceptedGapCodes, []string{"kc.default_differs", "kc.delivery_semantics_differ"})
	is.Equal(imports(), 2)

	// The same config with a narrower list is refused, not read as the old one.
	is.Equal(h.putAccepting("s", changed, "kc.default_differs").Code, http.StatusBadRequest)
	rec, _ = NewStore(h.db).Get(context.Background(), "s")
	is.Equal(rec.Generation, int64(2))
}

// Reconcile re-applies a stored config with the codes it was accepted with. A
// record whose pipeline lacks its generation is re-applied (the crash came
// between the two writes); without the stored codes that translation would
// refuse and the pipeline would be left on its old config.
func TestReconcile_AppliesTheStoredAcceptedCodes(t *testing.T) {
	is := is.New(t)
	var logs bytes.Buffer
	h := newHarness(t, rulesBuiltin(t), nil)
	h.logger = log.New(zerolog.New(&logs))
	cfg := jdbcSinkConfig("insert", "none")
	is.Equal(h.postAccepting("r", cfg, "kc.default_differs").Code, http.StatusCreated)
	is.True(strings.Contains(logs.String(), "accepted_gap_codes")) // the audit line
	is.True(strings.Contains(logs.String(), `"level":"warn"`))

	rec, err := NewStore(h.db).Get(context.Background(), "r")
	is.NoErr(err)
	next := *rec
	next.Generation = 2 // the pipeline carries generation 1
	is.NoErr(NewStore(h.db).Put(context.Background(), &next))
	before := len(h.eng.Calls())
	is.NoErr(h.Reconcile(context.Background()))
	is.True(slices.Contains(h.eng.Calls()[before:], "import kc-r"))
	p, _ := h.eng.Get(context.Background(), "kc-r")
	is.True(strings.HasPrefix(p.Config.Description, "[kcrest/v1 name=r gen=2] "))
	is.True(strings.Contains(p.Config.Description, "Gaps accepted over REST"))

	// Without the codes the same record does not translate, and Reconcile
	// leaves the pipeline alone and says so.
	next.Generation = 3
	next.AcceptedGapCodes = nil
	is.NoErr(NewStore(h.db).Put(context.Background(), &next))
	before = len(h.eng.Calls())
	logs.Reset()
	is.NoErr(h.Reconcile(context.Background()))
	is.Equal(len(h.eng.Calls()[before:]), 0)
	is.True(strings.Contains(logs.String(), "no longer translates"))
}

// A soft-deleted connector comes back with the codes it was accepted with, and
// a request for it with other codes is decided on those.
func TestRecreateAfterSoftDelete_KeepsAcceptedCodes(t *testing.T) {
	bothPaths(t, func(t *testing.T, mk harnessMaker) {
		is := is.New(t)
		h := mk(t, rulesBuiltin(t))
		h.cfg.DeleteMode = DeleteSoft
		cfg := jdbcSinkConfig("insert", "none")
		is.Equal(h.postAccepting("d", cfg, "kc.default_differs").Code, http.StatusCreated)
		is.Equal(h.send(http.MethodDelete, "/connectors/d", "").Code, http.StatusNoContent)

		// Identical config, no header: revived, as before, with the codes kept.
		w := h.postAccepting("d", cfg, "")
		is.Equal(w.Code, http.StatusCreated)
		rec, err := NewStore(h.db).Get(context.Background(), "d")
		is.NoErr(err)
		is.True(rec.DeletedAt == nil)
		is.Equal(rec.AcceptedGapCodes, []string{"kc.default_differs"})
	})
}

// Every code a request can name is a code the migrate engine lists, and the gap-acceptance answer
// is built from the same list the run decided with.
func TestAcceptableCodesAreMigrates(t *testing.T) {
	is := is.New(t)
	for _, c := range migrate.AcceptableCodes() {
		r := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/connectors", http.NoBody)
		r.Header.Set(gapHeader, c)
		got, rf := parseAcceptCodes(r)
		is.True(rf == nil)
		is.Equal(got.codes, []string{c})
	}
}
