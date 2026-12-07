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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/conduitio/conduit/cmd/conduit/cecdysis"
	"github.com/conduitio/conduit/pkg/kcmigrate/smt"
	"github.com/conduitio/conduit/pkg/kcmigrate/smt/smttest"
	json "github.com/goccy/go-json"
	"github.com/matryer/is"
)

const mysqlConnectorJSON = `{"name": "shop", "config": {"connector.class": "io.debezium.connector.mysql.MySqlConnector",
"database.hostname": "db.internal.example", "database.user": "dbz", "database.password": "${env:DB_PASSWORD}",
"topic.prefix": "app", "database.include.list": "shop", "database.ssl.mode": "disabled",
"table.include.list": "shop.orders", "key.converter": "org.apache.kafka.connect.json.JsonConverter",
"value.converter": "org.apache.kafka.connect.json.JsonConverter"}}`

// --accept-gaps alone does not accept the Debezium MySQL note that reports
// silent data coercion; --accept-gap-code kc.output_shape_differs does.
func TestKafkaConnect_AcceptGapCode(t *testing.T) {
	dir := t.TempDir()
	p := writeFile(t, dir, "shop.json", mysqlConnectorJSON)

	is := is.New(t)
	r := execute(t, "", p, "--out", filepath.Join(dir, "a"), "--accept-gaps")
	is.NoErr(r.err)
	code, recorded := cecdysis.ResultExitCode(r.cmd)
	is.True(recorded && code == 2)
	is.True(strings.Contains(r.stdout, "--accept-gap-code"))

	r = execute(t, "", p, "--out", filepath.Join(dir, "b"), "--accept-gaps", "--accept-gap-code", "kc.output_shape_differs")
	is.NoErr(r.err)
	_, recorded = cecdysis.ResultExitCode(r.cmd)
	is.True(!recorded)
}

// pgChainJSON is a Debezium Postgres connector with a transform chain that
// migrate does not translate. Its own findings (topic.prefix needs the
// Debezium output mode) are plain blocking entries, which --accept-gaps
// alone accepts.
func pgChainJSON(chain string) string {
	return `{"name": "orders-cdc", "config": {"connector.class": "io.debezium.connector.postgresql.PostgresConnector",
"database.hostname": "pg.example", "database.port": "5432", "database.user": "u", "database.password": "${env:DB_PASSWORD}",
"database.dbname": "orders", "topic.prefix": "shop", "table.include.list": "public.orders",
"key.converter": "org.apache.kafka.connect.json.JsonConverter", "key.converter.schemas.enable": "false",
"value.converter": "org.apache.kafka.connect.json.JsonConverter", "value.converter.schemas.enable": "false",` + chain + `}}`
}

// mysqlChainJSON is a Debezium MySQL connector with a chain of a Filter and a
// RecordIsTombstone predicate. Its own note (kc.output_shape_differs) needs a
// name too, so the table below always names it, and the SMT code is the only
// open item.
const mysqlChainJSON = `{"name": "shop", "config": {"connector.class": "io.debezium.connector.mysql.MySqlConnector",
"database.hostname": "db.internal.example", "database.user": "dbz", "database.password": "${env:DB_PASSWORD}",
"topic.prefix": "app", "database.include.list": "shop", "database.ssl.mode": "disabled",
"table.include.list": "shop.orders", "key.converter": "org.apache.kafka.connect.json.JsonConverter",
"value.converter": "org.apache.kafka.connect.json.JsonConverter",
"transforms": "f", "transforms.f.type": "org.apache.kafka.connect.transforms.Filter", "transforms.f.predicate": "tomb",
"predicates": "tomb", "predicates.tomb.type": "org.apache.kafka.connect.transforms.predicates.RecordIsTombstone"}}`

const (
	outFlag        = "--out"
	filterClass    = "org.apache.kafka.connect.transforms.Filter"
	tombstoneClass = "org.apache.kafka.connect.transforms.predicates.RecordIsTombstone"
)

