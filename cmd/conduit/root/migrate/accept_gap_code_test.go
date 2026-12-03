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
	"path/filepath"
	"strings"
	"testing"

	"github.com/conduitio/conduit/cmd/conduit/cecdysis"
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
