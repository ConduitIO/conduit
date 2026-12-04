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
	"strings"
	"testing"

	"github.com/conduitio/conduit/cmd/conduit/cecdysis"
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

// An SMT refusal runs the pipeline without the chain Kafka Connect applied,
// so --accept-gaps alone does not accept it: the run exits 2 and the
// pipeline is written stopped. Naming the code accepts it, and the report's
// acceptedGaps lists the code.
func TestKafkaConnect_AcceptGapCode_SMTCodes(t *testing.T) {
	tests := []struct {
		code  string
		chain string
	}{
		{
			code: "kc.smt_unsupported",
			chain: `"transforms": "drop", "transforms.drop.type": "org.apache.kafka.connect.transforms.ReplaceField$Value",
"transforms.drop.exclude": "ssn"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			is := is.New(t)
			dir := t.TempDir()
			p := writeFile(t, dir, "orders.json", pgChainJSON(tt.chain))

			out := filepath.Join(dir, "plain")
			r := execute(t, "", p, "--out", out, "--accept-gaps")
			is.NoErr(r.err)
			code, recorded := cecdysis.ResultExitCode(r.cmd)
			is.True(recorded && code == 2)
			is.True(strings.Contains(r.stdout, "--accept-gap-code "+tt.code))
			pipeline, err := os.ReadFile(filepath.Join(out, "pipelines", "orders-cdc.yaml"))
			is.NoErr(err)
			is.True(strings.Contains(string(pipeline), "status: stopped"))
			is.True(!acceptedGapCodes(t, out)[tt.code])

			out = filepath.Join(dir, "named")
			r = execute(t, "", p, "--out", out, "--accept-gaps", "--accept-gap-code", tt.code)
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