// An SMT code is accepted by naming it, never by --accept-gaps alone: the
// pipeline would run without the chain (or, for the converter default, with
// values that differ), so the run exits 2 and the pipeline is written
// stopped. Naming the code accepts it, and the report's acceptedGaps lists
// the code. Each case first names every other code it needs, so the SMT code
// is the only thing left to accept.
//
// kc.smt_unsupported and kc.smt_class_unverified are reached through the
// real command. kc.smt_converter_default needs a chain that translates, and
// none does in the shipped registry, so a fixture translator is registered
// for Filter. kc.smt_debezium_output has no production trigger yet (no
// pipeline writes Debezium output), so a fixture translator refuses Filter
// with that code: it proves the acceptance mechanism for the code, not its
// trigger, which TestSMT_DebeziumOutput_NeedsNamedAcceptance covers.
func TestKafkaConnect_AcceptGapCode_SMTCodes(t *testing.T) {
	fixture := smttest.Aliased(map[string]string{filterClass: smttest.Drop}, map[string]string{tombstoneClass: smttest.Always})
	tests := []struct {
		code        string
		connector   string
		translators *smt.Registry
		others      []string // codes the connector needs besides the SMT one
	}{
		{
			code: "kc.smt_unsupported",
			connector: pgChainJSON(`"transforms": "drop", "transforms.drop.type": "org.apache.kafka.connect.transforms.ReplaceField$Value",
"transforms.drop.exclude": "ssn"`),
		},
		{code: "kc.smt_class_unverified", connector: mysqlChainJSON, others: []string{"kc.output_shape_differs"}},
		{
			code: "kc.smt_converter_default", translators: fixture,
			connector: pgChainJSON(`"transforms": "f", "transforms.f.type": "` + filterClass + `", "transforms.f.predicate": "tomb",
"predicates": "tomb", "predicates.tomb.type": "` + tombstoneClass + `"`),
		},
		{
			code:        "kc.smt_debezium_output",
			translators: &smt.Registry{Transforms: map[string]smt.Translator{filterClass: smttest.Refusing("kc.smt_debezium_output")}, AssumeSupported: true},
			connector:   pgChainJSON(`"transforms": "f", "transforms.f.type": "` + filterClass + `"`),
		},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			is := is.New(t)
			dir := t.TempDir()
			p := writeFile(t, dir, "in.json", tt.connector)
			named := []string{}
			others := tt.others
			if strings.Contains(tt.connector, "PostgresConnector") {
				// The chain is the subject here; the Debezium Postgres class
				// always carries the publication note.
				others = append(slices.Clone(others), "kc.publication_unverified")
			}
			for _, o := range others {
				named = append(named, "--accept-gap-code", o)
			}

			out := filepath.Join(dir, "plain")
			args := append([]string{p, outFlag, out, "--accept-gaps"}, named...)
			r := executeWith(t, tt.translators, "", args...)
			is.NoErr(r.err)
			code, recorded := cecdysis.ResultExitCode(r.cmd)
			is.True(recorded && code == 2)
			is.True(strings.Contains(r.stdout, "--accept-gap-code "+tt.code)) // the hint lists the code
			is.True(!acceptedGapCodes(t, out)[tt.code])
			matches, err := filepath.Glob(filepath.Join(out, "pipelines", "*.yaml"))
			is.NoErr(err)
			is.Equal(len(matches), 1)
			pipeline, err := os.ReadFile(matches[0])
			is.NoErr(err)
			is.True(strings.Contains(string(pipeline), "status: stopped"))

			out = filepath.Join(dir, "named")
			args = append([]string{p, outFlag, out, "--accept-gaps", "--accept-gap-code", tt.code}, named...)
			r = executeWith(t, tt.translators, "", args...)
			is.NoErr(r.err)
			_, recorded = cecdysis.ResultExitCode(r.cmd)
			is.True(!recorded)
			is.True(acceptedGapCodes(t, out)[tt.code])
		})
	}
}

// acceptedGapCodes reads the codes of the report's acceptedGaps from out.
func acceptedGapCodes(t *testing.T, out string) map[string]bool {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(out, "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rep struct {
		AcceptedGaps []struct {
			Code string `json:"code"`
		} `json:"acceptedGaps"`
	}
	if err := json.Unmarshal(b, &rep); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, g := range rep.AcceptedGaps {
		got[g.Code] = true
	}
	return got
}

// jdbcSinkJSON returns a JDBC sink config into Postgres with the given
// pk.mode, insert.mode and delete.enabled ("" leaves the key out). The table
// is not dotted and the credentials are references, so the connector-level
// notes the test looks at are the only ones --accept-gaps does not accept.
func jdbcSinkJSON(pkMode, insertMode, deleteEnabled string) string {
	cfg := `"connector.class": "io.confluent.connect.jdbc.JdbcSinkConnector",
"connection.url": "jdbc:postgresql://db.internal.example:5432/shop",
"connection.user": "app", "connection.password": "${env:DB_PASSWORD}",
"topics": "orders", "pk.mode": "` + pkMode + `", "insert.mode": "` + insertMode + `",
"key.converter": "org.apache.kafka.connect.json.JsonConverter",
"value.converter": "org.apache.kafka.connect.json.JsonConverter"`
	if deleteEnabled != "" {
		cfg += `, "delete.enabled": "` + deleteEnabled + `"`
	}
	return `{"name": "orders-sink", "config": {` + cfg + `}}`
}

// The JDBC sink notes that report a silent change of stored rows need their
// code named, per code: --accept-gaps alone leaves the run failing, a code
// that is not on the report does not help, a code without --accept-gaps
// accepts nothing, and every note on the report must be named.
func TestKafkaConnect_AcceptGapCode_JDBCSink(t *testing.T) {
	const (
		defaultDiffers = "kc.default_differs"
		deliveryDiffer = "kc.delivery_semantics_differ"
	)
	tests := []struct {
		name   string
		config string
		// accept lists the --accept-gap-code values; gaps is --accept-gaps.
		accept []string
		gaps   bool
		wantOK bool
	}{
		// delete.enabled absent: kc.default_differs.
		{"delete absent, accept-gaps alone", jdbcSinkJSON("record_key", "insert", ""), nil, true, false},
		{"delete absent, wrong code", jdbcSinkJSON("record_key", "insert", ""), []string{deliveryDiffer}, true, false},
		{"delete absent, code without accept-gaps", jdbcSinkJSON("record_key", "insert", ""), []string{defaultDiffers}, false, false},
		{"delete absent, named", jdbcSinkJSON("record_key", "insert", ""), []string{defaultDiffers}, true, true},
		// pk.mode=none: kc.default_differs.
		{"pk.mode none, accept-gaps alone", jdbcSinkJSON("none", "insert", "false"), nil, true, false},
		{"pk.mode none, named", jdbcSinkJSON("none", "insert", "false"), []string{defaultDiffers}, true, true},
		// delete.enabled=true: kc.delivery_semantics_differ.
		{"delete true, accept-gaps alone", jdbcSinkJSON("record_key", "insert", "true"), nil, true, false},
		{"delete true, wrong code", jdbcSinkJSON("record_key", "insert", "true"), []string{defaultDiffers}, true, false},
		{"delete true, named", jdbcSinkJSON("record_key", "insert", "true"), []string{deliveryDiffer}, true, true},
		// insert.mode=upsert (conduit-connector-postgres#386) next to
		// delete.enabled=false: two notes with two codes, both must be named.
		{"upsert, accept-gaps alone", jdbcSinkJSON("record_key", "upsert", "false"), nil, true, false},
		{"upsert, only the delivery code", jdbcSinkJSON("record_key", "upsert", "false"), []string{deliveryDiffer}, true, false},
		{"upsert, only the default code", jdbcSinkJSON("record_key", "upsert", "false"), []string{defaultDiffers}, true, false},
		{"upsert, both codes", jdbcSinkJSON("record_key", "upsert", "false"), []string{deliveryDiffer, defaultDiffers}, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			dir := t.TempDir()
			p := writeFile(t, dir, "orders.json", tt.config)
			args := []string{p, "--out=" + filepath.Join(dir, "out")}
			if tt.gaps {
				args = append(args, "--accept-gaps")
			}
			for _, c := range tt.accept {
				args = append(args, "--accept-gap-code", c)
			}
			r := execute(t, "", args...)
			is.NoErr(r.err)
			code, recorded := cecdysis.ResultExitCode(r.cmd)
			if tt.wantOK {
				is.True(!recorded) // exit 0
				return
			}
			is.True(recorded && code == 2)
			if tt.gaps {
				is.True(strings.Contains(r.stdout, "--accept-gap-code")) // the output says how to accept it
			}
		})
	}
}
